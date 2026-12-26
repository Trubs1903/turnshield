// Package server is TurnShield's HTTP front end: it authenticates a tenant,
// keeps the request under the provider's per-request turn cap, proxies it, and
// exposes health and metrics endpoints.
package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/local/turnshield/internal/config"
	"github.com/local/turnshield/internal/metrics"
)

const maxBodyBytes = 64 << 20

var hopHeaders = map[string]bool{
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
	"content-length":      true,
	"content-encoding":    true,
}

// Server is the shield.
type Server struct {
	cfgPtr           atomic.Pointer[config.Config]
	client           *http.Client
	metrics          *metrics.Registry
	log              *slog.Logger
	mu               sync.RWMutex
	limiters         map[string]*limiter
	stats            map[string]*tenantStats
	poolsMu          sync.Mutex
	pools            map[string]*keyPool
	cacheWarned      map[string]time.Time
	health           *healthBook
	modelMu          sync.Mutex
	modelParkedUntil map[string]time.Time
	loopMu           sync.Mutex
	loopSeen         map[string]map[string][]time.Time
	inflight         atomic.Int64
	started          time.Time
	probeMu          sync.Mutex
	probes           map[string]probeEntry
	activeMu         sync.Mutex
	active           map[string]activeRequest
}

// tenantStats are per-tenant counters shown by /admin/stats.
type tenantStats struct {
	Requests        atomic.Int64
	Folds           atomic.Int64
	FoldedTurns     atomic.Int64
	Retries         atomic.Int64
	Errors          atomic.Int64
	TranscriptChars atomic.Int64
	PromptTokens    atomic.Int64
	CachedTokens    atomic.Int64
	OutputTokens    atomic.Int64

	prep     *latencyWindow
	upstream *latencyWindow
	ttfb     *latencyWindow
	total    *latencyWindow
	clients  clientCounts
}

func newTenantStats() *tenantStats {
	return &tenantStats{
		prep:     newLatencyWindow(defaultWindowSize),
		upstream: newLatencyWindow(defaultWindowSize),
		ttfb:     newLatencyWindow(defaultWindowSize),
		total:    newLatencyWindow(defaultWindowSize),
	}
}

func (s *Server) cfg() *config.Config { return s.cfgPtr.Load() }

// activeRequest is a request still in flight, so the admin surface can show what
// the shield is waiting for instead of looking hung.
type activeRequest struct {
	Tenant string `json:"tenant"`
	Path   string `json:"path"`
	AgeMs  int64  `json:"age_ms"`
}

func (s *Server) trackStart(id, tenant, path string) {
	s.activeMu.Lock()
	if s.active == nil {
		s.active = map[string]activeRequest{}
	}
	if len(s.active) < 256 {
		s.active[id] = activeRequest{Tenant: tenant, Path: path, AgeMs: time.Now().UnixNano()}
	}
	s.activeMu.Unlock()
}

// trackTenant fills in the tenant once the key has been resolved.
func (s *Server) trackTenant(id, tenant string) {
	s.activeMu.Lock()
	if a, ok := s.active[id]; ok {
		a.Tenant = tenant
		s.active[id] = a
	}
	s.activeMu.Unlock()
}

func (s *Server) trackEnd(id string) {
	s.activeMu.Lock()
	delete(s.active, id)
	s.activeMu.Unlock()
}

// activeSnapshot lists in-flight requests with their age, oldest first.
func (s *Server) activeSnapshot() []activeRequest {
	s.activeMu.Lock()
	out := make([]activeRequest, 0, len(s.active))
	for _, a := range s.active {
		a.AgeMs = (time.Now().UnixNano() - a.AgeMs) / int64(time.Millisecond)
		out = append(out, a)
	}
	s.activeMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].AgeMs > out[j].AgeMs })
	return out
}

// probeEntry caches an idempotent GET response (model list, props) for a short TTL.
type probeEntry struct {
	status      int
	contentType string
	body        []byte
	expires     time.Time
}

func (s *Server) tenantStatsFor(name string) *tenantStats {
	s.mu.RLock()
	st, ok := s.stats[name]
	s.mu.RUnlock()
	if ok {
		return st
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.stats[name]; ok {
		return st
	}
	st = newTenantStats()
	s.stats[name] = st
	return st
}

func (s *Server) limiterFor(name string) *limiter {
	s.mu.RLock()
	l, ok := s.limiters[name]
	s.mu.RUnlock()
	if ok {
		return l
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.limiters[name]; ok {
		return l
	}
	l = newLimiter(0, 0)
	s.limiters[name] = l
	return l
}

// Reload swaps in a validated configuration without dropping in-flight work.
func (s *Server) Reload(cfg *config.Config) {
	if cfg == nil {
		return
	}
	s.cfgPtr.Store(cfg)
	s.client.Timeout = cfg.UpstreamTimeout
	s.mu.Lock()
	for i := range cfg.Tenants {
		t := &cfg.Tenants[i]
		s.limiters[t.Name] = newLimiter(t.RPM, t.MaxInFlight)
	}
	s.mu.Unlock()
	// A reload may change the model roster or loop policy, so runtime caches
	// derived from the old config are dropped: a model refused under the old
	// list must be tried again under the new one.
	s.modelMu.Lock()
	s.modelParkedUntil = nil
	s.modelMu.Unlock()
	s.loopMu.Lock()
	s.loopSeen = nil
	s.loopMu.Unlock()
	s.log.Info("config reloaded", "tenants", len(cfg.Tenants), "upstream", cfg.Upstream)
}

// New builds a server for the given configuration.
func New(cfg *config.Config, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		metrics:  metrics.New(),
		log:      logger,
		limiters: map[string]*limiter{},
		stats:    map[string]*tenantStats{},
		pools:    map[string]*keyPool{},
		health:   newHealthBook(),
		probes:   map[string]probeEntry{},
		started:  time.Now(),
	}
	s.cfgPtr.Store(cfg)
	s.client = &http.Client{
		Timeout: cfg.UpstreamTimeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns:          256,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ExpectContinueTimeout: time.Second,
			ResponseHeaderTimeout: time.Duration(cfg.FirstByteTimeoutSeconds) * time.Second,
		},
	}
	for i := range cfg.Tenants {
		t := &cfg.Tenants[i]
		s.limiters[t.Name] = newLimiter(t.RPM, t.MaxInFlight)
	}
	s.metrics.Histogram("turnshield_upstream_seconds", []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120})
	return s
}

// Handler returns the router.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Every /v1 endpoint is proxied, including ones added upstream later.
	mux.HandleFunc("/v1/", s.handleProxy)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleHealth)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.HandleFunc("GET /admin/tenants", s.handleAdminTenants)
	mux.HandleFunc("GET /admin/stats", s.handleAdminStats)
	mux.HandleFunc("GET /admin/ui", s.handleAdminUI)
	mux.HandleFunc("/", s.handleNotFound)
	return s.withRecovery(mux)
}

func (s *Server) withRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Request-Id") == "" {
			buf := make([]byte, 8)
			if _, err := rand.Read(buf); err == nil {
				r.Header.Set("X-Request-Id", hex.EncodeToString(buf))
				// Mark the locally generated id so it is not forwarded upstream as
				// an extra header the official client never sends.
				r.Header.Set("X-TurnShield-Synthetic-Rid", "1")
			}
		}
		w.Header().Set("X-Request-Id", r.Header.Get("X-Request-Id"))
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic serving request", "path", r.URL.Path, "panic", fmt.Sprint(rec))
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"error": map[string]any{"type": "turnshield_panic", "message": "internal error"},
				})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"type": code, "code": code, "message": message,
	}})
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, "not_found", "unknown endpoint: "+r.URL.Path)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"uptime_s": int64(time.Since(s.started).Seconds()),
		"tenants":  len(s.cfg().Tenants),
		"inflight": s.inflight.Load(),
	})
}

// handleMetrics exposes Prometheus text. Loopback callers (the normal scraper)
// need no token; anything arriving from the network must present the admin token.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !isLoopback(r.RemoteAddr) && !s.adminAuthorized(r) {
		writeError(w, http.StatusForbidden, "metrics_restricted",
			"metrics are limited to loopback; scrape through the proxy or send the admin token")
		return
	}
	s.metrics.WriteTo(w)
}

func isLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) handleAdminTenants(w http.ResponseWriter, r *http.Request) {
	if s.cfg().AdminToken == "" || bearer(r) != s.cfg().AdminToken {
		writeError(w, http.StatusUnauthorized, "unauthorized", "admin token required")
		return
	}
	type view struct {
		Name       string `json:"name"`
		Cap        int    `json:"cap"`
		Hard       int    `json:"hard"`
		Target     int    `json:"target"`
		KeepTurns  int    `json:"keep_turns"`
		RPM        int    `json:"rpm"`
		RetryLimit bool   `json:"retry_on_limit"`
	}
	out := make([]view, 0, len(s.cfg().Tenants))
	for _, t := range s.cfg().Tenants {
		p := t.Policy
		out = append(out, view{
			Name: t.Name, Cap: p.Cap, Hard: p.Hard, Target: p.Target,
			KeepTurns: p.KeepTurns, RPM: t.RPM,
			RetryLimit: p.RetryOnLimit != nil && *p.RetryOnLimit,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenants": out})
}

func bearer(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if key := r.Header.Get("x-api-key"); key != "" {
		return strings.TrimSpace(key)
	}
	return ""
}

var errNoJSON = errors.New("body is not a JSON object")

func decodeObject(raw []byte) (map[string]any, error) {
	var probe any
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, err
	}
	obj, ok := probe.(map[string]any)
	if !ok {
		return nil, errNoJSON
	}
	return obj, nil
}

func encode(obj map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// hopHeaders belong to one TCP connection and must never be forwarded, and
// Authorization is replaced by the tenant's upstream key.
var requestSkipHeaders = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-authenticate": true,
	"proxy-authorization": true, "te": true, "trailer": true,
	"transfer-encoding": true, "upgrade": true, "host": true,
	"content-length": true, "authorization": true,
	"x-turnshield-synthetic-rid": true,
	"x-ts-upstream-url":          true,
	// The Go transport negotiates compression itself so it can decode the
	// reply; forwarding the client's value would hand us gzipped bytes to relay.
	"accept-encoding": true,
}

// forwardableHeaders copies the client's headers minus hop-by-hop and auth.
// Dropping them was a real defect for coding agents: pi sends session_id (cache
// affinity and provider-side routing), originator and openai-beta: responses=
// experimental, and the provider answers slower and caches worse without them.
func forwardableHeaders(in, out http.Header) {
	syntheticRID := in.Get("X-TurnShield-Synthetic-Rid") == "1"
	for k, vs := range in {
		lk := strings.ToLower(k)
		if requestSkipHeaders[lk] || (syntheticRID && lk == "x-request-id") {
			continue
		}
		for _, v := range vs {
			out.Set(k, v)
		}
	}
}

// do performs one upstream exchange. The caller owns the response body.
func (s *Server) do(ctx context.Context, tenant *config.Tenant, key, method, path string, payload []byte, stream bool, clientHeaders http.Header) (*http.Response, error) {
	base := s.cfg().Upstream
	if tenant.Upstream != "" {
		base = tenant.Upstream
	}
	upstreamURL := base + strings.TrimPrefix(path, "/v1")
	transportBase := s.cfg().UpstreamTransport
	build := func(target string, viaTransport bool) (*http.Request, error) {
		var body io.Reader
		if len(payload) > 0 {
			body = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, target, body)
		if err != nil {
			return nil, err
		}
		forwardableHeaders(clientHeaders, req.Header)
		if req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+key)
		// Identity honesty: by default the client's own User-Agent is forwarded
		// unchanged. TurnShield never impersonates another vendor's client.
		agent := tenant.UserAgent
		if agent == "" {
			agent = clientHeaders.Get("User-Agent")
		}
		if agent == "" {
			agent = "turnshield/" + Version
		}
		req.Header.Set("User-Agent", agent)
		req.Header.Set("Accept", "application/json")
		if stream {
			req.Header.Set("Accept", "text/event-stream")
		}
		for k, v := range tenant.ExtraHeaders {
			req.Header.Set(k, v)
		}
		if viaTransport {
			req.Header.Set("X-TS-Upstream-URL", upstreamURL)
		}
		return req, nil
	}
	target := upstreamURL
	viaTransport := transportBase != ""
	if viaTransport {
		target = transportBase + path
	}
	req, err := build(target, viaTransport)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	resp, err := s.client.Do(req)
	// A dead sidecar must not take the guard down: fall back to the direct Go
	// transport once. All turn/fold logic is unchanged either way.
	if err != nil && viaTransport && ctx.Err() == nil {
		if fallback, berr := build(upstreamURL, false); berr == nil {
			resp, err = s.client.Do(fallback)
		}
	}
	if err != nil {
		return nil, err
	}
	s.metrics.Histogram("turnshield_upstream_seconds", nil).Observe(time.Since(started).Seconds())
	return resp, nil
}

func copyUpstreamHeaders(dst, src http.Header) {
	for key, values := range src {
		if hopHeaders[strings.ToLower(key)] {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}
