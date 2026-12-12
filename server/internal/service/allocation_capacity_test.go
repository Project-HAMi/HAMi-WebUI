package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/log"
	pb "vgpu/api/v1"
	"vgpu/internal/biz"
)

func TestAllocationCapacityUsesDeviceDevcoreDenominator(t *testing.T) {
	device1 := &biz.DeviceInfo{
		Id:       "GPU-1",
		AliasId:  "GPU-1",
		Count:    1,
		Devmem:   65536,
		Devcore:  200,
		NodeName: "node-a",
		NodeUid:  "node-uid-a",
	}
	device2 := &biz.DeviceInfo{
		Id:       "GPU-2",
		AliasId:  "GPU-2",
		Count:    2,
		Devmem:   32768,
		Devcore:  300,
		NodeName: "node-a",
		NodeUid:  "node-uid-a",
	}
	nodeRepo := &capacityTestNodeRepo{
		nodes:   []*biz.Node{{Name: "node-a", Uid: "node-uid-a", Devices: []*biz.DeviceInfo{device1, device2}}},
		devices: []*biz.DeviceInfo{device1, device2},
	}
	podRepo := &capacityTestPodRepo{}
	nodeUsecase := biz.NewNodeUsecase(nodeRepo, log.DefaultLogger)
	podUsecase := biz.NewPodUseCase(podRepo, log.DefaultLogger)
	nodeService := NewNodeService(nodeUsecase, podUsecase, nil)
	cardService := NewCardService(nodeUsecase, podUsecase, nil)

	nodes, err := nodeService.GetAllNodes(
		context.Background(),
		&pb.GetAllNodesReq{Filters: &pb.GetAllNodesReq_Filters{}},
	)
	if err != nil {
		t.Fatalf("GetAllNodes: %v", err)
	}
	if len(nodes.List) != 1 {
		t.Fatalf("GetAllNodes returned %d nodes, want 1", len(nodes.List))
	}
	assertCapacity(t, "node list", nodes.List[0].GetCoreTotal(), nodes.List[0].GetMemoryTotal(), 500, 98304)

	node, err := nodeService.GetNode(context.Background(), &pb.GetNodeReq{Uid: "node-uid-a"})
	if err != nil {
		t.Fatalf("GetNode: %v", err)
	}
	assertCapacity(t, "node detail", node.GetCoreTotal(), node.GetMemoryTotal(), 500, 98304)

	cards, err := cardService.GetAllGPUs(
		context.Background(),
		&pb.GetAllGpusReq{Filters: &pb.GetAllGpusReq_Filters{}},
	)
	if err != nil {
		t.Fatalf("GetAllGPUs: %v", err)
	}
	if len(cards.List) != 2 {
		t.Fatalf("GetAllGPUs returned %d cards, want 2", len(cards.List))
	}
	assertCapacity(t, "first card list", cards.List[0].CoreTotal, cards.List[0].MemoryTotal, 200, 65536)
	assertCapacity(t, "second card list", cards.List[1].CoreTotal, cards.List[1].MemoryTotal, 300, 32768)

	card, err := cardService.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "GPU-2"})
	if err != nil {
		t.Fatalf("GetGPU: %v", err)
	}
	assertCapacity(t, "card detail", card.CoreTotal, card.MemoryTotal, 300, 32768)
}

func assertCapacity(t *testing.T, scope string, core, memory, wantCore, wantMemory int32) {
	t.Helper()
	if core != wantCore || memory != wantMemory {
		t.Fatalf("%s capacity = core:%d memory:%d, want core:%d memory:%d", scope, core, memory, wantCore, wantMemory)
	}
}

type capacityTestNodeRepo struct {
	nodes   []*biz.Node
	devices []*biz.DeviceInfo
}

func (r *capacityTestNodeRepo) ListAll(context.Context) ([]*biz.Node, error) {
	return r.nodes, nil
}

func (r *capacityTestNodeRepo) GetNode(context.Context, string) (*biz.Node, error) {
	return r.nodes[0], nil
}

func (r *capacityTestNodeRepo) ListAllDevices(context.Context) ([]*biz.DeviceInfo, error) {
	return r.devices, nil
}

func (r *capacityTestNodeRepo) FindDeviceByAliasId(aliasID string) (*biz.DeviceInfo, error) {
	for _, device := range r.devices {
		if device.AliasId == aliasID {
			return device, nil
		}
	}
	return nil, nil
}

type capacityTestPodRepo struct {
	containers []*biz.Container
	err        error
}

func (r *capacityTestPodRepo) NodeHolders(_ context.Context, node, uid string) (biz.NodeHolders, error) {
	if r.err != nil {
		return biz.NodeHolders{}, r.err
	}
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

func (r *capacityTestPodRepo) ListAll(context.Context) ([]*biz.Container, error) {
	return r.containers, r.err
}

func (*capacityTestPodRepo) FindOne(context.Context, string, string) (*biz.Container, error) {
	return nil, nil
}

func TestGetGPUValidationNotFoundAndLargeScaleAggregation(t *testing.T) {
	dev := &biz.DeviceInfo{
		Id:       "GPU-LARGE",
		AliasId:  "GPU-LARGE",
		Count:    200,
		Devmem:   81920,
		Devcore:  100,
		NodeName: "node-a",
		NodeUid:  "node-uid-a",
		Provider: biz.NvidiaGPUDevice,
	}
	containers := make([]*biz.Container, 0, 150)
	for i := 0; i < 150; i++ {
		containers = append(containers, &biz.Container{
			Name:     fmt.Sprintf("worker-%d", i),
			PodUID:   fmt.Sprintf("pod-%d", i),
			NodeName: "node-a",
			NodeUID:  "node-uid-a",
			ContainerDevices: biz.ContainerDevices{{
				UUID:      "GPU-LARGE",
				Usedcores: 1,
				Usedmem:   256,
			}},
		})
	}
	nodeRepo := &capacityTestNodeRepo{
		nodes:   []*biz.Node{{Name: "node-a", Uid: "node-uid-a", Devices: []*biz.DeviceInfo{dev}}},
		devices: []*biz.DeviceInfo{dev},
	}
	podRepo := &capacityTestPodRepo{containers: containers}
	nodeUsecase := biz.NewNodeUsecase(nodeRepo, log.DefaultLogger)
	podUsecase := biz.NewPodUseCase(podRepo, log.DefaultLogger)
	nodeService := NewNodeService(nodeUsecase, podUsecase, nil)
	cardService := NewCardService(nodeUsecase, podUsecase, nil)

	if _, err := cardService.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "   "}); kratoserrors.FromError(err).GetCode() != 400 {
		t.Fatalf("expected 400 INVALID_ARGUMENT, got %v", err)
	}
	if _, err := cardService.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "GPU-MISSING"}); kratoserrors.FromError(err).GetCode() != 404 || kratoserrors.FromError(err).GetReason() != "RESOURCE_GPU_NOT_FOUND" {
		t.Fatalf("expected 404 RESOURCE_GPU_NOT_FOUND, got %v", err)
	}

	// Verify server-side aggregation beyond 100 containers across GetGPU, GetAllGPUs, and GetAllNodes.
	gpu, err := cardService.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "GPU-LARGE"})
	if err != nil || gpu.VgpuUsed != 150 || gpu.CoreUsed != 150 || gpu.MemoryUsed != 150*256 {
		t.Fatalf("GetGPU large aggregation mismatch: err=%v gpu=%+v", err, gpu)
	}
	gpus, err := cardService.GetAllGPUs(context.Background(), &pb.GetAllGpusReq{})
	if err != nil || len(gpus.List) != 1 || gpus.List[0].VgpuUsed != 150 || gpus.List[0].CoreUsed != 150 || gpus.List[0].MemoryUsed != 150*256 {
		t.Fatalf("GetAllGPUs large aggregation mismatch: err=%v list=%+v", err, gpus)
	}
	nodes, err := nodeService.GetAllNodes(context.Background(), &pb.GetAllNodesReq{})
	if err != nil || len(nodes.List) != 1 || nodes.List[0].GetVgpuUsed() != 150 || nodes.List[0].GetCoreUsed() != 150 || nodes.List[0].GetMemoryUsed() != 150*256 {
		t.Fatalf("GetAllNodes large aggregation mismatch: err=%v nodes=%+v", err, nodes)
	}

	podRepo.err = errors.New("container store failed")
	if _, err := cardService.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "GPU-LARGE"}); err == nil {
		t.Fatal("expected GetGPU to propagate ListAll error")
	}
}

type initReservationPodRepo struct {
	holders biz.NodeHolders
}

func (r *initReservationPodRepo) NodeHolders(_ context.Context, _, _ string) (biz.NodeHolders, error) {
	return r.holders, nil
}
func (*initReservationPodRepo) ListAll(context.Context) ([]*biz.Container, error) { return nil, nil }
func (*initReservationPodRepo) FindOne(context.Context, string, string) (*biz.Container, error) {
	return nil, nil
}

func TestCardListIncludesInitContainerReservationsLikeCardDetail(t *testing.T) {
	dev := &biz.DeviceInfo{
		Id:       "GPU-INIT",
		AliasId:  "GPU-INIT",
		Count:    4,
		Devmem:   16384,
		Devcore:  200,
		NodeName: "node-init",
		NodeUid:  "uid-init",
		Provider: biz.NvidiaGPUDevice,
	}
	nodeRepo := &capacityTestNodeRepo{
		nodes:   []*biz.Node{{Name: "node-init", Uid: "uid-init", Devices: []*biz.DeviceInfo{dev}}},
		devices: []*biz.DeviceInfo{dev},
	}
	podRepo := &initReservationPodRepo{
		holders: biz.NodeHolders{
			Reservations: map[string]biz.DeviceReservation{
				"GPU-INIT": {Slots: 1, Cores: 50, MemoryMiB: 8192, HasInit: true},
			},
		},
	}
	cardService := NewCardService(
		biz.NewNodeUsecase(nodeRepo, log.DefaultLogger),
		biz.NewPodUseCase(podRepo, log.DefaultLogger),
		nil,
	)

	list, err := cardService.GetAllGPUs(context.Background(), &pb.GetAllGpusReq{})
	if err != nil || len(list.List) != 1 {
		t.Fatalf("GetAllGPUs() = (%+v, %v), want 1 card", list, err)
	}
	detail, err := cardService.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "GPU-INIT"})
	if err != nil {
		t.Fatalf("GetGPU() error = %v", err)
	}
	item := list.List[0]
	if item.VgpuUsed != detail.VgpuUsed || item.CoreUsed != detail.CoreUsed || item.MemoryUsed != detail.MemoryUsed ||
		item.CoreTotal != detail.CoreTotal || item.GetHasInitReservation() != detail.GetHasInitReservation() || !item.GetHasInitReservation() {
		t.Fatalf("card list (%+v) diverged from card detail (%+v)", item, detail)
	}
}
