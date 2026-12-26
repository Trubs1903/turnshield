// Package redact scrubs credential-shaped strings from a request before it
// leaves the shield, and restores them in the matching response.
//
// It is a best-effort filter, not encryption: only values that look like
// secrets (API keys, tokens, private keys, password assignments) are replaced.
// The rest of the prompt still reaches the upstream provider.
package redact

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
)

// PlaceholderPrefix and PlaceholderSuffix wrap every replacement token. The
// token is plain ASCII so it survives JSON encoding, SSE framing and model
// tokenisation without case folding.
const (
	PlaceholderPrefix = "[[TS_SECRET_"
	PlaceholderSuffix = "]]"
)

type secretPattern struct {
	typ string
	re  *regexp.Regexp
}

// Patterns adapted from free-pi's Secret Shield. Order matters only for the
// reported type: spans are merged and the longest wins.
var secretPatterns = []secretPattern{
	{"private_key", regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`)},
	{"private_key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\sA-Za-z0-9+/=\\]{20,1000}`)},
	{"anthropic_key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,255}`)},
	{"openrouter_key", regexp.MustCompile(`\bsk-or-v1-[A-Za-z0-9]{32,255}`)},
	{"api_key", regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,255}`)},
	{"google_api_key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`)},
	{"stripe_secret", regexp.MustCompile(`\b[sr]k_(?:live|test)_[0-9A-Za-z]{20,255}`)},
	{"github_token", regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{36,255}`)},
	{"github_token", regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{22,255}`)},
	{"gitlab_token", regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,255}`)},
	{"aws_key_id", regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)},
	{"slack_token", regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,255}`)},
	{"jwt", regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,1000}\.[A-Za-z0-9_-]{8,1000}\.[A-Za-z0-9_-]{8,1000}`)},
	{"url_credentials", regexp.MustCompile(`\b[a-z][a-z0-9+.-]{0,30}://[^\s/:@]{0,100}:[^\s/@]{3,200}@`)},
	{"basic_auth", regexp.MustCompile(`\bBasic\s+[A-Za-z0-9+/=]{8,}`)},
	{"hf_token", regexp.MustCompile(`\bhf_[A-Za-z0-9]{30,255}`)},
	{"discord_webhook", regexp.MustCompile(`https://(?:ptb\.|canary\.)?discord(?:app)?\.com/api/webhooks/\d+/[A-Za-z0-9_-]+`)},
	{"bearer", regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{16,512}`)},
	{"npm_token", regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}`)},
	{"pypi_token", regexp.MustCompile(`\bpypi-AgEI[A-Za-z0-9_-]{40,255}`)},
	{"xai_key", regexp.MustCompile(`\bxai-[A-Za-z0-9]{40,255}`)},
	{"groq_key", regexp.MustCompile(`\bgsk_[A-Za-z0-9]{40,255}`)},
	{"sendgrid_key", regexp.MustCompile(`\bSG\.[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43}`)},
	{"replicate_token", regexp.MustCompile(`\br8_[A-Za-z0-9]{30,255}`)},
}

// assignment matches KEY=value / "key": "value" for credential-like names and
// captures the value in group 2.
var assignment = regexp.MustCompile(`(?i)(["']?[A-Za-z0-9_.-]{0,64}(?:api[_-]?key|secret|token|passwd|password|passphrase|private[_-]?key|authorization|credentials?|creds)[A-Za-z0-9_.-]{0,64}["']?\s*[:=]\s*)("(?:[^"\\]|\\.){4,}"|'(?:[^'\\]|\\.){4,}'|[^\s"']{8,})`)

// placeholderValue matches an existing placeholder so a second pass never
// replaces it again.
var placeholderValue = regexp.MustCompile(`^\[\[TS_SECRET_\d+\]\]$`)

// randomToken matches long opaque tokens. looksRandomToken decides whether a
// match is random enough to hide, which covers keys with any prefix while
// leaving ordinary words and code identifiers alone.
var randomToken = regexp.MustCompile(`[A-Za-z0-9_+-]{20,}`)

func shannonEntropy(s string) float64 {
	if s == "" {
		return 0
	}
	var freq [256]int
	for i := 0; i < len(s); i++ {
		freq[s[i]]++
	}
	var h float64
	n := float64(len(s))
	for _, c := range freq {
		if c > 0 {
			p := float64(c) / n
			h -= p * math.Log2(p)
		}
	}
	return h
}

// looksRandomToken reports whether s looks like an opaque key rather than a
// word or identifier. It requires length, character-class variety and entropy.
func looksRandomToken(s string) bool {
	core := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			core = append(core, c)
		}
	}
	n := len(core)
	if n < 20 {
		return false
	}
	alnum := string(core)
	lower, upper, digits, hex := 0, 0, 0, true
	var freq [256]int
	for i := 0; i < n; i++ {
		c := alnum[i]
		freq[c]++
		switch {
		case c >= 'a' && c <= 'z':
			lower++
		case c >= 'A' && c <= 'Z':
			upper++
		case c >= '0' && c <= '9':
			digits++
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			hex = false
		}
	}
	distinct := 0
	for _, c := range freq {
		if c > 0 {
			distinct++
		}
	}
	if distinct < 8 {
		return false
	}
	h := shannonEntropy(alnum)
	// Hex keys (common 32+ char secret form) have a small alphabet.
	if hex && n >= 24 && distinct >= 10 && digits >= 2 && lower+upper >= 2 && h >= 3.2 {
		return true
	}
	// Tokens mixing digits with letters from any prefix.
	if digits >= 2 && lower+upper >= 8 && distinct >= 12 && h >= 4.0 {
		return true
	}
	// Random keys made only of letters still show many case changes.
	if digits == 0 && upper >= 3 && lower >= 3 && distinct >= 10 && h >= 4.0 {
		transitions := 0
		for i := 0; i+1 < n; i++ {
			a, b := alnum[i], alnum[i+1]
			if a >= 'A' && a <= 'Z' || a >= 'a' && a <= 'z' {
				if b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' {
					if (a >= 'A' && a <= 'Z') != (b >= 'A' && b <= 'Z') {
						transitions++
					}
				}
			}
		}
		if transitions >= 6 {
			return true
		}
	}
	return false
}

type span struct {
	start int
	end   int
	typ   string
}

// Redactor holds the per-request placeholder table. It is not safe for
// concurrent use; one request owns one Redactor.
type Redactor struct {
	bySecret map[string]string
	byToken  []struct{ token, secret string }
	next     int
	custom   []*regexp.Regexp
}

// New creates an empty redactor.
func New() *Redactor {
	return &Redactor{bySecret: map[string]string{}}
}

// NewWithPatterns creates a redactor that additionally hides every match of
// the caller-supplied regular expressions. Config uses this to cover secret
// formats that the built-in patterns do not recognize.
func NewWithPatterns(patterns []string) (*Redactor, error) {
	r := New()
	for i, pattern := range patterns {
		if strings.TrimSpace(pattern) == "" {
			continue
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("redact pattern %d: %w", i+1, err)
		}
		r.custom = append(r.custom, re)
	}
	return r, nil
}

// Count reports how many distinct secrets were replaced.
func (r *Redactor) Count() int {
	if r == nil {
		return 0
	}
	return len(r.byToken)
}

// MaxPlaceholderLen is the length of the longest token emitted so far.
func (r *Redactor) MaxPlaceholderLen() int {
	if r == nil {
		return 0
	}
	max := 0
	for _, p := range r.byToken {
		if len(p.token) > max {
			max = len(p.token)
		}
	}
	return max
}

func (r *Redactor) placeholder(secret string) string {
	if token, ok := r.bySecret[secret]; ok {
		return token
	}
	r.next++
	token := fmt.Sprintf("%s%d%s", PlaceholderPrefix, r.next, PlaceholderSuffix)
	r.bySecret[secret] = token
	r.byToken = append(r.byToken, struct{ token, secret string }{token, secret})
	return token
}

func spansFor(text string, custom []*regexp.Regexp) []span {
	var raw []span
	for _, p := range secretPatterns {
		for _, idx := range p.re.FindAllStringIndex(text, -1) {
			raw = append(raw, span{start: idx[0], end: idx[1], typ: p.typ})
		}
	}
	for _, re := range custom {
		for _, idx := range re.FindAllStringIndex(text, -1) {
			if idx[0] < idx[1] {
				raw = append(raw, span{start: idx[0], end: idx[1], typ: "custom"})
			}
		}
	}
	for _, idx := range randomToken.FindAllStringIndex(text, -1) {
		start, end := idx[0], idx[1]
		for start < end && strings.ContainsRune("_-+", rune(text[start])) {
			start++
		}
		for end > start && strings.ContainsRune("_-+", rune(text[end-1])) {
			end--
		}
		if end-start >= 20 && looksRandomToken(text[start:end]) {
			raw = append(raw, span{start: start, end: end, typ: "random_token"})
		}
	}
	for _, m := range assignment.FindAllStringSubmatchIndex(text, -1) {
		if len(m) < 6 || m[4] < 0 || m[5] < 0 {
			continue
		}
		start, end := m[4], m[5]
		value := text[start:end]
		if len(value) >= 2 {
			if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
				start++
				end--
				value = value[1 : len(value)-1]
			}
		}
		if len(value) < 4 || placeholderValue.MatchString(strings.TrimSpace(value)) {
			continue
		}
		raw = append(raw, span{start: start, end: end, typ: "assignment"})
	}
	return raw
}

// RedactText replaces every credential-shaped span in text with a stable
// placeholder. The same secret always maps to the same token inside one
// request, which keeps the prompt prefix stable across tool retries.
func (r *Redactor) RedactText(text string) string {
	if r == nil || text == "" {
		return text
	}
	spans := spansFor(text, r.custom)
	if len(spans) == 0 {
		return text
	}
	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})
	merged := make([]span, 0, len(spans))
	for _, sp := range spans {
		if len(merged) > 0 && sp.start < merged[len(merged)-1].end {
			if sp.end > merged[len(merged)-1].end {
				merged[len(merged)-1].end = sp.end
			}
			continue
		}
		merged = append(merged, sp)
	}
	var b strings.Builder
	last := 0
	for _, sp := range merged {
		if sp.start < last || sp.end > len(text) {
			continue
		}
		b.WriteString(text[last:sp.start])
		b.WriteString(r.placeholder(text[sp.start:sp.end]))
		last = sp.end
	}
	b.WriteString(text[last:])
	return b.String()
}

// RestoreText puts the original secrets back.
func (r *Redactor) RestoreText(text string) string {
	if r == nil || text == "" || len(r.byToken) == 0 {
		return text
	}
	for _, p := range r.byToken {
		if strings.Contains(text, p.token) {
			text = strings.ReplaceAll(text, p.token, p.secret)
		}
	}
	return text
}

// skipKeys are structural payload fields whose values are identifiers or
// binary payloads, not prompt content, and must stay byte-stable. Rewriting
// image_url breaks the base64 data URL that upstream image inputs require.
var skipKeys = map[string]bool{
	"model":            true,
	"prompt_cache_key": true,
	"image_url":        true,
	"file_data":        true,
}

// isDataURL reports whether s is an inline base64 data URL. Such payloads must
// pass through unchanged or the upstream rejects them as invalid base64.
func isDataURL(s string) bool {
	return strings.HasPrefix(s, "data:") && strings.Contains(s, ";base64,")
}

// RedactValue walks a decoded JSON value and rewrites every string. Maps are
// modified in place and returned for convenience.
func (r *Redactor) RedactValue(v any) any {
	if r == nil {
		return v
	}
	switch t := v.(type) {
	case string:
		if isDataURL(t) {
			return t
		}
		return r.RedactText(t)
	case map[string]any:
		for k, val := range t {
			if skipKeys[k] {
				continue
			}
			t[k] = r.RedactValue(val)
		}
		return t
	case []any:
		for i := range t {
			t[i] = r.RedactValue(t[i])
		}
		return t
	default:
		return v
	}
}

// RestoreValue is the inverse of RedactValue for a decoded JSON value.
func (r *Redactor) RestoreValue(v any) any {
	if r == nil || r.Count() == 0 {
		return v
	}
	switch t := v.(type) {
	case string:
		return r.RestoreText(t)
	case map[string]any:
		for k, val := range t {
			t[k] = r.RestoreValue(val)
		}
		return t
	case []any:
		for i := range t {
			t[i] = r.RestoreValue(t[i])
		}
		return t
	default:
		return v
	}
}

// RestoringReader restores placeholders in a raw byte stream, holding back a
// tail that could be a partial token so a chunk boundary never splits one.
type RestoringReader struct {
	src     io.Reader
	r       *Redactor
	pending []byte
	out     []byte
	err     error
}

// NewRestoringReader wraps src for non-SSE bodies.
func NewRestoringReader(src io.Reader, r *Redactor) io.Reader {
	return &RestoringReader{src: src, r: r}
}

func (rr *RestoringReader) Read(p []byte) (int, error) {
	for len(rr.out) == 0 {
		if rr.err != nil && len(rr.pending) == 0 {
			return 0, rr.err
		}
		buf := make([]byte, 32<<10)
		n, err := rr.src.Read(buf)
		if n > 0 {
			rr.pending = append(rr.pending, buf[:n]...)
		}
		if err != nil {
			if len(rr.pending) > 0 {
				rr.out = []byte(rr.r.RestoreText(string(rr.pending)))
				rr.pending = nil
			}
			rr.err = err
			if len(rr.out) == 0 && err != io.EOF {
				return 0, err
			}
			continue
		}
		if len(rr.pending) > 0 {
			safe := len(rr.pending) - (rr.r.MaxPlaceholderLen() - 1)
			if safe > 0 {
				cut := safe
				if idx := bytes.LastIndex(rr.pending, []byte(PlaceholderPrefix)); idx >= 0 {
					if end := bytes.Index(rr.pending[idx:], []byte(PlaceholderSuffix)); end < 0 || idx+end+len(PlaceholderSuffix) > safe {
						if idx < cut {
							cut = idx
						}
					}
				}
				if cut > 0 {
					rr.out = []byte(rr.r.RestoreText(string(rr.pending[:cut])))
					rr.pending = rr.pending[cut:]
				}
			}
		}
	}
	n := copy(p, rr.out)
	rr.out = rr.out[n:]
	return n, nil
}

// SSERestoringReader restores placeholders inside SSE data lines. It keeps a
// small per-field tail when a model splits a placeholder across two delta
// events, so the token is rejoined before restoration.
type SSERestoringReader struct {
	src     io.Reader
	r       *Redactor
	pending []byte
	out     []byte
	holds   map[string]string
	err     error
}

// NewSSERestoringReader wraps src for text/event-stream bodies.
func NewSSERestoringReader(src io.Reader, r *Redactor) io.Reader {
	return &SSERestoringReader{src: src, r: r, holds: map[string]string{}}
}

func (sr *SSERestoringReader) Read(p []byte) (int, error) {
	buf := make([]byte, 32<<10)
	for len(sr.out) == 0 {
		if sr.err != nil {
			if sr.err == io.EOF {
				return 0, io.EOF
			}
			if len(sr.pending) == 0 {
				return 0, sr.err
			}
		}
		n, err := sr.src.Read(buf)
		if n > 0 {
			sr.pending = append(sr.pending, buf[:n]...)
			for {
				i := bytes.IndexByte(sr.pending, '\n')
				if i < 0 {
					break
				}
				line := sr.pending[:i]
				sr.pending = sr.pending[i+1:]
				sr.writeLine(line)
				sr.out = append(sr.out, '\n')
			}
		}
		if err != nil {
			if len(sr.pending) > 0 {
				sr.writeLine(sr.pending)
				sr.pending = nil
			}
			sr.err = err
			if len(sr.out) == 0 && err != io.EOF {
				return 0, err
			}
		}
	}
	written := copy(p, sr.out)
	sr.out = sr.out[written:]
	return written, nil
}

func (sr *SSERestoringReader) writeLine(line []byte) {
	if bytes.HasPrefix(line, []byte("data:")) && sr.r != nil && sr.r.Count() > 0 {
		raw := bytes.TrimSpace(line[len("data:"):])
		if len(raw) > 0 && raw[0] == '{' {
			if out, ok := sr.restoreEvent(raw); ok {
				sr.out = append(sr.out, []byte("data: ")...)
				sr.out = append(sr.out, out...)
				return
			}
		}
	}
	sr.out = append(sr.out, line...)
}

func (sr *SSERestoringReader) restoreEvent(raw []byte) ([]byte, bool) {
	var event any
	if err := json.Unmarshal(raw, &event); err != nil {
		return nil, false
	}
	if m, ok := event.(map[string]any); ok {
		if typ, _ := m["type"].(string); clearsHolds(typ, m) {
			sr.holds = map[string]string{}
		}
	}
	changed := false
	event = sr.walk(event, "", &changed)
	if !changed {
		return nil, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(event); err != nil {
		return nil, false
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), true
}

func clearsHolds(typ string, event map[string]any) bool {
	switch typ {
	case "response.output_item.added", "response.output_item.done",
		"response.completed", "response.failed", "response.incomplete",
		"message_start", "message_stop", "content_block_start", "content_block_stop":
		return true
	}
	if choices, ok := event["choices"].([]any); ok {
		for _, c := range choices {
			if cm, ok := c.(map[string]any); ok {
				if fr, ok := cm["finish_reason"].(string); ok && fr != "" {
					return true
				}
			}
		}
	}
	return false
}

func (sr *SSERestoringReader) walk(v any, path string, changed *bool) any {
	switch t := v.(type) {
	case string:
		if t == "" && len(sr.holds) == 0 {
			return t
		}
		combined := sr.holds[path] + t
		if tail := sr.trailingPartial(combined); tail != "" {
			if tail != combined {
				delete(sr.holds, path)
			}
			sr.holds[path] = tail
			combined = combined[:len(combined)-len(tail)]
		} else if _, ok := sr.holds[path]; ok {
			delete(sr.holds, path)
		}
		if combined != t {
			*changed = true
		}
		restored := sr.r.RestoreText(combined)
		if restored != t {
			*changed = true
		}
		return restored
	case map[string]any:
		for k, val := range t {
			t[k] = sr.walk(val, path+"."+k, changed)
		}
		return t
	case []any:
		for i, val := range t {
			t[i] = sr.walk(val, fmt.Sprintf("%s[%d]", path, i), changed)
		}
		return t
	default:
		return v
	}
}

// trailingPartial returns the longest suffix of s that is a proper prefix of
// one of this request's placeholders. Short one-byte holds are ignored because
// they collide with ordinary punctuation.
func (sr *SSERestoringReader) trailingPartial(s string) string {
	best := ""
	for _, p := range sr.r.byToken {
		ph := p.token
		limit := len(ph) - 1
		if limit > len(s) {
			limit = len(s)
		}
		for l := limit; l >= 2; l-- {
			if strings.HasSuffix(s, ph[:l]) {
				if l > len(best) {
					best = ph[:l]
				}
				break
			}
		}
	}
	return best
}
