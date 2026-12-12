package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/proto"

	obsv1 "vgpu/api/observability/v1"
	"vgpu/internal/data/prom"
	"vgpu/internal/resourceview"
)

type fakeRangeQuerier struct {
	scope prom.Scope
	fn    func(context.Context, string, promv1.Range) (model.Value, error)
}

func (f fakeRangeQuerier) Range(ctx context.Context, expr prom.Expr, r promv1.Range) (prom.Result, error) {
	query, err := expr.Render(f.scope)
	if err != nil {
		return prom.Result{}, err
	}
	v, err := f.fn(ctx, query, r)
	return prom.Result{Value: v}, err
}

func TestHistoricalReaderValidationAndCanonicalParams(t *testing.T) {
	now := time.Unix(1760000400, 0).UTC()
	reader := NewHistoricalObservationReaderWithQuerier(fakeRangeQuerier{
		fn: func(context.Context, string, promv1.Range) (model.Value, error) {
			return model.Matrix{}, nil
		},
	})
	reader.now = func() time.Time { return now }

	invalid := []*obsv1.TrendsRequest{
		nil,
		{Scope: ""},
		{Scope: "unknown"},
		{Scope: "cluster", Node: "n1"},
		{Scope: "cluster", NodeUid: "u1"},
		{Scope: "node"},
		{Scope: "node", Node: "n1"},
		{Scope: "node", Node: "n1", NodeUid: "u1", DeviceId: "d1"},
		{Scope: "device"},
		{Scope: "device", DeviceId: "d1", Node: "n1"},
		{Scope: "container", Namespace: "ns", Pod: "p", Container: "c"},
		{Scope: "container", Namespace: "ns", Pod: "p", Container: "c", PodUid: "u1", Node: "n1"},
		{Scope: "container", Namespace: "ns", Pod: "p", Container: "c", PodUid: "u1", NodeUid: "n1"},
		{Scope: "cluster", Start: "not-a-time"},
		{Scope: "cluster", End: "not-a-time"},
		{Scope: "cluster", Start: "2026-01-02T00:00:00Z", End: "2026-01-01T00:00:00Z"},
		{Scope: "cluster", Start: "2026-01-01T00:00:00Z", End: "2026-02-02T00:00:00Z"},
		{Scope: "cluster", Start: "2026-01-01T12:05:00Z", End: "2026-01-01T12:10:00Z", Step: "1h"},
		{Scope: "cluster", Step: "15s"},
		{Scope: "cluster", Step: "7h"},
		{Scope: "cluster", Step: "4500ms"},
		{Scope: "cluster", Start: "2026-01-01T00:00:00Z", End: "2026-01-01T06:00:00Z", Step: "30s"},
	}
	for i, req := range invalid {
		if _, err := reader.Trends(context.Background(), req); !errors.Is(err, ErrInvalidTrendsQuery) {
			t.Fatalf("case %d (%+v): err = %v, want ErrInvalidTrendsQuery", i, req, err)
		}
	}

	reply, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{Scope: "cluster"})
	if err != nil {
		t.Fatalf("default cluster trends failed: %v", err)
	}
	if reply.StepSeconds != 60 {
		t.Fatalf("StepSeconds = %d, want 60", reply.StepSeconds)
	}
	if len(reply.Series) != 4 {
		t.Fatalf("cluster series count = %d, want 4", len(reply.Series))
	}

	singleAligned, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope: "cluster",
		Start: "2026-01-01T12:05:00Z",
		End:   "2026-01-01T13:05:00Z",
		Step:  "1h",
	})
	if err != nil {
		t.Fatalf("single aligned boundary query failed: %v", err)
	}
	wantPoint := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	if !singleAligned.Start.AsTime().Equal(wantPoint) || !singleAligned.End.AsTime().Equal(wantPoint) {
		t.Fatalf("aligned bounds = [%v, %v], want [%v, %v]", singleAligned.Start.AsTime(), singleAligned.End.AsTime(), wantPoint, wantPoint)
	}
	if len(singleAligned.Series[0].Points) != 1 {
		t.Fatalf("single aligned points = %d, want 1", len(singleAligned.Series[0].Points))
	}

	reader.now = func() time.Time { return time.Date(2026, 1, 1, 12, 10, 17, 0, time.UTC) }
	unalignedDefault, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{Scope: "cluster"})
	if err != nil {
		t.Fatalf("unaligned default window failed: %v", err)
	}
	wantStart := time.Date(2026, 1, 1, 11, 11, 0, 0, time.UTC)
	wantEnd := time.Date(2026, 1, 1, 12, 10, 0, 0, time.UTC)
	if !unalignedDefault.Start.AsTime().Equal(wantStart) || !unalignedDefault.End.AsTime().Equal(wantEnd) {
		t.Fatalf("unaligned default bounds = [%v, %v], want [%v, %v]", unalignedDefault.Start.AsTime(), unalignedDefault.End.AsTime(), wantStart, wantEnd)
	}

	thirtyDayReply, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope: "cluster",
		Start: "2026-01-01T00:00:00Z",
		End:   "2026-01-31T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("30d cluster trends failed: %v", err)
	}
	if thirtyDayReply.StepSeconds != int64((6*time.Hour)/time.Second) {
		t.Fatalf("30d StepSeconds = %d, want %d", thirtyDayReply.StepSeconds, int64((6*time.Hour)/time.Second))
	}
}

func TestHistoricalReaderBuildsSafeNamedPromQLQueries(t *testing.T) {
	now := time.Unix(1760000000, 0).UTC()
	var seenQueries []string
	reader := NewHistoricalObservationReaderWithQuerier(fakeRangeQuerier{
		fn: func(_ context.Context, query string, _ promv1.Range) (model.Value, error) {
			seenQueries = append(seenQueries, query)
			return model.Matrix{}, nil
		},
	})
	reader.now = func() time.Time { return now }

	if _, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope:   "node",
		Node:    `worker-1",or="inject`,
		NodeUid: "node-uid-1",
	}); err != nil {
		t.Fatalf("node trends failed: %v", err)
	}
	for _, q := range seenQueries {
		if !strings.Contains(q, "hami_webui_device_") || !strings.Contains(q, `node="worker-1\",or=\"inject",node_uid="node-uid-1"`) {
			t.Fatalf("unsafe or unexpected physical node query: %s", q)
		}
	}

	seenQueries = nil
	opaqueID, err := resourceview.DeviceID("hami-nvidia", "worker-1", "dev-1")
	if err != nil {
		t.Fatalf("DeviceID() error = %v", err)
	}
	if _, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope:    "device",
		DeviceId: opaqueID,
		NodeUid:  "node-uid-2",
	}); err != nil {
		t.Fatalf("device trends with node_uid failed: %v", err)
	}
	if len(seenQueries) != 10 {
		t.Fatalf("device queries = %d, want 10: %v", len(seenQueries), seenQueries)
	}
	for _, q := range seenQueries[:8] {
		if !strings.Contains(q, fmt.Sprintf(`device_id=%q,node_uid="node-uid-2"`, opaqueID)) {
			t.Fatalf("device query missing optional node_uid filter: %s", q)
		}
	}
	wantTemp := fmt.Sprintf(
		`(avg((hami_webui_device_temperature_celsius{device_kind="physical",device_id=%q,node_uid="node-uid-2"}) and on (provider, node_uid, device_id) ((count by (provider, node_uid, device_id) (hami_webui_device_temperature_celsius{device_kind="physical",device_id=%q,node_uid="node-uid-2"})) == (1)))) or (avg((hami_device_temperature{node="worker-1",provider="hami-nvidia",device_uuid="dev-1"}) and on () ((count(hami_device_temperature{node="worker-1",provider="hami-nvidia",device_uuid="dev-1"})) == (1))))`,
		opaqueID, opaqueID,
	)
	wantPower := fmt.Sprintf(
		`(avg((hami_webui_device_power_watts{device_kind="physical",device_id=%q,node_uid="node-uid-2"}) and on (provider, node_uid, device_id) ((count by (provider, node_uid, device_id) (hami_webui_device_power_watts{device_kind="physical",device_id=%q,node_uid="node-uid-2"})) == (1)))) or (avg((hami_device_power{node="worker-1",provider="hami-nvidia",device_uuid="dev-1"}) and on () ((count(hami_device_power{node="worker-1",provider="hami-nvidia",device_uuid="dev-1"})) == (1))))`,
		opaqueID, opaqueID,
	)
	if seenQueries[8] != wantTemp || seenQueries[9] != wantPower {
		t.Fatalf("device sensor queries = %v", seenQueries[8:])
	}

	assertSchema2SlotQueries := func(label, reqID, canonicalID, nodeUID, leakedRawID string) {
		t.Helper()
		seenQueries = nil
		if _, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
			Scope:    "device",
			DeviceId: reqID,
			NodeUid:  nodeUID,
		}); err != nil {
			t.Fatalf("%s device trends failed: %v", label, err)
		}
		wantTemp := fmt.Sprintf(
			`avg((hami_webui_device_temperature_celsius{device_kind="physical",device_id=%q,node_uid=%q}) and on (provider, node_uid, device_id) ((count by (provider, node_uid, device_id) (hami_webui_device_temperature_celsius{device_kind="physical",device_id=%q,node_uid=%q})) == (1)))`,
			canonicalID, nodeUID, canonicalID, nodeUID,
		)
		wantPower := fmt.Sprintf(
			`avg((hami_webui_device_power_watts{device_kind="physical",device_id=%q,node_uid=%q}) and on (provider, node_uid, device_id) ((count by (provider, node_uid, device_id) (hami_webui_device_power_watts{device_kind="physical",device_id=%q,node_uid=%q})) == (1)))`,
			canonicalID, nodeUID, canonicalID, nodeUID,
		)
		if len(seenQueries) != 10 || seenQueries[8] != wantTemp || seenQueries[9] != wantPower {
			t.Fatalf("%s sensor queries must stay node_uid-scoped on schema-2 metrics without legacy bleed: %v", label, seenQueries)
		}
		for i, q := range seenQueries {
			if !strings.Contains(q, fmt.Sprintf(`device_id=%q`, canonicalID)) || !strings.Contains(q, fmt.Sprintf(`node_uid=%q`, nodeUID)) {
				t.Fatalf("%s query[%d] missing canonical device_id or node_uid: %s", label, i, q)
			}
			if leakedRawID != "" && strings.Contains(q, fmt.Sprintf(`device_id=%q`, leakedRawID)) {
				t.Fatalf("%s query[%d] leaked unencoded slot ID: %s", label, i, q)
			}
		}
	}

	mluID, err := resourceview.DeviceID("MLU", "mlu-node", "mlu-node-cambricon-mlu-0")
	if err != nil {
		t.Fatalf("DeviceID(MLU) error = %v", err)
	}
	assertSchema2SlotQueries("MLU", mluID, mluID, "mlu-uid-2", "")

	nativeMetaXID, err := resourceview.DeviceID("Metax", "mx-node", "mx-node-metax-0")
	if err != nil {
		t.Fatalf("DeviceID(native MetaX) error = %v", err)
	}
	assertSchema2SlotQueries("native MetaX", nativeMetaXID, nativeMetaXID, "mx-uid-2", "")

	// Raw (unencoded) native MetaX and MLU slot IDs must normalize once before
	// building both physical and sensor queries, sharing cache entries with
	// pre-encoded IDs and preserving node_uid scoping on every query.
	seenQueries = nil
	if _, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope:    "device",
		DeviceId: "mx-node-metax-0",
		NodeUid:  "mx-uid-2",
	}); err != nil {
		t.Fatalf("raw native MetaX device trends failed: %v", err)
	}
	if len(seenQueries) != 0 {
		t.Fatalf("raw native MetaX slot ID should hit the same cache entry as canonical ID, got %d queries", len(seenQueries))
	}
	assertSchema2SlotQueries("raw native MetaX", "mx-node-metax-0", nativeMetaXID, "mx-uid-3", "mx-node-metax-0")
	assertSchema2SlotQueries("raw MLU", "mlu-node-cambricon-mlu-0", mluID, "mlu-uid-3", "mlu-node-cambricon-mlu-0")

	// Non-canonical leading-zero slot suffixes must not be normalized into card 0.
	seenQueries = nil
	if _, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope:    "device",
		DeviceId: "mx-node-metax-00",
		NodeUid:  "mx-uid-3",
	}); err != nil {
		t.Fatalf("leading-zero slot-like device trends failed: %v", err)
	}
	if len(seenQueries) != 10 || !strings.Contains(seenQueries[0], `device_id="mx-node-metax-00"`) || strings.Contains(seenQueries[0], nativeMetaXID) {
		t.Fatalf("leading-zero slot-like ID must stay on raw path, got: %v", seenQueries)
	}
	if !strings.Contains(seenQueries[8], `device_uuid="mx-node-metax-00"`) {
		t.Fatalf("leading-zero slot-like sensor query = %s", seenQueries[8])
	}

	seenQueries = nil
	sgpuMetaXID, err := resourceview.DeviceID("Metax", "mx-node", "GPU-MX-HW-0")
	if err != nil {
		t.Fatalf("DeviceID(sGPU MetaX) error = %v", err)
	}
	if _, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope:    "device",
		DeviceId: sgpuMetaXID,
		NodeUid:  "mx-uid-2",
	}); err != nil {
		t.Fatalf("sGPU MetaX device trends failed: %v", err)
	}
	if len(seenQueries) != 10 || !strings.Contains(seenQueries[8], "or (avg((hami_device_temperature{") || !strings.Contains(seenQueries[9], "or (avg((hami_device_power{") {
		t.Fatalf("sGPU MetaX hardware UUID should preserve legacy sensor fallback: %v", seenQueries[8:])
	}

	seenQueries = nil
	if _, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope:    "device",
		DeviceId: "dev-1",
	}); err != nil {
		t.Fatalf("plain device trends failed: %v", err)
	}
	wantPlainTemp := `avg((hami_device_temperature{device_uuid="dev-1"}) and on () ((count(hami_device_temperature{device_uuid="dev-1"})) == (1)))`
	wantPlainPower := `avg((hami_device_power{device_uuid="dev-1"}) and on () ((count(hami_device_power{device_uuid="dev-1"})) == (1)))`
	if len(seenQueries) != 10 ||
		seenQueries[8] != wantPlainTemp ||
		seenQueries[9] != wantPlainPower {
		t.Fatalf("plain device sensor queries = %v", seenQueries)
	}

	seenQueries = nil
	hcuID, err := resourceview.DeviceID("HCU", "worker-1", "HCU-serial-01")
	if err != nil {
		t.Fatalf("DeviceID(HCU) error = %v", err)
	}
	if _, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope:    "device",
		DeviceId: hcuID,
	}); err != nil {
		t.Fatalf("HCU device trends failed: %v", err)
	}
	wantHCUTemp := fmt.Sprintf(
		`(avg((hami_webui_device_temperature_celsius{device_kind="physical",device_id=%q}) and on (provider, node_uid, device_id) ((count by (provider, node_uid, device_id) (hami_webui_device_temperature_celsius{device_kind="physical",device_id=%q})) == (1)))) or (avg((hami_device_temperature{node="worker-1",provider="HCU",device_uuid="serial-01"}) and on () ((count(hami_device_temperature{node="worker-1",provider="HCU",device_uuid="serial-01"})) == (1))))`,
		hcuID, hcuID,
	)
	wantHCUPower := fmt.Sprintf(
		`(avg((hami_webui_device_power_watts{device_kind="physical",device_id=%q}) and on (provider, node_uid, device_id) ((count by (provider, node_uid, device_id) (hami_webui_device_power_watts{device_kind="physical",device_id=%q})) == (1)))) or (avg((hami_device_power{node="worker-1",provider="HCU",device_uuid="serial-01"}) and on () ((count(hami_device_power{node="worker-1",provider="HCU",device_uuid="serial-01"})) == (1))))`,
		hcuID, hcuID,
	)
	if len(seenQueries) != 10 ||
		seenQueries[8] != wantHCUTemp ||
		seenQueries[9] != wantHCUPower {
		t.Fatalf("HCU device sensor queries = %v", seenQueries)
	}

	seenQueries = nil
	if _, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope: "cluster",
	}); err != nil {
		t.Fatalf("cluster trends failed: %v", err)
	}
	if len(seenQueries) != 8 || !strings.HasPrefix(seenQueries[4], "sum(") || !strings.HasPrefix(seenQueries[5], "count(") || strings.Contains(seenQueries[4], "sum_over_time") {
		t.Fatalf("cluster compute_utilization_percent must evaluate paired sum/count at outer step: %v", seenQueries)
	}
	if !strings.Contains(seenQueries[0], `mode!="mig"`) || !strings.Contains(seenQueries[1], `mode!="mig"`) {
		t.Fatalf("cluster compute_allocation_percent must exclude MIG devices: %v", seenQueries[:2])
	}
	for i, q := range seenQueries {
		if strings.Contains(q, "min by") {
			t.Fatalf("cluster query[%d] still uses min==max instead of producer uniqueness: %s", i, q)
		}
		if !strings.Contains(q, "count by (provider, node_uid, device_id)") || !strings.Contains(q, "on (provider, node_uid, device_id)") {
			t.Fatalf("cluster query[%d] missing (provider, node_uid, device_id) uniqueness guard: %s", i, q)
		}
	}

	seenQueries = nil
	containerReply, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope:     "container",
		Namespace: "ml",
		Pod:       "trainer-0",
		Container: "worker",
		PodUid:    "pod-uid-1",
	})
	if err != nil {
		t.Fatalf("container trends failed: %v", err)
	}
	if len(seenQueries) != 7 || len(containerReply.GetSeries()) != 7 {
		t.Fatalf("container queries/series = (%d, %d), want (7, 7)", len(seenQueries), len(containerReply.GetSeries()))
	}
	if containerReply.GetSeries()[5].GetMetric() != "memory_used_bytes" || containerReply.GetSeries()[5].GetUnit() != "bytes" ||
		containerReply.GetSeries()[6].GetMetric() != "memory_allocated_bytes" || containerReply.GetSeries()[6].GetUnit() != "bytes" {
		t.Fatalf("unexpected container memory byte series metadata: %+v %+v", containerReply.GetSeries()[5], containerReply.GetSeries()[6])
	}
	for i, q := range seenQueries {
		if strings.Contains(q, "hami_webui_device_") {
			t.Fatalf("container scope must not query physical metrics: %s", q)
		}
		if strings.Contains(q, "clamp_min") {
			t.Fatalf("container query must not clamp zero memory denominator to 1: %s", q)
		}
		if i < 4 {
			if !strings.Contains(q, `pod_uid="pod-uid-1"`) || !strings.Contains(q, `hami_webui_container_allocated_slots`) {
				t.Fatalf("schema-2 container query[%d] missing pod_uid or allocated_slots pairing: %s", i, q)
			}
			if !strings.Contains(q, `container_name="worker"`) || !strings.Contains(q, `namespace_name="ml"`) || !strings.Contains(q, `pod_name="trainer-0"`) {
				t.Fatalf("schema-2 container query[%d] must use collision-free *_name workload labels: %s", i, q)
			}
			if strings.Contains(q, "exclusive_board") {
				t.Fatalf("schema-2 container query[%d] must not reference dead exclusive_board basis: %s", i, q)
			}
			if !strings.Contains(q, "on (node_uid, provider, device_id)") {
				t.Fatalf("schema-2 container query[%d] missing 1-to-1 per-device pairing: %s", i, q)
			}
		} else {
			if !strings.Contains(q, `container_pod_uuid="worker:pod-uid-1"`) || !strings.Contains(q, "and ignoring (container_pod_uuid)") {
				t.Fatalf("container memory query[%d] missing canonical container_pod_uuid pairing: %s", i, q)
			}
			if !strings.Contains(q, "(hami_container_vmemory_allocated{") || !strings.Contains(q, ") > (0)") {
				t.Fatalf("container memory query[%d] missing positive denominator gate: %s", i, q)
			}
		}
	}
	if !strings.Contains(seenQueries[5], "1048576") || !strings.Contains(seenQueries[6], "1048576") {
		t.Fatalf("container memory byte queries must scale MiB to bytes: used=%s alloc=%s", seenQueries[4], seenQueries[5])
	}
	if !strings.Contains(seenQueries[0], "sum(") || !strings.Contains(seenQueries[0], "hami_webui_container_compute_quota_ratio") {
		t.Fatalf("quota utilization query must be denominator-weighted sum(activity)/sum(quota): %s", seenQueries[0])
	}
	if strings.Contains(seenQueries[0], "hami_container_core_util") {
		t.Fatalf("quota utilization query must not fall back to legacy hami_container_core_util: %s", seenQueries[0])
	}
}

func TestHistoricalReaderAlignsGridAndPreservesMissingAndConflictStates(t *testing.T) {
	start := time.Unix(1760000100, 0).UTC() // multiple of 60s? Wait: 1760000100 % 60 = 0
	end := start.Add(2 * time.Minute)
	reader := NewHistoricalObservationReaderWithQuerier(fakeRangeQuerier{
		fn: func(_ context.Context, query string, _ promv1.Range) (model.Value, error) {
			switch {
			case strings.Contains(query, "compute_allocated_ratio") &&
				strings.Index(query, "compute_allocated_ratio") < strings.Index(query, "compute_capacity_ratio"):
				return model.Matrix{
					&model.SampleStream{
						Values: []model.SamplePair{
							{Timestamp: model.Time(start.UnixMilli()), Value: 2},
							{Timestamp: model.Time(start.Add(time.Minute).UnixMilli()), Value: model.SampleValue(math.NaN())},
							{Timestamp: model.Time(end.UnixMilli()), Value: 6},
						},
					},
				}, nil
			case strings.Contains(query, "compute_capacity_ratio"):
				return model.Matrix{
					&model.SampleStream{
						Values: []model.SamplePair{
							{Timestamp: model.Time(start.UnixMilli()), Value: 8},
							{Timestamp: model.Time(start.Add(time.Minute).UnixMilli()), Value: 8},
							{Timestamp: model.Time(end.UnixMilli()), Value: 8},
						},
					},
				}, nil
			case strings.Contains(query, "memory_allocated_bytes"):
				return model.Matrix{&model.SampleStream{}, &model.SampleStream{}}, nil
			case strings.HasPrefix(query, "sum(") && strings.Contains(query, "utilization_ratio"):
				return model.Matrix{
					&model.SampleStream{
						Values: []model.SamplePair{
							{Timestamp: model.Time(start.UnixMilli()), Value: 2.4},
						},
					},
				}, nil
			case strings.HasPrefix(query, "count(") && strings.Contains(query, "utilization_ratio"):
				return model.Matrix{
					&model.SampleStream{
						Values: []model.SamplePair{
							{Timestamp: model.Time(start.UnixMilli()), Value: 8},
						},
					},
				}, nil
			default:
				return model.Matrix{}, nil
			}
		},
	})

	reply, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
		Scope:    "device",
		DeviceId: "dev-opaque-1",
		Start:    start.Format(time.RFC3339),
		End:      end.Format(time.RFC3339),
		Step:     "60s",
	})
	if err != nil {
		t.Fatalf("Trends failed: %v", err)
	}
	computeAlloc := reply.Series[0]
	if computeAlloc.GetRatioUnit() != "shares" {
		t.Fatalf("compute_allocation ratio_unit = %q, want shares", computeAlloc.GetRatioUnit())
	}
	if computeAlloc.State.GetState() != resourceview.Known || !computeAlloc.State.GetObservedAt().AsTime().Equal(end) {
		t.Fatalf("compute_allocation state = %+v, want known at %v", computeAlloc.State, end)
	}
	if len(computeAlloc.Points) != 3 {
		t.Fatalf("points len = %d, want 3", len(computeAlloc.Points))
	}
	if computeAlloc.Points[0].Value == nil || *computeAlloc.Points[0].Value != 25 ||
		computeAlloc.Points[0].GetNumerator() != 2 || computeAlloc.Points[0].GetDenominator() != 8 {
		t.Fatalf("point[0] = %+v, want 25 (2/8)", computeAlloc.Points[0])
	}
	if computeAlloc.Points[1].Value != nil || computeAlloc.Points[1].Numerator != nil || computeAlloc.Points[1].Denominator != nil {
		t.Fatalf("NaN/gap point[1] = %+v, want nil (never coerced to 0)", computeAlloc.Points[1])
	}
	if computeAlloc.Points[2].Value == nil || *computeAlloc.Points[2].Value != 75 ||
		computeAlloc.Points[2].GetNumerator() != 6 || computeAlloc.Points[2].GetDenominator() != 8 {
		t.Fatalf("point[2] = %+v, want 75 (6/8)", computeAlloc.Points[2])
	}

	memAlloc := reply.Series[1]
	if memAlloc.State.GetState() != resourceview.Conflict || memAlloc.State.GetReason() != "ambiguous_series" {
		t.Fatalf("ambiguous matrix state = %+v, want conflict", memAlloc.State)
	}
	computeUtil := reply.Series[2]
	if computeUtil.GetRatioUnit() != "devices" || computeUtil.State.GetState() != resourceview.Known {
		t.Fatalf("computeUtil = %+v, want known/devices", computeUtil)
	}
	if math.Abs(computeUtil.Points[0].GetValue()-30) > 1e-9 || computeUtil.Points[0].Numerator != nil || computeUtil.Points[0].GetDenominator() != 8 {
		t.Fatalf("computeUtil point[0] = %+v, want value=30 numerator=nil denominator=8", computeUtil.Points[0])
	}
	memUtil := reply.Series[3]
	if memUtil.State.GetState() != resourceview.Unknown || memUtil.State.GetReason() != "no_data" {
		t.Fatalf("empty matrix state = %+v, want unknown/no_data", memUtil.State)
	}
}

func TestHistoricalReaderSingleflightCancellationTTLCacheAndCircuitShortCircuit(t *testing.T) {
	now := time.Unix(1760000100, 0).UTC()
	var clockMu sync.Mutex
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var failErr error

	reader := NewHistoricalObservationReaderWithQuerier(fakeRangeQuerier{
		fn: func(ctx context.Context, query string, _ promv1.Range) (model.Value, error) {
			if failErr != nil {
				calls.Add(1)
				return nil, failErr
			}
			if calls.Add(1) == 1 && strings.Contains(query, "compute_allocated_ratio") {
				started <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			val := model.SampleValue(40)
			if isPairedDenominatorQuery(query) {
				val = 100
			}
			return model.Matrix{&model.SampleStream{
				Values: []model.SamplePair{{Timestamp: model.Time(now.UnixMilli()), Value: val}},
			}}, nil
		},
	})
	reader.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	reader.cacheTTL = 15 * time.Second
	reader.maxCacheEntries = 2

	req := &obsv1.TrendsRequest{
		Scope: "cluster",
		Start: now.Add(-time.Minute).Format(time.RFC3339),
		End:   now.Format(time.RFC3339),
		Step:  "60s",
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := reader.Trends(canceledCtx, req)
		errCh <- err
	}()
	<-started

	// Second concurrent caller shares singleflight; canceling caller 1 must not poison caller 2.
	okCh := make(chan *obsv1.TrendsReply, 1)
	go func() {
		reply, err := reader.Trends(context.Background(), req)
		if err != nil {
			t.Errorf("caller 2 failed: %v", err)
			return
		}
		okCh <- reply
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller err = %v, want Canceled", err)
	}
	close(release)
	reply := <-okCh
	if calls.Load() != 8 {
		t.Fatalf("singleflight upstream calls = %d, want 8 (numerator+denominator per metric, shared)", calls.Load())
	}

	// Mutating returned reply must not corrupt cached copy.
	reply.Series[0].Points[1].Value = nil
	cached, err := reader.Trends(context.Background(), req)
	if err != nil {
		t.Fatalf("cache hit failed: %v", err)
	}
	if calls.Load() != 8 {
		t.Fatalf("cache miss after hit: calls = %d, want 8", calls.Load())
	}
	if cached.Series[0].Points[1].Value == nil || *cached.Series[0].Points[1].Value != 40 {
		t.Fatalf("cache copy mutated by caller: %+v", cached.Series[0].Points[1])
	}

	// Bound max entries (2): add 2 more distinct keys and verify oldest gets evicted.
	for _, node := range []string{"node-a", "node-b"} {
		if _, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
			Scope: "node", Node: node, NodeUid: "uid-" + node, Start: req.Start, End: req.End, Step: req.Step,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(reader.cache) != 2 || slices.Contains(reader.cacheOrder, parsedCacheKey(t, req, now)) {
		t.Fatalf("LRU/FIFO cache eviction failed: len=%d order=%v", len(reader.cache), reader.cacheOrder)
	}

	// Circuit open error short-circuits remaining queries and is never cached.
	calls.Store(0)
	failErr = fmt.Errorf("query Prometheus: %w", prom.ErrCircuitOpen)
	degraded, err := reader.Trends(context.Background(), req)
	if err != nil {
		t.Fatalf("circuit open should degrade per series cleanly, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls after ErrCircuitOpen = %d, want 1", calls.Load())
	}
	for _, s := range degraded.Series {
		if s.State.GetState() != resourceview.Unknown || s.State.GetReason() != "circuit_open" {
			t.Fatalf("series %s state = %+v, want circuit_open", s.Metric, s.State)
		}
	}

	// Because circuit-open reply was not cached, recovering succeeds on immediate retry.
	failErr = nil
	recovered, err := reader.Trends(context.Background(), req)
	if err != nil {
		t.Fatalf("retry after failed query failed: %v", err)
	}
	if recovered.Series[0].State.GetState() != resourceview.Known {
		t.Fatalf("failed reply was wrongly cached: %+v", recovered.Series[0].State)
	}
}

func TestHistoricalReaderCancelsUpstreamWhenAllWaitersCancelAndBoundsConcurrency(t *testing.T) {
	now := time.Unix(1760000100, 0).UTC()
	var inFlight, maxInFlight atomic.Int32
	firstStarted := make(chan struct{}, 4)
	firstCanceled := make(chan struct{}, 4)
	unblockAll := make(chan struct{})

	reader := NewHistoricalObservationReaderWithQuerier(fakeRangeQuerier{
		fn: func(ctx context.Context, query string, _ promv1.Range) (model.Value, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			if strings.Contains(query, `node="node-1"`) {
				select {
				case firstStarted <- struct{}{}:
				default:
				}
				select {
				case <-ctx.Done():
					select {
					case firstCanceled <- struct{}{}:
					default:
					}
					return nil, ctx.Err()
				case <-unblockAll:
				}
			} else if strings.Contains(query, `node="node-2"`) {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-unblockAll:
				}
			}
			return model.Matrix{&model.SampleStream{
				Values: []model.SamplePair{{Timestamp: model.Time(now.UnixMilli()), Value: 10}},
			}}, nil
		},
	})
	reader.now = func() time.Time { return now }

	reqFor := func(node string) *obsv1.TrendsRequest {
		return &obsv1.TrendsRequest{
			Scope: "node", Node: node, NodeUid: "uid-" + node,
			Start: now.Add(-time.Minute).Format(time.RFC3339),
			End:   now.Format(time.RFC3339),
			Step:  "60s",
		}
	}

	// Sole waiter cancellation cancels upstream context immediately.
	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, err := reader.Trends(ctx1, reqFor("node-1"))
		errCh1 <- err
	}()
	<-firstStarted
	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled sole waiter err = %v, want Canceled", err)
	}
	select {
	case <-firstCanceled:
	case <-time.After(time.Second):
		t.Fatal("upstream QueryRange context was not canceled when sole waiter canceled")
	}

	// 3 distinct slow requests share the 2-slot historical semaphore; canceling one frees a slot.
	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	errChA := make(chan error, 1)
	errChB := make(chan error, 1)
	doneC := make(chan error, 1)
	go func() {
		_, err := reader.Trends(ctxA, reqFor("node-1"))
		errChA <- err
	}()
	go func() {
		_, err := reader.Trends(ctxB, reqFor("node-2"))
		errChB <- err
	}()
	<-firstStarted
	go func() {
		_, err := reader.Trends(context.Background(), reqFor("node-3"))
		doneC <- err
	}()

	time.Sleep(30 * time.Millisecond)
	cancelA()
	if err := <-errChA; !errors.Is(err, context.Canceled) {
		t.Fatalf("reqA err = %v, want Canceled", err)
	}
	if err := <-doneC; err != nil {
		t.Fatalf("reqC failed after reqA freed concurrency slot: %v", err)
	}
	cancelB()
	<-errChB
	close(unblockAll)

	if maxInFlight.Load() > defaultMaxConcurrentFetches {
		t.Fatalf("maxInFlight = %d, want <= %d", maxInFlight.Load(), defaultMaxConcurrentFetches)
	}
}

func TestHistoricalReaderCanceledFlightDoesNotPopulateCacheForReplacement(t *testing.T) {
	baseNow := time.Unix(1760000100, 0).UTC()
	var calls atomic.Int32
	var pauseNextNow atomic.Bool
	pausedBeforePublish := make(chan struct{})
	releasePublish := make(chan struct{})
	flight2Started := make(chan struct{})
	releaseFlight2 := make(chan struct{})

	reader := NewHistoricalObservationReaderWithQuerier(fakeRangeQuerier{
		fn: func(_ context.Context, _ string, _ promv1.Range) (model.Value, error) {
			n := calls.Add(1)
			if n <= 8 {
				if n == 8 {
					pauseNextNow.Store(true)
				}
				val := model.SampleValue(10)
				if n%2 == 0 {
					val = 100
				}
				return model.Matrix{&model.SampleStream{
					Values: []model.SamplePair{{Timestamp: model.Time(baseNow.UnixMilli()), Value: val}},
				}}, nil
			}
			if n == 9 {
				close(flight2Started)
				<-releaseFlight2
			}
			val := model.SampleValue(99)
			if n%2 == 0 {
				val = 100
			}
			return model.Matrix{&model.SampleStream{
				Values: []model.SamplePair{{Timestamp: model.Time(baseNow.UnixMilli()), Value: val}},
			}}, nil
		},
	})
	reader.now = func() time.Time {
		if pauseNextNow.CompareAndSwap(true, false) {
			close(pausedBeforePublish)
			<-releasePublish
		}
		return baseNow
	}

	req := &obsv1.TrendsRequest{
		Scope: "cluster",
		Start: baseNow.Add(-time.Minute).Format(time.RFC3339),
		End:   baseNow.Format(time.RFC3339),
		Step:  "60s",
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, err := reader.Trends(ctx1, req)
		errCh1 <- err
	}()

	<-pausedBeforePublish
	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter err = %v, want Canceled", err)
	}

	reply2Ch := make(chan *obsv1.TrendsReply, 1)
	go func() {
		reply, err := reader.Trends(context.Background(), req)
		if err != nil {
			t.Errorf("replacement flight failed: %v", err)
			return
		}
		reply2Ch <- reply
	}()
	<-flight2Started

	close(releasePublish)
	time.Sleep(20 * time.Millisecond)
	reader.cacheMu.Lock()
	cachedCount := len(reader.cache)
	reader.cacheMu.Unlock()
	if cachedCount != 0 {
		t.Fatalf("stale canceled flight populated cache before replacement finished: count=%d", cachedCount)
	}

	close(releaseFlight2)
	reply2 := <-reply2Ch
	if got := reply2.Series[0].Points[1].GetValue(); got != 99 {
		t.Fatalf("replacement value = %v, want 99", got)
	}
	cached, err := reader.Trends(context.Background(), req)
	if err != nil {
		t.Fatalf("cache hit failed: %v", err)
	}
	if got := cached.Series[0].Points[1].GetValue(); got != 99 {
		t.Fatalf("cached value = %v, want 99", got)
	}
}

func parsedCacheKey(t *testing.T, req *obsv1.TrendsRequest, now time.Time) string {
	t.Helper()
	parsed, err := parseTrendsQuery(req, now)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.cacheKey()
}

func writeMatrixJSON(w http.ResponseWriter, ts float64, val string, extra map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	payload := map[string]any{
		"status": "success",
		"data": map[string]any{
			"resultType": "matrix",
			"result": []any{
				map[string]any{
					"metric": map[string]string{},
					"values": [][]any{{ts, val}},
				},
			},
		},
	}
	for k, v := range extra {
		payload[k] = v
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func TestHistoricalTrendsTenantHeaderRotationAndPinning(t *testing.T) {
	dir := t.TempDir()
	tenantFile := filepath.Join(dir, "tenant")
	if err := os.WriteFile(tenantFile, []byte("tenant-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseNow := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	ts := float64(baseNow.Unix())

	var (
		mu          sync.Mutex
		seenTenants []string
		rotateOnce  atomic.Bool
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenant := r.Header.Get("X-Scope-OrgID")
		mu.Lock()
		seenTenants = append(seenTenants, tenant)
		mu.Unlock()
		if rotateOnce.CompareAndSwap(true, false) {
			_ = os.WriteFile(tenantFile, []byte("tenant-b\n"), 0o600)
		}
		var val string
		switch tenant {
		case "tenant-a":
			val = "13"
		case "tenant-b":
			val = "89"
		default:
			http.Error(w, "unknown tenant", http.StatusForbidden)
			return
		}
		if isPairedDenominatorQuery(r.FormValue("query")) {
			val = "100"
		}
		writeMatrixJSON(w, ts, val, nil)
	}))
	t.Cleanup(server.Close)

	client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{
		Headers: map[string]string{"X-Scope-OrgID": tenantFile},
	}, log.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	reader := NewHistoricalObservationReader(client)
	reader.now = func() time.Time { return baseNow }

	req := &obsv1.TrendsRequest{
		Scope: "cluster",
		Start: baseNow.Add(-time.Minute).Format(time.RFC3339),
		End:   baseNow.Format(time.RFC3339),
		Step:  "60s",
	}

	// Corrupt header file: Trends must issue 0 upstream queries and degrade to prom_unavailable.
	if err := os.WriteFile(tenantFile, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unavailable, err := reader.Trends(context.Background(), req)
	if err != nil {
		t.Fatalf("Trends during pin failure returned error: %v", err)
	}
	mu.Lock()
	hitsDuringFailure := len(seenTenants)
	mu.Unlock()
	if hitsDuringFailure != 0 {
		t.Fatalf("upstream received %d requests while header pin failed, want 0", hitsDuringFailure)
	}
	for _, s := range unavailable.Series {
		if s.State.GetState() != resourceview.Unknown || s.State.GetReason() != "prom_unavailable" {
			t.Fatalf("series %s state = %+v, want unknown/prom_unavailable", s.Metric, s.State)
		}
	}

	// Between-request rotation within the cache TTL must not reuse stale tenant-a cache.
	if err := os.WriteFile(tenantFile, []byte("tenant-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	replyA, err := reader.Trends(context.Background(), req)
	if err != nil {
		t.Fatalf("tenant-a Trends() failed: %v", err)
	}
	if got := replyA.Series[0].Points[1].GetValue(); got != 13 {
		t.Fatalf("tenant-a value = %v, want 13", got)
	}
	if err := os.WriteFile(tenantFile, []byte("tenant-b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	replyB, err := reader.Trends(context.Background(), req)
	if err != nil {
		t.Fatalf("tenant-b Trends() failed: %v", err)
	}
	if got := replyB.Series[0].Points[1].GetValue(); got != 89 {
		t.Fatalf("tenant-b value = %v, want 89 (stale tenant-a cache reused)", got)
	}

	// Mid-flight rotation during a multi-query cluster call must keep all sub-queries
	// pinned to tenant-a, and the following call must pick up tenant-b without reusing cache.
	if err := os.WriteFile(tenantFile, []byte("tenant-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	midReader := NewHistoricalObservationReader(client)
	midReader.now = func() time.Time { return baseNow }
	mu.Lock()
	seenTenants = nil
	mu.Unlock()
	rotateOnce.Store(true)

	pinnedA, err := midReader.Trends(context.Background(), req)
	if err != nil {
		t.Fatalf("mid-flight Trends() failed: %v", err)
	}
	for i, s := range pinnedA.Series {
		if got := s.Points[1].GetValue(); got != 13 {
			t.Fatalf("series[%d] mixed tenant value = %v, want 13 across all sub-queries", i, got)
		}
	}
	mu.Lock()
	gotTenants := slices.Clone(seenTenants)
	mu.Unlock()
	if len(gotTenants) != 8 || !slices.Equal(gotTenants, []string{"tenant-a", "tenant-a", "tenant-a", "tenant-a", "tenant-a", "tenant-a", "tenant-a", "tenant-a"}) {
		t.Fatalf("first Trends() sent mixed tenants across sub-queries: %v", gotTenants)
	}

	nextB, err := midReader.Trends(context.Background(), req)
	if err != nil {
		t.Fatalf("post-rotation Trends() failed: %v", err)
	}
	for i, s := range nextB.Series {
		if got := s.Points[1].GetValue(); got != 89 {
			t.Fatalf("post-rotation series[%d] = %v, want 89", i, got)
		}
	}
	mu.Lock()
	afterTenants := slices.Clone(seenTenants[len(gotTenants):])
	mu.Unlock()
	if len(afterTenants) != 8 || !slices.Equal(afterTenants, []string{"tenant-b", "tenant-b", "tenant-b", "tenant-b", "tenant-b", "tenant-b", "tenant-b", "tenant-b"}) {
		t.Fatalf("post-rotation Trends() tenants = %v, want 8 tenant-b queries", afterTenants)
	}
}

func TestHistoricalTrendsRejectsPartialResponsesWithoutCaching(t *testing.T) {
	baseNow := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	ts := float64(baseNow.Unix())
	req := &obsv1.TrendsRequest{
		Scope: "cluster",
		Start: baseNow.Add(-time.Minute).Format(time.RFC3339),
		End:   baseNow.Format(time.RFC3339),
		Step:  "60s",
	}

	for _, tc := range []struct {
		name         string
		partialExtra map[string]any
		cleanExtra   map[string]any
		cleanVal     string
		wantVal      float64
	}{
		{
			name:         "warnings",
			partialExtra: map[string]any{"warnings": []string{"partial response: store timeout"}},
			cleanVal:     "50",
			wantVal:      50,
		},
		{
			name:         "isPartial",
			partialExtra: map[string]any{"isPartial": true},
			cleanExtra:   map[string]any{"isPartial": false},
			cleanVal:     "42",
			wantVal:      42,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var partial atomic.Bool
			partial.Store(true)
			var hits atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if partial.Load() {
					writeMatrixJSON(w, ts, "20", tc.partialExtra)
					return
				}
				val := tc.cleanVal
				if isPairedDenominatorQuery(r.FormValue("query")) {
					val = "100"
				}
				writeMatrixJSON(w, ts, val, tc.cleanExtra)
			}))
			t.Cleanup(server.Close)

			client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{}, log.NewStdLogger(io.Discard))
			if err != nil {
				t.Fatal(err)
			}
			reader := NewHistoricalObservationReader(client)
			reader.now = func() time.Time { return baseNow }

			partialReply, err := reader.Trends(context.Background(), req)
			if err != nil {
				t.Fatalf("partial Trends() failed: %v", err)
			}
			for _, s := range partialReply.Series {
				if s.State.GetState() != resourceview.Unknown || s.State.GetReason() != "partial_response" {
					t.Fatalf("partial series %s state = %+v, want unknown/partial_response", s.Metric, s.State)
				}
			}

			partial.Store(false)
			hitsBefore := hits.Load()
			recovered, err := reader.Trends(context.Background(), req)
			if err != nil {
				t.Fatalf("recovered Trends() failed: %v", err)
			}
			if hits.Load() <= hitsBefore {
				t.Fatal("partial response was cached instead of re-querying upstream")
			}
			if recovered.Series[0].State.GetState() != resourceview.Known || recovered.Series[0].Points[1].GetValue() != tc.wantVal {
				t.Fatalf("recovered series = state:%v val:%v, want known %v", recovered.Series[0].State, recovered.Series[0].Points[1].GetValue(), tc.wantVal)
			}
		})
	}
}

type cancelOnPinQuerier struct {
	fakeRangeQuerier
	cancel context.CancelFunc
}

func (q *cancelOnPinQuerier) PinHeaders(ctx context.Context) (context.Context, string, error) {
	if q.cancel != nil {
		q.cancel()
	}
	return ctx, "fp-same", nil
}

func TestTrendsHonorsContextCancellationAfterPinHeaders(t *testing.T) {
	baseNow := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	req := &obsv1.TrendsRequest{
		Scope: "cluster",
		Start: baseNow.Add(-10 * time.Minute).Format(time.RFC3339),
		End:   baseNow.Format(time.RFC3339),
		Step:  "60s",
	}
	q := &cancelOnPinQuerier{
		fakeRangeQuerier: fakeRangeQuerier{
			fn: func(_ context.Context, _ string, _ promv1.Range) (model.Value, error) {
				return model.Matrix{}, nil
			},
		},
	}
	reader := NewHistoricalObservationReaderWithQuerier(q)
	reader.now = func() time.Time { return baseNow }

	// Populate the cache with an active context first.
	if _, err := reader.Trends(context.Background(), req); err != nil {
		t.Fatalf("warm Trends() failed: %v", err)
	}

	// Cancel during PinHeaders: must return context.Canceled instead of serving cached reply.
	ctx, cancel := context.WithCancel(context.Background())
	q.cancel = cancel
	if reply, err := reader.Trends(ctx, req); !errors.Is(err, context.Canceled) || reply != nil {
		t.Fatalf("Trends(canceled in PinHeaders) = (%v, %v), want (nil, context.Canceled)", reply, err)
	}
}

func isPairedDenominatorQuery(q string) bool {
	return strings.HasPrefix(q, "sum((((hami_webui_device_compute_capacity_ratio") ||
		strings.HasPrefix(q, "sum((((hami_webui_device_memory_capacity_bytes") ||
		strings.HasPrefix(q, "sum((((hami_webui_device_memory_physical_bytes") ||
		strings.HasPrefix(q, "count(")
}

func TestHistoricalTrendsPairedMatrixBehavior(t *testing.T) {
	start := time.Unix(1760000100, 0).UTC()
	end := start.Add(time.Minute)
	grid := []time.Time{start, end}
	step := time.Minute
	sample := func(ts time.Time, v float64) model.Matrix {
		return model.Matrix{&model.SampleStream{Values: []model.SamplePair{{Timestamp: model.Time(ts.UnixMilli()), Value: model.SampleValue(v)}}}}
	}

	t.Run("failed numerator skips denominator while empty numerator still checks denominator ambiguity", func(t *testing.T) {
		var queries int
		reader := NewHistoricalObservationReaderWithQuerier(fakeRangeQuerier{
			fn: func(_ context.Context, q string, _ promv1.Range) (model.Value, error) {
				queries++
				switch {
				case strings.Contains(q, "compute_allocated_ratio"):
					return nil, errors.New("backend timeout")
				case strings.Contains(q, "memory_allocated_bytes") && !isPairedDenominatorQuery(q):
					return model.Matrix{}, nil
				case strings.Contains(q, "memory_capacity_bytes") && isPairedDenominatorQuery(q):
					return model.Matrix{&model.SampleStream{}, &model.SampleStream{}}, nil
				default:
					return model.Matrix{}, nil
				}
			},
		})
		reply, err := reader.Trends(context.Background(), &obsv1.TrendsRequest{
			Scope: "cluster",
			Start: start.Format(time.RFC3339),
			End:   end.Format(time.RFC3339),
			Step:  "60s",
		})
		if err != nil {
			t.Fatalf("Trends() error = %v", err)
		}
		// 1 (failed compute num, denom skipped) + 2 (empty mem num + ambiguous denom) + 2 + 2 = 7
		if queries != 7 {
			t.Fatalf("Range calls = %d, want 7 (failed numerator must skip denominator)", queries)
		}
		if reply.Series[0].State.GetReason() != "query_failed" {
			t.Fatalf("series[0] reason = %q, want query_failed", reply.Series[0].State.GetReason())
		}
		if reply.Series[1].State.GetState() != resourceview.Conflict || reply.Series[1].State.GetReason() != "ambiguous_series" {
			t.Fatalf("series[1] state = %+v, want conflict/ambiguous_series over no_data", reply.Series[1].State)
		}
	})

	for _, tc := range []struct {
		name       string
		spec       namedTrendSpec
		num, den   model.Matrix
		wantState  string
		wantVal    *float64
		wantNumNil bool
		wantDenom  *float64
	}{
		{
			name:      "overcommit ratio preserves percentage above 100",
			spec:      namedTrendSpec{metric: "compute_allocation_percent", unit: "percent", ratioUnit: "shares"},
			num:       sample(end, 12),
			den:       sample(end, 8),
			wantState: resourceview.Known,
			wantVal:   proto.Float64(150),
			wantDenom: proto.Float64(8),
		},
		{
			name:       "averageOnly omits numerator and keeps reporting device denominator",
			spec:       namedTrendSpec{metric: "compute_utilization_percent", unit: "percent", ratioUnit: "devices", averageOnly: true},
			num:        sample(end, 1.5),
			den:        sample(end, 3),
			wantState:  resourceview.Known,
			wantVal:    proto.Float64(50),
			wantNumNil: true,
			wantDenom:  proto.Float64(3),
		},
		{
			name:      "zero denominator yields no_data instead of Inf or zero",
			spec:      namedTrendSpec{metric: "memory_allocation_percent", unit: "percent", ratioUnit: "bytes"},
			num:       sample(end, 1024),
			den:       sample(end, 0),
			wantState: resourceview.Unknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := buildPairedMatrixSeries(tc.spec, "cluster", tc.num, tc.den, grid, start, end, step)
			if got.State.GetState() != tc.wantState {
				t.Fatalf("state = %q, want %q", got.State.GetState(), tc.wantState)
			}
			if tc.wantVal != nil {
				pt := got.Points[1]
				if pt.Value == nil || math.Abs(*pt.Value-*tc.wantVal) > 1e-9 {
					t.Fatalf("value = %v, want %v", pt.Value, *tc.wantVal)
				}
				if tc.wantNumNil && pt.Numerator != nil {
					t.Fatalf("averageOnly numerator = %v, want nil", *pt.Numerator)
				}
				if tc.wantDenom != nil && (pt.Denominator == nil || *pt.Denominator != *tc.wantDenom) {
					t.Fatalf("denominator = %v, want %v", pt.Denominator, *tc.wantDenom)
				}
			}
		})
	}
}

func TestHistoricalTrendsCacheCloneOutsideLockIsolatesConcurrentMutatorsAndEvictions(t *testing.T) {
	now := time.Unix(1760000100, 0).UTC()
	reader := NewHistoricalObservationReaderWithQuerier(fakeRangeQuerier{
		fn: func(_ context.Context, q string, _ promv1.Range) (model.Value, error) {
			val := model.SampleValue(40)
			if isPairedDenominatorQuery(q) {
				val = 100
			}
			return model.Matrix{&model.SampleStream{
				Values: []model.SamplePair{{Timestamp: model.Time(now.UnixMilli()), Value: val}},
			}}, nil
		},
	})
	reader.now = func() time.Time { return now }
	reader.maxCacheEntries = 2

	req := &obsv1.TrendsRequest{
		Scope: "cluster",
		Start: now.Add(-time.Minute).Format(time.RFC3339),
		End:   now.Format(time.RFC3339),
		Step:  "60s",
	}
	if _, err := reader.Trends(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				reply, err := reader.Trends(context.Background(), req)
				if err != nil {
					t.Errorf("concurrent hit failed: %v", err)
					return
				}
				if got := reply.Series[0].Points[1].GetValue(); got != 40 {
					t.Errorf("concurrent hit value = %v, want 40", got)
					return
				}
				// Mutate returned copy aggressively to verify isolation under -race.
				reply.Series[0].Points[1].Value = proto.Float64(float64(id*100 + j))
				if j%5 == 0 {
					_, _ = reader.Trends(context.Background(), &obsv1.TrendsRequest{
						Scope: "node", Node: fmt.Sprintf("evict-%d-%d", id, j), NodeUid: fmt.Sprintf("uid-%d-%d", id, j),
						Start: req.Start, End: req.End, Step: req.Step,
					})
				}
			}
		}(i)
	}
	wg.Wait()
}
