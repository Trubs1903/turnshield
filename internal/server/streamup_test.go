package server

import (
	"strings"
	"testing"
)

// A relay that only serves streaming requests answers a non-stream one with a
// bare upstream_error. The shield asks for a stream and reassembles it, so the
// client still receives one JSON object.
func TestAggregateResponsesStream(t *testing.T) {
	sse := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_1"}}`,
		``,
		`event: response.output_text.delta`,
		`data: {"type":"response.output_text.delta","delta":"hi"}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":5,"output_tokens":1}}}`,
		``,
	}, "\n")
	out, err := aggregateResponsesStream([]byte(sse))
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	if !strings.Contains(string(out), `"status":"completed"`) || !strings.Contains(string(out), `"text":"hi"`) {
		t.Fatalf("unexpected reply: %s", out)
	}
}

func TestAggregateResponsesStreamRejectsTruncatedStreams(t *testing.T) {
	if _, err := aggregateResponsesStream([]byte(`event: response.created
data: {"type":"response.created"}

`)); err == nil {
		t.Fatal("a stream without a terminal event must be reported, not returned as a reply")
	}
}

func TestAggregateResponsesStreamSurfacesFailures(t *testing.T) {
	sse := `event: response.failed
data: {"type":"response.failed","response":{"status":"failed","error":{"message":"boom"}}}

`
	out, err := aggregateResponsesStream([]byte(sse))
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	if !strings.Contains(string(out), "boom") {
		t.Fatalf("failure not surfaced: %s", out)
	}
}
