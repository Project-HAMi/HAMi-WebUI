package service

import (
	"context"
	"maps"
	"math/big"
	"slices"
	"sort"
	"time"

	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"

	pb "vgpu/api/v1"
	"vgpu/internal/biz"
)

const (
	allocationStateAllocated           = "allocated"
	allocationStateReleased            = "released"
	allocationStateRequestedUnobserved = "requested_unobserved"
	allocationStateUnrequested         = "unrequested"
)

type podCardAlloc struct {
	podUID     string
	nodeUID    string
	nodeName   string
	deviceID   string
	vendor     string
	model      string
	vgpuCount  int32
	memMiB     int64
	memUnknown bool
	cores      int32
	coresRat   *big.Rat
	known      bool
	mig        bool
}

type containerFallback struct {
	vendor         string
	model          string
	deviceCoreRats []*big.Rat
}

func allocCoreRat(a podCardAlloc) *big.Rat {
	if a.coresRat != nil {
		return a.coresRat
	}
	return big.NewRat(int64(a.cores), 1)
}

type podBuildResult struct {
	meta       biz.PodOwnerMeta
	terminal   bool
	summary    *pb.WorkloadPodSummary
	cardAllocs []podCardAlloc
}

// deviceCatalogIndex resolves raw provider aliases (e.g. Hygon HCU-<serial>) and node inventory
// metadata in a single pass over ListAllDevices.
type deviceCatalogIndex struct {
	byNodeKey        map[string]*biz.DeviceInfo
	byAnyKey         map[string]*biz.DeviceInfo
	nodeUIDs         map[string]string
	nodes            map[string]struct{}
	allocatedDevices map[string]struct{}
	loadErr          bool
}

func (s *WorkloadService) buildDeviceCatalogIndex(ctx context.Context) *deviceCatalogIndex {
	idx := &deviceCatalogIndex{
		byNodeKey:        map[string]*biz.DeviceInfo{},
		byAnyKey:         map[string]*biz.DeviceInfo{},
		nodeUIDs:         map[string]string{},
		nodes:            map[string]struct{}{},
		allocatedDevices: map[string]struct{}{},
	}
	if s == nil || s.containers == nil || s.containers.node == nil {
		return idx
	}
	devices, err := s.containers.node.ListAllDevices(ctx)
	if err != nil {
		idx.loadErr = true
		return idx
	}
	for _, d := range devices {
		if d == nil {
			continue
		}
		if d.NodeName != "" && d.NodeUid != "" {
			idx.nodeUIDs[d.NodeName] = d.NodeUid
		}
		if d.NodeUid != "" {
			idx.nodes[d.NodeUid] = struct{}{}
		}
		for _, k := range []string{d.AliasId, d.Id} {
			if k == "" {
				continue
			}
			if d.NodeUid != "" {
				idx.byNodeKey[d.NodeUid+"|"+k] = d
			}
			if _, exists := idx.byAnyKey[k]; !exists {
				idx.byAnyKey[k] = d
			}
		}
	}
	return idx
}

func (idx *deviceCatalogIndex) recordAllocatedDevice(nodeUID, nodeName, deviceID string) {
	if idx == nil || deviceID == "" {
		return
	}
	if idx.allocatedDevices == nil {
		idx.allocatedDevices = map[string]struct{}{}
	}
	if nodeUID != "" {
		idx.allocatedDevices["uid:"+nodeUID+"|"+deviceID] = struct{}{}
	}
	if nodeName != "" {
		idx.allocatedDevices["name:"+nodeName+"|"+deviceID] = struct{}{}
	}
}

func (idx *deviceCatalogIndex) hasAllocatedDevice(nodeUID, nodeName, deviceID string) bool {
	if idx == nil || len(idx.allocatedDevices) == 0 || deviceID == "" {
		return false
	}
	if nodeUID != "" {
		if _, ok := idx.allocatedDevices["uid:"+nodeUID+"|"+deviceID]; ok {
			return true
		}
	}
	if nodeName != "" {
		if _, ok := idx.allocatedDevices["name:"+nodeName+"|"+deviceID]; ok {
			return true
		}
	}
	return false
}

func (idx *deviceCatalogIndex) nodeMightHoldDevice(nodeUID, nodeName, deviceID string) bool {
	if idx == nil || idx.loadErr || deviceID == "" {
		return true
	}
	if idx.hasAllocatedDevice(nodeUID, nodeName, deviceID) {
		return true
	}
	if nodeUID == "" && nodeName != "" {
		nodeUID = idx.nodeUIDs[nodeName]
	}
	if nodeUID == "" {
		return true
	}
	if _, knownNode := idx.nodes[nodeUID]; !knownNode {
		return true
	}
	return idx.lookup(nodeUID, deviceID) != nil
}

func (idx *deviceCatalogIndex) lookup(nodeUID, rawID string) *biz.DeviceInfo {
	if idx == nil || rawID == "" {
		return nil
	}
	if nodeUID != "" {
		return idx.byNodeKey[nodeUID+"|"+rawID]
	}
	return idx.byAnyKey[rawID]
}

func (idx *deviceCatalogIndex) isMIG(nodeUID, rawID string) bool {
	d := idx.lookup(nodeUID, rawID)
	return d != nil && d.Mode == "mig"
}

func (idx *deviceCatalogIndex) resolveDevice(nodeUID, rawID, fallbackVendor, fallbackModel string) (deviceID, vendor, model string) {
	deviceID, vendor, model = rawID, fallbackVendor, fallbackModel
	if d := idx.lookup(nodeUID, rawID); d != nil {
		if d.Id != "" {
			deviceID = d.Id
		}
		if d.Provider != "" {
			vendor = d.Provider
		}
		if d.Type != "" {
			model = d.Type
		}
	}
	return deviceID, vendor, model
}

// cardKey identifies a physical device on one node; IDs may repeat across nodes.
func cardKey(nodeUID, nodeName, deviceID string) string {
	if nodeUID == "" {
		nodeUID = nodeName
	}
	return nodeUID + "|" + deviceID
}

func emptyAllocatedTotals() *pb.WorkloadAllocatedTotals {
	return &pb.WorkloadAllocatedTotals{
		CoresKnown:     true,
		HasUnconfirmed: proto.Bool(false),
	}
}

func isPodStatusAbnormal(status string) bool {
	switch status {
	case biz.ContainerStatusFailed, biz.ContainerStatusError, biz.ContainerStatusNotReady, biz.ContainerStatusUnknown:
		return true
	default:
		return false
	}
}

func abnormalStatusPriority(status string) int {
	switch status {
	case biz.ContainerStatusFailed:
		return 0
	case biz.ContainerStatusError:
		return 1
	case biz.ContainerStatusNotReady:
		return 2
	case biz.ContainerStatusUnknown:
		return 3
	default:
		return 4
	}
}

func bizRequestToProto(req *biz.SchedulingContainerRequest) *pb.SchedulingContainerRequest {
	if req == nil || len(req.Resources) == 0 {
		return nil
	}
	out := &pb.SchedulingContainerRequest{
		Container:     req.Container,
		ContainerKind: req.ContainerKind,
		Resources:     make([]*pb.SchedulingResource, 0, len(req.Resources)),
	}
	for _, r := range req.Resources {
		out.Resources = append(out.Resources, &pb.SchedulingResource{
			Name: r.Name, Value: r.Value, Unit: r.Unit, Kind: r.Kind, Vendor: r.Vendor,
		})
	}
	return out
}

// buildPodResult constructs one authoritative Pod summary with spec-complete containers,
// unified effective phase-peak allocations, and complete 9-step Pod health.
func buildPodResult(
	podUID string,
	meta biz.PodOwnerMeta,
	rows []*pb.ContainerReply,
	devIndex *deviceCatalogIndex,
) *podBuildResult {
	var (
		allocByName = make(map[string]*pb.ContainerReply, len(rows))
		reqByName   = make(map[string]*pb.ContainerReply, len(rows))
		schedPod    *pb.SchedulingPod
		nodeName    = meta.NodeName
		nodeUID     = meta.ConfirmedNodeUID
		podName     = meta.Name
		namespace   = meta.Namespace
	)
	for _, r := range rows {
		if r == nil {
			continue
		}
		if podName == "" {
			podName = r.AppName
		}
		if namespace == "" {
			namespace = r.Namespace
		}
		if !meta.AllocationUnconfirmed && nodeUID == "" && r.NodeUid != "" && r.NodeName == nodeName {
			nodeUID = r.NodeUid
		}
		if schedPod == nil && r.Scheduling != nil {
			schedPod = r.Scheduling
		}
		if !r.Pending && (len(r.Devices) > 0 || len(r.DeviceIds) > 0 || r.AllocatedDevices > 0) {
			allocByName[r.Name] = r
		}
		if r.Request != nil {
			reqByName[r.Name] = r
		}
	}
	if !meta.AllocationUnconfirmed && nodeUID == "" && nodeName != "" && devIndex != nil {
		nodeUID = devIndex.nodeUIDs[nodeName]
	}

	phase := corev1.PodPhase(meta.Phase)
	terminal := isTerminalPodPhase(meta.Phase)
	pending := !terminal && nodeName == ""
	allowAllocations := !terminal && !pending && !meta.AllocationUnconfirmed

	containers := make([]*pb.WorkloadPodContainer, 0, len(meta.Containers))
	fallbacks := make(map[string]containerFallback, len(meta.Containers))
	for _, specCtr := range meta.Containers {
		devices := meta.ContainerAllocations[specCtr.Name]
		allocRow := allocByName[specCtr.Name]
		if meta.ContainerAllocations != nil && len(devices) == 0 {
			// The current Pod revision no longer has this row's allocation.
			allocRow = nil
		}
		ctr, fb := buildPodContainerFromSpec(
			specCtr,
			terminal,
			allowAllocations,
			meta.InitUsageReleased,
			nodeUID,
			meta.UnconfirmedDevices,
			allocRow,
			devices,
			reqByName[specCtr.Name],
			devIndex,
		)
		containers = append(containers, ctr)
		if fb.vendor != "" || fb.model != "" || len(fb.deviceCoreRats) > 0 {
			fallbacks[specCtr.Name] = fb
		}
	}

	podStatus, podDetail, repContainer := evaluatePodHealth(meta, phase, pending, containers)
	var cardAllocs []podCardAlloc
	if allowAllocations {
		cardAllocs = effectivePodCardAllocations(podUID, nodeUID, nodeName, containers, fallbacks, meta.UnconfirmedDevices, devIndex)
	}

	createTime := ""
	if !meta.CreatedAt.IsZero() {
		createTime = meta.CreatedAt.Format(time.RFC3339)
	}

	summary := &pb.WorkloadPodSummary{
		PodUid:                  podUID,
		Name:                    podName,
		Namespace:               namespace,
		NodeName:                nodeName,
		NodeUid:                 nodeUID,
		Ready:                   !terminal && meta.HasReady && meta.PodReady,
		Pending:                 pending,
		Status:                  podStatus,
		StatusDetail:            podDetail,
		RepresentativeContainer: repContainer,
		CreateTime:              createTime,
		Scheduling:              schedPod,
		Containers:              containers,
	}

	res := &podBuildResult{
		meta:       meta,
		terminal:   terminal,
		summary:    summary,
		cardAllocs: cardAllocs,
	}
	summary.Allocated = totalsFromCardAllocs(cardAllocs, podHasUnconfirmedAllocation(res))
	return res
}

func buildPodContainerFromSpec(
	specCtr biz.PodContainerSummary,
	terminal bool,
	allowAllocations bool,
	initReleased bool,
	nodeUID string,
	unconfirmedDevices map[string]bool,
	allocRow *pb.ContainerReply,
	devices biz.ContainerDevices,
	reqRow *pb.ContainerReply,
	devIndex *deviceCatalogIndex,
) (*pb.WorkloadPodContainer, containerFallback) {
	ctr := &pb.WorkloadPodContainer{
		Name:         specCtr.Name,
		Kind:         specCtr.Kind,
		Image:        specCtr.Image,
		Status:       normalizedContainerStatus(specCtr.Status),
		StatusDetail: containerStatusDetailReply(specCtr.StatusDetail),
	}
	if specCtr.Request != nil {
		ctr.Request = bizRequestToProto(specCtr.Request)
	} else if reqRow != nil {
		ctr.Request = reqRow.Request
	}

	var fb containerFallback
	if allowAllocations && (specCtr.Kind != "init" || !initReleased) {
		if len(devices) > 0 {
			fb = attachAllocatedFromBizDevices(ctr, devices, nodeUID, unconfirmedDevices, devIndex)
		} else if allocRow != nil && specCtr.Kind == "regular" {
			fb = attachAllocatedFromRow(ctr, allocRow, nodeUID, unconfirmedDevices, devIndex)
		}
	}

	switch {
	case len(ctr.Devices) > 0:
		ctr.AllocationState = allocationStateAllocated
		ctr.DetailSupported = ctr.Kind == "regular" && allocRow != nil
	case terminal || (ctr.Kind == "init" && initReleased):
		if specCtr.RequestedGPU || ctr.Request != nil || len(devices) > 0 || allocRow != nil {
			ctr.AllocationState = allocationStateReleased
		} else {
			ctr.AllocationState = allocationStateUnrequested
		}
	case specCtr.RequestedGPU || ctr.Request != nil:
		ctr.AllocationState = allocationStateRequestedUnobserved
	default:
		ctr.AllocationState = allocationStateUnrequested
	}
	return ctr, fb
}

func isDeviceUnconfirmed(unconfirmed map[string]bool, rawID, canonicalID string) bool {
	if len(unconfirmed) == 0 {
		return false
	}
	return unconfirmed[rawID] || (canonicalID != "" && unconfirmed[canonicalID])
}

func setContainerAllocations(ctr *pb.WorkloadPodContainer, devs []*pb.ContainerDevice, mem, cores int32, coresKnown bool) {
	ctr.Devices = devs
	ctr.AllocatedMem = mem
	ctr.AllocatedCores = cores
	ctr.AllocatedCoresKnown = proto.Bool(coresKnown)
}

func attachAllocatedFromRow(ctr *pb.WorkloadPodContainer, row *pb.ContainerReply, nodeUID string, unconfirmed map[string]bool, devIndex *deviceCatalogIndex) containerFallback {
	if len(row.Devices) == 0 {
		return containerFallback{}
	}
	var mem, cores int32
	coresKnown := true
	vendors := make([]string, 0, len(row.Devices))
	devs := make([]*pb.ContainerDevice, 0, len(row.Devices))
	for _, cd := range row.Devices {
		if cd == nil || cd.Id == "" {
			continue
		}
		cid, vendor, model := devIndex.resolveDevice(nodeUID, cd.Id, row.Vendor, cd.Type)
		if isDeviceUnconfirmed(unconfirmed, cd.Id, cid) {
			continue
		}
		isMig := cd.AllocationShape == biz.SplitShapeMig || devIndex.isMIG(nodeUID, cd.Id)
		known := cd.AllocatedCoresKnown == nil || *cd.AllocatedCoresKnown
		if isMig && (cd.MigComputeSlices == nil || cd.MigTotalComputeSlices == nil || *cd.MigTotalComputeSlices <= 0) {
			known = false
		}
		if known {
			cores += cd.AllocatedCores
		} else {
			coresKnown = false
		}
		mem += cd.AllocatedMem
		vendors = append(vendors, vendor)
		cp := proto.Clone(cd).(*pb.ContainerDevice)
		cp.Id = cid
		if model != "" {
			cp.Type = model
		}
		cp.AllocatedCoresKnown = proto.Bool(known)
		devs = append(devs, cp)
	}
	if len(devs) == 0 {
		return containerFallback{}
	}
	setContainerAllocations(ctr, devs, mem, cores, coresKnown)
	vendor := sharedVendor(vendors)
	if vendor == "" {
		vendor = row.Vendor
	}
	model := devs[len(devs)-1].Type
	if model == "" {
		model = row.Type
	}
	return containerFallback{vendor: vendor, model: model}
}

func attachAllocatedFromBizDevices(ctr *pb.WorkloadPodContainer, bizDevs biz.ContainerDevices, nodeUID string, unconfirmed map[string]bool, devIndex *deviceCatalogIndex) containerFallback {
	var mem int32
	coresKnown := true
	coresRat := new(big.Rat)
	vendors := make([]string, 0, len(bizDevs))
	selected := make(biz.ContainerDevices, 0, len(bizDevs))
	deviceCoreRats := make([]*big.Rat, 0, len(bizDevs))
	for _, d := range bizDevs {
		if d.UUID == "" {
			continue
		}
		cid, vendor, model := devIndex.resolveDevice(nodeUID, d.UUID, d.Vendor, d.Type)
		if isDeviceUnconfirmed(unconfirmed, d.UUID, cid) {
			continue
		}
		isMig := d.Shape == biz.SplitShapeMig || devIndex.isMIG(nodeUID, d.UUID)
		migVerified := d.MigComputeSlices > 0 && d.MigTotalComputeSlices > 0
		known := !d.CoreAllocationUnknown && (!isMig || migVerified)
		var devRat *big.Rat
		if known {
			devRat = biz.ExactDeviceCoreRat(d)
			coresRat.Add(coresRat, devRat)
		} else {
			coresKnown = false
			d.CoreAllocationUnknown = true
		}
		mem += d.Usedmem
		vendors = append(vendors, vendor)
		d.UUID, d.Type = cid, model
		selected = append(selected, d)
		deviceCoreRats = append(deviceCoreRats, devRat)
	}
	if len(selected) == 0 {
		return containerFallback{}
	}
	setContainerAllocations(ctr, containerDevices(selected, nil), mem, biz.RoundRatHalfUpInt32(coresRat), coresKnown)
	return containerFallback{
		vendor:         sharedVendor(vendors),
		model:          selected[len(selected)-1].Type,
		deviceCoreRats: deviceCoreRats,
	}
}

// evaluatePodHealth implements the Pod health contract over ALL declared
// containers (init, sidecar, regular — both GPU and CPU), aligned with classifyContainerStatus.
func evaluatePodHealth(
	meta biz.PodOwnerMeta,
	phase corev1.PodPhase,
	pending bool,
	containers []*pb.WorkloadPodContainer,
) (status string, detail *pb.ContainerStatusDetail, repContainer string) {
	if phase == corev1.PodUnknown || meta.PodReason == "NodeLost" ||
		(meta.PodReadyStatus == string(corev1.ConditionUnknown) && meta.PodReadyReason == "NodeStatusUnknown") {
		return biz.ContainerStatusUnknown, podContextDetail(meta), ""
	}
	if meta.Deleting {
		return biz.ContainerStatusTerminating, podContextDetail(meta), ""
	}
	if phase == corev1.PodSucceeded {
		return biz.ContainerStatusClosed, podContextDetail(meta), ""
	}
	if phase == corev1.PodFailed {
		var failedCtr *pb.WorkloadPodContainer
		for _, c := range containers {
			if c.Status == biz.ContainerStatusFailed || c.Status == biz.ContainerStatusError {
				if failedCtr == nil || c.Name < failedCtr.Name {
					failedCtr = c
				}
			}
		}
		if failedCtr != nil {
			return biz.ContainerStatusFailed, failedCtr.StatusDetail, failedCtr.Name
		}
		return biz.ContainerStatusFailed, podContextDetail(meta), ""
	}

	// Step 5: Any abnormal container (including CPU sidecars and CPU initContainers) fails the Pod.
	// Ordinary init containers do not define readiness probes, so not_ready applies to regular/sidecar only.
	var worstAbnormal *pb.WorkloadPodContainer
	for _, c := range containers {
		if !isPodStatusAbnormal(c.Status) || (c.Status == biz.ContainerStatusNotReady && c.Kind != "regular" && c.Kind != "sidecar") {
			continue
		}
		if worstAbnormal == nil ||
			abnormalStatusPriority(c.Status) < abnormalStatusPriority(worstAbnormal.Status) ||
			(abnormalStatusPriority(c.Status) == abnormalStatusPriority(worstAbnormal.Status) && c.Name < worstAbnormal.Name) {
			worstAbnormal = c
		}
	}
	if worstAbnormal != nil {
		return worstAbnormal.Status, worstAbnormal.StatusDetail, worstAbnormal.Name
	}

	// Step 6: Unscheduled Pending Pod.
	if pending {
		var rep string
		for _, c := range containers {
			if c.Request != nil {
				rep = c.Name
				break
			}
		}
		if rep == "" && len(containers) > 0 {
			rep = containers[0].Name
		}
		return workloadStatusPending, podContextDetail(meta), rep
	}

	// Step 7: Any container still waiting (e.g. ContainerCreating or PodInitializing).
	for _, c := range containers {
		if c.Status == biz.ContainerStatusWaiting {
			return biz.ContainerStatusWaiting, c.StatusDetail, c.Name
		}
	}

	// Step 8: Running with all containers healthy. Preserve Pod-level Ready!=True context
	// for tooltips without demoting healthy containers to abnormal, matching classifyContainerStatus.
	if phase == corev1.PodRunning {
		if meta.HasReady && !meta.PodReady {
			return biz.ContainerStatusSuccess, podContextDetail(meta), ""
		}
		return biz.ContainerStatusSuccess, nil, ""
	}
	return biz.ContainerStatusUnknown, podContextDetail(meta), ""
}

func podContextDetail(meta biz.PodOwnerMeta) *pb.ContainerStatusDetail {
	if meta.Phase == "" && meta.PodReason == "" && meta.PodReadyStatus == "" {
		return nil
	}
	return &pb.ContainerStatusDetail{
		PodPhase:        meta.Phase,
		PodReason:       meta.PodReason,
		PodMessage:      meta.PodMessage,
		PodReady:        meta.PodReadyStatus,
		PodReadyReason:  meta.PodReadyReason,
		PodReadyMessage: meta.PodReadyMessage,
	}
}

// effectivePodCardAllocations computes per-(Pod, CanonicalCard) effective phase-peak
// reservations matching podfacts.EffectiveOccupancies (HAMi v2.11 semantics).
// Pod summaries, Workload summaries, and Card summaries all consume this single output.
func effectivePodCardAllocations(
	podUID, nodeUID, nodeName string,
	containers []*pb.WorkloadPodContainer,
	fallbacks map[string]containerFallback,
	unconfirmed map[string]bool,
	devIndex *deviceCatalogIndex,
) []podCardAlloc {
	type initEntry struct {
		sidecar  bool
		vgpu     int32
		mem      int64
		coresRat *big.Rat
	}
	type cardAccum struct {
		base       podCardAlloc
		inits      []initEntry
		appVgpu    int32
		appMem     int64
		appCoreRat *big.Rat
		known      bool
		mig        bool
		memUnknown bool
	}
	byCard := map[string]*cardAccum{}
	order := []string{}

	for _, c := range containers {
		if len(c.Devices) == 0 {
			continue
		}
		fb := fallbacks[c.Name]
		perCard := map[string]*podCardAlloc{}
		cardOrder := []string{}
		for idx, cd := range c.Devices {
			if cd == nil || cd.Id == "" || isDeviceUnconfirmed(unconfirmed, cd.Id, cd.Id) {
				continue
			}
			ck := cardKey(nodeUID, nodeName, cd.Id)
			cur := perCard[ck]
			if cur == nil {
				_, vendor, model := devIndex.resolveDevice(nodeUID, cd.Id, fb.vendor, cd.Type)
				if model == "" {
					model = fb.model
				}
				cur = &podCardAlloc{
					podUID: podUID, nodeUID: nodeUID, nodeName: nodeName,
					deviceID: cd.Id, vendor: vendor, model: model, coresRat: new(big.Rat), known: true,
				}
				perCard[ck] = cur
				cardOrder = append(cardOrder, ck)
			}
			cur.vgpuCount++
			cur.memMiB += int64(cd.AllocatedMem)
			if cd.AllocationShape == biz.SplitShapeWhole && cd.AllocatedMem == 0 {
				cur.memUnknown = true
			}
			isMig := cd.AllocationShape == biz.SplitShapeMig || devIndex.isMIG(nodeUID, cd.Id)
			if isMig {
				cur.mig = true
			}
			if cd.AllocatedCoresKnown == nil || *cd.AllocatedCoresKnown {
				var devRat *big.Rat
				if idx < len(fb.deviceCoreRats) && fb.deviceCoreRats[idx] != nil {
					devRat = fb.deviceCoreRats[idx]
				} else if cd.MigComputeSlices != nil && cd.MigTotalComputeSlices != nil && *cd.MigTotalComputeSlices > 0 {
					devRat = big.NewRat(100*int64(*cd.MigComputeSlices), int64(*cd.MigTotalComputeSlices))
				} else if !isMig {
					devRat = big.NewRat(int64(cd.AllocatedCores), 1)
				}
				if devRat != nil {
					cur.coresRat.Add(cur.coresRat, devRat)
				} else {
					cur.known = false
				}
			} else {
				cur.known = false
			}
		}
		for _, ck := range cardOrder {
			cur := perCard[ck]
			acc := byCard[ck]
			if acc == nil {
				acc = &cardAccum{base: *cur, appCoreRat: new(big.Rat), known: true}
				acc.base.coresRat = nil
				byCard[ck] = acc
				order = append(order, ck)
			}
			acc.known = acc.known && cur.known
			acc.mig = acc.mig || cur.mig
			acc.memUnknown = acc.memUnknown || cur.memUnknown
			switch c.Kind {
			case "init", "sidecar":
				acc.inits = append(acc.inits, initEntry{
					sidecar:  c.Kind == "sidecar",
					vgpu:     cur.vgpuCount,
					mem:      cur.memMiB,
					coresRat: cur.coresRat,
				})
			default:
				acc.appVgpu += cur.vgpuCount
				acc.appMem += cur.memMiB
				acc.appCoreRat.Add(acc.appCoreRat, cur.coresRat)
			}
		}
	}

	out := make([]podCardAlloc, 0, len(order))
	for _, ck := range order {
		acc := byCard[ck]
		// containers are already in Pod.Spec.InitContainers declaration order.
		var scVgpu, peakVgpu int32
		var scMem, peakMem int64
		scCoreRat := new(big.Rat)
		peakCoreRat := new(big.Rat)
		for _, e := range acc.inits {
			if e.sidecar {
				scVgpu += e.vgpu
				scMem += e.mem
				if e.coresRat != nil {
					scCoreRat.Add(scCoreRat, e.coresRat)
				}
				peakVgpu = max(peakVgpu, scVgpu)
				peakMem = max(peakMem, scMem)
				if scCoreRat.Cmp(peakCoreRat) > 0 {
					peakCoreRat.Set(scCoreRat)
				}
			} else {
				peakVgpu = max(peakVgpu, scVgpu+e.vgpu)
				peakMem = max(peakMem, scMem+e.mem)
				cand := new(big.Rat).Set(scCoreRat)
				if e.coresRat != nil {
					cand.Add(cand, e.coresRat)
				}
				if cand.Cmp(peakCoreRat) > 0 {
					peakCoreRat.Set(cand)
				}
			}
		}
		peakVgpu = max(peakVgpu, scVgpu+acc.appVgpu)
		peakMem = max(peakMem, scMem+acc.appMem)
		finalCand := new(big.Rat).Add(scCoreRat, acc.appCoreRat)
		if finalCand.Cmp(peakCoreRat) > 0 {
			peakCoreRat.Set(finalCand)
		}
		res := acc.base
		res.vgpuCount = peakVgpu
		res.memMiB = peakMem
		res.coresRat = peakCoreRat
		res.cores = biz.RoundRatHalfUpInt32(peakCoreRat)
		res.known = acc.known
		res.mig = acc.mig
		res.memUnknown = acc.memUnknown
		out = append(out, res)
	}
	return out
}

func totalsFromCardAllocs(allocs []podCardAlloc, hasUnconfirmed bool) *pb.WorkloadAllocatedTotals {
	totals := emptyAllocatedTotals()
	totals.HasUnconfirmed = proto.Bool(hasUnconfirmed)
	if len(allocs) == 0 {
		return totals
	}
	cards := make(map[string]struct{}, len(allocs))
	coresRat := new(big.Rat)
	hasCountedCore := false
	for _, a := range allocs {
		totals.HasAllocation = true
		cards[cardKey(a.nodeUID, a.nodeName, a.deviceID)] = struct{}{}
		totals.VgpuCount += a.vgpuCount
		totals.MemoryMib += a.memMiB
		if a.mig && !a.known {
			continue
		}
		hasCountedCore = true
		if a.known {
			coresRat.Add(coresRat, allocCoreRat(a))
		} else {
			totals.CoresKnown = false
		}
	}
	totals.CardCount = int32(len(cards))
	if !hasCountedCore {
		totals.CoresKnown = false
	} else if totals.CoresKnown {
		c := biz.RoundRatHalfUpInt32(coresRat)
		totals.ComputeCores = &c
	}
	return totals
}

// selectEffectivePods excludes terminated Pods from long-lived controllers and selects active
// Pods (or the newest terminated Pod per completion/replica slot) for batch workloads.
func selectEffectivePods(ownerKind string, pods []*podBuildResult) []*podBuildResult {
	if len(pods) == 0 {
		return nil
	}
	active := make([]*podBuildResult, 0, len(pods))
	terminated := make([]*podBuildResult, 0)
	for _, p := range pods {
		if p.terminal {
			terminated = append(terminated, p)
		} else {
			active = append(active, p)
		}
	}
	if isLongLivedController(ownerKind) {
		return active
	}
	if len(active) > 0 {
		return active
	}
	bestBySlot := make(map[string]*podBuildResult, len(terminated))
	for _, p := range terminated {
		slot := batchSlotKey(p.meta)
		prev := bestBySlot[slot]
		if prev == nil || podNewerThan(p, prev) {
			bestBySlot[slot] = p
		}
	}
	out := make([]*podBuildResult, 0, len(bestBySlot))
	for _, slot := range slices.Sorted(maps.Keys(bestBySlot)) {
		out = append(out, bestBySlot[slot])
	}
	return out
}

func batchSlotKey(meta biz.PodOwnerMeta) string {
	if meta.CompletionIndex != "" {
		if meta.Owner != nil && meta.Owner.UID != "" {
			return "idx:" + meta.Owner.UID + "/" + meta.CompletionIndex
		}
		return "idx:" + meta.CompletionIndex
	}
	if meta.Role != "" || meta.ReplicaIndex != "" {
		return "role:" + meta.Role + "/" + meta.ReplicaIndex
	}
	return ""
}

func podNewerThan(a, b *podBuildResult) bool {
	if !a.meta.CreatedAt.Equal(b.meta.CreatedAt) {
		return a.meta.CreatedAt.After(b.meta.CreatedAt)
	}
	return a.summary.PodUid > b.summary.PodUid
}

func podHasActiveNonReleasedGPU(p *podBuildResult) bool {
	if p == nil || p.terminal || p.summary.Pending || p.summary.NodeName == "" {
		return false
	}
	for _, spec := range p.meta.Containers {
		if spec.Kind == "init" && p.meta.InitUsageReleased {
			continue
		}
		if spec.RequestedGPU || spec.Request != nil || len(p.meta.ContainerAllocations[spec.Name]) > 0 {
			return true
		}
	}
	for _, c := range p.summary.Containers {
		if c.Kind == "init" && p.meta.InitUsageReleased {
			continue
		}
		if c.AllocationState == allocationStateRequestedUnobserved || c.Request != nil || len(c.Devices) > 0 {
			return true
		}
	}
	if len(p.cardAllocs) > 0 {
		return true
	}
	return p.meta.HAMiAssigned && (len(p.meta.Containers) == 0 || !p.meta.InitUsageReleased)
}

func podHasUnconfirmedAllocation(p *podBuildResult) bool {
	if p == nil || p.terminal || p.summary.Pending || p.summary.NodeName == "" {
		return false
	}
	for _, c := range p.summary.Containers {
		if c.Kind == "init" && p.meta.InitUsageReleased {
			continue
		}
		if c.AllocationState == allocationStateRequestedUnobserved {
			return true
		}
	}
	return (p.meta.AllocationUnconfirmed || len(p.meta.UnconfirmedDevices) > 0) && podHasActiveNonReleasedGPU(p)
}

func podHasUnconfirmedDevice(p *podBuildResult, targetDeviceID, targetNodeUID string, devIndex *deviceCatalogIndex) bool {
	if p == nil || targetDeviceID == "" || len(p.meta.UnconfirmedDevices) == 0 {
		return false
	}
	if p.meta.UnconfirmedDevices[targetDeviceID] {
		return true
	}
	if devIndex == nil {
		return false
	}
	nodeUID := targetNodeUID
	if nodeUID == "" {
		nodeUID = p.summary.NodeUid
	}
	if nodeUID == "" {
		nodeUID = devIndex.nodeUIDs[p.summary.NodeName]
	}
	for rawID := range p.meta.UnconfirmedDevices {
		if rawID == "" {
			continue
		}
		if cid, _, _ := devIndex.resolveDevice(nodeUID, rawID, "", ""); cid == targetDeviceID {
			return true
		}
	}
	return false
}

// podHasUnlocalizedUnconfirmedAllocation reports whether a bound, active Pod has an
// unconfirmed GPU allocation gap that cannot be narrowed to explicit device IDs
// (and therefore could occupy any accelerator on its assigned node).
func podHasUnlocalizedUnconfirmedAllocation(p *podBuildResult) bool {
	if p == nil || p.terminal || p.summary.Pending || p.summary.NodeName == "" {
		return false
	}
	if p.meta.AllocationUnconfirmed && podHasActiveNonReleasedGPU(p) {
		return true
	}
	hasLocalizedUnconfirmed := len(p.meta.UnconfirmedDevices) > 0
	for _, c := range p.summary.Containers {
		if c.Kind == "init" && p.meta.InitUsageReleased {
			continue
		}
		if c.AllocationState != allocationStateRequestedUnobserved {
			continue
		}
		rawDevs := p.meta.ContainerAllocations[c.Name]
		if len(rawDevs) == 0 {
			if !hasLocalizedUnconfirmed {
				return true
			}
			continue
		}
		for _, d := range rawDevs {
			if d.UUID == "" {
				return true
			}
		}
	}
	return false
}

func podHasScopedUnconfirmedAllocation(p *podBuildResult, f groupFilters, devIndex *deviceCatalogIndex) bool {
	if p == nil || p.terminal || p.summary.Pending || p.summary.NodeName == "" {
		return false
	}
	if !f.matchesNode(p.summary.NodeName, p.summary.NodeUid) {
		return false
	}
	if podHasUnconfirmedDevice(p, f.deviceID, f.nodeUID, devIndex) {
		return true
	}
	if podHasUnlocalizedUnconfirmedAllocation(p) {
		if f.nodeName != "" || f.nodeUID != "" || devIndex.nodeMightHoldDevice(p.summary.NodeUid, p.summary.NodeName, f.deviceID) {
			return true
		}
	}
	nodeUID := p.summary.NodeUid
	if nodeUID == "" && devIndex != nil {
		nodeUID = devIndex.nodeUIDs[p.summary.NodeName]
	}
	for _, c := range p.summary.Containers {
		if c.Kind == "init" && p.meta.InitUsageReleased {
			continue
		}
		if c.AllocationState != allocationStateRequestedUnobserved {
			continue
		}
		for _, d := range p.meta.ContainerAllocations[c.Name] {
			if d.UUID == "" {
				continue
			}
			cid := d.UUID
			if devIndex != nil {
				cid, _, _ = devIndex.resolveDevice(nodeUID, d.UUID, d.Vendor, d.Type)
			}
			if cid == f.deviceID || d.UUID == f.deviceID {
				return true
			}
		}
	}
	return false
}

func sameCardNode(acc *pb.WorkloadCardSummary, p *podBuildResult) bool {
	if acc.NodeUid != "" && p.summary.NodeUid != "" {
		return acc.NodeUid == p.summary.NodeUid
	}
	return acc.NodeName != "" && p.summary.NodeName != "" && acc.NodeName == p.summary.NodeName
}

func podHasUnconfirmedCard(p *podBuildResult, acc *pb.WorkloadCardSummary, devIndex *deviceCatalogIndex) bool {
	return podHasUnconfirmedDevice(p, acc.DeviceId, acc.NodeUid, devIndex)
}

// buildWorkloadCards aggregates canonical per-card reservations for target, exact
// cluster-wide card_memory_mib, and distinct external workload co-tenancy counts.
func buildWorkloadCards(target *workloadGroupAccum, groups []*workloadGroupAccum, devIndex *deviceCatalogIndex) []*pb.WorkloadCardSummary {
	type cardAcc struct {
		summary              *pb.WorkloadCardSummary
		pods                 map[string]struct{}
		otherGroupsByNS      map[string]map[string]struct{}
		unresolvedExternalNS map[string]struct{}
		allocIncomplete      bool
		memUnknown           bool
		ownerIncomplete      bool
	}
	catalogIncomplete := devIndex != nil && devIndex.loadErr
	byKey := map[string]*cardAcc{}
	for _, p := range target.effectivePods {
		for _, a := range p.cardAllocs {
			key := cardKey(a.nodeUID, a.nodeName, a.deviceID)
			acc := byKey[key]
			if acc == nil {
				acc = &cardAcc{
					summary: &pb.WorkloadCardSummary{
						DeviceId: a.deviceID, NodeUid: a.nodeUID, NodeName: a.nodeName,
						Vendor: a.vendor, Model: a.model,
					},
					pods:                 map[string]struct{}{},
					otherGroupsByNS:      map[string]map[string]struct{}{},
					unresolvedExternalNS: map[string]struct{}{},
					allocIncomplete:      catalogIncomplete,
				}
				if d := devIndex.lookup(a.nodeUID, a.deviceID); d != nil {
					if d.Provider != "" {
						acc.summary.Vendor = d.Provider
					}
					if d.Type != "" {
						acc.summary.Model = d.Type
					}
					acc.summary.Mode = d.Mode
					acc.summary.MemoryTotalMib = int64(d.Devmem)
				}
				byKey[key] = acc
			}
			acc.summary.MemoryMib += a.memMiB
			acc.pods[a.podUID] = struct{}{}
		}
	}
	if len(byKey) == 0 {
		return []*pb.WorkloadCardSummary{}
	}

	for _, g := range groups {
		for _, p := range g.effectivePods {
			if !p.terminal && !p.summary.Pending && p.summary.NodeName != "" {
				if podHasUnlocalizedUnconfirmedAllocation(p) {
					for _, acc := range byKey {
						if sameCardNode(acc.summary, p) {
							acc.allocIncomplete = true
						}
					}
				} else if len(p.meta.UnconfirmedDevices) > 0 {
					for _, acc := range byKey {
						if sameCardNode(acc.summary, p) && podHasUnconfirmedCard(p, acc.summary, devIndex) {
							acc.allocIncomplete = true
						}
					}
				}
			}
			for _, a := range p.cardAllocs {
				acc := byKey[cardKey(a.nodeUID, a.nodeName, a.deviceID)]
				if acc == nil {
					continue
				}
				acc.summary.CardMemoryMib += a.memMiB
				if a.memUnknown {
					acc.memUnknown = true
				}
				if g.key == target.key {
					continue
				}
				crossNS := g.namespace != "" && target.namespace != "" && g.namespace != target.namespace
				if g.resolutionNote != "" || (!crossNS && target.resolutionNote != "") {
					acc.ownerIncomplete = true
					if crossNS {
						acc.unresolvedExternalNS[g.namespace] = struct{}{}
					} else if target.resolutionNote == "" && g.resolutionNote == "ray_lookup_off" && target.owner.GetKind() != "RayService" && target.owner.GetKind() != "RayJob" {
						// A RayCluster stopped at ray_lookup_off can climb to a RayService or RayJob,
						// so when target is already resolved to a different kind, this peer is
						// provably external (>= 1 per namespace, never double-counted with resolved peers).
						acc.unresolvedExternalNS[g.namespace] = struct{}{}
					}
				} else {
					if acc.otherGroupsByNS[g.namespace] == nil {
						acc.otherGroupsByNS[g.namespace] = map[string]struct{}{}
					}
					acc.otherGroupsByNS[g.namespace][g.key] = struct{}{}
				}
			}
		}
	}

	out := make([]*pb.WorkloadCardSummary, 0, len(byKey))
	for _, acc := range byKey {
		acc.summary.PodUids = slices.Sorted(maps.Keys(acc.pods))
		acc.summary.CardMemoryComplete = proto.Bool(!acc.allocIncomplete && !acc.memUnknown)
		if acc.summary.DeviceId != "" && (acc.summary.NodeUid != "" || acc.summary.NodeName != "") {
			otherCount := 0
			for _, groupSet := range acc.otherGroupsByNS {
				otherCount += len(groupSet)
			}
			for ns := range acc.unresolvedExternalNS {
				if len(acc.otherGroupsByNS[ns]) == 0 {
					otherCount++
				}
			}
			count := int32(otherCount)
			complete := !acc.allocIncomplete && !acc.ownerIncomplete
			acc.summary.OtherWorkloadCount = &count
			acc.summary.OtherWorkloadCountComplete = &complete
		}
		out = append(out, acc.summary)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].NodeName != out[j].NodeName {
			return out[i].NodeName < out[j].NodeName
		}
		return out[i].DeviceId < out[j].DeviceId
	})
	return out
}

func podTotalRestarts(p *pb.WorkloadPodSummary) int32 {
	if p == nil {
		return 0
	}
	var total int32
	for _, c := range p.Containers {
		if c != nil && c.StatusDetail != nil && c.StatusDetail.RestartCount > 0 {
			total += c.StatusDetail.RestartCount
		}
	}
	return total
}

func podSummaryLess(a, b *pb.WorkloadPodSummary) bool {
	if ao, bo := workloadStatusOrder(a.Status), workloadStatusOrder(b.Status); ao != bo {
		return ao < bo
	}
	if a.Status == workloadStatusPending && b.Status == workloadStatusPending && a.CreateTime != b.CreateTime {
		at, _ := time.Parse(time.RFC3339, a.CreateTime)
		bt, _ := time.Parse(time.RFC3339, b.CreateTime)
		if !at.Equal(bt) {
			return at.Before(bt)
		}
	}
	if a.Status == biz.ContainerStatusSuccess && b.Status == biz.ContainerStatusSuccess {
		if ar, br := podTotalRestarts(a), podTotalRestarts(b); ar != br {
			return ar > br
		}
	}
	if a.Namespace != b.Namespace {
		return a.Namespace < b.Namespace
	}
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	return a.PodUid < b.PodUid
}
