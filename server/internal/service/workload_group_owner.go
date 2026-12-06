package service

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"

	pb "vgpu/api/v1"
	"vgpu/internal/biz"
)

// OwnerResolution is the controlling parent of an owner object, or a note when the lookup failed.
type OwnerResolution struct {
	Parent *biz.WorkloadOwnerRef
	// Deployment revision recorded on a ReplicaSet, when present.
	Revision string
	// Real metadata.creationTimestamp of the queried object when directly fetched.
	CreatedAt time.Time
	Note      string
}

// OwnerResolver climbs one controller hop for built-in and opt-in workload kinds.
type OwnerResolver interface {
	Supports(ref biz.WorkloadOwnerRef) bool
	ResolveParent(ctx context.Context, namespace string, ref biz.WorkloadOwnerRef) OwnerResolution
	LookupRedirect(uid string) (biz.WorkloadOwnerRef, bool)
}

const (
	// maxOwnerHops bounds the climb from a Pod to its workload root.
	maxOwnerHops = 6
	// maxOwnerLookupConcurrency bounds cold-cache parallel metadata GETs.
	maxOwnerLookupConcurrency = 8
)

// ownerChain records a Pod's direct controller, resolved workload root, verified ancestor UIDs,
// CronJob source (for Jobs), Deployment revision, and observed root creation time.
type ownerChain struct {
	direct        *biz.WorkloadOwnerRef
	root          biz.WorkloadOwnerRef
	source        *biz.WorkloadOwnerRef
	ancestors     []string
	revision      string
	rootCreatedAt time.Time
	note          string
}

// isLongLivedController reports whether kind is a continuously-reconciled controller whose
// historical Succeeded/Failed (e.g. Evicted) Pods must not poison active workload health.
func isLongLivedController(kind string) bool {
	switch kind {
	case "Deployment", "ReplicaSet", "StatefulSet", "DaemonSet",
		"InferenceService", "LeaderWorkerSet", "RayCluster", "RayService", "Notebook":
		return true
	default:
		return false
	}
}

// frameworkLookupNote names the opt-in lookup that could identify a framework kind's owner.
func frameworkLookupNote(ref biz.WorkloadOwnerRef) string {
	switch {
	case ownerIs(ref, "ray.io", "RayCluster"):
		return "ray_lookup_off"
	case ownerIs(ref, "jobset.x-k8s.io", "JobSet"):
		return "jobset_lookup_off"
	}
	return ""
}

type podOwnerLookup func(uid string) (biz.PodOwnerMeta, bool)

// prewarmOwners resolves distinct climbable direct owners concurrently with bounded parallelism
// so cold caches do not serialize hundreds of metadata GETs.
func (s *WorkloadService) prewarmOwners(ctx context.Context, lookup podOwnerLookup, podUIDs []string) {
	if s.owners == nil || len(podUIDs) <= 1 {
		return
	}
	type task struct {
		podUID    string
		podName   string
		namespace string
	}
	seenOwner := make(map[string]struct{}, len(podUIDs))
	tasks := make([]task, 0, len(podUIDs))
	for _, uid := range podUIDs {
		meta, ok := lookup(uid)
		if !ok || meta.Owner == nil || !s.owners.Supports(*meta.Owner) {
			continue
		}
		key := meta.Namespace + "|" + meta.Owner.Kind + "|" + meta.Owner.Name + "|" + meta.Owner.UID
		if _, dup := seenOwner[key]; dup {
			continue
		}
		seenOwner[key] = struct{}{}
		tasks = append(tasks, task{podUID: uid, podName: meta.Name, namespace: meta.Namespace})
	}
	if len(tasks) <= 1 {
		return
	}
	workers := min(maxOwnerLookupConcurrency, len(tasks))
	ch := make(chan task, len(tasks))
	for _, t := range tasks {
		ch <- t
	}
	close(ch)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for t := range ch {
				if ctx.Err() != nil {
					return
				}
				_ = s.resolveOwner(ctx, t.podUID, t.podName, t.namespace, lookup)
			}
		}()
	}
	wg.Wait()
}

// resolveOwner climbs from the Pod's controller to the workload root. A Job started by
// a CronJob stays its own workload, one per run, and reports the CronJob as its source.
func (s *WorkloadService) resolveOwner(ctx context.Context, podUID, podName, namespace string, lookup podOwnerLookup) ownerChain {
	meta, ok := lookup(podUID)
	if !ok || meta.Owner == nil || meta.Owner.Kind == "" || meta.Owner.Name == "" {
		if podName == "" && ok {
			podName = meta.Name
		}
		var created time.Time
		if ok {
			created = meta.CreatedAt
		}
		return ownerChain{
			root:          biz.WorkloadOwnerRef{APIVersion: "v1", Kind: "Pod", Name: podName, UID: podUID},
			rootCreatedAt: created,
		}
	}
	first := *meta.Owner
	chain := ownerChain{direct: &first, root: first}
	for hop := 0; hop < maxOwnerHops; hop++ {
		if chain.root.UID != "" {
			chain.ancestors = append(chain.ancestors, chain.root.UID)
		}
		if ownerIs(chain.root, "", "Pod") {
			// LWS worker StatefulSets are owned by their leader Pod; resolve via Pod cache (0 API calls).
			leader, found := lookup(chain.root.UID)
			if !found || leader.Owner == nil {
				break
			}
			chain.root = *leader.Owner
			continue
		}
		if s.owners == nil || !s.owners.Supports(chain.root) {
			if note := frameworkLookupNote(chain.root); note != "" {
				chain.note = note
			} else if s.owners == nil && (ownerIs(chain.root, "apps", "ReplicaSet") ||
				ownerIs(chain.root, "batch", "Job") ||
				(ownerIs(chain.root, "apps", "StatefulSet") && meta.RoleKind == biz.PodRoleKindReplicaGroup)) {
				chain.note = "lookup_disabled"
			}
			break
		}
		res := s.owners.ResolveParent(ctx, namespace, chain.root)
		if hop == 0 {
			chain.revision = res.Revision
		}
		if res.Parent == nil {
			if res.Note == "" {
				chain.rootCreatedAt = res.CreatedAt
			} else {
				chain.note = res.Note
			}
			break
		}
		if ownerIs(*res.Parent, "batch", "CronJob") {
			src := *res.Parent
			chain.source = &src
			chain.rootCreatedAt = res.CreatedAt
			break
		}
		chain.root = *res.Parent
	}
	return chain
}

func ownerIs(ref biz.WorkloadOwnerRef, group, kind string) bool {
	if ref.Kind != kind {
		return false
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Group == group
}

func groupKey(ns string, root biz.WorkloadOwnerRef) string {
	if root.UID != "" {
		return root.UID
	}
	return ns + "/" + root.Kind + "/" + root.Name
}

func toProtoOwner(ref biz.WorkloadOwnerRef) *pb.WorkloadOwner {
	return &pb.WorkloadOwner{
		ApiVersion: ref.APIVersion,
		Kind:       ref.Kind,
		Name:       ref.Name,
		Uid:        ref.UID,
	}
}

// buildMemberGroups splits effective Pods by Deployment revision, LWS replica group, or
// framework role so consumers never duplicate grouping rules.
func buildMemberGroups(g *workloadGroupAccum, pods []*podBuildResult) []*pb.WorkloadMemberGroup {
	type groupAcc struct {
		group    *pb.WorkloadMemberGroup
		tag      string
		revision int
	}
	byKey := map[string]*groupAcc{}
	order := []string{}
	byRevision := ownerIs(biz.WorkloadOwnerRef{APIVersion: g.owner.GetApiVersion(), Kind: g.owner.GetKind()}, "apps", "Deployment")
	for _, p := range pods {
		uid := p.summary.PodUid
		key, kind, name := "all", "all", ""
		if d := g.directOwners[uid]; byRevision && d != nil && ownerIs(biz.WorkloadOwnerRef{APIVersion: d.ApiVersion, Kind: d.Kind}, "apps", "ReplicaSet") {
			key, kind, name = "revision:"+d.Uid, "revision", d.Name
		} else if p.meta.Role != "" {
			key, kind, name = p.meta.RoleKind+":"+p.meta.Role, p.meta.RoleKind, p.meta.Role
		}

		acc := byKey[key]
		if acc == nil {
			acc = &groupAcc{
				group:    &pb.WorkloadMemberGroup{Key: key, Kind: kind, Name: name},
				revision: -1,
			}
			if kind == "revision" {
				if n, err := strconv.Atoi(g.revisions[g.directOwners[uid].GetUid()]); err == nil {
					acc.revision = n
				}
			}
			byKey[key] = acc
			order = append(order, key)
		}
		if acc.tag == "" {
			for _, ctr := range p.summary.Containers {
				if ctr.Kind == "regular" && ctr.Image != "" {
					if tag := singleImageTag(ctr.Image); tag != "" {
						acc.tag = tag
						break
					}
				}
			}
		}
		acc.group.PodUids = append(acc.group.PodUids, uid)
		if p.summary.Pending {
			acc.group.PendingPods++
		}
		if isPodStatusAbnormal(p.summary.Status) {
			acc.group.AbnormalPods++
		}
	}

	out := make([]*pb.WorkloadMemberGroup, 0, len(order))
	tags := map[string]struct{}{}
	newest, unknownRevision := "", false
	for _, key := range order {
		acc := byKey[key]
		out = append(out, acc.group)
		if acc.group.Kind == "revision" {
			tags[acc.tag] = struct{}{}
			if acc.revision < 0 {
				unknownRevision = true
			} else if newest == "" || acc.revision > byKey[newest].revision {
				newest = key
			}
		}
	}
	if unknownRevision {
		newest = ""
	}
	revisions := 0
	for _, grp := range out {
		if grp.Kind == "revision" {
			revisions++
		}
	}
	if revisions > 1 {
		_, missing := tags[""]
		for _, grp := range out {
			if grp.Kind != "revision" {
				continue
			}
			grp.Newest = grp.Key == newest
			if len(tags) == revisions && !missing {
				grp.ImageTag = byKey[grp.Key].tag
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return memberGroupLess(out[i], out[j]) })
	return out
}

func memberGroupLess(a, b *pb.WorkloadMemberGroup) bool {
	if a.Newest != b.Newest {
		return a.Newest
	}
	if a.Kind == "replica_group" && b.Kind == "replica_group" {
		ai, aerr := strconv.Atoi(a.Name)
		bi, berr := strconv.Atoi(b.Name)
		if aerr == nil && berr == nil {
			return ai < bi
		}
	}
	if ra, rb := rolePriority(a.Name), rolePriority(b.Name); ra != rb {
		return ra < rb
	}
	return a.Name < b.Name
}

// rolePriority puts coordinators (head, master, launcher, leader) before workers.
func rolePriority(role string) int {
	switch role {
	case "head", "master", "launcher", "leader", "chief", "driver":
		return 0
	}
	return 1
}

func singleImageTag(img string) string {
	img, _, _ = strings.Cut(img, "@")
	if i := strings.LastIndexByte(img, ':'); i > strings.LastIndexByte(img, '/') {
		return img[i+1:]
	}
	return ""
}
