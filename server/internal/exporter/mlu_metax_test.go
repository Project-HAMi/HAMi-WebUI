package exporter

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"vgpu/internal/biz"
	"vgpu/internal/data/prom"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider/metax"
	"vgpu/internal/provider/mlu"
	"vgpu/internal/provider/registry"
	"vgpu/internal/providerfacts"
	"vgpu/internal/resourceview"
)

func TestMLUAndNativeMetaXResourceTelemetryAndExpiryEndToEnd(t *testing.T) {
	at := time.Unix(1760000000, 0).UTC()
	sampleAt := at.Add(-20 * time.Second)
	now := at

	cat := &devicecatalog.Snapshot{
		State: devicecatalog.StateLoaded,
		Cambricon: &devicecatalog.CambriconConfig{
			ResourceCountName:  "cambricon.com/vmlu",
			ResourceCoreName:   "cambricon.com/mlu.smlu.vcore",
			ResourceMemoryName: "cambricon.com/mlu.smlu.vmemory",
		},
		ResourceNames: map[string]devicecatalog.DeviceResourceNames{
			metax.MetaxGPUDevice: {Count: metax.MeteaxDevice},
		},
	}
	mluNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "mlu-node", UID: "uid-mlu"},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
			"cambricon.com/mlu.smlu.vcore":   resource.MustParse("200"),
			"cambricon.com/mlu.smlu.vmemory": resource.MustParse("192"),
		}},
	}
	mxNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "mx-node", UID: "uid-mx"},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
			corev1.ResourceName(metax.MeteaxDevice): resource.MustParse("1"),
		}},
	}
	selectors := map[string]labels.Selector{
		biz.CambriconGPUDevice: labels.Everything(),
		biz.MetaxGPUDevice:     labels.Everything(),
	}
	baseSnap := providerfacts.Build(
		[]*corev1.Node{mluNode, mxNode},
		cat,
		podfacts.Inventory{Coverage: completeCoverage("pod", "shared_pod_informer", 0)},
		selectors,
		log.NewHelper(log.NewStdLogger(io.Discard)),
		at,
		completeCoverage("node", "shared_node_informer", 2),
		registry.DefaultInventoryDialects(),
	)

	exporterOnline := true
	query := func(_ context.Context, expr string, evalAt time.Time) (model.Value, error) {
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
			rows = append(rows, &model.Sample{Metric: ts, Value: model.SampleValue(float64(sampleAt.UnixMilli()) / 1000), Timestamp: model.Time(evalAt.UnixMilli())})
		}
		if !exporterOnline {
			return rows, nil
		}
		mluT := model.Metric{"job": "mlu", "instance": "10.0.0.1:9090", "node": "mlu-node"}
		mxT := model.Metric{"job": "mx", "instance": "10.0.0.2:8081", "Hostname": "mx-node"}
		switch {
		case strings.Contains(expr, "timestamp(up"):
			add("up", mluT, 1)
			add("up", mxT, 1)
		case strings.Contains(expr, "mlu_health"):
			c0 := mluT.Clone()
			c0["mlu"], c0["uuid"], c0["model"], c0["driver"], c0["sn"] = "0", "MLU-HW-0", "MLU370-X8", "5.10", "SN0"
			c1 := mluT.Clone()
			c1["mlu"], c1["uuid"], c1["model"], c1["driver"], c1["sn"] = "1", "MLU-HW-1", "MLU370-X8", "5.10", "SN1"
			add("mlu_health", c0, 1)
			add("mlu_health", c1, 0)
			add("mlu_utilization", c0, 40)
			add("mlu_memory_used", c0, 4<<30)
			add("mlu_memory_total", c0, 24<<30)
			add("mlu_temperature", c0, 51)
			add("mlu_power_usage", c0, 115)
		case strings.Contains(expr, "mx_gpu_state"):
			m0 := mxT.Clone()
			m0["deviceId"], m0["uuid"], m0["modelName"], m0["die_id"], m0["driver_version"] = "0", "GPU-MX-0", "MXC500", "0", "2.27"
			add("mx_gpu_state", m0, 1)
			add("mx_gpu_usage", m0, 25)
			m0v := m0.Clone()
			m0v["type"] = "vram"
			add("mx_memory_used", m0v, 8*1024*1024)
			add("mx_memory_total", m0v, 64*1024*1024)
		}
		return rows, nil
	}

	source := &sequenceFacts{available: []resourceview.Snapshot{baseSnap, baseSnap}}
	g := &MetricsGenerator{
		now:            func() time.Time { return now },
		resourceSource: source,
		interval:       time.Minute,
		timeout:        time.Minute,
		log:            log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	if err := g.refreshResourceSnapshot(context.Background(), wrapRawQuery(prom.Scope{}, query), prom.Scope{}); err != nil {
		t.Fatalf("refreshResourceSnapshot() error = %v", err)
	}

	// 1. Verify /metrics exposes MLU stable-ID sensors, observed model/UUID, and omits native MetaX memory capacity.
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(newResourceMetricCollector(g))
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	mlu0StableID, _ := resourceview.DeviceID(biz.CambriconGPUDevice, "mlu-node", "mlu-node-cambricon-mlu-0")
	mx0StableID, _ := resourceview.DeviceID(biz.MetaxGPUDevice, "mx-node", "mx-node-metax-0")

	found := map[string]float64{}
	var mlu0UUID, mlu0Model, mx0UUID, mx0Model string
	for _, fam := range families {
		for _, m := range fam.GetMetric() {
			lbl := map[string]string{}
			for _, p := range m.GetLabel() {
				lbl[p.GetName()] = p.GetValue()
			}
			key := fam.GetName() + "|" + lbl["device_id"]
			found[key] = m.GetGauge().GetValue()
			if fam.GetName() == "hami_webui_device_info" {
				if lbl["device_id"] == mlu0StableID {
					mlu0UUID, mlu0Model = lbl["device_uuid"], lbl["model"]
				}
				if lbl["device_id"] == mx0StableID {
					mx0UUID, mx0Model = lbl["device_uuid"], lbl["model"]
				}
			}
		}
	}
	if mlu0UUID != "MLU-HW-0" || mlu0Model != "MLU370-X8" {
		t.Fatalf("mlu-0 device_info labels = (uuid=%q, model=%q), want (MLU-HW-0, MLU370-X8)", mlu0UUID, mlu0Model)
	}
	if mx0UUID != "GPU-MX-0" || mx0Model != "MXC500" {
		t.Fatalf("mx-0 device_info labels = (uuid=%q, model=%q), want (GPU-MX-0, MXC500)", mx0UUID, mx0Model)
	}
	if got := found["hami_webui_device_temperature_celsius|"+mlu0StableID]; got != 51 {
		t.Fatalf("mlu-0 temperature metric = %v, want 51", got)
	}
	if got := found["hami_webui_device_power_watts|"+mlu0StableID]; got != 115 {
		t.Fatalf("mlu-0 power metric = %v, want 115", got)
	}
	if _, exists := found["hami_webui_device_memory_capacity_bytes|"+mx0StableID]; exists {
		t.Fatal("native MetaX must not emit device_memory_capacity_bytes")
	}
	if got := found["hami_webui_device_memory_physical_bytes|"+mx0StableID]; got != float64(64<<30) {
		t.Fatalf("native MetaX physical VRAM metric = %v, want 64 GiB", got)
	}

	// 2. Verify ObservedSnapshotSource merges healthy=true on card 0, healthy=false on card 1, and reverts to unknown after expiry.
	obsSource := NewObservedSnapshotSource(&sequenceFacts{available: []resourceview.Snapshot{baseSnap, baseSnap}}, g)
	liveSnap, err := obsSource.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	liveInv := resourceview.GroupPhysicalDevices(liveSnap)
	if len(liveInv.Groups) != 3 {
		t.Fatalf("live physical groups = %d, want 3", len(liveInv.Groups))
	}
	healthByID := map[string]*bool{}
	for _, grp := range liveInv.Groups {
		h, _ := grp.Health()
		healthByID[grp.Members[0].Identity.DeviceID] = h
	}
	if h := healthByID["mlu-node-cambricon-mlu-0"]; h == nil || !*h {
		t.Fatalf("mlu-0 health = %v, want true", h)
	}
	if h := healthByID["mlu-node-cambricon-mlu-1"]; h == nil || *h {
		t.Fatalf("mlu-1 health = %v, want false (faulted)", h)
	}
	if h := healthByID["mx-node-metax-0"]; h == nil || !*h {
		t.Fatalf("mx-0 health = %v, want true", h)
	}

	// Advance clock beyond TelemetryMaxSampleAge: cards stay in inventory, observed health/model/UUID expire to unknown.
	now = at.Add(6 * time.Minute)
	expiredSnap, err := obsSource.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	expiredInv := resourceview.GroupPhysicalDevices(expiredSnap)
	if len(expiredInv.Groups) != 3 {
		t.Fatalf("expired physical groups = %d, want 3 (cards must not vanish)", len(expiredInv.Groups))
	}
	for _, grp := range expiredInv.Groups {
		if h, _ := grp.Health(); h != nil {
			t.Fatalf("expired %s health = %v, want nil (unknown)", grp.Members[0].Identity.DeviceID, *h)
		}
		if m, _ := grp.Model(); m != "" {
			t.Fatalf("expired %s model = %q, want empty", grp.Members[0].Identity.DeviceID, m)
		}
		if grp.UUID != "" {
			t.Fatalf("expired %s UUID = %q, want empty", grp.Members[0].Identity.DeviceID, grp.UUID)
		}
	}
}

// Keep unused mlu import verified if needed.
var _ = mlu.CambriconMLUDevice

func TestMetaXLiveSensorQueriesScopeByHostname(t *testing.T) {
	querier := &fakeInstantQuerier{
		responsesByQuery: map[string]*testInstantResponse{
			`avg(mx_chip_hotspot_temp{Hostname="mx-node-a",uuid="GPU-DUP"})`: instantValue(52),
			`avg(mx_chip_hbm_temp{Hostname="mx-node-a",uuid="GPU-DUP"})`:     instantValue(48),
			`avg(mx_board_power{Hostname="mx-node-a",uuid="GPU-DUP"})`:       instantValue(120000),
			`mx_board_power{Hostname="mx-node-a",uuid="GPU-DUP"}`: {
				Data: []*testSample{
					{
						Metric: map[string]string{"driver_version": "2.27", "deviceId": "0"},
						Value:  120000,
					},
				},
			},
		},
	}
	g := &MetricsGenerator{
		promQuerier: querier,
		log:         log.NewHelper(log.NewStdLogger(io.Discard)),
	}

	if got, err := g.gpuTemperature(context.Background(), "mx-node-a", biz.MetaxGPUDevice, "GPU-DUP"); err != nil || got != 52 {
		t.Fatalf("gpuTemperature() = (%v, %v), want (52, nil)", got, err)
	}
	if got, err := g.memoryTemperature(context.Background(), "mx-node-a", biz.MetaxGPUDevice, "GPU-DUP"); err != nil || got != 48 {
		t.Fatalf("memoryTemperature() = (%v, %v), want (48, nil)", got, err)
	}
	if got, err := g.gpuPower(context.Background(), "mx-node-a", biz.MetaxGPUDevice, "GPU-DUP"); err != nil || got != 120 {
		t.Fatalf("gpuPower() = (%v, %v), want (120, nil)", got, err)
	}
	if info, err := g.queryDeviceAdditional(context.Background(), "mx-node-a", biz.MetaxGPUDevice, "GPU-DUP"); err != nil || info == nil || info.DriverVersion != "2.27" || info.DeviceNo != "0" {
		t.Fatalf("queryDeviceAdditional() = (%+v, %v), want driver=2.27 deviceNo=0", info, err)
	}
}
