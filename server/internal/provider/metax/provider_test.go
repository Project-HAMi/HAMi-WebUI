package metax

import (
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	obsv1 "vgpu/api/observability/v1"
	"vgpu/internal/resourceview"
)

func TestRegisteredSGPUsUsePureK8sInventoryAndDeferGenericModelToTelemetry(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "node-uid", Annotations: map[string]string{
		MetaxSDeviceAnno: `[{"uuid":"card-A","model":"sgpu","totalVRam":65536},{"uuid":"card-B","model":"C500","totalCompute":100},{"uuid":"card-C","model":"native","totalVRam":65536}]`,
	}}}
	logger := log.NewStdLogger(io.Discard)
	got, err := NewMetax(log.NewHelper(logger), "", nil).FetchDevices(node)
	if err != nil || len(got) != 3 {
		t.Fatalf("devices = %+v, error = %v", got, err)
	}
	if a := got[0]; a.ID != "card-A" || a.AliasId != a.ID || a.Type != "" || a.Devmem != 65536 {
		t.Errorf("card A = %+v, want empty Type so verified telemetry resolves model", a)
	}
	if b := got[1]; b.ID != "card-B" || b.AliasId != b.ID || b.Type != "C500" || b.Devcore != 100 {
		t.Errorf("card B = %+v", b)
	}
	if c := got[2]; c.ID != "card-C" || c.AliasId != c.ID || c.Type != "" {
		t.Errorf("card C = %+v, want empty Type for native mode placeholder", c)
	}

	// Verify SGPURegistrationFacts + resourceview.ApplyObservations let telemetry resolve
	// placeholder "sgpu"/"native" models without clobbering explicit registration models.
	inv := NewSGPUDialect().ExtractNode(node, nil, true, log.NewHelper(logger), now)
	if len(inv.Devices) != 3 {
		t.Fatalf("ExtractNode() devices = %d, want 3", len(inv.Devices))
	}
	if inv.Devices[0].Model != "" || inv.Devices[0].States["model"].GetState() == resourceview.Known {
		t.Fatalf("dialect card-A model = (%q, %+v), want unknown so telemetry can resolve hardware model", inv.Devices[0].Model, inv.Devices[0].States["model"])
	}
	if inv.Devices[1].Model != "C500" || inv.Devices[1].States["model"].GetState() != resourceview.Known {
		t.Fatalf("dialect card-B model = (%q, %+v), want known C500", inv.Devices[1].Model, inv.Devices[1].States["model"])
	}
	if inv.Devices[2].Model != "" || inv.Devices[2].States["model"].GetState() == resourceview.Known {
		t.Fatalf("dialect card-C model = (%q, %+v), want unknown for native placeholder", inv.Devices[2].Model, inv.Devices[2].States["model"])
	}
	snap := resourceview.ApplyObservations(
		resourceview.Snapshot{At: now, Devices: inv.Devices},
		resourceview.DeviceObservations{
			inv.Devices[0].Identity: {
				ObservedModel: "MXC500",
				ModelState:    &obsv1.FieldState{State: resourceview.Known, Source: "metax_exporter", Scope: "device", ObservedAt: timestamppb.New(now)},
			},
		},
	)
	if snap.Devices[0].Model != "MXC500" || snap.Devices[0].States["model"].GetState() != resourceview.Known {
		t.Fatalf("ApplyObservations() card-A model = (%q, %+v), want MXC500", snap.Devices[0].Model, snap.Devices[0].States["model"])
	}
}

func TestNativeDevicesBuildPureK8sSlotsWithoutPlaceholderMemory(t *testing.T) {
	logger := log.NewStdLogger(io.Discard)
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "metax-node", UID: "metax-uid"},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceName(MeteaxDevice): resource.MustParse("2"),
			},
		},
	}
	got, err := NewMetax(log.NewHelper(logger), "", nil).FetchDevices(node)
	if err != nil || len(got) != 2 {
		t.Fatalf("FetchDevices() = (%+v, %v), want 2 native devices", got, err)
	}
	for i, d := range got {
		wantID := fmt.Sprintf("metax-node-metax-%d", i)
		if d.ID != wantID || d.AliasId != wantID || d.Count != 1 || d.Devcore != 100 || d.Devmem != 0 {
			t.Fatalf("native card %d = %+v, want id=%q count=1 devcore=100 devmem=0", i, d, wantID)
		}
	}
}
