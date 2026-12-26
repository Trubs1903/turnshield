package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/local/turnshield/internal/config"
)

const okResponsesJSON = `{"id":"resp_1","object":"response","status":"completed","model":"test-model","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":2}}`

const completedSSE = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_1"}}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"retried"}]}],"usage":{"input_tokens":10,"output_tokens":2}}}` + "\n\n"

// The relay roster changes without warning (alt-model vanished from the group
// while only test-model remained). The shield must move to the tenant's fallback
// model inside the same request, then remember the refused one for a window so
// the next request does not pay the 404 again.
func TestModelFallbackOnModelMissing(t *testing.T) {
	var mu sync.Mutex
	seenModels := map[string]int{}
	var rig *testRig
	rig = newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := rig.lastBody.Load().(map[string]any)
		model, _ := body["model"].(string)
		mu.Lock()
		seenModels[model]++
		mu.Unlock()
		if model == "alt-model" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"Model \"alt-model\" is not supported by any configured account in this group","type":"model_not_found"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okResponsesJSON))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].Models = []string{"test-model"}
	})

	body := map[string]any{"model": "alt-model", "input": "say ok"}
	resp := rig.post(t, "/v1/responses", body, "shk_test", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-TurnShield-Model"); got != "test-model" {
		t.Fatalf("X-TurnShield-Model = %q, want test-model", got)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	// The next request skips the parked model and goes straight to the fallback.
	resp2 := rig.post(t, "/v1/responses", body, "shk_test", false)
	_, _ = io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second status = %d, want 200", resp2.StatusCode)
	}
	mu.Lock()
	defer mu.Unlock()
	if seenModels["alt-model"] != 1 || seenModels["test-model"] != 2 {
		t.Fatalf("upstream models = %v, want astra once and sol twice", seenModels)
	}
}

// An aggregated (streamed upstream, non-stream client) reply that ends without
// its terminal event is still fully buffered, so it can be retried once before a
// single byte reaches the client instead of surfacing 502 stream_reassemble_failed.
func TestAggregateStreamRetryOnIncompleteStream(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	var rig *testRig
	rig = newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := rig.lastBody.Load().(map[string]any)
		mu.Lock()
		bodies = append(bodies, body)
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n"))
			return
		}
		_, _ = w.Write([]byte(completedSSE))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].StreamUpstream = true
	})

	resp := rig.post(t, "/v1/responses", map[string]any{"model": "test-model", "input": "say ok"}, "shk_test", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(raw), `"status":"completed"`) || !strings.Contains(string(raw), "retried") {
		t.Fatalf("body = %s", raw)
	}
	if resp.Header.Get("X-TurnShield-Retry") != "1" {
		t.Fatalf("X-TurnShield-Retry = %q, want 1", resp.Header.Get("X-TurnShield-Retry"))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("upstream attempts = %d, want 2", len(bodies))
	}
	meta, _ := bodies[1]["metadata"].(map[string]any)
	if meta == nil || meta["turnshield_retry"] != float64(2) {
		t.Fatalf("retry marker = %v, want 2", bodies[1]["metadata"])
	}
}

// A relay that refuses the request for having too many user messages must get a
// deeper fold bounded by the user-message target, not only by turns.
func TestUserCapRefusalFoldsDeeper(t *testing.T) {
	var mu sync.Mutex
	var incoming []map[string]any
	var rig *testRig
	rig = newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := rig.lastBody.Load().(map[string]any)
		mu.Lock()
		incoming = append(incoming, body)
		n := len(incoming)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"too many user messages: input holds more than 20 user messages","type":"invalid_request_error"}}`))
			return
		}
		_, _ = w.Write([]byte(okResponsesJSON))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].Policy.UserCap = 20
		cfg.Tenants[0].Policy.UserHard = 18
		cfg.Tenants[0].Policy.UserTarget = 10
	})

	resp := rig.post(t, "/v1/responses", responsesBody(12, 0), "shk_test", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.Header.Get("X-TurnShield-Retry") != "1" {
		t.Fatalf("X-TurnShield-Retry = %q, want 1", resp.Header.Get("X-TurnShield-Retry"))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(incoming) != 2 {
		t.Fatalf("upstream attempts = %d, want 2", len(incoming))
	}
	userCount := func(body map[string]any) int {
		n := 0
		items, _ := body["input"].([]any)
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			if item != nil && item["role"] == "user" {
				n++
			}
		}
		return n
	}
	first, second := userCount(incoming[0]), userCount(incoming[1])
	if second >= first {
		t.Fatalf("user messages after deeper fold = %d, before = %d (must shrink)", second, first)
	}
	if second > 10 {
		t.Fatalf("user messages after deeper fold = %d, want <= user_target 10", second)
	}
}

func TestFoldSummaryHeaders(t *testing.T) {
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okResponsesJSON))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].Policy.Hard = 5
		cfg.Tenants[0].Policy.Target = 4
		cfg.Tenants[0].Policy.KeepTurns = 2
	})

	resp := rig.post(t, "/v1/responses", responsesBody(12, 0), "shk_test", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	for _, name := range []string{
		"X-TurnShield-Turns-Before", "X-TurnShield-Turns", "X-TurnShield-Folded",
		"X-TurnShield-Kept-Turns", "X-TurnShield-Transcript-Chars", "X-TurnShield-Lossless",
	} {
		if resp.Header.Get(name) == "" {
			t.Fatalf("missing header %s", name)
		}
	}
	if resp.Header.Get("X-TurnShield-Lossless") != "1" {
		t.Fatalf("lossless = %q", resp.Header.Get("X-TurnShield-Lossless"))
	}
	if resp.Header.Get("X-TurnShield-Transcript-Chars") == "0" {
		t.Fatal("transcript chars must be reported for a fold")
	}
}

// The local loop guard is opt-in: when enabled it refuses a repeated identical
// payload before the relay's own loop detector can trip on it.
func TestLoopGuardBlocksIdenticalRequests(t *testing.T) {
	var calls int
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okResponsesJSON))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].LoopGuardRequests = 2
		cfg.Tenants[0].LoopGuardWindowSeconds = 10
	})
	body := map[string]any{"model": "test-model", "input": "say ok"}
	for i := 0; i < 2; i++ {
		resp := rig.post(t, "/v1/responses", body, "shk_test", false)
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, resp.StatusCode)
		}
	}
	third := rig.post(t, "/v1/responses", body, "shk_test", false)
	raw, _ := io.ReadAll(third.Body)
	third.Body.Close()
	if third.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third status = %d, want 429", third.StatusCode)
	}
	if !strings.Contains(string(raw), "local_loop_guard") {
		t.Fatalf("third body = %s", raw)
	}
	if third.Header.Get("Retry-After") == "" {
		t.Fatal("429 must carry Retry-After")
	}
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2 (third refused locally)", calls)
	}
}

func TestLoopGuardIsOffByDefault(t *testing.T) {
	var calls int
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okResponsesJSON))
	}, 0)
	body := map[string]any{"model": "test-model", "input": "say ok"}
	for i := 0; i < 4; i++ {
		resp := rig.post(t, "/v1/responses", body, "shk_test", false)
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, resp.StatusCode)
		}
	}
	if calls != 4 {
		t.Fatalf("upstream calls = %d, want 4", calls)
	}
}

func TestStickyKeyOrderAndFallback(t *testing.T) {
	pool := newKeyPool([]string{"k1", "k2"})
	now := time.Now()
	pool.remember("sess-a", "k2", now)
	order := pool.orderFor("sess-a", now)
	if len(order) != 2 || order[0] != "k2" {
		t.Fatalf("sticky order = %v, want k2 first", order)
	}
	if pool.stickyKey("sess-a", now) != "k2" {
		t.Fatalf("stickyKey = %q", pool.stickyKey("sess-a", now))
	}
	// A parked sticky credential falls back to the healthy one.
	pool.fail("k2", "status_503", time.Minute, now)
	order = pool.orderFor("sess-a", now)
	if len(order) != 2 || order[0] != "k1" {
		t.Fatalf("order with parked sticky key = %v, want k1 first", order)
	}
	// Expired pinning is ignored.
	if pool.stickyKey("sess-a", now.Add(2*affinityTTL)) != "" {
		t.Fatal("expired affinity must be ignored")
	}
}

func TestReloadReplacesChangedKeysWithSameCount(t *testing.T) {
	cfg := func(keys []string) *config.Config {
		return &config.Config{
			Upstream:        "http://127.0.0.1:1",
			UpstreamTimeout: time.Second,
			Tenants: []config.Tenant{{
				Name:         "t",
				Keys:         []string{"shk_t"},
				UpstreamKeys: keys,
				UpstreamKey:  keys[0],
			}},
		}
	}
	s := New(cfg([]string{"key-a", "key-b"}), nil)
	p1 := s.poolFor(&s.cfg().Tenants[0])
	s.Reload(cfg([]string{"key-a", "key-c"}))
	p2 := s.poolFor(&s.cfg().Tenants[0])
	if p1 == p2 {
		t.Fatal("pool must be rebuilt when a key changes, even with the same count")
	}
	if p2.keys[1] != "key-c" {
		t.Fatalf("pool keys = %v, want key-c", p2.keys)
	}
	// Reloading with identical credentials keeps the live pool (and its health state).
	s.Reload(cfg([]string{"key-a", "key-c"}))
	p3 := s.poolFor(&s.cfg().Tenants[0])
	if p3 != p2 {
		t.Fatal("pool should be reused when credentials are unchanged")
	}
}

func TestClassifyUpstreamError(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{404, `{"error":{"type":"model_not_found"}}`, "model_missing"},
		{429, `{"code":"openai_low_cache_paused"}`, "cache_pause"},
		{429, `{"error":{"message":"rate limit"}}`, "rate_limit"},
		{503, `{"error":{"message":"Service temporarily unavailable"}}`, "relay_fault"},
		{400, `{"error":{"type":"upstream_error"}}`, "relay_fault"},
		{401, `{"error":{"code":"USER_INACTIVE"}}`, "auth"},
		{400, `{"error":{"type":"billing_service_error"}}`, "billing"},
		{400, `{"error":{"code":"request_loop_detected"}}`, "loop_guard"},
		{404, `{"error":{"message":"unknown endpoint"}}`, "client_error"},
		{502, `bad gateway`, "relay_502"},
	}
	for _, tc := range cases {
		if got := classifyUpstreamError(tc.status, []byte(tc.body)); got != tc.want {
			t.Errorf("classify(%d, %s) = %q, want %q", tc.status, tc.body, got, tc.want)
		}
	}
}

// poolFor must be safe under concurrent requests and a reload.
func TestPoolForConcurrentReload(t *testing.T) {
	s := New(&config.Config{
		Upstream:        "http://127.0.0.1:1",
		UpstreamTimeout: time.Second,
		Tenants: []config.Tenant{{
			Name: "t", Keys: []string{"shk_t"},
			UpstreamKeys: []string{"key-a"}, UpstreamKey: "key-a",
		}},
	}, nil)
	done := make(chan struct{})
	for i := 0; i < 4; i++ {
		go func() {
			for {
				select {
				case <-done:
					return
				default:
					_ = s.poolFor(&s.cfg().Tenants[0])
				}
			}
		}()
	}
	for i := 0; i < 20; i++ {
		key := "key-a"
		if i%2 == 1 {
			key = "key-b"
		}
		s.Reload(&config.Config{
			Upstream:        "http://127.0.0.1:1",
			UpstreamTimeout: time.Second,
			Tenants: []config.Tenant{{
				Name: "t", Keys: []string{"shk_t"},
				UpstreamKeys: []string{key}, UpstreamKey: key,
			}},
		})
	}
	close(done)
}

// A 404 that is not a model-missing refusal must reach the client whole, even
// when it is larger than the prefix the shield peeks at to classify it.
func TestNonModel404BodyIsNotTruncated(t *testing.T) {
	big := strings.Repeat("x", 70<<10)
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"route not found","padding":"` + big + `","tail":"END-MARKER"}}`))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].Models = []string{"fallback-model"}
	})
	resp := rig.post(t, "/v1/responses", map[string]any{"model": "client-model", "input": "hi"}, "shk_test", false)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if len(raw) < 64<<10 {
		t.Fatalf("body truncated to %d bytes", len(raw))
	}
	if !strings.Contains(string(raw), "END-MARKER") {
		t.Fatal("body tail lost after the classification peek")
	}
}

// A config reload may change the model roster, so a model parked under the old
// config must be tried again.
func TestReloadClearsParkedModels(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			Upstream:        "http://127.0.0.1:1",
			UpstreamTimeout: time.Second,
			Tenants: []config.Tenant{{
				Name: "t", Keys: []string{"shk_t"},
				UpstreamKeys: []string{"key-a"}, UpstreamKey: "key-a",
			}},
		}
	}
	s := New(base(), nil)
	now := time.Now()
	s.parkModel("t", "test-parked-model", time.Minute, now)
	if !s.modelParked("t", "test-parked-model", now) {
		t.Fatal("model should be parked before reload")
	}
	s.Reload(base())
	if s.modelParked("t", "test-parked-model", now) {
		t.Fatal("reload must clear parked models")
	}
}

// When a limit refusal cannot be retried (nothing left to fold), the client
// still gets the whole upstream error body, not the bounded peek prefix.
func TestLimitErrorBodyPreservedWhenRetryNotPossible(t *testing.T) {
	big := strings.Repeat("x", 1<<20+100)
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"too many user messages","padding":"` + big + `","tail":"LIMIT-END"}}`))
	}, 0, func(cfg *config.Config) {
		on := true
		cfg.Tenants[0].RetryOnLimit = &on
	})
	resp := rig.post(t, "/v1/responses", map[string]any{
		"model": "test-model",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "only one turn"}}}},
	}, "shk_test", false)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if len(raw) < 1<<20 || !strings.Contains(string(raw), "LIMIT-END") {
		t.Fatalf("error body truncated: %d bytes", len(raw))
	}
}

// The parked-model table is fed by client-supplied model names, so it must stay
// bounded even under many distinct unknown names.
func TestParkedModelMapIsBounded(t *testing.T) {
	s := &Server{}
	now := time.Now()
	for i := 0; i < 3000; i++ {
		s.parkModel("t", fmt.Sprintf("unknown-%d", i), time.Minute, now)
	}
	s.modelMu.Lock()
	n := len(s.modelParkedUntil)
	s.modelMu.Unlock()
	if n > 1024 {
		t.Fatalf("parked model map grew to %d entries", n)
	}
}

// The loop-guard table is fed by request payloads, so it must stay bounded too.
func TestLoopGuardMapIsBounded(t *testing.T) {
	s := &Server{}
	now := time.Now()
	for i := 0; i < 3000; i++ {
		if ok, _ := s.allowLocalRequest("t", 3, 10*time.Second, []byte(fmt.Sprintf("payload-%d", i)), now); !ok {
			t.Fatalf("unique payload %d was refused", i)
		}
	}
	s.loopMu.Lock()
	n := len(s.loopSeen["t"])
	s.loopMu.Unlock()
	if n > 1024 {
		t.Fatalf("loop guard map grew to %d entries", n)
	}
}

// Reading key health for routing and admin snapshots must not race with ok/fail
// updates from concurrent requests.
func TestPoolConcurrentHealthAccess(t *testing.T) {
	pool := newKeyPool([]string{"key-a", "key-b", "key-c"})
	var wg sync.WaitGroup
	now := time.Now()
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				keys := pool.orderFor(fmt.Sprintf("conv-%d", i%8), now)
				if len(keys) == 0 {
					t.Errorf("empty order")
					return
				}
				key := keys[0]
				switch id % 4 {
				case 0:
					pool.ok(key, now)
				case 1:
					pool.fail(key, "status_503", time.Minute, now)
				case 2:
					pool.remember(fmt.Sprintf("conv-%d", i%8), key, now)
					_ = pool.stickyKey(fmt.Sprintf("conv-%d", i%8), now)
				default:
					_ = pool.snapshot(now)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestShieldHeadersModelIsSanitized(t *testing.T) {
	rec := httptest.NewRecorder()
	setShieldHeaders(rec, 1, 1, 0, 0, 0, false, false, "bad\r\nX-Injected: yes")
	v := rec.Header().Get("X-TurnShield-Model")
	if strings.ContainsAny(v, "\r\n") || rec.Header().Get("X-Injected") != "" {
		t.Fatalf("header injection possible: %q", v)
	}
	if got := rec.Header().Get("X-TurnShield-Model"); len(got) > 120 {
		t.Fatalf("model header too long: %d", len(got))
	}
}

// No affinity must not rotate the pool: proactive key cycling is exactly what
// the provider flags as multi-key rotation. The primary stays primary until it
// actually fails or a conversation is pinned elsewhere.
func TestKeyPoolDoesNotRotateWithoutAffinity(t *testing.T) {
	pool := newKeyPool([]string{"k1", "k2"})
	now := time.Now()
	for i := 0; i < 4; i++ {
		order := pool.orderFor("", now)
		if len(order) != 2 || order[0] != "k1" {
			t.Fatalf("call %d order = %v, want configured primary k1 first", i, order)
		}
	}
}
