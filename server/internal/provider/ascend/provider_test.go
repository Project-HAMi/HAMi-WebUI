package ascend

import (
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/util"
)

func TestDecodeRegisteredDevicesCollectsAscendVariants(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "ascend-node",
		Annotations: map[string]string{
			"hami.io/node-register-Ascend910B4": `[{"id":"B4-0","index":0,"count":1,"devmem":32768,"devcore":20,"type":"Ascend910B4","health":true}]`,
			"hami.io/node-register-Ascend910C":  `[{"id":"C-2","index":2,"count":1,"devmem":65536,"devcore":20,"type":"Ascend910C","health":true}]`,
		},
	}}

	devices, err := decodeRegisteredDevices(node, nil)
	if err != nil {
		t.Fatalf("decodeRegisteredDevices() error = %v", err)
	}
	if len(devices) != 2 {
		t.Fatalf("device count = %d, want 2", len(devices))
	}
	if devices[0].ID != "B4-0" || devices[1].ID != "C-2" {
		t.Fatalf("device order = [%s, %s], want producer index order", devices[0].ID, devices[1].ID)
	}
	got := map[string]string{}
	for _, device := range devices {
		got[device.ID] = device.Type
		if device.Devcore != 100 {
			t.Errorf("device %s normalized core capacity = %d, want 100", device.ID, device.Devcore)
		}
	}
	if got["B4-0"] != "Ascend910B4" || got["C-2"] != "Ascend910C" {
		t.Fatalf("concrete device types were not preserved: %v", got)
	}
}

func TestReconcileRegisteredDevicesPrefersVDIEIdentity(t *testing.T) {
	// The exporter id is a physical index and may be non-contiguous after
	// filtering. Matching registration index 0 first would incorrectly replace
	// vdie-1 with the unrelated vdie-0.
	registered := []*util.DeviceInfo{{ID: "vdie-1", Index: 0, Health: false}}
	telemetry := map[string]*util.DeviceInfo{
		"0":      {ID: "vdie-0", Health: false},
		"vdie-1": {ID: "vdie-1", Health: true},
	}
	matched := reconcileRegisteredDevices(registered, telemetry)
	if !matched[0] {
		t.Fatalf("matched = %v, want vdie identity reconciled", matched)
	}
	if registered[0].ID != "vdie-1" || registered[0].AliasId != "vdie-1" {
		t.Fatalf("registration was associated with the wrong telemetry device: %#v", registered[0])
	}
	if !registered[0].Health {
		t.Fatalf("exact UUID telemetry did not refresh device health: %#v", registered[0])
	}
}

func TestDecodeRegisteredDevicesNormalizesWebUICoreCapacity(t *testing.T) {
	tests := []struct {
		name, commonWord string
		producerDevcore  int
	}{
		{name: "B3 hard mode physical cores", commonWord: "Ascend910B3", producerDevcore: 20},
		{name: "B4 hard mode physical cores", commonWord: "Ascend910B4", producerDevcore: 20},
		{name: "310P hard mode physical cores", commonWord: "Ascend310P", producerDevcore: 8},
		{name: "hami-core already normalized", commonWord: "Ascend910B3", producerDevcore: 100},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "ascend-node",
				Annotations: map[string]string{
					"hami.io/node-register-" + tt.commonWord: fmt.Sprintf(
						`[{"id":"vdie-0","count":1,"devmem":65536,"devcore":%d,"type":%q,"health":true}]`,
						tt.producerDevcore,
						tt.commonWord,
					),
				},
			}}
			devices, err := decodeRegisteredDevices(node, nil)
			if err != nil || len(devices) != 1 {
				t.Fatalf("decodeRegisteredDevices() = (%#v, %v)", devices, err)
			}
			if devices[0].Devcore != 100 {
				t.Fatalf("WebUI percentage capacity = %d, want 100 (producer physical core value %d)", devices[0].Devcore, tt.producerDevcore)
			}
		})
	}
}

func TestDecodeRegisteredDevicesDeduplicatesStaleCommonWordByHandshake(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "ascend-node",
		Annotations: map[string]string{
			"hami.io/node-register-Ascend910B3":  `[{"id":"same-vdie","count":1,"devmem":65536,"devcore":20,"type":"Ascend910B3","health":true}]`,
			"hami.io/node-handshake-Ascend910B3": "Reported_2026.08.01 10:00:00",
			"hami.io/node-register-Ascend910B4":  `[{"id":"same-vdie","count":1,"devmem":32768,"devcore":20,"type":"Ascend910B4","health":true}]`,
			"hami.io/node-handshake-Ascend910B4": "Reported_2026.08.02 10:00:00",
		},
	}}

	devices, err := decodeRegisteredDevices(node, nil)
	if err != nil {
		t.Fatalf("decodeRegisteredDevices() error = %v", err)
	}
	if len(devices) != 1 || devices[0].ID != "same-vdie" || devices[0].Type != "Ascend910B4" {
		t.Fatalf("deduplicated devices = %#v, want freshest B4 registration", devices)
	}
}

func TestDecodeRegisteredDevicesDiscoversFutureAscendCommonWord(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "ascend-node",
		Annotations: map[string]string{
			"hami.io/node-register-AscendFuture": `[{"id":"future-vdie","count":1,"devmem":12345,"devcore":7,"type":"AscendFuture","health":true}]`,
		},
	}}

	devices, err := decodeRegisteredDevices(node, nil)
	if err != nil || len(devices) != 1 {
		t.Fatalf("decodeRegisteredDevices() = (%#v, %v)", devices, err)
	}
	if devices[0].Type != "AscendFuture" || devices[0].Devmem != 12345 || devices[0].Devcore != 100 {
		t.Fatalf("future Ascend inventory = %#v", devices[0])
	}
}

func TestDecodeRegisteredDevicesRejectsNullRecord(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "ascend-node",
		Annotations: map[string]string{
			"hami.io/node-register-Ascend910B4": `[null]`,
		},
	}}

	if _, err := decodeRegisteredDevices(node, nil); err == nil {
		t.Fatal("decodeRegisteredDevices() error = nil, want invalid device record error")
	}
}

func TestDecodeRegisteredDevicesFollowsTheDeviceConfiguration(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "npu-node",
		Annotations: map[string]string{
			"hami.io/node-register-Custom910":   `[{"id":"X-0","count":2,"devmem":1000,"devcore":10,"type":"Custom910","health":true}]`,
			"hami.io/node-register-Ascend910B3": `[{"id":"B3-0","index":1,"count":4,"devmem":65536,"devcore":20,"type":"Ascend910B3","health":true}]`,
			"hami.io/node-register-mlu":         `[{"id":"MLU-0","type":"MLU"}]`,
		},
	}}
	configured := &devicecatalog.Snapshot{State: devicecatalog.StateLoaded, Ascend: map[string]devicecatalog.AscendModel{"Custom910": {CommonWord: "Custom910"}}}
	devices, err := decodeRegisteredDevices(node, configured)
	if err != nil || len(devices) != 2 {
		t.Fatalf("devices = %v, %v", devices, err)
	}
	if devices[0].ID != "X-0" || devices[0].Unconfigured || devices[1].ID != "B3-0" || !devices[1].Unconfigured {
		t.Fatalf("configured flags = %+v %+v", *devices[0], *devices[1])
	}

	unread := &devicecatalog.Snapshot{State: devicecatalog.StateForbidden}
	devices, err = decodeRegisteredDevices(node, unread)
	if err != nil || len(devices) != 1 || devices[0].ID != "B3-0" || devices[0].Unconfigured {
		t.Fatalf("without a readable configuration = %v, %v", devices, err)
	}
}

func TestRegisteredDevicesReportTheNodeSplitMode(t *testing.T) {
	registration := `[{"id":"B3-0","index":0,"count":1,"devmem":65536,"devcore":20,"type":"Ascend910B3","health":true}]`
	loaded := func(mode string) *devicecatalog.Snapshot {
		return &devicecatalog.Snapshot{State: devicecatalog.StateLoaded, HamiVnpuMode: mode}
	}
	for _, tt := range []struct {
		name       string
		annotation string
		snapshot   *devicecatalog.Snapshot
		want       string
	}{
		{"node in HAMi-core mode", "true", loaded(ModeTemplate), VNPUModeHamiCore},
		{"node in template mode", "false", loaded(VNPUModeHamiCore), ModeTemplate},
		{"node without the annotation follows the configuration", "", loaded(VNPUModeHamiCore), VNPUModeHamiCore},
		{"and its default", "", loaded(ModeTemplate), ModeTemplate},
		{"nothing states it", "", nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			annotations := map[string]string{"hami.io/node-register-Ascend910B3": registration}
			if tt.annotation != "" {
				annotations[NodeHamiCoreAnnotation] = tt.annotation
			}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "npu-node", Annotations: annotations}}
			devices, err := decodeRegisteredDevices(node, tt.snapshot)
			if err != nil || len(devices) != 1 || devices[0].Mode != tt.want {
				t.Fatalf("devices = %+v, err = %v, want mode %q", devices, err, tt.want)
			}
		})
	}
}

func TestENPUNodeSplitModeAndSoftSliceDevcoreBudget(t *testing.T) {
	enpuCatalog := &devicecatalog.Snapshot{
		State:        devicecatalog.StateLoaded,
		HamiVnpuMode: VNPUModeENPU,
		Ascend:       map[string]devicecatalog.AscendModel{"Ascend910B3": {CommonWord: "Ascend910B3", AICore: 20}},
	}
	templateCatalog := &devicecatalog.Snapshot{
		State:        devicecatalog.StateLoaded,
		HamiVnpuMode: ModeTemplate,
		Ascend:       map[string]devicecatalog.AscendModel{"Ascend910B3": {CommonWord: "Ascend910B3", AICore: 20}},
	}

	for _, tt := range []struct {
		name            string
		annotations     map[string]string
		snapshot        *devicecatalog.Snapshot
		wantMode        string
		wantHamiCore    bool
		wantDevcore     int32
		wantUnavailable bool
		wantShare       string
	}{
		{
			name: "pure ENPU node normalizes physical AICore 20 to 1.0 share",
			annotations: map[string]string{
				NodeENPUAnnotation:                  "true",
				"hami.io/node-register-Ascend910B3": `[{"id":"B3-0","count":8,"devmem":65536,"devcore":20,"type":"Ascend910B3","health":true}]`,
			},
			snapshot:    templateCatalog,
			wantMode:    VNPUModeENPU,
			wantDevcore: 100,
			wantShare:   "1",
		},
		{
			name: "ENPU node preserves oversell devcore 200 as 2.0 share",
			annotations: map[string]string{
				NodeENPUAnnotation:                  "true",
				"hami.io/node-register-Ascend910B3": `[{"id":"B3-0","count":8,"devmem":65536,"devcore":200,"type":"Ascend910B3","health":true}]`,
			},
			snapshot:    templateCatalog,
			wantMode:    VNPUModeENPU,
			wantDevcore: 200,
			wantShare:   "2",
		},
		{
			name: "dual hami-core and ENPU node leaves mode unset while keeping soft-slice share",
			annotations: map[string]string{
				NodeHamiCoreAnnotation:              "true",
				NodeENPUAnnotation:                  "true",
				"hami.io/node-register-Ascend910B3": `[{"id":"B3-0","count":8,"devmem":65536,"devcore":20,"type":"Ascend910B3","health":true}]`,
			},
			snapshot:     templateCatalog,
			wantMode:     "",
			wantHamiCore: true,
			wantDevcore:  100,
			wantShare:    "1",
		},
		{
			name: "bare node inherits hamiVnpuMode enpu across both decoder and inventory dialect",
			annotations: map[string]string{
				"hami.io/node-register-Ascend910B3": `[{"id":"B3-0","count":8,"devmem":65536,"devcore":20,"type":"Ascend910B3","health":true}]`,
			},
			snapshot:    enpuCatalog,
			wantMode:    VNPUModeENPU,
			wantDevcore: 100,
			wantShare:   "1",
		},
		{
			name: "hami-vnpu-core false with global enpu default still resolves ENPU 2.0 share, not 200/20",
			annotations: map[string]string{
				NodeHamiCoreAnnotation:              "false",
				"hami.io/node-register-Ascend910B3": `[{"id":"B3-0","count":8,"devmem":65536,"devcore":200,"type":"Ascend910B3","health":true}]`,
			},
			snapshot:    enpuCatalog,
			wantMode:    VNPUModeENPU,
			wantDevcore: 200,
			wantShare:   "2",
		},
		{
			name: "explicit hami.io/enpu false overrides global hamiVnpuMode enpu",
			annotations: map[string]string{
				NodeENPUAnnotation:                  "false",
				"hami.io/node-register-Ascend910B3": `[{"id":"B3-0","count":8,"devmem":65536,"devcore":20,"type":"Ascend910B3","health":true}]`,
			},
			snapshot:    enpuCatalog,
			wantMode:    ModeTemplate,
			wantDevcore: 100,
			wantShare:   "1",
		},
		{
			name: "zero devcore on ENPU node stays unavailable in both decoder and inventory dialect",
			annotations: map[string]string{
				NodeENPUAnnotation:                  "true",
				"hami.io/node-register-Ascend910B3": `[{"id":"B3-0","count":8,"devmem":65536,"devcore":0,"type":"Ascend910B3","health":true}]`,
			},
			snapshot:        templateCatalog,
			wantMode:        VNPUModeENPU,
			wantDevcore:     0,
			wantUnavailable: true,
			wantShare:       "",
		},
		{
			name: "negative devcore on ENPU node stays unavailable in both decoder and inventory dialect",
			annotations: map[string]string{
				NodeENPUAnnotation:                  "true",
				"hami.io/node-register-Ascend910B3": `[{"id":"B3-0","count":8,"devmem":65536,"devcore":-5,"type":"Ascend910B3","health":true}]`,
			},
			snapshot:        templateCatalog,
			wantMode:        VNPUModeENPU,
			wantDevcore:     0,
			wantUnavailable: true,
			wantShare:       "",
		},
		{
			name: "zero devcore on dual-capability node inheriting HAMi-core stays unavailable with empty mode",
			annotations: map[string]string{
				NodeENPUAnnotation:                  "true",
				"hami.io/node-register-Ascend910B3": `[{"id":"B3-0","count":8,"devmem":65536,"devcore":0,"type":"Ascend910B3","health":true}]`,
			},
			snapshot:        &devicecatalog.Snapshot{State: devicecatalog.StateLoaded, HamiVnpuMode: VNPUModeHamiCore},
			wantMode:        "",
			wantHamiCore:    true,
			wantDevcore:     0,
			wantUnavailable: true,
			wantShare:       "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "enpu-node", UID: "uid-enpu", Annotations: tt.annotations}}
			devices, err := decodeRegisteredDevices(node, tt.snapshot)
			if err != nil || len(devices) != 1 || devices[0].Mode != tt.wantMode || devices[0].Devcore != tt.wantDevcore || devices[0].CoreCapacityUnavailable != tt.wantUnavailable {
				t.Fatalf("decodeRegisteredDevices = %+v, err = %v, want mode=%q devcore=%d unavailable=%v", devices, err, tt.wantMode, tt.wantDevcore, tt.wantUnavailable)
			}
			if got, want := devices[0].AscendHamiCoreEnabled, tt.wantHamiCore; got != want {
				t.Fatalf("AscendHamiCoreEnabled = %v, want %v", got, want)
			}
			inv := NewDialect().ExtractNode(node, tt.snapshot, true, nil, time.Now())
			if len(inv.Devices) != 1 || inv.Devices[0].Mode != tt.wantMode {
				t.Fatalf("ExtractNode = %+v, want 1 device with mode %q", inv.Devices, tt.wantMode)
			}
			gotShare := inv.Devices[0].ComputeCapacityShare
			if tt.wantShare == "" {
				if gotShare.Value != nil {
					t.Fatalf("ComputeCapacityShare = %+v, want unknown", gotShare)
				}
			} else if gotShare.Value == nil || gotShare.Value.String() != tt.wantShare {
				t.Fatalf("ComputeCapacityShare = %+v, want %s", gotShare, tt.wantShare)
			}
		})
	}
}

func TestAscendSameRegistrationInputs(t *testing.T) {
	snapshot := &devicecatalog.Snapshot{
		State: devicecatalog.StateLoaded,
		Ascend: map[string]devicecatalog.AscendModel{
			"Ascend910B":  {CommonWord: "Ascend910B"},
			"Ascend910B4": {CommonWord: "Ascend910B4"},
		},
	}
	p := NewAscend(nil, nil, "ascend=on", devicecatalog.Static{Current: snapshot})
	base := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "npu-node",
			UID:    "uid-npu-1",
			Labels: map[string]string{"ascend": "on"},
			Annotations: map[string]string{
				"hami.io/node-register-Ascend910B":  `[{"id":"NPU-0","count":1,"devmem":32768,"devcore":100,"type":"Ascend910B","health":true}]`,
				"hami.io/node-handshake-Ascend910B": "Reported_2026.12.13 10:00:00",
			},
		},
	}
	for _, tc := range []struct {
		name   string
		mutate func(*corev1.Node)
		want   bool
	}{
		{"mutex-lock", func(n *corev1.Node) { n.Annotations["hami.io/mutex.lock"] = "2026-12-13T10:00:00Z,default,train-0" }, true},
		{"single-model-handshake", func(n *corev1.Node) { n.Annotations["hami.io/node-handshake-Ascend910B"] = "Reported_2026.12.13 10:05:00" }, true},
		{"register-changed", func(n *corev1.Node) {
			n.Annotations["hami.io/node-register-Ascend910B"] = `[{"id":"NPU-1","count":1,"devmem":32768,"devcore":100,"type":"Ascend910B","health":true}]`
		}, false},
		{"hami-core-toggled", func(n *corev1.Node) { n.Annotations[NodeHamiCoreAnnotation] = "true" }, false},
		{"enpu-toggled", func(n *corev1.Node) { n.Annotations[NodeENPUAnnotation] = "true" }, false},
		{"unrelated-label", func(n *corev1.Node) { n.Labels["zone"] = "a" }, true},
		{"selector-removed", func(n *corev1.Node) { delete(n.Labels, "ascend") }, false},
		{"uid-changed", func(n *corev1.Node) { n.UID = "uid-npu-2" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := base.DeepCopy()
			tc.mutate(next)
			if got := p.SameRegistrationInputs(base, next); got != tc.want {
				t.Fatalf("SameRegistrationInputs(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	// When multiple Ascend register annotations coexist, handshake timestamps break duplicate ties.
	dual := base.DeepCopy()
	dual.Annotations["hami.io/node-register-Ascend910B4"] = `[{"id":"NPU-0","count":1,"devmem":32768,"devcore":100,"type":"Ascend910B4","health":true}]`
	dualUpdated := dual.DeepCopy()
	dualUpdated.Annotations["hami.io/node-handshake-Ascend910B"] = "Reported_2026.12.13 10:05:00"
	if p.SameRegistrationInputs(dual, dualUpdated) {
		t.Fatal("SameRegistrationInputs(dual handshake update) = true, want false")
	}
}
