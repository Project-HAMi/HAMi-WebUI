package exporter

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"vgpu/internal/biz"
	"vgpu/internal/data/prom"
	"vgpu/internal/provider/metax"
	"vgpu/internal/resourceview"
)

const (
	computeBasisBoardProcessSM    = "board_process_sm"
	computeBasisMigInstanceDCGM   = "mig_instance_dcgm"
	computeBasisVirtualDeviceBusy = "virtual_device_busy"
)

type containerCoreQuery struct {
	provider            string
	namespace           string
	pod                 string
	container           string
	deviceUUID          string
	hostname            string
	allocatedCore       int32
	coreAllocationKnown bool
	isMig               bool
	now                 time.Time
	createTime          time.Time
}

type containerCoreResult struct {
	activityRatio float64
	basis         string
	used          float64
	hasUsed       bool
	util          float64
	hasUtil       bool
}

func containerCanonicalDeviceID(providerName, nodeName, deviceID string) string {
	if encoded, err := resourceview.DeviceID(providerName, nodeName, deviceID); err == nil {
		return encoded
	}
	return deviceID
}

// containerActivityWindow bounds rolling activity queries to the current Pod's
// lifecycle so recreated Pods reusing a name never inherit dead-Pod samples.
func containerActivityWindow(now, createTime time.Time) (window time.Duration, minSampleUnix int64, ok bool) {
	if createTime.IsZero() {
		return time.Minute, 0, true
	}
	if createTime.After(now) {
		return 0, 0, false
	}
	age := now.Sub(createTime)
	if age >= time.Minute {
		return time.Minute, 0, true
	}
	if age >= 15*time.Second {
		return time.Duration(int(age.Seconds())) * time.Second, 0, true
	}
	return 0, createTime.Unix(), true
}

func containerInstantMinUnix(now, createTime time.Time) (int64, bool) {
	if createTime.IsZero() {
		return 0, true
	}
	if createTime.After(now) {
		return 0, false
	}
	return createTime.Unix(), true
}

func lifecycleBoundedSeries(selector prom.Expr, window time.Duration, minSampleUnix int64) prom.Expr {
	if window > 0 {
		return prom.AvgOverTime(selector, window)
	}
	if minSampleUnix > 0 {
		return prom.And(selector, prom.Cmp(prom.CmpGte, prom.Timestamp(selector), prom.Scalar(float64(minSampleUnix))))
	}
	return selector
}

func (s *MetricsGenerator) taskCoreUsed(ctx context.Context, provider, namespace, pod, container, deviceUUID, hostname string, now, createTime time.Time) (float32, error) {
	var expr prom.Expr
	switch provider {
	case biz.NvidiaGPUDevice:
		window, minUnix, ok := containerActivityWindow(now, createTime)
		if !ok {
			return 0, errNoMetricData
		}
		expr = nvidiaTaskCoreUsedQuery(deviceUUID, namespace, pod, container, window, minUnix)
	case biz.CambriconGPUDevice, biz.AscendGPUDevice, biz.HygonGPUDevice:
		return 0, errWorkloadTelemetryUnsupported
	case biz.HygonHCUDevice:
		// hcu-exporter reads an instantaneous busy percent; average the last
		// minute (clamped to Pod lifetime) like NVIDIA container utilization.
		window, minUnix, ok := containerActivityWindow(now, createTime)
		if !ok {
			return 0, errNoMetricData
		}
		expr = hcuTaskQuery("utilizationrate", window, minUnix, deviceUUID, hostname, namespace, pod, container)
	case metax.MetaxSGPUDevice:
		minUnix, ok := containerInstantMinUnix(now, createTime)
		if !ok {
			return 0, errNoMetricData
		}
		expr = metaxSGPUTaskQuery("mx_sgpu_usage", minUnix, hostname, deviceUUID, namespace, pod, container)
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	return s.queryRequiredInstantVal(ctx, expr)
}

// Resolve the physical UUID from current exporter samples. A Node update is not
// required when an sGPU's metrics arrive after its registration.
func metaxSGPUTaskQuery(metric string, minSampleUnix int64, hostname, deviceUUID, namespace, pod, container string) prom.Expr {
	left := lifecycleBoundedSeries(
		prom.Series(metric,
			prom.Eq("Hostname", hostname),
			prom.Eq("exported_namespace", namespace),
			prom.Eq("exported_pod", pod),
			prom.Eq("exported_container", container),
		),
		0,
		minSampleUnix,
	)
	return prom.Avg(prom.And(
		left,
		prom.Series("mx_gpu_state",
			prom.Eq("Hostname", hostname),
			prom.Eq("uuid", deviceUUID),
		),
		prom.On("Hostname", "deviceId"),
	))
}

func nvidiaTaskCoreUsedQuery(deviceUUID, namespace, pod, container string, window time.Duration, minSampleUnix int64) prom.Expr {
	selector := prom.Series("hami_container_device_utilization_ratio",
		prom.Eq("device_uuid", deviceUUID),
		prom.Eq("namespace", namespace),
		prom.Eq("pod", pod),
		prom.Eq("container", container),
	)
	return prom.Sum(prom.Avg(lifecycleBoundedSeries(selector, window, minSampleUnix), "vdevice_index"))
}

func hcuTaskQuery(metric string, window time.Duration, minSampleUnix int64, deviceUUID, node, namespace, pod, container string) prom.Expr {
	workload := []prom.Matcher{
		prom.Eq("device_id", deviceUUID),
		prom.Eq("node", node),
		prom.Eq("hcu_pod_namespace", namespace),
		prom.Eq("hcu_pod_name", pod),
	}
	// hcu-exporter prefixes its namespace and Pod labels, but its container
	// label is bare and collides with the target label Prometheus Operator
	// attaches. Without honor_labels the workload value is kept as
	// exported_container, so accept either spelling.
	containerMatchers := []prom.Matcher{
		prom.Eq("container", container),
		prom.Eq("exported_container", container),
	}
	// Dynamic vHCU allocations use vhcu_*. Whole-card allocations have explicit
	// workload labels on hcu_* instead. Never use an unlabelled physical-card
	// sample as a substitute for a missing container sample.
	parts := make([]prom.Expr, 0, 2*len(containerMatchers))
	for _, family := range []string{"vhcu_", "hcu_"} {
		for _, cm := range containerMatchers {
			matchers := append(slices.Clone(workload), cm)
			series := lifecycleBoundedSeries(prom.Series(family+metric, matchers...), window, minSampleUnix)
			parts = append(parts, prom.Avg(series))
		}
	}
	return prom.Or(parts...)
}

// containerCoreMetrics derives both schema-2 container compute activity facts and
// legacy compatibility projections strictly from container-scoped telemetry.
// Physical-card utilization is never used to overwrite a container's reading.
func (s *MetricsGenerator) containerCoreMetrics(ctx context.Context, q containerCoreQuery) (containerCoreResult, error) {
	if q.coreAllocationKnown && q.allocatedCore < 0 {
		return containerCoreResult{}, errInvalidCoreCapacity
	}
	if q.provider == biz.NvidiaGPUDevice && q.isMig {
		return containerCoreResult{}, errNoMetricData
	}
	if q.deviceUUID == "" {
		return containerCoreResult{}, errNoMetricData
	}
	rawVal, err := s.taskCoreUsed(ctx, q.provider, q.namespace, q.pod, q.container, q.deviceUUID, q.hostname, q.now, q.createTime)
	if err != nil {
		return containerCoreResult{}, err
	}
	raw := float64(rawVal)
	if math.IsNaN(raw) || math.IsInf(raw, 0) || raw < 0 {
		return containerCoreResult{}, errNoMetricData
	}

	switch q.provider {
	case biz.NvidiaGPUDevice:
		res := containerCoreResult{
			activityRatio: raw / 100,
			basis:         computeBasisBoardProcessSM,
			used:          roundToTwoDecimal(raw),
			hasUsed:       true,
		}
		if q.coreAllocationKnown && q.allocatedCore > 0 {
			res.util = roundToOneDecimal(100 * raw / float64(q.allocatedCore))
			res.hasUtil = true
		}
		return res, nil
	case biz.HygonHCUDevice, metax.MetaxSGPUDevice:
		activity := math.Min(100, raw)
		return containerCoreResult{
			activityRatio: activity / 100,
			basis:         computeBasisVirtualDeviceBusy,
			util:          roundToOneDecimal(activity),
			hasUtil:       true,
		}, nil
	default:
		return containerCoreResult{}, fmt.Errorf("%w: %q", errWorkloadTelemetryUnsupported, q.provider)
	}
}

func ascendContainerMemoryQuery(c *biz.Container, device *biz.DeviceInfo, allocations []biz.ContainerDevice, now time.Time) prom.Expr {
	if device.Provider != biz.AscendGPUDevice || !device.AscendHamiCoreEnabled ||
		device.NodeName == "" || len(allocations) != 1 || c.Namespace == "" || c.PodName == "" ||
		c.Name == "" || c.PodUID == "" {
		return prom.Expr{}
	}
	// The monitor keys shared memory by Pod UID and container name. A fresh
	// scrape after restart cannot distinguish a reused region from this process.
	if c.StartedAt.IsZero() || c.StatusDetail == nil || c.StatusDetail.RestartCount != 0 ||
		(c.Status != biz.ContainerStatusSuccess && c.Status != biz.ContainerStatusNotReady) {
		return prom.Expr{}
	}
	allocation := allocations[0]
	if allocation.Shape != biz.SplitShapeSoft || allocation.Ascend == nil || !allocation.Ascend.MonitorMemoryIdentity {
		return prom.Expr{}
	}

	ascendDevices := 0
	for _, assigned := range c.ContainerDevices {
		if assigned.Vendor == biz.AscendGPUDevice {
			ascendDevices++
		}
	}
	if ascendDevices != 1 {
		return prom.Expr{}
	}

	start := c.StartedAt
	if c.CreateTime.After(start) {
		start = c.CreateTime
	}
	if start.After(now) {
		return prom.Expr{}
	}
	matchers := []prom.Matcher{
		prom.Eq("namespace", c.Namespace),
		prom.Eq("pod", c.PodName),
		prom.Eq("container", c.Name),
		prom.Eq("device_uuid", allocation.UUID),
		prom.Eq("node", device.NodeName),
	}
	used := prom.Series("hami_vgpu_memory_used_bytes", matchers...)
	limit := prom.Series("hami_vgpu_memory_limit_bytes", matchers...)
	// Legacy monitors can publish zeros before initializing shared memory.
	// A positive limit from the same scrape identifies a usable reading.
	initialized := prom.And(
		prom.Cmp(prom.CmpGt, limit, prom.Scalar(0)),
		prom.Cmp(prom.CmpEq, prom.Timestamp(used), prom.Timestamp(limit)),
	)
	// Kubernetes reports the start time to whole seconds. A previous Pod
	// with the same labels could have been scraped during that second.
	current := lifecycleBoundedSeries(used, 0, start.Unix()+1)
	return prom.And(current, initialized)
}

func (s *MetricsGenerator) ascendContainerMemoryUsed(ctx, budgetCtx context.Context, query prom.Expr, now time.Time) (float32, error) {
	rows, err := s.queryInstantVectorWithin(ctx, budgetCtx, query, now)
	if err != nil {
		return 0, err
	}
	// Multiple series can come from overlapping scrapes. Their attribution is ambiguous.
	if len(rows) != 1 || rows[0] == nil {
		return 0, errNoMetricData
	}
	bytes := float64(rows[0].Value)
	if bytes < 0 || math.IsNaN(bytes) || math.IsInf(bytes, 0) || bytes > math.MaxFloat32 {
		return 0, errNoMetricData
	}
	return float32(bytes), nil
}

func (s *MetricsGenerator) containerMemoryUsed(ctx context.Context, provider, namespace, pod, container, podUUID string, deviceUUIDs []string, hostname string, now, createTime time.Time) (float32, error) {
	if len(deviceUUIDs) == 0 {
		return 0, errNoMetricData
	}
	var total float32
	for _, uuid := range deviceUUIDs {
		val, err := s.taskMemoryUsed(ctx, provider, namespace, pod, container, podUUID, uuid, hostname, now, createTime)
		if err != nil {
			return 0, err
		}
		total += val
	}
	return total, nil
}

func (s *MetricsGenerator) taskMemoryUsed(ctx context.Context, provider, namespace, pod, container, podUUID, deviceUUID, hostname string, now, createTime time.Time) (float32, error) {
	var expr prom.Expr
	switch provider {
	case biz.NvidiaGPUDevice:
		minUnix, ok := containerInstantMinUnix(now, createTime)
		if !ok {
			return 0, errNoMetricData
		}
		expr = prom.Sum(prom.Avg(lifecycleBoundedSeries(
			prom.Series("hami_vgpu_memory_used_bytes",
				prom.Eq("device_uuid", deviceUUID),
				prom.Eq("namespace", namespace),
				prom.Eq("pod", pod),
				prom.Eq("container", container),
			),
			0,
			minUnix,
		), "vdevice_index"))
	case biz.CambriconGPUDevice, biz.AscendGPUDevice, biz.HygonGPUDevice:
		return 0, errWorkloadTelemetryUnsupported
	case biz.HygonHCUDevice:
		minUnix, ok := containerInstantMinUnix(now, createTime)
		if !ok {
			return 0, errNoMetricData
		}
		expr = hcuTaskQuery("usedmemory_bytes", 0, minUnix, deviceUUID, hostname, namespace, pod, container)
	case metax.MetaxSGPUDevice:
		minUnix, ok := containerInstantMinUnix(now, createTime)
		if !ok {
			return 0, errNoMetricData
		}
		expr = metaxSGPUTaskQuery("mx_sgpu_used_memory", minUnix, hostname, deviceUUID, namespace, pod, container)
	default:
		return 0, fmt.Errorf("%w: %q", errTelemetryUnsupported, provider)
	}
	return s.queryRequiredInstantVal(ctx, expr)
}
