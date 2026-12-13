package internal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/config"
	"github.com/go-kratos/kratos/v2/log"

	"vgpu/internal/data/prom"
)

func TestPrometheusBasicAuthConfigurationIsWiredEndToEnd(t *testing.T) {
	directory := t.TempDir()
	usernameFile := filepath.Join(directory, "username")
	passwordFile := filepath.Join(directory, "password")
	if err := os.WriteFile(usernameFile, []byte("metrics-user\n"), 0o600); err != nil {
		t.Fatalf("write username: %v", err)
	}
	if err := os.WriteFile(passwordFile, []byte("metrics-password\n"), 0o600); err != nil {
		t.Fatalf("write password: %v", err)
	}

	type credentials struct {
		username string
		password string
	}
	received := make(chan credentials, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		username, password, _ := req.BasicAuth()
		received <- credentials{username: username, password: password}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	t.Cleanup(server.Close)

	configPath := filepath.Join(directory, "config.yaml")
	config := fmt.Sprintf(`prometheus:
  address: %q
  timeout: 1s
  basic_auth:
    username_file: %q
    password_file: %q
`, server.URL, usernameFile, passwordFile)
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	bootstrap, err := NewConfig(configPath)
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}
	client := NewPromClient(bootstrap, log.NewStdLogger(io.Discard))
	if _, err := client.Instant(context.Background(), prom.Series("up"), time.Now()); err != nil {
		t.Fatalf("query Prometheus: %v", err)
	}
	if got := <-received; got.username != "metrics-user" || got.password != "metrics-password" {
		t.Fatalf("basic auth credentials = %#v, want metrics-user/metrics-password", got)
	}
}

func TestNewConfigAndPromClientLoadExternalLabelMatchersAndHeaders(t *testing.T) {
	dir := t.TempDir()
	headerFile := filepath.Join(dir, "header-0")
	if err := os.WriteFile(headerFile, []byte("tenant-sh-01\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gotHeader := make(chan string, 1)
	gotQuery := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := req.ParseForm(); err != nil {
			t.Error(err)
		}
		gotHeader <- req.Header.Get("X-Scope-OrgID")
		gotQuery <- req.Form.Get("query")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	t.Cleanup(server.Close)

	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := fmt.Sprintf(`server:
  http:
    addr: 0.0.0.0:8000
    timeout: "${exporter.timeout}"
exporter:
  timeout: 60s
prometheus:
  address: %q
  timeout: 5s
  external_label_matchers:
    "TRUE": "yes"
    "env": "prod"
    "k8s_cluster": "sh-01"
    "null": "literal-null"
    "ref": "${prometheus.timeout}"
    "zone": "region-${site:west}"
  headers:
    "X-Scope-OrgID":
      value_file: %q
`, server.URL, headerFile)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	bc, err := NewConfig(cfgPath)
	if err != nil {
		t.Fatalf("NewConfig failed: %v", err)
	}
	if got := bc.GetServer().GetHttp().GetTimeout().AsDuration(); got != time.Minute {
		t.Fatalf("server.http.timeout = %v, want %v", got, time.Minute)
	}
	gotMatchers := bc.GetPrometheus().GetExternalLabelMatchers()
	if gotMatchers["env"] != "prod" ||
		gotMatchers["k8s_cluster"] != "sh-01" ||
		gotMatchers["TRUE"] != "yes" ||
		gotMatchers["null"] != "literal-null" ||
		gotMatchers["ref"] != "${prometheus.timeout}" ||
		gotMatchers["zone"] != "region-${site:west}" {
		t.Fatalf("loaded external_label_matchers = %v", gotMatchers)
	}
	if got := bc.GetPrometheus().GetHeaders()["X-Scope-OrgID"].GetValueFile(); got != headerFile {
		t.Fatalf("loaded header value_file = %q, want %q", got, headerFile)
	}

	client := NewPromClient(bc, log.NewStdLogger(io.Discard))
	if _, err := client.Instant(context.Background(), prom.Series("up"), time.Unix(1700000000, 0)); err != nil {
		t.Fatalf("Instant failed: %v", err)
	}
	if h := <-gotHeader; h != "tenant-sh-01" {
		t.Fatalf("X-Scope-OrgID header = %q, want %q", h, "tenant-sh-01")
	}
	wantQuery := `up{TRUE="yes",env="prod",k8s_cluster="sh-01",null="literal-null",ref="${prometheus.timeout}",zone="region-${site:west}"}`
	if q := <-gotQuery; q != wantQuery {
		t.Fatalf("query = %q, want %q", q, wantQuery)
	}
}

func TestNewConfigParsesExternalMatchersFromSingleSnapshot(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := `prometheus:
  address: "http://127.0.0.1:9090"
  timeout: 5s
  external_label_matchers:
    cluster: "prod-${site}"
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	bc, err := NewConfig(cfgPath)
	if err != nil {
		t.Fatalf("NewConfig failed: %v", err)
	}
	if got := bc.GetPrometheus().GetExternalLabelMatchers()["cluster"]; got != "prod-${site}" {
		t.Fatalf("cluster matcher = %q, want literal prod-${site}", got)
	}

	// Simulate a second read returning an empty snapshot without matchers;
	// loadLiteralExternalLabelMatchers must fail instead of clearing matchers.
	var reads atomic.Int32
	switchingSource := &countingConfigSource{
		first:  []*config.KeyValue{{Key: cfgPath, Format: "yaml", Value: []byte(cfgYAML)}},
		second: []*config.KeyValue{{Key: cfgPath, Format: "yaml", Value: []byte("prometheus:\n  address: http://127.0.0.1:9090\n")}},
		reads:  &reads,
	}
	if _, err := loadLiteralExternalLabelMatchers(switchingSource); err == nil {
		t.Fatal("expected literal decode error when external_label_matchers is absent")
	}
}

type countingConfigSource struct {
	first  []*config.KeyValue
	second []*config.KeyValue
	reads  *atomic.Int32
}

func (s *countingConfigSource) Load() ([]*config.KeyValue, error) {
	if s.reads.Add(1) == 1 {
		return s.second, nil
	}
	return s.first, nil
}

func (s *countingConfigSource) Watch() (config.Watcher, error) {
	return noopConfigWatcher{}, nil
}

func TestStaticConfigWatcherExitsCleanlyWithoutSpinning(t *testing.T) {
	if kvs, err := (noopConfigWatcher{}).Next(); !errors.Is(err, context.Canceled) || kvs != nil {
		t.Fatalf("noopConfigWatcher.Next() = (%v, %v), want (nil, context.Canceled)", kvs, err)
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := `prometheus:
  address: "http://127.0.0.1:9090"
  timeout: 5s
  external_label_matchers:
    cluster: "prod"
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfig(cfgPath); err != nil {
		t.Fatalf("NewConfig failed: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		if !bytes.Contains(buf[:n], []byte("github.com/go-kratos/kratos/v2/config.(*config).watch(")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("kratos config watcher goroutine remained active after NewConfig returned")
		}
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}
}
