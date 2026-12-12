package exporter

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"k8s.io/apimachinery/pkg/types"

	"vgpu/internal/data/prom"
	"vgpu/internal/provider"
	"vgpu/internal/resourceview"
)

const (
	sampleRoleLabel   = "hami_webui_sample_role"
	sampleValuePrefix = "hami_webui_sample_value_"
	sampleTimePrefix  = "hami_webui_original_timestamp_"
	// Keep every instant query comfortably below VictoriaMetrics' default 16 KiB
	// -search.maxQueryLen limit so expanded multi-family batches never fail with HTTP 422.
	telemetryMaxQueryBytes = 12_000
)

var (
	errTelemetryQuery       = errors.New("physical telemetry query failed")
	errTelemetrySeriesLimit = errors.New("physical telemetry batch exceeded series limit")
)

type queryAtFunc func(context.Context, prom.Expr, time.Time) (prom.Result, error)

func familyQueryClauses(family string, matchers []prom.Matcher) (valueClause, timeClause prom.Expr) {
	selector := prom.Series(family, matchers...)
	valueClause = prom.LabelReplace(selector, sampleRoleLabel, sampleValuePrefix+family, "", "")
	timeClause = prom.LabelReplace(prom.Timestamp(selector), sampleRoleLabel, sampleTimePrefix+family, "", "")
	return valueClause, timeClause
}

func renderedByteLen(expr prom.Expr, scope prom.Scope) (int, bool) {
	rendered, err := expr.Render(scope)
	if err != nil {
		return 0, false
	}
	return len(rendered), true
}

func splitFamilyQueries(families []string, matchers []prom.Matcher, scope prom.Scope, maxBytes int) []prom.Expr {
	var (
		exprs []prom.Expr
		cur   []prom.Expr
	)
	for _, family := range families {
		valClause, tsClause := familyQueryClauses(family, matchers)
		for _, clause := range []prom.Expr{valClause, tsClause} {
			if len(cur) > 0 && maxBytes > 0 {
				candidate := make([]prom.Expr, 0, len(cur)+1)
				candidate = append(candidate, cur...)
				candidate = append(candidate, clause)
				if size, ok := renderedByteLen(prom.Or(candidate...), scope); ok && size > maxBytes {
					exprs = append(exprs, prom.Or(cur...))
					cur = nil
				}
			}
			cur = append(cur, clause)
		}
	}
	if len(cur) > 0 {
		exprs = append(exprs, prom.Or(cur...))
	}
	return exprs
}

// Apply timestamp directly to each raw selector. An expression such as
// timestamp(label_replace(selector, ...)) reports the query evaluation time.
// Tagging each value and timestamp selector with a unique regular label keeps
// plain `or` disjoint across both Prometheus and VictoriaMetrics (which ignores
// __name__ when matching `or` operands), while splitting by rendered byte length
// (including deployment scope matchers) keeps every sub-query within backend
// query-length limits at one shared evaluation time.
func queryFamilies(ctx context.Context, query queryAtFunc, scope prom.Scope, families []string, matchers []prom.Matcher, at time.Time) (provider.TelemetryRawFamilies, error) {
	exprs := splitFamilyQueries(families, matchers, scope, telemetryMaxQueryBytes)
	type pair struct{ values, timestamps model.Vector }
	byName := map[string]*pair{}
	seriesCount := 0
	for _, expr := range exprs {
		res, err := query(ctx, expr, at)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errTelemetryQuery, err)
		}
		if res.Incomplete() {
			return nil, fmt.Errorf("%w: incomplete upstream Prometheus response", errTelemetryQuery)
		}
		rows, ok := res.Value.(model.Vector)
		if !ok {
			return nil, fmt.Errorf("%w: expected an instant vector", errTelemetryQuery)
		}
		for _, r := range rows {
			if r == nil || r.Histogram != nil {
				return nil, provider.ErrTelemetryInvalid
			}
			role := string(r.Metric[sampleRoleLabel])
			var (
				family string
				isTime bool
			)
			if fam, ok := strings.CutPrefix(role, sampleTimePrefix); ok {
				family, isTime = fam, true
			} else if fam, ok := strings.CutPrefix(role, sampleValuePrefix); ok {
				family = fam
			} else {
				return nil, provider.ErrTelemetryInvalid
			}
			if family == "" {
				return nil, provider.ErrTelemetryInvalid
			}
			row := *r
			row.Metric = r.Metric.Clone()
			delete(row.Metric, sampleRoleLabel)
			p := byName[family]
			if p == nil {
				p = &pair{}
				byName[family] = p
			}
			if isTime {
				delete(row.Metric, model.MetricNameLabel)
				p.timestamps = append(p.timestamps, &row)
			} else {
				seriesCount++
				if seriesCount > telemetryMaxBatchSeries {
					return nil, fmt.Errorf("%w: %w", errTelemetryQuery, errTelemetrySeriesLimit)
				}
				p.values = append(p.values, &row)
			}
		}
	}
	result := provider.TelemetryRawFamilies{}
	for name, p := range byName {
		samples, err := provider.TelemetrySamplesWithTimes(name, p.values, p.timestamps)
		if err != nil {
			return nil, err
		}
		result[name] = samples
	}
	return result, nil
}

func targetEvidence(samples []provider.TelemetrySample, at time.Time) map[provider.TelemetryTarget]provider.TelemetryTargetEvidence {
	result := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{}
	for _, s := range samples {
		l := s.Labels
		target := provider.TelemetryTarget{Job: l["job"], Instance: l["instance"]}
		if target.Job == "" || target.Instance == "" {
			continue
		}
		if _, seen := result[target]; seen {
			result[target] = provider.TelemetryTargetEvidence{Ambiguous: true}
			continue
		}
		evidence := provider.TelemetryTargetEvidence{TargetLabels: l}
		switch {
		case s.SampleAt.IsZero() || s.SampleAt.After(at) || (s.Value != 0 && s.Value != 1):
			evidence.Unavailable = provider.ErrTelemetryInvalid
		case at.Sub(s.SampleAt) > provider.TelemetryMaxSampleAge:
			evidence.Unavailable = provider.ErrTelemetryStale
		case s.Value == 0:
			evidence.Unavailable = provider.ErrTelemetryTargetDown
		}
		result[target] = evidence
	}
	return result
}

// Issue one scoped selection per chunk instead of one request per card or
// workload. A failed chunk cannot make unrelated nodes or vendors disappear.
const (
	telemetryIDsPerQuery         = 64
	telemetryFallbackIDsPerQuery = 16
	telemetryMaxBatchSeries      = 20_000
	telemetryBatchTimeout        = 3 * time.Second
)

type telemetryKeyGroup struct {
	key     string
	devices []resourceview.Device
}

type telemetryQuerySpecFunc func(escapedKeys []string) (families []string, matchers []prom.Matcher)

type telemetryPlanEntry struct {
	dialect     provider.TelemetryDialect
	profDialect provider.InstanceProfilingDialect
	batchKey    func(resourceview.Device) (string, bool)
	querySpec   telemetryQuerySpecFunc
}

type telemetryBatch struct {
	dialect     provider.TelemetryDialect
	profDialect provider.InstanceProfilingDialect
	querySpec   telemetryQuerySpecFunc
	groups      []telemetryKeyGroup
}

type deviceInstanceBindings struct {
	byDevice      map[resourceview.DeviceIdentity][]uint32
	incomplete    map[resourceview.DeviceIdentity]bool
	allIncomplete bool
}

func (b deviceInstanceBindings) forDevice(id resourceview.DeviceIdentity) ([]uint32, bool) {
	if b.allIncomplete || b.incomplete[id] {
		return nil, false
	}
	return b.byDevice[id], true
}

func planTelemetryBatches(devices []resourceview.Device, entries []telemetryPlanEntry, scope prom.Scope) []telemetryBatch {
	var plan []telemetryBatch
	for _, entry := range entries {
		if entry.dialect == nil || entry.batchKey == nil || entry.querySpec == nil {
			continue
		}
		providerName := entry.dialect.Name()
		byKey := map[string][]resourceview.Device{}
		for _, d := range devices {
			id := d.Identity
			if d.Kind != "physical" || id.NodeUID == "" || id.Node == "" || id.DeviceID == "" || id.Provider != providerName {
				continue
			}
			key, ok := entry.batchKey(d)
			if !ok {
				continue
			}
			byKey[key] = append(byKey[key], d)
		}
		keys := make([]string, 0, len(byKey))
		for key := range byKey {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var groups []telemetryKeyGroup
		for _, key := range keys {
			candidate := append(groups, telemetryKeyGroup{key: key, devices: byKey[key]})
			if len(groups) > 0 && (len(candidate) > telemetryIDsPerQuery || singleFamilyExceedsBudget(entry.querySpec, candidate, scope, telemetryMaxQueryBytes)) {
				plan = append(plan, telemetryBatch{
					dialect:     entry.dialect,
					profDialect: entry.profDialect,
					querySpec:   entry.querySpec,
					groups:      groups,
				})
				groups = []telemetryKeyGroup{{key: key, devices: byKey[key]}}
				continue
			}
			groups = candidate
		}
		if len(groups) > 0 {
			plan = append(plan, telemetryBatch{
				dialect:     entry.dialect,
				profDialect: entry.profDialect,
				querySpec:   entry.querySpec,
				groups:      groups,
			})
		}
	}
	return plan
}

func telemetryPlan(devices []resourceview.Device, dialects []provider.TelemetryDialect, scope prom.Scope) []telemetryBatch {
	entries := make([]telemetryPlanEntry, 0, len(dialects))
	for _, dialect := range dialects {
		if dialect == nil {
			continue
		}
		entries = append(entries, telemetryPlanEntry{
			dialect:   dialect,
			batchKey:  dialect.BatchKey,
			querySpec: dialect.QuerySpec,
		})
	}
	return planTelemetryBatches(devices, entries, scope)
}

func instanceProfilingPlan(devices []resourceview.Device, dialects []provider.TelemetryDialect, scope prom.Scope) []telemetryBatch {
	entries := make([]telemetryPlanEntry, 0, len(dialects))
	for _, dialect := range dialects {
		if dialect == nil {
			continue
		}
		profDialect, ok := dialect.(provider.InstanceProfilingDialect)
		if !ok {
			continue
		}
		entries = append(entries, telemetryPlanEntry{
			dialect:     dialect,
			profDialect: profDialect,
			batchKey:    profDialect.InstanceBatchKey,
			querySpec:   profDialect.InstanceQuerySpec,
		})
	}
	return planTelemetryBatches(devices, entries, scope)
}

func singleFamilyExceedsBudget(querySpec telemetryQuerySpecFunc, groups []telemetryKeyGroup, scope prom.Scope, maxBytes int) bool {
	if len(groups) <= 1 || maxBytes <= 0 {
		return false
	}
	families, matchers := buildBatchQuerySpec(querySpec, groups)
	for _, family := range families {
		valClause, tsClause := familyQueryClauses(family, matchers)
		if size, ok := renderedByteLen(prom.Or(valClause, tsClause), scope); ok && size > maxBytes {
			return true
		}
	}
	return false
}

func buildBatchQuerySpec(querySpec telemetryQuerySpecFunc, groups []telemetryKeyGroup) (families []string, matchers []prom.Matcher) {
	ids := make([]string, 0, len(groups))
	for _, g := range groups {
		ids = append(ids, regexp.QuoteMeta(g.key))
	}
	rawFamilies, rawMatchers := querySpec(ids)
	families = slices.Clone(rawFamilies)
	sort.Strings(families)
	return families, rawMatchers
}

func groupDevices(groups []telemetryKeyGroup) []resourceview.Device {
	total := 0
	for _, g := range groups {
		total += len(g.devices)
	}
	devices := make([]resourceview.Device, 0, total)
	for _, g := range groups {
		devices = append(devices, g.devices...)
	}
	return devices
}

func batchSplitReason(groups []telemetryKeyGroup, parentCtx, chunkCtx context.Context, err error) (int, bool) {
	if err == nil || len(groups) <= telemetryFallbackIDsPerQuery || parentCtx.Err() != nil || errors.Is(err, prom.ErrCircuitOpen) {
		return 0, false
	}
	switch {
	case errors.Is(err, prom.ErrResponseTooLarge):
		return splitReasonOverflow, true
	case errors.Is(err, errTelemetrySeriesLimit):
		return splitReasonSeriesLimit, true
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(chunkCtx.Err(), context.DeadlineExceeded):
		return splitReasonTimeout, true
	default:
		return 0, false
	}
}

func queryChunk(
	parent context.Context,
	query queryAtFunc,
	scope prom.Scope,
	querySpec telemetryQuerySpecFunc,
	groups []telemetryKeyGroup,
	at time.Time,
	timeout time.Duration,
) (provider.TelemetryRawFamilies, context.Context, error) {
	families, matchers := buildBatchQuerySpec(querySpec, groups)
	chunkCtx, cancel := context.WithTimeout(parent, timeout)
	raw, err := queryFamilies(chunkCtx, query, scope, families, matchers, at)
	cancel()
	return raw, chunkCtx, err
}

type telemetryChunkOutcome struct {
	dialect     provider.TelemetryDialect
	profDialect provider.InstanceProfilingDialect
	devices     []resourceview.Device
	byID        map[string]provider.TelemetryRawFamilies
	err         error
}

func indexSamplesByDialect(dialect provider.TelemetryDialect, raw provider.TelemetryRawFamilies, instanceSet map[string]struct{}) map[string]provider.TelemetryRawFamilies {
	byID := map[string]provider.TelemetryRawFamilies{}
	for family, rows := range raw {
		for _, sample := range rows {
			if inst := sample.Labels["instance"]; inst != "" {
				instanceSet[inst] = struct{}{}
			}
			key := dialect.SampleKey(sample.Labels)
			if byID[key] == nil {
				byID[key] = provider.TelemetryRawFamilies{}
			}
			byID[key][family] = append(byID[key][family], sample)
		}
	}
	return byID
}

func (s *MetricsGenerator) executeTelemetryBatches(
	ctx context.Context,
	query queryAtFunc,
	scope prom.Scope,
	plan []telemetryBatch,
	at time.Time,
	chunkTimeout time.Duration,
	circuitErr *error,
	errs *[]error,
	instanceSet map[string]struct{},
	onOutcome func(telemetryChunkOutcome),
) {
	record := func(batch telemetryBatch, groups []telemetryKeyGroup, raw provider.TelemetryRawFamilies, batchErr error) {
		devices := groupDevices(groups)
		if batchErr != nil {
			*errs = append(*errs, batchErr)
			if errors.Is(batchErr, prom.ErrCircuitOpen) && *circuitErr == nil {
				*circuitErr = batchErr
			}
			onOutcome(telemetryChunkOutcome{
				dialect:     batch.dialect,
				profDialect: batch.profDialect,
				devices:     devices,
				err:         batchErr,
			})
			return
		}
		onOutcome(telemetryChunkOutcome{
			dialect:     batch.dialect,
			profDialect: batch.profDialect,
			devices:     devices,
			byID:        indexSamplesByDialect(batch.dialect, raw, instanceSet),
		})
	}
	for _, batch := range plan {
		if *circuitErr != nil {
			onOutcome(telemetryChunkOutcome{
				dialect:     batch.dialect,
				profDialect: batch.profDialect,
				devices:     groupDevices(batch.groups),
				err:         *circuitErr,
			})
			continue
		}
		raw, chunkCtx, batchErr := queryChunk(ctx, query, scope, batch.querySpec, batch.groups, at, chunkTimeout)
		if reason, split := batchSplitReason(batch.groups, ctx, chunkCtx, batchErr); split {
			s.splitCounts[reason].Add(1)
			for start := 0; start < len(batch.groups); start += telemetryFallbackIDsPerQuery {
				subgroups := batch.groups[start:min(start+telemetryFallbackIDsPerQuery, len(batch.groups))]
				if *circuitErr != nil {
					onOutcome(telemetryChunkOutcome{
						dialect:     batch.dialect,
						profDialect: batch.profDialect,
						devices:     groupDevices(subgroups),
						err:         *circuitErr,
					})
					continue
				}
				subRaw, _, subErr := queryChunk(ctx, query, scope, batch.querySpec, subgroups, at, chunkTimeout)
				record(batch, subgroups, subRaw, subErr)
			}
			continue
		}
		record(batch, batch.groups, raw, batchErr)
	}
}

const (
	snapshotRetryAttempts      = 12
	allocSnapshotRetryAttempts = 2
	snapshotRetryDelay         = 200 * time.Millisecond
)

func (s *MetricsGenerator) refreshResourceSnapshot(ctx context.Context, query queryAtFunc, scope prom.Scope) error {
	snapshot, err := s.resourceSource.Snapshot(ctx)
	allocRetries := 0
	for range snapshotRetryAttempts {
		if err != nil {
			break
		}
		nodeValid := snapshot.NodeCoverage.GetComplete() && resourceview.ValidateCoverage(snapshot.NodeCoverage) == nil
		transientNode, transientAlloc := resourceview.TransientContinuityScope(snapshot)
		if !nodeValid {
			if !transientNode {
				break
			}
		} else {
			if !transientAlloc || allocRetries >= allocSnapshotRetryAttempts {
				break
			}
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= snapshotRetryDelay*3 {
				break
			}
			allocRetries++
		}
		timer := time.NewTimer(snapshotRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			err = ctx.Err()
		case <-timer.C:
			snapshot, err = s.resourceSource.Snapshot(ctx)
			if err == nil {
				continue
			}
		}
		break
	}
	// Listing a disconnected informer still succeeds against its old cache.
	// The assembly time cannot establish when those nodes were last current.
	// Pod completeness is assessed separately for each card's allocations.
	if err == nil && (!snapshot.NodeCoverage.GetComplete() || resourceview.ValidateCoverage(snapshot.NodeCoverage) != nil) {
		if transientNode, _ := resourceview.TransientContinuityScope(snapshot); transientNode {
			err = errors.New("inventory changed during retries")
		} else {
			err = errors.New("node inventory continuity is unverified")
		}
	}
	if err != nil {
		s.observationsMu.Lock()
		s.resourceSnapshot = nil
		s.observations = nil
		s.lastDeviceTargets = nil
		s.deviceExtras = nil
		s.instanceProfiling = nil
		s.observationsMu.Unlock()
		return err
	}
	// Prometheus stores and evaluates at millisecond precision. Select the same
	// boundary for upstream queries and local freshness checks.
	at := s.clockNow().Truncate(time.Millisecond)
	observations := resourceview.DeviceObservations{}
	previous := s.publishedObservations()
	previousTargets := s.publishedDeviceTargets()
	born := map[types.UID]*time.Time{}
	for _, node := range snapshot.Nodes {
		born[node.UID] = node.CreatedAt
	}
	dialects := s.activeTelemetryDialects()
	plan := telemetryPlan(snapshot.Devices, dialects, scope)
	profPlan := instanceProfilingPlan(snapshot.Devices, dialects, scope)
	var boundInfo deviceInstanceBindings
	if len(profPlan) > 0 {
		boundInfo = s.boundInstanceBindings(ctx, snapshot.Devices)
	}
	type executedProfDevice struct {
		profDialect provider.InstanceProfilingDialect
		samples     provider.TelemetryRawFamilies
		err         error
	}
	var (
		executed     []telemetryChunkOutcome
		executedProf = map[resourceview.DeviceIdentity]executedProfDevice{}
		errs         []error
		circuitErr   error
		instanceSet  = map[string]struct{}{}
	)
	chunkTimeout := s.telemetryChunkTimeout()
	s.executeTelemetryBatches(ctx, query, scope, plan, at, chunkTimeout, &circuitErr, &errs, instanceSet, func(outcome telemetryChunkOutcome) {
		executed = append(executed, outcome)
	})
	s.executeTelemetryBatches(ctx, query, scope, profPlan, at, chunkTimeout, &circuitErr, &errs, instanceSet, func(outcome telemetryChunkOutcome) {
		if outcome.err != nil {
			for _, device := range outcome.devices {
				executedProf[device.Identity] = executedProfDevice{profDialect: outcome.profDialect, err: outcome.err}
			}
			return
		}
		for _, device := range outcome.devices {
			key := outcome.dialect.DeviceKey(device)
			executedProf[device.Identity] = executedProfDevice{profDialect: outcome.profDialect, samples: outcome.byID[key]}
		}
	})
	for _, chunk := range executed {
		if chunk.err != nil {
			continue
		}
		for _, device := range chunk.devices {
			if prevTarget, ok := previousTargets[device.Identity]; ok && prevTarget.Instance != "" {
				instanceSet[prevTarget.Instance] = struct{}{}
			}
		}
	}
	instances := make([]string, 0, len(instanceSet))
	for inst := range instanceSet {
		instances = append(instances, inst)
	}
	sort.Strings(instances)
	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{}
	failedInstances := map[string]error{}
	for _, chunk := range packInstanceChunks(instances, scope, telemetryIDsPerQuery, telemetryMaxQueryBytes) {
		if circuitErr != nil {
			for _, inst := range chunk {
				failedInstances[inst] = circuitErr
			}
			continue
		}
		matchers := instanceMatchers(chunk)
		upCtx, upCancel := context.WithTimeout(ctx, chunkTimeout)
		up, upErr := queryFamilies(upCtx, query, scope, []string{"up"}, matchers, at)
		upCancel()
		if upErr != nil {
			errs = append(errs, upErr)
			if errors.Is(upErr, prom.ErrCircuitOpen) {
				circuitErr = upErr
			}
			for _, inst := range chunk {
				failedInstances[inst] = upErr
			}
			continue
		}
		for target, evidence := range targetEvidence(up["up"], at) {
			targets[target] = evidence
		}
	}
	deviceExtras := map[resourceview.DeviceIdentity]deviceTelemetryExtras{}
	nextTargets := map[resourceview.DeviceIdentity]provider.TelemetryTarget{}
	nextInstanceProfiling := map[resourceview.DeviceIdentity]provider.DeviceInstanceProfiling{}
	for _, chunk := range executed {
		source := chunk.dialect.SourceName()
		memoryScale := chunk.dialect.MemoryScale()
		for _, device := range chunk.devices {
			id := device.Identity
			key := chunk.dialect.DeviceKey(device)
			var (
				r       provider.PhysicalReadings
				failErr error
			)
			if chunk.err != nil {
				failErr = chunk.err
				r = provider.FailedPhysicalReadings(chunk.err)
			} else if instErr := sampleInstanceError(chunk.byID[key], failedInstances); instErr != nil {
				failErr = instErr
				r = provider.FailedPhysicalReadings(instErr)
			} else {
				r = chunk.dialect.ReadDevice(device, chunk.byID[key], at, born[id.NodeUID], targets)
			}
			if profExec, hasProf := executedProf[id]; hasProf && profExec.err == nil && sampleInstanceError(profExec.samples, failedInstances) == nil {
				boundIDs, boundComplete := boundInfo.forDevice(id)
				prof := profExec.profDialect.ReadInstanceProfiling(device, profExec.samples, at, born[id.NodeUID], targets, boundIDs, boundComplete)
				if len(prof.Instances) > 0 || len(prof.AmbiguousInstances) > 0 {
					nextInstanceProfiling[id] = prof
				}
				if chunk.err == nil && failErr == nil && r.Util.Err != nil {
					if prof.DeviceUtil.Err == nil {
						r.Util = prof.DeviceUtil
					} else if errors.Is(r.Util.Err, provider.ErrTelemetryMissing) && !errors.Is(prof.DeviceUtil.Err, provider.ErrTelemetryMissing) {
						r.Util = prof.DeviceUtil
					}
				}
			}
			if src, ok := verifiedReadingsTarget(r); ok {
				nextTargets[id] = src
			} else if prevTarget, hadPrev := previousTargets[id]; hadPrev {
				if chunk.err != nil {
					nextTargets[id] = prevTarget
				} else if instErr, failed := failedInstances[prevTarget.Instance]; failed {
					if len(chunk.byID[key]) == 0 {
						failErr = instErr
						r = provider.FailedPhysicalReadings(instErr)
					}
					nextTargets[id] = prevTarget
				} else if ev, ok := targets[prevTarget]; ok && !ev.Ambiguous &&
					(errors.Is(ev.Unavailable, provider.ErrTelemetryTargetDown) || errors.Is(ev.Unavailable, provider.ErrTelemetryStale)) &&
					targetMatchesNode(ev.TargetLabels, id.Node) {
					nextTargets[id] = prevTarget
					if len(chunk.byID[key]) == 0 {
						applyTargetUnavailable(&r, ev.Unavailable)
					}
				}
			}
			old := previous[id]
			obs := resourceview.DeviceObservation{
				UtilizationRatio:    observationQuantity(r.Util, .01, "ratio", source, old.UtilizationRatio, at),
				MemoryUsedBytes:     observationQuantity(r.Used, memoryScale, "bytes", source, old.MemoryUsedBytes, at),
				MemoryPhysicalBytes: observationQuantity(r.Total, memoryScale, "bytes", source, old.MemoryPhysicalBytes, at),
			}
			if r.Temperature.Provided() {
				obs.TemperatureCelsius = observationQuantity(r.Temperature, 1, "celsius", source, old.TemperatureCelsius, at)
			} else if failErr != nil && old.TemperatureCelsius.State != nil {
				obs.TemperatureCelsius = observationQuantity(provider.TelemetryReading{Err: failErr}, 1, "celsius", source, old.TemperatureCelsius, at)
			}
			if r.Power.Provided() {
				obs.PowerWatts = observationQuantity(r.Power, 1, "watts", source, old.PowerWatts, at)
			} else if failErr != nil && old.PowerWatts.State != nil {
				obs.PowerWatts = observationQuantity(provider.TelemetryReading{Err: failErr}, 1, "watts", source, old.PowerWatts, at)
			}
			if r.Health.Provided() {
				obs.Healthy, obs.HealthState = observationHealth(r.Health, source, old.Healthy, old.HealthState, at)
			} else if failErr != nil && old.HealthState != nil {
				obs.Healthy, obs.HealthState = observationHealth(provider.TelemetryReading{Err: failErr}, source, old.Healthy, old.HealthState, at)
			}
			if r.ObservedModel != "" && !r.ObservedMetaAt.IsZero() {
				obs.ObservedModel, obs.ModelState = observationText(r.ObservedModel, source, r.ObservedMetaAt)
			} else if failErr != nil && old.ModelState != nil {
				obs.ObservedModel, obs.ModelState = staleObservationText(old.ObservedModel, old.ModelState, failErr, source, at)
			}
			if r.ObservedUUID != "" && !r.ObservedMetaAt.IsZero() {
				obs.ObservedUUID, obs.UUIDState = observationText(r.ObservedUUID, source, r.ObservedMetaAt)
			} else if failErr != nil && old.UUIDState != nil {
				obs.ObservedUUID, obs.UUIDState = staleObservationText(old.ObservedUUID, old.UUIDState, failErr, source, at)
			}
			observations[id] = obs
			extras := deviceTelemetryExtras{
				memoryTemp:    scalarReading(r.MemoryTemperature),
				fanSpeedP:     scalarReading(r.FanSpeedPercent),
				lastErrorCode: scalarReading(r.LastErrorCode),
				driverVersion: r.DriverVersion,
				deviceNo:      r.DeviceNo,
			}
			if extras.memoryTemp.known || extras.fanSpeedP.known || extras.lastErrorCode.known || extras.driverVersion != "" || extras.deviceNo != "" {
				deviceExtras[id] = extras
			}
		}
	}
	s.observationsMu.Lock()
	s.resourceSnapshot = &snapshot
	s.observations = observations
	s.lastDeviceTargets = nextTargets
	s.deviceExtras = deviceExtras
	s.instanceProfiling = nextInstanceProfiling
	s.observationsMu.Unlock()
	return errors.Join(errs...)
}

func verifiedReadingsTarget(r provider.PhysicalReadings) (provider.TelemetryTarget, bool) {
	var (
		found  bool
		target provider.TelemetryTarget
	)
	for _, reading := range []provider.TelemetryReading{
		r.Util, r.Used, r.Total, r.Temperature, r.MemoryTemperature,
		r.Power, r.FanSpeedPercent, r.LastErrorCode, r.Health,
	} {
		if reading.Err != nil || reading.Selection.SampleAt.IsZero() {
			continue
		}
		src := reading.Selection.Source
		if src.Job == "" || src.Instance == "" {
			continue
		}
		if found && src != target {
			return provider.TelemetryTarget{}, false
		}
		target = src
		found = true
	}
	return target, found
}

func targetMatchesNode(targetLabels map[string]string, node string) bool {
	for _, key := range []string{"Hostname", "hostname", "node"} {
		if value := targetLabels[key]; value != "" && value != node {
			return false
		}
	}
	return true
}

func applyTargetUnavailable(r *provider.PhysicalReadings, err error) {
	for _, reading := range []*provider.TelemetryReading{&r.Util, &r.Used, &r.Total} {
		if errors.Is(reading.Err, provider.ErrTelemetryMissing) {
			reading.Err = err
		}
	}
	for _, reading := range []*provider.TelemetryReading{&r.Temperature, &r.Power, &r.Health} {
		if reading.Provided() && errors.Is(reading.Err, provider.ErrTelemetryMissing) {
			reading.Err = err
		}
	}
}

func (s *MetricsGenerator) boundInstanceBindings(context.Context, []resourceview.Device) deviceInstanceBindings {
	return deviceInstanceBindings{}
}

func instanceMatchers(instances []string) []prom.Matcher {
	escaped := make([]string, len(instances))
	for i, inst := range instances {
		escaped[i] = regexp.QuoteMeta(inst)
	}
	return []prom.Matcher{prom.Re("instance", strings.Join(escaped, "|"))}
}

func packInstanceChunks(instances []string, scope prom.Scope, maxCount, maxBytes int) [][]string {
	var (
		chunks [][]string
		cur    []string
	)
	for _, inst := range instances {
		candidate := append(cur, inst)
		if len(cur) > 0 {
			valClause, tsClause := familyQueryClauses("up", instanceMatchers(candidate))
			size, ok := renderedByteLen(prom.Or(valClause, tsClause), scope)
			if len(candidate) > maxCount || (maxBytes > 0 && ok && size > maxBytes) {
				chunks = append(chunks, cur)
				cur = []string{inst}
				continue
			}
		}
		cur = candidate
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

func sampleInstanceError(samples provider.TelemetryRawFamilies, failedInstances map[string]error) error {
	if len(failedInstances) == 0 {
		return nil
	}
	for _, rows := range samples {
		for _, sample := range rows {
			if err, failed := failedInstances[sample.Labels["instance"]]; failed {
				return err
			}
		}
	}
	return nil
}
