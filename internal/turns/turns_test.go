package turns

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func decode(t *testing.T, raw string) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("bad fixture: %v", err)
	}
	return body
}

func responsesBody(turns int, callsPerTurn int) map[string]any {
	items := []any{
		map[string]any{"type": "message", "role": "system", "content": []any{map[string]any{"type": "input_text", "text": "be brief"}}},
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "fix the build"}}},
	}
	for turn := 0; turn < turns; turn++ {
		items = append(items, map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("TXT-%03d-END", turn)}}})
		for call := 0; call < callsPerTurn; call++ {
			id := fmt.Sprintf("CALL-%03d-END-%d", turn, call)
			items = append(items, map[string]any{"type": "function_call", "name": "bash", "call_id": id, "arguments": "{}"})
			items = append(items, map[string]any{"type": "function_call_output", "call_id": id, "output": "ok"})
		}
		items = append(items, map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": fmt.Sprintf("USR-%03d-END", turn)}}})
	}
	return map[string]any{"model": "alt-model", "input": items, "store": true}
}

func TestAnalyzeCountsAssistantsAndCalls(t *testing.T) {
	body := responsesBody(5, 3)
	got := Analyze(body, Responses)
	if got.Assistants != 5 {
		t.Fatalf("assistants = %d, want 5", got.Assistants)
	}
	if got.Calls != 15 {
		t.Fatalf("calls = %d, want 15", got.Calls)
	}
	if got.Turns != 20 {
		t.Fatalf("turns = %d, want 20", got.Turns)
	}
}

func TestAnalyzeChatCompletions(t *testing.T) {
	body := decode(t, `{"messages":[
		{"role":"system","content":"be brief"},
		{"role":"user","content":"go"},
		{"role":"assistant","content":"","tool_calls":[{"id":"a"},{"id":"b"}]},
		{"role":"tool","content":"ok","tool_call_id":"a"},
		{"role":"tool","content":"ok","tool_call_id":"b"},
		{"role":"assistant","content":"done"}
	]}`)
	got := Analyze(body, Chat)
	if got.Turns != 4 { // 2 assistant blocks + 2 tool calls
		t.Fatalf("turns = %d, want 4", got.Turns)
	}
}

func TestFoldIsLossless(t *testing.T) {
	body := responsesBody(20, 3)
	res, ok := Fold(body, Responses, 30, 8)
	if !ok {
		t.Fatal("expected a fold")
	}
	if res.After.Turns > 30 {
		t.Fatalf("after fold turns = %d, want <= 30", res.After.Turns)
	}

	// Every marker from the original conversation must survive the fold.
	flat := flatten(res.Body["input"])
	for turn := 0; turn < 20; turn++ {
		want := []string{
			fmt.Sprintf("TXT-%03d-END", turn),    // assistant text
			fmt.Sprintf("CALL-%03d-END-0", turn), // tool call id
			fmt.Sprintf("USR-%03d-END", turn),    // user message
		}
		for _, needle := range want {
			if !strings.Contains(flat, needle) {
				t.Fatalf("folded request lost %q", needle)
			}
		}
	}
	if !res.Lossless {
		t.Fatal("fold must be flagged lossless")
	}
}

func TestFoldKeepsLargeToolOutputVerbatim(t *testing.T) {
	big := strings.Repeat("ABCDEFGHIJ", 10_000) // 100 KB single tool result
	items := []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "go"}}}}
	for turn := 0; turn < 40; turn++ {
		id := fmt.Sprintf("call_%d", turn)
		out := "ok"
		if turn == 0 {
			out = big
		}
		items = append(items,
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("step %d", turn)}}},
			map[string]any{"type": "function_call", "name": "bash", "call_id": id, "arguments": `{"cmd":"cat big.txt"}`},
			map[string]any{"type": "function_call_output", "call_id": id, "output": out},
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": fmt.Sprintf("next %d", turn)}}},
		)
	}
	body := map[string]any{"model": "m", "input": items}
	res, ok := Fold(body, Responses, 20, 4)
	if !ok {
		t.Fatal("expected a fold")
	}
	flat := flatten(res.Body["input"])
	if !strings.Contains(flat, big) {
		t.Fatalf("large tool output was truncated: kept %d of %d bytes", len(flat), len(big))
	}
}

func TestRepeatedFoldsDoNotDuplicateOrLose(t *testing.T) {
	body := responsesBody(30, 2)
	res, ok := Fold(body, Responses, 30, 6)
	if !ok {
		t.Fatal("first fold expected")
	}
	for i := 0; i < 3; i++ {
		again, ok := Fold(res.Body, Responses, 24, 4)
		if !ok {
			break
		}
		res = again
	}
	flat := flatten(res.Body["input"])
	for turn := 0; turn < 30; turn++ {
		needle := fmt.Sprintf("USR-%03d-END", turn)
		if got := strings.Count(flat, needle); got != 1 {
			t.Fatalf("%q appears %d times, want exactly 1", needle, got)
		}
	}
}

func TestFoldKeepsImages(t *testing.T) {
	items := []any{
		map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "look at this"},
			map[string]any{"type": "input_image", "image_url": "data:image/png;base64,AAAA"},
		}},
	}
	for turn := 0; turn < 30; turn++ {
		items = append(items,
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("s%d", turn)}}},
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": fmt.Sprintf("n%d", turn)}}},
		)
	}
	res, ok := Fold(map[string]any{"input": items}, Responses, 15, 4)
	if !ok {
		t.Fatal("expected a fold")
	}
	raw, _ := json.Marshal(res.Body["input"])
	if !strings.Contains(string(raw), "data:image/png;base64,AAAA") {
		t.Fatal("image part was dropped during fold")
	}
}

func TestFoldChatProtocol(t *testing.T) {
	messages := []any{map[string]any{"role": "system", "content": "be brief"}}
	for i := 0; i < 30; i++ {
		messages = append(messages,
			map[string]any{"role": "user", "content": fmt.Sprintf("ask %d", i)},
			map[string]any{"role": "assistant", "content": fmt.Sprintf("answer %d", i)},
		)
	}
	body := map[string]any{"model": "x", "messages": messages}
	res, ok := Fold(body, Chat, 20, 6)
	if !ok {
		t.Fatal("expected a fold")
	}
	if res.After.Turns > 20 {
		t.Fatalf("after = %d, want <= 20", res.After.Turns)
	}
}

func TestFoldNoopWhenShort(t *testing.T) {
	body := responsesBody(1, 1)
	if _, ok := Fold(body, Responses, 50, 10); ok {
		t.Fatal("short conversation must not be folded")
	}
}

func TestNormalizeHoistsInstructions(t *testing.T) {
	body := decode(t, `{"store":true,"previous_response_id":"resp_1","input":[
		{"type":"message","role":"system","content":[{"type":"input_text","text":"rule one"}]},
		{"type":"message","role":"developer","content":[{"type":"input_text","text":"rule two"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"go"}]}
	]}`)
	out, changed := Normalize(body, Responses)
	if !changed {
		t.Fatal("expected changes")
	}
	if out["store"] != false {
		t.Fatal("store must be false")
	}
	if _, exists := out["previous_response_id"]; exists {
		t.Fatal("previous_response_id must be dropped")
	}
	if got := str(out, "instructions"); !strings.Contains(got, "rule one") || !strings.Contains(got, "rule two") {
		t.Fatalf("instructions = %q", got)
	}
	if n := len(asSlice(out["input"])); n != 1 {
		t.Fatalf("input length = %d, want 1", n)
	}
}

func TestNormalizePreservingPrefixesKeepsOfficialCodexShape(t *testing.T) {
	body := decode(t, `{"store":false,"input":[
		{"type":"message","role":"developer","content":[{"type":"input_text","text":"rule one"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"go"}]}
	]}`)
	out, changed := NormalizePreservingPrefixes(body, Responses)
	if changed {
		t.Fatal("already stateless Codex body must not change")
	}
	if _, exists := out["instructions"]; exists {
		t.Fatal("instructions must not be added")
	}
	if n := len(asSlice(out["input"])); n != 2 {
		t.Fatalf("input length = %d, want 2", n)
	}
}

func TestLimitError(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   bool
		limit  int
	}{
		{400, `{"error":{"code":"session_turn_limit_exceeded","message":"reached 100 model turns"}}`, true, 100},
		{400, `{"error":{"message":"当前会话模型已回复 100 轮"}}`, true, 100},
		{400, `{"error":{"message":"bad request: unknown tool"}}`, false, 0},
		{200, `{"error":{"message":"reached 100 model turns"}}`, false, 0},
	}
	for _, tc := range cases {
		limit, ok := LimitError(tc.status, []byte(tc.body))
		if ok != tc.want {
			t.Fatalf("body %q: ok = %v, want %v", tc.body, ok, tc.want)
		}
		if tc.want && limit != tc.limit {
			t.Fatalf("body %q: limit = %d, want %d", tc.body, limit, tc.limit)
		}
	}
}

func flatten(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestFoldNeverRemovesTheCurrentTurn(t *testing.T) {
	// One small turn plus one enormous trailing turn: the old code could fold
	// everything and forward a request with zero counted turns ("156 -> 0").
	items := []any{
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "start"}}},
	}
	items = append(items,
		map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "working"}}},
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "please continue"}}},
	)
	// the last turn carries far more than the limit
	for i := 0; i < 160; i++ {
		id := fmt.Sprintf("c%d", i)
		items = append(items,
			map[string]any{"type": "function_call", "name": "bash", "call_id": id, "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": id, "output": "ok"},
		)
	}
	res, ok := Fold(map[string]any{"input": items}, Responses, 20, 10)
	if !ok {
		t.Fatal("expected a fold")
	}
	if res.After.Turns < 1 {
		t.Fatalf("folded everything away: %d -> %d", res.Before.Turns, res.After.Turns)
	}
	// the instruction to the model must still be structured, not only transcript
	found := false
	for _, raw := range asSlice(res.Body["input"]) {
		item := asMap(raw)
		if str(item, "role") == "user" && strings.Contains(text(item), "please continue") {
			found = true
		}
	}
	if !found {
		t.Fatal("current user instruction is no longer a structured message")
	}
	if !res.Lossless {
		t.Fatal("fold must stay lossless")
	}
}

func TestNormalizeLeavesForeignProtocolsAlone(t *testing.T) {
	body := decode(t, `{"model":"claude-x","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`)
	out, changed := Normalize(body, Responses)
	if changed {
		t.Fatal("a non-Responses body must not be rewritten")
	}
	if _, exists := out["store"]; exists {
		t.Fatal("store must not be injected into a foreign protocol body")
	}
	// A Responses body still gets normalized.
	resp := decode(t, `{"model":"m","store":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	if _, changed := Normalize(resp, Responses); !changed {
		t.Fatal("Responses body should be normalized")
	}
}

// XingChi caps user messages as well as model turns: a history with 21 user
// messages is refused even when it has almost no assistant turns. The counter
// must ignore tool output, which also carries role=user in some clients.
func TestAnalyzeCountsUserMessagesOnly(t *testing.T) {
	body := map[string]any{"input": []any{
		map[string]any{"role": "user", "content": "one"},
		map[string]any{"role": "assistant", "content": "a"},
		map[string]any{"type": "function_call_output", "role": "user", "content": "tool"},
		map[string]any{"role": "user", "content": "two"},
	}}
	got := Analyze(body, Responses)
	if got.UserMsgs != 2 {
		t.Fatalf("user messages = %d, want 2", got.UserMsgs)
	}
	if got.Turns != 1 {
		t.Fatalf("turns = %d, want 1", got.Turns)
	}
}

func TestUserLimitError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		wantOK bool
		wantN  int
	}{
		{"too many user messages", 400, `{"error":{"message":"too many user messages"}}`, true, 0},
		{"input holds more than", 400, `{"error":{"message":"input holds more than 20 user messages"}}`, true, 20},
		{"user_message_limit", 400, `{"error":{"code":"user_message_limit_exceeded"}}`, true, 0},
		{"turn limit is not a user cap", 400, `{"error":{"message":"session_turn_limit_exceeded: too many model turns"}}`, false, 0},
		{"wrong status", 500, `too many user messages`, false, 0},
		{"plain error", 400, `{"error":{"message":"bad request"}}`, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, ok := UserLimitError(tc.status, []byte(tc.body))
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if n != tc.wantN {
				t.Fatalf("limit = %d, want %d", n, tc.wantN)
			}
		})
	}
}

// Folded history must keep the official Codex CLI item schema: ordinary
// message/role=user/input_text items with no gateway-specific markers.
func TestFoldOutputUsesCodexCompatibleShape(t *testing.T) {
	body := responsesBody(40, 2)
	res, ok := Fold(body, Responses, 20, 4)
	if !ok {
		t.Fatal("expected a fold")
	}
	raw := flatten(res.Body["input"])
	for _, banned := range []string{"[turn-shield]", "<<<turn", "[part "} {
		if strings.Contains(raw, banned) {
			t.Fatalf("fold left gateway marker %q in input", banned)
		}
	}
	input := asSlice(res.Body["input"])
	if len(input) == 0 {
		t.Fatal("empty folded input")
	}
	// The folded transcript is the first non-prefix item and must be a normal
	// Responses user message like the official client sends.
	var folded map[string]any
	for _, item := range input {
		m := asMap(item)
		if isPrefix(m) {
			continue
		}
		folded = m
		break
	}
	if folded == nil || str(folded, "type") != "message" || str(folded, "role") != "user" {
		t.Fatalf("folded transcript item = %v, want message/user", folded)
	}
	parts := asSlice(folded["content"])
	if len(parts) == 0 || str(asMap(parts[0]), "type") != "input_text" {
		t.Fatalf("folded transcript content = %v, want input_text part", folded["content"])
	}
	if !strings.HasPrefix(str(asMap(parts[0]), "text"), transcriptPrefix) {
		t.Fatalf("unexpected folded transcript preamble")
	}
}
