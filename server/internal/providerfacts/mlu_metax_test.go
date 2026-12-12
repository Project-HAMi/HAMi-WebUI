package providerfacts

import (
	"io"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider"
	"vgpu/internal/provider/metax"
	"vgpu/internal/provider/mlu"
	"vgpu/internal/provider/registry"
	"vgpu/internal/resourceview"
)

func TestMLUPureK8sInventoryBindingAndAntiExamples(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	logger := log.NewHelper(log.NewStdLogger(io.Discard))
	selectors := map[string]labels.Selector{mlu.CambriconMLUDevice: labels.Everything()}

	makeNode := func(cap corev1.ResourceList) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "mlu-node", UID: "mlu-uid-1"},
			Status:     corev1.NodeStatus{Capacity: cap, Allocatable: cap},
		}
	}

	// 1. Configured default keys with Pod allocation binding -> complete device and allocation coverage.
	cat := &devicecatalog.Snapshot{
		State: devicecatalog.StateLoaded,
		Cambricon: &devicecatalog.CambriconConfig{
			ResourceCountName:  "cambricon.com/vmlu",
			ResourceCoreName:   "cambricon.com/mlu.smlu.vcore",
			ResourceMemoryName: "cambricon.com/mlu.smlu.vmemory",
		},
	}
	node := makeNode(corev1.ResourceList{
		"cambricon.com/mlu.smlu.vcore":   resource.MustParse("200"),
		"cambricon.com/mlu.smlu.vmemory": resource.MustParse("192"),
		"cambricon.com/real-mlu-counts":  resource.MustParse("2"),
	})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mlu-job", Namespace: "ai", UID: "pod-mlu-1", ResourceVersion: "1",
			Annotations: map[string]string{
				provider.AssignedNodeAnnotation:           "mlu-node",
				"hami.io/cambricon-mlu-devices-allocated": "mlu-node-cambricon-mlu-0,MLU,4096,30:;",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "mlu-node",
			Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						"cambricon.com/vmlu":             resource.MustParse("1"),
						"cambricon.com/mlu.smlu.vcore":   resource.MustParse("30"),
						"cambricon.com/mlu.smlu.vmemory": resource.MustParse("16"),
					},
				},
			}},
		},
	}
	res := mlu.NewAllocationDialect().ExtractPodAllocations(provider.PodAllocationContext{
		Pod: pod, Node: node, Catalog: cat, ContainerNames: []string{"worker"}, Logger: logger,
	})
	facts, err := podfacts.Extract(pod, podfacts.Evidence{
		Allocations: res.Allocations,
	}, podfacts.Options{ResourceNames: mlu.NewAllocationDialect().CatalogResourceNames(cat), Catalog: cat})
	if err != nil {
		t.Fatalf("podfacts.Extract(MLU) error = %v", err)
	}
	pods := podfacts.Inventory{
		Entries:  []podfacts.Entry{{Facts: facts, Occupancies: podfacts.EffectiveOccupancies(facts)}},
		Coverage: completeTestCoverage("pod", "shared_pod_informer", 1),
	}

	snap := Build([]*corev1.Node{node}, cat, pods, selectors, logger, now, completeTestCoverage("node", "shared_node_informer", 1), registry.DefaultInventoryDialects())
	if !snap.DeviceCoverage.Complete || len(snap.Devices) != 2 {
		t.Fatalf("MLU configured snapshot = (%d devices, complete=%t), want (2, true)", len(snap.Devices), snap.DeviceCoverage.Complete)
	}
	d0, d1 := snap.Devices[0], snap.Devices[1]
	if d0.Identity.DeviceID != "mlu-node-cambricon-mlu-0" || d1.Identity.DeviceID != "mlu-node-cambricon-mlu-1" {
		t.Fatalf("unexpected MLU IDs: %q, %q", d0.Identity.DeviceID, d1.Identity.DeviceID)
	}
	if d0.UUID != nil || d0.Healthy != nil || d0.Model != "" {
		t.Fatalf("K8s-only MLU must leave UUID/Healthy/Model unknown before telemetry: %+v", d0)
	}
	if slots, ok := d0.SlotsCapacity.KnownValue(); !ok || slots != 100 {
		t.Fatalf("MLU SlotsCapacity = (%v, %t), want (100, true)", slots, ok)
	}
	if memCap, ok := d0.MemoryCapacityBytes.KnownValue(); !ok || memCap != 24576*1024*1024 {
		t.Fatalf("MLU MemoryCapacityBytes = (%v, %t), want 24 GiB", memCap, ok)
	}
	if _, physKnown := d0.MemoryPhysicalBytes.KnownValue(); physKnown {
		t.Fatal("MLU MemoryPhysicalBytes must stay separate from schedulable MemoryCapacityBytes")
	}
	if !d0.AllocationCoverage.Complete || len(d0.EffectiveOccupancies) != 1 || !d1.AllocationCoverage.Complete || len(d1.EffectiveOccupancies) != 0 {
		t.Fatalf("MLU occupancy binding unexpected: d0=(complete=%t occ=%d) d1=(complete=%t occ=%d)",
			d0.AllocationCoverage.Complete, len(d0.EffectiveOccupancies), d1.AllocationCoverage.Complete, len(d1.EffectiveOccupancies))
	}

	// 2. Anti-examples: remainder 150, half-pair, equal-value multi-pair, real-mlu-counts conflict.
	for _, tc := range []struct {
		name string
		cap  corev1.ResourceList
	}{
		{"vcore remainder 150", corev1.ResourceList{
			"cambricon.com/mlu.smlu.vcore":   resource.MustParse("150"),
			"cambricon.com/mlu.smlu.vmemory": resource.MustParse("96"),
		}},
		{"half pair vcore only", corev1.ResourceList{
			"cambricon.com/mlu.smlu.vcore": resource.MustParse("200"),
		}},
		{"two equal complete pairs without config", corev1.ResourceList{
			"cambricon.com/mlu.smlu.vcore":      resource.MustParse("200"),
			"cambricon.com/mlu.smlu.vmemory":    resource.MustParse("192"),
			"cambricon.com/mlu370.smlu.vcore":   resource.MustParse("200"),
			"cambricon.com/mlu370.smlu.vmemory": resource.MustParse("192"),
		}},
		{"real-mlu-counts conflict", corev1.ResourceList{
			"cambricon.com/mlu.smlu.vcore":   resource.MustParse("200"),
			"cambricon.com/mlu.smlu.vmemory": resource.MustParse("192"),
			"cambricon.com/real-mlu-counts":  resource.MustParse("4"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := makeNode(tc.cap)
			s := Build([]*corev1.Node{n}, nil, podfacts.Inventory{}, selectors, logger, now, completeTestCoverage("node", "shared_node_informer", 1), registry.DefaultInventoryDialects())
			if len(s.Devices) != 0 || s.DeviceCoverage.Complete {
				t.Fatalf("%s: got (%d devices, complete=%t), want (0, false)", tc.name, len(s.Devices), s.DeviceCoverage.Complete)
			}
			groups := resourceview.GroupPhysicalDevices(s)
			if len(groups.AcceleratorNodes) != 1 {
				t.Fatalf("%s: node must remain in AcceleratorNodes, got %d", tc.name, len(groups.AcceleratorNodes))
			}
		})
	}

	// 3. Non-exact per-card memory keeps cards but leaves MemoryCapacityBytes unknown.
	hetero := makeNode(corev1.ResourceList{
		"cambricon.com/mlu370.smlu.vcore":   resource.MustParse("300"),
		"cambricon.com/mlu370.smlu.vmemory": resource.MustParse("100"),
	})
	hs := Build([]*corev1.Node{hetero}, nil, podfacts.Inventory{}, selectors, logger, now, completeTestCoverage("node", "shared_node_informer", 1), registry.DefaultInventoryDialects())
	if len(hs.Devices) != 3 {
		t.Fatalf("non-exact memory MLU devices = %d, want 3", len(hs.Devices))
	}
	if _, ok := hs.Devices[0].MemoryCapacityBytes.KnownValue(); ok {
		t.Fatal("non-exact per-card memory division must stay unknown")
	}
}

func TestNativeMetaXInventoryPlaceholderIsolationAndSGPUCoexistence(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	logger := log.NewHelper(log.NewStdLogger(io.Discard))
	selectors := map[string]labels.Selector{"Metax": labels.Everything()}

	cat := &devicecatalog.Snapshot{
		State: devicecatalog.StateLoaded,
		ResourceNames: map[string]devicecatalog.DeviceResourceNames{
			metax.MetaxGPUDevice:  {Count: metax.MeteaxDevice},
			metax.MetaxSGPUDevice: {Count: metax.MeteaxSDevice, Memory: "metax-tech.com/vmemory", Compute: "metax-tech.com/vcore"},
		},
	}

	// 1. Pure native MetaX node with Pod holding 1 whole card (HAMi writes 65536 MiB placeholder).
	nativeNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "mx-node", UID: "mx-uid-1"},
		Status: corev1.NodeStatus{
			Capacity:    corev1.ResourceList{corev1.ResourceName(metax.MeteaxDevice): resource.MustParse("2")},
			Allocatable: corev1.ResourceList{corev1.ResourceName(metax.MeteaxDevice): resource.MustParse("2")},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mx-worker", Namespace: "ai", UID: "pod-mx-1", ResourceVersion: "1",
			Annotations: map[string]string{
				provider.AssignedNodeAnnotation:       "mx-node",
				"hami.io/metax-gpu-devices-allocated": "mx-node-metax-0,Metax-GPU,65536,100:;",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "mx-node",
			Containers: []corev1.Container{{
				Name: "train",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceName(metax.MeteaxDevice): resource.MustParse("1")},
				},
			}},
		},
	}
	allocRes := metax.NewAllocationDialect().ExtractPodAllocations(provider.PodAllocationContext{
		Pod: pod, Node: nativeNode, Catalog: cat, ContainerNames: []string{"train"}, Logger: logger,
	})
	facts, err := podfacts.Extract(pod, podfacts.Evidence{
		Allocations: allocRes.Allocations,
	}, podfacts.Options{ResourceNames: metax.NewAllocationDialect().CatalogResourceNames(cat), Catalog: cat})
	if err != nil {
		t.Fatalf("podfacts.Extract(MetaX) error = %v", err)
	}
	pods := podfacts.Inventory{
		Entries:  []podfacts.Entry{{Facts: facts, Occupancies: podfacts.EffectiveOccupancies(facts)}},
		Coverage: completeTestCoverage("pod", "shared_pod_informer", 1),
	}

	snap := Build([]*corev1.Node{nativeNode}, cat, pods, selectors, logger, now, completeTestCoverage("node", "shared_node_informer", 1), registry.DefaultInventoryDialects())
	if !snap.DeviceCoverage.Complete || len(snap.Devices) != 2 {
		t.Fatalf("native MetaX snapshot = (%d devices, complete=%t), want (2, true)", len(snap.Devices), snap.DeviceCoverage.Complete)
	}
	d0 := snap.Devices[0]
	if _, ok := d0.MemoryCapacityBytes.KnownValue(); ok {
		t.Fatal("native MetaX MemoryCapacityBytes must stay unknown instead of 65536 MiB placeholder")
	}
	if !d0.AllocationCoverage.Complete || len(d0.EffectiveOccupancies) != 1 {
		t.Fatalf("native MetaX occupancy binding = (complete=%t, occ=%d), want (true, 1)", d0.AllocationCoverage.Complete, len(d0.EffectiveOccupancies))
	}
	if _, ok := d0.EffectiveOccupancies[0].MemoryAllocatedBytes.KnownValue(); ok {
		t.Fatal("native MetaX Pod allocation must isolate HAMi 65536 MiB placeholder from MemoryAllocatedBytes")
	}
	if comp, ok := d0.EffectiveOccupancies[0].ComputeAllocatedShare.KnownValue(); !ok || comp != 1 {
		t.Fatalf("native MetaX ComputeAllocatedShare = (%v, %t), want (1, true)", comp, ok)
	}

	// 2. Coexistence of native count + sGPU annotation on same node:
	//    without proven common UUID -> no double-counting, marked incomplete;
	//    with proven common UUID via observations -> merged into 1 PhysicalGroup preferring sGPU.
	mixedNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mx-mixed", UID: "mx-mixed-uid",
			Annotations: map[string]string{
				metax.MetaxSDeviceAnno: `[{"uuid":"GPU-MX-A","model":"C500","totalDevCount":4,"totalVRam":65536,"totalCompute":100,"healthy":true}]`,
			},
		},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceName(metax.MeteaxDevice):  resource.MustParse("1"),
				corev1.ResourceName(metax.MeteaxSDevice): resource.MustParse("4"),
			},
		},
	}
	mixedSnap := Build([]*corev1.Node{mixedNode}, cat, podfacts.Inventory{}, selectors, logger, now, completeTestCoverage("node", "shared_node_informer", 1), registry.DefaultInventoryDialects())
	withoutUUID := resourceview.GroupPhysicalDevices(mixedSnap)
	if len(withoutUUID.Groups) != 1 || !withoutUUID.UnresolvedOnNode[types.UID("mx-mixed-uid")] || !withoutUUID.IncompleteDevices {
		t.Fatalf("unmerged native+sGPU coexistence = (groups=%d, unresolved=%t, incomplete=%t), want (1, true, true)",
			len(withoutUUID.Groups), withoutUUID.UnresolvedOnNode[types.UID("mx-mixed-uid")], withoutUUID.IncompleteDevices)
	}

	nativeIdentity := resourceview.DeviceIdentity{Provider: "Metax", Node: "mx-mixed", NodeUID: "mx-mixed-uid", DeviceID: "mx-mixed-metax-0"}
	withObs := resourceview.ApplyObservations(mixedSnap, resourceview.DeviceObservations{
		nativeIdentity: {
			ObservedUUID: "GPU-MX-A",
			UUIDState:    &viewv1.FieldState{State: resourceview.Known, Source: "mx_exporter", Scope: "device", ObservedAt: timestamppb.New(now)},
		},
	})
	withUUID := resourceview.GroupPhysicalDevices(withObs)
	if len(withUUID.Groups) != 1 || len(withUUID.Groups[0].Members) != 2 || withUUID.UnresolvedOnNode[types.UID("mx-mixed-uid")] || withUUID.IncompleteDevices {
		t.Fatalf("UUID-matched native+sGPU coexistence = (groups=%d, members=%d, unresolved=%t, incomplete=%t), want (1, 2, false, false)",
			len(withUUID.Groups), len(withUUID.Groups[0].Members), withUUID.UnresolvedOnNode[types.UID("mx-mixed-uid")], withUUID.IncompleteDevices)
	}
	if withUUID.Groups[0].Members[0].Identity.DeviceID != "GPU-MX-A" {
		t.Fatalf("merged group primary member = %q, want sGPU GPU-MX-A", withUUID.Groups[0].Members[0].Identity.DeviceID)
	}
}
