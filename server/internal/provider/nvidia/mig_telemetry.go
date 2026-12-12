package nvidia

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"vgpu/internal/data/prom"
	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

const (
	dcgmMigProfileSource      = "dcgm_mig_profile"
	dcgmProfGrEngineActive    = "DCGM_FI_PROF_GR_ENGINE_ACTIVE"
	dcgmProfGrEngineUtilRatio = "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"
	dcgmMigFBUsed             = "DCGM_FI_DEV_FB_USED"
	dcgmMigFBUsedBytes        = "DCGM_FI_DEV_FB_USED_BYTES"
)

var _ provider.InstanceProfilingDialect = inventoryDialect{}

func (inventoryDialect) InstanceBatchKey(device resourceview.Device) (string, bool) {
	if device.Mode != ModeMig || device.Identity.DeviceID == "" {
		return "", false
	}
	return device.Identity.DeviceID, true
}

func (inventoryDialect) InstanceQuerySpec(escapedKeys []string) ([]string, []prom.Matcher) {
	families := []string{
		dcgmMigFBUsed,
		dcgmMigFBUsedBytes,
		dcgmProfGrEngineActive,
		dcgmProfGrEngineUtilRatio,
	}
	sort.Strings(families)
	return families, []prom.Matcher{
		prom.Re("UUID", strings.Join(escapedKeys, "|")),
		prom.Neq("GPU_I_ID", ""),
	}
}

type migGrEntry struct {
	sample   provider.InstanceActivitySample
	rawName  string
	byMetric map[string]float64
}

type migGrCollection struct {
	hasSource    bool
	source       provider.TelemetryTarget
	multiTarget  bool
	corruptGI    bool
	rejected     error
	sawGrRows    bool
	entries      map[provider.InstanceActivityKey]*migGrEntry
	giHasCI      map[uint32]bool
	ambiguousGIs map[uint32]bool
}

type migFBWitness struct {
	valid        bool
	profileByGI  map[uint32]string
	cisByGI      map[uint32]map[uint32]struct{}
	hasCIByGI    map[uint32]bool
	sampleAtByGI map[uint32]time.Time
	conflictGI   map[uint32]bool
}

func (inventoryDialect) ReadInstanceProfiling(
	device resourceview.Device,
	samples provider.TelemetryRawFamilies,
	at time.Time,
	nodeCreated *time.Time,
	targets map[provider.TelemetryTarget]provider.TelemetryTargetEvidence,
	boundInstances []uint32,
	boundComplete bool,
) provider.DeviceInstanceProfiling {
	id := device.Identity
	uuid := id.DeviceID
	node := id.Node
	if uuid == "" || node == "" || at.IsZero() {
		return provider.DeviceInstanceProfiling{
			DeviceUtil: provider.TelemetryReading{Err: provider.ErrTelemetryInvalid},
		}
	}

	gr := collectMigGrSamples(uuid, node, samples, at, nodeCreated, targets)
	if gr.multiTarget {
		return provider.DeviceInstanceProfiling{
			DeviceUtil: provider.TelemetryReading{
				Err: fmt.Errorf("%w: conflicting MIG profiling targets", provider.ErrTelemetryAmbiguous),
			},
		}
	}

	out := provider.DeviceInstanceProfiling{
		DeviceUtil:           provider.TelemetryReading{Err: provider.ErrTelemetryMissing},
		Instances:            make(map[provider.InstanceActivityKey]provider.InstanceActivitySample, len(gr.entries)),
		InstanceHasComputeID: make(map[uint32]bool, len(gr.giHasCI)),
		AmbiguousInstances:   make(map[uint32]bool, len(gr.ambiguousGIs)),
	}
	if !gr.sawGrRows {
		return out
	}
	if !gr.hasSource || len(gr.entries) == 0 {
		for gi := range gr.ambiguousGIs {
			out.AmbiguousInstances[gi] = true
		}
		if gr.rejected != nil {
			out.DeviceUtil = provider.TelemetryReading{Err: gr.rejected}
		}
		return out
	}

	// Build the same-target FB_USED(_BYTES)? hardware GI witness set before
	// finalizing per-instance outputs so explicit CI/profile/scrape-batch
	// conflicts disqualify the affected GI from both container attribution and
	// whole-card weighting while leaving other independently verified GIs intact.
	witness := collectMigFBWitness(uuid, node, gr.source, samples, at, nodeCreated, targets)
	reconcileMigGrWithWitness(&gr, witness)

	for gi := range gr.ambiguousGIs {
		out.AmbiguousInstances[gi] = true
	}
	for gi, hasCI := range gr.giHasCI {
		if !gr.ambiguousGIs[gi] {
			out.InstanceHasComputeID[gi] = hasCI
		}
	}
	for key, entry := range gr.entries {
		if gr.ambiguousGIs[key.InstanceID] {
			continue
		}
		out.Instances[key] = entry.sample
	}

	if len(out.Instances) == 0 {
		if gr.rejected != nil {
			out.DeviceUtil = provider.TelemetryReading{Err: gr.rejected}
		}
		return out
	}

	if reading, ok := computeSliceWeightedDeviceUtil(device, gr, witness, boundInstances, boundComplete); ok {
		out.DeviceUtil = reading
	}
	return out
}

func collectMigGrSamples(
	uuid, node string,
	samples provider.TelemetryRawFamilies,
	at time.Time,
	nodeCreated *time.Time,
	targets map[provider.TelemetryTarget]provider.TelemetryTargetEvidence,
) migGrCollection {
	gr := migGrCollection{
		entries:      map[provider.InstanceActivityKey]*migGrEntry{},
		giHasCI:      map[uint32]bool{},
		ambiguousGIs: map[uint32]bool{},
	}

	for _, family := range []string{dcgmProfGrEngineActive, dcgmProfGrEngineUtilRatio} {
		for _, sample := range samples[family] {
			if sample.Labels["__name__"] != family || sample.Labels["UUID"] != uuid {
				continue
			}
			if nodeCreated != nil && sample.SampleAt.Before(*nodeCreated) {
				continue
			}
			gr.sawGrRows = true
			giRaw := sample.Labels["GPU_I_ID"]
			giVal, err := strconv.ParseUint(giRaw, 10, 32)
			if giRaw == "" || err != nil {
				gr.rejected = provider.TelemetryRejectReason(gr.rejected, provider.ErrTelemetryInvalid)
				gr.corruptGI = true
				continue
			}
			gi := uint32(giVal)

			ciRaw := sample.Labels["GPU_CI_ID"]
			var (
				ci    uint32
				hasCI bool
			)
			if ciRaw != "" {
				ciVal, ciErr := strconv.ParseUint(ciRaw, 10, 32)
				if ciErr != nil {
					gr.rejected = provider.TelemetryRejectReason(gr.rejected, provider.ErrTelemetryInvalid)
					gr.ambiguousGIs[gi] = true
					continue
				}
				ci = uint32(ciVal)
				hasCI = true
			}

			if !provider.TelemetryFinite(sample.Value) || sample.Value < 0 || sample.Value > 1 ||
				sample.SampleAt.IsZero() || sample.SampleAt.After(at) {
				gr.rejected = provider.TelemetryRejectReason(gr.rejected, provider.ErrTelemetryInvalid)
				gr.ambiguousGIs[gi] = true
				continue
			}
			if at.Sub(sample.SampleAt) > provider.TelemetryMaxSampleAge {
				gr.rejected = provider.TelemetryRejectReason(gr.rejected, provider.ErrTelemetryStale)
				gr.ambiguousGIs[gi] = true
				continue
			}

			src := provider.TelemetryTarget{Job: sample.Labels["job"], Instance: sample.Labels["instance"]}
			if src.Job == "" || src.Instance == "" {
				gr.rejected = provider.TelemetryRejectReason(gr.rejected, provider.ErrTelemetryInvalid)
				gr.ambiguousGIs[gi] = true
				continue
			}
			ev, ok := targets[src]
			if !ok {
				gr.rejected = provider.TelemetryRejectReason(gr.rejected, provider.ErrTelemetryInvalid)
				gr.ambiguousGIs[gi] = true
				continue
			}
			if ev.Unavailable != nil {
				gr.rejected = provider.TelemetryRejectReason(gr.rejected, ev.Unavailable)
				gr.ambiguousGIs[gi] = true
				continue
			}
			if ev.Ambiguous {
				gr.multiTarget = true
				gr.rejected = provider.TelemetryRejectReason(gr.rejected, provider.ErrTelemetryAmbiguous)
				continue
			}
			if err := provider.ConfirmTelemetryTargetAndNode(sample.Labels, ev.TargetLabels, src, node); err != nil {
				gr.rejected = provider.TelemetryRejectReason(gr.rejected, err)
				gr.ambiguousGIs[gi] = true
				continue
			}
			if dcgmIsVirtualGPURow(sample.Labels, ev) {
				gr.rejected = provider.TelemetryRejectReason(gr.rejected, provider.ErrTelemetryAmbiguous)
				gr.ambiguousGIs[gi] = true
				continue
			}

			if gr.hasSource && src != gr.source {
				gr.multiTarget = true
				gr.rejected = provider.TelemetryRejectReason(gr.rejected, provider.ErrTelemetryAmbiguous)
				continue
			}
			gr.source = src
			gr.hasSource = true

			if prevHasCI, seen := gr.giHasCI[gi]; seen && prevHasCI != hasCI {
				gr.ambiguousGIs[gi] = true
				continue
			}
			gr.giHasCI[gi] = hasCI

			normProfile := NormalizeMigProfile(sample.Labels["GPU_I_PROFILE"])
			key := provider.InstanceActivityKey{
				InstanceID:   gi,
				ComputeID:    ci,
				HasComputeID: hasCI,
			}
			cur, exists := gr.entries[key]
			if !exists {
				gr.entries[key] = &migGrEntry{
					sample: provider.InstanceActivitySample{
						Value:        sample.Value,
						SampleAt:     sample.SampleAt,
						Source:       src,
						Profile:      normProfile,
						InstanceID:   gi,
						ComputeID:    ci,
						HasComputeID: hasCI,
					},
					rawName:  family,
					byMetric: map[string]float64{family: sample.Value},
				}
				continue
			}
			if !cur.sample.SampleAt.Equal(sample.SampleAt) || cur.sample.Profile != normProfile {
				gr.ambiguousGIs[gi] = true
				continue
			}
			if prevVal, seenSame := cur.byMetric[family]; seenSame && prevVal != sample.Value {
				gr.ambiguousGIs[gi] = true
				continue
			}
			if !sameMigProfilingValue(cur.rawName, cur.sample.Value, family, sample.Value) {
				gr.ambiguousGIs[gi] = true
				continue
			}
			cur.byMetric[family] = sample.Value
			if family == dcgmProfGrEngineUtilRatio && cur.rawName != dcgmProfGrEngineUtilRatio {
				cur.rawName = family
				cur.sample.Value = sample.Value
			}
		}
	}
	return gr
}

func collectMigFBWitness(
	uuid, node string,
	source provider.TelemetryTarget,
	samples provider.TelemetryRawFamilies,
	at time.Time,
	nodeCreated *time.Time,
	targets map[provider.TelemetryTarget]provider.TelemetryTargetEvidence,
) migFBWitness {
	witness := migFBWitness{
		valid:        true,
		profileByGI:  map[uint32]string{},
		cisByGI:      map[uint32]map[uint32]struct{}{},
		hasCIByGI:    map[uint32]bool{},
		sampleAtByGI: map[uint32]time.Time{},
		conflictGI:   map[uint32]bool{},
	}
	for _, family := range []string{dcgmMigFBUsed, dcgmMigFBUsedBytes} {
		for _, sample := range samples[family] {
			if sample.Labels["__name__"] != family || sample.Labels["UUID"] != uuid {
				continue
			}
			if nodeCreated != nil && sample.SampleAt.Before(*nodeCreated) {
				continue
			}
			// Strict non-empty virtual identity exclusion: FB_USED witness rows
			// must be hardware instance counters, never per-pod/vGPU derived copies.
			if dcgmHasVirtualIdentityLabel(sample.Labels) {
				continue
			}
			if sample.SampleAt.IsZero() || sample.SampleAt.After(at) || at.Sub(sample.SampleAt) > provider.TelemetryMaxSampleAge {
				witness.valid = false
				continue
			}
			src := provider.TelemetryTarget{Job: sample.Labels["job"], Instance: sample.Labels["instance"]}
			if src != source {
				witness.valid = false
				continue
			}
			ev, ok := targets[src]
			if !ok || ev.Unavailable != nil || ev.Ambiguous ||
				provider.ConfirmTelemetryTargetAndNode(sample.Labels, ev.TargetLabels, src, node) != nil {
				witness.valid = false
				continue
			}
			giVal, err := strconv.ParseUint(sample.Labels["GPU_I_ID"], 10, 32)
			if err != nil {
				witness.valid = false
				continue
			}
			gi := uint32(giVal)
			normProfile := NormalizeMigProfile(sample.Labels["GPU_I_PROFILE"])
			if normProfile == "" {
				witness.valid = false
				witness.conflictGI[gi] = true
				continue
			}
			if prev, exists := witness.profileByGI[gi]; exists && prev != normProfile {
				witness.valid = false
				witness.conflictGI[gi] = true
				continue
			}
			witness.profileByGI[gi] = normProfile
			if prevAt, exists := witness.sampleAtByGI[gi]; exists && !prevAt.Equal(sample.SampleAt) {
				witness.valid = false
				witness.conflictGI[gi] = true
				continue
			}
			witness.sampleAtByGI[gi] = sample.SampleAt

			ciRaw := sample.Labels["GPU_CI_ID"]
			hasCI := ciRaw != ""
			if prevHasCI, seen := witness.hasCIByGI[gi]; seen && prevHasCI != hasCI {
				witness.valid = false
				witness.conflictGI[gi] = true
				continue
			}
			witness.hasCIByGI[gi] = hasCI
			if hasCI {
				ciVal, ciErr := strconv.ParseUint(ciRaw, 10, 32)
				if ciErr != nil {
					witness.valid = false
					witness.conflictGI[gi] = true
					continue
				}
				if witness.cisByGI[gi] == nil {
					witness.cisByGI[gi] = map[uint32]struct{}{}
				}
				witness.cisByGI[gi][uint32(ciVal)] = struct{}{}
			}
		}
	}
	return witness
}

func reconcileMigGrWithWitness(gr *migGrCollection, witness migFBWitness) {
	for key, entry := range gr.entries {
		gi := key.InstanceID
		if gr.ambiguousGIs[gi] {
			continue
		}
		if witness.conflictGI[gi] {
			gr.ambiguousGIs[gi] = true
			continue
		}
		wp, hasWitness := witness.profileByGI[gi]
		if !hasWitness {
			continue
		}
		if entry.sample.Profile != "" && entry.sample.Profile != wp {
			gr.ambiguousGIs[gi] = true
			continue
		}
		if wAt, ok := witness.sampleAtByGI[gi]; ok && !entry.sample.SampleAt.Equal(wAt) {
			gr.ambiguousGIs[gi] = true
			continue
		}
		if entry.sample.HasComputeID {
			if witness.hasCIByGI[gi] {
				if _, exists := witness.cisByGI[gi][entry.sample.ComputeID]; !exists {
					gr.ambiguousGIs[gi] = true
					continue
				}
			}
		} else if len(witness.cisByGI[gi]) > 1 {
			gr.ambiguousGIs[gi] = true
			continue
		} else if len(witness.cisByGI[gi]) == 1 {
			for onlyCI := range witness.cisByGI[gi] {
				ciCopy := onlyCI
				entry.sample.WitnessComputeID = &ciCopy
			}
		}
	}
}

func computeSliceWeightedDeviceUtil(
	device resourceview.Device,
	gr migGrCollection,
	witness migFBWitness,
	boundInstances []uint32,
	boundComplete bool,
) (provider.TelemetryReading, bool) {
	// Card-level slice-weighted MIG compute utilization requires full verified
	// slice geometry, complete bound-Pod visibility, single-CI-per-GI coverage,
	// same scrape-batch timestamps, and exact agreement with the same-target
	// FB_USED GI witness set.
	if device.Mode != ModeMig || device.ComputeSlicesTotal <= 0 || len(device.ComputeProfileSlices) == 0 ||
		!boundComplete || !witness.valid || gr.corruptGI || len(gr.ambiguousGIs) > 0 || len(witness.profileByGI) == 0 {
		return provider.TelemetryReading{}, false
	}

	// Each key carries (GI, CI, HasCI), so a second distinct CI on the same GI
	// collides in grByGI and rejects whole-card weighting.
	grByGI := make(map[uint32]*migGrEntry, len(gr.entries))
	for key, entry := range gr.entries {
		if _, dup := grByGI[key.InstanceID]; dup {
			return provider.TelemetryReading{}, false
		}
		grByGI[key.InstanceID] = entry
	}
	if len(grByGI) != len(witness.profileByGI) {
		return provider.TelemetryReading{}, false
	}

	var batchSampleAt time.Time
	for gi, witnessProfile := range witness.profileByGI {
		if len(witness.cisByGI[gi]) > 1 {
			return provider.TelemetryReading{}, false
		}
		entry, ok := grByGI[gi]
		if !ok || entry.sample.Profile == "" || entry.sample.Profile != witnessProfile {
			return provider.TelemetryReading{}, false
		}
		if wAt, hasAt := witness.sampleAtByGI[gi]; !hasAt || !entry.sample.SampleAt.Equal(wAt) {
			return provider.TelemetryReading{}, false
		}
		if batchSampleAt.IsZero() {
			batchSampleAt = entry.sample.SampleAt
		} else if !entry.sample.SampleAt.Equal(batchSampleAt) {
			return provider.TelemetryReading{}, false
		}
	}
	for _, boundGI := range boundInstances {
		if _, ok := grByGI[boundGI]; !ok {
			return provider.TelemetryReading{}, false
		}
	}

	var (
		totalObservedSlices int32
		weightedSum         float64
		rawName             string
	)
	for _, entry := range grByGI {
		sliceCount, ok := device.ComputeProfileSlices[entry.sample.Profile]
		if !ok || sliceCount <= 0 {
			return provider.TelemetryReading{}, false
		}
		totalObservedSlices += sliceCount
		if totalObservedSlices > device.ComputeSlicesTotal {
			return provider.TelemetryReading{}, false
		}
		weightedSum += float64(sliceCount) * entry.sample.Value
		if rawName == "" || entry.rawName == dcgmProfGrEngineUtilRatio {
			rawName = entry.rawName
		}
	}

	weightedPercent := (weightedSum / float64(device.ComputeSlicesTotal)) * 100
	if !provider.TelemetryFinite(weightedPercent) || weightedPercent < 0 {
		return provider.TelemetryReading{}, false
	}
	if weightedPercent > 100 && weightedPercent <= 100+1e-9 {
		weightedPercent = 100
	}
	if weightedPercent > 100 {
		return provider.TelemetryReading{}, false
	}

	return provider.TelemetryReading{
		Selection: provider.TelemetrySelection{
			Value:          weightedPercent,
			Source:         gr.source,
			SourceOverride: dcgmMigProfileSource,
			Node:           device.Identity.Node,
			RawName:        rawName,
			SampleAt:       batchSampleAt,
		},
	}, true
}

func sameMigProfilingValue(aName string, aVal float64, bName string, bVal float64) bool {
	if aVal == bVal {
		return true
	}
	if aName == bName {
		return false
	}
	aULP := math.Abs(math.Nextafter(aVal, 0) - aVal)
	bULP := math.Abs(math.Nextafter(bVal, 0) - bVal)
	return math.Abs(aVal-bVal) <= 4*math.Max(aULP, bULP)
}
