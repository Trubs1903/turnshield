package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/local/turnshield/internal/config"
)

func TestRedactSecretsInRequestAndRestoreReply(t *testing.T) {
	const secret = "sk-abcdefghijklmnopqrstuvwxyz123456"
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","output":[{"type":"message","content":[{"type":"output_text","text":"use [[TS_SECRET_1]] now"}]}]}`))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].RedactSecrets = true
	})
	resp := rig.post(t, "/v1/responses", map[string]any{
		"model": "m",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "use api_key=" + secret + " now"},
		}}},
	}, "shk_test", false)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, raw)
	}
	upBody := rig.lastBody.Load().(map[string]any)
	upRaw, _ := json.Marshal(upBody)
	if strings.Contains(string(upRaw), secret) {
		t.Fatalf("upstream received the raw secret: %s", upRaw)
	}
	if !strings.Contains(string(upRaw), "[[TS_SECRET_1]]") {
		t.Fatalf("upstream did not receive a placeholder: %s", upRaw)
	}
	if strings.Contains(string(raw), "[[TS_SECRET_1]]") || !strings.Contains(string(raw), secret) {
		t.Fatalf("client reply not restored: %s", raw)
	}
	if resp.Header.Get("X-TurnShield-Redacted") != "1" {
		t.Fatalf("redacted header = %q", resp.Header.Get("X-TurnShield-Redacted"))
	}
}

func TestRedactCustomPatternFromConfig(t *testing.T) {
	const secret = "Yd6FrUCUKkk9fQ2xLm7Zp4Rt8Vw3"
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","output":[{"type":"message","content":[{"type":"output_text","text":"use [[TS_SECRET_1]] now"}]}]}`))
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].RedactSecrets = true
		cfg.Tenants[0].RedactPatterns = []string{`Yd6FrUCUKkk[A-Za-z0-9]+`}
	})
	resp := rig.post(t, "/v1/responses", map[string]any{
		"model": "m",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "use key " + secret + " now"},
		}}},
	}, "shk_test", false)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, raw)
	}
	upRaw, _ := json.Marshal(rig.lastBody.Load())
	if strings.Contains(string(upRaw), secret) || strings.Contains(string(upRaw), "Yd6FrUCUKkk") {
		t.Fatalf("upstream received the raw secret: %s", upRaw)
	}
	if !strings.Contains(string(upRaw), "[[TS_SECRET_1]]") {
		t.Fatalf("upstream did not receive a placeholder: %s", upRaw)
	}
	if strings.Contains(string(raw), "[[TS_SECRET_1]]") || !strings.Contains(string(raw), secret) {
		t.Fatalf("client reply not restored: %s", raw)
	}
	if resp.Header.Get("X-TurnShield-Redacted") != "1" {
		t.Fatalf("redacted header = %q", resp.Header.Get("X-TurnShield-Redacted"))
	}
}

func TestRedactSecretsOffByDefault(t *testing.T) {
	const secret = "sk-abcdefghijklmnopqrstuvwxyz123456"
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"r","output":[]}`))
	}, 0)
	resp := rig.post(t, "/v1/responses", map[string]any{
		"model": "m",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "use " + secret},
		}}},
	}, "shk_test", false)
	resp.Body.Close()
	upRaw, _ := json.Marshal(rig.lastBody.Load())
	if !strings.Contains(string(upRaw), secret) {
		t.Fatalf("secret must pass through when redaction is off: %s", upRaw)
	}
}

func TestRedactSecretsRestoresStreamSplitAcrossDeltas(t *testing.T) {
	const secret = "sk-abcdefghijklmnopqrstuvwxyz123456"
	rig := newRigWith(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"key [[TS_"}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"SECRET_1]] ok"}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"text":"key [[TS_SECRET_1]] ok"}}`+"\n\n")
	}, 0, func(cfg *config.Config) {
		cfg.Tenants[0].RedactSecrets = true
	})
	resp := rig.post(t, "/v1/responses", map[string]any{
		"model": "m",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "use " + secret},
		}}},
		"stream": true,
	}, "shk_test", true)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, raw)
	}
	out := string(raw)
	if strings.Contains(out, "[[TS_SECRET_1]]") {
		t.Fatalf("placeholder survived stream: %s", out)
	}
	if strings.Count(out, secret) != 2 {
		t.Fatalf("restored secret count = %d, want 2: %s", strings.Count(out, secret), out)
	}
}
