package data

import (
	"context"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/data/prom"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/hygon"
	"vgpu/internal/provider/nvidia"
	"vgpu/internal/provider/registry"
	"vgpu/internal/provider/util"
	"vgpu/internal/providerfacts"
	"vgpu/internal/resourceview"
)

func factTestPod() *corev1.Pod {
	always := corev1.ContainerRestartPolicyAlways
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "work", Name: "worker", UID: "uid-1", ResourceVersion: "1", CreationTimestamp: metav1.NewTime(time.Unix(100, 0)), Annotations: map[string]string{util.AssignedNodeAnnotations: "node-a", util.SupportDevices[util.NvidiaGPUDevice]: "GPU-a,NVIDIA,2,20:;GPU-a,NVIDIA,3,30:;GPU-a,NVIDIA,1,10:;"}},
		Spec:       corev1.PodSpec{NodeName: "node-a", InitContainers: []corev1.Container{{Name: "sidecar", RestartPolicy: &always}, {Name: "init"}}, Containers: []corev1.Container{{Name: "app"}}, EphemeralContainers: []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug"}, TargetContainerName: "app"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
}
func factRepo(t *testing.T, catalog *mutableCatalog, pod *corev1.Pod) *podRepo {
	t.Helper()
	r := ascendTestRepo(t, catalog, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid", ResourceVersion: "1"}})
	r.facts = podfacts.NewLedger()
	r.factsCatalog = catalog
	r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	r.podLister = listers.NewPodLister(r.podIndexer)
	if pod != nil {
		if err := r.podIndexer.Add(pod); err != nil {
			t.Fatal(err)
		}
	}
	return r
}
func factEntry(t *testing.T, r *podRepo, pod *corev1.Pod) podfacts.Entry {
	t.Helper()
	r.onFactsPod(pod)
	entry, ok := r.facts.Get(pod.UID)
	if !ok {
		t.Fatal("Pod not recorded")
	}
	return entry
}
func TestFactAdapterOccupancyAndSourceBounds(t *testing.T) {
	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	p := factTestPod()
	r := factRepo(t, catalog, p)
	entry := factEntry(t, r, p)
	if len(entry.Facts.Containers[0].Allocations) != 1 {
		t.Fatal("known annotation duplicated as unsupported source")
	}
	if len(entry.Facts.Containers) != 4 || entry.Facts.Candidate != podfacts.CandidateAccelerator || len(entry.Occupancies) != 1 {
		t.Fatalf("lost member/assignment: %+v", entry)
	}
	q := entry.Occupancies[0].Quantities["memory"]
	if !entry.Occupancies[0].Complete || q.Unit != "bytes" || q.Value.Value() != 5*1024*1024 || entry.Occupancies[0].Node != "node-a" {
		t.Fatalf("wrong source/peak/unit: %+v", entry.Occupancies)
	}
	if len(entry.Facts.Containers[3].Allocations) != 0 {
		t.Fatal("ephemeral inherited allocation")
	}
	if entry.Facts.Containers[0].Allocations[0].Records[0].AllocationMode != nil {
		t.Fatal("inferred mode without node registration")
	}
	// A source-local complete stream does not make overall allocation/inventory complete.
	if entry.Facts.Containers[0].States["allocations"].State != resourceview.Unknown || r.facts.Snapshot().Coverage.Complete {
		t.Fatal("claimed global completeness")
	}
	if len(r.data.k8sCl.(*fake.Clientset).Actions()) != 0 {
		t.Fatal("facts made a direct API call")
	}
	for _, tc := range []struct {
		name, raw     string
		wantRecords   bool
		wantCandidate podfacts.Candidate
	}{
		{"truncated", "GPU-a,NVIDIA,2,20:", true, podfacts.CandidateAccelerator},
		{"malformed", "not-a-device", false, podfacts.CandidateUnresolved},
		{"extra slot", "GPU-a,NVIDIA,2,20:;;;;", false, podfacts.CandidateUnresolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := factTestPod()
			p.Annotations[util.SupportDevices[util.NvidiaGPUDevice]] = tc.raw
			r := factRepo(t, catalog, p)
			entry := factEntry(t, r, p)
			if entry.Facts.Candidate != tc.wantCandidate {
				t.Fatalf("candidate = %s", entry.Facts.Candidate)
			}
			set := entry.Facts.Containers[0].Allocations[0]
			if set.Complete || (len(set.Records) > 0) != tc.wantRecords {
				t.Fatalf("bad source completeness: %+v", set)
			}
			for _, row := range entry.Occupancies {
				if row.Complete || row.Quantities["memory"].Value != nil {
					t.Fatal("untrusted slot stream counted as zero/known")
				}
			}
		})
	}
}
func TestFactAdapterDoesNotInferAllocationFromRequestOrBinding(t *testing.T) {
	p := factTestPod()
	p.Annotations = nil
	r := factRepo(t, &mutableCatalog{current: loadedTestCatalog(t)}, p)
	entry := factEntry(t, r, p)
	if len(entry.Occupancies) != 0 || len(entry.Facts.Containers[0].Allocations) != 0 {
		t.Fatal("binding became allocation")
	}
	p.Annotations = map[string]string{util.SupportDevices[util.NvidiaGPUDevice]: "GPU-a,NVIDIA,1,10:;;", "nvidia.com/vgpu-mode": "hami-core"}
	_ = r.podIndexer.Update(p)
	entry = factEntry(t, r, p)
	if len(entry.Occupancies) != 0 || entry.Facts.Candidate != podfacts.CandidateUnresolved {
		t.Fatal("missing assignment context accepted")
	}
	p.Annotations[util.AssignedNodeAnnotations] = "node-a"
	_ = r.podIndexer.Update(p)
	entry = factEntry(t, r, p)
	if record := entry.Facts.Containers[0].Allocations[0].Records[0]; record.RawMode != "hami-core" || record.AllocationMode != nil {
		t.Fatal("requested mode became actual mode")
	}
}
func TestFactAdapterStaleReplayReplacementAndTerminal(t *testing.T) {
	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	p := factTestPod()
	r := factRepo(t, catalog, p)
	factEntry(t, r, p)
	newer := p.DeepCopy()
	newer.ResourceVersion = "2"
	newer.Status.Phase = corev1.PodSucceeded
	_ = r.podIndexer.Update(newer)
	r.onFactsPod(newer)
	r.onFactsPod(p)
	entry, _ := r.facts.Get(p.UID)
	if !entry.Facts.Terminal || len(entry.Facts.Containers) != 4 || len(entry.Occupancies) != 0 {
		t.Fatal("stale replay restored terminal occupancy")
	}
	replacement := p.DeepCopy()
	replacement.UID = "uid-2"
	replacement.ResourceVersion = "3"
	replacement.Annotations = nil
	_ = r.podIndexer.Update(replacement)
	r.onFactsPod(replacement)
	r.onFactsPod(p)
	r.onFactsDelete(cache.DeletedFinalStateUnknown{Obj: p})
	if _, exists := r.facts.Get(p.UID); exists {
		t.Fatal("recreated UID inherited old record")
	}
	if entry, exists := r.facts.Get(replacement.UID); !exists || len(entry.Occupancies) != 0 {
		t.Fatal("old delete removed replacement or inherited occupancy")
	}
	_ = r.podIndexer.Delete(replacement)
	r.onFactsDelete(replacement)
	r.onFactsPod(replacement)
	if len(r.facts.Snapshot().Entries) != 0 {
		t.Fatal("replay revived deleted Pod")
	}
}
func TestFactProductionUsesSharedInformerAndTracksCPU(t *testing.T) {
	p := factTestPod()
	cpu := p.DeepCopy()
	cpu.Name = "cpu"
	cpu.UID = "cpu-uid"
	cpu.Annotations = nil
	client := fake.NewSimpleClientset(p, cpu, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid", ResourceVersion: "1"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	data := &Data{k8sCl: client, informers: informers.NewSharedInformerFactory(client, 0), ctx: ctx}
	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	r, err := NewPodRepo(data, log.NewStdLogger(io.Discard), &conf.Bootstrap{}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	eventually := func(check func() bool) {
		t.Helper()
		if err := wait.PollUntilContextTimeout(context.Background(), time.Millisecond*10, time.Second*3, true, func(context.Context) (bool, error) { return check(), nil }); err != nil {
			t.Fatal(err)
		}
	}
	eventually(func() bool { return len(NewPodFactsLedger(r).Snapshot().Entries) == 2 })
	eventually(func() bool { old, err := r.ListAll(context.Background()); return err == nil && len(old) == 1 })

	lists, watches := 0, 0
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "pods" {
			if action.GetVerb() == "list" {
				lists++
			}
			if action.GetVerb() == "watch" {
				watches++
			}
		}
	}
	if lists != 1 || watches != 1 {
		t.Fatalf("duplicate Pod source: lists=%d watches=%d", lists, watches)
	}
	cpu.ResourceVersion = "2"
	cpu.Status.Phase = corev1.PodSucceeded
	if _, err := client.CoreV1().Pods(cpu.Namespace).Update(context.Background(), cpu, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(func() bool { entry, ok := r.facts.Get(cpu.UID); return ok && entry.Facts.Terminal })
	if err := client.CoreV1().Pods(cpu.Namespace).Delete(context.Background(), cpu.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(func() bool { _, ok := r.facts.Get(cpu.UID); return !ok })
	// A newly configured annotation key is replayed through the same cached UID/RV.
	custom := p.DeepCopy()
	custom.ResourceVersion = "2"
	custom.Annotations = map[string]string{util.AssignedNodeAnnotations: "node-a", "hami.io/PrivateNPU-devices-allocated": "NPU-0,PrivateNPU,8,10:;;"}
	if _, err := client.CoreV1().Pods(custom.Namespace).Update(context.Background(), custom, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(func() bool {
		entry, ok := r.facts.Get(custom.UID)
		return ok && entry.Facts.Metadata.ResourceVersion == "2"
	})
	catalog.set(loadedTestCatalog(t, devicecatalog.AscendModel{CommonWord: "PrivateNPU"}))
	eventually(func() bool {
		entry, ok := r.facts.Get(custom.UID)
		return ok && entry.Facts.Candidate == podfacts.CandidateAccelerator
	})
}
func TestFactAdapterMLUMemoryUnitAndUnknownMetaXAssociation(t *testing.T) {
	for _, tc := range []struct {
		kind, key, device string
		complete          bool
	}{{"MLU", "hami.io/cambricon-mlu-devices-allocated", "node-a-cambricon-mlu-0", true}, {"Metax-SGPU", "hami.io/metax-sgpu-devices-allocated", "raw-device", false}} {
		t.Run(tc.kind, func(t *testing.T) {
			p := factTestPod()
			p.Spec.InitContainers = nil
			p.Annotations = map[string]string{util.AssignedNodeAnnotations: "node-a", tc.key: tc.device + "," + tc.kind + ",2048,50:;"}
			r := factRepo(t, &mutableCatalog{current: loadedTestCatalog(t)}, p)
			entry := factEntry(t, r, p)
			if len(entry.Occupancies) != 1 || entry.Occupancies[0].Complete != tc.complete {
				t.Fatalf("wrong association: %+v", entry)
			}
			record := entry.Facts.Containers[0].Allocations[0].Records[0]
			if record.Quantities["memory"].Value.Value() != 2048*1024*1024 || record.RawDeviceID != tc.device {
				t.Fatal("lost raw identity or converted node units twice")
			}
		})
	}
}
func TestFactAdapterAscendModesAndExactShares(t *testing.T) {
	for _, tc := range []struct {
		name, mode, template, memory string
		total, cores                 int32
		wantMode, wantCompute        string
	}{
		{"ENPU mode", "ENPU", "", "8", 3, 1, "enpu", "10"},
		{"ENPU alias ubs-virt", "ubs-virt", "", "8", 3, 1, "enpu", "10"},
		{"ENPU alias vcann-rt", "vcann-rt", "", "8", 3, 1, "enpu", "10"},
		{"unknown mode stays unknown", "future-mode", "", "8", 3, 1, "", ""},
		{"blank recorded is not whole", "template", "", "8", 3, 1, "", ""},
		{"named exact fraction", "template", "vir", "8", 32, 1, "template", "3.125"},
		{"named repeating fraction", "template", "vir", "8", 3, 1, "template", "100/3"},
		{"whole capacity", "template", "", "64", 32, 1, "whole", "100"},
		{"soft percentage", "hami-core", "", "8", 32, 1, "soft", "10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := loadedTestCatalog(t, devicecatalog.AscendModel{CommonWord: "AscendTest", MemoryAllocatable: 64, AICore: tc.total, Templates: []devicecatalog.AscendTemplate{{Name: "vir", Memory: 8, AICore: tc.cores}}})
			p := factTestPod()
			p.Spec.InitContainers = nil
			p.Annotations = map[string]string{util.AssignedNodeAnnotations: "node-a", "hami.io/AscendTest-devices-allocated": "NPU-0,AscendTest," + tc.memory + ",10:;", ascend.VNPUModeAnnotation: tc.mode, "huawei.com/AscendTest": `[{"UUID":"NPU-0","temp":"` + tc.template + `","memory":` + tc.memory + `}]`}
			r := factRepo(t, &mutableCatalog{current: catalog}, p)
			entry := factEntry(t, r, p)
			record := entry.Facts.Containers[0].Allocations[0].Records[0]
			mode := ""
			if record.AllocationMode != nil {
				mode = *record.AllocationMode
			}
			if mode != tc.wantMode || record.RawMode != tc.mode {
				t.Fatalf("mode=%q raw=%q", mode, record.RawMode)
			}
			q := record.Quantities["compute"]
			if tc.wantCompute == "" {
				if q.Value != nil || q.State.State != resourceview.Unknown {
					t.Fatalf("unknown became a number: %+v", q)
				}
			} else if strings.Contains(tc.wantCompute, "/") {
				wantRat, _ := new(big.Rat).SetString(tc.wantCompute)
				gotRat, ok := q.Rat()
				if !ok || gotRat.Cmp(wantRat) != 0 {
					t.Fatalf("compute rat=(%v, %v) want=%s", gotRat, ok, tc.wantCompute)
				}
			} else if q.Value == nil || q.Value.Cmp(resource.MustParse(tc.wantCompute)) != 0 {
				t.Fatalf("compute=%+v want=%s", q, tc.wantCompute)
			}
			if tc.template != "" && record.Quantities["aiCores"].Value.Value() != int64(tc.cores) {
				t.Fatal("exact AI Cores lost")
			}
		})
	}
}

func TestFactNodeReplayUpdatesModeWithoutPodEvent(t *testing.T) {
	p := factTestPod()
	client := fake.NewSimpleClientset(p, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid", ResourceVersion: "1"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	data := &Data{k8sCl: client, informers: informers.NewSharedInformerFactory(client, 0), ctx: ctx}
	r, err := NewPodRepo(data, log.NewStdLogger(io.Discard), &conf.Bootstrap{}, &mutableCatalog{current: loadedTestCatalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		if err := wait.PollUntilContextTimeout(context.Background(), time.Millisecond*10, time.Second*3, true, func(context.Context) (bool, error) {
			entry, ok := r.facts.Get(p.UID)
			if !ok {
				return false, nil
			}
			record := entry.Facts.Containers[0].Allocations[0].Records[0]
			mode := ""
			if record.AllocationMode != nil {
				mode = *record.AllocationMode
			}
			return mode == want, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check("")
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid", ResourceVersion: "2", Annotations: map[string]string{"hami.io/node-nvidia-register": `[{"id":"GPU-a","count":10,"devmem":16384,"devcore":100,"type":"NVIDIA","mode":"hami-core","health":true}]`}}}
	if _, err := client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	check("soft")
	if err := client.CoreV1().Nodes().Delete(context.Background(), node.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	check("")
}

func TestFactCandidatesUseLoadedCatalogResourceNames(t *testing.T) {
	catalog := loadedTestCatalog(t)
	catalog.Cambricon = &devicecatalog.CambriconConfig{ResourceCountName: "private.example/accelerator"}
	p := factTestPod()
	p.Annotations = nil
	p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"private.example/accelerator": resource.MustParse("1")}
	r := factRepo(t, &mutableCatalog{current: catalog}, p)
	entry := factEntry(t, r, p)
	if entry.Facts.Candidate != podfacts.CandidateAccelerator || len(entry.Occupancies) != 0 {
		t.Fatal("lost configured request or inferred allocation")
	}
}

func TestUnknownAllocatorAnnotationRetainsIncompleteRecognition(t *testing.T) {
	p := factTestPod()
	p.Annotations = map[string]string{"hami.io/mthreads-vgpu-devices-allocated": "card,MTHREADS,4096,0:;"}
	r := factRepo(t, &mutableCatalog{current: loadedTestCatalog(t)}, p)
	f := factEntry(t, r, p).Facts
	if f.Candidate != podfacts.CandidateUnresolved {
		t.Fatalf("unsupported allocation became no accelerator evidence: %s", f.Candidate)
	}
	set := f.Containers[0].Allocations[0]
	if set.Source.State != resourceview.Unknown || set.Source.Reason != "version_unsupported" || len(set.Records) != 0 || set.Complete {
		t.Fatal("unsupported source manufactured facts/completeness")
	}
}
func TestNVIDIAUnlimitedComputeRequiresActualHamiCoreEvidence(t *testing.T) {
	for _, tc := range []struct {
		kind, raw, registration string
		unlimited               bool
		zeroKnown               bool
	}{
		{util.NvidiaGPUDevice, "GPU-a,NVIDIA,4096,0:;", "GPU-a,10,16384,100,T4,0,true:", true, false},
		{util.NvidiaGPUDevice, "GPU-a,NVIDIA,4096,0:;", "", false, true},
		{util.HygonGPUDevice, "DCU-0,DCU,4096,0:;", "", false, true},
	} {
		t.Run(tc.kind+tc.registration, func(t *testing.T) {
			p := factTestPod()
			p.Spec.InitContainers = nil
			p.Spec.EphemeralContainers = nil
			p.Annotations = map[string]string{util.AssignedNodeAnnotations: "node-a", util.SupportDevices[tc.kind]: tc.raw}
			r := factRepo(t, &mutableCatalog{current: loadedTestCatalog(t)}, p)
			node, _ := r.nodeLister.Get("node-a")
			node.Annotations = map[string]string{"hami.io/node-nvidia-register": tc.registration}
			entry := factEntry(t, r, p)
			record := entry.Facts.Containers[0].Allocations[0].Records[0]
			if tc.unlimited {
				if record.ComputeUnlimited == nil || !*record.ComputeUnlimited || record.Quantities["compute"].Value != nil || record.States["computeUnlimited"].State != resourceview.Known {
					t.Fatal("unlimited became known zero/one")
				}
			} else if record.ComputeUnlimited != nil {
				t.Fatal("unlimited inferred without supported mode")
			}
			q := entry.Occupancies[0].Quantities["compute"]
			if tc.zeroKnown && (q.Value == nil || q.Value.Sign() != 0) {
				t.Fatal("unrelated zero altered")
			}
			if tc.unlimited && q.Value != nil {
				t.Fatal("unlimited effective occupancy became zero")
			}
			if record.Quantities["memory"].Value.Value() != 4096*1024*1024 || record.Quantities["slots"].Value.Value() != 1 {
				t.Fatal("unlimited destroyed known allocation dimensions")
			}
		})
	}
}

func TestNVIDIAAllocationShapeUsesRecordsAndSourceEvidence(t *testing.T) {
	for _, tc := range []struct{ name, mode, reservation, request, want string }{
		{"registered software allocation", "hami-core", "", "", "soft"},
		{"request alone", "", "", "hami-core", ""},
		{"MIG registration alone", "mig", "", "", ""},
		{"matched MIG reservation", "mig", `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-a","profile":"1g.5gb","placement":{"start":0,"size":1}}]`, "", "mig"},
		{"conflicting MIG reservation", "hami-core", `[{"containerIndex":0,"deviceIndex":0,"gpuUUID":"GPU-a","profile":"1g.5gb","placement":{"start":0,"size":1}}]`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := factTestPod()
			p.Spec.InitContainers = nil
			p.Annotations = map[string]string{util.AssignedNodeAnnotations: "node-a", util.SupportDevices[util.NvidiaGPUDevice]: "GPU-a,NVIDIA,16384,100:;", "hami.io/vgpu-mig-allocations": tc.reservation, "nvidia.com/vgpu-mode": tc.request}
			r := factRepo(t, &mutableCatalog{current: loadedTestCatalog(t)}, p)
			node, _ := r.nodeLister.Get("node-a")
			if tc.mode != "" {
				node.Annotations = map[string]string{"hami.io/node-nvidia-register": `[{"id":"GPU-a","mode":"` + tc.mode + `"}]`}
			}
			record := factEntry(t, r, p).Facts.Containers[0].Allocations[0].Records[0]
			got := ""
			if record.AllocationMode != nil {
				got = *record.AllocationMode
			}
			if got != tc.want {
				t.Fatalf("shape=%q want=%q", got, tc.want)
			}
			if got == "soft" && record.States["allocationMode"].Source != "hami_annotation_and_node_registration" {
				t.Fatal("software shape hid registration evidence")
			}
		})
	}
}

func TestOnFactsPodAtomicSubmitPreventsLostNodeUID(t *testing.T) {
	t.Run("missing_node_interleaved_with_node_add_and_delete", func(t *testing.T) {
		catalog := &mutableCatalog{current: loadedTestCatalog(t)}
		p := factTestPod()
		p.Spec.InitContainers = nil
		p.Spec.EphemeralContainers = nil
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations:              "node-a",
			util.SupportDevices[util.NvidiaGPUDevice]: "GPU-a,NVIDIA,4096,20:;",
		}

		nodeIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		r := ascendTestRepo(t, catalog)
		r.nodeLister = listers.NewNodeLister(nodeIndexer)
		r.facts = podfacts.NewLedger()
		r.factsCatalog = catalog
		r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
			cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
			factsNodeIndex: func(obj interface{}) ([]string, error) {
				pod, ok := obj.(*corev1.Pod)
				if !ok {
					return nil, nil
				}
				return []string{pod.Spec.NodeName}, nil
			},
		})
		r.podLister = listers.NewPodLister(r.podIndexer)
		if err := r.podIndexer.Add(p); err != nil {
			t.Fatal(err)
		}

		nodeOld := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:              "node-a",
			UID:               "node-old",
			ResourceVersion:   "1",
			CreationTimestamp: metav1.NewTime(time.Unix(50, 0)),
		}}

		// Reproduce the exact race window: outer syncPodFacts observes node==nil and
		// expected==NodeAssignment{}; before it commits, node-old appears, records its
		// UID via onFactsNode, and disappears so outer current() still returns true.
		var attempts atomic.Int32
		r.syncPodFacts(p, func() {
			if attempts.Add(1) == 1 {
				if err := nodeIndexer.Add(nodeOld); err != nil {
					t.Errorf("add nodeOld: %v", err)
				}
				r.onFactsNode(nodeOld)
				if err := nodeIndexer.Delete(nodeOld); err != nil {
					t.Errorf("delete nodeOld: %v", err)
				}
			}
		})

		if got := attempts.Load(); got < 2 {
			t.Fatalf("syncPodFacts attempts = %d, want >= 2 CAS retry after concurrent assignment update", got)
		}
		entry, ok := r.facts.Get(p.UID)
		if !ok {
			t.Fatal("missing pod entry after atomic sync")
		}
		if entry.Assignment.UID != "node-old" {
			t.Fatalf("stale missing-node commit dropped NodeAssignment UID: got %q, want %q", entry.Assignment.UID, "node-old")
		}
		if wantRev := factInputRevision(catalog.Snapshot(), nil); entry.InputRevision != wantRev {
			t.Fatalf("InputRevision = %q, want %q", entry.InputRevision, wantRev)
		}

		// A subsequent replacement node with a new UID must trigger identity_conflict.
		nodeNew := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:              "node-a",
			UID:               "node-new",
			ResourceVersion:   "2",
			CreationTimestamp: metav1.NewTime(time.Unix(200, 0)),
		}}
		if err := nodeIndexer.Add(nodeNew); err != nil {
			t.Fatal(err)
		}
		r.onFactsNode(nodeNew)
		afterReplace, ok := r.facts.Get(p.UID)
		if !ok {
			t.Fatal("missing pod entry after replacement node")
		}
		if afterReplace.Assignment.UID != "node-old" {
			t.Fatalf("replacement node overwrote NodeAssignment UID: got %q, want %q", afterReplace.Assignment.UID, "node-old")
		}
		if len(afterReplace.Occupancies) != 0 || afterReplace.Facts.Containers[0].Allocations[0].Source.Reason != "identity_conflict" {
			t.Fatalf("replacement node did not trigger identity_conflict: occupancies=%+v source=%+v",
				afterReplace.Occupancies, afterReplace.Facts.Containers[0].Allocations[0].Source)
		}
	})

	t.Run("concurrent_node_pod_and_read_repair_race", func(t *testing.T) {
		catalog := &mutableCatalog{current: loadedTestCatalog(t)}
		p := factTestPod()
		p.Spec.InitContainers = nil
		p.Spec.EphemeralContainers = nil
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations:              "node-a",
			util.SupportDevices[util.NvidiaGPUDevice]: "GPU-a,NVIDIA,4096,20:;",
		}
		nodeOld := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:              "node-a",
			UID:               "node-old",
			ResourceVersion:   "1",
			CreationTimestamp: metav1.NewTime(time.Unix(50, 0)),
		}}
		client := newResourceTestClient(nodeOld, p)
		r, _ := startResourceTestSource(t, client, catalog, map[string]string{"NVIDIA": ""})
		awaitContinuity(t, func() bool {
			return r.facts.NodeAssignment(p.UID).UID == "node-old"
		})

		nodeIndexer := r.data.informers.Core().V1().Nodes().Informer().GetIndexer()
		var wg sync.WaitGroup
		var lostUID atomic.Bool
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for j := 0; j < 60; j++ {
					switch id {
					case 0:
						r.onFactsPod(p)
					case 1:
						r.onFactsNode(nodeOld)
					case 2:
						_, _ = r.ListPodOwnerMeta(context.Background())
					case 3:
						_ = nodeIndexer.Delete(nodeOld)
						r.onFactsPod(p)
						_ = nodeIndexer.Add(nodeOld)
						r.onFactsNode(nodeOld)
					}
					if uid := r.facts.NodeAssignment(p.UID).UID; uid != "node-old" {
						lostUID.Store(true)
					}
				}
			}(i)
		}
		wg.Wait()
		if lostUID.Load() || r.facts.NodeAssignment(p.UID).UID != "node-old" {
			t.Fatalf("concurrent updates lost NodeAssignment UID: final=%+v", r.facts.NodeAssignment(p.UID))
		}
	})
}

func TestFactCandidatesIncludeMemoryPercentageAndNodeResourcesFromCatalog(t *testing.T) {
	catalog := loadedTestCatalog(t)
	catalog.ResourceNames = map[string]devicecatalog.DeviceResourceNames{
		"NVIDIA": {Count: "custom.io/gpu", MemoryPercentage: "custom.io/gpumem-pct"},
	}
	catalog.NodeResourceNames = map[string]bool{"iluvatar.ai/MR-V100-vgpu": true}

	if !nvidia.NewInventoryDialect().OwnsResource("custom.io/gpu", catalog) ||
		!nvidia.NewInventoryDialect().OwnsResource("custom.io/gpumem-pct", catalog) {
		t.Fatal("NVIDIA dialect must own custom keys loaded from device-config")
	}

	for _, resName := range []corev1.ResourceName{"custom.io/gpumem-pct", "iluvatar.ai/MR-V100-vgpu"} {
		p := factTestPod()
		p.Annotations = nil
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{resName: resource.MustParse("1")}
		r := factRepo(t, &mutableCatalog{current: catalog}, p)
		entry := factEntry(t, r, p)
		if entry.Facts.Candidate != podfacts.CandidateAccelerator {
			t.Fatalf("resource %q not recognized as accelerator candidate: %s", resName, entry.Facts.Candidate)
		}
	}
}

type testLogFunc func(log.Level, ...interface{}) error

func (f testLogFunc) Log(level log.Level, kv ...interface{}) error { return f(level, kv...) }

type gatedCatalogSource struct {
	*mutableCatalog
	pending         atomic.Bool
	started, resume chan struct{}
}

func (g *gatedCatalogSource) Snapshot() *devicecatalog.Snapshot {
	s := g.mutableCatalog.Snapshot()
	if g.pending.CompareAndSwap(true, false) {
		close(g.started)
		<-g.resume
	}
	return s
}

func TestHygonPrimaryFirstAllocationParityAndCatalogRefresh(t *testing.T) {
	parseCatalog := func(t *testing.T, yamlText string) *devicecatalog.Snapshot {
		t.Helper()
		parsed, err := devicecatalog.Parse([]byte(yamlText))
		if err != nil {
			t.Fatal(err)
		}
		snap := &devicecatalog.Snapshot{}
		snap.LoadParsed(parsed)
		return snap
	}

	dcuSnap := parseCatalog(t, "hygon:\n  resourcePrefix: dcu\n")
	hcuSnap := parseCatalog(t, "hygon:\n  resourcePrefix: hcu\n")

	t.Run("dual-key pod selects active primary in both decodePodInfo and hamiFactEvidence without version_unsupported", func(t *testing.T) {
		p := factTestPod()
		p.Spec.InitContainers = nil
		p.Spec.EphemeralContainers = nil
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"hygon.com/dcunum": resource.MustParse("1")}
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations:    "node-a",
			"hami.io/dcu-devices-allocated": "DCU-TPXS300010100401,HCU,2048,20:;",
			"hami.io/hcu-devices-allocated": "DCU-TPXS300010100401,HCU,1024,10:;",
		}
		r := factRepo(t, &mutableCatalog{current: dcuSnap}, p)
		node, _ := r.nodeLister.Get("node-a")
		node.Labels = map[string]string{"dcu": "on"}
		node.Annotations = map[string]string{"hami.io/node-dcu-register": "DCU-TPXS300010100401,16,65536,100,DCU-K100_AI,0,true,0,hami-core:"}

		entry := factEntry(t, r, p)
		if len(entry.Facts.Containers[0].Allocations) != 1 {
			t.Fatalf("fact allocations = %+v, want exactly 1 source (no version_unsupported)", entry.Facts.Containers[0].Allocations)
		}
		set := entry.Facts.Containers[0].Allocations[0]
		if set.Source.Source != "hami_annotation:DCU" || set.Source.State != resourceview.Known || len(set.Records) != 1 {
			t.Fatalf("unexpected fact allocation set: %+v", set)
		}
		if got := set.Records[0].Quantities["memory"].Value.Value(); got != 2048*1024*1024 {
			t.Fatalf("fact memory = %d, want 2048 MiB", got)
		}

		podInfo := r.decodePodInfo(p, node, dcuSnap)
		if len(podInfo.Ctrs) != 1 || len(podInfo.Ctrs[0].ContainerDevices) != 1 || podInfo.Ctrs[0].ContainerDevices[0].Usedmem != 2048 {
			t.Fatalf("legacy decodePodInfo double-counted or missed primary: %+v", podInfo.Ctrs)
		}
	})

	t.Run("empty or malformed primary key never falls back to alias", func(t *testing.T) {
		for _, tc := range []struct {
			name, primaryRaw string
			wantKnown        bool
		}{
			{"empty primary", "", true},
			{"malformed primary", "corrupt-record", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := factTestPod()
				p.Spec.InitContainers = nil
				p.Spec.EphemeralContainers = nil
				p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"hygon.com/dcunum": resource.MustParse("1")}
				p.Annotations = map[string]string{
					util.AssignedNodeAnnotations:    "node-a",
					"hami.io/dcu-devices-allocated": tc.primaryRaw,
					"hami.io/hcu-devices-allocated": "DCU-TPXS300010100401,HCU,1024,10:;",
				}
				r := factRepo(t, &mutableCatalog{current: dcuSnap}, p)
				node, _ := r.nodeLister.Get("node-a")
				node.Labels = map[string]string{"dcu": "on"}
				node.Annotations = map[string]string{"hami.io/node-dcu-register": "DCU-TPXS300010100401,16,65536,100,DCU-K100_AI,0,true,0,hami-core:"}

				entry := factEntry(t, r, p)
				set := entry.Facts.Containers[0].Allocations[0]
				if len(set.Records) != 0 {
					t.Fatalf("%s fell back to alias: %+v", tc.name, set.Records)
				}
				if tc.wantKnown && len(entry.Facts.UnreadableAllocations) == 0 {
					t.Fatalf("empty primary with resource request must record unreadable hint")
				}
				if !tc.wantKnown && set.Source.State != resourceview.Unknown {
					t.Fatalf("malformed primary state = %q, want unknown", set.Source.State)
				}
				podInfo := r.decodePodInfo(p, node, dcuSnap)
				for _, ctr := range podInfo.Ctrs {
					if len(ctr.ContainerDevices) != 0 {
						t.Fatalf("%s legacy decodePodInfo fell back to alias: %+v", tc.name, podInfo.Ctrs)
					}
				}
			})
		}
	})

	t.Run("missing catalog marks conflicting hcu and dcu keys unverified", func(t *testing.T) {
		p := factTestPod()
		p.Spec.InitContainers = nil
		p.Spec.EphemeralContainers = nil
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations:    "node-a",
			"hami.io/dcu-devices-allocated": "DCU-TPXS300010100401,HCU,2048,20:;",
			"hami.io/hcu-devices-allocated": "HCU-TPXS300010100401,HCU,1024,10:;",
		}
		r := factRepo(t, &mutableCatalog{current: &devicecatalog.Snapshot{State: devicecatalog.StateMissing}}, p)
		node, _ := r.nodeLister.Get("node-a")

		entry := factEntry(t, r, p)
		if entry.Facts.Candidate != podfacts.CandidateUnresolved {
			t.Fatalf("candidate = %s, want unresolved", entry.Facts.Candidate)
		}
		set := entry.Facts.Containers[0].Allocations[0]
		if set.Source.State != resourceview.Unknown || set.Source.Reason != "unverified" || len(set.Records) != 0 {
			t.Fatalf("conflicting keys without catalog = %+v", set)
		}
		podInfo := r.decodePodInfo(p, node, &devicecatalog.Snapshot{State: devicecatalog.StateMissing})
		for _, ctr := range podInfo.Ctrs {
			if len(ctr.ContainerDevices) != 0 {
				t.Fatalf("legacy decodePodInfo without catalog summed conflicting keys: %+v", podInfo.Ctrs)
			}
		}
	})

	t.Run("catalog hygon prefix switch refreshes cached pod allocations", func(t *testing.T) {
		p := factTestPod()
		p.Spec.InitContainers = nil
		p.Spec.EphemeralContainers = nil
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations:    "node-a",
			"hami.io/dcu-devices-allocated": "DCU-TPXS300010100401,HCU,2048,20:;",
			"hami.io/hcu-devices-allocated": "HCU-TPXS300010100401,HCU,1024,10:;",
		}
		cat := &mutableCatalog{current: hcuSnap}
		r := factRepo(t, cat, p)
		r.ascend.Catalog = cat
		node, _ := r.nodeLister.Get("node-a")
		node.Labels = map[string]string{"hcu": "on"}
		node.Annotations = map[string]string{
			"hami.io/node-hcu-register": "HCU-TPXS300010100401,16,65536,100,HCU-K100_AI,0,true,0,hami-core:",
			"hami.io/node-dcu-register": "DCU-TPXS300010100401,16,65536,100,DCU-K100_AI,0,true,0,hami-core:",
		}
		r.addPod(context.Background(), p)
		r.mutex.RLock()
		beforeMem := r.pods[p.UID].Ctrs[0].ContainerDevices[0].Usedmem
		r.mutex.RUnlock()
		if beforeMem != 1024 {
			t.Fatalf("before prefix switch memory = %d, want 1024", beforeMem)
		}

		cat.current = dcuSnap
		r.onCatalogChange(hcuSnap, dcuSnap)
		r.mutex.RLock()
		afterMem := r.pods[p.UID].Ctrs[0].ContainerDevices[0].Usedmem
		r.mutex.RUnlock()
		if afterMem != 2048 {
			t.Fatalf("after prefix switch memory = %d, want 2048", afterMem)
		}
	})

	t.Run("stale concurrent addPod decode cannot overwrite newer catalog replay", func(t *testing.T) {
		p := factTestPod()
		p.Spec.InitContainers = nil
		p.Spec.EphemeralContainers = nil
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations:    "node-a",
			"hami.io/hcu-devices-allocated": "HCU-serial,HCU,1024,10:;",
			"hami.io/dcu-devices-allocated": "DCU-serial,HCU,2048,10:;",
		}
		cat := &mutableCatalog{current: hcuSnap}
		r := factRepo(t, cat, p)
		r.ascend.Catalog = cat
		node, _ := r.nodeLister.Get("node-a")
		node.Labels = map[string]string{"hcu": "on"}
		node.Annotations = map[string]string{
			"hami.io/node-hcu-register": "HCU-serial,4,65520,100,HCU-K100_AI,0,true,7,hami:",
			"hami.io/node-dcu-register": "DCU-serial,4,65520,100,DCU-K100_AI,0,true,7,hami:",
		}
		started := make(chan struct{})
		release := make(chan struct{})
		var blockedOnce atomic.Bool
		r.log = log.NewHelper(testLogFunc(func(_ log.Level, kv ...interface{}) error {
			if strings.Contains(fmt.Sprint(kv...), "Decoded pod annos:") && blockedOnce.CompareAndSwap(false, true) {
				close(started)
				<-release
			}
			return nil
		}))

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.addPod(context.Background(), p)
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("initial addPod decode did not block as expected")
		}
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()

		cat.set(dcuSnap)
		r.onCatalogChange(hcuSnap, dcuSnap)
		close(release)
		<-done

		list, err := r.ListAll(context.Background())
		if err != nil || len(list) != 1 || len(list[0].ContainerDevices) != 1 {
			t.Fatalf("ListAll() = (%+v, %v)", list, err)
		}
		if got := list[0].ContainerDevices[0].Usedmem; got != 2048 {
			t.Fatalf("stale addPod overwrote catalog replay: got %d MiB, want 2048 MiB", got)
		}
	})

	t.Run("migrated node numeric DCU slot does not bind onto numeric HCU serial", func(t *testing.T) {
		p := factTestPod()
		p.Spec.InitContainers = nil
		p.Spec.EphemeralContainers = nil
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations:    "node-a",
			"hami.io/dcu-devices-allocated": "DCU-3,HCU,4096,50:;",
		}
		cat := &mutableCatalog{current: hcuSnap}
		r := factRepo(t, cat, p)
		node, _ := r.nodeLister.Get("node-a")
		node.Labels = map[string]string{"hcu": "on"}
		node.Annotations = map[string]string{
			"hami.io/node-hcu-register": "HCU-3,4,65520,100,HCU-K100_AI,0,true,7,hami:",
			"hami.io/node-dcu-register": "DCU-3,4,32768,100,Z100L,0,true:",
		}
		_ = factEntry(t, r, p)
		sel := map[string]labels.Selector{
			"HCU": labels.SelectorFromSet(labels.Set{"hcu": "on"}),
			"DCU": labels.SelectorFromSet(labels.Set{"dcu": "on"}),
		}
		snap := providerfacts.Build([]*corev1.Node{node}, cat.Snapshot(), r.facts.Snapshot(), sel, r.log, time.Now(), nil, registry.DefaultInventoryDialects())
		if len(snap.VerifiedBindings) != 0 {
			t.Fatalf("legacy numeric slot bound onto numeric HCU serial: %+v", snap.VerifiedBindings)
		}
	})

	t.Run("missing catalog ambiguous dual keys mark both HCU and DCU cards unreadable", func(t *testing.T) {
		p := factTestPod()
		p.Spec.InitContainers = nil
		p.Spec.EphemeralContainers = nil
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations:    "node-a",
			"hami.io/hcu-devices-allocated": "HCU-holder,HCU,1024,50:;",
			"hami.io/dcu-devices-allocated": "DCU-0,HCU,4096,50:;",
		}
		cat := &mutableCatalog{current: &devicecatalog.Snapshot{State: devicecatalog.StateMissing}}
		r := factRepo(t, cat, p)
		node, _ := r.nodeLister.Get("node-a")
		node.Labels = map[string]string{"hcu": "on", "dcu": "on"}
		node.Annotations = map[string]string{
			"hami.io/node-hcu-register": "HCU-holder,4,65520,100,HCU-K100_AI,0,true,7,hami:",
			"hami.io/node-dcu-register": "DCU-0,4,32768,100,Z100L,0,true:",
		}
		entry := factEntry(t, r, p)
		holders := biz.NodeHolders{UnreadableAllocations: entry.Facts.UnreadableAllocations}
		affected := holders.UnreadableDeviceIDs([]*biz.DeviceInfo{
			{NodeName: node.Name, NodeUid: string(node.UID), Id: "public-hcu", AliasId: "HCU-holder", Provider: "HCU"},
			{NodeName: node.Name, NodeUid: string(node.UID), Id: "public-dcu", AliasId: "node-a-dcu-0", Provider: "DCU"},
			{NodeName: node.Name, NodeUid: string(node.UID), Id: "public-gpu", AliasId: "GPU-0", Provider: "NVIDIA"},
		}, node.Name, string(node.UID))
		if !affected["public-hcu"] || !affected["public-dcu"] || affected["public-gpu"] {
			t.Fatalf("unexpected unreadable coverage: %v (hints=%+v)", affected, holders.UnreadableAllocations)
		}
	})

	t.Run("pre-binding pod shares node evidence across ListAll and facts", func(t *testing.T) {
		p := factTestPod()
		p.Spec.NodeName = ""
		p.Status.Phase = corev1.PodPending
		p.Spec.InitContainers = nil
		p.Spec.EphemeralContainers = nil
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations:    "node-a",
			"hami.io/dcu-devices-allocated": "DCU-3,HCU,2048,50:;",
		}
		cat := &mutableCatalog{current: dcuSnap}
		r := factRepo(t, cat, p)
		r.ascend.Catalog = cat
		node, _ := r.nodeLister.Get("node-a")
		node.Labels = map[string]string{"hcu": "on"}
		node.Annotations = map[string]string{
			"hami.io/node-dcu-register": "DCU-3,4,65520,100,DCU-K100_AI,0,true,7,hami:",
		}
		entry := factEntry(t, r, p)
		r.addPod(context.Background(), p)
		r.mutex.RLock()
		gotCtr := r.pods[p.UID].Ctrs[0]
		r.mutex.RUnlock()
		gotDev := gotCtr.ContainerDevices[0]
		set := entry.Facts.Containers[0].Allocations[0]
		if gotDev.UUID != set.Records[0].DeviceID || gotDev.UUID != "HCU-3" || gotDev.Vendor != "HCU" {
			t.Fatalf("pre-binding divergence: legacy=(%s, %s) facts=(%s, %s)", gotDev.UUID, gotDev.Vendor, set.Records[0].DeviceID, set.Source.Source)
		}
		if gotCtr.NodeUID != "" {
			t.Fatalf("pre-binding container unexpectedly set NodeUID=%q", gotCtr.NodeUID)
		}
	})

	t.Run("omitted and explicit DCU selectors preserve modern HCU ownership and legacy DCU discovery", func(t *testing.T) {
		remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"node":"node-a","device_id":"legacy-serial","minor_number":"3"},"value":[155,"42"]}]}}`)
		}))
		defer remote.Close()
		promClient, err := prom.NewClient(remote.URL, time.Second, prom.HTTPConfig{}, log.NewStdLogger(io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		const newSerial = "T8R1380013061601"
		const newWire = "DCU-" + newSerial + ",4,65520,100,DCU-K100_AI,0,true,0,hami:"
		const legacyWire = "DCU-3,4,65536,100,Z100L,0,true:"
		now := time.Unix(156, 0)
		sample := provider.TelemetrySample{
			Labels:   map[string]string{"__name__": "hcu_utilizationrate", "node": "node-a", "device_id": newSerial, "minor_number": "0", "name": "K100_AI", "job": "hcu", "instance": "exporter:16080"},
			Value:    10,
			SampleAt: now,
		}
		targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{
			{Job: "hcu", Instance: "exporter:16080"}: {TargetLabels: map[string]string{"node": "node-a"}},
		}

		for _, tc := range []struct {
			name        string
			rawSel      map[string]string
			nodeLabels  map[string]string
			wire        string
			rawAlloc    string
			wantKind    string
			wantInvID   string
			wantAllocID string
			wantHCURead bool
		}{
			{"omitted DCU selector on modern hcu=on node", nil, map[string]string{"hcu": "on"}, newWire, "DCU-" + newSerial, "HCU", newSerial, "HCU-" + newSerial, true},
			{"blank DCU selector on modern hcu=on node", map[string]string{biz.HygonGPUDevice: ""}, map[string]string{"hcu": "on"}, newWire, "DCU-" + newSerial, "HCU", newSerial, "HCU-" + newSerial, true},
			{"explicit dcu=on on modern hcu=on node", map[string]string{biz.HygonGPUDevice: "dcu=on"}, map[string]string{"hcu": "on"}, newWire, "DCU-" + newSerial, "HCU", newSerial, "HCU-" + newSerial, true},
			{"explicit dcu=on dual-labeled node defers to DCU", map[string]string{biz.HygonGPUDevice: "dcu=on"}, map[string]string{"hcu": "on", "dcu": "on"}, newWire, "DCU-" + newSerial, "DCU", "DCU-" + newSerial, "DCU-" + newSerial, false},
			{"omitted DCU selector still discovers unlabeled legacy DCU node", nil, nil, legacyWire, "DCU-3", "DCU", "legacy-serial", "node-a-dcu-3", false},
			{"omitted DCU selector keeps rollout-labeled 7-field legacy DCU node in DCU", nil, map[string]string{"hcu": "on", "dcu": "on"}, legacyWire, "DCU-3", "DCU", "legacy-serial", "node-a-dcu-3", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				logger := log.NewStdLogger(io.Discard)
				catalog := devicecatalog.Static{Current: dcuSnap}
				providers := NewNodeProviders(&Data{promCl: promClient}, tc.rawSel, logger, catalog)
				selectors := map[string]labels.Selector{}
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
					Name: "node-a", UID: "node-uid", ResourceVersion: "1",
					Labels:      tc.nodeLabels,
					Annotations: map[string]string{"hami.io/node-dcu-register": tc.wire},
				}}
				var listCount int
				var listKind, listID string
				for _, p := range providers {
					selectors[p.GetProvider()] = p.selector
					if (p.GetProvider() != biz.HygonHCUDevice && p.GetProvider() != biz.HygonGPUDevice) || !p.selector.Matches(labels.Set(node.Labels)) {
						continue
					}
					cards, err := p.FetchDevices(node)
					if err != nil {
						t.Fatalf("FetchDevices(%s) error = %v", p.GetProvider(), err)
					}
					listCount += len(cards)
					if len(cards) > 0 {
						listKind, listID = p.GetProvider(), cards[0].ID
					}
				}
				if listCount != 1 || listKind != tc.wantKind || listID != tc.wantInvID {
					t.Fatalf("legacy inventory = (%d, %s, %q), want (1, %s, %q)", listCount, listKind, listID, tc.wantKind, tc.wantInvID)
				}

				p := factTestPod()
				p.Spec.InitContainers = nil
				p.Spec.EphemeralContainers = nil
				p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"hygon.com/dcunum": resource.MustParse("1")}
				p.Annotations = map[string]string{
					util.AssignedNodeAnnotations:    node.Name,
					"hami.io/dcu-devices-allocated": tc.rawAlloc + ",HCU,2048,10:;",
				}
				repo := &podRepo{
					log:            log.NewHelper(logger),
					hygonSelectors: hygon.ParseSelectors(tc.rawSel[biz.HygonHCUDevice], tc.rawSel[biz.HygonGPUDevice]),
				}
				evidence, options := repo.hamiFactEvidence(p, node, dcuSnap)
				facts, err := podfacts.Extract(p, evidence, options)
				if err != nil {
					t.Fatal(err)
				}
				ledger := podfacts.NewLedger()
				ledger.Put(facts, func() bool { return true })
				built := providerfacts.Build([]*corev1.Node{node}, dcuSnap, ledger.Snapshot(), selectors, repo.log, now, nil, registry.DefaultInventoryDialects())
				if len(built.Devices) != 1 || built.Devices[0].Identity.Provider != tc.wantKind || len(built.VerifiedBindings) != 1 {
					t.Fatalf("fact parity failed: devices=%+v bindings=%+v", built.Devices, built.VerifiedBindings)
				}
				decKind, decSlots, err := hygon.DecodePodAllocation(p, node, dcuSnap, repo.hygonSelectors)
				if err != nil || decKind != tc.wantKind || len(decSlots) != 1 || len(decSlots[0]) != 1 || decSlots[0][0].UUID != tc.wantAllocID {
					t.Fatalf("DecodePodAllocation parity failed: kind=%q slots=%+v err=%v want=(%q, %q)", decKind, decSlots, err, tc.wantKind, tc.wantAllocID)
				}
				dialect := hygon.NewDCUTelemetryDialect()
				if built.Devices[0].Identity.Provider == biz.HygonHCUDevice {
					dialect = hygon.NewHCUTelemetryDialect()
				}
				reading := dialect.ReadDevice(built.Devices[0], provider.TelemetryRawFamilies{"hcu_utilizationrate": {sample}}, now, nil, targets).Util
				if (reading.Err == nil) != tc.wantHCURead {
					t.Fatalf("HCU telemetry reading = (%v, %v), wantPresent=%v", reading.Selection.Value, reading.Err, tc.wantHCURead)
				}
			})
		}
	})

	t.Run("deleted node replay reuses cache without per-pod API reads", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		nodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		pods := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
			cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
			factsNodeIndex:       func(obj interface{}) ([]string, error) { return []string{obj.(*corev1.Pod).Spec.NodeName}, nil },
		})
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gone", UID: "node-uid"}}
		for i := range 32 {
			pod := factTestPod()
			pod.Name = fmt.Sprintf("worker-%d", i)
			pod.UID = k8stypes.UID(fmt.Sprintf("uid-%d", i))
			pod.Spec.InitContainers = nil
			pod.Spec.EphemeralContainers = nil
			pod.Spec.NodeName = node.Name
			pod.Annotations = map[string]string{
				util.AssignedNodeAnnotations:    node.Name,
				"hami.io/hcu-devices-allocated": "HCU-serial,HCU,1024,10:;",
			}
			if err := pods.Add(pod); err != nil {
				t.Fatal(err)
			}
		}
		catalog := devicecatalog.Static{Current: hcuSnap}
		repo := &podRepo{
			data:         &Data{k8sCl: client},
			log:          log.NewHelper(log.NewStdLogger(io.Discard)),
			facts:        podfacts.NewLedger(),
			factsCatalog: catalog,
			pods:         map[k8stypes.UID]*biz.PodInfo{},
			podIndexer:   pods,
			podLister:    listers.NewPodLister(pods),
			nodeLister:   listers.NewNodeLister(nodes),
			ascend:       ascend.Decoder{Catalog: catalog},
		}
		repo.onFactsNode(cache.DeletedFinalStateUnknown{Key: node.Name, Obj: node})
		for _, action := range client.Actions() {
			if action.Matches("get", "nodes") {
				t.Fatalf("deleted node replay performed live GET /nodes API call: %+v", action)
			}
		}
	})

	t.Run("initial decode retries instead of dropping on concurrent node RV or unrelated catalog update", func(t *testing.T) {
		pauseFirstDecode := func(t *testing.T, r *podRepo, p *corev1.Pod) func() {
			t.Helper()
			started := make(chan struct{})
			release := make(chan struct{})
			var once atomic.Bool
			r.log = log.NewHelper(testLogFunc(func(_ log.Level, kv ...interface{}) error {
				if strings.Contains(fmt.Sprint(kv...), "Decoded pod annos:") && once.CompareAndSwap(false, true) {
					close(started)
					<-release
				}
				return nil
			}))
			done := make(chan struct{})
			go func() { defer close(done); r.addPod(context.Background(), p) }()
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
				<-done
			})
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("initial decode never entered gate")
			}
			return func() { close(release); <-done }
		}

		t.Run("non-hygon pod survives same-node RV bump", func(t *testing.T) {
			p := factTestPod()
			cat := &mutableCatalog{current: hcuSnap}
			r := factRepo(t, cat, p)
			r.ascend.Catalog = cat
			node, _ := r.nodeLister.Get("node-a")
			nodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			_ = nodes.Add(node)
			r.nodeLister = listers.NewNodeLister(nodes)
			r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
				cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
				factsNodeIndex:       func(obj interface{}) ([]string, error) { return []string{obj.(*corev1.Pod).Spec.NodeName}, nil },
			})
			_ = r.podIndexer.Add(p)
			r.podLister = listers.NewPodLister(r.podIndexer)

			resume := pauseFirstDecode(t, r, p)
			updated := node.DeepCopy()
			updated.ResourceVersion = "2"
			_ = nodes.Update(updated)
			r.onFactsNode(updated)
			resume()

			list, err := r.ListAll(context.Background())
			if err != nil || len(list) != 1 {
				t.Fatalf("non-hygon pod dropped on concurrent node RV bump: list=%+v err=%v", list, err)
			}
		})

		t.Run("non-hygon pod retries cleanly on concurrent node registration update", func(t *testing.T) {
			p := factTestPod()
			cat := &mutableCatalog{current: hcuSnap}
			r := factRepo(t, cat, p)
			r.ascend.Catalog = cat
			node, _ := r.nodeLister.Get("node-a")
			nodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			_ = nodes.Add(node)
			r.nodeLister = listers.NewNodeLister(nodes)
			r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
				cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
				factsNodeIndex:       func(obj interface{}) ([]string, error) { return []string{obj.(*corev1.Pod).Spec.NodeName}, nil },
			})
			_ = r.podIndexer.Add(p)
			r.podLister = listers.NewPodLister(r.podIndexer)

			resume := pauseFirstDecode(t, r, p)
			updated := node.DeepCopy()
			updated.ResourceVersion = "2"
			updated.Annotations = map[string]string{
				nvidia.RegisterAnnos: "GPU-1,10,8192,100,NVIDIA-A100,0,true,0,hami-core:",
			}
			_ = nodes.Update(updated)
			r.onFactsNode(updated)
			resume()

			list, err := r.ListAll(context.Background())
			if err != nil || len(list) != 1 {
				t.Fatalf("non-hygon pod dropped on concurrent registration update: list=%+v err=%v", list, err)
			}
			if got := r.pods[p.UID].AllocationRevision; got != factInputRevision(cat.Snapshot(), updated) {
				t.Fatalf("AllocationRevision = %q, want updated registration revision %q", got, factInputRevision(cat.Snapshot(), updated))
			}
		})

		t.Run("hygon pod survives unrelated catalog update", func(t *testing.T) {
			p := factTestPod()
			p.Spec.InitContainers = nil
			p.Spec.EphemeralContainers = nil
			p.Annotations = map[string]string{
				util.AssignedNodeAnnotations:    "node-a",
				"hami.io/hcu-devices-allocated": "HCU-serial,HCU,1024,50:;",
			}
			after := parseCatalog(t, "hygon:\n  resourcePrefix: hcu\n")
			after.ResourceVersion = "2"
			cat := &mutableCatalog{current: hcuSnap}
			r := factRepo(t, cat, p)
			r.ascend.Catalog = cat
			cat.Subscribe(r.onCatalogChange)
			cat.Subscribe(func(_, _ *devicecatalog.Snapshot) { r.replayFacts() })

			resume := pauseFirstDecode(t, r, p)
			cat.set(after)
			resume()

			list, err := r.ListAll(context.Background())
			if err != nil || len(list) != 1 {
				t.Fatalf("hygon pod dropped on unrelated catalog update: list=%+v err=%v", list, err)
			}
		})

		t.Run("detached cold-start node GET does not overwrite completed delete replay", func(t *testing.T) {
			p := factTestPod()
			p.Spec.InitContainers = nil
			p.Spec.EphemeralContainers = nil
			p.Annotations = map[string]string{
				util.AssignedNodeAnnotations:    "node-a",
				"hami.io/dcu-devices-allocated": "DCU-3,HCU,2048,50:;",
			}
			cat := &mutableCatalog{current: dcuSnap}
			r := factRepo(t, cat, p)
			r.ascend.Catalog = cat
			node, _ := r.nodeLister.Get("node-a")
			node.Labels = map[string]string{"hcu": "on"}
			node.Annotations = map[string]string{"hami.io/node-dcu-register": "DCU-3,4,65520,100,DCU-K100_AI,0,true,7,hami:"}
			nodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			r.nodeLister = listers.NewNodeLister(nodes)
			r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
				cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
				factsNodeIndex:       func(obj interface{}) ([]string, error) { return []string{obj.(*corev1.Pod).Spec.NodeName}, nil },
			})
			_ = r.podIndexer.Add(p)
			r.podLister = listers.NewPodLister(r.podIndexer)
			r.data.k8sCl = fake.NewSimpleClientset(node)

			resume := pauseFirstDecode(t, r, p)
			_ = nodes.Add(node)
			_ = nodes.Delete(node)
			r.onFactsNode(cache.DeletedFinalStateUnknown{Key: node.Name, Obj: node})
			resume()

			list, err := r.ListAll(context.Background())
			if err != nil || len(list) != 1 || list[0].NodeUID != "" {
				t.Fatalf("detached node fallback resurrected deleted node identity: list=%+v err=%v", list, err)
			}
		})

		t.Run("detached cold-start NVIDIA fallback survives unrelated node or catalog update", func(t *testing.T) {
			for _, trigger := range []string{"different node update", "same-prefix config update"} {
				t.Run(trigger, func(t *testing.T) {
					p := factTestPod()
					p.Spec.InitContainers = nil
					p.Spec.EphemeralContainers = nil
					p.Annotations = map[string]string{
						util.AssignedNodeAnnotations:              "node-a",
						util.SupportDevices[util.NvidiaGPUDevice]: "GPU-a,NVIDIA,4096,20:;",
					}
					nodeA := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
						Name: "node-a", UID: "node-a-uid", ResourceVersion: "1",
						Annotations: map[string]string{"hami.io/node-nvidia-register": `[{"id":"GPU-a","count":10,"devmem":16384,"devcore":100,"type":"T4","mode":"hami-core","health":true}]`},
					}}
					nodeB := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b", UID: "node-b-uid", ResourceVersion: "2"}}
					cat := &mutableCatalog{current: hcuSnap}
					r := factRepo(t, cat, p)
					r.ascend.Catalog = cat
					nodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
					r.nodeLister = listers.NewNodeLister(nodes)
					r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
						cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
						factsNodeIndex:       func(obj interface{}) ([]string, error) { return []string{obj.(*corev1.Pod).Spec.NodeName}, nil },
					})
					_ = r.podIndexer.Add(p)
					r.podLister = listers.NewPodLister(r.podIndexer)
					r.data.k8sCl = fake.NewSimpleClientset(nodeA, nodeB)

					resume := pauseFirstDecode(t, r, p)
					if trigger == "different node update" {
						_ = nodes.Add(nodeB)
						r.onFactsNode(nodeB)
					} else {
						after := parseCatalog(t, "hygon:\n  resourcePrefix: hcu\n")
						after.ResourceVersion = "2"
						cat.set(after)
					}
					resume()

					list, err := r.ListAll(context.Background())
					if err != nil || len(list) != 1 || len(list[0].ContainerDevices) != 1 {
						t.Fatalf("ListAll() = (%+v, %v)", list, err)
					}
					if got := list[0].ContainerDevices[0]; got.Shape != biz.SplitShapeSoft {
						t.Fatalf("detached cold-start NVIDIA mode lost on %s: shape=%q reason=%q", trigger, got.Shape, got.ShapeReason)
					}
				})
			}
		})

		t.Run("successful detached cold-start GET replaces prior missing-node cache entry", func(t *testing.T) {
			p := factTestPod()
			p.Spec.InitContainers = nil
			p.Spec.EphemeralContainers = nil
			p.Annotations = map[string]string{
				util.AssignedNodeAnnotations:              "node-a",
				util.SupportDevices[util.NvidiaGPUDevice]: "GPU-a,NVIDIA,4096,20:;",
			}
			nodeA := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "node-a", UID: "node-a-uid", ResourceVersion: "1",
				Annotations: map[string]string{"hami.io/node-nvidia-register": `[{"id":"GPU-a","count":10,"devmem":16384,"devcore":100,"type":"T4","mode":"hami-core","health":true}]`},
			}}
			cat := &mutableCatalog{current: hcuSnap}
			r := factRepo(t, cat, p)
			r.ascend.Catalog = cat
			nodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			r.nodeLister = listers.NewNodeLister(nodes)
			r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
				cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
				factsNodeIndex:       func(obj interface{}) ([]string, error) { return []string{obj.(*corev1.Pod).Spec.NodeName}, nil },
			})
			_ = r.podIndexer.Add(p)
			r.podLister = listers.NewPodLister(r.podIndexer)

			// First cold-start GET fails: cache stores missing-node decode.
			r.data.k8sCl = fake.NewSimpleClientset()
			r.addPod(context.Background(), p)
			list, err := r.ListAll(context.Background())
			if err != nil || len(list) != 1 || list[0].NodeUID != "" {
				t.Fatalf("expected missing-node entry after failed GET, got (%+v, %v)", list, err)
			}

			// Replay of the same Pod RV succeeds via live GET while informer cache is still empty.
			r.data.k8sCl = fake.NewSimpleClientset(nodeA)
			r.addPod(context.Background(), p)
			list, err = r.ListAll(context.Background())
			if err != nil || len(list) != 1 || list[0].NodeUID != string(nodeA.UID) || len(list[0].ContainerDevices) != 1 || list[0].ContainerDevices[0].Shape != biz.SplitShapeSoft {
				t.Fatalf("successful detached GET did not replace missing-node cache entry: list=%+v err=%v", list, err)
			}
		})

		t.Run("catalog retry preserves live detached node even if concurrent replay cached missing-node", func(t *testing.T) {
			p := factTestPod()
			p.Spec.InitContainers = nil
			p.Spec.EphemeralContainers = nil
			p.Annotations = map[string]string{
				util.AssignedNodeAnnotations:              "node-a",
				util.SupportDevices[util.NvidiaGPUDevice]: "GPU-a,NVIDIA,4096,20:;",
			}
			nodeA := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "node-a", UID: "node-a-uid", ResourceVersion: "1",
				Annotations: map[string]string{"hami.io/node-nvidia-register": `[{"id":"GPU-a","count":10,"devmem":16384,"devcore":100,"type":"T4","mode":"hami-core","health":true}]`},
			}}
			cat := &mutableCatalog{current: hcuSnap}
			r := factRepo(t, cat, p)
			r.ascend.Catalog = cat
			nodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			r.nodeLister = listers.NewNodeLister(nodes)
			r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
				cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
				factsNodeIndex:       func(obj interface{}) ([]string, error) { return []string{obj.(*corev1.Pod).Spec.NodeName}, nil },
			})
			_ = r.podIndexer.Add(p)
			r.podLister = listers.NewPodLister(r.podIndexer)
			r.data.k8sCl = fake.NewSimpleClientset(nodeA)

			resume := pauseFirstDecode(t, r, p)
			after := parseCatalog(t, "hygon:\n  resourcePrefix: hcu\n")
			after.ResourceVersion = "2"
			cat.set(after)
			// Simulate concurrent replay storing a missing-node entry under the newer catalog.
			r.syncPodInfo(context.Background(), p, nil, false, r.nodeGeneration("node-a"))
			resume()

			list, err := r.ListAll(context.Background())
			if err != nil || len(list) != 1 || list[0].NodeUID != string(nodeA.UID) || len(list[0].ContainerDevices) != 1 || list[0].ContainerDevices[0].Shape != biz.SplitShapeSoft {
				t.Fatalf("catalog retry lost live detached node after concurrent missing-node write: list=%+v err=%v", list, err)
			}
		})
	})

	t.Run("concurrent NodeHolders read never rewrites stale catalog into shared cache", func(t *testing.T) {
		p := factTestPod()
		p.Spec.InitContainers = nil
		p.Spec.EphemeralContainers = nil
		p.Annotations = map[string]string{
			util.AssignedNodeAnnotations:    "node-a",
			"hami.io/hcu-devices-allocated": "HCU-serial,HCU,1024,10:;",
			"hami.io/dcu-devices-allocated": "DCU-serial,HCU,2048,10:;",
		}
		cat := &mutableCatalog{current: hcuSnap}
		r := factRepo(t, cat, p)
		r.ascend.Catalog = cat
		node, _ := r.nodeLister.Get("node-a")
		node.Labels = map[string]string{"hcu": "on"}
		node.Annotations = map[string]string{
			"hami.io/node-hcu-register": "HCU-serial,4,65520,100,HCU-K100_AI,0,true,7,hami:",
			"hami.io/node-dcu-register": "DCU-serial,4,65520,100,DCU-K100_AI,0,true,7,hami:",
		}
		r.podIndexer = cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
			cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
			factsNodeIndex:       func(obj interface{}) ([]string, error) { return []string{obj.(*corev1.Pod).Spec.NodeName}, nil },
		})
		_ = r.podIndexer.Add(p)
		r.podLister = listers.NewPodLister(r.podIndexer)
		r.addPod(context.Background(), p)
		_ = factEntry(t, r, p)

		gated := &gatedCatalogSource{mutableCatalog: cat, started: make(chan struct{}), resume: make(chan struct{})}
		r.ascend.Catalog = gated
		gated.pending.Store(true)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = r.NodeHolders(context.Background(), node.Name, string(node.UID))
		}()
		t.Cleanup(func() {
			select {
			case <-gated.resume:
			default:
				close(gated.resume)
			}
			<-done
		})
		select {
		case <-gated.started:
		case <-time.After(3 * time.Second):
			t.Fatal("NodeHolders never entered catalog snapshot gate")
		}
		cat.set(dcuSnap)
		r.onCatalogChange(hcuSnap, dcuSnap)
		_ = factEntry(t, r, p)
		close(gated.resume)
		<-done

		list, err := r.ListAll(context.Background())
		if err != nil || len(list) != 1 || len(list[0].ContainerDevices) != 1 || list[0].ContainerDevices[0].Usedmem != 2048 {
			t.Fatalf("NodeHolders read overwrote newer catalog replay: list=%+v err=%v", list, err)
		}
	})
}
