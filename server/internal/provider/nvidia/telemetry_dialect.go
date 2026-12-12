package nvidia

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"sort"
	"strings"
	"time"

	"vgpu/internal/data/prom"
	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

type dcgmMetricSpec struct {
	LegacyName        string
	CurrentName       string
	LegacyScale       float64
	CurrentScale      float64
	WorkloadSensitive bool
	FloorLegacyMiB    bool
	IntegerCode       bool
}

// Values retain the existing hami_* units. FB_CAPACITY is deliberately absent:
// its reserved-memory semantics must be verified before changing the denominator.
var dcgmPhysicalMetrics = map[string]dcgmMetricSpec{
	"DCGM_FI_DEV_GPU_UTIL":    {"DCGM_FI_DEV_GPU_UTIL", "DCGM_FI_DEV_GPU_UTIL_RATIO", 1, 100, true, false, false},
	"DCGM_FI_DEV_FB_USED":     {"DCGM_FI_DEV_FB_USED", "DCGM_FI_DEV_FB_USED_BYTES", 1, 1.0 / float64(provider.BytesPerMiB), true, true, false},
	"DCGM_FI_DEV_FB_FREE":     {"DCGM_FI_DEV_FB_FREE", "DCGM_FI_DEV_FB_FREE_BYTES", 1, 1.0 / float64(provider.BytesPerMiB), false, true, false},
	"DCGM_FI_DEV_GPU_TEMP":    {"DCGM_FI_DEV_GPU_TEMP", "DCGM_FI_DEV_GPU_TEMP_CELSIUS", 1, 1, false, false, false},
	"DCGM_FI_DEV_MEMORY_TEMP": {"DCGM_FI_DEV_MEMORY_TEMP", "DCGM_FI_DEV_MEMORY_TEMP_CELSIUS", 1, 1, false, false, false},
	"DCGM_FI_DEV_POWER_USAGE": {"DCGM_FI_DEV_POWER_USAGE", "DCGM_FI_DEV_BOARD_POWER_WATTS", 1, 1, false, false, false},
	"DCGM_FI_DEV_FAN_SPEED":   {"DCGM_FI_DEV_FAN_SPEED", "DCGM_FI_DEV_FAN_SPEED_RATIO", 1, 100, false, false, false},
	"DCGM_FI_DEV_XID_ERRORS":  {"DCGM_FI_DEV_XID_ERRORS", "DCGM_FI_DEV_XID_ERROR", 1, 1, false, false, true},
}

// NewTelemetryDialect returns the TelemetryDialect for NVIDIA GPUs via DCGM.
func NewTelemetryDialect() provider.TelemetryDialect {
	return inventoryDialect{}
}

func (inventoryDialect) SourceName() string   { return "dcgm" }
func (inventoryDialect) MemoryScale() float64 { return float64(provider.BytesPerMiB) }

func (inventoryDialect) BatchKey(device resourceview.Device) (string, bool) {
	return device.Identity.DeviceID, true
}

func (inventoryDialect) QuerySpec(escapedKeys []string) ([]string, []prom.Matcher) {
	families := make([]string, 0, len(dcgmPhysicalMetrics)*2)
	for _, spec := range dcgmPhysicalMetrics {
		families = append(families, spec.LegacyName, spec.CurrentName)
	}
	sort.Strings(families)
	// DCGM reports MIG instances under the parent UUID. Whole-GPU readings have
	// neither an instance ID nor a compute-instance ID.
	return families, []prom.Matcher{
		prom.Re("UUID", strings.Join(escapedKeys, "|")),
		prom.Eq("GPU_I_ID", ""),
		prom.Eq("GPU_CI_ID", ""),
	}
}

func (inventoryDialect) SampleKey(labels map[string]string) string {
	return labels["UUID"]
}

func (inventoryDialect) DeviceKey(device resourceview.Device) string {
	return device.Identity.DeviceID
}

func (inventoryDialect) ReadDevice(
	device resourceview.Device,
	samples provider.TelemetryRawFamilies,
	at time.Time,
	nodeCreated *time.Time,
	targets map[provider.TelemetryTarget]provider.TelemetryTargetEvidence,
) provider.PhysicalReadings {
	id := device.Identity
	get := func(name string) provider.TelemetryReading {
		spec := dcgmPhysicalMetrics[name]
		var rows []provider.TelemetrySample
		for _, family := range []string{spec.LegacyName, spec.CurrentName} {
			for _, sample := range samples[family] {
				if nodeCreated == nil || !sample.SampleAt.Before(*nodeCreated) {
					rows = append(rows, sample)
				}
			}
		}
		value, err := selectDCGMPhysical(spec, id.DeviceID, id.Node, at, provider.TelemetryMaxSampleAge, rows, targets)
		return provider.TelemetryReading{Selection: value, Err: err}
	}
	result := provider.PhysicalReadings{
		Util:              get("DCGM_FI_DEV_GPU_UTIL"),
		Used:              get("DCGM_FI_DEV_FB_USED"),
		Temperature:       get("DCGM_FI_DEV_GPU_TEMP"),
		MemoryTemperature: get("DCGM_FI_DEV_MEMORY_TEMP"),
		Power:             get("DCGM_FI_DEV_POWER_USAGE"),
		FanSpeedPercent:   get("DCGM_FI_DEV_FAN_SPEED"),
		LastErrorCode:     get("DCGM_FI_DEV_XID_ERRORS"),
	}
	free := get("DCGM_FI_DEV_FB_FREE")
	result.Total.Err = errors.Join(result.Used.Err, free.Err)
	if result.Total.Err == nil {
		result.Total.Selection, result.Total.Err = dcgmPhysicalMemoryTotal(result.Used.Selection, free.Selection)
	}
	result.DriverVersion, result.DeviceNo = dcgmVerifiedMetadata(
		result.Util,
		result.Used,
		free,
		result.Temperature,
		result.MemoryTemperature,
		result.Power,
		result.FanSpeedPercent,
		result.LastErrorCode,
	)
	return result
}

// selectDCGMPhysical selects a physical-card observation, not a workload usage
// source. Multiple scrape targets remain ambiguous even if their values agree.
// Workload-sensitive families reject virtual-GPU/derived rows, prefer unlabelled
// physical rows when present, and accept verified Kubernetes PodMapper whole-GPU
// rows when no unlabelled physical row exists.
func selectDCGMPhysical(
	spec dcgmMetricSpec,
	uuid, node string,
	evalAt time.Time,
	maxAge time.Duration,
	candidates []provider.TelemetrySample,
	evidence map[provider.TelemetryTarget]provider.TelemetryTargetEvidence,
) (provider.TelemetrySelection, error) {
	if uuid == "" || node == "" || evalAt.IsZero() || maxAge <= 0 ||
		spec.LegacyName == "" || spec.CurrentName == "" || spec.LegacyName == spec.CurrentName ||
		!provider.TelemetryFinite(spec.LegacyScale) || !provider.TelemetryFinite(spec.CurrentScale) || spec.LegacyScale <= 0 || spec.CurrentScale <= 0 {
		return provider.TelemetrySelection{}, fmt.Errorf("%w: incomplete selection parameters", provider.ErrTelemetryInvalid)
	}
	if strings.HasPrefix(uuid, "MIG-") {
		return provider.TelemetrySelection{}, fmt.Errorf("%w: requested identity is a MIG instance", provider.ErrTelemetryMissing)
	}
	var (
		rejected    error
		unlabelled  []provider.TelemetrySelection
		podLabelled []provider.TelemetrySelection
	)
	for _, sample := range candidates {
		name := sample.Labels["__name__"]
		scale := spec.LegacyScale
		if name == spec.CurrentName {
			scale = spec.CurrentScale
		} else if name != spec.LegacyName {
			continue
		}
		if sample.Labels["UUID"] != uuid || sample.Labels["GPU_I_ID"] != "" || sample.Labels["GPU_CI_ID"] != "" {
			continue
		}
		value := sample.Value * scale
		if !provider.TelemetryFinite(value) || value < 0 || sample.SampleAt.IsZero() || sample.SampleAt.After(evalAt) {
			rejected = provider.TelemetryRejectReason(rejected, provider.ErrTelemetryInvalid)
			continue
		}
		if evalAt.Sub(sample.SampleAt) > maxAge {
			rejected = provider.TelemetryRejectReason(rejected, provider.ErrTelemetryStale)
			continue
		}
		source := provider.TelemetryTarget{Job: sample.Labels["job"], Instance: sample.Labels["instance"]}
		if source.Job == "" || source.Instance == "" {
			rejected = provider.TelemetryRejectReason(rejected, provider.ErrTelemetryInvalid)
			continue
		}
		context, present := evidence[source]
		if !present {
			rejected = provider.TelemetryRejectReason(rejected, provider.ErrTelemetryInvalid)
			continue
		}
		if context.Unavailable != nil {
			rejected = provider.TelemetryRejectReason(rejected, context.Unavailable)
			continue
		}
		if err := provider.ConfirmTelemetryTargetAndNode(sample.Labels, context.TargetLabels, source, node); err != nil {
			rejected = provider.TelemetryRejectReason(rejected, err)
			continue
		}
		if context.Ambiguous {
			return provider.TelemetrySelection{}, fmt.Errorf("%w: multiple active targets share the source identity", provider.ErrTelemetryAmbiguous)
		}
		if spec.WorkloadSensitive && dcgmIsVirtualGPURow(sample.Labels, context) {
			rejected = provider.TelemetryRejectReason(rejected, provider.ErrTelemetryAmbiguous)
			continue
		}
		hasPodMapper := dcgmHasPodMapperIdentity(sample.Labels, context)
		// Physical GPU utilization stays within [0, 100]; workload-attributed pod
		// rows can exceed 1.0 when DCGM sums processes and are treated as ambiguous.
		// Fan speed ratio is intentionally unbounded above 1.0 to match NVIDIA DCGM.
		if spec.LegacyName == "DCGM_FI_DEV_GPU_UTIL" && value > 100 {
			if spec.WorkloadSensitive && hasPodMapper {
				rejected = provider.TelemetryRejectReason(rejected, provider.ErrTelemetryAmbiguous)
			} else {
				rejected = provider.TelemetryRejectReason(rejected, provider.ErrTelemetryInvalid)
			}
			continue
		}
		if spec.IntegerCode && math.Trunc(value) != value {
			rejected = provider.TelemetryRejectReason(rejected, provider.ErrTelemetryInvalid)
			continue
		}
		candidate := provider.TelemetrySelection{Value: value, Source: source, Node: node, RawName: name, SampleAt: sample.SampleAt, Labels: sample.Labels}
		if spec.WorkloadSensitive && hasPodMapper {
			podLabelled = append(podLabelled, candidate)
		} else {
			unlabelled = append(unlabelled, candidate)
		}
	}

	pool := unlabelled
	if len(pool) == 0 && len(podLabelled) > 0 {
		pool = podLabelled
	}
	if len(pool) == 0 {
		if rejected != nil {
			return provider.TelemetrySelection{}, rejected
		}
		return provider.TelemetrySelection{}, provider.ErrTelemetryMissing
	}
	// Even when unlabelled physical rows take precedence over PodMapper copies,
	// multiple active scrape targets for the same GPU remain ambiguous.
	if len(unlabelled) > 0 && len(podLabelled) > 0 {
		primarySource := unlabelled[0].Source
		for _, extra := range podLabelled {
			if extra.Source != primarySource {
				return provider.TelemetrySelection{}, fmt.Errorf("%w: qualified samples disagree in target", provider.ErrTelemetryAmbiguous)
			}
		}
	}

	var selected *provider.TelemetrySelection
	valuesByName := map[string]float64{}
	identities := map[string]string{}
	for i := range pool {
		candidate := pool[i]
		if err := dcgmMergeIdentity(identities, candidate.Labels); err != nil {
			return provider.TelemetrySelection{}, err
		}
		// Same-name copies must agree exactly, even if a previously selected
		// alternate name is within the small unit-conversion rounding tolerance.
		if previous, ok := valuesByName[candidate.RawName]; ok && previous != candidate.Value {
			return provider.TelemetrySelection{}, fmt.Errorf("%w: same-name copies disagree", provider.ErrTelemetryAmbiguous)
		}
		valuesByName[candidate.RawName] = candidate.Value
		if selected == nil {
			selected = &candidate
			continue
		}
		if selected.Source != candidate.Source || !selected.SampleAt.Equal(candidate.SampleAt) || !sameDCGMValue(spec, *selected, candidate) {
			return provider.TelemetrySelection{}, fmt.Errorf("%w: qualified samples disagree in target, time or value", provider.ErrTelemetryAmbiguous)
		}
		// A deterministic preference is applied only after proving equivalence.
		if candidate.RawName == spec.CurrentName && selected.RawName != spec.CurrentName {
			selected = &candidate
		}
	}
	// Retain identity from every equivalent copy, including labels omitted by the preferred alias.
	selected.Labels = maps.Clone(selected.Labels)
	maps.Copy(selected.Labels, identities)
	return *selected, nil
}

// Virtual-GPU / per-container identity labels that distinguish derived rows from physical device samples.
var dcgmVirtualIdentityLabels = [4]string{"vgpu", "exported_vgpu", "pod_uid", "exported_pod_uid"}

// VirtualIdentityLabelKeys returns the canonical DCGM virtual-GPU and
// per-container identity label keys shared across physical and MIG filters.
func VirtualIdentityLabelKeys() [4]string {
	return dcgmVirtualIdentityLabels
}

func dcgmHasVirtualIdentityLabel(labels map[string]string) bool {
	for _, key := range dcgmVirtualIdentityLabels {
		if labels[key] != "" {
			return true
		}
	}
	return false
}

func dcgmIsVirtualGPURow(labels map[string]string, evidence provider.TelemetryTargetEvidence) bool {
	for _, key := range dcgmVirtualIdentityLabels {
		if value := labels[key]; value != "" && evidence.TargetLabels[key] != value {
			return true
		}
	}
	return false
}

func dcgmHasPodMapperIdentity(labels map[string]string, evidence provider.TelemetryTargetEvidence) bool {
	for _, key := range []string{"pod", "exported_pod", "container", "exported_container", "namespace", "exported_namespace"} {
		if value := labels[key]; value != "" && evidence.TargetLabels[key] != value {
			return true
		}
	}
	return false
}

func sameDCGMValue(spec dcgmMetricSpec, a, b provider.TelemetrySelection) bool {
	if a.Value == b.Value {
		return true
	}
	if a.RawName == b.RawName {
		return false
	}
	if spec.FloorLegacyMiB {
		legacy, current := a, b
		if a.RawName == spec.CurrentName {
			legacy, current = b, a
		}
		// NVIDIA floors legacy MiB counters while retaining exact native bytes in
		// the *_BYTES family. Scaling by 1/BytesPerMiB (2^-20) is exact in float64,
		// so math.Floor(current.Value) equals math.Floor(bytes / float64(BytesPerMiB)).
		return legacy.RawName == spec.LegacyName && current.RawName == spec.CurrentName && legacy.Value == math.Floor(current.Value)
	}
	if spec.IntegerCode {
		return false
	}
	// Unit conversions such as 0.29*100 introduce a few float64 ULPs. This
	// tolerance only reconciles new/old names, never disagreeing raw copies.
	aULP := math.Abs(math.Nextafter(a.Value, 0) - a.Value)
	bULP := math.Abs(math.Nextafter(b.Value, 0) - b.Value)
	return math.Abs(a.Value-b.Value) <= 4*math.Max(aULP, bULP)
}

// dcgmVerifiedMetadata extracts driver_version and device_no from any verified
// physical DCGM readings for the card independently of power availability.
func dcgmVerifiedMetadata(readings ...provider.TelemetryReading) (driverVersion, deviceNo string) {
	var (
		hasSource bool
		source    provider.TelemetryTarget
		known     = map[string]string{}
	)
	for _, reading := range readings {
		if reading.Err != nil || reading.Selection.SampleAt.IsZero() {
			continue
		}
		if hasSource && reading.Selection.Source != source {
			return "", ""
		}
		source = reading.Selection.Source
		hasSource = true
		if err := dcgmMergeIdentity(known, reading.Selection.Labels); err != nil {
			return "", ""
		}
	}
	return known["DRIVER_VERSION"], known["device"]
}

func dcgmMergeIdentity(known, labels map[string]string) error {
	for _, key := range []string{"device", "gpu", "modelName", "DRIVER_VERSION", "DCGM_FI_DRIVER_VERSION", "DCGM_FI_SYSTEM_DRIVER_VERSION"} {
		value := labels[key]
		if value == "" {
			continue
		}
		field := key
		if key == "DCGM_FI_DRIVER_VERSION" || key == "DCGM_FI_SYSTEM_DRIVER_VERSION" {
			field = "DRIVER_VERSION"
		}
		if previous := known[field]; previous != "" && previous != value {
			return fmt.Errorf("%w: %s identity conflicts", provider.ErrTelemetryAmbiguous, field)
		}
		known[field] = value
	}
	return nil
}

// dcgmPhysicalMemoryTotal preserves the existing FREE+USED denominator, and
// never mixes scrape targets, original sample times, nodes or physical devices.
func dcgmPhysicalMemoryTotal(used, free provider.TelemetrySelection) (provider.TelemetrySelection, error) {
	usedSpec, freeSpec := dcgmPhysicalMetrics["DCGM_FI_DEV_FB_USED"], dcgmPhysicalMetrics["DCGM_FI_DEV_FB_FREE"]
	if (used.RawName != usedSpec.LegacyName && used.RawName != usedSpec.CurrentName) ||
		(free.RawName != freeSpec.LegacyName && free.RawName != freeSpec.CurrentName) ||
		!provider.TelemetryFinite(used.Value) || !provider.TelemetryFinite(free.Value) || used.Value < 0 || free.Value < 0 ||
		used.Source.Job == "" || used.Source.Instance == "" || used.SampleAt.IsZero() || used.Labels["UUID"] == "" || used.Node == "" || free.Node == "" {
		return provider.TelemetrySelection{}, provider.ErrTelemetryInvalid
	}
	if used.Source != free.Source || used.Node != free.Node || !used.SampleAt.Equal(free.SampleAt) || used.Labels["UUID"] != free.Labels["UUID"] {
		return provider.TelemetrySelection{}, provider.ErrTelemetryAmbiguous
	}
	// Keep the separately confirmed node when raw samples only had it in their
	// target evidence; do not insert an invented node label into raw labels.
	node := used.Node
	identity := map[string]string{}
	for _, labels := range []map[string]string{used.Labels, free.Labels} {
		if err := dcgmMergeIdentity(identity, labels); err != nil {
			return provider.TelemetrySelection{}, err
		}
		for _, key := range []string{"Hostname", "hostname", "node"} {
			if value := labels[key]; value != "" {
				if node != "" && node != value {
					return provider.TelemetrySelection{}, provider.ErrTelemetryAmbiguous
				}
				node = value
			}
		}
	}
	total := used.Value + free.Value
	if !provider.TelemetryFinite(total) || total <= 0 {
		return provider.TelemetrySelection{}, provider.ErrTelemetryInvalid
	}
	result := used
	result.Value = total
	result.RawName = free.RawName + "+" + used.RawName
	result.Labels = maps.Clone(used.Labels)
	delete(result.Labels, "__name__")
	return result, nil
}
