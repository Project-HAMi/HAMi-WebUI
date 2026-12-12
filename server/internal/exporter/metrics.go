package exporter

import (
	"github.com/prometheus/client_golang/prometheus"
)

func init() {
	// Device metrics.
	prometheus.MustRegister(HamiVCoreScaling)
	prometheus.MustRegister(HamiVMemoryScaling)
	prometheus.MustRegister(HamiVgpuCount)
	prometheus.MustRegister(HamiVmemorySize)
	prometheus.MustRegister(HamiVcoreSize)
	prometheus.MustRegister(HamiMemorySize)
	prometheus.MustRegister(HamiMemoryUsed)
	prometheus.MustRegister(HamiMemoryUtil)
	prometheus.MustRegister(HamiCoreSize)
	prometheus.MustRegister(HamiCoreUsed)
	prometheus.MustRegister(HamiCoreUtil)
	prometheus.MustRegister(HamiCoreUsedAvg)
	prometheus.MustRegister(HamiCoreUtilAvg)
	prometheus.MustRegister(HamiDeviceTemperature)
	prometheus.MustRegister(HamiDeviceMemoryTemperature)
	prometheus.MustRegister(HamiDevicePower)
	prometheus.MustRegister(HamiDeviceFanSpeedP)
	prometheus.MustRegister(HamiDeviceFanSpeedR)
	prometheus.MustRegister(HamiDeviceLastXIDErrorCode)

	// Container metrics.
	prometheus.MustRegister(HamiContainerVgpuAllocated)
	prometheus.MustRegister(HamiContainerVmemoryAllocated)
	prometheus.MustRegister(HamiContainerVcoreAllocated)
	prometheus.MustRegister(HamiContainerVcoreAllocationKnown)
	prometheus.MustRegister(HamiContainerMemoryUsed)
	prometheus.MustRegister(HamiContainerMemoryUtil)
	prometheus.MustRegister(HamiContainerCoreUsed)
	prometheus.MustRegister(HamiContainerCoreUtil)
	prometheus.MustRegister(HamiWebUIContainerAllocatedSlots)
	prometheus.MustRegister(HamiWebUIContainerComputeActivityRatio)
	prometheus.MustRegister(HamiWebUIContainerComputeQuotaRatio)

	// Resource pool metrics.
	prometheus.MustRegister(HamiPoolVcoreSize)
	prometheus.MustRegister(HamiPoolVgpuCount)
	prometheus.MustRegister(HamiPoolVmemorySize)

	prometheus.MustRegister(HamiSystemComponentHealth)

	// Background cache refresh health.
	prometheus.MustRegister(HamiWebUIMetricsRefreshSuccess)
	prometheus.MustRegister(HamiWebUIMetricsRefreshDurationSeconds)
	prometheus.MustRegister(HamiWebUIMetricsRefreshLastSuccessTimestampSeconds)
}

var (
	HamiVCoreScaling = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_vcore_scaling",
		Help: "GPU virtual core Scaling",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiVMemoryScaling = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_vmemory_scaling",
		Help: "HAMi-registered schedulable memory divided by vendor-reported physical memory",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiVgpuCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_vgpu_count",
		Help: "Total vGPU count",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiVmemorySize = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_vmemory_size",
		Help: "HAMi-registered schedulable device memory, unit is 'MiB'",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiVcoreSize = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_vcore_size",
		Help: "Total vCore size",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiMemoryUsed = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_memory_used",
		Help: "Vendor-reported used physical device memory, unit is 'MiB'",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiMemorySize = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_memory_size",
		Help: "Vendor-reported total physical device memory, unit is 'MiB'",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiMemoryUtil = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_memory_util",
		Help: "Vendor-reported used physical memory divided by total physical memory, percent 0-100",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiCoreSize = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_core_size",
		Help: "Actual core size",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiCoreUsed = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_core_used",
		Help: "Actual Core Used",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiCoreUtil = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_core_util",
		Help: "Actual Core Util percent 0-100",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiCoreUsedAvg = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_core_used_avg",
		Help: "Legacy alias of current-snapshot physical device core utilization percent 0-100 (not a rolling period average)",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiCoreUtilAvg = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_core_util_avg",
		Help: "Legacy alias of current-snapshot physical device core utilization percent 0-100 (not a rolling period average)",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiDeviceTemperature = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_device_temperature",
		Help: "gpu temperature",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiDeviceMemoryTemperature = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_device_memory_temperature",
		Help: "gpu memory temperature",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiDevicePower = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_device_power",
		Help: "gpu power",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiDeviceLastXIDErrorCode = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_device_last_xid_error_code",
		Help: "Last NVIDIA XID error code reported by DCGM; 0 means no error and non-zero values are diagnostic codes, not a health status",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiDeviceFanSpeedP = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_device_fan_speed_p",
		Help: "gpu fan speed percent 0-100",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiDeviceFanSpeedR = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_device_fan_speed_r",
		Help: "gpu fan speed rpm",
	}, []string{"node", "provider", "device_type", "device_uuid", "driver_version", "device_no"})

	HamiContainerVgpuAllocated = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_container_vgpu_allocated",
		Help: "task allocated vGPU count",
	}, []string{"node", "provider", "device_type", "device_uuid", "pod_name", "container_name", "namespace_name", "container_pod_uuid"})

	HamiContainerVmemoryAllocated = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_container_vmemory_allocated",
		Help: "task allocated vMemory size",
	}, []string{"node", "provider", "device_type", "device_uuid", "pod_name", "container_name", "namespace_name", "container_pod_uuid"})

	HamiContainerVcoreAllocated = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_container_vcore_allocated",
		Help: "task allocated vCore size",
	}, []string{"node", "provider", "device_type", "device_uuid", "pod_name", "container_name", "namespace_name", "container_pod_uuid"})

	HamiContainerVcoreAllocationKnown = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_container_vcore_allocation_known",
		Help: "whether the task's allocated vCore size is known (1) or unavailable (0)",
	}, []string{"node", "provider", "device_type", "device_uuid", "pod_name", "container_name", "namespace_name", "container_pod_uuid"})

	HamiContainerMemoryUsed = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_container_memory_used",
		Help: "task used memory unit MB",
	}, []string{"node", "provider", "device_type", "device_uuid", "pod_name", "container_name", "namespace_name"})

	HamiContainerMemoryUtil = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_container_memory_util",
		Help: "task memory util percent 0-100",
	}, []string{"node", "provider", "device_type", "device_uuid", "pod_name", "container_name", "namespace_name"})

	HamiContainerCoreUsed = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_container_core_used",
		Help: "task compute usage in provider-specific core units; NVIDIA reports whole-card-scale container process SM activity (percent, may exceed 100)",
	}, []string{"node", "provider", "device_type", "device_uuid", "pod_name", "container_name", "namespace_name"})

	HamiContainerCoreUtil = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_container_core_util",
		Help: "task compute utilization percent; NVIDIA reports uncapped activity relative to positive compute quota (100 * activity / quota) and omits unlimited allocations",
	}, []string{"node", "provider", "device_type", "device_uuid", "pod_name", "container_name", "namespace_name"})

	HamiWebUIContainerAllocatedSlots = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_webui_container_allocated_slots",
		Help: "Allocated virtual device slot count per container and canonical device identity for historical pairing.",
	}, []string{"node_uid", "provider", "device_id", "pod_uid", "container_name", "node", "namespace_name", "pod_name"})

	HamiWebUIContainerComputeActivityRatio = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_webui_container_compute_activity_ratio",
		Help: "Measured container compute activity as a ratio (1.0 = 100%) scoped by basis (board_process_sm, mig_instance_dcgm, virtual_device_busy); process SM sums may exceed 1.0.",
	}, []string{"node_uid", "provider", "device_id", "pod_uid", "container_name", "basis", "node", "namespace_name", "pod_name"})

	HamiWebUIContainerComputeQuotaRatio = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_webui_container_compute_quota_ratio",
		Help: "Confirmed positive container compute quota as a share of one device (0.20 = 20%); omitted for unlimited, unknown, or MIG allocations.",
	}, []string{"node_uid", "provider", "device_id", "pod_uid", "container_name", "node", "namespace_name", "pod_name"})

	HamiPoolVgpuCount = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_pool_vgpu_count",
		Help: "Pool total vGPU count",
	}, []string{"pool"})

	HamiPoolVmemorySize = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_pool_vmemory_size",
		Help: "Pool total vMemory size",
	}, []string{"pool"})

	HamiPoolVcoreSize = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_pool_vcore_size",
		Help: "Pool total vCore size",
	}, []string{"pool"})

	HamiSystemComponentHealth = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "hami_system_component_health",
		Help: "system component health",
	}, []string{"component"})

	HamiWebUIMetricsRefreshSuccess = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "hami_webui_metrics_refresh_success",
		Help: "Whether the most recent completed background refresh of the cached HAMi metrics snapshot was fully successful (1) or degraded/failed (0).",
	})

	HamiWebUIMetricsRefreshDurationSeconds = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "hami_webui_metrics_refresh_duration_seconds",
		Help: "Duration in seconds of the most recent completed background refresh of the cached HAMi metrics snapshot.",
	})

	HamiWebUIMetricsRefreshLastSuccessTimestampSeconds = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "hami_webui_metrics_refresh_last_success_timestamp_seconds",
		Help: "Unix timestamp in seconds of the most recent fully successful commit of the cached HAMi metrics snapshot.",
	})

	Reset = true
)
