package nvidia

import (
	"errors"
	"math"
	"testing"
	"time"

	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

func testNvidiaCard() resourceview.Device {
	return resourceview.Device{
		Identity: resourceview.DeviceIdentity{
			Provider: NvidiaGPUDevice,
			Node:     "gpu-node-1",
			NodeUID:  "node-uid-1",
			DeviceID: "GPU-0001",
		},
		Kind: "physical",
	}
}

func testTargetEvidence() (provider.TelemetryTarget, map[provider.TelemetryTarget]provider.TelemetryTargetEvidence) {
	target := provider.TelemetryTarget{Job: "dcgm-exporter", Instance: "10.0.0.1:9400"}
	return target, map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{
		target: {TargetLabels: map[string]string{"job": target.Job, "instance": target.Instance, "node": "gpu-node-1"}},
	}
}

func makeDCGMSample(name string, value float64, at time.Time, target provider.TelemetryTarget, extra map[string]string) provider.TelemetrySample {
	labels := map[string]string{
		"__name__": name,
		"UUID":     "GPU-0001",
		"node":     "gpu-node-1",
		"job":      target.Job,
		"instance": target.Instance,
	}
	for k, v := range extra {
		labels[k] = v
	}
	return provider.TelemetrySample{Labels: labels, Value: value, SampleAt: at}
}

func TestDCGMTelemetryDialectLegacyAndModernDefaults(t *testing.T) {
	at := time.Unix(1_760_000_000, 0).UTC()
	sampled := at.Add(-15 * time.Second)
	dialect := NewTelemetryDialect()
	card := testNvidiaCard()
	target, targets := testTargetEvidence()

	t.Run("legacy 3.x-4.8.4 defaults", func(t *testing.T) {
		meta := map[string]string{"device": "nvidia0", "DCGM_FI_DRIVER_VERSION": "550.54.15"}
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL":    {makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 62, sampled, target, meta)},
			"DCGM_FI_DEV_FB_USED":     {makeDCGMSample("DCGM_FI_DEV_FB_USED", 10240, sampled, target, meta)},
			"DCGM_FI_DEV_FB_FREE":     {makeDCGMSample("DCGM_FI_DEV_FB_FREE", 30720, sampled, target, meta)},
			"DCGM_FI_DEV_GPU_TEMP":    {makeDCGMSample("DCGM_FI_DEV_GPU_TEMP", 58, sampled, target, meta)},
			"DCGM_FI_DEV_MEMORY_TEMP": {makeDCGMSample("DCGM_FI_DEV_MEMORY_TEMP", 64, sampled, target, meta)},
			"DCGM_FI_DEV_POWER_USAGE": {makeDCGMSample("DCGM_FI_DEV_POWER_USAGE", 215.5, sampled, target, meta)},
			"DCGM_FI_DEV_FAN_SPEED":   {makeDCGMSample("DCGM_FI_DEV_FAN_SPEED", 45, sampled, target, meta)},
			"DCGM_FI_DEV_XID_ERRORS":  {makeDCGMSample("DCGM_FI_DEV_XID_ERRORS", 79, sampled, target, meta)},
		}

		got := dialect.ReadDevice(card, rows, at, nil, targets)
		assertReadingValue(t, "Util", got.Util, 62)
		assertReadingValue(t, "Used", got.Used, 10240)
		assertReadingValue(t, "Total", got.Total, 40960)
		assertReadingValue(t, "Temperature", got.Temperature, 58)
		assertReadingValue(t, "MemoryTemperature", got.MemoryTemperature, 64)
		assertReadingValue(t, "Power", got.Power, 215.5)
		assertReadingValue(t, "FanSpeedPercent", got.FanSpeedPercent, 45)
		assertReadingValue(t, "LastErrorCode", got.LastErrorCode, 79)
		if got.DriverVersion != "550.54.15" || got.DeviceNo != "nvidia0" {
			t.Fatalf("metadata = (%q, %q), want (%q, %q)", got.DriverVersion, got.DeviceNo, "550.54.15", "nvidia0")
		}
	})

	t.Run("modern 4.9/4.10 defaults with omitted fan and zero XID", func(t *testing.T) {
		meta := map[string]string{"device": "nvidia1", "DCGM_FI_SYSTEM_DRIVER_VERSION": "570.124.06"}
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL_RATIO":      {makeDCGMSample("DCGM_FI_DEV_GPU_UTIL_RATIO", 0.42, sampled, target, meta)},
			"DCGM_FI_DEV_FB_USED_BYTES":       {makeDCGMSample("DCGM_FI_DEV_FB_USED_BYTES", 8192*provider.BytesPerMiB, sampled, target, meta)},
			"DCGM_FI_DEV_FB_FREE_BYTES":       {makeDCGMSample("DCGM_FI_DEV_FB_FREE_BYTES", 32768*provider.BytesPerMiB, sampled, target, meta)},
			"DCGM_FI_DEV_GPU_TEMP_CELSIUS":    {makeDCGMSample("DCGM_FI_DEV_GPU_TEMP_CELSIUS", 51, sampled, target, meta)},
			"DCGM_FI_DEV_MEMORY_TEMP_CELSIUS": {makeDCGMSample("DCGM_FI_DEV_MEMORY_TEMP_CELSIUS", 59, sampled, target, meta)},
			"DCGM_FI_DEV_BOARD_POWER_WATTS":   {makeDCGMSample("DCGM_FI_DEV_BOARD_POWER_WATTS", 180.25, sampled, target, meta)},
			"DCGM_FI_DEV_XID_ERROR":           {makeDCGMSample("DCGM_FI_DEV_XID_ERROR", 0, sampled, target, meta)},
		}

		got := dialect.ReadDevice(card, rows, at, nil, targets)
		assertReadingValue(t, "Util", got.Util, 42)
		assertReadingValue(t, "Used", got.Used, 8192)
		assertReadingValue(t, "Total", got.Total, 40960)
		assertReadingValue(t, "Temperature", got.Temperature, 51)
		assertReadingValue(t, "MemoryTemperature", got.MemoryTemperature, 59)
		assertReadingValue(t, "Power", got.Power, 180.25)
		assertReadingValue(t, "LastErrorCode", got.LastErrorCode, 0)
		if !errors.Is(got.FanSpeedPercent.Err, provider.ErrTelemetryMissing) {
			t.Fatalf("omitted fan speed err = %v, want ErrTelemetryMissing", got.FanSpeedPercent.Err)
		}
		if got.DriverVersion != "570.124.06" || got.DeviceNo != "nvidia1" {
			t.Fatalf("metadata = (%q, %q), want (%q, %q)", got.DriverVersion, got.DeviceNo, "570.124.06", "nvidia1")
		}
	})
}

func TestDCGMTelemetryDialectMiBBytesFloorReconciliation(t *testing.T) {
	at := time.Unix(1_760_000_000, 0).UTC()
	sampled := at.Add(-10 * time.Second)
	dialect := NewTelemetryDialect()
	card := testNvidiaCard()
	target, targets := testTargetEvidence()

	usedBytes := float64(256*provider.BytesPerMiB + 600*provider.BytesPerKiB)
	freeBytes := float64(767*provider.BytesPerMiB + 424*provider.BytesPerKiB)

	t.Run("sub-MiB floor matches and retains exact bytes", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_FB_USED":       {makeDCGMSample("DCGM_FI_DEV_FB_USED", 256, sampled, target, nil)},
			"DCGM_FI_DEV_FB_USED_BYTES": {makeDCGMSample("DCGM_FI_DEV_FB_USED_BYTES", usedBytes, sampled, target, nil)},
			"DCGM_FI_DEV_FB_FREE":       {makeDCGMSample("DCGM_FI_DEV_FB_FREE", 767, sampled, target, nil)},
			"DCGM_FI_DEV_FB_FREE_BYTES": {makeDCGMSample("DCGM_FI_DEV_FB_FREE_BYTES", freeBytes, sampled, target, nil)},
		}
		got := dialect.ReadDevice(card, rows, at, nil, targets)
		if got.Used.Err != nil {
			t.Fatalf("Used err = %v, want nil", got.Used.Err)
		}
		if got.Used.Selection.RawName != "DCGM_FI_DEV_FB_USED_BYTES" {
			t.Fatalf("Used RawName = %q, want DCGM_FI_DEV_FB_USED_BYTES", got.Used.Selection.RawName)
		}
		if gotBytes := got.Used.Selection.Value * dialect.MemoryScale(); gotBytes != usedBytes {
			t.Fatalf("Used bytes = %.0f, want %.0f", gotBytes, usedBytes)
		}
		if got.Total.Err != nil {
			t.Fatalf("Total err = %v, want nil", got.Total.Err)
		}
		if gotTotalBytes := got.Total.Selection.Value * dialect.MemoryScale(); gotTotalBytes != usedBytes+freeBytes {
			t.Fatalf("Total bytes = %.0f, want %.0f", gotTotalBytes, usedBytes+freeBytes)
		}
	})

	t.Run("sub-1MiB bytes with legacy zero retains exact bytes", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_FB_USED":       {makeDCGMSample("DCGM_FI_DEV_FB_USED", 0, sampled, target, nil)},
			"DCGM_FI_DEV_FB_USED_BYTES": {makeDCGMSample("DCGM_FI_DEV_FB_USED_BYTES", 500, sampled, target, nil)},
			"DCGM_FI_DEV_FB_FREE":       {makeDCGMSample("DCGM_FI_DEV_FB_FREE", 1023, sampled, target, nil)},
			"DCGM_FI_DEV_FB_FREE_BYTES": {makeDCGMSample("DCGM_FI_DEV_FB_FREE_BYTES", float64(1024*provider.BytesPerMiB-500), sampled, target, nil)},
		}
		got := dialect.ReadDevice(card, rows, at, nil, targets)
		if got.Used.Err != nil || got.Used.Selection.Value*dialect.MemoryScale() != 500 {
			t.Fatalf("Used = %+v, want 500 bytes", got.Used)
		}
		if got.Total.Err != nil || got.Total.Selection.Value*dialect.MemoryScale() != float64(1024*provider.BytesPerMiB) {
			t.Fatalf("Total = %+v, want 1024 MiB", got.Total)
		}
	})

	t.Run("rounded-up or mismatched legacy MiB is still rejected", func(t *testing.T) {
		for _, badMiB := range []float64{255, 257} {
			rows := provider.TelemetryRawFamilies{
				"DCGM_FI_DEV_FB_USED":       {makeDCGMSample("DCGM_FI_DEV_FB_USED", badMiB, sampled, target, nil)},
				"DCGM_FI_DEV_FB_USED_BYTES": {makeDCGMSample("DCGM_FI_DEV_FB_USED_BYTES", usedBytes, sampled, target, nil)},
			}
			if got := dialect.ReadDevice(card, rows, at, nil, targets).Used; !errors.Is(got.Err, provider.ErrTelemetryAmbiguous) {
				t.Fatalf("legacy MiB %v vs %.0f bytes: err = %v, want ErrTelemetryAmbiguous", badMiB, usedBytes, got.Err)
			}
		}
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_FB_USED":       {makeDCGMSample("DCGM_FI_DEV_FB_USED", 1, sampled, target, nil)},
			"DCGM_FI_DEV_FB_USED_BYTES": {makeDCGMSample("DCGM_FI_DEV_FB_USED_BYTES", float64(provider.BytesPerMiB-1), sampled, target, nil)},
		}
		if got := dialect.ReadDevice(card, rows, at, nil, targets).Used; !errors.Is(got.Err, provider.ErrTelemetryAmbiguous) {
			t.Fatalf("legacy 1 MiB vs (1 MiB - 1 byte): err = %v, want ErrTelemetryAmbiguous", got.Err)
		}
	})
}

func TestDCGMTelemetryDialectPodRatioAboveOneAndMIGRows(t *testing.T) {
	at := time.Unix(1_760_000_000, 0).UTC()
	sampled := at.Add(-10 * time.Second)
	dialect := NewTelemetryDialect()
	card := testNvidiaCard()
	target, targets := testTargetEvidence()

	t.Run("pod utilization ratio above 1 is ignored when physical row exists", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL_RATIO": {
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL_RATIO", 1.45, sampled, target, map[string]string{"pod": "trainer-0", "namespace": "ml"}),
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL_RATIO", 0.75, sampled, target, nil),
			},
		}
		got := dialect.ReadDevice(card, rows, at, nil, targets)
		assertReadingValue(t, "Util", got.Util, 75)
	})

	t.Run("pod-only utilization ratio above 1 returns ambiguous instead of invalid", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL_RATIO": {
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL_RATIO", 1.45, sampled, target, map[string]string{"pod": "trainer-0", "namespace": "ml"}),
			},
		}
		got := dialect.ReadDevice(card, rows, at, nil, targets)
		if !errors.Is(got.Util.Err, provider.ErrTelemetryAmbiguous) {
			t.Fatalf("pod-only util ratio > 1 err = %v, want ErrTelemetryAmbiguous", got.Util.Err)
		}
	})

	t.Run("standard PodMapper whole-GPU rows are accepted while vgpu and conflicting pod rows are rejected", func(t *testing.T) {
		for name, podLabels := range map[string]map[string]string{
			"direct pod labels":   {"pod": "trainer-0", "namespace": "ml", "container": "worker"},
			"exported pod labels": {"exported_pod": "trainer-0", "exported_namespace": "ml", "exported_container": "worker"},
		} {
			t.Run(name, func(t *testing.T) {
				rows := provider.TelemetryRawFamilies{
					"DCGM_FI_DEV_GPU_UTIL": {makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 62, sampled, target, podLabels)},
					"DCGM_FI_DEV_FB_USED":  {makeDCGMSample("DCGM_FI_DEV_FB_USED", 10240, sampled, target, podLabels)},
					"DCGM_FI_DEV_FB_FREE":  {makeDCGMSample("DCGM_FI_DEV_FB_FREE", 30720, sampled, target, podLabels)},
				}
				got := dialect.ReadDevice(card, rows, at, nil, targets)
				assertReadingValue(t, "Util", got.Util, 62)
				assertReadingValue(t, "Used", got.Used, 10240)
				assertReadingValue(t, "Total", got.Total, 40960)
			})
		}

		// Prefer unlabelled physical row over PodMapper copy on the same target.
		both := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL": {
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 35, sampled, target, map[string]string{"pod": "trainer-0", "namespace": "ml"}),
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 62, sampled, target, nil),
			},
		}
		assertReadingValue(t, "Util(prefer unlabelled)", dialect.ReadDevice(card, both, at, nil, targets).Util, 62)

		// Virtual-GPU derived rows (vgpu / exported_vgpu / pod_uid / exported_pod_uid) remain rejected.
		for _, extra := range []map[string]string{
			{"vgpu": "0", "pod": "trainer-0", "namespace": "ml"},
			{"exported_vgpu": "guest", "pod": "trainer-0", "namespace": "ml"},
			{"pod_uid": "uid-1", "pod": "trainer-0", "namespace": "ml"},
			{"exported_pod_uid": "uid-1", "pod": "trainer-0", "namespace": "ml"},
		} {
			rows := provider.TelemetryRawFamilies{
				"DCGM_FI_DEV_GPU_UTIL": {makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 45, sampled, target, extra)},
			}
			if got := dialect.ReadDevice(card, rows, at, nil, targets).Util; !errors.Is(got.Err, provider.ErrTelemetryAmbiguous) {
				t.Fatalf("vgpu/pod_uid row %v err = %v, want ErrTelemetryAmbiguous", extra, got.Err)
			}
		}

		// Target-attached labels matching the scrape target itself stay accepted on physical rows.
		targetWithVgpu := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{
			target: {TargetLabels: map[string]string{"job": target.Job, "instance": target.Instance, "node": "gpu-node-1", "vgpu": "host"}},
		}
		targetInherited := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL": {makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 54, sampled, target, map[string]string{"vgpu": "host"})},
		}
		assertReadingValue(t, "Util(target-inherited vgpu)", dialect.ReadDevice(card, targetInherited, at, nil, targetWithVgpu).Util, 54)

		// Conflicting per-pod rows without an unlabelled physical row are rejected.
		conflicting := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL": {
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 30, sampled, target, map[string]string{"pod": "pod-a", "namespace": "ml"}),
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 70, sampled, target, map[string]string{"pod": "pod-b", "namespace": "ml"}),
			},
		}
		if got := dialect.ReadDevice(card, conflicting, at, nil, targets).Util; !errors.Is(got.Err, provider.ErrTelemetryAmbiguous) {
			t.Fatalf("conflicting pod rows err = %v, want ErrTelemetryAmbiguous", got.Err)
		}

		// Cross-target PodMapper row alongside an unlabelled physical row stays ambiguous.
		otherTarget := provider.TelemetryTarget{Job: "dcgm-exporter", Instance: "10.0.0.2:9400"}
		twoTargets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{
			target:      targets[target],
			otherTarget: {TargetLabels: map[string]string{"job": otherTarget.Job, "instance": otherTarget.Instance, "node": "gpu-node-1"}},
		}
		crossTarget := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL": {
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 62, sampled, target, nil),
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 62, sampled, otherTarget, map[string]string{"pod": "trainer-0"}),
			},
		}
		if got := dialect.ReadDevice(card, crossTarget, at, nil, twoTargets).Util; !errors.Is(got.Err, provider.ErrTelemetryAmbiguous) {
			t.Fatalf("cross-target unlabelled+pod err = %v, want ErrTelemetryAmbiguous", got.Err)
		}
	})

	t.Run("physical utilization ratio above 1 fails range check", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL_RATIO": {
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL_RATIO", 37, sampled, target, nil),
			},
		}
		got := dialect.ReadDevice(card, rows, at, nil, targets)
		if !errors.Is(got.Util.Err, provider.ErrTelemetryInvalid) {
			t.Fatalf("physical util ratio = 37 err = %v, want ErrTelemetryInvalid", got.Util.Err)
		}
	})

	t.Run("MIG instance and compute-instance rows are excluded across sensors and metadata", func(t *testing.T) {
		migMeta := map[string]string{"GPU_I_ID": "0", "device": "nvidia9", "DCGM_FI_SYSTEM_DRIVER_VERSION": "999.0"}
		ciMeta := map[string]string{"GPU_CI_ID": "0", "device": "nvidia8", "DCGM_FI_SYSTEM_DRIVER_VERSION": "888.0"}
		physMeta := map[string]string{"device": "nvidia0", "DCGM_FI_SYSTEM_DRIVER_VERSION": "570.124"}
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_TEMP_CELSIUS": {
				makeDCGMSample("DCGM_FI_DEV_GPU_TEMP_CELSIUS", 99, sampled, target, migMeta),
				makeDCGMSample("DCGM_FI_DEV_GPU_TEMP_CELSIUS", 88, sampled, target, ciMeta),
				makeDCGMSample("DCGM_FI_DEV_GPU_TEMP_CELSIUS", 52, sampled, target, physMeta),
			},
			"DCGM_FI_DEV_BOARD_POWER_WATTS": {
				makeDCGMSample("DCGM_FI_DEV_BOARD_POWER_WATTS", 300, sampled, target, migMeta),
				makeDCGMSample("DCGM_FI_DEV_BOARD_POWER_WATTS", 135, sampled, target, physMeta),
			},
			"DCGM_FI_DEV_XID_ERROR": {
				makeDCGMSample("DCGM_FI_DEV_XID_ERROR", 79, sampled, target, migMeta),
			},
			"DCGM_FI_DEV_FB_USED_BYTES": {
				makeDCGMSample("DCGM_FI_DEV_FB_USED_BYTES", 2048*provider.BytesPerMiB, sampled, target, migMeta),
			},
		}
		got := dialect.ReadDevice(card, rows, at, nil, targets)
		assertReadingValue(t, "Temperature", got.Temperature, 52)
		assertReadingValue(t, "Power", got.Power, 135)
		if !errors.Is(got.LastErrorCode.Err, provider.ErrTelemetryMissing) {
			t.Fatalf("MIG-only XID err = %v, want ErrTelemetryMissing", got.LastErrorCode.Err)
		}
		if !errors.Is(got.Used.Err, provider.ErrTelemetryMissing) {
			t.Fatalf("MIG-only FB_USED err = %v, want ErrTelemetryMissing", got.Used.Err)
		}
		if got.DriverVersion != "570.124" || got.DeviceNo != "nvidia0" {
			t.Fatalf("metadata = (%q, %q), want (%q, %q)", got.DriverVersion, got.DeviceNo, "570.124", "nvidia0")
		}
	})
}

func TestDCGMTelemetryDialectXIDAndFanSpeedSemantics(t *testing.T) {
	at := time.Unix(1_760_000_000, 0).UTC()
	sampled := at.Add(-10 * time.Second)
	dialect := NewTelemetryDialect()
	card := testNvidiaCard()
	target, targets := testTargetEvidence()

	t.Run("agreeing XID zero copies succeed", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_XID_ERRORS": {makeDCGMSample("DCGM_FI_DEV_XID_ERRORS", 0, sampled, target, nil)},
			"DCGM_FI_DEV_XID_ERROR": {
				makeDCGMSample("DCGM_FI_DEV_XID_ERROR", 0, sampled, target, nil),
				makeDCGMSample("DCGM_FI_DEV_XID_ERROR", 0, sampled, target, map[string]string{"pod": "worker-0"}),
			},
		}
		got := dialect.ReadDevice(card, rows, at, nil, targets)
		assertReadingValue(t, "LastErrorCode", got.LastErrorCode, 0)
		if got.LastErrorCode.Selection.RawName != "DCGM_FI_DEV_XID_ERROR" {
			t.Fatalf("RawName = %q, want DCGM_FI_DEV_XID_ERROR", got.LastErrorCode.Selection.RawName)
		}
	})

	t.Run("conflicting XID rows fail cleanly instead of averaging", func(t *testing.T) {
		cases := []struct {
			name string
			rows provider.TelemetryRawFamilies
		}{
			{
				name: "same-name conflicting codes",
				rows: provider.TelemetryRawFamilies{
					"DCGM_FI_DEV_XID_ERROR": {
						makeDCGMSample("DCGM_FI_DEV_XID_ERROR", 0, sampled, target, nil),
						makeDCGMSample("DCGM_FI_DEV_XID_ERROR", 79, sampled, target, map[string]string{"pod": "worker-0"}),
					},
				},
			},
			{
				name: "legacy vs current conflicting codes",
				rows: provider.TelemetryRawFamilies{
					"DCGM_FI_DEV_XID_ERRORS": {makeDCGMSample("DCGM_FI_DEV_XID_ERRORS", 45, sampled, target, nil)},
					"DCGM_FI_DEV_XID_ERROR":  {makeDCGMSample("DCGM_FI_DEV_XID_ERROR", 79, sampled, target, nil)},
				},
			},
			{
				name: "different timestamps",
				rows: provider.TelemetryRawFamilies{
					"DCGM_FI_DEV_XID_ERROR": {
						makeDCGMSample("DCGM_FI_DEV_XID_ERROR", 79, sampled, target, nil),
						makeDCGMSample("DCGM_FI_DEV_XID_ERROR", 79, sampled.Add(-time.Second), target, map[string]string{"pod": "worker-0"}),
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := dialect.ReadDevice(card, tc.rows, at, nil, targets).LastErrorCode
				if !errors.Is(got.Err, provider.ErrTelemetryAmbiguous) {
					t.Fatalf("LastErrorCode err = %v, want ErrTelemetryAmbiguous", got.Err)
				}
			})
		}
	})

	t.Run("non-integer XID code is rejected", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_XID_ERROR": {makeDCGMSample("DCGM_FI_DEV_XID_ERROR", 45.5, sampled, target, nil)},
		}
		if got := dialect.ReadDevice(card, rows, at, nil, targets).LastErrorCode; !errors.Is(got.Err, provider.ErrTelemetryInvalid) {
			t.Fatalf("fractional XID err = %v, want ErrTelemetryInvalid", got.Err)
		}
	})

	t.Run("fan speed ratio scales by 100 and allows ratios above 1", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_FAN_SPEED_RATIO": {makeDCGMSample("DCGM_FI_DEV_FAN_SPEED_RATIO", 1.25, sampled, target, nil)},
		}
		got := dialect.ReadDevice(card, rows, at, nil, targets)
		assertReadingValue(t, "FanSpeedPercent", got.FanSpeedPercent, 125)

		mixed := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_FAN_SPEED":       {makeDCGMSample("DCGM_FI_DEV_FAN_SPEED", 115, sampled, target, nil)},
			"DCGM_FI_DEV_FAN_SPEED_RATIO": {makeDCGMSample("DCGM_FI_DEV_FAN_SPEED_RATIO", 1.15, sampled, target, nil)},
		}
		gotMixed := dialect.ReadDevice(card, mixed, at, nil, targets)
		if gotMixed.FanSpeedPercent.Err != nil || math.Abs(gotMixed.FanSpeedPercent.Selection.Value-115) > 1e-9 {
			t.Fatalf("mixed fan speed > 100 = %+v, want ~115", gotMixed.FanSpeedPercent)
		}

		zeroRows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_FAN_SPEED_RATIO": {makeDCGMSample("DCGM_FI_DEV_FAN_SPEED_RATIO", 0, sampled, target, nil)},
		}
		assertReadingValue(t, "FanSpeedPercent(0)", dialect.ReadDevice(card, zeroRows, at, nil, targets).FanSpeedPercent, 0)
	})
}

func TestDCGMTelemetryDialectIndependentMetadataAndTargetValidation(t *testing.T) {
	at := time.Unix(1_760_000_000, 0).UTC()
	sampled := at.Add(-10 * time.Second)
	dialect := NewTelemetryDialect()
	card := testNvidiaCard()
	target, targets := testTargetEvidence()

	t.Run("metadata read independently when power is absent", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_TEMP_CELSIUS": {
				makeDCGMSample("DCGM_FI_DEV_GPU_TEMP_CELSIUS", 44, sampled, target, map[string]string{
					"device":                        "nvidia2",
					"DCGM_FI_SYSTEM_DRIVER_VERSION": "570.124",
				}),
			},
		}
		got := dialect.ReadDevice(card, rows, at, nil, targets)
		if !errors.Is(got.Power.Err, provider.ErrTelemetryMissing) {
			t.Fatalf("Power err = %v, want ErrTelemetryMissing", got.Power.Err)
		}
		if got.DriverVersion != "570.124" || got.DeviceNo != "nvidia2" {
			t.Fatalf("metadata = (%q, %q), want (%q, %q)", got.DriverVersion, got.DeviceNo, "570.124", "nvidia2")
		}
	})

	t.Run("omitted driver label keeps device_no intact", func(t *testing.T) {
		rows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL": {
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 10, sampled, target, map[string]string{"device": "nvidia0"}),
			},
		}
		got := dialect.ReadDevice(card, rows, at, nil, targets)
		if got.DriverVersion != "" || got.DeviceNo != "nvidia0" {
			t.Fatalf("metadata = (%q, %q), want (%q, %q)", got.DriverVersion, got.DeviceNo, "", "nvidia0")
		}
	})

	t.Run("driver label aliases agree or reject conflicts across metrics", func(t *testing.T) {
		agree := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL": {
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 20, sampled, target, map[string]string{"device": "nvidia0", "DCGM_FI_DRIVER_VERSION": "560.35"}),
			},
			"DCGM_FI_DEV_GPU_TEMP_CELSIUS": {
				makeDCGMSample("DCGM_FI_DEV_GPU_TEMP_CELSIUS", 40, sampled, target, map[string]string{"device": "nvidia0", "DCGM_FI_SYSTEM_DRIVER_VERSION": "560.35"}),
			},
		}
		gotAgree := dialect.ReadDevice(card, agree, at, nil, targets)
		if gotAgree.DriverVersion != "560.35" || gotAgree.DeviceNo != "nvidia0" {
			t.Fatalf("agreeing metadata = (%q, %q), want (%q, %q)", gotAgree.DriverVersion, gotAgree.DeviceNo, "560.35", "nvidia0")
		}

		conflict := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_UTIL": {
				makeDCGMSample("DCGM_FI_DEV_GPU_UTIL", 20, sampled, target, map[string]string{"device": "nvidia0", "DCGM_FI_DRIVER_VERSION": "550.54"}),
			},
			"DCGM_FI_DEV_GPU_TEMP_CELSIUS": {
				makeDCGMSample("DCGM_FI_DEV_GPU_TEMP_CELSIUS", 40, sampled, target, map[string]string{"device": "nvidia0", "DCGM_FI_SYSTEM_DRIVER_VERSION": "570.124"}),
			},
		}
		gotConflict := dialect.ReadDevice(card, conflict, at, nil, targets)
		if gotConflict.DriverVersion != "" || gotConflict.DeviceNo != "" {
			t.Fatalf("conflicting metadata = (%q, %q), want empty", gotConflict.DriverVersion, gotConflict.DeviceNo)
		}
	})

	t.Run("stale, down-target, and pre-node-creation sensor samples are rejected", func(t *testing.T) {
		staleRows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_GPU_TEMP_CELSIUS": {
				makeDCGMSample("DCGM_FI_DEV_GPU_TEMP_CELSIUS", 50, at.Add(-provider.TelemetryMaxSampleAge-time.Second), target, map[string]string{"device": "nvidia0"}),
			},
		}
		staleGot := dialect.ReadDevice(card, staleRows, at, nil, targets)
		if !errors.Is(staleGot.Temperature.Err, provider.ErrTelemetryStale) {
			t.Fatalf("stale temperature err = %v, want ErrTelemetryStale", staleGot.Temperature.Err)
		}
		if staleGot.DeviceNo != "" {
			t.Fatalf("stale sample populated DeviceNo = %q", staleGot.DeviceNo)
		}

		downTargets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{
			target: {Unavailable: provider.ErrTelemetryTargetDown},
		}
		freshRows := provider.TelemetryRawFamilies{
			"DCGM_FI_DEV_BOARD_POWER_WATTS": {
				makeDCGMSample("DCGM_FI_DEV_BOARD_POWER_WATTS", 150, sampled, target, map[string]string{"device": "nvidia0"}),
			},
		}
		downGot := dialect.ReadDevice(card, freshRows, at, nil, downTargets)
		if !errors.Is(downGot.Power.Err, provider.ErrTelemetryTargetDown) {
			t.Fatalf("down target power err = %v, want ErrTelemetryTargetDown", downGot.Power.Err)
		}
		if downGot.DeviceNo != "" {
			t.Fatalf("down target sample populated DeviceNo = %q", downGot.DeviceNo)
		}

		nodeCreated := sampled.Add(time.Second)
		recreatedGot := dialect.ReadDevice(card, freshRows, at, &nodeCreated, targets)
		if !errors.Is(recreatedGot.Power.Err, provider.ErrTelemetryMissing) {
			t.Fatalf("pre-node-creation power err = %v, want ErrTelemetryMissing", recreatedGot.Power.Err)
		}
	})
}

func assertReadingValue(t *testing.T, name string, got provider.TelemetryReading, want float64) {
	t.Helper()
	if got.Err != nil {
		t.Fatalf("%s err = %v, want nil", name, got.Err)
	}
	if got.Selection.Value != want {
		t.Fatalf("%s = %v, want %v", name, got.Selection.Value, want)
	}
}
