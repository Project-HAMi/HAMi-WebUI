package data

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/util"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	typedcore "k8s.io/client-go/kubernetes/typed/core/v1"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

var testDeviceConfig = &conf.DeviceConfig{Enabled: true, Namespace: "kube-system", Name: "hami-scheduler-device"}

func deviceConfigMap(t *testing.T, fixture string) *corev1.ConfigMap {
	t.Helper()
	content, err := os.ReadFile("../devicecatalog/testdata/" + fixture)
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "hami-scheduler-device", ResourceVersion: "1"},
		Data:       map[string]string{defaultDeviceConfigKey: string(content)},
	}
}

func startTestCatalog(t *testing.T, client kubernetes.Interface, config *conf.DeviceConfig) devicecatalog.Source {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	source := newDeviceCatalog(ctx, client, config, log.NewHelper(log.NewStdLogger(io.Discard)), 5*time.Second)
	t.Cleanup(func() {
		cancel()
		if catalog, ok := source.(*deviceCatalog); ok {
			catalog.close()
		}
	})
	return source
}

func waitForCatalog(t *testing.T, source devicecatalog.Source, want devicecatalog.State) *devicecatalog.Snapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if snapshot := source.Snapshot(); snapshot.State == want {
			return snapshot
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("catalog state = %s (%s), want %s", source.Snapshot().State, source.Snapshot().Reason, want)
	return nil
}

func TestDeviceCatalogDisabledWithoutAReference(t *testing.T) {
	for _, config := range []*conf.DeviceConfig{nil, {Namespace: "kube-system", Name: "x"}, {Enabled: true, Name: "x"}} {
		if state := startTestCatalog(t, fake.NewSimpleClientset(), config).Snapshot().State; state != devicecatalog.StateDisabled {
			t.Fatalf("%v gave %s", config, state)
		}
	}
}

func TestDeviceCatalogLoadsUpdatesAndNotifies(t *testing.T) {
	client := fake.NewSimpleClientset(deviceConfigMap(t, "hami-v2.9.0.yaml"))
	source := startTestCatalog(t, client, testDeviceConfig)
	snapshot := source.Snapshot()
	if snapshot.State != devicecatalog.StateLoaded || len(snapshot.Ascend["Ascend910C"].Templates) != 0 || snapshot.ResourceVersion != "1" {
		t.Fatalf("first read = %+v", snapshot)
	}
	if !snapshot.NodeResourceNames["enflame.com/vgcu-percentage"] || snapshot.NodeResourceNames["birentech.com/gpu"] {
		t.Fatalf("wrong inventory keys for v2.9.0: %v", snapshot.NodeResourceNames)
	}
	var mu sync.Mutex
	var changes [][2]*devicecatalog.Snapshot
	source.Subscribe(func(previous, current *devicecatalog.Snapshot) {
		mu.Lock()
		changes = append(changes, [2]*devicecatalog.Snapshot{previous, current})
		mu.Unlock()
	})
	updated := deviceConfigMap(t, "hami-v2.10.0.yaml")
	if _, err := client.CoreV1().ConfigMaps("kube-system").Update(context.Background(), updated, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Subscribers run after the snapshot is swapped, so wait for them rather than for the snapshot.
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		var last [2]*devicecatalog.Snapshot
		if len(changes) > 0 {
			last = changes[len(changes)-1]
		}
		mu.Unlock()
		if last[1] != nil && len(last[1].Ascend["Ascend910C"].Templates) == 2 {
			if last[1].NodeResourceNames["enflame.com/vgcu-percentage"] || !last[1].NodeResourceNames["birentech.com/gpu"] {
				t.Fatalf("inventory keys did not follow catalog replacement: %v", last[1].NodeResourceNames)
			}
			if last[1] != source.Snapshot() {
				t.Fatal("the last change is not the current snapshot")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("subscribers never saw the updated configuration; first read had %d templates", len(snapshot.Ascend["Ascend910C"].Templates))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDeviceCatalogReportsMissingInvalidAndDeleted(t *testing.T) {
	missing := startTestCatalog(t, fake.NewSimpleClientset(), testDeviceConfig)
	waitForCatalog(t, missing, devicecatalog.StateMissing)

	noKey := deviceConfigMap(t, "hami-v2.10.0.yaml")
	noKey.Data = map[string]string{"other.yaml": "vnpus: []"}
	if snapshot := waitForCatalog(t, startTestCatalog(t, fake.NewSimpleClientset(noKey), testDeviceConfig), devicecatalog.StateInvalid); snapshot.Reason != `key "device-config.yaml" not found` {
		t.Fatalf("reason = %q", snapshot.Reason)
	}
	broken := deviceConfigMap(t, "hami-v2.10.0.yaml")
	broken.Data[defaultDeviceConfigKey] = "vnpus: ["
	waitForCatalog(t, startTestCatalog(t, fake.NewSimpleClientset(broken), testDeviceConfig), devicecatalog.StateInvalid)

	client := fake.NewSimpleClientset(deviceConfigMap(t, "hami-v2.10.0.yaml"))
	source := startTestCatalog(t, client, testDeviceConfig)
	waitForCatalog(t, source, devicecatalog.StateLoaded)
	if err := client.CoreV1().ConfigMaps("kube-system").Delete(context.Background(), "hami-scheduler-device", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitForCatalog(t, source, devicecatalog.StateMissing)
}

func TestDeviceCatalogReportsForbiddenWithoutWaitingAndRecovers(t *testing.T) {
	client := fake.NewSimpleClientset(deviceConfigMap(t, "hami-v2.10.0.yaml"))
	var forbidden atomic.Bool
	forbidden.Store(true)
	deny := func(action k8stesting.Action) (bool, runtime.Object, error) {
		if forbidden.Load() {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "hami-scheduler-device", errors.New("no RBAC"))
		}
		return false, nil, nil
	}
	client.PrependReactor("list", "configmaps", deny)
	started := time.Now()
	source := startTestCatalog(t, client, testDeviceConfig)
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("a forbidden read delayed startup by %s", elapsed)
	}
	if snapshot := source.Snapshot(); snapshot.State != devicecatalog.StateForbidden || snapshot.Loaded() {
		t.Fatalf("forbidden read = %+v", snapshot)
	}
	forbidden.Store(false)
	waitForCatalog(t, source, devicecatalog.StateLoaded)
}

func TestDeviceCatalogKeepsTheLastConfigurationOnTransientErrors(t *testing.T) {
	loaded := &devicecatalog.Snapshot{State: devicecatalog.StateLoaded, ResourceVersion: "7"}
	r := &deviceCatalog{now: time.Now, listErr: errors.New("connection reset"), listed: true}
	if got := r.build(loaded); got != loaded {
		t.Fatalf("transient error replaced the loaded configuration: %+v", got)
	}
	if got := r.build(&devicecatalog.Snapshot{State: devicecatalog.StateLoading}); got.State != devicecatalog.StateError {
		t.Fatalf("transient error before the first read = %+v", got)
	}
}

func TestSchedulingRequestsNameAscendResourcesFromTheDeviceConfiguration(t *testing.T) {
	content, err := os.ReadFile("../devicecatalog/testdata/hami-v2.10.0.yaml")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := devicecatalog.Parse(content)
	if err != nil {
		t.Fatal(err)
	}
	loaded := &devicecatalog.Snapshot{State: devicecatalog.StateLoaded, Ascend: parsed.Ascend}
	tests := []struct {
		name, value string
		want        biz.SchedulingResource
	}{
		{"huawei.com/Ascend910B3", "1", biz.SchedulingResource{Kind: "count", Vendor: "Ascend"}},
		{"huawei.com/Ascend910B3-memory", "16384", biz.SchedulingResource{Kind: "memory", Unit: "MiB", Vendor: "Ascend"}},
		{"huawei.com/Ascend910B3-core", "40", biz.SchedulingResource{Kind: "core", Unit: "%", Vendor: "Ascend"}},
		{"nvidia.com/gpu", "2", biz.SchedulingResource{Kind: "count", Vendor: "NVIDIA"}},
		{"custom.io/card", "1", biz.SchedulingResource{Kind: "raw"}},
	}
	for _, tt := range tests {
		tt.want.Name, tt.want.Value = tt.name, tt.value
		if got := schedulingResource(loaded, corev1.ResourceName(tt.name), resource.MustParse(tt.value)); got != tt.want {
			t.Errorf("%s = %+v, want %+v", tt.name, got, tt.want)
		}
	}
	if got := schedulingResource(nil, "huawei.com/Ascend910B3", resource.MustParse("1")); got.Kind != "raw" || got.Vendor != "" {
		t.Fatalf("without a configuration = %+v", got)
	}
}

type ctxObservingClient struct {
	kubernetes.Interface
	onConfigMapList  func(context.Context, metav1.ListOptions) (*corev1.ConfigMapList, error)
	onConfigMapWatch func(context.Context, metav1.ListOptions) (watch.Interface, error)
	onNodeGet        func(context.Context, string, metav1.GetOptions) (*corev1.Node, error)
	onNodeWatch      func(context.Context, metav1.ListOptions) (watch.Interface, error)
}

func (c ctxObservingClient) CoreV1() typedcore.CoreV1Interface {
	return ctxObservingCoreV1{
		CoreV1Interface:  c.Interface.CoreV1(),
		onConfigMapList:  c.onConfigMapList,
		onConfigMapWatch: c.onConfigMapWatch,
		onNodeGet:        c.onNodeGet,
		onNodeWatch:      c.onNodeWatch,
	}
}

type ctxObservingCoreV1 struct {
	typedcore.CoreV1Interface
	onConfigMapList  func(context.Context, metav1.ListOptions) (*corev1.ConfigMapList, error)
	onConfigMapWatch func(context.Context, metav1.ListOptions) (watch.Interface, error)
	onNodeGet        func(context.Context, string, metav1.GetOptions) (*corev1.Node, error)
	onNodeWatch      func(context.Context, metav1.ListOptions) (watch.Interface, error)
}

func (c ctxObservingCoreV1) ConfigMaps(namespace string) typedcore.ConfigMapInterface {
	return ctxObservingConfigMaps{
		ConfigMapInterface: c.CoreV1Interface.ConfigMaps(namespace),
		onList:             c.onConfigMapList,
		onWatch:            c.onConfigMapWatch,
	}
}

func (c ctxObservingCoreV1) Nodes() typedcore.NodeInterface {
	return ctxObservingNodes{
		NodeInterface: c.CoreV1Interface.Nodes(),
		onGet:         c.onNodeGet,
		onWatch:       c.onNodeWatch,
	}
}

type ctxObservingConfigMaps struct {
	typedcore.ConfigMapInterface
	onList  func(context.Context, metav1.ListOptions) (*corev1.ConfigMapList, error)
	onWatch func(context.Context, metav1.ListOptions) (watch.Interface, error)
}

func (c ctxObservingConfigMaps) List(ctx context.Context, opts metav1.ListOptions) (*corev1.ConfigMapList, error) {
	if c.onList != nil {
		return c.onList(ctx, opts)
	}
	return c.ConfigMapInterface.List(ctx, opts)
}

func (c ctxObservingConfigMaps) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	if c.onWatch != nil {
		return c.onWatch(ctx, opts)
	}
	return c.ConfigMapInterface.Watch(ctx, opts)
}

type ctxObservingNodes struct {
	typedcore.NodeInterface
	onGet   func(context.Context, string, metav1.GetOptions) (*corev1.Node, error)
	onWatch func(context.Context, metav1.ListOptions) (watch.Interface, error)
}

func (c ctxObservingNodes) Get(ctx context.Context, name string, opts metav1.GetOptions) (*corev1.Node, error) {
	if c.onGet != nil {
		return c.onGet(ctx, name, opts)
	}
	return c.NodeInterface.Get(ctx, name, opts)
}

func (c ctxObservingNodes) Watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	if c.onWatch != nil {
		return c.onWatch(ctx, opts)
	}
	return c.NodeInterface.Watch(ctx, opts)
}

type trackingWatch struct {
	watch.Interface
	once    sync.Once
	stopped chan struct{}
}

func (w *trackingWatch) Stop() {
	w.once.Do(func() {
		w.Interface.Stop()
		close(w.stopped)
	})
}

func TestDeviceCatalogCancelsInFlightListAndExitsOnDataClose(t *testing.T) {
	listStarted := make(chan struct{})
	listCanceled := make(chan struct{})
	var startOnce, cancelOnce sync.Once

	client := ctxObservingClient{
		Interface: fake.NewSimpleClientset(),
		onConfigMapList: func(ctx context.Context, _ metav1.ListOptions) (*corev1.ConfigMapList, error) {
			startOnce.Do(func() { close(listStarted) })
			<-ctx.Done()
			cancelOnce.Do(func() { close(listCanceled) })
			return nil, ctx.Err()
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &Data{k8sCl: client, ctx: ctx}
	cfg := &conf.Bootstrap{DeviceConfig: testDeviceConfig}

	type result struct {
		source  devicecatalog.Source
		cleanup func()
	}
	done := make(chan result, 1)
	go func() {
		src, cleanup := NewDeviceCatalog(d, cfg, log.NewStdLogger(io.Discard))
		done <- result{source: src, cleanup: cleanup}
	}()

	select {
	case <-listStarted:
	case <-time.After(2 * time.Second):
		d.close()
		t.Fatal("device catalog never started initial ConfigMap LIST")
	}

	d.close()

	select {
	case <-listCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight ConfigMap LIST was not canceled when Data closed")
	}

	var res result
	select {
	case res = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("NewDeviceCatalog did not return promptly after Data closed")
	}

	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		res.cleanup()
	}()
	select {
	case <-cleanupDone:
	case <-time.After(2 * time.Second):
		t.Fatal("device catalog goroutines did not exit promptly on cleanup")
	}
}

func TestDeviceCatalogCancelsInFlightWatchAndExitsOnContextCancel(t *testing.T) {
	watchStarted := make(chan struct{})
	watchCanceled := make(chan struct{})
	var startOnce, cancelOnce sync.Once

	client := ctxObservingClient{
		Interface: fake.NewSimpleClientset(deviceConfigMap(t, "hami-v2.10.0.yaml")),
		onConfigMapWatch: func(ctx context.Context, _ metav1.ListOptions) (watch.Interface, error) {
			startOnce.Do(func() { close(watchStarted) })
			<-ctx.Done()
			cancelOnce.Do(func() { close(watchCanceled) })
			return nil, ctx.Err()
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := &Data{k8sCl: client, ctx: ctx}
	src, cleanup := NewDeviceCatalog(d, &conf.Bootstrap{DeviceConfig: testDeviceConfig}, log.NewStdLogger(io.Discard))
	defer cleanup()

	if snapshot := src.Snapshot(); snapshot.State != devicecatalog.StateLoaded {
		t.Fatalf("initial snapshot = %+v, want loaded", snapshot)
	}

	select {
	case <-watchStarted:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("device catalog never entered ConfigMap WATCH")
	}

	cancel()

	select {
	case <-watchCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight ConfigMap WATCH was not canceled when Data context canceled")
	}

	catalog := src.(*deviceCatalog)
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		catalog.wait()
	}()
	select {
	case <-waited:
	case <-time.After(2 * time.Second):
		t.Fatal("device catalog goroutines did not exit promptly after Data context canceled")
	}
}

func TestDeviceCatalogStopsActiveWatchStreamOnCleanup(t *testing.T) {
	base := fake.NewSimpleClientset(deviceConfigMap(t, "hami-v2.10.0.yaml"))
	watchStarted := make(chan struct{})
	watchStopped := make(chan struct{})
	var startOnce sync.Once

	base.PrependWatchReactor("configmaps", func(action k8stesting.Action) (bool, watch.Interface, error) {
		upstream, err := base.Tracker().Watch(action.GetResource(), action.GetNamespace())
		if err != nil {
			return true, nil, err
		}
		startOnce.Do(func() { close(watchStarted) })
		return true, &trackingWatch{Interface: upstream, stopped: watchStopped}, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := &Data{k8sCl: base, ctx: ctx}
	src, cleanup := NewDeviceCatalog(d, &conf.Bootstrap{DeviceConfig: testDeviceConfig}, log.NewStdLogger(io.Discard))

	if snapshot := src.Snapshot(); snapshot.State != devicecatalog.StateLoaded {
		cleanup()
		t.Fatalf("initial snapshot = %+v, want loaded", snapshot)
	}

	select {
	case <-watchStarted:
	case <-time.After(2 * time.Second):
		cleanup()
		t.Fatal("device catalog never started active watch stream")
	}

	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		cleanup()
	}()

	select {
	case <-watchStopped:
	case <-time.After(2 * time.Second):
		t.Fatal("active ConfigMap watch stream was not stopped on cleanup")
	}
	select {
	case <-cleanupDone:
	case <-time.After(2 * time.Second):
		t.Fatal("device catalog cleanup did not return promptly")
	}
}

func TestDeviceCatalogCleanupCancelsInFlightOnCatalogChangeNodeGet(t *testing.T) {
	initialCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "hami-scheduler-device", ResourceVersion: "1"},
		Data:       map[string]string{defaultDeviceConfigKey: "vnpus: []\n"},
	}
	base := fake.NewSimpleClientset(initialCM)

	var nodeGetCalls atomic.Int32
	nodeGetStarted := make(chan struct{})
	nodeGetCanceled := make(chan struct{})
	var startOnce, cancelOnce sync.Once

	client := ctxObservingClient{
		Interface: base,
		onNodeGet: func(ctx context.Context, _ string, _ metav1.GetOptions) (*corev1.Node, error) {
			nodeGetCalls.Add(1)
			startOnce.Do(func() { close(nodeGetStarted) })
			<-ctx.Done()
			cancelOnce.Do(func() { close(nodeGetCanceled) })
			return nil, ctx.Err()
		},
	}

	// Keep Data's context live during catalogCleanup to match Wire's LIFO cleanup order.
	dataCtx, cancelData := context.WithCancel(context.Background())
	defer cancelData()
	d := &Data{k8sCl: client, ctx: dataCtx}
	src, catalogCleanup := NewDeviceCatalog(d, &conf.Bootstrap{DeviceConfig: testDeviceConfig}, log.NewStdLogger(io.Discard))
	defer catalogCleanup()

	if snapshot := src.Snapshot(); snapshot.State != devicecatalog.StateLoaded {
		t.Fatalf("initial snapshot = %+v, want loaded", snapshot)
	}

	podIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, name := range []string{"pod-1", "pod-2"} {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      name,
				UID:       k8stypes.UID("uid-" + name),
				Annotations: map[string]string{
					util.AssignedNodeAnnotations:          "missing-node",
					"hami.io/CustomNPU-devices-allocated": "NPU-0,CustomNPU,8192,10:;",
				},
			},
			Spec: corev1.PodSpec{NodeName: "missing-node"},
		}
		if err := podIndexer.Add(pod); err != nil {
			t.Fatal(err)
		}
	}
	emptyNodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	repo := &podRepo{
		data:         d,
		factsCatalog: src,
		podLister:    listerscorev1.NewPodLister(podIndexer),
		nodeLister:   listerscorev1.NewNodeLister(emptyNodes),
		pods:         map[k8stypes.UID]*biz.PodInfo{},
		log:          log.NewHelper(log.NewStdLogger(io.Discard)),
		ascend:       ascend.Decoder{Catalog: src},
	}
	src.Subscribe(repo.onCatalogChange)

	updatedCM := initialCM.DeepCopy()
	updatedCM.ResourceVersion = "2"
	updatedCM.Data[defaultDeviceConfigKey] = `vnpus:
  - chipName: Custom910
    commonWord: CustomNPU
    resourceName: huawei.com/CustomNPU
    resourceMemoryName: huawei.com/CustomNPU-memory
    resourceCoreName: huawei.com/CustomNPU-core
    memoryAllocatable: 32768
    memoryCapacity: 32768
    memoryFactor: 1
    aiCore: 20
    aiCPU: 7
`
	if _, err := base.CoreV1().ConfigMaps("kube-system").Update(context.Background(), updatedCM, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-nodeGetStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("onCatalogChange never reached fallback Nodes().Get")
	}

	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		catalogCleanup()
	}()

	select {
	case <-nodeGetCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight Nodes().Get during onCatalogChange was not canceled by catalog cleanup")
	}
	select {
	case <-cleanupDone:
	case <-time.After(2 * time.Second):
		t.Fatal("catalog cleanup did not return promptly after canceling onCatalogChange")
	}
	if calls := nodeGetCalls.Load(); calls != 1 {
		t.Fatalf("Nodes().Get calls = %d, want 1 (loop must stop after cancellation)", calls)
	}
}

func TestDeviceCatalogDetachedListCannotOutliveCleanup(t *testing.T) {
	listEntered := make(chan struct{})
	releaseList := make(chan struct{})
	listFinished := make(chan struct{})
	var enterOnce, finishOnce sync.Once

	cm := deviceConfigMap(t, "hami-v2.10.0.yaml")
	client := ctxObservingClient{
		Interface: fake.NewSimpleClientset(),
		onConfigMapList: func(_ context.Context, _ metav1.ListOptions) (*corev1.ConfigMapList, error) {
			enterOnce.Do(func() { close(listEntered) })
			<-releaseList
			defer finishOnce.Do(func() { close(listFinished) })
			return &corev1.ConfigMapList{
				ListMeta: metav1.ListMeta{ResourceVersion: "1"},
				Items:    []corev1.ConfigMap{*cm},
			}, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := newDeviceCatalog(ctx, client, testDeviceConfig, log.NewHelper(log.NewStdLogger(io.Discard)), 50*time.Millisecond)
	catalog := src.(*deviceCatalog)

	select {
	case <-listEntered:
	case <-time.After(2 * time.Second):
		close(releaseList)
		catalog.close()
		t.Fatal("detached ListFunc never started")
	}

	var calledAfterClose atomic.Bool
	catalog.Subscribe(func(_, _ *devicecatalog.Snapshot) {
		calledAfterClose.Store(true)
	})

	// Close catalog while Reflector.list's detached goroutine is still blocked in ListFunc.
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		catalog.close()
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		close(releaseList)
		t.Fatal("catalog.close() did not return promptly")
	}

	// Now let the detached ListFunc finish and verify recordList/subscribers are gated off.
	close(releaseList)
	select {
	case <-listFinished:
	case <-time.After(2 * time.Second):
		t.Fatal("detached ListFunc did not finish after release")
	}
	if calledAfterClose.Load() {
		t.Fatal("subscriber was invoked after catalog.close() returned")
	}
}
