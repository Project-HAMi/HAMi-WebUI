package data

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	"vgpu/internal/conf"
	"vgpu/internal/devicecatalog"
)

func TestResourceFactsProductionSourceUsesLocalSharedCaches(t *testing.T) {
	p := factTestPod()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid", ResourceVersion: "1", Annotations: map[string]string{"hami.io/node-nvidia-register": "GPU-a,10,16384,100,T4,0,true:"}}}
	client := fake.NewSimpleClientset(p, node)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	data := &Data{k8sCl: client, informers: informers.NewSharedInformerFactory(client, 0), ctx: ctx}
	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	catalog.current.ResourceNames = map[string]devicecatalog.DeviceResourceNames{"NVIDIA": {Count: "nvidia.com/gpu"}}
	logger := log.NewStdLogger(io.Discard)
	repo, err := NewPodRepo(data, logger, &conf.Bootstrap{}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	// Older configs may omit NVIDIA and carry selectors for other providers.
	providers := NewNodeProviders(data, map[string]string{"FutureVendor": "broken ("}, logger, catalog)
	source := NewResourceSnapshotSource(data, providers, logger, catalog, NewPodFactsLedger(repo))
	if err := wait.PollUntilContextTimeout(context.Background(), time.Millisecond*10, time.Second*3, true, func(context.Context) (bool, error) {
		snapshot, err := source.Snapshot(context.Background())
		return len(snapshot.Devices) == 1 && len(snapshot.Devices[0].EffectiveOccupancies) == 1, err
	}); err != nil {
		t.Fatal(err)
	}
	before := len(client.Actions())
	first, err := source.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Devices[0].EffectiveOccupancies[0].ComputeAllocatedShare.Unit != "share" || first.Devices[0].ComputeCapacityShare.Unit != "share" {
		t.Fatal("share unit changed at provider boundary")
	}
	first.Devices[0].Identity.Node = "mutated"
	first.Nodes[0].Name = "mutated"
	second, err := source.Snapshot(context.Background())
	if err != nil || second.Devices[0].Identity.Node != "node-a" || second.Nodes[0].Name != "node-a" {
		t.Fatal("read mutated shared facts")
	}
	if len(client.Actions()) != before {
		t.Fatal("resource snapshot performed network reads")
	}
	card := second.Devices[0]
	if v, ok := card.MemoryCapacityBytes.Value.AsInt64(); !ok || v != 16384*1024*1024 || card.MemoryUsedBytes.Value != nil || second.DeviceCoverage.Complete {
		t.Fatal("snapshot changed capacity units or fabricated telemetry/completeness")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := source.Snapshot(canceled); err != context.Canceled {
		t.Fatal("canceled snapshot ignored")
	}
}

func TestResourceSnapshotSourceContinuityLagAndDeleteGuard(t *testing.T) {
	p := factTestPod()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid", ResourceVersion: "1", Annotations: map[string]string{"hami.io/node-nvidia-register": "GPU-a,10,16384,100,T4,0,true:"}}}
	client := fake.NewSimpleClientset(p, node)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	data := &Data{k8sCl: client, informers: informers.NewSharedInformerFactory(client, 0), ctx: ctx}
	catalog := &mutableCatalog{current: loadedTestCatalog(t)}
	catalog.current.ResourceNames = map[string]devicecatalog.DeviceResourceNames{"NVIDIA": {Count: "nvidia.com/gpu"}}
	logger := log.NewStdLogger(io.Discard)
	repo, err := NewPodRepo(data, logger, &conf.Bootstrap{}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	providers := NewNodeProviders(data, nil, logger, catalog)
	source := NewResourceSnapshotSource(data, providers, logger, catalog, NewPodFactsLedger(repo)).(*resourceSnapshotSource)

	if err := wait.PollUntilContextTimeout(context.Background(), time.Millisecond*10, time.Second*3, true, func(context.Context) (bool, error) {
		snap, err := source.Snapshot(context.Background())
		return err == nil && len(snap.Devices) == 1 && len(snap.VerifiedBindings) == 3, err
	}); err != nil {
		t.Fatal(err)
	}

	snap1, err := source.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap1.Devices) != 1 || snap1.Devices[0].Identity.DeviceID != "GPU-a" {
		t.Fatalf("Snapshot devices = %+v, want GPU-a", snap1.Devices)
	}
	if len(snap1.Nodes) != 1 || snap1.Nodes[0].UID != "node-uid" || snap1.Nodes[0].Name != "node-a" {
		t.Fatalf("Snapshot nodes = %+v, want node-a/node-uid", snap1.Nodes)
	}

	// Mutating returned slices, maps, and nested device fields must not affect subsequent snapshots.
	snap1.Devices[0].Model = "MutatedByCaller"
	snap1.Devices[0].States["kind"] = nil
	if len(snap1.Devices[0].BindingAliases) > 0 {
		snap1.Devices[0].BindingAliases[0] = "mutated-alias"
	}
	snapCheck, err := source.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapCheck.Devices[0].Model == "MutatedByCaller" || snapCheck.Devices[0].States["kind"] == nil {
		t.Fatalf("caller mutation leaked into subsequent Snapshot(): %+v", snapCheck.Devices[0])
	}

	// Stale DeleteFunc callback must not remove a live Pod still present in podLister.
	repo.onFactsDelete(p)
	if _, ok := repo.facts.Get(p.UID); !ok {
		t.Fatal("stale delete removed live Pod from ledger")
	}

	// Lagging InputRevision preserves the live Pod/Device while degrading AllocationCoverage.
	entry, ok := repo.facts.Get(p.UID)
	if !ok {
		t.Fatal("missing pod entry")
	}
	if !repo.facts.PutWithRevision(entry.Facts, func() bool { return true }, "stale-input-rev") {
		t.Fatal("expected stale PutWithRevision to succeed")
	}
	snap2, err := source.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap2.Devices) != 1 || len(snap2.Devices[0].EffectiveOccupancies) != 1 {
		t.Fatalf("lagging pod or device dropped: devices=%d occupancies=%d", len(snap2.Devices), len(snap2.Devices[0].EffectiveOccupancies))
	}
	if len(snap2.VerifiedBindings) != 0 {
		t.Fatalf("expected lagging Pod bindings excluded from VerifiedBindings, got %+v", snap2.VerifiedBindings)
	}
	allocCov := snap2.Devices[0].AllocationCoverage
	if allocCov.Complete {
		t.Fatal("expected incomplete AllocationCoverage under InputRevision lag")
	}
	foundPending := false
	for _, s := range allocCov.Sources {
		if s.Params["continuity"] == "dependent_fact_replay_pending" {
			foundPending = true
			break
		}
	}
	if !foundPending {
		t.Fatalf("expected dependent_fact_replay_pending source, got %+v", allocCov.Sources)
	}
}
