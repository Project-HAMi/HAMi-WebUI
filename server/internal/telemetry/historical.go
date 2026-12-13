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
	scope       string
	entityScope string
	node        string
	nodeUID     string
	deviceID    string
	namespace   string
	pod         string
	container   string
	podUID      string
	start       time.Time
	end         time.Time
	step        time.Duration
	specs       []namedTrendSpec
}

const (
	pairedRatioPartLabel   = "hami_ratio_part"
	pairedRatioNumerator   = "num"
	pairedRatioDenominator = "den"
)

type namedTrendSpec struct {
	metric      string
	unit        string
	ratioUnit   string
	query       prom.Expr
	paired      bool
	averageOnly bool
}

func buildPairedRatioQuery(num, den prom.Expr) prom.Expr {
	return prom.Or(
		prom.LabelReplace(num, pairedRatioPartLabel, pairedRatioNumerator, "", ""),
		prom.LabelReplace(den, pairedRatioPartLabel, pairedRatioDenominator, "", ""),
	)
}

func splitPairedMatrix(matrix model.Matrix) (numMatrix, denMatrix model.Matrix, ok bool) {
	for _, stream := range matrix {
		if stream == nil {
			continue
		}
		switch string(stream.Metric[pairedRatioPartLabel]) {
		case pairedRatioNumerator:
			numMatrix = append(numMatrix, stream)
		case pairedRatioDenominator:
			denMatrix = append(denMatrix, stream)
		default:
			return nil, nil, false
		}
	}
	return numMatrix, denMatrix, true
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parsed, err := parseTrendsQuery(req, r.clockNow())
	if err != nil {
		return nil, err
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
			cachedReply := entry.reply
			r.cacheMu.Unlock()
			return proto.Clone(cachedReply).(*obsv1.TrendsReply), nil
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

type matrixQueryOutcome struct {
	matrix     model.Matrix
	failReason string
	circuitErr error
	canceled   bool
}

func (r *HistoricalObservationReader) queryMatrix(ctx context.Context, expr prom.Expr, promRange promv1.Range) matrixQueryOutcome {
	res, err := r.querier.Range(ctx, expr, promRange)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return matrixQueryOutcome{canceled: true}
		}
		out := matrixQueryOutcome{failReason: classifyQueryError(err)}
		if errors.Is(err, prom.ErrCircuitOpen) {
			out.circuitErr = err
		}
		return out
	}
	if res.Incomplete() {
		return matrixQueryOutcome{failReason: "partial_response"}
	}
	mat, ok := res.Value.(model.Matrix)
	if !ok {
		return matrixQueryOutcome{failReason: "invalid_response"}
	}
	return matrixQueryOutcome{matrix: mat}
}

func (r *HistoricalObservationReader) fetchTrends(ctx context.Context, q parsedTrendsQuery) (*obsv1.TrendsReply, bool) {
	reply := newBaseReply(q)
	grid := q.grid()
	promRange := promv1.Range{Start: q.start, End: q.end, Step: q.step}

	cacheable := true
	var circuitErr error
	runQuery := func(expr prom.Expr) (model.Matrix, string, bool) {
		out := r.queryMatrix(ctx, expr, promRange)
		if out.canceled {
			return nil, "", true
		}
		if out.circuitErr != nil {
			circuitErr = out.circuitErr
		}
		if out.failReason != "" {
			cacheable = false
			return nil, out.failReason, false
		}
		return out.matrix, "", false
	}
	for _, spec := range q.specs {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, false
		}
		if circuitErr != nil {
			cacheable = false
			reply.Series = append(reply.Series, unavailableTrendSeries(spec, q.entityScope, "circuit_open", grid))
			continue
		}
		matrix, reason, canceled := runQuery(spec.query)
		if canceled {
			return nil, false
		}
		if reason != "" {
			reply.Series = append(reply.Series, unavailableTrendSeries(spec, q.entityScope, reason, grid))
			continue
		}
		if spec.paired {
			numMat, denMat, ok := splitPairedMatrix(matrix)
			if !ok {
				reply.Series = append(reply.Series, ambiguousTrendSeries(spec, q.entityScope, grid))
				continue
			}
			reply.Series = append(reply.Series, buildPairedMatrixSeries(spec, q.entityScope, numMat, denMat, grid, q.start, q.end, q.step))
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
		Metric:    spec.metric,
		Unit:      spec.unit,
		RatioUnit: spec.ratioUnit,
		State: &obsv1.FieldState{
			State:  resourceview.Unknown,
			Reason: reason,
			Source: "prometheus",
			Scope:  scope,
		},
		Points: emptyGridPoints(grid),
	}
}

func ambiguousTrendSeries(spec namedTrendSpec, scope string, grid []time.Time) *obsv1.TrendSeries {
	return &obsv1.TrendSeries{
		Metric:    spec.metric,
		Unit:      spec.unit,
		RatioUnit: spec.ratioUnit,
		State: &obsv1.FieldState{
			State:  resourceview.Conflict,
			Reason: "ambiguous_series",
			Source: "prometheus",
			Scope:  scope,
		},
		Points: emptyGridPoints(grid),
	}
}

func alignMatrixSamples(
	stream *model.SampleStream,
	gridLen int,
	start, end time.Time,
	step time.Duration,
) ([]float64, []bool) {
	values := make([]float64, gridLen)
	present := make([]bool, gridLen)
	if stream == nil {
		return values, present
	}
	startMs := start.UnixMilli()
	endMs := end.UnixMilli()
	stepMs := step.Milliseconds()
	for _, sample := range stream.Values {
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
		values[idx] = v
		present[idx] = true
	}
	return values, present
}

func buildPairedMatrixSeries(
	spec namedTrendSpec,
	scope string,
	numMatrix, denMatrix model.Matrix,
	grid []time.Time,
	start, end time.Time,
	step time.Duration,
) *obsv1.TrendSeries {
	if len(numMatrix) > 1 || len(denMatrix) > 1 {
		return ambiguousTrendSeries(spec, scope, grid)
	}
	if len(numMatrix) == 0 || len(denMatrix) == 0 {
		return unavailableTrendSeries(spec, scope, "no_data", grid)
	}
	numVals, numOk := alignMatrixSamples(numMatrix[0], len(grid), start, end, step)
	denVals, denOk := alignMatrixSamples(denMatrix[0], len(grid), start, end, step)
	points := emptyGridPoints(grid)
	var latest time.Time
	for i, ts := range grid {
		if !numOk[i] || !denOk[i] {
			continue
		}
		num, den := numVals[i], denVals[i]
		if num < 0 || den <= 0 {
			continue
		}
		pct := (100 * num) / den
		if math.IsNaN(pct) || math.IsInf(pct, 0) {
			continue
		}
		points[i].Value = proto.Float64(pct)
		if !spec.averageOnly {
			points[i].Numerator = proto.Float64(num)
		}
		points[i].Denominator = proto.Float64(den)
		if ts.After(latest) {
			latest = ts
		}
	}
	if latest.IsZero() {
		return unavailableTrendSeries(spec, scope, "no_data", grid)
	}
	return &obsv1.TrendSeries{
		Metric:    spec.metric,
		Unit:      spec.unit,
		RatioUnit: spec.ratioUnit,
		State: &obsv1.FieldState{
			State:      resourceview.Known,
			Source:     "prometheus",
			Scope:      scope,
			ObservedAt: timestamppb.New(latest),
		},
		Points: points,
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
		return ambiguousTrendSeries(spec, scope, grid)
	}
	points := emptyGridPoints(grid)
	vals, ok := alignMatrixSamples(matrix[0], len(grid), start, end, step)
	var latest time.Time
	for i, ts := range grid {
		if !ok[i] {
			continue
		}
		points[i].Value = proto.Float64(vals[i])
		if ts.After(latest) {
			latest = ts
		}
	}
	if latest.IsZero() {
		return unavailableTrendSeries(spec, scope, "no_data", grid)
	}
	return &obsv1.TrendSeries{
		Metric:    spec.metric,
		Unit:      spec.unit,
		RatioUnit: spec.ratioUnit,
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

	for _, existing := range slices.Clone(r.cacheOrder) {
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
		return buildContainerTrendSpecs(q.namespace, q.pod, q.container, q.podUID)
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
	pairedRatio := func(numerator, capacity, eligibility prom.Expr, checkLte bool) (prom.Expr, prom.Expr) {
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
		return prom.Sum(validNum), prom.Sum(validCap)
	}

	unknownOcc := metricSeries("compute_unknown_occupancies")
	allInfo := metricSeries("info")
	nonMigInfo := metricSeries("info", prom.Eq("configured", "true"), prom.Neq("mode", "mig"))
	// Legacy schema-2 MIG compute series before verified slice fractions lack
	// hami_webui_device_compute_slices_capacity, so gating mode="mig" on it
	// excludes historical rounded 15%/29%/43% points at the exact timestamp boundary.
	// Match via ignoring the info-only labels so scrape-producer labels (job, instance,
	// external labels) must match the same source.
	// Keep legacy device_no and driver_version in both device_info ignoring clauses
	// so historical TSDB blocks written before label retirement still join cleanly.
	deviceInfoIgnoreLabels := []string{"configured", "mode", "resource", "device_no", "driver_version"}
	verifiedMigInfo := prom.And(
		metricSeries("info", prom.Eq("configured", "true"), prom.Eq("mode", "mig")),
		prom.Cmp(prom.CmpGt, uniqueSeries(metricSeries("compute_slices_capacity")), prom.Scalar(0)),
		prom.Ignoring(deviceInfoIgnoreLabels...),
	)
	configuredInfo := prom.And(
		prom.Or(nonMigInfo, verifiedMigInfo),
		prom.Cmp(prom.CmpEq, prom.Count(allInfo, groupLabels...), prom.Scalar(1)),
		prom.On(groupLabels...),
	)
	computeElig := prom.And(
		prom.Cmp(prom.CmpEq, uniqueSeries(unknownOcc), prom.Scalar(0)),
		configuredInfo,
		prom.Ignoring(deviceInfoIgnoreLabels...),
	)

	observedUsage := prom.Cmp(prom.CmpGte, uniqueSeries(metricSeries("utilization_ratio")), prom.Scalar(0))

	memUsed := metricSeries("memory_used_bytes")
	memPhysical := metricSeries("memory_physical_bytes")

	compAllocNum, compAllocDen := pairedRatio(metricSeries("compute_allocated_ratio"), metricSeries("compute_capacity_ratio"), computeElig, false)
	memAllocNum, memAllocDen := pairedRatio(metricSeries("memory_allocated_bytes"), metricSeries("memory_capacity_bytes"), prom.Expr{}, false)
	memUsedNum, memUsedDen := pairedRatio(memUsed, memPhysical, prom.Expr{}, true)

	return []namedTrendSpec{
		{
			metric:    "compute_allocation_percent",
			unit:      "percent",
			ratioUnit: "shares",
			query:     buildPairedRatioQuery(compAllocNum, compAllocDen),
			paired:    true,
		},
		{
			metric:    "memory_allocation_percent",
			unit:      "percent",
			ratioUnit: "bytes",
			query:     buildPairedRatioQuery(memAllocNum, memAllocDen),
			paired:    true,
		},
		{
			metric:      "compute_utilization_percent",
			unit:        "percent",
			ratioUnit:   "devices",
			query:       buildPairedRatioQuery(prom.Sum(observedUsage), prom.Count(observedUsage)),
			paired:      true,
			averageOnly: true,
		},
		{
			metric:    "memory_utilization_percent",
			unit:      "percent",
			ratioUnit: "bytes",
			query:     buildPairedRatioQuery(memUsedNum, memUsedDen),
			paired:    true,
		},
	}
}

func buildContainerTrendSpecs(namespace, pod, container, podUID string) []namedTrendSpec {
	schema2Group := []string{"node_uid", "provider", "device_id"}
	schema2Matchers := []prom.Matcher{
		prom.Eq("pod_uid", podUID),
		prom.Eq("container_name", container),
		prom.Eq("namespace_name", namespace),
		prom.Eq("pod_name", pod),
	}

	// Verify per-timestamp device-set completeness against the container's
	// historical allocated device set D(t) instead of today's live allocation.
	// Mixed-basis containers (for example MIG plus soft-sliced cards, or a
	// vendor without container compute telemetry) intentionally withhold a
	// single container-wide compute ratio instead of silently dropping cards.
	// By the pigeonhole principle, once count(allocRaw) == allocCount and a
	// paired series satisfies both count(paired) == allocCount and
	// count(max by (key) (paired)) == allocCount, every device in D(t) has
	// exactly one unique matched sample without exponential uniqueBy nesting.
	allocRaw := prom.Cmp(prom.CmpGt, prom.Series("hami_webui_container_allocated_slots", schema2Matchers...), prom.Scalar(0))
	allocCount := prom.Count(prom.Max(allocRaw, schema2Group...))
	uniqueAlloc := prom.Cmp(prom.CmpEq, prom.Count(allocRaw), allocCount)
	requireCompleteBijection := func(base, paired prom.Expr) prom.Expr {
		e := prom.And(base, prom.Cmp(prom.CmpEq, prom.Count(paired), allocCount), prom.On())
		return prom.And(e, prom.Cmp(prom.CmpEq, prom.Count(prom.Max(paired, schema2Group...)), allocCount), prom.On())
	}

	pairedActivity := func(basisMatcher prom.Matcher) prom.Expr {
		matchers := append(slices.Clone(schema2Matchers), basisMatcher)
		raw := prom.Cmp(prom.CmpGte, prom.Series("hami_webui_container_compute_activity_ratio", matchers...), prom.Scalar(0))
		return prom.And(raw, allocRaw, prom.On(schema2Group...))
	}

	meanActivityQuery := func(basisMatcher prom.Matcher) prom.Expr {
		act := pairedActivity(basisMatcher)
		base := prom.And(prom.Mul(prom.Scalar(100), prom.Avg(act)), uniqueAlloc, prom.On())
		return requireCompleteBijection(base, act)
	}

	// MIG containers report per-parent-card mean DCGM profiling activity under
	// basis="mig_instance_dcgm" (isolating legacy silent-zero basis="mig_instance"
	// history). Weight parent cards by allocated MIG slot count so asymmetric
	// multi-card MIG containers average across all allocated instances equally.
	// Filter both multiplication operands to unique series per card before `*` so a
	// transient duplicate timestamp degrades to a gap via uniqueAlloc / bijection
	// instead of failing the entire range query with a many-to-many error.
	migAct := pairedActivity(prom.Eq("basis", "mig_instance_dcgm"))
	uMigAct := uniqueBy(migAct, schema2Group)
	uAlloc := uniqueBy(allocRaw, schema2Group)
	migWeighted := prom.Mul(uMigAct, uAlloc, prom.On(schema2Group...))
	migBase := prom.And(
		prom.Div(
			prom.Mul(prom.Scalar(100), prom.Sum(migWeighted)),
			prom.Cmp(prom.CmpGt, prom.Sum(allocRaw), prom.Scalar(0)),
		),
		uniqueAlloc,
		prom.On(),
	)
	migInstanceActivityQuery := requireCompleteBijection(migBase, migAct)

	// Denominator-weighted quota utilization across complete device set D(t):
	// 100 * sum(activity_ratio) / sum(quota_ratio). Mixed finite + unlimited
	// allocations fail count(pairedQuota) == allocCount and withhold the ratio.
	smAct := pairedActivity(prom.Eq("basis", "board_process_sm"))
	quotaRaw := prom.Cmp(prom.CmpGt, prom.Series("hami_webui_container_compute_quota_ratio", schema2Matchers...), prom.Scalar(0))
	pairedQuota := prom.And(quotaRaw, allocRaw, prom.On(schema2Group...))
	quotaBase := prom.And(
		prom.Div(
			prom.Mul(prom.Scalar(100), prom.Sum(smAct)),
			prom.Cmp(prom.CmpGt, prom.Sum(pairedQuota), prom.Scalar(0)),
		),
		uniqueAlloc,
		prom.On(),
	)
	quotaUtilQuery := requireCompleteBijection(requireCompleteBijection(quotaBase, smAct), pairedQuota)

	// Container memory utilization stays strictly positive-denominator gated per timestamp.
	legacyGroup := []string{"node", "provider", "device_uuid"}
	baseMatchers := []prom.Matcher{
		prom.Eq("namespace_name", namespace),
		prom.Eq("pod_name", pod),
		prom.Eq("container_name", container),
	}
	allocMatchers := append(slices.Clone(baseMatchers), prom.Eq("container_pod_uuid", container+":"+podUID))
	posVgpu := prom.Cmp(prom.CmpGt, prom.Series("hami_container_vgpu_allocated", allocMatchers...), prom.Scalar(0))
	posMemAlloc := prom.Cmp(prom.CmpGt, prom.Series("hami_container_vmemory_allocated", allocMatchers...), prom.Scalar(0))
	allocMem := prom.And(posMemAlloc, posVgpu)
	pairedMemUsed := prom.And(
		prom.Series("hami_container_memory_used", baseMatchers...),
		posVgpu,
		prom.Ignoring("container_pod_uuid"),
	)
	legacyDevices := prom.Max(posVgpu, legacyGroup...)
	legacyDeviceCount := prom.Count(legacyDevices)
	gateLegacyMemory := func(expr prom.Expr) prom.Expr {
		return prom.And(
			prom.And(
				prom.And(
					prom.And(expr, prom.Cmp(prom.CmpEq, prom.Count(posVgpu), legacyDeviceCount), prom.On()),
					prom.Cmp(prom.CmpEq, prom.Count(posMemAlloc), legacyDeviceCount),
					prom.On(),
				),
				prom.Cmp(prom.CmpEq, prom.Count(allocMem), legacyDeviceCount),
				prom.On(),
			),
			prom.Cmp(prom.CmpEq, prom.Count(pairedMemUsed), legacyDeviceCount),
			prom.On(),
		)
	}
	memRatio := prom.Div(
		prom.Mul(prom.Scalar(100), prom.Sum(pairedMemUsed)),
		prom.Cmp(prom.CmpGt, prom.Sum(allocMem), prom.Scalar(0)),
	)
	memQuery := gateLegacyMemory(memRatio)
	memUsedBytesQuery := gateLegacyMemory(prom.Mul(prom.Scalar(1024*1024), prom.Sum(pairedMemUsed)))
	memAllocatedBytesQuery := gateLegacyMemory(prom.Mul(prom.Scalar(1024*1024), prom.Sum(allocMem)))

	return []namedTrendSpec{
		{metric: "compute_quota_utilization_percent", unit: "percent", query: quotaUtilQuery},
		{metric: "compute_board_activity_percent", unit: "percent", query: meanActivityQuery(prom.Eq("basis", "board_process_sm"))},
		{metric: "compute_instance_activity_percent", unit: "percent", query: migInstanceActivityQuery},
		{metric: "compute_utilization_percent", unit: "percent", query: meanActivityQuery(prom.Eq("basis", "virtual_device_busy"))},
		{metric: "memory_utilization_percent", unit: "percent", query: memQuery},
		{metric: "memory_used_bytes", unit: "bytes", query: memUsedBytesQuery},
		{metric: "memory_allocated_bytes", unit: "bytes", query: memAllocatedBytesQuery},
	}
}
