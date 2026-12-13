package exporter

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/types"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/biz"
	"vgpu/internal/data/prom"
	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

func uint32Ptr(v uint32) *uint32 { return &v }

// gatherRegisteredGauge reads a metric series from the default Prometheus
// registry by full label set without auto-creating missing zero series.
func gatherRegisteredGauge(t *testing.T, metricName string, wantLabels map[string]string) (float64, bool) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("DefaultGatherer.Gather() error = %v", err)
	}
	for _, f := range families {
		if f.GetName() != metricName {
			continue
		}
		for _, m := range f.Metric {
			if len(m.Label) != len(wantLabels) {
				continue
			}
			matched := true
			for _, l := range m.Label {
				if wantLabels[l.GetName()] != l.GetValue() {
					matched = false
					break
				}
			}
			if matched {
				return m.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

func TestDCGMMigProfilingEndToEndAndRefreshFailureIsolation(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	sampledAt := at.Add(-10 * time.Second)
	sampledSec := float64(sampledAt.UnixMilli()) / 1000
	startedAt := at.Add(-5 * time.Minute)
	const (
		nodeName = "a100-mig-host"
		nodeUID  = "uid-a100-mig"
		gpu0     = "GPU-1765882b-eaef-d273-e611-df2b38a0f13e"
		gpu1     = "GPU-985cf126-651c-bce2-4343-384c2abd65ab"
		model    = "NVIDIA-A100-SXM4-40GB"
	)

	var disableProfiling atomic.Bool
	type promVectorEntry struct {
		Metric map[string]string `json:"metric"`
		Value  [2]any            `json:"value"`
	}
	promServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		expr := r.FormValue("query")
		if strings.Contains(expr, "hami_container_device_utilization_ratio") {
			t.Errorf("MIG end-to-end must never query hami_container_device_utilization_ratio: %s", expr)
		}
		var rows []promVectorEntry
		add := func(name string, labels map[string]string, val float64) {
			if !strings.Contains(expr, sampleValuePrefix+name) {
				return
			}
			m := make(map[string]string, len(labels)+2)
			for k, v := range labels {
				m[k] = v
			}
			m["__name__"] = name
			m[sampleRoleLabel] = sampleValuePrefix + name
			rows = append(rows, promVectorEntry{Metric: m, Value: [2]any{float64(at.UnixMilli()) / 1000, strconv.FormatFloat(val, 'f', -1, 64)}})
			ts := make(map[string]string, len(labels)+1)
			for k, v := range labels {
				ts[k] = v
			}
			ts[sampleRoleLabel] = sampleTimePrefix + name
			rows = append(rows, promVectorEntry{Metric: ts, Value: [2]any{float64(at.UnixMilli()) / 1000, strconv.FormatFloat(sampledSec, 'f', -1, 64)}})
		}
		switch {
		case strings.Contains(expr, "timestamp(up"):
			add("up", map[string]string{"job": "dcgm-exporter", "instance": nodeName + ":9400", "node": nodeName}, 1)
		case strings.Contains(expr, "DCGM_FI_DEV_BOARD_POWER_WATTS"):
			// Whole-GPU parent sensors only (no parent GPU_UTIL/FB_USED on MIG cards).
			for i, uuid := range []string{gpu0, gpu1} {
				m := map[string]string{
					"job": "dcgm-exporter", "instance": nodeName + ":9400", "hostname": nodeName,
					"UUID": uuid, "device": "nvidia" + strconv.Itoa(i), "DCGM_FI_SYSTEM_DRIVER_VERSION": "580.196.07",
				}
				add("DCGM_FI_DEV_GPU_TEMP_CELSIUS", m, 45+float64(i))
				add("DCGM_FI_DEV_BOARD_POWER_WATTS", m, 110+float64(i)*10)
			}
		case strings.Contains(expr, "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"):
			g0 := func(gi, prof string) map[string]string {
				return map[string]string{
					"job": "dcgm-exporter", "instance": nodeName + ":9400", "hostname": nodeName,
					"UUID": gpu0, "GPU_I_ID": gi, "GPU_CI_ID": "0", "GPU_I_PROFILE": prof,
				}
			}
			g1 := map[string]string{
				"job": "dcgm-exporter", "instance": nodeName + ":9400", "hostname": nodeName,
				"UUID": gpu1, "GPU_I_ID": "3", "GPU_CI_ID": "0", "GPU_I_PROFILE": "MIG 2g.10gb",
			}
			add("DCGM_FI_DEV_FB_USED_BYTES", g0("1", "MIG 3g.20gb"), 11044782080)
			add("DCGM_FI_DEV_FB_USED_BYTES", g0("11", "MIG 1g.5gb"), 2811232256)
			add("DCGM_FI_DEV_FB_USED_BYTES", g0("12", "MIG 1g.5gb"), 1198522368)
			add("DCGM_FI_DEV_FB_USED_BYTES", g1, 5585829888)
			if !disableProfiling.Load() {
				add("DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO", g0("1", "MIG 3g.20gb"), 0.593226)
				add("DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO", g0("11", "MIG 1g.5gb"), 0.795472)
				add("DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO", g0("12", "MIG 1g.5gb"), 0)
				add("DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO", g1, 0.496068)
			}
		case strings.Contains(expr, "DCGM_FI_DEV_FB_(USED|FREE)"):
			// sumMigInstanceMemory query from GenerateDeviceMetrics.
			if strings.Contains(expr, gpu0) {
				rows = append(rows,
					promVectorEntry{Metric: map[string]string{"__name__": "DCGM_FI_DEV_FB_USED_BYTES", "job": "dcgm-exporter", "instance": nodeName + ":9400", "UUID": gpu0, "GPU_I_ID": "1", "GPU_CI_ID": "0"}, Value: [2]any{float64(at.Unix()), "11044782080"}},
					promVectorEntry{Metric: map[string]string{"__name__": "DCGM_FI_DEV_FB_USED_BYTES", "job": "dcgm-exporter", "instance": nodeName + ":9400", "UUID": gpu0, "GPU_I_ID": "11", "GPU_CI_ID": "0"}, Value: [2]any{float64(at.Unix()), "2811232256"}},
					promVectorEntry{Metric: map[string]string{"__name__": "DCGM_FI_DEV_FB_USED_BYTES", "job": "dcgm-exporter", "instance": nodeName + ":9400", "UUID": gpu0, "GPU_I_ID": "12", "GPU_CI_ID": "0"}, Value: [2]any{float64(at.Unix()), "1198522368"}},
				)
			} else if strings.Contains(expr, gpu1) {
				rows = append(rows,
					promVectorEntry{Metric: map[string]string{"__name__": "DCGM_FI_DEV_FB_USED_BYTES", "job": "dcgm-exporter", "instance": nodeName + ":9400", "UUID": gpu1, "GPU_I_ID": "3", "GPU_CI_ID": "0"}, Value: [2]any{float64(at.Unix()), "5585829888"}},
				)
			}
		case strings.Contains(expr, "hami_vgpu_memory_used_bytes"):
			rows = append(rows, promVectorEntry{Metric: map[string]string{}, Value: [2]any{float64(at.Unix()), "2147483648"}})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "vector", "result": rows},
		})
	}))
	defer promServer.Close()

	promClient, err := prom.NewClient(promServer.URL, 2*time.Second, prom.HTTPConfig{}, log.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	gpu0UUID, gpu1UUID := gpu0, gpu1
	profileSlices := map[string]int32{"1g.5gb": 1, "2g.10gb": 2, "3g.20gb": 3, "4g.20gb": 4, "7g.40gb": 7}
	facts := resourceview.Snapshot{
		At:           at,
		NodeCoverage: completeCoverage("node", "shared_node_informer", 1),
		Nodes:        []resourceview.Node{{Name: nodeName, UID: nodeUID}},
		Devices: []resourceview.Device{
			{
				Identity: resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: nodeName, NodeUID: nodeUID, DeviceID: gpu0},
				Kind:     "physical", Vendor: "nvidia", Model: model, Mode: "mig", UUID: &gpu0UUID,
				ComputeSlicesTotal:   7,
				ComputeProfileSlices: profileSlices,
				ComputeCapacityShare: knownResource("1", "share"),
				MemoryCapacityBytes:  knownResource("40Gi", "bytes"),
				SlotsCapacity:        knownResource("7", "slots"),
				States:               map[string]*viewv1.FieldState{"kind": {State: resourceview.Known}, "mode": {State: resourceview.Known}, "model": {State: resourceview.Known}, "uuid": {State: resourceview.Known}},
			},
			{
				Identity: resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: nodeName, NodeUID: nodeUID, DeviceID: gpu1},
				Kind:     "physical", Vendor: "nvidia", Model: model, Mode: "mig", UUID: &gpu1UUID,
				ComputeSlicesTotal:   7,
				ComputeProfileSlices: profileSlices,
				ComputeCapacityShare: knownResource("1", "share"),
				MemoryCapacityBytes:  knownResource("40Gi", "bytes"),
				SlotsCapacity:        knownResource("7", "slots"),
				States:               map[string]*viewv1.FieldState{"kind": {State: resourceview.Known}, "mode": {State: resourceview.Known}, "model": {State: resourceview.Known}, "uuid": {State: resourceview.Known}},
			},
		},
	}
	containers := []*biz.Container{
		{
			Name: "worker", UUID: "containerd://c1", PodName: "mig-1g-a", PodUID: "pod-1", Namespace: "ml",
			NodeName: nodeName, NodeUID: nodeUID, StartedAt: startedAt,
			ContainerDevices: biz.ContainerDevices{{
				UUID: gpu0, Type: model, Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "1g.5gb",
				MigPlacement: biz.MigPlacement{Start: 0, Size: 1}, MigUUID: "MIG-11", MigGPUInstanceID: uint32Ptr(11), MigComputeInstanceID: uint32Ptr(0), Usedmem: 5120,
			}},
		},
		{
			Name: "worker", UUID: "containerd://c2", PodName: "mig-1g-b", PodUID: "pod-2", Namespace: "ml",
			NodeName: nodeName, NodeUID: nodeUID, StartedAt: startedAt,
			ContainerDevices: biz.ContainerDevices{{
				UUID: gpu0, Type: model, Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "1g.5gb",
				MigPlacement: biz.MigPlacement{Start: 1, Size: 1}, MigUUID: "MIG-12", MigGPUInstanceID: uint32Ptr(12), MigComputeInstanceID: uint32Ptr(0), Usedmem: 5120,
			}},
		},
		{
			Name: "worker", UUID: "containerd://c3", PodName: "mig-3g-a", PodUID: "pod-3", Namespace: "ml",
			NodeName: nodeName, NodeUID: nodeUID, StartedAt: startedAt,
			ContainerDevices: biz.ContainerDevices{{
				UUID: gpu0, Type: model, Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "3g.20gb",
				MigPlacement: biz.MigPlacement{Start: 4, Size: 4}, MigUUID: "MIG-1", MigGPUInstanceID: uint32Ptr(1), MigComputeInstanceID: uint32Ptr(0), Usedmem: 20480,
			}},
		},
		{
			Name: "worker", UUID: "containerd://c4", PodName: "mig-2g-gpu1", PodUID: "pod-4", Namespace: "ml",
			NodeName: nodeName, NodeUID: nodeUID, StartedAt: startedAt,
			ContainerDevices: biz.ContainerDevices{{
				UUID: gpu1, Type: model, Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "2g.10gb",
				MigPlacement: biz.MigPlacement{Start: 0, Size: 2}, MigUUID: "MIG-3", MigGPUInstanceID: uint32Ptr(3), MigComputeInstanceID: uint32Ptr(0), Usedmem: 10240,
			}},
		},
	}

	g := &MetricsGenerator{
		promClient:     promClient,
		resourceSource: &sequenceFacts{available: []resourceview.Snapshot{facts, facts}},
		nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{
			{Id: gpu0, AliasId: gpu0, Devmem: 40960, Devcore: 100, Count: 7, Type: model, Mode: "mig", NodeName: nodeName, NodeUid: nodeUID, Provider: biz.NvidiaGPUDevice},
			{Id: gpu1, AliasId: gpu1, Devmem: 40960, Devcore: 100, Count: 7, Type: model, Mode: "mig", NodeName: nodeName, NodeUid: nodeUID, Provider: biz.NvidiaGPUDevice},
		}}, log.NewStdLogger(io.Discard)),
		podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: containers}, log.NewStdLogger(io.Discard)),
		interval:   30 * time.Second,
		timeout:    5 * time.Second,
		now:        func() time.Time { return at },
		log:        log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	resetRefreshSelfMetrics(t)
	t.Cleanup(func() { deleteTrackedTestCells(g) })

	g.runOnce(context.Background())

	id0 := resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: nodeName, NodeUID: nodeUID, DeviceID: gpu0}
	id1 := resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: nodeName, NodeUID: nodeUID, DeviceID: gpu1}
	obs := g.DeviceObservations()

	wantRatio0 := (3*0.593226 + 1*0.795472 + 1*0) / 7.0
	wantRatio1 := (2 * 0.496068) / 7.0
	if got0, ok := obs[id0].UtilizationRatio.KnownValue(); !ok || math.Abs(got0-wantRatio0) > 1e-6 || obs[id0].UtilizationRatio.State.Source != "dcgm_mig_profile" {
		t.Fatalf("GPU 0 UtilizationRatio = (%v, %v, src=%q), want (%v, true, dcgm_mig_profile)", got0, ok, obs[id0].UtilizationRatio.State.Source, wantRatio0)
	}
	if got1, ok := obs[id1].UtilizationRatio.KnownValue(); !ok || math.Abs(got1-wantRatio1) > 1e-6 || obs[id1].UtilizationRatio.State.Source != "dcgm_mig_profile" {
		t.Fatalf("GPU 1 UtilizationRatio = (%v, %v, src=%q), want (%v, true, dcgm_mig_profile)", got1, ok, obs[id1].UtilizationRatio.State.Source, wantRatio1)
	}
	if gotMem0, ok := obs[id0].MigMemoryUsedBytes.KnownValue(); !ok || gotMem0 != 11044782080+2811232256+1198522368 {
		t.Fatalf("GPU 0 MigMemoryUsedBytes = (%v, %v)", gotMem0, ok)
	}

	// Verify schema-2 Prometheus export emits dcgm_mig_profile source for both MIG cards.
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(newResourceMetricCollector(g))
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	migUtilByDev := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "hami_webui_device_utilization_ratio" {
			continue
		}
		for _, m := range f.Metric {
			var devID, src string
			for _, l := range m.Label {
				if l.GetName() == "device_uuid" {
					devID = l.GetValue()
				}
				if l.GetName() == "source" {
					src = l.GetValue()
				}
			}
			if src == "dcgm_mig_profile" {
				migUtilByDev[devID] = m.GetGauge().GetValue()
			}
		}
	}
	if math.Abs(migUtilByDev[gpu0]-wantRatio0) > 1e-6 || math.Abs(migUtilByDev[gpu1]-wantRatio1) > 1e-6 {
		t.Fatalf("schema-2 dcgm_mig_profile ratios = %+v, want GPU0=%.6f GPU1=%.6f", migUtilByDev, wantRatio0, wantRatio1)
	}

	// Verify container-level basis="mig_instance_dcgm" gauges directly from the
	// registered Prometheus gatherer (without WithLabelValues zero auto-creation).
	canon0 := containerCanonicalDeviceID(biz.NvidiaGPUDevice, nodeName, gpu0)
	canon1 := containerCanonicalDeviceID(biz.NvidiaGPUDevice, nodeName, gpu1)
	containerCases := []struct {
		canon, podUID, podName string
		want                   float64
	}{
		{canon0, "pod-1", "mig-1g-a", 0.795472},
		{canon0, "pod-2", "mig-1g-b", 0},
		{canon0, "pod-3", "mig-3g-a", 0.593226},
		{canon1, "pod-4", "mig-2g-gpu1", 0.496068},
	}
	activityLabels := func(canon, podUID, podName string) map[string]string {
		return map[string]string{
			"node_uid":       nodeUID,
			"provider":       biz.NvidiaGPUDevice,
			"device_id":      canon,
			"pod_uid":        podUID,
			"container_name": "worker",
			"basis":          computeBasisMigInstanceDCGM,
			"node":           nodeName,
			"namespace_name": "ml",
			"pod_name":       podName,
		}
	}
	for _, tc := range containerCases {
		got, found := gatherRegisteredGauge(t, "hami_webui_container_compute_activity_ratio", activityLabels(tc.canon, tc.podUID, tc.podName))
		if !found {
			t.Fatalf("container %s activity metric missing from registry (want %.6f)", tc.podName, tc.want)
		}
		if math.Abs(got-tc.want) > 1e-6 {
			t.Fatalf("container %s activity = %.6f, want %.6f", tc.podName, got, tc.want)
		}
	}

	// Second cycle with profiling disabled: previous card util and container activity must clear cleanly
	// from the real Prometheus registry, while MIG memory and parent temperature/power stay intact.
	disableProfiling.Store(true)
	g.runOnce(context.Background())
	obsAfter := g.DeviceObservations()
	if _, ok := obsAfter[id0].UtilizationRatio.KnownValue(); ok {
		t.Fatalf("GPU 0 UtilizationRatio should clear when profiling disappears, got %+v", obsAfter[id0].UtilizationRatio)
	}
	if gotMem0, ok := obsAfter[id0].MigMemoryUsedBytes.KnownValue(); !ok || gotMem0 != 11044782080+2811232256+1198522368 {
		t.Fatalf("GPU 0 MigMemoryUsedBytes broke after profiling disappeared: (%v, %v)", gotMem0, ok)
	}
	if temp0, ok := obsAfter[id0].TemperatureCelsius.KnownValue(); !ok || temp0 != 45 {
		t.Fatalf("GPU 0 TemperatureCelsius broke after profiling disappeared: (%v, %v)", temp0, ok)
	}
	for _, tc := range containerCases {
		if got, found := gatherRegisteredGauge(t, "hami_webui_container_compute_activity_ratio", activityLabels(tc.canon, tc.podUID, tc.podName)); found {
			t.Fatalf("container %s activity = %.6f still present in registry after profiling disabled", tc.podName, got)
		}
	}
}

func TestMigContainerLifecycleReuseAndOwnershipGuards(t *testing.T) {
	logger := log.NewStdLogger(io.Discard)
	base := time.Unix(1_760_000_000, 0).UTC()
	const (
		nodeName = "node-1"
		nodeUID  = "uid-1"
		gpuUUID  = "GPU-M"
	)
	gpuM := &biz.DeviceInfo{
		Id: gpuUUID, AliasId: gpuUUID, Type: "NVIDIA-A100", Provider: biz.NvidiaGPUDevice,
		NodeName: nodeName, NodeUid: nodeUID, Mode: "mig", Devmem: 40960, Devcore: 100, Count: 7,
	}
	devID := resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: nodeName, NodeUID: types.UID(nodeUID), DeviceID: gpuUUID}
	canon := containerCanonicalDeviceID(biz.NvidiaGPUDevice, nodeName, gpuUUID)

	t.Run("pre-start and :33 stale reuse sample rejected until sampleAt >= container StartedAt", func(t *testing.T) {
		var curNow time.Time
		podRepo := &fakePodRepo{}
		g := &MetricsGenerator{
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{gpuM}}, logger),
			podUsecase:  biz.NewPodUseCase(podRepo, logger),
			promQuerier: &fakeInstantQuerier{},
			now:         func() time.Time { return curNow },
			log:         log.NewHelper(logger),
		}
		t.Cleanup(func() { deleteTrackedTestCells(g) })

		// Step 1 (:33): Pod scheduled at :32, not yet Running (StartedAt zero), stale GI 12 sample at :33.
		curNow = base.Add(33 * time.Second)
		podRepo.containers = []*biz.Container{{
			Name: "worker", UUID: "containerd://new-c", PodName: "mig-1g-c", PodUID: "pod-c", Namespace: "ml",
			NodeName: nodeName, NodeUID: nodeUID, CreateTime: base.Add(32 * time.Second),
			ContainerDevices: biz.ContainerDevices{{
				UUID: gpuUUID, Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "1g.5gb",
				MigPlacement: biz.MigPlacement{Start: 1, Size: 1}, MigUUID: "MIG-12-new", MigGPUInstanceID: uint32Ptr(12), MigComputeInstanceID: uint32Ptr(0), Usedmem: 5120,
			}},
		}}
		g.instanceProfiling = map[resourceview.DeviceIdentity]provider.DeviceInstanceProfiling{
			devID: {
				Instances: map[provider.InstanceActivityKey]provider.InstanceActivitySample{
					{InstanceID: 12, ComputeID: 0, HasComputeID: true}: {Value: 0.91, SampleAt: base.Add(33 * time.Second), Profile: "1g.5gb", InstanceID: 12, ComputeID: 0, HasComputeID: true},
				},
				InstanceHasComputeID: map[uint32]bool{12: true},
			},
		}
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		actLabels := []string{nodeUID, biz.NvidiaGPUDevice, canon, "pod-c", "worker", computeBasisMigInstanceDCGM, nodeName, "ml", "mig-1g-c"}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, actLabels, false)

		// Step 2 (:35): Container started at :34, but sample is still from :33 (< :34) -> still rejected.
		curNow = base.Add(35 * time.Second)
		podRepo.containers[0].StartedAt = base.Add(34 * time.Second)
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, actLabels, false)

		// Step 3 (:40): Fresh sample at :40 (>= :34) -> accepted.
		curNow = base.Add(40 * time.Second)
		g.instanceProfiling[devID].Instances[provider.InstanceActivityKey{InstanceID: 12, ComputeID: 0, HasComputeID: true}] =
			provider.InstanceActivitySample{Value: 0.42, SampleAt: base.Add(40 * time.Second), Profile: "1g.5gb", InstanceID: 12, ComputeID: 0, HasComputeID: true}
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertTrackedGaugeValue(t, g, HamiWebUIContainerComputeActivityRatio, actLabels, 0.42)
	})

	t.Run("DCGM 3.x GI-only mode withholds when two containers share one GI; DCGM 4.x resolves distinct CIs", func(t *testing.T) {
		now := base.Add(2 * time.Minute)
		startedAt := base
		sampledAt := now.Add(-10 * time.Second)
		containers := []*biz.Container{
			{
				Name: "w1", UUID: "containerd://c1", PodName: "pod-1", PodUID: "uid-p1", Namespace: "ml",
				NodeName: nodeName, NodeUID: nodeUID, StartedAt: startedAt,
				ContainerDevices: biz.ContainerDevices{{
					UUID: gpuUUID, Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "3g.20gb",
					MigPlacement: biz.MigPlacement{Start: 0, Size: 4}, MigUUID: "MIG-A", MigGPUInstanceID: uint32Ptr(1), MigComputeInstanceID: uint32Ptr(0), Usedmem: 10240,
				}},
			},
			{
				Name: "w2", UUID: "containerd://c2", PodName: "pod-2", PodUID: "uid-p2", Namespace: "ml",
				NodeName: nodeName, NodeUID: nodeUID, StartedAt: startedAt,
				ContainerDevices: biz.ContainerDevices{{
					UUID: gpuUUID, Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "3g.20gb",
					MigPlacement: biz.MigPlacement{Start: 0, Size: 4}, MigUUID: "MIG-B", MigGPUInstanceID: uint32Ptr(1), MigComputeInstanceID: uint32Ptr(1), Usedmem: 10240,
				}},
			},
		}
		g := &MetricsGenerator{
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{gpuM}}, logger),
			podUsecase:  biz.NewPodUseCase(&fakePodRepo{containers: containers}, logger),
			promQuerier: &fakeInstantQuerier{},
			now:         func() time.Time { return now },
			log:         log.NewHelper(logger),
		}
		t.Cleanup(func() { deleteTrackedTestCells(g) })

		// DCGM 3.x (HasComputeID=false): 2 owners share GI 1 -> both withheld.
		g.instanceProfiling = map[resourceview.DeviceIdentity]provider.DeviceInstanceProfiling{
			devID: {
				Instances: map[provider.InstanceActivityKey]provider.InstanceActivitySample{
					{InstanceID: 1, HasComputeID: false}: {Value: 0.77, SampleAt: sampledAt, Profile: "3g.20gb", InstanceID: 1, HasComputeID: false},
				},
				InstanceHasComputeID: map[uint32]bool{1: false},
			},
		}
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		lbl1 := []string{nodeUID, biz.NvidiaGPUDevice, canon, "uid-p1", "w1", computeBasisMigInstanceDCGM, nodeName, "ml", "pod-1"}
		lbl2 := []string{nodeUID, biz.NvidiaGPUDevice, canon, "uid-p2", "w2", computeBasisMigInstanceDCGM, nodeName, "ml", "pod-2"}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, false)
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lbl2, false)

		// DCGM 4.x (HasComputeID=true): distinct (GI 1, CI 0) and (GI 1, CI 1) -> each resolved independently.
		g4 := &MetricsGenerator{
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{gpuM}}, logger),
			podUsecase:  biz.NewPodUseCase(&fakePodRepo{containers: containers}, logger),
			promQuerier: &fakeInstantQuerier{},
			now:         func() time.Time { return now },
			log:         log.NewHelper(logger),
			instanceProfiling: map[resourceview.DeviceIdentity]provider.DeviceInstanceProfiling{
				devID: {
					Instances: map[provider.InstanceActivityKey]provider.InstanceActivitySample{
						{InstanceID: 1, ComputeID: 0, HasComputeID: true}: {Value: 0.75, SampleAt: sampledAt, Profile: "3g.20gb", InstanceID: 1, ComputeID: 0, HasComputeID: true},
						{InstanceID: 1, ComputeID: 1, HasComputeID: true}: {Value: 0.25, SampleAt: sampledAt, Profile: "3g.20gb", InstanceID: 1, ComputeID: 1, HasComputeID: true},
					},
					InstanceHasComputeID: map[uint32]bool{1: true},
				},
			},
		}
		t.Cleanup(func() { deleteTrackedTestCells(g4) })
		if err := g4.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertTrackedGaugeValue(t, g4, HamiWebUIContainerComputeActivityRatio, lbl1, 0.75)
		assertTrackedGaugeValue(t, g4, HamiWebUIContainerComputeActivityRatio, lbl2, 0.25)
	})

	t.Run("restart boundary equality, binding gaps, and cross-container duplicate MigUUID are rejected until fresh samples", func(t *testing.T) {
		var curNow time.Time
		podRepo := &fakePodRepo{}
		g := &MetricsGenerator{
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{gpuM}}, logger),
			podUsecase:  biz.NewPodUseCase(podRepo, logger),
			promQuerier: &fakeInstantQuerier{},
			now:         func() time.Time { return curNow },
			log:         log.NewHelper(logger),
		}
		t.Cleanup(func() { deleteTrackedTestCells(g) })

		makeCtr := func(podUID, podName, ctrID, migUUID string, gi uint32, started time.Time) *biz.Container {
			return &biz.Container{
				Name: "worker", UUID: ctrID, PodName: podName, PodUID: podUID, Namespace: "ml",
				NodeName: nodeName, NodeUID: nodeUID, StartedAt: started,
				ContainerDevices: biz.ContainerDevices{{
					UUID: gpuUUID, Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "1g.5gb",
					MigPlacement: biz.MigPlacement{Start: 0, Size: 1}, MigUUID: migUUID,
					MigGPUInstanceID: uint32Ptr(gi), MigComputeInstanceID: uint32Ptr(0), Usedmem: 5120,
				}},
			}
		}
		setSample := func(gi uint32, val float64, sampleAt time.Time) {
			if g.instanceProfiling == nil {
				g.instanceProfiling = map[resourceview.DeviceIdentity]provider.DeviceInstanceProfiling{}
			}
			prof := g.instanceProfiling[devID]
			if prof.Instances == nil {
				prof.Instances = map[provider.InstanceActivityKey]provider.InstanceActivitySample{}
				prof.InstanceHasComputeID = map[uint32]bool{}
			}
			prof.Instances[provider.InstanceActivityKey{InstanceID: gi, ComputeID: 0, HasComputeID: true}] =
				provider.InstanceActivitySample{Value: val, SampleAt: sampleAt, Profile: "1g.5gb", InstanceID: gi, ComputeID: 0, HasComputeID: true}
			prof.InstanceHasComputeID[gi] = true
			g.instanceProfiling[devID] = prof
		}
		lbl1 := []string{nodeUID, biz.NvidiaGPUDevice, canon, "pod-1", "worker", computeBasisMigInstanceDCGM, nodeName, "ml", "mig-1"}
		lbl2 := []string{nodeUID, biz.NvidiaGPUDevice, canon, "pod-2", "worker", computeBasisMigInstanceDCGM, nodeName, "ml", "mig-2"}

		// Cycle 1 (t=0): initial run consumes sample at t=0.
		curNow = base
		podRepo.containers = []*biz.Container{makeCtr("pod-1", "mig-1", "containerd://c1", "MIG-11", 11, base.Add(-5*time.Minute))}
		setSample(11, 0.79, base)
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertTrackedGaugeValue(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, 0.79)

		// Cycle 2 (t=+30s): container restarts with new container ID and StartedAt == t0 (same instant as previous sample) -> rejected.
		curNow = base.Add(30 * time.Second)
		podRepo.containers = []*biz.Container{makeCtr("pod-1", "mig-1", "containerd://c2", "MIG-11", 11, base)}
		setSample(11, 0.79, base)
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, false)

		// Cycle 3 (t=+60s): fresh sample at +50s (> +30s transition) -> accepted.
		curNow = base.Add(60 * time.Second)
		setSample(11, 0.55, base.Add(50*time.Second))
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertTrackedGaugeValue(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, 0.55)

		// Cycle 4 (t=+90s): binding gap (MigUUID empty) clears active binding.
		curNow = base.Add(90 * time.Second)
		podRepo.containers = []*biz.Container{makeCtr("pod-1", "mig-1", "containerd://c2", "", 11, base)}
		setSample(11, 0.55, base.Add(70*time.Second))
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, false)

		// Cycle 5 (t=+120s): returning to same binding after gap must reject pre-transition sample at +70s.
		curNow = base.Add(120 * time.Second)
		podRepo.containers = []*biz.Container{makeCtr("pod-1", "mig-1", "containerd://c2", "MIG-11", 11, base)}
		setSample(11, 0.55, base.Add(70*time.Second))
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, false)

		// Cycle 6 (t=+150s): fresh sample at +130s (> +120s) recovers cleanly.
		curNow = base.Add(150 * time.Second)
		setSample(11, 0.33, base.Add(130*time.Second))
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertTrackedGaugeValue(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, 0.33)

		// Cycle 7 (t=+180s): two containers on distinct GIs claiming identical MigUUID must both be withheld.
		curNow = base.Add(180 * time.Second)
		podRepo.containers = []*biz.Container{
			makeCtr("pod-1", "mig-1", "containerd://c2", "MIG-11", 11, base),
			makeCtr("pod-2", "mig-2", "containerd://c3", "MIG-11", 12, base),
		}
		setSample(11, 0.33, base.Add(170*time.Second))
		setSample(12, 0.44, base.Add(170*time.Second))
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, false)
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lbl2, false)

		// Cycle 8 (t=+210s): conflict resolves (pod-2 removed), but sample is still from +170s -> must stay withheld.
		curNow = base.Add(210 * time.Second)
		podRepo.containers = []*biz.Container{
			makeCtr("pod-1", "mig-1", "containerd://c2", "MIG-11", 11, base),
		}
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, false)

		// Cycle 9 (t=+240s): fresh sample at +220s (> +210s recovery) -> accepted cleanly.
		curNow = base.Add(240 * time.Second)
		setSample(11, 0.22, base.Add(220*time.Second))
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertTrackedGaugeValue(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, 0.22)

		// Cycle 10..19 (+270s..+540s): running container missing binding for > TelemetryMaxSampleAge keeps refreshing
		// seen watermark, so binding recovery at +570s still rejects +530s sample from the gap and accepts +580s.
		for step := 270; step <= 540; step += 30 {
			curNow = base.Add(time.Duration(step) * time.Second)
			podRepo.containers = []*biz.Container{
				makeCtr("pod-1", "mig-1", "containerd://c2", "", 11, base),
			}
			setSample(11, 0.88, curNow.Add(-10*time.Second))
			g.beginCycle()
			if err := g.GenerateContainerMetrics(context.Background()); err != nil {
				t.Fatal(err)
			}
			assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, false)
		}
		curNow = base.Add(570 * time.Second)
		podRepo.containers = []*biz.Container{
			makeCtr("pod-1", "mig-1", "containerd://c2", "MIG-11", 11, base),
		}
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, false)

		curNow = base.Add(600 * time.Second)
		setSample(11, 0.19, base.Add(580*time.Second))
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertTrackedGaugeValue(t, g, HamiWebUIContainerComputeActivityRatio, lbl1, 0.19)

		// Cross-Pod takeover on GI 11: new Pod UID started at +615s and first observed at +630s
		// rejects +620s sample until a sample arrives strictly after +630s.
		curNow = base.Add(630 * time.Second)
		podRepo.containers = []*biz.Container{
			makeCtr("pod-new", "mig-new", "containerd://c-new", "MIG-11-reused", 11, base.Add(615*time.Second)),
		}
		setSample(11, 0.61, base.Add(620*time.Second))
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		lblNew := []string{nodeUID, biz.NvidiaGPUDevice, canon, "pod-new", "worker", computeBasisMigInstanceDCGM, nodeName, "ml", "mig-new"}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lblNew, false)

		curNow = base.Add(660 * time.Second)
		setSample(11, 0.41, base.Add(640*time.Second))
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertTrackedGaugeValue(t, g, HamiWebUIContainerComputeActivityRatio, lblNew, 0.41)

		// Establish the new CI=1 binding epoch at +690s first so subsequent checks test
		// exact timestamp boundary and WitnessComputeID independently of epoch creation.
		curNow = base.Add(690 * time.Second)
		ctrCI1 := makeCtr("pod-new", "mig-new", "containerd://c-new", "MIG-11-reused", 11, base.Add(615*time.Second))
		ctrCI1.ContainerDevices[0].MigComputeInstanceID = uint32Ptr(1)
		podRepo.containers = []*biz.Container{ctrCI1}
		setGIOnlyWitness := func(sampleAt time.Time, witnessCI uint32) {
			ciCopy := witnessCI
			g.instanceProfiling[devID] = provider.DeviceInstanceProfiling{
				Instances: map[provider.InstanceActivityKey]provider.InstanceActivitySample{
					{InstanceID: 11, HasComputeID: false}: {
						Value:            0.77,
						SampleAt:         sampleAt,
						Profile:          "1g.5gb",
						InstanceID:       11,
						HasComputeID:     false,
						WitnessComputeID: &ciCopy,
					},
				},
				InstanceHasComputeID: map[uint32]bool{11: false},
			}
		}
		setGIOnlyWitness(base.Add(680*time.Second), 1)
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lblNew, false)

		// Sample equal to binding epoch (+690s) must still be rejected (strictly-after guard).
		curNow = base.Add(720 * time.Second)
		setGIOnlyWitness(base.Add(690*time.Second), 1)
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lblNew, false)

		// Fresh sample strictly after binding epoch (+700s > +690s): witness CI=0 is rejected,
		// while flipping only witness CI to 1 accepts the exact same sample.
		setGIOnlyWitness(base.Add(700*time.Second), 0)
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertGaugeTracked(t, g, HamiWebUIContainerComputeActivityRatio, lblNew, false)

		setGIOnlyWitness(base.Add(700*time.Second), 1)
		g.beginCycle()
		if err := g.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertTrackedGaugeValue(t, g, HamiWebUIContainerComputeActivityRatio, lblNew, 0.77)
	})

	t.Run("stalled container memory query degrades cleanly and still commits eviction of missing MIG profiling gauges", func(t *testing.T) {
		at := time.Now().UTC().Truncate(time.Second)
		sampledAt := at.Add(-10 * time.Second)
		startedAt := at.Add(-5 * time.Minute)
		var hangMemory atomic.Bool
		promServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			expr := r.FormValue("query")
			if strings.Contains(expr, "hami_vgpu_memory_used_bytes") && hangMemory.Load() {
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"data":   map[string]any{"resultType": "vector", "result": []any{}},
			})
		}))
		defer promServer.Close()

		promClient, err := prom.NewClient(promServer.URL, 2*time.Second, prom.HTTPConfig{}, logger)
		if err != nil {
			t.Fatal(err)
		}
		containers := []*biz.Container{
			{
				Name: "worker", UUID: "containerd://c1", PodName: "mig-1", PodUID: "pod-t1", Namespace: "ml",
				NodeName: nodeName, NodeUID: nodeUID, StartedAt: startedAt,
				ContainerDevices: biz.ContainerDevices{{
					UUID: gpuUUID, Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "1g.5gb",
					MigPlacement: biz.MigPlacement{Start: 0, Size: 1}, MigUUID: "MIG-11",
					MigGPUInstanceID: uint32Ptr(11), MigComputeInstanceID: uint32Ptr(0), Usedmem: 5120,
				}},
			},
			{
				Name: "worker", UUID: "containerd://c2", PodName: "mig-2", PodUID: "pod-t2", Namespace: "ml",
				NodeName: nodeName, NodeUID: nodeUID, StartedAt: startedAt,
				ContainerDevices: biz.ContainerDevices{{
					UUID: gpuUUID, Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "1g.5gb",
					MigPlacement: biz.MigPlacement{Start: 1, Size: 1}, MigUUID: "MIG-12",
					MigGPUInstanceID: uint32Ptr(12), MigComputeInstanceID: uint32Ptr(0), Usedmem: 5120,
				}},
			},
		}
		g := &MetricsGenerator{
			promClient:  promClient,
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{gpuM}}, logger),
			podUsecase:  biz.NewPodUseCase(&fakePodRepo{containers: containers}, logger),
			interval:    30 * time.Second,
			timeout:     500 * time.Millisecond,
			now:         func() time.Time { return at },
			log:         log.NewHelper(logger),
			instanceProfiling: map[resourceview.DeviceIdentity]provider.DeviceInstanceProfiling{
				devID: {
					Instances: map[provider.InstanceActivityKey]provider.InstanceActivitySample{
						{InstanceID: 11, ComputeID: 0, HasComputeID: true}: {Value: 0.79, SampleAt: sampledAt, Profile: "1g.5gb", InstanceID: 11, ComputeID: 0, HasComputeID: true},
						{InstanceID: 12, ComputeID: 0, HasComputeID: true}: {Value: 0.21, SampleAt: sampledAt, Profile: "1g.5gb", InstanceID: 12, ComputeID: 0, HasComputeID: true},
					},
					InstanceHasComputeID: map[uint32]bool{11: true, 12: true},
				},
			},
		}
		resetRefreshSelfMetrics(t)
		t.Cleanup(func() { deleteTrackedTestCells(g) })

		g.runOnce(context.Background())
		lbl1 := []string{nodeUID, biz.NvidiaGPUDevice, canon, "pod-t1", "worker", computeBasisMigInstanceDCGM, nodeName, "ml", "mig-1"}
		lbl2 := []string{nodeUID, biz.NvidiaGPUDevice, canon, "pod-t2", "worker", computeBasisMigInstanceDCGM, nodeName, "ml", "mig-2"}
		m1 := map[string]string{"node_uid": nodeUID, "provider": biz.NvidiaGPUDevice, "device_id": canon, "pod_uid": "pod-t1", "container_name": "worker", "basis": computeBasisMigInstanceDCGM, "node": nodeName, "namespace_name": "ml", "pod_name": "mig-1"}
		m2 := map[string]string{"node_uid": nodeUID, "provider": biz.NvidiaGPUDevice, "device_id": canon, "pod_uid": "pod-t2", "container_name": "worker", "basis": computeBasisMigInstanceDCGM, "node": nodeName, "namespace_name": "ml", "pod_name": "mig-2"}
		assertGaugeLabelsPresent(t, HamiWebUIContainerComputeActivityRatio, m1, true)
		assertGaugeLabelsPresent(t, HamiWebUIContainerComputeActivityRatio, m2, true)
		if got := testutil.ToFloat64(HamiWebUIContainerComputeActivityRatio.WithLabelValues(lbl1...)); math.Abs(got-0.79) > 1e-6 {
			t.Fatalf("pod-t1 committed activity = %v, want 0.79", got)
		}
		if got := testutil.ToFloat64(HamiWebUIContainerComputeActivityRatio.WithLabelValues(lbl2...)); math.Abs(got-0.21) > 1e-6 {
			t.Fatalf("pod-t2 committed activity = %v, want 0.21", got)
		}

		// Profiling disappears and memory queries stall past s.timeout: cycle must degrade (refresh_success=0)
		// while still committing eviction of the stale MIG activity gauges.
		g.observationsMu.Lock()
		g.instanceProfiling = map[resourceview.DeviceIdentity]provider.DeviceInstanceProfiling{}
		g.observationsMu.Unlock()
		hangMemory.Store(true)
		at = at.Add(30 * time.Second)

		g.runOnce(context.Background())
		assertGaugeLabelsPresent(t, HamiWebUIContainerComputeActivityRatio, m1, false)
		assertGaugeLabelsPresent(t, HamiWebUIContainerComputeActivityRatio, m2, false)
		if got := testutil.ToFloat64(HamiWebUIMetricsRefreshSuccess); got != 0 {
			t.Fatalf("refresh success after memory query timeout = %v, want 0", got)
		}
	})
}
