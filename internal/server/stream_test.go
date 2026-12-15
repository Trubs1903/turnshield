package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A coding agent such as pi sends "Accept: application/json" with
// "stream": true in the body. Believing only the header made the shield take
// the non-stream path and the client reported "stream ended before a terminal
// response event".
func TestWantsStreamReadsTheBody(t *testing.T) {
	r := httptestRequest(http.Header{"Accept": []string{"application/json"}})
	if wantsStream(r, map[string]any{"stream": true}) != true {
		t.Fatal("body stream:true must be treated as streaming")
	}
	if wantsStream(r, map[string]any{"stream": false}) != false {
		t.Fatal("body stream:false must not stream")
	}
	r = httptestRequest(http.Header{"Accept": []string{"text/event-stream"}})
	if !wantsStream(r, nil) {
		t.Fatal("Accept: text/event-stream must stream")
	}
}

func TestForwardableHeadersKeepsAgentIdentity(t *testing.T) {
	in := http.Header{
		"Session_id":          []string{"01a274cb"},
		"Originator":          []string{"codex_cli_rs"},
		"Openai-Beta":         []string{"responses=experimental"},
		"X-Stainless-Timeout": []string{"300"},
		"Authorization":       []string{"Bearer tenant_key"},
		"Host":                []string{"127.0.0.1:8788"},
		"Content-Length":      []string{"8372"},
		"Accept-Encoding":     []string{"gzip, deflate"},
	}
	out := http.Header{}
	forwardableHeaders(in, out)
	for _, keep := range []string{"Session_id", "Originator", "Openai-Beta", "X-Stainless-Timeout"} {
		if out.Get(keep) == "" {
			t.Fatalf("%s must be forwarded to the provider", keep)
		}
	}
	for _, drop := range []string{"Authorization", "Host", "Content-Length", "Accept-Encoding"} {
		if out.Get(drop) != "" {
			t.Fatalf("%s must not be forwarded", drop)
		}
	}
}

func httptestRequest(h http.Header) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	r.Header = h
	return r
}

// pi sends "pi (linux 6.18.33.2-microsoft-standard-WSL2; x64)" with no version
// dotted after a slash, and an "originator: codex_cli_rs" header. The bare
// product form must win over the originator hint.
func TestDetectPiBareUserAgent(t *testing.T) {
	family, _ := detectClient("pi (linux 6.18.33.2-microsoft-standard-WSL2; x64)", "codex_cli_rs", "/v1/responses", false)
	if family != "pi" {
		t.Fatalf("got %q, want pi", family)
	}
}

// Crush identifies itself as "Charm-Crush/v1.0.0 (https://charm.land)".
func TestDetectCrushClient(t *testing.T) {
	family, version := detectClient("Charm-Crush/v1.0.0 (https://charm.land)", "", "/v1/responses", false)
	if family != "crush" || version != "v1.0.0" {
		t.Fatalf("got %q/%q, want crush/v1.0.0", family, version)
	}
}
