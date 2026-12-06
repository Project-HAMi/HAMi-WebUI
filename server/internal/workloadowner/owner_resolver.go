// Package workloadowner climbs controller ownerReferences one hop at a time with
// bounded metadata-only GETs for built-in and opt-in workload kinds.
package workloadowner

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"
	"k8s.io/utils/lru"

	"vgpu/internal/biz"
	"vgpu/internal/service"
)

const (
	defaultCacheSize        = 4096
	defaultQPS              = 25.0
	defaultBurst            = 50
	defaultGetTimeout       = 1500 * time.Millisecond
	defaultHitTTL           = 5 * time.Minute
	defaultNotFoundTTL      = 20 * time.Second
	defaultTimeoutTTL       = 5 * time.Second
	defaultForbiddenMinWait = 30 * time.Second
	defaultForbiddenMaxWait = 5 * time.Minute
	defaultLookupBudget     = 500 * time.Millisecond
)

var ownerLookupsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "hami_webui_workload_owner_lookups_total",
	Help: "Workload owner metadata lookup outcomes by result.",
}, []string{"result"})

func init() {
	prometheus.MustRegister(ownerLookupsTotal)
}

// lookupResources are the intermediate kinds the default Helm role may read.
// Their metadata exposes no Pod template secrets or environment variables.
var lookupResources = map[schema.GroupKind]schema.GroupVersionResource{
	{Group: "apps", Kind: "ReplicaSet"}:  {Group: "apps", Version: "v1", Resource: "replicasets"},
	{Group: "apps", Kind: "Deployment"}:  {Group: "apps", Version: "v1", Resource: "deployments"},
	{Group: "apps", Kind: "StatefulSet"}: {Group: "apps", Version: "v1", Resource: "statefulsets"},
	{Group: "batch", Kind: "Job"}:        {Group: "batch", Version: "v1", Resource: "jobs"},
}

// frameworkResources are opt-in framework kinds whose owner may be a further CRD:
// a RayCluster run by a RayJob or RayService, a JobSet run by a TrainJob.
var frameworkResources = map[string]map[schema.GroupKind]schema.GroupVersionResource{
	"ray":    {{Group: "ray.io", Kind: "RayCluster"}: {Group: "ray.io", Version: "v1", Resource: "rayclusters"}},
	"jobset": {{Group: "jobset.x-k8s.io", Kind: "JobSet"}: {Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"}},
}

const revisionAnnotation = "deployment.kubernetes.io/revision"

// Options configures rate limiting, cache TTLs, and backoffs.
type Options struct {
	// Frameworks enables lookups through opt-in framework kinds (ray, jobset).
	Frameworks       []string
	CacheSize        int
	QPS              float64
	Burst            int
	GetTimeout       time.Duration
	LookupBudget     time.Duration
	HitTTL           time.Duration
	NotFoundTTL      time.Duration
	TimeoutTTL       time.Duration
	ForbiddenMinWait time.Duration
	ForbiddenMaxWait time.Duration
	Now              func() time.Time
}

type cachedParent struct {
	key       string
	verified  bool
	parent    *biz.WorkloadOwnerRef
	revision  string
	createdAt time.Time
	errReason string
	expiresAt time.Time
	listElem  *list.Element
}

type forbiddenState struct {
	until   time.Time
	backoff time.Duration
}

// Resolver resolves the controlling parent of a supported owner object.
type Resolver struct {
	client    metadata.Interface
	opts      Options
	resources map[schema.GroupKind]schema.GroupVersionResource
	limiter   *rate.Limiter
	flight    singleflight.Group

	mu        sync.Mutex
	cache     map[string]*cachedParent
	lru       *list.List
	forbidden *lru.Cache
	redirects *lru.Cache
}

// NewResolver constructs a bounded owner resolver.
func NewResolver(client metadata.Interface, opts Options) *Resolver {
	if opts.CacheSize <= 0 {
		opts.CacheSize = defaultCacheSize
	}
	if opts.QPS <= 0 {
		opts.QPS = defaultQPS
	}
	if opts.Burst <= 0 {
		opts.Burst = defaultBurst
	}
	if opts.GetTimeout <= 0 {
		opts.GetTimeout = defaultGetTimeout
	}
	if opts.LookupBudget <= 0 {
		opts.LookupBudget = defaultLookupBudget
	}
	if opts.HitTTL <= 0 {
		opts.HitTTL = defaultHitTTL
	}
	if opts.NotFoundTTL <= 0 {
		opts.NotFoundTTL = defaultNotFoundTTL
	}
	if opts.TimeoutTTL <= 0 {
		opts.TimeoutTTL = defaultTimeoutTTL
	}
	if opts.ForbiddenMinWait <= 0 {
		opts.ForbiddenMinWait = defaultForbiddenMinWait
	}
	if opts.ForbiddenMaxWait <= 0 {
		opts.ForbiddenMaxWait = defaultForbiddenMaxWait
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	resources := maps.Clone(lookupResources)
	for _, name := range opts.Frameworks {
		maps.Copy(resources, frameworkResources[name])
	}
	return &Resolver{
		client:    client,
		opts:      opts,
		resources: resources,
		limiter:   rate.NewLimiter(rate.Limit(opts.QPS), opts.Burst),
		cache:     make(map[string]*cachedParent),
		lru:       list.New(),
		forbidden: lru.New(opts.CacheSize),
		redirects: lru.New(opts.CacheSize),
	}
}

func (r *Resolver) resourceFor(ref biz.WorkloadOwnerRef) (schema.GroupVersionResource, bool) {
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if r == nil || err != nil {
		return schema.GroupVersionResource{}, false
	}
	gvr, ok := r.resources[schema.GroupKind{Group: gv.Group, Kind: ref.Kind}]
	return gvr, ok
}

// Supports reports whether ref is a kind this resolver can climb from.
func (r *Resolver) Supports(ref biz.WorkloadOwnerRef) bool {
	_, ok := r.resourceFor(ref)
	return ok
}

// ResolveParent returns the controlling parent of ref, nil when it has none, or a note
// (forbidden, timeout, not_found, uid_mismatch, error) when the lookup failed.
func (r *Resolver) ResolveParent(ctx context.Context, namespace string, ref biz.WorkloadOwnerRef) service.OwnerResolution {
	gvr, ok := r.resourceFor(ref)
	if r == nil || r.client == nil || !ok || ref.Name == "" {
		return service.OwnerResolution{}
	}
	if ctx.Err() != nil {
		return service.OwnerResolution{Note: "timeout"}
	}

	now := r.opts.Now()
	scopeKey := gvr.Resource + "|" + namespace
	cacheKey := fmt.Sprintf("%s|%s|%s|%s", gvr.Resource, namespace, ref.Name, ref.UID)

	var stale *cachedParent
	r.mu.Lock()
	if fb, blocked := r.forbidden.Get(scopeKey); blocked && now.Before(fb.(forbiddenState).until) {
		r.mu.Unlock()
		ownerLookupsTotal.WithLabelValues("forbidden").Inc()
		return service.OwnerResolution{Note: "forbidden"}
	}
	if entry, hit := r.cache[cacheKey]; hit {
		if now.Before(entry.expiresAt) {
			r.lru.MoveToFront(entry.listElem)
			res := service.OwnerResolution{
				Parent:    cloneOwnerRef(entry.parent),
				Revision:  entry.revision,
				CreatedAt: entry.createdAt,
				Note:      entry.errReason,
			}
			r.mu.Unlock()
			ownerLookupsTotal.WithLabelValues("hit").Inc()
			return res
		}
		if entry.verified {
			cp := *entry
			cp.parent = cloneOwnerRef(entry.parent)
			stale = &cp
		}
	}
	if ctx.Err() != nil {
		r.mu.Unlock()
		return service.OwnerResolution{Note: "timeout"}
	}
	// Enroll before releasing the cache lock. A completing fetch cannot publish
	// its entry and retire the flight between our cache miss and this DoChan.
	result := r.flight.DoChan(cacheKey, func() (interface{}, error) {
		// All callers for this UID share one bounded fetch, with independent cancellation.
		fetchCtx, cancelFetch := context.WithTimeout(context.WithoutCancel(ctx), min(r.opts.LookupBudget, r.opts.GetTimeout))
		defer cancelFetch()
		if err := r.limiter.Wait(fetchCtx); err != nil {
			return r.handleTimeout(cacheKey, stale, r.opts.Now()), nil
		}

		raw, err := r.client.Resource(gvr).Namespace(namespace).Get(fetchCtx, ref.Name, metav1.GetOptions{})
		ts := r.opts.Now()
		if err != nil {
			reason := classifyLookupError(err)
			if fetchCtx.Err() != nil || reason == "timeout" {
				return r.handleTimeout(cacheKey, stale, ts), nil
			}
			if reason == "forbidden" {
				r.recordForbidden(scopeKey, ts)
				ownerLookupsTotal.WithLabelValues("forbidden").Inc()
				return service.OwnerResolution{Note: reason}, nil
			}
			ttl := r.opts.NotFoundTTL
			if reason != "not_found" {
				ttl = 10 * time.Second
			}
			r.putCache(cacheKey, false, nil, "", time.Time{}, reason, ts.Add(ttl))
			ownerLookupsTotal.WithLabelValues(reason).Inc()
			return service.OwnerResolution{Note: reason}, nil
		}

		r.clearForbidden(scopeKey)
		if ref.UID != "" && string(raw.GetUID()) != ref.UID {
			r.putCache(cacheKey, false, nil, "", time.Time{}, "uid_mismatch", ts.Add(r.opts.NotFoundTTL))
			ownerLookupsTotal.WithLabelValues("uid_mismatch").Inc()
			return service.OwnerResolution{Note: "uid_mismatch"}, nil
		}

		var parent *biz.WorkloadOwnerRef
		if p, found := selectControllerRef(raw.GetOwnerReferences()); found {
			parent = &p
		}
		if ref.UID != "" {
			if parent != nil && parent.UID != "" {
				r.redirects.Add(ref.UID, *parent)
			} else {
				// Controllers can release a ReplicaSet while its UID stays the same.
				r.redirects.Remove(ref.UID)
			}
		}
		revision := raw.GetAnnotations()[revisionAnnotation]
		createdAt := raw.GetCreationTimestamp().Time
		r.putCache(cacheKey, true, parent, revision, createdAt, "", ts.Add(r.opts.HitTTL))
		ownerLookupsTotal.WithLabelValues("miss_ok").Inc()
		return service.OwnerResolution{
			Parent:    cloneOwnerRef(parent),
			Revision:  revision,
			CreatedAt: createdAt,
		}, nil
	})
	r.mu.Unlock()

	select {
	case <-ctx.Done():
		return service.OwnerResolution{Note: "timeout"}
	case reply := <-result:
		res := reply.Val.(service.OwnerResolution)
		res.Parent = cloneOwnerRef(res.Parent)
		return res
	}
}

func (r *Resolver) handleTimeout(cacheKey string, stale *cachedParent, now time.Time) service.OwnerResolution {
	// Keep the last verified relationship during a transient refresh timeout.
	if stale != nil && stale.verified {
		r.putCache(cacheKey, true, stale.parent, stale.revision, stale.createdAt, "", now.Add(r.opts.TimeoutTTL))
		ownerLookupsTotal.WithLabelValues("stale_fallback").Inc()
		return service.OwnerResolution{
			Parent:    cloneOwnerRef(stale.parent),
			Revision:  stale.revision,
			CreatedAt: stale.createdAt,
		}
	}
	r.putCache(cacheKey, false, nil, "", time.Time{}, "timeout", now.Add(r.opts.TimeoutTTL))
	ownerLookupsTotal.WithLabelValues("timeout").Inc()
	return service.OwnerResolution{Note: "timeout"}
}

// LookupRedirect returns the verified controlling parent of a previously resolved owner UID.
func (r *Resolver) LookupRedirect(uid string) (biz.WorkloadOwnerRef, bool) {
	if r == nil || uid == "" {
		return biz.WorkloadOwnerRef{}, false
	}
	value, found := r.redirects.Get(uid)
	if !found {
		return biz.WorkloadOwnerRef{}, false
	}
	return value.(biz.WorkloadOwnerRef), true
}

func (r *Resolver) recordForbidden(scopeKey string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	backoff := r.opts.ForbiddenMinWait
	if prev, ok := r.forbidden.Get(scopeKey); ok {
		backoff = min(prev.(forbiddenState).backoff*2, r.opts.ForbiddenMaxWait)
	}
	r.forbidden.Add(scopeKey, forbiddenState{backoff: backoff, until: now.Add(backoff)})
}

func (r *Resolver) clearForbidden(scopeKey string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forbidden.Remove(scopeKey)
}

func (r *Resolver) putCache(key string, verified bool, parent *biz.WorkloadOwnerRef, revision string, createdAt time.Time, errReason string, expiresAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.cache[key]; ok {
		existing.verified = verified
		existing.parent = cloneOwnerRef(parent)
		existing.revision = revision
		existing.createdAt = createdAt
		existing.errReason = errReason
		existing.expiresAt = expiresAt
		r.lru.MoveToFront(existing.listElem)
		return
	}
	for r.lru.Len() >= r.opts.CacheSize {
		oldest := r.lru.Back()
		if oldest == nil {
			break
		}
		evict := oldest.Value.(*cachedParent)
		delete(r.cache, evict.key)
		r.lru.Remove(oldest)
	}
	item := &cachedParent{
		key:       key,
		verified:  verified,
		parent:    cloneOwnerRef(parent),
		revision:  revision,
		createdAt: createdAt,
		errReason: errReason,
		expiresAt: expiresAt,
	}
	item.listElem = r.lru.PushFront(item)
	r.cache[key] = item
}

func selectControllerRef(refs []metav1.OwnerReference) (biz.WorkloadOwnerRef, bool) {
	for i := range refs {
		ref := refs[i]
		if ref.Controller != nil && *ref.Controller {
			return biz.WorkloadOwnerRef{
				APIVersion: ref.APIVersion,
				Kind:       ref.Kind,
				Name:       ref.Name,
				UID:        string(ref.UID),
			}, true
		}
	}
	return biz.WorkloadOwnerRef{}, false
}

func classifyLookupError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		return "timeout"
	case apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):
		return "forbidden"
	case apierrors.IsNotFound(err):
		return "not_found"
	case apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err):
		return "timeout"
	default:
		return "error"
	}
}

func cloneOwnerRef(in *biz.WorkloadOwnerRef) *biz.WorkloadOwnerRef {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}
