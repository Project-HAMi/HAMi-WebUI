package service

import (
	"context"
	"slices"
	"sort"
	"strings"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"k8s.io/apimachinery/pkg/types"

	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/provider/metax"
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
		nodeName := strings.Trim(filters.NodeName, " ")
		if nodeName != "" && nodeName != device.NodeName {
			continue
		}
		deviceType := strings.Trim(filters.Type, " ")
		if deviceType != "" && deviceType != device.Type {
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
			Type:         device.Type,
			VgpuTotal:    device.Count,
			CoreTotal:    device.EffectiveCoreTotal(),
			MemoryTotal:  device.Devmem,
			NodeUid:      device.NodeUid,
			Health:       device.Health,
			Mode:         device.Mode,
			Unconfigured: device.Unconfigured,
			Vendor:       device.Provider,
			MigProfiles:  migProfiles(device.MigProfiles),
		}
		if device.RegistrationID != "" && device.RegistrationID != device.Id {
			regID := device.RegistrationID
			gpu.RegistrationId = &regID
		}

		reservation, complete, hasInit, err := lookup.resolve(ctx, device, filters.NodeUid != "")
		if err != nil {
			return nil, err
		}
		applyCardReservation(gpu, reservation, complete, hasInit, false)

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
	if len(matched) == 0 {
		return nil, kratoserrors.NotFound("RESOURCE_GPU_NOT_FOUND", "Accelerator device was not found")
	}
	if rejectAmbiguous && len(matched) > 1 {
		return nil, kratoserrors.Conflict("AMBIGUOUS_DEVICE_ID", "Multiple devices match this id; specify node_uid")
	}
	device := matched[0]
	telemetryDeviceID, obs, hasObs := s.devicePhysicalSnapshot(ctx, device)
	reply := &pb.GPUReply{
		Uuid:              device.Id,
		NodeName:          device.NodeName,
		Type:              device.Type,
		VgpuTotal:         device.Count,
		CoreTotal:         device.EffectiveCoreTotal(),
		MemoryTotal:       device.Devmem,
		NodeUid:           device.NodeUid,
		Health:            device.Health,
		Mode:              device.Mode,
		Unconfigured:      device.Unconfigured,
		Vendor:            device.Provider,
		MigProfiles:       migProfiles(device.MigProfiles),
		TelemetryDeviceId: telemetryDeviceID,
	}
	if device.AliasId != "" {
		lookup := newCardReservationLookup(s.pod, devices)
		reservation, complete, hasInit, err := lookup.resolve(ctx, device, true)
		if err != nil {
			return nil, err
		}
		applyCardReservation(reply, reservation, complete, hasInit, true)
	} else {
		coreKnown := false
		var zeroUnknown int32
		reply.CoreUsedKnown = &coreKnown
		reply.CoreUnknownCount = &zeroUnknown
	}
	if device.RegistrationID != "" && device.RegistrationID != device.Id {
		regID := device.RegistrationID
		reply.RegistrationId = &regID
	}
	if hasObs {
		if util, ok := obs.UtilizationRatio.KnownValue(); ok {
			reply.UtilizationRatio = &util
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
	}
	return reply, nil
}

func (s *CardService) devicePhysicalSnapshot(ctx context.Context, device *biz.DeviceInfo) (string, resourceview.DeviceObservation, bool) {
	if s == nil || device == nil {
		return "", resourceview.DeviceObservation{}, false
	}
	if s.source != nil {
		snapshot, err := s.source.Snapshot(ctx)
		if err == nil {
			inv := resourceview.GroupPhysicalDevices(snapshot)
			for _, group := range inv.Groups {
				if string(group.NodeUID) != device.NodeUid || len(group.Members) == 0 {
					continue
				}
				for _, member := range group.Members {
					if member.Identity.Node != device.NodeName || member.Identity.Provider != device.Provider {
						continue
					}
					if member.Identity.DeviceID == device.Id || (device.AliasId != "" && (member.Identity.DeviceID == device.AliasId || slices.Contains(member.BindingAliases, device.AliasId))) {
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
						return telemetryID, obs, true
					}
				}
			}
		}
	}
	// Devices omitted from PhysicalInventory (e.g. Cambricon SMLU or native MetaX)
	// still publish identity-scoped telemetry into ObservationReader.
	if s.obsReader != nil && device.NodeUid != "" {
		observations := s.obsReader.DeviceObservations()
		if len(observations) > 0 {
			providerName := device.Provider
			if providerName == metax.MetaxSGPUDevice {
				providerName = biz.MetaxGPUDevice
			}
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
					return "", obs, true
				}
			}
		}
	}
	return "", resourceview.DeviceObservation{}, false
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
