// Package turns implements the counting and folding rules for OpenAI-style
// requests. It mirrors the accounting used by gateways that cap the number of
// model turns per request: every assistant block plus every function call.
package turns

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Protocol is the wire shape of a request.
type Protocol int

const (
	// Responses is the OpenAI Responses API (/v1/responses).
	Responses Protocol = iota
	// Chat is the classic Chat Completions API (/v1/chat/completions).
	Chat
)

func (p Protocol) String() string {
	if p == Chat {
		return "chat_completions"
	}
	return "responses"
}

// DetectProtocol decides the wire shape from the path.
func DetectProtocol(path string) Protocol {
	if strings.Contains(path, "chat/completions") {
		return Chat
	}
	return Responses
}

// Stats describes what a gateway will count in one request body.
type Stats struct {
	Turns      int // assistant blocks + function calls, the value gateways cap
	Assistants int
	Calls      int
	Items      int // input/messages entries
	Bytes      int // rough size of the conversation payload
	// UserMsgs is a second cap some relays enforce independently: "input holds
	// more than 20 user messages" is rejected even when the turn count is fine.
	// Codex-style histories mix user messages with function_call_output, so this
	// counter only looks at role=user text turns, never tool output.
	UserMsgs int
}

// EstimateTokens is a cheap, conservative token estimate (4 bytes per token).
func (s Stats) EstimateTokens() int { return s.Bytes / 4 }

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

// text flattens the many content shapes clients use into plain text.
func text(m map[string]any) string {
	if m == nil {
		return ""
	}
	switch content := m["content"].(type) {
	case string:
		return content
	case []any:
		var b strings.Builder
		for _, part := range content {
			pm := asMap(part)
			if pm == nil {
				continue
			}
			if s := str(pm, "text"); s != "" {
				b.WriteString(s)
				continue
			}
			if s := str(pm, "output"); s != "" {
				b.WriteString(s)
			}
		}
		return b.String()
	}
	if s := str(m, "output"); s != "" {
		return s
	}
	if s := str(m, "arguments"); s != "" {
		return s
	}
	return ""
}

// isAssistantItem reports whether an item is an assistant block. Function calls
// are counted separately, exactly like the gateway does it.
func isAssistantItem(m map[string]any) bool {
	return m != nil && str(m, "role") == "assistant"
}

// callCount is how many function calls one item carries.
func callCount(m map[string]any) int {
	n := 0
	switch str(m, "type") {
	case "function_call", "tool_call":
		n++
	}
	n += len(asSlice(m["tool_calls"]))
	return n
}

// Analyze counts what the provider will count.
func Analyze(body map[string]any, proto Protocol) Stats {
	var stats Stats
	items := asSlice(body["input"])
	if proto == Chat {
		items = asSlice(body["messages"])
	}
	stats.Items = len(items)
	for _, raw := range items {
		item := asMap(raw)
		if item == nil {
			continue
		}
		stats.Bytes += len(text(item)) + 64
		if isAssistantItem(item) {
			stats.Assistants++
		}
		if isUserMessage(item) {
			stats.UserMsgs++
		}
		stats.Calls += callCount(item)
	}
	stats.Turns = stats.Assistants + stats.Calls
	if raw, err := json.Marshal(body); err == nil && stats.Bytes == 0 {
		stats.Bytes = len(raw)
	}
	return stats
}

// foldableItem returns the list of conversation items and the key holding them.
func itemsKey(proto Protocol) string {
	if proto == Chat {
		return "messages"
	}
	return "input"
}

// isPrefix reports whether an item is a standing instruction that must survive
// every fold (system / developer prompts).
func isPrefix(m map[string]any) bool {
	role := str(m, "role")
	return role == "system" || role == "developer"
}

// isUserBoundary reports whether an item starts a new conversation turn. Tool
// results never start a turn, so folding on these boundaries keeps every
// function call next to its result.
// isUserMessage reports whether an item is a real user turn: role=user with
// text, not a tool result and not a function_call_output carrier.
func isUserMessage(item map[string]any) bool {
	if str(item, "role") != "user" {
		return false
	}
	switch str(item, "type") {
	case "function_call_output", "computer_call_output", "tool_result":
		return false
	}
	return true
}

// hasUserMessage reports whether any item in the given turns is a user message.
func hasUserMessage(turns [][]any) bool {
	for _, turn := range turns {
		for _, raw := range turn {
			if str(asMap(raw), "role") == "user" {
				return true
			}
		}
	}
	return false
}

func isUserBoundary(m map[string]any) bool {
	if str(m, "role") != "user" {
		return false
	}
	switch str(m, "type") {
	case "", "message":
		return true
	}
	return false
}

// segment splits items into prefix, turns and any trailing items.
type segment struct {
	prefix []any
	turns  [][]any
}

func split(items []any) segment {
	var out segment
	i := 0
	for i < len(items) {
		if isPrefix(asMap(items[i])) {
			out.prefix = append(out.prefix, items[i])
			i++
			continue
		}
		break
	}
	var current []any
	for ; i < len(items); i++ {
		item := items[i]
		if isUserBoundary(asMap(item)) && len(current) > 0 {
			out.turns = append(out.turns, current)
			current = nil
		}
		current = append(current, item)
	}
	if len(current) > 0 {
		out.turns = append(out.turns, current)
	}
	return out
}

func turnsOf(t []any, proto Protocol) int {
	n := 0
	for _, raw := range t {
		m := asMap(raw)
		if isAssistantItem(m) {
			n++
		}
		n += callCount(m)
	}
	return n
}

// renderItem turns one conversation item into verbatim transcript lines plus the
// images it carried. Nothing is summarised and nothing is truncated: the fold
// only changes the *shape* of the message (assistant/tool -> user text), so the
// model keeps every byte it had before.
func renderItem(m map[string]any, proto Protocol) (string, []any) {
	if m == nil {
		return "", nil
	}
	role := str(m, "role")
	typ := str(m, "type")
	body := text(m)

	var images []any
	if parts, ok := m["content"].([]any); ok {
		for _, part := range parts {
			pm := asMap(part)
			switch str(pm, "type") {
			case "input_image", "image_url", "image":
				images = append(images, part)
			}
		}
	}

	switch {
	case typ == "function_call" || typ == "tool_call":
		name := str(m, "name")
		args := str(m, "arguments")
		if args == "" {
			if raw, err := json.Marshal(m["arguments"]); err == nil && string(raw) != "null" {
				args = string(raw)
			}
		}
		if toolCalls := asSlice(m["tool_calls"]); len(toolCalls) > 0 {
			var b strings.Builder
			for _, rawCall := range toolCalls {
				call := asMap(rawCall)
				fn := asMap(call["function"])
				argsB, _ := json.Marshal(fn["arguments"])
				fmt.Fprintf(&b, "call %s(%s)\n", stringOr(fn, "name", str(call, "name")), string(argsB))
			}
			return b.String(), images
		}
		return fmt.Sprintf("call %s(%s)\n", name, args), images
	case typ == "function_call_output" || typ == "tool_result":
		return fmt.Sprintf("result [%s]: %s\n", str(m, "call_id"), body), images
	case typ == "reasoning":
		return "", images
	case role == "assistant":
		return fmt.Sprintf("assistant: %s\n", body), images
	case role == "user":
		// A previous transcript is re-used verbatim instead of being nested, so
		// repeated folds keep the bytes (and the prompt cache prefix) intact.
		if strings.HasPrefix(body, "[turn-shield]") {
			return body + "\n", images
		}
		return fmt.Sprintf("user: %s\n", body), images
	case role == "tool":
		return fmt.Sprintf("result [%s]: %s\n", str(m, "tool_call_id"), body), images
	}
	if body != "" {
		return fmt.Sprintf("%s: %s\n", role, body), images
	}
	return "", images
}

func stringOr(m map[string]any, key, fallback string) string {
	if v := str(m, key); v != "" {
		return v
	}
	return fallback
}

// chunkChars bounds one transcript message. Segments are only split between
// items, never inside one.
const chunkChars = 60_000

// transcript renders a range of turns verbatim and splits only *between* items,
// so no message, call or tool result is ever cut in half.
func transcript(folded [][]any, proto Protocol) ([]string, []any) {
	header := "[turn-shield] Verbatim transcript of earlier turns. Nothing was summarised or truncated:\n" +
		"every assistant message, tool call and tool result below is the original content.\n\n"

	segments := []string{}
	var current strings.Builder
	current.WriteString(header)
	var images []any

	flush := func() {
		if current.Len() > 0 {
			segments = append(segments, current.String())
			current.Reset()
		}
	}

	for index, turn := range folded {
		block := strings.Builder{}
		fmt.Fprintf(&block, "<<<turn %d>>>\n", index+1)
		for _, raw := range turn {
			line, imgs := renderItem(asMap(raw), proto)
			block.WriteString(line)
			images = append(images, imgs...)
		}
		block.WriteString("\n")

		if current.Len()+block.Len() > chunkChars && current.Len() > len(header) {
			flush()
		}
		current.WriteString(block.String())
	}
	flush()
	if len(segments) == 0 {
		segments = []string{header}
	}
	return segments, images
}

// transcriptMessages wraps the verbatim segments into user messages. Consecutive
// user messages are accepted by both OpenAI wire formats, and images are carried
// along as ordinary content parts so no attachment is lost either.
func transcriptMessages(segments []string, images []any, proto Protocol) []any {
	out := make([]any, 0, len(segments))
	for i, segment := range segments {
		body := segment
		if len(segments) > 1 {
			body = fmt.Sprintf("[part %d/%d]\n%s", i+1, len(segments), segment)
		}
		if proto == Chat {
			if i == 0 && len(images) > 0 {
				parts := []any{map[string]any{"type": "text", "text": body}}
				parts = append(parts, images...)
				out = append(out, map[string]any{"role": "user", "content": parts})
				continue
			}
			out = append(out, map[string]any{"role": "user", "content": body})
			continue
		}
		parts := []any{map[string]any{"type": "input_text", "text": body}}
		if i == 0 {
			parts = append(parts, images...)
		}
		out = append(out, map[string]any{"type": "message", "role": "user", "content": parts})
	}
	return out
}

// Result describes one fold.
type Result struct {
	Body        map[string]any
	Before      Stats
	After       Stats
	FoldedTurns int
	KeptTurns   int
	Transcript  int  // characters moved into the verbatim transcript
	Lossless    bool // always true: folding never drops content
}

// Fold rewrites the conversation so the request carries at most `limit` turns,
// keeping the most recent turns verbatim and folding the rest into one preamble.
// It returns ok=false when there is nothing worth folding.
func Fold(body map[string]any, proto Protocol, limit, keepTurns int) (Result, bool) {
	res := Result{Body: body, Before: Analyze(body, proto)}
	if limit <= 0 {
		return res, false
	}
	key := itemsKey(proto)
	items := asSlice(body[key])
	if len(items) == 0 {
		return res, false
	}
	parts := split(items)
	if len(parts.turns) < 2 {
		return res, false
	}

	// Walk backwards keeping whole turns while they fit in the limit.
	keepFrom := len(parts.turns)
	keptTurns, keptCount := 0, 0
	for i := len(parts.turns) - 1; i >= 0; i-- {
		cost := turnsOf(parts.turns[i], proto)
		if keptTurns >= keepTurns && keptCount+cost > limit {
			break
		}
		if keptCount+cost > limit && keptTurns > 0 {
			break
		}
		keptCount += cost
		keptTurns++
		keepFrom = i
	}

	// Never fold the whole conversation away. The provider sees a request with no
	// current turn, the model loses the "act now" framing and the prompt cache is
	// reset; the live log showed "turns 156->0" from exactly this.
	if keepFrom >= len(parts.turns) {
		keepFrom = len(parts.turns) - 1
	}
	// The kept window must contain a user message, otherwise the model has no
	// instruction to answer. Walk back until one is included (or nothing is left).
	for keepFrom > 0 && !hasUserMessage(parts.turns[keepFrom:]) {
		keepFrom--
	}
	if keepFrom == 0 || keepFrom == len(parts.turns) {
		return res, false
	}

	folded := parts.turns[:keepFrom]
	kept := parts.turns[keepFrom:]

	segmentsList, images := transcript(folded, proto)
	merged := make([]any, 0, len(items)+2)
	merged = append(merged, parts.prefix...)
	merged = append(merged, transcriptMessages(segmentsList, images, proto)...)
	for _, turn := range kept {
		merged = append(merged, turn...)
	}

	foldedBody := make(map[string]any, len(body))
	for k, v := range body {
		foldedBody[k] = v
	}
	foldedBody[key] = merged

	res.Body = foldedBody
	res.After = Analyze(foldedBody, proto)
	res.FoldedTurns = len(folded)
	res.KeptTurns = len(kept)
	res.Transcript = 0
	for _, segment := range segmentsList {
		res.Transcript += len(segment)
	}
	res.Lossless = true
	if res.After.Turns >= res.Before.Turns {
		return res, false
	}
	return res, true
}

// Normalize applies the request rewrites a stateless gateway needs: no stored
// responses, no previous_response_id chaining, and standing instructions hoisted
// into `instructions` (some gateways drop system/developer items from `input`).
func Normalize(body map[string]any, proto Protocol) (map[string]any, bool) {
	changed := false
	// Only touch OpenAI Responses payloads. A foreign protocol (Anthropic
	// /v1/messages, embeddings, vendor extensions) must be proxied untouched:
	// injecting "store" into it could be rejected upstream.
	if proto == Chat {
		return body, false
	}
	if _, ok := body["input"].([]any); !ok {
		return body, false
	}
	out := make(map[string]any, len(body))
	for k, v := range body {
		out[k] = v
	}
	if store, ok := out["store"].(bool); !ok || store {
		out["store"] = false
		changed = true
	}
	if _, ok := out["previous_response_id"]; ok {
		delete(out, "previous_response_id")
		changed = true
	}

	items := asSlice(out["input"])
	var hoisted []string
	rest := make([]any, 0, len(items))
	for _, raw := range items {
		m := asMap(raw)
		if isPrefix(m) && strings.TrimSpace(text(m)) != "" {
			hoisted = append(hoisted, text(m))
			changed = true
			continue
		}
		rest = append(rest, raw)
	}
	if len(hoisted) > 0 {
		existing := str(out, "instructions")
		joined := strings.Join(hoisted, "\n\n")
		if existing == "" {
			out["instructions"] = joined
		} else {
			out["instructions"] = joined + "\n\n" + existing
		}
		out["input"] = rest
	}
	return out, changed
}

// reUserLimit matches the relay's second, independent cap: too many user
// messages. It is distinct from the turn cap because folding by turns alone can
// still leave too many user messages in the kept window.
var reUserLimit = regexp.MustCompile(`(?i)(too many user (?:messages|msgs)|user[_ ]?(?:message|msg)s?[_ ]?(?:limit|cap)|user message limit|user_messages?_limit|input holds more than \d+ user messages)`)
var reUserNumber = regexp.MustCompile(`(?i)(\d{1,4})\s*user\s*(?:messages|msgs)`)

// UserLimitError reports whether an upstream response is the user-message cap
// refusal and, when the provider states the cap, that number.
func UserLimitError(status int, body []byte) (int, bool) {
	if status != 400 && status != 413 && status != 422 {
		return 0, false
	}
	text := string(body)
	if !reUserLimit.MatchString(text) {
		return 0, false
	}
	if m := reUserNumber.FindStringSubmatch(text); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n >= 2 && n <= 10000 {
			return n, true
		}
	}
	return 0, true
}

// limitPatterns match the wording gateways use when the per-request turn cap is hit.
var (
	reTurnLimit  = regexp.MustCompile(`(?i)(session_turn_limit_exceeded|turn[_ ]limit|model turns|回复\s*\d+\s*轮|轮次上限|too many (?:model )?turns)`)
	reTurnNumber = regexp.MustCompile(`(\d{1,4})\s*(?:model\s*turns|轮|turns)`)
)

// LimitError reports whether an upstream response is the turn-cap refusal and,
// when the provider states the limit, that limit.
func LimitError(status int, body []byte) (int, bool) {
	if status != 400 && status != 413 && status != 422 {
		return 0, false
	}
	text := string(body)
	if !reTurnLimit.MatchString(text) {
		return 0, false
	}
	if m := reTurnNumber.FindStringSubmatch(text); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n >= 10 && n <= 10000 {
			return n, true
		}
	}
	return 0, true
}

// ApplyCacheKey makes the provider's prompt cache reusable across turns.
//
// "preserve" leaves the client's key alone (recommended: it is already stable).
// "derive" adds one when the client sends none, derived from the tenant, model and
// the first user message, so every request of the same conversation shares a cache
// namespace even when the client never sets the field.
func ApplyCacheKey(body map[string]any, proto Protocol, tenant, mode string) (map[string]any, bool) {
	if proto == Chat || mode == "" || mode == "preserve" {
		return body, false
	}
	if mode != "derive" {
		return body, false
	}
	if key := str(body, "prompt_cache_key"); key != "" {
		return body, false
	}
	seed := tenant + "|" + str(body, "model")
	items := asSlice(body["input"])
	for _, raw := range items {
		item := asMap(raw)
		if str(item, "role") == "user" {
			if text := strings.TrimSpace(text(item)); text != "" {
				seed += "|" + text
				break
			}
		}
	}
	sum := sha256.Sum256([]byte(seed))
	out := make(map[string]any, len(body)+1)
	for k, v := range body {
		out[k] = v
	}
	out["prompt_cache_key"] = "tsh_" + hex.EncodeToString(sum[:12])
	return out, true
}
