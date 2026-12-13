package prom

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
)

func TestInstantAndRangeEnforceScopeAndPreserveWarnings(t *testing.T) {
	gotQueries := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := req.ParseForm(); err != nil {
			t.Error(err)
		}
		gotQueries <- req.Form.Get("query")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(req.URL.Path, "/query_range") {
			_, _ = fmt.Fprint(w, `{"status":"success","warnings":["partial response from store"],"data":{"resultType":"matrix","result":[]}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"status":"success","warnings":["store-a unavailable"],"data":{"resultType":"vector","result":[]}}`)
	}))
	t.Cleanup(server.Close)

	client, err := NewClient(server.URL, time.Second, HTTPConfig{
		ExternalLabelMatchers: map[string]string{
			"env":         "prod",
			"k8s_cluster": "sh-01",
		},
	}, log.DefaultLogger)
	if err != nil {
		t.Fatal(err)
	}
	if client.Scope().IsZero() || !client.IsSharedMode() {
		t.Fatalf("unexpected client scope/shared state: scope=%v shared=%v", client.Scope(), client.IsSharedMode())
	}

	instantExpr := Count(Series("up"))
	res, err := client.Instant(context.Background(), instantExpr, time.Unix(1700000000, 0))
	if err != nil {
		t.Fatalf("Instant failed: %v", err)
	}
	if _, ok := res.Value.(model.Vector); !ok {
		t.Fatalf("expected vector result, got %T", res.Value)
	}
	if len(res.Warnings) != 1 || res.Warnings[0] != "store-a unavailable" {
		t.Fatalf("Warnings = %v, want [store-a unavailable]", res.Warnings)
	}
	if q := <-gotQueries; q != `count(up{env="prod",k8s_cluster="sh-01"})` {
		t.Fatalf("instant query = %q", q)
	}

	rangeExpr := Avg(Series("hami_webui_device_utilization_ratio", Eq("device_kind", "physical")))
	rangeRes, err := client.Range(context.Background(), rangeExpr, v1.Range{
		Start: time.Unix(1700000000, 0),
		End:   time.Unix(1700000600, 0),
		Step:  time.Minute,
	})
	if err != nil {
		t.Fatalf("Range failed: %v", err)
	}
	if len(rangeRes.Warnings) != 1 || rangeRes.Warnings[0] != "partial response from store" {
		t.Fatalf("Range Warnings = %v", rangeRes.Warnings)
	}
	if q := <-gotQueries; q != `avg(hami_webui_device_utilization_ratio{env="prod",k8s_cluster="sh-01",device_kind="physical"})` {
		t.Fatalf("range query = %q", q)
	}

	// Invalid expression fails at render time without sending an HTTP request.
	if !(Expr{}).IsZero() {
		t.Fatal("expected zero Expr.IsZero() == true")
	}
	if _, err := client.Instant(context.Background(), Expr{}, time.Now()); err == nil {
		t.Fatal("expected error for zero Expr")
	}
	if len(gotQueries) != 0 {
		t.Fatal("zero Expr unexpectedly hit server")
	}
	if !client.IsSharedMode() {
		t.Fatal("expected IsSharedMode() == true when scope is configured")
	}
}

func TestIsSharedModeAndProbeGlobalUpCount(t *testing.T) {
	dir := t.TempDir()
	headerFile := filepath.Join(dir, "tenant")
	if err := os.WriteFile(headerFile, []byte("tenant-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gotQuery := make(chan string, 4)
	gotHeader := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := req.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
			return
		}
		gotQuery <- req.Form.Get("query")
		gotHeader <- req.Header.Get("X-Scope-OrgID")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"7"]}]},"warnings":["partial store"]}`)
	}))
	t.Cleanup(server.Close)

	plainClient, err := NewClient(server.URL, time.Second, HTTPConfig{}, log.DefaultLogger)
	if err != nil {
		t.Fatal(err)
	}
	if plainClient.IsSharedMode() {
		t.Fatal("plain client should not be in shared mode")
	}

	headerOnlyClient, err := NewClient(server.URL, time.Second, HTTPConfig{
		Headers: map[string]string{"X-Scope-OrgID": headerFile},
	}, log.DefaultLogger)
	if err != nil {
		t.Fatal(err)
	}
	if !headerOnlyClient.IsSharedMode() {
		t.Fatal("header-only client must be in shared mode")
	}

	scopedClient, err := NewClient(server.URL, time.Second, HTTPConfig{
		ExternalLabelMatchers: map[string]string{"k8s_cluster": "east"},
		Headers:               map[string]string{"X-Scope-OrgID": headerFile},
	}, log.DefaultLogger)
	if err != nil {
		t.Fatal(err)
	}
	count, incomplete, err := scopedClient.ProbeGlobalUpCount(context.Background())
	if err != nil {
		t.Fatalf("ProbeGlobalUpCount failed: %v", err)
	}
	if count != 7 {
		t.Fatalf("ProbeGlobalUpCount = %v, want 7", count)
	}
	if !incomplete {
		t.Fatal("ProbeGlobalUpCount incomplete = false, want true when upstream returned warnings")
	}
	if q := <-gotQuery; q != "count(up) or vector(0)" {
		t.Fatalf("ProbeGlobalUpCount query = %q, want %q", q, "count(up) or vector(0)")
	}
	if h := <-gotHeader; h != "tenant-a" {
		t.Fatalf("ProbeGlobalUpCount header = %q, want %q", h, "tenant-a")
	}
}

func TestCustomHeadersLoadFromFileRotateAndNeverLeakValues(t *testing.T) {
	dir := t.TempDir()
	headerFile := filepath.Join(dir, "tenant")
	const initialSecret = "tenant-secret-alpha"
	const rotatedSecret = "tenant-secret-beta"
	if err := os.WriteFile(headerFile, []byte(initialSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	received := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		received <- req.Header.Get("X-Scope-OrgID")
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/api/v1/query":
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		case "/api/v1/status/buildinfo":
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"version":"2.53.0","revision":"abc"}}`)
		case "/api/v1/targets":
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"activeTargets":[]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client, err := NewClient(server.URL, time.Second, HTTPConfig{
		Headers: map[string]string{"X-Scope-OrgID": headerFile},
	}, log.DefaultLogger)
	if err != nil {
		t.Fatalf("NewClient with custom header failed: %v", err)
	}
	if !client.IsSharedMode() {
		t.Fatal("IsSharedMode() = false, want true")
	}

	if _, err := client.Instant(context.Background(), Series("up"), time.Unix(1700000000, 0)); err != nil {
		t.Fatalf("Instant failed: %v", err)
	}
	if got := <-received; got != initialSecret {
		t.Fatalf("query header = %q, want %q", got, initialSecret)
	}

	if info, err := client.BackendInfo(context.Background()); err != nil || info.Kind != BackendKindPrometheus {
		t.Fatalf("BackendInfo = %+v, %v", info, err)
	}
	if got := <-received; got != initialSecret {
		t.Fatalf("buildinfo header = %q, want %q", got, initialSecret)
	}

	// Simulate Kubernetes Secret rotation on disk.
	if err := os.WriteFile(headerFile, []byte("  "+rotatedSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.WalkActiveTargets(context.Background(), func(v1.ActiveTarget) {}); err != nil {
		t.Fatalf("WalkActiveTargets failed: %v", err)
	}
	if got := <-received; got != rotatedSecret {
		t.Fatalf("rotated targets header = %q, want %q", got, rotatedSecret)
	}

	// Rotating to whitespace-only or multi-line must fail locally before contacting upstream.
	if err := os.WriteFile(headerFile, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Instant(context.Background(), Series("up"), time.Unix(1700000000, 0)); err == nil {
		t.Fatal("expected error after header file rotated to whitespace")
	}
	if len(received) != 0 {
		t.Fatal("empty rotated header unexpectedly reached upstream")
	}

	const multilineRotated = "rotated-secret-line-1\nrotated-secret-line-2"
	if err := os.WriteFile(headerFile, []byte(multilineRotated), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = client.Instant(context.Background(), Series("up"), time.Unix(1700000000, 0))
	if err == nil {
		t.Fatal("expected error after header file rotated to multiline")
	}
	if strings.Contains(err.Error(), "rotated-secret-line-1") || len(received) != 0 {
		t.Fatalf("multiline rotated header leaked or reached upstream: %v", err)
	}

	for _, invalid := range []string{"secret-\x00-ctrl", "group\tblue"} {
		if err := os.WriteFile(headerFile, []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = client.Instant(context.Background(), Series("up"), time.Unix(1700000000, 0))
		if err == nil {
			t.Fatalf("expected error after header file rotated to control characters %q", invalid)
		}
		if strings.Contains(err.Error(), "secret-") || strings.Contains(err.Error(), "group") || len(received) != 0 {
			t.Fatalf("control-char header leaked or reached upstream: %v", err)
		}
	}

	// Deleting the file returns an error without leaking any secret value.
	if err := os.Remove(headerFile); err != nil {
		t.Fatal(err)
	}
	_, err = client.Instant(context.Background(), Series("up"), time.Unix(1700000000, 0))
	if err == nil {
		t.Fatal("expected error after header file removal")
	}
	if strings.Contains(err.Error(), initialSecret) || strings.Contains(err.Error(), rotatedSecret) {
		t.Fatalf("error leaked secret value: %v", err)
	}
}

func TestCustomHeadersValidation(t *testing.T) {
	dir := t.TempDir()
	validFile := filepath.Join(dir, "valid")
	emptyFile := filepath.Join(dir, "empty")
	multilineFile := filepath.Join(dir, "multiline")
	const multilineSecret = "secret-line-1\nsecret-line-2"
	if err := os.WriteFile(validFile, []byte("tenant-a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyFile, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(multilineFile, []byte(multilineSecret), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		headers map[string]string
	}{
		{name: "reserved Authorization", headers: map[string]string{"Authorization": validFile}},
		{name: "reserved Host", headers: map[string]string{"Host": validFile}},
		{name: "reserved Transfer-Encoding", headers: map[string]string{"Transfer-Encoding": validFile}},
		{name: "reserved Upgrade", headers: map[string]string{"Upgrade": validFile}},
		{name: "reserved Proxy-Authorization", headers: map[string]string{"Proxy-Authorization": validFile}},
		{name: "invalid header name with space", headers: map[string]string{"X-Bad Header": validFile}},
		{name: "invalid header name with colon", headers: map[string]string{"X-Bad:Header": validFile}},
		{name: "case-insensitive duplicate", headers: map[string]string{"X-Scope-OrgID": validFile, "x-scope-orgid": validFile}},
		{name: "missing file path", headers: map[string]string{"X-Scope-OrgID": ""}},
		{name: "nonexistent file", headers: map[string]string{"X-Scope-OrgID": filepath.Join(dir, "missing")}},
		{name: "empty file value", headers: map[string]string{"X-Scope-OrgID": emptyFile}},
		{name: "multiline file value", headers: map[string]string{"X-Scope-OrgID": multilineFile}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewClient("http://127.0.0.1:9090", time.Second, HTTPConfig{Headers: tc.headers}, log.DefaultLogger)
			if err == nil {
				t.Fatalf("NewClient(%v) unexpectedly succeeded", tc.headers)
			}
			if strings.Contains(err.Error(), "secret-line-1") || strings.Contains(err.Error(), "tenant-a") {
				t.Fatalf("validation error leaked header value: %v", err)
			}
		})
	}
}

func TestCredentialOriginGuardEnforcesHeadersMTLSAndTenantPathPrefix(t *testing.T) {
	dir := t.TempDir()
	headerFile := filepath.Join(dir, "tenant")
	const secretTenant = "tenant-123-secret"
	if err := os.WriteFile(headerFile, []byte(secretTenant), 0o600); err != nil {
		t.Fatal(err)
	}

	var leaked atomic.Int32
	otherOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Scope-OrgID") != "" {
			leaked.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(otherOrigin.Close)

	var wrongPrefixHits atomic.Int32
	var rightPrefixHits atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/select/123/prometheus/api/v1/query":
			if req.Header.Get("X-Scope-OrgID") != secretTenant {
				t.Errorf("missing tenant header on primary path")
			}
			// Canonical trailing-slash redirect inside the same tenant prefix is allowed.
			http.Redirect(w, req, "/select/123/prometheus/api/v1/query/", http.StatusTemporaryRedirect)
		case "/select/123/prometheus/api/v1/query/":
			rightPrefixHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		case "/select/123/prometheus/api/v1/targets":
			// Redirecting to a sibling tenant prefix on the SAME origin must be blocked.
			http.Redirect(w, req, "/select/456/prometheus/api/v1/targets", http.StatusFound)
		case "/select/456/prometheus/api/v1/targets":
			wrongPrefixHits.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/select/123/prometheus/api/v1/query_range":
			// Cross-origin redirect must be blocked for header-only config.
			http.Redirect(w, req, otherOrigin.URL+"/api/v1/query_range", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(gateway.Close)

	client, err := NewClient(gateway.URL+"/select/123/prometheus", time.Second, HTTPConfig{
		Headers: map[string]string{"X-Scope-OrgID": headerFile},
	}, log.DefaultLogger)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := client.Instant(context.Background(), Series("up"), time.Unix(1700000000, 0)); err != nil {
		t.Fatalf("same-prefix canonical redirect should succeed: %v", err)
	}
	if rightPrefixHits.Load() != 1 {
		t.Fatalf("rightPrefixHits = %d, want 1", rightPrefixHits.Load())
	}

	if err := client.WalkActiveTargets(context.Background(), func(v1.ActiveTarget) {}); err == nil {
		t.Fatal("redirect to different tenant prefix unexpectedly succeeded")
	}
	if wrongPrefixHits.Load() != 0 {
		t.Fatalf("credentials reached different tenant prefix %d times", wrongPrefixHits.Load())
	}

	if _, err := client.Range(context.Background(), Series("up"), v1.Range{
		Start: time.Unix(1700000000, 0),
		End:   time.Unix(1700000060, 0),
		Step:  time.Minute,
	}); err == nil {
		t.Fatal("cross-origin redirect with custom header unexpectedly succeeded")
	}
	if leaked.Load() != 0 {
		t.Fatalf("custom header leaked to other origin %d times", leaked.Load())
	}

	// Path traversal attempts (including double-encoded segments) must be rejected.
	var doubleEncodedHits atomic.Int32
	doubleEncodedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/select/123/prometheus/api/v1/query" {
			http.Redirect(w, req, "/select/123/prometheus/%252e%252e/%252e%252e/456/prometheus/api/v1/query", http.StatusFound)
			return
		}
		doubleEncodedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(doubleEncodedServer.Close)
	doubleEncodedClient, err := NewClient(doubleEncodedServer.URL+"/select/123/prometheus", time.Second, HTTPConfig{
		Headers: map[string]string{"X-Scope-OrgID": headerFile},
	}, log.DefaultLogger)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doubleEncodedClient.Instant(context.Background(), Series("up"), time.Unix(1700000000, 0)); err == nil {
		t.Fatal("double-encoded traversal redirect unexpectedly succeeded")
	}
	if doubleEncodedHits.Load() != 0 {
		t.Fatalf("double-encoded traversal redirect leaked header %d times", doubleEncodedHits.Load())
	}

	originURL, _ := url.Parse("https://metrics.example.net/select/123/prometheus")
	for _, raw := range []string{
		"https://metrics.example.net/select/123/prometheus/../456/prometheus/api/v1/query",
		"https://metrics.example.net/select/123/prometheus/%252e%252e/%252e%252e/456/prometheus/api/v1/query",
		"https://metrics.example.net/select/123/prometheus-evil/api/v1/query",
		"https://metrics.example.net/api/v1/query",
	} {
		target, _ := url.Parse(raw)
		if sameOriginAndPrefix(originURL, target) {
			t.Fatalf("sameOriginAndPrefix unexpectedly allowed %q", raw)
		}
	}
}

func TestMTLSOnlyEnablesCredentialOriginGuard(t *testing.T) {
	dir := t.TempDir()
	caFile, certFile, keyFile := writeSelfSignedTestCert(t, dir)

	var redirectedHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)

	var primaryHits atomic.Int32
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		primaryHits.Add(1)
		http.Redirect(w, req, other.URL+"/api/v1/query", http.StatusTemporaryRedirect)
	}))
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	if !caPool.AppendCertsFromPEM(caPEM) {
		t.Fatal("failed to parse test CA certificate")
	}
	tlsSrv.TLS = &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)

	client, err := NewClient(tlsSrv.URL, time.Second, HTTPConfig{
		TLS: TLSConfig{
			CAFile:   caFile,
			CertFile: certFile,
			KeyFile:  keyFile,
		},
	}, log.DefaultLogger)
	if err != nil {
		t.Fatalf("NewClient with mTLS failed: %v", err)
	}
	if _, err := client.Instant(context.Background(), Series("up"), time.Unix(1700000000, 0)); err == nil {
		t.Fatal("mTLS cross-origin redirect unexpectedly succeeded")
	}
	if primaryHits.Load() != 1 {
		t.Fatalf("primary mTLS handler hits = %d, want 1", primaryHits.Load())
	}
	if redirectedHits.Load() != 0 {
		t.Fatalf("mTLS client followed cross-origin redirect %d times", redirectedHits.Load())
	}
}

func writeSelfSignedTestCert(t *testing.T, dir string) (caFile, certFile, keyFile string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	caFile = filepath.Join(dir, "ca.crt")
	certFile = filepath.Join(dir, "tls.crt")
	keyFile = filepath.Join(dir, "tls.key")
	for file, data := range map[string][]byte{caFile: certPEM, certFile: certPEM, keyFile: keyPEM} {
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return caFile, certFile, keyFile
}

func TestClientDetectsIsPartialAndSeparatesInfosFromWarnings(t *testing.T) {
	cases := []struct {
		name           string
		extraField     string
		wantPartial    bool
		wantIncomplete bool
		wantErr        bool
	}{
		{
			name:           "infos only stays complete",
			extraField:     `,"infos":["promql info note"]`,
			wantPartial:    false,
			wantIncomplete: false,
		},
		{
			name:           "warnings marks incomplete",
			extraField:     `,"warnings":["partial response"]`,
			wantPartial:    false,
			wantIncomplete: true,
		},
		{
			name:           "victoriametrics isPartial true marks incomplete",
			extraField:     `,"isPartial":true`,
			wantPartial:    true,
			wantIncomplete: true,
		},
		{
			name:           "victoriametrics isPartial false stays complete",
			extraField:     `,"isPartial":false`,
			wantPartial:    false,
			wantIncomplete: false,
		},
		{
			name:       "invalid isPartial type fails closed",
			extraField: `,"isPartial":"yes"`,
			wantErr:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/query_range") {
					_, _ = fmt.Fprintf(w, `{"status":"success"%s,"data":{"resultType":"matrix","result":[{"metric":{"job":"x"},"values":[[1700000000,"1"]]}]}}`, tc.extraField)
					return
				}
				_, _ = fmt.Fprintf(w, `{"status":"success"%s,"data":{"resultType":"vector","result":[{"metric":{"job":"x"},"value":[1700000000,"1"]}]}}`, tc.extraField)
			}))
			t.Cleanup(server.Close)

			client, err := NewClient(server.URL, time.Second, HTTPConfig{}, log.DefaultLogger)
			if err != nil {
				t.Fatal(err)
			}

			res, err := client.Instant(context.Background(), Series("up"), time.Unix(1700000000, 0))
			if tc.wantErr {
				if err == nil {
					t.Fatal("Instant unexpectedly succeeded for malformed isPartial")
				}
				return
			}
			if err != nil {
				t.Fatalf("Instant failed: %v", err)
			}
			if res.Partial != tc.wantPartial || res.Incomplete() != tc.wantIncomplete {
				t.Fatalf("Instant partial=%v incomplete=%v, want partial=%v incomplete=%v", res.Partial, res.Incomplete(), tc.wantPartial, tc.wantIncomplete)
			}

			rangeRes, err := client.Range(context.Background(), Series("up"), v1.Range{
				Start: time.Unix(1700000000, 0),
				End:   time.Unix(1700000060, 0),
				Step:  time.Minute,
			})
			if err != nil {
				t.Fatalf("Range failed: %v", err)
			}
			if rangeRes.Partial != tc.wantPartial || rangeRes.Incomplete() != tc.wantIncomplete {
				t.Fatalf("Range partial=%v incomplete=%v, want partial=%v incomplete=%v", rangeRes.Partial, rangeRes.Incomplete(), tc.wantPartial, tc.wantIncomplete)
			}
		})
	}
}

func TestCredentialPathPrefixPreservesEncodedTrailingSpace(t *testing.T) {
	base, err := url.Parse("https://prom.example.com/tenant%20")
	if err != nil {
		t.Fatal(err)
	}
	queryURL, err := url.Parse("https://prom.example.com/tenant%20/api/v1/query")
	if err != nil {
		t.Fatal(err)
	}
	otherURL, err := url.Parse("https://prom.example.com/tenant/api/v1/query")
	if err != nil {
		t.Fatal(err)
	}
	if !sameOriginAndPrefix(base, queryURL) {
		t.Fatal("sameOriginAndPrefix rejected child path under /tenant%20")
	}
	if sameOriginAndPrefix(base, otherURL) {
		t.Fatal("sameOriginAndPrefix matched /tenant against /tenant%20")
	}
}
