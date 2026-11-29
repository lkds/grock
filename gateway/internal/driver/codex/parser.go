package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"unicode/utf8"

	"grock/gateway/internal/driver"
)

const (
	maxToolOutputBytes = 32 << 10
	toolOutputHead     = 24 << 10
	toolOutputTail     = 4 << 10
)

// truncateToolOutput keeps the first 24 KiB and last 4 KiB of oversized tool
// output with a byte-count marker, matching the agy driver's cap.
func truncateToolOutput(s string) string {
	if len(s) <= maxToolOutputBytes {
		return s
	}
	head := s[:toolOutputHead]
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	tail := s[len(s)-toolOutputTail:]
	for len(tail) > 0 && !utf8.ValidString(tail) {
		tail = tail[1:]
	}
	return head + fmt.Sprintf("\n... [内容已截断，原长 %d 字节] ...\n", len(s)) + tail
}

// jsonlParser translates Codex `--json` events into UnifiedEvents.
type jsonlParser struct {
	emit      func(driver.UnifiedEvent)
	log       *log.Logger
	text      map[string]string // item id -> last emitted cumulative text
	toolState map[string]string
	// onThreadBound is invoked as soon as a thread.started event reveals the
	// native thread id, so the driver can register the live session before
	// the child process exits. previousID is the deferred id, used to migrate
	// persisted per-session config.
	onThreadBound func(threadID, previousID string)
	// turnDone is a staged terminal event. The driver emits it only after
	// cmd.Wait() has returned and sessionState.endTurn() has cleared the
	// in-flight flag, so clients that react to turn_done can immediately
	// start the next turn without racing ErrPromptInProgress.
	turnDone *driver.UnifiedEvent
	done     bool
}

type codexEnvelope struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id,omitempty"`
	Item     json.RawMessage `json:"item,omitempty"`
	Usage    json.RawMessage `json:"usage,omitempty"`
	Message  string          `json:"message,omitempty"`
	Error    json.RawMessage `json:"error,omitempty"`
}

type codexItem struct {
	ID               string          `json:"id"`
	Type             string          `json:"type"`
	Text             string          `json:"text"`
	Command          string          `json:"command"`
	AggregatedOutput string          `json:"aggregated_output"`
	ExitCode         *int            `json:"exit_code"`
	Status           string          `json:"status"`
	Changes          json.RawMessage `json:"changes,omitempty"`
	Server           string          `json:"server,omitempty"`
	Tool             string          `json:"tool,omitempty"`
	Arguments        json.RawMessage `json:"arguments,omitempty"`
	Result           json.RawMessage `json:"result,omitempty"`
	Query            string          `json:"query,omitempty"`
	Path             string          `json:"path,omitempty"`
}

func newJSONLParser(emit func(driver.UnifiedEvent), logger *log.Logger) *jsonlParser {
	return &jsonlParser{emit: emit, log: logger, text: make(map[string]string), toolState: make(map[string]string)}
}

func (p *jsonlParser) handle(line []byte, s *sessionState) error {
	var env codexEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		p.log.Printf("codex: skip malformed JSONL line: %v", err)
		return nil
	}
	switch env.Type {
	case "thread.started":
		if env.ThreadID == "" {
			return nil
		}
		previous := s.bindThread(env.ThreadID)
		if p.onThreadBound != nil {
			// Register the live session under its real thread id right now;
			// commands such as Cancel must find it while the process runs.
			p.onThreadBound(env.ThreadID, previous)
		}
		p.emit(driver.Event(driver.KindNativeSessionBound, map[string]string{
			"nativeSessionId": env.ThreadID,
			"previousId":      previous,
		}))
	case "turn.started":
		// no-op
	case "item.started", "item.updated", "item.completed":
		p.handleItem(env.Type, env.Item)
	case "turn.completed":
		if len(env.Usage) > 0 {
			p.emit(driver.UnifiedEvent{Kind: driver.KindUsage, Payload: append(json.RawMessage(nil), env.Usage...)})
		}
		payload := map[string]any{"stopReason": "end_turn"}
		if len(env.Usage) > 0 {
			payload["usage"] = json.RawMessage(env.Usage)
		}
		// Do not emit turn_done here: the child may still be running and
		// sessionState.active is still true. Stage it for the driver to emit
		// after cmd.Wait() and endTurn().
		p.stageTurnDone(payload)
	case "turn.failed":
		p.emitError(errors.New(p.errorMessage(env)))
	case "error":
		p.emitError(errors.New(p.errorMessage(env)))
	default:
		// Unknown event types are forward-compatible no-ops.
	}
	return nil
}

func (p *jsonlParser) errorMessage(env codexEnvelope) string {
	if env.Message != "" {
		return env.Message
	}
	if len(env.Error) > 0 {
		var s string
		if json.Unmarshal(env.Error, &s) == nil && s != "" {
			return s
		}
		var obj struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(env.Error, &obj) == nil && obj.Message != "" {
			return obj.Message
		}
		return strings.TrimSpace(string(env.Error))
	}
	if env.Type == "turn.failed" {
		return "codex turn failed"
	}
	return "codex error"
}

// stageTurnDone records the terminal turn_done event without emitting it.
// takeTurnDone hands it back once the driver has released the in-flight flag.
func (p *jsonlParser) stageTurnDone(payload any) {
	ev := driver.Event(driver.KindTurnDone, payload)
	p.turnDone = &ev
	p.done = true
}

func (p *jsonlParser) takeTurnDone() (driver.UnifiedEvent, bool) {
	if p.turnDone == nil {
		return driver.UnifiedEvent{}, false
	}
	ev := *p.turnDone
	p.turnDone = nil
	return ev, true
}

func (p *jsonlParser) emitError(err error) {
	msg := "codex error"
	if err != nil {
		msg = err.Error()
	}
	p.emit(driver.Event(driver.KindError, map[string]string{"message": msg}))
	// Stage the terminal event for the same reason as turn.completed: the
	// session must be idle before the gateway tells clients the turn is done.
	p.stageTurnDone(map[string]any{"stopReason": "error", "error": msg})
}

func (p *jsonlParser) handleItem(eventType string, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var item codexItem
	if err := json.Unmarshal(raw, &item); err != nil {
		p.log.Printf("codex: decode item: %v", err)
		return
	}
	switch item.Type {
	case "agent_message":
		p.emitText(item, driver.KindTextDelta)
	case "reasoning":
		p.emitText(item, driver.KindThoughtDelta)
	case "command_execution", "file_change", "mcp_tool_call":
		kind := driver.KindToolUpdate
		if eventType == "item.started" {
			kind = driver.KindToolCall
		}
		p.emit(driver.UnifiedEvent{Kind: kind, Payload: toolPayload(item, eventType)})
	case "todo_list", "plan":
		p.emit(driver.UnifiedEvent{Kind: driver.KindPlan, Payload: append(json.RawMessage(nil), raw...)})
	}
}

func (p *jsonlParser) emitText(item codexItem, kind string) {
	text := item.Text
	if text == "" {
		return
	}
	seen := p.text[item.ID]
	delta := ""
	switch {
	case strings.HasPrefix(text, seen):
		// Cumulative snapshot (the common Codex shape).
		delta = text[len(seen):]
		seen = text
	case strings.HasPrefix(seen, text):
		// A shorter/duplicate snapshot: nothing new to render.
		delta = ""
	default:
		// Chunk-shaped update: append it to what the UI already has.
		delta = text
		seen += text
	}
	p.text[item.ID] = seen
	if delta == "" {
		return
	}
	p.emit(driver.Event(kind, map[string]string{"text": delta}))
}

func toolPayload(item codexItem, eventType string) json.RawMessage {
	status := item.Status
	if status == "" {
		if eventType == "item.started" {
			status = "in_progress"
		} else {
			status = "completed"
		}
	}
	name := item.Type
	toolKind := "other"
	title := item.Type
	switch item.Type {
	case "command_execution":
		toolKind = "execute"
		title = item.Command
		if title == "" {
			title = "command"
		}
	case "file_change":
		toolKind = "edit"
		if item.Path != "" {
			title = item.Path
		} else {
			title = "file change"
		}
	case "mcp_tool_call":
		if item.Server != "" && item.Tool != "" {
			name = item.Server + "/" + item.Tool
		} else if item.Tool != "" {
			name = item.Tool
		}
		title = name
	}
	if item.AggregatedOutput != "" {
		item.AggregatedOutput = truncateToolOutput(item.AggregatedOutput)
	}
	rawInput, _ := json.Marshal(item)
	out := map[string]any{
		"toolCallId": item.ID,
		"name":       name,
		"title":      title,
		"status":     status,
		"kind":       toolKind,
		"args":       json.RawMessage(rawInput),
		"rawInput":   json.RawMessage(rawInput),
	}
	if item.AggregatedOutput != "" {
		raw, _ := json.Marshal(item.AggregatedOutput)
		out["rawOutput"] = json.RawMessage(raw)
	}
	if len(item.Changes) > 0 {
		out["changes"] = item.Changes
	}
	if len(item.Result) > 0 {
		out["result"] = item.Result
	}
	if item.ExitCode != nil {
		out["exitCode"] = *item.ExitCode
	}
	raw, _ := json.Marshal(out)
	return raw
}

func (p *jsonlParser) String() string {
	return fmt.Sprintf("codex parser (done=%t, items=%d)", p.done, len(p.text))
}
