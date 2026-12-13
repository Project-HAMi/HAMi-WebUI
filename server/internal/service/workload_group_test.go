package service

import (
	"context"
	"math/big"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"

	view "vgpu/api/observability/v1"
	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/devicecatalog"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/resourceview"
)

type wgTestPodRepo struct {
	containers []*biz.Container
	owners     map[string]biz.PodOwnerMeta
	getErr     map[string]error
	listCalls  atomic.Int32
	getCalls   atomic.Int32
}

func (r *wgTestPodRepo) NodeHolders(_ context.Context, _, _ string) (biz.NodeHolders, error) {
	return biz.NodeHolders{}, nil
}
func (r *wgTestPodRepo) ListAll(context.Context) ([]*biz.Container, error) { return r.containers, nil }
func (r *wgTestPodRepo) FindOne(_ context.Context, podUID, name string) (*biz.Container, error) {
	for _, c := range r.containers {
		if c.PodUID == podUID && c.Name == name {
			return c, nil
		}
	}
	return nil, os.ErrNotExist
}
func (r *wgTestPodRepo) ListPodOwnerMeta(context.Context) (map[string]biz.PodOwnerMeta, error) {
	r.listCalls.Add(1)
	return r.owners, nil
}
func (r *wgTestPodRepo) GetPodOwnerMeta(_ context.Context, podUID string) (biz.PodOwnerMeta, bool, error) {
	r.getCalls.Add(1)
	if err, ok := r.getErr[podUID]; ok {
		return biz.PodOwnerMeta{}, false, err
	}
	meta, ok := r.owners[podUID]
	return meta, ok, nil
}

type wgTestNodeRepo struct {
	nodes      []*biz.Node
	devices    []*biz.DeviceInfo
	devicesErr error
}

func (r *wgTestNodeRepo) ListAll(context.Context) ([]*biz.Node, error) { return r.nodes, nil }
func (r *wgTestNodeRepo) GetNode(_ context.Context, uid string) (*biz.Node, error) {
	for _, n := range r.nodes {
		if n.Uid == uid {
			return n, nil
		}
	}
	return nil, os.ErrNotExist
}
func (r *wgTestNodeRepo) ListAllDevices(context.Context) ([]*biz.DeviceInfo, error) {
	if r.devicesErr != nil {
		return nil, r.devicesErr
	}
	return r.devices, nil
}
func (r *wgTestNodeRepo) FindDeviceByAliasId(aliasID string) (*biz.DeviceInfo, error) {
	for _, d := range r.devices {
		if d.AliasId == aliasID || d.Id == aliasID {
			return d, nil
		}
	}
	return nil, os.ErrNotExist
}

type wgStubOwnerResolver struct {
	parents   map[string]OwnerResolution
	redirects map[string]biz.WorkloadOwnerRef
	calls     atomic.Int32
}

func (r *wgStubOwnerResolver) Supports(ref biz.WorkloadOwnerRef) bool {
	if r == nil {
		return false
	}
	switch ref.Kind {
	case "ReplicaSet", "Deployment", "StatefulSet", "Job":
		return true
	}
	return false
}

func (r *wgStubOwnerResolver) ResolveParent(_ context.Context, _ string, ref biz.WorkloadOwnerRef) OwnerResolution {
	r.calls.Add(1)
	if res, ok := r.parents[ref.UID]; ok {
		return res
	}
	return OwnerResolution{}
}

func (r *wgStubOwnerResolver) LookupRedirect(uid string) (biz.WorkloadOwnerRef, bool) {
	if r == nil {
		return biz.WorkloadOwnerRef{}, false
	}
	ref, ok := r.redirects[uid]
	return ref, ok
}

func newWGTestService(nodes []*biz.Node, devices []*biz.DeviceInfo, containers []*biz.Container, owners map[string]biz.PodOwnerMeta, schedPods []*biz.SchedulingPod, resolver OwnerResolver) *WorkloadService {
	nodeUC := biz.NewNodeUsecase(&wgTestNodeRepo{nodes: nodes, devices: devices}, log.DefaultLogger)
	podUC := biz.NewPodUseCase(&wgTestPodRepo{containers: containers, owners: owners}, log.DefaultLogger)
	ctrSvc := NewContainerService(nodeUC, podUC)
	schedUC := biz.NewSchedulingUsecase(&schedulingTestRepository{pods: schedPods})
	return NewWorkloadService(ctrSvc, schedUC, resolver, nil)
}

func TestPhasePeakAllocationConservationMatchesBetweenPodCardAndSummary(t *testing.T) {
	// Pod A: ordinary GPU init (4 GiB / 20%) declared BEFORE native GPU sidecar (2 GiB / 10%) on GPU-1.
	// Phase peak must be 4 GiB / 20% / 1 slot in Pod summary, Card summary, and Workload summary (never 6 GiB).
	// Pod B: native GPU sidecar (2 GiB / 10%) declared BEFORE ordinary GPU init (4 GiB / 20%) on GPU-2.
	// Phase peak must be 6 GiB / 30% / 2 slots in Pod summary, Card summary, and Workload summary.
	dev1 := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 40960, Mode: "hami-core"}
	dev2 := &biz.DeviceInfo{Id: "GPU-2", AliasId: "GPU-2", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 40960, Mode: "hami-core"}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev1, dev2}}}

	owners := map[string]biz.PodOwnerMeta{
		"pod-a": {
			PodUID: "pod-a", Namespace: "ml", Name: "init-then-sidecar", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{Name: "init-gpu", Kind: "init", Index: 0, Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "sidecar-gpu", Kind: "sidecar", Index: 1, Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "app-cpu", Kind: "regular", Index: 0, Status: biz.ContainerStatusSuccess, RequestedGPU: false},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"init-gpu":    {{UUID: "GPU-1", Usedmem: 4096, Usedcores: 20, Vendor: biz.NvidiaGPUDevice, Type: "NVIDIA-A100"}},
				"sidecar-gpu": {{UUID: "GPU-1", Usedmem: 2048, Usedcores: 10, Vendor: biz.NvidiaGPUDevice, Type: "NVIDIA-A100"}},
			},
		},
		"pod-b": {
			PodUID: "pod-b", Namespace: "ml", Name: "sidecar-then-init", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{Name: "sidecar-gpu", Kind: "sidecar", Index: 0, Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "init-gpu", Kind: "init", Index: 1, Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "app-cpu", Kind: "regular", Index: 0, Status: biz.ContainerStatusSuccess, RequestedGPU: false},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"sidecar-gpu": {{UUID: "GPU-2", Usedmem: 2048, Usedcores: 10, Vendor: biz.NvidiaGPUDevice, Type: "NVIDIA-A100"}},
				"init-gpu":    {{UUID: "GPU-2", Usedmem: 4096, Usedcores: 20, Vendor: biz.NvidiaGPUDevice, Type: "NVIDIA-A100"}},
			},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev1, dev2}, nil, owners, nil, nil)

	detA, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pod-a"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(pod-a): %v", err)
	}
	if detA.Summary.Allocated.MemoryMib != 4096 || detA.Summary.Allocated.VgpuCount != 1 || detA.Summary.Allocated.GetComputeCores() != 20 {
		t.Fatalf("pod-a summary allocated = %+v, want 4096 MiB / 1 vgpu / 20 cores", detA.Summary.Allocated)
	}
	if len(detA.Pods) != 1 || detA.Pods[0].Allocated.MemoryMib != 4096 || detA.Pods[0].Allocated.VgpuCount != 1 {
		t.Fatalf("pod-a Pod allocated = %+v, MUST equal summary 4096 MiB / 1 vgpu", detA.Pods[0].Allocated)
	}
	if len(detA.Cards) != 1 || detA.Cards[0].MemoryMib != 4096 || detA.Cards[0].CardMemoryMib != 4096 {
		t.Fatalf("pod-a Card = %+v, want 4096 MiB", detA.Cards)
	}
	// Verify init/sidecar GPU containers NEVER expose 404 detail links.
	for _, c := range detA.Pods[0].Containers {
		if c.DetailSupported {
			t.Fatalf("container %s (kind=%s) must have detail_supported=false", c.Name, c.Kind)
		}
	}

	detB, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pod-b"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(pod-b): %v", err)
	}
	if detB.Summary.Allocated.MemoryMib != 6144 || detB.Summary.Allocated.VgpuCount != 2 || detB.Summary.Allocated.GetComputeCores() != 30 {
		t.Fatalf("pod-b summary allocated = %+v, want 6144 MiB / 2 vgpu / 30 cores", detB.Summary.Allocated)
	}
	if detB.Pods[0].Allocated.MemoryMib != 6144 || detB.Pods[0].Allocated.VgpuCount != 2 {
		t.Fatalf("pod-b Pod allocated = %+v, want 6144 MiB / 2 vgpu", detB.Pods[0].Allocated)
	}
}

func TestCPUSidecarAndCPUInitFailuresSurfaceAndNeverReportSuccess(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 40960}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}

	gpuContainer := func(podUID, podName, status string) *biz.Container {
		return &biz.Container{
			Name: "vllm", PodUID: podUID, PodName: podName, Namespace: "serving",
			NodeName: "n1", NodeUID: "n1-uid", Status: status,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 8192, Usedcores: 50, Vendor: biz.NvidiaGPUDevice, Type: "NVIDIA-A100"}},
		}
	}

	owners := map[string]biz.PodOwnerMeta{
		// Case 1: GPU main Ready, CPU sidecar CrashLoopBackOff -> MUST be error (never success!).
		"pod-sidecar-crash": {
			PodUID: "pod-sidecar-crash", Namespace: "serving", Name: "vllm-crash", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: false, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{Name: "istio-proxy", Kind: "sidecar", Status: biz.ContainerStatusError, StatusDetail: &biz.ContainerStatusDetail{Reason: "CrashLoopBackOff", RestartCount: 5}},
				{Name: "vllm", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
		},
		// Case 2: CPU init ImagePullBackOff while GPU main sits in PodInitializing -> MUST be error (never waiting!).
		"pod-init-crash": {
			PodUID: "pod-init-crash", Namespace: "serving", Name: "vllm-init-err", NodeName: "n1", Phase: string(corev1.PodPending),
			HasReady: true, PodReady: false, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{Name: "download-weights", Kind: "init", Status: biz.ContainerStatusError, StatusDetail: &biz.ContainerStatusDetail{Reason: "ImagePullBackOff"}},
				{Name: "vllm", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true},
			},
		},
		// Case 3: GPU main Ready, CPU sidecar Running but NotReady -> MUST be not_ready (abnormal bucket, never success or waiting).
		"pod-sidecar-notready": {
			PodUID: "pod-sidecar-notready", Namespace: "serving", Name: "vllm-notready", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: false, PodReadyStatus: "False", HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{Name: "istio-proxy", Kind: "sidecar", Status: biz.ContainerStatusNotReady},
				{Name: "vllm", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
		},
		// Case 4: Bound Pod with positive GPU request whose allocation is not yet observed -> requested_unobserved (never unrequested!).
		"pod-bound-unobserved": {
			PodUID: "pod-bound-unobserved", Namespace: "serving", Name: "vllm-bound-wait", NodeName: "n1", Phase: string(corev1.PodPending),
			HasReady: true, PodReady: false, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{
					Name: "vllm", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true,
					Request: &biz.SchedulingContainerRequest{
						Container: "vllm", ContainerKind: "regular",
						Resources: []biz.SchedulingResource{{Name: "nvidia.com/gpu", Value: "1", Kind: "count"}},
					},
				},
			},
		},
		// Case 5: Running Pod with all containers Ready, Pod-level Ready=False (e.g. readiness gate / KWOK) -> success with podReady context preserved.
		"pod-running-gate-false": {
			PodUID: "pod-running-gate-false", Namespace: "serving", Name: "vllm-gate", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: false, PodReadyStatus: "False", HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{Name: "vllm", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
		},
	}

	svc := newWGTestService(
		nodes, []*biz.DeviceInfo{dev},
		[]*biz.Container{
			gpuContainer("pod-sidecar-crash", "vllm-crash", biz.ContainerStatusSuccess),
			gpuContainer("pod-sidecar-notready", "vllm-notready", biz.ContainerStatusSuccess),
			gpuContainer("pod-running-gate-false", "vllm-gate", biz.ContainerStatusSuccess),
		},
		owners, nil, nil,
	)

	det1, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pod-sidecar-crash"})
	if err != nil {
		t.Fatalf("sidecar crash detail: %v", err)
	}
	if det1.Summary.Status != biz.ContainerStatusError || det1.Summary.AbnormalPods != 1 || det1.Summary.ReadyPods != 0 {
		t.Fatalf("sidecar crash summary = status:%s abnormal:%d ready:%d, want error/1/0",
			det1.Summary.Status, det1.Summary.AbnormalPods, det1.Summary.ReadyPods)
	}
	if det1.Summary.RepresentativeContainer != "istio-proxy" {
		t.Fatalf("representative container = %q, want istio-proxy", det1.Summary.RepresentativeContainer)
	}
	if len(det1.Pods[0].Containers) != 2 {
		t.Fatalf("want 2 spec-complete containers (istio-proxy + vllm), got %d", len(det1.Pods[0].Containers))
	}
	if det1.Pods[0].Containers[0].AllocationState != allocationStateUnrequested || det1.Pods[0].Containers[0].DetailSupported {
		t.Fatalf("CPU sidecar state = (%s, detail=%v), want (unrequested, false)",
			det1.Pods[0].Containers[0].AllocationState, det1.Pods[0].Containers[0].DetailSupported)
	}
	if det1.Pods[0].Containers[1].AllocationState != allocationStateAllocated || !det1.Pods[0].Containers[1].DetailSupported {
		t.Fatalf("GPU main state = (%s, detail=%v), want (allocated, true)",
			det1.Pods[0].Containers[1].AllocationState, det1.Pods[0].Containers[1].DetailSupported)
	}

	det2, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pod-init-crash"})
	if err != nil {
		t.Fatalf("init crash detail: %v", err)
	}
	if det2.Summary.Status != biz.ContainerStatusError || det2.Summary.RepresentativeContainer != "download-weights" {
		t.Fatalf("CPU init failure = (%s, rep=%q), want (error, download-weights)", det2.Summary.Status, det2.Summary.RepresentativeContainer)
	}

	det3, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pod-sidecar-notready"})
	if err != nil {
		t.Fatalf("sidecar notready detail: %v", err)
	}
	if det3.Summary.Status != biz.ContainerStatusNotReady || det3.Summary.AbnormalPods != 1 || det3.Summary.ReadyPods != 0 {
		t.Fatalf("CPU sidecar NotReady = (%s, abnormal=%d, ready=%d), want (not_ready, 1, 0)",
			det3.Summary.Status, det3.Summary.AbnormalPods, det3.Summary.ReadyPods)
	}

	det4, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pod-bound-unobserved"})
	if err != nil {
		t.Fatalf("bound unobserved detail: %v", err)
	}
	if det4.Pods[0].Pending {
		t.Fatalf("bound Pod must have pending=false")
	}
	if got := det4.Pods[0].Containers[0].AllocationState; got != allocationStateRequestedUnobserved {
		t.Fatalf("bound unobserved GPU request state = %q, want %q", got, allocationStateRequestedUnobserved)
	}

	det5, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pod-running-gate-false"})
	if err != nil {
		t.Fatalf("running gate false detail: %v", err)
	}
	if det5.Summary.Status != biz.ContainerStatusSuccess || det5.Summary.AbnormalPods != 0 || det5.Summary.ReadyPods != 0 || det5.Summary.StatusDetail.GetPodReady() != "False" {
		t.Fatalf("running PodReady=False summary = (%s, abnormal=%d, ready=%d, podReady=%q), want (success, 0, 0, False)",
			det5.Summary.Status, det5.Summary.AbnormalPods, det5.Summary.ReadyPods, det5.Summary.StatusDetail.GetPodReady())
	}
	if det5.Pods[0].Status != biz.ContainerStatusSuccess || det5.Pods[0].StatusDetail.GetPodReady() != "False" {
		t.Fatalf("running PodReady=False pod = (%s, podReady=%q), want (success, False)",
			det5.Pods[0].Status, det5.Pods[0].StatusDetail.GetPodReady())
	}

	listed, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("list spec-complete groups: %v", err)
	}
	// crash + init-err + sidecar-notready = 3 abnormal; bound-unobserved = 1 waiting; running-gate-false = 1 success.
	if listed.StatusCounts["abnormal"] != 3 || listed.StatusCounts["waiting"] != 1 || listed.StatusCounts["success"] != 1 {
		t.Fatalf("status counts = %+v, want abnormal=3 waiting=1 success=1", listed.StatusCounts)
	}
}

func TestHygonHCUAliasCanonicalizesInitAndRegularToSingleCard(t *testing.T) {
	// Hygon HCU device has Id="0000:81:00.0" and AliasId="HCU-0000:81:00.0".
	// Regular container and active GPU init both point to "HCU-0000:81:00.0" and must collapse into 1 canonical card.
	hcu := &biz.DeviceInfo{
		Id: "0000:81:00.0", AliasId: "HCU-0000:81:00.0",
		NodeName: "hygon-1", NodeUid: "hygon-1-uid",
		Provider: biz.HygonHCUDevice, Type: "HCU-K100_AI", Devmem: 65536, Mode: "hami-core",
	}
	nodes := []*biz.Node{{Name: "hygon-1", Uid: "hygon-1-uid", Devices: []*biz.DeviceInfo{hcu}}}
	containers := []*biz.Container{{
		Name: "worker", PodUID: "pod-hcu", PodName: "hcu-bench", Namespace: "bench",
		NodeName: "hygon-1", NodeUID: "hygon-1-uid", Status: biz.ContainerStatusSuccess,
		ContainerDevices: biz.ContainerDevices{{UUID: "HCU-0000:81:00.0", Usedmem: 4096, Usedcores: 20, Vendor: biz.HygonHCUDevice, Type: "HCU-K100_AI"}},
	}}
	owners := map[string]biz.PodOwnerMeta{
		"pod-hcu": {
			PodUID: "pod-hcu", Namespace: "bench", Name: "hcu-bench", NodeName: "hygon-1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{Name: "sidecar-hcu", Kind: "sidecar", Index: 0, Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "worker", Kind: "regular", Index: 0, Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"sidecar-hcu": {{UUID: "HCU-0000:81:00.0", Usedmem: 2048, Usedcores: 10, Vendor: biz.HygonHCUDevice, Type: "HCU-K100_AI"}},
				"worker":      containers[0].ContainerDevices,
			},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{hcu}, containers, owners, nil, nil)
	det, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pod-hcu"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(pod-hcu): %v", err)
	}
	if len(det.Cards) != 1 || det.Cards[0].DeviceId != "0000:81:00.0" {
		t.Fatalf("expected 1 canonical HCU card 0000:81:00.0, got %+v", det.Cards)
	}
	if det.Summary.Allocated.CardCount != 1 || det.Summary.Allocated.MemoryMib != 6144 {
		t.Fatalf("expected 1 card / 6144 MiB (sidecar+worker overlap), got %+v", det.Summary.Allocated)
	}
	// Filtering by canonical device_id must match both init sidecar and regular container.
	listReply, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{DeviceId: "0000:81:00.0"})
	if err != nil || listReply.Total != 1 || listReply.Items[0].ScopedAllocated.MemoryMib != 6144 {
		t.Fatalf("device_id filter on HCU canonical ID = (%+v, err=%v), want total=1 scoped=6144", listReply, err)
	}
}

func TestWorkloadAllocationOnSameDeviceIDAcrossNodes(t *testing.T) {
	const deviceID = "NPU-0"
	owner := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "train", UID: "train-uid"}
	members := []struct {
		node   string
		memory int32
	}{{"node-a", 1024}, {"node-b", 2048}}
	var devices []*biz.DeviceInfo
	var containers []*biz.Container
	meta := map[string]biz.PodOwnerMeta{}
	for _, member := range members {
		node, uid, pod := member.node, member.node+"-uid", "pod-"+member.node
		devices = append(devices, &biz.DeviceInfo{Id: deviceID, AliasId: deviceID, NodeName: node, NodeUid: uid, Provider: biz.AscendGPUDevice, Devmem: 65536, Mode: "hami-core"})
		containers = append(containers, &biz.Container{
			Name: "worker", PodUID: pod, PodName: pod, NodeUID: uid, NodeName: node, Namespace: "train", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: deviceID, Usedmem: member.memory, Vendor: biz.AscendGPUDevice}},
		})
		meta[pod] = biz.PodOwnerMeta{
			Name: pod, Namespace: "train", Owner: owner, NodeName: node, Phase: string(corev1.PodRunning),
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess}},
		}
	}
	svc := newWGTestService(nil, devices, containers, meta, nil, nil)
	for _, member := range members {
		uid := member.node + "-uid"
		list, err := svc.ListWorkloadGroups(t.Context(), &pb.ListWorkloadGroupsRequest{DeviceId: deviceID, NodeUid: uid})
		if err != nil || len(list.GetItems()) != 1 {
			t.Fatalf("list for %s = %v, %v", uid, list, err)
		}
		detail, err := svc.GetWorkloadGroup(t.Context(), &pb.GetWorkloadGroupRequest{Uid: owner.UID, DeviceId: deviceID, NodeUid: uid})
		if err != nil {
			t.Fatal(err)
		}
		for _, summary := range []*pb.WorkloadGroupSummary{list.Items[0], detail.Summary} {
			if summary.Allocated.GetMemoryMib() != 3072 || summary.ScopedAllocated.GetMemoryMib() != int64(member.memory) || summary.ScopedAllocated.GetCardCount() != 1 {
				t.Errorf("node %s: total=%v, scoped=%v, want 3072 MiB total and %d MiB on one card", uid, summary.Allocated, summary.ScopedAllocated, member.memory)
			}
		}
	}
	// A Pod may still have an allocation after its node stops advertising the card.
	svc = newWGTestService(nil, devices[1:], containers, meta, nil, nil)
	detail, err := svc.GetWorkloadGroup(t.Context(), &pb.GetWorkloadGroupRequest{Uid: owner.UID})
	if err != nil || len(detail.GetCards()) != 2 {
		t.Fatalf("detail after node-a registration disappears: %v, %v", detail, err)
	}
	a, b := detail.Cards[0], detail.Cards[1]
	if a.NodeName != "node-a" || a.MemoryMib != 1024 || a.MemoryTotalMib != 0 || a.Mode != "" ||
		b.NodeName != "node-b" || b.MemoryTotalMib != 65536 || b.Mode != "hami-core" {
		t.Errorf("card inventory after node-a registration disappears: %v", detail.Cards)
	}
}

func TestEvictedDeploymentPodsExcludedAndRetriedBatchJobsHonest(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 40960}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}

	deployCreated := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	jobCreated := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 6, 1, 12, 1, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 1, 12, 5, 0, 0, time.UTC)

	rsOwner := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "api-rs", UID: "rs-1"}
	deadRsOwner := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "scaled0-rs", UID: "rs-scaled0"}
	jobRetried := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "eval-retried", UID: "job-retried"}
	jobIndexed := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "eval-indexed", UID: "job-indexed"}
	jobActiveRetry := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "eval-active", UID: "job-active"}
	cronSource := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "CronJob", Name: "nightly", UID: "cron-1"}

	resolver := &wgStubOwnerResolver{
		parents: map[string]OwnerResolution{
			"rs-1":        {Parent: &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "api", UID: "deploy-1"}, Revision: "2"},
			"deploy-1":    {CreatedAt: deployCreated},
			"rs-scaled0":  {Parent: &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "scaled0", UID: "deploy-0"}},
			"deploy-0":    {CreatedAt: deployCreated},
			"job-retried": {Parent: cronSource, CreatedAt: jobCreated},
			"job-indexed": {CreatedAt: jobCreated},
			"job-active":  {CreatedAt: jobCreated},
		},
	}

	containers := []*biz.Container{
		{Name: "app", PodUID: "dep-ok-1", PodName: "api-1", Namespace: "prod", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 4096, Usedcores: 25}}},
		{Name: "run", PodUID: "job-act-2", PodName: "eval-active-2", Namespace: "prod", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 4096, Usedcores: 25}}},
	}

	owners := map[string]biz.PodOwnerMeta{
		// Healthy Deployment Pod + historical Evicted Pod on same Deployment
		"dep-ok-1": {
			PodUID: "dep-ok-1", Namespace: "prod", Name: "api-1", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, CreatedAt: t2, Owner: rsOwner,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"dep-evicted": {
			PodUID: "dep-evicted", Namespace: "prod", Name: "api-evicted", NodeName: "n1", Phase: string(corev1.PodFailed),
			PodReason: "Evicted", HAMiAssigned: true, CreatedAt: t1, Owner: rsOwner,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusFailed, RequestedGPU: true}},
		},
		// Scaled-to-0 Deployment with only an Evicted Pod -> must NOT appear as a ghost failure!
		"scaled0-evicted": {
			PodUID: "scaled0-evicted", Namespace: "prod", Name: "scaled0-evicted", NodeName: "n1", Phase: string(corev1.PodFailed),
			PodReason: "Evicted", HAMiAssigned: true, CreatedAt: t1, Owner: deadRsOwner,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusFailed, RequestedGPU: true}},
		},
		// Retried Job: attempt 1 Failed at t1, attempt 2 Succeeded at t2 -> MUST be closed (not failed!)
		"job-ret-1": {
			PodUID: "job-ret-1", Namespace: "prod", Name: "eval-retried-1", NodeName: "n1", Phase: string(corev1.PodFailed),
			HAMiAssigned: true, CreatedAt: t1, Owner: jobRetried,
			Containers: []biz.PodContainerSummary{{Name: "run", Kind: "regular", Status: biz.ContainerStatusFailed, RequestedGPU: true}},
		},
		"job-ret-2": {
			PodUID: "job-ret-2", Namespace: "prod", Name: "eval-retried-2", NodeName: "n1", Phase: string(corev1.PodSucceeded),
			HAMiAssigned: true, CreatedAt: t2, Owner: jobRetried,
			Containers: []biz.PodContainerSummary{{Name: "run", Kind: "regular", Status: biz.ContainerStatusClosed, RequestedGPU: true}},
		},
		// Indexed Job: index 0 failed then succeeded; index 1 failed -> MUST be failed!
		"job-idx-0a": {
			PodUID: "job-idx-0a", Namespace: "prod", Name: "eval-idx-0a", Phase: string(corev1.PodFailed),
			CompletionIndex: "0", HAMiAssigned: true, CreatedAt: t1, Owner: jobIndexed,
			Containers: []biz.PodContainerSummary{{Name: "run", Kind: "regular", Status: biz.ContainerStatusFailed, RequestedGPU: true}},
		},
		"job-idx-0b": {
			PodUID: "job-idx-0b", Namespace: "prod", Name: "eval-idx-0b", Phase: string(corev1.PodSucceeded),
			CompletionIndex: "0", HAMiAssigned: true, CreatedAt: t2, Owner: jobIndexed,
			Containers: []biz.PodContainerSummary{{Name: "run", Kind: "regular", Status: biz.ContainerStatusClosed, RequestedGPU: true}},
		},
		"job-idx-1a": {
			PodUID: "job-idx-1a", Namespace: "prod", Name: "eval-idx-1a", Phase: string(corev1.PodFailed),
			CompletionIndex: "1", HAMiAssigned: true, CreatedAt: t1, Owner: jobIndexed,
			Containers: []biz.PodContainerSummary{{Name: "run", Kind: "regular", Status: biz.ContainerStatusFailed, RequestedGPU: true}},
		},
		// Actively retrying Job: attempt 1 Failed, attempt 2 Running Ready -> MUST be success (not degraded!)
		"job-act-1": {
			PodUID: "job-act-1", Namespace: "prod", Name: "eval-active-1", Phase: string(corev1.PodFailed),
			HAMiAssigned: true, CreatedAt: t1, Owner: jobActiveRetry,
			Containers: []biz.PodContainerSummary{{Name: "run", Kind: "regular", Status: biz.ContainerStatusFailed, RequestedGPU: true}},
		},
		"job-act-2": {
			PodUID: "job-act-2", Namespace: "prod", Name: "eval-active-2", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, CreatedAt: t2, Owner: jobActiveRetry,
			Containers: []biz.PodContainerSummary{{Name: "run", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, containers, owners, nil, resolver)
	reply, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListWorkloadGroups: %v", err)
	}
	if reply.Total != 4 {
		t.Fatalf("expected 4 workloads (scaled0-evicted excluded), got %d", reply.Total)
	}
	// Mutually exclusive status_counts partition invariant: all == sum(buckets).
	sum := reply.StatusCounts["abnormal"] + reply.StatusCounts["pending"] + reply.StatusCounts["waiting"] + reply.StatusCounts["success"] + reply.StatusCounts["closed"]
	if reply.StatusCounts["all"] != 4 || sum != 4 {
		t.Fatalf("status_counts partition broken: %+v", reply.StatusCounts)
	}

	byUID := map[string]*pb.WorkloadGroupSummary{}
	for _, item := range reply.Items {
		byUID[item.Owner.Uid] = item
	}

	// Deployment ignores Evicted Pod and reports true root creationTimestamp!
	dep := byUID["deploy-1"]
	if dep.Status != biz.ContainerStatusSuccess || dep.Pods != 1 || dep.ReadyPods != 1 || dep.AbnormalPods != 0 {
		t.Fatalf("Deployment polluted by evicted Pod: %+v", dep)
	}
	if dep.CreateTime != deployCreated.Format(time.RFC3339) {
		t.Fatalf("Deployment create_time = %q, want true root %q", dep.CreateTime, deployCreated.Format(time.RFC3339))
	}

	// Retried-and-succeeded Job reports closed + CronJob source + Job creationTimestamp!
	ret := byUID["job-retried"]
	if ret.Status != biz.ContainerStatusClosed || ret.Pods != 1 || ret.Source == nil || ret.Source.Kind != "CronJob" {
		t.Fatalf("Retried Job = %+v, want status=closed pods=1 source=CronJob", ret)
	}
	if ret.CreateTime != jobCreated.Format(time.RFC3339) {
		t.Fatalf("Job create_time = %q, want %q", ret.CreateTime, jobCreated.Format(time.RFC3339))
	}

	// Indexed Job with 1 succeeded slot + 1 failed slot -> failed.
	idx := byUID["job-indexed"]
	if idx.Status != biz.ContainerStatusFailed || idx.Pods != 2 || idx.AbnormalPods != 1 {
		t.Fatalf("Indexed Job = %+v, want failed / 2 pods / 1 abnormal", idx)
	}

	// Actively retrying Job -> success (old Failed retry does not degrade active healthy attempt).
	act := byUID["job-active"]
	if act.Status != biz.ContainerStatusSuccess || act.Pods != 1 || act.AbnormalPods != 0 {
		t.Fatalf("Actively retrying Job = %+v, want success / 1 pod / 0 abnormal", act)
	}
}

func TestDeterministicCPUCompanionAdmissionAndZeroSpeculativeLookups(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 40960}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}

	lwsOwner := biz.WorkloadOwnerRef{APIVersion: "leaderworkerset.x-k8s.io/v1", Kind: "LeaderWorkerSet", Name: "deepseek", UID: "lws-1"}
	leaderSTS := biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "deepseek", UID: "sts-leader"}
	workerSTS := biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "deepseek-0", UID: "sts-worker"}
	mpiOwner := biz.WorkloadOwnerRef{APIVersion: "kubeflow.org/v2beta1", Kind: "MPIJob", Name: "allreduce", UID: "mpi-1"}
	unrelatedRS := biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "deepseek-unrelated-cpu-rs", UID: "rs-unrelated"}

	resolver := &wgStubOwnerResolver{
		parents: map[string]OwnerResolution{
			"sts-worker": {Parent: &biz.WorkloadOwnerRef{APIVersion: "v1", Kind: "Pod", Name: "deepseek-0", UID: "pod-lws-leader"}},
			"sts-leader": {Parent: &lwsOwner},
		},
	}

	containers := []*biz.Container{
		{Name: "worker", PodUID: "pod-lws-worker", PodName: "deepseek-0-1", Namespace: "ml", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 8192, Usedcores: 50}}},
		{Name: "mpi-w", PodUID: "pod-mpi-worker", PodName: "allreduce-worker-0", Namespace: "ml", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 8192, Usedcores: 50}}},
	}

	owners := map[string]biz.PodOwnerMeta{
		"pod-lws-worker": {
			PodUID: "pod-lws-worker", Namespace: "ml", Name: "deepseek-0-1", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Role: "0", RoleKind: biz.PodRoleKindReplicaGroup, Owner: &workerSTS,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		// CPU-only LWS leader Pod owned by sts-leader (which was recorded as an ancestor of worker -> sts-worker -> leader Pod -> sts-leader -> LWS!)
		"pod-lws-leader": {
			PodUID: "pod-lws-leader", Namespace: "ml", Name: "deepseek-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: false, Role: "0", RoleKind: biz.PodRoleKindReplicaGroup, Owner: &leaderSTS,
			Containers: []biz.PodContainerSummary{{Name: "leader", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: false}},
		},
		// MPI GPU worker + MPI CPU launcher sharing direct owner mpi-1
		"pod-mpi-worker": {
			PodUID: "pod-mpi-worker", Namespace: "ml", Name: "allreduce-worker-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Role: "worker", RoleKind: biz.PodRoleKindRole, Owner: &mpiOwner,
			Containers: []biz.PodContainerSummary{{Name: "mpi-w", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"pod-mpi-launcher": {
			PodUID: "pod-mpi-launcher", Namespace: "ml", Name: "allreduce-launcher", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: false, Role: "launcher", RoleKind: biz.PodRoleKindRole, Owner: &mpiOwner,
			Containers: []biz.PodContainerSummary{{Name: "launcher", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: false}},
		},
		// Unrelated CPU Deployment whose RS happens to share a name prefix "deepseek-" -> MUST NOT trigger any owner GET!
		"pod-unrelated-cpu": {
			PodUID: "pod-unrelated-cpu", Namespace: "ml", Name: "deepseek-unrelated-cpu-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: false, Owner: &unrelatedRS,
			Containers: []biz.PodContainerSummary{{Name: "nginx", Kind: "regular", Status: biz.ContainerStatusSuccess}},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, containers, owners, nil, resolver)

	detLWS, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "lws-1"})
	if err != nil {
		t.Fatalf("LWS detail: %v", err)
	}
	if detLWS.Summary.Pods != 2 || len(detLWS.Pods) != 2 {
		t.Fatalf("LWS must deterministically admit CPU leader via ancestor UID (want 2 pods), got %d", detLWS.Summary.Pods)
	}
	// Un-fetched CRD root (LWS) must leave create_time honestly empty (never fabricated).
	if detLWS.Summary.CreateTime != "" {
		t.Fatalf("un-fetched CRD create_time = %q, want empty", detLWS.Summary.CreateTime)
	}
	// Verify card conservation across both LWS (8192) and MPI (8192) = 16384 MiB on GPU-1.
	if len(detLWS.Cards) != 1 || detLWS.Cards[0].MemoryMib != 8192 || detLWS.Cards[0].CardMemoryMib != 16384 {
		t.Fatalf("GPU-1 cross-workload conservation = %+v, want workload=8192 cardTotal=16384", detLWS.Cards)
	}

	detMPI, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "mpi-1"})
	if err != nil {
		t.Fatalf("MPI detail: %v", err)
	}
	if detMPI.Summary.Pods != 2 || len(detMPI.Groups) != 2 || detMPI.Groups[0].Name != "launcher" || detMPI.Groups[1].Name != "worker" {
		t.Fatalf("MPI launcher+worker grouping = pods:%d groups:%+v", detMPI.Summary.Pods, detMPI.Groups)
	}

	// Ensure unrelated CPU RS never triggered a speculative owner lookup.
	// Only 2 calls allowed per GetWorkloadGroup (sts-worker + sts-leader) * 2 calls = 4 total!
	if got := resolver.calls.Load(); got != 4 {
		t.Fatalf("expected exactly 4 deterministic owner GETs (zero speculative lookups), got %d", got)
	}
}

func TestMPIOperatorV060LauncherViaJobAndHyphenFoldKeyword(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 40960}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}

	mpiOwner := biz.WorkloadOwnerRef{APIVersion: "kubeflow.org/v2beta1", Kind: "MPIJob", Name: "ray-head-mpi", UID: "mpi-v060"}
	launcherJob := biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "ray-head-mpi-launcher", UID: "job-mpi-launcher"}

	resolver := &wgStubOwnerResolver{
		parents: map[string]OwnerResolution{
			"job-mpi-launcher": {Parent: &mpiOwner},
		},
	}

	containers := []*biz.Container{{
		Name: "worker", PodUID: "pod-mpi-w", PodName: "ray-head-mpi-worker-0", Namespace: "ml",
		NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
		ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 8192, Usedcores: 50}},
	}}
	owners := map[string]biz.PodOwnerMeta{
		"pod-mpi-w": {
			PodUID: "pod-mpi-w", Namespace: "ml", Name: "ray-head-mpi-worker-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Role: "worker", RoleKind: biz.PodRoleKindRole, Owner: &mpiOwner,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		// MPI Operator v0.6.0: CPU launcher Pod is controlled by a child batch/v1 Job owned by MPIJob.
		"pod-mpi-l": {
			PodUID: "pod-mpi-l", Namespace: "ml", Name: "ray-head-mpi-launcher-abc", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: false, HAMiAssigned: false, Role: "launcher", RoleKind: biz.PodRoleKindRole, Owner: &launcherJob,
			Containers: []biz.PodContainerSummary{{
				Name: "launcher", Kind: "regular", Status: biz.ContainerStatusError,
				StatusDetail: &biz.ContainerStatusDetail{Reason: "CrashLoopBackOff", RestartCount: 4},
			}},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, containers, owners, nil, resolver)
	det, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "mpi-v060"})
	if err != nil {
		t.Fatalf("MPI v0.6.0 detail: %v", err)
	}
	if det.Summary.Status != workloadStatusDegraded || det.Summary.Pods != 2 || det.Summary.ReadyPods != 1 || det.Summary.AbnormalPods != 1 {
		t.Fatalf("MPI v0.6.0 summary = status:%s pods:%d ready:%d abnormal:%d, want degraded/2/1/1",
			det.Summary.Status, det.Summary.Pods, det.Summary.ReadyPods, det.Summary.AbnormalPods)
	}
	if det.Summary.RepresentativeContainer != "launcher" {
		t.Fatalf("representative = %q, want launcher", det.Summary.RepresentativeContainer)
	}

	// Verify hyphen-folding keyword match reuses matchesKeyword (rayheadmpi matches ray-head-mpi).
	list, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Keyword: "rayheadmpi", Page: 1, PageSize: 10})
	if err != nil || list.Total != 1 {
		t.Fatalf("hyphen-folded keyword search = (total=%d, err=%v), want total=1", list.GetTotal(), err)
	}
}

func TestListWorkloadGroupsFiltersFacetsSortingAndPagination(t *testing.T) {
	dev1 := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 40960}
	dev2 := &biz.DeviceInfo{Id: "GPU-2", AliasId: "GPU-2", NodeName: "n2", NodeUid: "n2-uid", Provider: biz.AscendGPUDevice, Type: "Ascend910B", Devmem: 65536}
	nodes := []*biz.Node{
		{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev1}},
		{Name: "n2", Uid: "n2-uid", Devices: []*biz.DeviceInfo{dev2}},
	}

	containers := []*biz.Container{
		// w-success: 4096 MiB, 50 cores on GPU-1 (n1)
		{Name: "serve", PodUID: "p-ok", PodName: "svc-ok-0", Namespace: "serving", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 4096, Usedcores: 50}}},
		// w-unknown-cores: 16384 MiB, unknown cores on GPU-2 (n2), waiting
		{Name: "npu-app", PodUID: "p-wait", PodName: "npu-wait-0", Namespace: "batch", NodeName: "n2", NodeUID: "n2-uid", Status: biz.ContainerStatusWaiting,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-2", Usedmem: 16384, CoreAllocationUnknown: true}}},
		// w-partial: 1 ready + 1 waiting on GPU-1 (n1) -> partial -> bucket waiting
		{Name: "worker", PodUID: "p-part-1", PodName: "part-0", Namespace: "serving", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 2048, Usedcores: 10}}},
		// w-abn: 8192 MiB, 80 cores on GPU-1 (n1), error
		{Name: "crash", PodUID: "p-abn", PodName: "abn-0", Namespace: "serving", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusError,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 8192, Usedcores: 80}}},
	}

	partOwner := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "partial-sts", UID: "sts-part"}
	owners := map[string]biz.PodOwnerMeta{
		"p-ok": {
			PodUID: "p-ok", Namespace: "serving", Name: "svc-ok-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "serve", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"p-wait": {
			PodUID: "p-wait", Namespace: "batch", Name: "npu-wait-0", NodeName: "n2", Phase: string(corev1.PodPending),
			HasReady: true, PodReady: false, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "npu-app", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true}},
		},
		"p-part-1": {
			PodUID: "p-part-1", Namespace: "serving", Name: "part-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: partOwner,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"p-part-2": {
			PodUID: "p-part-2", Namespace: "serving", Name: "part-1", NodeName: "n1", Phase: string(corev1.PodPending),
			HasReady: true, PodReady: false, HAMiAssigned: true, Owner: partOwner,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true}},
		},
		"p-abn": {
			PodUID: "p-abn", Namespace: "serving", Name: "abn-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: false, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "crash", Kind: "regular", Status: biz.ContainerStatusError, RequestedGPU: true}},
		},
		"p-pend": {
			PodUID: "p-pend", Namespace: "batch", Name: "pend-0", NodeName: "", Phase: string(corev1.PodPending),
			HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{
				Name: "trainer", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true,
				Request: &biz.SchedulingContainerRequest{Container: "trainer", ContainerKind: "regular",
					Resources: []biz.SchedulingResource{{Name: "nvidia.com/gpu", Value: "1", Kind: "count"}}},
			}},
		},
		"p-closed": {
			PodUID: "p-closed", Namespace: "batch", Name: "done-0", NodeName: "n2", Phase: string(corev1.PodSucceeded),
			HAMiAssigned: true,
			Containers:   []biz.PodContainerSummary{{Name: "eval", Kind: "regular", Status: biz.ContainerStatusClosed, RequestedGPU: true}},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev1, dev2}, containers, owners, nil, nil)
	ctx := context.Background()

	allReply, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 200})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if allReply.Total != 6 {
		t.Fatalf("total = %d, want 6", allReply.Total)
	}
	// Verify every mutually exclusive bucket filter returns exact statusCounts[bucket].
	for _, bucket := range []string{"abnormal", "pending", "waiting", "success", "closed"} {
		r, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Status: bucket, Page: 1, PageSize: 20})
		if err != nil {
			t.Fatalf("filter status=%s: %v", bucket, err)
		}
		if r.Total != allReply.StatusCounts[bucket] {
			t.Fatalf("status=%s total=%d != statusCounts=%d", bucket, r.Total, allReply.StatusCounts[bucket])
		}
	}
	// Exact primary status filter "partial" matches only sts-part.
	partOnly, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Status: "partial"})
	if err != nil || partOnly.Total != 1 || partOnly.Items[0].Owner.Uid != "sts-part" {
		t.Fatalf("status=partial got (%+v, err=%v), want sts-part", partOnly, err)
	}

	// Facets and namespace / node / device / keyword filters.
	if allReply.NamespaceCounts["serving"] != 3 || allReply.NamespaceCounts["batch"] != 3 {
		t.Fatalf("namespaceCounts = %+v, want serving=3 batch=3", allReply.NamespaceCounts)
	}
	if allReply.NodeCounts["n1"] != 3 || allReply.NodeCounts["n2"] != 2 {
		t.Fatalf("nodeCounts = %+v, want n1=3 n2=2", allReply.NodeCounts)
	}
	if allReply.DeviceCounts["GPU-1"] != 3 || allReply.DeviceCounts["GPU-2"] != 1 {
		t.Fatalf("deviceCounts = %+v, want GPU-1=3 GPU-2=1", allReply.DeviceCounts)
	}
	nsFiltered, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Namespace: "serving", NodeName: "n1", NodeUid: "n1-uid", DeviceId: "GPU-1"})
	if err != nil || nsFiltered.Total != 3 {
		t.Fatalf("combined filter got total=%d err=%v, want 3", nsFiltered.GetTotal(), err)
	}
	// Keyword matches container name ("npu-app"), Pod name ("pend-0"), and misses unknown keyword.
	kwCtr, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Keyword: "npu-app"})
	if err != nil || kwCtr.Total != 1 || kwCtr.Items[0].Owner.Uid != "p-wait" {
		t.Fatalf("keyword container match = (%+v, %v)", kwCtr, err)
	}
	kwPod, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Keyword: "pend-0"})
	if err != nil || kwPod.Total != 1 || kwPod.Items[0].Owner.Uid != "p-pend" {
		t.Fatalf("keyword pod match = (%+v, %v)", kwPod, err)
	}
	kwNone, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Keyword: "no-such-workload"})
	if err != nil || kwNone.Total != 0 {
		t.Fatalf("keyword miss = (%+v, %v)", kwNone, err)
	}

	// Sort by memory descending: p-wait (16384) > p-abn (8192) > p-ok (4096) > sts-part (2048).
	byMem, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Sort: "memory", Page: 1, PageSize: 20})
	if err != nil || byMem.Items[0].Owner.Uid != "p-wait" || byMem.Items[1].Owner.Uid != "p-abn" {
		t.Fatalf("sort=memory order = %+v", byMem.Items)
	}
	// Sort by compute descending: known cores (p-abn 80 > p-ok 50 > sts-part 10) sort BEFORE nil-cores workloads
	// (p-pend unallocated, p-wait unknown cores, p-closed released), which tie-break by status rank.
	byCore, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Sort: "compute", Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("sort=compute: %v", err)
	}
	gotCoreOrder := make([]string, 0, len(byCore.Items))
	for _, it := range byCore.Items {
		gotCoreOrder = append(gotCoreOrder, it.Owner.Uid)
	}
	wantCoreOrder := []string{"p-abn", "p-ok", "sts-part", "p-pend", "p-wait", "p-closed"}
	if !slices.Equal(gotCoreOrder, wantCoreOrder) {
		t.Fatalf("sort=compute order = %v, want %v", gotCoreOrder, wantCoreOrder)
	}
	if byCore.Items[4].Allocated.CoresKnown || byCore.Items[4].Allocated.ComputeCores != nil {
		t.Fatalf("p-wait should report unknown cores, got %+v", byCore.Items[4].Allocated)
	}

	// Pagination: page 2 size 2 returns 2 items; page 99 returns empty slice cleanly.
	p2, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Page: 2, PageSize: 2})
	if err != nil || p2.Total != 6 || len(p2.Items) != 2 {
		t.Fatalf("page 2 = total:%d len:%d err:%v", p2.GetTotal(), len(p2.GetItems()), err)
	}
	p99, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Page: 99, PageSize: 2})
	if err != nil || p99.Total != 6 || len(p99.Items) != 0 {
		t.Fatalf("page 99 = total:%d len:%d err:%v", p99.GetTotal(), len(p99.GetItems()), err)
	}
}

func TestDeploymentRollingUpdateRevisionGroupsAndImageTags(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 40960}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}

	deploy := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "llm", UID: "dep-llm"}
	rsOld := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "llm-old", UID: "rs-old"}
	rsNew := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "llm-new", UID: "rs-new"}

	resolver := &wgStubOwnerResolver{
		parents: map[string]OwnerResolution{
			"rs-old":  {Parent: deploy, Revision: "1"},
			"rs-new":  {Parent: deploy, Revision: "2"},
			"dep-llm": {CreatedAt: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)},
		},
	}
	containers := []*biz.Container{
		{Name: "app", PodUID: "pod-old", PodName: "llm-old-0", Namespace: "prod", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 4096, Usedcores: 25}}},
		{Name: "app", PodUID: "pod-new", PodName: "llm-new-0", Namespace: "prod", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 4096, Usedcores: 25}}},
	}
	owners := map[string]biz.PodOwnerMeta{
		"pod-old": {
			PodUID: "pod-old", Namespace: "prod", Name: "llm-old-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: rsOld,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Image: "registry.io/vllm:v0.6", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"pod-new": {
			PodUID: "pod-new", Namespace: "prod", Name: "llm-new-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: rsNew,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Image: "registry.io/vllm:v0.7@sha256:deadbeef", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, containers, owners, nil, resolver)
	det, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "dep-llm"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(dep-llm): %v", err)
	}
	if len(det.Groups) != 2 {
		t.Fatalf("expected 2 revision groups, got %+v", det.Groups)
	}
	// Newest revision sorts first and surfaces distinct image tags.
	if det.Groups[0].Name != "llm-new" || !det.Groups[0].Newest || det.Groups[0].ImageTag != "v0.7" {
		t.Fatalf("newest group = %+v, want llm-new newest=true tag=v0.7", det.Groups[0])
	}
	if det.Groups[1].Name != "llm-old" || det.Groups[1].Newest || det.Groups[1].ImageTag != "v0.6" {
		t.Fatalf("older group = %+v, want llm-old newest=false tag=v0.6", det.Groups[1])
	}
}

func TestPodHealthEdgeStatesMultiAbnormalPriorityAndLookupNotes(t *testing.T) {
	owners := map[string]biz.PodOwnerMeta{
		// Multiple abnormal containers: failed > error > unknown deterministically picks "failed-ctr".
		"pod-multi-abn": {
			PodUID: "pod-multi-abn", Namespace: "dev", Name: "multi-abn", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: false, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{Name: "unk-ctr", Kind: "regular", Status: biz.ContainerStatusUnknown},
				{Name: "err-ctr", Kind: "regular", Status: biz.ContainerStatusError},
				{Name: "failed-ctr", Kind: "regular", Status: biz.ContainerStatusFailed, RequestedGPU: true},
			},
		},
		"pod-nodelost": {
			PodUID: "pod-nodelost", Namespace: "dev", Name: "nodelost", NodeName: "n1", Phase: string(corev1.PodRunning),
			PodReason: "NodeLost", HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"pod-terminating": {
			PodUID: "pod-terminating", Namespace: "dev", Name: "terminating", NodeName: "n1", Phase: string(corev1.PodRunning),
			Deleting: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusTerminating, RequestedGPU: true}},
		},
		"pod-ray": {
			PodUID: "pod-ray", Namespace: "dev", Name: "ray-w-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true,
			Owner:      &biz.WorkloadOwnerRef{APIVersion: "ray.io/v1", Kind: "RayCluster", Name: "rc-1", UID: "rc-uid"},
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"pod-jobset": {
			PodUID: "pod-jobset", Namespace: "dev", Name: "js-w-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true,
			Owner:      &biz.WorkloadOwnerRef{APIVersion: "jobset.x-k8s.io/v1alpha2", Kind: "JobSet", Name: "js-1", UID: "js-uid"},
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"pod-rs-disabled": {
			PodUID: "pod-rs-disabled", Namespace: "dev", Name: "rs-0", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true,
			Owner:      &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-rs", UID: "rs-dis"},
			Containers: []biz.PodContainerSummary{{Name: "web", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}

	svc := newWGTestService(nil, nil, nil, owners, nil, nil)
	ctx := context.Background()
	reply, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListWorkloadGroups: %v", err)
	}
	byUID := map[string]*pb.WorkloadGroupSummary{}
	for _, it := range reply.Items {
		byUID[it.Owner.Uid] = it
	}
	if g := byUID["pod-multi-abn"]; g.Status != biz.ContainerStatusFailed || g.RepresentativeContainer != "failed-ctr" {
		t.Fatalf("multi-abnormal priority = (%s, %q), want (failed, failed-ctr)", g.Status, g.RepresentativeContainer)
	}
	if g := byUID["pod-nodelost"]; g.Status != biz.ContainerStatusUnknown {
		t.Fatalf("NodeLost status = %s, want unknown", g.Status)
	}
	if g := byUID["pod-terminating"]; g.Status != biz.ContainerStatusTerminating {
		t.Fatalf("Deleting status = %s, want terminating", g.Status)
	}
	if g := byUID["rc-uid"]; g.ResolutionNote != "ray_lookup_off" {
		t.Fatalf("RayCluster note = %q, want ray_lookup_off", g.ResolutionNote)
	}
	if g := byUID["js-uid"]; g.ResolutionNote != "jobset_lookup_off" {
		t.Fatalf("JobSet note = %q, want jobset_lookup_off", g.ResolutionNote)
	}
	if g := byUID["rs-dis"]; g.ResolutionNote != "lookup_disabled" {
		t.Fatalf("ReplicaSet with nil resolver note = %q, want lookup_disabled", g.ResolutionNote)
	}
}

func TestNamespaceAllocationsAndClusterCapacity(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}
	containers := []*biz.Container{
		{Name: "app", PodUID: "pod-prod", PodName: "prod-0", Namespace: "prod", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 16384, Usedcores: 40}}},
		{Name: "app", PodUID: "pod-dev", PodName: "dev-0", Namespace: "dev", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 8192, CoreAllocationUnknown: true}}},
	}
	owners := map[string]biz.PodOwnerMeta{
		"pod-prod": {PodUID: "pod-prod", Namespace: "prod", Name: "prod-0", NodeName: "n1", Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}}},
		"pod-prod-pending": {PodUID: "pod-prod-pending", Namespace: "prod", Name: "prod-pend", NodeName: "", Phase: string(corev1.PodPending), HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true}}},
		"pod-dev": {PodUID: "pod-dev", Namespace: "dev", Name: "dev-0", NodeName: "n1", Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}}},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, containers, owners, nil, nil)
	node := testNode("node-cap", proto.Bool(true))
	card := func(id string, hasCore bool) resourceview.Device {
		d := testCard(node, "NVIDIA", id, "GPU-"+id, "A100-80GB")
		d.Configured = proto.Bool(true)
		d.MemoryCapacityBytes = testMetric("80Gi", "bytes")
		if hasCore {
			d.ComputeCapacityShare = testMetric("1", "share")
		}
		return d
	}

	// Complete cluster capacity + cluster-wide namespace allocations (unaffected by namespace filter).
	svc.source = overviewSource{
		Nodes:          []resourceview.Node{node},
		Devices:        []resourceview.Device{card("a", true), card("b", true)},
		NodeCoverage:   &view.Coverage{Entity: "node", Complete: true},
		DeviceCoverage: &view.Coverage{Entity: "device", Complete: true},
	}
	reply, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Namespace: "prod"})
	if err != nil {
		t.Fatalf("ListWorkloadGroups: %v", err)
	}
	if reply.Total != 2 || len(reply.NamespaceAllocations) != 2 {
		t.Fatalf("total=%d ns=%+v, want total=2 and 2 cluster-wide namespace entries", reply.Total, reply.NamespaceAllocations)
	}
	if ns0 := reply.NamespaceAllocations[0]; ns0.Namespace != "prod" || ns0.MemoryMib != 16384 || !ns0.MemoryKnown || ns0.ComputeCores != 40 || !ns0.CoresKnown || ns0.Workloads != 2 {
		t.Fatalf("unexpected prod allocation: %+v", ns0)
	}
	if ns1 := reply.NamespaceAllocations[1]; ns1.Namespace != "dev" || ns1.MemoryMib != 8192 || !ns1.MemoryKnown || ns1.CoresKnown || ns1.Workloads != 1 {
		t.Fatalf("unexpected dev allocation: %+v", ns1)
	}
	if reply.ClusterCapacity == nil || reply.ClusterCapacity.GetMemoryMib() != 163840 || reply.ClusterCapacity.GetComputeCores() != 200 {
		t.Fatalf("cluster capacity = %+v, want 163840 MiB / 200 cores", reply.ClusterCapacity)
	}

	// Node-scoped list omits cluster-wide namespace_allocations and cluster_capacity.
	scoped, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{NodeUid: "n1-uid"})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(node_uid): %v", err)
	}
	if len(scoped.NamespaceAllocations) != 0 || scoped.ClusterCapacity != nil {
		t.Fatalf("node-scoped reply leaked cluster aggregates: ns=%+v cap=%+v", scoped.NamespaceAllocations, scoped.ClusterCapacity)
	}

	// Missing devcore on one configured card withholds compute capacity while preserving memory capacity.
	svc.source = overviewSource{
		Nodes:          []resourceview.Node{node},
		Devices:        []resourceview.Device{card("a", true), card("b", false)},
		NodeCoverage:   &view.Coverage{Entity: "node", Complete: true},
		DeviceCoverage: &view.Coverage{Entity: "device", Complete: true},
	}
	partial, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(partial): %v", err)
	}
	if partial.ClusterCapacity == nil || partial.ClusterCapacity.GetMemoryMib() != 163840 || partial.ClusterCapacity.ComputeCores != nil {
		t.Fatalf("partial capacity = %+v, want memory=163840 and compute=nil", partial.ClusterCapacity)
	}

	// Ambiguous multi-member physical board withholds cluster capacity rather than shrinking the denominator.
	dupA, dupB := card("a", true), card("a", true)
	dupA.Physical = resourceview.PhysicalAssociation{Domain: "board", BoardKey: "board-A", Priority: 1}
	dupB.Physical = resourceview.PhysicalAssociation{Domain: "board", BoardKey: "board-A", Priority: 0}
	dupB.Identity.Provider = "Other"
	svc.source = overviewSource{
		Nodes:          []resourceview.Node{node},
		Devices:        []resourceview.Device{dupA, dupB, card("b", true)},
		NodeCoverage:   &view.Coverage{Entity: "node", Complete: true},
		DeviceCoverage: &view.Coverage{Entity: "device", Complete: true},
	}
	ambiguous, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(ambiguous): %v", err)
	}
	if ambiguous.ClusterCapacity != nil {
		t.Fatalf("ambiguous multi-member board leaked shrunken capacity: %+v", ambiguous.ClusterCapacity)
	}

	// Mixing a known-core Pod and an unknown-core Pod under one controller still preserves the known compute lower bound.
	sts := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "mixed-sts", UID: "sts-mixed"}
	mixedContainers := []*biz.Container{
		{Name: "app", PodUID: "pod-k", PodName: "mixed-0", Namespace: "mix", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 4096, Usedcores: 40}}},
		{Name: "app", PodUID: "pod-u", PodName: "mixed-1", Namespace: "mix", NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Usedmem: 4096, CoreAllocationUnknown: true}}},
	}
	mixedOwners := map[string]biz.PodOwnerMeta{
		"pod-k": {PodUID: "pod-k", Namespace: "mix", Name: "mixed-0", NodeName: "n1", Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: sts,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}}},
		"pod-u": {PodUID: "pod-u", Namespace: "mix", Name: "mixed-1", NodeName: "n1", Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: sts,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}}},
	}
	mixedSvc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, mixedContainers, mixedOwners, nil, nil)
	mixedReply, err := mixedSvc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil || len(mixedReply.NamespaceAllocations) != 1 {
		t.Fatalf("mixedReply ns=%+v err=%v", mixedReply.GetNamespaceAllocations(), err)
	}
	if ns := mixedReply.NamespaceAllocations[0]; ns.Namespace != "mix" || ns.MemoryMib != 8192 || !ns.MemoryKnown || ns.ComputeCores != 40 || ns.CoresKnown || ns.Workloads != 1 {
		t.Fatalf("mixed controller namespace allocation = %+v, want mem=8192 memoryKnown=true cores=40 coresKnown=false workloads=1", ns)
	}
}

func TestWorkloadCardCoTenancyCountsDeduplicationAndCompleteness(t *testing.T) {
	dev0 := &biz.DeviceInfo{Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	dev1 := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	dev2 := &biz.DeviceInfo{Id: "GPU-2", AliasId: "GPU-2", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev0, dev1, dev2}}}

	targetDep := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "target-app", UID: "dep-target"}
	targetRS := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "target-app-rs", UID: "rs-target"}
	peerDep := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "peer-indexer", UID: "dep-peer"}
	peerRS := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "peer-indexer-rs", UID: "rs-peer"}
	zeroPeerSts := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "zero-mem-peer", UID: "sts-zero"}

	resolver := &wgStubOwnerResolver{
		parents: map[string]OwnerResolution{
			"rs-target": {Parent: targetDep, Revision: "1"},
			"rs-peer":   {Parent: peerDep, Revision: "1"},
		},
	}

	owners := map[string]biz.PodOwnerMeta{
		// Target holds 2 pods on GPU-0 (shared with multi-container peer), 1 pod on GPU-1 (sole), 1 pod on GPU-2 (0-MiB peer).
		"t-pod-0": {
			PodUID: "t-pod-0", Namespace: "ml", Name: "target-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: targetRS,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {
					{UUID: "GPU-0", Usedmem: 16384, Usedcores: 40, Vendor: biz.NvidiaGPUDevice},
					{UUID: "GPU-1", Usedmem: 16384, Usedcores: 40, Vendor: biz.NvidiaGPUDevice},
				},
			},
		},
		"t-pod-1": {
			PodUID: "t-pod-1", Namespace: "ml", Name: "target-1", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: targetRS,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {
					{UUID: "GPU-0", Usedmem: 8192, Usedcores: 20, Vendor: biz.NvidiaGPUDevice},
					{UUID: "GPU-2", Usedmem: 8192, Usedcores: 20, Vendor: biz.NvidiaGPUDevice},
				},
			},
		},
		// CPU-only companion pod attached to target on the same node n1 with AllocationUnconfirmed=true (like pod.go sets for non-GPU pods)
		// must NOT mark GPU-0/1/2 incomplete!
		"t-cpu-leader": {
			PodUID: "t-cpu-leader", Namespace: "ml", Name: "target-cpu-leader", NodeName: "n1", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: false, AllocationUnconfirmed: true, Owner: targetRS,
			Containers: []biz.PodContainerSummary{{Name: "leader", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: false}},
		},
		// External peer Deployment with 2 pods and 3 containers on GPU-0 -> must deduplicate to other_workload_count=1.
		"p-pod-0": {
			PodUID: "p-pod-0", Namespace: "search", Name: "peer-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: peerRS,
			Containers: []biz.PodContainerSummary{
				{Name: "c1", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "c2", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"c1": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
				"c2": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		"p-pod-1": {
			PodUID: "p-pod-1", Namespace: "search", Name: "peer-1", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: peerRS,
			Containers: []biz.PodContainerSummary{{Name: "c3", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"c3": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		// 0-MiB external peer on GPU-2 -> still counts as 1 external workload.
		"z-pod-0": {
			PodUID: "z-pod-0", Namespace: "ops", Name: "zero-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: zeroPeerSts,
			Containers: []biz.PodContainerSummary{{Name: "probe", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"probe": {{UUID: "GPU-2", Usedmem: 0, Usedcores: 5, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		// Unbound pending pod in cluster -> must NOT mark any card incomplete.
		"pend-pod": {
			PodUID: "pend-pod", Namespace: "ops", Name: "pend-0", NodeName: "", Phase: string(corev1.PodPending),
			HAMiAssigned: true, AllocationUnconfirmed: true,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true}},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev0, dev1, dev2}, nil, owners, nil, resolver)
	det, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "dep-target"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(dep-target): %v", err)
	}
	byID := map[string]*pb.WorkloadCardSummary{}
	for _, c := range det.Cards {
		byID[c.DeviceId] = c
	}
	if c := byID["GPU-0"]; c == nil || c.OtherWorkloadCount == nil || *c.OtherWorkloadCount != 1 || c.OtherWorkloadCountComplete == nil || !*c.OtherWorkloadCountComplete {
		t.Fatalf("GPU-0 co-tenancy = (%v, %v), want (1, true)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}
	if c := byID["GPU-1"]; c == nil || c.OtherWorkloadCount == nil || *c.OtherWorkloadCount != 0 || c.OtherWorkloadCountComplete == nil || !*c.OtherWorkloadCountComplete {
		t.Fatalf("GPU-1 co-tenancy = (%v, %v), want (0, true)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}
	if c := byID["GPU-2"]; c == nil || c.OtherWorkloadCount == nil || *c.OtherWorkloadCount != 1 || c.OtherWorkloadCountComplete == nil || !*c.OtherWorkloadCountComplete {
		t.Fatalf("GPU-2 0-MiB peer co-tenancy = (%v, %v), want (1, true)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}

	// Bound unconfirmed GPU pod on n1 (empty NodeUid, matched via NodeName) marks all n1 cards incomplete.
	owners["unconf-pod"] = biz.PodOwnerMeta{
		PodUID: "unconf-pod", Namespace: "other", Name: "unconf-0", NodeName: "n1", Phase: string(corev1.PodRunning),
		HasReady: true, PodReady: true, HAMiAssigned: true, AllocationUnconfirmed: true,
		Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
	}
	svcUnconf := newWGTestService(nodes, []*biz.DeviceInfo{dev0, dev1, dev2}, nil, owners, nil, resolver)
	detUnconf, err := svcUnconf.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "dep-target"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(unconfirmed): %v", err)
	}
	for _, c := range detUnconf.Cards {
		if c.OtherWorkloadCountComplete == nil || *c.OtherWorkloadCountComplete || c.CardMemoryComplete == nil || *c.CardMemoryComplete {
			t.Fatalf("card %s complete = (%v, cardMem=%v), want (false, false) with bound unconfirmed pod on n1",
				c.DeviceId, c.GetOtherWorkloadCountComplete(), c.GetCardMemoryComplete())
		}
	}
}

func TestWorkloadCardCoTenancyUnconfirmedAliasAndCatalogErr(t *testing.T) {
	dcu0 := &biz.DeviceInfo{Id: "DCU-0", AliasId: "HCU-serial-0", NodeName: "hygon-1", NodeUid: "h1-uid", Provider: "Hygon", Type: "DCU", Devmem: 32768}
	dcu1 := &biz.DeviceInfo{Id: "DCU-1", AliasId: "HCU-serial-1", NodeName: "hygon-1", NodeUid: "h1-uid", Provider: "Hygon", Type: "DCU", Devmem: 32768}
	nodes := []*biz.Node{{Name: "hygon-1", Uid: "h1-uid", Devices: []*biz.DeviceInfo{dcu0, dcu1}}}

	owners := map[string]biz.PodOwnerMeta{
		"pod-target": {
			PodUID: "pod-target", Namespace: "ml", Name: "dcu-app", NodeName: "hygon-1", ConfirmedNodeUID: "h1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {
					{UUID: "HCU-serial-0", Usedmem: 8192, Usedcores: 50, Vendor: "Hygon"},
					{UUID: "HCU-serial-1", Usedmem: 8192, Usedcores: 50, Vendor: "Hygon"},
				},
			},
		},
		// Bound pod with raw alias "HCU-serial-0" in UnconfirmedDevices -> must canonicalize to DCU-0 and only mark DCU-0 incomplete.
		"pod-alias-unconf": {
			PodUID: "pod-alias-unconf", Namespace: "other", Name: "other-dcu", NodeName: "hygon-1", ConfirmedNodeUID: "h1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true,
			UnconfirmedDevices: map[string]bool{"HCU-serial-0": true},
			Containers:         []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dcu0, dcu1}, nil, owners, nil, nil)
	det, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pod-target"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(pod-target): %v", err)
	}
	byID := map[string]*pb.WorkloadCardSummary{}
	for _, c := range det.Cards {
		byID[c.DeviceId] = c
	}
	if c := byID["DCU-0"]; c == nil || c.GetOtherWorkloadCount() != 0 || c.GetOtherWorkloadCountComplete() {
		t.Fatalf("DCU-0 = (%v, %v), want (0, false)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}
	if c := byID["DCU-1"]; c == nil || c.GetOtherWorkloadCount() != 0 || !c.GetOtherWorkloadCountComplete() {
		t.Fatalf("DCU-1 = (%v, %v), want (0, true)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}

	// ListAllDevices error marks every card incomplete.
	errNodeUC := biz.NewNodeUsecase(&wgTestNodeRepo{nodes: nodes, devicesErr: os.ErrInvalid}, log.DefaultLogger)
	podUC := biz.NewPodUseCase(&wgTestPodRepo{owners: map[string]biz.PodOwnerMeta{"pod-target": owners["pod-target"]}}, log.DefaultLogger)
	errSvc := NewWorkloadService(NewContainerService(errNodeUC, podUC), biz.NewSchedulingUsecase(&schedulingTestRepository{}), nil, nil)
	detErr, err := errSvc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pod-target"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(catalogErr): %v", err)
	}
	if len(detErr.Cards) == 0 {
		t.Fatalf("expected cards even when ListAllDevices fails")
	}
	for _, c := range detErr.Cards {
		if c.OtherWorkloadCountComplete == nil || *c.OtherWorkloadCountComplete {
			t.Fatalf("card %s complete = %v, want false when ListAllDevices errored", c.DeviceId, c.GetOtherWorkloadCountComplete())
		}
	}
}

func TestWorkloadCardCoTenancyNamespaceAwareResolutionNotes(t *testing.T) {
	dev0 := &biz.DeviceInfo{Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920}
	dev1 := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920}
	dev2 := &biz.DeviceInfo{Id: "GPU-2", AliasId: "GPU-2", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920}
	dev3 := &biz.DeviceInfo{Id: "GPU-3", AliasId: "GPU-3", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev0, dev1, dev2, dev3}}}

	rayOwner := &biz.WorkloadOwnerRef{APIVersion: "ray.io/v1", Kind: "RayCluster", Name: "rc-sole", UID: "rc-sole"}
	sameNSUnresolved := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "same-rs", UID: "rs-same"}
	extNSUnresolved1 := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "ext-rs-1", UID: "rs-ext-1"}
	extNSUnresolved2 := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "ext-rs-2", UID: "rs-ext-2"}
	extNSResolved := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "ext-sts", UID: "sts-ext"}

	owners := map[string]biz.PodOwnerMeta{
		// RayCluster (default Helm -> resolutionNote="ray_lookup_off") holding 4 cards:
		// GPU-0: sole holder -> must be (0, true)!
		// GPU-1: shares with same-namespace unresolved RS -> (0, false)
		// GPU-2: shares with 2 unresolved RSs in external namespace ns-ext -> (1, false) (provably >=1, never 0, never 2!)
		// GPU-3: shares with resolved StatefulSet in external namespace ns-clean -> (1, true)
		"ray-w": {
			PodUID: "ray-w", Namespace: "ns-a", Name: "rc-worker-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: rayOwner,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"worker": {
					{UUID: "GPU-0", Usedmem: 8192, Usedcores: 50, Vendor: biz.NvidiaGPUDevice},
					{UUID: "GPU-1", Usedmem: 8192, Usedcores: 50, Vendor: biz.NvidiaGPUDevice},
					{UUID: "GPU-2", Usedmem: 8192, Usedcores: 50, Vendor: biz.NvidiaGPUDevice},
					{UUID: "GPU-3", Usedmem: 8192, Usedcores: 50, Vendor: biz.NvidiaGPUDevice},
				},
			},
		},
		"same-ns-pod": {
			PodUID: "same-ns-pod", Namespace: "ns-a", Name: "same-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: sameNSUnresolved,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {{UUID: "GPU-1", Usedmem: 4096, Usedcores: 25, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		"ext-unres-1": {
			PodUID: "ext-unres-1", Namespace: "ns-ext", Name: "ext1-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: extNSUnresolved1,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {{UUID: "GPU-2", Usedmem: 4096, Usedcores: 25, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		"ext-unres-2": {
			PodUID: "ext-unres-2", Namespace: "ns-ext", Name: "ext2-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: extNSUnresolved2,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {{UUID: "GPU-2", Usedmem: 4096, Usedcores: 25, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		"ext-clean": {
			PodUID: "ext-clean", Namespace: "ns-clean", Name: "sts-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: extNSResolved,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {{UUID: "GPU-3", Usedmem: 4096, Usedcores: 25, Vendor: biz.NvidiaGPUDevice}},
			},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev0, dev1, dev2, dev3}, nil, owners, nil, nil)
	det, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "rc-sole"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(rc-sole): %v", err)
	}
	if det.Summary.ResolutionNote != "ray_lookup_off" {
		t.Fatalf("resolutionNote = %q, want ray_lookup_off", det.Summary.ResolutionNote)
	}
	byID := map[string]*pb.WorkloadCardSummary{}
	for _, c := range det.Cards {
		byID[c.DeviceId] = c
	}
	if c := byID["GPU-0"]; c.GetOtherWorkloadCount() != 0 || !c.GetOtherWorkloadCountComplete() {
		t.Fatalf("GPU-0 sole RayCluster = (%d, %v), want (0, true)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}
	if c := byID["GPU-1"]; c.GetOtherWorkloadCount() != 0 || c.GetOtherWorkloadCountComplete() {
		t.Fatalf("GPU-1 same-NS unresolved peer = (%d, %v), want (0, false)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}
	if c := byID["GPU-2"]; c.GetOtherWorkloadCount() != 1 || c.GetOtherWorkloadCountComplete() {
		t.Fatalf("GPU-2 cross-NS unresolved peers = (%d, %v), want (1, false)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}
	if c := byID["GPU-3"]; c.GetOtherWorkloadCount() != 1 || !c.GetOtherWorkloadCountComplete() {
		t.Fatalf("GPU-3 cross-NS resolved peer = (%d, %v), want (1, true)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}

	// Same-namespace resolved Deployment sharing a card with 2 default-Helm RayClusters
	// must report (count=1, complete=false): provably >=1 external workload without overcounting.
	dep := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "vllm", UID: "dep-vllm"}
	rs := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "vllm-rs", UID: "rs-vllm"}
	ray2 := &biz.WorkloadOwnerRef{APIVersion: "ray.io/v1", Kind: "RayCluster", Name: "rc-other", UID: "rc-other"}
	resolver := &wgStubOwnerResolver{parents: map[string]OwnerResolution{"rs-vllm": {Parent: dep, Revision: "1"}}}
	devN2 := &biz.DeviceInfo{Id: "GPU-N2", AliasId: "GPU-N2", NodeName: "n2", NodeUid: "n2-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920}
	multiNodes := []*biz.Node{
		{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev0}},
		{Name: "n2", Uid: "n2-uid", Devices: []*biz.DeviceInfo{devN2}},
	}
	sameNSOwners := map[string]biz.PodOwnerMeta{
		"dep-pod-n1": {
			PodUID: "dep-pod-n1", Namespace: "ns-a", Name: "vllm-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: rs,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-0", Usedmem: 8192, Usedcores: 50, Vendor: biz.NvidiaGPUDevice}}},
		},
		"dep-pod-n2": {
			PodUID: "dep-pod-n2", Namespace: "ns-a", Name: "vllm-1", NodeName: "n2", ConfirmedNodeUID: "n2-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: rs,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-N2", Usedmem: 8192, Usedcores: 50, Vendor: biz.NvidiaGPUDevice}}},
		},
		"ray-a": {
			PodUID: "ray-a", Namespace: "ns-a", Name: "rc-sole-w", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: rayOwner,
			Containers:           []biz.PodContainerSummary{{Name: "w", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"w": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 25, Vendor: biz.NvidiaGPUDevice}}},
		},
		"ray-b": {
			PodUID: "ray-b", Namespace: "ns-a", Name: "rc-other-w", NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: ray2,
			Containers:           []biz.PodContainerSummary{{Name: "w", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"w": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 25, Vendor: biz.NvidiaGPUDevice}}},
		},
		"peer-n2": {
			PodUID: "peer-n2", Namespace: "ns-clean", Name: "sts-n2", NodeName: "n2", ConfirmedNodeUID: "n2-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: extNSResolved,
			Containers:           []biz.PodContainerSummary{{Name: "w", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"w": {{UUID: "GPU-N2", Usedmem: 4096, Usedcores: 25, Vendor: biz.NvidiaGPUDevice}}},
		},
	}
	depSvc := newWGTestService(multiNodes, []*biz.DeviceInfo{dev0, devN2}, nil, sameNSOwners, nil, resolver)
	// Query with NodeUid="n1-uid" (as peer-card navigation does) and verify cards on BOTH n1 and n2 stay accurate.
	depDet, err := depSvc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "dep-vllm", DeviceId: "GPU-0", NodeUid: "n1-uid"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(dep-vllm): %v", err)
	}
	depCards := map[string]*pb.WorkloadCardSummary{}
	for _, c := range depDet.Cards {
		depCards[c.DeviceId] = c
	}
	if c := depCards["GPU-0"]; c == nil || c.GetOtherWorkloadCount() != 1 || c.GetOtherWorkloadCountComplete() {
		t.Fatalf("GPU-0 Deployment + 2 same-NS RayClusters = (%d, %v), want (1, false)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}
	if c := depCards["GPU-N2"]; c == nil || c.GetOtherWorkloadCount() != 1 || !c.GetOtherWorkloadCountComplete() {
		t.Fatalf("GPU-N2 second-node card under nodeUid query = (%d, %v), want (1, true)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}
}

func TestRunningPodsWithRestartsSortAheadOfZeroRestartPods(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}
	sts := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "serve", UID: "sts-serve"}

	makePod := func(uid, name string, sidecarRestarts int32) biz.PodOwnerMeta {
		return biz.PodOwnerMeta{
			PodUID: uid, Namespace: "ml", Name: name, NodeName: "n1", ConfirmedNodeUID: "n1-uid", Phase: string(corev1.PodRunning),
			HasReady: true, PodReady: true, HAMiAssigned: true, Owner: sts,
			Containers: []biz.PodContainerSummary{
				{Name: "vllm", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "envoy", Kind: "sidecar", Status: biz.ContainerStatusSuccess, StatusDetail: &biz.ContainerStatusDetail{
					ContainerState: "Running", RestartCount: sidecarRestarts,
				}},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"vllm": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		}
	}
	owners := map[string]biz.PodOwnerMeta{
		"p0": makePod("p0", "serve-0", 0),
		"p1": makePod("p1", "serve-1", 0),
		"p2": makePod("p2", "serve-2", 0),
		"p3": makePod("p3", "serve-3", 0),
		"p4": makePod("p4", "serve-4", 2),
		"p5": makePod("p5", "serve-5", 5),
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, nil, owners, nil, nil)
	det, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "sts-serve"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(sts-serve): %v", err)
	}
	gotNames := make([]string, 0, len(det.Pods))
	for _, p := range det.Pods {
		gotNames = append(gotNames, p.Name)
	}
	wantNames := []string{"serve-5", "serve-4", "serve-0", "serve-1", "serve-2", "serve-3"}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("pod order = %v, want %v (restarted pods first so GROUP_POD_LIMIT=4 never hides them)", gotNames, wantNames)
	}
	if !slices.Equal(det.Groups[0].PodUids[:2], []string{"p5", "p4"}) {
		t.Fatalf("group podUids head = %v, want [p5 p4]", det.Groups[0].PodUids[:2])
	}
}

type rayLookupToggleResolver struct {
	rayEnabled bool
	parent     *biz.WorkloadOwnerRef
}

func (r rayLookupToggleResolver) Supports(ref biz.WorkloadOwnerRef) bool {
	return ref.Kind == "Job" || (r.rayEnabled && ref.Kind == "RayCluster")
}

func (r rayLookupToggleResolver) ResolveParent(_ context.Context, _ string, _ biz.WorkloadOwnerRef) OwnerResolution {
	return OwnerResolution{Parent: r.parent}
}

func (r rayLookupToggleResolver) LookupRedirect(_ string) (biz.WorkloadOwnerRef, bool) {
	return biz.WorkloadOwnerRef{}, false
}

func TestRayJobCannotBeExternalToItself(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}
	rayJob := &biz.WorkloadOwnerRef{APIVersion: "ray.io/v1", Kind: "RayJob", Name: "job", UID: "root"}
	submitJob := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "submitter", UID: "submitter"}
	cluster := &biz.WorkloadOwnerRef{APIVersion: "ray.io/v1", Kind: "RayCluster", Name: "cluster", UID: "cluster"}
	makePod := func(uid string, owner *biz.WorkloadOwnerRef) biz.PodOwnerMeta {
		return biz.PodOwnerMeta{
			PodUID: uid, Namespace: "ml", Name: uid, NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: owner,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		}
	}
	owners := map[string]biz.PodOwnerMeta{
		"sub":    makePod("sub", submitJob),
		"worker": makePod("worker", cluster),
	}

	var counts [2]int32
	for idx, lookup := range []bool{true, false} {
		svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, nil, owners, nil, rayLookupToggleResolver{rayEnabled: lookup, parent: rayJob})
		got, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "root"})
		if err != nil || len(got.GetCards()) != 1 {
			t.Fatalf("GetWorkloadGroup(rayLookup=%t): err=%v got=%+v", lookup, err, got)
		}
		counts[idx] = got.Cards[0].GetOtherWorkloadCount()
		if got.Cards[0].CardMemoryComplete == nil || !got.Cards[0].GetCardMemoryComplete() {
			t.Fatalf("rayLookup=%t expected card_memory_complete=true with confirmed allocations, got %+v", lookup, got.Cards[0])
		}
		if lookup && !got.Cards[0].GetOtherWorkloadCountComplete() {
			t.Fatalf("rayLookup=true expected complete=true, got %+v", got.Cards[0])
		}
		if !lookup && got.Cards[0].GetOtherWorkloadCountComplete() {
			t.Fatalf("rayLookup=false expected complete=false, got %+v", got.Cards[0])
		}
	}
	if counts[0] != 0 || counts[1] != 0 {
		t.Fatalf("expected external workload count 0 for both rayLookup=true (%d) and rayLookup=false (%d)", counts[0], counts[1])
	}
}

func TestUnconfirmedNamespaceAllocationMarksIncomplete(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}
	owners := map[string]biz.PodOwnerMeta{
		"confirmed": {
			PodUID: "confirmed", Namespace: "ml", Name: "confirmed", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		"unconfirmed": {
			PodUID: "unconfirmed", Namespace: "ml", Name: "unconfirmed", NodeName: "n1",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, AllocationUnconfirmed: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"unconfirmed-only": {
			PodUID: "unconfirmed-only", Namespace: "unc", Name: "unconfirmed-only", NodeName: "n1",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, AllocationUnconfirmed: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"unconfirmed-device": {
			PodUID: "unconfirmed-device", Namespace: "unc-dev", Name: "unconfirmed-device", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			UnconfirmedDevices: map[string]bool{"GPU-0": true},
			Containers:         []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"cpu-only": {
			PodUID: "cpu-only", Namespace: "cpu", Name: "cpu-only", NodeName: "n1",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: false, AllocationUnconfirmed: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: false}},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, nil, owners, nil, nil)
	reply, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil {
		t.Fatalf("ListWorkloadGroups: %v", err)
	}
	if len(reply.NamespaceAllocations) != 3 {
		t.Fatalf("expected 3 namespaces (ml, unc, unc-dev; excluding cpu-only), got %+v", reply.NamespaceAllocations)
	}
	byNS := map[string]*pb.WorkloadNamespaceAllocation{}
	for _, ns := range reply.NamespaceAllocations {
		byNS[ns.Namespace] = ns
	}
	ml := byNS["ml"]
	if ml == nil || ml.MemoryMib != 4096 || ml.Workloads != 2 || ml.MemoryKnown || ml.CoresKnown {
		t.Fatalf("ml allocation = %+v, want mem=4096 workloads=2 memoryKnown=false coresKnown=false", ml)
	}
	unc := byNS["unc"]
	if unc == nil || unc.MemoryMib != 0 || unc.Workloads != 1 || unc.MemoryKnown || unc.CoresKnown {
		t.Fatalf("unc allocation = %+v, want mem=0 workloads=1 memoryKnown=false coresKnown=false", unc)
	}
	uncDev := byNS["unc-dev"]
	if uncDev == nil || uncDev.MemoryMib != 0 || uncDev.Workloads != 1 || uncDev.MemoryKnown || uncDev.CoresKnown {
		t.Fatalf("unc-dev allocation = %+v, want mem=0 workloads=1 memoryKnown=false coresKnown=false", uncDev)
	}
}

func TestRunningWorkloadGroupSurfacesUnreadyStatusDetail(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}

	rayCluster := &biz.WorkloadOwnerRef{APIVersion: "ray.io/v1", Kind: "RayCluster", Name: "ray-private-train", UID: "ray-unready"}
	healthySts := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "healthy-sts", UID: "sts-healthy"}

	owners := map[string]biz.PodOwnerMeta{
		"ray-head": {
			PodUID: "ray-head", Namespace: "ml", Name: "ray-private-train-head", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: false, PodReadyStatus: "False",
			PodReadyReason: "ContainersNotReady", HAMiAssigned: true, Owner: rayCluster,
			Containers: []biz.PodContainerSummary{{Name: "ray-head", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"ray-head": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		"healthy-0": {
			PodUID: "healthy-0", Namespace: "ml", Name: "healthy-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, PodReadyStatus: "True", HAMiAssigned: true, Owner: healthySts,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		"healthy-1": {
			PodUID: "healthy-1", Namespace: "ml", Name: "healthy-1", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, PodReadyStatus: "True", HAMiAssigned: true, Owner: healthySts,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, nil, owners, nil, nil)

	// 1. Running group with 0/1 Ready (PodReady=False) keeps status="success" and surfaces StatusDetail.
	det, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "ray-unready"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(ray-unready): %v", err)
	}
	if det.Summary.Status != biz.ContainerStatusSuccess || det.Summary.ReadyPods != 0 || det.Summary.Pods != 1 {
		t.Fatalf("unready running summary = (%s, %d/%d), want (success, 0/1)", det.Summary.Status, det.Summary.ReadyPods, det.Summary.Pods)
	}
	if det.Summary.StatusDetail == nil || det.Summary.StatusDetail.PodReady != "False" {
		t.Fatalf("unready running StatusDetail = %+v, want PodReady=False", det.Summary.StatusDetail)
	}

	list, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListWorkloadGroups: %v", err)
	}
	byUID := map[string]*pb.WorkloadGroupSummary{}
	for _, item := range list.Items {
		byUID[item.Owner.Uid] = item
	}
	if g := byUID["ray-unready"]; g == nil || g.Status != biz.ContainerStatusSuccess || g.ReadyPods != 0 || g.StatusDetail == nil || g.StatusDetail.PodReady != "False" {
		t.Fatalf("list ray-unready = %+v, want success / 0 ready / PodReady=False", g)
	}

	// 2. All-ready running group leaves StatusDetail nil.
	if g := byUID["sts-healthy"]; g == nil || g.Status != biz.ContainerStatusSuccess || g.ReadyPods != 2 || g.StatusDetail != nil {
		t.Fatalf("healthy running group = %+v, want success / 2 ready / StatusDetail=nil", g)
	}

	// 3. Mixed Closed + Running(!Ready) group surfaces StatusDetail (preferring non-nil detail deterministically).
	closedPod := &podBuildResult{
		summary: &pb.WorkloadPodSummary{
			PodUid: "closed-0", Namespace: "ml", Name: "closed-0",
			Status: biz.ContainerStatusClosed, Ready: false,
		},
	}
	noDetailUnready := &podBuildResult{
		summary: &pb.WorkloadPodSummary{
			PodUid: "unready-nodetail", Namespace: "ml", Name: "a-unready",
			Status: biz.ContainerStatusSuccess, Ready: false,
		},
	}
	unknownReady := &podBuildResult{
		summary: &pb.WorkloadPodSummary{
			PodUid: "unready-unknown", Namespace: "ml", Name: "b-unready",
			Status: biz.ContainerStatusSuccess, Ready: false,
			StatusDetail: &pb.ContainerStatusDetail{PodPhase: "Running", PodReady: "Unknown"},
		},
	}
	status, explain := evaluateGroupStatus([]*podBuildResult{closedPod, noDetailUnready, unknownReady})
	if status != biz.ContainerStatusSuccess || explain != unknownReady {
		t.Fatalf("mixed closed+unready = (%s, %v), want (success, %s)", status, explain, unknownReady.summary.PodUid)
	}
	if explain.summary.StatusDetail.GetPodReady() != "Unknown" {
		t.Fatalf("mixed closed+unready PodReady = %q, want Unknown", explain.summary.StatusDetail.GetPodReady())
	}
}

func TestWorkloadGroupSummaryPopulatesSchedulingOnlyWhenExplainPending(t *testing.T) {
	dev := &biz.DeviceInfo{Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}

	partialSts := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "partial-sts", UID: "sts-partial"}
	degradedSts := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "degraded-sts", UID: "sts-degraded"}

	schedPods := []*biz.SchedulingPod{
		{
			UID: "pod-pure-pend", Name: "pure-pend", Namespace: "ml",
			Stage: "waiting", ReasonCodes: []string{"CardInsufficientMemory"},
			Requests: []biz.SchedulingContainerRequest{{
				Container: "trainer", ContainerKind: "regular",
				Resources: []biz.SchedulingResource{{Name: "nvidia.com/gpu", Value: "1", Kind: "count"}},
			}},
		},
		{
			UID: "pod-part-pend", Name: "partial-1", Namespace: "ml",
			Stage: "waiting", ReasonCodes: []string{"NodeAffinityMismatch"},
			Requests: []biz.SchedulingContainerRequest{{
				Container: "worker", ContainerKind: "regular",
				Resources: []biz.SchedulingResource{{Name: "nvidia.com/gpu", Value: "1", Kind: "count"}},
			}},
		},
		{
			UID: "pod-deg-pend", Name: "degraded-1", Namespace: "ml",
			Stage: "waiting", ReasonCodes: []string{"CardInsufficientCore"},
			Requests: []biz.SchedulingContainerRequest{{
				Container: "worker", ContainerKind: "regular",
				Resources: []biz.SchedulingResource{{Name: "nvidia.com/gpu", Value: "1", Kind: "count"}},
			}},
		},
	}

	owners := map[string]biz.PodOwnerMeta{
		"pod-pure-pend": {
			PodUID: "pod-pure-pend", Namespace: "ml", Name: "pure-pend", NodeName: "",
			Phase: string(corev1.PodPending), HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "trainer", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true}},
		},
		"pod-part-ok": {
			PodUID: "pod-part-ok", Namespace: "ml", Name: "partial-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: partialSts,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"worker": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		"pod-part-pend": {
			PodUID: "pod-part-pend", Namespace: "ml", Name: "partial-1", NodeName: "",
			Phase: string(corev1.PodPending), HAMiAssigned: true, Owner: partialSts,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true}},
		},
		"pod-deg-ok": {
			PodUID: "pod-deg-ok", Namespace: "ml", Name: "degraded-ok", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: degradedSts,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"worker": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		"pod-deg-err": {
			PodUID: "pod-deg-err", Namespace: "ml", Name: "degraded-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: false, HAMiAssigned: true, Owner: degradedSts,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusError, RequestedGPU: true}},
		},
		"pod-deg-pend": {
			PodUID: "pod-deg-pend", Namespace: "ml", Name: "degraded-1", NodeName: "",
			Phase: string(corev1.PodPending), HAMiAssigned: true, Owner: degradedSts,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true}},
		},
		"pod-bound-wait": {
			PodUID: "pod-bound-wait", Namespace: "ml", Name: "bound-wait", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodPending), HasReady: true, PodReady: false, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true}},
		},
		"pod-unready": {
			PodUID: "pod-unready", Namespace: "ml", Name: "unready", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: false, PodReadyStatus: "False", HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"worker": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}},
			},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, nil, owners, schedPods, nil)
	list, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListWorkloadGroups: %v", err)
	}
	byUID := map[string]*pb.WorkloadGroupSummary{}
	for _, it := range list.Items {
		byUID[it.Owner.Uid] = it
	}

	if g := byUID["pod-pure-pend"]; g == nil || g.Status != "pending" || g.Scheduling == nil || g.Scheduling.Uid != "pod-pure-pend" || len(g.Scheduling.ReasonCodes) != 1 || g.Scheduling.ReasonCodes[0] != "CardInsufficientMemory" {
		t.Fatalf("pending group summary = %+v, want Scheduling populated from pod-pure-pend", g)
	}
	if g := byUID["sts-partial"]; g == nil || g.Status != "partial" || g.Scheduling == nil || g.Scheduling.Uid != "pod-part-pend" || len(g.Scheduling.ReasonCodes) != 1 || g.Scheduling.ReasonCodes[0] != "NodeAffinityMismatch" {
		t.Fatalf("partial group summary = %+v, want Scheduling populated from pod-part-pend", g)
	}
	if g := byUID["sts-degraded"]; g == nil || g.Status != "degraded" || g.RepresentativePodUid != "pod-deg-err" || g.Scheduling == nil || g.Scheduling.Uid != "pod-deg-pend" {
		t.Fatalf("degraded group with pending member summary = %+v, want RepresentativePodUid=pod-deg-err and Scheduling=pod-deg-pend", g)
	}
	if g := byUID["pod-bound-wait"]; g == nil || g.Status != "waiting" || g.Scheduling != nil {
		t.Fatalf("bound waiting group summary = %+v, want Scheduling=nil", g)
	}
	if g := byUID["pod-unready"]; g == nil || g.Status != "success" || g.Scheduling != nil {
		t.Fatalf("unready running group summary = %+v, want Scheduling=nil", g)
	}

	// Filtering status=pending must surface degraded mixed groups with PendingPods > 0
	// while keeping status_counts mutually exclusive (all == sum(buckets), no double counting).
	sum := list.StatusCounts["abnormal"] + list.StatusCounts["pending"] + list.StatusCounts["waiting"] + list.StatusCounts["success"] + list.StatusCounts["closed"]
	if sum != list.StatusCounts["all"] {
		t.Fatalf("status_counts partition broken: %+v", list.StatusCounts)
	}
	pendingList, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Status: "pending", Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(status=pending): %v", err)
	}
	pendingUIDs := map[string]bool{}
	for _, it := range pendingList.Items {
		pendingUIDs[it.Owner.Uid] = true
	}
	for _, want := range []string{"pod-pure-pend", "sts-partial", "sts-degraded"} {
		if !pendingUIDs[want] {
			t.Fatalf("status=pending missing %s; got %+v", want, pendingUIDs)
		}
	}
	if pendingUIDs["pod-bound-wait"] || pendingUIDs["pod-unready"] {
		t.Fatalf("status=pending included non-pending group: %+v", pendingUIDs)
	}
	if list.PendingMatchingGroups != pendingList.Total {
		t.Fatalf("PendingMatchingGroups = %d, want status=pending total %d", list.PendingMatchingGroups, pendingList.Total)
	}
	// Narrowed solely to sts-degraded: exclusive status_counts has abnormal=1 pending=0,
	// while PendingMatchingGroups=1 matches the status=pending filter total.
	degOnly, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Keyword: "degraded-sts", Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(keyword=degraded-sts): %v", err)
	}
	if degOnly.StatusCounts["all"] != 1 || degOnly.StatusCounts["abnormal"] != 1 || degOnly.StatusCounts["pending"] != 0 || degOnly.PendingMatchingGroups != 1 {
		t.Fatalf("degraded-sts counts = %+v pendingMatching=%d, want all=1 abnormal=1 pending=0 pendingMatching=1", degOnly.StatusCounts, degOnly.PendingMatchingGroups)
	}

	detPart, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "sts-partial"})
	if err != nil || detPart.Summary.Scheduling == nil || detPart.Summary.Scheduling.Uid != "pod-part-pend" {
		t.Fatalf("GetWorkloadGroup(sts-partial) Scheduling = %+v, err=%v", detPart.GetSummary().GetScheduling(), err)
	}
}

func TestBoundBindPhaseFailedPreservesAllocationAndSurfacesSchedulingDiagnosis(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid"}}
	devices := []*biz.DeviceInfo{{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Count: 10}}
	containers := []*biz.Container{{
		Name: "worker", PodName: "numa-fail-pod", PodUID: "pod-bind-fail", Namespace: "ml",
		NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusWaiting, CreateTime: now,
		ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Type: "NVIDIA-A100", Vendor: biz.NvidiaGPUDevice, Usedmem: 8192, Usedcores: 20}},
	}}
	owners := map[string]biz.PodOwnerMeta{
		"pod-bind-fail": {
			PodUID: "pod-bind-fail", Namespace: "ml", Name: "numa-fail-pod", NodeName: "n1",
			Phase: string(corev1.PodPending), CreatedAt: now, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusWaiting}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"worker": {{UUID: "GPU-1", Type: "NVIDIA-A100", Vendor: biz.NvidiaGPUDevice, Usedmem: 8192, Usedcores: 20}},
			},
		},
	}
	schedPods := []*biz.SchedulingPod{{
		UID: "pod-bind-fail", Name: "numa-fail-pod", Namespace: "ml", NodeName: "n1",
		Stage: "bound", BindPhase: "failed", CreatedAt: now,
		Requests: []biz.SchedulingContainerRequest{{
			Container: "worker", ContainerKind: "regular", Status: biz.ContainerStatusWaiting,
			Resources: []biz.SchedulingResource{{Name: "nvidia.com/gpu", Value: "1", Kind: "count"}},
		}},
	}}
	svc := newWGTestService(nodes, devices, containers, owners, schedPods, nil)

	// Container list keeps exact allocation accounting while attaching Scheduling to the existing row.
	wlist, err := svc.ListWorkloads(context.Background(), &pb.ListWorkloadsRequest{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListWorkloads: %v", err)
	}
	if len(wlist.Items) != 1 || wlist.Items[0].AllocatedDevices != 1 || wlist.Items[0].Scheduling == nil || wlist.Items[0].Scheduling.BindPhase != "failed" {
		t.Fatalf("ListWorkloads items = %+v, want 1 allocated row with Scheduling(bindPhase=failed)", wlist.Items)
	}

	// Group summary & member Pod expose Scheduling for drawer launch without losing allocations.
	glist, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListWorkloadGroups: %v", err)
	}
	if len(glist.Items) != 1 || glist.Items[0].Scheduling == nil || glist.Items[0].Scheduling.BindPhase != "failed" {
		t.Fatalf("ListWorkloadGroups items = %+v, want Scheduling(bindPhase=failed) preserved on group", glist.Items)
	}
	if glist.Items[0].Allocated == nil || glist.Items[0].Allocated.CardCount != 1 {
		t.Fatalf("group allocation accounting disturbed: %+v", glist.Items[0].Allocated)
	}

	// Custom resource names with discovery disabled leave scheduling.Requests empty,
	// yet the bound allocated row, group summary, and member MUST still expose Scheduling.
	customSched := []*biz.SchedulingPod{{
		UID: "pod-bind-fail", Name: "numa-fail-pod", Namespace: "ml", NodeName: "n1",
		Stage: "bound", BindPhase: "failed", CreatedAt: now,
		AllocatedContainers: []string{"worker"},
	}}
	svcCustom := newWGTestService(nodes, devices, containers, owners, customSched, nil)
	cwlist, err := svcCustom.ListWorkloads(context.Background(), &pb.ListWorkloadsRequest{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("custom ListWorkloads: %v", err)
	}
	if len(cwlist.Items) != 1 || cwlist.Items[0].AllocatedDevices != 1 || cwlist.Items[0].Scheduling == nil || cwlist.Items[0].Scheduling.BindPhase != "failed" {
		t.Fatalf("custom resource ListWorkloads = %+v, want Scheduling attached despite empty Requests", cwlist.Items)
	}
	cglist, err := svcCustom.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("custom ListWorkloadGroups: %v", err)
	}
	if len(cglist.Items) != 1 || cglist.Items[0].Scheduling == nil || cglist.Items[0].Scheduling.BindPhase != "failed" {
		t.Fatalf("custom resource ListWorkloadGroups = %+v, want group Scheduling(bindPhase=failed)", cglist.Items)
	}

	// Mixed ReplicaSet: 1 abnormal bound Pod (bind-phase=failed) + 1 unbound pending sibling.
	// The group's "[1 pending]" summary trigger MUST point to the pending sibling, never the bound failed Pod,
	// while the bound failed Pod keeps its own Scheduling diagnosis in WorkloadGroup detail members.
	rsOwner := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs-mixed", UID: "rs-mixed-uid"}
	mixedContainers := []*biz.Container{{
		Name: "worker", PodName: "rs-mixed-bound", PodUID: "worker-uid", Namespace: "ml",
		NodeName: "n1", NodeUID: "n1-uid", Status: biz.ContainerStatusError, CreateTime: now,
		ContainerDevices: biz.ContainerDevices{{UUID: "GPU-1", Type: "NVIDIA-A100", Vendor: biz.NvidiaGPUDevice, Usedmem: 8192, Usedcores: 20}},
	}}
	mixedOwners := map[string]biz.PodOwnerMeta{
		"worker-uid": {
			PodUID: "worker-uid", Namespace: "ml", Name: "rs-mixed-bound", NodeName: "n1",
			Phase: string(corev1.PodPending), CreatedAt: now, HAMiAssigned: true, Owner: rsOwner,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusError}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"worker": {{UUID: "GPU-1", Type: "NVIDIA-A100", Vendor: biz.NvidiaGPUDevice, Usedmem: 8192, Usedcores: 20}},
			},
		},
		"not-scheduled-uid": {
			PodUID: "not-scheduled-uid", Namespace: "ml", Name: "rs-mixed-pend",
			Phase: string(corev1.PodPending), CreatedAt: now.Add(time.Second), Owner: rsOwner,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: workloadStatusPending, RequestedGPU: true}},
		},
	}
	mixedSched := []*biz.SchedulingPod{
		{
			UID: "worker-uid", Name: "rs-mixed-bound", Namespace: "ml", NodeName: "n1",
			Stage: "bound", BindPhase: "failed", CreatedAt: now, AllocatedContainers: []string{"worker"},
		},
		{
			UID: "not-scheduled-uid", Name: "rs-mixed-pend", Namespace: "ml",
			Stage: "waiting", ReasonCodes: []string{"InsufficientCPU"}, ReasonSource: "kubernetes", CreatedAt: now.Add(time.Second),
			Requests: []biz.SchedulingContainerRequest{{
				Container: "worker", ContainerKind: "regular", Status: workloadStatusPending,
				Resources: []biz.SchedulingResource{{Name: "nvidia.com/gpu", Value: "1", Kind: "count"}},
			}},
		},
	}
	svcMixed := newWGTestService(nodes, devices, mixedContainers, mixedOwners, mixedSched, nil)
	mglist, err := svcMixed.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("mixed ListWorkloadGroups: %v", err)
	}
	if len(mglist.Items) != 1 || mglist.Items[0].PendingPods != 1 {
		t.Fatalf("mixed ListWorkloadGroups = %+v, want 1 group with pendingPods=1", mglist.Items)
	}
	if mglist.Items[0].Scheduling == nil || mglist.Items[0].Scheduling.Uid != "not-scheduled-uid" || mglist.Items[0].Scheduling.Stage != "waiting" {
		t.Fatalf("mixed group pending trigger pointed to wrong Pod: %+v, want not-scheduled-uid/waiting", mglist.Items[0].Scheduling)
	}
	mdetail, err := svcMixed.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "rs-mixed-uid"})
	if err != nil {
		t.Fatalf("mixed GetWorkloadGroup: %v", err)
	}
	foundBoundFail, foundPending := false, false
	for _, p := range mdetail.Pods {
		if p.PodUid == "worker-uid" && p.Scheduling != nil && p.Scheduling.BindPhase == "failed" {
			foundBoundFail = true
		}
		if p.PodUid == "not-scheduled-uid" && p.Scheduling != nil && p.Scheduling.Stage == "waiting" {
			foundPending = true
		}
	}
	if !foundBoundFail || !foundPending {
		t.Fatalf("mixed GetWorkloadGroup member scheduling missing: boundFail=%v pending=%v pods=%+v", foundBoundFail, foundPending, mdetail.Pods)
	}
}

func TestAscendVir03ExactComputeSumAvoidsPrematureRounding(t *testing.T) {
	catalog := &devicecatalog.Snapshot{
		State: devicecatalog.StateLoaded,
		Ascend: map[string]devicecatalog.AscendModel{
			"Ascend910B2": {
				CommonWord:        "Ascend910B2",
				ChipName:          "910B2",
				MemoryAllocatable: 65536,
				MemoryCapacity:    65536,
				AICore:            24,
				Templates: []devicecatalog.AscendTemplate{
					{Name: "vir03_1c_8g", Memory: 8192, AICore: 3, AICPU: 1},
				},
			},
		},
	}
	interpreted := ascend.Interpret(catalog, ascend.Facts{
		CommonWord: "Ascend910B2",
		Memory:     8192,
		Template:   "vir03_1c_8g",
		Mode:       ascend.ModeTemplate,
	}, ascend.PolicyUnknown)
	if !interpreted.Known || interpreted.Cores != 13 || interpreted.CoresRat == nil || interpreted.CoresRat.Cmp(big.NewRat(25, 2)) != 0 {
		t.Fatalf("ascend.Interpret(vir03_1c_8g) = %+v, want cores=13 coresRat=25/2 known=true", interpreted)
	}

	dev0 := &biz.DeviceInfo{
		Id: "NPU-0", AliasId: "NPU-0", NodeName: "npu-n1", NodeUid: "npu-n1-uid",
		Provider: biz.AscendGPUDevice, Type: "Ascend910B2", Devmem: 65536, Mode: "template",
	}
	dev1 := &biz.DeviceInfo{
		Id: "NPU-1", AliasId: "NPU-1", NodeName: "npu-n1", NodeUid: "npu-n1-uid",
		Provider: biz.AscendGPUDevice, Type: "Ascend910B2", Devmem: 65536, Mode: "template",
	}
	nodes := []*biz.Node{{Name: "npu-n1", Uid: "npu-n1-uid", Devices: []*biz.DeviceInfo{dev0, dev1}}}

	vir03Device := func(uuid string) biz.ContainerDevice {
		return biz.ContainerDevice{
			UUID:         uuid,
			Type:         "Ascend910B2",
			Vendor:       biz.AscendGPUDevice,
			Shape:        interpreted.Shape,
			Template:     interpreted.Template,
			Usedmem:      8192,
			Usedcores:    interpreted.Cores,
			UsedCoresRat: interpreted.CoresRat,
		}
	}

	stsSamePod := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "ascend-same-pod", UID: "sts-ascend-same"}
	stsTwoPods := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "ascend-two-pods", UID: "sts-ascend-two"}
	stsMixedUnknown := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "ascend-mixed-unk", UID: "sts-ascend-unk"}

	owners := map[string]biz.PodOwnerMeta{
		// Case 1: Two vir03_1c_8g containers in the same Pod on NPU-0 -> container cores stay 13, pod/group/scoped/namespace equal 25.
		"pod-vir03-same": {
			PodUID: "pod-vir03-same", Namespace: "ascend-single", Name: "same-pod-0", NodeName: "npu-n1", ConfirmedNodeUID: "npu-n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: stsSamePod,
			Containers: []biz.PodContainerSummary{
				{Name: "c1", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "c2", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"c1": {vir03Device("NPU-0")},
				"c2": {vir03Device("NPU-0")},
			},
		},
		// Case 2: Two separate Pods in the same workload group on NPU-0 -> each pod=13, group/scoped/namespace=25.
		"pod-vir03-a": {
			PodUID: "pod-vir03-a", Namespace: "ascend-multi", Name: "two-pods-0", NodeName: "npu-n1", ConfirmedNodeUID: "npu-n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: stsTwoPods,
			Containers: []biz.PodContainerSummary{
				{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"worker": {vir03Device("NPU-0")},
			},
		},
		"pod-vir03-b": {
			PodUID: "pod-vir03-b", Namespace: "ascend-multi", Name: "two-pods-1", NodeName: "npu-n1", ConfirmedNodeUID: "npu-n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: stsTwoPods,
			Containers: []biz.PodContainerSummary{
				{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"worker": {vir03Device("NPU-0")},
			},
		},
		// Case 3: One vir03_1c_8g container plus one unknown-core device -> CoresKnown must remain false everywhere.
		"pod-vir03-unknown": {
			PodUID: "pod-vir03-unknown", Namespace: "ascend-unknown", Name: "unk-pod-0", NodeName: "npu-n1", ConfirmedNodeUID: "npu-n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: stsMixedUnknown,
			Containers: []biz.PodContainerSummary{
				{Name: "known", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "unknown", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"known":   {vir03Device("NPU-1")},
				"unknown": {{UUID: "NPU-1", Type: "Ascend910B2", Vendor: biz.AscendGPUDevice, Usedmem: 8192, CoreAllocationUnknown: true}},
			},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev0, dev1}, nil, owners, nil, nil)
	ctx := context.Background()

	// Verify cluster-wide namespace allocations on unscoped list.
	unscopedReply, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{
		Page:     1,
		PageSize: 20,
	})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(unscoped): %v", err)
	}
	nsByName := map[string]*pb.WorkloadNamespaceAllocation{}
	for _, ns := range unscopedReply.NamespaceAllocations {
		nsByName[ns.Namespace] = ns
	}
	for _, nsName := range []string{"ascend-single", "ascend-multi"} {
		ns := nsByName[nsName]
		if ns == nil || !ns.CoresKnown || ns.ComputeCores != 25 {
			t.Fatalf("namespace %s allocation = %+v, want compute_cores=25 cores_known=true", nsName, ns)
		}
	}
	if nsUnk := nsByName["ascend-unknown"]; nsUnk == nil || nsUnk.CoresKnown || nsUnk.ComputeCores != 13 {
		t.Fatalf("namespace ascend-unknown = %+v, want compute_cores=13 (known lower bound) cores_known=false", nsUnk)
	}

	// Verify scoped list + scoped_allocated.
	listReply, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{
		DeviceId: "NPU-0",
		NodeUid:  "npu-n1-uid",
		Page:     1,
		PageSize: 20,
	})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(NPU-0): %v", err)
	}
	if listReply.Total != 2 {
		t.Fatalf("ListWorkloadGroups(NPU-0) total = %d, want 2", listReply.Total)
	}
	byUID := map[string]*pb.WorkloadGroupSummary{}
	for _, item := range listReply.Items {
		byUID[item.Owner.Uid] = item
	}
	for _, uid := range []string{"sts-ascend-same", "sts-ascend-two"} {
		g := byUID[uid]
		if g == nil {
			t.Fatalf("missing group %s in NPU-0 list", uid)
		}
		if !g.Allocated.CoresKnown || g.Allocated.GetComputeCores() != 25 {
			t.Fatalf("%s Allocated = %+v, want compute_cores=25 cores_known=true", uid, g.Allocated)
		}
		if !g.ScopedAllocated.CoresKnown || g.ScopedAllocated.GetComputeCores() != 25 {
			t.Fatalf("%s ScopedAllocated = %+v, want compute_cores=25 cores_known=true", uid, g.ScopedAllocated)
		}
	}

	// Verify detail for same-pod two vir03_1c_8g containers: single-container=13, pod=25, group=25, scoped=25.
	detSame, err := svc.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{
		Uid:      "sts-ascend-same",
		DeviceId: "NPU-0",
		NodeUid:  "npu-n1-uid",
	})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(sts-ascend-same): %v", err)
	}
	if len(detSame.Pods) != 1 || len(detSame.Pods[0].Containers) != 2 {
		t.Fatalf("unexpected pods/containers in detSame: %+v", detSame.Pods)
	}
	for _, ctr := range detSame.Pods[0].Containers {
		if ctr.AllocatedCores != 13 || !ctr.GetAllocatedCoresKnown() {
			t.Fatalf("single-container %s AllocatedCores = (%d, known=%v), want (13, true)", ctr.Name, ctr.AllocatedCores, ctr.GetAllocatedCoresKnown())
		}
		if len(ctr.Devices) != 1 || ctr.Devices[0].AllocatedCores != 13 {
			t.Fatalf("single-container %s device = %+v, want AllocatedCores=13", ctr.Name, ctr.Devices)
		}
	}
	if !detSame.Pods[0].Allocated.CoresKnown || detSame.Pods[0].Allocated.GetComputeCores() != 25 {
		t.Fatalf("detSame Pod Allocated = %+v, want compute_cores=25 cores_known=true", detSame.Pods[0].Allocated)
	}
	if !detSame.Summary.Allocated.CoresKnown || detSame.Summary.Allocated.GetComputeCores() != 25 ||
		!detSame.Summary.ScopedAllocated.CoresKnown || detSame.Summary.ScopedAllocated.GetComputeCores() != 25 {
		t.Fatalf("detSame Summary = alloc:%+v scoped:%+v, want 25/true", detSame.Summary.Allocated, detSame.Summary.ScopedAllocated)
	}

	// Verify detail for two-pods group: each pod=13, group=25, scoped=25.
	detTwo, err := svc.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{
		Uid:      "sts-ascend-two",
		DeviceId: "NPU-0",
		NodeUid:  "npu-n1-uid",
	})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(sts-ascend-two): %v", err)
	}
	if len(detTwo.Pods) != 2 {
		t.Fatalf("detTwo pods = %d, want 2", len(detTwo.Pods))
	}
	for _, pod := range detTwo.Pods {
		if !pod.Allocated.CoresKnown || pod.Allocated.GetComputeCores() != 13 {
			t.Fatalf("detTwo pod %s Allocated = %+v, want 13/true", pod.Name, pod.Allocated)
		}
	}
	if !detTwo.Summary.Allocated.CoresKnown || detTwo.Summary.Allocated.GetComputeCores() != 25 ||
		!detTwo.Summary.ScopedAllocated.CoresKnown || detTwo.Summary.ScopedAllocated.GetComputeCores() != 25 {
		t.Fatalf("detTwo Summary = alloc:%+v scoped:%+v, want 25/true", detTwo.Summary.Allocated, detTwo.Summary.ScopedAllocated)
	}

	// Verify mixed unknown-core invariant: CoresKnown == false and ComputeCores == nil.
	detUnk, err := svc.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{
		Uid:      "sts-ascend-unk",
		DeviceId: "NPU-1",
		NodeUid:  "npu-n1-uid",
	})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(sts-ascend-unk): %v", err)
	}
	if detUnk.Pods[0].Allocated.CoresKnown || detUnk.Pods[0].Allocated.ComputeCores != nil {
		t.Fatalf("detUnk Pod Allocated = %+v, want cores_known=false compute_cores=nil", detUnk.Pods[0].Allocated)
	}
	if detUnk.Summary.Allocated.CoresKnown || detUnk.Summary.Allocated.ComputeCores != nil ||
		detUnk.Summary.ScopedAllocated.CoresKnown || detUnk.Summary.ScopedAllocated.ComputeCores != nil {
		t.Fatalf("detUnk Summary = alloc:%+v scoped:%+v, want cores_known=false compute_cores=nil", detUnk.Summary.Allocated, detUnk.Summary.ScopedAllocated)
	}
}

func TestAscendEnpuUnknownCoresNativeSidecarKeepsMemoryAndWithholdsCompute(t *testing.T) {
	dev := &biz.DeviceInfo{
		Id: "NPU-0", AliasId: "NPU-0", NodeName: "npu-n1", NodeUid: "npu-n1-uid",
		Provider: biz.AscendGPUDevice, Type: "Ascend910B2", Devmem: 65536, Mode: "template",
	}
	nodes := []*biz.Node{{Name: "npu-n1", Uid: "npu-n1-uid", Devices: []*biz.DeviceInfo{dev}}}
	owners := map[string]biz.PodOwnerMeta{
		"pod-enpu": {
			PodUID: "pod-enpu", Namespace: "ascend", Name: "enpu-sidecar", NodeName: "npu-n1", ConfirmedNodeUID: "npu-n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{Name: "sidecar", Kind: "sidecar", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"sidecar": {{UUID: "NPU-0", Type: "Ascend910B2", Vendor: biz.AscendGPUDevice, Usedmem: 8192, CoreAllocationUnknown: true, CoreReason: "mode_ambiguous"}},
				"app":     {{UUID: "NPU-0", Type: "Ascend910B2", Vendor: biz.AscendGPUDevice, Usedmem: 8192, CoreAllocationUnknown: true, CoreReason: "mode_ambiguous"}},
			},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev}, nil, owners, nil, nil)
	ctx := context.Background()

	det, err := svc.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: "pod-enpu", DeviceId: "NPU-0", NodeUid: "npu-n1-uid"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(pod-enpu): %v", err)
	}
	if !det.Summary.Allocated.HasAllocation || det.Summary.Allocated.MemoryMib != 16384 ||
		det.Summary.Allocated.CoresKnown || det.Summary.Allocated.ComputeCores != nil ||
		!det.Summary.ScopedAllocated.HasAllocation || det.Summary.ScopedAllocated.MemoryMib != 16384 ||
		det.Summary.ScopedAllocated.CoresKnown || det.Summary.ScopedAllocated.ComputeCores != nil {
		t.Fatalf("enpu summary = alloc:%+v scoped:%+v, want mem=16384 cores_known=false compute_cores=nil", det.Summary.Allocated, det.Summary.ScopedAllocated)
	}
	if det.Pods[0].Allocated.MemoryMib != 16384 || det.Pods[0].Allocated.CoresKnown || det.Pods[0].Allocated.ComputeCores != nil {
		t.Fatalf("enpu pod = %+v, want mem=16384 cores_known=false compute_cores=nil", det.Pods[0].Allocated)
	}
	listReply, err := svc.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{})
	if err != nil || len(listReply.NamespaceAllocations) != 1 {
		t.Fatalf("ListWorkloadGroups(enpu) = %+v, err=%v", listReply.GetNamespaceAllocations(), err)
	}
	ns := listReply.NamespaceAllocations[0]
	if !ns.MemoryKnown || ns.MemoryMib != 16384 || ns.CoresKnown {
		t.Fatalf("enpu namespace allocation = %+v, want mem=16384 memory_known=true cores_known=false", ns)
	}
}

func TestJobSetChildJobsCoTenancyRespectsOwnerLookupToggle(t *testing.T) {
	dev := &biz.DeviceInfo{
		Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid",
		Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core",
	}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}

	jobSet := &biz.WorkloadOwnerRef{APIVersion: "jobset.x-k8s.io/v1alpha2", Kind: "JobSet", Name: "train-js", UID: "js-1"}
	jobA := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "train-js-leader-0", UID: "job-a"}
	jobB := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "train-js-worker-0", UID: "job-b"}

	owners := map[string]biz.PodOwnerMeta{
		"pod-a": {
			PodUID: "pod-a", Namespace: "ml", Name: "train-js-leader-0-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: jobA,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {{UUID: "GPU-0", Usedmem: 8192, Usedcores: 25, Vendor: biz.NvidiaGPUDevice}},
			},
		},
		"pod-b": {
			PodUID: "pod-b", Namespace: "ml", Name: "train-js-worker-0-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: jobB,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app": {{UUID: "GPU-0", Usedmem: 8192, Usedcores: 25, Vendor: biz.NvidiaGPUDevice}},
			},
		},
	}

	ctx := context.Background()

	// 1. ownerLookup=true: both child batch/v1 Jobs climb to the single JobSet root and merge (OtherWorkloadCount == 0, Complete == true).
	resolver := &wgStubOwnerResolver{
		parents: map[string]OwnerResolution{
			"job-a": {Parent: jobSet},
			"job-b": {Parent: jobSet},
		},
	}
	svcEnabled := newWGTestService(nodes, []*biz.DeviceInfo{dev}, nil, owners, nil, resolver)
	listEnabled, err := svcEnabled.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{})
	if err != nil || listEnabled.Total != 1 || listEnabled.Items[0].Owner.Uid != "js-1" || listEnabled.Items[0].Pods != 2 {
		t.Fatalf("ownerLookup=true list = %+v, err=%v (want 1 merged JobSet js-1 with 2 pods)", listEnabled, err)
	}
	detEnabled, err := svcEnabled.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: "js-1"})
	if err != nil || len(detEnabled.Cards) != 1 {
		t.Fatalf("ownerLookup=true detail = %+v, err=%v", detEnabled, err)
	}
	if c := detEnabled.Cards[0]; c.GetOtherWorkloadCount() != 0 || c.OtherWorkloadCountComplete == nil || !c.GetOtherWorkloadCountComplete() {
		t.Fatalf("ownerLookup=true GPU-0 co-tenancy = (%d, %v), want (0, true)", c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}

	// 2. ownerLookup=false (s.owners == nil): child Jobs keep ResolutionNote == "lookup_disabled" and OtherWorkloadCountComplete == false.
	svcDisabled := newWGTestService(nodes, []*biz.DeviceInfo{dev}, nil, owners, nil, nil)
	listDisabled, err := svcDisabled.ListWorkloadGroups(ctx, &pb.ListWorkloadGroupsRequest{})
	if err != nil || listDisabled.Total != 2 {
		t.Fatalf("ownerLookup=false list = %+v, err=%v (want 2 separate Job groups)", listDisabled, err)
	}
	for _, item := range listDisabled.Items {
		if item.ResolutionNote != "lookup_disabled" {
			t.Fatalf("ownerLookup=false Job %s ResolutionNote = %q, want lookup_disabled", item.Owner.Uid, item.ResolutionNote)
		}
	}
	detDisabled, err := svcDisabled.GetWorkloadGroup(ctx, &pb.GetWorkloadGroupRequest{Uid: "job-a"})
	if err != nil || len(detDisabled.Cards) != 1 {
		t.Fatalf("ownerLookup=false detail = %+v, err=%v", detDisabled, err)
	}
	if detDisabled.Summary.ResolutionNote != "lookup_disabled" {
		t.Fatalf("ownerLookup=false summary ResolutionNote = %q, want lookup_disabled", detDisabled.Summary.ResolutionNote)
	}
	if c := detDisabled.Cards[0]; c.OtherWorkloadCountComplete == nil || c.GetOtherWorkloadCountComplete() {
		t.Fatalf("ownerLookup=false GPU-0 co-tenancy = (%d, complete=%v), want complete=false (must never claim complete=true with unresolved sibling Job)",
			c.GetOtherWorkloadCount(), c.GetOtherWorkloadCountComplete())
	}
}

type flakyOnceOwnerResolver struct {
	calls int
}

func (r *flakyOnceOwnerResolver) Supports(ref biz.WorkloadOwnerRef) bool {
	return ref.Kind == "ReplicaSet"
}

func (r *flakyOnceOwnerResolver) ResolveParent(_ context.Context, _ string, ref biz.WorkloadOwnerRef) OwnerResolution {
	r.calls++
	if r.calls == 1 {
		return OwnerResolution{Parent: &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "dep-1", UID: "dep-1"}}
	}
	return OwnerResolution{Note: "forbidden"}
}

func (r *flakyOnceOwnerResolver) LookupRedirect(_ string) (biz.WorkloadOwnerRef, bool) {
	return biz.WorkloadOwnerRef{}, false
}

func TestCodeRabbitQuickWinRegressions(t *testing.T) {
	now := time.Now()

	// #6: JobSet sibling child Jobs sharing completion index 0 must keep both slots distinct.
	jobA := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "js-a", UID: "job-a"}
	jobB := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "js-b", UID: "job-b"}
	if kA, kB := batchSlotKey(biz.PodOwnerMeta{Owner: jobA, CompletionIndex: "0"}),
		batchSlotKey(biz.PodOwnerMeta{Owner: jobB, CompletionIndex: "0"}); kA == kB {
		t.Fatalf("distinct child Jobs collided on completion index 0: %q", kA)
	}
	eff := selectEffectivePods("JobSet", []*podBuildResult{
		{meta: biz.PodOwnerMeta{Owner: jobA, CompletionIndex: "0", CreatedAt: now.Add(-time.Minute)}, terminal: true, summary: &pb.WorkloadPodSummary{PodUid: "p-fail", Status: biz.ContainerStatusFailed}},
		{meta: biz.PodOwnerMeta{Owner: jobB, CompletionIndex: "0", CreatedAt: now}, terminal: true, summary: &pb.WorkloadPodSummary{PodUid: "p-done", Status: biz.ContainerStatusClosed}},
	})
	if len(eff) != 2 {
		t.Fatalf("JobSet distinct child Job index 0 pods collapsed to %d, want 2", len(eff))
	}

	// #7: Sibling Pods of the same ReplicaSet stay in one group within a single response even if a later lookup would return forbidden.
	rs := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "dep-1-abc", UID: "rs-1"}
	dev := &biz.DeviceInfo{Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}
	owners := map[string]biz.PodOwnerMeta{
		"p1": {
			PodUID: "p1", Namespace: "ml", Name: "dep-1-a", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: rs,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-0", Type: "NVIDIA-A100", Vendor: biz.NvidiaGPUDevice, Usedmem: 4096, Usedcores: 25}}},
		},
		"p2": {
			PodUID: "p2", Namespace: "ml", Name: "dep-1-b", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: rs,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-0", Type: "NVIDIA-A100", Vendor: biz.NvidiaGPUDevice, Usedmem: 4096, Usedcores: 25}}},
		},
	}
	flaky := &flakyOnceOwnerResolver{}
	svcFlaky := newWGTestService(nodes, []*biz.DeviceInfo{dev}, nil, owners, nil, flaky)
	listFlaky, err := svcFlaky.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil || listFlaky.Total != 1 || listFlaky.Items[0].Owner.Uid != "dep-1" || listFlaky.Items[0].Pods != 2 {
		t.Fatalf("sibling ReplicaSet pods split across groups: list=%+v err=%v", listFlaky, err)
	}

	// #8: ownerLookup=false marks LWS worker StatefulSet with lookup_disabled, without flagging standalone StatefulSets.
	lwsSTS := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "lws-0", UID: "lws-sts-0"}
	plainSTS := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "plain-sts", UID: "plain-sts"}
	stsOwners := map[string]biz.PodOwnerMeta{
		"p-lws": {
			PodUID: "p-lws", Namespace: "ml", Name: "lws-0-1", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: lwsSTS,
			Role: "0", RoleKind: biz.PodRoleKindReplicaGroup,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-0", Type: "NVIDIA-A100", Vendor: biz.NvidiaGPUDevice, Usedmem: 4096, Usedcores: 25}}},
		},
		"p-plain": {
			PodUID: "p-plain", Namespace: "ml", Name: "plain-sts-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: plainSTS,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-0", Type: "NVIDIA-A100", Vendor: biz.NvidiaGPUDevice, Usedmem: 4096, Usedcores: 25}}},
		},
	}
	svcNoLookup := newWGTestService(nodes, []*biz.DeviceInfo{dev}, nil, stsOwners, nil, nil)
	listNoLookup, err := svcNoLookup.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil || listNoLookup.Total != 2 {
		t.Fatalf("ownerLookup=false StatefulSet list = %+v, err=%v", listNoLookup, err)
	}
	notesByUID := map[string]string{}
	for _, it := range listNoLookup.Items {
		notesByUID[it.Owner.Uid] = it.ResolutionNote
	}
	if notesByUID["lws-sts-0"] != "lookup_disabled" {
		t.Fatalf("LWS worker StatefulSet note = %q, want lookup_disabled", notesByUID["lws-sts-0"])
	}
	if notesByUID["plain-sts"] != "" {
		t.Fatalf("standalone StatefulSet note = %q, want empty", notesByUID["plain-sts"])
	}

	// #11: Bucket filter names (e.g. waiting) must only match groups in that bucket, matching statusCounts.
	pendingWaiting := &workloadGroupAccum{
		summary: &pb.WorkloadGroupSummary{Status: biz.ContainerStatusWaiting, PendingPods: 1},
	}
	if groupMatchesStatus(pendingWaiting, biz.ContainerStatusWaiting) {
		t.Fatalf("group in pending bucket must not match status=waiting filter")
	}
	if !groupMatchesStatus(pendingWaiting, workloadStatusPending) {
		t.Fatalf("group in pending bucket must match status=pending filter")
	}
	partialGroup := &workloadGroupAccum{
		summary: &pb.WorkloadGroupSummary{Status: workloadStatusPartial, PendingPods: 0},
	}
	if !groupMatchesStatus(partialGroup, workloadStatusPartial) || !groupMatchesStatus(partialGroup, biz.ContainerStatusWaiting) {
		t.Fatalf("partial group must match both exact status=partial and waiting bucket")
	}
}

func TestAttachContainerOwnersUIDScopedMatchesBuildWorkloadGroups(t *testing.T) {
	ctx := context.Background()
	dev := &biz.DeviceInfo{Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev}}}

	rsRef := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "dep-rs", UID: "rs-1"}
	deployRef := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "dep", UID: "deploy-1"}
	lwsWorkerSTS := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "lws-0", UID: "lws-sts-worker"}
	lwsLeaderPod := &biz.WorkloadOwnerRef{APIVersion: "v1", Kind: "Pod", Name: "lws-0", UID: "pod-lws-leader"}
	lwsLeaderSTS := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "lws", UID: "lws-sts-leader"}
	lwsRoot := &biz.WorkloadOwnerRef{APIVersion: "leaderworkerset.x-k8s.io/v1", Kind: "LeaderWorkerSet", Name: "lws", UID: "lws-1"}
	jobRef := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "Job", Name: "cron-run-1", UID: "job-1"}
	cronRef := &biz.WorkloadOwnerRef{APIVersion: "batch/v1", Kind: "CronJob", Name: "nightly", UID: "cron-1"}

	makeGPUOwnerMeta := func(uid, name string, owner *biz.WorkloadOwnerRef, role, roleKind string) biz.PodOwnerMeta {
		return biz.PodOwnerMeta{
			PodUID: uid, Namespace: "ml", Name: name, NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Owner: owner, Role: role, RoleKind: roleKind,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-0", Type: "NVIDIA-A100", Vendor: biz.NvidiaGPUDevice, Usedmem: 1024, Usedcores: 10}}},
		}
	}

	owners := map[string]biz.PodOwnerMeta{
		"pod-dep-a":      makeGPUOwnerMeta("pod-dep-a", "dep-a", rsRef, "", ""),
		"pod-dep-b":      makeGPUOwnerMeta("pod-dep-b", "dep-b", rsRef, "", ""),
		"pod-lws-worker": makeGPUOwnerMeta("pod-lws-worker", "lws-0-1", lwsWorkerSTS, "0", biz.PodRoleKindReplicaGroup),
		// LWS leader Pod is a CPU Pod not present in container rows; must be resolved on demand by UID.
		"pod-lws-leader": {
			PodUID: "pod-lws-leader", Namespace: "ml", Name: "lws-0", NodeName: "n1",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true,
			Owner: lwsLeaderSTS, Role: "0", RoleKind: biz.PodRoleKindReplicaGroup,
			Containers: []biz.PodContainerSummary{{Name: "leader", Kind: "regular", Status: biz.ContainerStatusSuccess}},
		},
		"pod-cron-job":   makeGPUOwnerMeta("pod-cron-job", "cron-run-1-abc", jobRef, "", ""),
		"pod-standalone": makeGPUOwnerMeta("pod-standalone", "standalone", nil, "", ""),
	}
	// Populate 500 unrelated Pods to verify AttachContainerOwners never scans them.
	for i := 0; i < 500; i++ {
		uid := "unrelated-" + strconv.Itoa(i)
		owners[uid] = biz.PodOwnerMeta{
			PodUID: uid, Namespace: "other", Name: uid, Phase: string(corev1.PodRunning),
			Owner: &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs-" + uid, UID: "rs-" + uid},
		}
	}

	resolver := &wgStubOwnerResolver{
		parents: map[string]OwnerResolution{
			"rs-1":           {Parent: deployRef},
			"lws-sts-worker": {Parent: lwsLeaderPod},
			"lws-sts-leader": {Parent: lwsRoot},
			"job-1":          {Parent: cronRef},
		},
	}

	podRepo := &wgTestPodRepo{owners: owners}
	nodeUC := biz.NewNodeUsecase(&wgTestNodeRepo{nodes: nodes, devices: []*biz.DeviceInfo{dev}}, log.DefaultLogger)
	podUC := biz.NewPodUseCase(podRepo, log.DefaultLogger)
	svc := NewWorkloadService(NewContainerService(nodeUC, podUC), biz.NewSchedulingUsecase(&schedulingTestRepository{}), resolver, nil)

	rows := []*pb.ContainerReply{
		{PodUid: "pod-dep-a", AppName: "dep-a", Name: "app", Namespace: "ml"},
		{PodUid: "pod-dep-a", AppName: "dep-a", Name: "app-2", Namespace: "ml"},
		{PodUid: "pod-dep-b", AppName: "dep-b", Name: "app", Namespace: "ml"},
		{PodUid: "pod-lws-worker", AppName: "lws-0-1", Name: "app", Namespace: "ml"},
		{PodUid: "pod-cron-job", AppName: "cron-run-1-abc", Name: "app", Namespace: "ml"},
		{PodUid: "pod-standalone", AppName: "standalone", Name: "app", Namespace: "ml"},
		{PodUid: "pod-missing", AppName: "gone", Name: "app", Namespace: "ml"},
	}

	svc.AttachContainerOwners(ctx, rows)

	if got := podRepo.listCalls.Load(); got != 0 {
		t.Fatalf("AttachContainerOwners called ListPodOwnerMeta %d times, want 0 (must stay UID-scoped)", got)
	}
	// 6 distinct requested Pod UIDs (including pod-missing) + 1 memoized off-page LWS leader lookup.
	if got := podRepo.getCalls.Load(); got != 7 {
		t.Fatalf("AttachContainerOwners called GetPodOwnerMeta %d times, want exactly 7 (6 requested UIDs + 1 memoized leader lookup)", got)
	}

	// Build full workload groups to prove zero behavior drift between AttachContainerOwners and buildWorkloadGroups.
	groups, _, err := svc.buildWorkloadGroups(ctx, nil, groupFilters{})
	if err != nil {
		t.Fatalf("buildWorkloadGroups: %v", err)
	}
	groupOwnerByPod := map[string]*pb.WorkloadOwner{}
	for _, g := range groups {
		for _, p := range g.effectivePods {
			groupOwnerByPod[p.summary.PodUid] = g.owner
		}
	}
	for _, row := range rows {
		if row.PodUid == "pod-missing" {
			if row.Owner != nil {
				t.Fatalf("missing pod got unexpected owner %+v", row.Owner)
			}
			continue
		}
		want := groupOwnerByPod[row.PodUid]
		if want == nil {
			t.Fatalf("buildWorkloadGroups missing pod %s", row.PodUid)
		}
		if !proto.Equal(row.Owner, want) {
			t.Fatalf("AttachContainerOwners(%s) = %+v, buildWorkloadGroups = %+v", row.PodUid, row.Owner, want)
		}
	}

	// Sibling Pods sharing rs-1 must stay consistent even if a second lookup would fail.
	flaky := &flakyOnceOwnerResolver{}
	flakyRepo := &wgTestPodRepo{owners: map[string]biz.PodOwnerMeta{
		"pod-dep-a": owners["pod-dep-a"],
		"pod-dep-b": owners["pod-dep-b"],
	}}
	svcFlaky := NewWorkloadService(
		NewContainerService(nodeUC, biz.NewPodUseCase(flakyRepo, log.DefaultLogger)),
		biz.NewSchedulingUsecase(&schedulingTestRepository{}),
		flaky,
		nil,
	)
	sibRows := []*pb.ContainerReply{
		{PodUid: "pod-dep-a", AppName: "dep-a", Name: "app", Namespace: "ml"},
		{PodUid: "pod-dep-b", AppName: "dep-b", Name: "app", Namespace: "ml"},
	}
	svcFlaky.AttachContainerOwners(ctx, sibRows)
	if sibRows[0].Owner.GetUid() != "dep-1" || sibRows[1].Owner.GetUid() != "dep-1" || flaky.calls != 1 {
		t.Fatalf("sibling AttachContainerOwners = (%+v, %+v) resolverCalls=%d, want both dep-1 with 1 call", sibRows[0].Owner, sibRows[1].Owner, flaky.calls)
	}

	// Single-container lookup with owner lookup disabled (resolver==nil) touches exactly 1 UID and 0 List calls.
	disabledRepo := &wgTestPodRepo{owners: owners}
	svcDisabled := NewWorkloadService(
		NewContainerService(nodeUC, biz.NewPodUseCase(disabledRepo, log.DefaultLogger)),
		biz.NewSchedulingUsecase(&schedulingTestRepository{}),
		nil,
		nil,
	)
	single := []*pb.ContainerReply{{PodUid: "pod-dep-a", AppName: "dep-a", Name: "app", Namespace: "ml"}}
	svcDisabled.AttachContainerOwners(ctx, single)
	if disabledRepo.listCalls.Load() != 0 || disabledRepo.getCalls.Load() != 1 {
		t.Fatalf("ownerLookup=false calls: list=%d get=%d, want 0 and 1", disabledRepo.listCalls.Load(), disabledRepo.getCalls.Load())
	}
	if single[0].Owner == nil || single[0].Owner.Kind != "ReplicaSet" || single[0].Owner.Uid != "rs-1" {
		t.Fatalf("ownerLookup=false owner = %+v, want ReplicaSet/rs-1", single[0].Owner)
	}

	// Error on off-page LWS leader lookup must return early without writing a truncated Pod root.
	for _, tc := range []struct {
		name string
		rows []*pb.ContainerReply
	}{
		{
			name: "single_row_sequential",
			rows: []*pb.ContainerReply{{PodUid: "pod-lws-worker", AppName: "lws-0-1", Name: "app", Namespace: "ml"}},
		},
		{
			name: "multi_row_prewarm",
			rows: []*pb.ContainerReply{
				{PodUid: "pod-dep-a", AppName: "dep-a", Name: "app", Namespace: "ml"},
				{PodUid: "pod-lws-worker", AppName: "lws-0-1", Name: "app", Namespace: "ml"},
			},
		},
	} {
		t.Run("leader_lookup_error_"+tc.name, func(t *testing.T) {
			errRepo := &wgTestPodRepo{
				owners: owners,
				getErr: map[string]error{"pod-lws-leader": context.Canceled},
			}
			svcErr := NewWorkloadService(
				NewContainerService(nodeUC, biz.NewPodUseCase(errRepo, log.DefaultLogger)),
				biz.NewSchedulingUsecase(&schedulingTestRepository{}),
				resolver,
				nil,
			)
			svcErr.AttachContainerOwners(ctx, tc.rows)
			for _, row := range tc.rows {
				if row.PodUid == "pod-lws-worker" && row.Owner != nil {
					t.Fatalf("leader lookup error wrote truncated owner %+v, want nil", row.Owner)
				}
			}
		})
	}

	// resolvedDirect must distinguish identical UIDs when owner kind/name or namespace differs.
	nsA := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs-a", UID: "shared-uid"}
	nsB := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs-b", UID: "shared-uid"}
	nsRepo := &wgTestPodRepo{owners: map[string]biz.PodOwnerMeta{
		"pod-ns-a": {PodUID: "pod-ns-a", Namespace: "ns-a", Name: "a-0", Owner: nsA},
		"pod-ns-b": {PodUID: "pod-ns-b", Namespace: "ns-b", Name: "b-0", Owner: nsB},
	}}
	nsSvc := NewWorkloadService(
		NewContainerService(nodeUC, biz.NewPodUseCase(nsRepo, log.DefaultLogger)),
		biz.NewSchedulingUsecase(&schedulingTestRepository{}),
		nil,
		nil,
	)
	nsRows := []*pb.ContainerReply{
		{PodUid: "pod-ns-a", AppName: "a-0", Name: "app", Namespace: "ns-a"},
		{PodUid: "pod-ns-b", AppName: "b-0", Name: "app", Namespace: "ns-b"},
	}
	nsSvc.AttachContainerOwners(ctx, nsRows)
	if nsRows[0].Owner.GetName() != "rs-a" || nsRows[1].Owner.GetName() != "rs-b" {
		t.Fatalf("resolvedDirect aliased distinct owners: got (%+v, %+v), want rs-a and rs-b", nsRows[0].Owner, nsRows[1].Owner)
	}

	// Concurrent calls with prewarmOwners and on-demand LWS leader resolution must remain race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			batch := []*pb.ContainerReply{
				{PodUid: "pod-dep-a", AppName: "dep-a", Name: "app", Namespace: "ml"},
				{PodUid: "pod-lws-worker", AppName: "lws-0-1", Name: "app", Namespace: "ml"},
				{PodUid: "pod-cron-job", AppName: "cron-run-1-abc", Name: "app", Namespace: "ml"},
			}
			svc.AttachContainerOwners(ctx, batch)
			if batch[0].Owner.GetUid() != "deploy-1" || batch[1].Owner.GetUid() != "lws-1" || batch[2].Owner.GetUid() != "job-1" {
				t.Errorf("concurrent AttachContainerOwners mismatch: %+v %+v %+v", batch[0].Owner, batch[1].Owner, batch[2].Owner)
			}
		}()
	}
	wg.Wait()
}

func TestWorkloadAllocatedTotalsPropagateUnconfirmedState(t *testing.T) {
	dev0 := &biz.DeviceInfo{Id: "GPU-0", AliasId: "GPU-0", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	dev1 := &biz.DeviceInfo{Id: "GPU-1", AliasId: "GPU-1", NodeName: "n1", NodeUid: "n1-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100", Devmem: 81920, Mode: "hami-core"}
	nodes := []*biz.Node{{Name: "n1", Uid: "n1-uid", Devices: []*biz.DeviceInfo{dev0, dev1}}}

	ownerCPU := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "confirmed-plus-cpu", UID: "dep-cpu"}
	ownerUnconf := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "confirmed-plus-unconf", UID: "dep-unconf"}
	ownerMixedCard := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "mixed-card", UID: "dep-mixed-card"}

	owners := map[string]biz.PodOwnerMeta{
		"pure-unconfirmed": {
			PodUID: "pure-unconfirmed", Namespace: "ml", Name: "pure-unconfirmed", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, AllocationUnconfirmed: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"pure-cpu": {
			PodUID: "pure-cpu", Namespace: "ml", Name: "pure-cpu", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: false, AllocationUnconfirmed: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: false}},
		},
		"released-gpu": {
			PodUID: "released-gpu", Namespace: "ml", Name: "released-gpu", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodSucceeded), HAMiAssigned: true, AllocationUnconfirmed: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusClosed, RequestedGPU: true}},
		},
		"pending-gpu": {
			PodUID: "pending-gpu", Namespace: "ml", Name: "pending-gpu",
			Phase: string(corev1.PodPending), HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusWaiting, RequestedGPU: true}},
		},
		"dep-cpu-gpu": {
			PodUID: "dep-cpu-gpu", Namespace: "ml", Name: "dep-cpu-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: ownerCPU,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}}},
		},
		"dep-cpu-helper": {
			PodUID: "dep-cpu-helper", Namespace: "ml", Name: "dep-cpu-1", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, Owner: ownerCPU,
			Containers: []biz.PodContainerSummary{{Name: "sidecar", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: false}},
		},
		"dep-unconf-gpu": {
			PodUID: "dep-unconf-gpu", Namespace: "ml", Name: "dep-unconf-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: ownerUnconf,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-0", Usedmem: 4096, Usedcores: 10, Vendor: biz.NvidiaGPUDevice}}},
		},
		"dep-unconf-missing": {
			PodUID: "dep-unconf-missing", Namespace: "ml", Name: "dep-unconf-1", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, AllocationUnconfirmed: true, Owner: ownerUnconf,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"mixed-card-pod": {
			PodUID: "mixed-card-pod", Namespace: "ml", Name: "mixed-card-0", NodeName: "n1", ConfirmedNodeUID: "n1-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: ownerMixedCard,
			UnconfirmedDevices: map[string]bool{"GPU-1": true},
			Containers:         []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {
				{UUID: "GPU-0", Usedmem: 4096, Usedcores: 20, Vendor: biz.NvidiaGPUDevice},
				{UUID: "GPU-1", Usedmem: 4096, Usedcores: 20, Vendor: biz.NvidiaGPUDevice},
			}},
		},
	}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{dev0, dev1}, nil, owners, nil, nil)
	reply, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil {
		t.Fatalf("ListWorkloadGroups: %v", err)
	}
	byUID := map[string]*pb.WorkloadGroupSummary{}
	for _, item := range reply.Items {
		byUID[item.GetOwner().GetUid()] = item
	}

	if got := byUID["pure-unconfirmed"].GetAllocated(); got == nil || got.HasAllocation || !got.GetHasUnconfirmed() {
		t.Fatalf("pure-unconfirmed allocated = %+v, want hasAllocation=false hasUnconfirmed=true", got)
	}
	if got := byUID["released-gpu"].GetAllocated(); got == nil || got.HasAllocation || got.GetHasUnconfirmed() {
		t.Fatalf("released-gpu allocated = %+v, want hasAllocation=false hasUnconfirmed=false", got)
	}
	if got := byUID["pending-gpu"].GetAllocated(); got == nil || got.HasAllocation || got.GetHasUnconfirmed() {
		t.Fatalf("pending-gpu allocated = %+v, want hasAllocation=false hasUnconfirmed=false", got)
	}
	if got := byUID["dep-cpu"].GetAllocated(); got == nil || !got.HasAllocation || got.GetHasUnconfirmed() {
		t.Fatalf("dep-cpu allocated = %+v, want hasAllocation=true hasUnconfirmed=false", got)
	}
	if got := byUID["dep-unconf"].GetAllocated(); got == nil || !got.HasAllocation || got.MemoryMib != 4096 || !got.GetHasUnconfirmed() {
		t.Fatalf("dep-unconf allocated = %+v, want hasAllocation=true mem=4096 hasUnconfirmed=true", got)
	}
	if got := byUID["dep-mixed-card"].GetAllocated(); got == nil || !got.HasAllocation || got.MemoryMib != 4096 || !got.GetHasUnconfirmed() {
		t.Fatalf("dep-mixed-card allocated = %+v, want hasAllocation=true mem=4096 hasUnconfirmed=true", got)
	}

	// Device-scoped queries propagate has_unconfirmed only when the unconfirmed gap can affect that card.
	scopedGPU0, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{NodeName: "n1", DeviceId: "GPU-0"})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(GPU-0): %v", err)
	}
	for _, item := range scopedGPU0.Items {
		if item.GetOwner().GetUid() == "dep-mixed-card" {
			if sc := item.GetScopedAllocated(); sc == nil || !sc.HasAllocation || sc.MemoryMib != 4096 || sc.GetHasUnconfirmed() {
				t.Fatalf("dep-mixed-card scoped(GPU-0) = %+v, want confirmed 4096 with hasUnconfirmed=false", sc)
			}
		}
		if item.GetOwner().GetUid() == "dep-unconf" {
			if sc := item.GetScopedAllocated(); sc == nil || !sc.HasAllocation || !sc.GetHasUnconfirmed() {
				t.Fatalf("dep-unconf scoped(GPU-0) = %+v, want hasAllocation=true hasUnconfirmed=true", sc)
			}
		}
	}

	// Detail view preserves Pod-level has_unconfirmed.
	det, err := svc.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "pure-unconfirmed"})
	if err != nil {
		t.Fatalf("GetWorkloadGroup(pure-unconfirmed): %v", err)
	}
	if len(det.Pods) != 1 || !det.Pods[0].GetAllocated().GetHasUnconfirmed() || !det.Summary.GetAllocated().GetHasUnconfirmed() {
		t.Fatalf("detail unconfirmed = summary:%+v pod:%+v", det.Summary.GetAllocated(), det.Pods[0].GetAllocated())
	}
}

func TestClusterCapacityWithholdsDimensionsHitByUnconfiguredCards(t *testing.T) {
	t4 := &biz.DeviceInfo{Id: "GPU-t4", AliasId: "GPU-t4", NodeName: "n-nv", NodeUid: "nv-uid", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-T4", Devmem: 16384, Mode: "hami-core"}
	npu := &biz.DeviceInfo{Id: "NPU-910", AliasId: "NPU-910", NodeName: "n-npu", NodeUid: "npu-uid", Provider: "Ascend", Type: "Ascend910B3", Devmem: 65536, Mode: "template"}
	nodes := []*biz.Node{
		{Name: "n-nv", Uid: "nv-uid", Devices: []*biz.DeviceInfo{t4}},
		{Name: "n-npu", Uid: "npu-uid", Devices: []*biz.DeviceInfo{npu}},
	}
	owners := map[string]biz.PodOwnerMeta{
		"p-nv": {
			PodUID: "p-nv", Namespace: "active", Name: "nv-0", NodeName: "n-nv", ConfirmedNodeUID: "nv-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-t4", Usedmem: 4096, Usedcores: 20, Vendor: biz.NvidiaGPUDevice}}},
		},
		"p-npu": {
			PodUID: "p-npu", Namespace: "legacy", Name: "npu-0", NodeName: "n-npu", ConfirmedNodeUID: "npu-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "NPU-910", Usedmem: 65536, Usedcores: 100, Vendor: "Ascend"}}},
		},
	}

	nvNode := testNode("n-nv", proto.Bool(true))
	nvNode.UID = "nv-uid"
	npuNode := testNode("n-npu", proto.Bool(true))
	npuNode.UID = "npu-uid"
	makeDevice := func(n resourceview.Node, devID, provider, model, memQty string, configured bool) resourceview.Device {
		d := testCard(n, provider, devID, devID, model)
		d.Configured = proto.Bool(configured)
		d.MemoryCapacityBytes = testMetric(memQty, "bytes")
		d.ComputeCapacityShare = testMetric("1", "share")
		return d
	}
	rvNodes := []resourceview.Node{nvNode, npuNode}

	svc := newWGTestService(nodes, []*biz.DeviceInfo{t4, npu}, nil, owners, nil, nil)
	// When 910B3 is removed from device-config while still hosting a running Pod,
	// both cluster capacity dimensions must be withheld while keeping both namespaces intact.
	svc.source = overviewSource{
		Nodes: rvNodes,
		Devices: []resourceview.Device{
			makeDevice(nvNode, "GPU-t4", biz.NvidiaGPUDevice, "NVIDIA-T4", "16Gi", true),
			makeDevice(npuNode, "NPU-910", "Ascend", "Ascend910B3", "64Gi", false),
		},
		NodeCoverage:   &view.Coverage{Entity: "node", Complete: true},
		DeviceCoverage: &view.Coverage{Entity: "device", Complete: true},
	}
	reply, err := svc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(unconfigured active): %v", err)
	}
	if reply.ClusterCapacity != nil {
		t.Fatalf("expected ClusterCapacity=nil when active Pod occupies unconfigured card in both dims, got %+v", reply.ClusterCapacity)
	}
	if len(reply.NamespaceAllocations) != 2 {
		t.Fatalf("expected both namespaces preserved, got %+v", reply.NamespaceAllocations)
	}

	// Memory-only allocation on the unconfigured card withholds only memory capacity, keeping compute capacity comparable.
	ownersMemOnly := map[string]biz.PodOwnerMeta{
		"p-nv": owners["p-nv"],
		"p-npu": {
			PodUID: "p-npu", Namespace: "legacy", Name: "npu-0", NodeName: "n-npu", ConfirmedNodeUID: "npu-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "NPU-910", Usedmem: 65536, Usedcores: 0, Vendor: "Ascend"}}},
		},
	}
	svcMemOnly := newWGTestService(nodes, []*biz.DeviceInfo{t4, npu}, nil, ownersMemOnly, nil, nil)
	svcMemOnly.source = svc.source
	replyMemOnly, err := svcMemOnly.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(mem-only unconfigured): %v", err)
	}
	if replyMemOnly.ClusterCapacity == nil || replyMemOnly.ClusterCapacity.MemoryMib != nil || replyMemOnly.ClusterCapacity.GetComputeCores() != 100 {
		t.Fatalf("mem-only unconfigured capacity = %+v, want MemoryMib=nil ComputeCores=100", replyMemOnly.ClusterCapacity)
	}

	// Idle unconfigured card does not affect configured cluster capacity.
	svcIdle := newWGTestService(nodes, []*biz.DeviceInfo{t4, npu}, nil, map[string]biz.PodOwnerMeta{"p-nv": owners["p-nv"]}, nil, nil)
	svcIdle.source = svc.source
	replyIdle, err := svcIdle.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(idle unconfigured): %v", err)
	}
	if replyIdle.ClusterCapacity == nil || replyIdle.ClusterCapacity.GetMemoryMib() != 16384 || replyIdle.ClusterCapacity.GetComputeCores() != 100 {
		t.Fatalf("idle unconfigured capacity = %+v, want MemoryMib=16384 ComputeCores=100", replyIdle.ClusterCapacity)
	}

	// Unobserved GPU request (missing annotation, AllocationUnconfirmed=false) on an unconfigured
	// node must keep the namespace marked incomplete and withhold unaligned cluster capacity.
	ownersMissingAnn := map[string]biz.PodOwnerMeta{
		"p-nv": owners["p-nv"],
		"p-npu": {
			PodUID: "p-npu", Namespace: "legacy", Name: "npu-0", NodeName: "n-npu", ConfirmedNodeUID: "npu-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}
	svcMissing := newWGTestService(nodes, []*biz.DeviceInfo{t4, npu}, nil, ownersMissingAnn, nil, nil)
	svcMissing.source = svc.source
	replyMissing, err := svcMissing.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(missing annotation unconfigured): %v", err)
	}
	if replyMissing.ClusterCapacity != nil {
		t.Fatalf("missing annotation on unconfigured node capacity = %+v, want nil", replyMissing.ClusterCapacity)
	}
	var legacyNS *pb.WorkloadNamespaceAllocation
	for _, ns := range replyMissing.NamespaceAllocations {
		if ns.Namespace == "legacy" {
			legacyNS = ns
		}
	}
	if legacyNS == nil || legacyNS.MemoryKnown || legacyNS.CoresKnown {
		t.Fatalf("missing annotation legacy namespace = %+v, want present with MemoryKnown=false CoresKnown=false", legacyNS)
	}

	// Two-container Pod with one confirmed slot and one unobserved GPU slot keeps confirmed subtotal
	// and marks the namespace incomplete.
	ownersSplitSlot := map[string]biz.PodOwnerMeta{
		"p-nv": owners["p-nv"],
		"p-npu": {
			PodUID: "p-npu", Namespace: "legacy", Name: "npu-0", NodeName: "n-npu", ConfirmedNodeUID: "npu-uid",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{
				{Name: "app1", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
				{Name: "app2", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true},
			},
			ContainerAllocations: map[string]biz.ContainerDevices{
				"app1": {{UUID: "NPU-910", Usedmem: 4096, Usedcores: 20, Vendor: "Ascend"}},
			},
		},
	}
	svcSplit := newWGTestService(nodes, []*biz.DeviceInfo{t4, npu}, nil, ownersSplitSlot, nil, nil)
	svcSplit.source = svc.source
	replySplit, err := svcSplit.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{})
	if err != nil {
		t.Fatalf("ListWorkloadGroups(split-slot): %v", err)
	}
	if replySplit.ClusterCapacity != nil {
		t.Fatalf("split-slot on unconfigured node capacity = %+v, want nil", replySplit.ClusterCapacity)
	}
	var splitLegacy *pb.WorkloadNamespaceAllocation
	for _, ns := range replySplit.NamespaceAllocations {
		if ns.Namespace == "legacy" {
			splitLegacy = ns
		}
	}
	if splitLegacy == nil || splitLegacy.MemoryMib != 4096 || splitLegacy.ComputeCores != 20 || splitLegacy.MemoryKnown || splitLegacy.CoresKnown {
		t.Fatalf("split-slot legacy namespace = %+v, want 4096/20 with MemoryKnown=false CoresKnown=false", splitLegacy)
	}
}

func TestLocalizedVsUnlocalizedUnconfirmedCardAndScopedAccounting(t *testing.T) {
	gpuA := &biz.DeviceInfo{Id: "GPU-a", AliasId: "GPU-a", NodeName: "node-a", NodeUid: "uid-a", Provider: biz.NvidiaGPUDevice, Type: "T4", Devmem: 16384, Mode: "hami-core"}
	gpuC := &biz.DeviceInfo{Id: "GPU-c", AliasId: "GPU-c", NodeName: "node-a", NodeUid: "uid-a", Provider: biz.NvidiaGPUDevice, Type: "T4", Devmem: 16384, Mode: "hami-core"}
	gpuB := &biz.DeviceInfo{Id: "GPU-b", AliasId: "GPU-b", NodeName: "node-b", NodeUid: "uid-b", Provider: biz.NvidiaGPUDevice, Type: "T4", Devmem: 16384, Mode: "hami-core"}
	nodes := []*biz.Node{
		{Name: "node-a", Uid: "uid-a", Devices: []*biz.DeviceInfo{gpuA, gpuC}},
		{Name: "node-b", Uid: "uid-b", Devices: []*biz.DeviceInfo{gpuB}},
	}
	ownerRef := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs-workers", UID: "rs-workers"}
	workerPod := biz.PodOwnerMeta{
		PodUID: "worker-uid", Namespace: "work", Name: "worker-0", NodeName: "node-a", ConfirmedNodeUID: "uid-a",
		Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: ownerRef,
		Containers:           []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		ContainerAllocations: map[string]biz.ContainerDevices{"app": {{UUID: "GPU-a", Usedmem: 4096, Usedcores: 20, Vendor: biz.NvidiaGPUDevice}}},
	}

	// 1. Damaged GPU-c on the same node must NOT mark GPU-a scoped subtotal or GPU-a card co-tenancy unconfirmed.
	svcOtherCard := newWGTestService(nodes, []*biz.DeviceInfo{gpuA, gpuC, gpuB}, nil, map[string]biz.PodOwnerMeta{
		"worker-uid": workerPod,
		"second-uid": {
			PodUID: "second-uid", Namespace: "work", Name: "worker-1", NodeName: "node-a", ConfirmedNodeUID: "uid-a",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: ownerRef,
			UnconfirmedDevices: map[string]bool{"GPU-c": true},
			Containers:         []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}, nil, nil)
	listOther, err := svcOtherCard.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{NodeName: "node-a", DeviceId: "GPU-a"})
	if err != nil || len(listOther.Items) != 1 || !listOther.Items[0].Allocated.GetHasUnconfirmed() || listOther.Items[0].ScopedAllocated.GetHasUnconfirmed() {
		t.Fatalf("damaged-other-card list = (%+v, %v), want group gap=true scoped(GPU-a) gap=false", listOther, err)
	}
	detOther, err := svcOtherCard.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "rs-workers", NodeUid: "uid-a", DeviceId: "GPU-a"})
	if err != nil || detOther.Summary.ScopedAllocated.GetHasUnconfirmed() || len(detOther.Cards) != 1 || !detOther.Cards[0].GetCardMemoryComplete() || !detOther.Cards[0].GetOtherWorkloadCountComplete() {
		t.Fatalf("damaged-other-card detail = (%+v, %v), want scoped gap=false and GPU-a complete", detOther, err)
	}

	// 2. Damaged GPU-a on the same node MUST mark both GPU-a scoped subtotal and GPU-a card incomplete.
	svcSameCard := newWGTestService(nodes, []*biz.DeviceInfo{gpuA, gpuC, gpuB}, nil, map[string]biz.PodOwnerMeta{
		"worker-uid": workerPod,
		"second-uid": {
			PodUID: "second-uid", Namespace: "work", Name: "worker-1", NodeName: "node-a", ConfirmedNodeUID: "uid-a",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, Owner: ownerRef,
			UnconfirmedDevices: map[string]bool{"GPU-a": true},
			Containers:         []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}, nil, nil)
	detSame, err := svcSameCard.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "rs-workers", NodeUid: "uid-a", DeviceId: "GPU-a"})
	if err != nil || !detSame.Summary.ScopedAllocated.GetHasUnconfirmed() || len(detSame.Cards) != 1 || detSame.Cards[0].GetCardMemoryComplete() || detSame.Cards[0].GetOtherWorkloadCountComplete() {
		t.Fatalf("damaged-same-card detail = (%+v, %v), want scoped gap=true and GPU-a incomplete", detSame, err)
	}

	// 3. External bound GPU Pod with missing allocation record (AllocationUnconfirmed=false) must mark same-node card incomplete.
	svcMissingExt := newWGTestService(nodes, []*biz.DeviceInfo{gpuA, gpuC, gpuB}, nil, map[string]biz.PodOwnerMeta{
		"worker-uid": workerPod,
		"ext-uid": {
			PodUID: "ext-uid", Namespace: "work", Name: "ext-0", NodeName: "node-a", ConfirmedNodeUID: "uid-a",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}, nil, nil)
	detExt, err := svcMissingExt.GetWorkloadGroup(context.Background(), &pb.GetWorkloadGroupRequest{Uid: "rs-workers"})
	if err != nil || len(detExt.Cards) != 1 || detExt.Cards[0].GetCardMemoryComplete() || detExt.Cards[0].GetOtherWorkloadCountComplete() {
		t.Fatalf("missing-external detail cards = (%+v, %v), want GPU-a co-tenancy and memory incomplete", detExt, err)
	}

	// 4. Cross-node device-only filter does not leak unconfirmed Pod from node-b when node-b has no GPU-a,
	//    but does propagate when node-b also holds a card named GPU-a.
	svcCrossNode := newWGTestService(nodes, []*biz.DeviceInfo{gpuA, gpuC, gpuB}, nil, map[string]biz.PodOwnerMeta{
		"worker-uid": workerPod,
		"second-uid": {
			PodUID: "second-uid", Namespace: "work", Name: "worker-1", NodeName: "node-b", ConfirmedNodeUID: "uid-b",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, AllocationUnconfirmed: true, Owner: ownerRef,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}, nil, nil)
	listCross, err := svcCrossNode.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{DeviceId: "GPU-a"})
	if err != nil || len(listCross.Items) != 1 || listCross.Items[0].ScopedAllocated.GetHasUnconfirmed() {
		t.Fatalf("cross-node device-only = (%+v, %v), want scoped(GPU-a) gap=false", listCross, err)
	}

	gpuAOnB := &biz.DeviceInfo{Id: "GPU-a", AliasId: "GPU-a", NodeName: "node-b", NodeUid: "uid-b", Provider: biz.NvidiaGPUDevice, Type: "T4", Devmem: 16384, Mode: "hami-core"}
	nodesDup := []*biz.Node{
		{Name: "node-a", Uid: "uid-a", Devices: []*biz.DeviceInfo{gpuA}},
		{Name: "node-b", Uid: "uid-b", Devices: []*biz.DeviceInfo{gpuAOnB}},
	}
	svcDupID := newWGTestService(nodesDup, []*biz.DeviceInfo{gpuA, gpuAOnB}, nil, map[string]biz.PodOwnerMeta{
		"worker-uid": workerPod,
		"second-uid": {
			PodUID: "second-uid", Namespace: "work", Name: "worker-1", NodeName: "node-b", ConfirmedNodeUID: "uid-b",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, AllocationUnconfirmed: true, Owner: ownerRef,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}, nil, nil)
	listDup, err := svcDupID.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{DeviceId: "GPU-a"})
	if err != nil || len(listDup.Items) != 1 || !listDup.Items[0].ScopedAllocated.GetHasUnconfirmed() {
		t.Fatalf("same-device-id device-only = (%+v, %v), want scoped(GPU-a) gap=true", listDup, err)
	}

	// 5. Bare device_id filter on a node whose GPU-a was unregistered while GPU-c stays registered
	//    still propagates same-node unconfirmed gaps because worker-0 holds an active GPU-a allocation on node-a.
	nodesOnlyCOnA := []*biz.Node{
		{Name: "node-a", Uid: "uid-a", Devices: []*biz.DeviceInfo{gpuC}},
		{Name: "node-b", Uid: "uid-b", Devices: []*biz.DeviceInfo{gpuB}},
	}
	svcOnlyCOnA := newWGTestService(nodesOnlyCOnA, []*biz.DeviceInfo{gpuC, gpuB}, nil, map[string]biz.PodOwnerMeta{
		"worker-uid": workerPod,
		"second-uid": {
			PodUID: "second-uid", Namespace: "work", Name: "worker-1", NodeName: "node-a", ConfirmedNodeUID: "uid-a",
			Phase: string(corev1.PodRunning), HasReady: true, PodReady: true, HAMiAssigned: true, AllocationUnconfirmed: true, Owner: ownerRef,
			Containers: []biz.PodContainerSummary{{Name: "app", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}, nil, nil)
	listOnlyC, err := svcOnlyCOnA.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{DeviceId: "GPU-a"})
	if err != nil || len(listOnlyC.Items) != 1 || !listOnlyC.Items[0].ScopedAllocated.GetHasUnconfirmed() {
		t.Fatalf("other-card-only bare device_id = (%+v, %v), want scoped(GPU-a) gap=true", listOnlyC, err)
	}
}
