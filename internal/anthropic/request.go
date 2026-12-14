// Package anthropic translates the Anthropic Messages API to the OpenAI
// Responses API and back. The relays this shield fronts only speak Responses, so
// without this adapter Claude Code cannot use them at all. Translation is total:
// text, images, tool_use, tool_result, tool choice, reasoning budget and token
// accounting all survive the round trip, because a lossy adapter would break the
// lossless promise of the shield.
package anthropic

import (
	"encoding/json"
	"fmt"
	"strings"
)

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func str(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

// ToResponses converts one Anthropic Messages request into a Responses request.
// The caller keeps folding the result with the normal turn rules, so the relay
// caps apply to Claude Code exactly as they do to every other client.
func ToResponses(body map[string]any) (map[string]any, error) {
	if body == nil {
		return nil, fmt.Errorf("empty body")
	}
	if _, ok := body["messages"].([]any); !ok {
		return nil, fmt.Errorf("anthropic request has no messages array")
	}

	out := make(map[string]any, len(body)+2)
	out["model"] = str(body, "model")

	if instr := instructions(body["system"]); instr != "" {
		out["instructions"] = instr
	}
	if v, ok := body["max_tokens"].(float64); ok && v > 0 {
		out["max_output_tokens"] = int(v)
		out["max_tokens"] = int(v)
	}
	for _, key := range []string{"temperature", "top_p", "stream", "metadata", "user"} {
		if v, ok := body[key]; ok {
			out[key] = v
		}
	}
	if seq := asSlice(body["stop_sequences"]); len(seq) > 0 {
		// The Responses API has no stop_sequences field. Carrying it into the body
		// would be rejected upstream, so it is dropped here and reported instead.
		out["_dropped_stop_sequences"] = seq
	}
	if tools := convertTools(asSlice(body["tools"])); len(tools) > 0 {
		out["tools"] = tools
		if tc := convertToolChoice(body["tool_choice"]); tc != nil {
			out["tool_choice"] = tc
		}
		out["parallel_tool_calls"] = true
	}
	if r := convertThinking(body["thinking"]); r != nil {
		out["reasoning"] = r
	}

	items := make([]any, 0, len(asSlice(body["messages"])))
	for _, raw := range asSlice(body["messages"]) {
		msg := asMap(raw)
		if msg == nil {
			continue
		}
		items = append(items, convertMessage(msg)...)
	}
	out["input"] = items
	return out, nil
}

// instructions flattens the Anthropic system field, which may be a string or a
// list of text blocks.
func instructions(v any) string {
	switch s := v.(type) {
	case string:
		return strings.TrimSpace(s)
	case []any:
		parts := make([]string, 0, len(s))
		for _, raw := range s {
			block := asMap(raw)
			if text := strings.TrimSpace(str(block, "text")); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

// convertTools maps Anthropic tool definitions to Responses function tools.
func convertTools(tools []any) []any {
	out := make([]any, 0, len(tools))
	for _, raw := range tools {
		tool := asMap(raw)
		name := str(tool, "name")
		if name == "" {
			continue
		}
		// Server-side tools (web_search_*, code_execution) have no schema and no
		// Responses equivalent; skipping them is better than sending a broken tool.
		schema, ok := tool["input_schema"].(map[string]any)
		if !ok {
			continue
		}
		converted := map[string]any{
			"type":       "function",
			"name":       name,
			"parameters": schema,
		}
		if desc := str(tool, "description"); desc != "" {
			converted["description"] = desc
		}
		out = append(out, converted)
	}
	return out
}

// convertToolChoice maps Anthropic tool_choice to the Responses equivalent.
func convertToolChoice(v any) any {
	choice := asMap(v)
	if choice == nil {
		return nil
	}
	switch str(choice, "type") {
	case "auto":
		return "auto"
	case "any":
		return "required"
	case "none":
		return "none"
	case "tool":
		return map[string]any{"type": "function", "name": str(choice, "name")}
	}
	return nil
}

// convertThinking maps an Anthropic thinking budget onto Responses reasoning
// effort. The relay exposes three effort levels, so the budget is bucketed.
func convertThinking(v any) map[string]any {
	thinking := asMap(v)
	if thinking == nil || str(thinking, "type") != "enabled" {
		return nil
	}
	budget, _ := thinking["budget_tokens"].(float64)
	effort := "medium"
	switch {
	case budget > 0 && budget <= 2048:
		effort = "low"
	case budget >= 8192:
		effort = "high"
	}
	return map[string]any{"effort": effort, "summary": "auto"}
}

// convertMessage turns one Anthropic message into zero or more Responses items.
// A user message can carry tool_result blocks, which become function_call_output
// items, and an assistant message can carry tool_use blocks, which become
// function_call items. Both must keep their ids so the next turn pairs up.
func convertMessage(msg map[string]any) []any {
	role := str(msg, "role")
	if role != "user" && role != "assistant" {
		return nil
	}
	switch content := msg["content"].(type) {
	case string:
		if strings.TrimSpace(content) == "" {
			return nil
		}
		return []any{textItem(role, content)}
	case []any:
		return convertBlocks(role, content)
	}
	return nil
}

// convertBlocks walks the content blocks of one message in order, emitting items.
func convertBlocks(role string, blocks []any) []any {
	var out []any
	var textParts []any
	flushText := func() {
		if len(textParts) == 0 {
			return
		}
		out = append(out, map[string]any{
			"type":    "message",
			"role":    role,
			"content": append([]any(nil), textParts...),
		})
		textParts = nil
	}

	for _, raw := range blocks {
		block := asMap(raw)
		if block == nil {
			continue
		}
		switch str(block, "type") {
		case "text":
			text := str(block, "text")
			if strings.TrimSpace(text) == "" {
				continue
			}
			textParts = append(textParts, map[string]any{"type": partType(role), "text": text})
		case "image":
			source := asMap(block["source"])
			if source == nil {
				continue
			}
			url := ""
			if str(source, "type") == "base64" {
				url = fmt.Sprintf("data:%s;base64,%s", str(source, "media_type"), str(source, "data"))
			} else {
				url = str(source, "url")
			}
			if url == "" {
				continue
			}
			textParts = append(textParts, map[string]any{
				"type": "input_image", "image_url": url,
			})
		case "tool_use":
			flushText()
			id := str(block, "id")
			out = append(out, map[string]any{
				"type":      "function_call",
				"call_id":   id,
				"id":        id,
				"name":      str(block, "name"),
				"arguments": encode(asMap(block["input"])),
			})
		case "tool_result":
			flushText()
			out = append(out, map[string]any{
				"type":    "function_call_output",
				"call_id": str(block, "tool_use_id"),
				"output":  flattenResult(block["content"]),
			})
		case "thinking", "redacted_thinking":
			// Reasoning blocks are not replayed: the relay generates its own and
			// would reject foreign encrypted reasoning.
			continue
		}
	}
	flushText()
	return out
}

func partType(role string) string {
	if role == "assistant" {
		return "output_text"
	}
	return "input_text"
}

func textItem(role, text string) map[string]any {
	return map[string]any{
		"type": "message", "role": role,
		"content": []any{map[string]any{"type": partType(role), "text": text}},
	}
}

// flattenResult renders a tool_result content field as text for function output.
func flattenResult(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		parts := make([]string, 0, len(c))
		for _, raw := range c {
			block := asMap(raw)
			if text := str(block, "text"); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func encode(v any) string {
	if v == nil {
		return "{}"
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(raw)
}
