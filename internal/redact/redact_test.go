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
	cases := []string{
		"Authorization: Bearer abcdef0123456789abcdef0123456789",
		`password="supersecretvalue"`,
		"ghp_" + strings.Repeat("a", 36),
		"AIza" + strings.Repeat("B", 35),
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2lnbmF0dXJlMTIzNDU2",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA1234567890abcdef\n-----END RSA PRIVATE KEY-----",
	}
	for _, in := range cases {
		r := New()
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

func TestRedactPolymarketCredentials(t *testing.T) {
	cases := []string{
		`POLYMARKET_API_KEY=123e4567-e89b-12d3-a456-426614174000`,
		`POLYMARKET_SECRET=c2VjcmV0LWJhc2U2NC12YWx1ZS10aGF0LWlzLWxvbmc=`,
		`POLYMARKET_PASSPHRASE=correct-horse-battery-staple`,
		`POLYMARKET_PRIVATE_KEY=0x` + strings.Repeat("a", 64),
		`{"apiKey":"123e4567-e89b-12d3-a456-426614174000","secret":"c2VjcmV0LWJhc2U2NA==","passphrase":"correct-horse-battery-staple"}`,
		`POLYMARKET_CREDS=123e4567-e89b-12d3-a456-426614174000`,
	}
	for _, in := range cases {
		r := New()
		before := r.Count()
		out := r.RedactText(in)
		if out == in {
			t.Fatalf("not redacted: %q", in)
		}
		for _, leak := range []string{"123e4567-e89b-12d3-a456-426614174000", "c2VjcmV0LWJhc2U2NC12YWx1ZS10aGF0LWlzLWxvbmc=", "correct-horse-battery-staple", strings.Repeat("a", 64)} {
			if strings.Contains(in, leak) && strings.Contains(out, leak) {
				t.Fatalf("credential survived redaction in %q: %q", in, out)
			}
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

func TestRedactValuePreservesImagePayloads(t *testing.T) {
	r := New()
	b64 := strings.Repeat("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg", 3)
	dataURL := "data:image/png;base64," + b64
	body := map[string]any{
		"input": []any{
			map[string]any{"type": "input_image", "image_url": dataURL},
			map[string]any{"type": "message", "content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURL}},
				map[string]any{"type": "input_text", "text": "token=sk-abcdefghijklmnopqrstuvwxyz123456"},
			}},
		},
	}
	out := r.RedactValue(body).(map[string]any)
	items := out["input"].([]any)
	if got := items[0].(map[string]any)["image_url"]; got != dataURL {
		t.Fatal("input_image image_url was modified")
	}
	content := items[1].(map[string]any)["content"].([]any)
	img := content[0].(map[string]any)["image_url"].(map[string]any)["url"]
	if img != dataURL {
		t.Fatal("image_url.url was modified")
	}
	text := content[1].(map[string]any)["text"].(string)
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

func TestRedactCustomPatternArbitraryKey(t *testing.T) {
	r, err := NewWithPatterns([]string{`Yd6FrUCUKkk[A-Za-z0-9]+`})
	if err != nil {
		t.Fatal(err)
	}
	secret := "Yd6FrUCUKkk9fQ2xLm7Zp4Rt8Vw3"
	in := "use " + secret + " please"
	out := r.RedactText(in)
	if strings.Contains(out, secret) || strings.Contains(out, "Yd6FrUCUKkk") {
		t.Fatalf("custom pattern secret survived redaction: %q", out)
	}
	if !strings.Contains(out, "[[TS_SECRET_1]]") {
		t.Fatalf("placeholder missing: %q", out)
	}
	if got := r.RestoreText(out); got != in {
		t.Fatalf("restore = %q, want %q", got, in)
	}
}

func TestRedactInvalidCustomPattern(t *testing.T) {
	if _, err := NewWithPatterns([]string{"("}); err == nil {
		t.Fatal("expected invalid pattern error")
	}
}

func TestRedactGenericRandomTokens(t *testing.T) {
	r := New()
	secrets := []string{
		"q9Xv2Lm8Pw4Rt7Yz1Nc6Bd3Kf5",       // arbitrary mixed case + digits
		"9f86d081884c7d659a2feaa0c55ad015", // lowercase hex
		"qXvLmPwRtYzNcBdKfHgJpS",           // mixed case letters only
		"Zx8_Qt2-Lm7Pw4Rk9Vn3Bd6Hf1Jc5Ys",  // separators + arbitrary prefix
	}
	var in strings.Builder
	for _, s := range secrets {
		in.WriteString("key " + s + " end\n")
	}
	out := r.RedactText(in.String())
	for _, s := range secrets {
		if strings.Contains(out, s) {
			t.Fatalf("random token survived redaction: %q in %q", s, out)
		}
	}
	if r.Count() != len(secrets) {
		t.Fatalf("redacted count = %d, want %d: %q", r.Count(), len(secrets), out)
	}
	if got := r.RestoreText(out); got != in.String() {
		t.Fatalf("restore mismatch:\n got %q\nwant %q", got, in.String())
	}
}

func TestRedactVeryLongOpaqueToken(t *testing.T) {
	r := New()
	secret := strings.Repeat("aB3xQ9mZ7kL2pR8tV4wN6", 20)
	in := "token " + secret + " done"
	out := r.RedactText(in)
	if strings.Contains(out, secret) {
		t.Fatalf("long token survived redaction")
	}
	if got := r.RestoreText(out); got != in {
		t.Fatalf("restore mismatch for long token")
	}
}

func TestRedactLeavesNormalTextAlone(t *testing.T) {
	r := New()
	in := "hello world; internationalization; getUserById; userRepositoryImplementation; parseHTTPResponseCode2026; report2026finalv2"
	if out := r.RedactText(in); out != in {
		t.Fatalf("normal text changed: %q", out)
	}
	if r.Count() != 0 {
		t.Fatalf("redacted count = %d, want 0", r.Count())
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
