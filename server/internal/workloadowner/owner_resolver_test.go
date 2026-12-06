package workloadowner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"

	"vgpu/internal/biz"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := fake.NewTestScheme()
	if err := metav1.AddMetaToScheme(scheme); err != nil {
		t.Fatalf("AddMetaToScheme: %v", err)
	}
	return scheme
}

func partialMeta(apiVersion, kind, ns, name, uid string, created time.Time, annotations map[string]string, owners ...metav1.OwnerReference) *metav1.PartialObjectMetadata {
	return &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: apiVersion, Kind: kind},
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         ns,
			Name:              name,
			UID:               k8stypes.UID(uid),
			CreationTimestamp: metav1.NewTime(created),
			Annotations:       annotations,
			OwnerReferences:   owners,
		},
	}
}

func ctrlOwner(apiVersion, kind, name, uid string) metav1.OwnerReference {
	t := true
	return metav1.OwnerReference{
		APIVersion: apiVersion,
		Kind:       kind,
		Name:       name,
		UID:        k8stypes.UID(uid),
		Controller: &t,
	}
}

func TestResolverParentRevisionCreatedAtAndCache(t *testing.T) {
	createdRS := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	createdDeploy := time.Date(2026, 5, 1, 8, 0, 0, 0, time.UTC)

	client := fake.NewSimpleMetadataClient(
		newTestScheme(t),
		partialMeta("apps/v1", "ReplicaSet", "prod", "web-rs", "rs-1", createdRS,
			map[string]string{revisionAnnotation: "7"},
			ctrlOwner("apps/v1", "Deployment", "web", "deploy-1"),
		),
		partialMeta("apps/v1", "Deployment", "prod", "web", "deploy-1", createdDeploy, nil),
	)
	var gets atomic.Int32
	client.PrependReactor("get", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		gets.Add(1)
		return false, nil, nil
	})

	now := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	r := NewResolver(client, Options{Now: func() time.Time { return now }})

	rsRef := biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-rs", UID: "rs-1"}
	res := r.ResolveParent(context.Background(), "prod", rsRef)
	if res.Note != "" || res.Parent == nil || res.Parent.UID != "deploy-1" || res.Revision != "7" {
		t.Fatalf("ResolveParent(rs) = %+v, want parent deploy-1 revision 7", res)
	}
	if !res.CreatedAt.Equal(createdRS) {
		t.Fatalf("ResolveParent(rs).CreatedAt = %v, want %v", res.CreatedAt, createdRS)
	}

	deployRes := r.ResolveParent(context.Background(), "prod", *res.Parent)
	if deployRes.Note != "" || deployRes.Parent != nil || !deployRes.CreatedAt.Equal(createdDeploy) {
		t.Fatalf("ResolveParent(deploy) = %+v, want root with createdAt %v", deployRes, createdDeploy)
	}

	// Second call hits cache with zero extra GETs.
	_ = r.ResolveParent(context.Background(), "prod", rsRef)
	if gets.Load() != 2 {
		t.Fatalf("expected 2 total GETs with cache hit, got %d", gets.Load())
	}

	// Redirect table resolves RS UID -> Deployment.
	if redir, ok := r.LookupRedirect("rs-1"); !ok || redir.UID != "deploy-1" {
		t.Fatalf("LookupRedirect(rs-1) = (%+v, %v), want deploy-1", redir, ok)
	}
}

func TestResolverStaleFallbackPreventsDeploymentFlickerOnRefreshTimeout(t *testing.T) {
	createdRS := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	client := fake.NewSimpleMetadataClient(
		newTestScheme(t),
		partialMeta("apps/v1", "ReplicaSet", "prod", "llm-rs", "rs-uid", createdRS,
			map[string]string{revisionAnnotation: "3"},
			ctrlOwner("apps/v1", "Deployment", "llm", "deploy-uid"),
		),
	)
	var failTimeout atomic.Bool
	var gets atomic.Int32
	client.PrependReactor("get", "replicasets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		gets.Add(1)
		if failTimeout.Load() {
			return true, nil, context.DeadlineExceeded
		}
		return false, nil, nil
	})

	var mu sync.Mutex
	now := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	r := NewResolver(client, Options{
		HitTTL:     time.Minute,
		TimeoutTTL: 5 * time.Second,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
	})

	rsRef := biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "llm-rs", UID: "rs-uid"}
	first := r.ResolveParent(context.Background(), "prod", rsRef)
	if first.Parent == nil || first.Parent.UID != "deploy-uid" {
		t.Fatalf("initial resolve = %+v, want deploy-uid", first)
	}

	// Expire cache and inject transient API server timeout.
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	failTimeout.Store(true)

	staleCounter := ownerLookupsTotal.WithLabelValues("stale_fallback")
	before := testutil.ToFloat64(staleCounter)
	staleRes := r.ResolveParent(context.Background(), "prod", rsRef)
	if staleRes.Note != "" || staleRes.Parent == nil || staleRes.Parent.UID != "deploy-uid" || staleRes.Revision != "3" {
		t.Fatalf("stale fallback = %+v, want verified deploy-uid without flickering back to ReplicaSet", staleRes)
	}

	// Immediate follow-up within TimeoutTTL must not hammer the API server.
	_ = r.ResolveParent(context.Background(), "prod", rsRef)
	if gets.Load() != 2 {
		t.Fatalf("expected 2 GETs (1 initial + 1 timed-out refresh, 3rd cached), got %d", gets.Load())
	}

	if n, err := testutil.GatherAndCount(prometheus.DefaultGatherer, "hami_webui_workload_owner_lookups_total"); err != nil || n == 0 {
		t.Fatalf("registered lookup metrics = %d, %v", n, err)
	}
	if delta := testutil.ToFloat64(staleCounter) - before; delta != 1 {
		t.Fatalf("stale_fallback increment = %g, want 1", delta)
	}
}

func TestResolverUncachedTimeoutAndForbiddenBackoffAndUIDMismatch(t *testing.T) {
	client := fake.NewSimpleMetadataClient(
		newTestScheme(t),
		partialMeta("apps/v1", "ReplicaSet", "prod", "recreated-rs", "rs-new", time.Now(), nil),
	)
	var mode atomic.Value
	mode.Store("timeout")
	var gets atomic.Int32
	client.PrependReactor("get", "replicasets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		gets.Add(1)
		switch mode.Load().(string) {
		case "timeout":
			return true, nil, errors.Join(context.DeadlineExceeded)
		case "forbidden":
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "replicasets"}, "x", errors.New("denied"))
		default:
			return false, nil, nil
		}
	})

	now := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	r := NewResolver(client, Options{
		TimeoutTTL:       5 * time.Second,
		ForbiddenMinWait: 30 * time.Second,
		Now:              func() time.Time { return now },
	})

	// Uncached timeout returns timeout note and negative-caches briefly.
	rs1 := biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "slow-rs", UID: "slow-1"}
	if got := r.ResolveParent(context.Background(), "prod", rs1); got.Note != "timeout" {
		t.Fatalf("uncached timeout = %+v, want timeout", got)
	}
	if got := r.ResolveParent(context.Background(), "prod", rs1); got.Note != "timeout" {
		t.Fatalf("cached timeout = %+v, want timeout", got)
	}
	if gets.Load() != 1 {
		t.Fatalf("expected negative cache on timeout (1 GET), got %d", gets.Load())
	}

	// Forbidden triggers namespace-scoped backoff.
	mode.Store("forbidden")
	rs2 := biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "denied-rs", UID: "denied-1"}
	if got := r.ResolveParent(context.Background(), "restricted", rs2); got.Note != "forbidden" {
		t.Fatalf("forbidden = %+v, want forbidden", got)
	}
	getsBefore := gets.Load()
	if got := r.ResolveParent(context.Background(), "restricted", biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "other-rs", UID: "other-1"}); got.Note != "forbidden" {
		t.Fatalf("forbidden backoff = %+v, want forbidden", got)
	}
	if gets.Load() != getsBefore {
		t.Fatalf("expected forbidden backoff to skip GETs")
	}

	// UID mismatch rejects recreated object.
	mode.Store("pass")
	staleRef := biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "recreated-rs", UID: "rs-old"}
	if got := r.ResolveParent(context.Background(), "prod", staleRef); got.Note != "uid_mismatch" {
		t.Fatalf("uid mismatch = %+v, want uid_mismatch", got)
	}
}

func TestResolverOptInFrameworksAndConcurrentRaceSafety(t *testing.T) {
	client := fake.NewSimpleMetadataClient(
		newTestScheme(t),
		partialMeta("ray.io/v1", "RayCluster", "ml", "ray-c1", "rc-1", time.Now(), nil,
			ctrlOwner("ray.io/v1", "RayJob", "ray-j1", "rj-1"),
		),
	)
	rayRef := biz.WorkloadOwnerRef{APIVersion: "ray.io/v1", Kind: "RayCluster", Name: "ray-c1", UID: "rc-1"}

	defaultResolver := NewResolver(client, Options{})
	if defaultResolver.Supports(rayRef) {
		t.Fatalf("ray framework lookup must be disabled by default")
	}

	rayResolver := NewResolver(client, Options{Frameworks: []string{"ray"}})
	if !rayResolver.Supports(rayRef) {
		t.Fatalf("ray framework lookup must be enabled when opted in")
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := rayResolver.ResolveParent(context.Background(), "ml", rayRef)
			if res.Parent == nil || res.Parent.UID != "rj-1" {
				t.Errorf("concurrent ray resolve = %+v, want rj-1", res)
			}
		}()
	}
	wg.Wait()
}

func TestResolverRedirectsStayWithinCacheSize(t *testing.T) {
	const namespace = "train"
	parent := ctrlOwner("apps/v1", "Deployment", "worker", "deployment-uid")
	client := fake.NewSimpleMetadataClient(newTestScheme(t),
		partialMeta("apps/v1", "ReplicaSet", namespace, "worker-old", "old", time.Now(), nil, parent),
		partialMeta("apps/v1", "ReplicaSet", namespace, "worker-new", "new", time.Now(), nil, parent),
		partialMeta("apps/v1", "Deployment", namespace, "worker", "deployment-uid", time.Now(), nil))
	r := NewResolver(client, Options{CacheSize: 1})
	for _, uid := range []string{"old", "new"} {
		res := r.ResolveParent(context.Background(), namespace, biz.WorkloadOwnerRef{
			APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "worker-" + uid, UID: uid,
		})
		if res.Parent == nil || res.Parent.UID != "deployment-uid" {
			t.Fatalf("resolve %s = %+v", uid, res)
		}
		root := r.ResolveParent(context.Background(), namespace, *res.Parent)
		if root.Note != "" || root.Parent != nil {
			t.Fatalf("resolve Deployment = %+v", root)
		}
	}
	if _, ok := r.LookupRedirect("old"); ok {
		t.Error("evicted ReplicaSet still has a redirect")
	}
	if _, ok := r.LookupRedirect("new"); !ok {
		t.Error("most recent ReplicaSet lost its redirect")
	}
}

func TestCanceledLookupDoesNotNegativeCacheHealthyOwner(t *testing.T) {
	client := fake.NewSimpleMetadataClient(newTestScheme(t),
		partialMeta("apps/v1", "ReplicaSet", "prod", "serving-rs", "rs", time.Now(), nil,
			ctrlOwner("apps/v1", "Deployment", "serving", "deployment")))
	r := NewResolver(client, Options{})
	ref := biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "serving-rs", UID: "rs"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = r.ResolveParent(ctx, "prod", ref)
	res := r.ResolveParent(context.Background(), "prod", ref)
	if res.Parent == nil || res.Parent.UID != "deployment" {
		t.Fatalf("healthy request after canceled request = %+v, want Deployment", res)
	}
}

type lookupWaitContext struct {
	context.Context
	waiting func()
}

func (c lookupWaitContext) Done() <-chan struct{} {
	c.waiting()
	return c.Context.Done()
}

func TestCanceledCallerStopsWaitingForSharedLookup(t *testing.T) {
	client := fake.NewSimpleMetadataClient(newTestScheme(t),
		partialMeta("apps/v1", "ReplicaSet", "prod", "serving-rs", "rs", time.Now(), nil,
			ctrlOwner("apps/v1", "Deployment", "serving", "deployment")))
	started, release := make(chan struct{}), make(chan struct{})
	signalStart := sync.OnceFunc(func() { close(started) })
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	client.PrependReactor("get", "replicasets", func(k8stesting.Action) (bool, runtime.Object, error) {
		signalStart()
		<-release
		return false, nil, nil
	})
	r := NewResolver(client, Options{})
	ref := biz.WorkloadOwnerRef{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "serving-rs", UID: "rs"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan string, 1)
	go func() { done <- r.ResolveParent(ctx, "prod", ref).Note }()
	<-started
	joined := make(chan *biz.WorkloadOwnerRef, 1)
	waiting := make(chan struct{})
	follower := lookupWaitContext{context.Background(), sync.OnceFunc(func() { close(waiting) })}
	go func() { joined <- r.ResolveParent(follower, "prod", ref).Parent }()
	<-waiting
	cancel()
	select {
	case note := <-done:
		if note != "timeout" {
			t.Fatalf("canceled caller note = %q", note)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled caller still waiting for shared lookup")
	}
	unblock()
	if parent := <-joined; parent == nil || parent.UID != "deployment" || len(client.Actions()) != 1 {
		t.Fatalf("healthy caller parent = %v, GETs = %d, want deployment and one GET", parent, len(client.Actions()))
	}
}
