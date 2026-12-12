package service

import (
	"context"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	pb "vgpu/api/observability/v1"
	apiv1 "vgpu/api/v1"
	"vgpu/internal/resourceview"
)

func configuredQuantity(value string) resourceview.Quantity {
	q := resource.MustParse(value)
	return resourceview.Quantity{
		Value: &q,
		State: &pb.FieldState{State: resourceview.Known, Source: "test", Scope: "device"},
	}
}

func TestCompactInventorySummaryMatchesExporterSemantics(t *testing.T) {
	src := overviewSource{
		At:             time.Unix(600, 0).UTC(),
		NodeCoverage:   &pb.Coverage{Complete: true},
		DeviceCoverage: &pb.Coverage{Complete: true},
	}
	node := testNode("worker-1", proto.Bool(true))
	src.Nodes = []resourceview.Node{node}

	n1 := int32(1)
	allocCov := &pb.Coverage{
		Entity:   "occupancy",
		Complete: true,
		Observed: n1,
		Total:    &n1,
		Sources:  []*pb.SourceState{{Source: "pod", State: resourceview.Known}},
	}

	d1 := testCard(node, "NVIDIA", "GPU-1", "GPU-1", "NVIDIA A100")
	d1.Configured = proto.Bool(true)
	d1.ComputeCapacityShare = configuredQuantity("1")
	d1.MemoryCapacityBytes = configuredQuantity("80Gi")
	d1.AllocationCoverage = allocCov
	d1.EffectiveOccupancies = []resourceview.EffectiveOccupancy{{
		Source:                "pod",
		PodUID:                "pod-1",
		Device:                d1.Identity,
		SlotsAllocated:        configuredQuantity("1"),
		ComputeAllocatedShare: configuredQuantity("0.4"),
		MemoryAllocatedBytes:  configuredQuantity("20Gi"),
		Complete:              true,
	}}
	d1.UtilizationRatio = testMetric("0.4", "ratio")
	d1.MemoryUsedBytes = testMetric("20Gi", "bytes")
	d1.MemoryPhysicalBytes = testMetric("80Gi", "bytes")

	// Device with unknown compute occupancy & over-physical memory reading must be excluded from those pairs,
	// while still contributing valid memory allocation and compute utilization.
	d2 := testCard(node, "NVIDIA", "GPU-2", "GPU-2", "NVIDIA A100")
	d2.Configured = proto.Bool(true)
	d2.ComputeCapacityShare = configuredQuantity("1")
	d2.MemoryCapacityBytes = configuredQuantity("80Gi")
	d2.AllocationCoverage = allocCov
	d2.EffectiveOccupancies = []resourceview.EffectiveOccupancy{{
		Source:                "pod",
		PodUID:                "pod-2",
		Device:                d2.Identity,
		SlotsAllocated:        configuredQuantity("1"),
		ComputeAllocatedShare: resourceview.Quantity{},
		MemoryAllocatedBytes:  configuredQuantity("10Gi"),
		Complete:              true,
	}}
	d2.UtilizationRatio = testMetric("0.8", "ratio")
	d2.MemoryUsedBytes = testMetric("85Gi", "bytes")
	d2.MemoryPhysicalBytes = testMetric("80Gi", "bytes")

	src.Devices = []resourceview.Device{d1, d2}
	reply := makeInventory(resourceview.Snapshot(src)).compactInventory()
	if reply.Summary == nil {
		t.Fatal("expected non-nil summary")
	}
	if reply.Summary.GetComputeAllocatedRatio() != 0.4 || reply.Summary.GetComputeCapacityRatio() != 1 {
		t.Fatalf("compute alloc summary = (%v, %v), want (0.4, 1)", reply.Summary.ComputeAllocatedRatio, reply.Summary.ComputeCapacityRatio)
	}
	const giB = float64(1024 * 1024 * 1024)
	if reply.Summary.GetMemoryAllocatedBytes() != 30*giB || reply.Summary.GetMemoryCapacityBytes() != 160*giB {
		t.Fatalf("memory alloc summary = (%v, %v), want (%v, %v)", reply.Summary.MemoryAllocatedBytes, reply.Summary.MemoryCapacityBytes, 30*giB, 160*giB)
	}
	if math.Abs(reply.Summary.GetUtilizationRatio()-0.6) > 1e-9 {
		t.Fatalf("utilization summary = %v, want 0.6", reply.Summary.GetUtilizationRatio())
	}
	if reply.Summary.GetMemoryUsedBytes() != 20*giB || reply.Summary.GetMemoryPhysicalBytes() != 80*giB {
		t.Fatalf("memory usage summary = (%v, %v), want (%v, %v)", reply.Summary.MemoryUsedBytes, reply.Summary.MemoryPhysicalBytes, 20*giB, 80*giB)
	}
}

func TestCompactInventoryOmitsEmptySummary(t *testing.T) {
	src := overviewSource{
		At:             time.Unix(600, 0).UTC(),
		NodeCoverage:   &pb.Coverage{Complete: true},
		DeviceCoverage: &pb.Coverage{Complete: true},
	}
	reply := makeInventory(resourceview.Snapshot(src)).compactInventory()
	if reply.Summary != nil {
		t.Fatalf("expected nil summary for empty fleet, got %+v", reply.Summary)
	}
}

type sequenceSnapshotSource struct {
	calls     int
	snapshots []resourceview.Snapshot
}

func (s *sequenceSnapshotSource) Snapshot(context.Context) (resourceview.Snapshot, error) {
	idx := s.calls
	s.calls++
	if idx >= len(s.snapshots) {
		return resourceview.Snapshot{}, errors.New("exhausted")
	}
	return s.snapshots[idx], nil
}

func overviewFixtureSnapshot(nodeCov, devCov, allocCov *pb.Coverage, computeShare, memAlloc string) resourceview.Snapshot {
	node := testNode("worker-1", proto.Bool(true))
	dev := testCard(node, "NVIDIA", "GPU-1", "GPU-1", "NVIDIA A100")
	dev.Configured = proto.Bool(true)
	dev.ComputeCapacityShare = configuredQuantity("1")
	dev.MemoryCapacityBytes = configuredQuantity("80Gi")
	dev.AllocationCoverage = allocCov
	if computeShare != "" {
		dev.EffectiveOccupancies = []resourceview.EffectiveOccupancy{{
			Source:                "pod",
			PodUID:                "pod-1",
			Device:                dev.Identity,
			SlotsAllocated:        configuredQuantity("1"),
			ComputeAllocatedShare: configuredQuantity(computeShare),
			MemoryAllocatedBytes:  configuredQuantity(memAlloc),
			Complete:              true,
		}}
	}
	return resourceview.Snapshot{
		At:             time.Unix(600, 0).UTC(),
		NodeCoverage:   nodeCov,
		DeviceCoverage: devCov,
		Nodes:          []resourceview.Node{node},
		Devices:        []resourceview.Device{dev},
	}
}

func completeOverviewCov(entity, source string, n int32) *pb.Coverage {
	return &pb.Coverage{
		Entity:   entity,
		Complete: true,
		Observed: n,
		Total:    &n,
		Sources:  []*pb.SourceState{{Source: source, State: resourceview.Known}},
	}
}

func incompleteOverviewCov(entity, source, continuity string) *pb.Coverage {
	return &pb.Coverage{
		Entity:   entity,
		Complete: false,
		Observed: 1,
		Sources: []*pb.SourceState{{
			Source: source,
			State:  resourceview.Unknown,
			Reason: "unverified",
			Params: map[string]string{"continuity": continuity},
		}},
	}
}

func TestOverviewServiceBoundedTransientRetry(t *testing.T) {
	completeNode := completeOverviewCov("node", "shared_node_informer", 1)
	completeDev := completeOverviewCov("device", "shared_node_informer", 1)
	completeAlloc := completeOverviewCov("occupancy", "shared_pod_informer", 1)
	good := overviewFixtureSnapshot(completeNode, completeDev, completeAlloc, "0.35", "6Gi")
	transientAlloc := overviewFixtureSnapshot(completeNode, completeDev, incompleteOverviewCov("occupancy", "shared_pod_informer", "consumer_pending_or_changed"), "0.2", "4Gi")
	transientNode := overviewFixtureSnapshot(incompleteOverviewCov("node", "shared_node_informer", "relisting"), incompleteOverviewCov("device", "shared_node_informer", "relisting"), completeAlloc, "0.2", "4Gi")
	watchClosedAlloc := overviewFixtureSnapshot(completeNode, completeDev, incompleteOverviewCov("occupancy", "shared_pod_informer", "watch_closed"), "0.2", "4Gi")
	mixedClosedAndReplay := overviewFixtureSnapshot(completeNode, completeDev, &pb.Coverage{
		Entity:   "occupancy",
		Complete: false,
		Observed: 1,
		Sources: []*pb.SourceState{
			{Source: "shared_pod_informer", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"continuity": "watch_closed"}},
			{Source: "pod_fact_replay", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"continuity": "dependent_fact_replay_pending"}},
		},
	}, "0.2", "4Gi")
	watchClosedNodeWithTransientAlloc := overviewFixtureSnapshot(
		incompleteOverviewCov("node", "shared_node_informer", "watch_closed"),
		incompleteOverviewCov("device", "shared_node_informer", "watch_closed"),
		incompleteOverviewCov("occupancy", "shared_pod_informer", "consumer_pending_or_changed"),
		"0.2", "4Gi",
	)
	replayPendingWithUnmatchedIdentity := overviewFixtureSnapshot(completeNode, completeDev, &pb.Coverage{
		Entity:   "occupancy",
		Complete: false,
		Observed: 0,
		Sources: []*pb.SourceState{
			{Source: "shared_node_informer", State: resourceview.Known},
			{Source: "shared_pod_informer", State: resourceview.Known},
			{Source: "hami_annotation:NVIDIA", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"scope": "hami_allocation_annotations", "completeness": "unmatched_allocation_identity"}},
			{Source: "pod_fact_replay", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"continuity": "dependent_fact_replay_pending"}},
		},
	}, "0.2", "4Gi")
	standaloneUnmatchedIdentity := overviewFixtureSnapshot(completeNode, completeDev, &pb.Coverage{
		Entity:   "occupancy",
		Complete: false,
		Observed: 0,
		Sources: []*pb.SourceState{
			{Source: "shared_node_informer", State: resourceview.Known},
			{Source: "shared_pod_informer", State: resourceview.Known},
			{Source: "hami_annotation:NVIDIA", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"scope": "hami_allocation_annotations", "completeness": "unmatched_allocation_identity"}},
		},
	}, "0.2", "4Gi")
	replayPendingWithMappingFailure := overviewFixtureSnapshot(completeNode, completeDev, &pb.Coverage{
		Entity:   "occupancy",
		Complete: false,
		Observed: 0,
		Sources: []*pb.SourceState{
			{Source: "shared_node_informer", State: resourceview.Known},
			{Source: "shared_pod_informer", State: resourceview.Known},
			{Source: "hami_annotation:NVIDIA", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"scope": "hami_allocation_annotations", "completeness": "resource_mapping_unverified"}},
			{Source: "pod_fact_replay", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"continuity": "dependent_fact_replay_pending"}},
		},
	}, "0.2", "4Gi")
	replayPendingWithWatchForbidden := overviewFixtureSnapshot(completeNode, completeDev, &pb.Coverage{
		Entity:   "occupancy",
		Complete: false,
		Observed: 0,
		Sources: []*pb.SourceState{
			{Source: "shared_node_informer", State: resourceview.Known},
			{Source: "shared_pod_informer", State: resourceview.Unknown, Reason: "no_permission", Params: map[string]string{"continuity": "watch_forbidden"}},
			{Source: "hami_annotation:NVIDIA", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"scope": "hami_allocation_annotations", "completeness": "unmatched_allocation_identity"}},
			{Source: "pod_fact_replay", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"continuity": "dependent_fact_replay_pending"}},
		},
	}, "0.2", "4Gi")

	t.Run("recovers transient allocation continuity on single retry", func(t *testing.T) {
		src := &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{transientAlloc, good}}
		svc := &OverviewService{source: src, retryDelay: time.Millisecond}
		reply, err := svc.GetInventory(context.Background(), &pb.InventoryRequest{})
		if err != nil {
			t.Fatalf("GetInventory() error = %v", err)
		}
		if src.calls != 2 {
			t.Fatalf("Snapshot calls = %d, want 2", src.calls)
		}
		if math.Abs(reply.GetSummary().GetComputeAllocatedRatio()-0.35) > 1e-9 {
			t.Fatalf("summary = %+v, want compute=0.35 from retry snapshot", reply.GetSummary())
		}
	})

	t.Run("recovers transient node relist even when derived DeviceCoverage has unmapped inventory", func(t *testing.T) {
		nodeRelistingWithDerived := overviewFixtureSnapshot(
			incompleteOverviewCov("node", "shared_node_informer", "relisting"),
			&pb.Coverage{
				Entity:   "device",
				Complete: false,
				Observed: 1,
				Sources: []*pb.SourceState{
					{Source: "shared_node_informer", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"continuity": "relisting"}},
					{Source: "registered_device_inventory", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"completeness": "unmapped_or_unavailable_source"}},
				},
			},
			completeAlloc,
			"0.2", "4Gi",
		)
		src := &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{nodeRelistingWithDerived, good}}
		svc := &OverviewService{source: src, retryDelay: time.Millisecond}
		reply, err := svc.GetInventory(context.Background(), &pb.InventoryRequest{})
		if err != nil {
			t.Fatalf("GetInventory() error = %v", err)
		}
		if src.calls != 2 || !reply.GetNodeCoverage().GetComplete() {
			t.Fatalf("calls=%d nodeCoverage=%+v", src.calls, reply.GetNodeCoverage())
		}
	})

	t.Run("recovers transient allocation on verified card when DeviceCoverage is partial from another node", func(t *testing.T) {
		partialDevCov := &pb.Coverage{
			Entity:   "device",
			Complete: false,
			Observed: 1,
			Sources: []*pb.SourceState{
				{Source: "shared_node_informer", State: resourceview.Known},
				{Source: "registered_device_inventory", State: resourceview.Unknown, Reason: "unverified", Params: map[string]string{"completeness": "unmapped_or_unavailable_source"}},
			},
		}
		partialTransient := overviewFixtureSnapshot(completeNode, partialDevCov, incompleteOverviewCov("occupancy", "shared_pod_informer", "consumer_pending_or_changed"), "0.2", "4Gi")
		partialRecovered := overviewFixtureSnapshot(completeNode, partialDevCov, completeAlloc, "0.35", "6Gi")
		src := &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{partialTransient, partialRecovered}}
		svc := &OverviewService{source: src, retryDelay: time.Millisecond}
		reply, err := svc.GetInventory(context.Background(), &pb.InventoryRequest{})
		if err != nil {
			t.Fatalf("GetInventory() error = %v", err)
		}
		if src.calls != 2 || reply.GetDeviceCoverage().GetComplete() {
			t.Fatalf("calls=%d deviceCoverage=%+v, want 2 calls and preserved partial DeviceCoverage", src.calls, reply.GetDeviceCoverage())
		}
		if math.Abs(reply.GetSummary().GetComputeAllocatedRatio()-0.35) > 1e-9 {
			t.Fatalf("summary = %+v, want recovered compute=0.35", reply.GetSummary())
		}
	})

	t.Run("recovers transient node relist on single retry", func(t *testing.T) {
		src := &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{transientNode, good}}
		svc := &OverviewService{source: src, retryDelay: time.Millisecond}
		reply, err := svc.GetInventory(context.Background(), &pb.InventoryRequest{})
		if err != nil {
			t.Fatalf("GetInventory() error = %v", err)
		}
		if src.calls != 2 || !reply.GetNodeCoverage().GetComplete() {
			t.Fatalf("calls=%d nodeCoverage=%+v", src.calls, reply.GetNodeCoverage())
		}
	})

	t.Run("caps retry at one when transient state persists without fabricating allocations", func(t *testing.T) {
		src := &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{transientAlloc, transientAlloc, good}}
		svc := &OverviewService{source: src, retryDelay: time.Millisecond}
		reply, err := svc.GetInventory(context.Background(), &pb.InventoryRequest{})
		if err != nil {
			t.Fatalf("GetInventory() error = %v", err)
		}
		if src.calls != 2 {
			t.Fatalf("Snapshot calls = %d, want 2 (bounded 1 retry)", src.calls)
		}
		if reply.GetSummary() != nil && (reply.GetSummary().ComputeAllocatedRatio != nil || reply.GetSummary().MemoryAllocatedBytes != nil) {
			t.Fatalf("unsynced retry fabricated allocation summary: %+v", reply.GetSummary())
		}
	})

	t.Run("recovers dependent fact replay with unmatched allocation identity on single retry", func(t *testing.T) {
		src := &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{replayPendingWithUnmatchedIdentity, good}}
		svc := &OverviewService{source: src, retryDelay: time.Millisecond}
		reply, err := svc.GetInventory(context.Background(), &pb.InventoryRequest{})
		if err != nil {
			t.Fatalf("GetInventory() error = %v", err)
		}
		if src.calls != 2 || math.Abs(reply.GetSummary().GetComputeAllocatedRatio()-0.35) > 1e-9 {
			t.Fatalf("calls=%d summary=%+v, want 2 calls and recovered compute=0.35", src.calls, reply.GetSummary())
		}
	})

	for _, tc := range []struct {
		name string
		snap resourceview.Snapshot
	}{
		{name: "watch_closed allocation", snap: watchClosedAlloc},
		{name: "watch_closed plus replay pending", snap: mixedClosedAndReplay},
		{name: "watch_closed node with transient alloc", snap: watchClosedNodeWithTransientAlloc},
		{name: "standalone unmatched allocation identity", snap: standaloneUnmatchedIdentity},
		{name: "replay pending plus resource mapping failure", snap: replayPendingWithMappingFailure},
		{name: "replay pending plus watch_forbidden", snap: replayPendingWithWatchForbidden},
	} {
		t.Run("skips retry on "+tc.name, func(t *testing.T) {
			src := &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{tc.snap, good}}
			svc := &OverviewService{source: src, retryDelay: time.Millisecond}
			if _, err := svc.GetInventory(context.Background(), &pb.InventoryRequest{}); err != nil {
				t.Fatalf("GetInventory() error = %v", err)
			}
			if src.calls != 1 {
				t.Fatalf("Snapshot calls = %d, want 1 (must not retry non-transient failure)", src.calls)
			}
		})
	}

	t.Run("skips retry under tight deadline and returns degraded snapshot", func(t *testing.T) {
		src := &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{transientAlloc, good}}
		svc := &OverviewService{source: src, retryDelay: 50 * time.Millisecond}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		reply, err := svc.GetInventory(ctx, &pb.InventoryRequest{})
		if err != nil {
			t.Fatalf("GetInventory() error = %v, want degraded HTTP 200 snapshot", err)
		}
		if src.calls != 1 || len(reply.Devices) != 1 {
			t.Fatalf("calls=%d devices=%d, want 1/1", src.calls, len(reply.Devices))
		}
	})

	t.Run("honors context cancellation during retry wait", func(t *testing.T) {
		src := &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{transientAlloc, good}}
		svc := &OverviewService{source: src, retryDelay: 5 * time.Second}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()
		if _, err := svc.GetInventory(ctx, &pb.InventoryRequest{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("GetInventory() error = %v, want context.Canceled", err)
		}
		if src.calls != 1 {
			t.Fatalf("Snapshot calls = %d, want 1", src.calls)
		}
	})
}

func TestAscend910ARepeatingTemplateFractionsSumExactly(t *testing.T) {
	node := testNode("ascend-910a-0", proto.Bool(true))
	dev := testCard(node, "Ascend", "npu-910a-0", "npu-910a-0", "Ascend910A")
	dev.Configured = proto.Bool(true)
	dev.ComputeCapacityShare = resourceview.NewRatQuantity(big.NewRat(30, 30), "share", &pb.FieldState{State: resourceview.Known, Source: "node_registration", Scope: "device"})
	dev.MemoryCapacityBytes = configuredQuantity("32Gi")
	dev.AllocationCoverage = completeOverviewCov("occupancy", "shared_pod_informer", 4)

	// Ascend 910A vir02 (2/30), vir04 (4/30), vir08 (8/30), vir16 (16/30) are all repeating decimals
	// that sum to 30/30 = 1.000000 exactly.
	slices := []struct {
		podUID string
		cores  int64
		mem    string
	}{
		{"pod-vir02", 2, "2Gi"},
		{"pod-vir04", 4, "4Gi"},
		{"pod-vir08", 8, "8Gi"},
		{"pod-vir16", 16, "16Gi"},
	}
	for _, s := range slices {
		dev.EffectiveOccupancies = append(dev.EffectiveOccupancies, resourceview.EffectiveOccupancy{
			Source:                "hami_annotation:Ascend910A",
			PodUID:                types.UID(s.podUID),
			Device:                dev.Identity,
			SlotsAllocated:        configuredQuantity("1"),
			ComputeAllocatedShare: resourceview.NewRatQuantity(big.NewRat(s.cores, 30), "share", &pb.FieldState{State: resourceview.Known, Source: "device_catalog", Scope: "container"}),
			MemoryAllocatedBytes:  configuredQuantity(s.mem),
			Complete:              true,
		})
	}
	snap := resourceview.Snapshot{
		At:             time.Unix(600, 0).UTC(),
		NodeCoverage:   completeOverviewCov("node", "shared_node_informer", 1),
		DeviceCoverage: completeOverviewCov("device", "shared_node_informer", 1),
		Nodes:          []resourceview.Node{node},
		Devices:        []resourceview.Device{dev},
	}

	overviewSvc := &OverviewService{source: &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{snap}}}
	reply, err := overviewSvc.GetInventory(context.Background(), &pb.InventoryRequest{})
	if err != nil {
		t.Fatalf("GetInventory() error = %v", err)
	}
	if reply.Summary == nil || reply.Summary.ComputeAllocatedRatio == nil || reply.Summary.ComputeCapacityRatio == nil {
		t.Fatalf("Summary missing Ascend 910A compute ratios: %+v", reply.Summary)
	}
	if got := reply.Summary.GetComputeAllocatedRatio(); got != 1.0 {
		t.Fatalf("Overview ComputeAllocatedRatio = %v, want exact 1.0", got)
	}
	if got := reply.Summary.GetComputeCapacityRatio(); got != 1.0 {
		t.Fatalf("Overview ComputeCapacityRatio = %v, want exact 1.0", got)
	}

	nodeSvc := &NodeService{source: &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{snap}}}
	nodesReply, err := nodeSvc.GetAllNodes(context.Background(), &apiv1.GetAllNodesReq{UseResourceInventory: true})
	if err != nil || len(nodesReply.List) != 1 {
		t.Fatalf("GetAllNodes() = (%+v, %v)", nodesReply, err)
	}
	n := nodesReply.List[0]
	if n.GetCoreUsed() != 100 || n.GetCoreTotal() != 100 || n.GetCoreAllocationPercent() != 100.0 {
		t.Fatalf("Node 910A full sum = used:%v total:%v pct:%v, want 100/100/100.0", n.CoreUsed, n.CoreTotal, n.CoreAllocationPercent)
	}

	// Single vir02 (2/30) slice must stay known and report exact 200/30 = 6.666666...% on Node & Overview.
	devSingle := dev
	devSingle.EffectiveOccupancies = dev.EffectiveOccupancies[:1]
	devSingle.AllocationCoverage = completeOverviewCov("occupancy", "shared_pod_informer", 1)
	snapSingle := snap
	snapSingle.Devices = []resourceview.Device{devSingle}
	nodeSvcSingle := &NodeService{source: &sequenceSnapshotSource{snapshots: []resourceview.Snapshot{snapSingle}}}
	singleReply, err := nodeSvcSingle.GetAllNodes(context.Background(), &apiv1.GetAllNodesReq{UseResourceInventory: true})
	if err != nil || len(singleReply.List) != 1 {
		t.Fatalf("GetAllNodes(single vir02) = (%+v, %v)", singleReply, err)
	}
	if pct := singleReply.List[0].GetCoreAllocationPercent(); math.Abs(pct-(200.0/30.0)) > 1e-12 {
		t.Fatalf("Node single vir02 CoreAllocationPercent = %v, want %v", pct, 200.0/30.0)
	}
}
