package anthropic

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
)

// StreamTranslator rewrites a Responses SSE stream into the Anthropic Messages
// event stream that Claude Code expects. Streaming matters here: a coding agent
// shows tokens as they arrive, and a non-streamed reply makes a 60 second turn
// look like a hang.
type StreamTranslator struct {
	out    io.Writer
	mirror io.Writer // receives the untouched upstream bytes, for usage accounting
	flush  func()
	model  string

	started    bool
	completed  bool
	msgID      string
	nextIndex  int
	openText   int            // index of the open text block, -1 when closed
	fnBlocks   map[string]int // upstream item id -> anthropic content index
	openBlocks map[int]bool   // blocks still waiting for content_block_stop
	toolUsed   bool
}

// NewStreamTranslator prepares an adapter. flush may be nil.
func NewStreamTranslator(out, mirror io.Writer, flush func(), model string) *StreamTranslator {
	return &StreamTranslator{
		out: out, mirror: mirror, flush: flush, model: model,
		openText: -1, fnBlocks: map[string]int{}, openBlocks: map[int]bool{},
	}
}

// Run consumes the upstream stream and writes Anthropic events until the stream
// ends. A truncated stream still ends with message_stop so the client finishes
// the turn instead of retrying forever.
func (t *StreamTranslator) Run(r io.Reader) error {
	reader := bufio.NewReaderSize(r, 32*1024)
	var event string
	var data strings.Builder

	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			if t.mirror != nil {
				_, _ = io.WriteString(t.mirror, line)
			}
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(trimmed, "event:"):
				event = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			case strings.HasPrefix(trimmed, "data:"):
				data.WriteString(strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")))
			case trimmed == "":
				if data.Len() > 0 {
					t.handle(event, []byte(data.String()))
					data.Reset()
					event = ""
				}
			}
		}
		if err != nil {
			if data.Len() > 0 {
				t.handle(event, []byte(data.String()))
			}
			if err == io.EOF {
				break
			}
			return err
		}
	}
	t.finish()
	return nil
}

func (t *StreamTranslator) handle(event string, data []byte) {
	if string(data) == "[DONE]" {
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return
	}
	if event == "" {
		event = str(payload, "type")
	}

	switch event {
	case "response.created":
		resp := asMap(payload["response"])
		t.msgID = firstNonEmpty(str(resp, "id"), t.msgID, "msg_turnshield")
		t.model = firstNonEmpty(str(resp, "model"), t.model)
		inputTokens := 0
		if u := asMap(resp["usage"]); u != nil {
			inputTokens = intOf(u["input_tokens"])
		}
		t.start(inputTokens)

	case "response.output_item.added":
		item := asMap(payload["item"])
		switch str(item, "type") {
		case "function_call":
			t.closeText()
			id := firstNonEmpty(str(item, "call_id"), str(item, "id"))
			index := t.nextIndex
			t.nextIndex++
			t.fnBlocks[firstNonEmpty(str(item, "id"), id)] = index
			t.toolUsed = true
			t.openBlocks[index] = true
			t.emit("content_block_start", map[string]any{
				"type": "content_block_start", "index": index,
				"content_block": map[string]any{
					"type": "tool_use", "id": id,
					"name": str(item, "name"), "input": map[string]any{},
				},
			})
		}

	case "response.function_call_arguments.delta":
		index, ok := t.fnBlocks[str(payload, "item_id")]
		if !ok {
			index, ok = t.lastFnIndex()
		}
		if ok {
			t.emit("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": index,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": str(payload, "delta")},
			})
		}

	case "response.function_call_arguments.done":
		if index, ok := t.fnBlocks[str(payload, "item_id")]; ok {
			t.emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
			delete(t.openBlocks, index)
			delete(t.fnBlocks, str(payload, "item_id"))
		}
		t.toolUsed = true

	case "response.output_text.delta":
		t.openTextBlock()
		t.emit("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": t.openText,
			"delta": map[string]any{"type": "text_delta", "text": str(payload, "delta")},
		})

	case "response.output_text.done":
		t.closeText()

	case "response.output_item.done":
		item := asMap(payload["item"])
		switch str(item, "type") {
		case "message":
			t.closeText()
		case "function_call":
			if index, ok := t.fnBlocks[firstNonEmpty(str(item, "id"), str(item, "call_id"))]; ok {
				t.emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
				delete(t.openBlocks, index)
				delete(t.fnBlocks, firstNonEmpty(str(item, "id"), str(item, "call_id")))
			}
			t.toolUsed = true
		}

	case "response.completed":
		resp := asMap(payload["response"])
		outputTokens := 0
		if u := asMap(resp["usage"]); u != nil {
			outputTokens = intOf(u["output_tokens"])
		}
		t.complete(outputTokens, str(resp, "status"))

	case "error", "response.failed":
		t.emitError(payload)
		t.finish()
	}
}

func (t *StreamTranslator) start(inputTokens int) {
	if t.started {
		return
	}
	t.started = true
	t.emit("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": t.msgID, "type": "message", "role": "assistant", "model": t.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": inputTokens, "output_tokens": 0},
		},
	})
}

func (t *StreamTranslator) openTextBlock() {
	if t.openText >= 0 {
		return
	}
	t.start(0)
	t.openText = t.nextIndex
	t.nextIndex++
	t.openBlocks[t.openText] = true
	t.emit("content_block_start", map[string]any{
		"type": "content_block_start", "index": t.openText,
		"content_block": map[string]any{"type": "text", "text": ""},
	})
}

func (t *StreamTranslator) closeText() {
	if t.openText < 0 {
		return
	}
	t.emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": t.openText})
	delete(t.openBlocks, t.openText)
	t.openText = -1
}

func (t *StreamTranslator) lastFnIndex() (int, bool) {
	best, found := -1, false
	for _, index := range t.fnBlocks {
		if !found || index > best {
			best, found = index, true
		}
	}
	return best, found
}

// complete closes every open block in order and ends the message exactly once.
// The upstream may finish while a function_call block is still open (it is not
// required to send arguments.done), so the terminal sequence is owned here.
func (t *StreamTranslator) complete(outputTokens int, status string) {
	if t.completed {
		return
	}
	t.completed = true
	t.start(0)
	t.closeText()
	for index := range t.openBlocks {
		t.emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
	}
	t.openBlocks = map[int]bool{}
	t.fnBlocks = map[string]int{}
	reason := "end_turn"
	if t.toolUsed {
		reason = "tool_use"
	} else if status == "incomplete" {
		reason = "max_tokens"
	}
	t.emit("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": reason, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": outputTokens},
	})
	t.emit("message_stop", map[string]any{"type": "message_stop"})
}

func (t *StreamTranslator) emitError(payload map[string]any) {
	message := str(payload, "message")
	if message == "" {
		if errObj := asMap(payload["error"]); errObj != nil {
			message = firstNonEmpty(str(errObj, "message"), str(errObj, "type"))
		}
		if resp := asMap(payload["response"]); resp != nil {
			if errObj := asMap(resp["error"]); errObj != nil {
				message = firstNonEmpty(str(errObj, "message"), message)
			}
		}
	}
	if message == "" {
		message = "upstream error"
	}
	t.emit("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "api_error", "message": message},
	})
}

// finish guarantees a well-formed ending even when the upstream stream was cut.
func (t *StreamTranslator) finish() {
	t.complete(0, "completed")
}

func (t *StreamTranslator) emit(event string, payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = io.WriteString(t.out, "event: "+event+"\ndata: ")
	_, _ = t.out.Write(raw)
	_, _ = io.WriteString(t.out, "\n\n")
	if t.flush != nil {
		t.flush()
	}
}
