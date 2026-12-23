package redact

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestRedactAndRestoreText(t *testing.T) {
	r := New()
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456"
	password := "hunter2-very-secret"
	in := "key=" + secret + " and password: " + password + " again " + secret
	out := r.RedactText(in)
	if strings.Contains(out, secret) || strings.Contains(out, password) {
		t.Fatalf("secret survived redaction: %q", out)
	}
	if !strings.Contains(out, "[[TS_SECRET_1]]") || !strings.Contains(out, "[[TS_SECRET_2]]") {
		t.Fatalf("placeholders missing: %q", out)
	}
	if r.Count() != 2 {
		t.Fatalf("count = %d, want 2", r.Count())
	}
	// The same secret must reuse the same placeholder.
	if strings.Count(out, "[[TS_SECRET_1]]") != 2 {
		t.Fatalf("repeat secret got a different placeholder: %q", out)
	}
	if got := r.RestoreText(out); got != in {
		t.Fatalf("restore = %q, want %q", got, in)
	}
}

func TestRedactCommonSecretShapes(t *testing.T) {
	r := New()
	cases := []string{
		"Authorization: Bearer abcdef0123456789abcdef0123456789",
		`password="supersecretvalue"`,
		"ghp_" + strings.Repeat("a", 36),
		"AIza" + strings.Repeat("B", 35),
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2lnbmF0dXJlMTIzNDU2",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA1234567890abcdef\n-----END RSA PRIVATE KEY-----",
	}
	for _, in := range cases {
		before := r.Count()
		out := r.RedactText(in)
		if out == in {
			t.Fatalf("not redacted: %q", in)
		}
		if r.RestoreText(out) != in {
			t.Fatalf("restore mismatch for %q: got %q", in, r.RestoreText(out))
		}
		if r.Count() <= before {
			t.Fatalf("no placeholder recorded for %q", in)
		}
	}
}

func TestRedactValueSkipsStructuralKeys(t *testing.T) {
	r := New()
	body := map[string]any{
		"model":            "sk-abcdefghijklmnopqrstuvwxyz123456",
		"prompt_cache_key": "key-1",
		"input": []any{
			map[string]any{"text": "token=sk-abcdefghijklmnopqrstuvwxyz123456"},
		},
	}
	out := r.RedactValue(body).(map[string]any)
	if out["model"] != "sk-abcdefghijklmnopqrstuvwxyz123456" {
		t.Fatal("model must not be rewritten")
	}
	text := out["input"].([]any)[0].(map[string]any)["text"].(string)
	if strings.Contains(text, "sk-abc") || !strings.Contains(text, "[[TS_SECRET_1]]") {
		t.Fatalf("input text not redacted: %q", text)
	}
}

func TestRestoringReaderAcrossChunks(t *testing.T) {
	r := New()
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456"
	r.RedactText(secret)
	text := "before [[TS_SECRET_1]] after and longer [[TS_SECRET_1]] end"
	want := strings.ReplaceAll(text, "[[TS_SECRET_1]]", secret)
	for _, step := range []int{1, 3, 7, 100} {
		rr := NewRestoringReader(&chunkReader{data: []byte(text), step: step}, r)
		got, err := io.ReadAll(rr)
		if err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		if string(got) != want {
			t.Fatalf("step %d: got %q, want %q", step, got, want)
		}
	}
}

func TestSSERestoringReaderJoinsSplitDeltas(t *testing.T) {
	r := New()
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456"
	r.RedactText(secret)
	stream := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"key is [[TS_"}`,
		`data: {"type":"response.output_text.delta","delta":"SECRET_1]] ok"}`,
		`data: {"type":"response.completed","response":{"text":"key is [[TS_SECRET_1]] ok"}}`,
		"",
	}, "\n") + "\n"
	sr := NewSSERestoringReader(&chunkReader{data: []byte(stream), step: 5}, r)
	got, err := io.ReadAll(sr)
	if err != nil {
		t.Fatal(err)
	}
	out := string(got)
	if strings.Contains(out, "[[TS_SECRET_1]]") {
		t.Fatalf("placeholder survived in SSE: %q", out)
	}
	if strings.Count(out, secret) != 2 {
		t.Fatalf("restored secret count = %d, want 2 in %q", strings.Count(out, secret), out)
	}
	var joined strings.Builder
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "data: ") || !strings.Contains(line, `"delta"`) {
			continue
		}
		var ev struct {
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err == nil {
			joined.WriteString(ev.Delta)
		}
	}
	if joined.String() != "key is "+secret+" ok" {
		t.Fatalf("deltas not rejoined: %q", joined.String())
	}
}

type chunkReader struct {
	data []byte
	step int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := c.step
	if n > len(c.data) {
		n = len(c.data)
	}
	if n > len(p) {
		n = len(p)
	}
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}
