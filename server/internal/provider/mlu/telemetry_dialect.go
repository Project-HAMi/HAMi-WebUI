package mlu

import (
	"strings"
	"time"

	"vgpu/internal/data/prom"
	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

const (
	mluHealth      = "mlu_health"
	mluUtilization = "mlu_utilization"
	mluMemoryUsed  = "mlu_memory_used"
	mluMemoryTotal = "mlu_memory_total"
	mluTemperature = "mlu_temperature"
	mluPowerUsage  = "mlu_power_usage"
)

// NewTelemetryDialect returns the TelemetryDialect for Cambricon MLU boards via mlu-exporter.
func NewTelemetryDialect() provider.TelemetryDialect {
	return inventoryDialect{}
}

func (inventoryDialect) SourceName() string   { return "mlu_exporter" }
func (inventoryDialect) MemoryScale() float64 { return 1 }

func parseMLUSlotIndex(device resourceview.Device) (string, bool) {
	return resourceview.ParseSlotIndex(device.Identity.Node, SlotMarker, device.Identity.DeviceID)
}

func (inventoryDialect) BatchKey(device resourceview.Device) (string, bool) {
	if _, ok := parseMLUSlotIndex(device); !ok {
		return "", false
	}
	return device.Identity.Node, true
}

func (inventoryDialect) QuerySpec(escapedKeys []string) ([]string, []prom.Matcher) {
	families := []string{
		mluHealth,
		mluUtilization,
		mluMemoryUsed,
		mluMemoryTotal,
		mluTemperature,
		mluPowerUsage,
	}
	matchers := []prom.Matcher{
		prom.Re("node", strings.Join(escapedKeys, "|")),
		prom.Eq("vf", ""),
	}
	return families, matchers
}

func (inventoryDialect) SampleKey(labels map[string]string) string {
	return labels["node"]
}

func (inventoryDialect) DeviceKey(device resourceview.Device) string {
	return device.Identity.Node
}

func isMLUInstanceSample(labels map[string]string) bool {
	if labels["vf"] != "" || labels["mim_instance_id"] != "" || labels["mim_instance_name"] != "" || labels["smlu_instance_id"] != "" {
		return true
	}
	// mlu-exporter suffixes SMLU instance types with ".smlu.<profile>" even if
	// scrape relabeling strips vf.
	return strings.Contains(strings.ToLower(labels["type"]), ".smlu.")
}

var mluSchema = provider.NodeMetricSchema{
	DeviceIDLabel:     "mlu",
	IndexLabel:        "mlu",
	EntityLabel:       "uuid",
	ModelLabel:        "model",
	UtilizationMetric: mluUtilization,
	RequireNodeLabel:  true,
	ResolveExportedID: parseMLUSlotIndex,
	SkipSample: func(_ string, labels map[string]string) bool {
		return isMLUInstanceSample(labels)
	},
}

func (inventoryDialect) ReadDevice(
	device resourceview.Device,
	samples provider.TelemetryRawFamilies,
	at time.Time,
	nodeCreated *time.Time,
	targets map[provider.TelemetryTarget]provider.TelemetryTargetEvidence,
) provider.PhysicalReadings {
	slotIdx, ok := parseMLUSlotIndex(device)
	if !ok {
		return provider.FailedPhysicalReadings(provider.ErrTelemetryMissing)
	}
	readBoard := func(name string) provider.TelemetryReading {
		rows := samples[name]
		reading := mluSchema.Reading(name, device, rows, at, nodeCreated, targets)
		if reading.Err != nil {
			return reading
		}
		// Board-level mlu-exporter families emit one row per (node, mlu, vf="")
		// per live target scrape. Multiple matching rows from the selected scrape
		// (e.g. stripped vf labels mixing idle board and SMLU rows) are ambiguous
		// even when their values happen to match.
		matches := 0
		for _, sample := range rows {
			l := sample.Labels
			src := provider.TelemetryTarget{Job: l["job"], Instance: l["instance"]}
			if l["__name__"] == name && l["node"] == device.Identity.Node && l["mlu"] == slotIdx && !isMLUInstanceSample(l) &&
				src == reading.Selection.Source && sample.SampleAt.Equal(reading.Selection.SampleAt) {
				matches++
				if matches > 1 {
					return provider.TelemetryReading{Err: provider.ErrTelemetryAmbiguous}
				}
			}
		}
		return reading
	}

	health := readBoard(mluHealth)
	if health.Err == nil && health.Selection.Value != 0 && health.Selection.Value != 1 {
		health = provider.TelemetryReading{Err: provider.ErrTelemetryInvalid}
	}
	util := readBoard(mluUtilization)
	used, total := mluSchema.MemoryPair(readBoard(mluMemoryUsed), readBoard(mluMemoryTotal))
	temp := readBoard(mluTemperature)
	power := readBoard(mluPowerUsage)

	// Guard VF-capable families (mlu_utilization, mlu_power_usage): scrape
	// relabeling can strip vf/type labels, so require a confirmed board UUID
	// from at least one board-only family (health, memory, or temperature)
	// matching the sample UUID before trusting utilization, power, or board UUID.
	var boardUUID string
	var boardUUIDConflict bool
	for _, r := range []provider.TelemetryReading{health, used, total, temp} {
		if r.Err != nil || r.Selection.SampleAt.IsZero() {
			continue
		}
		if u := r.Selection.Labels["uuid"]; u != "" {
			if boardUUID != "" && boardUUID != u {
				boardUUIDConflict = true
				boardUUID = ""
			} else if !boardUUIDConflict {
				boardUUID = u
			}
		}
	}
	if util.Err == nil && (boardUUID == "" || util.Selection.Labels["uuid"] != boardUUID) {
		util = provider.TelemetryReading{Err: provider.ErrTelemetryAmbiguous}
	}
	if power.Err == nil && (boardUUID == "" || power.Selection.Labels["uuid"] != boardUUID) {
		power = provider.TelemetryReading{Err: provider.ErrTelemetryAmbiguous}
	}

	result := provider.PhysicalReadings{
		Util:        util,
		Used:        used,
		Total:       total,
		Temperature: temp,
		Power:       power,
		Health:      health,
	}

	var (
		model, uuid, driver, sn     string
		modelConflict, uuidConflict bool
		driverConflict, snConflict  bool
		earliestMetaAt              time.Time
		observeLabel                = func(dst *string, conflict *bool, val string, sampleAt time.Time, trackTime bool) {
			if val == "" || *conflict {
				return
			}
			if *dst != "" && *dst != val {
				*dst = ""
				*conflict = true
				return
			}
			*dst = val
			if trackTime && !sampleAt.IsZero() && (earliestMetaAt.IsZero() || sampleAt.Before(earliestMetaAt)) {
				earliestMetaAt = sampleAt
			}
		}
	)
	for _, r := range []provider.TelemetryReading{health, util, used, total, temp, power} {
		if r.Err != nil || r.Selection.SampleAt.IsZero() {
			continue
		}
		l := r.Selection.Labels
		observeLabel(&model, &modelConflict, l["model"], r.Selection.SampleAt, true)
		observeLabel(&uuid, &uuidConflict, l["uuid"], r.Selection.SampleAt, true)
		observeLabel(&driver, &driverConflict, l["driver"], r.Selection.SampleAt, false)
		observeLabel(&sn, &snConflict, l["sn"], r.Selection.SampleAt, false)
	}
	if uuid != "" && !uuidConflict {
		// Reject hardware UUID promotion if another live slot on the same node claims it.
		for _, rows := range samples {
			for _, sample := range rows {
				l := sample.Labels
				if l["node"] != device.Identity.Node || isMLUInstanceSample(l) || l["mlu"] == "" || l["mlu"] == slotIdx || l["uuid"] != uuid {
					continue
				}
				src := provider.TelemetryTarget{Job: l["job"], Instance: l["instance"]}
				evidence, ok := targets[src]
				if !ok || evidence.Unavailable != nil || sample.SampleAt.IsZero() || sample.SampleAt.After(at) || at.Sub(sample.SampleAt) > provider.TelemetryMaxSampleAge {
					continue
				}
				if nodeCreated != nil && sample.SampleAt.Before(*nodeCreated) {
					continue
				}
				uuid = ""
				uuidConflict = true
				break
			}
			if uuidConflict {
				break
			}
		}
	}
	if !modelConflict {
		result.ObservedModel = model
	}
	if !uuidConflict {
		result.ObservedUUID = uuid
	}
	if result.ObservedModel != "" || result.ObservedUUID != "" {
		result.ObservedMetaAt = earliestMetaAt
	}
	if !driverConflict {
		result.DriverVersion = driver
	}
	if !snConflict {
		result.DeviceNo = sn
	}
	return result
}
