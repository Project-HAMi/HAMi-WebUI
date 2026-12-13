package providerfacts

import (
	"io"
	"math/big"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/hygon"
	"vgpu/internal/provider/metax"
	"vgpu/internal/provider/registry"
	"vgpu/internal/resourceview"
)

func vendorBuild(n *corev1.Node, c *devicecatalog.Snapshot, p podfacts.Inventory, provider string) resourceview.Snapshot {
	return Build([]*corev1.Node{n}, c, p, map[string]labels.Selector{provider: labels.Everything()}, log.NewHelper(log.NewStdLogger(io.Discard)), time.Unix(100, 0), nil, registry.DefaultInventoryDialects())
}
func TestRegisteredVendorIdentityUnitsAndAllocationAssociation(t *testing.T) {
	for _, tc := range []struct {
		provider, key, raw, id, allocationID, source, configKey, countResource, wantMode string
		wantKnownMode                                                                    bool
	}{
		{"HCU", hygon.HCURegisterAnnos, "HCU-serial,8,32768,150,HCU-K100,0,true:", "HCU-serial", "HCU-serial", "HCU", "DCU", "hygon.com/hcunum", hygon.ModeNativeSharing, true},
		{"DCU", hygon.RegisterAnnos, "DCU-0,8,32768,150,DCU-Z100,0,true:", "DCU-0", "node-a-dcu-0", "DCU", "DCU", "hygon.com/dcunum", hygon.ModeNativeSharing, true},
		{"Metax", metax.MetaxSDeviceAnno, `[{"uuid":"metax-uuid","model":"C500","totalDevCount":8,"totalVRam":32768,"totalCompute":150,"healthy":true}]`, "metax-uuid", "metax-uuid", "Metax-SGPU", "Metax-SGPU", "metax-tech.com/sgpu", metax.ModeSGPU, true},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			n := testNode()
			n.Annotations = map[string]string{tc.key: tc.raw}
			n.Status.Capacity = corev1.ResourceList{corev1.ResourceName(tc.countResource): resource.MustParse("8")}
			c := testCatalog()
			c.ResourceNames = map[string]devicecatalog.DeviceResourceNames{tc.configKey: {Count: tc.countResource}}
			p := allocationInventory(t, n)
			for ci := range p.Entries[0].Facts.Containers {
				for si := range p.Entries[0].Facts.Containers[ci].Allocations {
					set := &p.Entries[0].Facts.Containers[ci].Allocations[si]
					set.Source.Source = "hami_annotation:" + tc.source
					for ri := range set.Records {
						r := &set.Records[ri]
						r.DeviceID = tc.allocationID
						r.Resource = tc.source
						if tc.provider == "Metax" {
							r.DeviceID = ""
							r.RawDeviceID = tc.allocationID
						}
					}
				}
			}
			p.Entries[0].Occupancies = podfacts.EffectiveOccupancies(p.Entries[0].Facts)
			s := vendorBuild(n, c, p, tc.provider)
			if len(s.Devices) != 1 {
				t.Fatalf("devices=%d", len(s.Devices))
			}
			d := s.Devices[0]
			if d.Identity.DeviceID != tc.id || d.Kind != "physical" || d.ComputeCapacityShare.Value.Cmp(resource.MustParse("1.5")) != 0 || d.SlotsCapacity.Value.Value() != 8 || d.MemoryCapacityBytes.Value.Value() != 32768*1024*1024 {
				t.Fatalf("identity/unit: %+v", d)
			}
			wantModeState := resourceview.Unknown
			if tc.wantKnownMode {
				wantModeState = resourceview.Known
			}
			if d.Resource != tc.countResource || d.Mode != tc.wantMode || d.States["mode"].State != wantModeState {
				t.Fatalf("resource/mode = (%q, %q, %+v), want (%q, %q, %v)", d.Resource, d.Mode, d.States["mode"], tc.countResource, tc.wantMode, wantModeState)
			}
			if len(d.EffectiveOccupancies) != 1 || d.EffectiveOccupancies[0].MemoryAllocatedBytes.Value.Value() != 5*1024*1024 {
				t.Fatalf("association/peak: %+v", d.EffectiveOccupancies)
			}
			if tc.provider == "Metax" && p.Entries[0].Facts.Containers[0].Allocations[0].Records[0].DeviceID != "" {
				t.Fatal("inventory association mutated ledger")
			}
			if len(s.VerifiedBindings) != 3 {
				t.Fatalf("expected 3 VerifiedDeviceBindings, got %+v", s.VerifiedBindings)
			}
			for _, b := range s.VerifiedBindings {
				if b.PodUID != p.Entries[0].Facts.Metadata.UID || b.Source != "hami_annotation:"+tc.source ||
					b.Device.NodeUID != n.UID || b.Device.DeviceID != tc.id ||
					(tc.provider == "Metax" && b.RawDeviceID != tc.allocationID) {
					t.Fatalf("unexpected VerifiedDeviceBinding: %+v", b)
				}
			}
			n.UID = "replacement"
			replaced := vendorBuild(n, c, p, tc.provider)
			if len(replaced.Devices[0].EffectiveOccupancies) != 0 || len(replaced.VerifiedBindings) != 0 {
				t.Fatal("UID replacement inherited occupancy or verified binding")
			}
		})
	}
}
func TestAscendPhysicalIdentityAndAIcoreUnitsAreIndependent(t *testing.T) {
	for _, word := range []string{"Ascend310P", "Ascend910A", "Ascend910B2", "Ascend910B3", "Ascend910B4", "Ascend910B4-1", "Ascend910C"} {
		t.Run(word, func(t *testing.T) {
			n := testNode()
			n.Annotations = map[string]string{"hami.io/node-register-" + word: `[{"id":"npu-die","type":"` + word + `","count":8,"devmem":65536,"devcore":20,"health":true}]`, "hami-vnpu-core": "false"}
			c := testCatalog()
			c.Ascend = map[string]devicecatalog.AscendModel{word: {CommonWord: word, AICore: 20, ResourceName: "huawei.com/npu"}}
			n.Status.Capacity = corev1.ResourceList{"huawei.com/npu": resource.MustParse("8")}
			s := vendorBuild(n, c, podfacts.Inventory{}, "Ascend")
			if len(s.Devices) != 1 {
				t.Fatal("missing Ascend identity")
			}
			d := s.Devices[0]
			if d.ComputeCapacityShare.Value == nil || d.ComputeCapacityShare.Value.Cmp(resource.MustParse("1")) != 0 || d.Mode != ascend.ModeTemplate {
				t.Fatalf("AIcore confused with percentage: %+v", d.ComputeCapacityShare)
			}
			if word == "Ascend910C" {
				if d.Kind != "unknown" || d.States["kind"].State != resourceview.Unknown {
					t.Fatal("NPU modules became physical cards")
				}
			} else if d.Kind != "physical" {
				t.Fatal("proven physical card denominator lost")
			}
			delete(n.Annotations, "hami-vnpu-core")
			// Without a loaded device-config, an unannotated node never invents mode or capacity units.
			unloaded := &devicecatalog.Snapshot{State: devicecatalog.StateMissing}
			d = vendorBuild(n, unloaded, podfacts.Inventory{}, "Ascend").Devices[0]
			if d.ComputeCapacityShare.Value != nil || d.Mode != "" {
				t.Fatal("unloaded configuration invented registration units/mode")
			}
			// With a loaded device-config, an unannotated node inherits its configured vnpu mode default.
			d = vendorBuild(n, c, podfacts.Inventory{}, "Ascend").Devices[0]
			if d.ComputeCapacityShare.Value == nil || d.ComputeCapacityShare.Value.Cmp(resource.MustParse("1")) != 0 || d.Mode != ascend.ModeTemplate {
				t.Fatalf("loaded configuration default not applied consistently: mode=%q share=%+v", d.Mode, d.ComputeCapacityShare)
			}
			n.Annotations["hami-vnpu-core"] = "false"
			c.Ascend[word] = devicecatalog.AscendModel{CommonWord: word, AICore: 3}
			repeating := vendorBuild(n, c, podfacts.Inventory{}, "Ascend").Devices[0].ComputeCapacityShare
			rat, ok := repeating.Rat()
			if !ok || rat.Cmp(big.NewRat(20, 3)) != 0 {
				t.Fatalf("repeating rational capacity = (%v, %v), want exact 20/3", rat, ok)
			}
		})
	}
}
func TestVendorMissingFieldsPreserveIdentityAndUnknown(t *testing.T) {
	n := testNode()
	n.Annotations = map[string]string{metax.MetaxSDeviceAnno: `[{"uuid":"uuid","model":"C500"}]`}
	d := vendorBuild(n, testCatalog(), podfacts.Inventory{}, "Metax").Devices[0]
	if d.SlotsCapacity.Value != nil || d.MemoryCapacityBytes.Value != nil || d.ComputeCapacityShare.Value != nil || d.Healthy == nil || *d.Healthy {
		t.Fatalf("omitted MetaX fields should keep numerics unknown and omitempty healthy=false: %+v", d)
	}
	n.Annotations = map[string]string{metax.MetaxSDeviceAnno: `[{"uuid":"uuid","model":"C500","healthy":null}]`}
	d = vendorBuild(n, testCatalog(), podfacts.Inventory{}, "Metax").Devices[0]
	if d.Healthy != nil || d.States["health"].State != resourceview.Unknown {
		t.Fatalf("explicit null MetaX healthy must stay unknown: %+v", d)
	}
	n.Annotations = map[string]string{"hami.io/node-register-Ascend910B3": `[{"id":"same","type":"Ascend910B3"}]`, "hami.io/node-register-Ascend910B4": `[{"id":"same","type":"Ascend910B4"}]`}
	s := vendorBuild(n, testCatalog(), podfacts.Inventory{}, "Ascend")
	if len(s.Devices) != 0 || s.Nodes[0].Sources[1].State != resourceview.Unknown {
		t.Fatal("ambiguous model identities selected arbitrarily")
	}
}

func TestDCUOpaqueRegistrationIDDoesNotRequireTelemetryConversion(t *testing.T) {
	n := testNode()
	n.Annotations = map[string]string{hygon.RegisterAnnos: "DCU-opaque-serial,4,32768,100,Z100,0,true,0,hami-core:"}
	s := vendorBuild(n, testCatalog(), podfacts.Inventory{}, "DCU")
	if len(s.Devices) != 1 || s.Devices[0].Identity.DeviceID != "DCU-opaque-serial" || s.Devices[0].UUID != nil {
		t.Fatal("opaque registration lost or became fake telemetry UUID")
	}
	c := testCatalog()
	c.ResourceNames = map[string]devicecatalog.DeviceResourceNames{"DCU": {Count: "hygon.com/dcunum"}}
	n.Status.Capacity = corev1.ResourceList{"hygon.com/dcunum": resource.MustParse("4")}
	p := allocationInventory(t, n)
	p.Entries[0].Facts.Containers[0].Allocations[0].Source.Source = "hami_annotation:DCU"
	p.Entries[0].Facts.Containers[0].Allocations[0].Records[0].DeviceID = "node-a-dcu-opaque-serial"
	p.Entries[0].Occupancies = podfacts.EffectiveOccupancies(p.Entries[0].Facts)
	mismatched := vendorBuild(n, c, p, "DCU")
	if len(mismatched.VerifiedBindings) != 0 || mismatched.Devices[0].AllocationCoverage.Complete {
		t.Fatalf("fabricated opaque DCU alias matched or claimed complete: bindings=%+v cov=%+v", mismatched.VerifiedBindings, mismatched.Devices[0].AllocationCoverage)
	}
}

func TestAscendVerifiedBindingMatchesCommonWordAndModel(t *testing.T) {
	n := testNode()
	n.Annotations = map[string]string{"hami.io/node-register-Ascend910B3": `[{"id":"npu-die-0","type":"Ascend910B3","count":4,"devmem":65536,"devcore":20,"health":true}]`, "hami-vnpu-core": "false"}
	n.Status.Capacity = corev1.ResourceList{"huawei.com/Ascend910B": resource.MustParse("4")}
	c := testCatalog()
	c.Ascend = map[string]devicecatalog.AscendModel{"Ascend910B3": {CommonWord: "Ascend910B3", AICore: 20, ResourceName: "huawei.com/Ascend910B"}}
	p := allocationInventory(t, n)
	p.Entries[0].Facts.Containers[0].Allocations[0].Source.Source = "hami_annotation:Ascend910B3"
	p.Entries[0].Facts.Containers[0].Allocations[0].Records[0].DeviceID = "npu-die-0"
	p.Entries[0].Facts.Containers[0].Allocations[0].Records[0].RawDeviceID = "npu-die-0"
	p.Entries[0].Occupancies = podfacts.EffectiveOccupancies(p.Entries[0].Facts)

	s := vendorBuild(n, c, p, "Ascend")
	if len(s.VerifiedBindings) != 1 || s.VerifiedBindings[0].Device.Provider != "Ascend" || s.VerifiedBindings[0].Device.DeviceID != "npu-die-0" {
		t.Fatalf("expected Ascend VerifiedDeviceBinding, got %+v", s.VerifiedBindings)
	}
}

func TestUnlimitedAllocationRemainsUnknownAtDeviceBoundary(t *testing.T) {
	n := testNode()
	p := allocationInventory(t, n)
	r := &p.Entries[0].Facts.Containers[0].Allocations[0].Records[0]
	unlimited := true
	r.ComputeUnlimited = &unlimited
	r.States = map[string]*viewv1.FieldState{"computeUnlimited": known("hami_annotation_and_node_registration", "container")}
	r.Quantities["compute"] = absent("percent", "hami_annotation_and_node_registration", "container", "unverified")
	p.Entries[0].Occupancies = podfacts.EffectiveOccupancies(p.Entries[0].Facts)
	d := build(n, testCatalog(), p).Devices[0]
	if len(d.EffectiveOccupancies) != 1 || d.EffectiveOccupancies[0].ComputeAllocatedShare.Value != nil {
		t.Fatal("unlimited became zero device occupancy")
	}
}

// MThreads' scheduler resource proves a node has accelerator units. Neither
// advertised slots nor a configured resource name identify physical cards.
func TestMThreadsResourceOnlyNode(t *testing.T) {
	const customName = "custom.example/gpu"
	catalog := testCatalog()
	catalog.ResourceNames = map[string]devicecatalog.DeviceResourceNames{"Mthreads": {Count: customName}}
	for _, name := range []string{"mthreads.com/vgpu", "mthreads.com/gpu", "mthreads.com/sgpu-core", "mthreads.com/sgpu-memory", customName} {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "a"}}
		node.Status.Capacity = corev1.ResourceList{corev1.ResourceName(name): resource.MustParse("16")}
		f := Build([]*corev1.Node{node}, catalog, podfacts.Inventory{}, nil, nil, time.Now(), nil, registry.DefaultInventoryDialects())
		if len(f.Devices) != 0 || len(f.Nodes) != 1 || len(f.Nodes[0].Resources) != 1 || f.Nodes[0].Resources[0].Resource != name {
			t.Fatalf("advertised %s: got %d physical records, pools=%v", name, len(f.Devices), f.Nodes[0].Resources)
		}
	}
}

func TestHygonHCUAndDCUOverlapGroupsViaPhysicalAssociation(t *testing.T) {
	node := testNode()
	node.Annotations = map[string]string{
		hygon.HCURegisterAnnos: "HCU-board-A,4,65536,100,HCU-K100,0,true:",
		hygon.RegisterAnnos:    "DCU-board-A,4,32768,100,DCU-Z100,0,true:DCU-0,4,32768,100,DCU-Z100,0,true:",
	}
	selectors := map[string]labels.Selector{"HCU": labels.Everything(), "DCU": labels.Everything()}
	snap := Build([]*corev1.Node{node}, testCatalog(), podfacts.Inventory{}, selectors, log.NewHelper(log.NewStdLogger(io.Discard)), time.Unix(100, 0), nil, registry.DefaultInventoryDialects())
	inv := resourceview.GroupPhysicalDevices(snap)
	if !inv.UnresolvedOnNode[node.UID] {
		t.Fatal("expected slot-only DCU-0 to be flagged unresolved while HCU is active")
	}
	if len(inv.Groups) != 1 || len(inv.Groups[0].Members) != 2 || inv.Groups[0].Members[0].Identity.Provider != "HCU" {
		t.Fatalf("expected 1 grouped HCU+DCU board preferring HCU first, got %+v", inv.Groups)
	}
	if model, _ := inv.Groups[0].Model(); model != "HCU-K100" {
		t.Fatalf("model = %q, want HCU-K100", model)
	}
}

func TestHygonConfiguredPrefixOwnershipAndBindings(t *testing.T) {
	logger := log.NewHelper(log.NewStdLogger(io.Discard))
	hcuSel, _ := labels.Parse("hcu=on")
	dcuSel, _ := labels.Parse("dcu=on")
	selectors := map[string]labels.Selector{"HCU": hcuSel, "DCU": dcuSel}
	hygonSel := hygon.ParseSelectors("hcu=on", "dcu=on")
	completeProof := func(entity, source string, count int32) *viewv1.Coverage {
		total := count
		return &viewv1.Coverage{
			Entity:   entity,
			Observed: count,
			Total:    &total,
			Complete: true,
			Sources:  []*viewv1.SourceState{{Source: source, State: resourceview.Known}},
		}
	}

	buildWithPod := func(t *testing.T, node *corev1.Node, catalog *devicecatalog.Snapshot, pod *corev1.Pod) (resourceview.Snapshot, podfacts.Inventory) {
		t.Helper()
		var inventory podfacts.Inventory
		if pod != nil {
			dialect := hygon.NewAllocationDialect(hygonSel)
			out := dialect.ExtractPodAllocations(provider.PodAllocationContext{
				Pod:            pod,
				Node:           node,
				Catalog:        catalog,
				ContainerNames: []string{"worker"},
				Logger:         logger,
			})
			facts, err := podfacts.Extract(pod, podfacts.Evidence{
				Allocations:           out.Allocations,
				UnreadableAllocations: out.UnreadableAllocations,
			}, podfacts.Options{Catalog: catalog, ResourceNames: dialect.CatalogResourceNames(catalog)})
			if err != nil {
				t.Fatal(err)
			}
			inventory.Entries = []podfacts.Entry{{Facts: facts, Occupancies: podfacts.EffectiveOccupancies(facts)}}
		}
		inventory.Coverage = completeProof("pod", "shared_pod_informer", int32(len(inventory.Entries)))
		return Build([]*corev1.Node{node}, catalog, inventory, selectors, logger, time.Unix(100, 0), completeProof("node", "shared_node_informer", 1), registry.DefaultInventoryDialects()), inventory
	}

	makeCatalog := func(t *testing.T, prefix string) *devicecatalog.Snapshot {
		t.Helper()
		parsed, err := devicecatalog.Parse([]byte("hygon:\n  resourcePrefix: " + prefix + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		snap := &devicecatalog.Snapshot{}
		snap.LoadParsed(parsed)
		return snap
	}

	t.Run("hcu-only node with resourcePrefix dcu and cutest produces canonical HCU card and verified binding", func(t *testing.T) {
		for _, tc := range []struct {
			prefix, regKey, regRaw, allocKey, allocRaw, resourceKey, wantID, wantAlias string
		}{
			{
				prefix:      "dcu",
				regKey:      hygon.RegisterAnnos,
				regRaw:      "DCU-TPXS300010100401,16,65536,100,DCU-K100_AI,0,true,0,hami-core:",
				allocKey:    "hami.io/dcu-devices-allocated",
				allocRaw:    "DCU-TPXS300010100401,HCU,2048,25:;",
				resourceKey: "hygon.com/dcunum",
				wantID:      "HCU-TPXS300010100401",
				wantAlias:   "DCU-TPXS300010100401",
			},
			{
				prefix:      "cutest",
				regKey:      "hami.io/node-cutest-register",
				regRaw:      "CUTEST-3,16,65536,100,CUTEST-K100_AI,0,true,2,hami-core:",
				allocKey:    "hami.io/cutest-devices-allocated",
				allocRaw:    "CUTEST-3,HCU,4096,50:;",
				resourceKey: "hygon.com/cutestnum",
				wantID:      "HCU-3",
				wantAlias:   "CUTEST-3",
			},
		} {
			t.Run(tc.prefix, func(t *testing.T) {
				catalog := makeCatalog(t, tc.prefix)
				node := testNode()
				node.Labels = map[string]string{"hcu": "on"}
				node.Annotations = map[string]string{tc.regKey: tc.regRaw}
				node.Status.Capacity = corev1.ResourceList{corev1.ResourceName(tc.resourceKey): resource.MustParse("16")}
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "work",
						Namespace:       "default",
						UID:             "pod-1",
						ResourceVersion: "1",
						Annotations: map[string]string{
							"hami.io/vgpu-node": node.Name,
							tc.allocKey:         tc.allocRaw,
						},
					},
					Spec: corev1.PodSpec{
						NodeName: node.Name,
						Containers: []corev1.Container{{
							Name: "worker",
							Resources: corev1.ResourceRequirements{
								Limits: corev1.ResourceList{corev1.ResourceName(tc.resourceKey): resource.MustParse("1")},
							},
						}},
					},
				}
				snap, inventory := buildWithPod(t, node, catalog, pod)
				if len(snap.Devices) != 1 {
					t.Fatalf("devices = %d, want 1", len(snap.Devices))
				}
				dev := snap.Devices[0]
				if dev.Identity.Provider != "HCU" || dev.Identity.DeviceID != tc.wantID {
					t.Fatalf("identity = %+v, want HCU/%s", dev.Identity, tc.wantID)
				}
				if len(dev.BindingAliases) != 1 || dev.BindingAliases[0] != tc.wantAlias {
					t.Fatalf("BindingAliases = %v, want [%s]", dev.BindingAliases, tc.wantAlias)
				}
				if !snap.DeviceCoverage.Complete || !dev.AllocationCoverage.Complete {
					t.Fatalf("coverage incomplete: device=%+v alloc=%+v", snap.DeviceCoverage, dev.AllocationCoverage)
				}
				if len(dev.EffectiveOccupancies) != 1 || len(snap.VerifiedBindings) != 1 {
					t.Fatalf("occupancies=%d bindings=%d, want 1/1", len(dev.EffectiveOccupancies), len(snap.VerifiedBindings))
				}

				// Same-name node UID replacement must not inherit prior pod bindings.
				node.UID = "replacement-uid"
				replaced := Build([]*corev1.Node{node}, catalog, inventory, selectors, logger, time.Unix(100, 0), completeProof("node", "shared_node_informer", 1), registry.DefaultInventoryDialects())
				if len(replaced.VerifiedBindings) != 0 || len(replaced.Devices[0].EffectiveOccupancies) != 0 {
					t.Fatalf("UID replacement kept stale bindings/occupancies: %+v", replaced.VerifiedBindings)
				}
			})
		}
	})

	t.Run("dual-labeled node contending for node-dcu-register stays single DCU card", func(t *testing.T) {
		catalog := makeCatalog(t, "dcu")
		node := testNode()
		node.Labels = map[string]string{"hcu": "on", "dcu": "on"}
		node.Annotations = map[string]string{
			hygon.RegisterAnnos: "DCU-TPXS300010100401,16,65536,100,DCU-K100_AI,0,true,0,hami-core:",
		}
		node.Status.Capacity = corev1.ResourceList{"hygon.com/dcunum": resource.MustParse("16")}
		snap, _ := buildWithPod(t, node, catalog, nil)
		if len(snap.Devices) != 1 || snap.Devices[0].Identity.Provider != "DCU" {
			t.Fatalf("devices = %+v, want single DCU device", snap.Devices)
		}
		if !snap.DeviceCoverage.Complete {
			t.Fatalf("dual-labeled DCU device coverage incomplete: %+v", snap.DeviceCoverage)
		}
	})

	t.Run("unread sibling Hygon registration annotation marks device coverage incomplete", func(t *testing.T) {
		catalog := makeCatalog(t, "dcu")
		for _, tc := range []struct {
			name  string
			annos map[string]string
		}{
			{
				name: "HCU reads node-hcu-register while legacy 7-field node-dcu-register is unread",
				annos: map[string]string{
					hygon.HCURegisterAnnos: "HCU-TPXS01,16,65536,100,HCU-K100_AI,0,true,0,hami-core:",
					hygon.RegisterAnnos:    "DCU-3,4,32768,100,Z100L,0,true:",
				},
			},
			{
				name: "HCU reads node-dcu-register while sibling node-hcu-register is unread",
				annos: map[string]string{
					hygon.RegisterAnnos:    "DCU-TPXS01,16,65536,100,DCU-K100_AI,0,true,0,hami-core:",
					hygon.HCURegisterAnnos: "HCU-TPXS02,16,65536,100,HCU-K100_AI,0,true,1,hami-core:",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "hygon-two-keys",
						UID:         "uid-hygon-two-keys",
						Labels:      map[string]string{"hcu": "on"},
						Annotations: tc.annos,
					},
					Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"hygon.com/dcunum": resource.MustParse("16")}},
				}
				snap, _ := buildWithPod(t, node, catalog, nil)
				if len(snap.Devices) != 1 || snap.Devices[0].Identity.Provider != "HCU" {
					t.Fatalf("devices = %+v, want 1 HCU device", snap.Devices)
				}
				if snap.DeviceCoverage.Complete || snap.Nodes[0].DeviceCoverage.Complete {
					t.Fatalf("unread sibling registration key falsely reported complete coverage: global=%+v node=%+v", snap.DeviceCoverage, snap.Nodes[0].DeviceCoverage)
				}
			})
		}
	})
}
