package mlu

import (
	"fmt"
	"testing"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/util"
)

// Fixtures follow HAMi v2.11.0 pkg/device/cambricon with the plugin's min-dsmlu-unit=256:
// a card publishes 100 vcore and cardMiB/256 vmemory, and PatchAnnotations writes Usedmem/256.
func hamiNode(name string, cards, cardMiB int64) *corev1.Node {
	return smluNode(name, "cambricon.com/mlu", cards, cardMiB)
}

func smluNode(name, resourceName string, cards, cardMiB int64) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: "mlu-node-uid"},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
			corev1.ResourceName(resourceName + ".smlu.vcore"):   *resource.NewQuantity(cards*100, resource.DecimalSI),
			corev1.ResourceName(resourceName + ".smlu.vmemory"): *resource.NewQuantity(cards*cardMiB/256, resource.DecimalSI),
		}},
	}
}

func TestCambriconCapacityFollowsPluginResourceNames(t *testing.T) {
	const nodeName = "mlu-node"
	withCapacity := func(node *corev1.Node, extra corev1.ResourceList) *corev1.Node {
		for name, quantity := range extra {
			node.Status.Capacity[name] = quantity
		}
		return node
	}
	for _, tc := range []struct {
		name    string
		node    *corev1.Node
		catalog *devicecatalog.Snapshot
		want    int
		wantErr bool
	}{
		{name: "plugin default", node: smluNode(nodeName, "cambricon.com/mlu", 2, 24576), want: 2},
		{name: "device type on MLU370", node: smluNode(nodeName, "cambricon.com/mlu370", 2, 24576), want: 2},
		{name: "device type on MLU590", node: smluNode(nodeName, "cambricon.com/mlu590", 2, 24576), want: 2},
		{name: "device type on MLU270-X5K", node: smluNode(nodeName, "cambricon.com/mlu270-x5k", 2, 24576), want: 2},
		{
			name: "matching real-mlu-counts and unrelated keys are accepted",
			node: withCapacity(smluNode(nodeName, "cambricon.com/mlu", 2, 24576), corev1.ResourceList{
				"cambricon.com/mlu":             *resource.NewQuantity(2, resource.DecimalSI),
				"cambricon.com/real-mlu-counts": *resource.NewQuantity(2, resource.DecimalSI),
				"example.com/mlu.smlu.vcore":    *resource.NewQuantity(800, resource.DecimalSI),
				"example.com/mlu.smlu.vmemory":  *resource.NewQuantity(768, resource.DecimalSI),
			}),
			want: 2,
		},
		{
			name: "stale name left at zero",
			node: withCapacity(smluNode(nodeName, "cambricon.com/mlu", 2, 24576), corev1.ResourceList{
				"cambricon.com/mlu370.smlu.vcore":   *resource.NewQuantity(0, resource.DecimalSI),
				"cambricon.com/mlu370.smlu.vmemory": *resource.NewQuantity(0, resource.DecimalSI),
			}),
			want: 2,
		},
		{
			name: "configured catalog selects exact custom domain keys",
			node: smluNode(nodeName, "example.com/custom-mlu", 2, 24576),
			catalog: &devicecatalog.Snapshot{
				State: devicecatalog.StateLoaded,
				Cambricon: &devicecatalog.CambriconConfig{
					ResourceCountName:  "example.com/vmlu",
					ResourceCoreName:   "example.com/custom-mlu.smlu.vcore",
					ResourceMemoryName: "example.com/custom-mlu.smlu.vmemory",
				},
			},
			want: 2,
		},
		{
			name: "configured catalog selects active pair during rename",
			node: withCapacity(smluNode(nodeName, "cambricon.com/mlu", 2, 24576), corev1.ResourceList{
				"cambricon.com/mlu370.smlu.vcore": *resource.NewQuantity(200, resource.DecimalSI),
			}),
			catalog: &devicecatalog.Snapshot{
				State: devicecatalog.StateLoaded,
				Cambricon: &devicecatalog.CambriconConfig{
					ResourceCountName:  "cambricon.com/vmlu",
					ResourceCoreName:   "cambricon.com/mlu.smlu.vcore",
					ResourceMemoryName: "cambricon.com/mlu.smlu.vmemory",
				},
			},
			want: 2,
		},
		{
			name: "real-mlu-counts conflict rejected",
			node: withCapacity(smluNode(nodeName, "cambricon.com/mlu", 2, 24576), corev1.ResourceList{
				"cambricon.com/real-mlu-counts": *resource.NewQuantity(8, resource.DecimalSI),
			}),
			wantErr: true,
		},
		{
			name: "vcore remainder 150 rejected",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: nodeName, UID: "mlu-node-uid"},
				Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
					"cambricon.com/mlu.smlu.vcore":   *resource.NewQuantity(150, resource.DecimalSI),
					"cambricon.com/mlu.smlu.vmemory": *resource.NewQuantity(96, resource.DecimalSI),
				}},
			},
			wantErr: true,
		},
		{
			name: "unconfigured rename with half-registered second pair rejected",
			node: withCapacity(smluNode(nodeName, "cambricon.com/mlu370", 2, 24576), corev1.ResourceList{
				"cambricon.com/mlu.smlu.vcore": *resource.NewQuantity(200, resource.DecimalSI),
			}),
			wantErr: true,
		},
		{
			name: "unconfigured rename with two equal complete pairs rejected",
			node: withCapacity(smluNode(nodeName, "cambricon.com/mlu", 2, 24576), corev1.ResourceList{
				"cambricon.com/mlu370.smlu.vcore":   *resource.NewQuantity(200, resource.DecimalSI),
				"cambricon.com/mlu370.smlu.vmemory": *resource.NewQuantity(192, resource.DecimalSI),
			}),
			wantErr: true,
		},
		{
			name: "plain whole-card cambricon resource does not apply SMLU formula",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: nodeName, UID: "mlu-node-uid"},
				Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
					"cambricon.com/mlu": *resource.NewQuantity(4, resource.DecimalSI),
				}},
			},
			want: 0,
		},
		{name: "no sMLU resources", node: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var src devicecatalog.Source
			if tc.catalog != nil {
				src = devicecatalog.Static{Current: tc.catalog}
			}
			provider := NewCambricon("", src)
			devices, err := provider.FetchDevices(tc.node)
			if tc.wantErr {
				if err == nil || len(devices) != 0 {
					t.Fatalf("FetchDevices() = (%d devices, %v), want error", len(devices), err)
				}
				return
			}
			if err != nil || len(devices) != tc.want {
				t.Fatalf("FetchDevices() = (%d devices, %v), want %d", len(devices), err, tc.want)
			}
			for i, device := range devices {
				wantID := fmt.Sprintf("%s-cambricon-mlu-%d", nodeName, i)
				if device.ID != wantID || device.AliasId != wantID {
					t.Fatalf("card %d ID/AliasId = (%q, %q), want %q", i, device.ID, device.AliasId, wantID)
				}
				if device.Count != 100 || device.Devcore != 100 || device.Devmem != 24576 {
					t.Fatalf("card %d capacity = (count=%d, core=%d, mem=%d), want (100, 100, 24576)", device.Index, device.Count, device.Devcore, device.Devmem)
				}
			}
		})
	}
}

func TestCambriconConflictingCapacityIsNotGuessed(t *testing.T) {
	const nodeName = "mlu-node"
	node := smluNode(nodeName, "cambricon.com/mlu", 2, 24576)
	node.Status.Capacity["cambricon.com/mlu370.smlu.vcore"] = *resource.NewQuantity(100, resource.DecimalSI)
	node.Status.Capacity["cambricon.com/mlu370.smlu.vmemory"] = *resource.NewQuantity(96, resource.DecimalSI)

	provider := NewCambricon("", nil)
	devices, err := provider.FetchDevices(node)
	if err == nil || devices != nil {
		t.Fatalf("FetchDevices() = (%d devices, %v), want a conflict error", len(devices), err)
	}
}

func TestCambriconAllocationAndCardMemoryShareHAMiUnit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cards, cardMiB int
	}{
		{name: "one 24 GiB card", cards: 1, cardMiB: 24576},
		{name: "eight 48 GiB cards", cards: 8, cardMiB: 49152},
		{name: "four 80 GiB cards", cards: 4, cardMiB: 81920},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const nodeName = "mlu-node"
			provider := NewCambricon("", nil)
			devices, err := provider.FetchDevices(hamiNode(nodeName, int64(tc.cards), int64(tc.cardMiB)))
			if err != nil || len(devices) != tc.cards {
				t.Fatalf("FetchDevices() = (%d devices, %v), want %d", len(devices), err, tc.cards)
			}
			for _, d := range devices {
				if d.Devmem != int32(tc.cardMiB) || d.Count != 100 {
					t.Fatalf("card %d = (mem=%d, count=%d), want (%d, 100)", d.Index, d.Devmem, d.Count, tc.cardMiB)
				}
			}

			slot := tc.cards - 1
			card := devices[slot]
			for _, usedMiB := range []int{256, 4096, 8192, tc.cardMiB} {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						util.AssignedNodeAnnotations:            nodeName,
						util.SupportDevices[CambriconMLUDevice]: fmt.Sprintf("%s,MLU,%d,20:;", card.AliasId, usedMiB),
					}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}},
				}
				allocations, failures := util.DecodePodDevices(pod, log.NewHelper(log.DefaultLogger))
				if len(failures) != 0 {
					t.Fatal(failures)
				}
				ctrs := allocations[CambriconMLUDevice]
				if len(ctrs) != 1 || len(ctrs[0]) != 1 {
					t.Fatalf("allocation = %+v, want one device", ctrs)
				}
				got := ctrs[0][0]
				if got.UUID != card.AliasId || got.Usedmem != int32(usedMiB) {
					t.Fatalf("allocation = %+v, want %d MiB on %s", got, usedMiB, card.AliasId)
				}
				// A whole-card allocation must book exactly the card's memory.
				if usedMiB == tc.cardMiB && got.Usedmem != card.Devmem {
					t.Fatalf("whole-card allocation = %d MiB, card memory = %d MiB", got.Usedmem, card.Devmem)
				}
			}
		})
	}
}
