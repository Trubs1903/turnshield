package server

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// maxSSELineBytes bounds the watcher's per-stream memory. A real terminal
// failure event is small; a line larger than this is not one and is skipped.
const maxSSELineBytes = 1 << 20

// streamFailure describes a terminal failure event sent inside an otherwise
// HTTP 200 SSE response. XingChi (and other relays) answer this way when the
// provider fails after the stream has opened, so the HTTP status alone hides
// the error from logs and metrics.
type streamFailure struct {
	Event     string
	Class     string
	Code      string
	ErrorType string
	Message   string
}

func (f streamFailure) summary() string {
	parts := make([]string, 0, 4)
	for _, p := range []string{f.Event, f.Class, f.Code, f.Message} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, ":")
}

// sseFailureWatcher observes an SSE byte stream incrementally. It never alters
// the bytes; it only reports terminal error events to onFailure. The method
// set is not safe for concurrent use; one reader goroutine owns one watcher.
type sseFailureWatcher struct {
	onFailure func(streamFailure)

	line            []byte
	skipLine        bool
	eventName       string
	pendingData     []byte
	pendingTooLarge bool
	finished        bool
}

func newSSEFailureWatcher(onFailure func(streamFailure)) *sseFailureWatcher {
	return &sseFailureWatcher{onFailure: onFailure}
}

func (w *sseFailureWatcher) emit(f streamFailure) {
	if w.onFailure != nil {
		w.onFailure(f)
	}
}

// Write feeds a chunk of the SSE byte stream. Lines can split across any
// number of chunks, and CRLF line endings are accepted.
func (w *sseFailureWatcher) Write(p []byte) {
	if w.finished {
		return
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.appendLine(p)
			return
		}
		w.appendLine(p[:i])
		w.endLine()
		p = p[i+1:]
	}
}

func (w *sseFailureWatcher) appendLine(chunk []byte) {
	if w.skipLine {
		return
	}
	if len(w.line)+len(chunk) > maxSSELineBytes {
		w.line = w.line[:0]
		w.skipLine = true
		return
	}
	w.line = append(w.line, chunk...)
}

func (w *sseFailureWatcher) endLine() {
	line := w.line
	w.line = w.line[:0]
	if w.skipLine {
		w.skipLine = false
		return
	}
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) == 0 {
		w.flushPending()
		return
	}
	if line[0] == ':' {
		return // SSE comment / heartbeat
	}
	field, value, ok := splitSSEField(line)
	if !ok {
		return
	}
	switch field {
	case "event":
		w.eventName = strings.TrimSpace(string(value))
	case "data":
		value = bytes.TrimSpace(value)
		if len(value) == 0 {
			return
		}
		if bytes.Equal(value, []byte("[DONE]")) {
			w.pendingData = w.pendingData[:0]
			w.pendingTooLarge = false
			return
		}
		// Fast path: the usual one-line JSON event.
		if f, isFailure := parseStreamFailure(value, w.eventName); isFailure {
			w.emit(f)
			w.pendingData = w.pendingData[:0]
			w.pendingTooLarge = false
			return
		}
		// A complete, valid non-failure event must not leave stale fragments.
		if json.Valid(value) {
			w.pendingData = w.pendingData[:0]
			w.pendingTooLarge = false
			return
		}
		// A JSON object split over several data: lines is valid SSE. Keep the
		// pieces and try again when the event's blank line arrives.
		if w.pendingTooLarge {
			return
		}
		if len(w.pendingData)+len(value)+1 > maxSSELineBytes {
			w.pendingData = w.pendingData[:0]
			w.pendingTooLarge = true
			return
		}
		if len(w.pendingData) > 0 {
			w.pendingData = append(w.pendingData, '\n')
		}
		w.pendingData = append(w.pendingData, value...)
	}
}

func (w *sseFailureWatcher) flushPending() {
	defer func() {
		w.eventName = ""
		w.pendingTooLarge = false
	}()
	if w.pendingTooLarge {
		w.pendingData = w.pendingData[:0]
		return
	}
	if len(w.pendingData) == 0 {
		return
	}
	if f, isFailure := parseStreamFailure(w.pendingData, w.eventName); isFailure {
		w.emit(f)
	}
	w.pendingData = w.pendingData[:0]
}

// Finish flushes a trailing line and an event that ended without a blank line.
// It is idempotent and must be called by the same goroutine that calls Write.
func (w *sseFailureWatcher) Finish() {
	if w.finished {
		return
	}
	w.finished = true
	if len(w.line) > 0 && !w.skipLine {
		w.endLine()
	}
	w.line = w.line[:0]
	w.skipLine = false
	if len(w.pendingData) > 0 && !w.pendingTooLarge {
		if f, isFailure := parseStreamFailure(w.pendingData, w.eventName); isFailure {
			w.emit(f)
		}
	}
	w.pendingData = w.pendingData[:0]
	w.pendingTooLarge = false
}

func splitSSEField(line []byte) (string, []byte, bool) {
	i := bytes.IndexByte(line, ':')
	if i <= 0 {
		return "", nil, false
	}
	field := string(line[:i])
	value := line[i+1:]
	if len(value) > 0 && value[0] == ' ' {
		value = value[1:]
	}
	return field, value, true
}

// parseStreamFailure recognizes only real terminal failure events. A text
// delta that happens to contain the words response.failed is not one: its
// top-level type is response.output_text.delta, so it is ignored.
func parseStreamFailure(raw []byte, eventName string) (streamFailure, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return streamFailure{}, false
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return streamFailure{}, false
	}
	event, _ := doc["type"].(string)
	if event == "" {
		event = eventName
	}
	if event != "response.failed" && event != "error" {
		return streamFailure{}, false
	}

	code, errType, message := extractStreamError(doc["error"])
	if response, ok := doc["response"].(map[string]any); ok {
		c, t, m := extractStreamError(response["error"])
		if code == "" {
			code = c
		}
		if errType == "" {
			errType = t
		}
		if message == "" {
			message = m
		}
		if message == "" && strings.EqualFold(stringField(response, "status"), "failed") {
			message = "upstream response failed"
		}
	}
	if code == "" {
		code = stringField(doc, "code")
	}
	if message == "" {
		message = stringField(doc, "message")
	}
	if message == "" && code == "" && errType == "" {
		message = "upstream stream reported " + event + " without error details"
	}

	class := classifyUpstreamError(0, raw)
	if class == "other" && strings.EqualFold(event, "response.failed") {
		class = "relay_fault"
	}

	return streamFailure{
		Event:     event,
		Class:     class,
		Code:      cleanStreamLogText(code, 128),
		ErrorType: cleanStreamLogText(errType, 128),
		Message:   cleanStreamLogText(message, 512),
	}, true
}

func extractStreamError(v any) (code, errType, message string) {
	switch e := v.(type) {
	case map[string]any:
		return stringField(e, "code"), stringField(e, "type"), stringField(e, "message")
	case string:
		return "", "", e
	default:
		return "", "", ""
	}
}

func stringField(m map[string]any, key string) string {
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

// cleanStreamLogText keeps a single bounded log-safe line: control characters
// are collapsed or dropped so an upstream error cannot forge extra log lines.
func cleanStreamLogText(s string, max int) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= max {
			break
		}
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			// drop other control characters
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// streamFailureReadCloser observes a response body without changing it.
// Close only closes the wrapped body: concurrent cancellation can call Close
// from another goroutine (the idle watchdog), while Finish stays on the
// reader's goroutine.
type streamFailureReadCloser struct {
	r io.Reader
	c io.Closer
	w *sseFailureWatcher
}

func (f *streamFailureReadCloser) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if n > 0 {
		f.w.Write(p[:n])
	}
	if err != nil {
		f.w.Finish()
	}
	return n, err
}

func (f *streamFailureReadCloser) Close() error {
	if f.c != nil {
		return f.c.Close()
	}
	return nil
}
