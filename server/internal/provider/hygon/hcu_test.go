package hygon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"vgpu/internal/data/prom"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/util"
)

func TestHCURegistrationPreservesPhysicalSerialAndAllocationIdentity(t *testing.T) {
	// k8s-hcu-device-plugin cc7d33f register.go + util.EncodeNodeDevices:
	// id,count,MiB,core percentage,type,NUMA,health,index,mode.
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "hcu-node",
		Annotations: map[string]string{
			HCURegisterAnnos: "HCU-serial-with-hyphens,4,65536,100,HCU-K100_AI,1,true,3,hami:",
		},
	}}
	provider := NewHCU(log.NewHelper(log.DefaultLogger), "")
	devices, err := provider.FetchDevices(node)
	if err != nil || len(devices) != 1 {
		t.Fatalf("FetchDevices() = (%v, %v), want one device", devices, err)
	}
	device := devices[0]
	if device.ID != "serial-with-hyphens" || device.AliasId != "HCU-serial-with-hyphens" || device.Index != 3 {
		t.Fatalf("HCU serial/index/allocation identity = %+v", device)
	}
	if device.Count != 4 || device.Devmem != 65536 || device.Devcore != 100 || device.Type != "HCU-K100_AI" || !device.Health {
		t.Fatalf("HCU registered capacity/model/health changed: %+v", device)
	}
	// The registered mode default is normalized to Hygon's native sharing mode.
	if device.Mode != ModeNativeSharing {
		t.Fatalf("HCU mode = %q, want %q", device.Mode, ModeNativeSharing)
	}
	if provider.GetProvider() != "HCU" {
		t.Fatalf("provider = %q, want HCU", provider.GetProvider())
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			"hami.io/hcu-devices-allocated": ";HCU-serial-with-hyphens,HCU,8192,25:;",
		}},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init"}},
			Containers:     []corev1.Container{{Name: "worker"}},
		},
	}
	allocations, failures := util.DecodePodDevices(pod, log.NewHelper(log.DefaultLogger))
	if len(failures) != 0 {
		t.Fatal(failures)
	}
	slots := allocations[HygonHCUDevice]
	if len(slots) != 2 || len(slots[0]) != 0 || len(slots[1]) != 1 {
		t.Fatalf("HCU container slots = %+v, want empty init and one worker", slots)
	}
	allocated := slots[1][0]
	if allocated.UUID != device.AliasId || allocated.Type != "HCU" || allocated.Usedmem != 8192 || allocated.Usedcores != 25 {
		t.Fatalf("HCU allocation does not join registration: %+v", allocated)
	}
}

func TestHCUInvalidRegistrationIDOnlySkipsThatDevice(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "hcu-node",
		Annotations: map[string]string{
			HCURegisterAnnos: "HCU-,4,65536,100,HCU-K100_AI,0,true,0,hami:" +
				"HCU-serial-b,4,65536,100,HCU-K100_AI,0,true,1,hami:" +
				"serial-c,4,65536,100,HCU-K100_AI,1,true,2,hami:",
		},
	}}
	devices, err := NewHCU(log.NewHelper(log.DefaultLogger), "").FetchDevices(node)
	if err != nil {
		t.Fatalf("FetchDevices() error = %v, want the valid device to remain", err)
	}
	if len(devices) != 1 || devices[0].ID != "serial-b" || devices[0].AliasId != "HCU-serial-b" || devices[0].Index != 1 {
		t.Fatalf("FetchDevices() = %+v, want only HCU-serial-b", devices)
	}
}

func TestHCUSelectorWorksWithOlderDirectConfig(t *testing.T) {
	for _, tt := range []struct {
		selector string
		matching labels.Set
	}{
		{"", labels.Set{"hcu": "on"}},
		{"hcu=on", labels.Set{"hcu": "on"}},
	} {
		provider := NewHCU(log.NewHelper(log.DefaultLogger), tt.selector)
		selector, err := provider.GetNodeDevicePluginLabels()
		if err != nil || !selector.Matches(tt.matching) || selector.Matches(labels.Set{"gpu": "on"}) {
			t.Fatalf("HCU selector %q = (%v, %v)", tt.selector, selector, err)
		}
	}
}

func TestHCUProviderDoesNotClaimLegacyDCURegistration(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		RegisterAnnos: "DCU-3,4,65536,100,DCU-K100,0,true:",
	}}}
	devices, err := NewHCU(log.NewHelper(log.DefaultLogger), "").FetchDevices(node)
	if err != nil || len(devices) != 0 {
		t.Fatalf("HCU provider claimed legacy DCU registration: %v, %v", devices, err)
	}
}

func TestLegacyDCUInventoryAndAllocationStillUseMinorNumberAlias(t *testing.T) {
	promServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if got := r.Form.Get("query"); got != `dcu_temp{node="legacy-dcu-node"}` {
			t.Errorf("legacy inventory query = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"node":"legacy-dcu-node","minor_number":"3","device_id":"legacy-serial"},"value":[1,"42"]}]}}`); err != nil {
			t.Errorf("write Prometheus response: %v", err)
		}
	}))
	defer promServer.Close()
	client, err := prom.NewClient(promServer.URL, time.Second, prom.HTTPConfig{}, log.DefaultLogger)
	if err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "legacy-dcu-node", Annotations: map[string]string{
		RegisterAnnos: "DCU-3,4,65536,100,DCU-K100,0,true,3,hami-core:",
	}}}
	devices, err := NewHygon(client, log.NewHelper(log.DefaultLogger), "dcu=on").FetchDevices(node)
	if err != nil || len(devices) != 1 {
		t.Fatalf("legacy DCU inventory = %v, %v", devices, err)
	}
	if devices[0].ID != "legacy-serial" || devices[0].AliasId != "legacy-dcu-node-dcu-3" || devices[0].Mode != ModeNativeSharing {
		t.Fatalf("legacy DCU identity = %+v", devices[0])
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			util.AssignedNodeAnnotations:    node.Name,
			"hami.io/dcu-devices-allocated": "DCU-3,DCU,8192,25:;",
		}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}},
	}
	allocations, failures := util.DecodePodDevices(pod, log.NewHelper(log.DefaultLogger))
	if len(failures) != 0 || len(allocations[HygonDCUDevice]) != 1 || len(allocations[HygonDCUDevice][0]) != 1 {
		t.Fatalf("legacy DCU allocations = %v, %v", allocations, failures)
	}
	if allocations[HygonDCUDevice][0][0].UUID != devices[0].AliasId {
		t.Fatalf("legacy DCU allocation no longer joins inventory: %+v", allocations)
	}
}

func hygonCatalogWithPrefix(t *testing.T, prefix string) *devicecatalog.Snapshot {
	t.Helper()
	parsed, err := devicecatalog.Parse([]byte("hygon:\n  resourcePrefix: " + prefix + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	snap := &devicecatalog.Snapshot{}
	snap.LoadParsed(parsed)
	return snap
}

func TestHCUConfiguredPrefixOwnershipAndCanonicalIdentity(t *testing.T) {
	dcuSel, err := labels.Parse("dcu=on")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("hcu-only node with resourcePrefix dcu normalizes serial and numeric serial", func(t *testing.T) {
		snap := hygonCatalogWithPrefix(t, "dcu")
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "hcu-dcu-node",
			Labels: map[string]string{"hcu": "on"},
			Annotations: map[string]string{
				RegisterAnnos: "DCU-TPXS300010100401,16,65536,100,DCU-K100_AI,0,true,0,hami-core:" +
					"DCU-3,16,65536,100,DCU-K100_AI,0,true,7,hami-core:",
			},
		}}
		p := NewHCUWithConfig(log.NewHelper(log.DefaultLogger), "hcu=on", dcuSel, devicecatalog.Static{Current: snap})
		devices, err := p.FetchDevices(node)
		if err != nil || len(devices) != 2 {
			t.Fatalf("FetchDevices() = (%+v, %v), want 2 devices", devices, err)
		}
		if devices[0].ID != "TPXS300010100401" || devices[0].AliasId != "HCU-TPXS300010100401" || devices[0].RegistrationID != "DCU-TPXS300010100401" {
			t.Fatalf("device[0] = %+v", devices[0])
		}
		if devices[1].ID != "3" || devices[1].AliasId != "HCU-3" || devices[1].RegistrationID != "DCU-3" {
			t.Fatalf("numeric serial device[1] = %+v", devices[1])
		}
	})

	t.Run("hcu-only node with custom prefix cutest normalizes canonical HCU alias", func(t *testing.T) {
		snap := hygonCatalogWithPrefix(t, "cutest")
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "hcu-cutest-node",
			Labels: map[string]string{"hcu": "on"},
			Annotations: map[string]string{
				"hami.io/node-cutest-register": "CUTEST-3,16,65536,100,CUTEST-K100_AI,0,true,2,hami-core:",
			},
		}}
		p := NewHCUWithConfig(log.NewHelper(log.DefaultLogger), "hcu=on", dcuSel, devicecatalog.Static{Current: snap})
		devices, err := p.FetchDevices(node)
		if err != nil || len(devices) != 1 {
			t.Fatalf("FetchDevices() = (%+v, %v), want 1 device", devices, err)
		}
		if devices[0].ID != "3" || devices[0].AliasId != "HCU-3" || devices[0].RegistrationID != "CUTEST-3" {
			t.Fatalf("device[0] = %+v", devices[0])
		}
	})

	t.Run("dual-selector node contending for node-dcu-register defers to DCU", func(t *testing.T) {
		snap := hygonCatalogWithPrefix(t, "dcu")
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "dual-label-node",
			Labels: map[string]string{"hcu": "on", "dcu": "on"},
			Annotations: map[string]string{
				RegisterAnnos: "DCU-TPXS300010100401,16,65536,100,DCU-K100_AI,0,true,0,hami-core:",
			},
		}}
		p := NewHCUWithConfig(log.NewHelper(log.DefaultLogger), "hcu=on", dcuSel, devicecatalog.Static{Current: snap})
		devices, err := p.FetchDevices(node)
		if err != nil || len(devices) != 0 {
			t.Fatalf("dual-selector HCU FetchDevices() = (%+v, %v), want empty", devices, err)
		}

		// Distinct node-hcu-register on the same dual-labeled node remains readable by HCU.
		node.Annotations[HCURegisterAnnos] = "HCU-TPXS300010100401,16,65536,100,HCU-K100_AI,0,true,0,hami-core:"
		devices, err = p.FetchDevices(node)
		if err != nil || len(devices) != 1 || devices[0].AliasId != "HCU-TPXS300010100401" {
			t.Fatalf("dual-key HCU FetchDevices() = (%+v, %v), want HCU-TPXS300010100401", devices, err)
		}
	})

	t.Run("dual-labeled DCU path preserves raw serial ID for 9-field registrations even when numeric serial equals index", func(t *testing.T) {
		promServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"node":"dcu-node","minor_number":"3","device_id":"wrong-slot"},"value":[1,"42"]}]}}`)
		}))
		defer promServer.Close()
		client, err := prom.NewClient(promServer.URL, time.Second, prom.HTTPConfig{}, log.DefaultLogger)
		if err != nil {
			t.Fatal(err)
		}
		sel := ParseSelectors("hcu=on", "dcu=on")
		snap := hygonCatalogWithPrefix(t, "dcu")
		for _, tc := range []struct {
			name, wire, wantAllocID string
		}{
			{"7-field legacy minor slot", "DCU-3,4,32768,100,Z100L,0,true:", "dcu-node-dcu-3"},
			{"9-field numeric serial equal to index", "DCU-3,16,65536,100,DCU-K100_AI,0,true,3,hami:", "DCU-3"},
			{"9-field numeric serial differing from index", "DCU-3,16,65536,100,DCU-K100_AI,0,true,7,hami-core:", "DCU-3"},
			{"9-field malformed index does not become legacy slot", "DCU-3,16,65536,100,DCU-K100_AI,0,true,bad,hami-core:", "DCU-3"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
					Name:   "dcu-node",
					Labels: map[string]string{"hcu": "on", "dcu": "on"},
					Annotations: map[string]string{
						RegisterAnnos: tc.wire,
					},
				}}
				devices, err := NewHygonWithConfig(client, log.NewHelper(log.DefaultLogger), "dcu=on", sel.HCU, devicecatalog.Static{Current: snap}).FetchDevices(node)
				if err != nil || len(devices) != 1 {
					t.Fatalf("FetchDevices() = (%+v, %v)", devices, err)
				}
				if devices[0].Mode != ModeNativeSharing {
					t.Fatalf("expected %q DCU mode, got %+v", ModeNativeSharing, devices[0])
				}
				if devices[0].AliasId != tc.wantAllocID {
					t.Fatalf("FetchDevices alias = %q, want %q (%+v)", devices[0].AliasId, tc.wantAllocID, devices[0])
				}
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						util.AssignedNodeAnnotations:    node.Name,
						"hami.io/dcu-devices-allocated": "DCU-3,HCU,4096,50:;",
					}},
					Spec: corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{Name: "worker"}}},
				}
				kind, slots, err := DecodePodAllocation(pod, node, snap, sel)
				if err != nil || kind != HygonDCUDevice || len(slots) != 1 || len(slots[0]) != 1 {
					t.Fatalf("DecodePodAllocation() = (%q, %+v, %v)", kind, slots, err)
				}
				if slots[0][0].UUID != tc.wantAllocID {
					t.Fatalf("allocation UUID = %q, want %q", slots[0][0].UUID, tc.wantAllocID)
				}
			})
		}
	})

	t.Run("DCU-only node resolves 7-field and matching-index 9-field legacy slots while preserving non-slot IDs", func(t *testing.T) {
		promServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"node":"legacy-dcu-node","minor_number":"3","device_id":"legacy-serial"},"value":[1,"42"]}]}}`)
		}))
		defer promServer.Close()
		client, err := prom.NewClient(promServer.URL, time.Second, prom.HTTPConfig{}, log.DefaultLogger)
		if err != nil {
			t.Fatal(err)
		}
		sel := ParseSelectors("hcu=on", "dcu=on")
		snap := hygonCatalogWithPrefix(t, "dcu")
		for _, tc := range []struct {
			name, wire, wantID, wantAlias string
		}{
			{"7-field legacy minor slot", "DCU-3,4,32768,100,Z100L,0,true:", "legacy-serial", "legacy-dcu-node-dcu-3"},
			{"9-field indexed legacy minor slot", "DCU-3,4,65520,100,DCU-K100_AI,0,true,3,hami:", "legacy-serial", "legacy-dcu-node-dcu-3"},
			{"9-field mismatched index keeps raw ID", "DCU-3,16,65536,100,DCU-K100_AI,0,true,7,hami-core:", "DCU-3", "DCU-3"},
			{"9-field invalid index keeps raw ID", "DCU-3,16,65536,100,DCU-K100_AI,0,true,bad,hami-core:", "DCU-3", "DCU-3"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
					Name:   "legacy-dcu-node",
					Labels: map[string]string{"dcu": "on"},
					Annotations: map[string]string{
						RegisterAnnos: tc.wire,
					},
				}}
				devices, err := NewHygonWithConfig(client, log.NewHelper(log.DefaultLogger), "dcu=on", sel.HCU, devicecatalog.Static{Current: snap}).FetchDevices(node)
				if err != nil || len(devices) != 1 {
					t.Fatalf("FetchDevices() = (%+v, %v)", devices, err)
				}
				if devices[0].ID != tc.wantID || devices[0].AliasId != tc.wantAlias {
					t.Fatalf("FetchDevices = (ID=%q Alias=%q), want (%q, %q)", devices[0].ID, devices[0].AliasId, tc.wantID, tc.wantAlias)
				}
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
						util.AssignedNodeAnnotations:    node.Name,
						"hami.io/dcu-devices-allocated": "DCU-3,HCU,4096,50:;",
					}},
					Spec: corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{Name: "worker"}}},
				}
				kind, slots, err := DecodePodAllocation(pod, node, snap, sel)
				if err != nil || kind != HygonDCUDevice || len(slots) != 1 || len(slots[0]) != 1 {
					t.Fatalf("DecodePodAllocation() = (%q, %+v, %v)", kind, slots, err)
				}
				if slots[0][0].UUID != tc.wantAlias {
					t.Fatalf("allocation UUID = %q, want %q", slots[0][0].UUID, tc.wantAlias)
				}
			})
		}

		// A malformed index in a 9-field row on an HCU-only node with omitted DCU
		// selector must not be mistaken for a 7-field legacy slot or transfer ownership.
		omittedDCU := ParseSelectors("hcu=on", "")
		hcuNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "hcu-bad-idx-node",
			Labels: map[string]string{"hcu": "on"},
			Annotations: map[string]string{
				RegisterAnnos: "DCU-3,16,65536,100,DCU-K100_AI,0,true,bad,hami-core:DCU-TPXS01,16,65536,100,DCU-K100_AI,0,true,1,hami-core:",
			},
		}}
		hcuDevices, err := NewHCUWithConfig(log.NewHelper(log.DefaultLogger), "hcu=on", omittedDCU.DCU, devicecatalog.Static{Current: snap}).FetchDevices(hcuNode)
		if err != nil || len(hcuDevices) != 2 || hcuDevices[0].AliasId != "HCU-3" || hcuDevices[1].AliasId != "HCU-TPXS01" {
			t.Fatalf("HCU FetchDevices() with malformed 9-field index = (%+v, %v)", hcuDevices, err)
		}
		dcuDevices, err := NewHygonWithConfig(client, log.NewHelper(log.DefaultLogger), "", omittedDCU.HCU, devicecatalog.Static{Current: snap}).FetchDevices(hcuNode)
		if err != nil || len(dcuDevices) != 0 {
			t.Fatalf("DCU FetchDevices() should defer on 9-field HCU node: (%+v, %v)", dcuDevices, err)
		}
	})
}

func TestPrimaryFirstPodAllocationSelectionAndDecoding(t *testing.T) {
	sel := ParseSelectors("hcu=on", "dcu=on")
	dcuSnap := hygonCatalogWithPrefix(t, "dcu")
	cutestSnap := hygonCatalogWithPrefix(t, "cutest")

	dcuNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "dcu-node",
		Labels: map[string]string{"dcu": "on"},
		Annotations: map[string]string{
			RegisterAnnos: "DCU-TPXS300010100401,16,65536,100,DCU-K100_AI,0,true,0,hami-core:",
		},
	}}
	hcuDCUNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "hcu-dcu-node",
		Labels: map[string]string{"hcu": "on"},
		Annotations: map[string]string{
			RegisterAnnos: "DCU-TPXS300010100401,16,65536,100,DCU-K100_AI,0,true,0,hami-core:",
		},
	}}
	cutestNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "cutest-node",
		Labels: map[string]string{"hcu": "on"},
		Annotations: map[string]string{
			"hami.io/node-cutest-register": "CUTEST-3,16,65536,100,CUTEST-K100_AI,0,true,0,hami-core:",
		},
	}}

	makePod := func(nodeName string, annos map[string]string) *corev1.Pod {
		a := map[string]string{util.AssignedNodeAnnotations: nodeName}
		for k, v := range annos {
			a[k] = v
		}
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Annotations: a},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}},
		}
	}

	t.Run("dual keys pick active primary only without double counting", func(t *testing.T) {
		pod := makePod(dcuNode.Name, map[string]string{
			"hami.io/dcu-devices-allocated": "DCU-TPXS300010100401,HCU,2048,20:;",
			"hami.io/hcu-devices-allocated": "DCU-TPXS300010100401,HCU,1024,10:;",
		})
		kind, slots, err := DecodePodAllocation(pod, dcuNode, dcuSnap, sel)
		if err != nil || kind != HygonDCUDevice || len(slots) != 1 || len(slots[0]) != 1 {
			t.Fatalf("DecodePodAllocation() = (%q, %+v, %v)", kind, slots, err)
		}
		if slots[0][0].Usedmem != 2048 || slots[0][0].UUID != "DCU-TPXS300010100401" || slots[0][0].Type != "HCU" {
			t.Fatalf("active primary slot = %+v, want 2048 MiB", slots[0][0])
		}
	})

	t.Run("present empty or malformed primary never falls back to alias", func(t *testing.T) {
		emptyPrimary := makePod(dcuNode.Name, map[string]string{
			"hami.io/dcu-devices-allocated": "",
			"hami.io/hcu-devices-allocated": "DCU-TPXS300010100401,HCU,1024,10:;",
		})
		kind, slots, err := DecodePodAllocation(emptyPrimary, dcuNode, dcuSnap, sel)
		if err != nil || kind != HygonDCUDevice || len(slots) != 1 || len(slots[0]) != 0 {
			t.Fatalf("empty primary = (%q, %+v, %v), want empty container slot without alias fallback", kind, slots, err)
		}

		badPrimary := makePod(dcuNode.Name, map[string]string{
			"hami.io/dcu-devices-allocated": "malformed-entry",
			"hami.io/hcu-devices-allocated": "DCU-TPXS300010100401,HCU,1024,10:;",
		})
		_, _, err = DecodePodAllocation(badPrimary, dcuNode, dcuSnap, sel)
		if err == nil {
			t.Fatal("malformed primary silently fell back or succeeded; want decode error")
		}
	})

	t.Run("absent primary falls back to alias and aligns identity to target node", func(t *testing.T) {
		pod := makePod(dcuNode.Name, map[string]string{
			"hami.io/hcu-devices-allocated": "HCU-TPXS300010100401,HCU,1024,50:;",
		})
		kind, slots, err := DecodePodAllocation(pod, dcuNode, dcuSnap, sel)
		if err != nil || kind != HygonDCUDevice || len(slots) != 1 || len(slots[0]) != 1 {
			t.Fatalf("DCU alias fallback = (%q, %+v, %v)", kind, slots, err)
		}
		if slots[0][0].UUID != "DCU-TPXS300010100401" || slots[0][0].Usedmem != 1024 {
			t.Fatalf("DCU alias fallback slot = %+v", slots[0][0])
		}

		modernPod := makePod(hcuDCUNode.Name, map[string]string{
			"hami.io/dcu-devices-allocated": "DCU-TPXS300010100401,HCU,1024,50:;",
		})
		kind, slots, err = DecodePodAllocation(modernPod, hcuDCUNode, dcuSnap, sel)
		if err != nil || kind != HygonHCUDevice || len(slots) != 1 || len(slots[0]) != 1 {
			t.Fatalf("modern HCU under dcu prefix = (%q, %+v, %v)", kind, slots, err)
		}
		if slots[0][0].UUID != "HCU-TPXS300010100401" {
			t.Fatalf("modern HCU canonical UUID = %q, want HCU-TPXS300010100401", slots[0][0].UUID)
		}
	})

	t.Run("custom prefix cutest decodes to canonical HCU identity", func(t *testing.T) {
		pod := makePod(cutestNode.Name, map[string]string{
			"hami.io/cutest-devices-allocated": "CUTEST-3,HCU,4096,25:;",
		})
		kind, slots, err := DecodePodAllocation(pod, cutestNode, cutestSnap, sel)
		if err != nil || kind != HygonHCUDevice || len(slots) != 1 || len(slots[0]) != 1 {
			t.Fatalf("cutest allocation = (%q, %+v, %v)", kind, slots, err)
		}
		if slots[0][0].UUID != "HCU-3" || slots[0][0].Usedmem != 4096 {
			t.Fatalf("cutest slot = %+v, want HCU-3 4096 MiB", slots[0][0])
		}
	})

	t.Run("custom prefix absent primary falls back to hcu alias before dcu", func(t *testing.T) {
		pod := makePod(cutestNode.Name, map[string]string{
			"hami.io/hcu-devices-allocated": "CUTEST-3,HCU,1024,10:;",
			"hami.io/dcu-devices-allocated": "CUTEST-3,HCU,2048,20:;",
		})
		kind, slots, err := DecodePodAllocation(pod, cutestNode, cutestSnap, sel)
		if err != nil || kind != HygonHCUDevice || len(slots) != 1 || len(slots[0]) != 1 {
			t.Fatalf("custom prefix alias fallback = (%q, %+v, %v)", kind, slots, err)
		}
		if slots[0][0].UUID != "HCU-3" || slots[0][0].Usedmem != 1024 {
			t.Fatalf("custom prefix alias fallback slot = %+v, want HCU-3 1024 MiB", slots[0][0])
		}
	})

	t.Run("numeric legacy DCU slot is not rewritten onto numeric HCU serial", func(t *testing.T) {
		migratedNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "migrated-node",
			Labels: map[string]string{"hcu": "on"},
			Annotations: map[string]string{
				HCURegisterAnnos: "HCU-3,4,65520,100,HCU-K100_AI,0,true,7,hami:",
				RegisterAnnos:    "DCU-3,4,32768,100,Z100L,0,true:",
			},
		}}
		pod := makePod(migratedNode.Name, map[string]string{
			"hami.io/dcu-devices-allocated": "DCU-3,HCU,4096,50:;",
		})
		hcuSnap := hygonCatalogWithPrefix(t, "hcu")
		kind, slots, err := DecodePodAllocation(pod, migratedNode, hcuSnap, sel)
		if err != nil || kind != HygonHCUDevice || len(slots) != 1 || len(slots[0]) != 1 {
			t.Fatalf("DecodePodAllocation(migrated legacy slot) = (%q, %+v, %v)", kind, slots, err)
		}
		if slots[0][0].UUID != "DCU-3" {
			t.Fatalf("numeric legacy slot was rewritten to %q, want raw DCU-3", slots[0][0].UUID)
		}
	})

	t.Run("missing catalog marks dual keys ambiguous without summing", func(t *testing.T) {
		pod := makePod(dcuNode.Name, map[string]string{
			"hami.io/dcu-devices-allocated": "DCU-TPXS300010100401,HCU,2048,20:;",
			"hami.io/hcu-devices-allocated": "DCU-TPXS300010100401,HCU,1024,10:;",
		})
		choice := selectPodAllocation(pod, dcuNode, nil, sel)
		if !choice.Found || !choice.Ambiguous {
			t.Fatalf("selectPodAllocation(nil catalog, dual keys) = %+v, want Ambiguous", choice)
		}
		if _, _, err := DecodePodAllocation(pod, dcuNode, nil, sel); err == nil {
			t.Fatal("DecodePodAllocation(nil catalog, dual keys) succeeded, want error")
		}
	})
}

func TestParseSelectorsMatchesProviderSemantics(t *testing.T) {
	hcuNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"hcu": "on"}}}
	unlabeled := &corev1.Node{ObjectMeta: metav1.ObjectMeta{}}

	omitted := ParseSelectors("", "")
	if !omitted.MatchHCU(hcuNode) || omitted.MatchHCU(unlabeled) {
		t.Fatalf("omitted HCU selector should match hcu=on only")
	}
	if !omitted.MatchDCU(hcuNode) || !omitted.MatchDCU(unlabeled) {
		t.Fatalf("omitted DCU selector should match every node like NewHygon")
	}

	bothInvalid := ParseSelectors("broken (", "broken (")
	if bothInvalid.MatchHCU(hcuNode) || bothInvalid.MatchDCU(hcuNode) {
		t.Fatalf("invalid selectors must stay disabled instead of falling back to defaults")
	}
}

func TestLegacyDCUNumericAliasSurvivesIncompleteOrCanceledEnrichment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","isPartial":true,"data":{"resultType":"vector","result":[{"metric":{"minor_number":"3","device_id":"serial-3"},"value":[1700000000,"42"]}]}}`))
	}))
	defer srv.Close()

	client, err := prom.NewClient(srv.URL, time.Second, prom.HTTPConfig{}, log.DefaultLogger)
	if err != nil {
		t.Fatal(err)
	}
	provider := NewHygon(client, log.NewHelper(log.DefaultLogger), "")

	nodeSlot3 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "legacy-dcu-node",
			Annotations: map[string]string{RegisterAnnos: "DCU-3,4,32768,100,DCU-Z100L,0,true:"},
		},
	}
	got, err := provider.FetchDevicesContext(context.Background(), nodeSlot3)
	if err != nil || len(got) != 1 {
		t.Fatalf("FetchDevicesContext(partial) = (%+v, %v), want 1 device", got, err)
	}
	if got[0].ID != "DCU-3" || got[0].AliasId != "legacy-dcu-node-dcu-3" {
		t.Fatalf("partial enrichment device = %+v, want ID=DCU-3 AliasId=legacy-dcu-node-dcu-3", got[0])
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	nodeSlot5 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "legacy-dcu-node",
			Annotations: map[string]string{RegisterAnnos: "DCU-5,4,32768,100,DCU-Z100L,0,true:"},
		},
	}
	got5, err := provider.FetchDevicesContext(canceledCtx, nodeSlot5)
	if err != nil || len(got5) != 1 {
		t.Fatalf("FetchDevicesContext(canceled) = (%+v, %v), want 1 device", got5, err)
	}
	if got5[0].ID != "DCU-5" || got5[0].AliasId != "legacy-dcu-node-dcu-5" {
		t.Fatalf("canceled enrichment device = %+v, want ID=DCU-5 AliasId=legacy-dcu-node-dcu-5", got5[0])
	}
}

func TestLegacyDCUFetchDevicesPreservesNodeAliasWhenPrometheusMissing(t *testing.T) {
	promServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer promServer.Close()
	client, err := prom.NewClient(promServer.URL, time.Second, prom.HTTPConfig{}, log.DefaultLogger)
	if err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "legacy-dcu-node",
			Annotations: map[string]string{
				RegisterAnnos: "DCU-3,4,32768,100,DCU-K100,0,true:",
			},
		},
	}
	provider := NewHygon(client, log.NewHelper(log.DefaultLogger), "")
	devices, err := provider.FetchDevices(node)
	if err != nil || len(devices) != 1 {
		t.Fatalf("FetchDevices() = (%+v, %v), want 1 device", devices, err)
	}
	if devices[0].AliasId != "legacy-dcu-node-dcu-3" || devices[0].Mode != ModeNativeSharing {
		t.Fatalf("device = %+v, want AliasId=legacy-dcu-node-dcu-3 Mode=%q", devices[0], ModeNativeSharing)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "dcu-job",
			Annotations: map[string]string{
				util.AssignedNodeAnnotations:    node.Name,
				"hami.io/dcu-devices-allocated": "DCU-3,DCU,4096,0:;",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}},
	}
	kind, slots, err := DecodePodAllocation(pod, node, nil, ParseSelectors("", ""))
	if err != nil || kind != HygonDCUDevice || len(slots) != 1 || len(slots[0]) != 1 {
		t.Fatalf("DecodePodAllocation() = (%q, %+v, %v)", kind, slots, err)
	}
	if got := slots[0][0]; got.UUID != devices[0].AliasId || got.Usedcores != 0 {
		t.Fatalf("allocation = %+v, want UUID=%q Usedcores=0", got, devices[0].AliasId)
	}
}

func TestHygonSameRegistrationInputs(t *testing.T) {
	base := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "legacy-dcu-node",
			UID:    "uid-dcu-1",
			Labels: map[string]string{"dcu": "on"},
			Annotations: map[string]string{
				RegisterAnnos: "DCU-3,4,32768,100,DCU-K100,0,true:",
			},
		},
	}
	catalog := devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateLoaded, HygonPrefix: "customcu"}}
	p := NewHygonWithConfig(nil, log.NewHelper(log.DefaultLogger), "dcu=on", ParseSelectors("hcu=on", "dcu=on").HCU, catalog)

	for _, tc := range []struct {
		name   string
		mutate func(*corev1.Node)
		want   bool
	}{
		{"identical", func(*corev1.Node) {}, true},
		{"mutex-lock", func(n *corev1.Node) { n.Annotations["hami.io/mutex.lock"] = "2026-12-13T10:00:00Z,default,train-0" }, true},
		{"handshake-dcu", func(n *corev1.Node) { n.Annotations["hami.io/node-handshake-dcu"] = "Reported_2026.12.13 10:00:00" }, true},
		{"unschedulable", func(n *corev1.Node) { n.Spec.Unschedulable = true }, true},
		{"unrelated-label", func(n *corev1.Node) { n.Labels["zone"] = "az1" }, true},
		{"dcu-register-changed", func(n *corev1.Node) { n.Annotations[RegisterAnnos] = "DCU-3,4,65536,100,DCU-K100,0,true:" }, false},
		{"hcu-register-added", func(n *corev1.Node) { n.Annotations[HCURegisterAnnos] = "HCU-1,4,32768,100,DCU-K100,0,true:" }, false},
		{"configured-prefix-added", func(n *corev1.Node) { n.Annotations["hami.io/node-customcu-register"] = "CUSTOMCU-1,4,32768,100,DCU-K100,0,true:" }, false},
		{"hcu-selector-matched", func(n *corev1.Node) { n.Labels["hcu"] = "on" }, false},
		{"dcu-selector-removed", func(n *corev1.Node) { delete(n.Labels, "dcu") }, false},
		{"uid-changed", func(n *corev1.Node) { n.UID = "uid-dcu-2" }, false},
		{"name-changed", func(n *corev1.Node) { n.Name = "legacy-dcu-node-2" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := base.DeepCopy()
			tc.mutate(next)
			if got := p.SameRegistrationInputs(base, next); got != tc.want {
				t.Fatalf("SameRegistrationInputs(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}
