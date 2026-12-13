package exporter

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"vgpu/internal/biz"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/hygon"
	"vgpu/internal/provider/util"
	"vgpu/internal/resourceview"
)

func TestHCUPhysicalTelemetryUsesExporterNamesAndByteUnits(t *testing.T) {
	device := &biz.DeviceInfo{
		Id: "serial-01", AliasId: "HCU-serial-01", Type: "HCU-K100_AI",
		Provider: biz.HygonHCUDevice, NodeName: "hcu-node", Devmem: 65536, Devcore: 100, Count: 4,
	}
	generator := newDeviceMetricsTestGenerator(device, map[string]*testInstantResponse{
		`hcu_power_usage{device_id="serial-01"}`:      {Data: []*testSample{{Metric: map[string]string{"minor_number": "3"}, Value: 150}}},
		`avg(hcu_temp{device_id="serial-01"})`:        instantValue(48),
		`avg(hcu_temp_mem{device_id="serial-01"})`:    instantValue(51),
		`avg(hcu_power_usage{device_id="serial-01"})`: instantValue(150),
	})
	usedMB, totalMB, utilPct := float64(8192), float64(65536), float64(35)
	seedTestObservation(generator, time.Now(), biz.HygonHCUDevice, device.NodeName, device.AliasId, &usedMB, &totalMB, &utilPct)
	t.Cleanup(func() { deleteTrackedTestCells(generator) })
	if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
		t.Fatal(err)
	}
	labels := []string{device.NodeName, "HCU", device.Type, device.Id, "", "hcu-3"}
	for gauge, want := range map[*prometheus.GaugeVec]float64{
		HamiVgpuCount: 4, HamiVmemorySize: 65536, HamiMemorySize: 65536,
		HamiMemoryUsed: 8192, HamiMemoryUtil: 12.5, HamiCoreUtil: 35,
		HamiDeviceTemperature: 48, HamiDeviceMemoryTemperature: 51, HamiDevicePower: 150,
	} {
		assertTrackedGaugeValue(t, generator, gauge, labels, want)
	}
}

func TestHCUContainerTelemetryJoinsRegisteredSerialAndKeepsMissingUsageAbsent(t *testing.T) {
	logger := log.NewStdLogger(io.Discard)
	for _, tt := range []struct {
		name            string
		present         bool
		busy            float32
		used            float32
		annotationCores int
		wantCores       float64
		memoryMiB       int
		wantMemoryUtil  float64
	}{
		{name: "busy virtual allocation", present: true, busy: 80, used: 2 * 1024 * 1024 * 1024, annotationCores: 25, wantCores: 25, memoryMiB: 8192, wantMemoryUtil: 25},
		{name: "idle virtual allocation", present: true, annotationCores: 25, wantCores: 25, memoryMiB: 8192},
		{name: "missing workload telemetry", annotationCores: 25, wantCores: 25, memoryMiB: 8192},
		{name: "exclusive whole-card allocation", present: true, busy: 80, used: 2 * 1024 * 1024 * 1024, annotationCores: 100, wantCores: 100, memoryMiB: 65536, wantMemoryUtil: 3.1},
		// The plugin neither creates a vHCU nor marks the card for this shape,
		// so the exporter never labels it; raw zero cores are preserved honestly.
		{name: "zero-core full-memory allocation without attribution", annotationCores: 0, wantCores: 0, memoryMiB: 65536},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "hcu-node", Annotations: map[string]string{
				"hami.io/node-hcu-register": "HCU-serial-01,4,65536,100,HCU-K100_AI,0,true,3,hami:",
			}}}
			registered, err := hygon.NewHCU(log.NewHelper(logger), "").FetchDevices(node)
			if err != nil || len(registered) != 1 {
				t.Fatalf("HCU registration = %v, %v", registered, err)
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "train", Namespace: "research", UID: "pod-uid", Annotations: map[string]string{
					"hami.io/hcu-devices-allocated": fmt.Sprintf("HCU-serial-01,HCU,%d,%d:;", tt.memoryMiB, tt.annotationCores),
				}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}},
			}
			allocated, failures := util.DecodePodDevices(pod, log.NewHelper(logger))
			if len(failures) != 0 || len(allocated["HCU"]) != 1 || len(allocated["HCU"][0]) != 1 {
				t.Fatalf("HCU allocation = %v, %v", allocated, failures)
			}
			allocation := allocated["HCU"][0][0]
			device := registered[0]
			responses := map[string]*testInstantResponse{}
			const workload = `device_id="serial-01",node="hcu-node",hcu_pod_namespace="research",hcu_pod_name="train"`
			computeQuery := fmt.Sprintf(`(avg(avg_over_time(vhcu_utilizationrate{%[1]s,container="worker"}[1m])))`+
				` or (avg(avg_over_time(vhcu_utilizationrate{%[1]s,exported_container="worker"}[1m])))`+
				` or (avg(avg_over_time(hcu_utilizationrate{%[1]s,container="worker"}[1m])))`+
				` or (avg(avg_over_time(hcu_utilizationrate{%[1]s,exported_container="worker"}[1m])))`, workload)
			memoryQuery := fmt.Sprintf(`(avg(vhcu_usedmemory_bytes{%[1]s,container="worker"}))`+
				` or (avg(vhcu_usedmemory_bytes{%[1]s,exported_container="worker"}))`+
				` or (avg(hcu_usedmemory_bytes{%[1]s,container="worker"}))`+
				` or (avg(hcu_usedmemory_bytes{%[1]s,exported_container="worker"}))`, workload)
			if tt.present {
				responses[computeQuery] = instantValue(tt.busy)
				responses[memoryQuery] = instantValue(tt.used)
			}
			querier := &fakeInstantQuerier{responsesByQuery: responses}
			generator := &MetricsGenerator{
				nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{{
					Id: device.ID, AliasId: device.AliasId, Type: device.Type, Provider: "HCU", NodeName: node.Name,
				}}}, logger),
				podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
					Name: "worker", PodName: pod.Name, PodUID: string(pod.UID), Namespace: pod.Namespace,
					ContainerDevices: biz.ContainerDevices{{UUID: allocation.UUID, Type: allocation.Type, Usedmem: allocation.Usedmem, Usedcores: allocation.Usedcores}},
				}}}, logger),
				promQuerier: querier,
				log:         log.NewHelper(logger),
			}
			t.Cleanup(func() { deleteTrackedTestCells(generator) })
			if err := generator.GenerateContainerMetrics(context.Background()); err != nil {
				t.Fatal(err)
			}
			labels := []string{node.Name, "HCU", device.Type, device.ID, pod.Name, "worker", pod.Namespace}
			allocationLabels := append(append([]string{}, labels...), "worker:pod-uid")
			assertTrackedGaugeValue(t, generator, HamiContainerVgpuAllocated, allocationLabels, 1)
			assertTrackedGaugeValue(t, generator, HamiContainerVcoreAllocated, allocationLabels, tt.wantCores)
			assertTrackedGaugeValue(t, generator, HamiContainerVmemoryAllocated, allocationLabels, float64(tt.memoryMiB))
			for gauge, want := range map[*prometheus.GaugeVec]float64{
				HamiContainerCoreUtil:   float64(tt.busy),
				HamiContainerMemoryUsed: float64(tt.used) / 1024 / 1024,
				HamiContainerMemoryUtil: tt.wantMemoryUtil,
			} {
				assertGaugeTracked(t, generator, gauge, labels, tt.present)
				if tt.present {
					assertTrackedGaugeValue(t, generator, gauge, labels, want)
				}
			}
			// HCU virtual-device busy percent must never fabricate physical-card share in core_used.
			assertGaugeTracked(t, generator, HamiContainerCoreUsed, labels, false)
			canonicalID := containerCanonicalDeviceID("HCU", node.Name, device.ID)
			actLabels := []string{"", "HCU", canonicalID, string(pod.UID), "worker", computeBasisVirtualDeviceBusy, node.Name, pod.Namespace, pod.Name}
			assertGaugeTracked(t, generator, HamiWebUIContainerComputeActivityRatio, actLabels, tt.present)
			if tt.present {
				assertTrackedGaugeValue(t, generator, HamiWebUIContainerComputeActivityRatio, actLabels, float64(tt.busy)/100)
			}
			quotaLabels := []string{"", "HCU", canonicalID, string(pod.UID), "worker", node.Name, pod.Namespace, pod.Name}
			assertGaugeTracked(t, generator, HamiWebUIContainerComputeQuotaRatio, quotaLabels, false)
			if len(querier.queries) != 2 || querier.queries[0] != computeQuery || querier.queries[1] != memoryQuery {
				t.Fatalf("queries must use only exporter workload identities, without physical-card fallback queries: %v", querier.queries)
			}
		})
	}
}

func TestHCUConfiguredDCUPrefixJoinsPhysicalObservationAndContainerAllocation(t *testing.T) {
	logger := log.NewStdLogger(io.Discard)
	parsed, err := devicecatalog.Parse([]byte("hygon:\n  resourcePrefix: dcu\n"))
	if err != nil {
		t.Fatal(err)
	}
	snap := &devicecatalog.Snapshot{}
	snap.LoadParsed(parsed)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "hcu-node",
		UID:    "node-uid-1",
		Labels: map[string]string{"hcu": "on"},
		Annotations: map[string]string{
			hygon.RegisterAnnos: "DCU-serial-01,4,65536,100,DCU-K100_AI,0,true,3,hami-core:",
		},
	}}
	sel := hygon.ParseSelectors("hcu=on", "dcu=on")
	registered, err := hygon.NewHCUWithConfig(log.NewHelper(logger), "hcu=on", sel.DCU, devicecatalog.Static{Current: snap}).FetchDevices(node)
	if err != nil || len(registered) != 1 {
		t.Fatalf("FetchDevices() = (%+v, %v)", registered, err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "train",
			Namespace: "research",
			UID:       "pod-uid-dcu",
			Annotations: map[string]string{
				util.AssignedNodeAnnotations:    node.Name,
				"hami.io/dcu-devices-allocated": "DCU-serial-01,HCU,8192,25:;",
			},
		},
		Spec: corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{Name: "worker"}}},
	}
	kind, slots, err := hygon.DecodePodAllocation(pod, node, snap, sel)
	if err != nil || kind != biz.HygonHCUDevice || len(slots) != 1 || len(slots[0]) != 1 {
		t.Fatalf("DecodePodAllocation() = (%q, %+v, %v)", kind, slots, err)
	}
	dev := registered[0]
	bizDev := &biz.DeviceInfo{
		Id: dev.ID, AliasId: dev.AliasId, RegistrationID: dev.RegistrationID,
		Type: dev.Type, Provider: biz.HygonHCUDevice, NodeName: node.Name, NodeUid: string(node.UID),
		Devmem: dev.Devmem, Devcore: dev.Devcore, Count: dev.Count,
	}

	// Physical observation lookup joins via canonical AliasId (HCU-serial-01).
	generator := newDeviceMetricsTestGenerator(bizDev, map[string]*testInstantResponse{
		`hcu_power_usage{device_id="serial-01"}`:      {Data: []*testSample{{Metric: map[string]string{"minor_number": "3"}, Value: 150}}},
		`avg(hcu_temp{device_id="serial-01"})`:        instantValue(48),
		`avg(hcu_temp_mem{device_id="serial-01"})`:    instantValue(51),
		`avg(hcu_power_usage{device_id="serial-01"})`: instantValue(150),
	})
	usedMB, totalMB, utilPct := float64(8192), float64(65536), float64(35)
	seedTestObservation(generator, time.Now(), biz.HygonHCUDevice, node.Name, "HCU-serial-01", &usedMB, &totalMB, &utilPct)
	baseID := resourceview.DeviceIdentity{Provider: biz.HygonHCUDevice, Node: node.Name, DeviceID: "HCU-serial-01"}
	uidID := resourceview.DeviceIdentity{Provider: biz.HygonHCUDevice, Node: node.Name, NodeUID: types.UID(node.UID), DeviceID: "HCU-serial-01"}
	generator.observations[uidID] = generator.observations[baseID]
	delete(generator.observations, baseID)
	t.Cleanup(func() { deleteTrackedTestCells(generator) })
	if err := generator.GenerateDeviceMetrics(context.Background()); err != nil {
		t.Fatal(err)
	}
	devLabels := []string{node.Name, "HCU", dev.Type, "serial-01", "", "hcu-3"}
	assertTrackedGaugeValue(t, generator, HamiMemoryUsed, devLabels, 8192)
	assertTrackedGaugeValue(t, generator, HamiDeviceTemperature, devLabels, 48)

	// Container allocation joins via both canonical HCU-serial-01 and raw DCU-serial-01.
	for _, allocUUID := range []string{slots[0][0].UUID, "DCU-serial-01"} {
		ctrGen := &MetricsGenerator{
			nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{bizDev}}, logger),
			podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
				Name: "worker", PodName: pod.Name, PodUID: string(pod.UID), Namespace: pod.Namespace,
				NodeName: node.Name, NodeUID: string(node.UID),
				ContainerDevices: biz.ContainerDevices{{UUID: allocUUID, Type: "HCU", Vendor: biz.HygonHCUDevice, Usedmem: 8192, Usedcores: 25}},
			}}}, logger),
			promQuerier: &fakeInstantQuerier{responsesByQuery: map[string]*testInstantResponse{}},
			log:         log.NewHelper(logger),
		}
		t.Cleanup(func() { deleteTrackedTestCells(ctrGen) })
		if err := ctrGen.GenerateContainerMetrics(context.Background()); err != nil {
			t.Fatal(err)
		}
		allocLabels := []string{node.Name, "HCU", dev.Type, "serial-01", pod.Name, "worker", pod.Namespace, "worker:pod-uid-dcu"}
		assertTrackedGaugeValue(t, ctrGen, HamiContainerVmemoryAllocated, allocLabels, 8192)
		assertTrackedGaugeValue(t, ctrGen, HamiContainerVcoreAllocated, allocLabels, 25)
	}
}
