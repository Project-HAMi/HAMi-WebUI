package data

import (
	"context"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vgpu/internal/biz"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/hygon"
	"vgpu/internal/provider/nvidia"
	"vgpu/internal/provider/util"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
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

type blockingContextProvider struct {
	providerName string
	selector     labels.Selector
	started      chan struct{}
	release      chan struct{}
	once         sync.Once
}

func (p *blockingContextProvider) GetNodeDevicePluginLabels() (labels.Selector, error) {
	return p.selector, nil
}
func (p *blockingContextProvider) GetProvider() string { return p.providerName }
func (p *blockingContextProvider) FetchDevices(node *corev1.Node) ([]*util.DeviceInfo, error) {
	return p.FetchDevicesContext(context.Background(), node)
}
func (p *blockingContextProvider) FetchDevicesContext(ctx context.Context, node *corev1.Node) ([]*util.DeviceInfo, error) {
	health := true
	if ctx.Err() == nil {
		p.once.Do(func() { close(p.started) })
		select {
		case <-p.release:
			health = false
		case <-ctx.Done():
		}
	}
	return []*util.DeviceInfo{{
		ID:      "NPU-" + node.Name,
		AliasId: "NPU-" + node.Name,
		Type:    "Ascend910B4",
		Count:   1,
		Devmem:  32768,
		Devcore: 100,
		Health:  health,
	}}, nil
}

type annotationDrivenProvider struct{}

func (annotationDrivenProvider) GetNodeDevicePluginLabels() (labels.Selector, error) {
	return labels.Everything(), nil
}
func (annotationDrivenProvider) GetProvider() string { return biz.NvidiaGPUDevice }
func (annotationDrivenProvider) FetchDevices(node *corev1.Node) ([]*util.DeviceInfo, error) {
	raw := node.Annotations["test.io/gpus"]
	if raw == "" {
		return nil, nil
	}
	var devices []*util.DeviceInfo
	for _, id := range strings.Split(raw, ",") {
		if id == "" {
			continue
		}
		devices = append(devices, &util.DeviceInfo{ID: id, AliasId: id, Health: true})
	}
	return devices, nil
}

func TestNodeRepoInitSeedsRegisteredDevicesWithoutWaitingOnPrometheus(t *testing.T) {
	nvidiaNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-nvidia",
			UID:         "uid-nvidia",
			Labels:      map[string]string{"gpu": "on"},
			Annotations: map[string]string{"test.io/gpus": "GPU-1"},
		},
	}
	ascendNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-ascend",
			UID:    "uid-ascend",
			Labels: map[string]string{"ascend": "on"},
		},
	}

	k8sClient := fake.NewSimpleClientset(nvidiaNode, ascendNode)
	ctx, cancel := context.WithCancel(context.Background())
	data := &Data{
		k8sCl:            k8sClient,
		informers:        informers.NewSharedInformerFactory(k8sClient, 0),
		cacheSyncTimeout: 5 * time.Second,
		ctx:              ctx,
		cancel:           cancel,
	}
	t.Cleanup(data.close)

	ascendSel, err := labels.Parse("ascend=on")
	if err != nil {
		t.Fatal(err)
	}
	nvidiaSel, err := labels.Parse("gpu=on")
	if err != nil {
		t.Fatal(err)
	}
	ascendProvider := &blockingContextProvider{
		providerName: biz.AscendGPUDevice,
		selector:     ascendSel,
		started:      make(chan struct{}),
		release:      make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseAscend := func() { releaseOnce.Do(func() { close(ascendProvider.release) }) }
	t.Cleanup(releaseAscend)

	repo, err := NewNodeRepo(
		data,
		[]nodeProvider{
			{Provider: annotationDrivenProvider{}, selector: nvidiaSel},
			{Provider: ascendProvider, selector: ascendSel},
		},
		log.NewStdLogger(io.Discard),
		devicecatalog.Static{},
	)
	if err != nil {
		t.Fatalf("NewNodeRepo() error = %v", err)
	}

	// Wait until the background refresh is blocked inside the slow Ascend query.
	select {
	case <-ascendProvider.started:
	case <-time.After(2 * time.Second):
		t.Fatal("background refresh did not invoke slow Ascend provider")
	}

	// Both NVIDIA and Ascend registrations must already be visible before Prometheus responds.
	devices, err := repo.ListAllDevices(context.Background())
	if err != nil {
		t.Fatalf("ListAllDevices() error = %v", err)
	}
	byID := map[string]*biz.DeviceInfo{}
	for _, d := range devices {
		byID[d.Id] = d
	}
	if len(byID) != 2 || byID["GPU-1"] == nil || byID["NPU-node-ascend"] == nil {
		t.Fatalf("seeded devices = %+v, want GPU-1 and NPU-node-ascend", devices)
	}
	if !byID["NPU-node-ascend"].Health {
		t.Fatalf("seeded Ascend health = false, want local registration health=true before enrichment")
	}

	// Simulate a WATCH MODIFIED adding a second NVIDIA GPU while the first Ascend
	// Prometheus query is still stalled.
	updatedNvidia := nvidiaNode.DeepCopy()
	updatedNvidia.Annotations["test.io/gpus"] = "GPU-1,GPU-2"
	if _, err := k8sClient.CoreV1().Nodes().Update(context.Background(), updatedNvidia, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update nvidia node: %v", err)
	}
	watchDeadline := time.Now().Add(3 * time.Second)
	for {
		devices, err = repo.ListAllDevices(context.Background())
		if err != nil {
			t.Fatalf("ListAllDevices() after WATCH MODIFIED error = %v", err)
		}
		var sawGPU2 bool
		for _, d := range devices {
			if d.Id == "GPU-2" {
				sawGPU2 = true
			}
		}
		if len(devices) == 3 && sawGPU2 {
			break
		}
		if time.Now().After(watchDeadline) {
			t.Fatalf("timed out waiting for WATCH MODIFIED GPU-2 while Ascend query stalled; devices=%+v", devices)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Releasing Prometheus enrichment must not overwrite GPU-2 with the earlier
	// 2-card pass and must converge to all 3 devices with updated Ascend health.
	releaseAscend()
	deadline := time.Now().Add(3 * time.Second)
	for {
		devices, err = repo.ListAllDevices(context.Background())
		if err != nil {
			t.Fatalf("ListAllDevices() after release error = %v", err)
		}
		var gpu1OK, gpu2OK, npuUpdated bool
		for _, d := range devices {
			switch d.Id {
			case "GPU-1":
				gpu1OK = true
			case "GPU-2":
				gpu2OK = true
			case "NPU-node-ascend":
				npuUpdated = !d.Health
			}
		}
		if !gpu2OK {
			t.Fatalf("stale async refresh overwrote newer WATCH MODIFIED GPU-2; devices=%+v", devices)
		}
		if gpu1OK && gpu2OK && npuUpdated {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for async Ascend health enrichment; devices=%+v", devices)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// An empty cluster still yields zero devices without error.
	emptyClient := fake.NewSimpleClientset()
	emptyCtx, emptyCancel := context.WithCancel(context.Background())
	emptyData := &Data{
		k8sCl:            emptyClient,
		informers:        informers.NewSharedInformerFactory(emptyClient, 0),
		cacheSyncTimeout: 5 * time.Second,
		ctx:              emptyCtx,
		cancel:           emptyCancel,
	}
	t.Cleanup(emptyData.close)
	emptyRepo, err := NewNodeRepo(
		emptyData,
		[]nodeProvider{{Provider: staticProvider{devices: []*util.DeviceInfo{{ID: "GPU-1"}}}, selector: nvidiaSel}},
		log.NewStdLogger(io.Discard),
		devicecatalog.Static{},
	)
	if err != nil {
		t.Fatalf("NewNodeRepo(empty) error = %v", err)
	}
	emptyDevices, err := emptyRepo.ListAllDevices(context.Background())
	if err != nil || len(emptyDevices) != 0 {
		t.Fatalf("empty cluster ListAllDevices() = (%+v, %v), want empty", emptyDevices, err)
	}
}

type mutableCatalogSource struct {
	mu          sync.Mutex
	current     *devicecatalog.Snapshot
	subscribers []func(previous, current *devicecatalog.Snapshot)
}

func (s *mutableCatalogSource) Snapshot() *devicecatalog.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

func (s *mutableCatalogSource) Subscribe(fn func(previous, current *devicecatalog.Snapshot)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subscribers = append(s.subscribers, fn)
}

func (s *mutableCatalogSource) Reload(next *devicecatalog.Snapshot) {
	s.mu.Lock()
	prev := s.current
	s.current = next
	subs := append([]func(*devicecatalog.Snapshot, *devicecatalog.Snapshot){}, s.subscribers...)
	s.mu.Unlock()
	for _, fn := range subs {
		fn(prev, next)
	}
}

type enrichedDCUProvider struct {
	selector labels.Selector
	catalog  devicecatalog.Source
	mu       sync.Mutex
	block    chan struct{}
	blocked  chan struct{}
}

func (p *enrichedDCUProvider) GetNodeDevicePluginLabels() (labels.Selector, error) {
	return p.selector, nil
}
func (p *enrichedDCUProvider) GetProvider() string { return biz.HygonGPUDevice }
func (p *enrichedDCUProvider) SameRegistrationInputs(prev, next *corev1.Node) bool {
	if prev == nil || next == nil || prev.UID != next.UID || prev.Name != next.Name {
		return false
	}
	if len(prev.Labels) != len(next.Labels) {
		return false
	}
	for k, v := range prev.Labels {
		if next.Labels[k] != v {
			return false
		}
	}
	prevVal, prevOK := prev.Annotations["test.io/dcu-reg"]
	nextVal, nextOK := next.Annotations["test.io/dcu-reg"]
	return prevOK == nextOK && prevVal == nextVal
}
func (p *enrichedDCUProvider) FetchDevices(node *corev1.Node) ([]*util.DeviceInfo, error) {
	return p.FetchDevicesContext(context.Background(), node)
}
func (p *enrichedDCUProvider) FetchDevicesContext(ctx context.Context, node *corev1.Node) ([]*util.DeviceInfo, error) {
	regID := node.Annotations["test.io/dcu-reg"]
	if regID == "" {
		return nil, nil
	}
	model := "DCU-K100"
	if snap := p.catalog.Snapshot(); snap != nil && snap.HygonPrefix != "" {
		model = "DCU-" + snap.HygonPrefix
	}
	id := regID
	if ctx.Err() == nil {
		p.mu.Lock()
		block := p.block
		blocked := p.blocked
		p.mu.Unlock()
		if block != nil {
			if blocked != nil {
				select {
				case blocked <- struct{}{}:
				default:
				}
			}
			select {
			case <-block:
				id = "0x9001-" + regID
			case <-ctx.Done():
			}
		} else {
			id = "0x9001-" + regID
		}
	}
	return []*util.DeviceInfo{{
		ID:             id,
		AliasId:        id,
		RegistrationID: regID,
		Type:           model,
		Count:          1,
		Devmem:         16384,
		Devcore:        100,
		Health:         true,
	}}, nil
}

func TestNodeRepoPreservesEnrichedDevicesAcrossUnrelatedNodeUpdates(t *testing.T) {
	nvidiaNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-nvidia",
			UID:         "uid-nvidia",
			Labels:      map[string]string{"gpu": "on"},
			Annotations: map[string]string{"test.io/gpus": "GPU-1"},
		},
	}
	dcuNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-dcu",
			UID:         "uid-dcu-v1",
			Labels:      map[string]string{"dcu": "on"},
			Annotations: map[string]string{"test.io/dcu-reg": "DCU-3"},
		},
	}

	k8sClient := fake.NewSimpleClientset(nvidiaNode, dcuNode)
	ctx, cancel := context.WithCancel(context.Background())
	data := &Data{
		k8sCl:            k8sClient,
		informers:        informers.NewSharedInformerFactory(k8sClient, 0),
		cacheSyncTimeout: 5 * time.Second,
		ctx:              ctx,
		cancel:           cancel,
	}
	t.Cleanup(data.close)

	nvidiaSel, err := labels.Parse("gpu=on")
	if err != nil {
		t.Fatal(err)
	}
	dcuSel, err := labels.Parse("dcu=on")
	if err != nil {
		t.Fatal(err)
	}
	catalog := &mutableCatalogSource{current: &devicecatalog.Snapshot{State: devicecatalog.StateLoaded, HygonPrefix: "v1"}}
	dcuProvider := &enrichedDCUProvider{selector: dcuSel, catalog: catalog}

	repo, err := NewNodeRepo(
		data,
		[]nodeProvider{
			{Provider: annotationDrivenProvider{}, selector: nvidiaSel},
			{Provider: dcuProvider, selector: dcuSel},
		},
		log.NewStdLogger(io.Discard),
		catalog,
	)
	if err != nil {
		t.Fatalf("NewNodeRepo() error = %v", err)
	}

	// Wait for the first background refresh to populate the Prometheus-mapped DCU serial.
	waitForDevice := func(desc string, pred func([]*biz.DeviceInfo) bool) []*biz.DeviceInfo {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			devs, err := repo.ListAllDevices(context.Background())
			if err != nil {
				t.Fatalf("%s: ListAllDevices() error = %v", desc, err)
			}
			if pred(devs) {
				return devs
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: timed out; devices=%+v", desc, devs)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	hasDevice := func(devs []*biz.DeviceInfo, id, devType string) bool {
		for _, d := range devs {
			if d.Id == id && (devType == "" || d.Type == devType) {
				return true
			}
		}
		return false
	}

	waitForDevice("initial DCU serial enrichment", func(devs []*biz.DeviceInfo) bool {
		return hasDevice(devs, "0x9001-DCU-3", "DCU-v1") && hasDevice(devs, "GPU-1", "")
	})

	// Stall subsequent Prometheus queries so any local-only sync must rely on cached enrichment.
	blockCh := make(chan struct{})
	dcuProvider.mu.Lock()
	dcuProvider.block = blockCh
	dcuProvider.blocked = make(chan struct{}, 1)
	dcuProvider.mu.Unlock()
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(blockCh) }) }
	t.Cleanup(unblock)

	// 1. An unrelated NVIDIA node update must surface GPU-2 immediately while preserving
	// the unchanged DCU node's Prometheus-mapped serial (never regressing to raw DCU-3).
	updatedNvidia := nvidiaNode.DeepCopy()
	updatedNvidia.Annotations["test.io/gpus"] = "GPU-1,GPU-2"
	if _, err := k8sClient.CoreV1().Nodes().Update(context.Background(), updatedNvidia, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update nvidia node: %v", err)
	}
	devs := waitForDevice("unrelated NVIDIA update", func(devs []*biz.DeviceInfo) bool {
		return hasDevice(devs, "GPU-2", "")
	})
	if !hasDevice(devs, "0x9001-DCU-3", "DCU-v1") || hasDevice(devs, "DCU-3", "") {
		t.Fatalf("unrelated NVIDIA update regressed unchanged DCU serial: %+v", devs)
	}

	// 1b. Same-node unrelated annotations (scheduling mutex lock, handshake) and node
	// schedulability updates must refresh node metadata immediately while still preserving
	// the Prometheus-mapped DCU serial when registration inputs did not change.
	lockedDCU := dcuNode.DeepCopy()
	lockedDCU.Spec.Unschedulable = true
	lockedDCU.Annotations["hami.io/mutex.lock"] = "2026-12-13T10:00:00Z,default,train-0"
	lockedDCU.Annotations["hami.io/node-handshake-dcu"] = "Reported_2026.12.13 10:00:00"
	if _, err := k8sClient.CoreV1().Nodes().Update(context.Background(), lockedDCU, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update dcu lock/handshake annotations: %v", err)
	}
	nodeDeadline := time.Now().Add(3 * time.Second)
	for {
		gotNode, err := repo.GetNode(context.Background(), string(dcuNode.UID))
		if err != nil {
			t.Fatalf("GetNode(dcu) error = %v", err)
		}
		if !gotNode.IsSchedulable {
			if !hasDevice(gotNode.Devices, "0x9001-DCU-3", "DCU-v1") || hasDevice(gotNode.Devices, "DCU-3", "") {
				t.Fatalf("same-node lock/handshake update regressed DCU serial: %+v", gotNode.Devices)
			}
			break
		}
		if time.Now().After(nodeDeadline) {
			t.Fatalf("timed out waiting for same-node schedulable update on DCU node")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 2. Updating the DCU node's own annotation must invalidate reuse and re-decode locally.
	updatedDCU := lockedDCU.DeepCopy()
	updatedDCU.Annotations["test.io/dcu-reg"] = "DCU-4"
	if _, err := k8sClient.CoreV1().Nodes().Update(context.Background(), updatedDCU, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update dcu node: %v", err)
	}
	devs = waitForDevice("DCU own annotation change", func(devs []*biz.DeviceInfo) bool {
		return hasDevice(devs, "DCU-4", "DCU-v1")
	})
	if hasDevice(devs, "0x9001-DCU-3", "") {
		t.Fatalf("stale DCU device survived annotation change: %+v", devs)
	}

	// 3. Reloading the device catalog must invalidate reuse even for unchanged nodes.
	catalog.Reload(&devicecatalog.Snapshot{State: devicecatalog.StateLoaded, HygonPrefix: "v2"})
	devs = waitForDevice("catalog reload", func(devs []*biz.DeviceInfo) bool {
		return hasDevice(devs, "DCU-4", "DCU-v2")
	})
	if hasDevice(devs, "DCU-4", "DCU-v1") {
		t.Fatalf("old catalog device type survived catalog reload: %+v", devs)
	}

	// 4. Replacing the node with a new UID must not reuse the deleted node's enriched devices.
	unblock()
	waitForDevice("re-enriched DCU-4", func(devs []*biz.DeviceInfo) bool {
		return hasDevice(devs, "0x9001-DCU-4", "DCU-v2")
	})
	blockCh2 := make(chan struct{})
	dcuProvider.mu.Lock()
	dcuProvider.block = blockCh2
	dcuProvider.mu.Unlock()
	t.Cleanup(func() { close(blockCh2) })

	if err := k8sClient.CoreV1().Nodes().Delete(context.Background(), dcuNode.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete dcu node: %v", err)
	}
	recreatedDCU := updatedDCU.DeepCopy()
	recreatedDCU.UID = "uid-dcu-v2"
	recreatedDCU.ResourceVersion = ""
	if _, err := k8sClient.CoreV1().Nodes().Create(context.Background(), recreatedDCU, metav1.CreateOptions{}); err != nil {
		t.Fatalf("recreate dcu node: %v", err)
	}
	devs = waitForDevice("recreated DCU node UID", func(devs []*biz.DeviceInfo) bool {
		for _, d := range devs {
			if d.NodeUid == "uid-dcu-v2" && d.Id == "DCU-4" {
				return true
			}
		}
		return false
	})
	if hasDevice(devs, "0x9001-DCU-4", "") {
		t.Fatalf("recreated node UID reused previous UID's enriched device: %+v", devs)
	}
}

func TestNodeUpdateFiltersVolatileLocksAndSingleModelHandshakes(t *testing.T) {
	now := metav1.Now()
	singleModelNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "npu-single",
			UID:               "uid-npu-single",
			ResourceVersion:   "10",
			CreationTimestamp: now,
			Labels:            map[string]string{"accelerator": "ascend"},
			Annotations: map[string]string{
				ascend.RegisterAnnotationPrefix + "Ascend910B3": "[]",
			},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastHeartbeatTime: now}},
		},
	}

	ignoredCases := []struct {
		name   string
		mutate func(*corev1.Node)
	}{
		{"mutex-lock", func(n *corev1.Node) { n.Annotations[nvidia.NodeLockNvidia] = "2026-12-14T00:00:00Z,default,p0" }},
		{"nvidia-handshake", func(n *corev1.Node) { n.Annotations[nvidia.HandshakeAnnos] = "Reported_2026.12.14 00:00:00" }},
		{"dcu-handshake", func(n *corev1.Node) { n.Annotations[hygon.HandshakeAnnos] = "Reported_2026.12.14 00:00:00" }},
		{"single-model-ascend-handshake", func(n *corev1.Node) {
			n.Annotations[ascend.HandshakeAnnotationPrefix+"Ascend910B3"] = "Reported_2026.12.14 00:01:00"
		}},
		{"lock-and-single-handshake", func(n *corev1.Node) {
			n.Annotations[nvidia.NodeLockNvidia] = "2026-12-14T00:00:00Z,default,p0"
			n.Annotations[ascend.HandshakeAnnotationPrefix+"Ascend910B3"] = "Reported_2026.12.14 00:02:00"
		}},
	}
	for _, tc := range ignoredCases {
		next := singleModelNode.DeepCopy()
		next.ResourceVersion = "11"
		tc.mutate(next)
		if nodeUpdateAffectsInventory(singleModelNode, next) {
			t.Fatalf("%s update should not trigger node inventory refresh", tc.name)
		}
	}

	mixedCases := []struct {
		name   string
		mutate func(*corev1.Node)
	}{
		{"handshake-plus-cordon", func(n *corev1.Node) {
			n.Annotations[nvidia.HandshakeAnnos] = "Reported_2026.12.14 00:00:00"
			n.Spec.Unschedulable = true
		}},
		{"handshake-plus-ready-flip", func(n *corev1.Node) {
			n.Annotations[nvidia.HandshakeAnnos] = "Reported_2026.12.14 00:00:00"
			n.Status.Conditions[0].Status = corev1.ConditionFalse
		}},
		{"handshake-plus-registration", func(n *corev1.Node) {
			n.Annotations[ascend.HandshakeAnnotationPrefix+"Ascend910B3"] = "Reported_2026.12.14 00:03:00"
			n.Annotations[ascend.RegisterAnnotationPrefix+"Ascend910B3"] = `[{"id":"npu-0"}]`
		}},
		{"handshake-plus-unknown-annotation", func(n *corev1.Node) {
			n.Annotations[nvidia.NodeLockNvidia] = "lock"
			n.Annotations["vendor.example/custom"] = "1"
		}},
		{"empty-handshake-suffix", func(n *corev1.Node) {
			n.Annotations[ascend.HandshakeAnnotationPrefix] = "Reported_2026.12.14 00:03:00"
		}},
	}
	for _, tc := range mixedCases {
		next := singleModelNode.DeepCopy()
		next.ResourceVersion = "12"
		tc.mutate(next)
		if !nodeUpdateAffectsInventory(singleModelNode, next) {
			t.Fatalf("%s update must still trigger node inventory refresh", tc.name)
		}
	}

	// Dual-model Ascend registration must still refresh on handshake updates so
	// duplicate device ID tie-breaking updates immediately.
	catalog := devicecatalog.Static{Current: parseTestCatalog(t, `
vnpus:
  - chipName: 910B3
    commonWord: Ascend910B3
    resourceName: huawei.com/Ascend910B3
    memoryAllocatable: 65536
    aiCore: 20
    aiCPU: 7
  - chipName: 910B4
    commonWord: Ascend910B4
    resourceName: huawei.com/Ascend910B4
    memoryAllocatable: 32768
    aiCore: 20
    aiCPU: 7
`)}
	dualNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "npu-dual",
			UID:               "uid-npu-dual",
			ResourceVersion:   "20",
			CreationTimestamp: now,
			Labels:            map[string]string{"accelerator": "ascend"},
			Annotations: map[string]string{
				ascend.RegisterAnnotationPrefix + "Ascend910B3":  "Ascend910B3-0,10,65536,100,Ascend910B3,0,true:",
				ascend.RegisterAnnotationPrefix + "Ascend910B4":  "Ascend910B3-0,10,32768,100,Ascend910B4,0,true:",
				ascend.HandshakeAnnotationPrefix + "Ascend910B3": "Reported_2026.12.14 10:00:00",
				ascend.HandshakeAnnotationPrefix + "Ascend910B4": "Reported_2026.12.14 10:05:00",
			},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastHeartbeatTime: now}},
		},
	}
	// Duplicate ID across two models uses same ID in both annotations.
	dualNode.Annotations[ascend.RegisterAnnotationPrefix+"Ascend910B3"] = `[{"id":"npu-dup-0","count":10,"devmem":65536,"devcore":20,"type":"Ascend910B3","health":true}]`
	dualNode.Annotations[ascend.RegisterAnnotationPrefix+"Ascend910B4"] = `[{"id":"npu-dup-0","count":10,"devmem":32768,"devcore":20,"type":"Ascend910B4","health":true}]`

	dualFlipped := dualNode.DeepCopy()
	dualFlipped.ResourceVersion = "21"
	dualFlipped.Annotations[ascend.HandshakeAnnotationPrefix+"Ascend910B3"] = "Reported_2026.12.14 10:10:00"
	if !nodeUpdateAffectsInventory(dualNode, dualFlipped) {
		t.Fatal("dual-model Ascend handshake update must trigger node inventory refresh")
	}

	// Custom Ascend commonWord colliding with Hygon's handshake suffix ("dcu") must
	// still refresh when multiple Ascend registrations coexist on the node.
	dualCustomDCU := dualNode.DeepCopy()
	dualCustomDCU.Annotations[ascend.RegisterAnnotationPrefix+"dcu"] = dualNode.Annotations[ascend.RegisterAnnotationPrefix+"Ascend910B4"]
	delete(dualCustomDCU.Annotations, ascend.RegisterAnnotationPrefix+"Ascend910B4")
	dualCustomDCUFlipped := dualCustomDCU.DeepCopy()
	dualCustomDCUFlipped.ResourceVersion = "22"
	dualCustomDCUFlipped.Annotations[hygon.HandshakeAnnos] = "Reported_2026.12.14 10:15:00"
	if !nodeUpdateAffectsInventory(dualCustomDCU, dualCustomDCUFlipped) {
		t.Fatal("dual-model Ascend handshake update for custom commonWord dcu must trigger node inventory refresh")
	}

	k8sClient := fake.NewSimpleClientset(dualNode)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	factory := informers.NewSharedInformerFactory(k8sClient, 0)
	data := &Data{k8sCl: k8sClient, informers: factory, ctx: ctx}
	logger := log.NewStdLogger(io.Discard)
	ascendProvider := ascend.NewAscend(nil, log.NewHelper(logger), "accelerator=ascend", catalog)
	sel, err := ascendProvider.GetNodeDevicePluginLabels()
	if err != nil {
		t.Fatal(err)
	}
	repoIface, err := NewNodeRepo(data, []nodeProvider{{Provider: ascendProvider, selector: sel}}, logger, catalog)
	if err != nil {
		t.Fatal(err)
	}
	repo := repoIface.(*nodeRepo)

	waitWinner := func(wantType string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			got, err := repo.GetNode(context.Background(), string(dualNode.UID))
			if err == nil && len(got.Devices) == 1 && got.Devices[0].Type == wantType {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for Ascend winner %q, last=%+v err=%v", wantType, got, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitWinner("Ascend910B4")

	if _, err := k8sClient.CoreV1().Nodes().Update(context.Background(), dualFlipped, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitWinner("Ascend910B3")
}
