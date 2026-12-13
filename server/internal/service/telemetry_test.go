package service

import (
	"context"
	"strings"
	"testing"

	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	obsv1 "vgpu/api/observability/v1"
	"vgpu/internal/biz"
	"vgpu/internal/data/prom"
	"vgpu/internal/telemetry"
)

type telemetryTestPodRepo struct {
	containerTestPodRepo
}

func (r *telemetryTestPodRepo) FindOne(_ context.Context, podUID, name string) (*biz.Container, error) {
	for _, item := range r.containers {
		if item.PodUID == podUID && item.Name == name {
			return item, nil
		}
	}
	return nil, nil
}

type telemetryTestQuerier struct {
	queries []string
}

func (q *telemetryTestQuerier) Range(_ context.Context, expr prom.Expr, _ promv1.Range) (prom.Result, error) {
	rendered, err := expr.Render(prom.Scope{})
	if err != nil {
		return prom.Result{}, err
	}
	q.queries = append(q.queries, rendered)
	return prom.Result{Value: model.Matrix{}}, nil
}

func TestTelemetryServiceGetTrendsValidatesHistoricalDeviceSetPerTimestamp(t *testing.T) {
	querier := &telemetryTestQuerier{}
	svc := &TelemetryService{
		reader: telemetry.NewHistoricalObservationReaderWithQuerier(querier),
	}

	reply, err := svc.GetTrends(context.Background(), &obsv1.TrendsRequest{
		Scope:     "container",
		Namespace: "ml",
		Pod:       "trainer-0",
		Container: "worker",
		PodUid:    "pod-shared",
		Start:     "2026-01-01T10:00:00Z",
		End:       "2026-01-01T11:00:00Z",
	})
	if err != nil {
		t.Fatalf("GetTrends(container) error = %v", err)
	}
	if len(reply.GetSeries()) != 7 || len(querier.queries) != 7 {
		t.Fatalf("container trend series/queries = (%d, %d), want (7, 7)", len(reply.GetSeries()), len(querier.queries))
	}
	if !strings.Contains(querier.queries[0], "hami_webui_container_compute_quota_ratio") ||
		!strings.Contains(querier.queries[0], "hami_webui_container_compute_activity_ratio") {
		t.Fatalf("quota utilization query missing schema-2 metrics: %s", querier.queries[0])
	}
	if strings.Contains(querier.queries[0], "hami_container_core_util") {
		t.Fatalf("quota utilization query must not fall back to legacy core_util: %s", querier.queries[0])
	}
	for i, q := range querier.queries {
		if !strings.Contains(q, "== (count(") {
			t.Fatalf("query[%d] missing per-timestamp device-set count guard: %s", i, q)
		}
	}
}
