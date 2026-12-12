package prom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const (
	// BackendKindPrometheus identifies a confirmed Prometheus server.
	BackendKindPrometheus = "prometheus"
	// BackendKindVictoriaMetrics identifies a confirmed VictoriaMetrics server.
	BackendKindVictoriaMetrics = "victoriametrics"

	maxMetadataResponseBytes int64 = 64 << 10
	maxBuildInfoRedirects          = 10
)

// Prometheus introduced /api/v1/status/buildinfo in v2.14.0, so any authentic
// Prometheus release serving it reports a major version >= 2. Requiring this
// release shape prevents 0.x (Thanos Query) and 1.x (Cortex) servers that reuse
// Prometheus's buildinfo struct from being mislabeled as Prometheus.
var prometheusReleaseVersion = regexp.MustCompile(`^v?(\d+)\.\d+\.\d+(?:[-+].+)?$`)

// BackendInfo describes the identified Prometheus-compatible metrics backend.
// Kind and Version are empty when the backend type cannot be confirmed.
type BackendInfo struct {
	Kind    string
	Version string
}

// BackendInfo probes /api/v1/status/buildinfo (allowing bounded same-origin
// canonical redirects) and, only when that payload lacks native build fields
// and any conflicting product marker, performs one bounded non-redirecting GET
// to /vmui/config.json to identify VictoriaMetrics.
func (c *Client) BackendInfo(ctx context.Context) (BackendInfo, error) {
	if c == nil || c.client == nil || c.httpClient == nil {
		return BackendInfo{}, errors.New("prometheus client is not configured")
	}
	body, err := c.getBoundedMetadata(ctx, c.buildinfoHTTPClient(), "/api/v1/status/buildinfo")
	if err != nil {
		return BackendInfo{}, err
	}
	var envelope struct {
		Status string                     `json:"status"`
		Data   map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return BackendInfo{}, fmt.Errorf("decode buildinfo response: %w", err)
	}
	if envelope.Status != "success" || envelope.Data == nil {
		return BackendInfo{}, errors.New("invalid buildinfo response")
	}
	if hasConflictingBuildInfoProduct(envelope.Data) {
		return BackendInfo{}, nil
	}
	if hasNativePrometheusBuildFields(envelope.Data) {
		version := jsonStringField(envelope.Data, "version")
		if isPrometheusBuildInfoVersion(version) {
			return BackendInfo{
				Kind:    BackendKindPrometheus,
				Version: version,
			}, nil
		}
		return BackendInfo{}, nil
	}
	return c.probeVictoriaMetrics(ctx, c.vmuiHTTPClient()), nil
}

func (c *Client) buildinfoHTTPClient() *http.Client {
	probe := *c.httpClient
	probe.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if c.origin == nil || !sameOriginAndPrefix(c.origin, req.URL) {
			return http.ErrUseLastResponse
		}
		if len(via) >= maxBuildInfoRedirects {
			return fmt.Errorf("stopped after %d redirects", maxBuildInfoRedirects)
		}
		return nil
	}
	return &probe
}

func (c *Client) vmuiHTTPClient() *http.Client {
	probe := *c.httpClient
	probe.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &probe
}

func (c *Client) getBoundedMetadata(ctx context.Context, client *http.Client, endpoint string) ([]byte, error) {
	u := c.client.URL(endpoint, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned HTTP %d", endpoint, resp.StatusCode)
	}
	if resp.ContentLength > maxMetadataResponseBytes {
		return nil, ErrResponseTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxMetadataResponseBytes {
		return nil, ErrResponseTooLarge
	}
	return body, nil
}

func (c *Client) probeVictoriaMetrics(ctx context.Context, client *http.Client) BackendInfo {
	body, err := c.getBoundedMetadata(ctx, client, "/vmui/config.json")
	if err != nil {
		return BackendInfo{}
	}
	var cfg struct {
		Version string `json:"version"`
		License struct {
			Type string `json:"type"`
		} `json:"license"`
		VMAlert struct {
			Enabled *bool `json:"enabled"`
		} `json:"vmalert"`
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		return BackendInfo{}
	}
	version := strings.TrimSpace(cfg.Version)
	licenseType := strings.TrimSpace(cfg.License.Type)
	if version == "" || licenseType == "" || cfg.VMAlert.Enabled == nil {
		return BackendInfo{}
	}
	return BackendInfo{
		Kind:    BackendKindVictoriaMetrics,
		Version: version,
	}
}

func isPrometheusBuildInfoVersion(version string) bool {
	match := prometheusReleaseVersion.FindStringSubmatch(version)
	if match == nil {
		return false
	}
	major, err := strconv.Atoi(match[1])
	return err == nil && major >= 2
}

func hasConflictingBuildInfoProduct(data map[string]json.RawMessage) bool {
	for _, key := range []string{"application", "product"} {
		raw, ok := data[key]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return true
		}
		value = strings.TrimSpace(value)
		if value != "" && !strings.EqualFold(value, BackendKindPrometheus) {
			return true
		}
	}
	return false
}

func hasNativePrometheusBuildFields(data map[string]json.RawMessage) bool {
	for _, key := range []string{"revision", "branch", "goVersion", "buildUser", "buildDate"} {
		if jsonStringField(data, key) != "" {
			return true
		}
	}
	return false
}

func jsonStringField(data map[string]json.RawMessage, key string) string {
	raw, ok := data[key]
	if !ok || len(raw) == 0 {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}
