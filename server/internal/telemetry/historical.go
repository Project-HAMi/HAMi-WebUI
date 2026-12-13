package telemetry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	obsv1 "vgpu/api/observability/v1"
	"vgpu/internal/data/prom"
	"vgpu/internal/provider/metax"
	"vgpu/internal/provider/mlu"
	"vgpu/internal/resourceview"
)

var syntheticSlotMarkers = []resourceview.SlotMarker{
	{Provider: mlu.CambriconMLUDevice, Marker: mlu.SlotMarker},
	{Provider: "Metax", Marker: metax.SlotMarker},
}

const (
	defaultQueryTimeout         = 15 * time.Second
	defaultCacheTTL             = 15 * time.Second
	defaultMaxCacheEntries      = 256
	defaultMaxCacheBytes        = 8 << 20
	defaultMaxConcurrentFetches = 2

	minTrendStep   = 30 * time.Second
	maxTrendStep   = 6 * time.Hour
	maxTrendWindow = 31 * 24 * time.Hour
	maxTrendPoints = 360
	maxAutoPoints  = 120
	defaultWindow  = time.Hour
)

// ErrInvalidTrendsQuery indicates invalid scope, entity identity, time window, or step input.
var ErrInvalidTrendsQuery = errors.New("invalid telemetry trends query")

// RangeQuerier executes bounded, typed Prometheus range queries.
type RangeQuerier interface {
	Range(ctx context.Context, expr prom.Expr, r promv1.Range) (prom.Result, error)
}

type cachedTrend struct {
	reply     *obsv1.TrendsReply
	size      int
	expiresAt time.Time
}

type trendFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	reply   *obsv1.TrendsReply
}

// HistoricalObservationReader serves bounded, named PromQL trends from historical
// Prometheus metrics without exposing arbitrary PromQL to callers.
type HistoricalObservationReader struct {
	querier         RangeQuerier
	now             func() time.Time
	timeout         time.Duration
	cacheTTL        time.Duration
	maxCacheEntries int
	maxCacheBytes   int

	fetchSem   chan struct{}
	cacheMu    sync.Mutex
	flights    map[string]*trendFlight
	cache      map[string]cachedTrend
	cacheOrder []string
	cacheBytes int
}

// NewHistoricalObservationReader creates a reader backed by the bounded Prometheus client.
func NewHistoricalObservationReader(client *prom.Client) *HistoricalObservationReader {
	var querier RangeQuerier
	if client != nil {
		querier = client
	}
	return NewHistoricalObservationReaderWithQuerier(querier)
}

// NewHistoricalObservationReaderWithQuerier creates a reader backed by a custom RangeQuerier.
func NewHistoricalObservationReaderWithQuerier(querier RangeQuerier) *HistoricalObservationReader {
	return &HistoricalObservationReader{
		querier:         querier,
		now:             time.Now,
		timeout:         defaultQueryTimeout,
		cacheTTL:        defaultCacheTTL,
		maxCacheEntries: defaultMaxCacheEntries,
		maxCacheBytes:   defaultMaxCacheBytes,
		fetchSem:        make(chan struct{}, defaultMaxConcurrentFetches),
		flights:         make(map[string]*trendFlight),
		cache:           make(map[string]cachedTrend),
	}
}

type parsedTrendsQuery struct {
	scope               string
	entityScope         string
	node                string
	nodeUID             string
	deviceID            string
	namespace           string
	pod                 string
	container           string
	podUID              string
	expectedDeviceCount int
	expectedVgpuCount   int
	start               time.Time
	end                 time.Time
	step                time.Duration
	specs               []namedTrendSpec
}

type namedTrendSpec struct {
	metric string
	unit   string
	query  prom.Expr
}

func (r *HistoricalObservationReader) clockNow() time.Time {
	if r != nil && r.now != nil {
		return r.now().UTC()
	}
	return time.Now().UTC()
}

func (r *HistoricalObservationReader) effectiveTimeout() time.Duration {
	if r != nil && r.timeout > 0 {
		return r.timeout
	}
	return defaultQueryTimeout
}

func (r *HistoricalObservationReader) effectiveTTL() time.Duration {
	if r != nil && r.cacheTTL > 0 {
		return r.cacheTTL
	}
	return defaultCacheTTL
}

// Trends validates req and returns named historical trend series aligned onto a
// uniform time grid. Missing samples remain nil (omitted), never coerced to zero.
func (r *HistoricalObservationReader) Trends(ctx context.Context, req *obsv1.TrendsRequest) (*obsv1.TrendsReply, error) {
	return r.trends(ctx, req, 0, 0)
}

// TrendsWithExpectedAllocation behaves like Trends while requiring container
// scope queries to match the expected unique device count and vGPU slot sum.
func (r *HistoricalObservationReader) TrendsWithExpectedAllocation(
	ctx context.Context,
	req *obsv1.TrendsRequest,
	expectedDeviceCount, expectedVgpuCount int,
) (*obsv1.TrendsReply, error) {
	return r.trends(ctx, req, expectedDeviceCount, expectedVgpuCount)
}

func (r *HistoricalObservationReader) trends(
	ctx context.Context,
	req *obsv1.TrendsRequest,
	expectedDeviceCount, expectedVgpuCount int,
) (*obsv1.TrendsReply, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parsed, err := parseTrendsQuery(req, r.clockNow())
	if err != nil {
		return nil, err
	}
	if parsed.scope == "container" && expectedDeviceCount > 0 && expectedVgpuCount >= expectedDeviceCount {
		parsed.expectedDeviceCount = expectedDeviceCount
		parsed.expectedVgpuCount = expectedVgpuCount
		parsed.specs = buildTrendSpecs(parsed)
	}
	if r == nil || r.querier == nil {
		return r.unavailableReply(parsed, "prom_unavailable"), nil
	}

	key := parsed.cacheKey()
	reqCtx := ctx
	if pinner, ok := r.querier.(headerPinner); ok {
		pinnedCtx, fp, fpErr := pinner.PinHeaders(ctx)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if fpErr != nil {
			return r.unavailableReply(parsed, "prom_unavailable"), nil
		}
		reqCtx = pinnedCtx
		if fp != "" {
			key += "|hdr=" + fp
		}
	}
	now := r.clockNow()

	var f *trendFlight
	r.cacheMu.Lock()
	if entry, ok := r.cache[key]; ok {
		if now.Before(entry.expiresAt) {
			cached := proto.Clone(entry.reply).(*obsv1.TrendsReply)
			r.cacheMu.Unlock()
			return cached, nil
		}
		r.deleteEntryLocked(key)
	}
	if existing, ok := r.flights[key]; ok {
		existing.waiters++
		f = existing
		r.cacheMu.Unlock()
	} else {
		// Preserve pinned routing headers while detaching caller cancellation so
		// other waiters for the same routing identity are not aborted.
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), r.effectiveTimeout())
		f = &trendFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		if r.flights == nil {
			r.flights = make(map[string]*trendFlight)
		}
		r.flights[key] = f
		r.cacheMu.Unlock()
		go r.runFlight(fetchCtx, cancel, key, f, parsed)
	}

	select {
	case <-f.done:
		if f.reply == nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, context.Canceled
		}
		return proto.Clone(f.reply).(*obsv1.TrendsReply), nil
	case <-ctx.Done():
		r.cacheMu.Lock()
		f.waiters--
		if f.waiters == 0 {
			f.cancel()
			if r.flights[key] == f {
				delete(r.flights, key)
			}
		}
		r.cacheMu.Unlock()
		return nil, ctx.Err()
	}
}

type headerPinner interface {
	PinHeaders(context.Context) (context.Context, string, error)
}

func (r *HistoricalObservationReader) runFlight(fetchCtx context.Context, cancel context.CancelFunc, key string, f *trendFlight, parsed parsedTrendsQuery) {
	defer func() {
		cancel()
		r.cacheMu.Lock()
		if r.flights[key] == f {
			delete(r.flights, key)
		}
		r.cacheMu.Unlock()
		close(f.done)
	}()

	if r.fetchSem != nil {
		select {
		case r.fetchSem <- struct{}{}:
			defer func() { <-r.fetchSem }()
		case <-fetchCtx.Done():
			if !errors.Is(fetchCtx.Err(), context.Canceled) {
				f.reply = r.unavailableReply(parsed, "query_failed")
			}
			return
		}
	}

	reply, cacheable := r.fetchTrends(fetchCtx, parsed)
	var (
		stored *obsv1.TrendsReply
		size   int
		now    time.Time
	)
	if cacheable && reply != nil {
		maxBytes := r.maxCacheBytes
		if maxBytes <= 0 {
			maxBytes = defaultMaxCacheBytes
		}
		candidate := proto.Clone(reply).(*obsv1.TrendsReply)
		candidateSize := proto.Size(candidate)
		if candidateSize <= 0 {
			candidateSize = 1
		}
		if candidateSize <= maxBytes {
			stored = candidate
			size = candidateSize
			now = r.clockNow()
		}
	}

	r.cacheMu.Lock()
	if r.flights[key] == f && !errors.Is(fetchCtx.Err(), context.Canceled) {
		f.reply = reply
		if stored != nil {
			r.putCachedLocked(key, stored, size, now)
		}
		delete(r.flights, key)
	}
	r.cacheMu.Unlock()
}

func (r *HistoricalObservationReader) unavailableReply(q parsedTrendsQuery, reason string) *obsv1.TrendsReply {
	reply := newBaseReply(q)
	for _, spec := range q.specs {
		reply.Series = append(reply.Series, unavailableTrendSeries(spec, q.entityScope, reason, q.grid()))
	}
	return reply
}

func (r *HistoricalObservationReader) fetchTrends(ctx context.Context, q parsedTrendsQuery) (*obsv1.TrendsReply, bool) {
	reply := newBaseReply(q)
	grid := q.grid()
	promRange := promv1.Range{Start: q.start, End: q.end, Step: q.step}

	cacheable := true
	var circuitErr error
	for _, spec := range q.specs {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, false
		}
		if circuitErr != nil {
			cacheable = false
			reply.Series = append(reply.Series, unavailableTrendSeries(spec, q.entityScope, "circuit_open", grid))
			continue
		}
		res, err := r.querier.Range(ctx, spec.query, promRange)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, false
			}
			cacheable = false
			reason := classifyQueryError(err)
			if errors.Is(err, prom.ErrCircuitOpen) {
				circuitErr = err
			}
			reply.Series = append(reply.Series, unavailableTrendSeries(spec, q.entityScope, reason, grid))
			continue
		}
		if res.Incomplete() {
			cacheable = false
			reply.Series = append(reply.Series, unavailableTrendSeries(spec, q.entityScope, "partial_response", grid))
			continue
		}
		matrix, ok := res.Value.(model.Matrix)
		if !ok {
			cacheable = false
			reply.Series = append(reply.Series, unavailableTrendSeries(spec, q.entityScope, "invalid_response", grid))
			continue
		}
		reply.Series = append(reply.Series, buildMatrixSeries(spec, q.entityScope, matrix, grid, q.start, q.end, q.step))
	}
	return reply, cacheable
}

func classifyQueryError(err error) string {
	switch {
	case errors.Is(err, prom.ErrCircuitOpen):
		return "circuit_open"
	case errors.Is(err, prom.ErrResponseTooLarge):
		return "response_too_large"
	default:
		return "query_failed"
	}
}

func newBaseReply(q parsedTrendsQuery) *obsv1.TrendsReply {
	return &obsv1.TrendsReply{
		Scope:       q.scope,
		Start:       timestamppb.New(q.start),
		End:         timestamppb.New(q.end),
		StepSeconds: int64(q.step / time.Second),
		Series:      make([]*obsv1.TrendSeries, 0, len(q.specs)),
	}
}

func unavailableTrendSeries(spec namedTrendSpec, scope, reason string, grid []time.Time) *obsv1.TrendSeries {
	return &obsv1.TrendSeries{
		Metric: spec.metric,
		Unit:   spec.unit,
		State: &obsv1.FieldState{
			State:  resourceview.Unknown,
			Reason: reason,
			Source: "prometheus",
			Scope:  scope,
		},
		Points: emptyGridPoints(grid),
	}
}

func buildMatrixSeries(
	spec namedTrendSpec,
	scope string,
	matrix model.Matrix,
	grid []time.Time,
	start, end time.Time,
	step time.Duration,
) *obsv1.TrendSeries {
	if len(matrix) == 0 {
		return unavailableTrendSeries(spec, scope, "no_data", grid)
	}
	if len(matrix) > 1 {
		return &obsv1.TrendSeries{
			Metric: spec.metric,
			Unit:   spec.unit,
			State: &obsv1.FieldState{
				State:  resourceview.Conflict,
				Reason: "ambiguous_series",
				Source: "prometheus",
				Scope:  scope,
			},
			Points: emptyGridPoints(grid),
		}
	}
	points := emptyGridPoints(grid)
	startMs := start.UnixMilli()
	endMs := end.UnixMilli()
	stepMs := step.Milliseconds()
	var latest time.Time
	for _, sample := range matrix[0].Values {
		tsMs := int64(sample.Timestamp)
		if tsMs < startMs || tsMs > endMs {
			continue
		}
		offset := tsMs - startMs
		if offset%stepMs != 0 {
			continue
		}
		v := float64(sample.Value)
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		idx := int(offset / stepMs)
		points[idx].Value = proto.Float64(v)
		sampleAt := time.UnixMilli(tsMs).UTC()
		if sampleAt.After(latest) {
			latest = sampleAt
		}
	}
	if latest.IsZero() {
		return unavailableTrendSeries(spec, scope, "no_data", grid)
	}
	return &obsv1.TrendSeries{
		Metric: spec.metric,
		Unit:   spec.unit,
		State: &obsv1.FieldState{
			State:      resourceview.Known,
			Source:     "prometheus",
			Scope:      scope,
			ObservedAt: timestamppb.New(latest),
		},
		Points: points,
	}
}

func emptyGridPoints(grid []time.Time) []*obsv1.TrendPoint {
	points := make([]*obsv1.TrendPoint, len(grid))
	for i, ts := range grid {
		points[i] = &obsv1.TrendPoint{At: timestamppb.New(ts)}
	}
	return points
}

func (q parsedTrendsQuery) grid() []time.Time {
	count := int(q.end.Sub(q.start)/q.step) + 1
	grid := make([]time.Time, count)
	for i := range count {
		grid[i] = q.start.Add(time.Duration(i) * q.step)
	}
	return grid
}

func (q parsedTrendsQuery) cacheKey() string {
	return strings.Join([]string{
		q.scope,
		q.node,
		q.nodeUID,
		q.deviceID,
		q.namespace,
		q.pod,
		q.container,
		q.podUID,
		strconv.Itoa(q.expectedDeviceCount),
		strconv.Itoa(q.expectedVgpuCount),
		strconv.FormatInt(q.start.Unix(), 10),
		strconv.FormatInt(q.end.Unix(), 10),
		strconv.FormatInt(int64(q.step/time.Second), 10),
	}, "\x00")
}

func (r *HistoricalObservationReader) putCachedLocked(key string, stored *obsv1.TrendsReply, size int, now time.Time) {
	if r == nil || stored == nil {
		return
	}
	maxEntries := r.maxCacheEntries
	if maxEntries <= 0 {
		maxEntries = defaultMaxCacheEntries
	}
	maxBytes := r.maxCacheBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxCacheBytes
	}

	for _, existing := range slicesClone(r.cacheOrder) {
		if entry, ok := r.cache[existing]; ok && !now.Before(entry.expiresAt) {
			r.deleteEntryLocked(existing)
		}
	}
	if _, exists := r.cache[key]; exists {
		r.deleteEntryLocked(key)
	}
	for len(r.cacheOrder) > 0 && (len(r.cache) >= maxEntries || r.cacheBytes+size > maxBytes) {
		r.deleteEntryLocked(r.cacheOrder[0])
	}
	if len(r.cache) >= maxEntries || r.cacheBytes+size > maxBytes {
		return
	}
	r.cache[key] = cachedTrend{
		reply:     stored,
		size:      size,
		expiresAt: now.Add(r.effectiveTTL()),
	}
	r.cacheOrder = append(r.cacheOrder, key)
	r.cacheBytes += size
}

func (r *HistoricalObservationReader) deleteEntryLocked(key string) {
	entry, ok := r.cache[key]
	if !ok {
		return
	}
	delete(r.cache, key)
	r.cacheBytes -= entry.size
	if r.cacheBytes < 0 {
		r.cacheBytes = 0
	}
	for i, existing := range r.cacheOrder {
		if existing == key {
			r.cacheOrder = append(r.cacheOrder[:i], r.cacheOrder[i+1:]...)
			break
		}
	}
}

func slicesClone(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	cloned := make([]string, len(items))
	copy(cloned, items)
	return cloned
}

func parseTrendsQuery(req *obsv1.TrendsRequest, now time.Time) (parsedTrendsQuery, error) {
	if req == nil {
		return parsedTrendsQuery{}, fmt.Errorf("%w: request is required", ErrInvalidTrendsQuery)
	}
	scope := strings.TrimSpace(req.GetScope())
	node := strings.TrimSpace(req.GetNode())
	nodeUID := strings.TrimSpace(req.GetNodeUid())
	deviceID := strings.TrimSpace(req.GetDeviceId())
	namespace := strings.TrimSpace(req.GetNamespace())
	pod := strings.TrimSpace(req.GetPod())
	container := strings.TrimSpace(req.GetContainer())
	podUID := strings.TrimSpace(req.GetPodUid())

	var entityScope string
	switch scope {
	case "cluster":
		if node != "" || nodeUID != "" || deviceID != "" || namespace != "" || pod != "" || container != "" || podUID != "" {
			return parsedTrendsQuery{}, fmt.Errorf("%w: cluster scope does not accept entity filters", ErrInvalidTrendsQuery)
		}
		entityScope = "device"
	case "node":
		if node == "" || nodeUID == "" || deviceID != "" || namespace != "" || pod != "" || container != "" || podUID != "" {
			return parsedTrendsQuery{}, fmt.Errorf("%w: node scope requires node and node_uid", ErrInvalidTrendsQuery)
		}
		entityScope = "device"
	case "device":
		if deviceID == "" || node != "" || namespace != "" || pod != "" || container != "" || podUID != "" {
			return parsedTrendsQuery{}, fmt.Errorf("%w: device scope requires device_id", ErrInvalidTrendsQuery)
		}
		if _, err := resourceview.ParseDeviceID(deviceID); err != nil {
			if slotProvider, slotNode, _, isSlot := resourceview.ParseSlotDeviceID(deviceID, syntheticSlotMarkers); isSlot {
				if encoded, encErr := resourceview.DeviceID(slotProvider, slotNode, deviceID); encErr == nil {
					deviceID = encoded
				}
			}
		}
		entityScope = "device"
	case "container":
		if namespace == "" || pod == "" || container == "" || podUID == "" || node != "" || nodeUID != "" || deviceID != "" {
			return parsedTrendsQuery{}, fmt.Errorf("%w: container scope requires namespace, pod, container, and pod_uid", ErrInvalidTrendsQuery)
		}
		entityScope = "container"
	default:
		return parsedTrendsQuery{}, fmt.Errorf("%w: unsupported scope %q", ErrInvalidTrendsQuery, scope)
	}

	end := now.UTC()
	if rawEnd := strings.TrimSpace(req.GetEnd()); rawEnd != "" {
		parsedEnd, err := time.Parse(time.RFC3339Nano, rawEnd)
		if err != nil {
			return parsedTrendsQuery{}, fmt.Errorf("%w: end must be an RFC3339 timestamp", ErrInvalidTrendsQuery)
		}
		end = parsedEnd.UTC()
	}

	start := end.Add(-defaultWindow)
	if rawStart := strings.TrimSpace(req.GetStart()); rawStart != "" {
		parsedStart, err := time.Parse(time.RFC3339Nano, rawStart)
		if err != nil {
			return parsedTrendsQuery{}, fmt.Errorf("%w: start must be an RFC3339 timestamp", ErrInvalidTrendsQuery)
		}
		start = parsedStart.UTC()
	}

	if !end.After(start) {
		return parsedTrendsQuery{}, fmt.Errorf("%w: end must be after start", ErrInvalidTrendsQuery)
	}
	if end.Sub(start) > maxTrendWindow {
		return parsedTrendsQuery{}, fmt.Errorf("%w: window cannot exceed %s", ErrInvalidTrendsQuery, maxTrendWindow)
	}

	var step time.Duration
	if rawStep := strings.TrimSpace(req.GetStep()); rawStep != "" {
		parsedStep, err := time.ParseDuration(rawStep)
		if err != nil || parsedStep < minTrendStep || parsedStep > maxTrendStep || parsedStep%time.Second != 0 {
			return parsedTrendsQuery{}, fmt.Errorf("%w: step must be a whole-second duration between %s and %s", ErrInvalidTrendsQuery, minTrendStep, maxTrendStep)
		}
		step = parsedStep
	} else {
		step = selectAutoStep(end.Sub(start))
	}

	alignedEnd := end.Truncate(step)
	alignedStart := start.Truncate(step)
	if alignedStart.Before(start) {
		alignedStart = alignedStart.Add(step)
	}
	if alignedEnd.Before(alignedStart) {
		return parsedTrendsQuery{}, fmt.Errorf("%w: window contains no step-aligned sample points", ErrInvalidTrendsQuery)
	}
	start, end = alignedStart, alignedEnd
	if points := int(end.Sub(start)/step) + 1; points > maxTrendPoints {
		return parsedTrendsQuery{}, fmt.Errorf("%w: requested %d points exceeds maximum of %d", ErrInvalidTrendsQuery, points, maxTrendPoints)
	}

	q := parsedTrendsQuery{
		scope:       scope,
		entityScope: entityScope,
		node:        node,
		nodeUID:     nodeUID,
		deviceID:    deviceID,
		namespace:   namespace,
		pod:         pod,
		container:   container,
		podUID:      podUID,
		start:       start,
		end:         end,
		step:        step,
	}
	q.specs = buildTrendSpecs(q)
	return q, nil
}

func selectAutoStep(window time.Duration) time.Duration {
	candidates := []time.Duration{
		30 * time.Second,
		time.Minute,
		5 * time.Minute,
		15 * time.Minute,
		30 * time.Minute,
		time.Hour,
		2 * time.Hour,
		6 * time.Hour,
	}
	for _, candidate := range candidates {
		if int(window/candidate)+1 <= maxAutoPoints {
			return candidate
		}
	}
	return maxTrendStep
}

func buildTrendSpecs(q parsedTrendsQuery) []namedTrendSpec {
	if q.scope == "container" {
		return buildContainerTrendSpecs(q.namespace, q.pod, q.container, q.podUID, q.expectedDeviceCount, q.expectedVgpuCount)
	}
	var extraMatchers []prom.Matcher
	switch q.scope {
	case "node":
		extraMatchers = []prom.Matcher{prom.Eq("node", q.node), prom.Eq("node_uid", q.nodeUID)}
	case "device":
		extraMatchers = []prom.Matcher{prom.Eq("device_id", q.deviceID)}
		if q.nodeUID != "" {
			extraMatchers = append(extraMatchers, prom.Eq("node_uid", q.nodeUID))
		}
	}
	specs := buildPhysicalTrendSpecs(extraMatchers)
	if q.scope == "device" {
		specs = append(specs, buildDeviceSensorTrendSpecs(q.deviceID, q.nodeUID)...)
	}
	return specs
}

// uniqueBy keeps only series with a single producer per groupLabels at each
// evaluation step (or a single series overall when groupLabels is empty).
// Duplicate exporters or un-deduplicated sources are dropped instead of being
// averaged or silently taking min/max.
func uniqueBy(series prom.Expr, groupLabels []string) prom.Expr {
	return prom.And(
		series,
		prom.Cmp(prom.CmpEq, prom.Count(series, groupLabels...), prom.Scalar(1)),
		prom.On(groupLabels...),
	)
}

func buildDeviceSensorTrendSpecs(deviceID, nodeUID string) []namedTrendSpec {
	groupLabels := []string{"provider", "node_uid", "device_id"}
	legacyMatchers := []prom.Matcher{prom.Eq("device_uuid", deviceID)}
	parts, canonical := resourceview.ParseDeviceID(deviceID)
	isCanonical := canonical == nil
	slotOnly := false
	if isCanonical {
		rawUUID := parts[2]
		if parts[0] == "HCU" {
			rawUUID = strings.TrimPrefix(rawUUID, "HCU-")
		}
		legacyMatchers = []prom.Matcher{
			prom.Eq("node", parts[1]),
			prom.Eq("provider", parts[0]),
			prom.Eq("device_uuid", rawUUID),
		}
		_, isNativeMetaXSlot := resourceview.ParseSlotIndex(parts[1], metax.SlotMarker, parts[2])
		slotOnly = parts[0] == mlu.CambriconMLUDevice || (parts[0] == "Metax" && isNativeMetaXSlot)
	}
	sensorQuery := func(stableMetric, legacyMetric string) prom.Expr {
		legacy := prom.Avg(uniqueBy(prom.Series(legacyMetric, legacyMatchers...), nil))
		if !isCanonical {
			return legacy
		}
		primaryMatchers := []prom.Matcher{
			prom.Eq("device_kind", "physical"),
			prom.Eq("device_id", deviceID),
		}
		if nodeUID != "" {
			primaryMatchers = append(primaryMatchers, prom.Eq("node_uid", nodeUID))
		}
		primary := prom.Avg(uniqueBy(prom.Series(stableMetric, primaryMatchers...), groupLabels))
		// Slot-based MLU and native MetaX physical inventories use node-scoped IDs
		// that repeat across node recreations; never fall back to node_uid-less legacy series.
		if slotOnly {
			return primary
		}
		return prom.Or(primary, legacy)
	}
	return []namedTrendSpec{
		{
			metric: "temperature_celsius",
			unit:   "celsius",
			query:  sensorQuery("hami_webui_device_temperature_celsius", "hami_device_temperature"),
		},
		{
			metric: "power_watts",
			unit:   "watts",
			query:  sensorQuery("hami_webui_device_power_watts", "hami_device_power"),
		},
	}
}

func buildPhysicalTrendSpecs(extraMatchers []prom.Matcher) []namedTrendSpec {
	groupLabels := []string{"provider", "node_uid", "device_id"}

	metricSeries := func(field string, extra ...prom.Matcher) prom.Expr {
		matchers := make([]prom.Matcher, 0, 1+len(extraMatchers)+len(extra))
		matchers = append(matchers, prom.Eq("device_kind", "physical"))
		matchers = append(matchers, extraMatchers...)
		matchers = append(matchers, extra...)
		return prom.Series("hami_webui_device_"+field, matchers...)
	}
	uniqueSeries := func(series prom.Expr) prom.Expr {
		return uniqueBy(series, groupLabels)
	}
	pairedPercent := func(numerator, capacity, eligibility prom.Expr, checkLte bool) prom.Expr {
		uNum := prom.Cmp(prom.CmpGte, uniqueSeries(numerator), prom.Scalar(0))
		uCap := prom.Cmp(prom.CmpGt, uniqueSeries(capacity), prom.Scalar(0))
		var validNum prom.Expr
		if checkLte {
			validNum = prom.Cmp(prom.CmpLte, uNum, uCap)
		} else {
			validNum = prom.And(uNum, uCap)
		}
		if !eligibility.IsZero() {
			validNum = prom.And(validNum, eligibility)
		}
		validCap := prom.And(uCap, validNum)
		return prom.Div(
			prom.Mul(prom.Scalar(100), prom.Sum(validNum)),
			prom.Sum(validCap),
		)
	}

	unknownOcc := metricSeries("compute_unknown_occupancies")
	allInfo := metricSeries("info")
	nonMigInfo := metricSeries("info", prom.Eq("configured", "true"), prom.Neq("mode", "mig"))
	// Legacy schema-2 MIG compute series before verified slice fractions lack
	// hami_webui_device_compute_slices_capacity, so gating mode="mig" on it
	// excludes historical rounded 15%/29%/43% points at the exact timestamp boundary.
	// Match via ignoring the info-only labels so scrape-producer labels (job, instance,
	// external labels) must match the same source.
	verifiedMigInfo := prom.And(
		metricSeries("info", prom.Eq("configured", "true"), prom.Eq("mode", "mig")),
		prom.Cmp(prom.CmpGt, uniqueSeries(metricSeries("compute_slices_capacity")), prom.Scalar(0)),
		prom.Ignoring("configured", "mode", "resource", "device_no", "driver_version"),
	)
	configuredInfo := prom.And(
		prom.Or(nonMigInfo, verifiedMigInfo),
		prom.Cmp(prom.CmpEq, prom.Count(allInfo, groupLabels...), prom.Scalar(1)),
		prom.On(groupLabels...),
	)
	computeElig := prom.And(
		prom.Cmp(prom.CmpEq, uniqueSeries(unknownOcc), prom.Scalar(0)),
		configuredInfo,
		prom.Ignoring("configured", "mode", "resource", "device_no", "driver_version"),
	)

	observedUsage := prom.Cmp(prom.CmpGte, uniqueSeries(metricSeries("utilization_ratio")), prom.Scalar(0))

	memUsed := metricSeries("memory_used_bytes")
	memPhysical := metricSeries("memory_physical_bytes")

	return []namedTrendSpec{
		{
			metric: "compute_allocation_percent",
			unit:   "percent",
			query:  pairedPercent(metricSeries("compute_allocated_ratio"), metricSeries("compute_capacity_ratio"), computeElig, false),
		},
		{
			metric: "memory_allocation_percent",
			unit:   "percent",
			query:  pairedPercent(metricSeries("memory_allocated_bytes"), metricSeries("memory_capacity_bytes"), prom.Expr{}, false),
		},
		{
			metric: "compute_utilization_percent",
			unit:   "percent",
			query:  prom.Mul(prom.Scalar(100), prom.Avg(observedUsage)),
		},
		{
			metric: "memory_utilization_percent",
			unit:   "percent",
			query:  pairedPercent(memUsed, memPhysical, prom.Expr{}, true),
		},
	}
}

func buildContainerTrendSpecs(namespace, pod, container, podUID string, expectedDeviceCount, expectedVgpuCount int) []namedTrendSpec {
	groupLabels := []string{"node", "provider", "device_uuid"}

	baseMatchers := []prom.Matcher{
		prom.Eq("namespace_name", namespace),
		prom.Eq("pod_name", pod),
		prom.Eq("container_name", container),
	}
	allocMatchers := append(slices.Clone(baseMatchers), prom.Eq("container_pod_uuid", container+":"+podUID))

	posVgpu := prom.Cmp(prom.CmpGt, prom.Series("hami_container_vgpu_allocated", allocMatchers...), prom.Scalar(0))
	posMemAlloc := prom.Cmp(prom.CmpGt, prom.Series("hami_container_vmemory_allocated", allocMatchers...), prom.Scalar(0))
	allocMem := prom.And(posMemAlloc, posVgpu)
	pairedCore := prom.And(
		prom.Series("hami_container_core_util", baseMatchers...),
		posVgpu,
		prom.Ignoring("container_pod_uuid"),
	)
	pairedMemUsed := prom.And(
		prom.Series("hami_container_memory_used", baseMatchers...),
		posVgpu,
		prom.Ignoring("container_pod_uuid"),
	)
	devices := prom.Max(posVgpu, groupLabels...)

	// Gate memory ratio strictly on a positive allocation denominator rather
	// than clamping zero denominators to 1 MiB. Because count(posVgpu) == count(devices)
	// guarantees a single unique producer per (node, provider, device_uuid), each
	// label-matched series in allocMem, pairedCore, and pairedMemUsed has at most
	// one producer per device without nesting duplicate selectors.
	memRatio := prom.Div(
		prom.Mul(prom.Scalar(100), prom.Sum(pairedMemUsed)),
		prom.Cmp(prom.CmpGt, prom.Sum(allocMem), prom.Scalar(0)),
	)

	if expectedDeviceCount > 0 && expectedVgpuCount >= expectedDeviceCount {
		expDevices := prom.Scalar(float64(expectedDeviceCount))
		expVgpu := prom.Scalar(float64(expectedVgpuCount))
		withCompleteDevices := func(base prom.Expr) prom.Expr {
			e := prom.And(base, prom.Cmp(prom.CmpEq, prom.Count(devices), expDevices), prom.On())
			e = prom.And(e, prom.Cmp(prom.CmpEq, prom.Count(posVgpu), expDevices), prom.On())
			return prom.And(e, prom.Cmp(prom.CmpEq, prom.Sum(posVgpu), expVgpu), prom.On())
		}
		computeQuery := prom.And(
			withCompleteDevices(prom.Avg(pairedCore)),
			prom.Cmp(prom.CmpEq, prom.Count(pairedCore), expDevices),
			prom.On(),
		)
		memQuery := prom.And(
			prom.And(
				prom.And(
					withCompleteDevices(memRatio),
					prom.Cmp(prom.CmpEq, prom.Count(posMemAlloc), expDevices),
					prom.On(),
				),
				prom.Cmp(prom.CmpEq, prom.Count(allocMem), expDevices),
				prom.On(),
			),
			prom.Cmp(prom.CmpEq, prom.Count(pairedMemUsed), expDevices),
			prom.On(),
		)
		return []namedTrendSpec{
			{metric: "compute_utilization_percent", unit: "percent", query: computeQuery},
			{metric: "memory_utilization_percent", unit: "percent", query: memQuery},
		}
	}

	deviceCount := prom.Count(devices)
	withUniqueDevices := func(base prom.Expr) prom.Expr {
		return prom.And(base, prom.Cmp(prom.CmpEq, prom.Count(posVgpu), deviceCount), prom.On())
	}
	computeQuery := prom.And(
		withUniqueDevices(prom.Avg(pairedCore)),
		prom.Cmp(prom.CmpEq, prom.Count(pairedCore), deviceCount),
		prom.On(),
	)
	memQuery := prom.And(
		prom.And(
			prom.And(
				withUniqueDevices(memRatio),
				prom.Cmp(prom.CmpEq, prom.Count(posMemAlloc), deviceCount),
				prom.On(),
			),
			prom.Cmp(prom.CmpEq, prom.Count(allocMem), deviceCount),
			prom.On(),
		),
		prom.Cmp(prom.CmpEq, prom.Count(pairedMemUsed), deviceCount),
		prom.On(),
	)
	return []namedTrendSpec{
		{metric: "compute_utilization_percent", unit: "percent", query: computeQuery},
		{metric: "memory_utilization_percent", unit: "percent", query: memQuery},
	}
}
