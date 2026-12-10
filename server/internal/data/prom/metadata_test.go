package prom

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
)

func TestBackendInfoIdentifiesPrometheusWithoutVMUIProbe(t *testing.T) {
	tests := []struct {
		name        string
		buildinfo   string
		wantVersion string
	}{
		{
			name:        "prometheus 3.14.0",
			buildinfo:   `{"status":"success","data":{"version":"3.14.0","revision":"d7598b7141418fa35be2b5ec5d0fefb634199610","branch":"HEAD","buildUser":"root@host","buildDate":"20260817-16:49:19","goVersion":"go1.26.6"}}`,
			wantVersion: "3.14.0",
		},
		{
			name:        "prometheus 2.24.0 with native fields",
			buildinfo:   `{"status":"success","data":{"version":"2.24.0","revision":"02e9f2f","branch":"HEAD","goVersion":"go1.15.6"}}`,
			wantVersion: "2.24.0",
		},
		{
			name:        "prometheus release candidate",
			buildinfo:   `{"status":"success","data":{"version":"3.0.0-rc.0","revision":"abcdef0","goVersion":"go1.26.6"}}`,
			wantVersion: "3.0.0-rc.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var vmuiHits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/status/buildinfo":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tt.buildinfo)
				case "/vmui/config.json":
					vmuiHits.Add(1)
					http.NotFound(w, r)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			client := newTestClient(t, server.URL, TLSConfig{})
			got, err := client.BackendInfo(context.Background())
			if err != nil {
				t.Fatalf("BackendInfo() error = %v", err)
			}
			if got.Kind != BackendKindPrometheus || got.Version != tt.wantVersion {
				t.Fatalf("BackendInfo() = %+v, want kind=%q version=%q", got, BackendKindPrometheus, tt.wantVersion)
			}
			if vmuiHits.Load() != 0 {
				t.Fatalf("expected 0 /vmui/config.json requests for confirmed Prometheus, got %d", vmuiHits.Load())
			}
		})
	}
}

func TestBackendInfoLeavesThanosCortexMimirAndUnversionedBuildsNeutralWithoutVMUIProbe(t *testing.T) {
	tests := []struct {
		name      string
		buildinfo string
	}{
		{
			name:      "thanos query 0.x",
			buildinfo: `{"status":"success","data":{"version":"0.42.5","revision":"4f05efeeadbacdc6552d68ef0850b40317109b4f","branch":"HEAD","buildUser":"root@d3becf44eae0","buildDate":"20261027-10:29:31","goVersion":"go1.26.10"}}`,
		},
		{
			name:      "cortex 1.x",
			buildinfo: `{"status":"success","data":{"version":"1.19.0","revision":"1234abcd","branch":"master","goVersion":"go1.23.4"}}`,
		},
		{
			name:      "mimir explicit application field",
			buildinfo: `{"status":"success","data":{"version":"2.14.0","revision":"abc123","branch":"main","goVersion":"go1.22.5","application":"Grafana Mimir"}}`,
		},
		{
			name:      "empty version with native build fields",
			buildinfo: `{"status":"success","data":{"version":"","revision":"abcdef0","goVersion":"go1.26.6"}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var vmuiHits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/status/buildinfo":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tt.buildinfo)
				case "/vmui/config.json":
					vmuiHits.Add(1)
					_, _ = io.WriteString(w, `{"version":"v1.155.0","license":{"type":"opensource"},"vmalert":{"enabled":false}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			client := newTestClient(t, server.URL, TLSConfig{})
			got, err := client.BackendInfo(context.Background())
			if err != nil {
				t.Fatalf("BackendInfo() error = %v, want nil (endpoint succeeded)", err)
			}
			if got != (BackendInfo{}) {
				t.Fatalf("BackendInfo() = %+v, want neutral unknown backend", got)
			}
			if vmuiHits.Load() != 0 {
				t.Fatalf("expected 0 /vmui/config.json probes for %s, got %d", tt.name, vmuiHits.Load())
			}
		})
	}
}

func TestBackendInfoIdentifiesVictoriaMetricsSingleAndCluster(t *testing.T) {
	tests := []struct {
		name        string
		baseSuffix  string
		wantBuild   string
		wantVMUI    string
		vmuiBody    string
		wantVersion string
	}{
		{
			name:        "single-node root",
			baseSuffix:  "",
			wantBuild:   "/api/v1/status/buildinfo",
			wantVMUI:    "/vmui/config.json",
			vmuiBody:    `{"version":"v1.155.0","license":{"type":"opensource"},"vmalert":{"enabled":false}}`,
			wantVersion: "v1.155.0",
		},
		{
			name:        "cluster vmselect behind prefix and query",
			baseSuffix:  "/proxy/select/42:7/prometheus/?route=x",
			wantBuild:   "/proxy/select/42:7/prometheus/api/v1/status/buildinfo?route=x",
			wantVMUI:    "/proxy/select/42:7/prometheus/vmui/config.json?route=x",
			vmuiBody:    `{"version":"v1.155.0-cluster","license":{"type":"enterprise"},"vmalert":{"enabled":true}}`,
			wantVersion: "v1.155.0-cluster",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotBuildURI, gotVMUIURI string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/api/v1/status/buildinfo"):
					gotBuildURI = r.URL.RequestURI()
					_, _ = io.WriteString(w, `{"status":"success","data":{"version":"2.24.0"}}`)
				case strings.HasSuffix(r.URL.Path, "/vmui/config.json"):
					gotVMUIURI = r.URL.RequestURI()
					_, _ = io.WriteString(w, tt.vmuiBody)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			client := newTestClient(t, server.URL+tt.baseSuffix, TLSConfig{})
			got, err := client.BackendInfo(context.Background())
			if err != nil {
				t.Fatalf("BackendInfo() error = %v", err)
			}
			if got.Kind != BackendKindVictoriaMetrics || got.Version != tt.wantVersion {
				t.Fatalf("BackendInfo() = %+v, want kind=%q version=%q", got, BackendKindVictoriaMetrics, tt.wantVersion)
			}
			if gotBuildURI != tt.wantBuild || gotVMUIURI != tt.wantVMUI {
				t.Fatalf("URIs = (%q, %q), want (%q, %q)", gotBuildURI, gotVMUIURI, tt.wantBuild, tt.wantVMUI)
			}
		})
	}
}

func TestBackendInfoBuildInfoAllowsSameOriginRedirectsAndBlocksCrossOrigin(t *testing.T) {
	var otherOriginHits atomic.Int32
	otherOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherOriginHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"version":"3.14.0","revision":"abc"}}`)
	}))
	t.Cleanup(otherOrigin.Close)

	for _, code := range []int{http.StatusMovedPermanently, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var authOnFinal atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/status/buildinfo":
					http.Redirect(w, r, "/api/v1/status/buildinfo/", code)
				case "/api/v1/status/buildinfo/":
					if r.Header.Get("Authorization") == "Bearer same-origin-token" {
						authOnFinal.Add(1)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"status":"success","data":{"version":"3.14.0","revision":"d7598b7"}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			client, err := NewClient(server.URL, time.Second, HTTPConfig{LegacyAuthorization: "Bearer same-origin-token"}, log.NewStdLogger(io.Discard))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			got, err := client.BackendInfo(context.Background())
			if err != nil {
				t.Fatalf("same-origin %d buildinfo redirect failed: %v", code, err)
			}
			if got.Kind != BackendKindPrometheus || got.Version != "3.14.0" {
				t.Fatalf("BackendInfo() = %+v, want prometheus 3.14.0", got)
			}
			if authOnFinal.Load() != 1 {
				t.Fatalf("expected Authorization header on redirected same-origin hop, got %d", authOnFinal.Load())
			}
		})
	}

	t.Run("cross-origin buildinfo redirect is rejected without forwarding", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, otherOrigin.URL+"/api/v1/status/buildinfo", http.StatusFound)
		}))
		t.Cleanup(server.Close)

		for _, auth := range []string{"", "Bearer cross-origin-secret"} {
			client, err := NewClient(server.URL, time.Second, HTTPConfig{LegacyAuthorization: auth}, log.NewStdLogger(io.Discard))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			if got, err := client.BackendInfo(context.Background()); err == nil || got != (BackendInfo{}) {
				t.Fatalf("cross-origin redirect (auth=%t): got (%+v, %v), want error", auth != "", got, err)
			}
		}
		if otherOriginHits.Load() != 0 {
			t.Fatalf("cross-origin buildinfo redirect reached external server (%d hits)", otherOriginHits.Load())
		}
	})
}

func TestBackendInfoTreatsFailedOrInvalidVMUIProbeAsUnknownWithoutError(t *testing.T) {
	redirectTargetHits := atomic.Int32{}
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"version":"v1.155.0","license":{"type":"opensource"},"vmalert":{"enabled":false}}`)
	}))
	t.Cleanup(redirectTarget.Close)

	tests := []struct {
		name        string
		vmuiHandler func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "not found",
			vmuiHandler: func(w http.ResponseWriter, _ *http.Request) {
				http.NotFound(w, nil)
			},
		},
		{
			name: "forbidden",
			vmuiHandler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusForbidden)
			},
		},
		{
			name: "cross-origin redirect not followed",
			vmuiHandler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, redirectTarget.URL+"/vmui/config.json", http.StatusFound)
			},
		},
		{
			name: "same-origin redirect not followed",
			vmuiHandler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/other/vmui/config.json", http.StatusFound)
			},
		},
		{
			name: "html instead of json",
			vmuiHandler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, `<html><body>login</body></html>`)
			},
		},
		{
			name: "missing license type",
			vmuiHandler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"version":"v1.155.0","license":{},"vmalert":{"enabled":false}}`)
			},
		},
		{
			name: "missing vmalert enabled",
			vmuiHandler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"version":"v1.155.0","license":{"type":"opensource"}}`)
			},
		},
		{
			name: "null vmalert enabled",
			vmuiHandler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"version":"v1.155.0","license":{"type":"opensource"},"vmalert":{"enabled":null}}`)
			},
		},
		{
			name: "oversized response",
			vmuiHandler: func(w http.ResponseWriter, _ *http.Request) {
				pad := strings.Repeat(" ", int(maxMetadataResponseBytes))
				_, _ = io.WriteString(w, `{"version":"v1.155.0","license":{"type":"opensource"},"vmalert":{"enabled":false},"pad":"`+pad+`"}`)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var authSeen atomic.Int32
			var sameOriginRedirectTargetHits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer metadata-token" {
					authSeen.Add(1)
				}
				switch r.URL.Path {
				case "/api/v1/status/buildinfo":
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"status":"success","data":{"version":"2.24.0"}}`)
				case "/vmui/config.json":
					tt.vmuiHandler(w, r)
				case "/other/vmui/config.json":
					sameOriginRedirectTargetHits.Add(1)
					_, _ = io.WriteString(w, `{"version":"v1.155.0","license":{"type":"opensource"},"vmalert":{"enabled":false}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			client, err := NewClient(server.URL, time.Second, HTTPConfig{LegacyAuthorization: "Bearer metadata-token"}, log.NewStdLogger(io.Discard))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			got, err := client.BackendInfo(context.Background())
			if err != nil {
				t.Fatalf("BackendInfo() error = %v, want nil (buildinfo succeeded)", err)
			}
			if got != (BackendInfo{}) {
				t.Fatalf("BackendInfo() = %+v, want empty unknown backend (must not leak stub version)", got)
			}
			if authSeen.Load() != 2 {
				t.Fatalf("expected Authorization header on buildinfo + vmui requests, got %d", authSeen.Load())
			}
			if sameOriginRedirectTargetHits.Load() != 0 {
				t.Fatalf("vmui probe followed same-origin redirect (%d hits)", sameOriginRedirectTargetHits.Load())
			}
		})
	}
	if redirectTargetHits.Load() != 0 {
		t.Fatalf("metadata probe followed a redirect to another origin (%d hits)", redirectTargetHits.Load())
	}
}

func TestBackendInfoReturnsErrorWhenBuildInfoFailsAndSkipsVMUIProbe(t *testing.T) {
	tests := []struct {
		name      string
		handler   func(w http.ResponseWriter, r *http.Request)
		wantError error
	}{
		{
			name: "http 503",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "down", http.StatusServiceUnavailable)
			},
		},
		{
			name: "status error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"status":"error","error":"disabled"}`)
			},
		},
		{
			name: "oversized buildinfo",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"status":"success","data":{"version":"`+strings.Repeat("x", int(maxMetadataResponseBytes)+32)+`"}}`)
			},
			wantError: ErrResponseTooLarge,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var vmuiHits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/vmui/config.json" {
					vmuiHits.Add(1)
					w.WriteHeader(http.StatusOK)
					return
				}
				tt.handler(w, r)
			}))
			t.Cleanup(server.Close)

			client := newTestClient(t, server.URL, TLSConfig{})
			got, err := client.BackendInfo(context.Background())
			if err == nil {
				t.Fatalf("BackendInfo() = %+v, want error", got)
			}
			if tt.wantError != nil && !errors.Is(err, tt.wantError) {
				t.Fatalf("BackendInfo() error = %v, want %v", err, tt.wantError)
			}
			if got != (BackendInfo{}) {
				t.Fatalf("BackendInfo() = %+v, want empty on error", got)
			}
			if vmuiHits.Load() != 0 {
				t.Fatalf("expected 0 /vmui/config.json probes when buildinfo fails, got %d", vmuiHits.Load())
			}
		})
	}
}
