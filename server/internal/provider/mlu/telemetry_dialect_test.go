package mlu

import (
	"errors"
	"testing"
	"time"

	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

func TestMLUTelemetryDialectBoardReadingsAndFaultIsolation(t *testing.T) {
	at := time.Unix(1760000000, 0).UTC()
	dialect := NewTelemetryDialect()
	card0 := resourceview.Device{Identity: resourceview.DeviceIdentity{Provider: CambriconMLUDevice, Node: "mlu-node", NodeUID: "uid-1", DeviceID: "mlu-node-cambricon-mlu-0"}, Kind: "physical"}
	card1 := resourceview.Device{Identity: resourceview.DeviceIdentity{Provider: CambriconMLUDevice, Node: "mlu-node", NodeUID: "uid-1", DeviceID: "mlu-node-cambricon-mlu-1"}, Kind: "physical"}

	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{
		{Job: "mlu", Instance: "10.0.0.2:9090"}: {TargetLabels: map[string]string{"node": "mlu-node"}},
	}
	mkSample := func(name, slot, uuid, vf string, value float64) provider.TelemetrySample {
		l := map[string]string{
			"__name__": name,
			"job":      "mlu",
			"instance": "10.0.0.2:9090",
			"node":     "mlu-node",
			"mlu":      slot,
			"uuid":     uuid,
			"model":    "MLU370-X8",
			"driver":   "5.10.2",
			"sn":       "SN-" + slot,
		}
		if vf != "" {
			l["vf"] = vf
		}
		return provider.TelemetrySample{Labels: l, Value: value, SampleAt: at}
	}

	samples := provider.TelemetryRawFamilies{
		mluHealth: {
			mkSample(mluHealth, "0", "MLU-UUID-0", "", 1),
			mkSample(mluHealth, "1", "MLU-UUID-1", "", 0),
		},
		mluUtilization: {
			mkSample(mluUtilization, "0", "MLU-UUID-0", "", 35),
			// SMLU/VF instance row must never be averaged into board utilization.
			mkSample(mluUtilization, "0", "MLU-VF-0", "1", 99),
		},
		mluMemoryUsed:  {mkSample(mluMemoryUsed, "0", "MLU-UUID-0", "", 4<<30)},
		mluMemoryTotal: {mkSample(mluMemoryTotal, "0", "MLU-UUID-0", "", 24<<30)},
		mluTemperature: {
			mkSample(mluTemperature, "0", "MLU-UUID-0", "", 48),
			mkSample(mluTemperature, "1", "MLU-UUID-1", "", 65),
		},
		mluPowerUsage: {
			mkSample(mluPowerUsage, "0", "MLU-UUID-0", "", 120),
			mkSample(mluPowerUsage, "0", "MLU-VF-0", "1", 40),
		},
	}

	r0 := dialect.ReadDevice(card0, samples, at, nil, targets)
	if r0.Health.Err != nil || r0.Health.Selection.Value != 1 {
		t.Fatalf("card0 health = %+v, want 1", r0.Health)
	}
	if r0.Util.Err != nil || r0.Util.Selection.Value != 35 {
		t.Fatalf("card0 util = %+v, want 35", r0.Util)
	}
	if r0.Used.Err != nil || r0.Used.Selection.Value != float64(4<<30) || r0.Total.Err != nil || r0.Total.Selection.Value != float64(24<<30) {
		t.Fatalf("card0 memory = (%+v, %+v)", r0.Used, r0.Total)
	}
	if r0.Temperature.Err != nil || r0.Temperature.Selection.Value != 48 || r0.Power.Err != nil || r0.Power.Selection.Value != 120 {
		t.Fatalf("card0 sensors = (%+v, %+v)", r0.Temperature, r0.Power)
	}
	if r0.ObservedModel != "MLU370-X8" || r0.ObservedUUID != "MLU-UUID-0" || r0.DriverVersion != "5.10.2" || r0.DeviceNo != "SN-0" || !r0.ObservedMetaAt.Equal(at) {
		t.Fatalf("card0 metadata = %+v", r0)
	}

	// Card 1 is faulted (mlu_health=0) with independent missing util/memory/power.
	r1 := dialect.ReadDevice(card1, samples, at, nil, targets)
	if r1.Health.Err != nil || r1.Health.Selection.Value != 0 {
		t.Fatalf("card1 health = %+v, want 0 (unhealthy)", r1.Health)
	}
	if !errors.Is(r1.Util.Err, provider.ErrTelemetryMissing) || !errors.Is(r1.Used.Err, provider.ErrTelemetryMissing) || !errors.Is(r1.Power.Err, provider.ErrTelemetryMissing) {
		t.Fatalf("card1 missing fields should stay independent: %+v", r1)
	}
	if r1.Temperature.Err != nil || r1.Temperature.Selection.Value != 65 {
		t.Fatalf("card1 temperature = %+v, want 65", r1.Temperature)
	}
	if r1.ObservedModel != "MLU370-X8" || r1.ObservedUUID != "MLU-UUID-1" {
		t.Fatalf("card1 metadata = %+v", r1)
	}
}

func TestMLUTelemetryRejectsStrippedVFDuplicatesCrossSlotUUIDAndBadHealth(t *testing.T) {
	at := time.Unix(1760000000, 0).UTC()
	dialect := NewTelemetryDialect()
	card0 := resourceview.Device{Identity: resourceview.DeviceIdentity{Provider: CambriconMLUDevice, Node: "mlu-node", NodeUID: "uid-1", DeviceID: "mlu-node-cambricon-mlu-0"}, Kind: "physical"}

	liveTarget := provider.TelemetryTarget{Job: "mlu", Instance: "new-pod:9090"}
	deadTarget := provider.TelemetryTarget{Job: "mlu", Instance: "old-pod:9090"}
	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{
		liveTarget: {TargetLabels: map[string]string{"node": "mlu-node"}},
		deadTarget: {TargetLabels: map[string]string{"node": "mlu-node"}, Unavailable: provider.ErrTelemetryTargetDown},
	}

	// 1. Restarted exporter pod (old dead up=0 + new live up=1) does not poison live reading.
	restarted := provider.TelemetryRawFamilies{
		mluHealth: {
			{Labels: map[string]string{"__name__": mluHealth, "job": "mlu", "instance": "old-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-UUID-0", "model": "MLU370-X8"}, Value: 0, SampleAt: at},
			{Labels: map[string]string{"__name__": mluHealth, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-UUID-0", "model": "MLU370-X8"}, Value: 1, SampleAt: at},
		},
		mluUtilization: {
			{Labels: map[string]string{"__name__": mluUtilization, "job": "mlu", "instance": "old-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-UUID-0", "model": "MLU370-X8"}, Value: 0, SampleAt: at},
			{Labels: map[string]string{"__name__": mluUtilization, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-UUID-0", "model": "MLU370-X8"}, Value: 22, SampleAt: at},
		},
	}
	if r := dialect.ReadDevice(card0, restarted, at, nil, targets); r.Util.Err != nil || r.Util.Selection.Value != 22 {
		t.Fatalf("restarted exporter poisoned live reading: %+v", r.Util)
	}

	// 2. Stripped vf label causing two identical-value rows on the same live scrape must be rejected as ambiguous.
	strippedVF := provider.TelemetryRawFamilies{
		mluUtilization: {
			{Labels: map[string]string{"__name__": mluUtilization, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "model": "MLU370-X8"}, Value: 0, SampleAt: at},
			{Labels: map[string]string{"__name__": mluUtilization, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "model": "MLU370-X8", "type": "smlu"}, Value: 0, SampleAt: at},
		},
	}
	if r := dialect.ReadDevice(card0, strippedVF, at, nil, targets); !errors.Is(r.Util.Err, provider.ErrTelemetryAmbiguous) {
		t.Fatalf("stripped vf duplicate accepted: %+v", r.Util)
	}

	// 3. Duplicate UUID across two live slots suppresses ObservedUUID so GroupPhysicalDevices never merges distinct boards.
	dupUUID := provider.TelemetryRawFamilies{
		mluHealth: {
			{Labels: map[string]string{"__name__": mluHealth, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-DUP", "model": "MLU370-X8"}, Value: 1, SampleAt: at},
			{Labels: map[string]string{"__name__": mluHealth, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "1", "uuid": "MLU-DUP", "model": "MLU370-X8"}, Value: 1, SampleAt: at},
		},
	}
	if r := dialect.ReadDevice(card0, dupUUID, at, nil, targets); r.ObservedUUID != "" {
		t.Fatalf("duplicate UUID across live slots was promoted: %q", r.ObservedUUID)
	}

	// 4. Health value outside {0, 1} is invalid.
	badHealth := provider.TelemetryRawFamilies{
		mluHealth: {
			{Labels: map[string]string{"__name__": mluHealth, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-UUID-0"}, Value: 2, SampleAt: at},
		},
	}
	if r := dialect.ReadDevice(card0, badHealth, at, nil, targets); !errors.Is(r.Health.Err, provider.ErrTelemetryInvalid) {
		t.Fatalf("invalid health value 2 = %+v, want ErrTelemetryInvalid", r.Health)
	}

	// 5. Stripped vf label on a sole SMLU instance row (type="mlu370.smlu.vcore") must be rejected
	// rather than promoted to board utilization or board hardware UUID.
	soleSMLU := provider.TelemetryRawFamilies{
		mluUtilization: {
			{Labels: map[string]string{
				"__name__": mluUtilization,
				"job":      "mlu",
				"instance": "new-pod:9090",
				"node":     "mlu-node",
				"mlu":      "0",
				"uuid":     "MLU-SMLU-VF-0",
				"type":     "mlu370.smlu.vcore",
				"model":    "MLU370-X8",
			}, Value: 88, SampleAt: at},
		},
	}
	if r := dialect.ReadDevice(card0, soleSMLU, at, nil, targets); !errors.Is(r.Util.Err, provider.ErrTelemetryMissing) || r.ObservedUUID != "" {
		t.Fatalf("stripped vf sole SMLU row promoted: util=%+v uuid=%q", r.Util, r.ObservedUUID)
	}

	// 6. VF-capable families carrying a different UUID than confirmed board-only families
	// are rejected as ambiguous without poisoning the board's ObservedUUID.
	vfUUIDMismatch := provider.TelemetryRawFamilies{
		mluHealth: {
			{Labels: map[string]string{"__name__": mluHealth, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-BOARD-0", "model": "MLU370-X8"}, Value: 1, SampleAt: at},
		},
		mluUtilization: {
			{Labels: map[string]string{"__name__": mluUtilization, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-VF-ONLY-0", "model": "MLU370-X8"}, Value: 91, SampleAt: at},
		},
		mluPowerUsage: {
			{Labels: map[string]string{"__name__": mluPowerUsage, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-VF-ONLY-0", "model": "MLU370-X8"}, Value: 42, SampleAt: at},
		},
	}
	if r := dialect.ReadDevice(card0, vfUUIDMismatch, at, nil, targets); !errors.Is(r.Util.Err, provider.ErrTelemetryAmbiguous) || !errors.Is(r.Power.Err, provider.ErrTelemetryAmbiguous) || r.ObservedUUID != "MLU-BOARD-0" {
		t.Fatalf("VF UUID mismatch = (util=%+v, power=%+v, uuid=%q), want ambiguous util/power and board UUID", r.Util, r.Power, r.ObservedUUID)
	}

	// 7. VF-capable families alone without any board-only family confirming the board UUID
	// must never promote utilization, power, or hardware UUID when vf/type were stripped.
	vfWithoutBoardOnly := provider.TelemetryRawFamilies{
		mluUtilization: {
			{Labels: map[string]string{"__name__": mluUtilization, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-VF-ONLY-0", "model": "MLU370-X8"}, Value: 91, SampleAt: at},
		},
		mluPowerUsage: {
			{Labels: map[string]string{"__name__": mluPowerUsage, "job": "mlu", "instance": "new-pod:9090", "node": "mlu-node", "mlu": "0", "uuid": "MLU-VF-ONLY-0", "model": "MLU370-X8"}, Value: 42, SampleAt: at},
		},
	}
	if r := dialect.ReadDevice(card0, vfWithoutBoardOnly, at, nil, targets); !errors.Is(r.Util.Err, provider.ErrTelemetryAmbiguous) || !errors.Is(r.Power.Err, provider.ErrTelemetryAmbiguous) || r.ObservedUUID != "" {
		t.Fatalf("VF-only scrape without board-only family promoted: util=%+v power=%+v uuid=%q", r.Util, r.Power, r.ObservedUUID)
	}
}
