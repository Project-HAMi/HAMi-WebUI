package service

import (
	"context"
	"math/big"
	"slices"
	"sort"
	"strings"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"k8s.io/apimachinery/pkg/types"

	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/provider/metax"
	"vgpu/internal/provider/nvidia"
	"vgpu/internal/resourceview"
)

type CardService struct {
	node      *biz.NodeUsecase
	pod       *biz.PodUseCase
	source    resourceview.SnapshotSource
	obsReader resourceview.ObservationReader
}

func NewCardService(node *biz.NodeUsecase, pod *biz.PodUseCase, source *resourceview.ObservedSnapshotSource) *CardService {
	var (
		snapSource resourceview.SnapshotSource
		obsReader  resourceview.ObservationReader
	)
	if source != nil {
		snapSource = source
		obsReader = source.Reader
	}
	return &CardService{node: node, pod: pod, source: snapSource, obsReader: obsReader}
}

type cardNodeHoldersEntry struct {
	holders    *biz.NodeHolders
	unreadable map[string]bool
}

type cardReservationLookup struct {
	pod      *biz.PodUseCase
	devices  []*biz.DeviceInfo
	scoped   *cardNodeHoldersEntry
	byNode   map[string]*cardNodeHoldersEntry // nil value records a failed NodeHolders lookup
	fallback map[biz.DeviceReservationKey]biz.DeviceReservation
}

func newCardReservationLookup(pod *biz.PodUseCase, devices []*biz.DeviceInfo) *cardReservationLookup {
	return &cardReservationLookup{
		pod:     pod,
		devices: devices,
		byNode:  make(map[string]*cardNodeHoldersEntry),
	}
}

func (l *cardReservationLookup) loadFallback(ctx context.Context) (map[biz.DeviceReservationKey]biz.DeviceReservation, error) {
	if l.fallback != nil {
		return l.fallback, nil
	}
	containers, err := l.pod.ListAllContainers(ctx)
	if err != nil {
		return nil, err
	}
	l.fallback = biz.AggregateDeviceReservations(containers)
	return l.fallback, nil
}

func (l *cardReservationLookup) nodeEntry(ctx context.Context, nodeName, nodeUID string) *cardNodeHoldersEntry {
	if entry, seen := l.byNode[nodeUID]; seen {
		return entry
	}
	holders, err := l.pod.NodeHolders(ctx, nodeName, nodeUID)
	if err != nil {
		l.byNode[nodeUID] = nil
		return nil
	}
	entry := &cardNodeHoldersEntry{
		holders:    &holders,
		unreadable: holders.UnreadableDeviceIDs(l.devices, nodeName, nodeUID),
	}
	l.byNode[nodeUID] = entry
	return entry
}

func (l *cardReservationLookup) resolve(ctx context.Context, device *biz.DeviceInfo, explicitComplete bool) (biz.DeviceReservation, *bool, bool, error) {
	var entry *cardNodeHoldersEntry
	if l.scoped != nil {
		entry = l.scoped
	} else if device.NodeName != "" && device.NodeUid != "" {
		entry = l.nodeEntry(ctx, device.NodeName, device.NodeUid)
	}
	if entry != nil {
		res := entry.holders.Reservations[device.AliasId]
		complete := !entry.holders.UncertainDeviceIDs[device.AliasId] && !entry.unreadable[device.Id]
		var completePtr *bool
		if explicitComplete || !complete {
			completePtr = &complete
		}
		return res, completePtr, res.HasInit, nil
	}
	reservations, err := l.loadFallback(ctx)
	if err != nil {
		return biz.DeviceReservation{}, nil, false, err
	}
	res := reservations[biz.DeviceReservationKey{NodeUID: device.NodeUid, DeviceID: device.AliasId}]
	var completePtr *bool
	if device.NodeName != "" && device.NodeUid != "" {
		incomplete := false
		completePtr = &incomplete
	}
	return res, completePtr, false, nil
}

func applyCardReservation(gpu *pb.GPUReply, res biz.DeviceReservation, complete *bool, hasInit bool, includeUnknownCount bool) {
	gpu.VgpuUsed = res.Slots
	gpu.CoreUsed = res.Cores
	gpu.MemoryUsed = res.MemoryMiB
	coreKnown := !res.CoreUnknown
	gpu.CoreUsedKnown = &coreKnown
	if includeUnknownCount {
		unknownCount := res.CoreUnknownCount
		gpu.CoreUnknownCount = &unknownCount
	}
	if hasInit {
		v := true
		gpu.HasInitReservation = &v
	}
	if complete != nil {
		gpu.NodeAllocationComplete = complete
	}
}

func (s *CardService) GetAllGPUs(ctx context.Context, req *pb.GetAllGpusReq) (*pb.GPUsReply, error) {
	filters := req.GetFilters()
	if filters == nil {
		filters = &pb.GetAllGpusReq_Filters{}
	}
	deviceInfos, err := s.node.ListAllDevices(ctx)
	if err != nil {
		return nil, err
	}
	snapshot, inv := s.loadOptionalSnapshot(ctx)
	obsMeta := observedDeviceMetaByKey(snapshot, inv)
	nodeSchedulable := s.nodeSchedulableLookup(ctx, snapshot)

	lookup := newCardReservationLookup(s.pod, deviceInfos)
	if filters.NodeUid != "" {
		if filters.NodeName == "" {
			return nil, kratoserrors.BadRequest("INVALID_ARGUMENT", "Node allocation requires nodeName and nodeUid")
		}
		holders, err := s.pod.NodeHolders(ctx, filters.NodeName, filters.NodeUid)
		if err != nil {
			return nil, err
		}
		lookup.scoped = &cardNodeHoldersEntry{
			holders:    &holders,
			unreadable: holders.UnreadableDeviceIDs(deviceInfos, filters.NodeName, filters.NodeUid),
		}
	}

	var res = &pb.GPUsReply{List: []*pb.GPUReply{}}
	for _, device := range deviceInfos {
		meta := obsMeta.lookup(device)
		resolvedType := device.Type
		if resolvedType == "" && meta.model != "" {
			resolvedType = meta.model
		}
		resolvedHealth := device.Health
		if meta.healthy != nil {
			resolvedHealth = *meta.healthy
		}
		nodeName := strings.Trim(filters.NodeName, " ")
		if nodeName != "" && nodeName != device.NodeName {
			continue
		}
		deviceType := strings.Trim(filters.Type, " ")
		if deviceType != "" && deviceType != resolvedType {
			continue
		}
		deviceUid := strings.Trim(filters.Uid, " ")
		if deviceUid != "" && deviceUid != device.Id {
			continue
		}
		if filters.NodeUid != "" && (filters.NodeUid != device.NodeUid || filters.NodeName != device.NodeName) {
			continue
		}

		gpu := &pb.GPUReply{
			Uuid:         device.Id,
			NodeName:     device.NodeName,
			Type:         resolvedType,
			VgpuTotal:    device.Count,
			CoreTotal:    device.EffectiveCoreTotal(),
			MemoryTotal:  device.Devmem,
			NodeUid:      device.NodeUid,
			Health:       resolvedHealth,
			Mode:         device.Mode,
			Unconfigured: device.Unconfigured,
			Vendor:       device.Provider,
			MigProfiles:  migProfiles(device.MigProfiles),
		}
		if device.RegistrationID != "" && device.RegistrationID != device.Id {
			regID := device.RegistrationID
			gpu.RegistrationId = &regID
		}
		gpu.NodeSchedulable = nodeSchedulable(device)

		reservation, complete, hasInit, err := lookup.resolve(ctx, device, filters.NodeUid != "")
		if err != nil {
			return nil, err
		}
		if meta.allocationIncomplete {
			incomplete := false
			complete = &incomplete
		}
		applyCardReservation(gpu, reservation, complete, hasInit, false)
		applyMigComputeAllocation(gpu, device, reservation)

		res.List = append(res.List, gpu)
	}

	sort.SliceStable(res.List, func(i, j int) bool {
		return res.List[i].Uuid < res.List[j].Uuid
	})
	return res, nil
}

func (s *CardService) GetGPU(ctx context.Context, req *pb.GetGpuReq) (*pb.GPUReply, error) {
	return s.getDevice(ctx, req.GetUid(), "", false)
}

func (s *CardService) getDevice(ctx context.Context, deviceID, nodeUID string, rejectAmbiguous bool) (*pb.GPUReply, error) {
	deviceID = strings.TrimSpace(deviceID)
	nodeUID = strings.TrimSpace(nodeUID)
	if deviceID == "" {
		return nil, kratoserrors.BadRequest("INVALID_ARGUMENT", "Device uid is required")
	}
	devices, err := s.node.ListAllDevices(ctx)
	if err != nil {
		return nil, err
	}
	snapshot, inv := s.loadOptionalSnapshot(ctx)
	matched := matchDevicesByIdentifier(devices, inv, deviceID, nodeUID)
	if len(matched) == 0 {
		return nil, kratoserrors.NotFound("RESOURCE_GPU_NOT_FOUND", "Accelerator device was not found")
	}
	if rejectAmbiguous && len(matched) > 1 {
		return nil, kratoserrors.Conflict("AMBIGUOUS_DEVICE_ID", "Multiple devices match this id; specify node_uid")
	}
	device := matched[0]
	phys := s.devicePhysicalSnapshot(snapshot, inv, device)
	resolvedType := device.Type
	if resolvedType == "" && phys.model != "" {
		resolvedType = phys.model
	}
	resolvedHealth := device.Health
	if phys.healthy != nil {
		resolvedHealth = *phys.healthy
	}
	reply := &pb.GPUReply{
		Uuid:              device.Id,
		NodeName:          device.NodeName,
		Type:              resolvedType,
		VgpuTotal:         device.Count,
		CoreTotal:         device.EffectiveCoreTotal(),
		MemoryTotal:       device.Devmem,
		NodeUid:           device.NodeUid,
		Health:            resolvedHealth,
		Mode:              device.Mode,
		Unconfigured:      device.Unconfigured,
		Vendor:            device.Provider,
		MigProfiles:       migProfiles(device.MigProfiles),
		TelemetryDeviceId: phys.telemetryDeviceID,
	}
	var res biz.DeviceReservation
	if device.AliasId != "" {
		lookup := newCardReservationLookup(s.pod, devices)
		reservation, complete, hasInit, err := lookup.resolve(ctx, device, true)
		if err != nil {
			return nil, err
		}
		res = reservation
		applyCardReservation(reply, reservation, complete, hasInit, true)
	} else {
		coreKnown := false
		var zeroUnknown int32
		reply.CoreUsedKnown = &coreKnown
		reply.CoreUnknownCount = &zeroUnknown
	}
	if phys.allocationIncomplete {
		complete := false
		reply.NodeAllocationComplete = &complete
	}
	applyMigComputeAllocation(reply, device, res)
	if device.RegistrationID != "" && device.RegistrationID != device.Id {
		regID := device.RegistrationID
		reply.RegistrationId = &regID
	}
	reply.NodeSchedulable = s.nodeSchedulableLookup(ctx, snapshot)(device)
	if phys.found {
		obs := phys.obs
		if util, ok := obs.UtilizationRatio.KnownValue(); ok {
			reply.UtilizationRatio = &util
		} else {
			reply.UtilizationReason = telemetryFailureReason(obs.UtilizationRatio)
		}
		if usedQ, physQ := obs.MemoryUsedBytes, obs.MemoryPhysicalBytes; usedQ.State.GetState() == resourceview.Known && physQ.State.GetState() == resourceview.Known && usedQ.Value != nil && physQ.Value != nil && physQ.Value.Sign() > 0 {
			usedBytes := usedQ.Value.Value()
			physBytes := physQ.Value.Value()
			reply.MemoryUsedBytes = &usedBytes
			reply.MemoryPhysicalBytes = &physBytes
		}
		if temp, ok := obs.TemperatureCelsius.KnownValue(); ok {
			reply.TemperatureCelsius = &temp
		}
		if power, ok := obs.PowerWatts.KnownValue(); ok {
			reply.PowerWatts = &power
		}
		if device.Mode == "mig" && reply.MemoryUsedBytes == nil && obs.MigMemoryUsedBytes.State.GetState() == resourceview.Known && obs.MigMemoryUsedBytes.Value != nil {
			mig := &pb.MigInstanceMemory{UsedBytes: obs.MigMemoryUsedBytes.Value.Value()}
			if obs.MigMemoryTotalBytes.State.GetState() == resourceview.Known && obs.MigMemoryTotalBytes.Value != nil {
				total := obs.MigMemoryTotalBytes.Value.Value()
				mig.TotalBytes = &total
			}
			reply.MigInstanceMemory = mig
		}
		if reply.MemoryUsedBytes == nil && reply.MigInstanceMemory == nil {
			if reason := telemetryFailureReason(obs.MemoryUsedBytes); reason != nil {
				reply.MemoryUsageReason = reason
			} else {
				reply.MemoryUsageReason = telemetryFailureReason(obs.MemoryPhysicalBytes)
			}
		}
	}
	return reply, nil
}

func telemetryFailureReason(q resourceview.Quantity) *string {
	if q.State == nil {
		return nil
	}
	reason := strings.TrimSpace(q.State.Reason)
	if reason == "" || reason == "sample_missing" || reason == "unverified" {
		return nil
	}
	return &reason
}

func (s *CardService) loadOptionalSnapshot(ctx context.Context) (*resourceview.Snapshot, *resourceview.PhysicalInventory) {
	if s == nil || s.source == nil {
		return nil, nil
	}
	snap, err := s.source.Snapshot(ctx)
	if err != nil {
		return nil, nil
	}
	grouped := resourceview.GroupPhysicalDevices(snap)
	return &snap, &grouped
}

func canonicalObservationProvider(providerName string) string {
	if providerName == metax.MetaxSGPUDevice {
		return biz.MetaxGPUDevice
	}
	return providerName
}

type observedDeviceMeta struct {
	model                string
	healthy              *bool
	allocationIncomplete bool
}

func (s *CardService) nodeSchedulableLookup(ctx context.Context, snapshot *resourceview.Snapshot) func(*biz.DeviceInfo) *bool {
	byUID, byName := map[string]*bool{}, map[string]*bool{}
	if snapshot != nil {
		for i := range snapshot.Nodes {
			n := &snapshot.Nodes[i]
			sched := n.Schedulable != nil && *n.Schedulable && n.Ready != nil && *n.Ready
			if n.UID != "" {
				byUID[string(n.UID)] = &sched
			}
			if n.Name != "" {
				byName[n.Name] = &sched
			}
		}
	} else if s.node != nil {
		if nodes, err := s.node.ListAllNodes(ctx); err == nil {
			for _, n := range nodes {
				if n == nil {
					continue
				}
				sched := n.IsSchedulable && n.IsReady
				if n.Uid != "" {
					byUID[n.Uid] = &sched
				}
				if n.Name != "" {
					byName[n.Name] = &sched
				}
			}
		}
	}
	return func(device *biz.DeviceInfo) *bool {
		if device == nil {
			return nil
		}
		if device.NodeUid != "" {
			return byUID[device.NodeUid]
		}
		if device.NodeName != "" {
			return byName[device.NodeName]
		}
		return nil
	}
}

type observedDeviceMetaIndex map[resourceview.DeviceIdentity]observedDeviceMeta

type devicePhysicalSnapshotResult struct {
	telemetryDeviceID    string
	obs                  resourceview.DeviceObservation
	model                string
	healthy              *bool
	allocationIncomplete bool
	found                bool
}

func memberMatchesDevice(member resourceview.Device, device *biz.DeviceInfo) bool {
	if device == nil || member.Identity.Node != device.NodeName {
		return false
	}
	if member.Identity.Provider != canonicalObservationProvider(device.Provider) {
		return false
	}
	if device.NodeUid != "" && string(member.Identity.NodeUID) != device.NodeUid {
		return false
	}
	return member.Identity.DeviceID == device.Id ||
		(device.AliasId != "" && (member.Identity.DeviceID == device.AliasId || slices.Contains(member.BindingAliases, device.AliasId)))
}

// groupAllocationIncomplete reports whether multiple scheduling authorities share
// this board (merged multi-member group) or an unmerged sibling registration on
// the same hardware domain leaves this board's reservations incomplete.
func groupAllocationIncomplete(snapshot *resourceview.Snapshot, inv *resourceview.PhysicalInventory, group resourceview.PhysicalGroup) bool {
	if len(group.Members) > 1 {
		return true
	}
	if snapshot == nil || inv == nil || len(group.Members) == 0 || !inv.UnresolvedOnNode[group.NodeUID] {
		return false
	}
	primary := group.Members[0]
	domain := primary.Physical.Domain
	if domain == "" {
		return false
	}
	for _, d := range snapshot.Devices {
		if d.Identity.NodeUID == group.NodeUID && d.Physical.Domain == domain && d.Identity != primary.Identity {
			return true
		}
	}
	return false
}

func observedDeviceMetaByKey(snapshot *resourceview.Snapshot, inv *resourceview.PhysicalInventory) observedDeviceMetaIndex {
	if inv == nil || len(inv.Groups) == 0 {
		return nil
	}
	index := make(observedDeviceMetaIndex, len(inv.Groups))
	for _, group := range inv.Groups {
		model, _ := group.Model()
		healthy, _ := group.Health()
		meta := observedDeviceMeta{
			model:                model,
			healthy:              healthy,
			allocationIncomplete: groupAllocationIncomplete(snapshot, inv, group),
		}
		for _, member := range group.Members {
			index[member.Identity] = meta
		}
	}
	return index
}

func (idx observedDeviceMetaIndex) lookup(device *biz.DeviceInfo) observedDeviceMeta {
	if len(idx) == 0 || device == nil || device.NodeUid == "" {
		return observedDeviceMeta{}
	}
	providerName := canonicalObservationProvider(device.Provider)
	uid := types.UID(device.NodeUid)
	for _, candidateID := range []string{device.Id, device.AliasId} {
		if candidateID == "" {
			continue
		}
		if meta, ok := idx[resourceview.DeviceIdentity{
			Provider: providerName,
			Node:     device.NodeName,
			NodeUID:  uid,
			DeviceID: candidateID,
		}]; ok {
			return meta
		}
	}
	return observedDeviceMeta{}
}

func matchDevicesByIdentifier(devices []*biz.DeviceInfo, inv *resourceview.PhysicalInventory, deviceID, nodeUID string) []*biz.DeviceInfo {
	var matched []*biz.DeviceInfo
	for _, device := range devices {
		if device.Id != deviceID {
			continue
		}
		if nodeUID != "" && device.NodeUid != nodeUID {
			continue
		}
		matched = append(matched, device)
	}
	if len(matched) > 0 {
		return matched
	}
	// Accept full stable resourceview.DeviceID ("provider/node/registrationID").
	parsedParts, parseErr := resourceview.ParseDeviceID(deviceID)
	hasParsedID := parseErr == nil
	if hasParsedID {
		for _, device := range devices {
			if nodeUID != "" && device.NodeUid != nodeUID {
				continue
			}
			if device.Provider != parsedParts[0] || device.NodeName != parsedParts[1] {
				continue
			}
			if device.Id == parsedParts[2] || device.AliasId == parsedParts[2] || device.RegistrationID == parsedParts[2] {
				matched = append(matched, device)
			}
		}
		if len(matched) > 0 {
			return matched
		}
	}
	// Accept registration/alias IDs when they differ from device.Id.
	for _, device := range devices {
		if nodeUID != "" && device.NodeUid != nodeUID {
			continue
		}
		if device.AliasId == deviceID || (device.RegistrationID != "" && device.RegistrationID == deviceID) {
			matched = append(matched, device)
		}
	}
	if len(matched) > 0 || inv == nil {
		return matched
	}
	// Accept verified observed hardware UUID aliases and merged PhysicalGroup member IDs
	// (e.g. a native MetaX slot link merged with an sGPU board by proven hardware UUID).
	seen := map[*biz.DeviceInfo]bool{}
	for _, group := range inv.Groups {
		if nodeUID != "" && string(group.NodeUID) != nodeUID {
			continue
		}
		groupMatches := group.UUID == deviceID
		if !groupMatches {
			for _, member := range group.Members {
				if member.Identity.DeviceID == deviceID ||
					(hasParsedID && member.Identity.Provider == parsedParts[0] && member.Identity.Node == parsedParts[1] && member.Identity.DeviceID == parsedParts[2]) ||
					(member.UUID != nil && *member.UUID == deviceID && member.States["uuid"].GetState() == resourceview.Known) {
					groupMatches = true
					break
				}
			}
		}
		if !groupMatches {
			continue
		}
		for _, member := range group.Members {
			for _, device := range devices {
				if !seen[device] && memberMatchesDevice(member, device) {
					seen[device] = true
					matched = append(matched, device)
				}
			}
		}
	}
	return matched
}

func (s *CardService) devicePhysicalSnapshot(snapshot *resourceview.Snapshot, inv *resourceview.PhysicalInventory, device *biz.DeviceInfo) devicePhysicalSnapshotResult {
	if s == nil || device == nil {
		return devicePhysicalSnapshotResult{}
	}
	if inv != nil {
		for _, group := range inv.Groups {
			if string(group.NodeUID) != device.NodeUid || len(group.Members) == 0 {
				continue
			}
			for _, member := range group.Members {
				if !memberMatchesDevice(member, device) {
					continue
				}
				first := group.Members[0].Identity
				telemetryID, err := resourceview.DeviceID(first.Provider, first.Node, first.DeviceID)
				if err != nil {
					telemetryID = ""
				}
				obs := group.Observation(func(d resourceview.Device) resourceview.DeviceObservation {
					return resourceview.DeviceObservation{
						UtilizationRatio:    d.UtilizationRatio,
						MemoryUsedBytes:     d.MemoryUsedBytes,
						MemoryPhysicalBytes: d.MemoryPhysicalBytes,
						TemperatureCelsius:  d.TemperatureCelsius,
						PowerWatts:          d.PowerWatts,
						MigMemoryUsedBytes:  d.MigMemoryUsedBytes,
						MigMemoryTotalBytes: d.MigMemoryTotalBytes,
					}
				})
				model, _ := group.Model()
				healthy, _ := group.Health()
				return devicePhysicalSnapshotResult{
					telemetryDeviceID:    telemetryID,
					obs:                  obs,
					model:                model,
					healthy:              healthy,
					allocationIncomplete: groupAllocationIncomplete(snapshot, inv, group),
					found:                true,
				}
			}
		}
	}
	// Devices omitted from PhysicalInventory still publish identity-scoped telemetry into ObservationReader.
	if s.obsReader != nil && device.NodeUid != "" {
		observations := s.obsReader.DeviceObservations()
		if len(observations) > 0 {
			providerName := canonicalObservationProvider(device.Provider)
			uid := types.UID(device.NodeUid)
			for _, candidateID := range []string{device.Id, device.AliasId} {
				if candidateID == "" {
					continue
				}
				if obs, ok := observations[resourceview.DeviceIdentity{
					Provider: providerName,
					Node:     device.NodeName,
					NodeUID:  uid,
					DeviceID: candidateID,
				}]; ok {
					var obsModel string
					if obs.ModelState.GetState() == resourceview.Known {
						obsModel = obs.ObservedModel
					}
					var obsHealth *bool
					if obs.HealthState.GetState() == resourceview.Known {
						obsHealth = obs.Healthy
					}
					return devicePhysicalSnapshotResult{
						obs:     obs,
						model:   obsModel,
						healthy: obsHealth,
						found:   true,
					}
				}
			}
		}
	}
	return devicePhysicalSnapshotResult{}
}

func applyMigComputeAllocation(gpu *pb.GPUReply, device *biz.DeviceInfo, res biz.DeviceReservation) {
	if gpu == nil || device == nil || device.Mode != "mig" {
		return
	}
	markUnknown := func() {
		known := false
		gpu.CoreUsed = 0
		gpu.CoreUsedKnown = &known
	}
	spec, verified := nvidia.VerifiedBizMigComputeSlices(device.MigProfiles, device.Count)
	if !verified {
		gpu.CoreTotal = 0
		markUnknown()
		return
	}
	total := spec.TotalSlices
	gpu.MigComputeSlicesTotal = &total
	gpu.CoreTotal = 100
	if !gpu.GetCoreUsedKnown() || res.CoreUnknown || res.MigPlacementConflict {
		markUnknown()
		return
	}
	rat := res.CoreRat
	if rat == nil {
		if res.Slots == 0 {
			rat = big.NewRat(0, 1)
		} else {
			markUnknown()
			return
		}
	}
	slicesRat := new(big.Rat).Mul(rat, big.NewRat(int64(total), 100))
	if !slicesRat.IsInt() || slicesRat.Sign() < 0 || slicesRat.Num().Int64() > int64(total) {
		markUnknown()
		return
	}
	usedSlices := int32(slicesRat.Num().Int64())
	exactPct, _ := rat.Float64()
	gpu.MigComputeSlicesUsed = &usedSlices
	gpu.CoreUsedExact = &exactPct
	gpu.CoreUsed = biz.RoundRatHalfUpInt32(rat)
}

func migProfiles(profiles []biz.MigProfile) []*pb.MigProfile {
	result := make([]*pb.MigProfile, 0, len(profiles))
	for _, profile := range profiles {
		item := &pb.MigProfile{
			Name:       profile.Name,
			MemoryMb:   profile.MemoryMB,
			SliceCount: profile.SliceCount,
			Core:       profile.Core,
			Placements: make([]*pb.MigPlacement, 0, len(profile.Placements)),
		}
		for _, placement := range profile.Placements {
			item.Placements = append(item.Placements, &pb.MigPlacement{Start: placement.Start, Size: placement.Size})
		}
		result = append(result, item)
	}
	return result
}
