// Package config loads TurnShield's tenant and policy configuration.
//
// The file is plain JSON so the binary has no external dependencies and can be
// dropped onto any Linux box, container or PaaS without a build toolchain.
package config

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

// Policy is the turn budget applied to one tenant. Zero values fall back to the
// process defaults, which themselves fall back to the built-in defaults.
type Policy struct {
	Cap            int   `json:"cap"`              // provider's hard turn limit (100 on XingChi)
	Hard           int   `json:"hard"`             // fold before the request reaches this many turns
	Target         int   `json:"target"`           // turns kept after a fold
	KeepTurns      int   `json:"keep_turns"`       // recent turns kept verbatim after a fold
	RetryOnLimit   *bool `json:"retry_on_limit"`   // fold deeper and retry once when upstream refuses
	MaxInputTokens int   `json:"max_input_tokens"` // 0 disables the token budget mode
	// ContextLength is advertised to clients in /v1/models. Providers here do not
	// publish one, so clients invent a default (Hermes assumed 256k while its own
	// config said 1.05M, which made the compressor warn on every long turn).
	ContextLength int `json:"context_length"`
	// CacheKey selects prompt_cache_key handling: "preserve" (default) keeps what
	// the client sent; "derive" adds a stable key when the client sends none.
	CacheKey string `json:"cache_key"`
	// UserCap, UserHard and UserTarget mirror the turn caps for the relay's
	// separate user-message limit (XingChi refuses more than 20 user messages).
	// Zero disables the user-message rule and leaves only the turn cap.
	UserCap    int `json:"user_cap"`
	UserHard   int `json:"user_hard"`
	UserTarget int `json:"user_target"`
}

// Tenant is one API consumer of the shield.
type Tenant struct {
	Name        string   `json:"name"`
	Keys        []string `json:"keys"`         // client bearer tokens accepted for this tenant
	UpstreamKey string   `json:"upstream_key"` // real provider key; supports ${ENV_VAR}
	UserAgent   string   `json:"user_agent"`   // client identity sent upstream
	// ThinkingLevels is advertised in /v1/models so a client that discovers models
	// from the endpoint (instead of a local config file) learns which reasoning
	// efforts the relay accepts. Empty means the default list.
	ThinkingLevels []string `json:"thinking_levels"`
	// Upstream, when set, overrides the global upstream for this tenant. It lets one
	// shield front several providers, which is what pooling across suppliers needs:
	// a tenant that runs out of quota can be pointed elsewhere without a second
	// process, and cross-provider failover becomes possible.
	Upstream string `json:"upstream"`
	// Model, when set, replaces the model name in every translated request. Claude
	// Code asks for claude-* models, which these relays do not serve.
	Model string `json:"model"`
	// Harness names the coding agent this tenant presents itself as upstream
	// (codex, pi, opencode…). Logs, metrics and the admin API report this instead of
	// the raw client User-Agent, because a tenant fronting several clients must be
	// identifiable as the harness the relay whitelists.
	Harness string `json:"harness"`
	// StreamUpstream forwards a non-streaming client request as a streamed one and
	// reassembles the reply. Some relays serve POST /v1/responses only when
	// "stream": true and answer a non-stream request with a bare upstream_error,
	// which reaches the client as a provider fault.
	StreamUpstream bool `json:"stream_upstream"`
	// RedactSecrets replaces credential-shaped strings (API keys, tokens,
	// private keys, password assignments) with local placeholders before the
	// request leaves the shield, then restores them in the response. Best effort:
	// the rest of the prompt is still visible to the provider.
	RedactSecrets bool `json:"redact_secrets"`
	// RedactPatterns adds Go regular expressions to redact_secrets. Every match
	// is replaced by a placeholder on the way out and restored in the reply, so
	// keys with an arbitrary format can be hidden without relying on the
	// built-in secret patterns. Patterns are compiled and validated at load.
	RedactPatterns []string          `json:"redact_patterns"`
	ExtraHeaders   map[string]string `json:"extra_headers"` // optional extra upstream headers
	RPM            int               `json:"rpm"`           // requests per minute, 0 = unlimited
	MaxInFlight    int               `json:"max_in_flight"`
	// UpstreamKeys is a credential pool: the first key is the primary and the
	// rest are tried in order when one is dead, rate limited or billing-broken.
	// UpstreamKey stays supported as the single-key form.
	UpstreamKeys []string `json:"upstream_keys"`
	// Models is an ordered fallback list for the model. The effective model
	// (Model when set, otherwise the model the client asked for) is tried
	// first; when the relay refuses it as unknown the next entry is tried in the
	// same request. Empty keeps the single-model behaviour.
	Models []string `json:"models"`
	// ModelParkSeconds is how long a model the relay refused as unknown is
	// skipped before it is tried again. Zero uses the 5 minute default.
	ModelParkSeconds int `json:"model_park_seconds"`
	// SessionAffinity pins a conversation to the credential that served it, so
	// one session keeps one provider-side prompt cache instead of hopping
	// credentials and splitting the cache. Nil means enabled.
	SessionAffinity *bool `json:"session_affinity"`
	// LoopGuardRequests, when above zero, refuses to send the same payload more
	// than this many times inside LoopGuardWindowSeconds. XingChi counts
	// identical repeats as a loop and refuses the request; stopping locally
	// saves the account. Zero disables the guard.
	LoopGuardRequests int `json:"loop_guard_requests"`
	// LoopGuardWindowSeconds is the window for LoopGuardRequests. Zero uses 10s.
	LoopGuardWindowSeconds int `json:"loop_guard_window_seconds"`
	// KeyCooldownSeconds parks a failing key for this long before it is retried.
	KeyCooldownSeconds int `json:"key_cooldown_seconds"`
	// TransientRetryMax is how many extra attempts one request may make across
	// the pool before the error is returned to the client (default 2).
	TransientRetryMax int `json:"transient_retry_max"`
	// TransientBackoffMillis is the first retry delay; it doubles per attempt.
	TransientBackoffMillis int `json:"transient_backoff_ms"`
	Policy
}

// AffinityEnabled reports whether this tenant pins a session to one credential.
// Nil means enabled: one conversation should keep one provider-side prompt cache.
func (t *Tenant) AffinityEnabled() bool {
	return t == nil || t.SessionAffinity == nil || *t.SessionAffinity
}

// ModelParkDuration is how long an unknown model is skipped before a retry.
func (t *Tenant) ModelParkDuration() time.Duration {
	if t != nil && t.ModelParkSeconds > 0 {
		return time.Duration(t.ModelParkSeconds) * time.Second
	}
	return 5 * time.Minute
}

// LoopGuardWindow is the window in which identical requests are counted.
func (t *Tenant) LoopGuardWindow() time.Duration {
	if t != nil && t.LoopGuardWindowSeconds > 0 {
		return time.Duration(t.LoopGuardWindowSeconds) * time.Second
	}
	return 10 * time.Second
}

// ModelChain returns the ordered models to try for a request. A tenant Model
// pin wins over the requested name, then Models supplies the fallbacks.
func (t *Tenant) ModelChain(requested string) []string {
	first := strings.TrimSpace(requested)
	if t != nil && strings.TrimSpace(t.Model) != "" {
		first = strings.TrimSpace(t.Model)
	}
	capacity := 1
	if t != nil {
		capacity += len(t.Models)
	}
	chain := make([]string, 0, capacity)
	seen := map[string]bool{}
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			return
		}
		seen[m] = true
		chain = append(chain, m)
	}
	add(first)
	if t != nil {
		for _, m := range t.Models {
			add(m)
		}
	}
	return chain
}

// File is the on-disk configuration.
type File struct {
	Listen   string `json:"listen"`
	Upstream string `json:"upstream"`
	// UpstreamTransport optionally points at a local Rust transport sidecar
	// (for example http://127.0.0.1:8790). TurnShield still performs all request
	// logic in Go; the sidecar only opens the outbound TLS connection.
	UpstreamTransport string `json:"upstream_transport"`
	// UpstreamTimeout caps a single upstream exchange (connect + headers + body).
	UpstreamTimeout string `json:"upstream_timeout"`
	AdminToken      string `json:"admin_token"`
	// ProbeCacheSeconds caches idempotent GET probes (models, props) so a client
	// does not pay an upstream round trip on every turn. 0 disables it.
	ProbeCacheSeconds int `json:"probe_cache_seconds"`
	// FirstByteTimeoutSeconds bounds how long the shield waits for upstream
	// response headers; a hung request is retried instead of blocking for minutes.
	FirstByteTimeoutSeconds int `json:"first_byte_timeout_seconds"`
	// StreamIdleTimeoutSeconds aborts a streamed response that stops sending bytes
	// for this long, so a stalled provider cannot hold a client for minutes.
	StreamIdleTimeoutSeconds int `json:"stream_idle_timeout_seconds"`
	// RedactSecrets is an optional global override for every tenant. Nil keeps
	// the per-tenant redact_secrets flags; true/false applies to all tenants.
	RedactSecrets *bool    `json:"redact_secrets"`
	Defaults      Policy   `json:"defaults"`
	Tenants       []Tenant `json:"tenants"`
}

// Config is the validated runtime configuration.
type Config struct {
	Listen                   string
	Upstream                 string
	UpstreamTransport        string
	UpstreamTimeout          time.Duration
	AdminToken               string
	ProbeCacheSeconds        int
	FirstByteTimeoutSeconds  int
	StreamIdleTimeoutSeconds int
	Defaults                 Policy
	Tenants                  []Tenant
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func expand(value string) string {
	return envRef.ReplaceAllStringFunc(value, func(match string) string {
		return os.Getenv(match[2 : len(match)-1])
	})
}

func (p *Policy) applyDefaults(d Policy) {
	if p.Cap <= 0 {
		p.Cap = d.Cap
	}
	if p.Cap <= 0 {
		p.Cap = 100
	}
	if p.Hard <= 0 {
		p.Hard = d.Hard
	}
	if p.Hard <= 0 {
		p.Hard = p.Cap - 20
	}
	if p.Hard > p.Cap {
		p.Hard = p.Cap
	}
	if p.Target <= 0 {
		p.Target = d.Target
	}
	if p.Target <= 0 {
		p.Target = p.Cap * 45 / 100
	}
	if p.Target >= p.Cap {
		p.Target = p.Cap - 1
	}
	if p.KeepTurns <= 0 {
		p.KeepTurns = d.KeepTurns
	}
	if p.KeepTurns <= 0 {
		p.KeepTurns = 30
	}
	if p.KeepTurns > p.Target {
		p.KeepTurns = p.Target
	}
	if p.RetryOnLimit == nil {
		p.RetryOnLimit = d.RetryOnLimit
	}
	if p.RetryOnLimit == nil {
		yes := true
		p.RetryOnLimit = &yes
	}
	if p.MaxInputTokens == 0 {
		p.MaxInputTokens = d.MaxInputTokens
	}
	// User-message cap: default on, because the relay this shield targets rejects
	// more than 20 user messages. A policy that sets UserCap to -1 disables it.
	if p.UserCap == 0 {
		p.UserCap = d.UserCap
	}
	if p.UserCap == 0 {
		p.UserCap = 20
	}
	if p.UserHard <= 0 {
		p.UserHard = d.UserHard
	}
	if p.UserHard <= 0 && p.UserCap > 0 {
		p.UserHard = p.UserCap - 2
	}
	if p.UserCap > 0 && p.UserHard > p.UserCap {
		p.UserHard = p.UserCap
	}
	if p.UserTarget <= 0 {
		p.UserTarget = d.UserTarget
	}
	if p.UserTarget <= 0 && p.UserCap > 0 {
		p.UserTarget = p.UserCap / 2
	}
	if p.UserCap > 0 && p.UserTarget >= p.UserCap {
		p.UserTarget = p.UserCap - 1
	}
	if p.UserHard <= 0 {
		p.UserHard = 1 << 30 // disabled: no user-message trigger
	}
	if p.UserTarget <= 0 {
		p.UserTarget = 1 << 30
	}
}

// Load reads, expands and validates the configuration file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var file File
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	cfg := &Config{
		Listen:                   file.Listen,
		Upstream:                 strings.TrimRight(expand(file.Upstream), "/"),
		UpstreamTransport:        strings.TrimRight(expand(file.UpstreamTransport), "/"),
		AdminToken:               expand(file.AdminToken),
		ProbeCacheSeconds:        file.ProbeCacheSeconds,
		FirstByteTimeoutSeconds:  file.FirstByteTimeoutSeconds,
		StreamIdleTimeoutSeconds: file.StreamIdleTimeoutSeconds,
		Defaults:                 file.Defaults,
	}
	if cfg.Listen == "" {
		// Loopback by default: /metrics and the dashboard must never be exposed
		// to the network by accident. Bind to 0.0.0.0 only behind a proxy.
		cfg.Listen = "127.0.0.1:8788"
	}
	if cfg.Upstream == "" {
		return nil, fmt.Errorf("upstream is required")
	}
	cfg.UpstreamTimeout = 10 * time.Minute
	if cfg.ProbeCacheSeconds == 0 {
		cfg.ProbeCacheSeconds = 30 // default: 30s
	}
	if cfg.FirstByteTimeoutSeconds <= 0 {
		cfg.FirstByteTimeoutSeconds = 45 // default: 45s
	}
	if file.UpstreamTimeout != "" {
		parsed, err := time.ParseDuration(file.UpstreamTimeout)
		if err != nil {
			return nil, fmt.Errorf("upstream_timeout: %w", err)
		}
		cfg.UpstreamTimeout = parsed
	}
	cfg.Defaults.applyDefaults(Policy{})

	seen := map[string]string{}
	for i := range file.Tenants {
		tenant := file.Tenants[i]
		if tenant.Name == "" {
			return nil, fmt.Errorf("tenant %d: name is required", i)
		}
		// keys[] is optional: a client may present the real upstream key directly
		// (Codex CLI configured with the provider key), which Lookup resolves to
		// this tenant. An upstream key is still required below.
		tenant.UpstreamKey = expand(tenant.UpstreamKey)
		tenant.Upstream = strings.TrimRight(expand(tenant.Upstream), "/")
		tenant.Models = normalizeModelList(tenant.Models)
		// Build the credential pool: upstream_keys when present, else the single
		// upstream_key. Duplicates and empty entries are dropped so a failover
		// attempt never retries the same credential twice.
		pool := make([]string, 0, len(tenant.UpstreamKeys)+1)
		if tenant.UpstreamKey != "" {
			pool = append(pool, tenant.UpstreamKey)
		}
		for _, k := range tenant.UpstreamKeys {
			if k = expand(k); k != "" {
				pool = append(pool, k)
			}
		}
		uniq := make([]string, 0, len(pool))
		seenKey := map[string]bool{}
		for _, k := range pool {
			if !seenKey[k] {
				seenKey[k] = true
				uniq = append(uniq, k)
			}
		}
		if len(uniq) == 0 {
			return nil, fmt.Errorf("tenant %q: upstream_key is empty (env var missing?)", tenant.Name)
		}
		tenant.UpstreamKeys = uniq
		tenant.UpstreamKey = uniq[0]
		if tenant.KeyCooldownSeconds <= 0 {
			tenant.KeyCooldownSeconds = 60
		}
		if tenant.TransientRetryMax < 0 {
			tenant.TransientRetryMax = 0
		}
		if tenant.TransientRetryMax == 0 {
			tenant.TransientRetryMax = 2
		}
		if tenant.TransientBackoffMillis <= 0 {
			tenant.TransientBackoffMillis = 400
		}
		// Empty user_agent means: forward the client's own User-Agent unchanged.
		// TurnShield never invents a third-party client identity by default.
		for index, pattern := range tenant.RedactPatterns {
			if strings.TrimSpace(pattern) == "" {
				return nil, fmt.Errorf("tenant %q: redact_patterns[%d] is empty", tenant.Name, index)
			}
			if _, err := regexp.Compile(pattern); err != nil {
				return nil, fmt.Errorf("tenant %q: redact_patterns[%d]: %w", tenant.Name, index, err)
			}
		}
		if file.RedactSecrets != nil {
			tenant.RedactSecrets = *file.RedactSecrets
		}
		tenant.Policy.applyDefaults(cfg.Defaults)
		for index, key := range tenant.Keys {
			key = expand(key)
			if other, exists := seen[key]; exists {
				// Never print the key: config errors end up in logs.
				return nil, fmt.Errorf("tenant %q key #%d duplicates a key already used by tenant %q",
					tenant.Name, index+1, other)
			}
			seen[key] = tenant.Name
		}
		cfg.Tenants = append(cfg.Tenants, tenant)
	}
	if len(cfg.Tenants) == 0 {
		return nil, fmt.Errorf("at least one tenant is required")
	}
	return cfg, nil
}

// ConstantTimeEqual compares two secrets without leaking their contents through
// timing. Length differences are folded into the result instead of returning early.
func ConstantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		// Still burn a comparison so the timing does not reveal the length check.
		subtle.ConstantTimeCompare([]byte(a), []byte(a))
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Lookup resolves a client bearer token to a tenant in constant time. A token
// configured in keys[] always wins. Otherwise the real upstream key is accepted
// so an official client can point at TurnShield with its provider key directly.
func (c *Config) Lookup(token string) (*Tenant, bool) {
	return c.LookupFor(token, "")
}

// LookupFor resolves a bearer token and, when one upstream key is shared by
// several tenants, prefers the tenant whose configured harness matches the
// detected client. This keeps Codex and Hermes on the same real provider key
// from being mixed up.
func (c *Config) LookupFor(token, clientFamily string) (*Tenant, bool) {
	var clientHit *Tenant
	var upstreamHits []*Tenant
	for i := range c.Tenants {
		t := &c.Tenants[i]
		for _, key := range t.Keys {
			// Compare every candidate so the work does not depend on which key hit.
			if ConstantTimeEqual(expand(key), token) && clientHit == nil {
				clientHit = t
			}
		}
		candidates := make([]string, 0, len(t.UpstreamKeys)+1)
		if t.UpstreamKey != "" {
			candidates = append(candidates, t.UpstreamKey)
		}
		candidates = append(candidates, t.UpstreamKeys...)
		matched := false
		for _, key := range candidates {
			if key != "" && ConstantTimeEqual(key, token) {
				matched = true
			}
		}
		if matched {
			upstreamHits = append(upstreamHits, t)
		}
	}
	if clientHit != nil {
		return clientHit, true
	}
	if len(upstreamHits) == 0 {
		return nil, false
	}
	if clientFamily != "" {
		for _, t := range upstreamHits {
			if strings.EqualFold(strings.TrimSpace(t.Harness), clientFamily) {
				return t, true
			}
		}
	}
	return upstreamHits[0], true
}

// normalizeModelList trims, drops empties and removes duplicates from a model
// fallback list while preserving its order.
func normalizeModelList(models []string) []string {
	out := make([]string, 0, len(models))
	seen := map[string]bool{}
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}
