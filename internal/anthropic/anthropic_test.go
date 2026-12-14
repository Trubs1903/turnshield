package anthropic

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func decode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return m
}

// A Claude Code request carries a system prompt, tools, and a tool result in the
// user turn. All of it has to survive, or the model sees a different conversation.
func TestToResponsesKeepsToolsAndResults(t *testing.T) {
	body := decode(t, []byte(`{
		"model": "claude-sonnet-4-5",
		"max_tokens": 32000,
		"system": [{"type":"text","text":"You are Claude Code."}],
		"stream": true,
		"thinking": {"type":"enabled","budget_tokens":4096},
		"tools": [{"name":"Read","description":"read a file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}],
		"tool_choice": {"type":"any"},
		"messages": [
			{"role":"user","content":[{"type":"text","text":"read x"}]},
			{"role":"assistant","content":[
				{"type":"text","text":"reading"},
				{"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"x"}}
			]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"hello"}]}]}
		]
	}`))

	out, err := ToResponses(body)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if out["instructions"] != "You are Claude Code." {
		t.Fatalf("instructions lost: %v", out["instructions"])
	}
	if out["max_output_tokens"] != 32000 {
		t.Fatalf("max_tokens not mapped: %v", out["max_output_tokens"])
	}
	if out["stream"] != true {
		t.Fatal("stream flag lost")
	}
	if tc := toolChoiceType(out["tool_choice"]); tc != "required" {
		t.Fatalf("tool_choice = %v, want required", tc)
	}
	if reasoning, ok := out["reasoning"].(map[string]any); !ok || reasoning["effort"] != "medium" {
		t.Fatalf("thinking not mapped: %v", out["reasoning"])
	}
	tools, _ := out["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v", out["tools"])
	}
	if tool := tools[0].(map[string]any); tool["type"] != "function" || tool["name"] != "Read" {
		t.Fatalf("tool not converted: %v", tool)
	}

	items, _ := out["input"].([]any)
	kinds := make([]string, 0, len(items))
	for _, raw := range items {
		kinds = append(kinds, raw.(map[string]any)["type"].(string))
	}
	want := []string{"message", "message", "function_call", "function_call_output"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("items = %v, want %v", kinds, want)
	}
	call := items[2].(map[string]any)
	if call["call_id"] != "toolu_1" || call["arguments"] != `{"path":"x"}` {
		t.Fatalf("function_call = %v", call)
	}
	result := items[3].(map[string]any)
	if result["call_id"] != "toolu_1" || result["output"] != "hello" {
		t.Fatalf("function_call_output = %v", result)
	}
}

func toolChoiceType(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		return t["type"].(string)
	}
	return ""
}

func TestToResponsesImageAndEmptyBlocks(t *testing.T) {
	body := decode(t, []byte(`{"model":"m","messages":[{"role":"user","content":[
		{"type":"text","text":""},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAA"}}
	]}]}`))
	out, err := ToResponses(body)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	items := out["input"].([]any)
	if len(items) != 1 {
		t.Fatalf("empty text block should not create an item: %v", items)
	}
	content := items[0].(map[string]any)["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v", content)
	}
	part := content[0].(map[string]any)
	if part["type"] != "input_image" || !strings.HasPrefix(part["image_url"].(string), "data:image/png;base64,") {
		t.Fatalf("image not converted: %v", part)
	}
}

func TestFromResponsesToolUseStopsWithToolUse(t *testing.T) {
	raw := []byte(`{"id":"resp_1","model":"gpt-6.3-astra","status":"completed",
		"output":[
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"reading"}]},
			{"type":"function_call","call_id":"toolu_9","name":"Read","arguments":"{\"path\":\"y\"}"}
		],
		"usage":{"input_tokens":120,"output_tokens":8,"input_tokens_details":{"cached_tokens":64}}}`)
	out, err := FromResponses(raw, "claude-sonnet-4-5")
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	msg := decode(t, out)
	if msg["type"] != "message" || msg["role"] != "assistant" {
		t.Fatalf("message = %v", msg)
	}
	if msg["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason = %v, want tool_use", msg["stop_reason"])
	}
	blocks := msg["content"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("blocks = %v", blocks)
	}
	tool := blocks[1].(map[string]any)
	if tool["type"] != "tool_use" || tool["id"] != "toolu_9" || tool["name"] != "Read" {
		t.Fatalf("tool_use = %v", tool)
	}
	if input := tool["input"].(map[string]any); input["path"] != "y" {
		t.Fatalf("tool input = %v", input)
	}
	usage := msg["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 120 || usage["output_tokens"].(float64) != 8 {
		t.Fatalf("usage = %v", usage)
	}
	if usage["cache_read_input_tokens"].(float64) != 64 {
		t.Fatalf("cache read not surfaced: %v", usage)
	}
}

// The stream is what Claude Code renders. Every text delta and tool argument
// chunk must arrive as an Anthropic event, and the stream must end cleanly.
func TestStreamTranslatorEmitsAnthropicEvents(t *testing.T) {
	upstream := strings.Join([]string{
		`event: response.created
data: {"type":"response.created","response":{"id":"resp_2","model":"gpt-6.3-astra","usage":{"input_tokens":42}}}`,
		`event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"Hel"}`,
		`event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"lo"}`,
		`event: response.output_text.done
data: {"type":"response.output_text.done","text":"Hello"}`,
		`event: response.output_item.added
data: {"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","call_id":"toolu_2","name":"Bash"}}`,
		`event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"cmd\":"}`,
		`event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"\"ls\"}"}`,
		`event: response.function_call_arguments.done
data: {"type":"response.function_call_arguments.done","item_id":"fc_1"}`,
		`event: response.completed
data: {"type":"response.completed","response":{"status":"completed","usage":{"output_tokens":9}}}`,
		``,
	}, "\n\n")

	var out, mirror bytes.Buffer
	tr := NewStreamTranslator(&out, &mirror, nil, "claude-sonnet-4-5")
	if err := tr.Run(strings.NewReader(upstream)); err != nil {
		t.Fatalf("run: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"event: message_start", `"role":"assistant"`,
		"event: content_block_start", `"type":"text"`,
		"event: content_block_delta", `"text":"Hel"`, `"text":"lo"`,
		`"type":"tool_use"`, `"id":"toolu_2"`, `"name":"Bash"`,
		`"type":"input_json_delta"`, `"partial_json":"{\"cmd\":"`,
		"event: message_delta", `"stop_reason":"tool_use"`,
		"event: message_stop",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("stream missing %q\n---\n%s", want, got)
		}
	}
	if !strings.Contains(mirror.String(), "response.output_text.delta") {
		t.Fatal("mirror must keep the upstream bytes for usage accounting")
	}
}

// A truncated upstream stream must still end with message_stop, or the client
// hangs waiting for a terminal event.
func TestStreamTranslatorFinishesTruncatedStreams(t *testing.T) {
	var out bytes.Buffer
	tr := NewStreamTranslator(&out, nil, nil, "m")
	if err := tr.Run(strings.NewReader("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r\"}}\n\n")); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(out.String(), "event: message_stop") {
		t.Fatalf("truncated stream not terminated:\n%s", out.String())
	}
}
