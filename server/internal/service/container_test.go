package service

import (
	"context"
	"strings"
	"testing"

	"github.com/go-kratos/kratos/v2/log"
	"google.golang.org/protobuf/encoding/protojson"
	pb "vgpu/api/v1"
	"vgpu/internal/biz"
)

func TestMatchesWorkloadName(t *testing.T) {
	tests := []struct {
		name    string
		podName string
		filter  string
		want    bool
	}{
		{
			name:    "empty filter matches all",
			podName: "demo-workload-abc",
			want:    true,
		},
		{
			name:    "partial pod name matches",
			podName: "demo-workload-abc",
			filter:  "demo-workload",
			want:    true,
		},
		{
			name:    "unrelated name does not match",
			podName: "demo-workload-abc",
			filter:  "worker",
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := matchesWorkloadName(tt.podName, "inference-container", tt.filter); got != tt.want {
				t.Fatalf("matchesWorkloadName() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetAllContainersMatchesPodOrContainerName(t *testing.T) {
	containers := []*biz.Container{
		{
			Name:     "inference-container",
			PodName:  "training-job-abc",
			Status:   biz.ContainerStatusSuccess,
			PodUID:   "pod-1",
			NodeName: "node-1",
			ContainerDevices: biz.ContainerDevices{
				{UUID: "device-1"},
			},
		},
	}
	service := NewContainerService(
		biz.NewNodeUsecase(&containerTestNodeRepo{}, log.DefaultLogger),
		biz.NewPodUseCase(&containerTestPodRepo{containers: containers}, log.DefaultLogger),
	)

	for _, filter := range []string{"training-job", "inference-container"} {
		reply, err := service.GetAllContainers(context.Background(), &pb.GetAllContainersReq{
			Filters: &pb.GetAllContainersReq_Filters{Name: filter},
		})
		if err != nil {
			t.Fatalf("GetAllContainers(%q): %v", filter, err)
		}
		if len(reply.Items) != 1 {
			t.Fatalf("GetAllContainers(%q) returned %d items, want 1", filter, len(reply.Items))
		}
	}
}

func TestGetAllContainersMarksUnknownAscendCoreAllocation(t *testing.T) {
	containers := []*biz.Container{{
		Name: "worker", PodName: "ascend-job", Status: biz.ContainerStatusSuccess, PodUID: "pod-1", NodeName: "node-1",
		ContainerDevices: biz.ContainerDevices{{UUID: "ascend-0", Type: "Ascend910B4", Usedmem: 4096, CoreAllocationUnknown: true}},
	}}
	service := NewContainerService(
		biz.NewNodeUsecase(&containerTestNodeRepo{}, log.DefaultLogger),
		biz.NewPodUseCase(&containerTestPodRepo{containers: containers}, log.DefaultLogger),
	)

	reply, err := service.GetAllContainers(context.Background(), &pb.GetAllContainersReq{})
	if err != nil {
		t.Fatalf("GetAllContainers() error = %v", err)
	}
	if len(reply.Items) != 1 || reply.Items[0].AllocatedCoresKnown == nil || reply.Items[0].GetAllocatedCoresKnown() {
		t.Fatalf("allocated core presence = %#v, want explicit unknown", reply.Items)
	}
	if reply.Items[0].AllocatedMem != 4096 || len(reply.Items[0].DeviceIds) != 1 {
		t.Fatalf("unknown core must preserve device and memory allocation: %#v", reply.Items[0])
	}
	encoded, err := protojson.Marshal(reply.Items[0])
	if err != nil {
		t.Fatalf("marshal reply: %v", err)
	}
	if !strings.Contains(string(encoded), `"allocatedCoresKnown":false`) {
		t.Fatalf("optional false presence was lost in JSON: %s", encoded)
	}
}

func TestContainerServicePreservesResourceLimits(t *testing.T) {
	cpu := 2.5
	mem := int64(4294967296)
	containers := []*biz.Container{{
		Name: "worker", PodName: "limited-pod", Status: biz.ContainerStatusSuccess, PodUID: "pod-limited", NodeName: "node-1",
		CPULimitCores: &cpu, MemoryLimitBytes: &mem,
		ContainerDevices: biz.ContainerDevices{{UUID: "gpu-0", Usedcores: 50, Usedmem: 4096}},
	}}
	svc := NewContainerService(
		biz.NewNodeUsecase(&containerTestNodeRepo{}, log.DefaultLogger),
		biz.NewPodUseCase(&telemetryTestPodRepo{containerTestPodRepo: containerTestPodRepo{containers: containers}}, log.DefaultLogger),
	)

	listReply, err := svc.GetAllContainers(context.Background(), &pb.GetAllContainersReq{})
	if err != nil || len(listReply.Items) != 1 {
		t.Fatalf("GetAllContainers() = %v, %v", listReply, err)
	}
	if listReply.Items[0].GetCpuLimitCores() != cpu || listReply.Items[0].GetMemoryLimitBytes() != mem {
		t.Fatalf("list limits = (%v, %v), want (%v, %v)", listReply.Items[0].CpuLimitCores, listReply.Items[0].MemoryLimitBytes, cpu, mem)
	}

	detailReply, err := svc.GetContainer(context.Background(), &pb.GetContainerReq{PodUid: "pod-limited", Name: "worker"})
	if err != nil {
		t.Fatalf("GetContainer() error = %v", err)
	}
	if detailReply.GetCpuLimitCores() != cpu || detailReply.GetMemoryLimitBytes() != mem {
		t.Fatalf("detail limits = (%v, %v), want (%v, %v)", detailReply.CpuLimitCores, detailReply.MemoryLimitBytes, cpu, mem)
	}
}

type containerTestPodRepo struct {
	containers []*biz.Container
}

func (r *containerTestPodRepo) NodeHolders(_ context.Context, node, uid string) (biz.NodeHolders, error) {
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

func (r *containerTestPodRepo) ListAll(context.Context) ([]*biz.Container, error) {
	return r.containers, nil
}

func (r *containerTestPodRepo) FindOne(context.Context, string, string) (*biz.Container, error) {
	return nil, nil
}

type containerTestNodeRepo struct{ nodes []*biz.Node }

func (r *containerTestNodeRepo) ListAll(context.Context) ([]*biz.Node, error) {
	return r.nodes, nil
}

func (r *containerTestNodeRepo) GetNode(context.Context, string) (*biz.Node, error) {
	return nil, nil
}

func (r *containerTestNodeRepo) ListAllDevices(context.Context) ([]*biz.DeviceInfo, error) {
	return nil, nil
}

func (r *containerTestNodeRepo) FindDeviceByAliasId(aliasID string) (*biz.DeviceInfo, error) {
	return &biz.DeviceInfo{Id: aliasID, AliasId: aliasID}, nil
}

type containerIndexedNodeRepo struct {
	devices         []*biz.DeviceInfo
	listDevicesErr  error
	listCalls       int
	findByAliasCall int
}

func (r *containerIndexedNodeRepo) ListAll(context.Context) ([]*biz.Node, error) { return nil, nil }
func (r *containerIndexedNodeRepo) GetNode(context.Context, string) (*biz.Node, error) {
	return nil, nil
}
func (r *containerIndexedNodeRepo) ListAllDevices(context.Context) ([]*biz.DeviceInfo, error) {
	r.listCalls++
	if r.listDevicesErr != nil {
		return nil, r.listDevicesErr
	}
	return r.devices, nil
}
func (r *containerIndexedNodeRepo) FindDeviceByAliasId(string) (*biz.DeviceInfo, error) {
	r.findByAliasCall++
	return nil, context.Canceled
}

func TestContainerDeviceIndexScopesByNodeUIDAndAvoidsAmbiguousFallback(t *testing.T) {
	nodeRepo := &containerIndexedNodeRepo{
		devices: []*biz.DeviceInfo{
			{Id: "GPU-node-a", AliasId: "shared-alias", NodeUid: "uid-a", Provider: biz.NvidiaGPUDevice},
			{Id: "GPU-node-b", AliasId: "shared-alias", NodeUid: "uid-b", Provider: biz.NvidiaGPUDevice},
			{Id: "DCU-unique", AliasId: "unique-alias", NodeUid: "uid-a", Provider: biz.HygonGPUDevice},
		},
	}
	podRepo := &containerTestPodRepo{
		containers: []*biz.Container{
			{
				Name: "c-uid-a", PodName: "p-a", PodUID: "pod-a", Namespace: "ns", NodeUID: "uid-a",
				ContainerDevices: biz.ContainerDevices{{UUID: "shared-alias", Vendor: "raw-v", Usedmem: 1024, Usedcores: 10}},
			},
			{
				Name: "c-stale-uid", PodName: "p-stale", PodUID: "pod-stale", Namespace: "ns", NodeUID: "uid-gone",
				ContainerDevices: biz.ContainerDevices{{UUID: "shared-alias", Vendor: "raw-v", Usedmem: 1024, Usedcores: 10}},
			},
			{
				Name: "c-no-uid-conflict", PodName: "p-conflict", PodUID: "pod-conflict", Namespace: "ns",
				ContainerDevices: biz.ContainerDevices{{UUID: "shared-alias", Vendor: "raw-v", Usedmem: 1024, Usedcores: 10}},
			},
			{
				Name: "c-no-uid-unique", PodName: "p-unique", PodUID: "pod-unique", Namespace: "ns",
				ContainerDevices: biz.ContainerDevices{{UUID: "unique-alias", Vendor: "raw-v", Usedmem: 1024, Usedcores: 10}},
			},
		},
	}
	svc := NewContainerService(
		biz.NewNodeUsecase(nodeRepo, log.DefaultLogger),
		biz.NewPodUseCase(podRepo, log.DefaultLogger),
	)

	reply, err := svc.GetAllContainers(context.Background(), &pb.GetAllContainersReq{})
	if err != nil {
		t.Fatalf("GetAllContainers failed: %v", err)
	}
	if nodeRepo.listCalls != 1 || nodeRepo.findByAliasCall != 0 {
		t.Fatalf("listCalls=%d findByAliasCall=%d, want 1 and 0", nodeRepo.listCalls, nodeRepo.findByAliasCall)
	}
	byName := map[string]*pb.ContainerReply{}
	for _, item := range reply.Items {
		byName[item.Name] = item
	}
	if got := byName["c-uid-a"]; len(got.DeviceIds) != 1 || got.DeviceIds[0] != "GPU-node-a" || got.Vendor != biz.NvidiaGPUDevice {
		t.Fatalf("c-uid-a = %+v, want GPU-node-a / NVIDIA", got)
	}
	if got := byName["c-stale-uid"]; len(got.DeviceIds) != 1 || got.DeviceIds[0] != "shared-alias" || got.Vendor != "raw-v" {
		t.Fatalf("c-stale-uid must not cross node generations: %+v", got)
	}
	if got := byName["c-no-uid-conflict"]; len(got.DeviceIds) != 1 || got.DeviceIds[0] != "shared-alias" || got.Vendor != "raw-v" {
		t.Fatalf("c-no-uid-conflict must preserve raw identity on conflict: %+v", got)
	}
	if got := byName["c-no-uid-unique"]; len(got.DeviceIds) != 1 || got.DeviceIds[0] != "DCU-unique" || got.Vendor != biz.HygonGPUDevice {
		t.Fatalf("c-no-uid-unique = %+v, want DCU-unique / DCU", got)
	}

	// DeviceId filter works identically on indexed resolution.
	filtered, err := svc.GetAllContainers(context.Background(), &pb.GetAllContainersReq{
		Filters: &pb.GetAllContainersReq_Filters{DeviceId: "GPU-node-a"},
	})
	if err != nil || len(filtered.Items) != 1 || filtered.Items[0].Name != "c-uid-a" {
		t.Fatalf("filtered DeviceId=GPU-node-a = (%+v, %v), want [c-uid-a]", filtered.GetItems(), err)
	}

	// Device listing error falls back to raw UUID and vendor without failing the list.
	nodeRepo.listDevicesErr = context.DeadlineExceeded
	fallbackReply, err := svc.GetAllContainers(context.Background(), &pb.GetAllContainersReq{})
	if err != nil || len(fallbackReply.Items) != 4 {
		t.Fatalf("fallback GetAllContainers = (len=%d, err=%v), want 4 items", len(fallbackReply.GetItems()), err)
	}
}
