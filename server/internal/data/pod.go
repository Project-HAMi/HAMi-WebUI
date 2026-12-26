package data

import (
	"context"
	"fmt"
	"maps"
	"math"
	"math/big"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/hygon"
	"vgpu/internal/provider/nvidia"
	"vgpu/internal/provider/registry"
	"vgpu/internal/provider/util"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/log"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

type podRepo struct {
	facts                   *podfacts.Ledger
	factsCatalog            devicecatalog.Source
	data                    *Data
	podLister               listerscorev1.PodLister
	nodeLister              listerscorev1.NodeLister
	pods                    map[k8stypes.UID]*biz.PodInfo
	mutex                   sync.RWMutex
	log                     *log.Helper
	podIndexer              cache.Indexer
	schedulingResourceNames map[corev1.ResourceName]struct{}
	baseSchedulingIndexKeys schedulingIndexQuery
	resolvedScheduling      atomic.Pointer[resolvedSchedulingResources]
	schedulingEvents        *schedulingEventReader
	ascend                  ascend.Decoder
	hygonSelectors          hygon.Selectors
	allocationDialects      []provider.AllocationDialect
	nodeEventGen            map[string]uint64
}

var hygonDeviceTypes = map[string]bool{
	util.HygonGPUDevice: true,
	util.HygonHCUDevice: true,
}

func (r *podRepo) factAllocationDialects() []provider.AllocationDialect {
	if len(r.allocationDialects) > 0 {
		return r.allocationDialects
	}
	return registry.DefaultAllocationDialects(registry.AllocationConfig{
		AscendAnnotationlessPolicy: r.ascend.Policy,
		HygonSelectors:             r.hygonSelectors,
	})
}

func NewPodRepo(data *Data, logger log.Logger, config *conf.Bootstrap, catalog devicecatalog.Source) (*podRepo, error) {
	resources, err := schedulingResources(config.GetScheduling())
	if err != nil {
		return nil, err
	}
	eventsClient := data.eventsCl
	if eventsClient == nil {
		eventsClient = data.k8sCl
	}
	repo := &podRepo{
		facts: podfacts.NewLedger(), factsCatalog: catalog,
		data:                    data,
		pods:                    make(map[k8stypes.UID]*biz.PodInfo),
		log:                     log.NewHelper(logger),
		schedulingResourceNames: resources,
		baseSchedulingIndexKeys: buildSchedulingIndexKeys(resources),
		schedulingEvents:        newSchedulingEventReader(eventsClient),
		ascend:                  ascend.Decoder{Catalog: catalog, Policy: config.GetAscend().GetAnnotationlessPodMode()},
		hygonSelectors: hygon.ParseSelectors(
			config.GetNodeSelectors()[biz.HygonHCUDevice],
			config.GetNodeSelectors()[biz.HygonGPUDevice],
		),
	}
	repo.refreshSchedulingResources()
	if err := repo.init(catalog); err != nil {
		return nil, err
	}
	return repo, nil
}

const podUIDIndex = "pod-uid"

func podUIDIndexFunc(obj interface{}) ([]string, error) {
	p, ok := obj.(*corev1.Pod)
	if !ok || p == nil || p.UID == "" {
		return nil, nil
	}
	return []string{string(p.UID)}, nil
}

func (r *podRepo) init(catalog devicecatalog.Source) error {
	// Pod events read their node, so the node cache is filled first.
	r.nodeLister = r.data.informers.Core().V1().Nodes().Lister()
	if err := r.data.startInformers(); err != nil {
		return err
	}

	pods := r.data.informers.Core().V1().Pods()
	r.podLister = pods.Lister()
	// After the lister exists and before the first sync, so no configuration change is missed.
	catalog.Subscribe(r.onCatalogChange)
	informer := pods.Informer()
	// Indexes on the existing informer, not another watch.
	if err := informer.AddIndexers(cache.Indexers{
		schedulingGPUIndex: r.schedulingIndex,
		podUIDIndex:        podUIDIndexFunc,
	}); err != nil {
		return fmt.Errorf("index pods: %w", err)
	}
	r.podIndexer = informer.GetIndexer()
	if err := r.initFacts(informer, catalog); err != nil {
		return err
	}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    r.onAddPod,
		UpdateFunc: r.onUpdatePod,
		DeleteFunc: r.onDeletedPod,
	}); err != nil {
		return fmt.Errorf("watch pods: %w", err)
	}
	if err := r.data.startInformers(); err != nil {
		return err
	}
	return nil
}

var allocationDecodeErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "hami_webui_allocation_decode_errors_total",
	Help: "Failed attempts to decode a Pod allocation annotation, by device type.",
}, []string{"device_type"})

func init() {
	prometheus.MustRegister(allocationDecodeErrors)
}

// client-go re-panics a handler panic, so one malformed object would otherwise restart the process.
func (r *podRepo) recoverEvent(event string, obj interface{}) {
	if p := recover(); p != nil {
		name := "unknown object"
		if pod, ok := obj.(*corev1.Pod); ok && pod != nil {
			name = pod.Namespace + "/" + pod.Name
		}
		r.log.Errorf("pod %s handler panicked for %s: %v\n%s", event, name, p, debug.Stack())
	}
}

func (r *podRepo) onAddPod(obj interface{}) {
	r.addPod(r.data.context(), obj)
}

const maxPodSyncAttempts = 8

func (r *podRepo) nodeGeneration(nodeName string) uint64 {
	if nodeName == "" {
		return 0
	}
	r.mutex.RLock()
	gen := r.nodeEventGen[nodeName]
	r.mutex.RUnlock()
	return gen
}

func (r *podRepo) recordNodeEvent(nodeName string) uint64 {
	if nodeName == "" {
		return 0
	}
	r.mutex.Lock()
	if r.nodeEventGen == nil {
		r.nodeEventGen = map[string]uint64{}
	}
	r.nodeEventGen[nodeName]++
	gen := r.nodeEventGen[nodeName]
	r.mutex.Unlock()
	return gen
}

func (r *podRepo) addPod(ctx context.Context, obj interface{}) {
	defer r.recoverEvent("add", obj)
	if ctx != nil && ctx.Err() != nil {
		return
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok || pod == nil {
		r.log.Error("unknown add object type")
		return
	}
	if pod.Annotations[util.AssignedNodeAnnotations] == "" || biz.IsPodInTerminatedState(pod) {
		r.deletePod(pod, true)
		return
	}
	startNodeGen := r.nodeGeneration(assignedNodeName(pod))
	node, fromCache := r.assignedNode(ctx, pod)
	if ctx != nil && ctx.Err() != nil {
		return
	}
	r.syncPodInfo(ctx, pod, node, fromCache, startNodeGen)
}

func (r *podRepo) syncPodInfo(ctx context.Context, pod *corev1.Pod, node *corev1.Node, fromCache bool, startNodeGen uint64) {
	if pod == nil || (ctx != nil && ctx.Err() != nil) {
		return
	}
	nodeID := pod.Annotations[util.AssignedNodeAnnotations]
	if nodeID == "" || biz.IsPodInTerminatedState(pod) {
		r.deletePod(pod, true)
		return
	}
	nodeName := assignedNodeName(pod)
	for attempt := 0; attempt < maxPodSyncAttempts; attempt++ {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		snapshot := r.ascend.Snapshot()
		info := r.decodePodInfo(pod, node, snapshot)
		r.mutex.Lock()
		if r.podLister != nil && !r.isCachedVersion(pod) {
			r.mutex.Unlock()
			return
		}
		if r.isCurrentPodDecodeInput(pod, node, fromCache, startNodeGen, snapshot) {
			r.pods[pod.UID] = info
			r.mutex.Unlock()
			r.log.Infof("Pod added: Name: %s, UID: %s, Namespace: %s, NodeID: %s", pod.Name, pod.UID, pod.Namespace, nodeID)
			return
		}
		curSnap := r.ascend.Snapshot()
		curNode := r.cachedAssignedNode(pod)
		curNodeGen := r.nodeEventGen[nodeName]
		// Preserve a still-valid detached cold-start Node when only the catalog
		// changed and no informer event has arrived for this target node yet.
		if !fromCache && curNode == nil && curNodeGen == startNodeGen {
			r.mutex.Unlock()
			continue
		}
		if cur := r.pods[pod.UID]; cur != nil && cur.ResourceVersion == pod.ResourceVersion &&
			cur.AllocationRevision == factInputRevision(curSnap, curNode) {
			r.mutex.Unlock()
			return
		}
		r.mutex.Unlock()
		// Re-decode against the latest cached node/catalog snapshot rather than
		// dropping the Pod when a concurrent unrelated node RV or catalog update
		// did not trigger a replay for this Pod.
		node = curNode
		fromCache = true
		startNodeGen = curNodeGen
	}
}

func (r *podRepo) isCurrentPodDecodeInput(pod *corev1.Pod, node *corev1.Node, fromCache bool, startNodeGen uint64, snapshot *devicecatalog.Snapshot) bool {
	if r.ascend.Catalog != nil && r.ascend.Snapshot() != snapshot {
		return false
	}
	nodeName := assignedNodeName(pod)
	if !fromCache && r.nodeEventGen[nodeName] != startNodeGen {
		return false
	}
	if nodeName != "" && r.nodeLister != nil {
		cur, err := r.nodeLister.Get(nodeName)
		if node == nil {
			return err != nil
		}
		if err != nil {
			// Reject when a cached node was deleted mid-decode; preserve cold-start
			// detached API fallback while the node informer has not yet synced.
			return !fromCache
		}
		if !sameNodeFactInputs(cur, node, snapshot) {
			return false
		}
	}
	return true
}

func (r *podRepo) decodePodInfo(pod *corev1.Pod, node *corev1.Node, snapshot *devicecatalog.Snapshot) *biz.PodInfo {
	pod = nvidia.AlignPodAllocation(pod, snapshot)
	nodeUID := ""
	if node != nil && node.Name == pod.Spec.NodeName {
		nodeUID = string(node.UID)
	}
	podDev, failures := util.DecodePodDevicesExcluding(pod, r.log, hygonDeviceTypes)
	if hygonKind, hygonSlots, hygonErr := hygon.DecodePodAllocation(pod, node, snapshot, r.hygonSelectors); hygonErr != nil {
		failures = append(failures, &util.DecodeError{DeviceType: hygonKind, Err: hygonErr})
	} else if hygonSlots != nil {
		podDev[hygonKind] = hygonSlots
	}
	for _, failure := range failures {
		allocationDecodeErrors.WithLabelValues(failure.DeviceType).Inc()
		r.log.Warnf("cannot decode %s allocation of pod %s/%s: %v", failure.DeviceType, pod.Namespace, pod.Name, failure.Err)
	}
	modes, migSpecs := nvidia.RegisteredDeviceSpecs(node, r.log)
	gpus := nvidia.ReadAllocations(pod, modes)
	if err := gpus.Err(); err != nil {
		r.log.Warnf("ignore MIG reservations of pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	bizPodDev := bizPodDevices(gpus, migSpecs, podDev)
	decoder := ascend.Decoder{Catalog: devicecatalog.Static{Current: snapshot}, Policy: r.ascend.Policy}
	ascendDevices, err := decoder.Decode(pod, node)
	if err != nil {
		r.log.Errorf("cannot decode Ascend allocations for pod %s/%s: %v", pod.Namespace, pod.Name, err)
	}
	for word, slots := range ascendDevices {
		bizPodDev[word] = ascendPodSingleDevice(slots, pod.Annotations[ascend.VNPUModeAnnotation])
	}
	return &biz.PodInfo{
		ResourceVersion: pod.ResourceVersion, AllocationRevision: factInputRevision(snapshot, node),
		Name: pod.Name, UID: pod.UID, Namespace: pod.Namespace, NodeID: pod.Annotations[util.AssignedNodeAnnotations],
		Devices: bizPodDev, Ctrs: r.fetchContainerInfo(pod, bizPodDev, nodeUID),
	}
}

// Explicit conversion: copier silently drops devices once the structs differ.
func bizPodDevices(gpus nvidia.Allocations, migSpecs map[string]nvidia.MigComputeSpec, devices util.PodDevices) biz.PodDevices {
	result := make(biz.PodDevices, len(devices))
	for deviceType, slots := range devices {
		converted := make(biz.PodSingleDevice, len(slots))
		for i, slot := range slots {
			converted[i] = make(biz.ContainerDevices, len(slot))
			for j, device := range slot {
				allocated := biz.ContainerDevice{
					Idx:       device.Idx,
					UUID:      device.UUID,
					Type:      device.Type,
					Usedmem:   device.Usedmem,
					Usedcores: device.Usedcores,
					Priority:  device.Priority,
					// Non-Ascend providers key their allocations by vendor.
					Vendor: deviceType,
				}
				if deviceType == biz.NvidiaGPUDevice {
					gpu := gpus.Device(i, j, device.UUID)
					allocated.UUID = gpu.UUID
					allocated.Shape = nvidiaShapes[gpu.Mode]
					allocated.ShapeReason = gpu.Reason
					allocated.Template = gpu.Profile
					allocated.MigPlacement = biz.MigPlacement{Start: gpu.Start, Size: gpu.Size}
					allocated.MigUUID = gpu.MigUUID
					allocated.MigGPUInstanceID = gpu.GPUInstanceID
					allocated.MigComputeInstanceID = gpu.ComputeInstanceID
					_, legacyMIG := nvidia.LegacyMigUUID(device.UUID)
					isMigContext := gpu.Mode == nvidia.ModeMig ||
						gpus.RegisteredMode(gpu.UUID) == nvidia.ModeMig ||
						gpus.RegisteredMode(device.UUID) == nvidia.ModeMig ||
						legacyMIG
					if isMigContext {
						// Clear raw rounded MIG core percentage first so 15%/29%/43%
						// never leaks when a MIG reservation or profile spec is unverified.
						allocated.Usedcores = 0
						allocated.UsedCoresRat = nil
						allocated.CoreAllocationUnknown = true
						allocated.CoreReason = "mig_mode"
						if !legacyMIG && gpu.Mode == nvidia.ModeMig && gpu.Reason == "" && gpu.Profile != "" && gpu.Size > 0 &&
							gpus.RegisteredMode(gpu.UUID) == nvidia.ModeMig {
							if spec, hasSpec := migSpecs[gpu.UUID]; hasSpec {
								if n, ok := spec.SliceCount(gpu.Profile); ok && spec.HasPlacement(gpu.Profile, gpu.Start, gpu.Size) {
									rat := big.NewRat(100*int64(n), int64(spec.TotalSlices))
									allocated.MigComputeSlices = n
									allocated.MigTotalComputeSlices = spec.TotalSlices
									allocated.UsedCoresRat = rat
									allocated.Usedcores = biz.RoundRatHalfUpInt32(rat)
									allocated.CoreAllocationUnknown = false
									allocated.CoreReason = ""
								}
							}
						}
					} else {
						allocated.ComputeUnlimited = gpu.Mode == nvidia.ModeHamiCore &&
							gpus.RegisteredMode(device.UUID) == nvidia.ModeHamiCore &&
							device.Usedcores == 0
					}
				} else if deviceType == util.MetaxGPUDevice {
					// Native MetaX allocates whole cards and writes a hardcoded 65536 MiB placeholder;
					// isolate that placeholder so workloads never report fabricated VRAM reservations.
					allocated.Shape = biz.SplitShapeWhole
					allocated.Usedmem = 0
				}
				converted[i][j] = allocated
			}
		}
		result[deviceType] = converted
	}
	return result
}

var nvidiaShapes = map[string]string{
	nvidia.ModeHamiCore: biz.SplitShapeSoft,
	nvidia.ModeMig:      biz.SplitShapeMig,
	"":                  biz.SplitShapeUnknown,
}

func ascendPodSingleDevice(slots [][]ascend.Device, rawMode string) biz.PodSingleDevice {
	result := make(biz.PodSingleDevice, 0, len(slots))
	for _, slot := range slots {
		devices := make(biz.ContainerDevices, 0, len(slot))
		for _, device := range slot {
			facts := device.Facts
			devices = append(devices, biz.ContainerDevice{
				Idx:     device.Index,
				UUID:    device.UUID,
				Type:    facts.CommonWord,
				Usedmem: int32(facts.Memory),
				Vendor:  biz.AscendGPUDevice,
				Ascend: &biz.AscendFacts{
					AnnotatedCore:   facts.AnnotatedCore,
					Template:        facts.Template,
					Recorded:        facts.Recorded,
					CardMemory:      facts.CardMemory,
					NodeRead:        facts.NodeRead,
					NodeHamiCore:    facts.NodeHamiCore,
					NodeHamiCoreSet: facts.NodeHamiCoreSet,
					NodeENPU:        facts.NodeENPU,
					NodeENPUSet:     facts.NodeENPUSet,
					Mode:            facts.Mode,
					ModeReason:      facts.ModeReason,
					RawMode:         rawMode,

					MonitorMemoryIdentity: facts.MonitorMemoryIdentity,
				},
			})
		}
		result = append(result, devices)
	}
	return result
}

// Interpreting at read time applies configuration edits without decoding Pods again.
// Containers without Ascend devices are returned as they are, so clusters
// without NPUs copy nothing on every read.
func (r *podRepo) interpretContainer(snapshot *devicecatalog.Snapshot, container *biz.Container) *biz.Container {
	interprets := false
	for _, device := range container.ContainerDevices {
		if device.Ascend != nil {
			interprets = true
			break
		}
	}
	if !interprets {
		return container
	}
	interpreted := *container
	interpreted.ContainerDevices = make(biz.ContainerDevices, len(container.ContainerDevices))
	for i, device := range container.ContainerDevices {
		if device.Ascend != nil {
			result := ascend.Interpret(snapshot, ascend.Facts{
				CommonWord:      device.Type,
				Memory:          int64(device.Usedmem),
				AnnotatedCore:   device.Ascend.AnnotatedCore,
				Template:        device.Ascend.Template,
				Recorded:        device.Ascend.Recorded,
				CardMemory:      device.Ascend.CardMemory,
				NodeRead:        device.Ascend.NodeRead,
				NodeHamiCore:    device.Ascend.NodeHamiCore,
				NodeHamiCoreSet: device.Ascend.NodeHamiCoreSet,
				NodeENPU:        device.Ascend.NodeENPU,
				NodeENPUSet:     device.Ascend.NodeENPUSet,
				PodMode:         device.Ascend.RawMode,
				Mode:            device.Ascend.Mode,
				ModeReason:      device.Ascend.ModeReason,
			}, r.ascend.Policy)
			device.Usedcores, device.Shape, device.Template = result.Cores, result.Shape, result.Template
			device.UsedCoresRat = result.CoresRat
			device.CoreAllocationUnknown, device.CoreReason = !result.Known, result.Reason
		}
		interpreted.ContainerDevices[i] = device
	}
	return &interpreted
}

func (r *podRepo) catalogContext() context.Context {
	if catalog, ok := r.ascend.Catalog.(*deviceCatalog); ok && catalog.ctx != nil {
		return catalog.ctx
	}
	if catalog, ok := r.factsCatalog.(*deviceCatalog); ok && catalog.ctx != nil {
		return catalog.ctx
	}
	return r.data.context()
}

// Only newly configured words without the Ascend prefix were skipped when decoding.
func (r *podRepo) onCatalogChange(previous, current *devicecatalog.Snapshot) {
	ctx := r.catalogContext()
	if ctx.Err() != nil {
		return
	}
	r.refreshSchedulingResources()
	var added []string
	for _, word := range current.AscendCommonWords() {
		if _, known := previous.AscendModel(word); !known && !strings.HasPrefix(word, "Ascend") {
			added = append(added, word)
		}
	}
	prevHygonPrefix := previous.HygonResourcePrefix()
	currHygonPrefix := current.HygonResourcePrefix()
	hygonPrefixChanged := prevHygonPrefix != currHygonPrefix
	if len(added) == 0 && !hygonPrefixChanged {
		return
	}
	pods, err := r.podLister.List(labels.Everything())
	if err != nil {
		r.log.Warnf("list pods after a device configuration change: %v", err)
		return
	}
	for _, pod := range pods {
		if ctx.Err() != nil {
			return
		}
		matched := false
		for _, word := range added {
			if _, ok := pod.Annotations["hami.io/"+word+"-devices-allocated"]; ok {
				matched = true
				break
			}
		}
		if !matched && hygonPrefixChanged && hygon.HasAnyAllocationAnnotation(pod, prevHygonPrefix, currHygonPrefix) {
			matched = true
		}
		if matched {
			r.addPod(ctx, pod)
		}
	}
}

func (r *podRepo) onUpdatePod(old interface{}, new interface{}) {
	defer r.recoverEvent("update", new)
	previous, wasPod := old.(*corev1.Pod)
	current, isPod := new.(*corev1.Pod)
	// The informer keys by name, so a re-create the watch missed arrives as an update.
	if wasPod && isPod && previous.UID != current.UID {
		r.delPod(previous)
	}
	r.onAddPod(new)
}

func (r *podRepo) onDeletedPod(obj interface{}) {
	defer r.recoverEvent("delete", obj)
	// A delete the watch missed arrives wrapped once a relist finds the Pod gone.
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		r.log.Error("unknown delete object type")
		return
	}
	r.delPod(pod)
}

func (r *podRepo) delPod(pod *corev1.Pod) {
	r.deletePod(pod, false)
}

func (r *podRepo) deletePod(pod *corev1.Pod, requireCurrent bool) {
	if pod == nil {
		return
	}
	r.mutex.RLock()
	_, exists := r.pods[pod.UID]
	r.mutex.RUnlock()
	if !exists {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if requireCurrent && r.podLister != nil && !r.isCachedVersion(pod) {
		return
	}
	if pi, ok := r.pods[pod.UID]; ok {
		r.log.Infof("Deleted pod %s with node ID %s", pi.Name, pi.NodeID)
		delete(r.pods, pod.UID)
	}
}

func (r *podRepo) fetchContainerInfo(pod *corev1.Pod, pdevices biz.PodDevices, nodeUID string) []*biz.Container {
	containers := []*biz.Container{}
	totalContainers := len(pod.Spec.InitContainers) + len(pod.Spec.Containers)
	bizContainerDevices := mergeContainerDevicesBySlot(totalContainers, pdevices)
	if len(pdevices) == 0 {
		return containers
	}

	containerStatuses := map[string]*corev1.ContainerStatus{}
	for i := range pod.Status.ContainerStatuses {
		ctr := &pod.Status.ContainerStatuses[i]
		containerStatuses[ctr.Name] = ctr
	}

	initContainerOffset := len(pod.Spec.InitContainers)
	for i, ctr := range pod.Spec.Containers {
		observed := containerStatuses[ctr.Name]
		status, statusDetail := classifyContainerStatus(pod, observed)
		containerID := ""
		var startedAt time.Time
		if observed != nil {
			containerID = observed.ContainerID
			if observed.State.Running != nil && !observed.State.Running.StartedAt.IsZero() {
				startedAt = observed.State.Running.StartedAt.Time
			}
		}
		deviceIdx := initContainerOffset + i
		var containerDevices biz.ContainerDevices
		if deviceIdx < len(bizContainerDevices) {
			containerDevices = bizContainerDevices[deviceIdx]
		}
		cpuLimit, memoryLimit := containerResourceLimits(ctr.Resources.Limits)
		c := &biz.Container{
			Name:             ctr.Name,
			UUID:             containerID,
			ContainerIdx:     i,
			NodeName:         pod.Spec.NodeName,
			PodName:          pod.Name,
			PodUID:           string(pod.UID),
			Image:            ctr.Image,
			Status:           status,
			StatusDetail:     statusDetail,
			NodeUID:          nodeUID,
			Namespace:        pod.Namespace,
			CreateTime:       r.GetCreateTime(pod),
			StartedAt:        startedAt,
			ContainerDevices: containerDevices,
			CPULimitCores:    cpuLimit,
			MemoryLimitBytes: memoryLimit,
		}
		// Not every device type carries a priority, and those that do may not sort first.
		for _, device := range containerDevices {
			if device.Priority != "" {
				c.Priority = device.Priority
				break
			}
		}
		containers = append(containers, c)
	}
	return containers
}

func mergeContainerDevicesBySlot(totalContainers int, podDevices biz.PodDevices) []biz.ContainerDevices {
	containerDevices := make([]biz.ContainerDevices, totalContainers)
	// Sorted so a mixed-type container keeps a stable device order.
	for _, deviceType := range slices.Sorted(maps.Keys(podDevices)) {
		for i, devices := range podDevices[deviceType] {
			if i >= totalContainers {
				break
			}
			containerDevices[i] = append(containerDevices[i], devices...)
		}
	}
	return containerDevices
}

func containerResourceLimits(limits corev1.ResourceList) (*float64, *int64) {
	var (
		cpuLimit    *float64
		memoryLimit *int64
	)
	if q, ok := limits[corev1.ResourceCPU]; ok && q.Sign() > 0 {
		cores := float64(q.MilliValue()) / 1000.0
		cpuLimit = &cores
	}
	if q, ok := limits[corev1.ResourceMemory]; ok && q.Sign() > 0 {
		bytes := q.Value()
		memoryLimit = &bytes
	}
	return cpuLimit, memoryLimit
}

const nodeReadTimeout = 10 * time.Second

func assignedNodeName(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	if pod.Spec.NodeName != "" {
		return pod.Spec.NodeName
	}
	return pod.Annotations[util.AssignedNodeAnnotations]
}

func (r *podRepo) cachedAssignedNode(pod *corev1.Pod) *corev1.Node {
	nodeName := assignedNodeName(pod)
	if nodeName == "" || r.nodeLister == nil {
		return nil
	}
	node, err := r.nodeLister.Get(nodeName)
	if err != nil {
		return nil
	}
	return node
}

// assignedNode reads the Pod's node from the shared cache, so Pod events cost no API requests.
func (r *podRepo) assignedNode(ctx context.Context, pod *corev1.Pod) (*corev1.Node, bool) {
	nodeName := assignedNodeName(pod)
	if nodeName == "" || r.nodeLister == nil {
		return nil, true
	}
	node, err := r.nodeLister.Get(nodeName)
	if err == nil {
		return node, true
	}
	if apierrors.IsNotFound(err) && pod.Spec.NodeName != "" && r.data != nil && r.data.k8sCl != nil {
		if ctx == nil {
			ctx = r.data.context()
		}
		if ctx.Err() != nil {
			return nil, true
		}
		// The node watch can lag the Pod watch on the initial decode.
		// Read directly as a detached object; never write fallback Nodes back into the informer cache.
		readCtx, cancel := context.WithTimeout(ctx, nodeReadTimeout)
		node, err = r.data.k8sCl.CoreV1().Nodes().Get(readCtx, nodeName, metav1.GetOptions{})
		cancel()
		if ctx.Err() != nil {
			return nil, true
		}
		if err == nil {
			return node, false
		}
	}
	if pod.Spec.NodeName != "" {
		r.log.Warnf("cannot read node %s for pod %s/%s: %v", nodeName, pod.Namespace, pod.Name, err)
	}
	return nil, true
}

func (r *podRepo) GetCreateTime(pod *corev1.Pod) time.Time {
	for _, status := range pod.Status.Conditions {
		if status.Type == corev1.PodScheduled {
			return status.LastTransitionTime.Time
		}
	}
	return time.Now()
}

func (r *podRepo) GetStartTime(pod *corev1.Pod) time.Time {
	for _, status := range pod.Status.Conditions {
		if status.Type == corev1.PodInitialized {
			return status.LastTransitionTime.Time
		}
	}
	return time.Now()
}

func (r *podRepo) ListAll(context.Context) ([]*biz.Container, error) {
	snapshot := r.ascend.Snapshot()
	r.mutex.RLock()
	pods := make([]*biz.PodInfo, 0, len(r.pods))
	for _, pod := range r.pods {
		pods = append(pods, pod)
	}
	r.mutex.RUnlock()
	var containerList []*biz.Container
	for _, pod := range pods {
		var factNodeUID string
		if r.facts != nil {
			factNodeUID = string(r.facts.NodeAssignment(pod.UID).UID)
		}
		for _, container := range pod.Ctrs {
			item := r.interpretContainer(snapshot, container)
			if item.NodeUID == "" && factNodeUID != "" {
				copied := *item
				copied.NodeUID = factNodeUID
				item = &copied
			}
			containerList = append(containerList, item)
		}
	}
	return containerList, nil
}

func (r *podRepo) NodeHolders(_ context.Context, name, uid string) (biz.NodeHolders, error) {
	node, err := r.nodeLister.Get(name)
	if err != nil {
		return biz.NodeHolders{}, err
	}
	if string(node.UID) != uid {
		return biz.NodeHolders{}, fmt.Errorf("node %s no longer has the requested UID", name)
	}
	pods, err := r.podIndexer.ByIndex(factsNodeIndex, name)
	if err != nil {
		return biz.NodeHolders{}, err
	}
	result := biz.NodeHolders{Reservations: make(map[string]biz.DeviceReservation), UncertainDeviceIDs: make(map[string]bool)}
	usedMasks := make(map[string]uint32)
	snapshot := r.ascend.Snapshot()
	revision := factInputRevision(snapshot, node)
	for _, obj := range pods {
		current := obj.(*corev1.Pod)
		if current.Annotations[util.AssignedNodeAnnotations] != name || biz.IsPodInTerminatedState(current) {
			continue
		}
		// Pod events replace the immutable cache entry.
		r.mutex.RLock()
		pod := r.pods[current.UID]
		r.mutex.RUnlock()
		if pod == nil || pod.ResourceVersion != current.ResourceVersion {
			return biz.NodeHolders{}, fmt.Errorf("waiting for allocation cache for %s/%s", current.Namespace, current.Name)
		}
		// The Node or catalog may have changed without a new Pod event. Refresh the
		// decoded card modes from the same snapshot used to validate facts, and only
		// write back when those inputs are still current in the local informer caches.
		if pod.AllocationRevision != revision {
			decoded := r.decodePodInfo(current, node, snapshot)
			r.mutex.Lock()
			if r.pods[current.UID] == pod &&
				(r.podLister == nil || r.isCachedVersion(current)) &&
				r.isCurrentPodDecodeInput(current, node, true, 0, snapshot) {
				r.pods[current.UID] = decoded
			}
			r.mutex.Unlock()
			pod = decoded
		}
		hasInit := len(current.Spec.InitContainers) > 0
		allocation, ready := r.facts.NodeAllocation(current.UID, current.ResourceVersion, revision, hasInit)
		if !ready {
			// A dependent replay may have raced this Pod update. Reuse the
			// guarded informer path before publishing any allocation totals.
			r.onFactsPod(current)
			allocation, ready = r.facts.NodeAllocation(current.UID, current.ResourceVersion, revision, hasInit)
			if !ready {
				return biz.NodeHolders{}, fmt.Errorf("waiting for allocation facts for %s/%s", current.Namespace, current.Name)
			}
		}
		result.UnreadableAllocations = append(result.UnreadableAllocations, allocation.Unreadable...)
		initDevices := activeInitDevices(current.Spec.InitContainers, pod.Devices, allocation.InitReleased)
		countedPeaks := addInitReservationsWithMasks(&result, usedMasks, initDevices, allocation, name, uid)
		for _, container := range pod.Ctrs {
			if string(allocation.UID) != uid || (container.NodeName != "" && container.NodeName != name) {
				for _, device := range container.ContainerDevices {
					result.UncertainDeviceIDs[device.UUID] = true
				}
				continue
			}
			holder := *r.interpretContainer(snapshot, container)
			holder.NodeUID = uid
			result.Containers = append(result.Containers, &holder)
			for _, d := range holder.ContainerDevices {
				// The Pod peak already includes concurrent app containers on this card.
				if countedPeaks[d.UUID] {
					continue
				}
				total := result.Reservations[d.UUID]
				total.Slots++
				total.MemoryMiB += d.Usedmem
				if d.CoreAllocationUnknown || d.ComputeUnlimited {
					total.CoreUnknown = true
					total.CoreUnknownCount++
				} else {
					if total.CoreRat == nil {
						total.CoreRat = new(big.Rat)
					}
					total.CoreRat.Add(total.CoreRat, biz.ExactDeviceCoreRat(d))
				}
				if d.Shape == biz.SplitShapeMig {
					if mask, ok := biz.MigPlacementMask(d.MigPlacement.Start, d.MigPlacement.Size); ok {
						if usedMasks[d.UUID]&mask != 0 {
							total.MigPlacementConflict = true
							total.CoreUnknown = true
						}
						usedMasks[d.UUID] |= mask
					}
				}
				result.Reservations[d.UUID] = total
			}
		}
	}
	for id, total := range result.Reservations {
		if total.CoreRat == nil {
			total.CoreRat = new(big.Rat)
		}
		total.Cores = biz.RoundRatHalfUpInt32(total.CoreRat)
		result.Reservations[id] = total
	}
	return result, nil
}

// The legacy workload list contains app containers only. Keep its links while
// using scheduler phase peaks for cards shared with an active init container.
func activeInitDevices(init []corev1.Container, devices biz.PodDevices, released bool) map[string]bool {
	if len(init) == 0 {
		return nil
	}
	ids := make(map[string]bool)
	for _, slots := range devices {
		for i, slot := range slots[:min(len(init), len(slots))] {
			if released && (init[i].RestartPolicy == nil || *init[i].RestartPolicy != corev1.ContainerRestartPolicyAlways) {
				continue
			}
			for _, d := range slot {
				ids[d.UUID] = true
			}
		}
	}
	return ids
}

func addInitReservations(h *biz.NodeHolders, ids map[string]bool, allocation podfacts.NodeAllocation, name, uid string) map[string]bool {
	usedMasks := make(map[string]uint32, len(ids))
	counted := addInitReservationsWithMasks(h, usedMasks, ids, allocation, name, uid)
	for id := range counted {
		total := h.Reservations[id]
		if total.CoreRat == nil {
			total.CoreRat = new(big.Rat)
		}
		total.Cores = biz.RoundRatHalfUpInt32(total.CoreRat)
		h.Reservations[id] = total
	}
	return counted
}

func addInitReservationsWithMasks(h *biz.NodeHolders, usedMasks map[string]uint32, ids map[string]bool, allocation podfacts.NodeAllocation, name, uid string) map[string]bool {
	if len(ids) == 0 {
		return nil
	}
	// One card cannot take its peak from two different allocation authorities
	// or resource names in the same Pod.
	peaks := make(map[string]*podfacts.Occupancy, len(ids))
	for i := range allocation.Peaks {
		peak := &allocation.Peaks[i]
		id := peak.DeviceID
		if !ids[id] || string(allocation.UID) != uid || peak.Node != name || string(peak.NodeUID) != uid {
			continue
		}
		if _, duplicate := peaks[id]; duplicate {
			peaks[id] = nil
		} else {
			peaks[id] = peak
		}
	}
	counted := make(map[string]bool, len(ids))
	for id := range ids {
		peak := peaks[id]
		if peak == nil {
			h.UncertainDeviceIDs[id] = true
			continue
		}
		slots, memory, cores := peak.Quantities["slots"], peak.Quantities["memory"], peak.Quantities["compute"]
		if slots.Value == nil || memory.Value == nil || slots.Unit != "slots" || memory.Unit != "bytes" {
			h.UncertainDeviceIDs[id] = true
			continue
		}
		total := h.Reservations[id]
		total.HasInit = true
		total.Slots += int32(slots.Value.Value())
		total.MemoryMiB += int32(memory.Value.Value() / (1 << 20))
		if peak.PlacementConflict || (peak.PlacementMask != 0 && usedMasks[id]&peak.PlacementMask != 0) {
			total.MigPlacementConflict = true
			total.CoreUnknown = true
		}
		usedMasks[id] |= peak.PlacementMask
		if (cores.Value == nil && cores.Exact == nil) || cores.Unit != "percent" {
			total.CoreUnknown = true
			total.CoreUnknownCount++
		} else {
			rat, ok := cores.Rat()
			if !ok {
				rat = big.NewRat(int64(math.Round(cores.Value.AsApproximateFloat64())), 1)
			}
			if total.CoreRat == nil {
				total.CoreRat = new(big.Rat)
			}
			total.CoreRat.Add(total.CoreRat, rat)
		}
		h.Reservations[id] = total
		counted[id] = true
	}
	return counted
}

// MatchesLiveContainer uses a consistent GET to catch Pod replacements the local
// inventory has not observed yet. The monitor's workload labels omit the UID.
func (r *podRepo) MatchesLiveContainer(ctx context.Context, container *biz.Container) (bool, error) {
	pod, err := r.data.k8sCl.CoreV1().Pods(container.Namespace).Get(ctx, container.PodName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if string(pod.UID) != container.PodUID || pod.Spec.NodeName != container.NodeName || pod.DeletionTimestamp != nil {
		return false, nil
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != container.Name {
			continue
		}
		return status.RestartCount == 0 && status.ContainerID == container.UUID &&
			status.State.Running != nil && status.State.Running.StartedAt.Time.Equal(container.StartedAt), nil
	}
	return false, nil
}

func (r *podRepo) FindOne(_ context.Context, podUID string, name string) (*biz.Container, error) {
	if podUID == "" || name == "" {
		return nil, fmt.Errorf("podUID or name is empty")
	}

	r.mutex.RLock()
	defer r.mutex.RUnlock()
	pod, ok := r.pods[k8stypes.UID(podUID)]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	for _, container := range pod.Ctrs {
		if container.Name == name {
			return r.interpretContainer(r.ascend.Snapshot(), container), nil
		}
	}

	return nil, fmt.Errorf("not found")
}

func (r *podRepo) isCachedVersion(pod *corev1.Pod) bool {
	current, err := r.podLister.Pods(pod.Namespace).Get(pod.Name)
	return err == nil && current != nil && current.UID == pod.UID && current.ResourceVersion == pod.ResourceVersion
}

// BuildPodOwnerMetaFromPods projects raw Kubernetes Pods into PodOwnerMeta using default
// recognized accelerator resources (for snapshot and end-to-end contract tests).
func BuildPodOwnerMetaFromPods(pods []*corev1.Pod) map[string]biz.PodOwnerMeta {
	var r *podRepo
	recognized := r.recognizedGPUDispatchResources()
	out := make(map[string]biz.PodOwnerMeta, len(pods))
	for _, pod := range pods {
		if pod == nil || pod.UID == "" {
			continue
		}
		meta := r.projectPodOwnerMeta(pod, recognized, nil, nil)
		out[meta.PodUID] = meta
	}
	return out
}

func unavailablePodSource(reason string) error {
	if reason == "" {
		return kratoserrors.ServiceUnavailable("POD_SOURCE_UNAVAILABLE", "Pod informer source unavailable")
	}
	return kratoserrors.ServiceUnavailable("POD_SOURCE_UNAVAILABLE", fmt.Sprintf("Pod informer source unavailable (%s)", reason))
}

func (s *informerContinuity) beginPodRead() (uint64, error) {
	if s == nil {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sourceFailed {
		return 0, unavailablePodSource(s.sourceFailureReason)
	}
	return s.confirmedPodEpoch, nil
}

// Opening WATCH proves only that a relist reached DeltaFIFO. After an outage,
// require the caller's own Indexer snapshot to match the current UID/RV set
// based on the epoch captured when the read started, even if another reader
// has already caught up.
func (s *informerContinuity) confirmPodRead(epoch uint64, pods []*corev1.Pod) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sourceFailed {
		return unavailablePodSource(s.sourceFailureReason)
	}
	if epoch == s.failureEpoch {
		return nil
	}
	if !s.ready || len(s.objects) != len(pods) {
		return unavailablePodSource("consumer_pending")
	}
	seen := make(map[string]struct{}, len(pods))
	for _, pod := range pods {
		if pod == nil {
			return unavailablePodSource("consumer_pending")
		}
		version, ok := versionOf(pod)
		if !ok {
			return unavailablePodSource("consumer_pending")
		}
		key := objectKey(pod)
		if _, dup := seen[key]; dup {
			return unavailablePodSource("consumer_pending")
		}
		expected, exists := s.objects[key]
		if !exists || expected != version {
			return unavailablePodSource("consumer_pending")
		}
		seen[key] = struct{}{}
	}
	s.confirmedPodEpoch = s.failureEpoch
	return nil
}

// ListPodOwnerMeta returns the current informer-backed Pod controlling owner, readiness,
// and spec-complete container summary projection keyed by Pod UID.
func (r *podRepo) ListPodOwnerMeta(ctx context.Context) (map[string]biz.PodOwnerMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.podLister == nil {
		return map[string]biz.PodOwnerMeta{}, nil
	}
	var tracker *informerContinuity
	if r.data != nil && r.data.continuity != nil {
		tracker = r.data.continuity.pods
	}
	epoch, err := tracker.beginPodRead()
	if err != nil {
		return nil, err
	}
	pods, err := r.podLister.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	if err := tracker.confirmPodRead(epoch, pods); err != nil {
		return nil, err
	}
	recognized := r.recognizedGPUDispatchResources()
	ascendSnap := r.ascend.Snapshot()
	nodeRevs := make(map[*corev1.Node]string)
	out := make(map[string]biz.PodOwnerMeta, len(pods))
	for _, pod := range pods {
		if pod == nil || pod.UID == "" {
			continue
		}
		meta := r.projectPodOwnerMeta(pod, recognized, ascendSnap, nodeRevs)
		out[meta.PodUID] = meta
	}
	return out, nil
}

// GetPodOwnerMeta returns the lightweight ownership projection for a single Pod UID
// from the local Pod informer index without scanning or decoding unrelated Pods.
func (r *podRepo) GetPodOwnerMeta(ctx context.Context, podUID string) (biz.PodOwnerMeta, bool, error) {
	if err := ctx.Err(); err != nil {
		return biz.PodOwnerMeta{}, false, err
	}
	if r == nil || podUID == "" {
		return biz.PodOwnerMeta{}, false, nil
	}
	pod, ok, err := r.podByUID(podUID)
	if err != nil || !ok {
		return biz.PodOwnerMeta{}, false, err
	}
	return projectPodOwnerOnly(pod), true, nil
}

func (r *podRepo) podByUID(uid string) (*corev1.Pod, bool, error) {
	if r.podIndexer == nil {
		return nil, false, nil
	}
	objs, err := r.podIndexer.ByIndex(podUIDIndex, uid)
	if err != nil {
		return nil, false, err
	}
	for _, obj := range objs {
		if pod, ok := obj.(*corev1.Pod); ok && pod != nil && string(pod.UID) == uid {
			return pod, true, nil
		}
	}
	return nil, false, nil
}

func projectPodOwnerOnly(pod *corev1.Pod) biz.PodOwnerMeta {
	meta := biz.PodOwnerMeta{
		PodUID:    string(pod.UID),
		Namespace: pod.Namespace,
		Name:      pod.Name,
		NodeName:  pod.Spec.NodeName,
		CreatedAt: pod.CreationTimestamp.Time,
		Owner:     podControllingOwner(pod),
	}
	meta.Role, meta.RoleKind = podRole(pod.Labels)
	return meta
}

func podControllingOwner(pod *corev1.Pod) *biz.WorkloadOwnerRef {
	if _, isMirror := pod.Annotations[corev1.MirrorPodAnnotationKey]; isMirror {
		return nil
	}
	for i := range pod.OwnerReferences {
		ref := pod.OwnerReferences[i]
		if ref.Controller != nil && *ref.Controller {
			// Static/mirror Pods owned by Node must stay standalone Pod rows.
			if ref.Kind == "Node" {
				return nil
			}
			return &biz.WorkloadOwnerRef{
				APIVersion: ref.APIVersion,
				Kind:       ref.Kind,
				Name:       ref.Name,
				UID:        string(ref.UID),
			}
		}
	}
	return nil
}

func (r *podRepo) projectPodOwnerMeta(
	pod *corev1.Pod,
	recognized map[corev1.ResourceName]struct{},
	ascendSnap *devicecatalog.Snapshot,
	nodeRevs map[*corev1.Node]string,
) biz.PodOwnerMeta {
	meta := projectPodOwnerOnly(pod)
	meta.Phase = string(pod.Status.Phase)
	meta.PodReason = pod.Status.Reason
	meta.PodMessage = pod.Status.Message
	meta.Deleting = pod.DeletionTimestamp != nil
	meta.CompletionIndex = pod.Labels["batch.kubernetes.io/job-completion-index"]
	meta.ReplicaIndex = pod.Labels["training.kubeflow.org/replica-index"]
	meta.Containers = buildPodContainerSummaries(pod, recognized, ascendSnap)

	hasGPUReq := false
	for i := range meta.Containers {
		if meta.Containers[i].RequestedGPU {
			hasGPUReq = true
			break
		}
	}
	meta.HAMiAssigned = hamiAssigned(pod.Annotations) || hasGPUReq || (r != nil && r.schedulingCandidate(pod))

	meta.InitUsageReleased = len(pod.Spec.InitContainers) > 0 && allOrdinaryInitSucceeded(pod)
	if r != nil && r.facts != nil && pod.Spec.NodeName != "" && !biz.IsPodInTerminatedState(pod) {
		r.applyPodAllocationConfirmation(pod, ascendSnap, &meta, nodeRevs)
	} else if r != nil && biz.IsPodInTerminatedState(pod) &&
		pod.Spec.NodeName != "" && pod.Annotations[util.AssignedNodeAnnotations] == pod.Spec.NodeName &&
		slices.ContainsFunc(meta.Containers, func(c biz.PodContainerSummary) bool { return !c.RequestedGPU }) {
		// Terminal Pods have left the live allocation cache. Retained annotations
		// identify which individual containers previously held devices.
		meta.ContainerAllocations = r.podContainerAllocations(pod, nil, ascendSnap, cachedFactInputRevision(nodeRevs, ascendSnap, nil))
	}

	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			meta.HasReady = true
			meta.PodReadyStatus = string(cond.Status)
			meta.PodReadyReason = cond.Reason
			meta.PodReadyMessage = cond.Message
			meta.PodReady = cond.Status == corev1.ConditionTrue
			break
		}
	}
	return meta
}

func cachedFactInputRevision(cache map[*corev1.Node]string, snapshot *devicecatalog.Snapshot, node *corev1.Node) string {
	if cache == nil {
		return factInputRevision(snapshot, node)
	}
	if rev, ok := cache[node]; ok {
		return rev
	}
	rev := factInputRevision(snapshot, node)
	cache[node] = rev
	return rev
}

func (r *podRepo) applyPodAllocationConfirmation(pod *corev1.Pod, ascendSnap *devicecatalog.Snapshot, meta *biz.PodOwnerMeta, nodeRevs map[*corev1.Node]string) {
	var node *corev1.Node
	if r.nodeLister != nil {
		if n, err := r.nodeLister.Get(pod.Spec.NodeName); err == nil {
			node = n
		}
	}
	hasInit := len(pod.Spec.InitContainers) > 0
	revision := cachedFactInputRevision(nodeRevs, ascendSnap, node)
	allocation, ready := r.facts.NodeAllocation(pod.UID, pod.ResourceVersion, revision, hasInit)
	if !ready {
		r.onFactsPod(pod)
		allocation, ready = r.facts.NodeAllocation(pod.UID, pod.ResourceVersion, revision, hasInit)
		if !ready {
			meta.AllocationUnconfirmed = true
			return
		}
	}
	if allocation.UID == "" || (node != nil && allocation.UID != node.UID) {
		meta.AllocationUnconfirmed = true
		return
	}
	meta.ConfirmedNodeUID = string(allocation.UID)
	meta.InitUsageReleased = allocation.InitReleased
	if pod.Annotations[util.AssignedNodeAnnotations] != pod.Spec.NodeName {
		// A binding identifies the current node, but cannot transfer an allocation
		// recorded for another node (or one that has been withdrawn).
		meta.AllocationUnconfirmed = true
		return
	}
	meta.ContainerAllocations = r.podContainerAllocations(pod, node, ascendSnap, revision)

	markUnconfirmed := func(id string) {
		if meta.UnconfirmedDevices == nil {
			meta.UnconfirmedDevices = map[string]bool{}
		}
		meta.UnconfirmedDevices[id] = true
	}

	for _, u := range allocation.Unreadable {
		if u.DeviceID == "" {
			meta.AllocationUnconfirmed = true
			return
		}
		markUnconfirmed(u.DeviceID)
	}
	if hasInit {
		// Mirror NodeHolders addInitReservations: a phase peak is confirmed when a single
		// authority establishes known slots and memory (unknown compute cores still preserve memory).
		peaks := make(map[string]*podfacts.Occupancy, len(allocation.Peaks))
		for i := range allocation.Peaks {
			peak := &allocation.Peaks[i]
			if peak.DeviceID == "" || peak.Node != pod.Spec.NodeName || peak.NodeUID != allocation.UID {
				continue
			}
			if _, duplicate := peaks[peak.DeviceID]; duplicate {
				peaks[peak.DeviceID] = nil
			} else {
				peaks[peak.DeviceID] = peak
			}
		}
		confirmedByDev := make(map[string]bool, len(peaks))
		for id, peak := range peaks {
			if peak == nil {
				markUnconfirmed(id)
				continue
			}
			slots, memory := peak.Quantities["slots"], peak.Quantities["memory"]
			if slots.Value == nil || memory.Value == nil || slots.Unit != "slots" || memory.Unit != "bytes" {
				markUnconfirmed(id)
				continue
			}
			confirmedByDev[id] = true
		}
		for _, ic := range pod.Spec.InitContainers {
			if allocation.InitReleased && (ic.RestartPolicy == nil || *ic.RestartPolicy != corev1.ContainerRestartPolicyAlways) {
				continue
			}
			for _, d := range meta.ContainerAllocations[ic.Name] {
				if d.UUID != "" && !confirmedByDev[d.UUID] {
					markUnconfirmed(d.UUID)
				}
			}
		}
	}
}

func (r *podRepo) recognizedGPUDispatchResources() map[corev1.ResourceName]struct{} {
	extra := 0
	if r != nil {
		extra = len(r.schedulingResourceNames)
	}
	builtIns := devicecatalog.BuiltinNativeAcceleratorNames()
	out := make(map[corev1.ResourceName]struct{}, extra+len(builtIns))
	if r != nil {
		for name := range r.schedulingResourceNames {
			out[name] = struct{}{}
		}
	}
	for _, builtIn := range builtIns {
		out[corev1.ResourceName(builtIn)] = struct{}{}
	}
	if r != nil && r.factsCatalog != nil {
		if snap := r.factsCatalog.Snapshot(); snap != nil && snap.Loaded() {
			for _, name := range snap.AllResourceNames() {
				out[corev1.ResourceName(name)] = struct{}{}
			}
			for _, dialect := range r.factAllocationDialects() {
				for _, name := range dialect.CatalogResourceNames(snap) {
					out[name] = struct{}{}
				}
			}
		}
	}
	return out
}

func isRecognizedAcceleratorResource(name corev1.ResourceName, recognized map[corev1.ResourceName]struct{}) bool {
	if _, ok := recognized[name]; ok {
		return true
	}
	return devicecatalog.IsBuiltinDynamicAcceleratorResource(string(name))
}

func buildPodContainerSummaries(
	pod *corev1.Pod,
	recognized map[corev1.ResourceName]struct{},
	ascendSnap *devicecatalog.Snapshot,
) []biz.PodContainerSummary {
	out := make([]biz.PodContainerSummary, 0, len(pod.Spec.InitContainers)+len(pod.Spec.Containers))
	appendOne := func(ctr corev1.Container, kind string, idx int) {
		status, detail := schedulingContainerStatus(pod, ctr, kind)
		req := biz.SchedulingContainerRequest{Container: ctr.Name, ContainerKind: kind}
		seenRes := map[corev1.ResourceName]struct{}{}
		for _, resList := range []corev1.ResourceList{ctr.Resources.Requests, ctr.Resources.Limits} {
			for resName, qty := range resList {
				if _, done := seenRes[resName]; done {
					continue
				}
				if !isRecognizedAcceleratorResource(resName, recognized) {
					continue
				}
				if qty.Sign() <= 0 {
					continue
				}
				seenRes[resName] = struct{}{}
				req.Resources = append(req.Resources, schedulingResource(ascendSnap, resName, qty))
			}
		}
		var reqPtr *biz.SchedulingContainerRequest
		if len(req.Resources) > 0 {
			slices.SortFunc(req.Resources, func(a, b biz.SchedulingResource) int {
				return strings.Compare(a.Name, b.Name)
			})
			reqPtr = &req
		}
		out = append(out, biz.PodContainerSummary{
			Name:         ctr.Name,
			Kind:         kind,
			Index:        idx,
			Image:        ctr.Image,
			Status:       status,
			StatusDetail: detail,
			RequestedGPU: reqPtr != nil,
			Request:      reqPtr,
		})
	}
	for i, ctr := range pod.Spec.InitContainers {
		kind := "init"
		if ctr.RestartPolicy != nil && *ctr.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			kind = "sidecar"
		}
		appendOne(ctr, kind, i)
	}
	for i, ctr := range pod.Spec.Containers {
		appendOne(ctr, "regular", i)
	}
	return out
}

// podRoleLabels are framework labels that name a member's role, in lookup order.
var podRoleLabels = []string{
	"training.kubeflow.org/replica-type",
	"training.kubeflow.org/job-role",
	"jobset.sigs.k8s.io/replicatedjob-name",
	"volcano.sh/task-spec",
}

// podRole reads the member's role from the controlling framework's well-known labels.
func podRole(podLabels map[string]string) (role, kind string) {
	if index, ok := podLabels["leaderworkerset.sigs.k8s.io/group-index"]; ok && index != "" {
		return index, biz.PodRoleKindReplicaGroup
	}
	if podLabels["ray.io/node-type"] == "head" {
		return "head", biz.PodRoleKindRole
	}
	if group := podLabels["ray.io/group"]; group != "" {
		return group, biz.PodRoleKindRole
	}
	for _, key := range podRoleLabels {
		if v := podLabels[key]; v != "" {
			return strings.ToLower(v), biz.PodRoleKindRole
		}
	}
	return "", ""
}

// hamiAssigned reports whether HAMi recorded a device assignment for the Pod.
func hamiAssigned(annotations map[string]string) bool {
	if annotations["hami.io/vgpu-node"] != "" {
		return true
	}
	for key, val := range annotations {
		if strings.HasPrefix(key, "hami.io/") && strings.HasSuffix(key, "-devices-allocated") && strings.Trim(val, ";:") != "" {
			return true
		}
	}
	return false
}

func (r *podRepo) podContainerAllocations(pod *corev1.Pod, node *corev1.Node, snapshot *devicecatalog.Snapshot, revision string) map[string]biz.ContainerDevices {
	r.mutex.RLock()
	podInfo := r.pods[pod.UID]
	r.mutex.RUnlock()
	if podInfo == nil || podInfo.ResourceVersion != pod.ResourceVersion || podInfo.AllocationRevision != revision {
		// The allocation listener can lag the Pod store, or the node/catalog can
		// change independently. Decode the immutable inputs used to confirm this Pod.
		podInfo = r.decodePodInfo(pod, node, snapshot)
	}
	out := map[string]biz.ContainerDevices{}
	slots := mergeContainerDevicesBySlot(len(pod.Spec.InitContainers)+len(pod.Spec.Containers), podInfo.Devices)
	for i, devices := range slots {
		if len(devices) == 0 {
			continue
		}
		var name string
		if i < len(pod.Spec.InitContainers) {
			name = pod.Spec.InitContainers[i].Name
		} else {
			name = pod.Spec.Containers[i-len(pod.Spec.InitContainers)].Name
		}
		out[name] = r.interpretContainer(snapshot, &biz.Container{ContainerDevices: devices}).ContainerDevices
	}
	return out
}

func allOrdinaryInitSucceeded(pod *corev1.Pod) bool {
	statuses := make(map[string]*corev1.ContainerStatus, len(pod.Status.InitContainerStatuses))
	for i := range pod.Status.InitContainerStatuses {
		st := &pod.Status.InitContainerStatuses[i]
		statuses[st.Name] = st
	}
	hasOrdinary := false
	for _, ctr := range pod.Spec.InitContainers {
		if ctr.RestartPolicy != nil && *ctr.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			continue
		}
		hasOrdinary = true
		st := statuses[ctr.Name]
		if st == nil || st.State.Terminated == nil || st.State.Terminated.ExitCode != 0 {
			return false
		}
	}
	return hasOrdinary
}
