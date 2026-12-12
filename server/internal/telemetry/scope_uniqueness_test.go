package telemetry

import (
	"context"
	"strings"
	"testing"
	"time"

	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	obsv1 "vgpu/api/observability/v1"
	"vgpu/internal/data/prom"
	"vgpu/internal/data/prom/promtest"
	"vgpu/internal/resourceview"
)

func TestHistoricalTrendQueriesInjectScopeIntoEverySelectorLeaf(t *testing.T) {
	scope, err := prom.NewScope(map[string]string{
		"env":         "prod",
		"k8s_cluster": "sh-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1760000000, 0).UTC()
	var seen []string
	reader := NewHistoricalObservationReaderWithQuerier(fakeRangeQuerier{
		scope: scope,
		fn: func(_ context.Context, query string, _ promv1.Range) (model.Value, error) {
			seen = append(seen, query)
			return model.Matrix{}, nil
		},
	})
	reader.now = func() time.Time { return now }

	deviceID, err := resourceview.DeviceID("NVIDIA", "worker-1", "GPU-0")
	if err != nil {
		t.Fatal(err)
	}
	requests := []*obsv1.TrendsRequest{
		{Scope: "cluster"},
		{Scope: "node", Node: "worker-1", NodeUid: "uid-1"},
		{Scope: "device", DeviceId: deviceID, NodeUid: "uid-1"},
		{Scope: "container", Namespace: "ml", Pod: "trainer-0", Container: "worker", PodUid: "pod-uid-1"},
	}
	for _, req := range requests {
		if _, err := reader.Trends(context.Background(), req); err != nil {
			t.Fatalf("Trends(%s) failed: %v", req.Scope, err)
		}
	}

	if len(seen) != 4+4+6+7 {
		t.Fatalf("recorded queries = %d, want 21", len(seen))
	}
	for i, q := range seen {
		promtest.AssertEveryLeafScoped(t, "historical-trend", q, 1, `env="prod"`, `k8s_cluster="sh-01"`)
		if strings.Contains(q, "min by") {
			t.Fatalf("query[%d] still uses min==max: %s", i, q)
		}
		if strings.Contains(q, "clamp_min") {
			t.Fatalf("query[%d] still uses clamp_min: %s", i, q)
		}
		if i < 14 {
			if !strings.Contains(q, ") == (1)") {
				t.Fatalf("physical/sensor query[%d] missing single-producer uniqueness guard: %s", i, q)
			}
		} else if i < 18 {
			if !strings.Contains(q, "count((hami_webui_container_allocated_slots") {
				t.Fatalf("schema-2 container query[%d] missing allocation producer-count guard: %s", i, q)
			}
		} else if !strings.Contains(q, "count((hami_container_vgpu_allocated") {
			t.Fatalf("container memory query[%d] missing raw allocation producer-count guard: %s", i, q)
		}
	}
}

func TestContainerMemoryTrendQueryStaysCompactUnderLargeExternalScope(t *testing.T) {
	scope, err := prom.NewScope(map[string]string{
		"env":          "production",
		"k8s_cluster":  "prod-east-ai-cluster-01",
		"region":       "cn-shanghai-zone-b",
		"tenant":       "foundation-model-training",
		"account":      "org-ai-infra-0001",
		"datacenter":   "dc-shanghai-04",
		"environment":  "prod-tier-1",
		"cluster_role": "gpu-compute-pool",
	})
	if err != nil {
		t.Fatal(err)
	}
	specs := buildContainerTrendSpecs("ml-training", "trainer-worker-0", "pytorch", "pod-uid-12345678-1234-1234-1234-1234567890ab")
	for _, spec := range specs {
		rendered, err := spec.query.Render(scope)
		if err != nil {
			t.Fatalf("%s Render() error = %v", spec.metric, err)
		}
		if len(rendered) >= 12_000 {
			t.Fatalf("%s rendered query length %d >= 12000 bytes (must stay well below VM 16384 limit)", spec.metric, len(rendered))
		}
	}
}

func TestContainerMigInstanceTrendUsesDCGMBasisAndSlotWeighting(t *testing.T) {
	specs := buildContainerTrendSpecs("ml", "mig-worker", "trainer", "pod-uid-mig")
	var migSpec *namedTrendSpec
	for i := range specs {
		if specs[i].metric == "compute_instance_activity_percent" {
			migSpec = &specs[i]
			break
		}
	}
	if migSpec == nil {
		t.Fatal("missing compute_instance_activity_percent trend spec")
	}
	rendered, err := migSpec.query.Render(prom.Scope{})
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	if !strings.Contains(rendered, `basis="mig_instance_dcgm"`) {
		t.Fatalf("MIG container trend must query basis=\"mig_instance_dcgm\", got:\n%s", rendered)
	}
	if strings.Contains(rendered, `basis="mig_instance"`) {
		t.Fatalf("MIG container trend must not query legacy basis=\"mig_instance\", got:\n%s", rendered)
	}
	if !strings.Contains(rendered, "* on (node_uid, provider, device_id)") {
		t.Fatalf("MIG container trend must slot-weight parent cards by allocated slots, got:\n%s", rendered)
	}
	if !strings.Contains(rendered, "count by (node_uid, provider, device_id)") {
		t.Fatalf("MIG container trend must filter both multiplication operands to unique per-card series before `*` to prevent many-to-many errors, got:\n%s", rendered)
	}
	if !strings.Contains(rendered, "sum((hami_webui_container_allocated_slots") {
		t.Fatalf("MIG container trend missing slot-sum denominator, got:\n%s", rendered)
	}
}

func TestPhysicalComputeAllocationTrendRequiresSameSourceMigMarker(t *testing.T) {
	specs := buildPhysicalTrendSpecs(nil)
	var computeQuery string
	for _, spec := range specs {
		if spec.metric == "compute_allocation_percent" {
			rendered, err := spec.query.Render(prom.Scope{})
			if err != nil {
				t.Fatalf("render compute_allocation_percent: %v", err)
			}
			computeQuery = rendered
			break
		}
	}
	if computeQuery == "" {
		t.Fatal("compute_allocation_percent spec not found")
	}
	wantClause := `(hami_webui_device_info{device_kind="physical",configured="true",mode="mig"}) and ignoring (configured, mode, resource, device_no, driver_version) (((hami_webui_device_compute_slices_capacity`
	if !strings.Contains(computeQuery, wantClause) {
		t.Fatalf("compute_allocation_percent query must gate MIG info against compute_slices_capacity with same-source ignoring(...), got:\n%s", computeQuery)
	}
}
