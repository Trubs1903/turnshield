package anthropic

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Message is the Anthropic Messages response shape.
type Message struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Model        string         `json:"model"`
	Content      []any          `json:"content"`
	StopReason   string         `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	Usage        map[string]int `json:"usage"`
}

// FromResponses converts a Responses API reply into an Anthropic message.
// A reply that carries function calls becomes stop_reason "tool_use", which is
// what makes Claude Code actually execute the tool.
func FromResponses(raw []byte, fallbackModel string) ([]byte, error) {
	var resp map[string]any
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode responses reply: %w", err)
	}
	msg := Message{
		ID:         str(resp, "id"),
		Type:       "message",
		Role:       "assistant",
		Model:      firstNonEmpty(str(resp, "model"), fallbackModel),
		Content:    []any{},
		StopReason: "end_turn",
		Usage:      map[string]int{},
	}
	if msg.ID == "" {
		msg.ID = "msg_turnshield"
	}

	toolUses := 0
	for _, rawItem := range asSlice(resp["output"]) {
		item := asMap(rawItem)
		switch str(item, "type") {
		case "message":
			if text := joinOutputText(item["content"]); text != "" {
				msg.Content = append(msg.Content, map[string]any{"type": "text", "text": text})
			}
		case "function_call":
			toolUses++
			id := firstNonEmpty(str(item, "call_id"), str(item, "id"))
			msg.Content = append(msg.Content, map[string]any{
				"type":  "tool_use",
				"id":    id,
				"name":  str(item, "name"),
				"input": decodeArguments(str(item, "arguments")),
			})
		}
	}
	if len(msg.Content) == 0 {
		// Anthropic clients expect at least one content block even for an empty
		// answer, otherwise the turn looks like a transport failure.
		msg.Content = append(msg.Content, map[string]any{"type": "text", "text": ""})
	}
	if toolUses > 0 {
		msg.StopReason = "tool_use"
	} else if str(resp, "status") == "incomplete" {
		msg.StopReason = "max_tokens"
	}

	if u := asMap(resp["usage"]); u != nil {
		msg.Usage["input_tokens"] = intOf(u["input_tokens"])
		msg.Usage["output_tokens"] = intOf(u["output_tokens"])
		if details := asMap(u["input_tokens_details"]); details != nil {
			if cached := intOf(details["cached_tokens"]); cached > 0 {
				msg.Usage["cache_read_input_tokens"] = cached
			}
		}
	}
	return json.Marshal(msg)
}

// joinOutputText concatenates the output_text parts of one assistant item.
func joinOutputText(v any) string {
	var b strings.Builder
	for _, rawPart := range asSlice(v) {
		part := asMap(rawPart)
		switch str(part, "type") {
		case "output_text", "text":
			b.WriteString(str(part, "text"))
		case "refusal":
			b.WriteString(str(part, "refusal"))
		}
	}
	return b.String()
}

func decodeArguments(args string) any {
	if strings.TrimSpace(args) == "" {
		return map[string]any{}
	}
	var out any
	if err := json.Unmarshal([]byte(args), &out); err != nil {
		// Keep the raw text rather than losing the call: a malformed argument blob
		// is still information the client may act on.
		return map[string]any{"_raw": args}
	}
	return out
}

func intOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
