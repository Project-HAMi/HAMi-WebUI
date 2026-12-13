package nvidia

import (
	"io"
	"reflect"
	"testing"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider"
)

const reservedGPUM = `[{"containerIndex":1,"deviceIndex":0,"gpuUUID":"GPU-M","profile":"3g.40gb","placement":{"start":4,"size":4},
	"migUUID":"MIG-1","gpuInstanceID":2,"computeInstanceID":0}]`

func podWith(annotations map[string]string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: annotations}}
}

func uint32Ptr(v uint32) *uint32 { return &v }

func TestAllocationsNameAModeOnlyWhenHAMiStatesIt(t *testing.T) {
	registered := map[string]string{"GPU-C": ModeHamiCore, "GPU-M": ModeMig}
	reserved := podWith(map[string]string{MigAllocationsAnnotation: reservedGPUM})
	broken := podWith(map[string]string{MigAllocationsAnnotation: `[{"containerIndex":"1"}]`})
	for _, tt := range []struct {
		name      string
		pod       *corev1.Pod
		modes     map[string]string
		container int
		uuid      string
		want      Device
	}{
		{"hami-core GPU", reserved, registered, 0, "GPU-C", Device{UUID: "GPU-C", Mode: ModeHamiCore}},
		{"reserved MIG device", reserved, registered, 1, "GPU-M", Device{UUID: "GPU-M", Mode: ModeMig, Profile: "3g.40gb", Start: 4, Size: 4, MigUUID: "MIG-1", GPUInstanceID: uint32Ptr(2), ComputeInstanceID: uint32Ptr(0)}},
		{"MIG GPU without its reservation", reserved, registered, 0, "GPU-M", Device{UUID: "GPU-M", Reason: ReasonMigReservationMissing}},
		{"reservation for another GPU", reserved, map[string]string{"GPU-X": ModeMig}, 1, "GPU-X", Device{UUID: "GPU-X", Reason: ReasonMigReservationMismatch}},
		{"reservation on a hami-core GPU", podWith(map[string]string{MigAllocationsAnnotation: `[{"containerIndex":1,"deviceIndex":0,"gpuUUID":"GPU-C","profile":"1g.5gb","placement":{"start":0,"size":1}}]`}), registered, 1, "GPU-C", Device{UUID: "GPU-C", Reason: ReasonMigReservationMismatch}},
		{"GPU recorded before HAMi v2.10", podWith(nil), registered, 0, "GPU-M[0-1]", Device{UUID: "GPU-M", Mode: ModeMig}},
		{"unusable reservations on a hami-core GPU", broken, registered, 0, "GPU-C", Device{UUID: "GPU-C", Mode: ModeHamiCore}},
		{"unusable reservations on a MIG GPU", broken, registered, 1, "GPU-M", Device{UUID: "GPU-M", Reason: ReasonMigReservationInvalid}},
		{"node unread, reservation matches", reserved, nil, 1, "GPU-M", Device{UUID: "GPU-M", Mode: ModeMig, Profile: "3g.40gb", Start: 4, Size: 4, MigUUID: "MIG-1", GPUInstanceID: uint32Ptr(2), ComputeInstanceID: uint32Ptr(0)}},
		{"node unread, nothing stated", podWith(nil), nil, 0, "GPU-C", Device{UUID: "GPU-C", Reason: ReasonDeviceModeUnknown}},
		{"node unread, Pod asked for hami-core", podWith(map[string]string{VGPUModeAnnotation: "hami-core"}), nil, 0, "GPU-C", Device{UUID: "GPU-C", Mode: ModeHamiCore}},
		{"node unread, Pod asked for mps", podWith(map[string]string{VGPUModeAnnotation: "mps"}), nil, 0, "GPU-C", Device{UUID: "GPU-C", Mode: ModeHamiCore}},
		{"GPU missing from the registration", podWith(nil), registered, 0, "GPU-Z", Device{UUID: "GPU-Z", Reason: ReasonDeviceModeUnknown}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := ReadAllocations(tt.pod, tt.modes).Device(tt.container, 0, tt.uuid); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
	if ReadAllocations(broken, registered).Err() == nil || ReadAllocations(reserved, registered).Err() != nil {
		t.Fatal("Err does not report unusable reservations")
	}
}

// The checks of HAMi v2.10.0 pkg/device/nvidia/mig_allocations.go.
func TestMigReservationsFollowHAMisDecoder(t *testing.T) {
	entry := func(extra string) string {
		return `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-M","profile":"1g.5gb","placement":{"start":0,"size":1}` + extra + `}]`
	}
	for _, raw := range []string{
		`not json`,
		`[{"containerIndex":"0","deviceIndex":0,"gpuUUID":"GPU-M","profile":"1g.5gb","placement":{"start":0,"size":1}}]`,
		`[{"containerIndex":-1,"deviceIndex":0,"gpuUUID":"GPU-M","profile":"1g.5gb","placement":{"start":0,"size":1}}]`,
		`[{"containerIndex":0,"deviceIndex":0,"profile":"1g.5gb","placement":{"start":0,"size":1}}]`,
		`[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-M","placement":{"start":0,"size":1}}]`,
		`[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-M","profile":"1g.5gb","placement":{"start":0,"size":0}}]`,
		entry(`,"migUUID":"MIG-1"`),
		`[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-M","profile":"1g.5gb","placement":{"start":0,"size":1}},
		  {"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-N","profile":"1g.5gb","placement":{"start":1,"size":1}}]`,
	} {
		if _, err := decodeMigAllocations(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, raw := range []string{entry(""), entry(`,"migUUID":"MIG-1","gpuInstanceID":0,"computeInstanceID":0`)} {
		if _, err := decodeMigAllocations(raw); err != nil {
			t.Errorf("rejected %s: %v", raw, err)
		}
	}
}

func TestLegacyMigUUIDs(t *testing.T) {
	for uuid, want := range map[string]string{
		"GPU-0a1b-2c3d[1-2]": "GPU-0a1b-2c3d",
		"GPU-0a1b-2c3d":      "",
		"GPU-0a1b[1]":        "",
		"GPU-0a1b[a-2]":      "",
		"[1-2]":              "",
		"GPU-0a1b[1-2]x":     "",
	} {
		got, ok := LegacyMigUUID(uuid)
		if got != want || ok != (want != "") {
			t.Errorf("%q: got %q %v", uuid, got, ok)
		}
	}
}

func TestRegistrationKeepsGPUsWhoseProfilesDoNotDecode(t *testing.T) {
	logger := log.NewHelper(log.NewStdLogger(io.Discard))
	encoded := `[
		{"id":"GPU-A","count":10,"devmem":40960,"devcore":100,"type":"NVIDIA A100","mode":"mig","health":true,"migProfiles":{}},
		{"id":"GPU-B","count":7,"devmem":40960,"devcore":100,"type":"NVIDIA A100","mode":"mig","health":true,
		 "migProfiles":[{"name":"1g.5gb","memoryMB":4864,"core":14,"sliceCount":1,"placements":[{"start":0,"size":1}]}]},
		{"id":"GPU-C","count":10,"devmem":24576,"devcore":100,"type":"NVIDIA A10","mode":"mps","health":true},
		{"id":"GPU-D","count":10,"devmem":24576,"devcore":100,"type":"NVIDIA A10","health":true}]`
	devices, err := registeredDevices(encoded, logger)
	if err != nil || len(devices) != 4 {
		t.Fatalf("devices = %v, err = %v", devices, err)
	}
	if devices[0].ID != "GPU-A" || devices[0].MigProfiles != nil || devices[0].Mode != ModeMig {
		t.Fatalf("GPU with malformed profiles = %+v", devices[0])
	}
	if len(devices[1].MigProfiles) != 1 || devices[1].MigProfiles[0].Placements[0].Size != 1 {
		t.Fatalf("GPU with profiles = %+v", devices[1])
	}
	// HAMi's plugin registers mps but runs HAMi-core; an unregistered mode predates both.
	if devices[2].Mode != ModeHamiCore || devices[3].Mode != ModeHamiCore {
		t.Fatalf("modes = %q, %q", devices[2].Mode, devices[3].Mode)
	}

	legacy, err := registeredDevices("GPU-L,10,24576,100,NVIDIA A10,0,true,0,mig:", logger)
	if err != nil || len(legacy) != 1 || legacy[0].Mode != ModeMig {
		t.Fatalf("legacy registration = %v, err = %v", legacy, err)
	}

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{RegisterAnnos: encoded}}}
	modes := RegisteredModes(node, logger)
	if modes["GPU-A"] != ModeMig || modes["GPU-C"] != ModeHamiCore || len(modes) != 4 {
		t.Fatalf("modes = %v", modes)
	}
	if RegisteredModes(nil, logger) != nil || RegisteredModes(&corev1.Node{}, logger) != nil {
		t.Fatal("an unread registration produced modes")
	}
}

func TestAlignPodAllocationRemapsCompactMigReservations(t *testing.T) {
	cat := &devicecatalog.Snapshot{
		State: devicecatalog.StateLoaded,
		ResourceNames: map[string]devicecatalog.DeviceResourceNames{
			NvidiaGPUDevice: {Count: "nvidia.com/gpu"},
		},
	}
	gpuReq := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
	}
	registered := map[string]string{"GPU-M": ModeMig, "GPU-N": ModeMig}

	// 1. Compact v2.10 allocation with CPU-only init at slot 0 and MIG worker at slot 1.
	compactMig := `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-M","profile":"3g.40gb","placement":{"start":4,"size":4}}]`
	origAnnotations := map[string]string{
		SupportDevicesAnnos:      "GPU-M,NVIDIA,40192,43:;",
		MigAllocationsAnnotation: compactMig,
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "mig-pod", Annotations: origAnnotations},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "cpu-init"}},
			Containers:     []corev1.Container{{Name: "mig-worker", Resources: gpuReq}},
		},
	}
	aligned := AlignPodAllocation(pod, cat)
	if aligned.Annotations[SupportDevicesAnnos] != ";GPU-M,NVIDIA,40192,43:;" {
		t.Fatalf("aligned devices = %q, want empty slot 0 + slot 1", aligned.Annotations[SupportDevicesAnnos])
	}
	if got := ReadAllocations(aligned, registered).Device(1, 0, "GPU-M"); got.Mode != ModeMig || got.Profile != "3g.40gb" || got.Start != 4 || got.Size != 4 {
		t.Fatalf("aligned MIG lookup at slot 1 = %+v, want 3g.40gb [4,4]", got)
	}
	// Original informer Pod must stay untouched.
	if pod.Annotations[MigAllocationsAnnotation] != compactMig {
		t.Fatalf("input pod annotations mutated: %q", pod.Annotations[MigAllocationsAnnotation])
	}

	// 2. Multiple GPU containers separated by CPU-only slots remap 0->1 and 1->3 cleanly.
	multiPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "multi-mig",
			Annotations: map[string]string{
				SupportDevicesAnnos: "GPU-M,NVIDIA,10240,15:;GPU-N,NVIDIA,20480,29:;",
				MigAllocationsAnnotation: `[
					{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-M","profile":"1g.10gb","placement":{"start":0,"size":1}},
					{"containerIndex":1,"deviceIndex":0,"gpuUUID":"GPU-N","profile":"2g.20gb","placement":{"start":2,"size":2}}
				]`,
			},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "cpu-init"}},
			Containers: []corev1.Container{
				{Name: "mig-a", Resources: gpuReq},
				{Name: "cpu-sidecar"},
				{Name: "mig-b", Resources: gpuReq},
			},
		},
	}
	alignedMulti := AlignPodAllocation(multiPod, cat)
	allocMulti := ReadAllocations(alignedMulti, registered)
	if got := allocMulti.Device(1, 0, "GPU-M"); got.Mode != ModeMig || got.Profile != "1g.10gb" || got.Start != 0 {
		t.Fatalf("slot 1 = %+v", got)
	}
	if got := allocMulti.Device(3, 0, "GPU-N"); got.Mode != ModeMig || got.Profile != "2g.20gb" || got.Start != 2 {
		t.Fatalf("slot 3 = %+v", got)
	}

	// 3. Full-slot vgpu-devices-allocated is never double-shifted.
	fullSlot := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "full-slot",
			Annotations: map[string]string{
				SupportDevicesAnnos:      ";GPU-M,NVIDIA,40192,43:;",
				MigAllocationsAnnotation: reservedGPUM,
			},
		},
		Spec: pod.Spec,
	}
	if got := AlignPodAllocation(fullSlot, cat); got.Annotations[MigAllocationsAnnotation] != reservedGPUM {
		t.Fatalf("full-slot MIG annotation was modified: %q", got.Annotations[MigAllocationsAnnotation])
	}

	// 4. Compact devices with already spec-indexed MIG containerIndex (out of compact range) must not double-shift.
	alreadySpecMig := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "already-spec",
			Annotations: map[string]string{
				SupportDevicesAnnos:      "GPU-M,NVIDIA,40192,43:;",
				MigAllocationsAnnotation: reservedGPUM, // containerIndex=1 while len(slots)==1
			},
		},
		Spec: pod.Spec,
	}
	if got := AlignPodAllocation(alreadySpecMig, cat); got.Annotations[MigAllocationsAnnotation] != reservedGPUM {
		t.Fatalf("already spec-indexed MIG annotation was shifted: %q", got.Annotations[MigAllocationsAnnotation])
	}

	// 5. Corrupt MIG JSON stays untouched so ReadAllocations reports ReasonMigReservationInvalid.
	corruptMig := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "corrupt-mig",
			Annotations: map[string]string{
				SupportDevicesAnnos:      "GPU-M,NVIDIA,40192,43:;",
				MigAllocationsAnnotation: `[{"containerIndex":"bad"}]`,
			},
		},
		Spec: pod.Spec,
	}
	alignedCorrupt := AlignPodAllocation(corruptMig, cat)
	if got := ReadAllocations(alignedCorrupt, registered).Device(1, 0, "GPU-M"); got.Reason != ReasonMigReservationInvalid {
		t.Fatalf("corrupt MIG device = %+v, want %q", got, ReasonMigReservationInvalid)
	}
}

func TestExtractMigComputeSliceFractionsAndMissingReservationGuard(t *testing.T) {
	regJSON := `[{"id":"GPU-0","count":7,"devmem":40960,"devcore":100,"type":"NVIDIA A100-SXM4-40GB","mode":"mig","health":true,"migProfiles":[{"name":"1g.5gb","memoryMB":4864,"core":15,"sliceCount":1,"placements":[{"start":0,"size":1},{"start":1,"size":1},{"start":2,"size":1},{"start":3,"size":1},{"start":4,"size":1},{"start":5,"size":1},{"start":6,"size":1}]},{"name":"3g.20gb","memoryMB":20096,"core":43,"sliceCount":3,"placements":[{"start":0,"size":4},{"start":4,"size":4}]},{"name":"7g.40gb","memoryMB":40320,"core":100,"sliceCount":7,"placements":[{"start":0,"size":8}]}]}]`
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a100",
			UID:  "node-uid-1",
			Annotations: map[string]string{
				RegisterAnnos: regJSON,
			},
		},
	}

	// 1. Verified MIG card exposes exact 1/1 compute capacity and ComputeSlicesTotal=7.
	inv := NewInventoryDialect().ExtractNode(node, nil, true, nil, metav1.Now().Time)
	if len(inv.Devices) != 1 || inv.Devices[0].ComputeSlicesTotal != 7 {
		t.Fatalf("ExtractNode MIG device = %+v, want ComputeSlicesTotal=7", inv.Devices)
	}
	if capRat, ok := inv.Devices[0].ComputeCapacityShare.Rat(); !ok || capRat.String() != "1/1" {
		t.Fatalf("ComputeCapacityShare = (%v, %v), want 1/1", capRat, ok)
	}

	// 2. Valid MIG reservation produces exact rational 300/7 percent (3/7 share) and non-zero PlacementMask.
	validPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mig-3g-a", UID: "pod-1", Namespace: "e2e",
			Annotations: map[string]string{
				"hami.io/vgpu-node":      "node-a100",
				SupportDevicesAnnos:      "GPU-0,NVIDIA,20096,43:;",
				MigAllocationsAnnotation: `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-0","profile":"3g.20gb","placement":{"start":4,"size":4}}]`,
			},
		},
		Spec: corev1.PodSpec{NodeName: "node-a100", Containers: []corev1.Container{{Name: "worker"}}},
	}
	res := NewAllocationDialect().ExtractPodAllocations(provider.PodAllocationContext{
		Pod: validPod, Node: node, ContainerNames: []string{"worker"},
	})
	rec := res.Allocations[0].Records[0]
	if r, ok := rec.Quantities["compute"].Rat(); !ok || r.RatString() != "300/7" {
		t.Fatalf("valid MIG compute = (%v, %v), want 300/7", r, ok)
	}
	if rec.PlacementMask != 0b11110000 {
		t.Fatalf("valid MIG PlacementMask = %b, want 11110000", rec.PlacementMask)
	}

	// 3. Missing MIG reservation on a MIG-registered card must NEVER leak rounded 15%.
	missingMigPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mig-missing", UID: "pod-2", Namespace: "e2e",
			Annotations: map[string]string{
				"hami.io/vgpu-node": "node-a100",
				SupportDevicesAnnos: "GPU-0,NVIDIA,4864,15:;",
			},
		},
		Spec: corev1.PodSpec{NodeName: "node-a100", Containers: []corev1.Container{{Name: "worker"}}},
	}
	missingRes := NewAllocationDialect().ExtractPodAllocations(provider.PodAllocationContext{
		Pod: missingMigPod, Node: node, ContainerNames: []string{"worker"},
	})
	missingRec := missingRes.Allocations[0].Records[0]
	if _, ok := missingRec.Quantities["compute"].Rat(); ok {
		t.Fatalf("missing MIG reservation leaked rounded compute %+v", missingRec.Quantities["compute"])
	}

	// 4. Mismatched parent UUID in MIG reservation must ALSO clear rounded 15%.
	wrongUUIDPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "mig-wrong-uuid", UID: "pod-3", Namespace: "e2e",
			Annotations: map[string]string{
				"hami.io/vgpu-node":      "node-a100",
				SupportDevicesAnnos:      "GPU-0,NVIDIA,4864,15:;",
				MigAllocationsAnnotation: `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-OTHER","profile":"1g.5gb","placement":{"start":0,"size":1}}]`,
			},
		},
		Spec: corev1.PodSpec{NodeName: "node-a100", Containers: []corev1.Container{{Name: "worker"}}},
	}
	wrongRes := NewAllocationDialect().ExtractPodAllocations(provider.PodAllocationContext{
		Pod: wrongUUIDPod, Node: node, ContainerNames: []string{"worker"},
	})
	if _, ok := wrongRes.Allocations[0].Records[0].Quantities["compute"].Rat(); ok {
		t.Fatalf("mismatched MIG parent UUID leaked rounded compute %+v", wrongRes.Allocations[0].Records[0].Quantities["compute"])
	}
}
