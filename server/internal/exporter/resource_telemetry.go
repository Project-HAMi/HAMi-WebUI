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

	viewv1 "vgpu/api/observability/v1"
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

type queryAtFunc func(context.Context, string, time.Time) (model.Value, error)

func familyQueryClauses(family, filter string) (valueClause, timeClause string) {
	selector := family + filter
	valueClause = fmt.Sprintf("label_replace(%s, %q, %q, %q, %q)", selector, sampleRoleLabel, sampleValuePrefix+family, "", "")
	timeClause = fmt.Sprintf("label_replace(timestamp(%s), %q, %q, %q, %q)", selector, sampleRoleLabel, sampleTimePrefix+family, "", "")
	return valueClause, timeClause
}

func splitFamilyQueries(families []string, filter string, maxBytes int) []string {
	const joiner = " or "
	var (
		exprs []string
		cur   []string
		size  int
	)
	for _, family := range families {
		valClause, tsClause := familyQueryClauses(family, filter)
		pairLen := len(valClause) + len(joiner) + len(tsClause)
		addLen := pairLen
		if len(cur) > 0 {
			addLen += len(joiner)
		}
		if len(cur) > 0 && maxBytes > 0 && size+addLen > maxBytes {
			exprs = append(exprs, strings.Join(cur, joiner))
			cur = nil
			size = 0
			addLen = pairLen
		}
		cur = append(cur, valClause, tsClause)
		size += addLen
	}
	if len(cur) > 0 {
		exprs = append(exprs, strings.Join(cur, joiner))
	}
	return exprs
}

// Apply timestamp directly to each raw selector. An expression such as
// timestamp(label_replace(selector, ...)) reports the query evaluation time.
// Tagging each value and timestamp selector with a unique regular label keeps
// plain `or` disjoint across both Prometheus and VictoriaMetrics (which ignores
// __name__ when matching `or` operands), while splitting by byte length keeps
// every sub-query within backend query-length limits at one shared evaluation time.
func queryFamilies(ctx context.Context, query queryAtFunc, families []string, filter string, at time.Time) (provider.TelemetryRawFamilies, error) {
	exprs := splitFamilyQueries(families, filter, telemetryMaxQueryBytes)
	type pair struct{ values, timestamps model.Vector }
	byName := map[string]*pair{}
	seriesCount := 0
	for _, expr := range exprs {
		value, err := query(ctx, expr, at)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errTelemetryQuery, err)
		}
		rows, ok := value.(model.Vector)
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
		target := provider.TelemetryTarget{Cluster: l["cluster"], Job: l["job"], Instance: l["instance"]}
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

type telemetryBatch struct {
	dialect provider.TelemetryDialect
	groups  []telemetryKeyGroup
}

func telemetryPlan(devices []resourceview.Device, dialects []provider.TelemetryDialect) []telemetryBatch {
	var plan []telemetryBatch
	for _, dialect := range dialects {
		if dialect == nil {
			continue
		}
		providerName := dialect.Name()
		byKey := map[string][]resourceview.Device{}
		for _, d := range devices {
			id := d.Identity
			if d.Kind != "physical" || id.NodeUID == "" || id.Node == "" || id.DeviceID == "" || id.Provider != providerName {
				continue
			}
			key, ok := dialect.BatchKey(d)
			if !ok {
				continue
			}
			byKey[key] = append(byKey[key], d)
		}
		var keys []string
		for key := range byKey {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var groups []telemetryKeyGroup
		for _, key := range keys {
			candidate := append(groups, telemetryKeyGroup{key: key, devices: byKey[key]})
			if len(groups) > 0 && (len(candidate) > telemetryIDsPerQuery || singleFamilyExceedsBudget(dialect, candidate, telemetryMaxQueryBytes)) {
				plan = append(plan, telemetryBatch{dialect: dialect, groups: groups})
				groups = []telemetryKeyGroup{{key: key, devices: byKey[key]}}
				continue
			}
			groups = candidate
		}
		if len(groups) > 0 {
			plan = append(plan, telemetryBatch{dialect: dialect, groups: groups})
		}
	}
	return plan
}

func singleFamilyExceedsBudget(dialect provider.TelemetryDialect, groups []telemetryKeyGroup, maxBytes int) bool {
	if len(groups) <= 1 || maxBytes <= 0 {
		return false
	}
	families, filter, _ := buildBatchSpec(dialect, groups)
	for _, family := range families {
		valClause, tsClause := familyQueryClauses(family, filter)
		if len(valClause)+len(" or ")+len(tsClause) > maxBytes {
			return true
		}
	}
	return false
}

func buildBatchSpec(dialect provider.TelemetryDialect, groups []telemetryKeyGroup) (families []string, filter string, devices []resourceview.Device) {
	ids := make([]string, 0, len(groups))
	for _, g := range groups {
		ids = append(ids, regexp.QuoteMeta(g.key))
		devices = append(devices, g.devices...)
	}
	rawFamilies, rawFilter := dialect.QuerySpec(ids)
	families = slices.Clone(rawFamilies)
	sort.Strings(families)
	return families, "{" + rawFilter + "}", devices
}

func groupDevices(groups []telemetryKeyGroup) []resourceview.Device {
	var devices []resourceview.Device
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
	dialect provider.TelemetryDialect,
	groups []telemetryKeyGroup,
	at time.Time,
	timeout time.Duration,
) (provider.TelemetryRawFamilies, []resourceview.Device, context.Context, error) {
	families, filter, devices := buildBatchSpec(dialect, groups)
	chunkCtx, cancel := context.WithTimeout(parent, timeout)
	raw, err := queryFamilies(chunkCtx, query, families, filter, at)
	cancel()
	return raw, devices, chunkCtx, err
}

const (
	snapshotRetryAttempts      = 12
	allocSnapshotRetryAttempts = 2
	snapshotRetryDelay         = 200 * time.Millisecond
)

func (s *MetricsGenerator) refreshResourceSnapshot(ctx context.Context, query queryAtFunc) error {
	snapshot, err := s.resourceSource.Snapshot(ctx)
	allocRetries := 0
	for range snapshotRetryAttempts {
		if err != nil {
			break
		}
		nodeValid := snapshot.NodeCoverage.GetComplete() && resourceview.ValidateCoverage(snapshot.NodeCoverage) == nil
		transientNode, transientAlloc := transientContinuityScope(snapshot)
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
		if transientNode, _ := transientContinuityScope(snapshot); transientNode {
			err = errors.New("inventory changed during retries")
		} else {
			err = errors.New("node inventory continuity is unverified")
		}
	}
	if err != nil {
		s.observationsMu.Lock()
		s.resourceSnapshot = nil
		s.physicalGroups = nil
		s.observations = nil
		s.deviceExtras = nil
		s.observationsMu.Unlock()
		return err
	}
	// Prometheus stores and evaluates at millisecond precision. Select the same
	// boundary for upstream queries and local freshness checks.
	at := s.clockNow().Truncate(time.Millisecond)
	observations := resourceview.DeviceObservations{}
	previous := s.publishedObservations()
	born := map[types.UID]*time.Time{}
	for _, node := range snapshot.Nodes {
		born[node.UID] = node.CreatedAt
	}
	plan := telemetryPlan(snapshot.Devices, s.activeTelemetryDialects())
	type executedChunk struct {
		dialect provider.TelemetryDialect
		devices []resourceview.Device
		byID    map[string]provider.TelemetryRawFamilies
		err     error
	}
	var (
		executed    []executedChunk
		errs        []error
		circuitErr  error
		instanceSet = map[string]struct{}{}
	)
	chunkTimeout := s.telemetryChunkTimeout()
	recordChunk := func(dialect provider.TelemetryDialect, devices []resourceview.Device, raw provider.TelemetryRawFamilies, batchErr error) {
		if batchErr != nil {
			errs = append(errs, batchErr)
			if errors.Is(batchErr, prom.ErrCircuitOpen) && circuitErr == nil {
				circuitErr = batchErr
			}
			executed = append(executed, executedChunk{dialect: dialect, devices: devices, err: batchErr})
			return
		}
		// Index by the exporter's entity before resolving per-field aliases.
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
		executed = append(executed, executedChunk{dialect: dialect, devices: devices, byID: byID})
	}
	for _, batch := range plan {
		if circuitErr != nil {
			executed = append(executed, executedChunk{dialect: batch.dialect, devices: groupDevices(batch.groups), err: circuitErr})
			continue
		}
		raw, devices, chunkCtx, batchErr := queryChunk(ctx, query, batch.dialect, batch.groups, at, chunkTimeout)
		if reason, split := batchSplitReason(batch.groups, ctx, chunkCtx, batchErr); split {
			s.splitCounts[reason].Add(1)
			for start := 0; start < len(batch.groups); start += telemetryFallbackIDsPerQuery {
				subgroups := batch.groups[start:min(start+telemetryFallbackIDsPerQuery, len(batch.groups))]
				if circuitErr != nil {
					executed = append(executed, executedChunk{dialect: batch.dialect, devices: groupDevices(subgroups), err: circuitErr})
					continue
				}
				subRaw, subDevices, _, subErr := queryChunk(ctx, query, batch.dialect, subgroups, at, chunkTimeout)
				recordChunk(batch.dialect, subDevices, subRaw, subErr)
			}
			continue
		}
		recordChunk(batch.dialect, devices, raw, batchErr)
	}
	instances := make([]string, 0, len(instanceSet))
	for inst := range instanceSet {
		instances = append(instances, inst)
	}
	sort.Strings(instances)
	targets := map[provider.TelemetryTarget]provider.TelemetryTargetEvidence{}
	failedInstances := map[string]error{}
	for _, chunk := range packInstanceChunks(instances, telemetryIDsPerQuery, telemetryMaxQueryBytes) {
		if circuitErr != nil {
			for _, inst := range chunk {
				failedInstances[inst] = circuitErr
			}
			continue
		}
		filter := instanceFilter(chunk)
		upCtx, upCancel := context.WithTimeout(ctx, chunkTimeout)
		up, upErr := queryFamilies(upCtx, query, []string{"up"}, filter, at)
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
	groups := resourceview.GroupPhysicalDevices(snapshot).Groups
	s.observationsMu.Lock()
	s.physicalGroups = groups
	s.resourceSnapshot = &snapshot
	s.observations = observations
	s.deviceExtras = deviceExtras
	s.observationsMu.Unlock()
	return errors.Join(errs...)
}

func instanceFilter(instances []string) string {
	escaped := make([]string, len(instances))
	for i, inst := range instances {
		escaped[i] = regexp.QuoteMeta(inst)
	}
	return fmt.Sprintf("{instance=~%q}", strings.Join(escaped, "|"))
}

func packInstanceChunks(instances []string, maxCount, maxBytes int) [][]string {
	var (
		chunks [][]string
		cur    []string
	)
	for _, inst := range instances {
		candidate := append(cur, inst)
		if len(cur) > 0 {
			valClause, tsClause := familyQueryClauses("up", instanceFilter(candidate))
			if len(candidate) > maxCount || (maxBytes > 0 && len(valClause)+len(" or ")+len(tsClause) > maxBytes) {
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

func transientContinuityScope(snapshot resourceview.Snapshot) (nodeTransient, allocTransient bool) {
	hasTransientSource := func(c *viewv1.Coverage) bool {
		if c == nil || c.GetComplete() {
			return false
		}
		for _, source := range c.GetSources() {
			switch source.GetParams()["continuity"] {
			case "source_changed_during_snapshot",
				"consumer_pending_or_changed",
				"relist_required",
				"relisting",
				"awaiting_watch",
				"dependent_fact_replay_pending":
				return true
			}
		}
		return false
	}
	nodeTransient = hasTransientSource(snapshot.NodeCoverage) || hasTransientSource(snapshot.DeviceCoverage)
	for i := range snapshot.Devices {
		if hasTransientSource(snapshot.Devices[i].AllocationCoverage) {
			allocTransient = true
			break
		}
	}
	return nodeTransient, allocTransient
}
