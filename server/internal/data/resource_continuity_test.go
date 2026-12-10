package data

import (
	"context"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"

	pb "vgpu/api/observability/v1"
	"vgpu/internal/conf"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/resourceview"
	"vgpu/internal/service"
)

// A real API server supplies a resource version on every LIST. The client-go
// tracker leaves it empty by default, so its WATCH cannot prove continuity.
func newResourceTestClient(objects ...runtime.Object) *fake.Clientset {
	client := fake.NewSimpleClientset(objects...)
	client.PrependReactor("list", "*", func(a kt.Action) (bool, runtime.Object, error) {
		action := a.(kt.ListActionImpl)
		list, err := client.Tracker().List(action.GetResource(), action.GetKind(), action.GetNamespace())
		if err != nil {
			return true, nil, err
		}
		metadata, err := meta.ListAccessor(list)
		if err != nil {
			return true, nil, err
		}
		metadata.SetResourceVersion("100")
		return true, list, nil
	})
	return client
}

func startResourceTestSource(t *testing.T, client *fake.Clientset, catalog *mutableCatalog, selectors map[string]string) (*podRepo, resourceview.SnapshotSource) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	factory, continuity := newTrackedInformerFactory(ctx, client, 0)
	data := &Data{k8sCl: client, informers: factory, continuity: continuity, ctx: ctx}
	logger := log.NewStdLogger(io.Discard)
	repo, err := NewPodRepo(data, logger, &conf.Bootstrap{}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	providers := NewNodeProviders(data, selectors, logger, catalog)
	source := NewResourceSnapshotSource(data, providers, logger, catalog, repo.facts)
	return repo, source
}

func TestProductionContinuityZeroRecoveryAndNodeUIDReplacement(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-old", ResourceVersion: "1", Annotations: map[string]string{"hami.io/node-nvidia-register": "GPU-a,10,16384,100,T4,0,true:"}}, Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("10")}}}
	other := node.DeepCopy()
	other.Name, other.UID = "node-b", "other-uid"
	other.Annotations["hami.io/node-nvidia-register"] = "GPU-b,10,16384,100,T4,0,true:"
	client := newResourceTestClient(node, other)
	streams := make(chan watch.Interface, 5)
	client.PrependWatchReactor("pods", func(a kt.Action) (bool, watch.Interface, error) {
		w, err := client.Tracker().Watch(a.GetResource(), a.GetNamespace())
		streams <- w
		return true, w, err
	})
	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	catalog.current.ResourceNames = map[string]devicecatalog.DeviceResourceNames{"NVIDIA": {Count: "nvidia.com/gpu"}}
	repo, source := startResourceTestSource(t, client, catalog, map[string]string{"NVIDIA": ""})
	snapshot := func() resourceview.Snapshot {
		v, e := source.Snapshot(context.Background())
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	awaitContinuity(t, func() bool { s := snapshot(); return len(s.Devices) == 2 && s.Devices[0].AllocationCoverage.Complete })
	if got := snapshot().Devices[0].AllocationCoverage; got.Total == nil || *got.Total != 0 {
		t.Fatal("empty live source did not establish zero")
	}
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "worker", Namespace: "work", UID: "pod-old", ResourceVersion: "2",
			Annotations: map[string]string{"hami.io/vgpu-node": "node-a", "hami.io/vgpu-devices-allocated": ";"},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-a",
			Containers: []corev1.Container{{
				Name: "app", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if _, err := client.CoreV1().Pods(p.Namespace).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitContinuity(t, func() bool {
		s := snapshot()
		c := s.Devices[0].AllocationCoverage
		if c.Complete || c.Total != nil || !s.Devices[1].AllocationCoverage.Complete {
			return false
		}
		for _, source := range c.Sources {
			if source.Source == "hami_annotation:NVIDIA" && source.Params["completeness"] == "candidate_allocation_source_missing" {
				return true
			}
		}
		return false
	})
	p.ResourceVersion = "3"
	p.Annotations["hami.io/vgpu-devices-allocated"] = "GPU-a,NVIDIA,4096,20:;"
	if _, err := client.CoreV1().Pods(p.Namespace).Update(context.Background(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitContinuity(t, func() bool {
		d := snapshot().Devices[0]
		return d.AllocationCoverage.Complete && len(d.EffectiveOccupancies) == 1
	})
	// A dependent Node/catalog replay is not proved by matching Pod RV alone.
	entry, _ := repo.facts.Get(p.UID)
	repo.facts.PutWithRevision(entry.Facts, func() bool { return true }, "pending-dependent-replay")
	pending := snapshot()
	if pending.Devices[0].AllocationCoverage.Complete {
		t.Fatal("old dependency revision accepted as complete")
	}
	if other := pending.Devices[1]; other.Identity.Node != "node-b" || !other.AllocationCoverage.Complete || other.AllocationCoverage.Total == nil || *other.AllocationCoverage.Total != 0 {
		t.Fatalf("node-a replay invalidated unaffected node-b: %+v", other.AllocationCoverage)
	}
	// Conflicting bindings put both nodes in scope. Without either binding,
	// the graph cannot safely limit the replay to any particular node.
	for _, binding := range []struct{ bound, assigned string }{{"node-a", "node-b"}, {"", ""}} {
		entry.Facts.NodeName = binding.bound
		entry.Facts.Metadata.Annotations["hami.io/vgpu-node"] = binding.assigned
		repo.facts.PutWithRevision(entry.Facts, func() bool { return true }, "pending-dependent-replay")
		s := snapshot()
		if s.Devices[0].AllocationCoverage.Complete || s.Devices[1].AllocationCoverage.Complete {
			t.Fatalf("replay with bindings %+v must leave both nodes incomplete", binding)
		}
	}
	repo.onFactsPod(p)
	awaitContinuity(t, func() bool { return snapshot().Devices[0].AllocationCoverage.Complete })
	(<-streams).Stop()
	awaitContinuity(t, func() bool { return !snapshot().Devices[0].AllocationCoverage.Complete })
	s := snapshot()
	if s.Devices[1].AllocationCoverage.Complete {
		t.Fatal("Pod watch interruption must invalidate allocations on both nodes")
	}
	if !s.NodeCoverage.Complete || !s.DeviceCoverage.Complete || !s.Devices[0].Coverage.Complete {
		t.Fatal("Pod watch interruption invalidated independent physical device inventory")
	}
	awaitContinuity(t, func() bool { return snapshot().Devices[0].AllocationCoverage.Complete })
	lists := map[string]int{}
	for _, action := range client.Actions() {
		if action.GetVerb() == "list" {
			lists[action.GetResource().Resource]++
		}
	}
	if lists["pods"] != 2 || lists["nodes"] != 1 {
		t.Fatalf("unexpected LIST counts: %v", lists)
	}
	node.UID = "node-new"
	node.ResourceVersion = "3"
	if _, err := client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitContinuity(t, func() bool {
		s := snapshot()
		return s.Devices[0].Identity.NodeUID == "node-new" && len(s.Devices[0].EffectiveOccupancies) == 0 && !s.Devices[0].AllocationCoverage.Complete
	})
	p.ResourceVersion = "4"
	if _, err := client.CoreV1().Pods(p.Namespace).Update(context.Background(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitContinuity(t, func() bool {
		entry, ok := repo.facts.Get(p.UID)
		return ok && entry.Facts.Metadata.ResourceVersion == "4"
	})
	if len(snapshot().Devices[0].EffectiveOccupancies) != 0 || repo.facts.NodeAssignment(p.UID).UID != "node-old" {
		t.Fatal("later replay forgot the replaced assignment Node UID")
	}
	if err := client.CoreV1().Pods(p.Namespace).Delete(context.Background(), p.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	p.UID = "pod-new"
	p.ResourceVersion = "5"
	if _, err := client.CoreV1().Pods(p.Namespace).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitContinuity(t, func() bool {
		d := snapshot().Devices[0]
		return d.AllocationCoverage.Complete && len(d.EffectiveOccupancies) == 1 && d.EffectiveOccupancies[0].PodUID == "pod-new"
	})
	if _, exists := repo.facts.Get("pod-old"); exists {
		t.Fatal("old Pod UID revived")
	}
	if err := client.CoreV1().Pods(p.Namespace).Delete(context.Background(), p.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitContinuity(t, func() bool {
		d := snapshot().Devices[0]
		return d.AllocationCoverage.Complete && d.AllocationCoverage.Total != nil && *d.AllocationCoverage.Total == 0
	})
}

type hookCatalogSource struct {
	devicecatalog.Source
	calls  atomic.Int32
	onCall func(call int32)
}

func (h *hookCatalogSource) Snapshot() *devicecatalog.Snapshot {
	call := h.calls.Add(1)
	if h.onCall != nil {
		h.onCall(call)
	}
	return h.Source.Snapshot()
}

func newContinuityClusterFixture(t *testing.T) (*fake.Clientset, *podRepo, *resourceSnapshotSource, chan *watch.RaceFreeFakeWatcher, chan *watch.RaceFreeFakeWatcher, *corev1.Pod, *corev1.Pod, *mutableCatalog) {
	t.Helper()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gpu-node", UID: "node-gpu", ResourceVersion: "1",
			Annotations: map[string]string{"hami.io/node-nvidia-register": "GPU-a,10,16384,100,T4,0,true:"},
		},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("10")}},
	}
	other := node.DeepCopy()
	other.Name, other.UID = "gpu-node-b", "node-gpu-b"
	other.Annotations["hami.io/node-nvidia-register"] = "GPU-b,10,16384,100,T4,0,true:"
	gpuPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gpu-pod", Namespace: "work", UID: "pod-gpu", ResourceVersion: "2",
			Annotations: map[string]string{"hami.io/vgpu-node": "gpu-node", "hami.io/vgpu-devices-allocated": "GPU-a,NVIDIA,4096,20:;"},
		},
		Spec: corev1.PodSpec{
			NodeName: "gpu-node",
			Containers: []corev1.Container{{
				Name:      "app",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	cpuPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cpu-pod", Namespace: "work", UID: "pod-cpu", ResourceVersion: "3"},
		Spec:       corev1.PodSpec{NodeName: "outside-gpu-pool", Containers: []corev1.Container{{Name: "app"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	client := newResourceTestClient(node, other, gpuPod, cpuPod)
	podStreams := make(chan *watch.RaceFreeFakeWatcher, 4)
	nodeStreams := make(chan *watch.RaceFreeFakeWatcher, 4)
	client.PrependWatchReactor("pods", func(a kt.Action) (bool, watch.Interface, error) {
		w, err := client.Tracker().Watch(a.GetResource(), a.GetNamespace())
		if err == nil {
			podStreams <- w.(*watch.RaceFreeFakeWatcher)
		}
		return true, w, err
	})
	client.PrependWatchReactor("nodes", func(a kt.Action) (bool, watch.Interface, error) {
		w, err := client.Tracker().Watch(a.GetResource(), a.GetNamespace())
		if err == nil {
			nodeStreams <- w.(*watch.RaceFreeFakeWatcher)
		}
		return true, w, err
	})
	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	catalog.current.ResourceNames = map[string]devicecatalog.DeviceResourceNames{"NVIDIA": {Count: "nvidia.com/gpu"}}
	repo, source := startResourceTestSource(t, client, catalog, map[string]string{"NVIDIA": ""})
	src := source.(*resourceSnapshotSource)
	awaitContinuity(t, func() bool {
		snap, err := src.Snapshot(context.Background())
		return err == nil && len(snap.Devices) == 2 && snap.NodeCoverage.GetComplete() && snap.Devices[0].AllocationCoverage.GetComplete() && len(snap.Devices[0].EffectiveOccupancies) == 1
	})
	return client, repo, src, podStreams, nodeStreams, gpuPod, cpuPod, catalog
}

func TestCapturePreservesCompletenessAcrossBookmarksAndMidBuildUpdates(t *testing.T) {
	for _, mode := range []string{"bookmark-during-read", "cpu-pod-update-during-build", "gpu-pod-update-during-build"} {
		t.Run(mode, func(t *testing.T) {
			client, repo, src, podStreams, _, gpuPod, cpuPod, catalog := newContinuityClusterFixture(t)
			ctx := context.Background()
			podWatch := <-podStreams

			pauseAt := int32(2) // after providerfacts.Build, before watchHealthy
			if mode == "bookmark-during-read" {
				pauseAt = 1 // between snapshot() and AllocationSnapshot()
			}
			entered := make(chan struct{})
			proceed := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(proceed) }) }
			t.Cleanup(release)
			src.catalog = &hookCatalogSource{
				Source: catalog,
				onCall: func(call int32) {
					if call == pauseAt {
						close(entered)
						<-proceed
					}
				},
			}

			type captureResult struct {
				cap *ClusterCapture
				err error
			}
			done := make(chan captureResult, 1)
			go func() {
				c, err := src.Capture(ctx)
				done <- captureResult{c, err}
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("Capture did not reach pause point")
			}

			switch mode {
			case "bookmark-during-read":
				podWatch.Action(watch.Bookmark, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "200"}})
				awaitContinuity(t, func() bool { s := src.continuity.pods.snapshot(); return s.ready && s.rv == "200" })
			case "cpu-pod-update-during-build":
				update := cpuPod.DeepCopy()
				update.ResourceVersion = "4"
				update.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", RestartCount: 1}}
				if _, err := client.CoreV1().Pods(cpuPod.Namespace).UpdateStatus(ctx, update, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				awaitContinuity(t, func() bool {
					entry, ok := repo.facts.Get(cpuPod.UID)
					return ok && entry.Facts.Metadata.ResourceVersion == "4"
				})
			case "gpu-pod-update-during-build":
				update := gpuPod.DeepCopy()
				update.ResourceVersion = "5"
				update.Annotations["hami.io/vgpu-devices-allocated"] = "GPU-a,NVIDIA,6144,35:;"
				if _, err := client.CoreV1().Pods(gpuPod.Namespace).Update(ctx, update, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				awaitContinuity(t, func() bool {
					entry, ok := repo.facts.Get(gpuPod.UID)
					return ok && entry.Facts.Metadata.ResourceVersion == "5"
				})
			}
			release()

			res := <-done
			if res.err != nil {
				t.Fatalf("Capture() error = %v", res.err)
			}
			snap := res.cap.Resources
			if !res.cap.Pods.Coverage.GetComplete() {
				t.Fatalf("Pods.Coverage degraded on %s: %+v", mode, res.cap.Pods.Coverage)
			}
			if !snap.NodeCoverage.GetComplete() || !snap.DeviceCoverage.GetComplete() {
				t.Fatalf("inventory coverage degraded on %s: node=%+v dev=%+v", mode, snap.NodeCoverage, snap.DeviceCoverage)
			}
			for _, d := range snap.Devices {
				if !d.AllocationCoverage.GetComplete() {
					t.Fatalf("device %s AllocationCoverage degraded on %s: %+v", d.Identity.DeviceID, mode, d.AllocationCoverage)
				}
			}
			// Consistent point-in-time snapshot retains the pre-update 4 GiB / 0.2 share allocation.
			occ := snap.Devices[0].EffectiveOccupancies[0]
			if got, ok := occ.ComputeAllocatedShare.KnownValue(); !ok || math.Abs(got-0.2) > 1e-9 {
				t.Fatalf("compute allocation = (%v, %t), want 0.2 from point-in-time snapshot", got, ok)
			}
		})
	}
}

func TestCaptureDegradesWithExactReasonOnMidBuildWatchClose(t *testing.T) {
	for _, stream := range []string{"pod-watch-closed", "node-watch-closed"} {
		t.Run(stream, func(t *testing.T) {
			_, _, src, podStreams, nodeStreams, _, _, catalog := newContinuityClusterFixture(t)
			podWatch := <-podStreams
			nodeWatch := <-nodeStreams

			entered := make(chan struct{})
			proceed := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(proceed) }) }
			t.Cleanup(release)
			src.catalog = &hookCatalogSource{
				Source: catalog,
				onCall: func(call int32) {
					if call == 2 { // post-Build, before watchHealthy
						close(entered)
						<-proceed
					}
				},
			}

			type captureResult struct {
				cap *ClusterCapture
				err error
			}
			done := make(chan captureResult, 1)
			go func() {
				c, err := src.Capture(context.Background())
				done <- captureResult{c, err}
			}()
			<-entered

			if stream == "pod-watch-closed" {
				podWatch.Stop()
				awaitContinuity(t, func() bool { return !src.continuity.pods.snapshot().ready })
			} else {
				nodeWatch.Stop()
				awaitContinuity(t, func() bool { return !src.continuity.nodes.snapshot().ready })
			}
			release()

			res := <-done
			if res.err != nil {
				t.Fatalf("Capture() error = %v", res.err)
			}
			snap := res.cap.Resources
			hasReason := func(c *pb.Coverage, want string) bool {
				for _, s := range c.GetSources() {
					if s.GetParams()["continuity"] == want {
						return true
					}
				}
				return false
			}
			if stream == "pod-watch-closed" {
				if !snap.NodeCoverage.GetComplete() || !snap.DeviceCoverage.GetComplete() {
					t.Fatal("mid-Build Pod watch close must not degrade physical Node/Device inventory")
				}
				if res.cap.Pods.Coverage.GetComplete() || res.cap.Pods.Coverage.Total != nil || !hasReason(res.cap.Pods.Coverage, "watch_closed") {
					t.Fatalf("Pods.Coverage = %+v, want incomplete with nil total and watch_closed", res.cap.Pods.Coverage)
				}
				for _, d := range snap.Devices {
					if d.AllocationCoverage.GetComplete() || !hasReason(d.AllocationCoverage, "watch_closed") {
						t.Fatalf("device %s AllocationCoverage = %+v, want incomplete with watch_closed", d.Identity.DeviceID, d.AllocationCoverage)
					}
				}
			} else {
				if !res.cap.Pods.Coverage.GetComplete() {
					t.Fatalf("node watch close must not degrade Pods.Coverage: %+v", res.cap.Pods.Coverage)
				}
				if snap.NodeCoverage.GetComplete() || !hasReason(snap.NodeCoverage, "watch_closed") {
					t.Fatalf("NodeCoverage = %+v, want incomplete with watch_closed", snap.NodeCoverage)
				}
				if snap.DeviceCoverage.GetComplete() || !hasReason(snap.DeviceCoverage, "watch_closed") {
					t.Fatalf("DeviceCoverage = %+v, want incomplete with watch_closed", snap.DeviceCoverage)
				}
				for _, d := range snap.Devices {
					if d.AllocationCoverage.GetComplete() || !hasReason(d.AllocationCoverage, "watch_closed") {
						t.Fatalf("device %s AllocationCoverage = %+v, want incomplete with watch_closed", d.Identity.DeviceID, d.AllocationCoverage)
					}
				}
			}
		})
	}
}

func TestOverviewRecoversMidReadGPUAllocationChangeWithoutMixingSnapshots(t *testing.T) {
	client, repo, src, _, _, gpuPod, _, catalog := newContinuityClusterFixture(t)
	ctx := context.Background()

	// An interleaved GPU Pod allocation update between snapshot() and
	// AllocationSnapshot() degrades the first raw read without mixing old and
	// new allocations, and OverviewService retries once to return the complete
	// updated allocation summary.
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(proceed) }) }
	t.Cleanup(release)
	src.catalog = &hookCatalogSource{
		Source: catalog,
		onCall: func(call int32) {
			if call == 1 {
				close(entered)
				<-proceed
			}
		},
	}

	overviewSvc := service.NewOverviewService(resourceview.WithObservations(src, nil))
	type replyResult struct {
		reply *pb.InventoryReply
		err   error
	}
	done := make(chan replyResult, 1)
	go func() {
		r, err := overviewSvc.GetInventory(ctx, &pb.InventoryRequest{})
		done <- replyResult{r, err}
	}()
	<-entered

	update := gpuPod.DeepCopy()
	update.ResourceVersion = "5"
	update.Annotations["hami.io/vgpu-devices-allocated"] = "GPU-a,NVIDIA,6144,35:;"
	if _, err := client.CoreV1().Pods(gpuPod.Namespace).Update(ctx, update, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitContinuity(t, func() bool {
		entry, ok := repo.facts.Get(gpuPod.UID)
		return ok && entry.Facts.Metadata.ResourceVersion == "5" && len(entry.Occupancies) == 1
	})
	release()

	// OverviewService retries once after 50ms and returns the complete new 0.35 / 6 GiB snapshot.
	res := <-done
	if res.err != nil {
		t.Fatalf("GetInventory() error = %v", res.err)
	}
	summary := res.reply.GetSummary()
	const wantMem = float64(6144 * 1024 * 1024)
	if summary == nil || summary.GetMemoryAllocatedBytes() != wantMem || math.Abs(summary.GetComputeAllocatedRatio()-0.35) > 1e-9 {
		t.Fatalf("GetInventory() summary after mid-read GPU allocation update = %+v, want mem=%g compute=0.35", summary, wantMem)
	}
}

func TestOverviewRetriesMidReadNodeUpdateDespiteDerivedDeviceCoverage(t *testing.T) {
	client, _, src, _, _, _, _, catalog := newContinuityClusterFixture(t)
	ctx := context.Background()

	entered := make(chan struct{})
	proceed := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(proceed) }) }
	t.Cleanup(release)
	src.catalog = &hookCatalogSource{
		Source: catalog,
		onCall: func(call int32) {
			if call == 1 {
				close(entered)
				<-proceed
			}
		},
	}

	overviewSvc := service.NewOverviewService(resourceview.WithObservations(src, nil))
	type replyResult struct {
		reply *pb.InventoryReply
		err   error
	}
	done := make(chan replyResult, 1)
	go func() {
		r, err := overviewSvc.GetInventory(ctx, &pb.InventoryRequest{})
		done <- replyResult{r, err}
	}()
	<-entered

	otherNode, err := client.CoreV1().Nodes().Get(ctx, "gpu-node-b", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	updated := otherNode.DeepCopy()
	updated.ResourceVersion = "12"
	updated.Annotations["example.io/heartbeat"] = "tick"
	if _, err := client.CoreV1().Nodes().Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitContinuity(t, func() bool {
		return src.continuity.nodes.snapshot().rv == "12"
	})
	release()

	res := <-done
	if res.err != nil {
		t.Fatalf("GetInventory() error = %v", res.err)
	}
	const wantMem = float64(4096 * 1024 * 1024)
	summary := res.reply.GetSummary()
	if !res.reply.GetNodeCoverage().GetComplete() || !res.reply.GetDeviceCoverage().GetComplete() {
		t.Fatalf("expected retry to recover node/device coverage, got node=%+v dev=%+v", res.reply.GetNodeCoverage(), res.reply.GetDeviceCoverage())
	}
	if summary == nil || summary.GetMemoryAllocatedBytes() != wantMem || math.Abs(summary.GetComputeAllocatedRatio()-0.2) > 1e-9 {
		t.Fatalf("summary = %+v, want mem=%g compute=0.2", summary, wantMem)
	}
}

func TestCaptureLateTerminalWatchReasonReplacesEarlierTransientOnExactSource(t *testing.T) {
	for _, target := range []string{"node", "pod"} {
		t.Run(target, func(t *testing.T) {
			client, repo, src, podStreams, nodeStreams, _, cpuPod, catalog := newContinuityClusterFixture(t)
			ctx := context.Background()
			podWatch := <-podStreams
			nodeWatch := <-nodeStreams

			firstEntered := make(chan struct{})
			firstProceed := make(chan struct{})
			secondEntered := make(chan struct{})
			secondProceed := make(chan struct{})
			var rel1, rel2 sync.Once
			t.Cleanup(func() {
				rel1.Do(func() { close(firstProceed) })
				rel2.Do(func() { close(secondProceed) })
			})
			src.catalog = &hookCatalogSource{
				Source: catalog,
				onCall: func(call int32) {
					switch call {
					case 1:
						close(firstEntered)
						<-firstProceed
					case 2:
						close(secondEntered)
						<-secondProceed
					}
				},
			}

			type captureResult struct {
				cap *ClusterCapture
				err error
			}
			done := make(chan captureResult, 1)
			go func() {
				c, err := src.Capture(ctx)
				done <- captureResult{c, err}
			}()

			// First pause (pre-unchanged): trigger consumer_pending_or_changed on target source.
			<-firstEntered
			if target == "node" {
				n, err := client.CoreV1().Nodes().Get(ctx, "gpu-node-b", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				u := n.DeepCopy()
				u.ResourceVersion = "15"
				u.Annotations["example.io/tick"] = "1"
				if _, err := client.CoreV1().Nodes().Update(ctx, u, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				awaitContinuity(t, func() bool { return src.continuity.nodes.snapshot().rv == "15" })
			} else {
				u := cpuPod.DeepCopy()
				u.ResourceVersion = "15"
				u.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", RestartCount: 1}}
				if _, err := client.CoreV1().Pods(cpuPod.Namespace).UpdateStatus(ctx, u, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				awaitContinuity(t, func() bool {
					e, ok := repo.facts.Get(cpuPod.UID)
					return ok && e.Facts.Metadata.ResourceVersion == "15"
				})
			}
			rel1.Do(func() { close(firstProceed) })

			// Second pause (post-Build, pre-watchHealthy): terminate target watch with 403 Forbidden.
			<-secondEntered
			forbidden := apierrors.NewForbidden(corev1.Resource(target+"s"), "", nil).ErrStatus
			if target == "node" {
				nodeWatch.Error(&forbidden)
				awaitContinuity(t, func() bool { return !src.continuity.nodes.snapshot().ready })
			} else {
				podWatch.Error(&forbidden)
				awaitContinuity(t, func() bool { return !src.continuity.pods.snapshot().ready })
			}
			rel2.Do(func() { close(secondProceed) })

			res := <-done
			if res.err != nil {
				t.Fatalf("Capture() error = %v", res.err)
			}
			snap := res.cap.Resources
			findSource := func(c *pb.Coverage, name string) *pb.SourceState {
				for _, s := range c.GetSources() {
					if s.GetSource() == name {
						return s
					}
				}
				return nil
			}
			nodeTransient, allocTransient := resourceview.TransientContinuityScope(snap)
			if target == "node" {
				s := findSource(snap.NodeCoverage, "shared_node_informer")
				if s == nil || s.GetState() != resourceview.Unknown || s.GetReason() != "no_permission" || s.GetParams()["continuity"] != "watch_forbidden" {
					t.Fatalf("shared_node_informer = %+v, want unknown/no_permission/watch_forbidden", s)
				}
				if nodeTransient {
					t.Fatal("watch_forbidden on NodeCoverage must not be classified as transient")
				}
				podSrc := findSource(snap.Devices[0].AllocationCoverage, "shared_pod_informer")
				if podSrc == nil || podSrc.GetState() != resourceview.Known {
					t.Fatalf("healthy shared_pod_informer was falsely degraded: %+v", podSrc)
				}
			} else {
				podsCov := res.cap.Pods.Coverage
				podsSrc := findSource(podsCov, "shared_pod_informer")
				if podsCov.GetComplete() || podsCov.Total != nil || podsSrc == nil || podsSrc.GetState() != resourceview.Unknown || podsSrc.GetReason() != "no_permission" || podsSrc.GetParams()["continuity"] != "watch_forbidden" {
					t.Fatalf("Pods.Coverage = %+v, want incomplete with nil total and unknown/no_permission/watch_forbidden", podsCov)
				}
				allocCov := snap.Devices[0].AllocationCoverage
				podSrc := findSource(allocCov, "shared_pod_informer")
				if podSrc == nil || podSrc.GetState() != resourceview.Unknown || podSrc.GetReason() != "no_permission" || podSrc.GetParams()["continuity"] != "watch_forbidden" {
					t.Fatalf("shared_pod_informer = %+v, want unknown/no_permission/watch_forbidden", podSrc)
				}
				if allocTransient {
					t.Fatal("watch_forbidden on AllocationCoverage must not be classified as transient")
				}
				nodeSrc := findSource(allocCov, "shared_node_informer")
				if nodeSrc == nil || nodeSrc.GetState() != resourceview.Known {
					t.Fatalf("healthy shared_node_informer was falsely blamed for Pod watch_forbidden: %+v", nodeSrc)
				}
				hamiSrc := findSource(allocCov, "hami_annotation:NVIDIA")
				if hamiSrc == nil || hamiSrc.GetState() != resourceview.Known {
					t.Fatalf("healthy hami_annotation:NVIDIA was falsely blamed for Pod watch_forbidden: %+v", hamiSrc)
				}
			}
		})
	}
}

func TestOverviewRecoversPendingDependentFactReplayAfterNodeAdd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	for _, tc := range []struct {
		name        string
		deviceID    string
		wantRecover bool
	}{
		{name: "registered card recovers once replay completes", deviceID: "GPU-a", wantRecover: true},
		{name: "unregistered card stops retrying once replay settles", deviceID: "GPU-unregistered", wantRecover: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newResourceTestClient()
			var pause atomic.Bool
			entered, proceed := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(proceed) }) }
			t.Cleanup(release)

			base := &mutableCatalog{current: loadedTestCatalog(t)}
			base.current.ResourceNames = map[string]devicecatalog.DeviceResourceNames{"NVIDIA": {Count: "nvidia.com/gpu"}}
			producerCatalog := &hookCatalogSource{
				Source: base,
				onCall: func(int32) {
					if pause.CompareAndSwap(true, false) {
						close(entered)
						<-proceed
					}
				},
			}

			factory, continuity := newTrackedInformerFactory(ctx, client, 0)
			data := &Data{k8sCl: client, informers: factory, continuity: continuity, ctx: ctx}
			logger := log.NewStdLogger(io.Discard)
			repo, err := NewPodRepo(data, logger, &conf.Bootstrap{}, producerCatalog)
			if err != nil {
				t.Fatal(err)
			}
			providers := NewNodeProviders(data, map[string]string{"NVIDIA": ""}, logger, base)
			src := NewResourceSnapshotSource(data, providers, logger, base, repo.facts).(*resourceSnapshotSource)
			awaitContinuity(t, func() bool {
				snap, snapErr := src.Snapshot(ctx)
				return snapErr == nil && snap.NodeCoverage.GetComplete() && continuity.pods.snapshot().ready
			})

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gpu-pod", Namespace: "work", UID: "pod-uid", ResourceVersion: "101",
					Annotations: map[string]string{
						"hami.io/vgpu-node":              "gpu-node",
						"hami.io/vgpu-devices-allocated": tc.deviceID + ",NVIDIA,4096,20:;",
					},
				},
				Spec: corev1.PodSpec{
					NodeName: "gpu-node",
					Containers: []corev1.Container{{
						Name:      "app",
						Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
					}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			if _, err := client.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			awaitContinuity(t, func() bool {
				entry, ok := repo.facts.Get(pod.UID)
				return ok && entry.InputRevision == factInputRevision(base.current, nil)
			})

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gpu-node", UID: "node-uid", ResourceVersion: "102",
					Annotations: map[string]string{"hami.io/node-nvidia-register": "GPU-a,10,16384,100,T4,0,true:"},
				},
				Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("10")}},
			}
			pause.Store(true)
			if _, err := client.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("dependent Pod replay did not start")
			}

			before, err := src.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(before.Devices) != 1 || before.Devices[0].AllocationCoverage.GetComplete() {
				t.Fatalf("expected incomplete AllocationCoverage before replay, got %+v", before.Devices)
			}
			if _, allocTransient := resourceview.TransientContinuityScope(before); !allocTransient {
				t.Fatalf("expected dependent_fact_replay_pending + unmatched_allocation_identity to be retryable, cov=%+v", before.Devices[0].AllocationCoverage)
			}

			if tc.wantRecover {
				counter := &hookCatalogSource{
					Source: base,
					onCall: func(call int32) {
						if call == 2 {
							release()
							awaitContinuity(t, func() bool {
								entry, ok := repo.facts.Get(pod.UID)
								return ok && entry.InputRevision == factInputRevision(base.current, node)
							})
						}
					},
				}
				src.catalog = counter
				overview := service.NewOverviewService(resourceview.WithObservations(src, nil))
				reply, err := overview.GetInventory(ctx, &pb.InventoryRequest{})
				if err != nil {
					t.Fatal(err)
				}
				const wantMem = float64(4096 * 1024 * 1024)
				summary := reply.GetSummary()
				if summary == nil || summary.GetMemoryAllocatedBytes() != wantMem || math.Abs(summary.GetComputeAllocatedRatio()-0.2) > 1e-9 {
					t.Fatalf("expected retry to recover 4 GiB / 0.2 compute, got %+v", summary)
				}
				if gotCalls := counter.calls.Load() / 2; gotCalls != 2 {
					t.Fatalf("expected single retry (2 captures), got %d", gotCalls)
				}
				return
			}

			// Release replay and verify steady-state unregistered device ID never retries.
			release()
			awaitContinuity(t, func() bool {
				entry, ok := repo.facts.Get(pod.UID)
				return ok && entry.InputRevision == factInputRevision(base.current, node)
			})
			counter := &hookCatalogSource{Source: base}
			src.catalog = counter
			overview := service.NewOverviewService(resourceview.WithObservations(src, nil))
			reply, err := overview.GetInventory(ctx, &pb.InventoryRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if gotCalls := counter.calls.Load() / 2; gotCalls != 1 {
				t.Fatalf("steady-state unregistered device must not retry, got %d captures", gotCalls)
			}
			if reply.GetSummary() != nil && (reply.GetSummary().ComputeAllocatedRatio != nil || reply.GetSummary().MemoryAllocatedBytes != nil) {
				t.Fatalf("unregistered device must keep allocation summary omitted, got %+v", reply.GetSummary())
			}
		})
	}
}
