package nvidia

import (
	"errors"
	"math"
	"testing"
	"time"

	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

func testA100MigDevice(uuid, node string) resourceview.Device {
	return resourceview.Device{
		Identity: resourceview.DeviceIdentity{
			Provider: NvidiaGPUDevice,
			Node:     node,
			NodeUID:  "node-uid-a100",
			DeviceID: uuid,
		},
		Kind:               "physical",
		Vendor:             "nvidia",
		Model:              "NVIDIA-A100-SXM4-40GB",
		Mode:               ModeMig,
		ComputeSlicesTotal: 7,
		ComputeProfileSlices: map[string]int32{
			"1g.5gb":  1,
			"2g.10gb": 2,
			"3g.20gb": 3,
			"4g.20gb": 4,
			"7g.40gb": 7,
		},
	}
}

func makeMigSample(name, uuid, node string, value float64, at time.Time, target provider.TelemetryTarget, extra map[string]string) provider.TelemetrySample {
	labels := map[string]string{
		"__name__": name,
		"UUID":     uuid,
		"Hostname": node,
		"job":      target.Job,
		"instance": target.Instance,
	}
	for k, v := range extra {
		labels[k] = v
	}
	return provider.TelemetrySample{Labels: labels, Value: value, SampleAt: at}
}

func TestDCGMMigProfilingRealHardwareReplays(t *testing.T) {
	const (
		node = "a100-mig-host"
		gpu0 = "GPU-1765882b-eaef-d273-e611-df2b38a0f13e"
		gpu1 = "GPU-985cf126-651c-bce2-4343-384c2abd65ab"
	)
	at := time.Unix(1_760_000_000, 0).UTC()
	sampled := at.Add(-12 * time.Second)
	target := provider.TelemetryTarget{Job: "dcgm-exporter", Instance: "10.0.0.1:9400"}
	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{
		target: {TargetLabels: map[string]string{"job": target.Job, "instance": target.Instance, "node": node}},
	}
	dialect := inventoryDialect{}

	t.Run("DCGM 3.5.0 GI-only active ratio and MiB FB_USED witness", func(t *testing.T) {
		card0 := testA100MigDevice(gpu0, node)
		rows0 := provider.TelemetryRawFamilies{
			dcgmMigFBUsed: {
				makeMigSample(dcgmMigFBUsed, gpu0, node, 2681, sampled, target, map[string]string{"GPU_I_PROFILE": "1g.5gb", "GPU_I_ID": "11"}),
				makeMigSample(dcgmMigFBUsed, gpu0, node, 1143, sampled, target, map[string]string{"GPU_I_PROFILE": "1g.5gb", "GPU_I_ID": "12"}),
				makeMigSample(dcgmMigFBUsed, gpu0, node, 10533, sampled, target, map[string]string{"GPU_I_PROFILE": "3g.20gb", "GPU_I_ID": "1"}),
			},
			dcgmProfGrEngineActive: {
				makeMigSample(dcgmProfGrEngineActive, gpu0, node, 0.796047, sampled, target, map[string]string{"GPU_I_PROFILE": "1g.5gb", "GPU_I_ID": "11"}),
				makeMigSample(dcgmProfGrEngineActive, gpu0, node, 0.0, sampled, target, map[string]string{"GPU_I_PROFILE": "1g.5gb", "GPU_I_ID": "12"}),
				makeMigSample(dcgmProfGrEngineActive, gpu0, node, 0.197818, sampled, target, map[string]string{"GPU_I_PROFILE": "3g.20gb", "GPU_I_ID": "1"}),
			},
		}
		got := dialect.ReadInstanceProfiling(card0, rows0, at, nil, targets, []uint32{1, 11, 12}, true)
		if got.DeviceUtil.Err != nil {
			t.Fatalf("DeviceUtil err = %v", got.DeviceUtil.Err)
		}
		wantPct := ((1*0.796047 + 1*0.0 + 3*0.197818) / 7.0) * 100
		if math.Abs(got.DeviceUtil.Selection.Value-wantPct) > 1e-6 {
			t.Fatalf("DeviceUtil = %.6f%%, want %.6f%%", got.DeviceUtil.Selection.Value, wantPct)
		}
		if got.DeviceUtil.Selection.SourceOverride != dcgmMigProfileSource {
			t.Fatalf("SourceOverride = %q, want %q", got.DeviceUtil.Selection.SourceOverride, dcgmMigProfileSource)
		}
		if got.InstanceHasComputeID[11] || got.InstanceHasComputeID[12] || got.InstanceHasComputeID[1] {
			t.Fatalf("DCGM 3.5.0 should record HasComputeID=false: %+v", got.InstanceHasComputeID)
		}
		if s := got.Instances[provider.InstanceActivityKey{InstanceID: 11, HasComputeID: false}]; math.Abs(s.Value-0.796047) > 1e-9 {
			t.Fatalf("GI 11 sample = %+v, want 0.796047", s)
		}
	})

	t.Run("DCGM 4.8.4 MIG-prefixed profiles with GPU_CI_ID=0", func(t *testing.T) {
		card0 := testA100MigDevice(gpu0, node)
		rows0 := provider.TelemetryRawFamilies{
			dcgmMigFBUsed: {
				makeMigSample(dcgmMigFBUsed, gpu0, node, 10533, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsed, gpu0, node, 2681, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsed, gpu0, node, 35, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "12", "GPU_CI_ID": "0"}),
			},
			dcgmProfGrEngineActive: {
				makeMigSample(dcgmProfGrEngineActive, gpu0, node, 0.592159, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineActive, gpu0, node, 0.796034, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineActive, gpu0, node, 0, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "12", "GPU_CI_ID": "0"}),
			},
		}
		got := dialect.ReadInstanceProfiling(card0, rows0, at, nil, targets, []uint32{1, 11, 12}, true)
		if got.DeviceUtil.Err != nil {
			t.Fatalf("DeviceUtil err = %v", got.DeviceUtil.Err)
		}
		wantPct := ((3*0.592159 + 1*0.796034 + 1*0) / 7.0) * 100
		if math.Abs(got.DeviceUtil.Selection.Value-wantPct) > 1e-6 {
			t.Fatalf("DeviceUtil = %.6f%%, want %.6f%%", got.DeviceUtil.Selection.Value, wantPct)
		}
		if !got.InstanceHasComputeID[1] || !got.InstanceHasComputeID[11] || !got.InstanceHasComputeID[12] {
			t.Fatalf("DCGM 4.8.4 should record HasComputeID=true: %+v", got.InstanceHasComputeID)
		}
	})

	t.Run("DCGM 4.10.0 UTIL_RATIO and FB_USED_BYTES on dual A100 MIG cards", func(t *testing.T) {
		card0 := testA100MigDevice(gpu0, node)
		rows0 := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 11044782080, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 2811232256, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 1198522368, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "12", "GPU_CI_ID": "0"}),
			},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.593226, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.795472, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "12", "GPU_CI_ID": "0"}),
			},
		}
		got0 := dialect.ReadInstanceProfiling(card0, rows0, at, nil, targets, []uint32{1, 11, 12}, true)
		if got0.DeviceUtil.Err != nil {
			t.Fatalf("GPU 0 DeviceUtil err = %v", got0.DeviceUtil.Err)
		}
		want0 := ((3*0.593226 + 1*0.795472 + 1*0) / 7.0) * 100 // 36.787857%
		if math.Abs(got0.DeviceUtil.Selection.Value-want0) > 1e-6 {
			t.Fatalf("GPU 0 DeviceUtil = %.6f%%, want %.6f%%", got0.DeviceUtil.Selection.Value, want0)
		}

		card1 := testA100MigDevice(gpu1, node)
		rows1 := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu1, node, 5585829888, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 2g.10gb", "GPU_I_ID": "3", "GPU_CI_ID": "0"}),
			},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu1, node, 0.496068, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 2g.10gb", "GPU_I_ID": "3", "GPU_CI_ID": "0"}),
			},
		}
		got1 := dialect.ReadInstanceProfiling(card1, rows1, at, nil, targets, []uint32{3}, true)
		if got1.DeviceUtil.Err != nil {
			t.Fatalf("GPU 1 DeviceUtil err = %v", got1.DeviceUtil.Err)
		}
		want1 := ((2 * 0.496068) / 7.0) * 100 // 14.173371%
		if math.Abs(got1.DeviceUtil.Selection.Value-want1) > 1e-6 {
			t.Fatalf("GPU 1 DeviceUtil = %.6f%%, want %.6f%%", got1.DeviceUtil.Selection.Value, want1)
		}
		dualAvg := (got0.DeviceUtil.Selection.Value + got1.DeviceUtil.Selection.Value) / 2
		if math.Abs(dualAvg-25.480614) > 1e-5 {
			t.Fatalf("dual-card avg = %.6f%%, want ~25.480614%%", dualAvg)
		}
	})

	t.Run("warm unbound GI after Pod deletion stays covered by FB_USED witness", func(t *testing.T) {
		card0 := testA100MigDevice(gpu0, node)
		rows0 := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 11044782080, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 2811232256, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 37224448, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "12", "GPU_CI_ID": "0"}),
			},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.593363, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.795942, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "12", "GPU_CI_ID": "0"}),
			},
		}
		// Only GI 1 and GI 11 remain bound; GI 12 is warm and idle in hardware.
		got := dialect.ReadInstanceProfiling(card0, rows0, at, nil, targets, []uint32{1, 11}, true)
		if got.DeviceUtil.Err != nil {
			t.Fatalf("DeviceUtil err = %v", got.DeviceUtil.Err)
		}
		want := ((3*0.593363 + 1*0.795942 + 1*0) / 7.0) * 100
		if math.Abs(got.DeviceUtil.Selection.Value-want) > 1e-6 {
			t.Fatalf("DeviceUtil = %.6f%%, want %.6f%%", got.DeviceUtil.Selection.Value, want)
		}
	})
}

func TestDCGMMigProfilingCompletenessAndSafetyGuards(t *testing.T) {
	const (
		node = "a100-mig-host"
		gpu0 = "GPU-0000"
	)
	at := time.Unix(1_760_000_000, 0).UTC()
	sampled := at.Add(-10 * time.Second)
	target := provider.TelemetryTarget{Job: "dcgm-exporter", Instance: "10.0.0.1:9400"}
	otherTarget := provider.TelemetryTarget{Job: "dcgm-exporter", Instance: "10.0.0.2:9400"}
	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{
		target:      {TargetLabels: map[string]string{"job": target.Job, "instance": target.Instance, "node": node}},
		otherTarget: {TargetLabels: map[string]string{"job": otherTarget.Job, "instance": otherTarget.Instance, "node": node}},
	}
	dialect := inventoryDialect{}
	card := testA100MigDevice(gpu0, node)

	t.Run("missing GI in GR_ENGINE caught by FB_USED witness withholds card util while preserving other container instances", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 1000, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
			},
			dcgmProfGrEngineUtilRatio: {
				// GI 1 dropped from GR_ENGINE.
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.80, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
			},
		}
		got := dialect.ReadInstanceProfiling(card, rows, at, nil, targets, []uint32{1, 11}, true)
		if !errors.Is(got.DeviceUtil.Err, provider.ErrTelemetryMissing) {
			t.Fatalf("DeviceUtil err = %v, want ErrTelemetryMissing", got.DeviceUtil.Err)
		}
		if s, ok := got.Instances[provider.InstanceActivityKey{InstanceID: 11, ComputeID: 0, HasComputeID: true}]; !ok || s.Value != 0.80 {
			t.Fatalf("independent GI 11 container sample = (%+v, %v), want 0.80", s, ok)
		}
	})

	t.Run("bound GI absent from both GR_ENGINE and FB_USED still withholds card util", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
			},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.80, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
			},
		}
		got := dialect.ReadInstanceProfiling(card, rows, at, nil, targets, []uint32{1, 11}, true)
		if !errors.Is(got.DeviceUtil.Err, provider.ErrTelemetryMissing) {
			t.Fatalf("DeviceUtil err = %v, want ErrTelemetryMissing", got.DeviceUtil.Err)
		}
	})

	t.Run("multi-CI within one GI withholds card util while keeping distinct CI container samples", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "1"}),
			},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.75, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.25, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "1"}),
			},
		}
		got := dialect.ReadInstanceProfiling(card, rows, at, nil, targets, []uint32{1}, true)
		if !errors.Is(got.DeviceUtil.Err, provider.ErrTelemetryMissing) {
			t.Fatalf("multi-CI DeviceUtil err = %v, want ErrTelemetryMissing", got.DeviceUtil.Err)
		}
		if s := got.Instances[provider.InstanceActivityKey{InstanceID: 1, ComputeID: 0, HasComputeID: true}]; s.Value != 0.75 {
			t.Fatalf("CI 0 sample = %+v, want 0.75", s)
		}
		if s := got.Instances[provider.InstanceActivityKey{InstanceID: 1, ComputeID: 1, HasComputeID: true}]; s.Value != 0.25 {
			t.Fatalf("CI 1 sample = %+v, want 0.25", s)
		}
	})

	t.Run("zero GR_ENGINE rows (DCP disabled) returns missing, never fake 0%", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
			},
		}
		got := dialect.ReadInstanceProfiling(card, rows, at, nil, targets, []uint32{11}, true)
		if !errors.Is(got.DeviceUtil.Err, provider.ErrTelemetryMissing) || len(got.Instances) != 0 {
			t.Fatalf("missing DCP = %+v, want ErrTelemetryMissing and empty instances", got)
		}
	})

	t.Run("out-of-range, conflicting aliases, and dual targets are rejected", func(t *testing.T) {
		outOfRange := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes:        {makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"})},
			dcgmProfGrEngineUtilRatio: {makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 1.2, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"})},
		}
		gotOOR := dialect.ReadInstanceProfiling(card, outOfRange, at, nil, targets, []uint32{11}, true)
		if !errors.Is(gotOOR.DeviceUtil.Err, provider.ErrTelemetryInvalid) || len(gotOOR.Instances) != 0 {
			t.Fatalf("out-of-range = %+v, want ErrTelemetryInvalid", gotOOR)
		}

		conflictAlias := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes:        {makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"})},
			dcgmProfGrEngineActive:    {makeMigSample(dcgmProfGrEngineActive, gpu0, node, 0.4, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"})},
			dcgmProfGrEngineUtilRatio: {makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.6, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"})},
		}
		gotConflict := dialect.ReadInstanceProfiling(card, conflictAlias, at, nil, targets, []uint32{11}, true)
		if gotConflict.DeviceUtil.Err == nil || len(gotConflict.Instances) != 0 || !gotConflict.AmbiguousInstances[11] {
			t.Fatalf("conflicting alias = %+v, want GI 11 ambiguous", gotConflict)
		}

		dualTarget := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"})},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.5, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.5, sampled, otherTarget, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
			},
		}
		gotDual := dialect.ReadInstanceProfiling(card, dualTarget, at, nil, targets, []uint32{11}, true)
		if !errors.Is(gotDual.DeviceUtil.Err, provider.ErrTelemetryAmbiguous) || len(gotDual.Instances) != 0 {
			t.Fatalf("dual target = %+v, want ErrTelemetryAmbiguous and empty instances", gotDual)
		}
	})

	t.Run("unverified ComputeSlicesTotal or slice sum exceeding D withholds card util while preserving instances", func(t *testing.T) {
		unverified := card
		unverified.ComputeSlicesTotal = 0
		rows := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes:        {makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"})},
			dcgmProfGrEngineUtilRatio: {makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.5, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"})},
		}
		gotUnv := dialect.ReadInstanceProfiling(unverified, rows, at, nil, targets, []uint32{11}, true)
		if !errors.Is(gotUnv.DeviceUtil.Err, provider.ErrTelemetryMissing) || len(gotUnv.Instances) != 1 {
			t.Fatalf("unverified card = %+v, want missing DeviceUtil with 1 container sample", gotUnv)
		}

		// 4g + 4g = 8 slices > D=7 -> withhold card util.
		overflow := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 4g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 4g.20gb", "GPU_I_ID": "2", "GPU_CI_ID": "0"}),
			},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.5, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 4g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.5, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 4g.20gb", "GPU_I_ID": "2", "GPU_CI_ID": "0"}),
			},
		}
		gotOver := dialect.ReadInstanceProfiling(card, overflow, at, nil, targets, []uint32{1, 2}, true)
		if !errors.Is(gotOver.DeviceUtil.Err, provider.ErrTelemetryMissing) {
			t.Fatalf("overflow slices DeviceUtil err = %v, want ErrTelemetryMissing", gotOver.DeviceUtil.Err)
		}
	})

	t.Run("FB_USED CI mismatch, GI-only multi-CI, and scrape-batch skew disqualify conflicting GI while keeping independent GIs", func(t *testing.T) {
		// 1. GI 1 has FB_USED CI=1 while GR_ENGINE reports CI=0; GI 11 & 12 match CI=0.
		ciConflict := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 1000, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "1"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 250, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "12", "GPU_CI_ID": "0"}),
			},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.59, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.80, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.0, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "12", "GPU_CI_ID": "0"}),
			},
		}
		gotCI := dialect.ReadInstanceProfiling(card, ciConflict, at, nil, targets, []uint32{1, 11, 12}, true)
		if !errors.Is(gotCI.DeviceUtil.Err, provider.ErrTelemetryMissing) {
			t.Fatalf("CI conflict DeviceUtil err = %v, want ErrTelemetryMissing", gotCI.DeviceUtil.Err)
		}
		if !gotCI.AmbiguousInstances[1] {
			t.Fatalf("CI conflict should mark GI 1 ambiguous: %+v", gotCI.AmbiguousInstances)
		}
		if _, exists := gotCI.Instances[provider.InstanceActivityKey{InstanceID: 1, ComputeID: 0, HasComputeID: true}]; exists {
			t.Fatalf("CI conflict should drop GI 1 from container instances: %+v", gotCI.Instances)
		}
		if s, ok := gotCI.Instances[provider.InstanceActivityKey{InstanceID: 11, ComputeID: 0, HasComputeID: true}]; !ok || s.Value != 0.80 {
			t.Fatalf("independent GI 11 should survive CI conflict on GI 1: (%+v, %v)", s, ok)
		}

		// 2. GI-only GR_ENGINE against multi-CI FB_USED on GI 1 disqualifies GI 1 while keeping GI 11.
		giOnlyMultiCI := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "1"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
			},
			dcgmProfGrEngineActive: {
				makeMigSample(dcgmProfGrEngineActive, gpu0, node, 0.60, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1"}),
				makeMigSample(dcgmProfGrEngineActive, gpu0, node, 0.70, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11"}),
			},
		}
		gotMulti := dialect.ReadInstanceProfiling(card, giOnlyMultiCI, at, nil, targets, []uint32{1, 11}, true)
		if !errors.Is(gotMulti.DeviceUtil.Err, provider.ErrTelemetryMissing) || !gotMulti.AmbiguousInstances[1] {
			t.Fatalf("GI-only multi-CI = %+v, want GI 1 ambiguous and card util withheld", gotMulti)
		}
		if _, exists := gotMulti.Instances[provider.InstanceActivityKey{InstanceID: 1, HasComputeID: false}]; exists {
			t.Fatalf("GI-only multi-CI should drop GI 1 from container instances: %+v", gotMulti.Instances)
		}
		if s, ok := gotMulti.Instances[provider.InstanceActivityKey{InstanceID: 11, HasComputeID: false}]; !ok || s.Value != 0.70 || s.WitnessComputeID == nil || *s.WitnessComputeID != 0 {
			t.Fatalf("independent GI 11 should survive GI-only multi-CI on GI 1 and retain WitnessComputeID=0: (%+v, %v)", s, ok)
		}

		// 3. Scrape-batch timestamp skew (GR_ENGINE 2 minutes earlier than FB_USED) withholds card util and skewed GI.
		skewedAt := sampled.Add(-2 * time.Minute)
		skewed := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 1000, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 500, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
			},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.59, skewedAt, target, map[string]string{"GPU_I_PROFILE": "MIG 3g.20gb", "GPU_I_ID": "1", "GPU_CI_ID": "0"}),
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.80, sampled, target, map[string]string{"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0"}),
			},
		}
		gotSkew := dialect.ReadInstanceProfiling(card, skewed, at, nil, targets, []uint32{1, 11}, true)
		if !errors.Is(gotSkew.DeviceUtil.Err, provider.ErrTelemetryMissing) || !gotSkew.AmbiguousInstances[1] {
			t.Fatalf("timestamp skew = %+v, want GI 1 ambiguous and card util withheld", gotSkew)
		}
		if _, exists := gotSkew.Instances[provider.InstanceActivityKey{InstanceID: 1, ComputeID: 0, HasComputeID: true}]; exists {
			t.Fatalf("skewed GI 1 should drop from container instances: %+v", gotSkew.Instances)
		}
		if s, ok := gotSkew.Instances[provider.InstanceActivityKey{InstanceID: 11, ComputeID: 0, HasComputeID: true}]; !ok || s.Value != 0.80 {
			t.Fatalf("aligned GI 11 should survive timestamp skew on GI 1: (%+v, %v)", s, ok)
		}
	})

	t.Run("virtual identity predicates keep target-delta on GR and strict exclusion on FB_USED witness", func(t *testing.T) {
		targetWithVGPU := provider.TelemetryTargetEvidence{
			TargetLabels: map[string]string{"job": target.Job, "instance": target.Instance, "node": node, "vgpu": "host"},
		}
		targetsWithVGPU := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{target: targetWithVGPU}

		// Target and sample both carry vgpu=host: GR accepts the physical instance row,
		// while FB_USED strictly excludes any non-empty virtual-identity label so card weighting is withheld.
		sameTargetVGPU := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 1000, sampled, target, map[string]string{
					"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0", "vgpu": "host",
				}),
			},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.50, sampled, target, map[string]string{
					"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0", "vgpu": "host",
				}),
			},
		}
		gotSame := dialect.ReadInstanceProfiling(card, sameTargetVGPU, at, nil, targetsWithVGPU, []uint32{11}, true)
		if s, ok := gotSame.Instances[provider.InstanceActivityKey{InstanceID: 11, ComputeID: 0, HasComputeID: true}]; !ok || s.Value != 0.50 {
			t.Fatalf("GR row with identical target vgpu label should be kept: (%+v, %v)", s, ok)
		}
		if gotSame.DeviceUtil.Err == nil {
			t.Fatalf("FB_USED witness with non-empty vgpu must be excluded and withhold card util, got %+v", gotSame.DeviceUtil)
		}

		// Sample introduces exported_vgpu=guest not on target: both GR and FB_USED reject it.
		guestExported := provider.TelemetryRawFamilies{
			dcgmMigFBUsedBytes: {
				makeMigSample(dcgmMigFBUsedBytes, gpu0, node, 1000, sampled, target, map[string]string{
					"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0", "exported_vgpu": "guest",
				}),
			},
			dcgmProfGrEngineUtilRatio: {
				makeMigSample(dcgmProfGrEngineUtilRatio, gpu0, node, 0.50, sampled, target, map[string]string{
					"GPU_I_PROFILE": "MIG 1g.5gb", "GPU_I_ID": "11", "GPU_CI_ID": "0", "exported_vgpu": "guest",
				}),
			},
		}
		gotGuest := dialect.ReadInstanceProfiling(card, guestExported, at, nil, targets, []uint32{11}, true)
		if len(gotGuest.Instances) != 0 || !gotGuest.AmbiguousInstances[11] || gotGuest.DeviceUtil.Err == nil {
			t.Fatalf("exported_vgpu=guest must be rejected by both GR and FB_USED, got %+v", gotGuest)
		}
	})
}
