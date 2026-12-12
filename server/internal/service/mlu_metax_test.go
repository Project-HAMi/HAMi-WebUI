package service

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/log"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	obsv1 "vgpu/api/observability/v1"
	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/resourceview"
)

func TestCardDetailResolvesStableIDsObservedHardwareUUIDsAndHandlesOfflineColdStart(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	devA := &biz.DeviceInfo{
		Id: "mlu-node-a-cambricon-mlu-0", AliasId: "mlu-node-a-cambricon-mlu-0",
		Count: 100, Devmem: 24576, Devcore: 100,
		NodeName: "mlu-node-a", NodeUid: "uid-a", Provider: biz.CambriconGPUDevice,
	}
	devB := &biz.DeviceInfo{
		Id: "mlu-node-b-cambricon-mlu-0", AliasId: "mlu-node-b-cambricon-mlu-0",
		Count: 100, Devmem: 24576, Devcore: 100,
		NodeName: "mlu-node-b", NodeUid: "uid-b", Provider: biz.CambriconGPUDevice,
	}
	nodeUC := biz.NewNodeUsecase(&resourcesTestNodeRepo{
		nodes: []*biz.Node{
			{Name: "mlu-node-a", Uid: "uid-a", Devices: []*biz.DeviceInfo{devA}},
			{Name: "mlu-node-b", Uid: "uid-b", Devices: []*biz.DeviceInfo{devB}},
		},
		devices: []*biz.DeviceInfo{devA, devB},
	}, log.NewStdLogger(io.Discard))
	podUC := biz.NewPodUseCase(&resourcesTestPodRepo{}, log.NewStdLogger(io.Discard))

	idA := resourceview.DeviceIdentity{Provider: biz.CambriconGPUDevice, Node: "mlu-node-a", NodeUID: types.UID("uid-a"), DeviceID: devA.Id}
	idB := resourceview.DeviceIdentity{Provider: biz.CambriconGPUDevice, Node: "mlu-node-b", NodeUID: types.UID("uid-b"), DeviceID: devB.Id}
	baseSnap := resourceview.Snapshot{
		At: now,
		Nodes: []resourceview.Node{
			{Name: "mlu-node-a", UID: "uid-a"},
			{Name: "mlu-node-b", UID: "uid-b"},
		},
		Devices: []resourceview.Device{
			{Identity: idA, Kind: "physical", Vendor: "cambricon", States: map[string]*obsv1.FieldState{"kind": {State: resourceview.Known}}},
			{Identity: idB, Kind: "physical", Vendor: "cambricon", States: map[string]*obsv1.FieldState{"kind": {State: resourceview.Known}}},
		},
	}

	healthyTrue := true
	healthyFalse := false
	knownState := func() *obsv1.FieldState {
		return &obsv1.FieldState{State: resourceview.Known, Source: "mlu_exporter", Scope: "device", ObservedAt: timestamppb.New(now)}
	}
	tempQ := resource.MustParse("54")
	obs := cardObsReader{
		idA: {
			Healthy:            &healthyTrue,
			HealthState:        knownState(),
			ObservedModel:      "MLU370-X8",
			ModelState:         knownState(),
			ObservedUUID:       "MLU-HW-0",
			UUIDState:          knownState(),
			TemperatureCelsius: resourceview.Quantity{Value: &tempQ, Unit: "celsius", State: knownState()},
		},
		idB: {
			Healthy:       &healthyFalse,
			HealthState:   knownState(),
			ObservedModel: "MLU370-X8",
			ModelState:    knownState(),
			ObservedUUID:  "MLU-HW-DUP",
			UUIDState:     knownState(),
		},
	}
	cardSvc := NewCardService(nodeUC, podUC, resourceview.WithObservations(cardTestSnapshotSource{snap: baseSnap}, obs))
	resSvc := NewResourcesService(nil, cardSvc, nil, nil, nil, nil, nil)

	// 1. Canonical slot ID works and enriches observed model, health, telemetry ID, and sensors.
	gotSlot, err := resSvc.GetDevice(context.Background(), &pb.GetDeviceRequest{Id: devA.Id, NodeUid: "uid-a"})
	if err != nil {
		t.Fatalf("GetDevice(slot) error = %v", err)
	}
	stableA, _ := resourceview.DeviceID(biz.CambriconGPUDevice, "mlu-node-a", devA.Id)
	if gotSlot.GetUuid() != devA.Id || gotSlot.GetType() != "MLU370-X8" || !gotSlot.GetHealth() || gotSlot.GetTelemetryDeviceId() != stableA || gotSlot.GetTemperatureCelsius() != 54 {
		t.Fatalf("GetDevice(slot) = %+v", gotSlot)
	}

	// 2. Full base64 stable DeviceID resolves the same card.
	gotStable, err := resSvc.GetDevice(context.Background(), &pb.GetDeviceRequest{Id: stableA})
	if err != nil || gotStable.GetUuid() != devA.Id {
		t.Fatalf("GetDevice(stableID) = (%+v, %v), want %q", gotStable, err, devA.Id)
	}

	// 3. Observed hardware UUID alias resolves the card.
	gotLegacy, err := resSvc.GetDevice(context.Background(), &pb.GetDeviceRequest{Id: "MLU-HW-0"})
	if err != nil || gotLegacy.GetUuid() != devA.Id {
		t.Fatalf("GetDevice(observed UUID) = (%+v, %v), want %q", gotLegacy, err, devA.Id)
	}

	// 4. Duplicate observed hardware UUID across two nodes returns 409 Conflict unless scoped by node_uid.
	obs[idA] = resourceview.DeviceObservation{
		Healthy:       &healthyTrue,
		HealthState:   knownState(),
		ObservedModel: "MLU370-X8",
		ModelState:    knownState(),
		ObservedUUID:  "MLU-HW-DUP",
		UUIDState:     knownState(),
	}
	if _, err := resSvc.GetDevice(context.Background(), &pb.GetDeviceRequest{Id: "MLU-HW-DUP"}); !errors.IsConflict(err) {
		t.Fatalf("ambiguous observed UUID error = %v, want 409 Conflict", err)
	}
	gotScoped, err := resSvc.GetDevice(context.Background(), &pb.GetDeviceRequest{Id: "MLU-HW-DUP", NodeUid: "uid-b"})
	if err != nil || gotScoped.GetUuid() != devB.Id || gotScoped.GetHealth() {
		t.Fatalf("node-scoped observed UUID = (%+v, %v), want devB unhealthy", gotScoped, err)
	}

	// 5. Cold start with exporter offline: slot & stable links still work; unobserved hardware UUID returns 404.
	offlineSvc := NewResourcesService(nil, NewCardService(nodeUC, podUC, resourceview.WithObservations(cardTestSnapshotSource{snap: baseSnap}, cardObsReader{})), nil, nil, nil, nil, nil)
	if got, err := offlineSvc.GetDevice(context.Background(), &pb.GetDeviceRequest{Id: devA.Id, NodeUid: "uid-a"}); err != nil || got.GetUuid() != devA.Id {
		t.Fatalf("offline GetDevice(slot) = (%+v, %v), want devA", got, err)
	}
	if got, err := offlineSvc.GetDevice(context.Background(), &pb.GetDeviceRequest{Id: stableA}); err != nil || got.GetUuid() != devA.Id {
		t.Fatalf("offline GetDevice(stableID) = (%+v, %v), want devA", got, err)
	}
	if _, err := offlineSvc.GetDevice(context.Background(), &pb.GetDeviceRequest{Id: "MLU-HW-0"}); !errors.IsNotFound(err) {
		t.Fatalf("offline unobserved hardware UUID error = %v, want 404 NotFound", err)
	}
}

func TestMergedNativeAndSGPUMetaXResolvesNativeLinkAndMarksIncomplete(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	sgpuDev := &biz.DeviceInfo{
		Id: "GPU-MX-0", AliasId: "GPU-MX-0",
		Count: 16, Devmem: 65536, Devcore: 100,
		NodeName: "mx-node", NodeUid: "uid-mx", Provider: biz.MetaxGPUDevice,
	}
	nodeUC := biz.NewNodeUsecase(&resourcesTestNodeRepo{
		nodes:   []*biz.Node{{Name: "mx-node", Uid: "uid-mx", Devices: []*biz.DeviceInfo{sgpuDev}}},
		devices: []*biz.DeviceInfo{sgpuDev},
	}, log.NewStdLogger(io.Discard))
	podUC := biz.NewPodUseCase(&resourcesTestPodRepo{}, log.NewStdLogger(io.Discard))

	sgpuID := resourceview.DeviceIdentity{Provider: biz.MetaxGPUDevice, Node: "mx-node", NodeUID: "uid-mx", DeviceID: "GPU-MX-0"}
	nativeID := resourceview.DeviceIdentity{Provider: biz.MetaxGPUDevice, Node: "mx-node", NodeUID: "uid-mx", DeviceID: "mx-node-metax-0"}
	knownUUID := "GPU-MX-0"
	knownState := &obsv1.FieldState{State: resourceview.Known, Source: "metax_exporter", Scope: "device", ObservedAt: timestamppb.New(now)}

	mergedSnap := resourceview.Snapshot{
		At:    now,
		Nodes: []resourceview.Node{{Name: "mx-node", UID: "uid-mx"}},
		Devices: []resourceview.Device{
			{
				Identity: sgpuID,
				Physical: resourceview.PhysicalAssociation{Domain: "metax-board", BoardKey: "GPU-MX-0", Priority: 1},
				Kind:     "physical", Vendor: "metax", UUID: &knownUUID,
				States: map[string]*obsv1.FieldState{"kind": knownState, "uuid": knownState},
			},
			{
				Identity: nativeID,
				Physical: resourceview.PhysicalAssociation{Domain: "metax-board", BoardKey: "GPU-MX-0", Priority: 0},
				Kind:     "physical", Vendor: "metax", UUID: &knownUUID,
				States: map[string]*obsv1.FieldState{"kind": knownState, "uuid": knownState},
			},
		},
	}

	cardSvc := NewCardService(nodeUC, podUC, resourceview.WithObservations(cardTestSnapshotSource{snap: mergedSnap}, cardObsReader{}))
	resSvc := NewResourcesService(nil, cardSvc, nil, nil, nil, nil, nil)

	// Native slot ID (both raw and stable DeviceID) resolves to the merged sGPU board
	// and marks nodeAllocationComplete=false because native reservations live on a sibling authority.
	nativeStableID, err := resourceview.DeviceID(biz.MetaxGPUDevice, "mx-node", "mx-node-metax-0")
	if err != nil {
		t.Fatal(err)
	}
	for _, queryID := range []string{"mx-node-metax-0", nativeStableID, "GPU-MX-0"} {
		got, err := resSvc.GetDevice(context.Background(), &pb.GetDeviceRequest{Id: queryID, NodeUid: "uid-mx"})
		if err != nil {
			t.Fatalf("GetDevice(%q) error = %v", queryID, err)
		}
		if got.GetUuid() != "GPU-MX-0" {
			t.Fatalf("GetDevice(%q).Uuid = %q, want GPU-MX-0", queryID, got.GetUuid())
		}
		if got.NodeAllocationComplete == nil || got.GetNodeAllocationComplete() {
			t.Fatalf("GetDevice(%q).NodeAllocationComplete = %v, want false for multi-authority board", queryID, got.NodeAllocationComplete)
		}
	}

	allReply, err := cardSvc.GetAllGPUs(context.Background(), &pb.GetAllGpusReq{})
	if err != nil || len(allReply.GetList()) != 1 {
		t.Fatalf("GetAllGPUs() = (%+v, %v), want 1 board", allReply, err)
	}
	if allReply.List[0].NodeAllocationComplete == nil || allReply.List[0].GetNodeAllocationComplete() {
		t.Fatalf("GetAllGPUs()[0].NodeAllocationComplete = %v, want false", allReply.List[0].NodeAllocationComplete)
	}
	scopedReply, err := cardSvc.GetAllGPUs(context.Background(), &pb.GetAllGpusReq{
		Filters: &pb.GetAllGpusReq_Filters{NodeName: "mx-node", NodeUid: "uid-mx"},
	})
	if err != nil || len(scopedReply.GetList()) != 1 {
		t.Fatalf("node-scoped GetAllGPUs() = (%+v, %v), want 1 board", scopedReply, err)
	}
	if scopedReply.List[0].NodeAllocationComplete == nil || scopedReply.List[0].GetNodeAllocationComplete() {
		t.Fatalf("node-scoped GetAllGPUs()[0].NodeAllocationComplete = %v, want false", scopedReply.List[0].NodeAllocationComplete)
	}

	// Unmerged same-domain sibling when telemetry is offline must also mark reservations incomplete.
	unmergedSnap := resourceview.Snapshot{
		At:    now,
		Nodes: []resourceview.Node{{Name: "mx-node", UID: "uid-mx"}},
		Devices: []resourceview.Device{
			{
				Identity: sgpuID,
				Physical: resourceview.PhysicalAssociation{Domain: "metax-board", BoardKey: "GPU-MX-0", Priority: 1},
				Kind:     "physical", Vendor: "metax", UUID: &knownUUID,
				States: map[string]*obsv1.FieldState{"kind": knownState, "uuid": knownState},
			},
			{
				Identity: nativeID,
				Physical: resourceview.PhysicalAssociation{Domain: "metax-board", BoardKey: "", Priority: 0},
				Kind:     "physical", Vendor: "metax",
				States: map[string]*obsv1.FieldState{"kind": knownState},
			},
		},
	}
	unmergedSvc := NewResourcesService(nil, NewCardService(nodeUC, podUC, resourceview.WithObservations(cardTestSnapshotSource{snap: unmergedSnap}, cardObsReader{})), nil, nil, nil, nil, nil)
	gotUnmerged, err := unmergedSvc.GetDevice(context.Background(), &pb.GetDeviceRequest{Id: "GPU-MX-0", NodeUid: "uid-mx"})
	if err != nil {
		t.Fatalf("unmerged GetDevice() error = %v", err)
	}
	if gotUnmerged.NodeAllocationComplete == nil || gotUnmerged.GetNodeAllocationComplete() {
		t.Fatalf("unmerged sibling NodeAllocationComplete = %v, want false", gotUnmerged.NodeAllocationComplete)
	}
}

func TestWorkloadCardsMarkUnknownNativeMetaXMemoryIncomplete(t *testing.T) {
	target := &workloadGroupAccum{
		key: "default/Deployment/mx-job",
		effectivePods: []*podBuildResult{
			{
				summary: &pb.WorkloadPodSummary{NodeName: "mx-node"},
				cardAllocs: []podCardAlloc{
					{
						podUID:     "pod-uid-1",
						nodeName:   "mx-node",
						nodeUID:    "uid-mx",
						deviceID:   "mx-node-metax-0",
						vendor:     biz.MetaxGPUDevice,
						vgpuCount:  1,
						memMiB:     0,
						memUnknown: true,
						cores:      100,
						known:      true,
					},
				},
			},
		},
	}
	cards := buildWorkloadCards(target, []*workloadGroupAccum{target}, &deviceCatalogIndex{})
	if len(cards) != 1 {
		t.Fatalf("buildWorkloadCards() = %d cards, want 1", len(cards))
	}
	if cards[0].GetCardMemoryMib() != 0 {
		t.Fatalf("CardMemoryMib = %d, want 0", cards[0].GetCardMemoryMib())
	}
	if cards[0].CardMemoryComplete == nil || cards[0].GetCardMemoryComplete() {
		t.Fatalf("CardMemoryComplete = %v, want false when native MetaX memory is unknown", cards[0].CardMemoryComplete)
	}
}
