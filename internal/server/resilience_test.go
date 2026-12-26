package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/local/turnshield/internal/config"
	"github.com/local/turnshield/internal/turns"
)

// The relay caps user messages independently of model turns. A history with 18
// user messages and few assistant turns must fold before it is forwarded, and
// the folded request must stay under the cap.
func TestFoldsOnUserMessageCap(t *testing.T) {
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp","object":"response","output":[]}`))
	}, 0, func(cfg *config.Config) {
		cfg.Defaults.UserCap, cfg.Defaults.UserHard, cfg.Defaults.UserTarget = 20, 16, 8
		cfg.Tenants[0].UserCap, cfg.Tenants[0].UserHard, cfg.Tenants[0].UserTarget = 20, 16, 8
	})

	items := make([]any, 0, 40)
	for i := 0; i < 24; i++ {
		items = append(items,
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "question"}}},
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "answer"}}},
		)
	}
	resp := rig.post(t, "/v1/responses", map[string]any{"model": "m", "input": items}, "shk_test", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("X-TurnShield-Folded") == "" {
		t.Fatal("expected a fold on the user-message cap")
	}
	sent, _ := rig.lastBody.Load().(map[string]any)
	if sent == nil {
		t.Fatal("upstream saw no body")
	}
	got := turns.Analyze(sent, turns.Responses)
	if got.UserMsgs >= 20 {
		t.Fatalf("forwarded %d user messages, cap is 20", got.UserMsgs)
	}
}

// A billing or overload fault on one credential must not reach the client: the
// request moves to the next key in the pool and the parked key is reported.
func TestFailsOverToNextCredential(t *testing.T) {
	var primaryCalls, backupCalls atomic.Int64
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer key-one" {
			primaryCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"Billing service temporarily unavailable.","type":"billing_service_error"}}`))
			return
		}
		backupCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp","object":"response","output":[]}`))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].UpstreamKeys = []string{"key-one", "key-two"}
		cfg.Tenants[0].UpstreamKey = "key-one"
		cfg.Tenants[0].KeyCooldownSeconds = 60
		cfg.Tenants[0].TransientRetryMax = 2
		cfg.Tenants[0].TransientBackoffMillis = 1
	})

	body := map[string]any{"model": "m", "input": []any{
		map[string]any{"type": "message", "role": "user", "content": "hi"},
	}}
	resp := rig.post(t, "/v1/responses", body, "shk_test", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 after failover", resp.StatusCode)
	}
	if primaryCalls.Load() != 1 || backupCalls.Load() != 1 {
		t.Fatalf("calls primary=%d backup=%d, want 1 and 1", primaryCalls.Load(), backupCalls.Load())
	}

	// The parked key is skipped on the following request: the backup answers
	// first, so the client does not pay the billing failure again.
	resp2 := rig.post(t, "/v1/responses", body, "shk_test", false)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second status = %d, want 200", resp2.StatusCode)
	}
	if primaryCalls.Load() != 1 {
		t.Fatalf("parked key was retried immediately (calls=%d)", primaryCalls.Load())
	}
}

// A relay that reports a provider fault inside an HTTP 400 body must still be
// treated as retryable, otherwise the fault is blamed on the client request.
func TestRetryableBodyClassification(t *testing.T) {
	cases := map[string]bool{
		`{"error":{"type":"billing_service_error"}}`:                              true,
		`{"error":{"message":"Upstream request failed","type":"upstream_error"}}`: true,
		`{"error":{"message":"invalid model"}}`:                                   false,
		`{"error":{"type":"invalid_request_error"}}`:                              false,
	}
	for body, want := range cases {
		if _, got := retryableBody([]byte(body)); got != want {
			t.Fatalf("%s -> retryable=%v, want %v", body, got, want)
		}
	}
}

func TestBackoffGrowsAndIsBounded(t *testing.T) {
	base := 100 * time.Millisecond
	if d := backoffFor(base, 1); d < 50*time.Millisecond || d > 200*time.Millisecond {
		t.Fatalf("attempt 1 delay = %v", d)
	}
	if d := backoffFor(base, 6); d > 9*time.Second {
		t.Fatalf("attempt 6 delay = %v, must stay bounded", d)
	}
	if backoffFor(base, 3) <= backoffFor(base, 1)/2 {
		t.Fatal("backoff should grow with attempts")
	}
}

// The pool never exposes a credential: the admin view only carries a short
// fingerprint, so a dashboard screenshot cannot leak a provider key.
func TestKeyPoolSnapshotDoesNotLeakKeys(t *testing.T) {
	pool := newKeyPool([]string{"sk-live-secret-one", "sk-live-secret-two"})
	pool.fail("sk-live-secret-one", "status_503", time.Minute, time.Now())
	raw, err := json.Marshal(pool.snapshot(time.Now()))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "sk-live-secret") {
		t.Fatalf("snapshot leaked a key: %s", raw)
	}
	if !strings.Contains(string(raw), `"healthy":false`) {
		t.Fatalf("parked key not reported: %s", raw)
	}
}

// XingChi pauses an account whose prompt-cache hit rate drops below 55% and
// answers 429 openai_low_cache_paused. That is not a per-request fault: the
// credential must be parked for a window, not retried every minute.
func TestLowCachePauseParksTheKey(t *testing.T) {
	if d := cooldownFor("body_openai_low_cache_paused", time.Minute); d < 10*time.Minute {
		t.Fatalf("parked %v, want a long window", d)
	}
	if d := cooldownFor("status_503", time.Minute); d != time.Minute {
		t.Fatalf("status_503 parked %v, want the base cooldown", d)
	}
	if _, ok := retryableBody([]byte(`{"code":"openai_low_cache_paused","type":"permission_error"}`)); !ok {
		t.Fatal("openai_low_cache_paused must be recognised as a credential fault")
	}
}

// Claude Code talks Anthropic, the relay talks Responses. The shield must
// translate in both directions, keep the tenant model override, and still fold
// with the same rules.
func TestAnthropicMessagesAreTranslated(t *testing.T) {
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_7","model":"alt-model","status":"completed",
			"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi there"}]}],
			"usage":{"input_tokens":11,"output_tokens":3}}`))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].Model = "alt-model"
	})

	resp := rig.post(t, "/v1/messages", map[string]any{
		"model": "claude-sonnet-4-5", "max_tokens": 1024, "system": "be brief",
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "hello"}}}},
	}, "shk_test", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	msg := decodeJSON(t, raw)
	if msg["type"] != "message" || msg["role"] != "assistant" {
		t.Fatalf("client did not receive an anthropic message: %s", raw)
	}
	if msg["stop_reason"] != "end_turn" {
		t.Fatalf("stop_reason = %v", msg["stop_reason"])
	}
	upstream, _ := rig.lastBody.Load().(map[string]any)
	if upstream == nil {
		t.Fatal("upstream saw nothing")
	}
	if _, ok := upstream["input"].([]any); !ok {
		t.Fatalf("upstream body is not a Responses request: %v", upstream)
	}
	if upstream["model"] != "alt-model" {
		t.Fatalf("tenant model override not applied: %v", upstream["model"])
	}
	if upstream["instructions"] != "be brief" {
		t.Fatalf("system prompt lost: %v", upstream["instructions"])
	}
	if got, _ := rig.lastPath.Load().(string); got != "/responses" {
		t.Fatalf("upstream path = %q, want /responses", got)
	}
}

// count_tokens must be answered locally: a probe that reaches the relay counts
// against the account and caches nothing, which is exactly what pauses it.
func TestAnthropicCountTokensStaysLocal(t *testing.T) {
	var upstreamCalls atomic.Int64
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}, 0, nil)

	resp := rig.post(t, "/v1/messages/count_tokens", map[string]any{
		"model":    "claude-sonnet-4-5",
		"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("token ", 500)}},
	}, "shk_test", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body := decodeJSON(t, mustRead(t, resp))
	if n, _ := body["input_tokens"].(float64); n <= 0 {
		t.Fatalf("estimate = %v", body["input_tokens"])
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("count_tokens reached the provider %d times", upstreamCalls.Load())
	}
}

func decodeJSON(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return m
}

func mustRead(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return raw
}

// End to end: an Anthropic streaming client must receive Anthropic events even
// though the relay answers with Responses events.
func TestAnthropicStreamIsRewritten(t *testing.T) {
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		events := []string{
			`event: response.created
data: {"type":"response.created","response":{"id":"resp_9","model":"alt-model","usage":{"input_tokens":7}}}`,
			`event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"ok"}`,
			`event: response.output_item.added
data: {"type":"response.output_item.added","item":{"type":"function_call","id":"fc_9","call_id":"toolu_9","name":"Bash"}}`,
			`event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","item_id":"fc_9","delta":"{\"cmd\":\"ls\"}"}`,
			`event: response.completed
data: {"type":"response.completed","response":{"status":"completed","usage":{"output_tokens":4}}}`,
			``,
		}
		_, _ = w.Write([]byte(strings.Join(events, "\n\n")))
	}, 0, func(cfg *config.Config) { cfg.Tenants[0].Model = "alt-model" })

	resp := rig.post(t, "/v1/messages", map[string]any{
		"model": "claude-sonnet-4-5", "max_tokens": 512, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "run ls"}},
	}, "shk_test", true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	out := string(mustRead(t, resp))
	for _, want := range []string{
		"event: message_start", "event: content_block_delta", `"text":"ok"`,
		`"type":"tool_use"`, `"name":"Bash"`, `"type":"input_json_delta"`,
		`"stop_reason":"tool_use"`, "event: message_stop",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// A key can be valid but unusable: 403 "insufficient dedicated balance for this
// group". That is a credential fault, not a client error, so it must fail over.
func TestBalanceFaultsFailOver(t *testing.T) {
	if _, ok := retryableBody([]byte(`{"message":"insufficient dedicated balance for this group","type":"billing_error"}`)); !ok {
		t.Fatal("balance fault must be treated as a credential fault")
	}
	if d := cooldownFor("body_insufficient dedicated balance", time.Minute); d < 20*time.Minute {
		t.Fatalf("balance fault parked %v, want a long window", d)
	}

	var primary, backup atomic.Int64
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer broke-key" {
			primary.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"insufficient dedicated balance for this group","type":"billing_error"}`))
			return
		}
		backup.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","object":"response","output":[]}`))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].UpstreamKeys = []string{"broke-key", "funded-key"}
		cfg.Tenants[0].UpstreamKey = "broke-key"
		cfg.Tenants[0].TransientBackoffMillis = 1
		cfg.Tenants[0].TransientRetryMax = 2
	})
	resp := rig.post(t, "/v1/responses", map[string]any{"model": "m", "input": []any{
		map[string]any{"type": "message", "role": "user", "content": "hi"}}}, "shk_test", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the funded key", resp.StatusCode)
	}
	if primary.Load() != 1 || backup.Load() != 1 {
		t.Fatalf("primary=%d backup=%d", primary.Load(), backup.Load())
	}
}

// Two tenants that share a credential share its health: parking it in one must
// park it everywhere. Before this, the same fingerprint showed "parked" in one
// tenant and "healthy" in another while both called the same account.
func TestKeyHealthIsSharedAcrossTenants(t *testing.T) {
	book := newHealthBook()
	a := newKeyPool([]string{"same-key"}).withHealth(book)
	b := newKeyPool([]string{"same-key"}).withHealth(book)
	a.fail("same-key", "status_502", time.Minute, time.Now())
	if healthy := b.snapshot(time.Now())[0].Healthy; healthy {
		t.Fatal("second tenant still considers the parked key healthy")
	}
	b.ok("same-key", time.Now())
	if healthy := a.snapshot(time.Now())[0].Healthy; !healthy {
		t.Fatal("recovering the key in one tenant must clear it for both")
	}
}

// upstream_error is the relay's own upstream failing, not the credential, so it
// must not park a key for long: a 30 minute park on a provider-wide fault would
// take every key out of rotation.
func TestUpstreamErrorParksBriefly(t *testing.T) {
	if d := cooldownFor("body_upstream_error", time.Minute); d > 30*time.Second {
		t.Fatalf("upstream_error parked %v, want a short window", d)
	}
}

// The relay's loop guard treats a byte-identical repeat as a loop. A retry must
// therefore differ, and the difference must not touch the prompt prefix (which
// would reset the cache): metadata is the right place.
func TestRetryMarkerKeepsPromptAndChangesBody(t *testing.T) {
	original := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":"hi"}],"instructions":"sys"}`)
	marked := withRetryMarker(original, 2)
	var before, after map[string]any
	_ = json.Unmarshal(original, &before)
	if err := json.Unmarshal(marked, &after); err != nil {
		t.Fatalf("marker produced invalid json: %v", err)
	}
	if string(marked) == string(original) {
		t.Fatal("retry payload is byte identical, the loop guard will fire")
	}
	if after["instructions"] != before["instructions"] {
		t.Fatal("instructions changed: cache prefix would reset")
	}
	a, b := before["input"].([]any), after["input"].([]any)
	if len(a) != len(b) {
		t.Fatal("input changed")
	}
	meta := after["metadata"].(map[string]any)
	if meta["turnshield_retry"].(float64) != 2 {
		t.Fatalf("marker = %v", meta)
	}
}

func TestLoopDetectionIsNeverRetried(t *testing.T) {
	body := []byte(`{"error":{"code":"request_loop_detected","message":"loop detected"}}`)
	if !nonRetryableBody(body) {
		t.Fatal("loop detection must stop retries")
	}
	if _, ok := retryableBody(body); ok {
		t.Fatal("loop detection must not be classified retryable")
	}
}

// The relay accepts reasoning.effort up to "max" but does not say so in its model
// list, and the shield must not touch a reasoning field it forwards. Both are
// pinned here: the advertised list, and the untouched body.
func TestModelsAdvertiseThinkingLevels(t *testing.T) {
	raw := []byte(`{"object":"list","data":[{"id":"alt-model","object":"model"}]}`)
	tenant := &config.Tenant{Policy: config.Policy{ContextLength: 1050000}}
	out := advertiseContextLength(raw, tenant.ContextLength, thinkingLevelsFor(tenant))
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	m := doc["data"].([]any)[0].(map[string]any)
	levels, _ := m["thinking_levels"].([]any)
	if len(levels) != 6 || levels[5] != "max" {
		t.Fatalf("thinking levels = %v", m["thinking_levels"])
	}
	if m["reasoning"] != true {
		t.Fatal("model not marked as reasoning-capable")
	}
	if m["context_length"].(float64) != 1050000 {
		t.Fatalf("context length = %v", m["context_length"])
	}
}

func TestNormalizeKeepsReasoningField(t *testing.T) {
	body := map[string]any{
		"model":     "alt-model",
		"input":     []any{map[string]any{"type": "message", "role": "user", "content": "hi"}},
		"reasoning": map[string]any{"effort": "max", "summary": "auto"},
	}
	out, _ := turns.Normalize(body, turns.Responses)
	r, ok := out["reasoning"].(map[string]any)
	if !ok || r["effort"] != "max" {
		t.Fatalf("reasoning was altered: %v", out["reasoning"])
	}
}

// A tenant configured as a harness must be reported as that harness, and must
// carry a session id upstream: relay prompt caches are keyed by it.
func TestTenantHarnessOverridesClientDetection(t *testing.T) {
	var seenSession, seenAgent atomic.Value
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		seenSession.Store(r.Header.Get("session_id"))
		seenAgent.Store(r.Header.Get("User-Agent"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","object":"response","output":[]}`))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].Harness = "codex"
		cfg.Tenants[0].UserAgent = "codex_cli_rs/0.170.0"
		cfg.Tenants[0].CacheKey = "derive"
	})

	resp := rig.post(t, "/v1/responses", map[string]any{"model": "m", "input": []any{
		map[string]any{"type": "message", "role": "user", "content": "hi"}}}, "shk_test", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got, _ := seenAgent.Load().(string); got != "codex_cli_rs/0.170.0" {
		t.Fatalf("upstream User-Agent = %q", got)
	}
	if got, _ := seenSession.Load().(string); got == "" {
		t.Fatal("no session_id reached the provider: the prompt cache cannot be keyed")
	}
}
