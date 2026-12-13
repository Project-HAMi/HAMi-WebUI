package metax

import (
	"errors"
	"testing"
	"time"

	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

func TestMetaXC500RequiresWholeCardReadings(t *testing.T) {
	at := time.Now().UTC()
	dialect := NewTelemetryDialect()
	d := resourceview.Device{Identity: resourceview.DeviceIdentity{Provider: metaxProviderName, Node: "host", DeviceID: "mx-01"}, Model: "C500"}
	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{{Job: "mx", Instance: "exporter"}: {}}
	sample := func(name, die string, v float64) provider.TelemetrySample {
		l := map[string]string{"__name__": name, "job": "mx", "instance": "exporter", "Hostname": "host", "uuid": "mx-01", "deviceId": "0", "die_id": die, "modelName": "C500"}
		return provider.TelemetrySample{Labels: l, Value: v, SampleAt: at}
	}
	data := provider.TelemetryRawFamilies{metaxState: {sample(metaxState, "0", 1)}, metaxUtilization: {sample(metaxUtilization, "0", 25)}, metaxTotal: {sample(metaxTotal, "0", 100)}}
	data[metaxTotal][0].Labels["type"] = "xtt"
	read := func() provider.PhysicalReadings { return dialect.ReadDevice(d, data, at, nil, targets) }
	if r := read(); r.Util.Err != nil || r.Util.Selection.Value != 25 || !errors.Is(r.Used.Err, provider.ErrTelemetryMissing) || !errors.Is(r.Total.Err, provider.ErrTelemetryMissing) {
		t.Fatalf("XTT or missing memory confused with VRAM: %+v", r)
	}
	other := sample(metaxState, "1", 1)
	other.Labels["uuid"] = "mx-02"
	data[metaxState] = append(data[metaxState], other)
	if r := read(); r.Util.Err != nil {
		t.Fatalf("another card on the same target invalidated the C500: %v", r.Util.Err)
	}
	data[metaxState][1] = sample(metaxState, "1", 1)
	if r := read(); !errors.Is(r.Util.Err, provider.ErrTelemetryAmbiguous) {
		t.Fatalf("single reporting die of multi-die card accepted: %+v", r)
	}
	data[metaxState] = data[metaxState][:1]
	extra := sample(metaxTotal, "1", 100)
	extra.Labels["type"] = "vram"
	data[metaxTotal] = append(data[metaxTotal], extra)
	if r := read(); !errors.Is(r.Util.Err, provider.ErrTelemetryAmbiguous) {
		t.Fatalf("second die in memory was hidden by incomplete state: %+v", r)
	}
	data[metaxTotal] = data[metaxTotal][:1]
	data[metaxUtilization][0].SampleAt = at.Add(-time.Second)
	if r := read(); !errors.Is(r.Util.Err, provider.ErrTelemetryAmbiguous) {
		t.Fatalf("reading joined to a different scrape: %+v", r)
	}
	data[metaxUtilization][0].SampleAt = at
	data[metaxUtilization][0].Labels["exported_Hostname"] = "another-host"
	if r := read(); !errors.Is(r.Util.Err, provider.ErrTelemetryAmbiguous) {
		t.Fatalf("reading joined to a different node: %+v", r)
	}
}

func TestMetaXRegistrationModeAndExporterModel(t *testing.T) {
	at := time.Now().UTC()
	dialect := NewTelemetryDialect()
	id := resourceview.DeviceIdentity{Provider: metaxProviderName, Node: "host", NodeUID: "uid", DeviceID: "GPU-123"}
	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{{Job: "mx", Instance: "exporter"}: {}}
	for _, tc := range []struct {
		registration, observed, die string
		want                        error
	}{
		{"sgpu", "MXC500", "0", nil},
		{"native", "C500", "0", nil},
		{"", "MXC500", "0", nil},
		{"sgpu", "MXC600", "0", provider.ErrTelemetryMissing},
		{"C500", "MXC600", "0", provider.ErrTelemetryAmbiguous},
		{"native", "MXC500", "", provider.ErrTelemetryAmbiguous},
	} {
		d := resourceview.Device{Identity: id, Kind: "physical", Model: tc.registration}
		if _, ok := dialect.BatchKey(d); !ok {
			t.Errorf("registration %q skipped the exporter query", tc.registration)
			continue
		}
		sample := func(name string, value float64) provider.TelemetrySample {
			return provider.TelemetrySample{Labels: map[string]string{"__name__": name, "job": "mx", "instance": "exporter", "uuid": id.DeviceID, "Hostname": id.Node, "deviceId": "0", "die_id": tc.die, "modelName": tc.observed}, Value: value, SampleAt: at}
		}
		got := dialect.ReadDevice(d, provider.TelemetryRawFamilies{metaxState: {sample(metaxState, 1)}, metaxUtilization: {sample(metaxUtilization, 42)}}, at, nil, targets).Util
		if !errors.Is(got.Err, tc.want) || tc.want == nil && got.Selection.Value != 42 {
			t.Errorf("registration %q, observed %q, die %q: got %v, %v", tc.registration, tc.observed, tc.die, got.Selection.Value, got.Err)
		}
	}
}

func TestNativeMetaXTelemetryResolvesSlotAndEnforcesSingleDieContract(t *testing.T) {
	at := time.Unix(1760000000, 0).UTC()
	nativeDialect := NewNativeTelemetryDialect()
	sgpuDialect := NewTelemetryDialect()
	nativeCard := resourceview.Device{
		Identity:         resourceview.DeviceIdentity{Provider: metaxProviderName, Node: "mx-node", NodeUID: "uid-mx", DeviceID: "mx-node-metax-0"},
		Kind:             "physical",
		AllocationSource: MetaxGPUDevice,
	}
	if key, ok := nativeDialect.BatchKey(nativeCard); !ok || key != "mx-node" {
		t.Fatalf("native BatchKey = (%q, %t), want (mx-node, true)", key, ok)
	}
	if _, ok := sgpuDialect.BatchKey(nativeCard); ok {
		t.Fatal("sGPU dialect must not batch capacity-backed native MetaX slot")
	}

	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{
		{Job: "mx", Instance: "10.0.0.5:8081"}: {TargetLabels: map[string]string{"Hostname": "mx-node"}},
	}
	mk := func(name, slot, uuid, model, die, memType string, val float64) provider.TelemetrySample {
		l := map[string]string{
			"__name__":       name,
			"job":            "mx",
			"instance":       "10.0.0.5:8081",
			"Hostname":       "mx-node",
			"deviceId":       slot,
			"uuid":           uuid,
			"modelName":      model,
			"die_id":         die,
			"driver_version": "2.27",
		}
		if memType != "" {
			l["type"] = memType
		}
		return provider.TelemetrySample{Labels: l, Value: val, SampleAt: at}
	}

	// 1. Verified C500 single-die board resolves UUID, model, health, utilization, and VRAM.
	c500 := provider.TelemetryRawFamilies{
		metaxState:       {mk(metaxState, "0", "GPU-MX-0", "MXC500", "0", "", 1)},
		metaxUtilization: {mk(metaxUtilization, "0", "GPU-MX-0", "MXC500", "0", "", 42)},
		metaxUsed:        {mk(metaxUsed, "0", "GPU-MX-0", "MXC500", "0", "vram", 4*1024*1024)},
		metaxTotal:       {mk(metaxTotal, "0", "GPU-MX-0", "MXC500", "0", "vram", 64*1024*1024)},
	}
	r := nativeDialect.ReadDevice(nativeCard, c500, at, nil, targets)
	if r.Util.Err != nil || r.Util.Selection.Value != 42 || r.Used.Err != nil || r.Total.Err != nil {
		t.Fatalf("native C500 telemetry failed: %+v", r)
	}
	if r.Health.Err != nil || r.Health.Selection.Value != 1 || r.ObservedUUID != "GPU-MX-0" || r.ObservedModel != "MXC500" || r.DriverVersion != "2.27" {
		t.Fatalf("native C500 metadata/health = %+v", r)
	}

	// 2. Unhealthy C500 (mx_gpu_state=0) reports health=0 and metadata without bogus util/memory.
	unhealthy := provider.TelemetryRawFamilies{
		metaxState: {mk(metaxState, "0", "GPU-MX-0", "MXC500", "0", "", 0)},
	}
	ru := nativeDialect.ReadDevice(nativeCard, unhealthy, at, nil, targets)
	if ru.Health.Err != nil || ru.Health.Selection.Value != 0 || ru.ObservedUUID != "GPU-MX-0" || ru.ObservedModel != "MXC500" {
		t.Fatalf("unhealthy native C500 = %+v", ru)
	}
	if !errors.Is(ru.Util.Err, provider.ErrTelemetryMissing) {
		t.Fatalf("unhealthy C500 util = %+v, want ErrTelemetryMissing", ru.Util)
	}

	// 3. Multi-die non-C500 board never promotes single-die util/memory/health to whole-card.
	multiDie := provider.TelemetryRawFamilies{
		metaxState: {
			mk(metaxState, "0", "GPU-MX600-0", "MXC600", "0", "", 1),
			mk(metaxState, "0", "GPU-MX600-0", "MXC600", "1", "", 1),
		},
		metaxUtilization: {mk(metaxUtilization, "0", "GPU-MX600-0", "MXC600", "0", "", 88)},
	}
	rm := nativeDialect.ReadDevice(nativeCard, multiDie, at, nil, targets)
	if !errors.Is(rm.Util.Err, provider.ErrTelemetryMissing) || rm.Health.Provided() {
		t.Fatalf("multi-die non-C500 leaked whole-card util or health: %+v", rm)
	}
	if rm.ObservedModel != "MXC600" || rm.ObservedUUID != "GPU-MX600-0" {
		t.Fatalf("multi-die non-C500 should retain verified model/UUID: %+v", rm)
	}

	// 4. Cross-slot duplicate UUID on the same node is rejected as ambiguous.
	dupSlot := provider.TelemetryRawFamilies{
		metaxState: {
			mk(metaxState, "0", "GPU-DUP", "MXC500", "0", "", 1),
			mk(metaxState, "1", "GPU-DUP", "MXC500", "0", "", 1),
		},
	}
	if rd := nativeDialect.ReadDevice(nativeCard, dupSlot, at, nil, targets); !errors.Is(rd.Util.Err, provider.ErrTelemetryAmbiguous) || rd.ObservedUUID != "" {
		t.Fatalf("duplicate cross-slot UUID accepted: %+v", rd)
	}
}
