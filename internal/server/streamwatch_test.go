package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/local/turnshield/internal/config"
)

func TestSSEFailureWatcherDetectsSplitStreams(t *testing.T) {
	sse := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_1"}}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"literal {\"type\":\"response.failed\"} text"}`,
		``,
		`event: response.failed`,
		`data: {"type":"response.failed","response":{"status":"failed","error":{"code":"upstream_error","type":"upstream_error","message":"Upstream request failed"}}}`,
		``,
	}, "\n") + "\n"

	for step := 1; step <= 43; step++ {
		var got []streamFailure
		w := newSSEFailureWatcher(func(f streamFailure) { got = append(got, f) })
		for i := 0; i < len(sse); i += step {
			end := i + step
			if end > len(sse) {
				end = len(sse)
			}
			w.Write([]byte(sse[i:end]))
		}
		w.Finish()
		if len(got) != 1 {
			t.Fatalf("step %d: got %d failures, want 1: %+v", step, len(got), got)
		}
		f := got[0]
		if f.Event != "response.failed" || f.Class != "relay_fault" || f.Code != "upstream_error" || f.Message != "Upstream request failed" {
			t.Fatalf("step %d: unexpected failure %+v", step, f)
		}
	}
}

func TestSSEFailureWatcherVariantsAndNoFalsePositives(t *testing.T) {
	cases := []struct {
		name      string
		sse       string
		want      int
		wantEvent string
		wantClass string
		wantCode  string
		wantMsg   string
	}{
		{
			name:      "bare error event",
			sse:       "event: error\ndata: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"message\":\"slow down\"}\n\n",
			want:      1,
			wantEvent: "error",
			wantClass: "rate_limit",
			wantCode:  "rate_limit_exceeded",
			wantMsg:   "slow down",
		},
		{
			name:      "event name fallback without type",
			sse:       "event: response.failed\ndata: {\"response\":{\"status\":\"failed\",\"error\":{\"message\":\"boom\"}}}\n\n",
			want:      1,
			wantEvent: "response.failed",
			wantClass: "relay_fault",
			wantMsg:   "boom",
		},
		{
			name:      "multiline data JSON",
			sse:       "event: response.failed\ndata: {\"type\":\"response.failed\",\ndata: \"response\":{\"status\":\"failed\",\"error\":{\"code\":\"billing_error\",\"message\":\"no credit\"}}}\n\n",
			want:      1,
			wantEvent: "response.failed",
			wantClass: "billing",
			wantCode:  "billing_error",
			wantMsg:   "no credit",
		},
		{
			name:      "failure without trailing newline",
			sse:       `data: {"type":"response.failed","response":{"error":{"message":"cut"}}}`,
			want:      1,
			wantEvent: "response.failed",
			wantClass: "relay_fault",
			wantMsg:   "cut",
		},
		{
			name: "completed event mentioning response.failed in text is not a failure",
			sse: "" +
				"event: response.output_text.delta\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"{\\\"type\\\":\\\"response.failed\\\"}\"}\n\n" +
				"event: response.completed\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"error\":null,\"output\":[{\"content\":[{\"text\":\"error response.failed upstream_error\"}]}]}}\n\n",
			want: 0,
		},
		{
			name: "delta event with error field is not terminal failure",
			sse:  "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n",
			want: 0,
		},
		{
			name: "comment and heartbeat ignored",
			sse:  ": keep-alive\n\nevent: response.heartbeat\n\n",
			want: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []streamFailure
			w := newSSEFailureWatcher(func(f streamFailure) { got = append(got, f) })
			// Feed one byte at a time to prove boundary handling everywhere.
			for i := 0; i < len(tc.sse); i++ {
				w.Write([]byte{tc.sse[i]})
			}
			w.Finish()
			if len(got) != tc.want {
				t.Fatalf("got %d failures, want %d: %+v", len(got), tc.want, got)
			}
			if tc.want == 0 {
				return
			}
			f := got[0]
			if f.Event != tc.wantEvent || f.Class != tc.wantClass || f.Code != tc.wantCode || f.Message != tc.wantMsg {
				t.Fatalf("unexpected failure %+v", f)
			}
		})
	}
}

func TestSSEFailureWatcherRecoversAfterOversizedLine(t *testing.T) {
	var got []streamFailure
	w := newSSEFailureWatcher(func(f streamFailure) { got = append(got, f) })
	long := "data: " + strings.Repeat("x", maxSSELineBytes+64) + "\n"
	w.Write([]byte(long))
	w.Write([]byte("data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"upstream_error\",\"message\":\"boom\"}}}\n\n"))
	w.Finish()
	if len(got) != 1 || got[0].Code != "upstream_error" {
		t.Fatalf("failure after oversized line not detected: %+v", got)
	}
}

type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newStreamLogRig(t *testing.T, handler http.HandlerFunc, mutate func(*config.Config)) (string, *logSink) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		handler(w, r)
	}))
	t.Cleanup(upstream.Close)

	yes := true
	cfg := &config.Config{
		Listen:          ":0",
		Upstream:        upstream.URL,
		UpstreamTimeout: 30 * time.Second,
		Defaults: config.Policy{
			Cap: 100, Hard: 80, Target: 45, KeepTurns: 30, RetryOnLimit: &yes,
		},
		Tenants: []config.Tenant{{
			Name:        "test",
			Keys:        []string{"shk_test"},
			UpstreamKey: "upstream-secret",
			Policy:      config.Policy{Cap: 100, Hard: 80, Target: 45, KeepTurns: 30, RetryOnLimit: &yes},
		}},
	}
	if mutate != nil {
		mutate(cfg)
	}
	logs := &logSink{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	shield := httptest.NewServer(New(cfg, logger).Handler())
	t.Cleanup(shield.Close)
	return shield.URL, logs
}

func postStreamReq(t *testing.T, shieldURL string, stream bool) (int, string) {
	t.Helper()
	body := map[string]any{"model": "alt-model", "input": "hi"}
	if stream {
		body["stream"] = true
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, shieldURL+"/v1/responses", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer shk_test")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(out)
}

func TestStreamedResponseFailedIsLoggedAndCounted(t *testing.T) {
	shieldURL, logs := newStreamLogRig(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
		_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"upstream_error\",\"type\":\"upstream_error\",\"message\":\"Upstream request failed\"}}}\n\n")
	}, nil)

	status, body := postStreamReq(t, shieldURL, true)
	if status != 200 {
		t.Fatalf("client status = %d, want passthrough 200", status)
	}
	if !strings.Contains(body, "response.failed") || !strings.Contains(body, "Upstream request failed") {
		t.Fatalf("streamed failure bytes must still reach the client: %q", body)
	}
	logged := logs.String()
	for _, want := range []string{
		"upstream stream reported a failure",
		`"event":"response.failed"`,
		`"class":"relay_fault"`,
		`"code":"upstream_error"`,
		`"message":"Upstream request failed"`,
		`"stream_failure":"response.failed:relay_fault:upstream_error:Upstream request failed"`,
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log missing %q:\n%s", want, logged)
		}
	}
	mresp, err := http.Get(shieldURL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer mresp.Body.Close()
	metricsBody, _ := io.ReadAll(mresp.Body)
	if !strings.Contains(string(metricsBody), `turnshield_upstream_errors_total{class="relay_fault",tenant="test"} 1`) {
		t.Fatalf("metrics missing stream failure count:\n%s", metricsBody)
	}
}

func TestSuccessfulStreamDoesNotCountAsFailure(t *testing.T) {
	shieldURL, logs := newStreamLogRig(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"talking about {\\\"type\\\":\\\"response.failed\\\"}\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"error\":null,\"output\":[{\"content\":[{\"text\":\"done\"}]}]}}\n\n")
	}, nil)

	status, body := postStreamReq(t, shieldURL, true)
	if status != 200 || !strings.Contains(body, "response.completed") {
		t.Fatalf("unexpected response: status=%d body=%q", status, body)
	}
	if strings.Contains(logs.String(), "upstream stream reported a failure") {
		t.Fatalf("false positive failure log:\n%s", logs.String())
	}
	mresp, err := http.Get(shieldURL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer mresp.Body.Close()
	metricsBody, _ := io.ReadAll(mresp.Body)
	if strings.Contains(string(metricsBody), `turnshield_upstream_errors_total{class="relay_fault",tenant="test"}`) {
		t.Fatalf("false positive stream failure metric:\n%s", metricsBody)
	}
}

func TestAggregatedStreamFailureIsDetected(t *testing.T) {
	shieldURL, logs := newStreamLogRig(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"upstream_error\",\"message\":\"Upstream request failed\"}}}\n\n")
	}, func(cfg *config.Config) {
		cfg.Tenants[0].StreamUpstream = true
	})

	status, body := postStreamReq(t, shieldURL, false)
	if status != 200 || !strings.Contains(body, "Upstream request failed") {
		t.Fatalf("unexpected aggregated response: status=%d body=%q", status, body)
	}
	if !strings.Contains(logs.String(), "upstream stream reported a failure") {
		t.Fatalf("aggregated stream failure not logged:\n%s", logs.String())
	}
}

func TestAggregateRetryResponseIsObserved(t *testing.T) {
	var calls atomic.Int32
	shieldURL, logs := newStreamLogRig(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			// Truncated stream: no terminal event, so the aggregate path retries.
			_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"upstream_error\",\"message\":\"retry failed\"}}}\n\n")
	}, func(cfg *config.Config) {
		cfg.Tenants[0].StreamUpstream = true
	})

	status, body := postStreamReq(t, shieldURL, false)
	if status != 200 || !strings.Contains(body, "retry failed") {
		t.Fatalf("unexpected retried aggregated response: status=%d body=%q", status, body)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}
	if !strings.Contains(logs.String(), "upstream stream reported a failure") || !strings.Contains(logs.String(), "retry failed") {
		t.Fatalf("failure on retried stream not observed:\n%s", logs.String())
	}
}

func Example_streamFailure_summary() {
	f := streamFailure{Event: "response.failed", Class: "relay_fault", Code: "upstream_error", Message: "Upstream request failed"}
	fmt.Println(f.summary())
	// Output: response.failed:relay_fault:upstream_error:Upstream request failed
}
