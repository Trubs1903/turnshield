package usage

import "testing"

func TestFromJSON(t *testing.T) {
	body := []byte(`{"id":"r","usage":{"input_tokens":1200,"output_tokens":80,"input_tokens_details":{"cached_tokens":1024}}}`)
	got := FromJSON(body)
	if got.PromptTokens != 1200 || got.CachedTokens != 1024 || got.OutputTokens != 80 {
		t.Fatalf("got %+v", got)
	}
	if ratio := got.HitRatio(); ratio < 0.85 || ratio > 0.86 {
		t.Fatalf("hit ratio = %v, want ~0.853", ratio)
	}
}

func TestFromJSONNested(t *testing.T) {
	body := []byte(`{"response":{"usage":{"prompt_tokens":500,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":400}}}}`)
	got := FromJSON(body)
	if got.CachedTokens != 400 || got.PromptTokens != 500 {
		t.Fatalf("got %+v", got)
	}
}

func TestFromSSE(t *testing.T) {
	stream := []byte("event: response.created\ndata: {\"type\":\"response.created\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":900,\"output_tokens\":42,\"input_tokens_details\":{\"cached_tokens\":640}}}}\n\n")
	got := FromSSE(stream)
	if got.PromptTokens != 900 || got.CachedTokens != 640 || got.OutputTokens != 42 {
		t.Fatalf("got %+v", got)
	}
}

func TestMissingUsage(t *testing.T) {
	if got := FromJSON([]byte(`{"id":"x"}`)); got.Found {
		t.Fatalf("unexpected usage: %+v", got)
	}
	if got := FromSSE([]byte("data: {}\n\n")); got.Found {
		t.Fatalf("unexpected usage: %+v", got)
	}
}

func TestFromSSEOmitsPromptCounter(t *testing.T) {
	// Codex-style usage: no input counter, only details + totals.
	stream := []byte("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens_details\":{\"cached_tokens\":3444},\"output_tokens\":57,\"total_tokens\":3501}}}\n\n")
	got := FromSSE(stream)
	if got.CachedTokens != 3444 || got.OutputTokens != 57 {
		t.Fatalf("got %+v", got)
	}
	if got.PromptTokens != 3444 {
		t.Fatalf("prompt tokens = %d, want 3444 derived from total-output", got.PromptTokens)
	}
	if got.HitRatio() < 0.99 {
		t.Fatalf("hit ratio = %v", got.HitRatio())
	}
}
