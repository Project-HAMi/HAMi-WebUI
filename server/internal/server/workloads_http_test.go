package server

import (
	"context"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/log"
	"google.golang.org/protobuf/encoding/protojson"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	metadatafake "k8s.io/client-go/metadata/fake"

	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/conf"
	"vgpu/internal/data"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/resourceview"
	"vgpu/internal/service"
	"vgpu/internal/telemetry"
	"vgpu/internal/workloadowner"
)

type workloadsHTTPPodRepo struct {
	containers []*biz.Container
	meta       map[string]biz.PodOwnerMeta
}

func (r *workloadsHTTPPodRepo) NodeHolders(_ context.Context, node, uid string) (biz.NodeHolders, error) {
	var matched []*biz.Container
	reservations := make(map[string]biz.DeviceReservation)
	for _, c := range r.containers {
		if c.NodeName == node && c.NodeUID == uid {
			matched = append(matched, c)
			for _, cd := range c.ContainerDevices {
				if cd.UUID == "" {
					continue
				}
				entry := reservations[cd.UUID]
				entry.Slots++
				entry.Cores += cd.Usedcores
				entry.MemoryMiB += cd.Usedmem
				if cd.CoreAllocationUnknown {
					entry.CoreUnknown = true
					entry.CoreUnknownCount++
				}
				reservations[cd.UUID] = entry
			}
		}
	}
	return biz.NodeHolders{Reservations: reservations, Containers: matched}, nil
}
func (r *workloadsHTTPPodRepo) ListAll(context.Context) ([]*biz.Container, error) {
	return r.containers, nil
}
func (r *workloadsHTTPPodRepo) FindOne(_ context.Context, podUID, name string) (*biz.Container, error) {
	for _, c := range r.containers {
		if c.PodUID == podUID && c.Name == name {
			return c, nil
		}
	}
	return nil, os.ErrNotExist
}
func (r *workloadsHTTPPodRepo) ListPodOwnerMeta(context.Context) (map[string]biz.PodOwnerMeta, error) {
	return r.meta, nil
}
func (r *workloadsHTTPPodRepo) GetPodOwnerMeta(_ context.Context, podUID string) (biz.PodOwnerMeta, bool, error) {
	meta, ok := r.meta[podUID]
	return meta, ok, nil
}

func TestReleasedReplicaSetDoesNotRedirectToFormerDeployment(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ctrl := true
	deployment := &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "serving", UID: "deploy"},
	}
	objects := []runtime.Object{deployment}
	var pods []*corev1.Pod
	for _, name := range []string{"old", "current"} {
		rs := &metav1.PartialObjectMetadata{
			TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSet"},
			ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: name, UID: types.UID(name),
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "serving", UID: "deploy", Controller: &ctrl}}},
		}
		objects = append(objects, rs)
		pods = append(pods, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: name + "-pod", UID: types.UID(name + "-pod"),
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: name, UID: rs.UID, Controller: &ctrl}}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}}}}},
		})
	}
	scheme := metadatafake.NewTestScheme()
	if err := metav1.AddMetaToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	client := metadatafake.NewSimpleMetadataClient(scheme, objects...)
	resolver := workloadowner.NewResolver(client, workloadowner.Options{CacheSize: 1, Now: func() time.Time { return now }})
	repo := &workloadsHTTPPodRepo{meta: data.BuildPodOwnerMetaFromPods(pods)}
	ctrs := service.NewContainerService(biz.NewNodeUsecase(&goldenNodeRepo{}, log.DefaultLogger), biz.NewPodUseCase(repo, log.DefaultLogger))
	workloads := service.NewWorkloadService(ctrs, biz.NewSchedulingUsecase(goldenSchedulingRepo{}), resolver, nil)
	current, err := workloads.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: "current"})
	if err != nil || current.GetRedirectUid() != "deploy" {
		t.Fatalf("live ReplicaSet with evicted redirect = %q, %v", current.GetRedirectUid(), err)
	}
	request := &pb.GetWorkloadGroupRequest{Uid: "old"}
	before, err := workloads.GetWorkloadGroup(ctx, request)
	if err != nil || before.GetRedirectUid() != "deploy" {
		t.Fatalf("initial ReplicaSet redirect = %q, %v", before.GetRedirectUid(), err)
	}

	orphan := objects[1].(*metav1.PartialObjectMetadata).DeepCopy()
	orphan.OwnerReferences = nil
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	if err := client.Tracker().Update(gvr, orphan, "prod"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	detached, err := workloads.GetWorkloadGroup(ctx, request)
	if err != nil || detached.GetSummary().GetOwner().GetUid() != "old" || detached.GetRedirectUid() != "" {
		t.Fatalf("detached ReplicaSet = %v, %v", detached, err)
	}
	delete(repo.meta, "old-pod") // The independently controlled ReplicaSet scales to zero.
	after, err := workloads.GetWorkloadGroup(ctx, request)
	if !kratoserrors.IsNotFound(err) {
		t.Fatalf("after orphan scales to zero: redirect = %q, err = %v, want 404", after.GetRedirectUid(), err)
	}
}

func TestWorkloadsHTTPEndToEndContract(t *testing.T) {
	ctrl := true
	always := corev1.ContainerRestartPolicyAlways
	deployCreated := time.Date(2026, 2, 1, 8, 0, 0, 0, time.UTC)
	rsCreated := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	jobCreated := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 6, 1, 10, 1, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 1, 10, 5, 0, 0, time.UTC)

	healthy := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "prod", Name: "vllm-0", UID: "pod-vllm-0",
			CreationTimestamp: metav1.NewTime(t1),
			Annotations: map[string]string{
				"hami.io/vgpu-node":              "node-1",
				"hami.io/vgpu-devices-allocated": ";GPU-1,NVIDIA,8192,30:;",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "vllm-rs", UID: "rs-vllm", Controller: &ctrl,
			}},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-1",
			InitContainers: []corev1.Container{
				{Name: "istio-proxy", Image: "istio/proxyv2:1.24", RestartPolicy: &always},
			},
			Containers: []corev1.Container{{
				Name: "vllm", Image: "vllm:0.7",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
			}},
		},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: "istio-proxy", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "vllm", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}

	crashing := healthy.DeepCopy()
	crashing.Name, crashing.UID = "vllm-1", "pod-vllm-1"
	crashing.CreationTimestamp = metav1.NewTime(t2)
	crashing.Status.Conditions[0] = corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: "ContainersNotReady"}
	crashing.Status.InitContainerStatuses[0] = corev1.ContainerStatus{
		Name: "istio-proxy", RestartCount: 3,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
	}

	evicted := healthy.DeepCopy()
	evicted.Name, evicted.UID = "vllm-evicted", "pod-vllm-evicted"
	delete(evicted.Annotations, "hami.io/vgpu-devices-allocated")
	evicted.Spec.InitContainers = nil
	evicted.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}

	failed := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "batch", Name: "nightly-1", UID: "pod-job-1",
			CreationTimestamp: metav1.NewTime(t1),
			Annotations:       map[string]string{"hami.io/vgpu-node": "node-1"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "Job", Name: "nightly-run", UID: "job-nightly", Controller: &ctrl,
			}},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever, NodeName: "node-1",
			Containers: []corev1.Container{{
				Name: "eval", Image: "eval:1",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "eval", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}},
			}},
		},
	}

	retried := failed.DeepCopy()
	retried.Name, retried.UID = "nightly-2", "pod-job-2"
	retried.CreationTimestamp = metav1.NewTime(t2)
	retried.Status.Phase = corev1.PodSucceeded
	retried.Status.ContainerStatuses[0].State.Terminated = &corev1.ContainerStateTerminated{Reason: "Completed"}

	pods := []*corev1.Pod{
		healthy, crashing, evicted, failed, retried,
		// MPIJob v0.6.0: CPU launcher owned by child batch/v1 Job -> MPIJob, crashing in CrashLoopBackOff
		{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "train", Name: "mpi-launcher", UID: "pod-mpi-launcher",
				CreationTimestamp: metav1.NewTime(t1),
				Labels:            map[string]string{"training.kubeflow.org/job-role": "launcher"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "batch/v1", Kind: "Job", Name: "allreduce-launcher", UID: "job-mpi-launcher", Controller: &ctrl,
				}},
			},
			Spec: corev1.PodSpec{
				NodeName:   "node-1",
				Containers: []corev1.Container{{Name: "launcher", Image: "mpi:1"}},
			},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: "ContainersNotReady"}},
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: "launcher", Ready: false, RestartCount: 3,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "train", Name: "mpi-worker-0", UID: "pod-mpi-worker-0",
				CreationTimestamp: metav1.NewTime(t1),
				Labels:            map[string]string{"training.kubeflow.org/job-role": "worker"},
				Annotations: map[string]string{
					"hami.io/vgpu-node":              "node-1",
					"hami.io/vgpu-devices-allocated": "GPU-1,NVIDIA,16384,40:;",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "kubeflow.org/v2beta1", Kind: "MPIJob", Name: "allreduce", UID: "mpi-allreduce", Controller: &ctrl,
				}},
			},
			Spec: corev1.PodSpec{
				NodeName: "node-1",
				Containers: []corev1.Container{{
					Name: "worker", Image: "mpi:1",
					Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
				}},
			},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				ContainerStatuses: []corev1.ContainerStatus{{Name: "worker", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
			},
		},
	}

	ownerObjs := []runtime.Object{
		&metav1.PartialObjectMetadata{
			TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSet"},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "prod", Name: "vllm-rs", UID: "rs-vllm",
				CreationTimestamp: metav1.NewTime(rsCreated),
				Annotations:       map[string]string{"deployment.kubernetes.io/revision": "1"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "Deployment", Name: "vllm", UID: "deploy-vllm", Controller: &ctrl,
				}},
			},
		},
		&metav1.PartialObjectMetadata{
			TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "prod", Name: "vllm", UID: "deploy-vllm",
				CreationTimestamp: metav1.NewTime(deployCreated),
			},
		},
		&metav1.PartialObjectMetadata{
			TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "batch", Name: "nightly-run", UID: "job-nightly",
				CreationTimestamp: metav1.NewTime(jobCreated),
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "batch/v1", Kind: "CronJob", Name: "nightly-cron", UID: "cron-nightly", Controller: &ctrl,
				}},
			},
		},
		&metav1.PartialObjectMetadata{
			TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "train", Name: "allreduce-launcher", UID: "job-mpi-launcher",
				CreationTimestamp: metav1.NewTime(t1),
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "kubeflow.org/v2beta1", Kind: "MPIJob", Name: "allreduce", UID: "mpi-allreduce", Controller: &ctrl,
				}},
			},
		},
	}

	scheme := metadatafake.NewTestScheme()
	if err := metav1.AddMetaToScheme(scheme); err != nil {
		t.Fatalf("AddMetaToScheme: %v", err)
	}
	metaClient := metadatafake.NewSimpleMetadataClient(scheme, ownerObjs...)
	ownerResolver := workloadowner.NewResolver(metaClient, workloadowner.Options{})

	dev1 := &biz.DeviceInfo{
		Id: "GPU-1", AliasId: "GPU-1", NodeName: "node-1", NodeUid: "node-uid-1",
		Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 40960, Count: 10, Health: true, Mode: "hami-core",
	}
	node1 := &biz.Node{Name: "node-1", Uid: "node-uid-1", Devices: []*biz.DeviceInfo{dev1}}

	allocatedContainers := []*biz.Container{
		{
			Name: "vllm", PodUID: "pod-vllm-0", PodName: "vllm-0", Namespace: "prod",
			NodeName: "node-1", NodeUID: "node-uid-1", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 8192, Usedcores: 30, Vendor: biz.NvidiaGPUDevice, Type: "NVIDIA-A100"}},
		},
		{
			Name: "vllm", PodUID: "pod-vllm-1", PodName: "vllm-1", Namespace: "prod",
			NodeName: "node-1", NodeUID: "node-uid-1", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 8192, Usedcores: 30, Vendor: biz.NvidiaGPUDevice, Type: "NVIDIA-A100"}},
		},
		{
			Name: "worker", PodUID: "pod-mpi-worker-0", PodName: "mpi-worker-0", Namespace: "train",
			NodeName: "node-1", NodeUID: "node-uid-1", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 16384, Usedcores: 40, Vendor: biz.NvidiaGPUDevice, Type: "NVIDIA-A100"}},
		},
	}

	logger := log.DefaultLogger
	nodeUC := biz.NewNodeUsecase(&goldenNodeRepo{nodes: []*biz.Node{node1}, devices: []*biz.DeviceInfo{dev1}}, logger)
	podUC := biz.NewPodUseCase(&workloadsHTTPPodRepo{containers: allocatedContainers, meta: data.BuildPodOwnerMetaFromPods(pods)}, logger)
	schedUC := biz.NewSchedulingUsecase(goldenSchedulingRepo{})
	snapSource := resourceview.WithObservations(goldenSnapshotSource{snapshot: resourceview.Snapshot{}}, goldenObservations{})
	ctrSvc := service.NewContainerService(nodeUC, podUC)
	handler := NewAPIHandler(
		&conf.Bootstrap{Server: &conf.Server{Http: &conf.Server_HTTP{}}},
		service.NewNodeService(nodeUC, podUC, snapSource),
		service.NewCardService(nodeUC, podUC, snapSource),
		ctrSvc,
		service.NewSchedulingService(schedUC),
		service.NewWorkloadService(ctrSvc, schedUC, ownerResolver, nil),
		service.NewDeviceConfigService(devicecatalog.Static{Current: &devicecatalog.Snapshot{State: devicecatalog.StateLoaded}}),
		service.NewOverviewService(snapSource),
		service.NewTelemetryServiceWithReader(telemetry.NewHistoricalObservationReaderWithQuerier(goldenRangeQuerier{})),
		service.NewAboutService(nil, snapSource, goldenClusterRepo{}, logger),
	)

	get := func(path string, wantCode int) []byte {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(nethttp.MethodGet, path, nil)
		handler.ServeHTTP(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("GET %s = %d, want %d: %s", path, rec.Code, wantCode, rec.Body.String())
		}
		return rec.Body.Bytes()
	}

	// 1. Validate error status codes.
	get("/api/v1/workloads?page=-1", nethttp.StatusBadRequest)
	get("/api/v1/workloads/does-not-exist", nethttp.StatusNotFound)

	// 2. Validate list response and mutually exclusive status_counts partition.
	var list pb.WorkloadGroupsReply
	if err := protojson.Unmarshal(get("/api/v1/workloads?page=1&pageSize=100", nethttp.StatusOK), &list); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if list.Total != 3 || len(list.Items) != 3 {
		t.Fatalf("total=%d items=%d, want 3", list.Total, len(list.Items))
	}
	bucketSum := list.StatusCounts["abnormal"] + list.StatusCounts["pending"] + list.StatusCounts["waiting"] + list.StatusCounts["success"] + list.StatusCounts["closed"]
	if list.StatusCounts["all"] != 3 || bucketSum != 3 || list.StatusCounts["abnormal"] != 2 || list.StatusCounts["closed"] != 1 {
		t.Fatalf("statusCounts = %+v, want all=3 abnormal=2 closed=1", list.StatusCounts)
	}

	// 3. Validate Deployment detail: evicted Pod excluded, CPU sidecar CrashLoop surfaced, true root createTime, exact conservation.
	var deployDet pb.WorkloadGroupDetailReply
	if err := protojson.Unmarshal(get("/api/v1/workloads/deploy-vllm", nethttp.StatusOK), &deployDet); err != nil {
		t.Fatalf("unmarshal deploy detail: %v", err)
	}
	if deployDet.Summary.Status != "degraded" || deployDet.Summary.Pods != 2 || deployDet.Summary.ReadyPods != 1 || deployDet.Summary.AbnormalPods != 1 {
		t.Fatalf("deploy summary = %+v, want degraded 1/2 ready 1 abnormal", deployDet.Summary)
	}
	if deployDet.Summary.CreateTime != deployCreated.Format(time.RFC3339) {
		t.Fatalf("deploy createTime = %q, want %q", deployDet.Summary.CreateTime, deployCreated.Format(time.RFC3339))
	}
	if deployDet.Summary.RepresentativeContainer != "istio-proxy" || len(deployDet.Pods) != 2 {
		t.Fatalf("deploy rep=%q pods=%d, want istio-proxy and 2 pods", deployDet.Summary.RepresentativeContainer, len(deployDet.Pods))
	}
	if deployDet.Summary.Allocated.MemoryMib != 16384 || len(deployDet.Cards) != 1 || deployDet.Cards[0].MemoryMib != 16384 || deployDet.Cards[0].CardMemoryMib != 32768 {
		t.Fatalf("deploy allocation/card conservation mismatch: alloc=%+v cards=%+v", deployDet.Summary.Allocated, deployDet.Cards)
	}
	for _, p := range deployDet.Pods {
		if len(p.Containers) != 2 {
			t.Fatalf("pod %s containers = %d, want 2 (istio-proxy + vllm)", p.Name, len(p.Containers))
		}
		if p.Containers[0].Name != "istio-proxy" || p.Containers[0].DetailSupported || p.Containers[0].AllocationState != "unrequested" {
			t.Fatalf("pod %s CPU sidecar = %+v", p.Name, p.Containers[0])
		}
		if p.Containers[1].Name != "vllm" || !p.Containers[1].DetailSupported || p.Containers[1].AllocationState != "allocated" {
			t.Fatalf("pod %s GPU main = %+v", p.Name, p.Containers[1])
		}
	}

	// 4. Validate ReplicaSet UID redirect -> Deployment UID.
	var redirDet pb.WorkloadGroupDetailReply
	if err := protojson.Unmarshal(get("/api/v1/workloads/rs-vllm", nethttp.StatusOK), &redirDet); err != nil {
		t.Fatalf("unmarshal redirect detail: %v", err)
	}
	if redirDet.RedirectUid != "deploy-vllm" || redirDet.Summary.Owner.Uid != "deploy-vllm" {
		t.Fatalf("redirect = %q owner=%+v, want deploy-vllm", redirDet.RedirectUid, redirDet.Summary.Owner)
	}

	// 5. Validate retried CronJob-owned Job: closed with CronJob source and 0 allocated memory.
	var jobDet pb.WorkloadGroupDetailReply
	if err := protojson.Unmarshal(get("/api/v1/workloads/job-nightly", nethttp.StatusOK), &jobDet); err != nil {
		t.Fatalf("unmarshal job detail: %v", err)
	}
	if jobDet.Summary.Status != biz.ContainerStatusClosed || jobDet.Summary.Pods != 1 || jobDet.Summary.Source.GetKind() != "CronJob" || jobDet.Summary.Allocated.HasAllocation {
		t.Fatalf("retried job summary = %+v, want closed pods=1 source=CronJob alloc=false", jobDet.Summary)
	}

	// 6. Validate MPIJob v0.6.0: crashing CPU launcher admitted through child batch/v1 Job.
	var mpiDet pb.WorkloadGroupDetailReply
	if err := protojson.Unmarshal(get("/api/v1/workloads/mpi-allreduce", nethttp.StatusOK), &mpiDet); err != nil {
		t.Fatalf("unmarshal mpi detail: %v", err)
	}
	if mpiDet.Summary.Status != "degraded" || mpiDet.Summary.Pods != 2 || mpiDet.Summary.ReadyPods != 1 || mpiDet.Summary.AbnormalPods != 1 || mpiDet.Summary.RepresentativeContainer != "launcher" {
		t.Fatalf("mpi summary = %+v, want degraded 1/2 ready 1 abnormal rep=launcher", mpiDet.Summary)
	}
	if mpiDet.Summary.CreateTime != "" {
		t.Fatalf("un-fetched MPIJob createTime = %q, want empty", mpiDet.Summary.CreateTime)
	}

	// 7. Validate cross-route card conservation against /api/v1/devices.
	var devices pb.GPUsReply
	if err := protojson.Unmarshal(get("/api/v1/devices", nethttp.StatusOK), &devices); err != nil {
		t.Fatalf("unmarshal devices: %v", err)
	}
	if len(devices.List) != 1 || int64(devices.List[0].MemoryUsed) != deployDet.Cards[0].CardMemoryMib {
		t.Fatalf("devices memoryUsed=%+v != cardMemoryMib=%d", devices.List, deployDet.Cards[0].CardMemoryMib)
	}

	// 8. Validate AttachContainerOwners populates resolved Deployment owner on existing container routes.
	var ctrList pb.WorkloadsReply
	if err := protojson.Unmarshal(get("/api/v1/containers?page=1&pageSize=20", nethttp.StatusOK), &ctrList); err != nil {
		t.Fatalf("unmarshal /api/v1/containers: %v", err)
	}
	var foundVllmOwner bool
	for _, it := range ctrList.Items {
		if it.PodUid == "pod-vllm-0" {
			if it.Owner == nil || it.Owner.Kind != "Deployment" || it.Owner.Uid != "deploy-vllm" {
				t.Fatalf("/api/v1/containers pod-vllm-0 owner = %+v, want Deployment/deploy-vllm", it.Owner)
			}
			foundVllmOwner = true
		}
	}
	if !foundVllmOwner {
		t.Fatalf("/api/v1/containers missing pod-vllm-0")
	}

	var ctrDetail pb.ContainerReply
	if err := protojson.Unmarshal(get("/api/v1/containers/pod-vllm-0/vllm", nethttp.StatusOK), &ctrDetail); err != nil {
		t.Fatalf("unmarshal /api/v1/containers/pod-vllm-0/vllm: %v", err)
	}
	if ctrDetail.Owner == nil || ctrDetail.Owner.Kind != "Deployment" || ctrDetail.Owner.Uid != "deploy-vllm" {
		t.Fatalf("/api/v1/containers/pod-vllm-0/vllm owner = %+v, want Deployment/deploy-vllm", ctrDetail.Owner)
	}
}
