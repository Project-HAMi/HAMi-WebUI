package service

import (
	"context"
	"maps"
	"math/big"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/resourceview"
)

const (
	workloadStatusAbnormal = "abnormal"
	workloadStatusPartial  = "partial"
	workloadStatusDegraded = "degraded"
)

type workloadGroupAccum struct {
	key            string
	owner          *pb.WorkloadOwner
	source         *pb.WorkloadOwner
	namespace      string
	rootCreatedAt  time.Time
	resolutionNote string
	directOwners   map[string]*pb.WorkloadOwner
	revisions      map[string]string
	ancestors      map[string]struct{}
	rawPods        map[string]*podBuildResult
	effectivePods  []*podBuildResult
	summary        *pb.WorkloadGroupSummary
}

type groupFilters struct {
	status    string
	namespace string
	nodeName  string
	nodeUID   string
	deviceID  string
	keyword   string
}

func (f groupFilters) matchesNode(name, uid string) bool {
	return (f.nodeName == "" || name == f.nodeName) && (f.nodeUID == "" || uid == f.nodeUID)
}

// ListWorkloadGroups returns paginated controller-level workload groups backed by
// the shared Pod-UID owner projection, spec-complete Pod health, and unified peak ledger.
func (s *WorkloadService) ListWorkloadGroups(ctx context.Context, req *pb.ListWorkloadGroupsRequest) (*pb.WorkloadGroupsReply, error) {
	reply := &pb.WorkloadGroupsReply{
		Items:                []*pb.WorkloadGroupSummary{},
		StatusCounts:         map[string]int32{},
		NamespaceCounts:      map[string]int32{},
		NodeCounts:           map[string]int32{},
		DeviceCounts:         map[string]int32{},
		NamespaceAllocations: []*pb.WorkloadNamespaceAllocation{},
	}

	filters := groupFilters{
		status:    strings.TrimSpace(req.GetStatus()),
		namespace: strings.TrimSpace(req.GetNamespace()),
		nodeName:  strings.TrimSpace(req.GetNodeName()),
		nodeUID:   strings.TrimSpace(req.GetNodeUid()),
		deviceID:  strings.TrimSpace(req.GetDeviceId()),
		keyword:   strings.TrimSpace(req.GetKeyword()),
	}
	_, unscopedRows, err := s.listMergedWorkloads(ctx, "", filters.nodeUID)
	if err != nil {
		return nil, err
	}
	groups, devIndex, err := s.buildWorkloadGroups(ctx, unscopedRows, filters)
	if err != nil {
		return nil, err
	}
	if filters.nodeUID == "" {
		capState := s.clusterCapacity(ctx)
		reply.ClusterCapacity = alignClusterCapacityWithAllocations(capState, groups, devIndex)
		reply.NamespaceAllocations = buildNamespaceAllocations(groups, capState.excludedMIG)
	}

	var deviceNodes map[string]bool
	if filters.deviceID != "" {
		deviceNodes = s.nodesHoldingDevice(ctx, filters.deviceID, unscopedRows)
	}

	filtered := make([]*workloadGroupAccum, 0, len(groups))
	for _, g := range groups {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if groupMatchesScope(g, filters, false, false, false, false) {
			reply.StatusCounts[workloadStatusAll]++
			reply.StatusCounts[workloadFilterBucket(g.summary)]++
			if groupMatchesStatus(g, workloadStatusPending) {
				reply.PendingMatchingGroups++
			}
		}
		if groupMatchesScope(g, filters, true, true, false, false) && g.namespace != "" {
			reply.NamespaceCounts[g.namespace]++
		}
		if groupMatchesScope(g, filters, true, false, false, true) {
			seenDev := map[string]struct{}{}
			for _, p := range g.effectivePods {
				if !filters.matchesNode(p.summary.NodeName, p.summary.NodeUid) {
					continue
				}
				for _, a := range p.cardAllocs {
					if a.deviceID == "" {
						continue
					}
					if _, ok := seenDev[a.deviceID]; !ok {
						seenDev[a.deviceID] = struct{}{}
						reply.DeviceCounts[a.deviceID]++
					}
				}
			}
		}

		// Node counts keep the active device_id filter only for nodes holding that device.
		seenNodes := map[string]struct{}{}
		matchWithoutNodeWithDev := groupMatchesScope(g, filters, true, false, true, false)
		matchWithoutNodeNoDev := groupMatchesScope(g, filters, true, false, true, true)
		for _, p := range g.effectivePods {
			nodeName := p.summary.NodeName
			if nodeName == "" {
				continue
			}
			if _, ok := seenNodes[nodeName]; ok {
				continue
			}
			if filters.deviceID != "" && deviceNodes[nodeName] {
				if matchWithoutNodeWithDev && groupHoldsNodeDevice(g, nodeName, filters.deviceID) {
					seenNodes[nodeName] = struct{}{}
					reply.NodeCounts[nodeName]++
				}
			} else if matchWithoutNodeNoDev {
				seenNodes[nodeName] = struct{}{}
				reply.NodeCounts[nodeName]++
			}
		}

		if groupMatchesScope(g, filters, true, false, false, false) {
			filtered = append(filtered, g)
		}
	}

	byAllocation := func(g *workloadGroupAccum) int64 {
		switch req.GetSort() {
		case "memory":
			return g.summary.Allocated.GetMemoryMib()
		case "compute":
			if g.summary.Allocated.GetCoresKnown() && g.summary.Allocated.ComputeCores != nil {
				return int64(*g.summary.Allocated.ComputeCores)
			}
			return -1
		}
		return 0
	}
	sort.Slice(filtered, func(i, j int) bool {
		if req.GetSort() == "memory" || req.GetSort() == "compute" {
			if a, b := byAllocation(filtered[i]), byAllocation(filtered[j]); a != b {
				return a > b
			}
		}
		return workloadGroupLess(filtered[i].summary, filtered[j].summary)
	})

	reply.Total = int32(len(filtered))
	page, pageSize := req.GetPage(), req.GetPageSize()
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 10
	}
	if pageSize > 100 {
		pageSize = 100
	}
	start := int(page-1) * int(pageSize)
	if start >= len(filtered) {
		return reply, nil
	}
	end := min(start+int(pageSize), len(filtered))
	for _, g := range filtered[start:end] {
		reply.Items = append(reply.Items, g.summary)
	}
	return reply, nil
}

// GetWorkloadGroup returns one workload with its spec-complete Pods grouped by revision
// or role and the canonical devices they hold, including total card_memory_mib conservation.
func (s *WorkloadService) GetWorkloadGroup(ctx context.Context, req *pb.GetWorkloadGroupRequest) (*pb.WorkloadGroupDetailReply, error) {
	uid := strings.TrimSpace(req.GetUid())
	filters := groupFilters{
		deviceID: strings.TrimSpace(req.GetDeviceId()),
		nodeUID:  strings.TrimSpace(req.GetNodeUid()),
	}

	_, unscopedRows, err := s.listMergedWorkloads(ctx, "", filters.nodeUID)
	if err != nil {
		return nil, err
	}
	groups, devIndex, err := s.buildWorkloadGroups(ctx, unscopedRows, filters)
	if err != nil {
		return nil, err
	}

	byKey := make(map[string]*workloadGroupAccum, len(groups))
	for _, g := range groups {
		byKey[g.key] = g
	}
	// Current group identities take precedence over their live ancestors and historical redirects.
	for _, g := range groups {
		for ancestor := range g.ancestors {
			if byKey[ancestor] == nil {
				byKey[ancestor] = g
			}
		}
	}
	target := byKey[uid]
	for hop, cur := 0, uid; target == nil && s.owners != nil && hop < maxOwnerHops; hop++ {
		parent, ok := s.owners.LookupRedirect(cur)
		if !ok || parent.UID == "" {
			break
		}
		cur = parent.UID
		target = byKey[cur]
	}
	if target == nil {
		return nil, kratoserrors.NotFound("WORKLOAD_GROUP_NOT_FOUND", "Workload group was not found")
	}
	redirectUID := ""
	if target.key != uid {
		redirectUID = target.key
	}

	pods := slices.Clone(target.effectivePods)
	sort.Slice(pods, func(i, j int) bool { return podSummaryLess(pods[i].summary, pods[j].summary) })
	memberGroups := buildMemberGroups(target, pods)
	podSummaries := make([]*pb.WorkloadPodSummary, 0, len(pods))
	for _, p := range pods {
		podSummaries = append(podSummaries, p.summary)
	}

	return &pb.WorkloadGroupDetailReply{
		Summary:     target.summary,
		Pods:        podSummaries,
		Groups:      memberGroups,
		Cards:       buildWorkloadCards(target, groups, devIndex),
		RedirectUid: redirectUID,
	}, nil
}

type directOwnerKey struct {
	namespace string
	owner     biz.WorkloadOwnerRef
}

// AttachContainerOwners resolves and attaches the owning workload root to each
// container row whose Pod exists in the Pod cache, using UID-scoped lookups so
// single-container and paginated container routes never scan the entire cluster.
func (s *WorkloadService) AttachContainerOwners(ctx context.Context, rows []*pb.ContainerReply) {
	if s == nil || s.containers == nil || len(rows) == 0 {
		return
	}
	type podMetaEntry struct {
		meta biz.PodOwnerMeta
		ok   bool
	}
	cached := make(map[string]podMetaEntry, len(rows))
	podUIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if row == nil || row.PodUid == "" {
			continue
		}
		if _, done := cached[row.PodUid]; done {
			continue
		}
		meta, ok, err := s.containers.pod.GetPodOwnerMeta(ctx, row.PodUid)
		if err != nil {
			return
		}
		cached[row.PodUid] = podMetaEntry{meta: meta, ok: ok}
		if ok {
			podUIDs = append(podUIDs, row.PodUid)
		}
	}
	if len(podUIDs) == 0 {
		return
	}
	var (
		lookupMu  sync.Mutex
		lookupErr error
	)
	lookup := func(uid string) (biz.PodOwnerMeta, bool) {
		lookupMu.Lock()
		if entry, done := cached[uid]; done {
			lookupMu.Unlock()
			return entry.meta, entry.ok
		}
		if lookupErr != nil {
			lookupMu.Unlock()
			return biz.PodOwnerMeta{}, false
		}
		lookupMu.Unlock()
		// Resolve off-page LWS leader Pods on demand by UID without listing the cluster.
		meta, ok, err := s.containers.pod.GetPodOwnerMeta(ctx, uid)
		lookupMu.Lock()
		defer lookupMu.Unlock()
		if err != nil {
			if lookupErr == nil {
				lookupErr = err
			}
			return biz.PodOwnerMeta{}, false
		}
		if entry, done := cached[uid]; done {
			return entry.meta, entry.ok
		}
		cached[uid] = podMetaEntry{meta: meta, ok: ok}
		return meta, ok
	}
	s.prewarmOwners(ctx, lookup, podUIDs)
	if lookupErr != nil || ctx.Err() != nil {
		return
	}
	resolvedByPod := make(map[string]ownerChain, len(podUIDs))
	resolvedDirect := make(map[directOwnerKey]ownerChain, len(podUIDs))
	for _, row := range rows {
		if row == nil || row.PodUid == "" {
			continue
		}
		if chain, ok := resolvedByPod[row.PodUid]; ok {
			row.Owner = toProtoOwner(chain.root)
			continue
		}
		entry := cached[row.PodUid]
		if !entry.ok {
			continue
		}
		meta := entry.meta
		podName := row.AppName
		if podName == "" {
			podName = meta.Name
		}
		namespace := row.Namespace
		if namespace == "" {
			namespace = meta.Namespace
		}
		var chain ownerChain
		if meta.Owner != nil && meta.Owner.UID != "" {
			key := directOwnerKey{namespace: namespace, owner: *meta.Owner}
			if cachedDirect, hit := resolvedDirect[key]; hit {
				chain = cachedDirect
			} else {
				chain = s.resolveOwner(ctx, row.PodUid, podName, namespace, lookup)
				if lookupErr != nil || ctx.Err() != nil {
					return
				}
				resolvedDirect[key] = chain
			}
		} else {
			chain = s.resolveOwner(ctx, row.PodUid, podName, namespace, lookup)
			if lookupErr != nil || ctx.Err() != nil {
				return
			}
		}
		resolvedByPod[row.PodUid] = chain
		row.Owner = toProtoOwner(chain.root)
	}
}

func (s *WorkloadService) buildWorkloadGroups(
	ctx context.Context,
	unscopedRows []*pb.ContainerReply,
	filters groupFilters,
) ([]*workloadGroupAccum, *deviceCatalogIndex, error) {
	podOwners, err := s.containers.pod.ListPodOwnerMeta(ctx)
	if err != nil {
		return nil, nil, err
	}
	devIndex := s.buildDeviceCatalogIndex(ctx)

	rowsByPod := make(map[string][]*pb.ContainerReply, len(unscopedRows))
	candidateSet := make(map[string]struct{}, len(unscopedRows))
	for _, row := range unscopedRows {
		if row == nil || row.PodUid == "" {
			continue
		}
		rowsByPod[row.PodUid] = append(rowsByPod[row.PodUid], row)
		candidateSet[row.PodUid] = struct{}{}
	}
	for uid, meta := range podOwners {
		if len(meta.ContainerAllocations) > 0 || meta.HAMiAssigned {
			candidateSet[uid] = struct{}{}
		}
	}
	lookupPodOwner := func(uid string) (biz.PodOwnerMeta, bool) {
		meta, ok := podOwners[uid]
		return meta, ok
	}
	candidateUIDs := slices.Sorted(maps.Keys(candidateSet))
	s.prewarmOwners(ctx, lookupPodOwner, candidateUIDs)

	byKey := map[string]*workloadGroupAccum{}
	order := make([]string, 0, 64)
	groupFor := func(namespace string, chain ownerChain) *workloadGroupAccum {
		key := groupKey(namespace, chain.root)
		g, exists := byKey[key]
		if !exists {
			g = &workloadGroupAccum{
				key:            key,
				owner:          toProtoOwner(chain.root),
				namespace:      namespace,
				rootCreatedAt:  chain.rootCreatedAt,
				resolutionNote: chain.note,
				directOwners:   map[string]*pb.WorkloadOwner{},
				revisions:      map[string]string{},
				ancestors:      map[string]struct{}{},
				rawPods:        map[string]*podBuildResult{},
			}
			if chain.source != nil {
				g.source = toProtoOwner(*chain.source)
			}
			byKey[key] = g
			order = append(order, key)
		} else {
			if g.resolutionNote == "" && chain.note != "" {
				g.resolutionNote = chain.note
			}
			if g.rootCreatedAt.IsZero() && !chain.rootCreatedAt.IsZero() {
				g.rootCreatedAt = chain.rootCreatedAt
			}
		}
		for _, anc := range chain.ancestors {
			g.ancestors[anc] = struct{}{}
		}
		return g
	}

	addPod := func(g *workloadGroupAccum, podUID string, chain ownerChain) {
		if _, exists := g.rawPods[podUID]; exists {
			return
		}
		meta, hasMeta := podOwners[podUID]
		if !hasMeta {
			return
		}
		res := buildPodResult(podUID, meta, rowsByPod[podUID], devIndex)
		for _, a := range res.cardAllocs {
			devIndex.recordAllocatedDevice(a.nodeUID, a.nodeName, a.deviceID)
		}
		g.rawPods[podUID] = res
		if chain.direct != nil {
			g.directOwners[podUID] = toProtoOwner(*chain.direct)
			if chain.revision != "" {
				g.revisions[chain.direct.UID] = chain.revision
			}
		}
	}

	// Pass 1: admit all Pods currently present in the Pod informer projection with GPU evidence.
	// Skipping stale allocation rows absent from podOwners prevents phantom standalone Pods on concurrent delete.
	// Resolve each direct owner once per request so sibling Pods stay in one group even if a TTL entry expires mid-pass.
	admittedPods := make(map[string]struct{}, len(candidateUIDs))
	resolvedDirect := make(map[string]ownerChain, len(candidateUIDs))
	for _, uid := range candidateUIDs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		meta, hasMeta := podOwners[uid]
		if !hasMeta {
			continue
		}
		var chain ownerChain
		if meta.Owner != nil && meta.Owner.UID != "" {
			if cached, ok := resolvedDirect[meta.Owner.UID]; ok {
				chain = cached
			} else {
				chain = s.resolveOwner(ctx, uid, meta.Name, meta.Namespace, lookupPodOwner)
				resolvedDirect[meta.Owner.UID] = chain
			}
		} else {
			chain = s.resolveOwner(ctx, uid, meta.Name, meta.Namespace, lookupPodOwner)
		}
		// Long-lived controllers never admit terminated-only Pods (avoids scaled-to-0 evicted ghosts).
		if isTerminalPodPhase(meta.Phase) && isLongLivedController(chain.root.Kind) {
			continue
		}
		g := groupFor(meta.Namespace, chain)
		addPod(g, uid, chain)
		admittedPods[uid] = struct{}{}
	}

	// Pass 2: deterministically attach CPU companion Pods:
	//  (a) O(1) direct owner / root / verified ancestor UID match (Ray head, PyTorch master, LWS CPU leader);
	//  (b) bounded climb for batch/v1 Job or framework-role-labeled Pods in namespaces with an admitted
	//      framework workload (e.g. MPI Operator v0.6.0 CPU launcher: Pod -> batch/v1 Job -> MPIJob).
	byOwnerUID := make(map[string]*workloadGroupAccum, len(order)*2)
	frameworkNamespaces := map[string]bool{}
	for _, key := range order {
		g := byKey[key]
		if g.owner != nil && g.owner.Uid != "" {
			byOwnerUID[g.owner.Uid] = g
		}
		if g.owner != nil && !isBuiltInLeafController(g.owner.Kind) {
			frameworkNamespaces[g.namespace] = true
		}
		for _, d := range g.directOwners {
			if d != nil && d.Uid != "" {
				byOwnerUID[d.Uid] = g
			}
		}
		for anc := range g.ancestors {
			if anc != "" {
				byOwnerUID[anc] = g
			}
		}
	}
	resolvedCompanion := map[string]ownerChain{}
	for _, uid := range slices.Sorted(maps.Keys(podOwners)) {
		if _, done := admittedPods[uid]; done {
			continue
		}
		meta := podOwners[uid]
		if meta.Owner == nil || meta.Owner.UID == "" {
			continue
		}
		g := byOwnerUID[meta.Owner.UID]
		var chain ownerChain
		if g != nil && g.namespace == meta.Namespace {
			chain = ownerChain{direct: meta.Owner, root: biz.WorkloadOwnerRef{
				APIVersion: g.owner.GetApiVersion(), Kind: g.owner.GetKind(), Name: g.owner.GetName(), UID: g.owner.GetUid(),
			}}
		} else if frameworkNamespaces[meta.Namespace] && s.owners != nil && s.owners.Supports(*meta.Owner) &&
			(ownerIs(*meta.Owner, "batch", "Job") || meta.Role != "") {
			var cached bool
			if chain, cached = resolvedCompanion[meta.Owner.UID]; !cached {
				chain = s.resolveOwner(ctx, uid, meta.Name, meta.Namespace, lookupPodOwner)
				resolvedCompanion[meta.Owner.UID] = chain
			}
			g = byKey[groupKey(meta.Namespace, chain.root)]
		}
		if g == nil || g.namespace != meta.Namespace {
			continue
		}
		if isTerminalPodPhase(meta.Phase) && isLongLivedController(g.owner.GetKind()) {
			continue
		}
		addPod(g, uid, chain)
		admittedPods[uid] = struct{}{}
	}

	out := make([]*workloadGroupAccum, 0, len(order))
	for _, key := range order {
		g := byKey[key]
		allPods := make([]*podBuildResult, 0, len(g.rawPods))
		for _, uid := range slices.Sorted(maps.Keys(g.rawPods)) {
			allPods = append(allPods, g.rawPods[uid])
		}
		g.effectivePods = selectEffectivePods(g.owner.GetKind(), allPods)
		if len(g.effectivePods) == 0 {
			continue
		}
		g.summary = finalizeGroupSummary(g, filters, devIndex)
		out = append(out, g)
	}
	return out, devIndex, nil
}

func finalizeGroupSummary(g *workloadGroupAccum, filters groupFilters, devIndex *deviceCatalogIndex) *pb.WorkloadGroupSummary {
	status, explain := evaluateGroupStatus(g.effectivePods)
	var readyCount, pendingCount, abnormalCount int32
	allCardAllocs := make([]podCardAlloc, 0, len(g.effectivePods))
	var scopedCardAllocs []podCardAlloc
	groupUnconfirmed := false
	scopedUnconfirmed := false
	for _, p := range g.effectivePods {
		if p.summary.Ready {
			readyCount++
		}
		if p.summary.Pending {
			pendingCount++
		}
		if isPodStatusAbnormal(p.summary.Status) {
			abnormalCount++
		}
		if p.summary.GetAllocated().GetHasUnconfirmed() {
			groupUnconfirmed = true
		}
		allCardAllocs = append(allCardAllocs, p.cardAllocs...)
		if filters.deviceID != "" {
			if podHasScopedUnconfirmedAllocation(p, filters, devIndex) {
				scopedUnconfirmed = true
			}
			if filters.matchesNode(p.summary.NodeName, p.summary.NodeUid) {
				for _, a := range p.cardAllocs {
					if a.deviceID == filters.deviceID {
						scopedCardAllocs = append(scopedCardAllocs, a)
					}
				}
			}
		}
	}

	createTime := ""
	if !g.rootCreatedAt.IsZero() {
		createTime = g.rootCreatedAt.Format(time.RFC3339)
	}

	summary := &pb.WorkloadGroupSummary{
		Owner:          g.owner,
		Source:         g.source,
		Namespace:      g.namespace,
		Status:         status,
		Pods:           int32(len(g.effectivePods)),
		ReadyPods:      readyCount,
		PendingPods:    pendingCount,
		AbnormalPods:   abnormalCount,
		Allocated:      totalsFromCardAllocs(allCardAllocs, groupUnconfirmed),
		Nodes:          collectGroupNodes(g.effectivePods),
		ResolutionNote: g.resolutionNote,
		CreateTime:     createTime,
	}
	if explain != nil {
		summary.StatusDetail = explain.summary.StatusDetail
		summary.RepresentativePodUid = explain.summary.PodUid
		summary.RepresentativeContainer = explain.summary.RepresentativeContainer
		if explain.summary.Pending {
			summary.Scheduling = explain.summary.Scheduling
		} else if pendingCount == 0 && explain.summary.Scheduling != nil &&
			(explain.summary.Scheduling.Stage == "allocation_failed" || explain.summary.Scheduling.BindPhase == "failed") {
			summary.Scheduling = explain.summary.Scheduling
		}
	}
	// Preserve a deterministic representative pending Pod even when abnormal or running
	// members dominate the group status, so grouped views always expose a direct pending entry.
	if pendingCount > 0 && summary.Scheduling == nil {
		var bestPending *podBuildResult
		for _, p := range g.effectivePods {
			if !p.summary.Pending || p.summary.Scheduling == nil {
				continue
			}
			if bestPending == nil || podSummaryLess(p.summary, bestPending.summary) {
				bestPending = p
			}
		}
		if bestPending != nil {
			summary.Scheduling = bestPending.summary.Scheduling
		}
	}
	if filters.deviceID != "" {
		summary.ScopedAllocated = totalsFromCardAllocs(scopedCardAllocs, scopedUnconfirmed)
	}
	return summary
}

func isBetterUnreadyExplain(candidate, current *podBuildResult) bool {
	if current == nil {
		return true
	}
	candHasDetail := candidate.summary.StatusDetail != nil
	currHasDetail := current.summary.StatusDetail != nil
	if candHasDetail != currHasDetail {
		return candHasDetail
	}
	return podSummaryLess(candidate.summary, current.summary)
}

func evaluateGroupStatus(pods []*podBuildResult) (string, *podBuildResult) {
	if len(pods) == 0 {
		return biz.ContainerStatusUnknown, nil
	}
	var worst, unreadyRunning *podBuildResult
	running, unsettled, failing, allClosed := false, false, false, true
	for _, p := range pods {
		st := p.summary.Status
		switch {
		case st == biz.ContainerStatusClosed:
		case st == biz.ContainerStatusSuccess:
			running = true
			if !p.summary.Ready && isBetterUnreadyExplain(p, unreadyRunning) {
				unreadyRunning = p
			}
		case isPodStatusAbnormal(st):
			failing = true
		default:
			unsettled = true
		}
		if st != biz.ContainerStatusClosed {
			allClosed = false
		}
		if worst == nil || podSummaryLess(p.summary, worst.summary) {
			worst = p
		}
	}
	switch {
	case allClosed:
		return biz.ContainerStatusClosed, nil
	case running && failing:
		return workloadStatusDegraded, worst
	case running && unsettled:
		return workloadStatusPartial, worst
	case running:
		return biz.ContainerStatusSuccess, unreadyRunning
	default:
		return worst.summary.Status, worst
	}
}

// workloadFilterBucket maps every workload summary to exactly one mutually exclusive bucket in
// {abnormal, pending, waiting, success, closed} so status_counts["all"] == sum(buckets).
func workloadFilterBucket(s *pb.WorkloadGroupSummary) string {
	if s == nil {
		return workloadStatusAbnormal
	}
	if s.AbnormalPods > 0 || s.Status == workloadStatusDegraded || isPodStatusAbnormal(s.Status) {
		return workloadStatusAbnormal
	}
	if s.PendingPods > 0 || s.Status == workloadStatusPending {
		return workloadStatusPending
	}
	switch s.Status {
	case workloadStatusPartial, biz.ContainerStatusWaiting, biz.ContainerStatusTerminating:
		return biz.ContainerStatusWaiting
	case biz.ContainerStatusSuccess:
		return biz.ContainerStatusSuccess
	case biz.ContainerStatusClosed:
		return biz.ContainerStatusClosed
	default:
		return workloadStatusAbnormal
	}
}

func isWorkloadFilterBucket(filter string) bool {
	switch filter {
	case workloadStatusAbnormal, workloadStatusPending, biz.ContainerStatusWaiting, biz.ContainerStatusSuccess, biz.ContainerStatusClosed:
		return true
	default:
		return false
	}
}

func groupMatchesStatus(g *workloadGroupAccum, filter string) bool {
	if filter == "" || filter == workloadStatusAll {
		return true
	}
	if filter == workloadStatusPending {
		return g.summary.GetPendingPods() > 0 || workloadFilterBucket(g.summary) == workloadStatusPending
	}
	if isWorkloadFilterBucket(filter) {
		return workloadFilterBucket(g.summary) == filter
	}
	return g.summary.Status == filter
}

func collectGroupNodes(pods []*podBuildResult) []*pb.WorkloadNodeRef {
	seen := map[string]int{}
	out := make([]*pb.WorkloadNodeRef, 0, 2)
	for _, p := range pods {
		if p.summary.NodeName == "" {
			continue
		}
		if idx, ok := seen[p.summary.NodeName]; ok {
			if out[idx].Uid == "" && p.summary.NodeUid != "" {
				out[idx].Uid = p.summary.NodeUid
			}
			continue
		}
		seen[p.summary.NodeName] = len(out)
		out = append(out, &pb.WorkloadNodeRef{
			Uid:  p.summary.NodeUid,
			Name: p.summary.NodeName,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func groupMatchesScope(g *workloadGroupAccum, f groupFilters, checkStatus, skipNS, skipNode, skipDevice bool) bool {
	if checkStatus && f.status != "" && !groupMatchesStatus(g, f.status) {
		return false
	}
	if !skipNS && f.namespace != "" && g.namespace != f.namespace {
		return false
	}
	if f.keyword != "" && !groupMatchesKeyword(g, f.keyword) {
		return false
	}

	needNode := !skipNode && (f.nodeName != "" || f.nodeUID != "")
	needDevice := !skipDevice && f.deviceID != ""
	if !needNode && !needDevice {
		return true
	}

	for _, p := range g.effectivePods {
		if needNode && !f.matchesNode(p.summary.NodeName, p.summary.NodeUid) {
			continue
		}
		if needDevice {
			if !slices.ContainsFunc(p.cardAllocs, func(a podCardAlloc) bool { return a.deviceID == f.deviceID }) {
				continue
			}
		}
		return true
	}
	return false
}

func groupHoldsNodeDevice(g *workloadGroupAccum, nodeName, deviceID string) bool {
	for _, p := range g.effectivePods {
		if p.summary.NodeName != nodeName {
			continue
		}
		if slices.ContainsFunc(p.cardAllocs, func(a podCardAlloc) bool { return a.deviceID == deviceID }) {
			return true
		}
	}
	return false
}

func groupMatchesKeyword(g *workloadGroupAccum, keyword string) bool {
	if matchesKeyword(keyword, g.owner.GetName(), g.owner.GetKind(), g.namespace) {
		return true
	}
	for _, p := range g.effectivePods {
		if matchesKeyword(keyword, p.summary.Name, "", p.summary.Namespace) {
			return true
		}
		for _, c := range p.summary.Containers {
			if matchesKeyword(keyword, p.summary.Name, c.Name, p.summary.Namespace) {
				return true
			}
		}
	}
	return false
}

func isTerminalPodPhase(phase string) bool {
	p := corev1.PodPhase(phase)
	return p == corev1.PodSucceeded || p == corev1.PodFailed
}

func isBuiltInLeafController(kind string) bool {
	switch kind {
	case "Pod", "ReplicaSet", "Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob":
		return true
	default:
		return false
	}
}

func groupStatusRank(status string) int {
	switch status {
	case workloadStatusDegraded:
		return 1
	case workloadStatusPartial:
		return 2
	}
	return workloadStatusOrder(status)
}

func workloadGroupLess(left, right *pb.WorkloadGroupSummary) bool {
	if a, b := groupStatusRank(left.Status), groupStatusRank(right.Status); a != b {
		return a < b
	}
	if left.Namespace != right.Namespace {
		return left.Namespace < right.Namespace
	}
	if left.Owner.GetKind() != right.Owner.GetKind() {
		return left.Owner.GetKind() < right.Owner.GetKind()
	}
	if left.Owner.GetName() != right.Owner.GetName() {
		return left.Owner.GetName() < right.Owner.GetName()
	}
	return left.Owner.GetUid() < right.Owner.GetUid()
}

type excludedCardSet struct {
	byNodeUID  map[string]struct{}
	byNodeName map[string]struct{}
}

func (s *excludedCardSet) add(d *resourceview.Device) {
	if s == nil || d == nil {
		return
	}
	ids := make([]string, 0, 1+len(d.BindingAliases))
	if d.Identity.DeviceID != "" {
		ids = append(ids, d.Identity.DeviceID)
	}
	ids = append(ids, d.BindingAliases...)
	for _, id := range ids {
		if id == "" {
			continue
		}
		if d.Identity.NodeUID != "" {
			if s.byNodeUID == nil {
				s.byNodeUID = make(map[string]struct{})
			}
			s.byNodeUID[string(d.Identity.NodeUID)+"|"+id] = struct{}{}
		}
		if d.Identity.Node != "" {
			if s.byNodeName == nil {
				s.byNodeName = make(map[string]struct{})
			}
			s.byNodeName[d.Identity.Node+"|"+id] = struct{}{}
		}
	}
}

func (s *excludedCardSet) contains(nodeUID, nodeName, deviceID string) bool {
	if s == nil || deviceID == "" {
		return false
	}
	if nodeUID != "" && s.byNodeUID != nil {
		if _, ok := s.byNodeUID[nodeUID+"|"+deviceID]; ok {
			return true
		}
	}
	if nodeName != "" && s.byNodeName != nil {
		if _, ok := s.byNodeName[nodeName+"|"+deviceID]; ok {
			return true
		}
	}
	return false
}

func migGroupComputeExcluded(group resourceview.PhysicalGroup) bool {
	if len(group.Members) != 1 {
		return false
	}
	d := &group.Members[0]
	if d.Configured == nil || !*d.Configured {
		return false
	}
	if d.Mode != "mig" || d.States["mode"].GetState() != resourceview.Known {
		return false
	}
	if d.ComputeSlicesTotal <= 0 {
		return true
	}
	totals, valid := group.Occupancy()
	return !valid || totals.Compute.Unknown > 0
}

func exactCoresValue(entry *pb.WorkloadNamespaceAllocation) float64 {
	if entry == nil {
		return 0
	}
	if entry.ComputeCoresExact != nil {
		return *entry.ComputeCoresExact
	}
	return float64(entry.ComputeCores)
}

func buildNamespaceAllocations(groups []*workloadGroupAccum, excludedMIG *excludedCardSet) []*pb.WorkloadNamespaceAllocation {
	byNS := make(map[string]*pb.WorkloadNamespaceAllocation, 8)
	coresByNS := make(map[string]*big.Rat, 8)
	hasAlloc := make(map[string]bool, 8)
	for _, g := range groups {
		if g.namespace == "" {
			continue
		}
		entry := byNS[g.namespace]
		if entry == nil {
			entry = &pb.WorkloadNamespaceAllocation{
				Namespace:   g.namespace,
				MemoryKnown: true,
				CoresKnown:  true,
			}
			byNS[g.namespace] = entry
		}
		// Count every workload in the namespace so clicking a namespace bar matches
		// the exact workload count listed under that namespace filter.
		entry.Workloads++
		for _, p := range g.effectivePods {
			if podHasUnconfirmedAllocation(p) {
				entry.MemoryKnown = false
				entry.CoresKnown = false
				hasAlloc[g.namespace] = true
			}
		}
		alloc := g.summary.GetAllocated()
		if alloc == nil || !alloc.HasAllocation {
			continue
		}
		hasAlloc[g.namespace] = true
		entry.MemoryMib += alloc.MemoryMib
		for _, p := range g.effectivePods {
			for _, a := range p.cardAllocs {
				if !excludedMIG.contains(a.nodeUID, a.nodeName, a.deviceID) && (!a.mig || a.known) {
					if rat := allocCoreRat(a); rat.Sign() > 0 {
						acc := coresByNS[g.namespace]
						if acc == nil {
							acc = new(big.Rat)
							coresByNS[g.namespace] = acc
						}
						acc.Add(acc, rat)
					}
					if !a.known {
						entry.CoresKnown = false
					}
				}
				if a.memUnknown {
					entry.MemoryKnown = false
				}
			}
		}
	}
	out := make([]*pb.WorkloadNamespaceAllocation, 0, len(byNS))
	for ns, entry := range byNS {
		if !hasAlloc[ns] {
			continue
		}
		if rat := coresByNS[ns]; rat != nil {
			entry.ComputeCores = biz.RoundRatHalfUpInt32(rat)
			exact, _ := rat.Float64()
			entry.ComputeCoresExact = proto.Float64(exact)
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MemoryMib != out[j].MemoryMib {
			return out[i].MemoryMib > out[j].MemoryMib
		}
		if ci, cj := exactCoresValue(out[i]), exactCoresValue(out[j]); ci != cj {
			return ci > cj
		}
		return out[i].Namespace < out[j].Namespace
	})
	return out
}

type clusterCapacityState struct {
	capacity          *pb.WorkloadClusterCapacity
	excludedMIG       *excludedCardSet
	unconfigured      *excludedCardSet
	unconfiguredNodes map[string]struct{}
}

func (s *clusterCapacityState) recordUnconfiguredNode(nodeUID, nodeName string) {
	if s.unconfiguredNodes == nil {
		s.unconfiguredNodes = make(map[string]struct{})
	}
	if nodeUID != "" {
		s.unconfiguredNodes["uid:"+nodeUID] = struct{}{}
	}
	if nodeName != "" {
		s.unconfiguredNodes["name:"+nodeName] = struct{}{}
	}
}

func (s *clusterCapacityState) hasUnconfiguredNode(nodeUID, nodeName string) bool {
	if len(s.unconfiguredNodes) == 0 {
		return false
	}
	if nodeUID != "" {
		if _, ok := s.unconfiguredNodes["uid:"+nodeUID]; ok {
			return true
		}
	}
	if nodeName != "" {
		if _, ok := s.unconfiguredNodes["name:"+nodeName]; ok {
			return true
		}
	}
	return false
}

// alignClusterCapacityWithAllocations withholds a capacity dimension whenever effective
// workload allocations land on unconfigured physical cards excluded from the denominator,
// keeping workload numerators intact while preventing fabricated overcommit percentages.
func alignClusterCapacityWithAllocations(state clusterCapacityState, groups []*workloadGroupAccum, devIndex *deviceCatalogIndex) *pb.WorkloadClusterCapacity {
	cap := state.capacity
	if cap == nil || state.unconfigured == nil {
		return cap
	}
	for _, g := range groups {
		for _, p := range g.effectivePods {
			if p.terminal || p.summary.Pending || p.summary.NodeName == "" {
				continue
			}
			for _, a := range p.cardAllocs {
				if !state.unconfigured.contains(a.nodeUID, a.nodeName, a.deviceID) {
					continue
				}
				if a.memMiB > 0 || a.memUnknown {
					cap.MemoryMib = nil
				}
				if !state.excludedMIG.contains(a.nodeUID, a.nodeName, a.deviceID) && (!a.mig || a.known) &&
					(allocCoreRat(a).Sign() > 0 || !a.known) {
					cap.ComputeCores = nil
				}
			}
			if podHasUnlocalizedUnconfirmedAllocation(p) &&
				state.hasUnconfiguredNode(p.summary.NodeUid, p.summary.NodeName) {
				cap.MemoryMib = nil
				cap.ComputeCores = nil
			} else if len(p.meta.UnconfirmedDevices) > 0 && podHasActiveNonReleasedGPU(p) {
				nodeUID := p.summary.NodeUid
				if nodeUID == "" && devIndex != nil {
					nodeUID = devIndex.nodeUIDs[p.summary.NodeName]
				}
				for rawID := range p.meta.UnconfirmedDevices {
					if rawID == "" {
						continue
					}
					cid := rawID
					if devIndex != nil {
						cid, _, _ = devIndex.resolveDevice(nodeUID, rawID, "", "")
					}
					if state.unconfigured.contains(nodeUID, p.summary.NodeName, rawID) ||
						state.unconfigured.contains(nodeUID, p.summary.NodeName, cid) {
						cap.MemoryMib = nil
						cap.ComputeCores = nil
						break
					}
				}
			}
			if cap.MemoryMib == nil && cap.ComputeCores == nil {
				return nil
			}
		}
	}
	if cap.MemoryMib == nil && cap.ComputeCores == nil {
		return nil
	}
	return cap
}

// clusterCapacity returns cluster-wide allocatable memory and compute capacity across
// all configured physical devices, withholding a dimension whenever any node, device,
// or configured card lacks complete known capacity so denominators never shrink.
// It also returns the set of configured MIG cards excluded from compute aggregation
// (unverified profiles, incomplete occupancy, or placement conflicts) and the set of
// unconfigured physical cards so namespace numerators and cluster denominators stay comparable.
func (s *WorkloadService) clusterCapacity(ctx context.Context) clusterCapacityState {
	if s.source == nil {
		return clusterCapacityState{}
	}
	snapshot, err := s.source.Snapshot(ctx)
	if err != nil {
		return clusterCapacityState{}
	}
	inv := makeInventory(snapshot)
	state := clusterCapacityState{
		excludedMIG:  &excludedCardSet{},
		unconfigured: &excludedCardSet{},
	}
	for _, group := range inv.physical.Groups {
		if migGroupComputeExcluded(group) {
			state.excludedMIG.add(&group.Members[0])
		}
	}
	if !newOverviewCoverage(inv.nodeCoverage, "node", inv.physical.IncompleteNodes).Complete {
		return state
	}
	if !newOverviewCoverage(inv.deviceCoverage, "device", inv.physical.IncompleteDevices).Complete {
		return state
	}
	for i := range inv.physical.AcceleratorNodes {
		n := &inv.physical.AcceleratorNodes[i]
		if !newOverviewCoverage(n.DeviceCoverage, "device", inv.physical.UnresolvedOnNode[n.UID]).Complete {
			return state
		}
	}
	var (
		memBytes        resource.Quantity
		computeShareRat = new(big.Rat)
		memComplete     = true
		computeComplete = true
		configuredCards int
	)
	for _, group := range inv.physical.Groups {
		// Numerators sum all workload allocations across the cluster, so any ambiguous
		// multi-member or unconfirmed board must withhold cluster capacity rather than
		// shrinking the denominator and fabricating overcommit percentages.
		if len(group.Members) != 1 {
			return state
		}
		d := &group.Members[0]
		if d.Configured == nil {
			return state
		}
		if !*d.Configured {
			state.unconfigured.add(d)
			state.recordUnconfiguredNode(string(d.Identity.NodeUID), d.Identity.Node)
			continue
		}
		configuredCards++
		if v, ok := d.MemoryCapacityBytes.KnownValue(); ok && v > 0 && validFiniteNonNeg(v) {
			memBytes.Add(*d.MemoryCapacityBytes.Value)
		} else {
			memComplete = false
		}
		if !migGroupComputeExcluded(group) {
			if r, ok := d.ComputeCapacityShare.Rat(); ok && r.Sign() > 0 {
				computeShareRat.Add(computeShareRat, r)
			} else {
				computeComplete = false
			}
		}
	}
	if configuredCards == 0 {
		return state
	}
	out := &pb.WorkloadClusterCapacity{}
	if memComplete && memBytes.Sign() > 0 {
		if mib := wholeInt64(memBytes, 1024*1024); mib != nil && *mib > 0 {
			out.MemoryMib = mib
		}
	}
	if computeComplete && computeShareRat.Sign() > 0 {
		if cores := wholeInt32Rat(computeShareRat, 100, 1); cores != nil && *cores > 0 {
			out.ComputeCores = cores
		}
	}
	if out.MemoryMib == nil && out.ComputeCores == nil {
		return state
	}
	state.capacity = out
	return state
}

func wholeInt64(value resource.Quantity, divide int64) *int64 {
	if divide <= 0 || value.Sign() < 0 {
		return nil
	}
	v := value.DeepCopy()
	n := v.Value() / divide
	if v.CmpInt64(n*divide) != 0 {
		return nil
	}
	return proto.Int64(n)
}
