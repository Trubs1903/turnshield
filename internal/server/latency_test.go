package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/local/turnshield/internal/config"
)

func TestLatencyWindowPercentiles(t *testing.T) {
	w := newLatencyWindow(10)
	for _, v := range []int64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100} {
		w.Add(v)
	}
	got := w.Summary()
	if got.Samples != 10 || got.P50 != 50 || got.P95 != 100 || got.Max != 100 {
		t.Fatalf("unexpected summary: %+v", got)
	}
}

func TestLatencyWindowRingStaysBounded(t *testing.T) {
	w := newLatencyWindow(4)
	for i := int64(1); i <= 100; i++ {
		w.Add(i)
	}
	got := w.Summary()
	if got.Samples != 4 {
		t.Fatalf("window must stay bounded, got %d samples", got.Samples)
	}
	// only the last four samples (97..100) are kept
	if got.Max != 100 || got.P50 != 98 {
		t.Fatalf("stale samples leaked into the window: %+v", got)
	}
}

func TestLatencyWindowEmpty(t *testing.T) {
	if got := newLatencyWindow(5).Summary(); got.Samples != 0 || got.P95 != 0 {
		t.Fatalf("empty window should be zero: %+v", got)
	}
	var nilWindow *latencyWindow
	nilWindow.Add(5) // must not panic
	if got := nilWindow.Summary(); got.Samples != 0 {
		t.Fatalf("nil window should be zero: %+v", got)
	}
}

func TestStatsExposeLatencyPercentiles(t *testing.T) {
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"input_tokens":10,"output_tokens":2}}`))
	}, 0, func(c *config.Config) { c.AdminToken = "adm_test" })

	resp := rig.post(t, "/v1/responses", responsesBody(1, 1), "shk_test", false)
	resp.Body.Close()

	req, _ := http.NewRequest(http.MethodGet, rig.shield.URL+"/admin/stats", nil)
	req.Header.Set("Authorization", "Bearer adm_test")
	sresp, err := rig.shield.Client().Do(req)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	defer sresp.Body.Close()
	var payload struct {
		Tenants []struct {
			Latency map[string]LatencySummary `json:"latency"`
		} `json:"tenants"`
	}
	if err := json.NewDecoder(sresp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Tenants) != 1 {
		t.Fatalf("expected one tenant, got %d", len(payload.Tenants))
	}
	lat := payload.Tenants[0].Latency
	for _, phase := range []string{"prep", "upstream", "ttfb", "total"} {
		if _, ok := lat[phase]; !ok {
			t.Fatalf("phase %q missing from /admin/stats", phase)
		}
	}
	if lat["total"].Samples != 1 {
		t.Fatalf("total latency sample not recorded: %+v", lat["total"])
	}
	if lat["total"].Max < 0 {
		t.Fatal("negative latency is impossible")
	}
}

func TestModelsAdvertiseContextLength(t *testing.T) {
	upstream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-6.3-astra","owned_by":"openai"}]}`))
	}
	rig := newRigWith(t, upstream, 0, func(c *config.Config) {
		c.Tenants[0].ContextLength = 262144
		c.ProbeCacheSeconds = 0
	})
	req, _ := http.NewRequest(http.MethodGet, rig.shield.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer shk_test")
	resp, err := rig.shield.Client().Do(req)
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	defer resp.Body.Close()
	var doc struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength int    `json:"context_length"`
			ContextWindow int    `json:"context_window"`
			MaxContext    int    `json:"max_context_length"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(doc.Data) != 1 || doc.Data[0].ContextLength != 262144 ||
		doc.Data[0].ContextWindow != 262144 || doc.Data[0].MaxContext != 262144 {
		t.Fatalf("context length not advertised: %+v", doc.Data)
	}
}
