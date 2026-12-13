package data

import (
	"context"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	listerscorev1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/podfacts"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/resourceview"
	"vgpu/internal/service"
)

func newTestPodRepoWithPods(t *testing.T, catalog *devicecatalog.Snapshot, pods ...*corev1.Pod) *podRepo {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
		cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
	})
	for _, p := range pods {
		if err := indexer.Add(p); err != nil {
			t.Fatalf("add pod %s: %v", p.Name, err)
		}
	}
	resNames, err := schedulingResources(nil)
	if err != nil {
		t.Fatalf("schedulingResources: %v", err)
	}
	var src devicecatalog.Source
	if catalog != nil {
		src = devicecatalog.Static{Current: catalog}
	}
	return &podRepo{
		podLister:               listerscorev1.NewPodLister(indexer),
		schedulingResourceNames: resNames,
		factsCatalog:            src,
		pods:                    map[k8stypes.UID]*biz.PodInfo{},
	}
}

func TestListPodOwnerMetaSpecCompleteContainersSidecarsAndMPIRole(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	ctrl := true
	created := time.Date(2026, 6, 1, 9, 30, 0, 0, time.UTC)

	gpuWithFailingCPUSidecar := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "serving",
			Name:              "vllm-0",
			UID:               "pod-vllm-0",
			CreationTimestamp: metav1.NewTime(created),
			Annotations:       map[string]string{"hami.io/vgpu-node": "node-1"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "vllm-rs", UID: "rs-1", Controller: &ctrl,
			}},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-1",
			InitContainers: []corev1.Container{
				{Name: "download-weights", Image: "busybox:1.36"},
				{Name: "istio-proxy", Image: "istio/proxyv2:1.24", RestartPolicy: &always},
			},
			Containers: []corev1.Container{
				{
					Name:  "vllm",
					Image: "vllm/vllm-openai:v0.7",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
					},
				},
				{
					Name:  "metrics-agent",
					Image: "prom/agent:1",
					Resources: corev1.ResourceRequirements{
						// Explicit zero GPU must NOT mark a CPU container as requesting GPU.
						Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionFalse,
				Reason: "ContainersNotReady",
			}},
			InitContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "download-weights",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}},
				},
				{
					Name:         "istio-proxy",
					Ready:        false,
					RestartCount: 4,
					State:        corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off"}},
				},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "vllm", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
				{Name: "metrics-agent", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	}

	mpiLauncher := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "training",
			Name:      "mpi-launcher",
			UID:       "pod-mpi-launcher",
			Labels:    map[string]string{"training.kubeflow.org/job-role": "launcher"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubeflow.org/v2beta1", Kind: "MPIJob", Name: "allreduce", UID: "mpi-1", Controller: &ctrl,
			}},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node-1",
			Containers: []corev1.Container{{Name: "launcher", Image: "mpi:1"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	mirrorPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "kube-system",
			Name:        "static-pod-node-1",
			UID:         "pod-mirror",
			Annotations: map[string]string{corev1.MirrorPodAnnotationKey: "hash"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "Node", Name: "node-1", UID: "node-uid-1", Controller: &ctrl,
			}},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "agent:1"}}},
	}

	ascendCatalog := &devicecatalog.Snapshot{
		State: devicecatalog.StateLoaded,
		ResourceNames: map[string]devicecatalog.DeviceResourceNames{
			"Ascend": {Count: "huawei.com/Ascend910B"},
		},
	}
	ascendPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "ascend-worker", UID: "pod-ascend"},
		Spec: corev1.PodSpec{
			NodeName: "node-npu",
			Containers: []corev1.Container{{
				Name: "trainer",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"huawei.com/Ascend910B": resource.MustParse("1")},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	repo := newTestPodRepoWithPods(t, ascendCatalog, gpuWithFailingCPUSidecar, mpiLauncher, mirrorPod, ascendPod)
	metaMap, err := repo.ListPodOwnerMeta(context.Background())
	if err != nil {
		t.Fatalf("ListPodOwnerMeta: %v", err)
	}

	vllmMeta := metaMap["pod-vllm-0"]
	if vllmMeta.PodReady || !vllmMeta.HasReady {
		t.Fatalf("vllm PodReady = (%v, has=%v), want (false, true)", vllmMeta.PodReady, vllmMeta.HasReady)
	}
	if !vllmMeta.InitUsageReleased {
		t.Fatalf("expected InitUsageReleased=true after ordinary init download-weights succeeded")
	}
	if len(vllmMeta.Containers) != 4 {
		t.Fatalf("len(Containers) = %d, want 4 spec-complete containers", len(vllmMeta.Containers))
	}
	wantNames := []string{"download-weights", "istio-proxy", "vllm", "metrics-agent"}
	wantKinds := []string{"init", "sidecar", "regular", "regular"}
	wantStatuses := []string{biz.ContainerStatusClosed, biz.ContainerStatusError, biz.ContainerStatusSuccess, biz.ContainerStatusSuccess}
	wantGPU := []bool{false, false, true, false}
	for i := range wantNames {
		c := vllmMeta.Containers[i]
		if c.Name != wantNames[i] || c.Kind != wantKinds[i] || c.Status != wantStatuses[i] || c.RequestedGPU != wantGPU[i] {
			t.Fatalf("container[%d] = %+v, want name=%s kind=%s status=%s gpu=%v",
				i, c, wantNames[i], wantKinds[i], wantStatuses[i], wantGPU[i])
		}
	}

	mpiMeta := metaMap["pod-mpi-launcher"]
	if mpiMeta.Role != "launcher" || mpiMeta.RoleKind != biz.PodRoleKindRole {
		t.Fatalf("MPI v0.6.0 job-role = (%q, %q), want (launcher, role)", mpiMeta.Role, mpiMeta.RoleKind)
	}

	mirrorMeta, ok := metaMap["pod-mirror"]
	if !ok {
		t.Fatalf("missing mirror/Node-owned pod entry in metaMap")
	}
	if mirrorMeta.Owner != nil {
		t.Fatalf("mirror/Node-owned pod should have nil Owner, got %+v", mirrorMeta.Owner)
	}

	ascendMeta := metaMap["pod-ascend"]
	if !ascendMeta.HAMiAssigned || len(ascendMeta.Containers) != 1 || !ascendMeta.Containers[0].RequestedGPU {
		t.Fatalf("catalog-registered Ascend GPU request not recognized: %+v", ascendMeta)
	}
}

func startLedgerContractAPI(t *testing.T, n *corev1.Node, p *corev1.Pod) (*service.ResourcesService, *podRepo) {
	t.Helper()
	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	catalog.current.ResourceNames = map[string]devicecatalog.DeviceResourceNames{"NVIDIA": {Count: "nvidia.com/gpu"}}
	repo, _ := startResourceTestSource(t, newResourceTestClient(n, p), catalog, map[string]string{"NVIDIA": ""})
	awaitContinuity(t, func() bool {
		_, ok := repo.facts.Get(p.UID)
		repo.mutex.RLock()
		defer repo.mutex.RUnlock()
		return ok && repo.pods[p.UID] != nil && repo.data.continuity.nodes.snapshot().ready && repo.data.continuity.pods.snapshot().ready
	})
	uid := string(n.UID)
	d := &biz.DeviceInfo{Id: "GPU-a", AliasId: "GPU-a", NodeName: n.Name, NodeUid: uid, Provider: biz.NvidiaGPUDevice, Devmem: 16384, Type: "T4"}
	logger := log.NewStdLogger(io.Discard)
	nodeUC := biz.NewNodeUsecase(&nodeRepo{nodes: map[k8stypes.UID]*biz.Node{n.UID: {Name: n.Name, Uid: uid, Devices: []*biz.DeviceInfo{d}}}}, logger)
	podUC := biz.NewPodUseCase(repo, logger)
	ctrs := service.NewContainerService(nodeUC, podUC)
	groups := service.NewWorkloadService(ctrs, biz.NewSchedulingUsecase(repo), nil, nil)
	return service.NewResourcesService(nil, service.NewCardService(nodeUC, podUC, nil), ctrs, groups, nil, nil, nil), repo
}

func TestLedgerUnboundInitNodeReplacementAndIncompletePeakGuards(t *testing.T) {
	ctx := context.Background()

	// 1. Unbound Pending Pod with preallocated init annotation must hold 0 cards and requested_unobserved.
	t.Run("unbound_init_never_allocated", func(t *testing.T) {
		n, p := coldAllocationObjects("NVIDIA")
		p.Spec.NodeName = ""
		p.Spec.InitContainers = []corev1.Container{*p.Spec.Containers[0].DeepCopy()}
		p.Spec.InitContainers[0].Name = "setup"
		p.Spec.Containers = []corev1.Container{{Name: "app"}}
		p.Annotations["hami.io/vgpu-devices-allocated"] = "GPU-a,NVIDIA,4096,20:;;"
		p.Status.Phase = corev1.PodPending
		api, _ := startLedgerContractAPI(t, n, p)
		det, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil {
			t.Fatal(err)
		}
		if det.Summary.Allocated.HasAllocation || len(det.Cards) != 0 || det.Pods[0].Containers[0].AllocationState != "requested_unobserved" {
			t.Fatalf("unbound init booked cards: alloc=%+v cards=%d state=%s", det.Summary.Allocated, len(det.Cards), det.Pods[0].Containers[0].AllocationState)
		}
	})

	// 2. Replacement node created after Pod was bound must never receive stale Pod memory.
	t.Run("node_replacement_never_books_new_node", func(t *testing.T) {
		n, p := coldAllocationObjects("NVIDIA")
		n.CreationTimestamp = metav1.NewTime(time.Unix(2000, 0))
		p.CreationTimestamp = metav1.NewTime(time.Unix(1000, 0))
		p.Status.Phase = corev1.PodRunning
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Unix(1500, 0))}}
		api, _ := startLedgerContractAPI(t, n, p)
		det, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil {
			t.Fatal(err)
		}
		if len(det.Cards) != 0 || det.Summary.Allocated.HasAllocation || det.Pods[0].NodeUid == string(n.UID) {
			t.Fatalf("stale Pod attributed to replacement node %s: cards=%+v podNodeUid=%q", n.UID, det.Cards, det.Pods[0].NodeUid)
		}
	})

	// 3. Incomplete init/app slot annotation must withhold unconfirmed peak instead of fabricating exact total.
	t.Run("incomplete_peak_withheld", func(t *testing.T) {
		n, p := coldAllocationObjects("NVIDIA")
		one := p.Spec.Containers[0]
		p.Spec.InitContainers = []corev1.Container{one}
		p.Spec.InitContainers[0].Name = "setup"
		p.Spec.Containers = []corev1.Container{one, one, one}
		p.Spec.Containers[1].Name, p.Spec.Containers[2].Name = "two", "three"
		p.Status.Phase = corev1.PodPending
		p.Annotations["hami.io/vgpu-devices-allocated"] = "GPU-a,NVIDIA,4096,20:;GPU-a,NVIDIA,2048,10:;"
		api, _ := startLedgerContractAPI(t, n, p)
		det, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil {
			t.Fatal(err)
		}
		if len(det.Cards) != 0 || det.Summary.Allocated.HasAllocation {
			t.Fatalf("incomplete 2-of-4 slot peak must be withheld, got cards=%+v alloc=%+v", det.Cards, det.Summary.Allocated)
		}
	})

	// 4. Native GPU sidecar matches node-scoped /api/v1/devices memoryUsed exactly (6144 == 6144).
	t.Run("native_sidecar_matches_node_scoped_devices", func(t *testing.T) {
		n, p := coldAllocationObjects("NVIDIA")
		always := corev1.ContainerRestartPolicyAlways
		sidecar := p.Spec.Containers[0].DeepCopy()
		sidecar.Name = "gpu-helper"
		sidecar.RestartPolicy = &always
		p.Spec.InitContainers = []corev1.Container{*sidecar}
		p.Annotations["hami.io/vgpu-devices-allocated"] = "GPU-a,NVIDIA,2048,10:;GPU-a,NVIDIA,4096,20:;"
		p.Status.Phase = corev1.PodRunning
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: sidecar.Name, Ready: true, State: running}}
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: p.Spec.Containers[0].Name, Ready: true, State: running}}
		api, _ := startLedgerContractAPI(t, n, p)
		det, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil || len(det.Cards) != 1 {
			t.Fatalf("get workload: %+v, %v", det, err)
		}
		nodeDevs, err := api.ListDevices(ctx, &pb.ListDevicesRequest{NodeName: n.Name, NodeUid: string(n.UID)})
		if err != nil || len(nodeDevs.List) != 1 || !nodeDevs.List[0].GetNodeAllocationComplete() {
			t.Fatalf("node-scoped devices: %+v, %v", nodeDevs, err)
		}
		if det.Cards[0].CardMemoryMib != 6144 || int64(nodeDevs.List[0].MemoryUsed) != 6144 {
			t.Fatalf("cardMemoryMib=%d node-scoped devices=%d, want 6144 == 6144", det.Cards[0].CardMemoryMib, nodeDevs.List[0].MemoryUsed)
		}
	})

	// 5. Ascend init peak with unknown compute cores still preserves confirmed memory matching node-scoped devices.
	t.Run("init_peak_unknown_cores_keeps_known_memory", func(t *testing.T) {
		n, p := coldAllocationObjects("Ascend")
		initCtr := p.Spec.Containers[0].DeepCopy()
		initCtr.Name = "setup"
		p.Spec.InitContainers = []corev1.Container{*initCtr}
		p.Spec.Containers = []corev1.Container{{Name: "app"}}
		p.Status.Phase = corev1.PodPending
		delete(p.Annotations, ascend.VNPUModeAnnotation)
		p.Annotations["hami.io/Ascend910B3-devices-allocated"] += ";"
		cat := &mutableCatalog{current: loadedTestCatalog(t)}
		repo, _ := startResourceTestSource(t, newResourceTestClient(n, p), cat, map[string]string{"Ascend": ""})
		awaitContinuity(t, func() bool {
			_, ok := repo.facts.Get(p.UID)
			repo.mutex.RLock()
			defer repo.mutex.RUnlock()
			return ok && repo.pods[p.UID] != nil && repo.data.continuity.nodes.snapshot().ready && repo.data.continuity.pods.snapshot().ready
		})
		uid := string(n.UID)
		d := &biz.DeviceInfo{Id: "NPU-0", AliasId: "NPU-0", NodeName: n.Name, NodeUid: uid, Provider: biz.AscendGPUDevice, Devmem: 65536, Type: "Ascend910B3"}
		logger := log.NewStdLogger(io.Discard)
		nodes := biz.NewNodeUsecase(&nodeRepo{nodes: map[k8stypes.UID]*biz.Node{n.UID: {Name: n.Name, Uid: uid, Devices: []*biz.DeviceInfo{d}}}}, logger)
		pods := biz.NewPodUseCase(repo, logger)
		ctrs := service.NewContainerService(nodes, pods)
		groups := service.NewWorkloadService(ctrs, biz.NewSchedulingUsecase(repo), nil, nil)
		api := service.NewResourcesService(nil, service.NewCardService(nodes, pods, nil), ctrs, groups, nil, nil, nil)

		nd, err := api.ListDevices(ctx, &pb.ListDevicesRequest{NodeName: n.Name, NodeUid: uid})
		if err != nil || len(nd.GetList()) != 1 || !nd.List[0].GetNodeAllocationComplete() || nd.List[0].MemoryUsed != 4096 || nd.List[0].GetCoreUsedKnown() {
			t.Fatalf("node-scoped Ascend control failed: %+v, err=%v", nd, err)
		}
		det, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil {
			t.Fatal(err)
		}
		if len(det.Cards) != 1 || det.Cards[0].CardMemoryMib != 4096 || det.Summary.Allocated.CoresKnown || det.Pods[0].Allocated.CoresKnown {
			t.Fatalf("Ascend init unknown cores lost known memory: cards=%+v alloc=%+v", det.Cards, det.Summary.Allocated)
		}
	})

	// 6. Stale RV13 facts must never confirm a damaged RV14 Pod before fact replay catches up.
	t.Run("incomplete_init_peak_across_fact_replay", func(t *testing.T) {
		n, p := coldAllocationObjects("NVIDIA")
		original := p.Spec.Containers[0]
		p.Spec.InitContainers = []corev1.Container{original}
		p.Spec.InitContainers[0].Name = "setup"
		p.Spec.Containers = []corev1.Container{original, original, original}
		p.Spec.Containers[1].Name, p.Spec.Containers[2].Name = "two", "three"
		p.Status.Phase = corev1.PodPending
		p.Annotations["hami.io/vgpu-devices-allocated"] = "GPU-a,NVIDIA,4096,20:;GPU-a,NVIDIA,2048,10:;GPU-a,NVIDIA,512,5:;GPU-a,NVIDIA,512,5:;"
		api, repo := startLedgerContractAPI(t, n, p)
		det0, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil || len(det0.Cards) != 1 {
			t.Fatalf("complete RV13 control failed: cards=%d err=%v", len(det0.GetCards()), err)
		}
		changed := p.DeepCopy()
		changed.ResourceVersion = "14"
		changed.Annotations["hami.io/vgpu-devices-allocated"] = "GPU-a,NVIDIA,8192,20:;GPU-a,NVIDIA,2048,10:;"
		if err := repo.podIndexer.Update(changed); err != nil {
			t.Fatal(err)
		}
		repo.onUpdatePod(p, changed)
		det1, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil || len(det1.Cards) != 0 {
			t.Fatalf("damaged RV14 booked against stale RV13 facts: cards=%+v err=%v", det1.GetCards(), err)
		}
		repo.onFactsPod(changed)
		det2, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil || len(det2.Cards) != 0 {
			t.Fatalf("after replay damaged RV14 still booked cards=%+v err=%v", det2.GetCards(), err)
		}
	})
}

type deleteBetweenReadsPodRepo struct {
	*podRepo
	once  sync.Once
	after func()
}

func (r *deleteBetweenReadsPodRepo) ListAll(ctx context.Context) ([]*biz.Container, error) {
	rows, err := r.podRepo.ListAll(ctx)
	if err == nil {
		r.once.Do(r.after)
	}
	return rows, err
}

func TestLedgerConcurrentDeleteNeverEmitsPhantomStandalonePod(t *testing.T) {
	n, p := coldAllocationObjects("NVIDIA")
	p.Status.Phase = corev1.PodRunning
	ctrl := true
	p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "training-rs", UID: "rs-uid", Controller: &ctrl}}
	client := newResourceTestClient(n, p)
	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	repo, _ := startResourceTestSource(t, client, catalog, map[string]string{"NVIDIA": ""})
	awaitContinuity(t, func() bool { rows, _ := repo.ListAll(context.Background()); return len(rows) == 1 })
	ctx := context.Background()
	wrap := &deleteBetweenReadsPodRepo{podRepo: repo, after: func() {
		if err := client.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		awaitContinuity(t, func() bool {
			_, err := repo.podLister.Pods(p.Namespace).Get(p.Name)
			rows, _ := repo.ListAll(ctx)
			return apierrors.IsNotFound(err) && len(rows) == 0
		})
	}}
	logger := log.NewStdLogger(io.Discard)
	nodes := biz.NewNodeUsecase(&nodeRepo{nodes: map[k8stypes.UID]*biz.Node{n.UID: {Name: n.Name, Uid: string(n.UID)}}}, logger)
	workloads := service.NewWorkloadService(service.NewContainerService(nodes, biz.NewPodUseCase(wrap, logger)), biz.NewSchedulingUsecase(repo), nil, nil)
	list, err := workloads.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range list.Items {
		if g.Owner.Kind == "Pod" {
			t.Fatalf("concurrent delete emitted phantom standalone Pod %s/%s (%d MiB)", g.Owner.Kind, g.Owner.Uid, g.Allocated.MemoryMib)
		}
	}
}

func TestWorkloadLedgerCurrentAllocationEvidence(t *testing.T) {
	ctx := context.Background()
	t.Run("conflicting_assignment", func(t *testing.T) {
		n, p := coldAllocationObjects("NVIDIA")
		p.Annotations["hami.io/vgpu-node"] = "another-node"
		p.Status.Phase = corev1.PodRunning
		api, _ := startLedgerContractAPI(t, n, p)
		nodeDevices, err := api.ListDevices(ctx, &pb.ListDevicesRequest{NodeName: n.Name, NodeUid: string(n.UID)})
		if err != nil || len(nodeDevices.GetList()) != 1 || nodeDevices.List[0].MemoryUsed != 0 {
			t.Fatalf("bound node device control: %v, %v", nodeDevices, err)
		}
		group, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil {
			t.Fatal(err)
		}
		if group.Summary.Allocated.HasAllocation || len(group.Cards) != 0 {
			t.Fatalf("bound node %s reports %d MiB for an assignment to %s; node device reports zero", n.Name, group.Summary.Allocated.MemoryMib, p.Annotations["hami.io/vgpu-node"])
		}
	})

	t.Run("regular_row_from_older_pod", func(t *testing.T) {
		n, p := coldAllocationObjects("NVIDIA")
		p.Status.Phase = corev1.PodRunning
		api, repo := startLedgerContractAPI(t, n, p)
		next := p.DeepCopy()
		next.ResourceVersion = "14"
		next.Annotations["hami.io/vgpu-devices-allocated"] = "GPU-a,NVIDIA,2048,20:;"
		if err := repo.podIndexer.Update(next); err != nil {
			t.Fatal(err)
		}
		// The fact listener has processed the update, the allocation listener has not.
		repo.onFactsPod(next)
		group, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil || group.GetSummary().GetAllocated().GetMemoryMib() != 2048 {
			t.Errorf("Pod RV14 reports %d MiB (err %v), current reservation is 2048 MiB", group.GetSummary().GetAllocated().GetMemoryMib(), err)
		}
		repo.onUpdatePod(p, next)
		group, err = api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil || group.GetSummary().GetAllocated().GetMemoryMib() != 2048 {
			t.Fatalf("after both listeners observed RV14: %v, %v", group, err)
		}
	})

	t.Run("detail_link_waits_for_its_cache", func(t *testing.T) {
		n, p := coldAllocationObjects("NVIDIA")
		api, repo := startLedgerContractAPI(t, n, p)
		added := p.DeepCopy()
		added.UID, added.Name, added.ResourceVersion = "second-uid", "second", "14"
		if err := repo.podIndexer.Add(added); err != nil {
			t.Fatal(err)
		}
		repo.onFactsPod(added)
		groupRequest := &pb.GetWorkloadGroupRequest{Uid: string(added.UID)}
		detailRequest := &pb.GetResourceContainerRequest{PodUid: string(added.UID), Container: added.Spec.Containers[0].Name}
		group, err := api.GetWorkloadGroup(ctx, groupRequest)
		if err != nil || group.GetSummary().GetAllocated().GetMemoryMib() != 4096 || group.Pods[0].Containers[0].DetailSupported {
			t.Fatalf("before the flat allocation cache received the Pod: %v, %v", group, err)
		}
		if _, err := api.GetContainer(ctx, detailRequest); err == nil {
			t.Fatal("expected the container detail to be unavailable before its listener runs")
		}
		repo.onAddPod(added)
		group, err = api.GetWorkloadGroup(ctx, groupRequest)
		if err != nil || !group.Pods[0].Containers[0].DetailSupported {
			t.Fatalf("after the flat allocation cache received the Pod: %v, %v", group, err)
		}
		if _, err := api.GetContainer(ctx, detailRequest); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("ordinary_init_release_between_listeners", func(t *testing.T) {
		n, p := coldAllocationObjects("NVIDIA")
		init := p.Spec.Containers[0].DeepCopy()
		init.Name = "setup"
		p.Spec.InitContainers = []corev1.Container{*init}
		p.Status.Phase = corev1.PodPending
		p.Annotations["hami.io/vgpu-devices-allocated"] = "GPU-a,NVIDIA,8192,20:;GPU-a,NVIDIA,1024,20:;"
		api, repo := startLedgerContractAPI(t, n, p)
		next := p.DeepCopy()
		next.ResourceVersion = "14"
		next.Status.Phase = corev1.PodRunning
		next.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name: init.Name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
		}}
		if err := repo.podIndexer.Update(next); err != nil {
			t.Fatal(err)
		}
		// The allocation listener has run, the fact listener has not.
		repo.onUpdatePod(p, next)
		group, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil {
			t.Fatal(err)
		}
		nodeDevices, err := api.ListDevices(ctx, &pb.ListDevicesRequest{NodeName: n.Name, NodeUid: string(n.UID)})
		if err != nil || len(nodeDevices.GetList()) != 1 || nodeDevices.List[0].MemoryUsed != 1024 {
			t.Fatalf("node device release control: %v, %v", nodeDevices, err)
		}
		if group.Summary.Allocated.MemoryMib != 1024 || group.Pods[0].Containers[0].AllocationState != "released" {
			t.Fatalf("completed init %s: workload reports %d MiB; node device reports 1024 MiB", group.Pods[0].Containers[0].AllocationState, group.Summary.Allocated.MemoryMib)
		}
	})

	t.Run("terminal_cpu_companion", func(t *testing.T) {
		n, p := coldAllocationObjects("NVIDIA")
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "cpu-exporter"}, corev1.Container{Name: "annotation-only"})
		p.Annotations["hami.io/vgpu-devices-allocated"] += ";GPU-a,NVIDIA,512,5:;"
		api, repo := startLedgerContractAPI(t, n, p)
		next := p.DeepCopy()
		next.ResourceVersion = "14"
		next.Status.Phase = corev1.PodSucceeded
		if err := repo.podIndexer.Update(next); err != nil {
			t.Fatal(err)
		}
		repo.onUpdatePod(p, next)
		repo.onFactsPod(next)
		group, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)})
		if err != nil {
			t.Fatal(err)
		}
		containers := group.Pods[0].Containers
		if containers[0].AllocationState != "released" || containers[1].AllocationState != "unrequested" || containers[2].AllocationState != "released" {
			t.Fatalf("terminal allocation states: app=%s cpu-exporter=%s annotation-only=%s; want released/unrequested/released", containers[0].AllocationState, containers[1].AllocationState, containers[2].AllocationState)
		}
	})
}

func TestPendingCambriconRequestsUseLoadedCatalog(t *testing.T) {
	config := deviceConfigMap(t, "hami-v2.10.0.yaml")
	shipped, err := devicecatalog.Parse([]byte(config.Data[defaultDeviceConfigKey]))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		names         *devicecatalog.CambriconConfig
		explicitCount bool
	}{
		{name: "shipped", names: shipped.Cambricon},
		{name: "custom", names: &devicecatalog.CambriconConfig{ResourceCountName: "ml.example.com/boards", ResourceMemoryName: "ml.example.com/memory", ResourceCoreName: "ml.example.com/cores"}},
		{name: "explicit_scheduling_count", names: shipped.Cambricon, explicitCount: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, pod := coldAllocationObjects("NVIDIA")
			pod.Spec.NodeName = ""
			pod.Annotations = nil
			pod.Status.Phase = corev1.PodPending
			cpu := pod.DeepCopy()
			cpu.Name, cpu.UID = "cpu-only", "cpu-only"
			cpu.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
			zero := cpu.DeepCopy()
			zero.Name, zero.UID = "zero", "zero"
			zero.Spec.Containers[0].Resources.Limits[corev1.ResourceName(tc.names.ResourceCountName)] = resource.MustParse("0")
			pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
				corev1.ResourceName(tc.names.ResourceCountName):  resource.MustParse("1"),
				corev1.ResourceName(tc.names.ResourceMemoryName): resource.MustParse("256"),
				corev1.ResourceName(tc.names.ResourceCoreName):   resource.MustParse("40"),
			}
			catalog := &mutableCatalog{current: &devicecatalog.Snapshot{State: devicecatalog.StateLoaded, Cambricon: tc.names}}
			client := newResourceTestClient(pod, cpu, zero)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			factory, continuity := newTrackedInformerFactory(ctx, client, 0)
			settings := &conf.Bootstrap{}
			if tc.explicitCount {
				settings.Scheduling = &conf.Scheduling{ResourceNames: []string{tc.names.ResourceCountName}}
			}
			logger := log.NewStdLogger(io.Discard)
			repo, err := NewPodRepo(&Data{k8sCl: client, informers: factory, continuity: continuity, ctx: ctx}, logger, settings, catalog)
			if err != nil {
				t.Fatal(err)
			}
			awaitContinuity(t, func() bool {
				entry, ok := repo.facts.Get(pod.UID)
				return ok && entry.Facts.Candidate == podfacts.CandidateAccelerator && repo.data.continuity.pods.snapshot().ready
			})
			nodes := biz.NewNodeUsecase(&nodeRepo{}, logger)
			ctrs := service.NewContainerService(nodes, biz.NewPodUseCase(repo, logger))
			workloads := service.NewWorkloadService(ctrs, biz.NewSchedulingUsecase(repo), nil, nil)
			list, err := workloads.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
			if err != nil || list.GetTotal() != 1 || list.Items[0].Owner.Uid != string(pod.UID) {
				t.Fatalf("facts identify a pending %s request, workload list returned %d groups: %v", tc.names.ResourceCountName, list.GetTotal(), err)
			}
			detail, err := workloads.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: string(pod.UID)})
			if err != nil {
				t.Fatal(err)
			}
			ctr := detail.Pods[0].Containers[0]
			if !detail.Pods[0].Pending || ctr.AllocationState != "requested_unobserved" || len(ctr.GetRequest().GetResources()) != 3 || detail.Summary.Allocated.HasAllocation {
				t.Fatalf("pending=%v allocation=%s request keys=%d, want true/requested_unobserved/3", detail.Pods[0].Pending, ctr.AllocationState, len(ctr.GetRequest().GetResources()))
			}
		})
	}
}

func startAscendContractStack(t *testing.T, node *corev1.Node, devices []*biz.DeviceInfo, pods ...*corev1.Pod) (*podRepo, *service.NodeService, *service.CardService, *service.WorkloadService) {
	t.Helper()
	objs := make([]runtime.Object, 0, 1+len(pods))
	objs = append(objs, node)
	for _, p := range pods {
		objs = append(objs, p)
	}
	cat := &mutableCatalog{current: loadedTestCatalog(t)}
	repo, _ := startResourceTestSource(t, newResourceTestClient(objs...), cat, map[string]string{"Ascend": ""})
	awaitContinuity(t, func() bool {
		if !repo.data.continuity.nodes.snapshot().ready || !repo.data.continuity.pods.snapshot().ready {
			return false
		}
		repo.mutex.RLock()
		defer repo.mutex.RUnlock()
		for _, p := range pods {
			if _, ok := repo.facts.Get(p.UID); !ok {
				return false
			}
			if repo.pods[p.UID] == nil {
				return false
			}
		}
		return true
	})
	logger := log.NewStdLogger(io.Discard)
	uid := string(node.UID)
	nodeUC := biz.NewNodeUsecase(&nodeRepo{nodes: map[k8stypes.UID]*biz.Node{node.UID: {Name: node.Name, Uid: uid, Devices: devices}}}, logger)
	podUC := biz.NewPodUseCase(repo, logger)
	ctrs := service.NewContainerService(nodeUC, podUC)
	return repo, service.NewNodeService(nodeUC, podUC, nil), service.NewCardService(nodeUC, podUC, nil), service.NewWorkloadService(ctrs, biz.NewSchedulingUsecase(repo), nil, nil)
}

func TestAscendExactComputeAcrossNodeHoldersCardNodeAndWorkloads(t *testing.T) {
	ctx := context.Background()
	makeNode := func(devs ...string) (*corev1.Node, []*biz.DeviceInfo) {
		reg := "["
		bizDevs := make([]*biz.DeviceInfo, 0, len(devs))
		for i, id := range devs {
			if i > 0 {
				reg += ","
			}
			reg += `{"id":"` + id + `","type":"Ascend910B2","count":8,"devmem":65536,"devcore":24,"health":true}`
			bizDevs = append(bizDevs, &biz.DeviceInfo{
				Id: id, AliasId: id, NodeName: "npu-node", NodeUid: "npu-node-uid",
				Provider: biz.AscendGPUDevice, Type: "Ascend910B2", Count: 8, Devmem: 65536, Devcore: 24, Health: true, Mode: "template",
			})
		}
		reg += "]"
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "npu-node", UID: "npu-node-uid", ResourceVersion: "12",
				Annotations: map[string]string{
					"hami.io/node-register-Ascend910B2": reg,
					ascend.NodeHamiCoreAnnotation:       "false",
				},
			},
			Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"huawei.com/Ascend910B2": resource.MustParse("8")}},
		}
		return node, bizDevs
	}
	makeVirPod := func(uid, name, devID string, initMem int, initTemp string, initActive bool, regSpecs []struct {
		mem  int
		temp string
	}) *corev1.Pod {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ascend", Name: name, UID: k8stypes.UID(uid), ResourceVersion: "13",
				Annotations: map[string]string{
					"hami.io/vgpu-node":       "npu-node",
					ascend.VNPUModeAnnotation: ascend.ModeTemplate,
				},
			},
			Spec: corev1.PodSpec{NodeName: "npu-node"},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		}
		var allocSegs []string
		var tplEntries []string
		if initTemp != "" {
			p.Spec.InitContainers = []corev1.Container{{Name: "init-npu", Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{"huawei.com/Ascend910B2": resource.MustParse("1")},
			}}}
			if initActive {
				p.Status.Phase = corev1.PodPending
				p.Status.Conditions = nil
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init-npu", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
			} else {
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init-npu", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}}
			}
			allocSegs = append(allocSegs, devID+",Ascend910B2,"+strconv.Itoa(initMem)+",0:")
			tplEntries = append(tplEntries, `{"UUID":"`+devID+`","temp":"`+initTemp+`","memory":`+strconv.Itoa(initMem)+`}`)
		}
		for idx, spec := range regSpecs {
			cName := "app-" + strconv.Itoa(idx)
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{
				Name: cName,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"huawei.com/Ascend910B2": resource.MustParse("1")},
				},
			})
			if initActive {
				p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
					Name: cName, Ready: false, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}},
				})
			} else {
				p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
					Name: cName, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				})
			}
			allocSegs = append(allocSegs, devID+",Ascend910B2,"+strconv.Itoa(spec.mem)+",0:")
			tplEntries = append(tplEntries, `{"UUID":"`+devID+`","temp":"`+spec.temp+`","memory":`+strconv.Itoa(spec.mem)+`}`)
		}
		p.Annotations["hami.io/Ascend910B2-devices-allocated"] = strings.Join(allocSegs, ";") + ";"
		p.Annotations["huawei.com/Ascend910B2"] = "[" + strings.Join(tplEntries, ",") + "]"
		return p
	}

	t.Run("two_vir03_1c_8g_with_init_and_regular_equal_25", func(t *testing.T) {
		node, bizDevs := makeNode("NPU-0")
		// Pod 1 has active init (vir03_1c_8g) + regular (vir03_1c_8g) -> phase peak = 1x vir03_1c_8g (3/24).
		pod1 := makeVirPod("pod-1", "vir03-init-app", "NPU-0", 8192, "vir03_1c_8g", true, []struct {
			mem  int
			temp string
		}{{8192, "vir03_1c_8g"}})
		// Pod 2 has regular (vir03_1c_8g) -> 1x vir03_1c_8g (3/24).
		pod2 := makeVirPod("pod-2", "vir03-app", "NPU-0", 0, "", false, []struct {
			mem  int
			temp string
		}{{8192, "vir03_1c_8g"}})

		repo, nodeSvc, cardSvc, wlSvc := startAscendContractStack(t, node, bizDevs, pod1, pod2)

		holders, err := repo.NodeHolders(ctx, node.Name, string(node.UID))
		if err != nil {
			t.Fatalf("NodeHolders: %v", err)
		}
		if res := holders.Reservations["NPU-0"]; res.Cores != 25 || res.CoreUnknown || !res.HasInit || res.MemoryMiB != 16384 {
			t.Fatalf("NodeHolders NPU-0 = %+v, want cores=25 mem=16384 hasInit=true known", res)
		}

		allDevs, err := cardSvc.GetAllGPUs(ctx, &pb.GetAllGpusReq{})
		if err != nil || len(allDevs.List) != 1 || allDevs.List[0].CoreUsed != 25 || !allDevs.List[0].GetCoreUsedKnown() {
			t.Fatalf("CardService.GetAllGPUs (cluster) = %+v, err=%v (want CoreUsed=25)", allDevs, err)
		}
		scopedDevs, err := cardSvc.GetAllGPUs(ctx, &pb.GetAllGpusReq{Filters: &pb.GetAllGpusReq_Filters{NodeName: node.Name, NodeUid: string(node.UID)}})
		if err != nil || len(scopedDevs.List) != 1 || scopedDevs.List[0].CoreUsed != 25 || !scopedDevs.List[0].GetCoreUsedKnown() {
			t.Fatalf("CardService.GetAllGPUs (node-scoped) = %+v, err=%v (want CoreUsed=25)", scopedDevs, err)
		}
		nodeReply, err := nodeSvc.GetNode(ctx, &pb.GetNodeReq{Uid: string(node.UID)})
		if err != nil || nodeReply.GetCoreUsed() != 25 || !nodeReply.GetCoreUsedKnown() {
			t.Fatalf("NodeService.GetNode = %+v, err=%v (want CoreUsed=25)", nodeReply, err)
		}
		wlReply, err := wlSvc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
		if err != nil || len(wlReply.NamespaceAllocations) != 1 || wlReply.NamespaceAllocations[0].ComputeCores != 25 || !wlReply.NamespaceAllocations[0].CoresKnown {
			t.Fatalf("WorkloadService.ListWorkloadGroups = %+v, err=%v (want ns ComputeCores=25)", wlReply.GetNamespaceAllocations(), err)
		}
	})

	t.Run("full_card_2_vir03_plus_3_vir06_equals_100", func(t *testing.T) {
		node, bizDevs := makeNode("NPU-0")
		// Pod 1: active init (vir03) + regular (vir03) -> peak 1x vir03 (3/24)
		pod1 := makeVirPod("pod-f1", "full-init-vir03", "NPU-0", 8192, "vir03_1c_8g", true, []struct {
			mem  int
			temp string
		}{{8192, "vir03_1c_8g"}})
		// Pod 2: regular (vir03) -> 1x vir03 (3/24)
		pod2 := makeVirPod("pod-f2", "full-vir03", "NPU-0", 0, "", false, []struct {
			mem  int
			temp string
		}{{8192, "vir03_1c_8g"}})
		// Pod 3: 3x regular (vir06_1c_16g) -> 3x vir06 (18/24). Total = 24/24 = 100% (NOT 101%).
		pod3 := makeVirPod("pod-f3", "full-vir06", "NPU-0", 0, "", false, []struct {
			mem  int
			temp string
		}{{16384, "vir06_1c_16g"}, {16384, "vir06_1c_16g"}, {16384, "vir06_1c_16g"}})

		repo, nodeSvc, cardSvc, wlSvc := startAscendContractStack(t, node, bizDevs, pod1, pod2, pod3)

		holders, err := repo.NodeHolders(ctx, node.Name, string(node.UID))
		if err != nil {
			t.Fatalf("NodeHolders: %v", err)
		}
		if res := holders.Reservations["NPU-0"]; res.Cores != 100 || res.CoreUnknown || res.MemoryMiB != 65536 {
			t.Fatalf("NodeHolders full card = %+v, want cores=100 mem=65536 known", res)
		}
		allDevs, err := cardSvc.GetAllGPUs(ctx, &pb.GetAllGpusReq{})
		if err != nil || len(allDevs.List) != 1 || allDevs.List[0].CoreUsed != 100 {
			t.Fatalf("CardService.GetAllGPUs (cluster) = %+v, err=%v (want CoreUsed=100)", allDevs, err)
		}
		scopedDevs, err := cardSvc.GetAllGPUs(ctx, &pb.GetAllGpusReq{Filters: &pb.GetAllGpusReq_Filters{NodeName: node.Name, NodeUid: string(node.UID)}})
		if err != nil || len(scopedDevs.List) != 1 || scopedDevs.List[0].CoreUsed != 100 {
			t.Fatalf("CardService.GetAllGPUs (node-scoped) = %+v, err=%v (want CoreUsed=100)", scopedDevs, err)
		}
		gpuDetail, err := cardSvc.GetGPU(ctx, &pb.GetGpuReq{Uid: "NPU-0"})
		if err != nil || gpuDetail.CoreUsed != 100 || !gpuDetail.GetCoreUsedKnown() {
			t.Fatalf("CardService.GetGPU = %+v, err=%v (want CoreUsed=100)", gpuDetail, err)
		}
		nodeReply, err := nodeSvc.GetNode(ctx, &pb.GetNodeReq{Uid: string(node.UID)})
		if err != nil || nodeReply.GetCoreUsed() != 100 || !nodeReply.GetCoreUsedKnown() {
			t.Fatalf("NodeService.GetNode = %+v, err=%v (want CoreUsed=100)", nodeReply, err)
		}
		wlReply, err := wlSvc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
		if err != nil || len(wlReply.NamespaceAllocations) != 1 || wlReply.NamespaceAllocations[0].ComputeCores != 100 {
			t.Fatalf("WorkloadService.ListWorkloadGroups = %+v, err=%v (want ns ComputeCores=100)", wlReply.GetNamespaceAllocations(), err)
		}
	})

	t.Run("multi_card_node_service_sums_exact_rationals_before_rounding", func(t *testing.T) {
		node, bizDevs := makeNode("NPU-0", "NPU-1")
		pod0 := makeVirPod("pod-m0", "card0", "NPU-0", 0, "", false, []struct {
			mem  int
			temp string
		}{{8192, "vir03_1c_8g"}})
		pod1 := makeVirPod("pod-m1", "card1", "NPU-1", 0, "", false, []struct {
			mem  int
			temp string
		}{{8192, "vir03_1c_8g"}})
		_, nodeSvc, _, _ := startAscendContractStack(t, node, bizDevs, pod0, pod1)
		nodeReply, err := nodeSvc.GetNode(ctx, &pb.GetNodeReq{Uid: string(node.UID)})
		if err != nil || nodeReply.GetCoreUsed() != 25 || !nodeReply.GetCoreUsedKnown() {
			t.Fatalf("multi-card NodeService.GetNode = %+v, err=%v (want CoreUsed=25)", nodeReply, err)
		}
	})
}

func TestAscendEnpuModeWithNativeSidecarKeepsMemoryAndMarksCoresUnknown(t *testing.T) {
	ctx := context.Background()
	always := corev1.ContainerRestartPolicyAlways
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "npu-enpu-node", UID: "npu-enpu-uid", ResourceVersion: "12",
			Annotations: map[string]string{
				"hami.io/node-register-Ascend910B2": `[{"id":"NPU-0","type":"Ascend910B2","count":8,"devmem":65536,"devcore":24,"health":true}]`,
				ascend.NodeHamiCoreAnnotation:       "false",
			},
		},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"huawei.com/Ascend910B2": resource.MustParse("8")}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ascend", Name: "enpu-sidecar", UID: "pod-enpu", ResourceVersion: "13",
			Annotations: map[string]string{
				"hami.io/vgpu-node":                     "npu-enpu-node",
				ascend.VNPUModeAnnotation:               "enpu",
				"hami.io/Ascend910B2-devices-allocated": "NPU-0,Ascend910B2,8192,0:;NPU-0,Ascend910B2,8192,0:;",
				"huawei.com/Ascend910B2":                `[{"UUID":"NPU-0","temp":"vir03_1c_8g","memory":8192},{"UUID":"NPU-0","temp":"vir03_1c_8g","memory":8192}]`,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "npu-enpu-node",
			InitContainers: []corev1.Container{{
				Name:          "npu-sidecar",
				RestartPolicy: &always,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"huawei.com/Ascend910B2": resource.MustParse("1")},
				},
			}},
			Containers: []corev1.Container{{
				Name: "app",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"huawei.com/Ascend910B2": resource.MustParse("1")},
				},
			}},
		},
		Status: corev1.PodStatus{
			Phase:                 corev1.PodRunning,
			Conditions:            []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "npu-sidecar", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
			ContainerStatuses:     []corev1.ContainerStatus{{Name: "app", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
		},
	}

	bizDevs := []*biz.DeviceInfo{{
		Id: "NPU-0", AliasId: "NPU-0", NodeName: node.Name, NodeUid: string(node.UID),
		Provider: biz.AscendGPUDevice, Type: "Ascend910B2", Count: 8, Devmem: 65536, Devcore: 24, Health: true, Mode: "template",
	}}
	repo, nodeSvc, cardSvc, wlSvc := startAscendContractStack(t, node, bizDevs, pod)

	listed, err := repo.ListAll(ctx)
	if err != nil || len(listed) != 1 || len(listed[0].ContainerDevices) != 1 {
		t.Fatalf("ListAll = (%+v, %v)", listed, err)
	}
	if dev := listed[0].ContainerDevices[0]; dev.Usedmem != 8192 || !dev.CoreAllocationUnknown || dev.Usedcores != 0 || dev.UsedCoresRat != nil {
		t.Fatalf("enpu container device = %+v, want Usedmem=8192 CoreAllocationUnknown=true Usedcores=0", dev)
	}

	holders, err := repo.NodeHolders(ctx, node.Name, string(node.UID))
	if err != nil {
		t.Fatalf("NodeHolders: %v", err)
	}
	if res := holders.Reservations["NPU-0"]; res.MemoryMiB != 16384 || !res.CoreUnknown || res.Slots != 2 {
		t.Fatalf("NodeHolders(enpu) = %+v, want mem=16384 slots=2 CoreUnknown=true", res)
	}

	scopedDevs, err := cardSvc.GetAllGPUs(ctx, &pb.GetAllGpusReq{Filters: &pb.GetAllGpusReq_Filters{NodeName: node.Name, NodeUid: string(node.UID)}})
	if err != nil || len(scopedDevs.List) != 1 || scopedDevs.List[0].MemoryUsed != 16384 || scopedDevs.List[0].GetCoreUsedKnown() {
		t.Fatalf("CardService.GetAllGPUs(enpu) = %+v, err=%v, want mem=16384 CoreUsedKnown=false", scopedDevs, err)
	}
	nodeReply, err := nodeSvc.GetNode(ctx, &pb.GetNodeReq{Uid: string(node.UID)})
	if err != nil || nodeReply.GetCoreUsedKnown() {
		t.Fatalf("NodeService.GetNode(enpu) = %+v, err=%v, want CoreUsedKnown=false", nodeReply, err)
	}

	det, err := wlSvc.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(pod.UID)})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(enpu): %v", err)
	}
	if !det.Summary.Allocated.HasAllocation || det.Summary.Allocated.MemoryMib != 16384 ||
		det.Summary.Allocated.CoresKnown || det.Summary.Allocated.ComputeCores != nil {
		t.Fatalf("enpu summary allocated = %+v, want mem=16384 cores_known=false compute_cores=nil", det.Summary.Allocated)
	}
	if det.Pods[0].Allocated.CoresKnown || det.Pods[0].Allocated.ComputeCores != nil || det.Pods[0].Allocated.MemoryMib != 16384 {
		t.Fatalf("enpu pod allocated = %+v, want mem=16384 cores_known=false compute_cores=nil", det.Pods[0].Allocated)
	}
	listReply, err := wlSvc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{})
	if err != nil || len(listReply.NamespaceAllocations) != 1 ||
		!listReply.NamespaceAllocations[0].MemoryKnown || listReply.NamespaceAllocations[0].MemoryMib != 16384 ||
		listReply.NamespaceAllocations[0].CoresKnown {
		t.Fatalf("enpu namespace allocations = %+v, err=%v", listReply.GetNamespaceAllocations(), err)
	}
}

func TestAscendValidEnpuModeReportsExactQuotaAcrossServices(t *testing.T) {
	ctx := context.Background()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "npu-enpu-valid", UID: "npu-enpu-valid-uid", ResourceVersion: "12",
			Annotations: map[string]string{
				"hami.io/node-register-Ascend910B2": `[{"id":"NPU-0","type":"Ascend910B2","count":8,"devmem":65536,"devcore":24,"health":true}]`,
				ascend.NodeENPUAnnotation:           "true",
			},
		},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{"huawei.com/Ascend910B2": resource.MustParse("8")}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ascend", Name: "enpu-worker", UID: "pod-enpu-valid", ResourceVersion: "13",
			Annotations: map[string]string{
				"hami.io/vgpu-node":                     "npu-enpu-valid",
				ascend.VNPUModeAnnotation:               "ubs-virt",
				"hami.io/Ascend910B2-devices-allocated": "NPU-0,Ascend910B2,16384,40:;",
				"huawei.com/Ascend910B2":                `[{"UUID":"NPU-0","memory":16384,"core":40}]`,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "npu-enpu-valid",
			Containers: []corev1.Container{{
				Name: "app",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"huawei.com/Ascend910B2": resource.MustParse("1")},
				},
			}},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
		},
	}

	bizDevs := []*biz.DeviceInfo{{
		Id: "NPU-0", AliasId: "NPU-0", NodeName: node.Name, NodeUid: string(node.UID),
		Provider: biz.AscendGPUDevice, Type: "Ascend910B2", Count: 8, Devmem: 65536, Devcore: 100, Health: true, Mode: ascend.VNPUModeENPU,
	}}
	repo, nodeSvc, cardSvc, wlSvc := startAscendContractStack(t, node, bizDevs, pod)

	listed, err := repo.ListAll(ctx)
	if err != nil || len(listed) != 1 || len(listed[0].ContainerDevices) != 1 {
		t.Fatalf("ListAll = (%+v, %v)", listed, err)
	}
	if dev := listed[0].ContainerDevices[0]; dev.Shape != biz.SplitShapeENPU || dev.Usedmem != 16384 || dev.Usedcores != 40 || dev.CoreAllocationUnknown {
		t.Fatalf("valid enpu container device = %+v, want shape=enpu mem=16384 cores=40 known", dev)
	}
	scopedDevs, err := cardSvc.GetAllGPUs(ctx, &pb.GetAllGpusReq{Filters: &pb.GetAllGpusReq_Filters{NodeName: node.Name, NodeUid: string(node.UID)}})
	if err != nil || len(scopedDevs.List) != 1 || scopedDevs.List[0].Mode != ascend.VNPUModeENPU || scopedDevs.List[0].CoreUsed != 40 || !scopedDevs.List[0].GetCoreUsedKnown() {
		t.Fatalf("CardService.GetAllGPUs(enpu) = %+v, err=%v", scopedDevs, err)
	}
	nodeReply, err := nodeSvc.GetNode(ctx, &pb.GetNodeReq{Uid: string(node.UID)})
	if err != nil || nodeReply.GetCoreUsed() != 40 || !nodeReply.GetCoreUsedKnown() {
		t.Fatalf("NodeService.GetNode(enpu) = %+v, err=%v", nodeReply, err)
	}
	det, err := wlSvc.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(pod.UID)})
	if err != nil || !det.Summary.Allocated.CoresKnown || det.Summary.Allocated.MemoryMib != 16384 || det.Summary.Allocated.GetComputeCores() != 40 {
		t.Fatalf("GetWorkloadGroup(enpu) = %+v, err=%v", det, err)
	}
}

func TestSameUIDAnnotationWithdrawalRemovesStaleWorkloadGroup(t *testing.T) {
	ctx := context.Background()
	n, p := coldAllocationObjects("NVIDIA")
	// Keep GPU evidence purely in HAMi allocation annotations (no container GPU limit),
	// so withdrawing the annotations must remove the Pod from both container and workload group views.
	p.Spec.Containers[0].Resources.Limits = nil
	p.Spec.Containers[0].Resources.Requests = nil
	p.Status.Phase = corev1.PodRunning
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: p.Spec.Containers[0].Name, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}

	api, repo := startLedgerContractAPI(t, n, p)
	initialList, err := api.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{})
	if err != nil || initialList.Total != 1 || initialList.Items[0].Allocated.MemoryMib != 4096 {
		t.Fatalf("initial ListWorkloadGroups = (%+v, %v), want 1 group with 4096 MiB", initialList, err)
	}

	withdrawn := p.DeepCopy()
	withdrawn.ResourceVersion = "14"
	withdrawn.Annotations = nil
	if err := repo.podIndexer.Update(withdrawn); err != nil {
		t.Fatal(err)
	}
	repo.onUpdatePod(p, withdrawn)
	repo.onFactsPod(withdrawn)

	if rows, err := repo.ListAll(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("ListAll after withdrawal = (%+v, %v), want empty", rows, err)
	}
	if holders, err := repo.NodeHolders(ctx, n.Name, string(n.UID)); err != nil || len(holders.Containers) != 0 || len(holders.Reservations) != 0 {
		t.Fatalf("NodeHolders after withdrawal = (%+v, %v), want empty", holders, err)
	}
	afterList, err := api.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{})
	if err != nil || afterList.Total != 0 || len(afterList.Items) != 0 {
		t.Fatalf("ListWorkloadGroups after withdrawal = (%+v, %v), want 0 groups", afterList, err)
	}
	if _, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(p.UID)}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("GetWorkloadGroup after withdrawal err = %v, want NotFound", err)
	}
	if _, err := api.GetContainer(ctx, &pb.GetResourceContainerRequest{PodUid: string(p.UID), Container: p.Spec.Containers[0].Name}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("GetContainer after withdrawal err = %v, want NotFound", err)
	}
}

func TestPodRepoGetPodOwnerMetaUsesUIDIndexAndMatchesList(t *testing.T) {
	ctx := context.Background()
	ctrl := true
	created := time.Date(2026, 6, 1, 9, 30, 0, 0, time.UTC)

	rsPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "serving", Name: "vllm-0", UID: "pod-vllm-0", ResourceVersion: "1",
			CreationTimestamp: metav1.NewTime(created),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "vllm-rs", UID: "rs-1", Controller: &ctrl,
			}},
		},
		Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "vllm"}}},
	}
	lwsWorker := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "serving", Name: "lws-0-1", UID: "pod-lws-worker", ResourceVersion: "1",
			Labels: map[string]string{"leaderworkerset.sigs.k8s.io/group-index": "0"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "StatefulSet", Name: "lws-0", UID: "sts-worker", Controller: &ctrl,
			}},
		},
		Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "worker"}}},
	}
	mirrorPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kube-system", Name: "static-node-1", UID: "pod-mirror", ResourceVersion: "1",
			Annotations: map[string]string{corev1.MirrorPodAnnotationKey: "hash"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "Node", Name: "node-1", UID: "node-uid-1", Controller: &ctrl,
			}},
		},
		Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "agent"}}},
	}

	client := newResourceTestClient(rsPod, lwsWorker, mirrorPod)
	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	repo, _ := startResourceTestSource(t, client, catalog, map[string]string{"NVIDIA": ""})
	awaitContinuity(t, func() bool {
		return repo.data.continuity.pods.snapshot().ready
	})

	// Verify podUIDIndex is registered and resolves directly by UID.
	indexed, err := repo.podIndexer.ByIndex(podUIDIndex, "pod-vllm-0")
	if err != nil || len(indexed) != 1 {
		t.Fatalf("ByIndex(podUIDIndex, pod-vllm-0) = (%d, %v), want (1, nil)", len(indexed), err)
	}

	allMeta, err := repo.ListPodOwnerMeta(ctx)
	if err != nil {
		t.Fatalf("ListPodOwnerMeta: %v", err)
	}
	for _, uid := range []string{"pod-vllm-0", "pod-lws-worker", "pod-mirror"} {
		got, ok, err := repo.GetPodOwnerMeta(ctx, uid)
		if err != nil || !ok {
			t.Fatalf("GetPodOwnerMeta(%q) = (%+v, %v, %v), want found", uid, got, ok, err)
		}
		want := allMeta[uid]
		if got.PodUID != want.PodUID || got.Namespace != want.Namespace || got.Name != want.Name ||
			got.NodeName != want.NodeName || !got.CreatedAt.Equal(want.CreatedAt) ||
			got.Role != want.Role || got.RoleKind != want.RoleKind {
			t.Fatalf("GetPodOwnerMeta(%q) mismatch: got=%+v want=%+v", uid, got, want)
		}
		if (got.Owner == nil) != (want.Owner == nil) || (got.Owner != nil && *got.Owner != *want.Owner) {
			t.Fatalf("GetPodOwnerMeta(%q) Owner = %+v, want %+v", uid, got.Owner, want.Owner)
		}
	}

	if _, ok, err := repo.GetPodOwnerMeta(ctx, "missing-uid"); err != nil || ok {
		t.Fatalf("GetPodOwnerMeta(missing) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := repo.GetPodOwnerMeta(canceled, "pod-vllm-0"); err != context.Canceled {
		t.Fatalf("GetPodOwnerMeta(canceled) err = %v, want context.Canceled", err)
	}

	// Missing podUIDIndex on a configured indexer must surface an error rather than scanning podLister.
	unindexed := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
		cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
	})
	if err := unindexed.Add(rsPod); err != nil {
		t.Fatal(err)
	}
	brokenRepo := &podRepo{
		podIndexer: unindexed,
		podLister:  listerscorev1.NewPodLister(unindexed),
	}
	if _, _, err := brokenRepo.GetPodOwnerMeta(ctx, "pod-vllm-0"); err == nil {
		t.Fatal("GetPodOwnerMeta with missing podUIDIndex unexpectedly succeeded via cluster scan fallback")
	}
}

func TestAddPodIgnoresStaleCatalogReplayAgainstNewerCachedRV(t *testing.T) {
	ctx := context.Background()

	t.Run("stale_unassigned_replay_does_not_delete_live_rv2", func(t *testing.T) {
		n, assigned := coldAllocationObjects("NVIDIA")
		assigned.ResourceVersion = "14"
		api, repo := startLedgerContractAPI(t, n, assigned)

		staleUnassigned := assigned.DeepCopy()
		staleUnassigned.ResourceVersion = "13"
		staleUnassigned.Annotations = map[string]string{
			"hami.io/PrivateNPU-devices-allocated": "NPU-0,PrivateNPU,8,10:;",
		}

		// Simulate a delayed onCatalogChange replay of RV13 after RV14 is live.
		repo.addPod(ctx, staleUnassigned)

		if rows, err := repo.ListAll(ctx); err != nil || len(rows) != 1 || rows[0].PodUID != string(assigned.UID) {
			t.Fatalf("stale unassigned replay deleted live RV14 from ListAll: (%+v, %v)", rows, err)
		}
		holders, err := repo.NodeHolders(ctx, n.Name, string(n.UID))
		if err != nil || len(holders.Containers) != 1 || holders.Reservations["GPU-a"].MemoryMiB != 4096 {
			t.Fatalf("stale unassigned replay broke NodeHolders for live RV14: (%+v, %v)", holders, err)
		}
		if det, err := api.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: string(assigned.UID)}); err != nil || det.Summary.Allocated.MemoryMib != 4096 {
			t.Fatalf("stale unassigned replay degraded workload group: (%+v, %v)", det, err)
		}
	})

	t.Run("stale_assigned_replay_does_not_resurrect_withdrawn_rv2", func(t *testing.T) {
		n, assigned := coldAllocationObjects("NVIDIA")
		assigned.ResourceVersion = "13"
		assigned.Spec.Containers[0].Resources.Limits = nil
		assigned.Spec.Containers[0].Resources.Requests = nil
		_, repo := startLedgerContractAPI(t, n, assigned)

		withdrawn := assigned.DeepCopy()
		withdrawn.ResourceVersion = "14"
		withdrawn.Annotations = nil
		if err := repo.podIndexer.Update(withdrawn); err != nil {
			t.Fatal(err)
		}
		repo.onUpdatePod(assigned, withdrawn)
		repo.onFactsPod(withdrawn)

		// Simulate a delayed onCatalogChange replay of assigned RV13 after RV14 withdrew.
		repo.addPod(ctx, assigned)

		if rows, err := repo.ListAll(ctx); err != nil || len(rows) != 0 {
			t.Fatalf("stale assigned replay resurrected withdrawn RV14 in ListAll: (%+v, %v)", rows, err)
		}
		repo.mutex.RLock()
		_, exists := repo.pods[assigned.UID]
		repo.mutex.RUnlock()
		if exists {
			t.Fatal("stale assigned replay reinserted withdrawn Pod into r.pods")
		}
	})
}

func TestNvidiaZeroCoreAppAndInitParityAndConcurrentNodeAllocation(t *testing.T) {
	ctx := context.Background()
	makeNode := func() (*corev1.Node, []*biz.DeviceInfo) {
		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "gpu-node",
				UID:             "gpu-node-uid",
				ResourceVersion: "1",
				Annotations: map[string]string{
					"hami.io/node-nvidia-register": `[{"id":"GPU-a","count":4,"devmem":16384,"devcore":100,"type":"NVIDIA-T4","mode":"hami-core","health":true}]`,
				},
			},
			Status: corev1.NodeStatus{
				Capacity:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("4")},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		}
		devs := []*biz.DeviceInfo{{
			Id: "GPU-a", AliasId: "GPU-a", NodeName: "gpu-node", NodeUid: "gpu-node-uid",
			Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-T4", Mode: "hami-core",
			Count: 4, Devmem: 16384, Devcore: 100, Health: true,
		}}
		return node, devs
	}

	appPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "app-zero", Namespace: "ml", UID: "pod-app-zero", ResourceVersion: "1",
			Annotations: map[string]string{
				"hami.io/vgpu-node":              "gpu-node",
				"hami.io/vgpu-devices-allocated": "GPU-a,NVIDIA,4096,0:;",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "gpu-node",
			Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	initPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "init-zero", Namespace: "ml", UID: "pod-init-zero", ResourceVersion: "1",
			Annotations: map[string]string{
				"hami.io/vgpu-node":              "gpu-node",
				"hami.io/vgpu-devices-allocated": "GPU-a,NVIDIA,4096,0:;;",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "gpu-node",
			InitContainers: []corev1.Container{{
				Name: "prepare",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
				},
			}},
			Containers: []corev1.Container{{Name: "worker"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: "prepare", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}

	for _, tc := range []struct {
		name      string
		pod       *corev1.Pod
		isInit    bool
		expectCtr bool
	}{
		{name: "app_container", pod: appPod, isInit: false, expectCtr: true},
		{name: "active_init_container", pod: initPod, isInit: true, expectCtr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node, devs := makeNode()
			parsed, err := devicecatalog.Parse([]byte("nvidia:\n  resourceCountName: nvidia.com/gpu\n  resourceMemoryName: nvidia.com/gpumem\n  resourceCoreName: nvidia.com/gpucores\n"))
			if err != nil {
				t.Fatal(err)
			}
			snap := &devicecatalog.Snapshot{}
			snap.LoadParsed(parsed)
			cat := &mutableCatalog{current: snap}
			repo, snapSrc := startResourceTestSource(t, newResourceTestClient(node, tc.pod), cat, map[string]string{"NVIDIA": ""})
			awaitContinuity(t, func() bool {
				if !repo.data.continuity.nodes.snapshot().ready || !repo.data.continuity.pods.snapshot().ready {
					return false
				}
				repo.mutex.RLock()
				defer repo.mutex.RUnlock()
				_, factOK := repo.facts.Get(tc.pod.UID)
				return factOK && repo.pods[tc.pod.UID] != nil
			})

			logger := log.NewStdLogger(io.Discard)
			nodeUC := biz.NewNodeUsecase(&nodeRepo{nodes: map[k8stypes.UID]*biz.Node{
				node.UID: {Name: node.Name, Uid: string(node.UID), Devices: devs},
			}}, logger)
			podUC := biz.NewPodUseCase(repo, logger)
			observed := resourceview.WithObservations(snapSrc, nil)
			cardSvc := service.NewCardService(nodeUC, podUC, observed)
			nodeSvc := service.NewNodeService(nodeUC, podUC, observed)
			ctrSvc := service.NewContainerService(nodeUC, podUC)

			// Exercise concurrent NodeHolders / Ledger.NodeAllocation reads under -race.
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 20 {
						if _, err := repo.NodeHolders(ctx, node.Name, string(node.UID)); err != nil {
							t.Errorf("concurrent NodeHolders: %v", err)
							return
						}
					}
				}()
			}
			wg.Wait()

			list, err := cardSvc.GetAllGPUs(ctx, &pb.GetAllGpusReq{})
			if err != nil || len(list.List) != 1 {
				t.Fatalf("GetAllGPUs = (%+v, %v), want 1 card", list, err)
			}
			card := list.List[0]
			if card.MemoryUsed != 4096 || card.CoreUsed != 0 || card.GetCoreUsedKnown() || card.GetHasInitReservation() != tc.isInit {
				t.Fatalf("card list = %+v, want mem=4096 coreUsed=0 coreUsedKnown=false hasInit=%v", card, tc.isInit)
			}

			detail, err := cardSvc.GetGPU(ctx, &pb.GetGpuReq{Uid: "GPU-a"})
			if err != nil {
				t.Fatalf("GetGPU: %v", err)
			}
			if detail.MemoryUsed != 4096 || detail.CoreUsed != 0 || detail.GetCoreUsedKnown() || detail.GetCoreUnknownCount() != 1 {
				t.Fatalf("card detail = %+v, want mem=4096 coreUsed=0 coreUsedKnown=false coreUnknownCount=1", detail)
			}

			nodeReply, err := nodeSvc.GetNode(ctx, &pb.GetNodeReq{Uid: string(node.UID), UseResourceInventory: true})
			if err != nil {
				t.Fatalf("GetNode: %v", err)
			}
			if nodeReply.GetMemoryUsed() != 4096 || nodeReply.CoreUsed != nil {
				t.Fatalf("node detail = %+v, want mem=4096 coreUsed=nil", nodeReply)
			}

			if tc.expectCtr {
				ctrs, err := ctrSvc.GetAllContainers(ctx, &pb.GetAllContainersReq{})
				if err != nil || len(ctrs.Items) != 1 {
					t.Fatalf("GetAllContainers = (%+v, %v), want 1 container", ctrs, err)
				}
				if got := ctrs.Items[0]; got.AllocatedCores != 0 || !got.GetAllocatedCoresKnown() || got.AllocationShape != biz.SplitShapeSoft {
					t.Fatalf("container = %+v, want allocatedCores=0 known=true shape=soft", got)
				}
			}
		})
	}
}
