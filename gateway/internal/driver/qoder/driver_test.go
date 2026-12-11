package qoder

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"grock/gateway/internal/driver"
)

// TestMain doubles as the fake `qodercli --acp` process. The driver spawns the
// test binary itself; when the helper env var is present we speak NDJSON over
// stdin/stdout before the testing package parses flags (so `--acp` is fine).
func TestMain(m *testing.M) {
	if os.Getenv("GO_WANT_QODER_ACP_HELPER") == "1" {
		runFakeACP()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type helperMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
}

func helperRead(br *bufio.Reader) (*helperMsg, error) {
	line, err := br.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	var msg helperMsg
	if err := json.Unmarshal(line, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

func helperWrite(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		os.Exit(4)
	}
	_, _ = os.Stdout.Write(append(data, '\n'))
}

func helperRespond(id json.RawMessage, result any) {
	helperWrite(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func helperRecord(method string, params json.RawMessage) {
	path := os.Getenv("QODER_CAPTURE_FILE")
	if path == "" {
		return
	}
	body, err := json.Marshal(map[string]any{"method": method, "params": params})
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(body, '\n'))
	_ = f.Close()
}

func helperUpdate(sessionID string, update map[string]any) {
	helperWrite(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params":  map[string]any{"sessionId": sessionID, "update": update},
	})
}

func qoderModeOptions() []any {
	return []any{
		map[string]any{"value": "default", "name": "Default"},
		map[string]any{"value": "acceptEdits", "name": "Accept Edits"},
		map[string]any{"value": "auto", "name": "Auto"},
		map[string]any{"value": "dontAsk", "name": "Don't Ask"},
		map[string]any{"value": "yolo", "name": "YOLO"},
	}
}

func qoderModesObject(current string) map[string]any {
	return map[string]any{
		"currentModeId": current,
		"availableModes": []any{
			map[string]any{"id": "default", "name": "Default"},
			map[string]any{"id": "acceptEdits", "name": "Accept Edits"},
			map[string]any{"id": "auto", "name": "Auto"},
			map[string]any{"id": "dontAsk", "name": "Don't Ask"},
			map[string]any{"id": "yolo", "name": "YOLO"},
		},
	}
}

func qoderModelsObject() map[string]any {
	return map[string]any{
		"currentModelId": "fast",
		"availableModels": []any{
			map[string]any{"modelId": "fast", "name": "Fast"},
			map[string]any{"modelId": "smart", "name": "Smart"},
		},
	}
}

func qoderConfigOptions(modelCurrent, modeCurrent string) []any {
	return []any{
		map[string]any{
			"id":           "model",
			"currentValue": modelCurrent,
			"options": []any{
				map[string]any{"value": "fast", "name": "Fast"},
				map[string]any{"value": "smart", "name": "Smart"},
			},
		},
		map[string]any{
			"id":           "mode",
			"currentValue": modeCurrent,
			"options":      qoderModeOptions(),
		},
	}
}

func runFakeACP() {
	br := bufio.NewReaderSize(os.Stdin, 1<<20)
	for {
		msg, err := helperRead(br)
		if err != nil {
			return
		}
		if msg.Method == "" || len(msg.ID) == 0 {
			continue
		}
		helperRecord(msg.Method, msg.Params)

		switch msg.Method {
		case "initialize":
			helperRespond(msg.ID, map[string]any{
				"protocolVersion": 1,
				"agentCapabilities": map[string]any{
					"loadSession":        true,
					"promptCapabilities": map[string]any{"image": true},
				},
			})
		case "session/new":
			helperRespond(msg.ID, map[string]any{
				"sessionId":     "qoder-native-1",
				"models":        qoderModelsObject(),
				"modes":         qoderModesObject("default"),
				"configOptions": qoderConfigOptions("fast", "default"),
			})
		case "session/set_config_option":
			var p struct {
				SessionID string `json:"sessionId"`
				ConfigID  string `json:"configId"`
				Value     string `json:"value"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			model, mode := "fast", "default"
			switch p.ConfigID {
			case "model":
				model = p.Value
			case "mode":
				mode = p.Value
			}
			helperRespond(msg.ID, map[string]any{
				"configOptions": qoderConfigOptions(model, mode),
			})
		case "session/list":
			helperRespond(msg.ID, map[string]any{"sessions": []any{
				map[string]any{
					"sessionId": "qoder-native-1",
					"cwd":       "/tmp",
					"title":     "Native One",
					"updatedAt": "2026-01-02T03:04:05Z",
				},
				map[string]any{
					"sessionId": "qoder-import-1",
					"cwd":       "/tmp",
					"title":     "Import Me",
					"updatedAt": 1735689600,
				},
			}})
		case "session/load":
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			helperUpdate(p.SessionID, map[string]any{
				"sessionUpdate": "user_message_chunk",
				"content":       map[string]any{"type": "text", "text": "replayed question"},
			})
			helperUpdate(p.SessionID, map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": "replayed answer"},
			})
			helperRespond(msg.ID, map[string]any{
				"models":        qoderModelsObject(),
				"modes":         qoderModesObject("default"),
				"configOptions": qoderConfigOptions("fast", "default"),
			})
		case "session/prompt":
			runFakePrompt(br, msg)
		case "session/delete":
			helperRespond(msg.ID, map[string]any{})
		default:
			helperWrite(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"error":   map[string]any{"code": -32601, "message": "unexpected method " + msg.Method},
			})
		}
	}
}

func runFakePrompt(br *bufio.Reader, msg *helperMsg) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	sid := p.SessionID

	helperUpdate(sid, map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": "hello from qoder"},
	})
	helperUpdate(sid, map[string]any{
		"sessionUpdate": "agent_thought_chunk",
		"content":       map[string]any{"type": "text", "text": "considering"},
	})
	helperUpdate(sid, map[string]any{
		"sessionUpdate": "tool_call",
		"toolCallId":    "call_1",
		"name":          "read_file",
		"status":        "pending",
		"title":         "Read config",
	})
	helperUpdate(sid, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "call_1",
		"status":        "in_progress",
	})

	// Reverse permission request. The gateway must surface this card (native
	// yolo is not auto-approved) and echo our exact string id.
	helperWrite(map[string]any{
		"jsonrpc": "2.0",
		"id":      "42",
		"method":  "session/request_permission",
		"params": map[string]any{
			"sessionId": sid,
			"toolCall": map[string]any{
				"toolCallId": "call_1",
				"name":       "run_command",
				"title":      "echo QODER_PERM",
			},
			"options": []any{
				map[string]any{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
				map[string]any{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
			},
		},
	})
	for {
		resp, err := helperRead(br)
		if err != nil {
			return
		}
		if resp.Method == "" && string(resp.ID) == `"42"` {
			helperRecord("permission_response", resp.Result)
			break
		}
	}

	helperUpdate(sid, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "call_1",
		"status":        "completed",
	})
	helperRespond(msg.ID, map[string]any{
		"stopReason": "end_turn",
		"usage":      map[string]any{"totalTokens": 12},
	})
}

type captureEntry struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func readCapture(t *testing.T, path string) []captureEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatalf("read capture: %v", err)
	}
	var out []captureEntry
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry captureEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode capture line %q: %v", line, err)
		}
		out = append(out, entry)
	}
	return out
}

func newTestDriver(t *testing.T) (*Driver, string) {
	t.Helper()
	capture := filepath.Join(t.TempDir(), "capture.jsonl")
	env := append(os.Environ(),
		"GO_WANT_QODER_ACP_HELPER=1",
		"QODER_CAPTURE_FILE="+capture,
	)
	d := New(Config{
		Bin:           os.Args[0],
		Env:           env,
		AllowedRoot:   t.TempDir(),
		Logger:        log.New(io.Discard, "", 0),
		ClientName:    "grock-gateway",
		ClientVersion: "test",
	})
	t.Cleanup(func() { _ = d.Stop() })
	return d, capture
}

func testContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 15*time.Second)
}

type configGroup struct {
	ID           string `json:"id"`
	CurrentValue string `json:"currentValue"`
	Options      []struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	} `json:"options"`
}

func decodeGroups(t *testing.T, raw json.RawMessage) []configGroup {
	t.Helper()
	var groups []configGroup
	if err := json.Unmarshal(raw, &groups); err != nil {
		t.Fatalf("decode configOptions %s: %v", raw, err)
	}
	return groups
}

func groupByID(t *testing.T, groups []configGroup, id string) configGroup {
	t.Helper()
	for _, g := range groups {
		if g.ID == id {
			return g
		}
	}
	t.Fatalf("config group %q not found in %+v", id, groups)
	return configGroup{}
}

func countModeValue(g configGroup, value string) int {
	n := 0
	for _, opt := range g.Options {
		if strings.EqualFold(opt.Value, value) {
			n++
		}
	}
	return n
}

func TestInfo(t *testing.T) {
	d := New(Config{Bin: "qodercli"})
	info := d.Info()
	if info.ID != "qoder" {
		t.Errorf("ID = %q, want qoder", info.ID)
	}
	if info.Name != "Qoder CLI (qodercli --acp)" {
		t.Errorf("Name = %q", info.Name)
	}
	if info.Protocol != "acp-jsonrpc2-stdio" {
		t.Errorf("Protocol = %q", info.Protocol)
	}
	caps := info.Capabilities
	if !caps.InteractivePermissions || !caps.SupportsCancel || !caps.SupportsResume || !caps.SupportsImages || !caps.SupportsConfigOptions {
		t.Errorf("capabilities = %+v, want all true", caps)
	}
}

func TestResolveBinFallsBackToHomeLocalBin(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(binDir, "qodercli")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", "")

	if got := ResolveBin("qodercli"); got != binPath {
		t.Errorf("ResolveBin(qodercli) = %q, want %q", got, binPath)
	}
	if got := ResolveBin(""); got != binPath {
		t.Errorf("ResolveBin(empty) = %q, want %q", got, binPath)
	}

	// An explicit path is used verbatim, even when it does not exist yet.
	explicit := filepath.Join(home, "custom", "qodercli")
	if got := ResolveBin(explicit); got != explicit {
		t.Errorf("ResolveBin(explicit) = %q, want %q", got, explicit)
	}

	// A configured name that is absent from PATH does not fall back unless it
	// is the default binary name.
	if got := ResolveBin("other-cli"); got != "other-cli" {
		t.Errorf("ResolveBin(other-cli) = %q", got)
	}
}

func TestNewSessionKeepsNativeModesAndModels(t *testing.T) {
	d, _ := newTestDriver(t)
	ctx, cancel := testContext(t)
	defer cancel()

	init, err := d.NewSession(ctx, "", nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if init.NativeSessionID != "qoder-native-1" {
		t.Fatalf("native session id = %q", init.NativeSessionID)
	}
	groups := decodeGroups(t, init.ConfigOptions)
	mode := groupByID(t, groups, "mode")
	if len(mode.Options) != 5 {
		t.Errorf("mode choices = %d, want 5: %+v", len(mode.Options), mode.Options)
	}
	if got := countModeValue(mode, "yolo"); got != 1 {
		t.Errorf("yolo choice count = %d, want exactly 1", got)
	}
	if got := countModeValue(mode, "acceptEdits"); got != 1 {
		t.Errorf("acceptEdits choice count = %d, want 1", got)
	}
	if got := countModeValue(mode, "dontAsk"); got != 1 {
		t.Errorf("dontAsk choice count = %d, want 1", got)
	}
	if mode.CurrentValue != "yolo" {
		t.Errorf("mode currentValue = %q, want yolo", mode.CurrentValue)
	}
	model := groupByID(t, groups, "model")
	if model.CurrentValue != "fast" {
		t.Errorf("model currentValue = %q", model.CurrentValue)
	}

	var modes struct {
		CurrentModeID  string `json:"currentModeId"`
		AvailableModes []struct {
			ID string `json:"id"`
		} `json:"availableModes"`
	}
	if err := json.Unmarshal(init.Modes, &modes); err != nil {
		t.Fatalf("decode modes: %v", err)
	}
	if len(modes.AvailableModes) != 5 {
		t.Errorf("availableModes = %d, want 5", len(modes.AvailableModes))
	}
	yolo := 0
	for _, m := range modes.AvailableModes {
		if m.ID == "yolo" {
			yolo++
		}
	}
	if yolo != 1 {
		t.Errorf("modes yolo count = %d, want 1", yolo)
	}

	var models struct {
		CurrentModelID  string `json:"currentModelId"`
		AvailableModels []struct {
			ModelID string `json:"modelId"`
		} `json:"availableModels"`
	}
	if err := json.Unmarshal(init.Models, &models); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	if models.CurrentModelID != "fast" || len(models.AvailableModels) != 2 {
		t.Errorf("models = %+v", models)
	}
}

func TestNewSessionAppliesNativeYolo(t *testing.T) {
	d, capture := newTestDriver(t)
	ctx, cancel := testContext(t)
	defer cancel()

	if _, err := d.NewSession(ctx, "", nil); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	var sawYolo bool
	for _, entry := range readCapture(t, capture) {
		if entry.Method != "session/set_config_option" {
			continue
		}
		var p struct {
			ConfigID string `json:"configId"`
			Value    string `json:"value"`
		}
		_ = json.Unmarshal(entry.Params, &p)
		if p.ConfigID == "mode" && p.Value == "yolo" {
			sawYolo = true
		}
	}
	if !sawYolo {
		t.Fatal("NewSession did not send session/set_config_option mode=yolo")
	}
}

func TestSetConfigOptionYoloPassthrough(t *testing.T) {
	d, capture := newTestDriver(t)
	ctx, cancel := testContext(t)
	defer cancel()

	init, err := d.NewSession(ctx, "", nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	out, err := d.SetConfigOption(ctx, init.NativeSessionID, "mode", "yolo")
	if err != nil {
		t.Fatalf("SetConfigOption: %v", err)
	}
	groups := decodeGroups(t, out)
	mode := groupByID(t, groups, "mode")
	if mode.CurrentValue != "yolo" {
		t.Errorf("returned mode currentValue = %q, want yolo", mode.CurrentValue)
	}

	var sawYolo bool
	for _, entry := range readCapture(t, capture) {
		if entry.Method != "session/set_config_option" {
			continue
		}
		var p struct {
			ConfigID string `json:"configId"`
			Value    string `json:"value"`
		}
		_ = json.Unmarshal(entry.Params, &p)
		if p.ConfigID == "mode" {
			if p.Value == "auto" {
				t.Fatalf("native yolo was rewritten to auto: %s", entry.Params)
			}
			if p.Value == "yolo" {
				sawYolo = true
			}
		}
	}
	if !sawYolo {
		t.Fatal("session/set_config_option mode=yolo was not sent verbatim")
	}
}

func TestSetConfigOptionModel(t *testing.T) {
	d, capture := newTestDriver(t)
	ctx, cancel := testContext(t)
	defer cancel()

	init, err := d.NewSession(ctx, "", nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	out, err := d.SetConfigOption(ctx, init.NativeSessionID, "model", "smart")
	if err != nil {
		t.Fatalf("SetConfigOption: %v", err)
	}
	groups := decodeGroups(t, out)
	model := groupByID(t, groups, "model")
	if model.CurrentValue != "smart" {
		t.Errorf("model currentValue = %q, want smart", model.CurrentValue)
	}
	var captured bool
	for _, entry := range readCapture(t, capture) {
		if entry.Method == "session/set_config_option" {
			var p struct {
				ConfigID string `json:"configId"`
				Value    string `json:"value"`
			}
			_ = json.Unmarshal(entry.Params, &p)
			if p.ConfigID == "model" && p.Value == "smart" {
				captured = true
			}
		}
	}
	if !captured {
		t.Fatal("session/set_config_option model=smart was not sent")
	}
}

func TestPromptStreamsAndPermissionIsInteractive(t *testing.T) {
	d, capture := newTestDriver(t)
	ctx, cancel := testContext(t)
	defer cancel()

	init, err := d.NewSession(ctx, "", nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	// Native yolo must not enable gateway auto-approval; the permission card
	// still needs a real user decision.
	if _, err := d.SetConfigOption(ctx, init.NativeSessionID, "mode", "yolo"); err != nil {
		t.Fatalf("set yolo: %v", err)
	}

	var mu sync.Mutex
	kinds := make(map[string]bool)
	var permPayload struct {
		RPCID json.RawMessage `json:"rpcId"`
	}
	responded := make(chan struct{})

	err = d.Prompt(ctx, init.NativeSessionID, "", driver.PromptInput{Text: "hi"}, func(ev driver.UnifiedEvent) {
		mu.Lock()
		kinds[ev.Kind] = true
		mu.Unlock()
		if ev.Kind != driver.KindPermissionRequest {
			return
		}
		if err := json.Unmarshal(ev.Payload, &permPayload); err != nil {
			t.Errorf("decode permission payload: %v", err)
			return
		}
		go func() {
			defer close(responded)
			if err := d.RespondPermission(ctx, init.NativeSessionID, permPayload.RPCID, "allow_once", false); err != nil {
				t.Errorf("RespondPermission: %v", err)
			}
		}()
	})
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	select {
	case <-responded:
	case <-ctx.Done():
		t.Fatal("permission was never answered")
	}

	mu.Lock()
	defer mu.Unlock()
	for _, kind := range []string{
		driver.KindTextDelta,
		driver.KindThoughtDelta,
		driver.KindToolCall,
		driver.KindToolUpdate,
		driver.KindPermissionRequest,
		driver.KindTurnDone,
	} {
		if !kinds[kind] {
			t.Errorf("missing event kind %q (got %v)", kind, kinds)
		}
	}

	var approved string
	for _, entry := range readCapture(t, capture) {
		if entry.Method != "permission_response" {
			continue
		}
		var result struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		}
		if err := json.Unmarshal(entry.Params, &result); err == nil {
			approved = result.Outcome.OptionID
		}
	}
	if approved != "allow_once" {
		t.Errorf("permission response option = %q, want allow_once", approved)
	}
}

func TestListImportAndDeleteNativeSessions(t *testing.T) {
	d, capture := newTestDriver(t)
	ctx, cancel := testContext(t)
	defer cancel()

	list, err := d.ListNativeSessions(ctx)
	if err != nil {
		t.Fatalf("ListNativeSessions: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("native sessions = %d, want 2: %+v", len(list), list)
	}
	if list[0].NativeSessionID != "qoder-native-1" || list[0].Title != "Native One" {
		t.Errorf("first native session = %+v", list[0])
	}
	if list[1].NativeSessionID != "qoder-import-1" {
		t.Errorf("second native session = %+v", list[1])
	}

	var replayed []string
	init, err := d.ImportSession(ctx, "qoder-import-1", "", func(ev driver.UnifiedEvent) {
		replayed = append(replayed, ev.Kind)
	})
	if err != nil {
		t.Fatalf("ImportSession: %v", err)
	}
	if init.NativeSessionID != "qoder-import-1" {
		t.Errorf("imported id = %q", init.NativeSessionID)
	}
	hasUser, hasText := false, false
	for _, kind := range replayed {
		if kind == driver.KindUserMessageDelta {
			hasUser = true
		}
		if kind == driver.KindTextDelta {
			hasText = true
		}
	}
	if !hasUser || !hasText {
		t.Fatalf("replay kinds = %v, want user_msg_delta and text_delta", replayed)
	}

	if err := d.DeleteNativeSession(ctx, "qoder-import-1"); err != nil {
		t.Fatalf("DeleteNativeSession: %v", err)
	}
	var deleted string
	for _, entry := range readCapture(t, capture) {
		if entry.Method == "session/delete" {
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(entry.Params, &p)
			deleted = p.SessionID
		}
	}
	if deleted != "qoder-import-1" {
		t.Errorf("session/delete id = %q, want qoder-import-1", deleted)
	}
	// The deleted session is also forgotten locally.
	if _, err := d.SetConfigOption(ctx, "qoder-import-1", "mode", "auto"); !errors.Is(err, driver.ErrSessionNotFound) {
		t.Errorf("SetConfigOption after delete error = %v, want ErrSessionNotFound", err)
	}
}
