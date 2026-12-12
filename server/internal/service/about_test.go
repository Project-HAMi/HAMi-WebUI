package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	obsv1 "vgpu/api/observability/v1"
	pb "vgpu/api/v1"
	"vgpu/internal/biz"
	"vgpu/internal/buildinfo"
	"vgpu/internal/data/prom"
	"vgpu/internal/resourceview"

	"github.com/go-kratos/kratos/v2/log"
	kratoshttp "github.com/go-kratos/kratos/v2/transport/http"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/encoding/protojson"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
)

func TestHAMiSupport(t *testing.T) {
	for version, want := range map[string]string{
		"v2.10.0":         hamiSupported,
		"2.11.3":          hamiSupported,
		"v2.9.0":          hamiUnsupported,
		"v2.12.0":         hamiUnsupported,
		"v2.10.0-1a2b3c4": hamiDevelopment,
		"v0.0.0-master":   hamiDevelopment,
		"f4079c0-f4079c0": hamiDevelopment,
		"":                hamiDevelopment,
	} {
		if got := hamiSupport(version); got != want {
			t.Errorf("hamiSupport(%q) = %q, want %q", version, got, want)
		}
	}
}

func TestGetAboutGroupsVersionsAcrossComponents(t *testing.T) {
	restore := setBuildInfo("v2.0.0", "4f5875c")
	defer restore()
	service := newAboutTestService(t, func(query string) string {
		switch query {
		case "hami_build_info":
			return `[
				{"metric":{"version":"v2.9.0","revision":"aaa","build_date":"d1","job":"monitor","instance":"10.0.0.9:9394"},"value":[1,"1"]},
				{"metric":{"version":"v2.10.0","revision":"bbb","build_date":"d2","job":"accelerator-control","instance":"10.0.0.2:31993"},"value":[1,"1"]},
				{"metric":{"version":"v2.10.0","revision":"bbb","build_date":"d2","job":"monitor","instance":"10.0.0.3:9394","pod":"hami-device-plugin-a"},"value":[1,"1"]},
				{"metric":{"version":"v2.10.0","revision":"bbb","build_date":"d2","job":"hami-scheduler","instance":"hami-scheduler.kube-system.svc:31993"},"value":[1,"1"]}
			]`
		case "max(hami_webui_metrics_refresh_last_success_timestamp_seconds)":
			return `[{"metric":{},"value":[1,"1792943310"]}]`
		}
		return `[]`
	}, []*biz.Node{
		{Name: "a", KubeletVersion: "v1.30.10"},
		{Name: "b", KubeletVersion: "v1.29.4"},
		{Name: "c", KubeletVersion: "v1.30.10"},
		{Name: "no-status"},
	})

	reply := getAbout(t, service)
	if reply.Webui.Version != "v2.0.0" || reply.Webui.Commit != "4f5875c" {
		t.Fatalf("webui = %+v", reply.Webui)
	}
	if reply.Hami.State != hamiStateOK || len(reply.Hami.Versions) != 2 {
		t.Fatalf("hami = %+v", reply.Hami)
	}
	current, old := reply.Hami.Versions[0], reply.Hami.Versions[1]
	if current.Version != "v2.10.0" || current.Support != hamiSupported || len(current.Targets) != 3 {
		t.Fatalf("most common version = %+v", current)
	}
	// By Pod name, then by Pod address; a job name alone says nothing reliable.
	for _, target := range append(current.Targets, old.Targets...) {
		want := map[string][2]string{
			"10.0.0.9:9394":                        {biz.HAMiDevicePlugin, "uid-b"},
			"10.0.0.2:31993":                       {biz.HAMiScheduler, "uid-s"},
			"10.0.0.3:9394":                        {biz.HAMiDevicePlugin, "uid-a"},
			"hami-scheduler.kube-system.svc:31993": {"", ""},
		}[target.Instance]
		if target.Component != want[0] || target.PodUid != want[1] {
			t.Fatalf("target %+v, want component %q and Pod %q", target, want[0], want[1])
		}
	}
	if reply.KubernetesVersion != "v1.31.0" || len(reply.Hami.Components) != 2 || reply.Hami.Components[0].Ready != 1 {
		t.Fatalf("cluster = %q %+v", reply.KubernetesVersion, reply.Hami.Components)
	}
	if old.Version != "v2.9.0" || old.Support != hamiUnsupported || old.Revision != "aaa" || old.BuildDate != "d1" {
		t.Fatalf("other version = %+v", old)
	}
	if len(reply.Kubelets) != 2 || reply.Kubelets[0].Version != "v1.30.10" || reply.Kubelets[0].Nodes != 2 {
		t.Fatalf("kubelets = %+v", reply.Kubelets)
	}
	if !reply.Prometheus.Reachable || reply.Prometheus.MetricsRefreshedAt != "2026-10-25T15:48:30Z" || reply.Prometheus.Version != "3.14.0" || reply.Prometheus.GetBackendKind() != prom.BackendKindPrometheus {
		t.Fatalf("prometheus = %+v", reply.Prometheus)
	}
	if reply.CheckedAt != "2026-10-25T15:09:00Z" {
		t.Fatalf("checkedAt = %q", reply.CheckedAt)
	}
}

func TestGetAboutReportsMissingBuildInfo(t *testing.T) {
	service := newAboutTestService(t, func(string) string { return `[]` }, nil)

	reply := getAbout(t, service)
	if reply.Hami.State != hamiStateMissing || len(reply.Hami.Versions) != 0 {
		t.Fatalf("hami = %+v", reply.Hami)
	}
	if !reply.Prometheus.Reachable || reply.Prometheus.MetricsRefreshedAt != "" {
		t.Fatalf("prometheus = %+v", reply.Prometheus)
	}
	if len(reply.Hami.Supported) != 2 {
		t.Fatalf("supported = %v", reply.Hami.Supported)
	}
}

func TestGetAboutTargetsAreTheOnlyAvailablePrometheusAPI(t *testing.T) {
	const target = `{"discoveredLabels":{"__meta_kubernetes_pod_uid":"p","__meta_kubernetes_pod_controller_kind":"DaemonSet","__meta_kubernetes_pod_container_name":"neuron-monitor","__meta_kubernetes_pod_container_image":"public.ecr.aws/neuron/neuron-monitor:1.3.0"},"health":"up"}`
	for _, tc := range []struct {
		name, response string
		complete       bool
	}{
		{"status follows targets", `{"data":{"activeTargets":[` + target + `]},"status":"success"}`, true},
		{"truncated after a valid target", `{"status":"success","data":{"activeTargets":[` + target + `,`, false},
		{"missing target array", `{"status":"success","data":{}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/targets" {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				_, _ = io.WriteString(w, tc.response)
			}))
			t.Cleanup(upstream.Close)
			reply := getAbout(t, newAboutService(t, upstream.URL, nil))
			sources := reply.DeviceSources
			if reply.Prometheus.Reachable != tc.complete || sources.ExportersChecked != tc.complete || !sources.PluginsChecked {
				t.Fatalf("prometheus=%v sources=%v", reply.Prometheus, sources)
			}
			if tc.complete {
				if len(sources.Exporters) != 1 || sources.Exporters[0].Up != 1 || sources.Exporters[0].Id != "neuron-monitor" {
					t.Fatalf("exporters=%v", sources.Exporters)
				}
			} else if len(sources.Exporters) != 0 {
				t.Fatalf("partial exporters leaked: %v", sources.Exporters)
			}
		})
	}
}

func TestGetAboutKeepsBuildWhenPrometheusIsDown(t *testing.T) {
	prometheus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(prometheus.Close)
	service := newAboutService(t, prometheus.URL, nil)

	reply := getAbout(t, service)
	if reply.Hami.State != hamiStateUnavailable || reply.Prometheus.Reachable || reply.Prometheus.MetricsRefreshedAt != "" || reply.Prometheus.Version != "" {
		t.Fatalf("reply = %+v", reply)
	}
	if reply.Webui.Version != buildinfo.Version || reply.KubernetesVersion != "v1.31.0" || len(reply.Hami.Components) != 2 {
		t.Fatalf("Kubernetes data must not depend on Prometheus: %+v", reply)
	}
}

func TestHAMiPodIndexDecidesOnlyOnOnePod(t *testing.T) {
	index := newHAMiPodIndex([]*biz.HAMiComponent{
		{Name: biz.HAMiScheduler, Members: []biz.HAMiPod{
			{UID: "s-host", Name: "hami-scheduler-0", Namespace: "kube-system", IPs: []string{"192.0.2.10"}},
			{UID: "s-agent", Name: "hami-agent", Namespace: "tenant-scheduler", IPs: []string{"10.1.0.1"}},
		}},
		{Name: biz.HAMiDevicePlugin, Members: []biz.HAMiPod{
			{UID: "p-host", Name: "hami-device-plugin-0", Namespace: "kube-system", IPs: []string{"192.0.2.10"}},
			{UID: "p-agent", Name: "hami-agent", Namespace: "tenant-plugin", IPs: []string{"10.1.0.2"}},
			{UID: "p-other", Name: "hami-device-plugin-1", Namespace: "kube-system", IPs: []string{"10.1.0.3"}},
		}},
	})
	for _, tt := range []struct {
		name   string
		labels model.Metric
		want   string
	}{
		{name: "host-network Pods share the address", labels: model.Metric{"instance": "192.0.2.10:9394"}, want: ""},
		{name: "namespace picks one of two same-named Pods", labels: model.Metric{"pod": "hami-agent", "namespace": "tenant-plugin", "instance": "10.1.0.2:9394"}, want: "p-agent"},
		{name: "address picks one of two same-named Pods", labels: model.Metric{"pod": "hami-agent", "instance": "10.1.0.1:31993"}, want: "s-agent"},
		{name: "same-named Pods without a deciding address", labels: model.Metric{"pod": "hami-agent", "instance": "10.9.9.9:1"}, want: ""},
		{name: "unknown Pod name does not fall back to the address", labels: model.Metric{"pod": "other", "instance": "10.1.0.3:9394"}, want: ""},
		{name: "unique address", labels: model.Metric{"job": "accelerator-control", "instance": "10.1.0.3:9394"}, want: "p-other"},
		{name: "Service name", labels: model.Metric{"instance": "hami-scheduler.kube-system.svc:31993"}, want: ""},
	} {
		if got := index.match(tt.labels).uid; got != tt.want {
			t.Errorf("%s: matched %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestGetAboutTellsAFailedQueryFromAMissingSeries(t *testing.T) {
	service := newAboutTestService(t, func(query string) string {
		if query == "hami_build_info" {
			return `[]`
		}
		return ""
	}, nil)

	reply := getAbout(t, service)
	if !reply.Prometheus.Reachable || !reply.Prometheus.RefreshQueryFailed || reply.Prometheus.MetricsRefreshedAt != "" {
		t.Fatalf("prometheus = %+v", reply.Prometheus)
	}
	if reply.Hami.State != hamiStateMissing {
		t.Fatalf("hami = %+v", reply.Hami)
	}
}

func TestGetAboutIdentifiesMetricsBackends(t *testing.T) {
	tests := []struct {
		name         string
		basePath     string
		buildinfo    string
		vmuiStatus   int
		vmuiBody     string
		wantKind     string
		wantVersion  string
		wantVMUIHits int32
	}{
		{
			name:         "prometheus",
			buildinfo:    `{"status":"success","data":{"version":"3.14.0","revision":"d7598b7","branch":"HEAD","goVersion":"go1.26.6"}}`,
			wantKind:     prom.BackendKindPrometheus,
			wantVersion:  "3.14.0",
			wantVMUIHits: 0,
		},
		{
			name:         "victoriametrics single-node",
			buildinfo:    `{"status":"success","data":{"version":"2.24.0"}}`,
			vmuiStatus:   http.StatusOK,
			vmuiBody:     `{"version":"v1.155.0","license":{"type":"opensource"},"vmalert":{"enabled":false}}`,
			wantKind:     prom.BackendKindVictoriaMetrics,
			wantVersion:  "v1.155.0",
			wantVMUIHits: 1,
		},
		{
			name:         "victoriametrics cluster vmselect with prefix",
			basePath:     "/proxy/select/42/prometheus",
			buildinfo:    `{"status":"success","data":{"version":"2.24.0"}}`,
			vmuiStatus:   http.StatusOK,
			vmuiBody:     `{"version":"v1.155.0-cluster","license":{"type":"opensource"},"vmalert":{"enabled":true}}`,
			wantKind:     prom.BackendKindVictoriaMetrics,
			wantVersion:  "v1.155.0-cluster",
			wantVMUIHits: 1,
		},
		{
			name:         "unknown backend hides spoofed buildinfo stub",
			buildinfo:    `{"status":"success","data":{"version":"2.24.0"}}`,
			vmuiStatus:   http.StatusNotFound,
			wantKind:     "",
			wantVersion:  "",
			wantVMUIHits: 1,
		},
		{
			name:         "mimir conflicting application skips vmui probe",
			buildinfo:    `{"status":"success","data":{"version":"2.14.0","revision":"abc","goVersion":"go1.22","application":"Grafana Mimir"}}`,
			wantKind:     "",
			wantVersion:  "",
			wantVMUIHits: 0,
		},
		{
			name:         "thanos 0.x stays neutral and skips vmui probe",
			buildinfo:    `{"status":"success","data":{"version":"0.42.5","revision":"4f05efe","branch":"HEAD","goVersion":"go1.26.10"}}`,
			wantKind:     "",
			wantVersion:  "",
			wantVMUIHits: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var vmuiHits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				path := strings.TrimPrefix(r.URL.Path, tt.basePath)
				switch path {
				case "/api/v1/targets":
					_, _ = io.WriteString(w, `{"status":"success","data":{"activeTargets":[]}}`)
				case "/api/v1/status/buildinfo":
					_, _ = io.WriteString(w, tt.buildinfo)
				case "/vmui/config.json":
					vmuiHits.Add(1)
					if tt.vmuiStatus != 0 && tt.vmuiStatus != http.StatusOK {
						w.WriteHeader(tt.vmuiStatus)
						return
					}
					_, _ = io.WriteString(w, tt.vmuiBody)
				case "/api/v1/query":
					_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(upstream.Close)

			reply, raw := getAboutWithJSON(t, newAboutService(t, upstream.URL+tt.basePath, nil))
			if !reply.Prometheus.Reachable || reply.Prometheus.RefreshQueryFailed {
				t.Fatalf("prometheus reachability disturbed: %+v", reply.Prometheus)
			}
			if reply.Prometheus.GetBackendKind() != tt.wantKind || reply.Prometheus.Version != tt.wantVersion {
				t.Fatalf("prometheus = %+v, want kind=%q version=%q", reply.Prometheus, tt.wantKind, tt.wantVersion)
			}
			promJSON, _ := raw["prometheus"].(map[string]any)
			_, hasBackendKind := promJSON["backendKind"]
			if hasBackendKind != (tt.wantKind != "") {
				t.Fatalf("backendKind JSON presence = %t, want %t (raw=%v)", hasBackendKind, tt.wantKind != "", promJSON)
			}
			if vmuiHits.Load() != tt.wantVMUIHits {
				t.Fatalf("vmui hits = %d, want %d", vmuiHits.Load(), tt.wantVMUIHits)
			}
		})
	}
}

func TestGetAboutPreservesReachabilityAcrossSameOriginBuildInfoRedirect(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/status/buildinfo":
			http.Redirect(w, r, "/api/v1/status/buildinfo/", http.StatusMovedPermanently)
		case "/api/v1/status/buildinfo/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":{"version":"3.14.0","revision":"d7598b7"}}`)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	t.Cleanup(upstream.Close)

	reply := getAbout(t, newAboutService(t, upstream.URL, nil))
	if !reply.Prometheus.Reachable || reply.Prometheus.GetBackendKind() != prom.BackendKindPrometheus || reply.Prometheus.Version != "3.14.0" {
		t.Fatalf("same-origin buildinfo redirect regressed reachability or version: %+v", reply.Prometheus)
	}
}

type aboutJoinContext struct {
	context.Context
	joined chan<- struct{}
}

// GetAbout reads Done only after DoChan registers this caller.
func (c aboutJoinContext) Done() <-chan struct{} {
	c.joined <- struct{}{}
	return c.Context.Done()
}

func TestGetAboutCoalescesConcurrentBackendProbes(t *testing.T) {
	var buildHits, vmuiHits atomic.Int32
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/targets":
			_, _ = io.WriteString(w, `{"status":"success","data":{"activeTargets":[]}}`)
		case "/api/v1/status/buildinfo":
			buildHits.Add(1)
			_, _ = io.WriteString(w, `{"status":"success","data":{"version":"2.24.0"}}`)
		case "/vmui/config.json":
			vmuiHits.Add(1)
			<-release
			_, _ = io.WriteString(w, `{"version":"v1.155.0","license":{"type":"opensource"},"vmalert":{"enabled":false}}`)
		case "/api/v1/query":
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	svc := newAboutService(t, upstream.URL, nil)
	const callers = 4
	joined := make(chan struct{}, callers)
	replies := make([]*pb.AboutReply, callers)
	var wg sync.WaitGroup
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseProbe()

	for i := range replies {
		wg.Go(func() {
			ctx := aboutJoinContext{Context: t.Context(), joined: joined}
			reply, err := svc.GetAbout(ctx, &pb.GetAboutReq{})
			if err != nil {
				t.Errorf("GetAbout caller %d: %v", i, err)
				return
			}
			replies[i] = reply
		})
	}
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for range callers {
		select {
		case <-joined:
		case <-timeout.C:
			t.Fatal("callers did not join the in-flight snapshot")
		}
	}
	releaseProbe()
	wg.Wait()

	if buildHits.Load() != 1 || vmuiHits.Load() != 1 {
		t.Fatalf("expected singleflight coalescing (1 buildinfo, 1 vmui), got (%d, %d)", buildHits.Load(), vmuiHits.Load())
	}
	for i, reply := range replies {
		if reply == nil {
			t.Fatalf("caller %d returned no reply", i)
		}
		if reply.Prometheus.GetBackendKind() != prom.BackendKindVictoriaMetrics || reply.Prometheus.Version != "v1.155.0" {
			t.Fatalf("caller %d got %+v", i, reply.Prometheus)
		}
	}
}

func newAboutTestService(t *testing.T, result func(query string) string, nodes []*biz.Node) *AboutService {
	t.Helper()
	prometheus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/targets" && r.URL.Query().Get("state") == "active" {
			_, _ = io.WriteString(w, `{"status":"success","data":{"activeTargets":[]}}`)
			return
		}
		if r.URL.Path == "/api/v1/status/buildinfo" {
			_, _ = io.WriteString(w, `{"status":"success","data":{"version":"3.14.0","revision":"d7598b7","branch":"HEAD","goVersion":"go1.26.6"}}`)
			return
		}
		if err := r.ParseForm(); err != nil || r.URL.Path != "/api/v1/query" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		body := result(r.Form.Get("query"))
		if body == "" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":`+body+`}}`)
	}))
	t.Cleanup(prometheus.Close)
	return newAboutService(t, prometheus.URL, nodes)
}

func newAboutService(t *testing.T, address string, nodes []*biz.Node) *AboutService {
	t.Helper()
	client, err := prom.NewClient(address, time.Second, prom.HTTPConfig{}, log.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatalf("create Prometheus client: %v", err)
	}
	cluster := &aboutTestCluster{components: []*biz.HAMiComponent{
		{Name: biz.HAMiScheduler, Namespace: "kube-system", Pods: 1, Ready: 1, Nodes: 1, Members: []biz.HAMiPod{
			{UID: "uid-s", Name: "hami-scheduler-x", Namespace: "kube-system", IPs: []string{"10.0.0.2"}},
		}},
		{Name: biz.HAMiDevicePlugin, Namespace: "kube-system", Pods: 2, Ready: 2, Nodes: 2, Members: []biz.HAMiPod{
			{UID: "uid-a", Name: "hami-device-plugin-a", Namespace: "kube-system", IPs: []string{"10.0.0.3"}},
			{UID: "uid-b", Name: "hami-device-plugin-b", Namespace: "kube-system", IPs: []string{"10.0.0.9"}},
		}},
	}}
	capOne := resource.MustParse("1")
	known := &obsv1.FieldState{State: resourceview.Known}
	snapNodes := make([]resourceview.Node, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			continue
		}
		snapNodes = append(snapNodes, resourceview.Node{
			UID:        types.UID("uid-" + n.Name),
			Name:       n.Name,
			SystemInfo: corev1.NodeSystemInfo{KubeletVersion: n.KubeletVersion},
			Resources: []resourceview.NodeResource{
				{Resource: "nvidia.com/gpu", Capacity: resourceview.Quantity{Value: &capOne, State: known}},
			},
		})
	}
	service := NewAboutService(
		client,
		resourceview.WithObservations(aboutTestSnapshotSource{snapshot: resourceview.Snapshot{Nodes: snapNodes}}, nil),
		cluster,
		log.NewStdLogger(io.Discard),
	)
	service.now = func() time.Time { return time.Date(2026, 10, 25, 23, 9, 0, 0, time.FixedZone("CST", 8*3600)) }
	return service
}

// getAbout goes through the HTTP route so the JSON contract the page reads is covered.
func getAbout(t *testing.T, service *AboutService) *pb.AboutReply {
	t.Helper()
	reply, _ := getAboutWithJSON(t, service)
	return reply
}

func getAboutWithJSON(t *testing.T, service *AboutService) (*pb.AboutReply, map[string]any) {
	t.Helper()
	server := kratoshttp.NewServer()
	pb.RegisterResourcesHTTPServer(server, NewResourcesService(nil, nil, nil, nil, nil, nil, service))
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/about", nil).WithContext(context.Background()))
	if response.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/about = %d: %s", response.Code, response.Body)
	}
	var fields map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"webui", "hami", "kubelets", "prometheus", "checkedAt"} {
		if _, ok := fields[field]; !ok {
			t.Fatalf("response lacks %q: %s", field, response.Body)
		}
	}
	reply := &pb.AboutReply{}
	if err := protojson.Unmarshal(response.Body.Bytes(), reply); err != nil {
		t.Fatal(err)
	}
	return reply, fields
}

type aboutTestCluster struct{ components []*biz.HAMiComponent }

func (c *aboutTestCluster) ServerVersion(context.Context) (string, error) { return "v1.31.0", nil }

func (c *aboutTestCluster) Components(context.Context) (biz.ClusterComponents, error) {
	return biz.ClusterComponents{HAMi: c.components}, nil
}

func setBuildInfo(version, commit string) func() {
	previousVersion, previousCommit := buildinfo.Version, buildinfo.Commit
	buildinfo.Version, buildinfo.Commit = version, commit
	return func() { buildinfo.Version, buildinfo.Commit = previousVersion, previousCommit }
}

func TestGetAboutSharedModeSkipsTargetsAndEvaluatesScopeSelfCheck(t *testing.T) {
	const (
		wantScopedBuild   = `hami_build_info{env="prod",k8s_cluster="east"}`
		wantScopedRefresh = `max(hami_webui_metrics_refresh_last_success_timestamp_seconds{env="prod",k8s_cluster="east"})`
		wantScopedUp      = `(count(up{env="prod",k8s_cluster="east"})) or (vector(0))`
		wantScopedDevice  = `(count(hami_webui_device_info{env="prod",k8s_cluster="east"})) or (vector(0))`
		wantGlobalUp      = `count(up) or vector(0)`
	)

	type queryResp struct {
		status   int
		result   string
		warnings []string
	}
	tests := []struct {
		name               string
		responses          map[string]queryResp
		wantScopeStatus    string
		wantGlobalHits     int32
		wantReachable      bool
		wantExportersCheck bool
	}{
		{
			name: "matched via scoped up",
			responses: map[string]queryResp{
				wantScopedBuild:   {status: http.StatusOK, result: `[]`},
				wantScopedRefresh: {status: http.StatusOK, result: `[]`},
				wantScopedUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"3"]}]`},
			},
			wantScopeStatus: aboutScopeMatched,
			wantGlobalHits:  0,
			wantReachable:   true,
		},
		{
			name: "metrics without up via scoped build info",
			responses: map[string]queryResp{
				wantScopedBuild:   {status: http.StatusOK, result: `[{"metric":{"version":"v2.11.1","revision":"abc","job":"hami"},"value":[1700000000,"1"]}]`},
				wantScopedRefresh: {status: http.StatusOK, result: `[]`},
				wantScopedUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`},
			},
			wantScopeStatus: aboutScopeMetricsWithoutUp,
			wantGlobalHits:  0,
			wantReachable:   true,
		},
		{
			name: "metrics without up via scoped device info",
			responses: map[string]queryResp{
				wantScopedBuild:   {status: http.StatusOK, result: `[]`},
				wantScopedRefresh: {status: http.StatusOK, result: `[]`},
				wantScopedUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`},
				wantScopedDevice:  {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"2"]}]`},
			},
			wantScopeStatus: aboutScopeMetricsWithoutUp,
			wantGlobalHits:  0,
			wantReachable:   true,
		},
		{
			name: "scope mismatch when global up is positive",
			responses: map[string]queryResp{
				wantScopedBuild:   {status: http.StatusOK, result: `[]`},
				wantScopedRefresh: {status: http.StatusOK, result: `[]`},
				wantScopedUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`},
				wantScopedDevice:  {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`},
				wantGlobalUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"42"]}]`},
			},
			wantScopeStatus: aboutScopeMismatch,
			wantGlobalHits:  1,
			wantReachable:   true,
		},
		{
			name: "indeterminate when global up is also zero",
			responses: map[string]queryResp{
				wantScopedBuild:   {status: http.StatusOK, result: `[]`},
				wantScopedRefresh: {status: http.StatusOK, result: `[]`},
				wantScopedUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`},
				wantScopedDevice:  {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`},
				wantGlobalUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`},
			},
			wantScopeStatus: aboutScopeIndeterminate,
			wantGlobalHits:  1,
			wantReachable:   true,
		},
		{
			name: "matched when scoped up is positive even with partial-response warning",
			responses: map[string]queryResp{
				wantScopedBuild:   {status: http.StatusOK, result: `[]`},
				wantScopedRefresh: {status: http.StatusOK, result: `[]`},
				wantScopedUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"3"]}]`, warnings: []string{"partial response"}},
			},
			wantScopeStatus: aboutScopeMatched,
			wantGlobalHits:  0,
			wantReachable:   true,
		},
		{
			name: "metrics without up when scoped device count is positive even with partial-response warning",
			responses: map[string]queryResp{
				wantScopedBuild:   {status: http.StatusOK, result: `[]`},
				wantScopedRefresh: {status: http.StatusOK, result: `[]`},
				wantScopedUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`},
				wantScopedDevice:  {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"2"]}]`, warnings: []string{"partial response"}},
			},
			wantScopeStatus: aboutScopeMetricsWithoutUp,
			wantGlobalHits:  0,
			wantReachable:   true,
		},
		{
			name: "indeterminate when scoped up returns zero with partial-response warning",
			responses: map[string]queryResp{
				wantScopedBuild:   {status: http.StatusOK, result: `[]`},
				wantScopedRefresh: {status: http.StatusOK, result: `[]`},
				wantScopedUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`, warnings: []string{"partial response"}},
			},
			wantScopeStatus: aboutScopeIndeterminate,
			wantGlobalHits:  0,
			wantReachable:   true,
		},
		{
			name: "indeterminate when global probe returns warning or 403",
			responses: map[string]queryResp{
				wantScopedBuild:   {status: http.StatusOK, result: `[]`},
				wantScopedRefresh: {status: http.StatusOK, result: `[]`},
				wantScopedUp:      {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`},
				wantScopedDevice:  {status: http.StatusOK, result: `[{"metric":{},"value":[1700000000,"0"]}]`},
				wantGlobalUp:      {status: http.StatusForbidden},
			},
			wantScopeStatus: aboutScopeIndeterminate,
			wantGlobalHits:  1,
			wantReachable:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var targetHits, globalHits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/targets" {
					targetHits.Add(1)
					http.Error(w, "targets should be skipped in shared mode", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/status/buildinfo" {
					_, _ = io.WriteString(w, `{"status":"success","data":{"version":"2.55.0"}}`)
					return
				}
				if err := r.ParseForm(); err != nil || r.URL.Path != "/api/v1/query" {
					http.Error(w, "unexpected path", http.StatusBadRequest)
					return
				}
				q := r.Form.Get("query")
				if q == wantGlobalUp {
					globalHits.Add(1)
				}
				resp, ok := tc.responses[q]
				if !ok {
					t.Errorf("unexpected PromQL query: %s", q)
					http.Error(w, "unexpected query", http.StatusBadRequest)
					return
				}
				if resp.status != http.StatusOK {
					w.WriteHeader(resp.status)
					return
				}
				payload := map[string]any{
					"status": "success",
					"data": map[string]any{
						"resultType": "vector",
						"result":     json.RawMessage(resp.result),
					},
				}
				if len(resp.warnings) > 0 {
					payload["warnings"] = resp.warnings
				}
				_ = json.NewEncoder(w).Encode(payload)
			}))
			t.Cleanup(server.Close)

			client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{
				ExternalLabelMatchers: map[string]string{"env": "prod", "k8s_cluster": "east"},
			}, log.NewStdLogger(io.Discard))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
			svc := NewAboutService(client, nil, &aboutTestCluster{}, log.NewStdLogger(io.Discard))
			svc.now = func() time.Time { return now }

			reply := getAbout(t, svc)
			if targetHits.Load() != 0 {
				t.Fatalf("/api/v1/targets hit %d times in shared mode, want 0", targetHits.Load())
			}
			if reply.GetDeviceSources().GetExportersChecked() {
				t.Fatal("ExportersChecked should be false in shared mode")
			}
			if got := reply.GetDeviceSources().GetExportersSkippedReason(); got != aboutExportersSkippedShared {
				t.Fatalf("ExportersSkippedReason = %q, want %q", got, aboutExportersSkippedShared)
			}
			if got := reply.GetPrometheus().GetScopeStatus(); got != tc.wantScopeStatus {
				t.Fatalf("ScopeStatus = %q, want %q", got, tc.wantScopeStatus)
			}
			if reply.GetPrometheus().GetReachable() != tc.wantReachable {
				t.Fatalf("Reachable = %v, want %v", reply.GetPrometheus().GetReachable(), tc.wantReachable)
			}
			if globalHits.Load() != tc.wantGlobalHits {
				t.Fatalf("global probe hits = %d, want %d", globalHits.Load(), tc.wantGlobalHits)
			}

			// Verify short-TTL caching on global probe avoids redundant scans on immediate repeat.
			if tc.wantScopeStatus == aboutScopeMismatch {
				reply2 := getAbout(t, svc)
				if reply2.GetPrometheus().GetScopeStatus() != aboutScopeMismatch || globalHits.Load() != 1 {
					t.Fatalf("cached global probe failed: status=%q hits=%d", reply2.GetPrometheus().GetScopeStatus(), globalHits.Load())
				}
			}
		})
	}

	t.Run("header-only shared mode skips targets without scope check and reports unreachable accurately", func(t *testing.T) {
		dir := t.TempDir()
		headerFile := filepath.Join(dir, "tenant")
		if err := os.WriteFile(headerFile, []byte("tenant-east\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var targetHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/targets" {
				targetHits.Add(1)
			}
			http.Error(w, "down", http.StatusServiceUnavailable)
		}))
		t.Cleanup(server.Close)

		client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{
			Headers: map[string]string{"X-Scope-OrgID": headerFile},
		}, log.NewStdLogger(io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		svc := NewAboutService(client, nil, &aboutTestCluster{}, log.NewStdLogger(io.Discard))
		reply := getAbout(t, svc)
		if targetHits.Load() != 0 {
			t.Fatalf("/api/v1/targets hit %d times in header-only shared mode, want 0", targetHits.Load())
		}
		if reply.GetPrometheus().GetReachable() {
			t.Fatal("Reachable must be false when backend is down and targets check is skipped")
		}
		if reply.GetPrometheus().ScopeStatus != nil {
			t.Fatalf("header-only mode should omit ScopeStatus, got %q", reply.GetPrometheus().GetScopeStatus())
		}
		if got := reply.GetDeviceSources().GetExportersSkippedReason(); got != aboutExportersSkippedShared {
			t.Fatalf("ExportersSkippedReason = %q, want %q", got, aboutExportersSkippedShared)
		}
	})

	t.Run("global probe cache invalidates when custom header rotates", func(t *testing.T) {
		dir := t.TempDir()
		headerFile := filepath.Join(dir, "tenant")
		if err := os.WriteFile(headerFile, []byte("tenant-a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var globalHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/status/buildinfo" {
				_, _ = io.WriteString(w, `{"status":"success","data":{"version":"2.55.0"}}`)
				return
			}
			_ = r.ParseForm()
			q := r.Form.Get("query")
			val := "0"
			if q == wantGlobalUp {
				globalHits.Add(1)
				if r.Header.Get("X-Scope-OrgID") == "tenant-a" {
					val = "42"
				} else {
					val = "0"
				}
			}
			result := `[]`
			if q == wantScopedUp || q == wantScopedDevice || q == wantGlobalUp {
				result = `[{"metric":{},"value":[1700000000,"` + val + `"]}]`
			}
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":`+result+`}}`)
		}))
		t.Cleanup(server.Close)

		client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{
			ExternalLabelMatchers: map[string]string{"env": "prod", "k8s_cluster": "east"},
			Headers:               map[string]string{"X-Scope-OrgID": headerFile},
		}, log.NewStdLogger(io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		svc := NewAboutService(client, nil, &aboutTestCluster{}, log.NewStdLogger(io.Discard))
		svc.now = func() time.Time { return now }

		replyA := getAbout(t, svc)
		if got := replyA.GetPrometheus().GetScopeStatus(); got != aboutScopeMismatch {
			t.Fatalf("tenant-a ScopeStatus = %q, want %q", got, aboutScopeMismatch)
		}
		if err := os.WriteFile(headerFile, []byte("tenant-b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		replyB := getAbout(t, svc)
		if got := replyB.GetPrometheus().GetScopeStatus(); got != aboutScopeIndeterminate {
			t.Fatalf("tenant-b ScopeStatus = %q, want %q", got, aboutScopeIndeterminate)
		}
		if globalHits.Load() != 2 {
			t.Fatalf("global probe hits = %d, want 2 across tenant header rotation", globalHits.Load())
		}
	})

	t.Run("header pin failure skips all Prometheus requests and recovers cleanly", func(t *testing.T) {
		dir := t.TempDir()
		headerFile := filepath.Join(dir, "tenant")
		if err := os.WriteFile(headerFile, []byte("tenant-a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var promHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			promHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/status/buildinfo") {
				_, _ = io.WriteString(w, `{"status":"success","data":{"version":"2.53.0"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"1"]}]}}`)
		}))
		t.Cleanup(server.Close)

		client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{
			ExternalLabelMatchers: map[string]string{"env": "prod"},
			Headers:               map[string]string{"X-Scope-OrgID": headerFile},
		}, log.NewStdLogger(io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		svc := NewAboutService(
			client,
			nil,
			&aboutTestCluster{},
			log.NewStdLogger(io.Discard),
		)
		svc.now = func() time.Time { return now }

		// Make the header file unreadable/empty before calling GetAbout.
		if err := os.WriteFile(headerFile, []byte("   \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		failedReply := getAbout(t, svc)
		if promHits.Load() != 0 {
			t.Fatalf("Prometheus received %d requests while header pin failed, want 0", promHits.Load())
		}
		if failedReply.GetPrometheus().GetReachable() {
			t.Fatal("Prometheus.Reachable = true during header pin failure, want false")
		}
		if failedReply.GetPrometheus().GetScopeStatus() != aboutScopeIndeterminate {
			t.Fatalf("ScopeStatus = %q, want %q", failedReply.GetPrometheus().GetScopeStatus(), aboutScopeIndeterminate)
		}
		if failedReply.GetKubernetesVersion() != "v1.31.0" {
			t.Fatalf("KubernetesVersion = %q, want v1.31.0 preserved during header failure", failedReply.GetKubernetesVersion())
		}

		// Restore header file and confirm About recovers cleanly.
		if err := os.WriteFile(headerFile, []byte("tenant-b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		recovered := getAbout(t, svc)
		if promHits.Load() == 0 {
			t.Fatal("expected Prometheus queries after header file recovery")
		}
		if !recovered.GetPrometheus().GetReachable() {
			t.Fatal("Prometheus.Reachable = false after header recovery, want true")
		}
		if recovered.GetPrometheus().GetScopeStatus() != aboutScopeMatched {
			t.Fatalf("ScopeStatus = %q after recovery, want %q", recovered.GetPrometheus().GetScopeStatus(), aboutScopeMatched)
		}
	})

	t.Run("isPartial global probe zero is indeterminate and positive proves mismatch without caching", func(t *testing.T) {
		var globalVal atomic.Value
		globalVal.Store("0")
		var globalHits atomic.Int32

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			q := r.FormValue("query")
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/status/buildinfo") {
				_, _ = io.WriteString(w, `{"status":"success","data":{"version":"1.106.0"}}`)
				return
			}
			if q == wantGlobalUp {
				globalHits.Add(1)
				_, _ = io.WriteString(w, `{"status":"success","isPartial":true,"data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"`+globalVal.Load().(string)+`"]}]}}`)
				return
			}
			if q == wantScopedUp || q == wantScopedDevice {
				_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0"]}]}}`)
				return
			}
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		}))
		t.Cleanup(server.Close)

		client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{
			ExternalLabelMatchers: map[string]string{"env": "prod", "k8s_cluster": "east"},
		}, log.NewStdLogger(io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		svc := NewAboutService(client, nil, &aboutTestCluster{}, log.NewStdLogger(io.Discard))
		svc.now = func() time.Time { return now }

		if got := getAbout(t, svc).GetPrometheus().GetScopeStatus(); got != aboutScopeIndeterminate {
			t.Fatalf("isPartial zero global probe ScopeStatus = %q, want %q", got, aboutScopeIndeterminate)
		}
		globalVal.Store("5")
		if got := getAbout(t, svc).GetPrometheus().GetScopeStatus(); got != aboutScopeMismatch {
			t.Fatalf("isPartial positive global probe ScopeStatus = %q, want %q", got, aboutScopeMismatch)
		}
		// Incomplete positive result must not be cached.
		if got := getAbout(t, svc).GetPrometheus().GetScopeStatus(); got != aboutScopeMismatch {
			t.Fatalf("second isPartial positive global probe ScopeStatus = %q, want %q", got, aboutScopeMismatch)
		}
		if globalHits.Load() != 3 {
			t.Fatalf("global probe hits = %d, want 3 (incomplete responses must not cache)", globalHits.Load())
		}
	})

	t.Run("incomplete build info marks HAMi version unavailable without hiding components or reachability", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			result string
		}{
			{name: "empty partial vector", result: `[]`},
			{name: "non-empty partial vector", result: `[{"metric":{"version":"v2.11.1","revision":"abc123","job":"hami-scheduler","instance":"10.0.0.1:31993"},"value":[1700000000,"1"]}]`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path == "/api/v1/status/buildinfo" {
						_, _ = io.WriteString(w, `{"status":"success","data":{"version":"3.14.0","revision":"r","branch":"main","buildUser":"u","buildDate":"d","goVersion":"go1.26"}}`)
						return
					}
					q := r.FormValue("query")
					if strings.Contains(q, "hami_build_info") {
						_, _ = io.WriteString(w, `{"status":"success","isPartial":true,"data":{"resultType":"vector","result":`+tc.result+`}}`)
						return
					}
					if strings.Contains(q, "count(up") {
						_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"4"]}]}}`)
						return
					}
					_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
				}))
				t.Cleanup(server.Close)

				client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{
					ExternalLabelMatchers: map[string]string{"env": "prod", "k8s_cluster": "east"},
				}, log.NewStdLogger(io.Discard))
				if err != nil {
					t.Fatal(err)
				}
				svc := NewAboutService(
					client,
					nil,
					&aboutTestCluster{components: []*biz.HAMiComponent{
						{Name: "hami-scheduler", Namespace: "hami-system", Pods: 1, Ready: 1},
					}},
					log.NewStdLogger(io.Discard),
				)
				reply := getAbout(t, svc)
				if reply.GetHami().GetState() != hamiStateUnavailable {
					t.Fatalf("Hami.State = %q, want %q", reply.GetHami().GetState(), hamiStateUnavailable)
				}
				if len(reply.GetHami().GetComponents()) != 1 {
					t.Fatalf("Hami.Components = %d, want 1", len(reply.GetHami().GetComponents()))
				}
				if !reply.GetPrometheus().GetReachable() {
					t.Fatal("Prometheus.Reachable = false, want true")
				}
				if got := reply.GetPrometheus().GetScopeStatus(); got != aboutScopeMatched {
					t.Fatalf("ScopeStatus = %q, want %q", got, aboutScopeMatched)
				}
			})
		}
	})
}

type aboutTestSnapshotSource struct {
	snapshot resourceview.Snapshot
	err      error
}

func (s aboutTestSnapshotSource) Snapshot(context.Context) (resourceview.Snapshot, error) {
	return s.snapshot, s.err
}

func TestAboutUsesResourceInventoryAcceleratorNodesForKubelets(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	t.Cleanup(server.Close)

	client, err := prom.NewClient(server.URL, time.Second, prom.HTTPConfig{}, log.NewStdLogger(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	capOne := resource.MustParse("1")
	known := &obsv1.FieldState{State: resourceview.Known}
	svc := NewAboutService(
		client,
		resourceview.WithObservations(aboutTestSnapshotSource{
			snapshot: resourceview.Snapshot{
				Nodes: []resourceview.Node{
					{
						UID:        "n-1",
						Name:       "nvidia-0",
						SystemInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.31.0"},
						Resources: []resourceview.NodeResource{
							{Resource: "nvidia.com/gpu", Capacity: resourceview.Quantity{Value: &capOne, State: known}},
						},
					},
					{
						UID:        "n-2",
						Name:       "mthreads-0",
						SystemInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.31.0"},
						Resources: []resourceview.NodeResource{
							{Resource: "mthreads.com/vgpu", Capacity: resourceview.Quantity{Value: &capOne, State: known}},
						},
					},
					{
						UID:        "n-3",
						Name:       "mthreads-1",
						SystemInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.32.1"},
						Resources: []resourceview.NodeResource{
							{Resource: "mthreads.com/vgpu", Capacity: resourceview.Quantity{Value: &capOne, State: known}},
						},
					},
					{
						UID:        "n-4",
						Name:       "probe-no-gpu",
						SystemInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.30.0"},
					},
				},
			},
		}, nil),
		&aboutTestCluster{},
		log.NewStdLogger(io.Discard),
	)

	reply := getAbout(t, svc)
	if len(reply.GetKubelets()) != 2 {
		t.Fatalf("kubelets = %+v, want 2 version buckets from accelerator inventory", reply.GetKubelets())
	}
	if reply.GetKubelets()[0].GetVersion() != "v1.31.0" || reply.GetKubelets()[0].GetNodes() != 2 ||
		reply.GetKubelets()[1].GetVersion() != "v1.32.1" || reply.GetKubelets()[1].GetNodes() != 1 {
		t.Fatalf("unexpected kubelets = %+v", reply.GetKubelets())
	}
}
