package prom

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kratos/kratos/v2/log"
	"github.com/prometheus/client_golang/api"
	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	promconfig "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
)

var (
	// ErrResponseTooLarge indicates a Prometheus query response exceeded the client byte limit.
	ErrResponseTooLarge = errors.New("prometheus query response exceeded size limit")
	// ErrCircuitOpen indicates the Prometheus circuit breaker is open after repeated upstream failures.
	ErrCircuitOpen = errors.New("prometheus circuit breaker is open")
)

const (
	defaultMaxConcurrentQueries          = 4
	defaultMaxQueryResponseBytes   int64 = 8 << 20
	defaultCircuitFailureThreshold       = 3
	defaultCircuitCooldown               = 15 * time.Second
)

type circuitState uint8

const (
	circuitClosed circuitState = iota
	circuitOpen
	circuitHalfOpen
)

type Client struct {
	client      api.Client
	queryClient api.Client
	httpClient  *http.Client
	origin      *url.URL
	scope       Scope
	headerFiles []headerFileEntry
	timeout     time.Duration
	log         *log.Helper

	sem              chan struct{}
	now              func() time.Time
	circuitMu        sync.Mutex
	circuit          circuitState
	circuitEpoch     uint64
	consecutiveFails int
	openUntil        time.Time
	failureThreshold int
	cooldown         time.Duration

	queriesOK              atomic.Uint64
	queriesError           atomic.Uint64
	queriesRejectedCircuit atomic.Uint64
	queriesTooLarge        atomic.Uint64
	queriesCanceled        atomic.Uint64
	circuitOpens           atomic.Uint64
}

// QueryStats reports bounded-client query outcomes and circuit-breaker state.
type QueryStats struct {
	QueriesOK              uint64
	QueriesError           uint64
	QueriesRejectedCircuit uint64
	QueriesTooLarge        uint64
	QueriesCanceled        uint64
	CircuitOpens           uint64
	CircuitOpen            bool
}

// Stats returns a point-in-time snapshot of Prometheus query counters and breaker state.
func (c *Client) Stats() QueryStats {
	if c == nil {
		return QueryStats{}
	}
	c.circuitMu.Lock()
	circuitOpen := c.circuit != circuitClosed
	c.circuitMu.Unlock()
	return QueryStats{
		QueriesOK:              c.queriesOK.Load(),
		QueriesError:           c.queriesError.Load(),
		QueriesRejectedCircuit: c.queriesRejectedCircuit.Load(),
		QueriesTooLarge:        c.queriesTooLarge.Load(),
		QueriesCanceled:        c.queriesCanceled.Load(),
		CircuitOpens:           c.circuitOpens.Load(),
		CircuitOpen:            circuitOpen,
	}
}

type TLSConfig struct {
	CAFile             string
	CertFile           string
	KeyFile            string
	ServerName         string
	InsecureSkipVerify bool
}

type AuthorizationConfig struct {
	Type            string
	CredentialsFile string
}

type BasicAuthConfig struct {
	UsernameFile string
	PasswordFile string
}

// Result captures a typed PromQL evaluation value alongside upstream warnings
// and explicit partial-response flags (such as VictoriaMetrics isPartial).
type Result struct {
	Value    model.Value
	Warnings v1.Warnings
	Partial  bool
}

// Incomplete reports whether the upstream monitoring backend signaled warnings
// or an explicit partial response, meaning the result cannot prove completeness
// or source uniqueness.
func (r Result) Incomplete() bool {
	return r.Partial || len(r.Warnings) > 0
}

type HTTPConfig struct {
	TLS                   TLSConfig
	Authorization         *AuthorizationConfig
	BasicAuth             *BasicAuthConfig
	LegacyAuthorization   string
	Headers               map[string]string
	ExternalLabelMatchers map[string]string
}

// authorizationRoundTripper preserves the pre-2.0 raw auth setting for direct
// configuration users. New configurations should use the file-backed standard
// authorization or basic_auth transport instead.
type authorizationRoundTripper struct {
	auth string
	next http.RoundTripper
}

// credentialOriginRoundTripper prevents inner authentication transports from
// attaching credentials to a redirect or request outside the configured
// Prometheus origin.
type credentialOriginRoundTripper struct {
	origin *url.URL
	next   http.RoundTripper
}

func (t *credentialOriginRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.origin == nil || req.URL == nil || !sameOrigin(t.origin, req.URL) {
		return nil, errors.New("refusing to send Prometheus credentials to a different origin")
	}
	if !samePathPrefix(t.origin, req.URL) {
		return nil, errors.New("refusing to send Prometheus credentials outside the configured path prefix")
	}
	return t.next.RoundTrip(req)
}

func (t *credentialOriginRoundTripper) CloseIdleConnections() {
	if closeIdler, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		closeIdler.CloseIdleConnections()
	}
}

func sameOrigin(left, right *url.URL) bool {
	return strings.EqualFold(left.Scheme, right.Scheme) &&
		strings.EqualFold(left.Hostname(), right.Hostname()) &&
		effectivePort(left) == effectivePort(right)
}

func sameOriginAndPrefix(origin, target *url.URL) bool {
	return origin != nil && target != nil && sameOrigin(origin, target) && samePathPrefix(origin, target)
}

func samePathPrefix(origin, target *url.URL) bool {
	if strings.ContainsAny(target.Path, "%\\") ||
		hasPathTraversalSegment(target.Path) ||
		(target.RawPath != "" && (hasPathTraversalSegment(target.RawPath) || strings.ContainsAny(target.RawPath, "%\\"))) {
		return false
	}
	prefix := normalizedPathPrefix(origin.Path)
	if prefix == "" {
		return true
	}
	targetPath := normalizedPathPrefix(target.Path)
	return targetPath == prefix || strings.HasPrefix(targetPath, prefix+"/")
}

func normalizedPathPrefix(raw string) string {
	if raw == "" || raw == "/" {
		return ""
	}
	cleaned := path.Clean("/" + raw)
	cleaned = strings.TrimSuffix(cleaned, "/")
	if cleaned == "" || cleaned == "/" {
		return ""
	}
	return cleaned
}

func hasPathTraversalSegment(raw string) bool {
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

var blockedCustomHeaders = map[string]struct{}{
	"Transfer-Encoding": {},
	"Te":                {},
	"Trailer":           {},
	"Upgrade":           {},
}

func isValidHeaderFieldName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

type headerFileEntry struct {
	name string
	path string
}

type headerFilesRoundTripper struct {
	owner   *Client
	headers []headerFileEntry
	next    http.RoundTripper
}

type pinnedHeadersKey struct{}

type pinnedHeaders struct {
	owner  *Client
	digest string
	values map[string]string
}

func (t *headerFilesRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	if pinned, ok := req.Context().Value(pinnedHeadersKey{}).(*pinnedHeaders); ok && pinned != nil && pinned.owner == t.owner {
		for _, entry := range t.headers {
			clone.Header.Set(entry.name, pinned.values[entry.name])
		}
		return t.next.RoundTrip(clone)
	}
	for _, entry := range t.headers {
		val, err := readValidatedHeaderFile(entry.name, entry.path)
		if err != nil {
			return nil, err
		}
		clone.Header.Set(entry.name, val)
	}
	return t.next.RoundTrip(clone)
}

func (t *headerFilesRoundTripper) CloseIdleConnections() {
	if closeIdler, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		closeIdler.CloseIdleConnections()
	}
}

func readValidatedHeaderFile(canonical, filePath string) (string, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("unable to read Prometheus HTTP header %q file %s: %w", canonical, filePath, err)
	}
	val := strings.TrimSpace(string(raw))
	if val == "" {
		return "", fmt.Errorf("prometheus HTTP header %q file %s is empty", canonical, filePath)
	}
	if strings.ContainsAny(val, "\r\n") {
		return "", fmt.Errorf("prometheus HTTP header %q file %s must contain a single line", canonical, filePath)
	}
	for i := 0; i < len(val); i++ {
		if val[i] < 0x20 || val[i] == 0x7f {
			return "", fmt.Errorf("prometheus HTTP header %q file %s contains invalid control characters", canonical, filePath)
		}
	}
	return val, nil
}

func buildPromHeaders(headers map[string]string) ([]headerFileEntry, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)

	seenCanonical := make(map[string]string, len(names))
	promHeaders := make(map[string]promconfig.Header, len(names))
	entries := make([]headerFileEntry, 0, len(names))
	for _, name := range names {
		if !isValidHeaderFieldName(name) {
			return nil, fmt.Errorf("invalid Prometheus HTTP header name %q", name)
		}
		canonical := http.CanonicalHeaderKey(name)
		if prev, dup := seenCanonical[canonical]; dup {
			return nil, fmt.Errorf("duplicate Prometheus HTTP header %q (conflicts with %q)", name, prev)
		}
		seenCanonical[canonical] = name
		if _, blocked := blockedCustomHeaders[canonical]; blocked {
			return nil, fmt.Errorf("setting Prometheus HTTP header %q is not allowed", canonical)
		}
		filePath := strings.TrimSpace(headers[name])
		if filePath == "" {
			return nil, fmt.Errorf("prometheus HTTP header %q value file is required", canonical)
		}
		promHeaders[canonical] = promconfig.Header{Files: []string{filePath}}
		entries = append(entries, headerFileEntry{name: canonical, path: filePath})
	}
	// Reuse prometheus/common's reserved-header validation and file-readability check.
	if err := (&promconfig.Headers{Headers: promHeaders}).Validate(); err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if _, err := readValidatedHeaderFile(entry.name, entry.path); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func effectivePort(address *url.URL) string {
	if port := address.Port(); port != "" {
		return port
	}
	switch strings.ToLower(address.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func (t *authorizationRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Header.Set("Authorization", t.auth)
	return t.next.RoundTrip(clone)
}

type responseLimitRoundTripper struct {
	limit int64
	next  http.RoundTripper
}

func (t *responseLimitRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if t.limit > 0 {
		if resp.ContentLength > t.limit {
			_ = resp.Body.Close()
			return nil, ErrResponseTooLarge
		}
		resp.Body = &limitedReadCloser{rc: resp.Body, remaining: t.limit}
	}
	return resp, nil
}

func (t *responseLimitRoundTripper) CloseIdleConnections() {
	if closeIdler, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		closeIdler.CloseIdleConnections()
	}
}

type limitedReadCloser struct {
	rc        io.ReadCloser
	remaining int64
}

func (r *limitedReadCloser) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		var probe [1]byte
		n, err := r.rc.Read(probe[:])
		if n > 0 {
			return 0, ErrResponseTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > r.remaining {
		p = p[:int(r.remaining)]
	}
	n, err := r.rc.Read(p)
	r.remaining -= int64(n)
	return n, err
}

func (r *limitedReadCloser) Close() error {
	return r.rc.Close()
}

func NewClient(address string, timeout time.Duration, config HTTPConfig, logger log.Logger) (*Client, error) {
	parsedAddress, err := url.Parse(address)
	if err != nil {
		return nil, errors.New("invalid Prometheus address")
	}
	if parsedAddress.User != nil {
		return nil, errors.New("prometheus address must not include user information; configure authentication separately")
	}
	if config.LegacyAuthorization != "" && (config.Authorization != nil || config.BasicAuth != nil) {
		return nil, errors.New("legacy Prometheus auth cannot be combined with authorization or basic_auth")
	}
	if config.Authorization != nil && config.BasicAuth != nil {
		return nil, errors.New("prometheus authorization and basic_auth are mutually exclusive")
	}
	if config.Authorization != nil && config.Authorization.CredentialsFile == "" {
		return nil, errors.New("prometheus authorization credentials file is required")
	}
	if config.BasicAuth != nil && (config.BasicAuth.UsernameFile == "" || config.BasicAuth.PasswordFile == "") {
		return nil, errors.New("prometheus basic_auth username and password files are required")
	}

	scope, err := NewScope(config.ExternalLabelMatchers)
	if err != nil {
		return nil, fmt.Errorf("validate Prometheus external label matchers: %w", err)
	}
	promHeaders, err := buildPromHeaders(config.Headers)
	if err != nil {
		return nil, fmt.Errorf("validate Prometheus HTTP headers: %w", err)
	}

	httpConfig := promconfig.DefaultHTTPClientConfig
	httpConfig.TLSConfig = promconfig.TLSConfig{
		CAFile:             config.TLS.CAFile,
		CertFile:           config.TLS.CertFile,
		KeyFile:            config.TLS.KeyFile,
		ServerName:         config.TLS.ServerName,
		InsecureSkipVerify: config.TLS.InsecureSkipVerify,
	}
	if config.Authorization != nil {
		httpConfig.Authorization = &promconfig.Authorization{
			Type:            config.Authorization.Type,
			CredentialsFile: config.Authorization.CredentialsFile,
		}
	}
	if config.BasicAuth != nil {
		httpConfig.BasicAuth = &promconfig.BasicAuth{
			UsernameFile: config.BasicAuth.UsernameFile,
			PasswordFile: config.BasicAuth.PasswordFile,
		}
	}
	if err := httpConfig.Validate(); err != nil {
		return nil, fmt.Errorf("validate Prometheus HTTP transport: %w", err)
	}
	roundTripper, err := promconfig.NewRoundTripperFromConfig(httpConfig, "hami-webui-prometheus")
	if err != nil {
		return nil, fmt.Errorf("create Prometheus HTTP transport: %w", err)
	}
	var headerRT *headerFilesRoundTripper
	if len(promHeaders) > 0 {
		headerRT = &headerFilesRoundTripper{headers: promHeaders, next: roundTripper}
		roundTripper = headerRT
	}
	if config.LegacyAuthorization != "" {
		roundTripper = &authorizationRoundTripper{auth: config.LegacyAuthorization, next: roundTripper}
	}
	if config.LegacyAuthorization != "" ||
		config.Authorization != nil ||
		config.BasicAuth != nil ||
		len(promHeaders) > 0 ||
		config.TLS.CertFile != "" ||
		config.TLS.KeyFile != "" {
		roundTripper = &credentialOriginRoundTripper{origin: parsedAddress, next: roundTripper}
	}

	// WithTimeout only bounds evaluation on the server; this bounds the whole request.
	// Keep the unwrapped client for streaming WalkActiveTargets, and apply
	// the query response size limit only to PromQL query calls through queryClient.
	httpClient := &http.Client{Transport: roundTripper, Timeout: timeout}
	client, err := api.NewClient(api.Config{
		Address: address,
		Client:  httpClient,
	})
	if err != nil {
		return nil, fmt.Errorf("create Prometheus client: %w", err)
	}
	queryHTTPClient := &http.Client{
		Transport: &responseLimitRoundTripper{limit: defaultMaxQueryResponseBytes, next: roundTripper},
		Timeout:   timeout,
	}
	queryClient, err := api.NewClient(api.Config{
		Address: address,
		Client:  queryHTTPClient,
	})
	if err != nil {
		return nil, fmt.Errorf("create Prometheus query client: %w", err)
	}
	c := &Client{
		client:           client,
		queryClient:      queryClient,
		httpClient:       httpClient,
		origin:           parsedAddress,
		scope:            scope,
		headerFiles:      promHeaders,
		timeout:          timeout,
		log:              log.NewHelper(log.With(logger, "module", "prometheus-client")),
		sem:              make(chan struct{}, defaultMaxConcurrentQueries),
		now:              time.Now,
		failureThreshold: defaultCircuitFailureThreshold,
		cooldown:         defaultCircuitCooldown,
	}
	if headerRT != nil {
		headerRT.owner = c
	}
	return c, nil
}

func (c *Client) clockNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) isCircuitRejected() bool {
	now := c.clockNow()
	c.circuitMu.Lock()
	defer c.circuitMu.Unlock()
	return c.circuit == circuitHalfOpen || (c.circuit == circuitOpen && now.Before(c.openUntil))
}

func (c *Client) beforeQuery() (isProbe bool, epoch uint64, err error) {
	now := c.clockNow()
	c.circuitMu.Lock()
	defer c.circuitMu.Unlock()
	switch c.circuit {
	case circuitOpen:
		if now.Before(c.openUntil) {
			return false, 0, ErrCircuitOpen
		}
		c.circuit = circuitHalfOpen
		c.circuitEpoch++
		return true, c.circuitEpoch, nil
	case circuitHalfOpen:
		return false, 0, ErrCircuitOpen
	default:
		return false, c.circuitEpoch, nil
	}
}

func (c *Client) abortProbe(epoch uint64) {
	c.circuitMu.Lock()
	if c.circuit == circuitHalfOpen && c.circuitEpoch == epoch {
		c.circuit = circuitOpen
		c.circuitEpoch++
	}
	c.circuitMu.Unlock()
}

func (c *Client) afterQuery(isProbe bool, epoch uint64, err, ctxErr error) {
	threshold := c.failureThreshold
	if threshold <= 0 {
		threshold = defaultCircuitFailureThreshold
	}
	cooldown := c.cooldown
	if cooldown <= 0 {
		cooldown = defaultCircuitCooldown
	}
	now := c.clockNow()

	c.circuitMu.Lock()
	if epoch != c.circuitEpoch {
		c.circuitMu.Unlock()
		return
	}
	if err == nil {
		if isProbe {
			c.circuit = circuitClosed
			c.consecutiveFails = 0
			c.openUntil = time.Time{}
			c.circuitEpoch++
		} else if c.circuit == circuitClosed {
			c.consecutiveFails = 0
		}
		c.circuitMu.Unlock()
		return
	}
	// Caller deadlines can cap optional work below the client's upstream timeout.
	// Like cancellation, an expired caller budget cannot establish availability.
	if ctxErr != nil || errors.Is(err, context.Canceled) {
		if isProbe && c.circuit == circuitHalfOpen {
			c.circuit = circuitOpen
			c.circuitEpoch++
		}
		c.circuitMu.Unlock()
		return
	}
	if !isUpstreamAvailabilityFailure(err) {
		if isProbe && c.circuit == circuitHalfOpen {
			c.circuit = circuitClosed
			c.consecutiveFails = 0
			c.openUntil = time.Time{}
			c.circuitEpoch++
		}
		c.circuitMu.Unlock()
		return
	}
	if isProbe {
		c.circuit = circuitOpen
		c.openUntil = now.Add(cooldown)
		c.circuitEpoch++
		c.circuitOpens.Add(1)
		c.circuitMu.Unlock()
		return
	}
	if c.circuit != circuitClosed {
		c.circuitMu.Unlock()
		return
	}
	c.consecutiveFails++
	opened := false
	if c.consecutiveFails >= threshold {
		c.circuit = circuitOpen
		c.openUntil = now.Add(cooldown)
		c.circuitEpoch++
		c.circuitOpens.Add(1)
		opened = true
	}
	fails := c.consecutiveFails
	c.circuitMu.Unlock()
	if opened && c.log != nil {
		c.log.Warnw("msg", "Prometheus circuit breaker opened", "consecutive_failures", fails, "cooldown", cooldown)
	}
}

func isUpstreamAvailabilityFailure(err error) bool {
	if errors.Is(err, ErrResponseTooLarge) {
		return false
	}
	var apiErr *v1.Error
	if errors.As(err, &apiErr) {
		switch apiErr.Type {
		case v1.ErrBadData, v1.ErrClient, v1.ErrCanceled:
			return false
		default:
			return true
		}
	}
	return true
}

func (c *Client) recordOutcome(err, ctxErr error) {
	switch {
	case err == nil:
		c.queriesOK.Add(1)
	case errors.Is(err, ErrCircuitOpen):
		c.queriesRejectedCircuit.Add(1)
	case errors.Is(ctxErr, context.Canceled) || errors.Is(err, context.Canceled):
		c.queriesCanceled.Add(1)
	case errors.Is(err, ErrResponseTooLarge):
		c.queriesTooLarge.Add(1)
	default:
		c.queriesError.Add(1)
	}
}

func (c *Client) runBounded(ctx context.Context, fn func() error) error {
	if c.isCircuitRejected() {
		c.recordOutcome(ErrCircuitOpen, nil)
		return ErrCircuitOpen
	}
	if err := ctx.Err(); err != nil {
		c.recordOutcome(err, err)
		return err
	}
	if c.sem != nil {
		select {
		case c.sem <- struct{}{}:
		case <-ctx.Done():
			err := ctx.Err()
			c.recordOutcome(err, err)
			return err
		}
		defer func() { <-c.sem }()
		if err := ctx.Err(); err != nil {
			c.recordOutcome(err, err)
			return err
		}
	}
	isProbe, epoch, err := c.beforeQuery()
	if err != nil {
		c.recordOutcome(err, nil)
		return err
	}
	completed := false
	defer func() {
		if isProbe && !completed {
			c.abortProbe(epoch)
		}
	}()
	queryErr := fn()
	completed = true
	ctxErr := ctx.Err()
	c.afterQuery(isProbe, epoch, queryErr, ctxErr)
	c.recordOutcome(queryErr, ctxErr)
	return queryErr
}

// Scope returns the immutable cluster-level label scope enforced on typed queries.
func (c *Client) Scope() Scope {
	if c == nil {
		return Scope{}
	}
	return c.scope
}

// PinHeaders reads and validates all configured file-backed custom HTTP headers
// once and returns a derived context that pins those exact header values across
// every outbound request issued with that context, alongside a deterministic
// SHA-256 digest for cache and singleflight keying. When no custom headers are
// configured, it returns (ctx, "", nil).
func (c *Client) PinHeaders(ctx context.Context) (context.Context, string, error) {
	if c == nil || len(c.headerFiles) == 0 {
		return ctx, "", nil
	}
	if pinned, ok := ctx.Value(pinnedHeadersKey{}).(*pinnedHeaders); ok && pinned != nil && pinned.owner == c {
		return ctx, pinned.digest, nil
	}
	values := make(map[string]string, len(c.headerFiles))
	h := sha256.New()
	for _, entry := range c.headerFiles {
		val, err := readValidatedHeaderFile(entry.name, entry.path)
		if err != nil {
			return ctx, "", err
		}
		values[entry.name] = val
		_, _ = io.WriteString(h, entry.name)
		_, _ = h.Write([]byte{0})
		_, _ = io.WriteString(h, val)
		_, _ = h.Write([]byte{0})
	}
	digest := hex.EncodeToString(h.Sum(nil))
	pinnedCtx := context.WithValue(ctx, pinnedHeadersKey{}, &pinnedHeaders{
		owner:  c,
		digest: digest,
		values: values,
	})
	return pinnedCtx, digest, nil
}

// IsSharedMode reports whether deployment-level external label matchers or
// custom request headers (such as tenant headers) are configured, indicating a
// shared or multi-tenant metrics endpoint where scrape target lists may not
// represent only this cluster.
func (c *Client) IsSharedMode() bool {
	return c != nil && (!c.scope.IsZero() || len(c.headerFiles) > 0)
}

// Render formats a typed PromQL expression with this client's immutable Scope applied.
func (c *Client) Render(expr Expr) (string, error) {
	return expr.Render(c.Scope())
}

// Instant evaluates a typed PromQL expression at a caller-selected instant with
// the client's immutable Scope injected into every vector selector leaf.
func (c *Client) Instant(ctx context.Context, expr Expr, at time.Time) (Result, error) {
	query, err := c.Render(expr)
	if err != nil {
		return Result{}, fmt.Errorf("render PromQL instant query: %w", err)
	}
	return c.instantRaw(ctx, query, at)
}

// Range evaluates a typed PromQL expression over r with the client's immutable
// Scope injected into every vector selector leaf.
func (c *Client) Range(ctx context.Context, expr Expr, r v1.Range) (Result, error) {
	query, err := c.Render(expr)
	if err != nil {
		return Result{}, fmt.Errorf("render PromQL range query: %w", err)
	}
	return c.rangeRaw(ctx, query, r)
}

// ProbeGlobalUpCount evaluates the fixed scalar diagnostic query
// "count(up) or vector(0)" using this client's configured transport and tenant
// credentials. It exposes only the scalar count and whether the upstream
// response was incomplete (warnings or isPartial), never arbitrary unscoped
// PromQL or target labels.
func (c *Client) ProbeGlobalUpCount(ctx context.Context) (float64, bool, error) {
	res, err := c.instantRaw(ctx, "count(up) or vector(0)", time.Now())
	if err != nil {
		return 0, res.Incomplete(), err
	}
	vec, ok := res.Value.(model.Vector)
	if !ok || len(vec) != 1 || vec[0] == nil {
		return 0, res.Incomplete(), errors.New("unexpected response shape from global up count probe")
	}
	val := float64(vec[0].Value)
	if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
		return 0, res.Incomplete(), errors.New("non-finite or negative global up count")
	}
	return val, res.Incomplete(), nil
}

// partialInspectAPIClient wraps one PromQL request to detect top-level
// VictoriaMetrics-style "isPartial" flags inside the existing response size
// limit while handing the original bytes unmodified to client_golang.
type partialInspectAPIClient struct {
	base    api.Client
	partial bool
}

func (p *partialInspectAPIClient) URL(ep string, args map[string]string) *url.URL {
	return p.base.URL(ep, args)
}

func (p *partialInspectAPIClient) Do(ctx context.Context, req *http.Request) (*http.Response, []byte, error) {
	resp, body, err := p.base.Do(ctx, req)
	if err != nil || resp == nil || resp.StatusCode/100 != 2 || len(body) == 0 {
		return resp, body, err
	}
	var envelope struct {
		Status    string          `json:"status"`
		IsPartial json.RawMessage `json:"isPartial"`
	}
	if json.Unmarshal(body, &envelope) == nil && envelope.Status == "success" && len(envelope.IsPartial) > 0 {
		trimmed := strings.TrimSpace(string(envelope.IsPartial))
		if trimmed != "" && trimmed != "null" {
			var isPartial bool
			if err := json.Unmarshal(envelope.IsPartial, &isPartial); err != nil {
				return nil, nil, fmt.Errorf("invalid Prometheus response isPartial field: %w", err)
			}
			p.partial = isPartial
		}
	}
	return resp, body, nil
}

func (c *Client) instantRaw(ctx context.Context, query string, at time.Time) (Result, error) {
	var res Result
	err := c.runBounded(ctx, func() error {
		inspector := &partialInspectAPIClient{base: c.queryClient}
		var err error
		res.Value, res.Warnings, err = v1.NewAPI(inspector).Query(ctx, query, at, v1.WithTimeout(c.timeout))
		res.Partial = inspector.partial
		return err
	})
	if err != nil {
		return res, fmt.Errorf("query Prometheus: %w", err)
	}
	if res.Incomplete() && c.log != nil {
		c.log.WithContext(ctx).Warnw(
			"msg", "Prometheus query returned incomplete response",
			"operation", "instant",
			"partial", res.Partial,
			"warning_count", len(res.Warnings),
			"warnings", []string(res.Warnings),
		)
	}
	return res, nil
}

func (c *Client) rangeRaw(ctx context.Context, query string, r v1.Range) (Result, error) {
	var res Result
	err := c.runBounded(ctx, func() error {
		inspector := &partialInspectAPIClient{base: c.queryClient}
		var err error
		res.Value, res.Warnings, err = v1.NewAPI(inspector).QueryRange(ctx, query, r, v1.WithTimeout(c.timeout))
		res.Partial = inspector.partial
		return err
	})
	if err != nil {
		return res, fmt.Errorf("query Prometheus range: %w", err)
	}
	if res.Incomplete() && c.log != nil {
		c.log.WithContext(ctx).Warnw(
			"msg", "Prometheus query returned incomplete response",
			"operation", "range",
			"partial", res.Partial,
			"warning_count", len(res.Warnings),
			"warnings", []string(res.Warnings),
		)
	}
	return res, nil
}
