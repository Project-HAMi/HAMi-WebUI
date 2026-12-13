package exporter

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"k8s.io/apimachinery/pkg/types"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/biz"
	"vgpu/internal/data/prom"
	"vgpu/internal/provider"
	"vgpu/internal/provider/hygon"
	"vgpu/internal/provider/nvidia"
	"vgpu/internal/resourceview"
)

func TestPhysicalExporterObservationsEndToEnd(t *testing.T) {
	at := time.UnixMilli(1760000000123).UTC()
	original := at.Add(-45 * time.Second)
	key := func(provider, id string) resourceview.DeviceIdentity {
		return resourceview.DeviceIdentity{Provider: provider, Node: "host", NodeUID: "host-uid", DeviceID: id}
	}
	gpu := key(biz.NvidiaGPUDevice, "GPU-01")
	chip := key(biz.AscendGPUDevice, "chip-01")
	hcu := key(biz.HygonHCUDevice, "HCU-board-01")
	dcu := key(biz.HygonGPUDevice, "DCU-board-01")
	metax := key(biz.MetaxGPUDevice, "mx-01")
	mislabelled := key(biz.MetaxGPUDevice, "mx-02")
	facts := resourceview.Snapshot{At: at, NodeCoverage: completeCoverage("node", "shared_node_informer", 1), Devices: []resourceview.Device{
		{Identity: metax, Kind: "physical", Model: "sgpu"},
		{Identity: mislabelled, Kind: "physical", Model: "C500"},
		{Identity: gpu, Kind: "physical", Model: "H100"}, {Identity: chip, Kind: "physical", Model: "Ascend310P"},
		{Identity: hcu, Kind: "physical", Model: "HCU-K100_AI"},
		{Identity: dcu, Kind: "physical", Model: "DCU-Z100L"},
		{Identity: key(biz.AscendGPUDevice, "910C-module"), Kind: "unknown", Model: "Ascend910C"},
	}}
	f := &sequenceFacts{available: []resourceview.Snapshot{facts, facts, facts}}
	g := &MetricsGenerator{now: func() time.Time { return at }, resourceSource: f}
	targetUp := 1.
	unavailable := false
	query := func(_ context.Context, expr string, evalAt time.Time) (model.Value, error) {
		if !evalAt.Equal(at) {
			t.Fatal("different evaluation times in the same cycle")
		}
		var rows model.Vector
		add := func(name string, l model.Metric, v float64) {
			if !strings.Contains(expr, sampleValuePrefix+name) {
				return
			}
			l = l.Clone()
			l[model.MetricNameLabel] = model.LabelValue(name)
			l[sampleRoleLabel] = model.LabelValue(sampleValuePrefix + name)
			rows = append(rows, &model.Sample{Metric: l, Value: model.SampleValue(v), Timestamp: model.Time(evalAt.UnixMilli())})
			ts := l.Clone()
			delete(ts, model.MetricNameLabel)
			ts[sampleRoleLabel] = model.LabelValue(sampleTimePrefix + name)
			rows = append(rows, &model.Sample{Metric: ts, Value: model.SampleValue(float64(original.UnixMilli()) / 1000), Timestamp: model.Time(evalAt.UnixMilli())})
		}
		a := model.Metric{"job": "npu", "instance": "h:8082", "node": "host"}
		n := model.Metric{"job": "dcgm", "instance": "h:9400", "node": "host"}
		h := model.Metric{"job": "hygon", "instance": "h:8000", "node": "host"}
		m := model.Metric{"job": "mx-exporter", "instance": "h:8081"}
		switch {
		case strings.Contains(expr, "timestamp(up"):
			if unavailable {
				return nil, errors.New("prometheus timeout")
			}
			add("up", a, targetUp)
			add("up", n, targetUp)
			add("up", m, targetUp)
			add("up", h, targetUp)
		case strings.Contains(expr, "hcu_usedmemory_bytes"):
			h["minor_number"], h["device_id"], h["hcu_pod_name"] = "0", "board-01", "exclusive"
			add("hcu_utilizationrate", h, 10)
			add("hcu_usedmemory_bytes", h, 4<<30)
			add("hcu_memorycap_bytes", h, 64<<30)
			h["vhcu_minor_number"] = "42"
			add("vhcu_utilizationrate", h, 40)
		case strings.Contains(expr, "dcu_usedmemory_bytes"):
			h["minor_number"], h["device_id"] = "1", "board-01"
			add("dcu_utilizationrate", h, 37.5)
			add("dcu_usedmemory_bytes", h, 123456789)
			add("dcu_memorycap_bytes", h, 32<<30)
		case strings.Contains(expr, "mx_gpu_usage"):
			m["Hostname"], m["uuid"], m["deviceId"], m["die_id"], m["modelName"] = "host", "mx-01", "0", "0", "MXC500"
			add("mx_gpu_state", m, 1)
			for _, pod := range []string{"first", "second"} {
				m["exported_pod"] = model.LabelValue(pod)
				add("mx_gpu_usage", m, 0)
			}
			m["type"] = "vram"
			add("mx_memory_used", m, 4*1024*1024)
			add("mx_memory_total", m, 64*1024*1024)
			m["type"] = "xtt"
			add("mx_memory_total", m, 8*1024*1024)
			delete(m, "type")
			m["Hostname"], m["node"], m["uuid"] = "mx-exporter-pod", "host", "mx-02"
			add("mx_gpu_state", m, 1)
		case strings.Contains(expr, "DCGM_FI_DEV_FB_USED"):
			n["UUID"] = "GPU-01"
			add("DCGM_FI_DEV_GPU_UTIL_RATIO", n, .75)
			add("DCGM_FI_DEV_FB_USED_BYTES", n, 256*bytesPerMiB)
			add("DCGM_FI_DEV_FB_FREE", n, 768)
			n["GPU_I_ID"] = "0"
			add("DCGM_FI_DEV_GPU_UTIL_RATIO", n, .99)
			delete(n, "GPU_I_ID")
			n["exported_pod"] = "worker"
			add("DCGM_FI_DEV_FB_USED_BYTES", n, 100*bytesPerMiB)
		case strings.Contains(expr, "npu_chip_info_hbm_total_memory"):
			a["id"] = "0"
			a["vdie_id"] = "chip-01"
			a["model_name"] = "Ascend310P"
			for _, pod := range []string{"first", "second"} {
				a["pod_name"] = model.LabelValue(pod)
				add("npu_chip_info_utilization", a, 0)
			}
			add("npu_chip_info_used_memory", a, 128)
			add("npu_chip_info_total_memory", a, 8192)
			add("npu_chip_info_hbm_used_memory", a, 3000)
			add("npu_chip_info_hbm_total_memory", a, 4096)
			a["v_dev_id"] = "1"
			add("npu_chip_info_utilization", a, 99)
		default:
			t.Fatalf("unrecognized selector %s", expr)
		}
		return rows, nil
	}
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatal(err)
	}
	obs := g.DeviceObservations()
	for id, want := range map[resourceview.DeviceIdentity][3]float64{metax: {0, 4 * 1024 * bytesPerMiB, 64 * 1024 * bytesPerMiB}, gpu: {.75, 256 * bytesPerMiB, 1024 * bytesPerMiB}, chip: {0, 128 * bytesPerMiB, 8192 * bytesPerMiB}, hcu: {.10, 4 << 30, 64 << 30}, dcu: {.375, 123456789, 32 << 30}} {
		d := obs[id]
		for i, q := range []resourceview.Quantity{d.UtilizationRatio, d.MemoryUsedBytes, d.MemoryPhysicalBytes} {
			value, ok := q.KnownValue()
			if !ok || value != want[i] || !q.State.ObservedAt.AsTime().Equal(original) {
				t.Fatalf("%s field %d = %v/%v at %v", id.DeviceID, i, value, ok, q.State)
			}
		}
	}
	if _, exists := obs[key(biz.AscendGPUDevice, "910C-module")]; exists {
		t.Fatal("module acquired whole-card telemetry")
	}
	if q := obs[mislabelled].UtilizationRatio; q.State == nil || q.State.State != resourceview.Conflict {
		t.Fatalf("registered UUID with contradictory host labels: %+v", q)
	}
	// Callers own their returned quantities, including nested evidence.
	obs[gpu].UtilizationRatio.Value.Set(0)
	obs[gpu].UtilizationRatio.State.Params["instance"] = "changed"
	fresh := g.DeviceObservations()[gpu].UtilizationRatio
	if value, known := fresh.KnownValue(); !known || value != .75 || fresh.State.Params["instance"] != "h:9400" {
		t.Fatal("caller mutated published telemetry")
	}
	unavailable = true
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); !errors.Is(err, errTelemetryQuery) {
		t.Fatal("wrong query outage", err)
	}
	for id, d := range g.DeviceObservations() {
		if id == mislabelled {
			continue // It has never supplied a trustworthy reading.
		}
		if d.UtilizationRatio.State.State != resourceview.Stale || !d.UtilizationRatio.State.ObservedAt.AsTime().Equal(original) {
			t.Fatal("old data promoted or retimestamped")
		}
	}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newResourceMetricCollector(g))
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "hami_webui_device_utilization_ratio" {
			t.Fatal("stale API quantity still emitted as current")
		}
	}
	unavailable = false
	targetUp = 0
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatal(err)
	}
	for _, d := range g.DeviceObservations() {
		if d.UtilizationRatio.Value != nil || d.UtilizationRatio.State.Reason != "target_down" {
			t.Fatal("down target left a physical reading or reported a conflict")
		}
	}
}
func wrapRawQuery(scope prom.Scope, fn func(context.Context, string, time.Time) (model.Value, error)) queryAtFunc {
	return func(ctx context.Context, expr prom.Expr, at time.Time) (prom.Result, error) {
		rendered, err := expr.Render(scope)
		if err != nil {
			return prom.Result{}, err
		}
		v, err := fn(ctx, rendered, at)
		return prom.Result{Value: v}, err
	}
}

func TestTimestampMismatchAndDuplicateTargets(t *testing.T) {
	now := time.Now().UTC()
	target := provider.TelemetrySample{Labels: map[string]string{"job": "j", "instance": "i"}, Value: 1, SampleAt: now}
	targets := targetEvidence([]provider.TelemetrySample{target, target}, now)
	if !targets[provider.TelemetryTarget{Job: "j", Instance: "i"}].Ambiguous {
		t.Fatal("duplicate target marked usable")
	}
	query := func(context.Context, string, time.Time) (model.Value, error) {
		return model.Vector{
			{Metric: model.Metric{"__name__": "up", sampleRoleLabel: sampleValuePrefix + "up", "instance": "a"}, Value: 1},
			{Metric: model.Metric{sampleRoleLabel: sampleTimePrefix + "up", "instance": "b"}, Value: 1794661258},
		}, nil
	}
	_, err := queryFamilies(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}, []string{"up"}, nil, now)
	if !errors.Is(err, provider.ErrTelemetryInvalid) {
		t.Fatalf("mismatched original timestamp (%v)", err)
	}
}

func TestTelemetryTimestampsAreTakenAtTheRawSelector(t *testing.T) {
	// timestamp of a function result defaults to the evaluation timestamp in
	// Prometheus, even when that function changed only labels.
	filter := `{node="test"}`
	names := []string{"util", "used"}
	at := time.UnixMilli(1760000000000).UTC()
	sampled := at.Add(-5 * time.Second)
	query := func(_ context.Context, expr string, _ time.Time) (model.Value, error) {
		if strings.Contains(expr, "or on(__name__)") {
			t.Fatalf("query uses VictoriaMetrics-incompatible or on(__name__): %s", expr)
		}
		for _, name := range names {
			selector := name + filter
			if !strings.Contains(expr, "timestamp("+selector+")") ||
				!strings.Contains(expr, sampleTimePrefix+name) ||
				!strings.Contains(expr, sampleValuePrefix+name) {
				t.Fatalf("original sample time or role tag lost: %s", expr)
			}
		}
		if strings.Count(expr, "timestamp(") != len(names) {
			t.Fatal("unexpected timestamp evaluations", expr)
		}
		return model.Vector{
			{Metric: model.Metric{"__name__": "util", sampleRoleLabel: sampleValuePrefix + "util", "node": "test"}, Value: 42},
			{Metric: model.Metric{sampleRoleLabel: sampleTimePrefix + "util", "node": "test"}, Value: model.SampleValue(float64(sampled.UnixMilli()) / 1000)},
		}, nil
	}
	got, err := queryFamilies(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}, names, []prom.Matcher{prom.Eq("node", "test")}, at)
	if err != nil {
		t.Fatal(err)
	}
	if len(got["util"]) != 1 || got["util"][0].Value != 42 {
		t.Fatalf("decoded util samples = %+v, want 1 sample with value 42", got["util"])
	}
	if _, leaked := got["util"][0].Labels[sampleRoleLabel]; leaked {
		t.Fatalf("internal role label leaked into decoded sample labels: %+v", got["util"][0].Labels)
	}
}

func TestTelemetryEvaluationSharesPrometheusMillisecondBoundary(t *testing.T) {
	now := time.Unix(1760000000, 123999900).UTC()
	boundary := now.Truncate(time.Millisecond)
	id := resourceview.DeviceIdentity{Node: "host", NodeUID: "uid", Provider: biz.NvidiaGPUDevice, DeviceID: "GPU-01"}
	facts := resourceview.Snapshot{At: now, NodeCoverage: completeCoverage("node", "shared_node_informer", 1), Devices: []resourceview.Device{{Identity: id, Kind: "physical"}}}
	g := &MetricsGenerator{resourceSource: &sequenceFacts{available: []resourceview.Snapshot{facts, facts}}, now: func() time.Time { return now }}
	sampleAt := boundary
	query := func(_ context.Context, expr string, at time.Time) (model.Value, error) {
		if !at.Equal(boundary) {
			t.Fatalf("unrounded query evaluation %v; expected %v", at, boundary)
		}
		name := "up"
		labels := model.Metric{"node": "host", "job": "dcgm", "instance": "h:9400"}
		sampled := boundary
		if !strings.Contains(expr, "timestamp(up") {
			name = "DCGM_FI_DEV_GPU_UTIL"
			labels["UUID"] = "GPU-01"
			sampled = sampleAt
		}
		labels[model.MetricNameLabel] = model.LabelValue(name)
		labels[sampleRoleLabel] = model.LabelValue(sampleValuePrefix + name)
		ts := labels.Clone()
		delete(ts, model.MetricNameLabel)
		ts[sampleRoleLabel] = model.LabelValue(sampleTimePrefix + name)
		return model.Vector{{Metric: labels, Value: 1}, {Metric: ts, Value: model.SampleValue(float64(sampled.UnixMilli()) / 1000)}}, nil
	}
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatal(err)
	}
	row := g.DeviceObservations()[id].UtilizationRatio
	if value, known := row.KnownValue(); !known || value != .01 || !row.State.GetObservedAt().AsTime().Equal(boundary) {
		t.Fatalf("valid boundary sample lost: %v", row)
	}
	sampleAt = boundary.Add(time.Millisecond)
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatal(err)
	}
	if q := g.DeviceObservations()[id].UtilizationRatio; q.Value != nil || q.State.GetReason() != "invalid_sample" {
		t.Fatalf("accepted a future timestamp: %+v", q)
	}
}

func TestDCGMMemoryRejectsConflictingDeviceIdentityAcrossAliases(t *testing.T) {
	at := time.Unix(1_760_000_000, 0)
	dialect := nvidia.NewTelemetryDialect()
	target := provider.TelemetryTarget{Job: "dcgm", Instance: "host:9400"}
	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{target: {}}
	card := resourceview.Device{Identity: resourceview.DeviceIdentity{Node: "host", DeviceID: "GPU-01", Provider: biz.NvidiaGPUDevice}}
	sample := func(name string, value float64) provider.TelemetrySample {
		return provider.TelemetrySample{Value: value, SampleAt: at, Labels: map[string]string{
			"__name__": name, "UUID": "GPU-01", "node": "host", "job": target.Job, "instance": target.Instance,
		}}
	}
	used := sample("DCGM_FI_DEV_FB_USED", 40)
	alias := sample("DCGM_FI_DEV_FB_USED_BYTES", 40*bytesPerMiB)
	free := sample("DCGM_FI_DEV_FB_FREE", 60)
	rows := provider.TelemetryRawFamilies{used.Labels["__name__"]: {used}, alias.Labels["__name__"]: {alias}, free.Labels["__name__"]: {free}}
	for _, field := range []string{"device", "gpu", "modelName", "DRIVER_VERSION"} {
		// Only the non-preferred used-memory alias carries this identity field.
		used.Labels[field], free.Labels[field] = "first", "second"
		if got := dialect.ReadDevice(card, rows, at, nil, targets).Total; !errors.Is(got.Err, provider.ErrTelemetryAmbiguous) {
			t.Fatalf("combined conflicting %s: %v", field, got)
		}
		delete(used.Labels, field)
		delete(free.Labels, field)
	}
	free.Labels["device"] = "nvidia0"
	if got := dialect.ReadDevice(card, rows, at, nil, targets).Total; got.Err != nil || got.Selection.Value != 100 {
		t.Fatalf("absent optional identity must not invalidate a confirmed UUID: %v", got)
	}
}

func TestDCUReadingRequiresCurrentNodeAndUnambiguousBoardSerial(t *testing.T) {
	at := time.Unix(1760000000, 0)
	created := at.Add(-time.Minute)
	dialect := hygon.NewDCUTelemetryDialect()
	card := resourceview.Device{Identity: resourceview.DeviceIdentity{Provider: biz.HygonGPUDevice, Node: "worker", NodeUID: "new", DeviceID: "DCU-board-A"}}
	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{{Job: "hygon", Instance: "node:8000"}: {}, {Job: "hygon", Instance: "duplicate:8000"}: {}}
	sample := func(serial string) provider.TelemetrySample {
		return provider.TelemetrySample{Value: 0, SampleAt: at, Labels: map[string]string{"__name__": "dcu_utilizationrate", "node": "worker", "job": "hygon", "instance": "node:8000", "minor_number": "1", "device_id": serial}}
	}
	read := func(card resourceview.Device, rows ...provider.TelemetrySample) provider.PhysicalReadings {
		return dialect.ReadDevice(card, provider.TelemetryRawFamilies{"dcu_utilizationrate": rows}, at, &created, targets)
	}
	if r := read(card, sample("board-A")); r.Util.Err != nil || r.Util.Selection.Value != 0 || !errors.Is(r.Used.Err, provider.ErrTelemetryMissing) || !errors.Is(r.Total.Err, provider.ErrTelemetryMissing) {
		t.Fatalf("observed zero and missing memory: %+v", r)
	}
	for _, id := range []string{"1", "DCU-1", "DCU-N/A", "DCU-"} {
		candidate := card
		candidate.Identity.DeviceID = id
		if r := read(candidate, sample(strings.TrimPrefix(id, "DCU-"))); !errors.Is(r.Util.Err, provider.ErrTelemetryMissing) {
			t.Errorf("ambiguous registration %q: %v", id, r.Util.Err)
		}
	}
	for _, node := range []string{"", "another-worker"} {
		other := sample("board-A")
		other.Labels["node"] = node
		if r := read(card, other); !errors.Is(r.Util.Err, provider.ErrTelemetryMissing) {
			t.Errorf("node %q: %v", node, r.Util.Err)
		}
	}
	relabeled := sample("board-A")
	relabeled.Labels["exported_node"] = "original-worker"
	if r := read(card, relabeled); !errors.Is(r.Util.Err, provider.ErrTelemetryAmbiguous) {
		t.Errorf("conflicting exporter and target nodes: %v", r.Util.Err)
	}
	old := sample("board-A")
	old.SampleAt = created.Add(-time.Second)
	if r := read(card, old); !errors.Is(r.Util.Err, provider.ErrTelemetryStale) {
		t.Errorf("previous same-name node: %v", r.Util.Err)
	}
	second := sample("board-A")
	second.Labels["instance"] = "duplicate:8000"
	if r := read(card, sample("board-A"), second); !errors.Is(r.Util.Err, provider.ErrTelemetryAmbiguous) {
		t.Errorf("two active sources for board: %v", r.Util.Err)
	}
	for _, v := range []float64{-1, 101} {
		invalid := sample("board-A")
		invalid.Value = v
		if r := read(card, invalid); !errors.Is(r.Util.Err, provider.ErrTelemetryInvalid) {
			t.Errorf("stored invalid percent %v: %v", v, r.Util.Err)
		}
	}
}

func TestTelemetryBatchSplits64To16OnOverflowSeriesLimitAndChunkTimeout(t *testing.T) {
	at := time.UnixMilli(1760000000000).UTC()
	sampled := at.Add(-5 * time.Second)
	devices := make([]resourceview.Device, 0, 20)
	for i := 0; i < 20; i++ {
		id := resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: "host", NodeUID: "host-uid", DeviceID: fmt.Sprintf("GPU-%02d", i)}
		devices = append(devices, resourceview.Device{Identity: id, Kind: "physical", States: map[string]*viewv1.FieldState{"kind": {State: resourceview.Known}}})
	}
	facts := resourceview.Snapshot{At: at, NodeCoverage: completeCoverage("node", "shared_node_informer", 1), Devices: devices}
	sampleRow := func(name, uuid string, val float64) model.Vector {
		l := model.Metric{model.MetricNameLabel: model.LabelValue(name), sampleRoleLabel: model.LabelValue(sampleValuePrefix + name), "UUID": model.LabelValue(uuid), "node": "host", "job": "dcgm", "instance": "host:9400"}
		ts := l.Clone()
		delete(ts, model.MetricNameLabel)
		ts[sampleRoleLabel] = model.LabelValue(sampleTimePrefix + name)
		return model.Vector{
			{Metric: l, Value: model.SampleValue(val), Timestamp: model.Time(at.UnixMilli())},
			{Metric: ts, Value: model.SampleValue(float64(sampled.UnixMilli()) / 1000), Timestamp: model.Time(at.UnixMilli())},
		}
	}

	modes := []string{"overflow", "series_limit", "chunk_timeout"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			g := &MetricsGenerator{
				resourceSource: &sequenceFacts{available: []resourceview.Snapshot{facts, facts}},
				now:            func() time.Time { return at },
				batchTimeout:   30 * time.Millisecond,
			}
			var subBatchSizes []int
			query := func(ctx context.Context, expr string, _ time.Time) (model.Value, error) {
				if strings.Contains(expr, "timestamp(up") {
					if !strings.Contains(expr, `instance=~"host:9400"`) {
						t.Fatalf("unexpected unfiltered up query: %s", expr)
					}
					var rows model.Vector
					rows = append(rows, sampleRow("up", "", 1)...)
					return rows, nil
				}
				var matched []string
				for i := 0; i < 20; i++ {
					id := fmt.Sprintf("GPU-%02d", i)
					if strings.Contains(expr, id) {
						matched = append(matched, id)
					}
				}
				subBatchSizes = append(subBatchSizes, len(matched))
				if len(matched) > telemetryFallbackIDsPerQuery {
					switch mode {
					case "overflow":
						return nil, prom.ErrResponseTooLarge
					case "series_limit":
						var huge model.Vector
						for i := 0; i <= telemetryMaxBatchSeries; i++ {
							rows := sampleRow("DCGM_FI_DEV_GPU_UTIL", matched[0], 10)
							rows[0].Metric["pod"] = model.LabelValue(fmt.Sprintf("pod-%d", i))
							rows[1].Metric["pod"] = model.LabelValue(fmt.Sprintf("pod-%d", i))
							huge = append(huge, rows...)
						}
						return huge, nil
					case "chunk_timeout":
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				var rows model.Vector
				for _, id := range matched {
					rows = append(rows, sampleRow("DCGM_FI_DEV_GPU_UTIL", id, 50)...)
					rows = append(rows, sampleRow("DCGM_FI_DEV_FB_USED", id, 1024)...)
					rows = append(rows, sampleRow("DCGM_FI_DEV_FB_FREE", id, 3072)...)
				}
				return rows, nil
			}
			// Seed first cycle via sub-batches only, then check a failing second sub-chunk turns Stale.
			if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
				t.Fatalf("first refresh error = %v", err)
			}
			wantSizes := []int{20, 16, 4}
			if fmt.Sprint(subBatchSizes) != fmt.Sprint(wantSizes) {
				t.Fatalf("chunk sizes = %v, want %v", subBatchSizes, wantSizes)
			}
			for _, dev := range devices {
				if v, ok := g.DeviceObservations()[dev.Identity].UtilizationRatio.KnownValue(); !ok || v != 0.5 {
					t.Fatalf("%s utilization = (%v, %t), want (0.5, true)", dev.Identity.DeviceID, v, ok)
				}
			}

			// Fail only the 4-device tail chunk on the second cycle while keeping the 16-device head chunk healthy.
			failTailQuery := func(ctx context.Context, expr string, evalAt time.Time) (model.Value, error) {
				if strings.Contains(expr, "GPU-16") && !strings.Contains(expr, "GPU-00") {
					return nil, errors.New("tail timeout")
				}
				return query(ctx, expr, evalAt)
			}
			if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, failTailQuery), prom.Scope{}); err == nil {
				t.Fatal("expected partial tail error")
			}
			obs := g.DeviceObservations()
			if v, ok := obs[devices[0].Identity].UtilizationRatio.KnownValue(); !ok || v != 0.5 {
				t.Fatalf("healthy sub-chunk became %+v", obs[devices[0].Identity].UtilizationRatio)
			}
			if tail := obs[devices[19].Identity].UtilizationRatio; tail.State.State != resourceview.Stale {
				t.Fatalf("failed tail sub-chunk state = %+v, want Stale", tail.State)
			}
		})
	}
}

func TestTelemetryUpQueryIsScopedToObservedInstancesAndChunked(t *testing.T) {
	at := time.UnixMilli(1760000000000).UTC()
	sampled := at.Add(-5 * time.Second)
	var devices []resourceview.Device
	for i := 0; i < 65; i++ {
		node := fmt.Sprintf("node-%03d", i)
		devices = append(devices, resourceview.Device{
			Identity: resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: node, NodeUID: types.UID(node + "-uid"), DeviceID: fmt.Sprintf("GPU-%03d", i)},
			Kind:     "physical",
			States:   map[string]*viewv1.FieldState{"kind": {State: resourceview.Known}},
		})
	}
	facts := resourceview.Snapshot{At: at, NodeCoverage: completeCoverage("node", "shared_node_informer", 1), Devices: devices}
	g := &MetricsGenerator{
		resourceSource: &sequenceFacts{available: []resourceview.Snapshot{facts, facts}},
		now:            func() time.Time { return at },
	}
	var upExprs []string
	var failSecondUp bool
	query := func(_ context.Context, expr string, _ time.Time) (model.Value, error) {
		var rows model.Vector
		add := func(name string, l model.Metric, v float64) {
			if !strings.Contains(expr, sampleValuePrefix+name) {
				return
			}
			m := l.Clone()
			m[model.MetricNameLabel] = model.LabelValue(name)
			m[sampleRoleLabel] = model.LabelValue(sampleValuePrefix + name)
			rows = append(rows, &model.Sample{Metric: m, Value: model.SampleValue(v), Timestamp: model.Time(at.UnixMilli())})
			ts := l.Clone()
			ts[sampleRoleLabel] = model.LabelValue(sampleTimePrefix + name)
			rows = append(rows, &model.Sample{Metric: ts, Value: model.SampleValue(float64(sampled.UnixMilli()) / 1000), Timestamp: model.Time(at.UnixMilli())})
		}
		if strings.Contains(expr, "timestamp(up") {
			if !strings.Contains(expr, "instance=~") {
				t.Fatalf("unscoped up query emitted: %s", expr)
			}
			upExprs = append(upExprs, expr)
			if failSecondUp && len(upExprs) == 2 {
				return nil, errors.New("up chunk failed")
			}
			for i := 0; i < 65; i++ {
				inst := fmt.Sprintf("node-%03d:9400", i)
				if strings.Contains(expr, inst) {
					add("up", model.Metric{"job": "dcgm", "instance": model.LabelValue(inst), "node": model.LabelValue(fmt.Sprintf("node-%03d", i))}, 1)
				}
			}
			return rows, nil
		}
		for i := 0; i < 65; i++ {
			id := fmt.Sprintf("GPU-%03d", i)
			node := fmt.Sprintf("node-%03d", i)
			if strings.Contains(expr, id) {
				base := model.Metric{"job": "dcgm", "instance": model.LabelValue(node + ":9400"), "node": model.LabelValue(node), "UUID": model.LabelValue(id)}
				add("DCGM_FI_DEV_GPU_UTIL", base, 25)
			}
		}
		return rows, nil
	}
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatalf("initial refresh error = %v", err)
	}
	if len(upExprs) != 2 {
		t.Fatalf("up query chunks = %d, want 2 across 65 instances", len(upExprs))
	}

	upExprs = nil
	failSecondUp = true
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err == nil {
		t.Fatal("expected error from failed 2nd up chunk")
	}
	obs := g.DeviceObservations()
	if v, ok := obs[devices[0].Identity].UtilizationRatio.KnownValue(); !ok || v != 0.25 {
		t.Fatalf("unaffected instance became %+v", obs[devices[0].Identity].UtilizationRatio)
	}
	if last := obs[devices[64].Identity].UtilizationRatio; last.State.State != resourceview.Stale {
		t.Fatalf("card on failed up chunk = %+v, want Stale", last.State)
	}

	// Multiple device batches (65 GPUs) across <=64 nodes coalesce into a single up query.
	coalesceDevices := make([]resourceview.Device, 0, 65)
	for i := 0; i < 65; i++ {
		node := fmt.Sprintf("node-%03d", i%16)
		coalesceDevices = append(coalesceDevices, resourceview.Device{
			Identity: resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: node, NodeUID: types.UID(node + "-uid"), DeviceID: fmt.Sprintf("GPU-%03d", i)},
			Kind:     "physical",
			States:   map[string]*viewv1.FieldState{"kind": {State: resourceview.Known}},
		})
	}
	coalesceFacts := resourceview.Snapshot{At: at, NodeCoverage: completeCoverage("node", "shared_node_informer", 1), Devices: coalesceDevices}
	coalesceGen := &MetricsGenerator{
		resourceSource: &sequenceFacts{available: []resourceview.Snapshot{coalesceFacts}},
		now:            func() time.Time { return at },
	}
	var coalesceUpQueries int
	coalesceQuery := func(_ context.Context, expr string, _ time.Time) (model.Value, error) {
		var rows model.Vector
		add := func(name string, l model.Metric, v float64) {
			if !strings.Contains(expr, sampleValuePrefix+name) {
				return
			}
			m := l.Clone()
			m[model.MetricNameLabel] = model.LabelValue(name)
			m[sampleRoleLabel] = model.LabelValue(sampleValuePrefix + name)
			rows = append(rows, &model.Sample{Metric: m, Value: model.SampleValue(v), Timestamp: model.Time(at.UnixMilli())})
			ts := l.Clone()
			ts[sampleRoleLabel] = model.LabelValue(sampleTimePrefix + name)
			rows = append(rows, &model.Sample{Metric: ts, Value: model.SampleValue(float64(sampled.UnixMilli()) / 1000), Timestamp: model.Time(at.UnixMilli())})
		}
		if strings.Contains(expr, "timestamp(up") {
			coalesceUpQueries++
			for i := 0; i < 16; i++ {
				inst := fmt.Sprintf("node-%03d:9400", i)
				add("up", model.Metric{"job": "dcgm", "instance": model.LabelValue(inst), "node": model.LabelValue(fmt.Sprintf("node-%03d", i))}, 1)
			}
			return rows, nil
		}
		for i := 0; i < 65; i++ {
			id := fmt.Sprintf("GPU-%03d", i)
			node := fmt.Sprintf("node-%03d", i%16)
			if strings.Contains(expr, id) {
				add("DCGM_FI_DEV_GPU_UTIL", model.Metric{"job": "dcgm", "instance": model.LabelValue(node + ":9400"), "node": model.LabelValue(node), "UUID": model.LabelValue(id)}, 25)
			}
		}
		return rows, nil
	}
	if err := coalesceGen.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, coalesceQuery), prom.Scope{}); err != nil {
		t.Fatalf("coalesced refresh error = %v", err)
	}
	if coalesceUpQueries != 1 {
		t.Fatalf("up queries across 2 device batches / 16 nodes = %d, want 1", coalesceUpQueries)
	}
}

func TestTelemetryCircuitOpenShortCircuitsRemainingBatches(t *testing.T) {
	at := time.UnixMilli(1760000000000).UTC()
	sampled := at.Add(-5 * time.Second)
	var devices []resourceview.Device
	for i := 0; i < 65; i++ {
		id := resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: "host", NodeUID: "host-uid", DeviceID: fmt.Sprintf("GPU-%03d", i)}
		devices = append(devices, resourceview.Device{Identity: id, Kind: "physical", States: map[string]*viewv1.FieldState{"kind": {State: resourceview.Known}}})
	}
	facts := resourceview.Snapshot{At: at, NodeCoverage: completeCoverage("node", "shared_node_informer", 1), Devices: devices}
	g := &MetricsGenerator{
		resourceSource: &sequenceFacts{available: []resourceview.Snapshot{facts, facts}},
		now:            func() time.Time { return at },
	}
	var calls atomic.Int32
	var openCircuit bool
	query := func(_ context.Context, expr string, _ time.Time) (model.Value, error) {
		calls.Add(1)
		if openCircuit {
			return nil, prom.ErrCircuitOpen
		}
		var rows model.Vector
		add := func(name string, l model.Metric, v float64) {
			if !strings.Contains(expr, sampleValuePrefix+name) {
				return
			}
			m := l.Clone()
			m[model.MetricNameLabel] = model.LabelValue(name)
			m[sampleRoleLabel] = model.LabelValue(sampleValuePrefix + name)
			rows = append(rows, &model.Sample{Metric: m, Value: model.SampleValue(v), Timestamp: model.Time(at.UnixMilli())})
			ts := l.Clone()
			ts[sampleRoleLabel] = model.LabelValue(sampleTimePrefix + name)
			rows = append(rows, &model.Sample{Metric: ts, Value: model.SampleValue(float64(sampled.UnixMilli()) / 1000), Timestamp: model.Time(at.UnixMilli())})
		}
		if strings.Contains(expr, "timestamp(up") {
			add("up", model.Metric{"job": "dcgm", "instance": "host:9400", "node": "host"}, 1)
			return rows, nil
		}
		for i := 0; i < 65; i++ {
			id := fmt.Sprintf("GPU-%03d", i)
			if strings.Contains(expr, id) {
				add("DCGM_FI_DEV_GPU_UTIL", model.Metric{"job": "dcgm", "instance": "host:9400", "node": "host", "UUID": model.LabelValue(id)}, 30)
			}
		}
		return rows, nil
	}
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatal(err)
	}
	calls.Store(0)
	openCircuit = true
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); !errors.Is(err, prom.ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("queries after ErrCircuitOpen = %d, want 1 (immediate short-circuit)", calls.Load())
	}
	for _, dev := range devices {
		if u := g.DeviceObservations()[dev.Identity].UtilizationRatio; u.State.State != resourceview.Stale {
			t.Fatalf("%s state = %+v, want Stale", dev.Identity.DeviceID, u.State)
		}
	}
}

func TestTelemetryBatchStaysWithinQueryLengthBudget(t *testing.T) {
	const vmDefaultMaxQueryLen = 16_384
	at := time.UnixMilli(1760000000000).UTC()
	sampled := at.Add(-10 * time.Second)

	for _, tc := range []struct {
		name     string
		count    int
		idFormat string
	}{
		{name: "16 standard UUIDs", count: 16, idFormat: "GPU-00000000-1234-5678-9abc-%012d"},
		{name: "32 standard UUIDs", count: 32, idFormat: "GPU-00000000-1234-5678-9abc-%012d"},
		{name: "64 standard UUIDs", count: 64, idFormat: "GPU-00000000-1234-5678-9abc-%012d"},
		{name: "64 extra-long IDs", count: 64, idFormat: "GPU-long-" + strings.Repeat("x", 140) + "-%04d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			devices := make([]resourceview.Device, 0, tc.count)
			for i := 0; i < tc.count; i++ {
				id := resourceview.DeviceIdentity{
					Provider: biz.NvidiaGPUDevice,
					Node:     "gpunode",
					NodeUID:  "node-uid-1",
					DeviceID: fmt.Sprintf(tc.idFormat, i),
				}
				devices = append(devices, resourceview.Device{
					Identity: id,
					Kind:     "physical",
					Model:    "H100",
					States:   map[string]*viewv1.FieldState{"kind": {State: resourceview.Known}},
				})
			}
			facts := resourceview.Snapshot{
				At:           at,
				NodeCoverage: completeCoverage("node", "shared_node_informer", 1),
				Nodes:        []resourceview.Node{{Name: "gpunode", UID: "node-uid-1"}},
				Devices:      devices,
			}
			g := &MetricsGenerator{
				resourceSource: &sequenceFacts{available: []resourceview.Snapshot{facts}},
				now:            func() time.Time { return at },
			}
			maxLen := 0
			var exprCount int
			query := func(_ context.Context, expr string, evalAt time.Time) (model.Value, error) {
				if !evalAt.Equal(at) {
					t.Fatalf("sub-query evalAt = %v, want %v", evalAt, at)
				}
				if strings.Contains(expr, "or on(__name__)") {
					t.Fatalf("unexpected or on(__name__) in query")
				}
				if len(expr) > telemetryMaxQueryBytes || len(expr) >= vmDefaultMaxQueryLen {
					t.Fatalf("query length %d exceeds budget %d (VM limit %d)", len(expr), telemetryMaxQueryBytes, vmDefaultMaxQueryLen)
				}
				if len(expr) > maxLen {
					maxLen = len(expr)
				}
				exprCount++
				var rows model.Vector
				add := func(name string, l model.Metric, v float64) {
					if !strings.Contains(expr, sampleValuePrefix+name) {
						return
					}
					m := l.Clone()
					m[model.MetricNameLabel] = model.LabelValue(name)
					m[sampleRoleLabel] = model.LabelValue(sampleValuePrefix + name)
					rows = append(rows, &model.Sample{Metric: m, Value: model.SampleValue(v), Timestamp: model.Time(at.UnixMilli())})
					ts := l.Clone()
					ts[sampleRoleLabel] = model.LabelValue(sampleTimePrefix + name)
					rows = append(rows, &model.Sample{Metric: ts, Value: model.SampleValue(float64(sampled.UnixMilli()) / 1000), Timestamp: model.Time(at.UnixMilli())})
				}
				if strings.Contains(expr, "timestamp(up") {
					add("up", model.Metric{"job": "dcgm", "instance": "gpunode:9400", "node": "gpunode"}, 1)
					return rows, nil
				}
				for _, dev := range devices {
					if strings.Contains(expr, dev.Identity.DeviceID) {
						base := model.Metric{
							"job": "dcgm", "instance": "gpunode:9400", "node": "gpunode",
							"UUID": model.LabelValue(dev.Identity.DeviceID),
						}
						add("DCGM_FI_DEV_GPU_UTIL_RATIO", base, 0.5)
						add("DCGM_FI_DEV_GPU_TEMP_CELSIUS", base, 48)
					}
				}
				return rows, nil
			}
			scope, err := prom.NewScope(map[string]string{
				"env":         "production-" + strings.Repeat("x", 96) + `"\` + "\n" + `quoted`,
				"k8s_cluster": "shared-east-" + strings.Repeat("y", 96),
				"tenant_pool": "ai-platform-" + strings.Repeat("z", 96),
			})
			if err != nil {
				t.Fatalf("NewScope() error = %v", err)
			}
			if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(scope, query), scope); err != nil {
				t.Fatalf("refreshResourceSnapshot() error = %v", err)
			}
			t.Logf("%s: %d queries, max query length = %d bytes", tc.name, exprCount, maxLen)
			obs := g.DeviceObservations()
			for _, dev := range devices {
				if v, ok := obs[dev.Identity].TemperatureCelsius.KnownValue(); !ok || v != 48 {
					t.Fatalf("%s temperature = (%v, %t), want (48, true)", dev.Identity.DeviceID, v, ok)
				}
				if v, ok := obs[dev.Identity].UtilizationRatio.KnownValue(); !ok || v != 0.5 {
					t.Fatalf("%s utilization = (%v, %t), want (0.5, true)", dev.Identity.DeviceID, v, ok)
				}
			}
		})
	}
}

func TestSplitFamilyQueriesSplitsSingleOversizedFamilyPair(t *testing.T) {
	scope, err := prom.NewScope(map[string]string{
		"env":         strings.Repeat("a", 4096),
		"k8s_cluster": strings.Repeat("b", 4096),
	})
	if err != nil {
		t.Fatalf("NewScope() error = %v", err)
	}
	matchers := []prom.Matcher{prom.Re("UUID", "GPU-0000")}
	exprs := splitFamilyQueries([]string{"DCGM_FI_DEV_GPU_UTIL_RATIO"}, matchers, scope, telemetryMaxQueryBytes)
	if len(exprs) != 2 {
		t.Fatalf("splitFamilyQueries returned %d queries, want 2 (separate value and timestamp clauses)", len(exprs))
	}
	for i, expr := range exprs {
		rendered, err := expr.Render(scope)
		if err != nil {
			t.Fatalf("expr[%d].Render() error = %v", i, err)
		}
		if len(rendered) > telemetryMaxQueryBytes {
			t.Fatalf("expr[%d] length %d exceeds budget %d", i, len(rendered), telemetryMaxQueryBytes)
		}
	}
}

func TestQueryFamiliesRejectsIncompleteResponsesAndRecoversCleanly(t *testing.T) {
	at := time.Unix(1760000000, 0).UTC()
	tsSec := float64(at.Add(-5*time.Second).UnixMilli()) / 1000
	baseVec := model.Vector{
		&model.Sample{
			Metric: model.Metric{
				"__name__":      "DCGM_FI_DEV_GPU_UTIL_RATIO",
				sampleRoleLabel: sampleValuePrefix + "DCGM_FI_DEV_GPU_UTIL_RATIO",
				"UUID":          "GPU-0",
				"instance":      "10.0.0.1:9400",
			},
			Value:     0.5,
			Timestamp: model.TimeFromUnixNano(at.UnixNano()),
		},
		&model.Sample{
			Metric: model.Metric{
				sampleRoleLabel: sampleTimePrefix + "DCGM_FI_DEV_GPU_UTIL_RATIO",
				"UUID":          "GPU-0",
				"instance":      "10.0.0.1:9400",
			},
			Value:     model.SampleValue(tsSec),
			Timestamp: model.TimeFromUnixNano(at.UnixNano()),
		},
	}

	for _, tc := range []struct {
		name    string
		result  prom.Result
		wantErr bool
	}{
		{name: "clean vector accepted", result: prom.Result{Value: baseVec}, wantErr: false},
		{name: "warnings rejected", result: prom.Result{Value: baseVec, Warnings: []string{"partial"}}, wantErr: true},
		{name: "isPartial rejected", result: prom.Result{Value: baseVec, Partial: true}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := func(context.Context, prom.Expr, time.Time) (prom.Result, error) {
				return tc.result, nil
			}
			got, err := queryFamilies(context.Background(), query, prom.Scope{}, []string{"DCGM_FI_DEV_GPU_UTIL_RATIO"}, []prom.Matcher{prom.Eq("UUID", "GPU-0")}, at)
			if tc.wantErr {
				if !errors.Is(err, errTelemetryQuery) {
					t.Fatalf("err = %v, want errTelemetryQuery", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("queryFamilies unexpected error: %v", err)
			}
			if len(got["DCGM_FI_DEV_GPU_UTIL_RATIO"]) != 1 {
				t.Fatalf("rows = %d, want 1", len(got["DCGM_FI_DEV_GPU_UTIL_RATIO"]))
			}
		})
	}
}

func TestRefreshResourceSnapshotPreservesTargetDownAfterStaleTransition(t *testing.T) {
	now := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	sampleAt := now.Add(-15 * time.Second)
	gpu := resourceview.DeviceIdentity{
		Provider: biz.NvidiaGPUDevice,
		Node:     "gpu-node-1",
		NodeUID:  "node-uid-1",
		DeviceID: "GPU-down-1",
	}
	snapshot := resourceview.Snapshot{
		At:           now,
		NodeCoverage: completeCoverage("node", "shared_node_informer", 1),
		Nodes:        []resourceview.Node{{Name: gpu.Node, UID: gpu.NodeUID}},
		Devices: []resourceview.Device{{
			Identity: gpu,
			Kind:     "physical",
			Model:    "H100",
			States:   map[string]*viewv1.FieldState{"kind": {State: resourceview.Known}},
		}},
	}
	g := &MetricsGenerator{
		resourceSource: &sequenceFacts{available: []resourceview.Snapshot{snapshot, snapshot, snapshot, snapshot, snapshot}},
		now:            func() time.Time { return now },
	}

	dcgmDown := false
	targetUp := 1.0
	emitSamples := true
	query := func(_ context.Context, q string, _ time.Time) (model.Value, error) {
		var rows model.Vector
		add := func(name string, labels model.Metric, v float64, ts time.Time) {
			if !strings.Contains(q, sampleValuePrefix+name) {
				return
			}
			valMetric := labels.Clone()
			valMetric["__name__"] = model.LabelValue(name)
			valMetric[sampleRoleLabel] = model.LabelValue(sampleValuePrefix + name)
			rows = append(rows, &model.Sample{Metric: valMetric, Value: model.SampleValue(v)})
			tsMetric := labels.Clone()
			tsMetric[sampleRoleLabel] = model.LabelValue(sampleTimePrefix + name)
			rows = append(rows, &model.Sample{Metric: tsMetric, Value: model.SampleValue(float64(ts.UnixMilli()) / 1000)})
		}
		if strings.Contains(q, "timestamp(up") {
			if strings.Contains(q, "gpu-node-1:9400") {
				add("up", model.Metric{"job": "dcgm", "instance": "gpu-node-1:9400", "node": model.LabelValue(gpu.Node)}, targetUp, now)
			}
			return rows, nil
		}
		if dcgmDown || !emitSamples {
			// Real Prometheus marks DCGM metrics stale when scrape fails, returning 0 rows.
			return rows, nil
		}
		base := model.Metric{
			"job": "dcgm", "instance": "gpu-node-1:9400", "node": model.LabelValue(gpu.Node),
			"UUID": model.LabelValue(gpu.DeviceID),
		}
		if strings.Contains(q, "DCGM_FI_DEV_GPU_UTIL_RATIO") {
			add("DCGM_FI_DEV_GPU_UTIL_RATIO", base, 0.42, sampleAt)
		}
		if strings.Contains(q, "DCGM_FI_DEV_FB_USED_BYTES") {
			add("DCGM_FI_DEV_FB_USED_BYTES", base, 256*bytesPerMiB, sampleAt)
		}
		if strings.Contains(q, "DCGM_FI_DEV_FB_FREE_BYTES") {
			add("DCGM_FI_DEV_FB_FREE_BYTES", base, 768*bytesPerMiB, sampleAt)
		}
		return rows, nil
	}

	// Initial refresh: DCGM is UP and verified.
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatalf("initial refresh error = %v", err)
	}
	obs := g.DeviceObservations()[gpu]
	if v, ok := obs.UtilizationRatio.KnownValue(); !ok || v != 0.42 {
		t.Fatalf("initial util = (%v, %t), want (0.42, true)", v, ok)
	}

	// First failed scrape while residual DCGM rows are still visible before staleness:
	// must report target_down AND retain the verified target for subsequent zero-row cycles.
	targetUp = 0
	now = now.Add(30 * time.Second)
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatalf("residual-row down cycle error = %v", err)
	}
	obs = g.DeviceObservations()[gpu]
	if obs.UtilizationRatio.Value != nil || obs.UtilizationRatio.State == nil || obs.UtilizationRatio.State.Reason != "target_down" {
		t.Fatalf("residual-row down util = %+v, want Unknown/target_down", obs.UtilizationRatio)
	}

	// Subsequent failed scrapes: Prometheus marks DCGM metrics stale (0 raw rows).
	dcgmDown = true
	for cycle := 3; cycle <= 4; cycle++ {
		now = now.Add(30 * time.Second)
		if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
			t.Fatalf("down cycle %d error = %v", cycle, err)
		}
		obs = g.DeviceObservations()[gpu]
		for name, q := range map[string]resourceview.Quantity{
			"util":     obs.UtilizationRatio,
			"mem_used": obs.MemoryUsedBytes,
			"mem_phys": obs.MemoryPhysicalBytes,
		} {
			if q.Value != nil || q.State == nil || q.State.Reason != "target_down" {
				t.Fatalf("down cycle %d %s = %+v, want Unknown/target_down", cycle, name, q)
			}
		}
	}

	// Target recovery without reporting this GPU must report sample_missing, not target_down.
	dcgmDown = false
	emitSamples = false
	targetUp = 1
	now = now.Add(30 * time.Second)
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatalf("recovery refresh error = %v", err)
	}
	obs = g.DeviceObservations()[gpu]
	if obs.UtilizationRatio.State == nil || obs.UtilizationRatio.State.Reason != "sample_missing" {
		t.Fatalf("recovery util = %+v, want sample_missing when target is up", obs.UtilizationRatio)
	}
}

type stubInstanceProfilingDialect struct {
	provider.TelemetryDialect
}

func (d stubInstanceProfilingDialect) InstanceBatchKey(device resourceview.Device) (string, bool) {
	return device.Identity.DeviceID, device.Identity.DeviceID != ""
}

func (d stubInstanceProfilingDialect) InstanceQuerySpec(escapedKeys []string) ([]string, []prom.Matcher) {
	return []string{"stub_prof_active"}, []prom.Matcher{prom.Re("UUID", strings.Join(escapedKeys, "|"))}
}

func (d stubInstanceProfilingDialect) ReadInstanceProfiling(
	device resourceview.Device,
	samples provider.TelemetryRawFamilies,
	at time.Time,
	_ *time.Time,
	targets map[provider.TelemetryTarget]provider.TelemetryTargetEvidence,
	_ []uint32,
	_ bool,
) provider.DeviceInstanceProfiling {
	rows := samples["stub_prof_active"]
	if len(rows) == 0 {
		return provider.DeviceInstanceProfiling{DeviceUtil: provider.TelemetryReading{Err: provider.ErrTelemetryMissing}}
	}
	src := provider.TelemetryTarget{Job: rows[0].Labels["job"], Instance: rows[0].Labels["instance"]}
	if ev, ok := targets[src]; !ok || ev.Unavailable != nil {
		return provider.DeviceInstanceProfiling{DeviceUtil: provider.TelemetryReading{Err: provider.ErrTelemetryTargetDown}}
	}
	return provider.DeviceInstanceProfiling{
		DeviceUtil: provider.TelemetryReading{
			Selection: provider.TelemetrySelection{
				Value:          rows[0].Value * 100,
				Source:         src,
				SourceOverride: "stub_prof",
				RawName:        "stub_prof_active",
				SampleAt:       rows[0].SampleAt,
			},
		},
		Instances: map[provider.InstanceActivityKey]provider.InstanceActivitySample{
			{InstanceID: 1}: {Value: rows[0].Value, SampleAt: rows[0].SampleAt, Source: src, InstanceID: 1},
		},
	}
}

func TestSharedBatcherRunsPhysicalBeforeProfilingAndIsolatesFailure(t *testing.T) {
	at := time.UnixMilli(1760000000000).UTC()
	sampleAt := at.Add(-10 * time.Second)
	gpu := resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: "host", NodeUID: "uid-1", DeviceID: "GPU-prof-1"}
	snap := resourceview.Snapshot{
		At:           at,
		NodeCoverage: completeCoverage("node", "shared_node_informer", 1),
		Nodes:        []resourceview.Node{{Name: gpu.Node, UID: gpu.NodeUID}},
		Devices:      []resourceview.Device{{Identity: gpu, Kind: "physical", Model: "A100"}},
	}
	dialect := stubInstanceProfilingDialect{TelemetryDialect: nvidia.NewTelemetryDialect()}
	g := &MetricsGenerator{
		resourceSource:    &sequenceFacts{available: []resourceview.Snapshot{snap, snap}},
		telemetryDialects: []provider.TelemetryDialect{dialect},
		now:               func() time.Time { return at },
	}

	var order []string
	failProf := true
	query := func(_ context.Context, expr string, evalAt time.Time) (model.Value, error) {
		if !evalAt.Equal(at) {
			t.Fatalf("evalAt = %v, want %v", evalAt, at)
		}
		var rows model.Vector
		add := func(name string, labels model.Metric, v float64) {
			if !strings.Contains(expr, sampleValuePrefix+name) {
				return
			}
			val := labels.Clone()
			val[model.MetricNameLabel] = model.LabelValue(name)
			val[sampleRoleLabel] = model.LabelValue(sampleValuePrefix + name)
			rows = append(rows, &model.Sample{Metric: val, Value: model.SampleValue(v)})
			ts := labels.Clone()
			ts[sampleRoleLabel] = model.LabelValue(sampleTimePrefix + name)
			rows = append(rows, &model.Sample{Metric: ts, Value: model.SampleValue(float64(sampleAt.UnixMilli()) / 1000)})
		}
		base := model.Metric{"job": "dcgm", "instance": "host:9400", "node": "host", "UUID": "GPU-prof-1"}
		switch {
		case strings.Contains(expr, "stub_prof_active"):
			order = append(order, "profiling")
			if failProf {
				return nil, errors.New("profiling query timeout")
			}
			add("stub_prof_active", base, 0.5)
		case strings.Contains(expr, "timestamp(up"):
			order = append(order, "up")
			add("up", model.Metric{"job": "dcgm", "instance": "host:9400", "node": "host"}, 1)
		default:
			order = append(order, "physical")
			add("DCGM_FI_DEV_FB_USED_BYTES", base, 128*bytesPerMiB)
			add("DCGM_FI_DEV_FB_FREE_BYTES", base, 896*bytesPerMiB)
		}
		return rows, nil
	}

	// Cycle 1: profiling fails, physical memory must still commit intact, physical runs before profiling.
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err == nil {
		t.Fatal("expected profiling query error")
	}
	if len(order) < 3 || order[0] != "physical" || order[len(order)-2] != "profiling" || order[len(order)-1] != "up" {
		t.Fatalf("unexpected execution order: %v", order)
	}
	obs := g.DeviceObservations()[gpu]
	if used, ok := obs.MemoryUsedBytes.KnownValue(); !ok || used != 128*bytesPerMiB {
		t.Fatalf("physical memory lost on profiling failure: %+v", obs.MemoryUsedBytes)
	}
	if len(g.publishedInstanceProfiling()) != 0 {
		t.Fatalf("expected no published profiling on error, got %+v", g.publishedInstanceProfiling())
	}

	// Cycle 2: profiling succeeds and fills missing physical utilization using shared up evidence.
	order = nil
	failProf = false
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatalf("unexpected error on profiling recovery: %v", err)
	}
	obs = g.DeviceObservations()[gpu]
	if util, ok := obs.UtilizationRatio.KnownValue(); !ok || util != 0.5 {
		t.Fatalf("profiling util = (%v, %t), want (0.5, true)", util, ok)
	}
	if obs.UtilizationRatio.State.GetSource() != "stub_prof" {
		t.Fatalf("SourceOverride = %q, want stub_prof", obs.UtilizationRatio.State.GetSource())
	}
	if len(g.publishedInstanceProfiling()[gpu].Instances) != 1 {
		t.Fatalf("published profiling instances = %+v, want 1", g.publishedInstanceProfiling()[gpu])
	}
}
