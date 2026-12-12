package service

import (
	"context"
	"fmt"
	"io"
	"math"
	"math/big"
	"strconv"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	obsv1 "vgpu/api/observability/v1"
	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/resourceview"
)

type splitTestNodeRepo struct {
	containerTestNodeRepo
	devices []*biz.DeviceInfo
}

func (r *splitTestNodeRepo) ListAllDevices(context.Context) ([]*biz.DeviceInfo, error) {
	return r.devices, nil
}

func TestSplitRepliesCarryEveryMIGField(t *testing.T) {
	profile := biz.MigProfile{Name: "3g.40gb", MemoryMB: 40192, SliceCount: 3, Core: 43, Placements: []biz.MigPlacement{{Start: 0, Size: 4}, {Start: 4, Size: 4}}}
	nodes := &splitTestNodeRepo{devices: []*biz.DeviceInfo{{
		Id: "GPU-M", AliasId: "GPU-M", Type: "NVIDIA A100", Mode: "mig", Provider: biz.NvidiaGPUDevice, MigProfiles: []biz.MigProfile{profile},
	}}}
	containers := []*biz.Container{{Name: "worker", PodUID: "pod-1", Status: biz.ContainerStatusSuccess, ContainerDevices: biz.ContainerDevices{
		{UUID: "GPU-M", Type: "NVIDIA", Usedmem: 40192, Usedcores: 43, Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeMig, Template: "3g.40gb", MigPlacement: biz.MigPlacement{Start: 4, Size: 4}},
		{UUID: "GPU-C", Type: "NVIDIA", Usedmem: 4096, Usedcores: 30, Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeSoft},
	}}}
	pods := biz.NewPodUseCase(&containerTestPodRepo{containers: containers}, log.DefaultLogger)
	nodeUsecase := biz.NewNodeUsecase(nodes, log.DefaultLogger)

	cards := NewCardService(nodeUsecase, pods, nil)
	gpu, err := cards.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "GPU-M"})
	if err != nil {
		t.Fatal(err)
	}
	if gpu.Mode != "mig" || len(gpu.MigProfiles) != 1 {
		t.Fatalf("GetGPU = %+v", gpu)
	}
	if got := gpu.MigProfiles[0]; got.Name != "3g.40gb" || got.MemoryMb != 40192 || got.SliceCount != 3 || got.Core != 43 ||
		len(got.Placements) != 2 || got.Placements[1].Start != 4 || got.Placements[1].Size != 4 {
		t.Fatalf("profile = %+v", got)
	}

	service := NewContainerService(nodeUsecase, pods)
	reply, err := service.GetAllContainers(context.Background(), &pb.GetAllContainersReq{})
	if err != nil || len(reply.Items) != 1 || len(reply.Items[0].Devices) != 2 {
		t.Fatalf("GetAllContainers = %v, %v", reply, err)
	}
	mig, soft := reply.Items[0].Devices[0], reply.Items[0].Devices[1]
	if mig.AllocationShape != biz.SplitShapeMig || mig.Template != "3g.40gb" || mig.GetMigStart() != 4 || mig.GetMigSize() != 4 || mig.MigStart == nil {
		t.Fatalf("MIG device = %+v", mig)
	}
	if soft.AllocationShape != biz.SplitShapeSoft || soft.MigStart != nil || soft.MigSize != nil {
		t.Fatalf("HAMi-core device = %+v", soft)
	}
}

func TestUnknownShapesSayWhy(t *testing.T) {
	containers := []*biz.Container{
		{Name: "broken", PodUID: "pod-1", Status: biz.ContainerStatusSuccess, ContainerDevices: biz.ContainerDevices{
			{UUID: "GPU-M", Type: "NVIDIA", Usedmem: 5120, Usedcores: 14, Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeUnknown, ShapeReason: "mig_reservation_invalid"},
		}},
		{Name: "mixed", PodUID: "pod-2", Status: biz.ContainerStatusSuccess, ContainerDevices: biz.ContainerDevices{
			{UUID: "GPU-M", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeUnknown, ShapeReason: "mig_reservation_missing"},
			{UUID: "GPU-C", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeSoft},
		}},
		{Name: "two-reasons", PodUID: "pod-4", Status: biz.ContainerStatusSuccess, ContainerDevices: biz.ContainerDevices{
			{UUID: "GPU-M", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeUnknown, ShapeReason: "mig_reservation_missing"},
			{UUID: "GPU-N", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Shape: biz.SplitShapeUnknown, ShapeReason: "device_mode_unknown"},
		}},
		{Name: "ambiguous", PodUID: "pod-3", Status: biz.ContainerStatusSuccess, ContainerDevices: biz.ContainerDevices{
			{UUID: "NPU-A", Type: "Ascend910B3", Vendor: biz.AscendGPUDevice, Shape: biz.SplitShapeUnknown, CoreAllocationUnknown: true, CoreReason: "mode_ambiguous"},
		}},
	}
	service := NewContainerService(
		biz.NewNodeUsecase(&containerTestNodeRepo{}, log.DefaultLogger),
		biz.NewPodUseCase(&containerTestPodRepo{containers: containers}, log.DefaultLogger),
	)
	reply, err := service.GetAllContainers(context.Background(), &pb.GetAllContainersReq{})
	if err != nil || len(reply.Items) != 4 {
		t.Fatalf("GetAllContainers = %v, %v", reply, err)
	}
	byName := map[string]*pb.ContainerReply{}
	for _, item := range reply.Items {
		byName[item.Name] = item
	}
	if item := byName["broken"]; item.AllocationShape != biz.SplitShapeUnknown || item.AllocationShapeReason != "mig_reservation_invalid" ||
		item.Devices[0].AllocationShapeReason != "mig_reservation_invalid" || !item.GetAllocatedCoresKnown() {
		t.Fatalf("broken = %+v", item)
	}
	// Devices that disagree leave the container's shape, and so its reason, empty.
	if item := byName["mixed"]; item.AllocationShape != "" || item.AllocationShapeReason != "" || item.Devices[0].AllocationShapeReason != "mig_reservation_missing" {
		t.Fatalf("mixed = %+v", item)
	}
	// One reason cannot speak for devices that give different ones.
	if item := byName["two-reasons"]; item.AllocationShape != biz.SplitShapeUnknown || item.AllocationShapeReason != "" ||
		item.Devices[1].AllocationShapeReason != "device_mode_unknown" {
		t.Fatalf("two-reasons = %+v", item)
	}
	if device := byName["ambiguous"].Devices[0]; device.AllocatedCoresReason != "mode_ambiguous" || device.GetAllocatedCoresKnown() {
		t.Fatalf("ambiguous device = %+v", device)
	}
	if device := byName["broken"].Devices[0]; device.AllocatedCoresReason != "" {
		t.Fatalf("a known share carries a reason: %+v", device)
	}
}

func TestMIGDevicesExitSoftQuotaComputeAllocationAcrossOverviewAndNodes(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	known := func() *obsv1.FieldState { return &obsv1.FieldState{State: resourceview.Known} }
	migCap := resource.MustParse("80Gi")
	migAlloc := resource.MustParse("70Gi")
	softCap := resource.MustParse("40Gi")
	softAlloc := resource.MustParse("20Gi")
	one := resource.MustParse("1")
	half := resource.MustParse("0.5")
	overOne := resource.MustParse("1.05")

	migID := resourceview.DeviceIdentity{Node: "node-1", NodeUID: "uid-1", Provider: biz.NvidiaGPUDevice, DeviceID: "GPU-MIG"}
	softID := resourceview.DeviceIdentity{Node: "node-1", NodeUID: "uid-1", Provider: biz.NvidiaGPUDevice, DeviceID: "GPU-SOFT"}
	completeOcc := &obsv1.Coverage{
		Entity:   "occupancy",
		Observed: 1,
		Total:    proto.Int32(1),
		Complete: true,
		Sources:  []*obsv1.SourceState{{Source: "hami", State: resourceview.Known}},
	}
	migDev := resourceview.Device{
		Identity:             migID,
		Kind:                 "physical",
		Vendor:               "nvidia",
		Mode:                 "mig",
		Configured:           proto.Bool(true),
		SlotsCapacity:        resourceview.Quantity{Value: resource.NewQuantity(7, resource.DecimalSI), Unit: "slots", State: known()},
		ComputeCapacityShare: resourceview.Quantity{Value: &one, Unit: "share", State: known()},
		MemoryCapacityBytes:  resourceview.Quantity{Value: &migCap, Unit: "bytes", State: known()},
		AllocationCoverage:   completeOcc,
		EffectiveOccupancies: []resourceview.EffectiveOccupancy{{
			Device:                migID,
			PodUID:                "mig-pod-1",
			Source:                "hami",
			SlotsAllocated:        resourceview.Quantity{Value: resource.NewQuantity(7, resource.DecimalSI), Unit: "slots", State: known()},
			ComputeAllocatedShare: resourceview.Quantity{Value: &overOne, Unit: "share", State: known()},
			MemoryAllocatedBytes:  resourceview.Quantity{Value: &migAlloc, Unit: "bytes", State: known()},
		}},
		States: map[string]*obsv1.FieldState{"kind": known(), "mode": known(), "allocations": known()},
	}
	softDev := resourceview.Device{
		Identity:             softID,
		Kind:                 "physical",
		Vendor:               "nvidia",
		Mode:                 "hami-core",
		Configured:           proto.Bool(true),
		SlotsCapacity:        resourceview.Quantity{Value: resource.NewQuantity(10, resource.DecimalSI), Unit: "slots", State: known()},
		ComputeCapacityShare: resourceview.Quantity{Value: &one, Unit: "share", State: known()},
		MemoryCapacityBytes:  resourceview.Quantity{Value: &softCap, Unit: "bytes", State: known()},
		AllocationCoverage:   completeOcc,
		EffectiveOccupancies: []resourceview.EffectiveOccupancy{{
			Device:                softID,
			PodUID:                "soft-pod-1",
			Source:                "hami",
			SlotsAllocated:        resourceview.Quantity{Value: resource.NewQuantity(1, resource.DecimalSI), Unit: "slots", State: known()},
			ComputeAllocatedShare: resourceview.Quantity{Value: &half, Unit: "share", State: known()},
			MemoryAllocatedBytes:  resourceview.Quantity{Value: &softAlloc, Unit: "bytes", State: known()},
		}},
		States: map[string]*obsv1.FieldState{"kind": known(), "mode": known(), "allocations": known()},
	}

	// 1. Mixed cluster (1 MIG + 1 HAMi-core): MIG exits soft compute ratio while staying in memory allocation.
	mixedSnap := resourceview.Snapshot{
		At:             now,
		NodeCoverage:   &obsv1.Coverage{Entity: "node", Observed: 1, Total: proto.Int32(1), Complete: true},
		DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 2, Total: proto.Int32(2), Complete: true},
		Nodes:          []resourceview.Node{{Name: "node-1", UID: "uid-1", DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 2, Total: proto.Int32(2), Complete: true}}},
		Devices:        []resourceview.Device{migDev, softDev},
	}
	overviewReply, err := NewOverviewService(resourceview.WithObservations(cardTestSnapshotSource{snap: mixedSnap}, cardObsReader{})).GetInventory(context.Background(), &obsv1.InventoryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	s := overviewReply.GetSummary()
	if s.GetComputeAllocatedRatio() != 0.5 || s.GetComputeCapacityRatio() != 1.0 {
		t.Fatalf("overview compute ratio = (%v / %v), want (0.5 / 1.0) excluding 105%% MIG", s.GetComputeAllocatedRatio(), s.GetComputeCapacityRatio())
	}
	if s.GetComputeAllocationDevices() != 1 || s.GetComputeAllocationMigExcluded() != 1 {
		t.Fatalf("overview compute coverage = (devices=%d, migExcluded=%d), want (1, 1)", s.GetComputeAllocationDevices(), s.GetComputeAllocationMigExcluded())
	}
	if s.GetMemoryAllocationDevices() != 2 {
		t.Fatalf("overview memory allocation devices = %d, want 2", s.GetMemoryAllocationDevices())
	}
	if s.UtilizationDevices != nil || s.MemoryUsageDevices != nil {
		t.Fatalf("overview telemetry coverage without observations = (%v, %v), want (nil, nil)", s.UtilizationDevices, s.MemoryUsageDevices)
	}
	wantMemAlloc := float64(migAlloc.Value() + softAlloc.Value())
	wantMemCap := float64(migCap.Value() + softCap.Value())
	if s.GetMemoryAllocatedBytes() != wantMemAlloc || s.GetMemoryCapacityBytes() != wantMemCap {
		t.Fatalf("overview memory = (%v / %v), want (%v / %v) including MIG", s.GetMemoryAllocatedBytes(), s.GetMemoryCapacityBytes(), wantMemAlloc, wantMemCap)
	}

	// Node inventory excludes MIG from compute allocation % while retaining memory allocation %.
	nodeSvc := NewNodeService(nil, nil, resourceview.WithObservations(cardTestSnapshotSource{snap: mixedSnap}, cardObsReader{}))
	nodeReply, err := nodeSvc.GetNode(context.Background(), &pb.GetNodeReq{Uid: "uid-1", UseResourceInventory: true})
	if err != nil {
		t.Fatal(err)
	}
	if nodeReply.GetCoreAllocationPercent() != 50 || nodeReply.GetCoreTotal() != 100 || nodeReply.GetCoreUsed() != 50 {
		t.Fatalf("node compute = (pct=%v, used=%d, total=%d), want (50, 50, 100)", nodeReply.CoreAllocationPercent, nodeReply.GetCoreUsed(), nodeReply.GetCoreTotal())
	}

	// 2. MIG-only cluster reports 0 included compute devices and 1 excluded MIG device with nil ratio.
	migOnlySnap := resourceview.Snapshot{
		At:             now,
		NodeCoverage:   &obsv1.Coverage{Entity: "node", Observed: 1, Total: proto.Int32(1), Complete: true},
		DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 1, Total: proto.Int32(1), Complete: true},
		Nodes:          []resourceview.Node{{Name: "node-1", UID: "uid-1", DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 1, Total: proto.Int32(1), Complete: true}}},
		Devices:        []resourceview.Device{migDev},
	}
	migOnlyReply, err := NewOverviewService(resourceview.WithObservations(cardTestSnapshotSource{snap: migOnlySnap}, cardObsReader{})).GetInventory(context.Background(), &obsv1.InventoryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	ms := migOnlyReply.GetSummary()
	if ms.ComputeAllocatedRatio != nil || ms.ComputeCapacityRatio != nil || ms.GetComputeAllocationDevices() != 0 || ms.GetComputeAllocationMigExcluded() != 1 {
		t.Fatalf("MIG-only summary = %+v, want nil compute ratios with devices=0 migExcluded=1", ms)
	}

	migOnlyNode, err := NewNodeService(nil, nil, resourceview.WithObservations(cardTestSnapshotSource{snap: migOnlySnap}, cardObsReader{})).GetNode(context.Background(), &pb.GetNodeReq{Uid: "uid-1", UseResourceInventory: true})
	if err != nil {
		t.Fatal(err)
	}
	if migOnlyNode.CoreAllocationPercent != nil || migOnlyNode.CoreTotal != nil || migOnlyNode.CoreUsed != nil {
		t.Fatalf("MIG-only node compute = %+v, want nil compute allocation fields", migOnlyNode)
	}

	// 3. Legacy buildNodeReply also excludes MIG cards from soft compute totals.
	legacyNodeSvc := NewNodeService(
		biz.NewNodeUsecase(&resourcesTestNodeRepo{}, log.NewStdLogger(io.Discard)),
		biz.NewPodUseCase(&resourcesTestPodRepo{}, log.NewStdLogger(io.Discard)),
		nil,
	)
	legacyReply := legacyNodeSvc.buildNodeReply(
		&biz.Node{
			Name: "node-1", Uid: "uid-1",
			Devices: []*biz.DeviceInfo{
				{Id: "GPU-MIG", AliasId: "GPU-MIG", NodeUid: "uid-1", Mode: "mig", Count: 7, Devcore: 100, Devmem: 81920},
				{Id: "GPU-SOFT", AliasId: "GPU-SOFT", NodeUid: "uid-1", Mode: "hami-core", Count: 10, Devcore: 100, Devmem: 40960},
			},
		},
		map[biz.DeviceReservationKey]biz.DeviceReservation{
			{NodeUID: "uid-1", DeviceID: "GPU-MIG"}:  {Slots: 7, Cores: 105, MemoryMiB: 71680},
			{NodeUID: "uid-1", DeviceID: "GPU-SOFT"}: {Slots: 1, Cores: 50, MemoryMiB: 20480},
		},
	)
	if legacyReply.GetCoreTotal() != 100 || legacyReply.GetCoreUsed() != 50 {
		t.Fatalf("legacy buildNodeReply compute = (%d / %d), want (50 / 100)", legacyReply.GetCoreUsed(), legacyReply.GetCoreTotal())
	}
}

func TestMIGWorkloadsExcludeRoundedCoresAndPreserveSoftClusterCapacity(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	known := func() *obsv1.FieldState { return &obsv1.FieldState{State: resourceview.Known} }
	migCap := resource.MustParse("80Gi")
	softCap := resource.MustParse("80Gi")
	softCoreCap := resource.MustParse("1")
	configured := true
	schedTrue := true
	schedFalse := false

	migDev := resourceview.Device{
		Identity:             resourceview.DeviceIdentity{Provider: "NVIDIA", Node: "node-1", NodeUID: "uid-1", DeviceID: "GPU-MIG"},
		Kind:                 "physical",
		Vendor:               "nvidia",
		Configured:           &configured,
		Mode:                 "mig",
		MemoryCapacityBytes:  resourceview.Quantity{Value: &migCap, State: known()},
		ComputeCapacityShare: resourceview.Quantity{State: &obsv1.FieldState{State: resourceview.Unknown, Reason: "mig_mode"}},
		States:               map[string]*obsv1.FieldState{"kind": known(), "mode": known()},
	}
	softDev := resourceview.Device{
		Identity:             resourceview.DeviceIdentity{Provider: "NVIDIA", Node: "node-1", NodeUID: "uid-1", DeviceID: "GPU-SOFT"},
		Kind:                 "physical",
		Vendor:               "nvidia",
		Configured:           &configured,
		Mode:                 "hami-core",
		MemoryCapacityBytes:  resourceview.Quantity{Value: &softCap, State: known()},
		ComputeCapacityShare: resourceview.Quantity{Value: &softCoreCap, State: known()},
		States:               map[string]*obsv1.FieldState{"kind": known(), "mode": known()},
	}
	snap := resourceview.Snapshot{
		At:             now,
		NodeCoverage:   &obsv1.Coverage{Entity: "node", Observed: 1, Total: proto.Int32(1), Complete: true},
		DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 2, Total: proto.Int32(2), Complete: true},
		Nodes: []resourceview.Node{{
			Name:           "node-1",
			UID:            "uid-1",
			Ready:          &schedTrue,
			Schedulable:    &schedFalse,
			DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 2, Total: proto.Int32(2), Complete: true},
		}},
		Devices: []resourceview.Device{migDev, softDev},
	}

	nodeRepo := &splitTestNodeRepo{devices: []*biz.DeviceInfo{
		{Id: "GPU-MIG", AliasId: "GPU-MIG", NodeName: "node-1", NodeUid: "uid-1", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA A100", Mode: "mig", Devmem: 81920, Devcore: 100, Health: true},
		{Id: "GPU-SOFT", AliasId: "GPU-SOFT", NodeName: "node-1", NodeUid: "uid-1", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA A100", Mode: "hami-core", Devmem: 81920, Devcore: 100, Health: true},
	}}
	migOwner := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "mig-infer", UID: "dep-mig"}
	softOwner := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "soft-train", UID: "dep-soft"}
	owners := map[string]biz.PodOwnerMeta{}
	containers := make([]*biz.Container, 0, 8)
	for i := 0; i < 7; i++ {
		uid := "pod-mig-" + string(rune('0'+i))
		containers = append(containers, &biz.Container{
			Name: "worker", PodUID: uid, PodName: uid, Namespace: "ns-mig", NodeName: "node-1", NodeUID: "uid-1",
			Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{
				UUID: "GPU-MIG", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Usedmem: 10240, Usedcores: 15,
				Shape: biz.SplitShapeMig, Template: "1g.10gb", MigPlacement: biz.MigPlacement{Start: int32(i), Size: 1},
			}},
		})
		owners[uid] = biz.PodOwnerMeta{
			PodUID: uid, Namespace: "ns-mig", Name: uid, NodeName: "node-1",
			Phase: "Running", HasReady: true, PodReady: true, HAMiAssigned: true, Owner: migOwner,
			Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		}
	}
	containers = append(containers, &biz.Container{
		Name: "trainer", PodUID: "pod-soft", PodName: "soft-0", Namespace: "ns-soft", NodeName: "node-1", NodeUID: "uid-1",
		Status: biz.ContainerStatusSuccess,
		ContainerDevices: biz.ContainerDevices{{
			UUID: "GPU-SOFT", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Usedmem: 20480, Usedcores: 50,
			Shape: biz.SplitShapeSoft,
		}},
	})
	owners["pod-soft"] = biz.PodOwnerMeta{
		PodUID: "pod-soft", Namespace: "ns-soft", Name: "soft-0", NodeName: "node-1",
		Phase: "Running", HasReady: true, PodReady: true, HAMiAssigned: true, Owner: softOwner,
		Containers: []biz.PodContainerSummary{{Name: "trainer", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
	}

	nodeUC := biz.NewNodeUsecase(nodeRepo, log.NewStdLogger(io.Discard))
	podUC := biz.NewPodUseCase(&wgTestPodRepo{containers: containers, owners: owners}, log.NewStdLogger(io.Discard))
	src := resourceview.WithObservations(cardTestSnapshotSource{snap: snap}, cardObsReader{})
	wlSvc := NewWorkloadService(NewContainerService(nodeUC, podUC), biz.NewSchedulingUsecase(&schedulingTestRepository{}), nil, src)

	reply, err := wlSvc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Sort: "compute", Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(reply.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(reply.Items))
	}
	if reply.Items[0].GetOwner().GetName() != "soft-train" || !reply.Items[0].GetAllocated().GetCoresKnown() || reply.Items[0].GetAllocated().GetComputeCores() != 50 {
		t.Fatalf("first compute-ranked workload = %+v, want soft-train with computeCores=50 coresKnown=true", reply.Items[0])
	}
	if reply.Items[1].GetOwner().GetName() != "mig-infer" || reply.Items[1].GetAllocated().GetCoresKnown() || reply.Items[1].GetAllocated().ComputeCores != nil || reply.Items[1].GetAllocated().GetMemoryMib() != 71680 {
		t.Fatalf("second workload = %+v, want mig-infer with coresKnown=false computeCores=nil memory=71680", reply.Items[1])
	}
	if cap := reply.GetClusterCapacity(); cap == nil || cap.GetComputeCores() != 100 || cap.GetMemoryMib() != 163840 {
		t.Fatalf("clusterCapacity = %+v, want computeCores=100 memoryMib=163840", cap)
	}
	nsByName := map[string]*pb.WorkloadNamespaceAllocation{}
	for _, ns := range reply.GetNamespaceAllocations() {
		nsByName[ns.GetNamespace()] = ns
	}
	if nsMig := nsByName["ns-mig"]; nsMig == nil || nsMig.GetMemoryMib() != 71680 || nsMig.GetComputeCores() != 0 || !nsMig.GetCoresKnown() {
		t.Fatalf("ns-mig allocation = %+v, want memory=71680 computeCores=0 coresKnown=true", nsMig)
	}
	if nsSoft := nsByName["ns-soft"]; nsSoft == nil || nsSoft.GetComputeCores() != 50 || !nsSoft.GetCoresKnown() {
		t.Fatalf("ns-soft allocation = %+v, want computeCores=50 coresKnown=true", nsSoft)
	}

	// A workload combining soft-quota and MIG reservations retains its soft-quota compute
	// total in compute rankings while excluding the MIG slice contribution.
	mixedOwner := &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "mixed-sts", UID: "sts-mixed"}
	mixedContainers := []*biz.Container{
		{
			Name: "soft-c", PodUID: "pod-mixed-0", PodName: "mixed-sts-0", Namespace: "ns-mixed", NodeName: "node-1", NodeUID: "uid-1",
			Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{
				UUID: "GPU-SOFT", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Usedmem: 10240, Usedcores: 50, Shape: biz.SplitShapeSoft,
			}},
		},
		{
			Name: "mig-c", PodUID: "pod-mixed-1", PodName: "mixed-sts-1", Namespace: "ns-mixed", NodeName: "node-1", NodeUID: "uid-1",
			Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{
				UUID: "GPU-MIG", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Usedmem: 10240, Usedcores: 15,
				Shape: biz.SplitShapeMig, Template: "1g.10gb", MigPlacement: biz.MigPlacement{Start: 0, Size: 1},
			}},
		},
		{
			Name: "small-c", PodUID: "pod-small", PodName: "small-0", Namespace: "ns-mixed", NodeName: "node-1", NodeUID: "uid-1",
			Status: biz.ContainerStatusSuccess,
			ContainerDevices: biz.ContainerDevices{{
				UUID: "GPU-SOFT", Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice, Usedmem: 4096, Usedcores: 20, Shape: biz.SplitShapeSoft,
			}},
		},
	}
	mixedOwners := map[string]biz.PodOwnerMeta{
		"pod-mixed-0": {
			PodUID: "pod-mixed-0", Namespace: "ns-mixed", Name: "mixed-sts-0", NodeName: "node-1",
			Phase: "Running", HasReady: true, PodReady: true, HAMiAssigned: true, Owner: mixedOwner,
			Containers: []biz.PodContainerSummary{{Name: "soft-c", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"pod-mixed-1": {
			PodUID: "pod-mixed-1", Namespace: "ns-mixed", Name: "mixed-sts-1", NodeName: "node-1",
			Phase: "Running", HasReady: true, PodReady: true, HAMiAssigned: true, Owner: mixedOwner,
			Containers: []biz.PodContainerSummary{{Name: "mig-c", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
		"pod-small": {
			PodUID: "pod-small", Namespace: "ns-mixed", Name: "small-0", NodeName: "node-1",
			Phase: "Running", HasReady: true, PodReady: true, HAMiAssigned: true,
			Owner:      &biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "small-soft", UID: "dep-small"},
			Containers: []biz.PodContainerSummary{{Name: "small-c", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
		},
	}
	mixedPodUC := biz.NewPodUseCase(&wgTestPodRepo{containers: mixedContainers, owners: mixedOwners}, log.NewStdLogger(io.Discard))
	mixedSvc := NewWorkloadService(NewContainerService(nodeUC, mixedPodUC), biz.NewSchedulingUsecase(&schedulingTestRepository{}), nil, src)
	mixedReply, err := mixedSvc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Sort: "compute", Page: 1, PageSize: 10})
	if err != nil || len(mixedReply.Items) != 2 {
		t.Fatalf("mixed ListWorkloadGroups = %v, %v", mixedReply, err)
	}
	if mixedReply.Items[0].GetOwner().GetName() != "mixed-sts" || !mixedReply.Items[0].GetAllocated().GetCoresKnown() || mixedReply.Items[0].GetAllocated().GetComputeCores() != 50 {
		t.Fatalf("first mixed workload = %+v, want mixed-sts with computeCores=50 coresKnown=true", mixedReply.Items[0])
	}
	if mixedReply.Items[1].GetOwner().GetName() != "small-soft" || mixedReply.Items[1].GetAllocated().GetComputeCores() != 20 {
		t.Fatalf("second mixed workload = %+v, want small-soft with computeCores=20", mixedReply.Items[1])
	}

	// CardService reports nodeSchedulable=false when the hosting node is cordoned or Ready=Unknown.
	cardSvc := NewCardService(nodeUC, podUC, src)
	gpuReply, err := cardSvc.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "GPU-MIG"})
	if err != nil {
		t.Fatal(err)
	}
	if gpuReply.NodeSchedulable == nil || *gpuReply.NodeSchedulable {
		t.Fatalf("GetGPU.NodeSchedulable = %v, want false for cordoned node", gpuReply.NodeSchedulable)
	}
	allReply, err := cardSvc.GetAllGPUs(context.Background(), &pb.GetAllGpusReq{})
	if err != nil || len(allReply.List) != 2 {
		t.Fatalf("GetAllGPUs = %v, %v", allReply, err)
	}
	for _, g := range allReply.List {
		if g.NodeSchedulable == nil || *g.NodeSchedulable {
			t.Fatalf("GetAllGPUs[%s].NodeSchedulable = %v, want false", g.Uuid, g.NodeSchedulable)
		}
	}

	// An uncordoned node whose Ready condition is Unknown (Ready == nil) must also report nodeSchedulable=false.
	unreachableSnap := snap
	unreachableSnap.Nodes = []resourceview.Node{{
		Name:           "node-1",
		UID:            "uid-1",
		Schedulable:    &schedTrue,
		Ready:          nil,
		DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 2, Total: proto.Int32(2), Complete: true},
	}}
	unreachableSvc := NewCardService(nodeUC, podUC, resourceview.WithObservations(cardTestSnapshotSource{snap: unreachableSnap}, cardObsReader{}))
	unreachGPU, err := unreachableSvc.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "GPU-MIG"})
	if err != nil {
		t.Fatal(err)
	}
	if unreachGPU.NodeSchedulable == nil || *unreachGPU.NodeSchedulable {
		t.Fatalf("unreachable GetGPU.NodeSchedulable = %v, want false", unreachGPU.NodeSchedulable)
	}

	// CardService surfaces actionable telemetry failure reasons when physical metrics are unavailable.
	failedObs := cardObsReader{
		softDev.Identity: {
			UtilizationRatio: resourceview.Quantity{State: &obsv1.FieldState{State: resourceview.Unknown, Reason: "target_down"}},
			MemoryUsedBytes:  resourceview.Quantity{State: &obsv1.FieldState{State: resourceview.Conflict, Reason: "ambiguous_source_or_identity"}},
		},
		migDev.Identity: {
			UtilizationRatio: resourceview.Quantity{State: &obsv1.FieldState{State: resourceview.Unknown, Reason: "sample_missing"}},
		},
	}
	reasonSvc := NewCardService(nodeUC, podUC, resourceview.WithObservations(cardTestSnapshotSource{snap: snap}, failedObs))
	softGPU, err := reasonSvc.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "GPU-SOFT"})
	if err != nil {
		t.Fatal(err)
	}
	if softGPU.GetUtilizationReason() != "target_down" || softGPU.GetMemoryUsageReason() != "ambiguous_source_or_identity" {
		t.Fatalf("failure reasons = (%q, %q), want (target_down, ambiguous_source_or_identity)", softGPU.GetUtilizationReason(), softGPU.GetMemoryUsageReason())
	}
	migGPU, err := reasonSvc.GetGPU(context.Background(), &pb.GetGpuReq{Uid: "GPU-MIG"})
	if err != nil {
		t.Fatal(err)
	}
	if migGPU.UtilizationReason != nil || migGPU.MemoryUsageReason != nil {
		t.Fatalf("sample_missing must keep reason omitted, got (%v, %v)", migGPU.UtilizationReason, migGPU.MemoryUsageReason)
	}
}

func TestVerifiedMigComputeSlicesFlowAcrossOverviewNodeCardAndOverlapGuard(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	known := func() *obsv1.FieldState { return &obsv1.FieldState{State: resourceview.Known} }
	one := resourceview.NewRatQuantity(big.NewRat(1, 1), "share", known())
	memCap := resource.MustParse("40Gi")
	memA := resource.MustParse("4864Mi")
	memB := resource.MustParse("20096Mi")
	memC := resource.MustParse("9984Mi")
	gpu0ID := resourceview.DeviceIdentity{Provider: "NVIDIA", Node: "node-a100", NodeUID: "uid-1", DeviceID: "GPU-0"}
	gpu1ID := resourceview.DeviceIdentity{Provider: "NVIDIA", Node: "node-a100", NodeUID: "uid-1", DeviceID: "GPU-1"}

	gpu0 := resourceview.Device{
		Identity:             gpu0ID,
		Kind:                 "physical",
		Vendor:               "nvidia",
		Mode:                 "mig",
		Configured:           proto.Bool(true),
		SlotsCapacity:        resourceview.Quantity{Value: resource.NewQuantity(7, resource.DecimalSI), Unit: "slots", State: known()},
		ComputeCapacityShare: one,
		ComputeSlicesTotal:   7,
		MemoryCapacityBytes:  resourceview.Quantity{Value: &memCap, Unit: "bytes", State: known()},
		AllocationCoverage:   &obsv1.Coverage{Entity: "occupancy", Observed: 3, Total: proto.Int32(3), Complete: true, Sources: []*obsv1.SourceState{{Source: "hami", State: resourceview.Known}}},
		EffectiveOccupancies: []resourceview.EffectiveOccupancy{
			{Device: gpu0ID, PodUID: "mig-1g-a", Source: "hami", PlacementMask: 1 << 0, SlotsAllocated: resourceview.Quantity{Value: resource.NewQuantity(1, resource.DecimalSI), Unit: "slots", State: known()}, ComputeAllocatedShare: resourceview.NewRatQuantity(big.NewRat(1, 7), "share", known()), MemoryAllocatedBytes: resourceview.Quantity{Value: &memA, Unit: "bytes", State: known()}},
			{Device: gpu0ID, PodUID: "mig-1g-b", Source: "hami", PlacementMask: 1 << 1, SlotsAllocated: resourceview.Quantity{Value: resource.NewQuantity(1, resource.DecimalSI), Unit: "slots", State: known()}, ComputeAllocatedShare: resourceview.NewRatQuantity(big.NewRat(1, 7), "share", known()), MemoryAllocatedBytes: resourceview.Quantity{Value: &memA, Unit: "bytes", State: known()}},
			{Device: gpu0ID, PodUID: "mig-3g-a", Source: "hami", PlacementMask: 0b1111 << 4, SlotsAllocated: resourceview.Quantity{Value: resource.NewQuantity(1, resource.DecimalSI), Unit: "slots", State: known()}, ComputeAllocatedShare: resourceview.NewRatQuantity(big.NewRat(3, 7), "share", known()), MemoryAllocatedBytes: resourceview.Quantity{Value: &memB, Unit: "bytes", State: known()}},
		},
		States: map[string]*obsv1.FieldState{"kind": known(), "mode": known(), "allocations": known()},
	}
	gpu1 := resourceview.Device{
		Identity:             gpu1ID,
		Kind:                 "physical",
		Vendor:               "nvidia",
		Mode:                 "mig",
		Configured:           proto.Bool(true),
		SlotsCapacity:        resourceview.Quantity{Value: resource.NewQuantity(7, resource.DecimalSI), Unit: "slots", State: known()},
		ComputeCapacityShare: one,
		ComputeSlicesTotal:   7,
		MemoryCapacityBytes:  resourceview.Quantity{Value: &memCap, Unit: "bytes", State: known()},
		AllocationCoverage:   &obsv1.Coverage{Entity: "occupancy", Observed: 1, Total: proto.Int32(1), Complete: true, Sources: []*obsv1.SourceState{{Source: "hami", State: resourceview.Known}}},
		EffectiveOccupancies: []resourceview.EffectiveOccupancy{
			{Device: gpu1ID, PodUID: "mig-2g-gpu1", Source: "hami", PlacementMask: 0b11 << 0, SlotsAllocated: resourceview.Quantity{Value: resource.NewQuantity(1, resource.DecimalSI), Unit: "slots", State: known()}, ComputeAllocatedShare: resourceview.NewRatQuantity(big.NewRat(2, 7), "share", known()), MemoryAllocatedBytes: resourceview.Quantity{Value: &memC, Unit: "bytes", State: known()}},
		},
		States: map[string]*obsv1.FieldState{"kind": known(), "mode": known(), "allocations": known()},
	}

	snap := resourceview.Snapshot{
		At:             now,
		NodeCoverage:   &obsv1.Coverage{Entity: "node", Observed: 1, Total: proto.Int32(1), Complete: true},
		DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 2, Total: proto.Int32(2), Complete: true},
		Nodes:          []resourceview.Node{{Name: "node-a100", UID: "uid-1", DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 2, Total: proto.Int32(2), Complete: true}}},
		Devices:        []resourceview.Device{gpu0, gpu1},
	}

	// Overview: 5/7 + 2/7 = 1.0 / 2.0 = 50% exact, 0 MIG excluded!
	ov, err := NewOverviewService(resourceview.WithObservations(cardTestSnapshotSource{snap: snap}, cardObsReader{})).GetInventory(context.Background(), &obsv1.InventoryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	sum := ov.GetSummary()
	if sum.GetComputeAllocatedRatio() != 1.0 || sum.GetComputeCapacityRatio() != 2.0 || sum.GetComputeAllocationDevices() != 2 || sum.GetComputeAllocationMigExcluded() != 0 {
		t.Fatalf("verified MIG overview = %+v, want (1.0/2.0, devices=2, migExcluded=0)", sum)
	}

	// Node inventory: 50% exact!
	nr, err := NewNodeService(nil, nil, resourceview.WithObservations(cardTestSnapshotSource{snap: snap}, cardObsReader{})).GetNode(context.Background(), &pb.GetNodeReq{Uid: "uid-1", UseResourceInventory: true})
	if err != nil {
		t.Fatal(err)
	}
	if nr.GetCoreAllocationPercent() != 50 || nr.GetCoreUsed() != 100 || nr.GetCoreTotal() != 200 {
		t.Fatalf("verified MIG node = (pct=%v, used=%d, total=%d), want (50, 100, 200)", nr.CoreAllocationPercent, nr.GetCoreUsed(), nr.GetCoreTotal())
	}

	// Overlapping placements on GPU-0 must reject GPU-0 compute while preserving GPU-1 (2/7).
	overlapSnap := snap
	overlapGPU0 := gpu0
	overlapGPU0.EffectiveOccupancies = append([]resourceview.EffectiveOccupancy(nil), gpu0.EffectiveOccupancies...)
	overlapGPU0.EffectiveOccupancies[1].PlacementMask = 1 << 0 // collides with mig-1g-a on slot 0
	overlapSnap.Devices = []resourceview.Device{overlapGPU0, gpu1}
	ovOverlap, err := NewOverviewService(resourceview.WithObservations(cardTestSnapshotSource{snap: overlapSnap}, cardObsReader{})).GetInventory(context.Background(), &obsv1.InventoryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if s := ovOverlap.GetSummary(); s.GetComputeAllocationDevices() != 1 || s.GetComputeAllocationMigExcluded() != 1 {
		t.Fatalf("overlapping MIG overview = %+v, want GPU-0 withheld (devices=1, migExcluded=1)", s)
	}
}

func TestWorkloadsExactMIGNamespaceTotalsAndParityWithExcludedCards(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	known := func() *obsv1.FieldState { return &obsv1.FieldState{State: resourceview.Known} }
	one := resourceview.NewRatQuantity(big.NewRat(1, 1), "share", known())
	memCap := resource.MustParse("80Gi")
	gpu0ID := resourceview.DeviceIdentity{Provider: "NVIDIA", Node: "node-a100", NodeUID: "uid-1", DeviceID: "GPU-0"}
	gpu1ID := resourceview.DeviceIdentity{Provider: "NVIDIA", Node: "node-a100", NodeUID: "uid-1", DeviceID: "GPU-1"}

	nodeRepo := &splitTestNodeRepo{devices: []*biz.DeviceInfo{
		{Id: "GPU-0", AliasId: "GPU-0", NodeName: "node-a100", NodeUid: "uid-1", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100-SXM4-80GB", Mode: "mig", Devmem: 81920, Devcore: 100, Health: true},
		{Id: "GPU-1", AliasId: "GPU-1", NodeName: "node-a100", NodeUid: "uid-1", Provider: biz.NvidiaGPUDevice, Type: "NVIDIA-A100-SXM4-80GB", Mode: "mig", Devmem: 81920, Devcore: 100, Health: true},
	}}

	type migSpec struct {
		ns, pod, dev, tpl string
		start, size       int32
		slices            int32
		memMiB            int32
		mask              uint32
		known             bool
	}
	runLayout := func(t *testing.T, specs []migSpec, gpu0Overlap bool) *pb.WorkloadGroupsReply {
		t.Helper()
		var occ0, occ1 []resourceview.EffectiveOccupancy
		containers := make([]*biz.Container, 0, len(specs))
		owners := make(map[string]biz.PodOwnerMeta, len(specs))
		for _, sp := range specs {
			devID := gpu0ID
			if sp.dev == "GPU-1" {
				devID = gpu1ID
			}
			memQty := resource.MustParse(strconv.Itoa(int(sp.memMiB)) + "Mi")
			var computeQty resourceview.Quantity
			cd := biz.ContainerDevice{
				UUID: sp.dev, Type: "NVIDIA", Vendor: biz.NvidiaGPUDevice,
				Usedmem: sp.memMiB, Usedcores: int32(math.Round(100 * float64(sp.slices) / 7.0)),
				Shape: biz.SplitShapeMig, Template: sp.tpl,
				MigPlacement: biz.MigPlacement{Start: sp.start, Size: sp.size},
			}
			if sp.known {
				computeQty = resourceview.NewRatQuantity(big.NewRat(int64(sp.slices), 7), "share", known())
				cd.MigComputeSlices = sp.slices
				cd.MigTotalComputeSlices = 7
			} else {
				computeQty = resourceview.Quantity{State: &obsv1.FieldState{State: resourceview.Unknown, Reason: "mig_missing_reservation"}}
			}
			occ := resourceview.EffectiveOccupancy{
				Device:                devID,
				PodUID:                types.UID(sp.pod),
				Source:                "hami",
				PlacementMask:         sp.mask,
				PlacementConflict:     gpu0Overlap && sp.dev == "GPU-0",
				SlotsAllocated:        resourceview.Quantity{Value: resource.NewQuantity(1, resource.DecimalSI), Unit: "slots", State: known()},
				ComputeAllocatedShare: computeQty,
				MemoryAllocatedBytes:  resourceview.Quantity{Value: &memQty, Unit: "bytes", State: known()},
			}
			if sp.dev == "GPU-0" {
				occ0 = append(occ0, occ)
			} else {
				occ1 = append(occ1, occ)
			}
			containers = append(containers, &biz.Container{
				Name: "worker", PodUID: sp.pod, PodName: sp.pod, Namespace: sp.ns, NodeName: "node-a100", NodeUID: "uid-1",
				Status: biz.ContainerStatusSuccess, ContainerDevices: biz.ContainerDevices{cd},
			})
			owners[sp.pod] = biz.PodOwnerMeta{
				PodUID: sp.pod, Namespace: sp.ns, Name: sp.pod, NodeName: "node-a100",
				Phase: "Running", HasReady: true, PodReady: true, HAMiAssigned: true,
				Owner:      &biz.WorkloadOwnerRef{APIVersion: "v1", Kind: "Pod", Name: sp.pod, UID: sp.pod},
				Containers: []biz.PodContainerSummary{{Name: "worker", Kind: "regular", Status: biz.ContainerStatusSuccess, RequestedGPU: true}},
			}
		}
		makeCard := func(id resourceview.DeviceIdentity, occ []resourceview.EffectiveOccupancy) resourceview.Device {
			return resourceview.Device{
				Identity:             id,
				Kind:                 "physical",
				Vendor:               "nvidia",
				Mode:                 "mig",
				Configured:           proto.Bool(true),
				SlotsCapacity:        resourceview.Quantity{Value: resource.NewQuantity(7, resource.DecimalSI), Unit: "slots", State: known()},
				ComputeCapacityShare: one,
				ComputeSlicesTotal:   7,
				MemoryCapacityBytes:  resourceview.Quantity{Value: &memCap, Unit: "bytes", State: known()},
				AllocationCoverage:   &obsv1.Coverage{Entity: "occupancy", Observed: int32(len(occ)), Total: proto.Int32(int32(len(occ))), Complete: true, Sources: []*obsv1.SourceState{{Source: "hami", State: resourceview.Known}}},
				EffectiveOccupancies: occ,
				States:               map[string]*obsv1.FieldState{"kind": known(), "mode": known(), "allocations": known()},
			}
		}
		snap := resourceview.Snapshot{
			At:             now,
			NodeCoverage:   &obsv1.Coverage{Entity: "node", Observed: 1, Total: proto.Int32(1), Complete: true},
			DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 2, Total: proto.Int32(2), Complete: true},
			Nodes:          []resourceview.Node{{Name: "node-a100", UID: "uid-1", DeviceCoverage: &obsv1.Coverage{Entity: "device", Observed: 2, Total: proto.Int32(2), Complete: true}}},
			Devices:        []resourceview.Device{makeCard(gpu0ID, occ0), makeCard(gpu1ID, occ1)},
		}
		nodeUC := biz.NewNodeUsecase(nodeRepo, log.NewStdLogger(io.Discard))
		podUC := biz.NewPodUseCase(&wgTestPodRepo{containers: containers, owners: owners}, log.NewStdLogger(io.Discard))
		wlSvc := NewWorkloadService(NewContainerService(nodeUC, podUC), biz.NewSchedulingUsecase(&schedulingTestRepository{}), nil, resourceview.WithObservations(cardTestSnapshotSource{snap: snap}, cardObsReader{}))
		reply, err := wlSvc.ListWorkloadGroups(context.Background(), &pb.ListWorkloadGroupsRequest{Page: 1, PageSize: 20})
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}

	// 1. Two full 2g+2g+3g MIG cards across 6 distinct namespaces must sum to exact 200.0 (not rounded 202).
	full223 := runLayout(t, []migSpec{
		{ns: "ns-0a", pod: "p0a", dev: "GPU-0", tpl: "2g.20gb", start: 0, size: 2, slices: 2, memMiB: 20480, mask: 0b0000011, known: true},
		{ns: "ns-0b", pod: "p0b", dev: "GPU-0", tpl: "2g.20gb", start: 2, size: 2, slices: 2, memMiB: 20480, mask: 0b0001100, known: true},
		{ns: "ns-0c", pod: "p0c", dev: "GPU-0", tpl: "3g.40gb", start: 4, size: 4, slices: 3, memMiB: 40960, mask: 0b11110000, known: true},
		{ns: "ns-1a", pod: "p1a", dev: "GPU-1", tpl: "2g.20gb", start: 0, size: 2, slices: 2, memMiB: 20480, mask: 0b0000011, known: true},
		{ns: "ns-1b", pod: "p1b", dev: "GPU-1", tpl: "2g.20gb", start: 2, size: 2, slices: 2, memMiB: 20480, mask: 0b0001100, known: true},
		{ns: "ns-1c", pod: "p1c", dev: "GPU-1", tpl: "3g.40gb", start: 4, size: 4, slices: 3, memMiB: 40960, mask: 0b11110000, known: true},
	}, false)
	if full223.GetClusterCapacity().GetComputeCores() != 200 {
		t.Fatalf("full223 clusterCapacity compute = %v, want 200", full223.GetClusterCapacity())
	}
	var sum223 float64
	for _, ns := range full223.GetNamespaceAllocations() {
		if ns.ComputeCoresExact == nil {
			t.Fatalf("namespace %s missing ComputeCoresExact", ns.Namespace)
		}
		sum223 += *ns.ComputeCoresExact
	}
	if math.Abs(sum223-200.0) > 1e-9 {
		t.Fatalf("full223 exact namespace compute sum = %.12f, want 200.0", sum223)
	}

	// 2. Two full 7x1g MIG cards across 14 namespaces must sum to exact 200.0 (not rounded 196).
	specs7x1 := make([]migSpec, 0, 14)
	for c, dev := range []string{"GPU-0", "GPU-1"} {
		for i := 0; i < 7; i++ {
			specs7x1 = append(specs7x1, migSpec{
				ns: fmt.Sprintf("ns-%d-%d", c, i), pod: fmt.Sprintf("p-%d-%d", c, i),
				dev: dev, tpl: "1g.10gb", start: int32(i), size: 1, slices: 1, memMiB: 10240, mask: 1 << i, known: true,
			})
		}
	}
	full7x1 := runLayout(t, specs7x1, false)
	var sum7x1 float64
	for _, ns := range full7x1.GetNamespaceAllocations() {
		sum7x1 += ns.GetComputeCoresExact()
	}
	if math.Abs(sum7x1-200.0) > 1e-9 {
		t.Fatalf("full7x1 exact namespace compute sum = %.12f, want 200.0", sum7x1)
	}

	// 3. Partial reservation on GPU-0 excludes GPU-0 from BOTH denominator and numerator, leaving only GPU-1 (200/7 / 100).
	partial := runLayout(t, []migSpec{
		{ns: "ns-g0-a", pod: "p0a", dev: "GPU-0", tpl: "1g.10gb", start: 0, size: 1, slices: 1, memMiB: 10240, mask: 1 << 0, known: true},
		{ns: "ns-g0-b", pod: "p0b", dev: "GPU-0", tpl: "1g.10gb", start: 1, size: 1, slices: 1, memMiB: 10240, mask: 1 << 1, known: false},
		{ns: "ns-g0-c", pod: "p0c", dev: "GPU-0", tpl: "3g.40gb", start: 4, size: 4, slices: 3, memMiB: 40960, mask: 0b1111 << 4, known: true},
		{ns: "ns-g1", pod: "p1a", dev: "GPU-1", tpl: "2g.20gb", start: 0, size: 2, slices: 2, memMiB: 20480, mask: 0b11, known: true},
	}, false)
	if partial.GetClusterCapacity().GetComputeCores() != 100 {
		t.Fatalf("partial clusterCapacity compute = %v, want 100 (GPU-1 only)", partial.GetClusterCapacity())
	}
	var sumPartial float64
	for _, ns := range partial.GetNamespaceAllocations() {
		sumPartial += ns.GetComputeCoresExact()
		if !ns.GetCoresKnown() {
			t.Fatalf("partial namespace %s coresKnown = false, want true", ns.Namespace)
		}
	}
	if want := 200.0 / 7.0; math.Abs(sumPartial-want) > 1e-9 {
		t.Fatalf("partial exact namespace compute sum = %.12f, want %.12f (GPU-1 only)", sumPartial, want)
	}

	// 4. Overlapping placements on GPU-0 also exclude GPU-0 from BOTH denominator and numerator, leaving only GPU-1 (200/7 / 100).
	overlap := runLayout(t, []migSpec{
		{ns: "ns-g0-a", pod: "p0a", dev: "GPU-0", tpl: "1g.10gb", start: 0, size: 1, slices: 1, memMiB: 10240, mask: 1 << 0, known: true},
		{ns: "ns-g0-b", pod: "p0b", dev: "GPU-0", tpl: "1g.10gb", start: 0, size: 1, slices: 1, memMiB: 10240, mask: 1 << 0, known: true},
		{ns: "ns-g0-c", pod: "p0c", dev: "GPU-0", tpl: "3g.40gb", start: 4, size: 4, slices: 3, memMiB: 40960, mask: 0b1111 << 4, known: true},
		{ns: "ns-g1", pod: "p1a", dev: "GPU-1", tpl: "2g.20gb", start: 0, size: 2, slices: 2, memMiB: 20480, mask: 0b11, known: true},
	}, true)
	if overlap.GetClusterCapacity().GetComputeCores() != 100 {
		t.Fatalf("overlap clusterCapacity compute = %v, want 100 (GPU-1 only)", overlap.GetClusterCapacity())
	}
	var sumOverlap float64
	for _, ns := range overlap.GetNamespaceAllocations() {
		sumOverlap += ns.GetComputeCoresExact()
	}
	if want := 200.0 / 7.0; math.Abs(sumOverlap-want) > 1e-9 {
		t.Fatalf("overlap exact namespace compute sum = %.12f, want %.12f (GPU-1 only)", sumOverlap, want)
	}
}
