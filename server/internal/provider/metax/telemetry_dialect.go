package metax

import (
	"slices"
	"strings"
	"time"

	"vgpu/internal/data/prom"
	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

const (
	metaxState       = "mx_gpu_state"
	metaxUtilization = "mx_gpu_usage"
	metaxUsed        = "mx_memory_used"
	metaxTotal       = "mx_memory_total"
)

type telemetryDialect struct {
	native bool
}

// NewTelemetryDialect returns the TelemetryDialect for UUID-identified MetaX sGPU cards via mxExporter.
func NewTelemetryDialect() provider.TelemetryDialect {
	return telemetryDialect{native: false}
}

// NewNativeTelemetryDialect returns the TelemetryDialect for capacity-backed native MetaX cards via mxExporter.
func NewNativeTelemetryDialect() provider.TelemetryDialect {
	return telemetryDialect{native: true}
}

func (telemetryDialect) Name() string         { return metaxProviderName }
func (telemetryDialect) SourceName() string   { return "mx_exporter" }
func (telemetryDialect) MemoryScale() float64 { return float64(provider.BytesPerKiB) }

func parseNativeSlotIndex(device resourceview.Device) (string, bool) {
	if device.AllocationSource == MetaxSGPUDevice {
		return "", false
	}
	if device.AllocationSource != MetaxGPUDevice && device.UUID != nil && *device.UUID != "" {
		return "", false
	}
	return resourceview.ParseSlotIndex(device.Identity.Node, SlotMarker, device.Identity.DeviceID)
}

func (d telemetryDialect) BatchKey(device resourceview.Device) (string, bool) {
	_, isNative := parseNativeSlotIndex(device)
	if d.native {
		if !isNative {
			return "", false
		}
		return device.Identity.Node, true
	}
	if isNative || !metaxC500Candidate(device.Model) {
		return "", false
	}
	return device.Identity.DeviceID, true
}

func (d telemetryDialect) QuerySpec(escapedKeys []string) ([]string, []prom.Matcher) {
	families := []string{metaxState, metaxUtilization, metaxUsed, metaxTotal}
	label := "uuid"
	if d.native {
		label = "Hostname"
	}
	matchers := []prom.Matcher{
		prom.Re(label, strings.Join(escapedKeys, "|")),
		prom.Re("type", "|vram"),
	}
	return families, matchers
}

func (d telemetryDialect) SampleKey(labels map[string]string) string {
	if d.native {
		return labels["Hostname"]
	}
	return labels["uuid"]
}

func (d telemetryDialect) DeviceKey(device resourceview.Device) string {
	if d.native {
		return device.Identity.Node
	}
	return device.Identity.DeviceID
}

func metaxChipMatches(d resourceview.Device, l map[string]string) bool {
	return l["die_id"] == "0" && metaxC500(l["modelName"]) && l["Hostname"] == d.Identity.Node &&
		(l["exported_Hostname"] == "" || l["exported_Hostname"] == d.Identity.Node)
}

func metaxC500(model string) bool {
	return strings.EqualFold(model, "C500") || strings.EqualFold(model, "MXC500")
}

// The sGPU plugin can put a sharing mode in the registration's model field.
func metaxC500Candidate(model string) bool {
	return metaxC500(model) || model == "" || model == "sgpu" || model == "native"
}

func metaxSchemaFor(uuid, requiredSlot string) provider.NodeMetricSchema {
	return provider.NodeMetricSchema{
		DeviceIDLabel:     "uuid",
		IndexLabel:        "deviceId",
		EntityLabel:       "die_id",
		ModelLabel:        "modelName",
		UtilizationMetric: metaxUtilization,
		ResolveExportedID: func(_ resourceview.Device) (string, bool) {
			return uuid, uuid != ""
		},
		SkipSample: func(name string, labels map[string]string) bool {
			return (name == metaxUsed || name == metaxTotal) && labels["type"] != "vram"
		},
		ValidateMatch: func(d resourceview.Device, l map[string]string) bool {
			if requiredSlot != "" && l["deviceId"] != requiredSlot {
				return false
			}
			return metaxChipMatches(d, l)
		},
	}
}

type nativeStateMatch struct {
	uuid         string
	model        string
	driver       string
	dieID        string
	multiDie     bool
	source       provider.TelemetryTarget
	sampleAt     time.Time
	value        float64
	stateReading provider.TelemetryReading
	err          error
}

// resolveNativeSlotState validates mx_gpu_state for (node, deviceId) across
// scrape target evidence, freshness, and cross-slot UUID uniqueness before
// associating a capacity-backed native MetaX slot with a hardware UUID.
func resolveNativeSlotState(
	device resourceview.Device,
	slotIdx string,
	samples provider.TelemetryRawFamilies,
	at time.Time,
	born *time.Time,
	targets map[provider.TelemetryTarget]provider.TelemetryTargetEvidence,
) nativeStateMatch {
	var (
		selected *nativeStateMatch
		rejected error
	)
	for _, sample := range samples[metaxState] {
		l := sample.Labels
		if l["__name__"] != metaxState || l["Hostname"] != device.Identity.Node || l["deviceId"] != slotIdx {
			continue
		}
		if exported := l["exported_Hostname"]; exported != "" && exported != device.Identity.Node {
			return nativeStateMatch{err: provider.ErrTelemetryAmbiguous}
		}
		if exportedNode := l["exported_node"]; exportedNode != "" && exportedNode != device.Identity.Node {
			return nativeStateMatch{err: provider.ErrTelemetryAmbiguous}
		}
		source := provider.TelemetryTarget{Job: l["job"], Instance: l["instance"]}
		evidence, ok := targets[source]
		if !ok || source.Job == "" || source.Instance == "" {
			rejected = provider.TelemetryRejectReason(rejected, provider.ErrTelemetryInvalid)
			continue
		}
		if evidence.Unavailable != nil {
			rejected = provider.TelemetryRejectReason(rejected, evidence.Unavailable)
			continue
		}
		if sample.SampleAt.IsZero() || sample.SampleAt.After(at) {
			return nativeStateMatch{err: provider.ErrTelemetryInvalid}
		}
		if at.Sub(sample.SampleAt) > provider.TelemetryMaxSampleAge || (born != nil && sample.SampleAt.Before(*born)) {
			rejected = provider.TelemetryRejectReason(rejected, provider.ErrTelemetryStale)
			continue
		}
		if evidence.Ambiguous || provider.ConfirmTelemetryTargetAndNode(l, evidence.TargetLabels, source, device.Identity.Node) != nil {
			return nativeStateMatch{err: provider.ErrTelemetryAmbiguous}
		}
		if !provider.TelemetryFinite(sample.Value) || (sample.Value != 0 && sample.Value != 1) || l["uuid"] == "" {
			return nativeStateMatch{err: provider.ErrTelemetryInvalid}
		}
		if selected == nil {
			selected = &nativeStateMatch{
				uuid:     l["uuid"],
				model:    l["modelName"],
				driver:   l["driver_version"],
				dieID:    l["die_id"],
				source:   source,
				sampleAt: sample.SampleAt,
				value:    sample.Value,
				stateReading: provider.TelemetryReading{Selection: provider.TelemetrySelection{
					Value:    sample.Value,
					Source:   source,
					Node:     device.Identity.Node,
					RawName:  metaxState,
					SampleAt: sample.SampleAt,
					Labels:   l,
				}},
			}
			continue
		}
		if selected.source != source || !selected.sampleAt.Equal(sample.SampleAt) ||
			selected.uuid != l["uuid"] || selected.model != l["modelName"] {
			return nativeStateMatch{err: provider.ErrTelemetryAmbiguous}
		}
		if l["die_id"] != selected.dieID {
			selected.multiDie = true
		} else if sample.Value != selected.value {
			return nativeStateMatch{err: provider.ErrTelemetryAmbiguous}
		}
	}
	if selected == nil {
		if rejected == nil {
			rejected = provider.ErrTelemetryMissing
		}
		return nativeStateMatch{err: rejected}
	}
	// Reject UUID association if another live deviceId on the same node claims it.
	for _, sample := range samples[metaxState] {
		l := sample.Labels
		if l["Hostname"] != device.Identity.Node || l["deviceId"] == "" || l["deviceId"] == slotIdx || l["uuid"] != selected.uuid {
			continue
		}
		src := provider.TelemetryTarget{Job: l["job"], Instance: l["instance"]}
		evidence, ok := targets[src]
		if !ok || evidence.Unavailable != nil || sample.SampleAt.IsZero() || sample.SampleAt.After(at) || at.Sub(sample.SampleAt) > provider.TelemetryMaxSampleAge {
			continue
		}
		if born != nil && sample.SampleAt.Before(*born) {
			continue
		}
		return nativeStateMatch{err: provider.ErrTelemetryAmbiguous}
	}
	// Detect sibling dies on this card in any metric family from the same scrape.
	for _, rows := range samples {
		for _, sample := range rows {
			l := sample.Labels
			src := provider.TelemetryTarget{Job: l["job"], Instance: l["instance"]}
			if l["uuid"] == selected.uuid && src == selected.source && sample.SampleAt.Equal(selected.sampleAt) && l["die_id"] != "0" {
				selected.multiDie = true
				break
			}
		}
		if selected.multiDie {
			break
		}
	}
	return *selected
}

func (telemetryDialect) ReadDevice(
	device resourceview.Device,
	samples provider.TelemetryRawFamilies,
	at time.Time,
	born *time.Time,
	targets map[provider.TelemetryTarget]provider.TelemetryTargetEvidence,
) provider.PhysicalReadings {
	slotIdx, isNative := parseNativeSlotIndex(device)
	targetUUID := device.Identity.DeviceID
	requiredSlot := ""
	if isNative {
		resolved := resolveNativeSlotState(device, slotIdx, samples, at, born, targets)
		if resolved.err != nil {
			return provider.FailedPhysicalReadings(resolved.err)
		}
		if !metaxC500(resolved.model) {
			// Non-C500 or multi-die MetaX boards never promote single-die usage/memory
			// to whole-card telemetry, while still surfacing verified model/UUID metadata.
			out := provider.FailedPhysicalReadings(provider.ErrTelemetryMissing)
			out.ObservedModel = resolved.model
			out.ObservedUUID = resolved.uuid
			out.ObservedMetaAt = resolved.sampleAt
			out.DriverVersion = resolved.driver
			out.DeviceNo = slotIdx
			if !resolved.multiDie && resolved.dieID == "0" {
				out.Health = resolved.stateReading
			}
			return out
		}
		if resolved.multiDie {
			return provider.FailedPhysicalReadings(provider.ErrTelemetryAmbiguous)
		}
		targetUUID = resolved.uuid
		requiredSlot = slotIdx
	} else {
		// Without a registered product name, let the exporter's parent-card
		// state identify the model before applying the C500 single-die contract.
		if !metaxC500(device.Model) && !slices.ContainsFunc(samples[metaxState], func(s provider.TelemetrySample) bool {
			return s.Labels["uuid"] == targetUUID && metaxC500(s.Labels["modelName"])
		}) {
			return provider.FailedPhysicalReadings(provider.ErrTelemetryMissing)
		}
	}

	schema := metaxSchemaFor(targetUUID, requiredSlot)
	read := func(name string) provider.TelemetryReading {
		return schema.Reading(name, device, samples[name], at, born, targets)
	}
	// mxExporter enumerates GPU state for each die. Do not promote a lone
	// utilization sample to a whole-card reading when another die is known.
	state := read(metaxState)
	if state.Err != nil {
		return provider.FailedPhysicalReadings(state.Err)
	}
	if state.Selection.Value != 0 && state.Selection.Value != 1 {
		return provider.FailedPhysicalReadings(provider.ErrTelemetryInvalid)
	}
	// A collector can lose one die's state while its other fields are still
	// present. Its siblings must not then look like an entire C500.
	for _, rows := range samples {
		for _, sample := range rows {
			l := sample.Labels
			target := provider.TelemetryTarget{Job: l["job"], Instance: l["instance"]}
			if l["uuid"] == targetUUID && target == state.Selection.Source && sample.SampleAt.Equal(state.Selection.SampleAt) && l["die_id"] != "0" {
				return provider.FailedPhysicalReadings(provider.ErrTelemetryAmbiguous)
			}
		}
	}
	if state.Selection.Value == 0 {
		out := provider.FailedPhysicalReadings(provider.ErrTelemetryMissing)
		out.Health = state
		out.ObservedModel = state.Selection.Labels["modelName"]
		out.ObservedUUID = targetUUID
		out.ObservedMetaAt = state.Selection.SampleAt
		out.DriverVersion = state.Selection.Labels["driver_version"]
		out.DeviceNo = state.Selection.Labels["deviceId"]
		return out
	}
	onCard := func(name string) provider.TelemetryReading {
		r := read(name)
		if r.Err == nil && !schema.SameCollection(state.Selection, r.Selection) {
			return provider.TelemetryReading{Err: provider.ErrTelemetryAmbiguous}
		}
		return r
	}
	used, total := schema.MemoryPair(onCard(metaxUsed), onCard(metaxTotal))
	return provider.PhysicalReadings{
		Util:           onCard(metaxUtilization),
		Used:           used,
		Total:          total,
		Health:         state,
		ObservedModel:  state.Selection.Labels["modelName"],
		ObservedUUID:   targetUUID,
		ObservedMetaAt: state.Selection.SampleAt,
		DriverVersion:  state.Selection.Labels["driver_version"],
		DeviceNo:       state.Selection.Labels["deviceId"],
	}
}
