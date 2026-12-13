package exporter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"

	viewv1 "vgpu/api/observability/v1"
	"vgpu/internal/biz"
	"vgpu/internal/data/prom"
	"vgpu/internal/data/prom/promtest"
	"vgpu/internal/provider"
	"vgpu/internal/provider/ascend"
	"vgpu/internal/provider/hygon"
	"vgpu/internal/provider/metax"
	"vgpu/internal/provider/mlu"
	"vgpu/internal/provider/nvidia"
	"vgpu/internal/provider/registry"
	"vgpu/internal/resourceview"
)

func TestEveryExporterQueryEnforcesExternalLabelMatchersOnAllLeaves(t *testing.T) {
	scope, err := prom.NewScope(map[string]string{
		"env":         "prod",
		"k8s_cluster": "sh-01",
	})
	if err != nil {
		t.Fatal(err)
	}
	wantMatchers := []string{`env="prod"`, `k8s_cluster="sh-01"`}

	// 1. Physical telemetry dialects (value + timestamp selectors) and up batches.
	dialects := registry.DefaultTelemetryDialects()
	if len(dialects) < 7 {
		t.Fatalf("expected all built-in telemetry dialects including MLU and native MetaX, got %d", len(dialects))
	}
	_ = []provider.TelemetryDialect{nvidia.NewTelemetryDialect(), ascend.NewTelemetryDialect(), hygon.NewHCUTelemetryDialect(), metax.NewNativeTelemetryDialect(), mlu.NewTelemetryDialect()}
	for _, dialect := range dialects {
		families, matchers := dialect.QuerySpec([]string{"dev-0", "dev-1"})
		exprs := splitFamilyQueries(families, matchers, scope, telemetryMaxQueryBytes)
		if len(exprs) == 0 {
			t.Fatalf("dialect %s produced no queries", dialect.Name())
		}
		for i, expr := range exprs {
			rendered, err := expr.Render(scope)
			if err != nil {
				t.Fatalf("dialect %s expr[%d] render failed: %v", dialect.Name(), i, err)
			}
			if len(rendered) > telemetryMaxQueryBytes {
				t.Fatalf("dialect %s expr[%d] length %d exceeds budget %d", dialect.Name(), i, len(rendered), telemetryMaxQueryBytes)
			}
			promtest.AssertEveryLeafScoped(t, dialect.Name(), rendered, 2, wantMatchers...)
		}
	}
	upVal, upTs := familyQueryClauses("up", instanceMatchers([]string{"10.0.0.1:9400", "10.0.0.2:9400"}))
	renderedUp, err := prom.Or(upVal, upTs).Render(scope)
	if err != nil {
		t.Fatal(err)
	}
	promtest.AssertEveryLeafScoped(t, "up-batch", renderedUp, 2, wantMatchers...)

	// 2. All direct exporter queries: device fallback, MIG, sensors, container workloads.
	querier := &fakeInstantQuerier{scope: scope}
	gen := &MetricsGenerator{
		promQuerier: querier,
		log:         log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	ctx := context.Background()

	// Exercise all providers and query shapes.
	for _, p := range []string{biz.CambriconGPUDevice, biz.HygonGPUDevice, biz.MetaxGPUDevice} {
		_, _ = gen.deviceMemUsed(ctx, p, "dev-0")
		_, _ = gen.deviceMemTotal(ctx, p, "dev-0")
		_, _ = gen.deviceCoreUtil(ctx, p, "dev-0")
	}
	for _, p := range []string{
		biz.NvidiaGPUDevice,
		biz.CambriconGPUDevice,
		biz.HygonGPUDevice,
		biz.HygonHCUDevice,
		biz.MetaxGPUDevice,
		metax.MetaxSGPUDevice,
	} {
		_, _ = gen.taskCoreUsed(ctx, p, "ml", "trainer-0", "worker", "dev-0", "node-1", time.Time{}, time.Time{})
		_, _ = gen.taskMemoryUsed(ctx, p, "ml", "trainer-0", "worker", "pod-uid-1", "dev-0", "node-1", time.Time{}, time.Time{})
	}
	for _, p := range []string{biz.CambriconGPUDevice, biz.AscendGPUDevice, biz.HygonGPUDevice, biz.HygonHCUDevice, biz.MetaxGPUDevice} {
		_, _ = gen.gpuTemperature(ctx, "node-1", p, "dev-0")
		_, _ = gen.memoryTemperature(ctx, "node-1", p, "dev-0")
		_, _ = gen.gpuPower(ctx, "node-1", p, "dev-0")
		_, _ = gen.queryDeviceAdditional(ctx, "node-1", p, "dev-0")
	}
	_, _ = gen.fanSpeed(ctx, biz.CambriconGPUDevice, "dev-0")

	// MIG Families selector.
	migRendered, err := prom.Families(
		"DCGM_FI_DEV_FB_(USED|FREE)(_BYTES)?",
		prom.Eq("UUID", "GPU-mig-0"),
		prom.Neq("GPU_I_ID", ""),
	).Render(scope)
	if err != nil {
		t.Fatal(err)
	}
	promtest.AssertEveryLeafScoped(t, "mig-families", migRendered, 1, wantMatchers...)

	// Inspect every recorded query from fakeInstantQuerier.
	if len(querier.queries) < 28 {
		t.Fatalf("expected >= 28 recorded exporter queries, got %d", len(querier.queries))
	}
	for i, q := range querier.queries {
		minSel := 1
		switch {
		case strings.Contains(q, "mx_gpu_state"):
			minSel = 2 // both mx_sgpu_* and mx_gpu_state
		case strings.Contains(q, "vhcu_"):
			minSel = 4 // all 4 HCU or-branches
		}
		promtest.AssertEveryLeafScoped(t, "exporter-query", q, minSel, wantMatchers...)
		if strings.Contains(q, "mlu_utilization{") && !strings.Contains(q, `mlu_utilization{env="prod",k8s_cluster="sh-01"`) {
			t.Fatalf("query[%d] left side of MLU join missing scope: %s", i, q)
		}
	}
}

func TestDualClusterReplayIsolatesIdenticalNodePodAndTargetLabels(t *testing.T) {
	at := time.Unix(1760000000, 0).UTC()
	sampledSec := float64(at.Add(-10*time.Second).UnixMilli()) / 1000

	type promEntry struct {
		Metric map[string]string `json:"metric"`
		Value  [2]any            `json:"value"`
	}
	var (
		mu          sync.Mutex
		seenQueries []string
	)
	// Shared Prometheus holding both cluster-a and cluster-b with identical node,
	// job, instance, UUID, pod, and container names.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.FormValue("query")
		mu.Lock()
		seenQueries = append(seenQueries, q)
		mu.Unlock()

		// Enforce strict cluster-a selector matching like a real Prometheus backend.
		cluster := ""
		if strings.Contains(q, `k8s_cluster="cluster-a"`) && strings.Contains(q, `env="prod"`) {
			cluster = "cluster-a"
		} else if strings.Contains(q, `k8s_cluster="cluster-b"`) && strings.Contains(q, `env="prod"`) {
			cluster = "cluster-b"
		} else {
			t.Errorf("unscoped query reached shared Prometheus: %s", q)
			http.Error(w, "unscoped query", http.StatusBadRequest)
			return
		}
		var rows []promEntry
		addBatch := func(name string, labels map[string]string, val string) {
			if !strings.Contains(q, sampleValuePrefix+name) {
				return
			}
			m := map[string]string{"__name__": name, sampleRoleLabel: sampleValuePrefix + name, "env": "prod", "k8s_cluster": cluster}
			for k, v := range labels {
				m[k] = v
			}
			rows = append(rows, promEntry{Metric: m, Value: [2]any{float64(at.UnixMilli()) / 1000, val}})
			ts := map[string]string{sampleRoleLabel: sampleTimePrefix + name, "env": "prod", "k8s_cluster": cluster}
			for k, v := range labels {
				ts[k] = v
			}
			rows = append(rows, promEntry{Metric: ts, Value: [2]any{float64(at.UnixMilli()) / 1000, strconv.FormatFloat(sampledSec, 'f', -1, 64)}})
		}
		if strings.Contains(q, "timestamp(up") {
			addBatch("up", map[string]string{"job": "dcgm", "instance": "10.0.0.8:9400", "node": "worker-1"}, "1")
		} else if strings.Contains(q, "DCGM_FI_DEV_GPU_UTIL_RATIO") {
			utilVal := "0.25"
			if cluster == "cluster-b" {
				utilVal = "0.95"
			}
			base := map[string]string{"job": "dcgm", "instance": "10.0.0.8:9400", "node": "worker-1", "UUID": "GPU-shared-0"}
			addBatch("DCGM_FI_DEV_GPU_UTIL_RATIO", base, utilVal)
			addBatch("DCGM_FI_DEV_FB_USED_BYTES", base, "1073741824")
			addBatch("DCGM_FI_DEV_FB_FREE_BYTES", base, "3221225472")
		} else if strings.Contains(q, "hami_container_device_utilization_ratio") {
			val := "30"
			if cluster == "cluster-b" {
				val = "90"
			}
			rows = append(rows, promEntry{Metric: map[string]string{}, Value: [2]any{float64(at.UnixMilli()) / 1000, val}})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "vector", "result": rows},
		})
	}))
	t.Cleanup(server.Close)

	clientA, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{
		ExternalLabelMatchers: map[string]string{"env": "prod", "k8s_cluster": "cluster-a"},
	}, log.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	devID := resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: "worker-1", NodeUID: "uid-a", DeviceID: "GPU-shared-0"}
	facts := resourceview.Snapshot{
		At:           at,
		NodeCoverage: completeCoverage("node", "shared_node_informer", 1),
		Nodes:        []resourceview.Node{{Name: "worker-1", UID: "uid-a"}},
		Devices: []resourceview.Device{{
			Identity: devID, Kind: "physical", Vendor: "nvidia", Model: "L4",
			States: map[string]*viewv1.FieldState{"kind": {State: resourceview.Known}},
		}},
	}
	gen := &MetricsGenerator{
		promClient:     clientA,
		resourceSource: &sequenceFacts{available: []resourceview.Snapshot{facts}},
		nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{{
			Id: "GPU-shared-0", AliasId: "GPU-shared-0", Devmem: 24576, Devcore: 100, Count: 4,
			Type: "L4", NodeName: "worker-1", NodeUid: "uid-a", Provider: biz.NvidiaGPUDevice,
		}}}, log.NewStdLogger(io.Discard)),
		podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
			Name: "worker", PodName: "trainer-0", PodUID: "pod-uid-a", Namespace: "ml", NodeName: "worker-1", NodeUID: "uid-a",
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-shared-0", Type: biz.NvidiaGPUDevice, Usedmem: 4096, Usedcores: 50}},
		}}}, log.NewStdLogger(io.Discard)),
		interval: 30 * time.Second,
		timeout:  5 * time.Second,
		now:      func() time.Time { return at },
		log:      log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	resetRefreshSelfMetrics(t)
	t.Cleanup(func() { deleteTrackedTestCells(gen) })

	gen.runOnce(context.Background())

	obs := gen.DeviceObservations()[devID]
	if got, ok := obs.UtilizationRatio.KnownValue(); !ok || got != 0.25 {
		t.Fatalf("cluster-a device utilization = (%v, %v), want (0.25, true)", got, ok)
	}
	containerLabels := []string{"worker-1", biz.NvidiaGPUDevice, "L4", "GPU-shared-0", "trainer-0", "worker", "ml"}
	if got := testutil.ToFloat64(HamiContainerCoreUsed.WithLabelValues(containerLabels...)); got != 30 {
		t.Fatalf("cluster-a container core used = %v, want 30 (isolated from cluster-b 90)", got)
	}
	if got := testutil.ToFloat64(HamiContainerCoreUtil.WithLabelValues(containerLabels...)); got != 60 {
		t.Fatalf("cluster-a container quota util = %v, want 60 (30 / 50 quota, isolated from cluster-b 90)", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenQueries) == 0 {
		t.Fatal("expected scoped queries to reach shared Prometheus")
	}
	for _, q := range seenQueries {
		promtest.AssertEveryLeafScoped(t, "dual-cluster", q, 1, `env="prod"`, `k8s_cluster="cluster-a"`)
	}
}

func TestExporterPinsHeadersPerCycleAndPurgesStaleStateOnRotation(t *testing.T) {
	at := time.Unix(1760000000, 0).UTC()
	curNow := at
	dir := t.TempDir()
	headerFile := filepath.Join(dir, "tenant")
	if err := os.WriteFile(headerFile, []byte("tenant-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	type promEntry struct {
		Metric map[string]string `json:"metric"`
		Value  [2]any            `json:"value"`
	}
	var (
		mu         sync.Mutex
		reqHeaders []string
		rotateOnce atomic.Bool
		failTenant atomic.Value
	)
	failTenant.Store("")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.FormValue("query")
		hdr := r.Header.Get("X-Scope-OrgID")
		mu.Lock()
		reqHeaders = append(reqHeaders, hdr)
		mu.Unlock()
		if rotateOnce.CompareAndSwap(true, false) {
			_ = os.WriteFile(headerFile, []byte("tenant-b\n"), 0o600)
		}
		if failTenant.Load().(string) == hdr {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"status":"error","errorType":"bad_data","error":"tenant-b query rejected"}`)
			return
		}
		sampledSec := float64(curNow.Add(-10*time.Second).UnixMilli()) / 1000
		var rows []promEntry
		addBatch := func(name string, labels map[string]string, val string) {
			if !strings.Contains(q, sampleValuePrefix+name) {
				return
			}
			m := map[string]string{"__name__": name, sampleRoleLabel: sampleValuePrefix + name}
			for k, v := range labels {
				m[k] = v
			}
			rows = append(rows, promEntry{Metric: m, Value: [2]any{float64(curNow.UnixMilli()) / 1000, val}})
			ts := map[string]string{sampleRoleLabel: sampleTimePrefix + name}
			for k, v := range labels {
				ts[k] = v
			}
			rows = append(rows, promEntry{Metric: ts, Value: [2]any{float64(curNow.UnixMilli()) / 1000, strconv.FormatFloat(sampledSec, 'f', -1, 64)}})
		}
		if strings.Contains(q, "timestamp(up") {
			addBatch("up", map[string]string{"job": "dcgm", "instance": "10.0.0.8:9400", "node": "worker-1"}, "1")
		} else if strings.Contains(q, "DCGM_FI_DEV_GPU_UTIL_RATIO") {
			utilVal := "0.25"
			if hdr == "tenant-b" {
				utilVal = "0.75"
			}
			base := map[string]string{"job": "dcgm", "instance": "10.0.0.8:9400", "node": "worker-1", "UUID": "GPU-rot-0"}
			addBatch("DCGM_FI_DEV_GPU_UTIL_RATIO", base, utilVal)
			addBatch("DCGM_FI_DEV_FB_USED_BYTES", base, "1073741824")
			addBatch("DCGM_FI_DEV_FB_FREE_BYTES", base, "3221225472")
		} else if strings.Contains(q, "hami_container_device_utilization_ratio") {
			val := "30"
			if hdr == "tenant-b" {
				val = "80"
			}
			rows = append(rows, promEntry{Metric: map[string]string{}, Value: [2]any{float64(curNow.UnixMilli()) / 1000, val}})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "vector", "result": rows},
		})
	}))
	t.Cleanup(server.Close)

	client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{
		Headers: map[string]string{"X-Scope-OrgID": headerFile},
	}, log.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	devID := resourceview.DeviceIdentity{Provider: biz.NvidiaGPUDevice, Node: "worker-1", NodeUID: "uid-rot", DeviceID: "GPU-rot-0"}
	makeFacts := func() resourceview.Snapshot {
		return resourceview.Snapshot{
			At:           curNow,
			NodeCoverage: completeCoverage("node", "shared_node_informer", 1),
			Nodes:        []resourceview.Node{{Name: "worker-1", UID: "uid-rot"}},
			Devices: []resourceview.Device{{
				Identity: devID, Kind: "physical", Vendor: "nvidia", Model: "L4",
				States: map[string]*viewv1.FieldState{"kind": {State: resourceview.Known}},
			}},
		}
	}
	factsSource := &sequenceFacts{available: []resourceview.Snapshot{makeFacts(), makeFacts(), makeFacts(), makeFacts()}}
	gen := &MetricsGenerator{
		promClient:     client,
		resourceSource: factsSource,
		nodeUsecase: biz.NewNodeUsecase(&fakeNodeRepo{devices: []*biz.DeviceInfo{{
			Id: "GPU-rot-0", AliasId: "GPU-rot-0", Devmem: 24576, Devcore: 100, Count: 4,
			Type: "L4", NodeName: "worker-1", NodeUid: "uid-rot", Provider: biz.NvidiaGPUDevice,
		}}}, log.NewStdLogger(io.Discard)),
		podUsecase: biz.NewPodUseCase(&fakePodRepo{containers: []*biz.Container{{
			Name: "worker", PodName: "trainer-0", PodUID: "pod-uid-rot", Namespace: "ml", NodeName: "worker-1", NodeUID: "uid-rot",
			ContainerDevices: biz.ContainerDevices{{UUID: "GPU-rot-0", Type: biz.NvidiaGPUDevice, Usedmem: 4096, Usedcores: 50}},
		}}}, log.NewStdLogger(io.Discard)),
		interval: 30 * time.Second,
		timeout:  5 * time.Second,
		now:      func() time.Time { return curNow },
		log:      log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	resetRefreshSelfMetrics(t)
	t.Cleanup(func() { deleteTrackedTestCells(gen) })

	// Cycle 1: rotate file from tenant-a to tenant-b after the first query.
	// Every request across both refresh phases must remain pinned to tenant-a.
	rotateOnce.Store(true)
	gen.runOnce(context.Background())

	mu.Lock()
	cycle1Count := len(reqHeaders)
	for i, h := range reqHeaders {
		if h != "tenant-a" {
			mu.Unlock()
			t.Fatalf("cycle 1 request[%d] header = %q, want tenant-a", i, h)
		}
	}
	mu.Unlock()
	if cycle1Count == 0 {
		t.Fatal("expected Prometheus queries in cycle 1")
	}
	if v, ok := gen.DeviceObservations()[devID].UtilizationRatio.KnownValue(); !ok || v != 0.25 {
		t.Fatalf("cycle 1 util = (%v, %v), want (0.25, true)", v, ok)
	}

	// Cycle 2: tenant-b fails upstream. Because the header fingerprint changed,
	// tenant-a observations must be purged instead of re-labeled as stale for tenant-b.
	curNow = curNow.Add(30 * time.Second)
	failTenant.Store("tenant-b")
	gen.runOnce(context.Background())

	obsAfterFail := gen.DeviceObservations()[devID]
	if obsAfterFail.UtilizationRatio.State.GetState() == resourceview.Stale {
		t.Fatalf("tenant-a observation leaked as stale into tenant-b: %+v", obsAfterFail.UtilizationRatio)
	}
	if _, ok := obsAfterFail.UtilizationRatio.KnownValue(); ok {
		t.Fatalf("tenant-b failed cycle unexpectedly had known utilization: %+v", obsAfterFail.UtilizationRatio)
	}

	// Cycle 3: header file becomes unreadable -> 0 HTTP requests sent, refresh fails.
	mu.Lock()
	beforeBadHeader := len(reqHeaders)
	mu.Unlock()
	if err := os.WriteFile(headerFile, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	curNow = curNow.Add(30 * time.Second)
	gen.runOnce(context.Background())

	mu.Lock()
	afterBadHeader := len(reqHeaders)
	mu.Unlock()
	if afterBadHeader != beforeBadHeader {
		t.Fatalf("sent %d HTTP requests while header pin failed, want 0", afterBadHeader-beforeBadHeader)
	}
	if got := testutil.ToFloat64(HamiWebUIMetricsRefreshSuccess); got != 0 {
		t.Fatalf("refresh_success = %v during pin failure, want 0", got)
	}

	// Cycle 4: restore tenant-b and allow upstream success -> clean tenant-b readings.
	if err := os.WriteFile(headerFile, []byte("tenant-b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	failTenant.Store("")
	curNow = curNow.Add(30 * time.Second)
	gen.runOnce(context.Background())

	if v, ok := gen.DeviceObservations()[devID].UtilizationRatio.KnownValue(); !ok || v != 0.75 {
		t.Fatalf("cycle 4 util = (%v, %v), want (0.75, true)", v, ok)
	}
}

func TestRoutingChangePurgesCommittedCellsBeforeFatalRefreshFailure(t *testing.T) {
	dir := t.TempDir()
	headerFile := filepath.Join(dir, "org")
	if err := os.WriteFile(headerFile, []byte("tenant-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	curNow := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data":   map[string]any{"resultType": "vector", "result": []any{}},
		})
	}))
	t.Cleanup(server.Close)

	client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{
		Headers: map[string]string{"X-Scope-OrgID": headerFile},
	}, log.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}

	repo := &toggleErrorNodeRepo{
		devices: []*biz.DeviceInfo{{
			Id: "GPU-purge-0", AliasId: "GPU-purge-0", Devmem: 24576, Devcore: 100, Count: 4,
			Type: "L4", NodeName: "worker-purge", NodeUid: "uid-purge", Provider: biz.NvidiaGPUDevice,
		}},
	}
	gen := &MetricsGenerator{
		promClient:  client,
		nodeUsecase: biz.NewNodeUsecase(repo, log.NewStdLogger(io.Discard)),
		podUsecase:  biz.NewPodUseCase(&fakePodRepo{}, log.NewStdLogger(io.Discard)),
		interval:    30 * time.Second,
		timeout:     5 * time.Second,
		now:         func() time.Time { return curNow },
		log:         log.NewHelper(log.NewStdLogger(io.Discard)),
	}
	resetRefreshSelfMetrics(t)
	t.Cleanup(func() { deleteTrackedTestCells(gen) })

	// Cycle 1 commits tenant-a cells into the Prometheus registry.
	gen.runOnce(context.Background())
	gen.cellMu.Lock()
	committedBefore := len(gen.prev)
	gen.cellMu.Unlock()
	if committedBefore == 0 {
		t.Fatal("expected committed legacy cells after cycle 1")
	}

	// Cycle 2 rotates routing to tenant-b and fails fatally before commit.
	// Tenant-a committed cells must be purged rather than retained by the expiry window.
	if err := os.WriteFile(headerFile, []byte("tenant-b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo.err = errors.New("inventory unavailable")
	curNow = curNow.Add(30 * time.Second)
	gen.runOnce(context.Background())

	gen.cellMu.Lock()
	committedAfter := len(gen.prev)
	gen.cellMu.Unlock()
	if committedAfter != 0 {
		t.Fatalf("committed cells after tenant rotation fatal failure = %d, want 0", committedAfter)
	}
}

type toggleErrorNodeRepo struct {
	fakeNodeRepo
	devices []*biz.DeviceInfo
	err     error
}

func (r *toggleErrorNodeRepo) ListAllDevices(context.Context) ([]*biz.DeviceInfo, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.devices, nil
}

func TestExtractMIGMemoryRejectsMismatchedClusterProducers(t *testing.T) {
	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	vec := model.Vector{
		{
			Metric: model.Metric{
				"__name__": "DCGM_FI_DEV_FB_USED",
				"UUID":     "GPU-mig-0",
				"GPU_I_ID": "1",
				"job":      "dcgm",
				"instance": "10.0.0.1:9400",
				"cluster":  "cluster-a",
			},
			Value:     1024,
			Timestamp: model.TimeFromUnix(at.Unix()),
		},
		{
			Metric: model.Metric{
				"__name__": "DCGM_FI_DEV_FB_FREE",
				"UUID":     "GPU-mig-0",
				"GPU_I_ID": "1",
				"job":      "dcgm",
				"instance": "10.0.0.1:9400",
				"cluster":  "cluster-b",
			},
			Value:     4096,
			Timestamp: model.TimeFromUnix(at.Unix()),
		},
	}
	if _, _, ok := sumMigInstanceMemory(vec, "GPU-mig-0"); ok {
		t.Fatal("sumMigInstanceMemory combined USED and FREE from distinct cluster producers")
	}

	vec[1].Metric["cluster"] = "cluster-a"
	used, total, ok := sumMigInstanceMemory(vec, "GPU-mig-0")
	if !ok || total == nil || used != 1024*1024*1024 || *total != 5120*1024*1024 {
		t.Fatalf("same-cluster sumMigInstanceMemory = (%d, %v, %v), want (1GiB, 5GiB, true)", used, total, ok)
	}
}
