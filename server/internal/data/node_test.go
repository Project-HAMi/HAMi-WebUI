package data

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vgpu/internal/biz"
	"vgpu/internal/data/prom"
	"vgpu/internal/provider/metax"
	"vgpu/internal/provider/mlu"
	"vgpu/internal/provider/util"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

func TestNodeProvidersUseVendorSelectorsAndIsolateInvalidConfiguration(t *testing.T) {
	for _, explicitHCU := range []bool{false, true} {
		selectors := map[string]string{
			"Ascend":       "accelerator in (npu, mixed)",
			"MLU":          "broken (",
			"FutureVendor": "broken (",
		}
		if explicitHCU {
			selectors["HCU"] = ""
		}
		providers := NewNodeProviders(&Data{}, selectors, log.NewStdLogger(io.Discard), nil)
		got := map[string]labels.Selector{}
		for _, p := range providers {
			got[p.GetProvider()] = p.selector
		}
		if len(got) != 5 || got["MLU"] != nil || got["FutureVendor"] != nil {
			t.Fatalf("selected providers: %v", got)
		}
		for _, name := range []string{"NVIDIA", "DCU", "Metax"} {
			if got[name] == nil || !got[name].Matches(labels.Set{}) {
				t.Fatalf("omitted %s selector should accept unlabeled nodes", name)
			}
		}
		if got["Ascend"] == nil || got["Ascend"].Matches(labels.Set{}) || !got["Ascend"].Matches(labels.Set{"accelerator": "mixed"}) {
			t.Fatalf("Ascend selector lost its configured expression: %v", got["Ascend"])
		}
		if got["HCU"] == nil || got["HCU"].Matches(labels.Set{}) || !got["HCU"].Matches(labels.Set{"hcu": "on"}) {
			t.Fatalf("empty or omitted HCU selector should match hcu=on, got %v", got["HCU"])
		}
	}
}

func TestNodeInventoryReadsANodeWithoutStatus(t *testing.T) {
	repo := &nodeRepo{}

	node := repo.fetchNodeInfo(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "pending-node", UID: "node-1"},
	})
	if node.Name != "pending-node" || node.OperatingSystem != "" || node.Architecture != "" {
		t.Fatalf("a node without status: %+v", node)
	}

	ready := repo.fetchNodeInfo(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{
			OperatingSystem: "linux",
			Architecture:    "amd64",
		}},
	})
	if ready.OperatingSystem != "Linux" || ready.Architecture != "AMD64" {
		t.Fatalf("a registered node: %+v", ready)
	}
}

type staticProvider struct{ devices []*util.DeviceInfo }

func (p staticProvider) GetNodeDevicePluginLabels() (labels.Selector, error) {
	return labels.Everything(), nil
}
func (p staticProvider) GetProvider() string { return biz.NvidiaGPUDevice }
func (p staticProvider) FetchDevices(*corev1.Node) ([]*util.DeviceInfo, error) {
	return p.devices, nil
}

func TestNodeInventoryCarriesMIGProfiles(t *testing.T) {
	registered := []*util.DeviceInfo{{ID: "GPU-M", AliasId: "GPU-M", Mode: "mig", MigProfiles: []util.MigProfile{
		{Name: "1g.5gb", MemoryMB: 4864, Core: 14, SliceCount: 1, Placements: []util.MigPlacement{{Start: 6, Size: 1}}},
		{Name: "broken", SliceCount: math.MaxUint32},
		{Name: "far", SliceCount: 1, Placements: []util.MigPlacement{{Start: math.MaxUint32, Size: 1}}},
	}}}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", UID: "node-1"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo := &nodeRepo{
		data:       &Data{ctx: ctx},
		nodeNotify: make(chan struct{}, 1),
		nodes:      map[k8stypes.UID]*biz.Node{},
		nodeLister: listerscorev1.NewNodeLister(indexer),
		log:        log.NewHelper(log.NewStdLogger(io.Discard)),
		providers:  []nodeProvider{{Provider: staticProvider{devices: registered}, selector: labels.Everything()}},
	}
	go repo.updateLocalNodes()
	repo.notifyNodeChange()

	deadline := time.Now().Add(5 * time.Second)
	for {
		repo.mutex.RLock()
		node := repo.nodes["node-1"]
		repo.mutex.RUnlock()
		if node != nil && len(node.Devices) == 1 {
			device := node.Devices[0]
			// Profiles outside HAMi's int32 range are dropped, not truncated.
			if device.Mode != "mig" || len(device.MigProfiles) != 1 {
				t.Fatalf("device = %+v", device)
			}
			if got := device.MigProfiles[0]; got.Name != "1g.5gb" || got.MemoryMB != 4864 || got.Core != 14 || got.SliceCount != 1 ||
				len(got.Placements) != 1 || got.Placements[0] != (biz.MigPlacement{Start: 6, Size: 1}) {
				t.Fatalf("profile = %+v", got)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the node inventory was not rebuilt")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type blockingNodeProvider struct {
	mu      sync.Mutex
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *blockingNodeProvider) GetNodeDevicePluginLabels() (labels.Selector, error) {
	return labels.Everything(), nil
}
func (p *blockingNodeProvider) GetProvider() string { return biz.NvidiaGPUDevice }
func (p *blockingNodeProvider) FetchDevices(node *corev1.Node) ([]*util.DeviceInfo, error) {
	call := p.calls.Add(1)
	if call == 1 && p.started != nil {
		p.once.Do(func() { close(p.started) })
		<-p.release
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return []*util.DeviceInfo{{ID: "GPU-" + node.Annotations["rev"], AliasId: "GPU-" + node.Annotations["rev"]}}, nil
}

func TestNodeInformerCallbacksNeverBlockAndCoalesceBurst(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	baseNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "gpu-node",
			UID:         "node-1",
			Annotations: map[string]string{"rev": "0"},
		},
	}
	if err := indexer.Add(baseNode); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	provider := &blockingNodeProvider{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	repo := &nodeRepo{
		data:       &Data{ctx: ctx},
		nodeNotify: make(chan struct{}, 1),
		nodes:      map[k8stypes.UID]*biz.Node{},
		nodeLister: listerscorev1.NewNodeLister(indexer),
		log:        log.NewHelper(log.NewStdLogger(io.Discard)),
		providers:  []nodeProvider{{Provider: provider, selector: labels.Everything()}},
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		repo.updateLocalNodes()
	}()

	// Trigger the first refresh and wait until FetchDevices is blocked inside the worker.
	repo.notifyNodeChange()
	<-provider.started

	// Update lister to revision 100 and flood informer callbacks while worker is blocked.
	latest := baseNode.DeepCopy()
	latest.Annotations["rev"] = "100"
	if err := indexer.Update(latest); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		prev := baseNode
		for i := 1; i <= 100; i++ {
			next := baseNode.DeepCopy()
			next.Annotations["rev"] = string(rune('a' + (i % 26)))
			repo.onAddNode(next)
			repo.onUpdateNode(prev, next)
			repo.onDeletedNode(prev)
			prev = next
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		close(provider.release)
		t.Fatal("informer callbacks blocked on nodeNotify while refresh was in flight")
	}

	close(provider.release)

	deadline := time.Now().Add(3 * time.Second)
	for {
		repo.mutex.RLock()
		node := repo.nodes["node-1"]
		repo.mutex.RUnlock()
		if node != nil && len(node.Devices) == 1 && node.Devices[0].Id == "GPU-100" && provider.calls.Load() == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected coalesced refresh to observe GPU-100 in 2 calls, calls=%d node=%+v", provider.calls.Load(), node)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Cancel ctx via defer so worker exits cleanly.
}

func TestNodeUpdateFiltersHeartbeatOnlyChurn(t *testing.T) {
	now := metav1.Now()
	later := metav1.NewTime(now.Add(10 * time.Second))
	base := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "worker-1",
			UID:               "uid-1",
			ResourceVersion:   "10",
			CreationTimestamp: now,
			Labels:            map[string]string{"gpu": "on"},
			Annotations:       map[string]string{"hami.io/node-nvidia-register": "[]"},
		},
		Spec: corev1.NodeSpec{Unschedulable: false},
		Status: corev1.NodeStatus{
			NodeInfo:    corev1.NodeSystemInfo{OSImage: "Ubuntu"},
			Addresses:   []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1"}},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastHeartbeatTime: now}},
			Capacity:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
			Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")},
		},
	}

	heartbeat := base.DeepCopy()
	heartbeat.ResourceVersion = "11"
	heartbeat.Status.Conditions[0].LastHeartbeatTime = later
	if nodeUpdateAffectsInventory(base, heartbeat) {
		t.Fatal("pure kubelet heartbeat update should be filtered")
	}

	mutateCases := []struct {
		name   string
		mutate func(*corev1.Node)
	}{
		{"label", func(n *corev1.Node) { n.Labels["zone"] = "az1" }},
		{"annotation", func(n *corev1.Node) { n.Annotations["hami.io/node-nvidia-register"] = "[1]" }},
		{"capacity", func(n *corev1.Node) { n.Status.Capacity[corev1.ResourceMemory] = resource.MustParse("16Gi") }},
		{"allocatable", func(n *corev1.Node) { n.Status.Allocatable[corev1.ResourceCPU] = resource.MustParse("7") }},
		{"unschedulable", func(n *corev1.Node) { n.Spec.Unschedulable = true }},
		{"ready-flip", func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionFalse }},
		{"internal-ip", func(n *corev1.Node) { n.Status.Addresses[0].Address = "10.0.0.2" }},
		{"node-info", func(n *corev1.Node) { n.Status.NodeInfo.KubeletVersion = "v1.30.1" }},
		{"uid", func(n *corev1.Node) { n.UID = "uid-2" }},
	}
	for _, tc := range mutateCases {
		next := base.DeepCopy()
		tc.mutate(next)
		if !nodeUpdateAffectsInventory(base, next) {
			t.Fatalf("%s change should trigger node inventory refresh", tc.name)
		}
	}
	if !nodeUpdateAffectsInventory(base, nil) {
		t.Fatal("nil node update should fail open")
	}

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	_ = indexer.Add(base)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	provider := &blockingNodeProvider{}
	repo := &nodeRepo{
		data:       &Data{ctx: ctx},
		nodeNotify: make(chan struct{}, 1),
		nodes:      map[k8stypes.UID]*biz.Node{},
		nodeLister: listerscorev1.NewNodeLister(indexer),
		log:        log.NewHelper(log.NewStdLogger(io.Discard)),
		providers:  []nodeProvider{{Provider: provider, selector: labels.Everything()}},
	}
	go repo.updateLocalNodes()

	repo.onUpdateNode(base, heartbeat)
	time.Sleep(40 * time.Millisecond)
	if provider.calls.Load() != 0 {
		t.Fatalf("filtered heartbeat unexpectedly invoked FetchDevices %d times", provider.calls.Load())
	}
}

func TestNodeRepoStopsWorkerOnShutdownAndRefreshesOnTicker(t *testing.T) {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(&corev1.Node{
		ObjectMeta:  metav1.ObjectMeta{Name: "gpu-node", UID: "node-1", Annotations: map[string]string{"rev": "1"}},
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	provider := &blockingNodeProvider{}
	repo := &nodeRepo{
		data:            &Data{ctx: ctx},
		nodeNotify:      make(chan struct{}, 1),
		refreshInterval: 15 * time.Millisecond,
		nodes:           map[k8stypes.UID]*biz.Node{},
		nodeLister:      listerscorev1.NewNodeLister(indexer),
		log:             log.NewHelper(log.NewStdLogger(io.Discard)),
		providers:       []nodeProvider{{Provider: provider, selector: labels.Everything()}},
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		repo.updateLocalNodes()
	}()

	deadline := time.Now().Add(2 * time.Second)
	for provider.calls.Load() < 2 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("expected ticker-driven periodic refreshes, got calls=%d", provider.calls.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case <-workerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("updateLocalNodes worker did not exit after ctx canceled")
	}
}

func TestNodeRepoMetaxPartialMemoryPreservesSiblingsAndRejectsStaleMode(t *testing.T) {
	var (
		mu          sync.Mutex
		stateJSON   = `[{"metric":{"uuid":"GPU-X","deviceId":"0","modelName":"C500","driver_version":"2.0"},"value":[1,"1"]},{"metric":{"uuid":"GPU-Y","deviceId":"1","modelName":"C500","driver_version":"2.0"},"value":[1,"1"]}]`
		partialUUID = "GPU-Y"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.FormValue("query")
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		st := stateJSON
		pUUID := partialUUID
		mu.Unlock()
		if strings.HasPrefix(q, "mx_gpu_state") {
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":%s}}`, st)
			return
		}
		if pUUID != "" && strings.Contains(q, fmt.Sprintf(`uuid="%s"`, pUUID)) {
			_, _ = fmt.Fprint(w, `{"status":"success","isPartial":true,"data":{"resultType":"vector","result":[]}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"67108864"]}]}}`)
	}))
	t.Cleanup(srv.Close)

	client, err := prom.NewClient(srv.URL, time.Second, prom.HTTPConfig{}, log.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	nativeNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "mx-node", UID: "uid-mx"},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
			corev1.ResourceName(metax.MeteaxDevice): resource.MustParse("2"),
		}},
	}
	if err := indexer.Add(nativeNode); err != nil {
		t.Fatal(err)
	}
	repo := &nodeRepo{
		data:       &Data{promCl: client},
		nodes:      map[k8stypes.UID]*biz.Node{},
		nodeLister: listerscorev1.NewNodeLister(indexer),
		log:        log.NewHelper(log.NewStdLogger(io.Discard)),
		providers:  []nodeProvider{{Provider: metax.NewMetax(client, log.NewHelper(log.NewStdLogger(io.Discard)), ""), selector: labels.Everything()}},
	}

	// Cold start: X succeeds, Y has partial memory -> keep X, omit Y (no false 0, X not lost).
	repo.refreshLocalNodes(nil)
	devs, _ := repo.ListAllDevices(context.Background())
	if len(devs) != 1 || devs[0].Id != "GPU-X" || devs[0].Devmem != 65536 {
		t.Fatalf("cold start devices = %+v, want only GPU-X (65536 MiB)", devs)
	}

	// Warm both X and Y cleanly.
	mu.Lock()
	partialUUID = ""
	mu.Unlock()
	repo.refreshLocalNodes(nil)
	devs, _ = repo.ListAllDevices(context.Background())
	if len(devs) != 2 {
		t.Fatalf("warm devices = %d, want 2", len(devs))
	}

	// Hot refresh: X becomes unhealthy while Y memory is partial -> X health updates, Y carries forward 65536 MiB.
	mu.Lock()
	stateJSON = `[{"metric":{"uuid":"GPU-X","deviceId":"0","modelName":"C500","driver_version":"2.0"},"value":[1,"0"]},{"metric":{"uuid":"GPU-Y","deviceId":"1","modelName":"C500","driver_version":"2.0"},"value":[1,"1"]}]`
	partialUUID = "GPU-Y"
	mu.Unlock()
	repo.refreshLocalNodes(nil)
	byID := map[string]*biz.DeviceInfo{}
	for _, d := range repo.nodes["uid-mx"].Devices {
		byID[d.Id] = d
	}
	if byID["GPU-X"] == nil || byID["GPU-X"].Health {
		t.Fatalf("GPU-X after health change = %+v, want Health=false", byID["GPU-X"])
	}
	if byID["GPU-Y"] == nil || byID["GPU-Y"].Devmem != 65536 {
		t.Fatalf("GPU-Y after partial memory = %+v, want retained Devmem=65536", byID["GPU-Y"])
	}

	// Card swap: Y replaced by Z whose memory is partial -> Y is gone, X kept, Z omitted (not 0).
	mu.Lock()
	stateJSON = `[{"metric":{"uuid":"GPU-X","deviceId":"0","modelName":"C500","driver_version":"2.0"},"value":[1,"1"]},{"metric":{"uuid":"GPU-Z","deviceId":"1","modelName":"C500","driver_version":"2.0"},"value":[1,"1"]}]`
	partialUUID = "GPU-Z"
	mu.Unlock()
	repo.refreshLocalNodes(nil)
	devs, _ = repo.ListAllDevices(context.Background())
	if len(devs) != 1 || devs[0].Id != "GPU-X" {
		t.Fatalf("after swap X,Z (Z partial) devices = %+v, want only GPU-X", devs)
	}

	// Switching from sGPU to native while mx_gpu_state fails must not replay sGPU 10-share cards.
	sgpuNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "mx-node",
			UID:         "uid-mx",
			Annotations: map[string]string{metax.MetaxSDeviceAnno: `[{"uuid":"OLD-S","model":"C500","totalDevCount":10,"totalCompute":100,"totalVRam":65536,"healthy":true}]`},
		},
	}
	if err := indexer.Update(sgpuNode); err != nil {
		t.Fatal(err)
	}
	repo.refreshLocalNodes(nil)
	if len(repo.nodes["uid-mx"].Devices) != 1 || repo.nodes["uid-mx"].Devices[0].Id != "OLD-S" {
		t.Fatalf("sGPU baseline devices = %+v, want OLD-S", repo.nodes["uid-mx"].Devices)
	}
	if err := indexer.Update(nativeNode); err != nil {
		t.Fatal(err)
	}
	srv.Close() // force mx_gpu_state ErrTelemetryUnavailable
	repo.refreshLocalNodes(nil)
	if len(repo.nodes["uid-mx"].Devices) != 0 {
		t.Fatalf("sGPU->native failure replayed stale sGPU cards: %+v", repo.nodes["uid-mx"].Devices)
	}
}

func TestNodeRepoMLUDropsStaleDevicesOnScaleDown(t *testing.T) {
	var partial atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if partial.Load() {
			_, _ = fmt.Fprint(w, `{"status":"success","isPartial":true,"data":{"resultType":"vector","result":[]}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[`+
			`{"metric":{"mlu":"0","uuid":"MLU-0","model":"MLU370","driver":"5.10"},"value":[1,"1"]},`+
			`{"metric":{"mlu":"1","uuid":"MLU-1","model":"MLU370","driver":"5.10"},"value":[1,"1"]}`+
			`]}}`)
	}))
	t.Cleanup(srv.Close)

	client, err := prom.NewClient(srv.URL, time.Second, prom.HTTPConfig{}, log.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	makeMLUNode := func(cards int64) *corev1.Node {
		capList := corev1.ResourceList{}
		if cards > 0 {
			capList["cambricon.com/mlu.smlu.vcore"] = *resource.NewQuantity(cards*100, resource.DecimalSI)
			capList["cambricon.com/mlu.smlu.vmemory"] = *resource.NewQuantity(cards*64, resource.DecimalSI)
		}
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "mlu-node", UID: "uid-mlu"},
			Status:     corev1.NodeStatus{Capacity: capList},
		}
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(makeMLUNode(2)); err != nil {
		t.Fatal(err)
	}
	repo := &nodeRepo{
		data:       &Data{promCl: client},
		nodes:      map[k8stypes.UID]*biz.Node{},
		nodeLister: listerscorev1.NewNodeLister(indexer),
		log:        log.NewHelper(log.NewStdLogger(io.Discard)),
		providers:  []nodeProvider{{Provider: mlu.NewCambricon(client, log.NewHelper(log.NewStdLogger(io.Discard)), ""), selector: labels.Everything()}},
	}

	// Warm 2 MLU cards.
	repo.refreshLocalNodes(nil)
	if got := len(repo.nodes["uid-mlu"].Devices); got != 2 {
		t.Fatalf("warm MLU devices = %d, want 2", got)
	}

	// Transient partial response with unchanged 2-card capacity preserves both cards.
	partial.Store(true)
	repo.refreshLocalNodes(nil)
	if got := len(repo.nodes["uid-mlu"].Devices); got != 2 {
		t.Fatalf("unchanged capacity partial refresh MLU devices = %d, want 2", got)
	}

	// Scale down 2 -> 1 card while partial response continues: must drop stale 2-card list.
	if err := indexer.Update(makeMLUNode(1)); err != nil {
		t.Fatal(err)
	}
	repo.refreshLocalNodes(nil)
	if got := len(repo.nodes["uid-mlu"].Devices); got != 0 {
		t.Fatalf("scaled-down MLU devices during partial refresh = %d, want 0", got)
	}
}
