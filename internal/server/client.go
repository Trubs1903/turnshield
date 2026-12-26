package server

import (
	"regexp"
	"strings"
	"sync"
)

// clientPatterns maps a User-Agent to the harness behind it. Order matters: the
// first match wins, so specific strings come before generic ones.
var clientPatterns = []struct {
	family string
	re     *regexp.Regexp
}{
	{"hermes", regexp.MustCompile(`(?i)\bhermes/([\w.\-]+)`)},
	{"pi", regexp.MustCompile(`(?i)\bpi/([\w.\-]+)`)},
	// pi also sends the bare product form "pi (linux; node/v26; x64)".
	{"pi", regexp.MustCompile(`(?i)^pi \(`)},
	{"codex", regexp.MustCompile(`(?i)\bcodex[_-](?:cli_rs|exec|tui)/([\w.\-]+)`)},
	{"opencode", regexp.MustCompile(`(?i)\bopencode/([\w.\-]+)`)},
	{"crush", regexp.MustCompile(`(?i)\bCharm-Crush/([\w.\-]+)`)},
	{"claude-code", regexp.MustCompile(`(?i)\b(claude-cli|claude-code)/([\w.\-]+)`)},
	{"cline", regexp.MustCompile(`(?i)\b(cline|roo[-_]?code)/([\w.\-]+)`)},
	{"cursor", regexp.MustCompile(`(?i)\bcursor`)},
	{"pi", regexp.MustCompile(`(?i)\bomp/`)},
	{"python", regexp.MustCompile(`(?i)\b(openai-python|python-requests|python-urllib|httpx)`)},
	{"node", regexp.MustCompile(`(?i)\b(node|undici|axios|node-fetch)`)},
	{"curl", regexp.MustCompile(`(?i)^curl/`)},
}

// detectClient reports which harness a request came from, from the User-Agent and,
// when that is empty or generic, from the request shape.
func detectClient(userAgent, originator, path string, hasInstructions bool) (family, version string) {
	ua := strings.TrimSpace(userAgent)
	for _, p := range clientPatterns {
		if m := p.re.FindStringSubmatch(ua); m != nil {
			return p.family, lastNonEmpty(m[1:])
		}
	}
	if o := strings.TrimSpace(originator); o != "" {
		return strings.ToLower(o), ""
	}
	if ua == "" {
		// No identity at all. The body shape only tells us the protocol, not the
		// harness, so say so instead of inventing a name.
		if hasInstructions {
			return "unknown-responses", ""
		}
		return "unknown", ""
	}
	return "other", ""
}

func lastNonEmpty(groups []string) string {
	for i := len(groups) - 1; i >= 0; i-- {
		if groups[i] != "" {
			return groups[i]
		}
	}
	return ""
}

// clientCounts tallies which harnesses use a tenant.
type clientCounts struct {
	mu     sync.Mutex
	counts map[string]int64
}

func (c *clientCounts) add(family string) {
	c.mu.Lock()
	if c.counts == nil {
		c.counts = map[string]int64{}
	}
	c.counts[family]++
	c.mu.Unlock()
}

func (c *clientCounts) snapshot() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.counts))
	for k, v := range c.counts {
		out[k] = v
	}
	return out
}
