package service

import (
	"context"
	"errors"
	"math"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/buildinfo"
	"vgpu/internal/data/prom"
	"vgpu/internal/resourceview"

	"github.com/go-kratos/kratos/v2/log"
	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"
)

const (
	aboutQueryTimeout = 5 * time.Second

	hamiStateOK          = "ok"
	hamiStateMissing     = "missing"
	hamiStateUnavailable = "unavailable"

	hamiSupported   = "supported"
	hamiUnsupported = "unsupported"
	hamiDevelopment = "development"

	aboutScopeMatched          = "matched"
	aboutScopeMetricsWithoutUp = "metrics_without_up"
	aboutScopeMismatch         = "scope_mismatch"
	aboutScopeIndeterminate    = "indeterminate"

	aboutExportersSkippedShared = "shared_endpoint"

	aboutGlobalProbeTimeout  = 2 * time.Second
	aboutGlobalProbeCacheTTL = 30 * time.Second
)

var (
	hamiBuildInfoExpr  = prom.Series("hami_build_info")
	metricsRefreshExpr = prom.Max(prom.Series("hami_webui_metrics_refresh_last_success_timestamp_seconds"))
	scopedUpCountExpr  = prom.Or(prom.Count(prom.Series("up")), prom.Vector(0))
	scopedDeviceExpr   = prom.Or(prom.Count(prom.Series("hami_webui_device_info")), prom.Vector(0))
)

// supportedHAMiMinors lists the HAMi releases this WebUI release is tested with.
var supportedHAMiMinors = []string{"2.10", "2.11"}

// HAMi release images carry their tag; CI and source builds carry a suffix or no tag.
var hamiReleaseVersion = regexp.MustCompile(`^v?(\d+)\.(\d+)\.\d+$`)

type globalUpCacheEntry struct {
	headerFP  string
	count     float64
	expiresAt time.Time
	valid     bool
}

type AboutService struct {
	snapshots     singleflight.Group
	promClient    *prom.Client
	source        resourceview.SnapshotSource
	cluster       biz.ClusterRepo
	log           *log.Helper
	now           func() time.Time
	globalProbeMu sync.Mutex
	globalProbe   globalUpCacheEntry
}

func NewAboutService(promClient *prom.Client, source *resourceview.ObservedSnapshotSource, cluster biz.ClusterRepo, logger log.Logger) *AboutService {
	var snapSource resourceview.SnapshotSource
	if source != nil {
		snapSource = source
	}
	return &AboutService{
		promClient: promClient,
		source:     snapSource,
		cluster:    cluster,
		log:        log.NewHelper(log.With(logger, "module", "service/about")),
		now:        time.Now,
	}
}

func (s *AboutService) GetAbout(ctx context.Context, _ *pb.GetAboutReq) (*pb.AboutReply, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Pin custom routing headers once for the entire multi-query snapshot so
	// rotating header files cannot mix tenants across sub-queries.
	reqCtx := ctx
	flightKey := "about"
	var headerFP string
	if s.promClient != nil {
		pinnedCtx, fp, err := s.promClient.PinHeaders(ctx)
		if err != nil {
			s.log.WithContext(ctx).Warnf("pin Prometheus routing headers for About: %v", err)
			queryCtx, cancel := context.WithTimeout(ctx, aboutQueryTimeout)
			defer cancel()
			return s.readSnapshot(queryCtx, "", err), nil
		}
		reqCtx = pinnedCtx
		headerFP = fp
		if fp != "" {
			flightKey += "|" + fp
		}
	}
	result := s.snapshots.DoChan(flightKey, func() (any, error) {
		queryCtx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), aboutQueryTimeout)
		defer cancel()
		return s.readSnapshot(queryCtx, headerFP, nil), nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-result:
		return r.Val.(*pb.AboutReply), nil
	}
}

func (s *AboutService) readSnapshot(ctx context.Context, headerFP string, pinErr error) *pb.AboutReply {
	now := s.now().UTC()
	sharedMode := s.promClient.IsSharedMode()
	hasScope := !s.promClient.Scope().IsZero()

	var buildRes, refreshRes, scopedUpRes prom.Result
	var backendInfo prom.BackendInfo
	var serverVersion string
	var buildErr, refreshErr, scopedUpErr, promErr, serverErr error
	var sources *pb.DeviceSources
	var components biz.ClusterComponents
	var componentErr error
	var targetErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		components, componentErr = s.cluster.Components(ctx)
		var walkTargets func(func(v1.ActiveTarget)) error
		if !sharedMode {
			if pinErr != nil {
				walkTargets = func(func(v1.ActiveTarget)) error { return pinErr }
			} else {
				walkTargets = func(visit func(v1.ActiveTarget)) error {
					return s.promClient.WalkActiveTargets(ctx, visit)
				}
			}
		}
		sources, targetErr = readDeviceSources(components, componentErr == nil, walkTargets)
		if sharedMode && sources != nil {
			sources.ExportersSkippedReason = proto.String(aboutExportersSkippedShared)
		}
	}()
	go func() {
		defer wg.Done()
		serverVersion, serverErr = s.cluster.ServerVersion(ctx)
	}()
	if pinErr != nil {
		buildErr, refreshErr, promErr = pinErr, pinErr, pinErr
		if hasScope {
			scopedUpErr = pinErr
		}
	} else {
		wg.Add(3)
		if hasScope {
			wg.Add(1)
			go func() {
				defer wg.Done()
				scopedUpRes, scopedUpErr = s.promClient.Instant(ctx, scopedUpCountExpr, now)
			}()
		}
		go func() {
			defer wg.Done()
			buildRes, buildErr = s.promClient.Instant(ctx, hamiBuildInfoExpr, now)
		}()
		go func() {
			defer wg.Done()
			refreshRes, refreshErr = s.promClient.Instant(ctx, metricsRefreshExpr, now)
		}()
		go func() {
			defer wg.Done()
			backendInfo, promErr = s.promClient.BackendInfo(ctx)
		}()
	}
	var kubelets []*pb.KubeletVersion
	var nodeErr error
	if s.source != nil {
		var snapshot resourceview.Snapshot
		snapshot, nodeErr = s.source.Snapshot(ctx)
		if nodeErr == nil {
			kubelets = kubeletVersions(resourceview.GroupPhysicalDevices(snapshot).AcceleratorNodes)
		}
	}
	wg.Wait()

	if buildErr != nil {
		s.log.WithContext(ctx).Warnf("read HAMi build info: %v", buildErr)
	}
	if refreshErr != nil {
		s.log.WithContext(ctx).Warnf("read metrics refresh time: %v", refreshErr)
	}
	if scopedUpErr != nil {
		s.log.WithContext(ctx).Warnf("read scoped up count: %v", scopedUpErr)
	}
	if promErr != nil {
		s.log.WithContext(ctx).Warnf("read metrics backend info: %v", promErr)
	}
	if targetErr != nil {
		s.log.WithContext(ctx).Warnf("read Prometheus targets: %v", targetErr)
	}
	if nodeErr != nil {
		s.log.WithContext(ctx).Warnf("list nodes: %v", nodeErr)
	}
	if serverErr != nil {
		s.log.WithContext(ctx).Warnf("read Kubernetes version: %v", serverErr)
	}
	if componentErr != nil {
		s.log.WithContext(ctx).Warnf("list HAMi components: %v", componentErr)
	}

	refreshedTime := refreshedAt(refreshRes.Value, refreshErr)
	var scopeStatus *string
	if status := s.evaluateScopeStatus(ctx, now, hasScope, headerFP, scopedUpRes, scopedUpErr, buildRes, buildErr, refreshRes, refreshErr, refreshedTime); status != "" {
		scopeStatus = proto.String(status)
	}
	hamiBuildErr := buildErr
	if hamiBuildErr == nil && buildRes.Incomplete() {
		hamiBuildErr = errors.New("incomplete HAMi build info response")
	}
	hami := hamiVersions(buildRes.Value, hamiBuildErr, components.HAMi)
	var backendKind *string
	if backendInfo.Kind != "" {
		backendKind = proto.String(backendInfo.Kind)
	}
	targetsSucceeded := !sharedMode && targetErr == nil
	scopeUpSucceeded := hasScope && scopedUpErr == nil
	return &pb.AboutReply{
		Webui:             &pb.WebUIBuild{Version: buildinfo.Version, Commit: buildinfo.Commit},
		Hami:              hami,
		Kubelets:          kubelets,
		KubernetesVersion: serverVersion,
		Prometheus: &pb.PrometheusStatus{
			Reachable:          buildErr == nil || refreshErr == nil || promErr == nil || targetsSucceeded || scopeUpSucceeded,
			MetricsRefreshedAt: refreshedTime,
			RefreshQueryFailed: refreshErr != nil,
			Version:            backendInfo.Version,
			BackendKind:        backendKind,
			ScopeStatus:        scopeStatus,
		},
		DeviceSources: sources,
		CheckedAt:     now.Format(time.RFC3339),
	}
}

func (s *AboutService) evaluateScopeStatus(
	ctx context.Context,
	now time.Time,
	hasScope bool,
	headerFP string,
	scopedUpRes prom.Result,
	scopedUpErr error,
	buildRes prom.Result,
	buildErr error,
	refreshRes prom.Result,
	refreshErr error,
	refreshedTime string,
) string {
	if !hasScope {
		return ""
	}
	scopedUpCount, ok := scalarVectorCount(scopedUpRes, scopedUpErr)
	if !ok {
		return aboutScopeIndeterminate
	}
	if scopedUpCount > 0 {
		return aboutScopeMatched
	}
	// Scoped up is 0. Check whether this cluster already received scoped metrics
	// (for example remote-write pipelines that drop up).
	buildVec, _ := buildRes.Value.(model.Vector)
	if (buildErr == nil && len(buildVec) > 0) || refreshedTime != "" {
		return aboutScopeMetricsWithoutUp
	}
	// If either scoped query failed or returned an incomplete response, avoid a false mismatch claim.
	if buildErr != nil || refreshErr != nil || buildRes.Incomplete() || refreshRes.Incomplete() {
		return aboutScopeIndeterminate
	}
	deviceRes, deviceErr := s.promClient.Instant(ctx, scopedDeviceExpr, now)
	deviceCount, deviceOK := scalarVectorCount(deviceRes, deviceErr)
	if !deviceOK {
		return aboutScopeIndeterminate
	}
	if deviceCount > 0 {
		return aboutScopeMetricsWithoutUp
	}
	globalCount, globalOK := s.probeGlobalUpCount(ctx, now, headerFP)
	if !globalOK {
		return aboutScopeIndeterminate
	}
	if globalCount > 0 {
		return aboutScopeMismatch
	}
	return aboutScopeIndeterminate
}

func (s *AboutService) probeGlobalUpCount(ctx context.Context, now time.Time, headerFP string) (float64, bool) {
	s.globalProbeMu.Lock()
	if s.globalProbe.valid && s.globalProbe.headerFP == headerFP && now.Before(s.globalProbe.expiresAt) {
		count := s.globalProbe.count
		s.globalProbeMu.Unlock()
		return count, true
	}
	s.globalProbeMu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, aboutGlobalProbeTimeout)
	defer cancel()
	count, incomplete, err := s.promClient.ProbeGlobalUpCount(probeCtx)
	if err != nil {
		s.log.WithContext(ctx).Warnf("probe global up count: %v", err)
		return 0, false
	}
	if incomplete {
		if count == 0 {
			return 0, false
		}
		return count, true
	}
	s.globalProbeMu.Lock()
	s.globalProbe = globalUpCacheEntry{
		headerFP:  headerFP,
		count:     count,
		expiresAt: now.Add(aboutGlobalProbeCacheTTL),
		valid:     true,
	}
	s.globalProbeMu.Unlock()
	return count, true
}

func scalarVectorCount(res prom.Result, err error) (float64, bool) {
	if err != nil {
		return 0, false
	}
	vec, ok := res.Value.(model.Vector)
	if !ok || len(vec) != 1 || vec[0] == nil {
		return 0, false
	}
	val := float64(vec[0].Value)
	if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, false
	}
	// Partial responses can omit matching series but cannot fabricate positive
	// matches, so only a zero count on an incomplete response is indeterminate.
	if res.Incomplete() && val == 0 {
		return 0, false
	}
	return val, true
}

func hamiVersions(value model.Value, err error, components []*biz.HAMiComponent) *pb.HamiVersions {
	reply := &pb.HamiVersions{
		Supported:  slices.Clone(supportedHAMiMinors),
		Versions:   []*pb.HamiVersion{},
		Components: []*pb.HamiComponent{},
	}
	pods := newHAMiPodIndex(components)
	for _, component := range components {
		reply.Components = append(reply.Components, &pb.HamiComponent{
			Name:      component.Name,
			Namespace: component.Namespace,
			Pods:      component.Pods,
			Ready:     component.Ready,
			Nodes:     component.Nodes,
			Restarts:  component.Restarts,
		})
	}
	if err != nil {
		reply.State = hamiStateUnavailable
		return reply
	}
	vector, _ := value.(model.Vector)
	type key struct{ version, revision string }
	groups := map[key]*pb.HamiVersion{}
	for _, sample := range vector {
		labels := sample.Metric
		id := key{string(labels["version"]), string(labels["revision"])}
		group, ok := groups[id]
		if !ok {
			group = &pb.HamiVersion{
				Version:   id.version,
				Revision:  id.revision,
				BuildDate: string(labels["build_date"]),
				Support:   hamiSupport(id.version),
			}
			groups[id] = group
			reply.Versions = append(reply.Versions, group)
		}
		pod := pods.match(labels)
		group.Targets = append(group.Targets, &pb.HamiTarget{
			Job:       string(labels["job"]),
			Instance:  string(labels["instance"]),
			Pod:       string(labels["pod"]),
			Component: pod.component,
			PodUid:    pod.uid,
		})
	}
	for _, group := range reply.Versions {
		slices.SortFunc(group.Targets, func(a, b *pb.HamiTarget) int {
			if c := strings.Compare(a.Job, b.Job); c != 0 {
				return c
			}
			return strings.Compare(a.Instance, b.Instance)
		})
	}
	slices.SortFunc(reply.Versions, func(a, b *pb.HamiVersion) int {
		if c := len(b.Targets) - len(a.Targets); c != 0 {
			return c
		}
		return strings.Compare(a.Version+a.Revision, b.Version+b.Revision)
	})
	reply.State = hamiStateOK
	if len(reply.Versions) == 0 {
		reply.State = hamiStateMissing
	}
	return reply
}

type hamiPodRef struct {
	component string
	uid       string
	ips       []string
}

// hamiPodIndex ties scrape targets to component Pods. Scrape jobs are named by
// whoever configures Prometheus, so only a target's Pod or address counts.
type hamiPodIndex struct {
	byNamespacedName map[string][]hamiPodRef
	byName           map[string][]hamiPodRef
	byIP             map[string][]hamiPodRef
}

func newHAMiPodIndex(components []*biz.HAMiComponent) hamiPodIndex {
	index := hamiPodIndex{byNamespacedName: map[string][]hamiPodRef{}, byName: map[string][]hamiPodRef{}, byIP: map[string][]hamiPodRef{}}
	for _, component := range components {
		for _, member := range component.Members {
			ref := hamiPodRef{component: component.Name, uid: member.UID, ips: member.IPs}
			index.byNamespacedName[member.Namespace+"/"+member.Name] = append(index.byNamespacedName[member.Namespace+"/"+member.Name], ref)
			index.byName[member.Name] = append(index.byName[member.Name], ref)
			for _, ip := range member.IPs {
				index.byIP[ip] = append(index.byIP[ip], ref)
			}
		}
	}
	return index
}

// match returns the one Pod a target belongs to, or nothing when its labels fit
// no Pod or several (same-named Pods, host-network Pods sharing an address).
func (index hamiPodIndex) match(labels model.Metric) hamiPodRef {
	host := string(labels["instance"])
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	candidates := index.byIP[host]
	if pod := string(labels["pod"]); pod != "" {
		candidates = index.byName[pod]
		if namespace := string(labels["namespace"]); namespace != "" {
			candidates = index.byNamespacedName[namespace+"/"+pod]
		}
		if len(candidates) > 1 {
			candidates = slices.DeleteFunc(slices.Clone(candidates), func(ref hamiPodRef) bool { return !slices.Contains(ref.ips, host) })
		}
	}
	if len(candidates) != 1 {
		return hamiPodRef{}
	}
	return candidates[0]
}

func hamiSupport(version string) string {
	match := hamiReleaseVersion.FindStringSubmatch(version)
	if match == nil {
		return hamiDevelopment
	}
	if slices.Contains(supportedHAMiMinors, match[1]+"."+match[2]) {
		return hamiSupported
	}
	return hamiUnsupported
}

func kubeletVersions(nodes []resourceview.Node) []*pb.KubeletVersion {
	counts := map[string]int32{}
	for _, node := range nodes {
		if node.SystemInfo.KubeletVersion != "" {
			counts[node.SystemInfo.KubeletVersion]++
		}
	}
	versions := make([]*pb.KubeletVersion, 0, len(counts))
	for version, count := range counts {
		versions = append(versions, &pb.KubeletVersion{Version: version, Nodes: count})
	}
	slices.SortFunc(versions, func(a, b *pb.KubeletVersion) int {
		if a.Nodes != b.Nodes {
			return int(b.Nodes - a.Nodes)
		}
		return strings.Compare(a.Version, b.Version)
	})
	return versions
}

func refreshedAt(value model.Value, err error) string {
	vector, ok := value.(model.Vector)
	if err != nil || !ok || len(vector) == 0 {
		return ""
	}
	seconds := float64(vector[0].Value)
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return ""
	}
	return time.Unix(0, int64(seconds*float64(time.Second))).UTC().Format(time.RFC3339)
}
