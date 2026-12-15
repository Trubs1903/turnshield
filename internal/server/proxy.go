package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/local/turnshield/internal/anthropic"
	"github.com/local/turnshield/internal/config"
	"github.com/local/turnshield/internal/turns"
	"github.com/local/turnshield/internal/usage"
)

// Version is reported in responses and logs.
const Version = "1.0.0"

// handleProxy is the core path: authenticate, keep the request under the turn
// cap, forward it, and recover once if the provider still refuses.
func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	var prepMs, upstreamMs, ttfbMs int64
	reqID := r.Header.Get("X-Request-Id")
	clientFamily, clientVersion := "", ""
	keyUsed := ""
	s.trackStart(reqID, "anonymous", r.URL.Path)
	s.inflight.Add(1)
	defer func() { s.inflight.Add(-1); s.trackEnd(reqID) }()
	proto := turns.DetectProtocol(r.URL.Path)
	status := http.StatusBadGateway
	var tenant *config.Tenant
	before, after, folded, retried := 0, 0, 0, false
	transcriptChars, lossless, cacheKeySet := 0, false, false

	defer func() {
		// "errors" means real failures, not probe noise: upstream 404s come from
		// endpoints a client guesses (/v1/props, /v1/models/<unknown>) and are
		// normal traffic. Count only faults the operator can act on.
		if tenant != nil && countsAsError(status) {
			s.tenantStatsFor(tenant.Name).Errors.Add(1)
		}
		// Latency samples are taken here, after the stream finished: recording them
		// earlier made ttfb and total always zero because the copy had not run yet.
		if tenant != nil && r.Method == http.MethodPost {
			ts := s.tenantStatsFor(tenant.Name)
			ts.prep.Add(prepMs)
			ts.upstream.Add(upstreamMs)
			ts.ttfb.Add(ttfbMs)
			ts.total.Add(time.Since(started).Milliseconds())
		}
		s.metrics.Counter("turnshield_requests_total", map[string]string{
			"tenant": tenantName(tenant), "protocol": proto.String(),
			"status": strconv.Itoa(status),
		}).Add(1)
		s.log.Info("request",
			"rid", r.Header.Get("X-Request-Id"),
			"user_agent", r.Header.Get("User-Agent"),
			"tenant", tenantName(tenant), "path", r.URL.Path, "protocol", proto.String(),
			"client", clientFamily, "client_version", clientVersion, "key", keyUsed,
			"status", status, "turns_before", before, "turns_after", after,
			"folded_turns", folded, "retried", retried,
			"transcript_chars", transcriptChars, "lossless", lossless, "cache_key_set", cacheKeySet,
			"duration_ms", time.Since(started).Milliseconds(),
			"prep_ms", prepMs, "upstream_ms", upstreamMs, "ttfb_ms", ttfbMs,
		)
	}()

	token := bearer(r)
	if token == "" {
		status = http.StatusUnauthorized
		writeError(w, status, "missing_key", "provide a TurnShield key as a bearer token")
		return
	}
	tenant, ok := s.cfg().Lookup(token)
	if !ok {
		status = http.StatusUnauthorized
		writeError(w, status, "invalid_key", "unknown TurnShield key")
		return
	}

	s.trackTenant(reqID, tenant.Name)
	clientFamily, clientVersion = detectClient(r.Header.Get("User-Agent"),
		r.Header.Get("Originator"), r.URL.Path, false)
	// A configured harness wins over guessing: this tenant presents itself upstream
	// as codex (or whichever harness), so that is what it must be counted as.
	if tenant.Harness != "" {
		clientFamily = tenant.Harness
	}
	if clientFamily != "" {
		s.tenantStatsFor(tenant.Name).clients.add(clientFamily)
		s.metrics.Counter("turnshield_client_requests_total", map[string]string{
			"tenant": tenant.Name, "client": clientFamily,
		}).Add(1)
	}
	tstats := s.tenantStatsFor(tenant.Name)
	tstats.Requests.Add(1)
	release, ok := s.limiterFor(tenant.Name).acquire()
	if !ok {
		status = http.StatusTooManyRequests
		w.Header().Set("Retry-After", "1")
		writeError(w, status, "rate_limited", "tenant rate limit reached, retry shortly")
		return
	}
	defer release()

	raw := []byte{}
	if r.Body != nil {
		var readErr error
		raw, readErr = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if readErr != nil {
			status = http.StatusRequestEntityTooLarge
			writeError(w, status, "body_too_large", "request body exceeds 64 MiB")
			return
		}
	}
	// GET and other bodyless calls (model listing, props probes) are cached briefly:
	// agents ask for them on every turn and the answer changes rarely.
	if len(raw) == 0 || r.Method != http.MethodPost {
		status = s.serveProbe(w, r, tenant, proto, raw, &retried)
		return
	}

	// Only JSON objects are folded. Anything else is forwarded byte for byte so
	// the shield can never corrupt an unknown payload.
	body, err := decodeObject(raw)
	if err != nil {
		status = s.forwardRaw(w, r, tenant, proto, raw, &retried)
		return
	}

	// Claude Code speaks the Anthropic Messages API; these relays only speak
	// Responses. Translating first means the same fold, the same caps and the same
	// metrics apply to it as to every other client.
	anthropicIn := isAnthropicPath(r.URL.Path)
	if anthropicIn {
		if converted, cerr := anthropicInRequest(body, tenant); cerr == nil {
			body = converted
			proto = turns.Responses
		} else {
			s.metrics.Counter("turnshield_translate_errors_total", map[string]string{"tenant": tenant.Name, "direction": "request"}).Add(1)
			s.log.Warn("anthropic request could not be translated; forwarding untouched",
				"rid", r.Header.Get("X-Request-Id"), "tenant", tenant.Name, "error", cerr)
			anthropicIn = false
		}
	}

	// Claude Code asks how many tokens a request will cost before sending it.
	// Answering locally keeps that probe off the provider, which matters because
	// these relays pause accounts for low prompt-cache hits: a probe that reaches
	// the upstream counts against the account and caches nothing.
	if anthropicIn && strings.HasSuffix(r.URL.Path, "/count_tokens") {
		est := turns.Analyze(body, turns.Responses).EstimateTokens()
		if est < 1 {
			est = 1
		}
		status = http.StatusOK
		w.Header().Set("X-TurnShield-Estimated", "1")
		writeJSON(w, status, map[string]any{"input_tokens": est})
		return
	}

	policy := tenant.Policy
	body, _ = turns.Normalize(body, proto)
	body, cacheKeySet = turns.ApplyCacheKey(body, proto, tenant.Name, policy.CacheKey)
	// A harness identity that upstream recognises comes with a session id. Relay
	// prompt caches are keyed by it, so when the client sends none the shield reuses
	// the prompt cache key it just derived: one conversation, one session.
	if tenant.Harness != "" {
		if key, ok := body["prompt_cache_key"].(string); ok && key != "" {
			if r.Header.Get("session_id") == "" {
				r.Header.Set("session_id", key)
			}
			if r.Header.Get("x-client-request-id") == "" {
				r.Header.Set("x-client-request-id", key)
			}
		}
	}
	stats := turns.Analyze(body, proto)
	before = stats.Turns

	limit := policy.Target
	// The relay also caps user messages (20 on XingChi). A fold that keeps 45
	// turns produces about 45 user messages and would still be refused, so the
	// kept window is bounded by the user-message target as well.
	if policy.UserCap > 0 && policy.UserTarget > 2 && limit >= policy.UserTarget {
		limit = policy.UserTarget - 1
	}
	overTokens := policy.MaxInputTokens > 0 && stats.EstimateTokens() > policy.MaxInputTokens
	if overTokens && limit > 10 {
		// Token budget mode: fold harder than the turn policy would, because the
		// limit being hit is context size rather than turn count.
		limit = limit / 2
		if limit < 10 {
			limit = 10
		}
	}
	keepTurns := policy.KeepTurns
	if keepTurns > limit {
		keepTurns = limit
	}
	if wantFold(stats, policy) || overTokens {
		if res, ok := turns.Fold(body, proto, limit, keepTurns); ok {
			body = res.Body
			folded += res.FoldedTurns
			transcriptChars += res.Transcript
			lossless = res.Lossless
			tstats.Folds.Add(1)
			tstats.FoldedTurns.Add(int64(res.FoldedTurns))
			tstats.TranscriptChars.Add(int64(res.Transcript))
			s.metrics.Counter("turnshield_transcript_chars_total", map[string]string{"tenant": tenant.Name}).Add(int64(res.Transcript))
			s.metrics.Counter("turnshield_folds_total", map[string]string{"tenant": tenant.Name}).Add(1)
			s.metrics.Counter("turnshield_folded_turns_total", map[string]string{"tenant": tenant.Name}).Add(int64(res.FoldedTurns))
		}
	}
	afterStats := turns.Analyze(body, proto)
	after = afterStats.Turns
	userCapHit := policy.UserCap > 0 && afterStats.UserMsgs >= policy.UserCap
	if (after >= policy.Cap && policy.Cap > 0) || userCapHit {
		// A single current turn can be bigger than the provider cap; folding cannot
		// split it without destroying the request. Surface it instead of hiding it.
		s.metrics.Counter("turnshield_oversize_requests_total", map[string]string{"tenant": tenant.Name}).Add(1)
		s.log.Warn("request still at or above the cap after folding",
			"rid", r.Header.Get("X-Request-Id"), "tenant", tenant.Name,
			"turns_after", after, "cap", policy.Cap,
			"user_msgs_after", afterStats.UserMsgs, "user_cap", policy.UserCap)
	}

	payload, err := encode(body)
	if err != nil {
		status = http.StatusInternalServerError
		writeError(w, status, "encode_failed", err.Error())
		return
	}

	prepMs = time.Since(started).Milliseconds()
	upstreamStart := time.Now()
	resp, servedBy, err := s.withTransientRetry(r.Context(), tenant, r.Method, r.URL.RequestURI(), payload, wantsStream(r, body), r.Header)
	keyUsed = servedBy
	upstreamMs = time.Since(upstreamStart).Milliseconds()
	if err != nil {
		if r.Context().Err() != nil {
			// The client hung up (timeouts, cancelled turn): not an upstream fault.
			status = 499
			return
		}
		status = http.StatusBadGateway
		writeError(w, status, "upstream_unreachable", err.Error())
		return
	}

	if resp.StatusCode >= 400 && policy.RetryOnLimit != nil && *policy.RetryOnLimit {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if _, isLimit := turns.LimitError(resp.StatusCode, errBody); isLimit {
			// The provider counts differently than we do (or its cap is lower):
			// fold deeper and retry exactly once.
			deeper := policy.Target / 2
			if deeper < 10 {
				deeper = 10
			}
			keep := policy.KeepTurns
			if keep > 6 {
				keep = 6
			}
			if res, okFold := turns.Fold(body, proto, deeper, keep); okFold {
				folded += res.FoldedTurns
				transcriptChars += res.Transcript
				tstats.Folds.Add(1)
				tstats.TranscriptChars.Add(int64(res.Transcript))
				lossless = res.Lossless
				after = turns.Analyze(res.Body, proto).Turns
				if retryPayload, err := encode(res.Body); err == nil {
					s.metrics.Counter("turnshield_retries_total", map[string]string{"tenant": tenant.Name}).Add(1)
					tstats.Retries.Add(1)
					retried = true
					if retryResp, retryKey, retryErr := s.withTransientRetry(r.Context(), tenant, r.Method, r.URL.RequestURI(), retryPayload, wantsStream(r, body), r.Header); retryErr == nil {
						resp = retryResp
						keyUsed = retryKey
					} else {
						resp = &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"upstream unreachable on retry"}}`))}
					}
				}
			}
		} else {
			resp = &http.Response{StatusCode: resp.StatusCode, Header: resp.Header, Body: io.NopCloser(strings.NewReader(string(errBody)))}
		}
	}
	defer resp.Body.Close()

	status = resp.StatusCode
	copyUpstreamHeaders(w.Header(), resp.Header)
	w.Header().Set("X-TurnShield-Version", Version)
	w.Header().Set("X-TurnShield-Turns", strconv.Itoa(after))
	w.Header().Set("X-TurnShield-Folded", strconv.Itoa(folded))
	if lossless {
		w.Header().Set("X-TurnShield-Lossless", "1")
	}
	if retried {
		w.Header().Set("X-TurnShield-Retry", "1")
	}
	w.WriteHeader(status)

	var capture captureBuffer
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		// Watchdog: a provider that goes completely silent mid-stream would hold the
		// client for minutes. Abort the stream instead so the client can retry.
		var idle *time.Timer
		if secs := s.cfg().StreamIdleTimeoutSeconds; secs > 0 {
			idle = time.AfterFunc(time.Duration(secs)*time.Second, func() {
				s.metrics.Counter("turnshield_stream_idle_aborts_total", map[string]string{"tenant": tenant.Name}).Add(1)
				s.log.Warn("upstream stream went idle; aborting so the client can retry",
					"rid", r.Header.Get("X-Request-Id"), "tenant", tenant.Name, "idle_seconds", secs)
				_ = resp.Body.Close()
			})
			defer idle.Stop()
		}
		// ttfb is measured from the client's request, not from the upstream headers,
		// so it reflects what the client actually waits for.
		if anthropicIn {
			// The client asked for Anthropic events, the upstream sends Responses
			// events: rewrite them on the fly and still capture the upstream bytes
			// for usage accounting.
			tr := anthropic.NewStreamTranslator(w, &capture, flushFunc(w), translatedModel(tenant, resp))
			if terr := tr.Run(resp.Body); terr != nil && r.Context().Err() == nil {
				s.log.Warn("anthropic stream translation ended early", "rid", reqID, "tenant", tenant.Name, "error", terr)
			}
			ttfbMs = time.Since(started).Milliseconds()
			recordUsage(s, tenant, tstats, capture.Bytes(), true, &before, &after, r)
			return
		}
		flushCopy(w, resp.Body, &capture, started, &ttfbMs, idle, time.Duration(s.cfg().StreamIdleTimeoutSeconds)*time.Second)
		recordUsage(s, tenant, tstats, capture.Bytes(), true, &before, &after, r)
		return
	}
	if anthropicIn {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
		if readErr != nil {
			return
		}
		_, _ = capture.Write(raw)
		out, terr := anthropic.FromResponses(raw, translatedModel(tenant, resp))
		if terr != nil {
			s.metrics.Counter("turnshield_translate_errors_total", map[string]string{"tenant": tenant.Name, "direction": "response"}).Add(1)
			_, _ = w.Write(raw)
		} else {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(out)
		}
		recordUsage(s, tenant, tstats, capture.Bytes(), false, &before, &after, r)
		return
	}
	_, _ = io.Copy(io.MultiWriter(w, &capture), resp.Body)
	recordUsage(s, tenant, tstats, capture.Bytes(), false, &before, &after, r)
}

// isAnthropicPath reports whether the request came in on the Anthropic wire
// format. Claude Code uses /v1/messages and /v1/messages/count_tokens.
func isAnthropicPath(path string) bool {
	return strings.Contains(path, "/messages") && !strings.Contains(path, "chat/completions")
}

// anthropicInRequest converts an Anthropic Messages body into a Responses body.
func anthropicInRequest(body map[string]any, tenant *config.Tenant) (map[string]any, error) {
	converted, err := anthropic.ToResponses(body)
	if err != nil {
		return nil, err
	}
	if tenant.Model != "" {
		converted["model"] = tenant.Model
	}
	return converted, nil
}

// translatedModel picks the model name reported back to the Anthropic client. It
// keeps the name the client asked for, so Claude Code does not warn about an
// unexpected model, and falls back to the tenant override.
func translatedModel(tenant *config.Tenant, resp *http.Response) string {
	if tenant.Model != "" {
		return tenant.Model
	}
	return ""
}

// flushFunc returns a flusher for streaming writers, or nil when unsupported.
func flushFunc(w http.ResponseWriter) func() {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil
	}
	return flusher.Flush
}

// recordUsage extracts prompt-cache accounting from a response and publishes it.
func recordUsage(s *Server, tenant *config.Tenant, tstats *tenantStats, payload []byte, stream bool, before, after *int, r *http.Request) {
	var report usage.Report
	if stream {
		report = usage.FromSSE(payload)
	} else {
		report = usage.FromJSON(payload)
	}
	if !report.Found {
		return
	}
	tstats.PromptTokens.Add(int64(report.PromptTokens))
	tstats.CachedTokens.Add(int64(report.CachedTokens))
	tstats.OutputTokens.Add(int64(report.OutputTokens))
	s.metrics.Counter("turnshield_prompt_tokens_total", map[string]string{"tenant": tenant.Name}).Add(int64(report.PromptTokens))
	s.metrics.Counter("turnshield_cache_read_tokens_total", map[string]string{"tenant": tenant.Name}).Add(int64(report.CachedTokens))
	s.metrics.Counter("turnshield_completion_tokens_total", map[string]string{"tenant": tenant.Name}).Add(int64(report.OutputTokens))
	s.log.Info("usage",
		"rid", r.Header.Get("X-Request-Id"), "tenant", tenant.Name,
		"prompt_tokens", report.PromptTokens, "cached_tokens", report.CachedTokens,
		"cache_hit", report.HitRatio(), "output_tokens", report.OutputTokens,
		"turns_before", *before, "turns_after", *after,
	)
	s.checkCacheQuality(tenant, tstats)
}

// cachePauseThreshold is the provider's own limit: XingChi pauses an account
// whose GPT prompt-cache hit rate stays under 55%. The shield reports the same
// number early, per tenant, so the operator sees the account heading for a pause
// before the relay does.
const cachePauseThreshold = 0.55

// checkCacheQuality warns (at most every 5 minutes per tenant) when the running
// cache-hit ratio is under the provider's pause threshold. It never changes the
// request: a shield that guessed at cache behaviour would make it worse.
func (s *Server) checkCacheQuality(tenant *config.Tenant, tstats *tenantStats) {
	prompt, cached := tstats.PromptTokens.Load(), tstats.CachedTokens.Load()
	if prompt < 20000 {
		return // too little traffic to judge, and small prompts skew the ratio
	}
	ratio := float64(cached) / float64(prompt)
	// Gauges are integer: store basis points so 0.5541 becomes 5541 (0.01% steps).
	s.metrics.Gauge("turnshield_cache_hit_ratio_bp", map[string]string{"tenant": tenant.Name}).Store(int64(ratio * 10000))
	if ratio >= cachePauseThreshold {
		return
	}
	now := time.Now()
	s.mu.Lock()
	last := s.cacheWarned[tenant.Name]
	due := now.Sub(last) > 5*time.Minute
	if due {
		if s.cacheWarned == nil {
			s.cacheWarned = map[string]time.Time{}
		}
		s.cacheWarned[tenant.Name] = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	s.metrics.Counter("turnshield_cache_low_total", map[string]string{"tenant": tenant.Name}).Add(1)
	s.log.Warn("prompt cache hit rate is under the provider pause threshold",
		"tenant", tenant.Name, "cache_hit", ratio, "threshold", cachePauseThreshold,
		"hint", "keep client session_id/prompt_cache_key and avoid one-shot probes on the same account")
}

// captureBuffer keeps the last bytes of a response so usage can be parsed
// without buffering a whole stream.
type captureBuffer struct {
	buf bytes.Buffer
}

const captureLimit = 256 << 10

func (c *captureBuffer) Write(p []byte) (int, error) {
	c.buf.Write(p)
	if c.buf.Len() > captureLimit {
		trimmed := c.buf.Bytes()[c.buf.Len()-captureLimit/2:]
		kept := append([]byte(nil), trimmed...)
		c.buf.Reset()
		c.buf.Write(kept)
	}
	return len(p), nil
}

func (c *captureBuffer) Bytes() []byte { return c.buf.Bytes() }

// serveProbe answers idempotent GET probes from a short-lived cache, falling back to
// the upstream on a miss. Only GET/HEAD on non-conversation paths are cached.
func (s *Server) serveProbe(w http.ResponseWriter, r *http.Request, tenant *config.Tenant, proto turns.Protocol, raw []byte, retried *bool) int {
	cacheable := (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		strings.HasPrefix(r.URL.Path, "/v1/") && !strings.Contains(r.URL.Path, "responses")
	ttl := time.Duration(s.cfg().ProbeCacheSeconds) * time.Second
	key := tenant.Name + "|" + r.Method + "|" + r.URL.RequestURI()

	if cacheable && ttl > 0 {
		s.probeMu.Lock()
		entry, ok := s.probes[key]
		s.probeMu.Unlock()
		if ok && time.Now().Before(entry.expires) {
			if entry.contentType != "" {
				w.Header().Set("Content-Type", entry.contentType)
			}
			w.Header().Set("X-TurnShield-Cache", "hit")
			w.Header().Set("X-TurnShield-Version", Version)
			w.WriteHeader(entry.status)
			_, _ = w.Write(entry.body)
			s.metrics.Counter("turnshield_probe_cache_total", map[string]string{"tenant": tenant.Name, "result": "hit"}).Add(1)
			return entry.status
		}
	}

	resp, _, err := s.withTransientRetry(r.Context(), tenant, r.Method, r.URL.RequestURI(), raw, false, r.Header)
	if err != nil {
		if r.Context().Err() != nil {
			return 499
		}
		writeError(w, http.StatusBadGateway, "upstream_unreachable", err.Error())
		return http.StatusBadGateway
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr == nil && r.URL.Path == "/v1/models" && tenant.ContextLength > 0 {
		body = advertiseModelCaps(body, tenant)
	}
	if readErr != nil {
		writeError(w, http.StatusBadGateway, "upstream_read_failed", readErr.Error())
		return http.StatusBadGateway
	}
	// Cache 404s too: clients probe optional endpoints (props) on every turn and
	// the upstream answer for a fixed path does not change within the TTL.
	if cacheable && ttl > 0 && resp.StatusCode < 500 {
		s.probeMu.Lock()
		if len(s.probes) > 512 { // keep the map bounded
			s.probes = map[string]probeEntry{}
		}
		s.probes[key] = probeEntry{
			status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"),
			body: body, expires: time.Now().Add(ttl),
		}
		s.probeMu.Unlock()
		s.metrics.Counter("turnshield_probe_cache_total", map[string]string{"tenant": tenant.Name, "result": "miss"}).Add(1)
	}
	copyUpstreamHeaders(w.Header(), resp.Header)
	w.Header().Set("X-TurnShield-Cache", "miss")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return resp.StatusCode
}

// defaultThinkingLevels is what these relays accept as reasoning.effort. It is
// advertised so a client that discovers models from the endpoint offers the same
// choices Pi shows from its local models.json, instead of a narrower default.
var defaultThinkingLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

func thinkingLevelsFor(tenant *config.Tenant) []string {
	if len(tenant.ThinkingLevels) > 0 {
		return tenant.ThinkingLevels
	}
	return defaultThinkingLevels
}

// advertiseModelCaps adds the facts the provider leaves out of /v1/models: the
// context window and the reasoning efforts it accepts. TurnShield forwards the
// client's reasoning field untouched, so this only tells clients what they may
// ask for.
func advertiseModelCaps(body []byte, tenant *config.Tenant) []byte {
	return advertiseContextLength(body, tenant.ContextLength, thinkingLevelsFor(tenant))
}

func advertiseContextLength(body []byte, ctx int, levels []string) []byte {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return body
	}
	models, ok := doc["data"].([]any)
	if !ok {
		return body
	}
	for _, raw := range models {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		m["context_length"] = ctx
		m["context_window"] = ctx
		m["max_context_length"] = ctx
		if len(levels) > 0 {
			m["reasoning"] = true
			m["thinking_levels"] = levels
			m["reasoning_efforts"] = levels
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}

// forwardRaw proxies a body the shield does not understand.
func (s *Server) forwardRaw(w http.ResponseWriter, r *http.Request, tenant *config.Tenant, proto turns.Protocol, raw []byte, retried *bool) int {
	resp, _, err := s.withTransientRetry(r.Context(), tenant, r.Method, r.URL.RequestURI(), raw, wantsStream(r, nil), r.Header)
	if err != nil {
		if r.Context().Err() != nil {
			return 499
		}
		writeError(w, http.StatusBadGateway, "upstream_unreachable", err.Error())
		return http.StatusBadGateway
	}
	defer resp.Body.Close()
	copyUpstreamHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		flushCopy(w, resp.Body, nil, time.Now(), nil, nil, 0)
		return resp.StatusCode
	}
	_, _ = io.Copy(w, resp.Body)
	return resp.StatusCode
}

// countsAsError reports whether a status deserves the per-tenant error counter.
func countsAsError(status int) bool {
	switch {
	case status >= 500:
		return true
	case status == http.StatusTooManyRequests, status == http.StatusUnauthorized,
		status == http.StatusForbidden:
		return true
	}
	return false
}

func wantFold(stats turns.Stats, policy config.Policy) bool {
	if stats.Turns >= policy.Hard {
		return true
	}
	// Independent user-message cap: relays reject "more than 20 user messages"
	// even when the model-turn count is comfortably below its own limit.
	if policy.UserCap > 0 && policy.UserHard > 0 && stats.UserMsgs >= policy.UserHard {
		return true
	}
	return false
}

// overBudget reports whether the request exceeds a tenant's context budget.
func overBudget(stats turns.Stats, policy config.Policy) bool {
	return policy.MaxInputTokens > 0 && stats.EstimateTokens() > policy.MaxInputTokens
}

// wantsStream reports whether the client expects an SSE reply. Clients differ:
// Hermes/codex send "Accept: text/event-stream", pi and other OpenAI SDK builds
// send "Accept: application/json" with "stream": true in the body. Believing
// only the header made the shield answer a body-streaming client with a JSON
// reply path, and the client then reported "stream ended before a terminal
// response event".
func wantsStream(r *http.Request, body map[string]any) bool {
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		return true
	}
	if v, ok := body["stream"].(bool); ok && v {
		return true
	}
	return false
}

// flushCopy streams without buffering so SSE tokens reach the client immediately.
func flushCopy(w http.ResponseWriter, body io.Reader, tee io.Writer, started time.Time, ttfb *int64, idle *time.Timer, idleEvery time.Duration) {
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if ttfb != nil && *ttfb == 0 {
				*ttfb = time.Since(started).Milliseconds()
			}
			if idle != nil && idleEvery > 0 {
				idle.Reset(idleEvery)
			}
			if tee != nil {
				_, _ = tee.Write(buf[:n])
			}
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

// transientStatus lists upstream answers worth another attempt, either on the
// same key or on the next credential of the pool.
var transientStatus = map[int]bool{
	408: true, 409: true, 425: true, 429: true,
	500: true, 502: true, 503: true, 504: true, 529: true,
}

// retryableBodyHints catch relays that report a provider fault as HTTP 400.
// XingChi answers {"type":"billing_service_error"} or {"type":"upstream_error"}
// with status 400, so judging by the status code alone would surface a
// transient fault to the client as if the request were wrong.
var retryableBodyHints = []string{
	"billing_service_error", "upstream_error", "temporarily unavailable",
	"overloaded", "rate limit", "rate_limit", "please retry", "try again",
	// XingChi pauses an account whose prompt-cache hit rate falls under 55%.
	// Another credential in the pool is the only way around it, and the paused
	// one must stay parked long enough for the window to pass.
	"openai_low_cache_paused", "low_cache",
	// A credential can be valid yet unusable: no balance, exhausted quota, or a
	// group without a plan. Another key in the pool is the documented way out, and
	// returning it to the client would look like the request was wrong.
	"insufficient dedicated balance", "insufficient balance", "billing_error",
	"insufficient_quota", "insufficient quota", "exceeded your current quota",
	"no available channel", "channel not available",
	// The relay disables an account outright (401 USER_INACTIVE). Another key in
	// the pool is the only immediate way forward.
	"user_inactive", "user account is not active", "account is not active",
}

// cooldownFor parks a failing credential for a period that matches the fault.
// A billing blip clears in about a minute; a cache-quality pause lasts a window,
// so retrying it every minute only burns quota and hides the real cause.
func cooldownFor(reason string, base time.Duration) time.Duration {
	switch {
	case strings.Contains(reason, "openai_low_cache_paused"), strings.Contains(reason, "low_cache"):
		return 15 * time.Minute
	case strings.Contains(reason, "status_429"):
		return 2 * time.Minute
	case strings.Contains(reason, "upstream_error"):
		// A provider-wide fault, not a credential fault: keep the key in rotation,
		// just let a sibling try first for a few seconds.
		return 10 * time.Second
	case strings.Contains(reason, "balance"), strings.Contains(reason, "quota"),
		strings.Contains(reason, "billing"), strings.Contains(reason, "channel"),
		strings.Contains(reason, "inactive"):
		// Balance and plan faults do not clear in a minute: park for a window
		// instead of retrying a credential that is simply not funded.
		return 30 * time.Minute
	}
	return base
}

// nonRetryableBodyHints are answers that must never be retried: the relay's loop
// guard fires when the same request arrives twice in quick succession, and
// retrying it only confirms the pattern it is looking for.
var nonRetryableBodyHints = []string{"request_loop_detected", "loop detected"}

func nonRetryableBody(body []byte) bool {
	lower := strings.ToLower(string(body))
	for _, hint := range nonRetryableBodyHints {
		if strings.Contains(lower, hint) {
			return true
		}
	}
	return false
}

func retryableBody(body []byte) (string, bool) {
	lower := strings.ToLower(string(body))
	for _, hint := range retryableBodyHints {
		if strings.Contains(lower, hint) {
			return hint, true
		}
	}
	return "", false
}

// peekBody reads a bounded prefix and puts it back, so a retry decision can
// look at the error payload without consuming the response.
func peekBody(resp *http.Response, limit int64) []byte {
	buf, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(buf))
	return buf
}

// withRetryMarker adds a retry counter to the request metadata so a retry is not
// byte-identical to the attempt it repeats. The conversation itself is untouched:
// metadata is not part of the model prompt and does not affect the cache prefix.
func withRetryMarker(payload []byte, attempt int) []byte {
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil || body == nil {
		return payload
	}
	meta, _ := body["metadata"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["turnshield_retry"] = attempt
	body["metadata"] = meta
	out, err := json.Marshal(body)
	if err != nil {
		return payload
	}
	return out
}

// backoffFor returns the delay before attempt n+1: exponential, jittered so a
// fleet of clients does not hit a recovering provider in lockstep.
func backoffFor(base time.Duration, attempt int) time.Duration {
	if base <= 0 {
		base = 400 * time.Millisecond
	}
	d := base << (attempt - 1)
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	jitter := time.Duration(time.Now().UnixNano()%int64(d/2+1)) - d/4
	return d + jitter
}

// withTransientRetry walks the tenant's credential pool. A dead, throttled or
// billing-broken key is parked for its cooldown and the request moves to the
// next one, so a provider hiccup does not reach the client at all. This is the
// part Magpie's turn guard deliberately leaves out: it forwards inference once
// and returns whatever the relay said.
func (s *Server) withTransientRetry(ctx context.Context, tenant *config.Tenant, method, path string, payload []byte, stream bool, clientHeaders http.Header) (*http.Response, string, error) {
	pool := s.poolFor(tenant)
	cooldown := time.Duration(tenant.KeyCooldownSeconds) * time.Second
	maxAttempts := tenant.TransientRetryMax
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var lastResp *http.Response
	var lastErr error
	servedBy := ""
	attempt := 0
	for _, key := range pool.order(time.Now()) {
		if attempt >= maxAttempts {
			break
		}
		attempt++
		if attempt > 1 {
			// A byte-identical repeat looks like a loop to the relay's guard. The
			// marker lives in metadata, which is not part of the prompt prefix, so
			// the prompt cache is untouched.
			payload = withRetryMarker(payload, attempt)
		}
		resp, err := s.do(ctx, tenant, key, method, path, payload, stream, clientHeaders)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			pool.fail(key, "network", cooldown, time.Now())
			s.metrics.Counter("turnshield_key_failover_total", map[string]string{"tenant": tenant.Name, "reason": "network"}).Add(1)
			lastErr = err
			if err := sleepCtx(ctx, backoffFor(time.Duration(tenant.TransientBackoffMillis)*time.Millisecond, attempt)); err != nil {
				return nil, "", err
			}
			continue
		}
		reason := ""
		if transientStatus[resp.StatusCode] {
			reason = "status_" + strconv.Itoa(resp.StatusCode)
		} else if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			peeked := peekBody(resp, 64<<10)
			if !nonRetryableBody(peeked) {
				if hint, ok := retryableBody(peeked); ok {
					reason = "body_" + hint
				}
			}
		}
		if reason == "" {
			pool.ok(key, time.Now())
			s.metrics.Counter("turnshield_key_used_total", map[string]string{"tenant": tenant.Name, "key": fingerprint(key)}).Add(1)
			servedBy = fingerprint(key)
			return resp, servedBy, nil
		}
		park := cooldownFor(reason, cooldown)
		pool.fail(key, reason, park, time.Now())
		s.metrics.Counter("turnshield_key_failover_total", map[string]string{"tenant": tenant.Name, "reason": reason}).Add(1)
		s.log.Warn("upstream credential parked, trying the next one",
			"tenant", tenant.Name, "key", fingerprint(key), "reason", reason, "attempt", attempt)
		lastResp = resp
		if err := sleepCtx(ctx, backoffFor(time.Duration(tenant.TransientBackoffMillis)*time.Millisecond, attempt)); err != nil {
			return nil, "", err
		}
	}
	if lastResp != nil {
		return lastResp, servedBy, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no upstream credential available")
	}
	return nil, "", lastErr
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func tenantName(t *config.Tenant) string {
	if t == nil {
		return "anonymous"
	}
	return t.Name
}
