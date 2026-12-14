package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/local/turnshield/internal/config"
	"github.com/local/turnshield/internal/turns"
)

type testRig struct {
	shield   *httptest.Server
	upstream *httptest.Server
	seen     atomic.Int64
	lastBody atomic.Value // map[string]any
}

func newRig(t *testing.T, handler http.HandlerFunc, rpm int) *testRig {
	return newRigWith(t, handler, rpm, nil)
}

func newRigWith(t *testing.T, handler http.HandlerFunc, rpm int, mutate func(*config.Config)) *testRig {
	t.Helper()
	rig := &testRig{}
	rig.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		rig.lastBody.Store(body)
		rig.seen.Add(1)
		handler(w, r)
	}))
	t.Cleanup(rig.upstream.Close)

	yes := true
	cfg := &config.Config{
		Listen:          ":0",
		Upstream:        rig.upstream.URL,
		UpstreamTimeout: 30 * time.Second,
		Defaults: config.Policy{
			Cap: 100, Hard: 80, Target: 45, KeepTurns: 30, RetryOnLimit: &yes,
		},
		Tenants: []config.Tenant{{
			Name:        "test",
			Keys:        []string{"shk_test"},
			UpstreamKey: "upstream-secret",
			RPM:         rpm,
			Policy:      config.Policy{Cap: 100, Hard: 80, Target: 45, KeepTurns: 30, RetryOnLimit: &yes},
		}},
	}
	if mutate != nil {
		mutate(cfg)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rig.shield = httptest.NewServer(New(cfg, logger).Handler())
	t.Cleanup(rig.shield.Close)
	return rig
}

func (r *testRig) post(t *testing.T, path string, body any, key string, stream bool) *http.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, r.shield.URL+path, strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	resp, err := r.shield.Client().Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	return resp
}

func responsesBody(turnsCount, callsPerTurn int) map[string]any {
	items := []any{
		map[string]any{"type": "message", "role": "system", "content": []any{map[string]any{"type": "input_text", "text": "keep it short"}}},
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "ship the feature"}}},
	}
	for turn := 0; turn < turnsCount; turn++ {
		items = append(items, map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("step %d", turn)}}})
		for call := 0; call < callsPerTurn; call++ {
			id := fmt.Sprintf("c_%d_%d", turn, call)
			items = append(items, map[string]any{"type": "function_call", "name": "bash", "call_id": id, "arguments": "{}"})
			items = append(items, map[string]any{"type": "function_call_output", "call_id": id, "output": "done"})
		}
		items = append(items, map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": fmt.Sprintf("go on %d", turn)}}})
	}
	return map[string]any{"model": "gpt-6.3-astra", "input": items, "store": true, "previous_response_id": "resp_old"}
}

func TestMissingKeyIsRejected(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }, 0)
	resp := rig.post(t, "/v1/responses", responsesBody(1, 1), "", false)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if rig.seen.Load() != 0 {
		t.Fatal("upstream must not be contacted without a key")
	}
}

func TestFoldsBeforeForwarding(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","output":[]}`))
	}, 0)
	resp := rig.post(t, "/v1/responses", responsesBody(20, 3), "shk_test", false) // 80 turns
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := rig.lastBody.Load().(map[string]any)
	got := turns.Analyze(body, turns.Responses).Turns
	if got > 45 {
		t.Fatalf("upstream received %d turns, want <= 45", got)
	}
	if body["store"] != false {
		t.Fatal("store must be forced to false")
	}
	if _, exists := body["previous_response_id"]; exists {
		t.Fatal("previous_response_id must be stripped")
	}
	if instr, _ := body["instructions"].(string); !strings.Contains(instr, "keep it short") {
		t.Fatalf("system prompt must be hoisted into instructions, got %q", instr)
	}
	if resp.Header.Get("X-TurnShield-Folded") == "" || resp.Header.Get("X-TurnShield-Folded") == "0" {
		t.Fatal("expected X-TurnShield-Folded header")
	}
}

func TestRetriesOnceWhenProviderRefuses(t *testing.T) {
	var calls atomic.Int64
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"code":"session_turn_limit_exceeded","message":"reached 100 model turns"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_2","output":[]}`))
	}, 0)

	resp := rig.post(t, "/v1/responses", responsesBody(20, 3), "shk_test", false)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 after retry", resp.StatusCode)
	}
	if resp.Header.Get("X-TurnShield-Retry") != "1" {
		t.Fatal("expected retry header")
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
}

func TestStreamingIsPassedThrough(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 3; i++ {
			fmt.Fprintf(w, "data: {\"delta\":%d}\n\n", i)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}, 0)
	resp := rig.post(t, "/v1/responses", responsesBody(2, 1), "shk_test", true)
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	if strings.Count(string(body), "data:") != 3 {
		t.Fatalf("stream truncated: %q", string(body))
	}
}

func TestRateLimit(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }, 1)
	first := rig.post(t, "/v1/responses", responsesBody(1, 1), "shk_test", false)
	first.Body.Close()
	second := rig.post(t, "/v1/responses", responsesBody(1, 1), "shk_test", false)
	defer second.Body.Close()
	if second.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", second.StatusCode)
	}
}

func TestMetricsExposeCounts(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }, 0)
	rig.post(t, "/v1/responses", responsesBody(1, 1), "shk_test", false).Body.Close()
	resp, err := rig.shield.Client().Get(rig.shield.URL + "/metrics")
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, want := range []string{"turnshield_requests_total", "turnshield_upstream_seconds_bucket", "turnshield_uptime_seconds"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("metrics missing %q", want)
		}
	}
}

func TestProxyFoldIsLossless(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}, 0)

	body := responsesBody(20, 3)
	// Put a unique marker in the oldest tool output.
	items := body["input"].([]any)
	for _, raw := range items {
		item := raw.(map[string]any)
		if item["type"] == "function_call_output" {
			item["output"] = "RARE-MARKER-12345 " + fmt.Sprint(item["output"])
			break
		}
	}

	resp := rig.post(t, "/v1/responses", body, "shk_test", false)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if resp.Header.Get("X-TurnShield-Lossless") != "1" {
		t.Fatal("expected lossless marker header")
	}
	forwarded, _ := rig.lastBody.Load().(map[string]any)
	raw, _ := json.Marshal(forwarded["input"])
	if !strings.Contains(string(raw), "RARE-MARKER-12345") {
		t.Fatal("oldest tool output disappeared during the fold")
	}
}

func TestAdminStatsNeedsToken(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }, 0)
	resp, err := rig.shield.Client().Get(rig.shield.URL + "/admin/stats")
	if err != nil {
		t.Fatalf("admin: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
}

func TestDerivedCacheKeyIsStable(t *testing.T) {
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}, 0, func(c *config.Config) {
		c.Tenants[0].Policy.CacheKey = "derive"
	})

	keys := []string{}
	for i := 0; i < 2; i++ {
		resp := rig.post(t, "/v1/responses", responsesBody(2, 1), "shk_test", false)
		resp.Body.Close()
		body, _ := rig.lastBody.Load().(map[string]any)
		key, _ := body["prompt_cache_key"].(string)
		keys = append(keys, key)
	}
	if keys[0] == "" || !strings.HasPrefix(keys[0], "tsh_") {
		t.Fatalf("derived key missing: %q", keys[0])
	}
	if keys[0] != keys[1] {
		t.Fatalf("derived key must be stable: %q vs %q", keys[0], keys[1])
	}
}

func TestCacheUsageIsRecorded(t *testing.T) {
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"input_tokens":1000,"output_tokens":20,"input_tokens_details":{"cached_tokens":800}}}`))
	}, 0, func(c *config.Config) {})

	resp := rig.post(t, "/v1/responses", responsesBody(1, 1), "shk_test", false)
	resp.Body.Close()

	mresp, err := rig.shield.Client().Get(rig.shield.URL + "/metrics")
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	defer mresp.Body.Close()
	body, _ := io.ReadAll(mresp.Body)
	if !strings.Contains(string(body), `turnshield_cache_read_tokens_total{tenant="test"} 800`) {
		t.Fatalf("cache metric missing:\n%s", string(body))
	}
	if !strings.Contains(string(body), `turnshield_prompt_tokens_total{tenant="test"} 1000`) {
		t.Fatal("prompt token metric missing")
	}
}

func TestMetricsRequiresAuthFromNetwork(t *testing.T) {
	makeServer := func() http.Handler {
		yes := true
		cfg := &config.Config{
			Upstream:   "http://example.test/v1",
			AdminToken: "adm_test",
			Defaults:   config.Policy{Cap: 100, Hard: 80, Target: 45, KeepTurns: 30, RetryOnLimit: &yes},
			Tenants: []config.Tenant{{Name: "t", Keys: []string{"k"}, UpstreamKey: "x",
				Policy: config.Policy{Cap: 100, Hard: 80, Target: 45, KeepTurns: 30, RetryOnLimit: &yes}}},
		}
		return New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))).Handler()
	}

	remote := func(addr, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.RemoteAddr = addr
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		makeServer().ServeHTTP(rec, req)
		return rec
	}

	if code := remote("203.0.113.9:5555", "").Code; code != http.StatusForbidden {
		t.Fatalf("network scrape without token = %d, want 403", code)
	}
	if code := remote("203.0.113.9:5555", "adm_test").Code; code != 200 {
		t.Fatalf("network scrape with token = %d, want 200", code)
	}
	if code := remote("127.0.0.1:5555", "").Code; code != 200 {
		t.Fatalf("loopback scrape = %d, want 200", code)
	}
}

func TestAdminQueryTokenIsRejected(t *testing.T) {
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }, 0, func(c *config.Config) {
		c.AdminToken = "adm_test"
	})
	resp, err := rig.shield.Client().Get(rig.shield.URL + "/admin/stats?token=adm_test")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, query tokens must not authenticate", resp.StatusCode)
	}
}

func TestForwardedUserAgentFollowsClient(t *testing.T) {
	var got atomic.Value
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get("User-Agent"))
		w.WriteHeader(200)
	}, 0, func(c *config.Config) {})

	raw, _ := json.Marshal(responsesBody(1, 1))
	req, _ := http.NewRequest(http.MethodPost, rig.shield.URL+"/v1/responses", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer shk_test")
	req.Header.Set("User-Agent", "hermes/0.19.0")
	resp, err := rig.shield.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if ua, _ := got.Load().(string); ua != "hermes/0.19.0" {
		t.Fatalf("upstream saw User-Agent %q, want the client's own", ua)
	}
}

func TestDashboardServesNoSecrets(t *testing.T) {
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }, 0, func(c *config.Config) {
		c.AdminToken = "adm_secret_value"
	})
	resp, err := rig.shield.Client().Get(rig.shield.URL + "/admin/ui")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if strings.Contains(string(body), "adm_secret_value") {
		t.Fatal("dashboard HTML must never contain the admin token")
	}
	if !strings.Contains(string(body), "Content-Security-Policy") && resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatal("dashboard must send a CSP header")
	}
	if resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("dashboard must not leak a referrer")
	}
}

func TestErrorCounterIgnoresProbeNoise(t *testing.T) {
	status := 404
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}, 0, func(c *config.Config) { c.AdminToken = "adm" })

	admin := func() map[string]any {
		req, _ := http.NewRequest(http.MethodGet, rig.shield.URL+"/admin/stats", nil)
		req.Header.Set("Authorization", "Bearer adm")
		resp, err := rig.shield.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	errorsOf := func() float64 {
		tenants := admin()["tenants"].([]any)
		return tenants[0].(map[string]any)["errors"].(float64)
	}

	for i := 0; i < 3; i++ { // three 404 probes
		rig.post(t, "/v1/responses", responsesBody(1, 1), "shk_test", false).Body.Close()
	}
	if got := errorsOf(); got != 0 {
		t.Fatalf("404 must not count as an error, got %v", got)
	}

	status = 500
	rig.post(t, "/v1/responses", responsesBody(1, 1), "shk_test", false).Body.Close()
	if got := errorsOf(); got != 1 {
		t.Fatalf("500 must count as an error, got %v", got)
	}
}
