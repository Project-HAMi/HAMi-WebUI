package data

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/util"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	schedulingGPUIndex         = "scheduling-gpu-candidate"
	schedulingAssignedIndexKey = "hami-assigned"
	hamiNodeLockAnnotation     = "hami.io/mutex.lock"
)

var defaultSchedulingResourceMap = func() map[corev1.ResourceName]struct{} {
	defaults := devicecatalog.DefaultSchedulingFallbackNames()
	m := make(map[corev1.ResourceName]struct{}, len(defaults))
	for _, name := range defaults {
		m[corev1.ResourceName(name)] = struct{}{}
	}
	return m
}()

type schedulingIndexQuery []string

var defaultSchedulingIndexKeys = buildSchedulingIndexKeys(defaultSchedulingResourceMap)

type resolvedSchedulingResources struct {
	catalog   *devicecatalog.Snapshot
	names     map[corev1.ResourceName]struct{}
	indexKeys schedulingIndexQuery
}

func buildSchedulingIndexKeys(names map[corev1.ResourceName]struct{}) schedulingIndexQuery {
	keys := make(schedulingIndexQuery, 0, len(names)+1)
	keys = append(keys, schedulingAssignedIndexKey)
	for name := range names {
		keys = append(keys, string(name))
	}
	return keys
}

func isValidExtendedResourceName(name string) bool {
	return strings.Contains(name, "/") && len(validation.IsQualifiedName(name)) == 0
}

func schedulingResources(config *conf.Scheduling) (map[corev1.ResourceName]struct{}, error) {
	configured := config.GetResourceNames()
	if len(configured) > 64 {
		return nil, fmt.Errorf("scheduling.resource_names supports at most 64 resource names")
	}
	defaults := devicecatalog.DefaultSchedulingFallbackNames()
	result := make(map[corev1.ResourceName]struct{}, len(defaults)+len(configured))
	for _, name := range defaults {
		result[corev1.ResourceName(name)] = struct{}{}
	}
	for _, name := range configured {
		if !isValidExtendedResourceName(name) {
			return nil, fmt.Errorf("scheduling.resource_names contains invalid extended resource name %q", name)
		}
		result[corev1.ResourceName(name)] = struct{}{}
	}
	return result, nil
}

func mergeSchedulingResources(base map[corev1.ResourceName]struct{}, snapshot *devicecatalog.Snapshot) map[corev1.ResourceName]struct{} {
	catalogNames := snapshot.AllResourceNames()
	defaults := devicecatalog.DefaultSchedulingFallbackNames()
	result := make(map[corev1.ResourceName]struct{}, len(defaults)+len(base)+len(catalogNames))
	for _, name := range defaults {
		result[corev1.ResourceName(name)] = struct{}{}
	}
	for name := range base {
		result[name] = struct{}{}
	}
	for _, name := range catalogNames {
		if isValidExtendedResourceName(name) {
			result[corev1.ResourceName(name)] = struct{}{}
		}
	}
	return result
}

func (r *podRepo) deviceCatalogSnapshot() *devicecatalog.Snapshot {
	if r == nil {
		return nil
	}
	if r.factsCatalog != nil {
		return r.factsCatalog.Snapshot()
	}
	return r.ascend.Snapshot()
}

func (r *podRepo) refreshSchedulingResources() {
	if r == nil {
		return
	}
	snap := r.deviceCatalogSnapshot()
	if snap == nil || !snap.Loaded() {
		r.resolvedScheduling.Store(nil)
		return
	}
	names := mergeSchedulingResources(r.schedulingResourceNames, snap)
	r.resolvedScheduling.Store(&resolvedSchedulingResources{
		catalog:   snap,
		names:     names,
		indexKeys: buildSchedulingIndexKeys(names),
	})
}

func (r *podRepo) schedulingResourcesSnapshot() (*devicecatalog.Snapshot, map[corev1.ResourceName]struct{}, schedulingIndexQuery) {
	if r == nil {
		return nil, defaultSchedulingResourceMap, defaultSchedulingIndexKeys
	}
	snap := r.deviceCatalogSnapshot()
	if snap == nil || !snap.Loaded() {
		if len(r.schedulingResourceNames) > 0 {
			if len(r.baseSchedulingIndexKeys) > 0 {
				return snap, r.schedulingResourceNames, r.baseSchedulingIndexKeys
			}
			return snap, r.schedulingResourceNames, buildSchedulingIndexKeys(r.schedulingResourceNames)
		}
		return snap, defaultSchedulingResourceMap, defaultSchedulingIndexKeys
	}
	if cached := r.resolvedScheduling.Load(); cached != nil && cached.catalog == snap {
		return snap, cached.names, cached.indexKeys
	}
	names := mergeSchedulingResources(r.schedulingResourceNames, snap)
	indexKeys := buildSchedulingIndexKeys(names)
	r.resolvedScheduling.Store(&resolvedSchedulingResources{catalog: snap, names: names, indexKeys: indexKeys})
	return snap, names, indexKeys
}

func (r *podRepo) effectiveSchedulingResources() map[corev1.ResourceName]struct{} {
	_, names, _ := r.schedulingResourcesSnapshot()
	return names
}

func (r *podRepo) schedulingCandidate(pod *corev1.Pod) bool {
	return schedulingCandidateWith(pod, r.effectiveSchedulingResources())
}

func schedulingCandidateWith(pod *corev1.Pod, resourceNames map[corev1.ResourceName]struct{}) bool {
	if pod == nil {
		return false
	}
	// Also index Pods that already hold a HAMi assignment.
	if pod.Annotations[util.AssignedNodeAnnotations] != "" {
		return true
	}
	for _, containers := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for _, ctr := range containers {
			for _, resList := range []corev1.ResourceList{ctr.Resources.Requests, ctr.Resources.Limits} {
				for name, value := range resList {
					if _, ok := resourceNames[name]; ok && value.Sign() > 0 {
						return true
					}
				}
			}
		}
	}
	return false
}

// schedulingPodIndexKeys is a pure function of pod so client-go's indexer can
// always remove stale keys even when the active device catalog changes.
func schedulingPodIndexKeys(pod *corev1.Pod) []string {
	if pod == nil {
		return nil
	}
	var (
		keys []string
		seen map[string]struct{}
	)
	addKey := func(key string) {
		if seen == nil {
			seen = make(map[string]struct{}, 4)
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	if pod.Annotations[util.AssignedNodeAnnotations] != "" {
		addKey(schedulingAssignedIndexKey)
	}
	for _, containers := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for _, ctr := range containers {
			for _, resList := range []corev1.ResourceList{ctr.Resources.Requests, ctr.Resources.Limits} {
				for name, value := range resList {
					if value.Sign() > 0 && strings.Contains(string(name), "/") {
						addKey(string(name))
					}
				}
			}
		}
	}
	return keys
}

// schedulingIndex serves both Pod storage (pure extended-resource keys) and
// single-read-lock multi-key union lookups via client-go Indexer.Index using a
// synthetic schedulingIndexQuery key list.
func (r *podRepo) schedulingIndex(obj interface{}) ([]string, error) {
	switch v := obj.(type) {
	case schedulingIndexQuery:
		return v, nil
	case *corev1.Pod:
		return schedulingPodIndexKeys(v), nil
	default:
		return nil, nil
	}
}

func hasHAMiDeviceAdmissionEvidence(message string) bool {
	lower := strings.ToLower(message)
	if lower == "" {
		return false
	}
	for _, marker := range []string{
		"no binding pod found",
		"device number not matched",
		"mig-parted",
		"numa refit",
		"no available slice device found for annotated gpu",
		"no realised mig allocation found for pod",
		"resolve allocated nvidia devices",
		"record mig runtime placement",
		"hami.io/",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isDeviceAdmissionFailed(pod *corev1.Pod) bool {
	if pod == nil || pod.Status.Phase != corev1.PodFailed {
		return false
	}
	return pod.Status.Reason == "UnexpectedAdmissionError" ||
		strings.TrimSpace(pod.Annotations[util.BindPhaseAnnotation]) == "failed"
}

func isHAMiDeviceAdmissionFailure(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	if strings.TrimSpace(pod.Annotations[util.BindPhaseAnnotation]) == "failed" {
		return true
	}
	return pod.Status.Reason == "UnexpectedAdmissionError" && hasHAMiDeviceAdmissionEvidence(pod.Status.Message)
}

func schedulingStage(pod *corev1.Pod) string {
	if pod.DeletionTimestamp != nil {
		return "terminating"
	}
	if isDeviceAdmissionFailed(pod) {
		return "allocation_failed"
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return "finished"
	}
	// Proves assignment, not which scheduler made it.
	if pod.Spec.NodeName != "" {
		return "bound"
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionTrue {
			return "unknown"
		}
	}
	if pod.Status.Phase != "" && pod.Status.Phase != corev1.PodPending {
		return "unknown"
	}
	if len(pod.Spec.SchedulingGates) > 0 {
		return "gated"
	}
	return "waiting"
}

func (r *podRepo) ListSchedulingPods(ctx context.Context) ([]*biz.SchedulingPod, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snapshot, resourceNames, indexKeys := r.schedulingResourcesSnapshot()
	// Query the union of assignment and active resource keys under a single
	// informer read lock so a recreated same-name Pod cannot appear twice.
	objects, err := r.podIndexer.Index(schedulingGPUIndex, indexKeys)
	if err != nil {
		return nil, err
	}
	result := make([]*biz.SchedulingPod, 0, len(objects))
	for _, obj := range objects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pod := obj.(*corev1.Pod)
		// A finished Pod holds no allocation, as in the allocation list.
		// Retain non-deleting device-plugin admission failures (UnexpectedAdmissionError /
		// bind-phase=failed) so they remain directly diagnosable instead of vanishing.
		if biz.IsPodInTerminatedState(pod) && (pod.DeletionTimestamp != nil || !isDeviceAdmissionFailed(pod)) {
			continue
		}
		stage := schedulingStage(pod)
		if pod.Spec.NodeName != "" || stage == "waiting" || stage == "gated" || stage == "unknown" || stage == "allocation_failed" {
			result = append(result, r.schedulingPodViewWith(pod, false, snapshot, resourceNames))
		}
	}
	sort.Slice(result, func(i, j int) bool {
		a, b := result[i], result[j]
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.UID < b.UID
	})
	return result, nil
}

func (r *podRepo) checkedSchedulingPodWith(namespace, name, uid string, resourceNames map[corev1.ResourceName]struct{}) (*corev1.Pod, error) {
	if namespace == "" || name == "" || uid == "" {
		return nil, kratoserrors.BadRequest("POD_IDENTITY_REQUIRED", "namespace, name and uid are required")
	}
	pod, err := r.podLister.Pods(namespace).Get(name)
	if apierrors.IsNotFound(err) {
		return nil, kratoserrors.NotFound("POD_NOT_FOUND", "The selected Pod is no longer available")
	}
	if err != nil {
		return nil, err
	}
	if string(pod.UID) != uid {
		return nil, kratoserrors.Conflict("POD_RECREATED", "A different Pod now uses this name")
	}
	if !schedulingCandidateWith(pod, resourceNames) {
		return nil, kratoserrors.NotFound("GPU_POD_NOT_FOUND", "The selected Pod does not request a configured GPU resource")
	}
	return pod, nil
}

func (r *podRepo) GetSchedulingPod(ctx context.Context, namespace, name, uid string) (*biz.SchedulingDetail, error) {
	_, initialResources, _ := r.schedulingResourcesSnapshot()
	if _, err := r.checkedSchedulingPodWith(namespace, name, uid, initialResources); err != nil {
		return nil, err
	}
	events, err := r.schedulingEvents.get(ctx, namespace, uid)
	if err != nil {
		return nil, err
	}
	// Recheck the Pod and render its detail against one consistent catalog snapshot.
	snapshot, resourceNames, _ := r.schedulingResourcesSnapshot()
	pod, err := r.checkedSchedulingPodWith(namespace, name, uid, resourceNames)
	if err != nil {
		return nil, err
	}
	view := r.schedulingPodViewWith(pod, true, snapshot, resourceNames)
	enrichSchedulingPodFromEvents(view, pod, events)
	view.FinalizeDiagnosis()
	targetNodeUID, nodeLock := r.observeTargetNodeEvidence(pod, view)
	return &biz.SchedulingDetail{
		Pod:           view,
		Events:        events,
		TargetNodeUID: targetNodeUID,
		NodeLock:      nodeLock,
	}, nil
}

func (r *podRepo) schedulingPod(pod *corev1.Pod) *biz.SchedulingPod {
	return r.schedulingPodView(pod, true)
}

func (r *podRepo) schedulingPodView(pod *corev1.Pod, detail bool) *biz.SchedulingPod {
	snapshot, resourceNames, _ := r.schedulingResourcesSnapshot()
	return r.schedulingPodViewWith(pod, detail, snapshot, resourceNames)
}

func (r *podRepo) schedulingPodViewWith(pod *corev1.Pod, detail bool, snapshot *devicecatalog.Snapshot, resourceNames map[corev1.ResourceName]struct{}) *biz.SchedulingPod {
	preallocatedNode := strings.TrimSpace(pod.Annotations[util.AssignedNodeAnnotations])
	bindPhase := strings.TrimSpace(pod.Annotations[util.BindPhaseAnnotation])
	result := &biz.SchedulingPod{
		Name: pod.Name, Namespace: pod.Namespace, UID: string(pod.UID),
		CreatedAt: pod.CreationTimestamp.Time, SchedulerName: pod.Spec.SchedulerName,
		NodeName: pod.Spec.NodeName, Stage: schedulingStage(pod), ReasonSource: "unknown",
		Preallocated:     preallocatedNode != "",
		PreallocatedNode: preallocatedNode,
		BindPhase:        bindPhase,
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled {
			message, truncated := boundedSchedulingText(condition.Message, 16*1024)
			result.Condition = &biz.SchedulingCondition{Status: string(condition.Status), Reason: condition.Reason,
				Message: message, TransitionAt: condition.LastTransitionTime.Time, MessageTruncated: truncated}
			if result.Stage == "waiting" && condition.Status == corev1.ConditionFalse {
				if result.PreallocatedNode != "" && condition.Reason == "SchedulerError" && isBindFailureConditionMessage(message) {
					if lockedNode, ok := extractBindMessageNode(message); !ok || lockedNode == result.PreallocatedNode {
						result.BindFailureMessage = message
					}
				}
				parsed := parseSchedulingMessage(condition.Message, pod.Spec.SchedulerName, resourceNames)
				result.TotalNodes = parsed.TotalNodes
				result.ReasonCodes = parsed.ReasonCodes
				result.ReasonSource = parsed.ReasonSource
				result.ReasonBreakdown = parsed.Breakdown
				result.HasUnrecognizedClauses = parsed.HasUnrecognizedClause
			}
			break
		}
	}
	for _, gate := range pod.Spec.SchedulingGates {
		result.Gates = append(result.Gates, gate.Name)
	}
	if result.Stage == "allocation_failed" {
		if pod.Status.Reason == "UnexpectedAdmissionError" {
			result.ReasonCodes = []string{"UnexpectedAdmissionError"}
			if isHAMiDeviceAdmissionFailure(pod) {
				result.ReasonSource = "hami"
			} else {
				result.ReasonSource = "kubernetes"
			}
		} else if isHAMiDeviceAdmissionFailure(pod) {
			result.ReasonSource = "hami"
		}
		if msg := strings.TrimSpace(pod.Status.Message); msg != "" {
			result.BindFailureMessage, _ = boundedSchedulingText(msg, 16*1024)
		}
		if pod.Status.StartTime != nil {
			result.BindFailureAt = pod.Status.StartTime.Time
		}
	}
	if result.Stage == "gated" {
		result.ReasonCodes, result.ReasonSource = []string{"SchedulingGated"}, "kubernetes"
	} else if result.Stage == "waiting" && len(result.ReasonCodes) == 0 {
		result.ReasonCodes = []string{"NoFeedback"}
	}
	vnpuMode := pod.Annotations[ascend.VNPUModeAnnotation]
	for _, ctr := range pod.Spec.Containers {
		if request := schedulingContainerRequestWith(ctr, "regular", snapshot, resourceNames, vnpuMode); len(request.Resources) > 0 {
			request.Status, request.StatusDetail = schedulingContainerStatus(pod, ctr, "regular")
			result.Requests = append(result.Requests, request)
		}
	}
	for _, ctr := range pod.Spec.InitContainers {
		kind := "init"
		if ctr.RestartPolicy != nil && *ctr.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			kind = "sidecar"
		}
		if request := schedulingContainerRequestWith(ctr, kind, snapshot, resourceNames, vnpuMode); len(request.Resources) > 0 {
			request.Status, request.StatusDetail = schedulingContainerStatus(pod, ctr, kind)
			result.Requests = append(result.Requests, request)
		}
	}
	if detail {
		result.Constraints = schedulingConstraints(pod, snapshot)
	}
	if result.NodeName != "" {
		r.mutex.RLock()
		if allocated, ok := r.pods[pod.UID]; ok {
			for _, ctr := range allocated.Ctrs {
				if len(ctr.ContainerDevices) > 0 {
					result.AllocatedContainers = append(result.AllocatedContainers, ctr.Name)
				}
			}
		}
		r.mutex.RUnlock()
	}
	result.FinalizeDiagnosis()
	return result
}

func schedulingContainerStatus(pod *corev1.Pod, ctr corev1.Container, kind string) (string, *biz.ContainerStatusDetail) {
	statuses := pod.Status.ContainerStatuses
	if kind != "regular" {
		statuses = pod.Status.InitContainerStatuses
	}
	var observed *corev1.ContainerStatus
	for i := range statuses {
		if statuses[i].Name == ctr.Name {
			observed = &statuses[i]
			break
		}
	}
	if kind == "regular" {
		return classifyContainerStatus(pod, observed)
	}
	statePod := *pod
	if kind == "sidecar" {
		statePod.Spec.RestartPolicy = corev1.RestartPolicyAlways
	} else if observed != nil && observed.State.Terminated != nil && observed.State.Terminated.ExitCode == 0 {
		// A completed ordinary init container is not restarted by Pod Always.
		statePod.Spec.RestartPolicy = corev1.RestartPolicyNever
	}
	status, detail := classifyContainerStatus(&statePod, observed)
	if kind == "init" && status == biz.ContainerStatusNotReady && observed != nil && observed.State.Running != nil {
		// Init containers have no readiness probe; not Ready while running is normal.
		status, detail.Ready = biz.ContainerStatusSuccess, nil
	}
	return status, detail
}

// schedulingContainerRequestWith matches HAMi's resource precedence by reading
// Limits first and falling back to Requests for omitted keys.
func schedulingContainerRequestWith(ctr corev1.Container, kind string, snapshot *devicecatalog.Snapshot, resourceNames map[corev1.ResourceName]struct{}, vnpuMode string) biz.SchedulingContainerRequest {
	result := biz.SchedulingContainerRequest{Container: ctr.Name, ContainerKind: kind}
	var seen map[corev1.ResourceName]struct{}
	for name, quantity := range ctr.Resources.Limits {
		if _, ok := resourceNames[name]; !ok {
			continue
		}
		if seen == nil {
			seen = make(map[corev1.ResourceName]struct{}, len(ctr.Resources.Limits))
		}
		seen[name] = struct{}{}
		result.Resources = append(result.Resources, schedulingResource(snapshot, name, quantity))
	}
	for name, quantity := range ctr.Resources.Requests {
		if _, ok := resourceNames[name]; !ok {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		result.Resources = append(result.Resources, schedulingResource(snapshot, name, quantity))
	}
	// Without an explicit mode, HAMi can resolve the request per candidate node.
	if vnpuMode == ascend.ModeTemplate && snapshot.Loaded() {
		for i := range result.Resources {
			item := &result.Resources[i]
			if item.Vendor == "Ascend" && item.Kind == "memory" {
				item.AscendTemplate = schedulingAscendTemplate(snapshot, ctr.Resources.Limits, item.Name, item.Value)
			}
		}
	}
	sort.Slice(result.Resources, func(i, j int) bool { return result.Resources[i].Name < result.Resources[j].Name })
	return result
}

func schedulingAscendTemplate(snapshot *devicecatalog.Snapshot, limits corev1.ResourceList, memoryName, valueMiB string) *biz.SchedulingAscendTemplate {
	if _, declared := limits[corev1.ResourceName(memoryName)]; !declared {
		return nil
	}
	// HAMi selects the final template using allocated memory after memoryFactor.
	memory, err := strconv.ParseInt(valueMiB, 10, 64)
	if err != nil || memory <= 0 {
		return nil
	}

	var model *devicecatalog.AscendModel
	var count resource.Quantity
	for _, candidate := range snapshot.Ascend {
		request, declared := limits[corev1.ResourceName(candidate.ResourceName)]
		if candidate.ResourceMemoryName != memoryName || !declared || request.Sign() <= 0 {
			continue
		}
		if model != nil {
			return nil
		}
		model, count = &candidate, request
	}
	devices, exact := count.AsInt64()
	// HAMi can expand a one-device Ascend910C SuperPod request to two NPUs.
	if model == nil || !exact || (devices != 1 && (devices != 2 || !model.PairsModules())) || memory == model.MemoryAllocatable {
		return nil
	}

	var matched *devicecatalog.AscendTemplate
	for _, template := range model.Templates {
		if template.Memory != memory {
			continue
		}
		if matched != nil {
			return nil
		}
		matched = &template
	}
	if matched == nil {
		return nil
	}

	result := &biz.SchedulingAscendTemplate{Name: matched.Name}
	if matched.AICore <= model.AICore {
		if percent, known := model.ComputeShare(*matched); known {
			result.AICorePercent = &percent
		}
	}
	return result
}

func schedulingResource(snapshot *devicecatalog.Snapshot, name corev1.ResourceName, quantity resource.Quantity) biz.SchedulingResource {
	raw := biz.SchedulingResource{Name: string(name), Value: quantity.String(), Kind: "raw"}
	// Loaded HAMi device-config is authoritative for every key it declares: when a
	// configured key intentionally omits display metadata (e.g. non-percent core counts
	// or profile/slice resources), keep it raw rather than falling back to defaults.
	var (
		meta devicecatalog.ResourceMeta
		ok   bool
	)
	if m, found := snapshot.LookupResource(string(name)); found {
		meta, ok = m, true
	} else if !snapshot.HasResource(string(name)) {
		if m, found := devicecatalog.LookupFallbackResource(string(name)); found {
			meta, ok = m, true
		}
	}
	if !ok {
		return raw
	}
	val, structured := formatStructuredSchedulingValue(meta, quantity)
	if !structured {
		return raw
	}
	return biz.SchedulingResource{
		Name:   string(name),
		Value:  val,
		Unit:   meta.Unit,
		Kind:   meta.Kind,
		Vendor: meta.Vendor,
	}
}

func formatStructuredSchedulingValue(meta devicecatalog.ResourceMeta, quantity resource.Quantity) (string, bool) {
	if meta.Kind != "memory" || (meta.MemoryFactor <= 1 && !meta.AllowQuantityUnit) {
		return quantity.AsDec().String(), true
	}
	v, valid := quantity.AsInt64()
	if !valid || v < 0 {
		return "", false
	}
	if quantity.Format == resource.BinarySI {
		if !meta.AllowQuantityUnit {
			return "", false
		}
		const bytesPerMiB = 1024 * 1024
		if v%bytesPerMiB != 0 {
			return "", false
		}
		mib := v / bytesPerMiB
		if mib > math.MaxInt32 {
			return "", false
		}
		return strconv.FormatInt(mib, 10), true
	}
	if meta.AllowQuantityUnit {
		// DecimalSI/DecimalExponent quantities that canonicalize with a letter suffix
		// (e.g. 1048576000 -> "1048576k", "1G", "1e3") cannot be distinguished from
		// explicit decimal units after Quantity canonicalization; keep them raw.
		if strings.IndexFunc(quantity.String(), func(r rune) bool {
			return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		}) >= 0 {
			return "", false
		}
	}
	factor := int64(meta.MemoryFactor)
	if factor <= 1 {
		return strconv.FormatInt(v, 10), true
	}
	if v > int64(math.MaxInt32)/factor {
		return "", false
	}
	return strconv.FormatInt(v*factor, 10), true
}

type deviceConstraintSpec struct {
	name string
	kind string
}

var knownDeviceConstraintAnnotations = []deviceConstraintSpec{
	{"nvidia.com/use-gputype", "useGpuType"},
	{"nvidia.com/nouse-gputype", "noUseGpuType"},
	{"nvidia.com/use-gpuuuid", "useGpuUuid"},
	{"nvidia.com/nouse-gpuuuid", "noUseGpuUuid"},
	{"nvidia.com/vgpu-mode", "vgpuMode"},
	{"nvidia.com/numa-bind", "numaBind"},
	{"huawei.com/vnpu-mode", "vnpuMode"},
	{"hygon.com/use-gpuuuid", "useGpuUuid"},
	{"hygon.com/nouse-gpuuuid", "noUseGpuUuid"},
	{"cambricon.com/use-mlutype", "useGpuType"},
	{"cambricon.com/nouse-mlutype", "noUseGpuType"},
	{"cambricon.com/use-gpuuuid", "useGpuUuid"},
	{"cambricon.com/nouse-gpuuuid", "noUseGpuUuid"},
	{"amd.com/use-gputype", "useGpuType"},
	{"amd.com/nouse-gputype", "noUseGpuType"},
	{"amd.com/use-gpu-uuid", "useGpuUuid"},
	{"amd.com/nouse-gpu-uuid", "noUseGpuUuid"},
	{"amd.com/link-bind", "linkBind"},
	{"metax-tech.com/use-gpuuuid", "useGpuUuid"},
	{"metax-tech.com/nouse-gpuuuid", "noUseGpuUuid"},
	{"metax-tech.com/sgpu-qos-policy", "sgpuQosPolicy"},
	{"metax-tech.com/sgpu-app-class", "sgpuAppClass"},
	{"mthreads.ai/use-gpuuuid", "useGpuUuid"},
	{"mthreads.ai/nouse-gpuuuid", "noUseGpuUuid"},
	{"baidu.com/use-gpuuuid", "useGpuUuid"},
	{"baidu.com/nouse-gpuuuid", "noUseGpuUuid"},
	{"birentech.com/use-biren", "useGpuType"},
	{"birentech.com/nouse-biren", "noUseGpuType"},
	{"birentech.com/use-gpuuuid", "useGpuUuid"},
	{"birentech.com/nouse-gpuuuid", "noUseGpuUuid"},
	{"vastaitech.com/use-va", "useGpuType"},
	{"vastaitech.com/nouse-va", "noUseGpuType"},
	{"vastaitech.com/use-gpuuuid", "useGpuUuid"},
	{"vastaitech.com/nouse-gpuuuid", "noUseGpuUuid"},
	{"enflame.com/use-gpuuuid", "useGpuUuid"},
	{"enflame.com/nouse-gpuuuid", "noUseGpuUuid"},
	{"aws.amazon.com/use-neuron-uuid", "useGpuUuid"},
	{"aws.amazon.com/nouse-neuron-uuid", "noUseGpuUuid"},
	{"hami.io/node-scheduler-policy", "nodePolicy"},
	{"hami.io/gpu-scheduler-policy", "gpuPolicy"},
	{"hami.io/numa-alignment", "numaAlignment"},
}

func dynamicHAMiUUIDConstraintKind(key string) string {
	if !strings.HasSuffix(key, "-uuid") {
		return ""
	}
	if strings.HasPrefix(key, "hami.io/use-") && len(key) > len("hami.io/use--uuid") {
		return "useGpuUuid"
	}
	if strings.HasPrefix(key, "hami.io/no-use-") && len(key) > len("hami.io/no-use--uuid") {
		return "noUseGpuUuid"
	}
	return ""
}

func schedulingConstraints(pod *corev1.Pod, snapshot *devicecatalog.Snapshot) []biz.SchedulingConstraint {
	result := make([]biz.SchedulingConstraint, 0)
	for key, value := range pod.Spec.NodeSelector {
		result = append(result, biz.SchedulingConstraint{Name: "nodeSelector." + key, Value: value})
	}
	seenAnno := make(map[string]struct{}, len(knownDeviceConstraintAnnotations)+2)
	addConstraintAnno := func(name, kind string) {
		if _, dup := seenAnno[name]; dup {
			return
		}
		seenAnno[name] = struct{}{}
		if value := pod.Annotations[name]; value != "" {
			result = append(result, biz.SchedulingConstraint{Name: name, Value: value, Kind: kind})
		}
	}
	for _, spec := range knownDeviceConstraintAnnotations {
		addConstraintAnno(spec.name, spec.kind)
	}
	if prefix := snapshot.HygonResourcePrefix(); prefix != "" {
		addConstraintAnno("hygon.com/use-"+prefix+"type", "useGpuType")
		addConstraintAnno("hygon.com/nouse-"+prefix+"type", "noUseGpuType")
	} else {
		// Without an explicit resourcePrefix in device-config, surface candidate
		// Hygon model annotations as raw constraints instead of active model
		// links derived from an unverified prefix guess.
		addConstraintAnno("hygon.com/use-hcutype", "")
		addConstraintAnno("hygon.com/nouse-hcutype", "")
		addConstraintAnno("hygon.com/use-dcutype", "")
		addConstraintAnno("hygon.com/nouse-dcutype", "")
	}
	for key, value := range pod.Annotations {
		if value == "" {
			continue
		}
		if _, dup := seenAnno[key]; dup {
			continue
		}
		if kind := dynamicHAMiUUIDConstraintKind(key); kind != "" {
			result = append(result, biz.SchedulingConstraint{Name: key, Value: value, Kind: kind})
		}
	}
	appendJSON := func(name string, value interface{}) {
		if data, err := json.Marshal(value); err == nil {
			result = append(result, biz.SchedulingConstraint{Name: name, Value: string(data)})
		}
	}
	if pod.Spec.Affinity != nil {
		appendJSON("affinity", pod.Spec.Affinity)
	}
	if len(pod.Spec.Tolerations) > 0 {
		appendJSON("tolerations", pod.Spec.Tolerations)
	}
	if len(pod.Spec.TopologySpreadConstraints) > 0 {
		appendJSON("topologySpreadConstraints", pod.Spec.TopologySpreadConstraints)
	}
	if pod.Spec.PriorityClassName != "" {
		result = append(result, biz.SchedulingConstraint{Name: "priorityClassName", Value: pod.Spec.PriorityClassName})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func isTrustedFailedSchedulingSource(pod *biz.SchedulingPod, src string) bool {
	if pod == nil || src == "" {
		return false
	}
	sched := strings.TrimSpace(pod.SchedulerName)
	if sched == "" {
		sched = corev1.DefaultSchedulerName
	}
	if src == sched {
		return true
	}
	return sched == corev1.DefaultSchedulerName && src == "kube-scheduler"
}

// isTrustedHAMiExtenderSource verifies a HAMi-specific event (FilteringFailed / BindingFailed).
// HAMi records its configurable --scheduler-name as EventSource.Component, which may differ
// from Pod.spec.schedulerName when deployed as an extender behind default-scheduler or a custom
// scheduler profile. Allow non-matching sources only when corroborated by HAMi Pod state or a
// trusted FailedScheduling event from Pod.spec.schedulerName (never on an unwatched NoFeedback Pod).
func isTrustedHAMiExtenderSource(pod *biz.SchedulingPod, src string, hasTrustedFailedScheduling bool) bool {
	if pod == nil || src == "" {
		return false
	}
	sched := strings.TrimSpace(pod.SchedulerName)
	if sched == "" {
		sched = corev1.DefaultSchedulerName
	}
	if src == sched {
		return true
	}
	if (sched == corev1.DefaultSchedulerName || sched == "hami-scheduler") && (src == "hami-scheduler" || src == "HAMi") {
		return true
	}
	return hasTrustedFailedScheduling || pod.PreallocatedNode != "" || pod.BindPhase != "" || pod.ReasonSource == "hami" || pod.ReasonSource == "mixed"
}

var bindMessageNodePattern = regexp.MustCompile(`(?i)\b(?:node\s+([a-z0-9](?:[a-z0-9.-]*[a-z0-9])?)\s+(?:has been locked|is locked|lock\b|to be unlocked)|node=([a-z0-9](?:[a-z0-9.-]*[a-z0-9])?))`)

func extractBindMessageNode(message string) (string, bool) {
	match := bindMessageNodePattern.FindStringSubmatch(message)
	if match == nil {
		return "", false
	}
	if match[1] != "" {
		return match[1], true
	}
	if match[2] != "" {
		return match[2], true
	}
	return "", false
}

func bindMessagesCorrespond(a, b string) bool {
	sa := strings.TrimSpace(a)
	sb := strings.TrimSpace(b)
	if sa == "" || sb == "" {
		return false
	}
	return sa == sb || strings.Contains(sa, sb) || strings.Contains(sb, sa)
}

func isBindFailureConditionMessage(message string) bool {
	trimmed := strings.TrimSpace(message)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if biz.HasBindNodeLockEvidence(lower) {
		return true
	}
	if strings.Contains(lower, "binding rejected") ||
		strings.Contains(lower, "failed to bind") ||
		strings.Contains(lower, "error binding") {
		return true
	}
	return isBindEndpointTransportError(trimmed)
}

func parseHAMiAssignedTime(rawPod *corev1.Pod) (time.Time, bool) {
	if rawPod == nil {
		return time.Time{}, false
	}
	raw := strings.TrimSpace(rawPod.Annotations[util.AssignedTimeAnnotations])
	if raw == "" {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || sec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(sec, 0).UTC(), true
}

func bindFailureMatchesCurrentReservation(rawPod *corev1.Pod, pod *biz.SchedulingPod, latestBindFail *biz.SchedulingEvent) bool {
	if pod == nil || latestBindFail == nil {
		return false
	}
	if pod.PreallocatedNode == "" {
		return true
	}
	if eventNode, ok := extractBindMessageNode(latestBindFail.Message); ok && eventNode != pod.PreallocatedNode {
		return false
	}
	assignedAt, hasAssignedAt := parseHAMiAssignedTime(rawPod)
	if hasAssignedAt {
		if latestBindFail.LastObservedAt.Before(assignedAt) {
			return false
		}
		if latestBindFail.LastObservedAt.After(assignedAt) {
			return true
		}
	}
	// Same-second reservation or missing hami.io/vgpu-time: require current bind-failure
	// condition corroboration for the same failure rather than attributing an unrelated event.
	condMsg := strings.TrimSpace(pod.BindFailureMessage)
	if condMsg == "" {
		return false
	}
	if bindMessagesCorrespond(condMsg, latestBindFail.Message) {
		return true
	}
	evNode, evHasNode := extractBindMessageNode(latestBindFail.Message)
	condNode, condHasNode := extractBindMessageNode(condMsg)
	return evHasNode && condHasNode && evNode == pod.PreallocatedNode && condNode == pod.PreallocatedNode
}

func preferBindFailureEvent(pod *biz.SchedulingPod, current, candidate *biz.SchedulingEvent) bool {
	if candidate == nil {
		return false
	}
	if current == nil || candidate.LastObservedAt.After(current.LastObservedAt) {
		return true
	}
	if !candidate.LastObservedAt.Equal(current.LastObservedAt) {
		return false
	}
	return bindMessagesCorrespond(pod.BindFailureMessage, candidate.Message) &&
		!bindMessagesCorrespond(pod.BindFailureMessage, current.Message)
}

func enrichSchedulingPodFromEvents(pod *biz.SchedulingPod, rawPod *corev1.Pod, events biz.SchedulingEvents) {
	if pod == nil || events.Status != "available" || len(events.Items) == 0 {
		return
	}
	var (
		latestFeedback             time.Time
		latestBindFail             *biz.SchedulingEvent
		latestBindSucceedAt        time.Time
		latestRefitFail            *biz.SchedulingEvent
		latestAdmissionFail        *biz.SchedulingEvent
		latestFilterAt             time.Time
		latestFilterSucceedAt      time.Time
		hasTrustedFailedScheduling bool
	)
	// Pass 1: trusted FailedScheduling strictly from Pod.spec.schedulerName.
	for i := range events.Items {
		ev := &events.Items[i]
		if ev.Reason != "FailedScheduling" {
			continue
		}
		if !isTrustedFailedSchedulingSource(pod, strings.TrimSpace(ev.Source)) {
			continue
		}
		hasTrustedFailedScheduling = true
		if ev.LastObservedAt.After(latestFeedback) {
			latestFeedback = ev.LastObservedAt
		}
	}
	// Pass 2: HAMi-specific FilteringFailed, FilteringSucceed, BindingFailed, BindingSucceed,
	// NumaRefitFailed, and kubelet UnexpectedAdmissionError events.
	for i := range events.Items {
		ev := &events.Items[i]
		src := strings.TrimSpace(ev.Source)
		switch ev.Reason {
		case "FilteringFailed":
			if !isTrustedHAMiExtenderSource(pod, src, hasTrustedFailedScheduling) {
				continue
			}
			if ev.LastObservedAt.After(latestFeedback) {
				latestFeedback = ev.LastObservedAt
			}
			if ev.LastObservedAt.After(latestFilterAt) {
				latestFilterAt = ev.LastObservedAt
			}
		case "FilteringSucceed":
			if !isTrustedHAMiExtenderSource(pod, src, hasTrustedFailedScheduling) {
				continue
			}
			if ev.LastObservedAt.After(latestFilterSucceedAt) {
				latestFilterSucceedAt = ev.LastObservedAt
			}
		case "BindingFailed":
			if !isTrustedHAMiExtenderSource(pod, src, hasTrustedFailedScheduling) {
				continue
			}
			if pod.PreallocatedNode != "" {
				if eventNode, ok := extractBindMessageNode(ev.Message); ok && eventNode != pod.PreallocatedNode {
					continue
				}
			}
			if preferBindFailureEvent(pod, latestBindFail, ev) {
				latestBindFail = ev
			}
		case "BindingSucceed":
			if !isTrustedHAMiExtenderSource(pod, src, hasTrustedFailedScheduling) {
				continue
			}
			if ev.LastObservedAt.After(latestBindSucceedAt) {
				latestBindSucceedAt = ev.LastObservedAt
			}
		case "NumaRefitFailed":
			if !isTrustedHAMiExtenderSource(pod, src, hasTrustedFailedScheduling) {
				continue
			}
			if latestRefitFail == nil || ev.LastObservedAt.After(latestRefitFail.LastObservedAt) {
				latestRefitFail = ev
			}
		case "UnexpectedAdmissionError":
			if src == "kubelet" || strings.HasPrefix(src, "kubelet") {
				if latestAdmissionFail == nil || ev.LastObservedAt.After(latestAdmissionFail.LastObservedAt) {
					latestAdmissionFail = ev
				}
			}
		}
	}
	if !latestFeedback.IsZero() {
		pod.LastFeedbackAt = latestFeedback
	}
	// Historical BindingFailed never overrides a bound Pod or a later allocation failure on another node.
	// Allocation-stage failures only consume post-bind evidence (UnexpectedAdmissionError / NumaRefitFailed).
	if pod.Stage == "allocation_failed" || (pod.NodeName != "" && pod.BindPhase == "failed") {
		var chosen *biz.SchedulingEvent
		for _, candidate := range []*biz.SchedulingEvent{latestAdmissionFail, latestRefitFail} {
			if candidate == nil {
				continue
			}
			if !latestBindSucceedAt.IsZero() && candidate.LastObservedAt.Before(latestBindSucceedAt) {
				continue
			}
			if chosen == nil || candidate.LastObservedAt.After(chosen.LastObservedAt) {
				chosen = candidate
			}
		}
		if chosen != nil {
			if chosen.LastObservedAt.After(pod.BindFailureAt) {
				pod.BindFailureAt = chosen.LastObservedAt
			}
			if pod.BindFailureMessage == "" && strings.TrimSpace(chosen.Message) != "" {
				pod.BindFailureMessage = chosen.Message
			}
		}
	} else if pod.NodeName == "" && pod.Stage == "waiting" && latestBindFail != nil {
		if !latestBindSucceedAt.After(latestBindFail.LastObservedAt) &&
			!latestFilterAt.After(latestBindFail.LastObservedAt) &&
			!latestFilterSucceedAt.After(latestBindFail.LastObservedAt) &&
			bindFailureMatchesCurrentReservation(rawPod, pod, latestBindFail) {
			pod.BindFailureAt = latestBindFail.LastObservedAt
			pod.BindFailureMessage = latestBindFail.Message
		} else if pod.PreallocatedNode != "" && bindMessagesCorrespond(pod.BindFailureMessage, latestBindFail.Message) {
			// A stale BindingFailed from a previous attempt matches the lingering condition message;
			// clear it so the new reservation is not misdiagnosed as bind_failed.
			assignedAt, hasAssignedAt := parseHAMiAssignedTime(rawPod)
			if (hasAssignedAt && latestBindFail.LastObservedAt.Before(assignedAt)) ||
				latestFilterSucceedAt.After(latestBindFail.LastObservedAt) {
				pod.BindFailureMessage = ""
			}
		}
	}
}

// observeTargetNodeEvidence looks up the Pod's verifiable target node (spec.nodeName
// or hami.io/vgpu-node preallocation annotation) in the existing Node Informer cache
// and validates node-instance generation via podfacts.NodeAssignment before exposing
// a target node UID or live hami.io/mutex.lock annotation.
// It never infers node identity from historical event text and never attributes a
// lock written before a recreated same-name Pod existed to that new Pod.
func (r *podRepo) observeTargetNodeEvidence(rawPod *corev1.Pod, pod *biz.SchedulingPod) (string, *biz.SchedulingNodeLock) {
	if r == nil || r.nodeLister == nil || rawPod == nil || pod == nil {
		return "", nil
	}
	targetNode := ""
	var allocations []podfacts.AllocationSnapshot
	switch {
	case rawPod.Spec.NodeName != "":
		targetNode = rawPod.Spec.NodeName
	case pod.PreallocatedNode != "":
		targetNode = pod.PreallocatedNode
		allocations = []podfacts.AllocationSnapshot{{HasAllocationEvidence: true}}
	default:
		return "", nil
	}
	node, err := r.nodeLister.Get(targetNode)
	if err != nil || node == nil || node.UID == "" {
		return "", nil
	}
	var prior podfacts.NodeAssignment
	if r.facts != nil && rawPod.UID != "" {
		prior = r.facts.NodeAssignment(rawPod.UID)
	}
	observed, conflict := prior.Observe(rawPod, node, allocations)
	if conflict || observed.UID == "" || observed.UID != node.UID {
		return "", nil
	}
	if !hasStrictSecondNodeProof(rawPod, node) {
		return "", nil
	}
	targetUID := string(observed.UID)
	inBindOrAlloc := pod.Stage == "allocation_failed" ||
		pod.BindPhase == "allocating" ||
		pod.BindPhase == "failed" ||
		!pod.BindFailureAt.IsZero() ||
		(pod.PreallocatedNode != "" && rawPod.Spec.NodeName == "")
	if !inBindOrAlloc {
		return targetUID, nil
	}
	raw := strings.TrimSpace(node.Annotations[hamiNodeLockAnnotation])
	if raw == "" {
		return targetUID, nil
	}
	lock := &biz.SchedulingNodeLock{
		NodeName: node.Name,
		NodeUID:  targetUID,
		RawValue: raw,
	}
	if !strings.Contains(raw, ",") {
		if ts, parseErr := time.Parse(time.RFC3339, raw); parseErr == nil {
			lock.LockedAt = ts
		}
		return targetUID, lock
	}
	parts := strings.Split(raw, ",")
	if len(parts) == 3 {
		if ts, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(parts[0])); parseErr == nil {
			lock.LockedAt = ts
		}
		lock.HolderNamespace = strings.TrimSpace(parts[1])
		lock.HolderPodName = strings.TrimSpace(parts[2])
		if lock.HolderNamespace != "" && lock.HolderPodName != "" {
			if r.podLister == nil {
				lock.HolderStatus = "unreadable"
			} else if holderPod, getErr := r.podLister.Pods(lock.HolderNamespace).Get(lock.HolderPodName); getErr == nil && holderPod != nil {
				if lock.LockedAt.IsZero() {
					// Without a valid lock timestamp we cannot prove the current same-name Pod wrote this lock.
					lock.HolderStatus = "unreadable"
				} else if !holderPod.CreationTimestamp.IsZero() {
					holderSec := holderPod.CreationTimestamp.Truncate(time.Second)
					lockSec := lock.LockedAt.Truncate(time.Second)
					switch {
					case holderSec.After(lockSec):
						lock.HolderStatus = "replaced"
					case holderSec.Equal(lockSec):
						// Both Kubernetes CreationTimestamp and HAMi lock timestamps use 1-second RFC3339
						// precision, so same-second creation vs lock cannot prove instance order.
						lock.HolderStatus = "unreadable"
					default:
						lock.HolderStatus = "present"
						lock.IsSelfPod = rawPod.UID != "" && holderPod.UID == rawPod.UID
					}
				} else {
					lock.HolderStatus = "present"
					lock.IsSelfPod = rawPod.UID != "" && holderPod.UID == rawPod.UID
				}
			} else if apierrors.IsNotFound(getErr) {
				lock.HolderStatus = "not_found"
			} else {
				lock.HolderStatus = "unreadable"
			}
		}
	}
	return targetUID, lock
}

// hasStrictSecondNodeProof guards against 1-second RFC3339 truncation ambiguity when
// a node is deleted and recreated within the same wall-clock second as a Pod binding,
// preallocation, or creation. It deliberately does not bypass on cached facts.NodeAssignment,
// because an initial cold-LIST sync can record the replacement node UID before diagnosis runs.
func hasStrictSecondNodeProof(rawPod *corev1.Pod, node *corev1.Node) bool {
	if node == nil || node.CreationTimestamp.IsZero() {
		return true
	}
	nodeSec := node.CreationTimestamp.Truncate(time.Second)
	if rawPod.Spec.NodeName != "" {
		if boundAt := schedulingPodBindingTime(rawPod); !boundAt.IsZero() {
			return boundAt.Truncate(time.Second).After(nodeSec)
		}
		return !rawPod.CreationTimestamp.IsZero() && rawPod.CreationTimestamp.Truncate(time.Second).After(nodeSec)
	}
	if !rawPod.CreationTimestamp.IsZero() && rawPod.CreationTimestamp.Truncate(time.Second).After(nodeSec) {
		return true
	}
	if sec, err := strconv.ParseInt(strings.TrimSpace(rawPod.Annotations["hami.io/vgpu-time"]), 10, 64); err == nil && sec > 0 {
		return sec > nodeSec.Unix()
	}
	return false
}

func schedulingPodBindingTime(pod *corev1.Pod) time.Time {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue && !c.LastTransitionTime.IsZero() {
			return c.LastTransitionTime.Time
		}
	}
	if pod.Status.StartTime != nil && !pod.Status.StartTime.IsZero() {
		return pod.Status.StartTime.Time
	}
	return time.Time{}
}

func boundedSchedulingText(value string, maxBytes int) (string, bool) {
	if len(value) <= maxBytes {
		return value, false
	}
	for maxBytes > 0 && !utf8.RuneStart(value[maxBytes]) {
		maxBytes--
	}
	return strings.Clone(value[:maxBytes]), true
}

var _ biz.SchedulingRepo = (*podRepo)(nil)
