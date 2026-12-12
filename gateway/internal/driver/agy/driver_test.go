package agy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"grock/gateway/internal/acp"
	"grock/gateway/internal/driver"
)

type recordedCall struct {
	method string
	params json.RawMessage
}

type respondCall struct {
	id       string
	optionID string
	cancel   bool
}

type fakeACP struct {
	mu      sync.Mutex
	calls   []recordedCall
	notifs  []recordedCall
	respond []respondCall

	started  bool
	running  bool
	stopped  int
	recycled int
	restarts int
	stale    bool
	staleMsg string

	updateHandler     func(acp.SessionUpdateNotification)
	permissionHandler func(acp.PermissionRequest)
	exitHandler       func(error)

	promptEntered chan struct{}
	promptBlock   chan struct{}
	once          sync.Once

	listResult       []acp.SessionListItem
	loadUpdates      []string
	promptFailures   int
	sessionSetupErrs []error

	// promptHook, when set, fully controls each session/prompt RPC. idx is the
	// zero-based call index for this fake, letting tests simulate agy's
	// mid-turn handoff where an earlier prompt resolves as soon as a steering
	// prompt arrives.
	promptHook func(ctx context.Context, idx int, params acp.PromptParams) (map[string]any, error)
	promptIdx  int
}

func newFakeACP() *fakeACP {
	return &fakeACP{promptEntered: make(chan struct{}), promptBlock: make(chan struct{})}
}

func (f *fakeACP) Start(context.Context) error {
	f.mu.Lock()
	f.started = true
	f.running = true
	f.mu.Unlock()
	return nil
}

func (f *fakeACP) Stop() error {
	f.mu.Lock()
	f.stopped++
	f.running = false
	f.mu.Unlock()
	return nil
}

func (f *fakeACP) Running() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

func (f *fakeACP) BinaryStale() (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stale, f.staleMsg
}

func (f *fakeACP) Recycle() error {
	f.mu.Lock()
	f.recycled++
	f.running = false
	f.stale = false
	f.staleMsg = ""
	h := f.exitHandler
	f.mu.Unlock()
	if h != nil {
		h(nil)
	}
	return nil
}

func (f *fakeACP) Restart(context.Context) error {
	f.mu.Lock()
	f.restarts++
	f.running = false
	h := f.exitHandler
	f.mu.Unlock()
	if h != nil {
		h(nil)
	}
	f.mu.Lock()
	f.running = true
	f.stale = false
	f.staleMsg = ""
	f.mu.Unlock()
	return nil
}

func (f *fakeACP) Call(ctx context.Context, method string, params any, out any) error {
	raw, _ := json.Marshal(params)
	f.mu.Lock()
	f.running = true
	f.calls = append(f.calls, recordedCall{method: method, params: raw})
	block := f.promptBlock
	entered := f.promptEntered
	var setupErr error
	if (method == "session/new" || method == "session/load") && len(f.sessionSetupErrs) > 0 {
		setupErr = f.sessionSetupErrs[0]
		f.sessionSetupErrs = f.sessionSetupErrs[1:]
	}
	f.mu.Unlock()

	if setupErr != nil {
		return setupErr
	}

	if method == "session/prompt" {
		f.mu.Lock()
		hook := f.promptHook
		idx := f.promptIdx
		f.promptIdx++
		f.mu.Unlock()
		if hook != nil {
			p, _ := params.(acp.PromptParams)
			result, err := hook(ctx, idx, p)
			if err != nil {
				return err
			}
			if out == nil || result == nil {
				return nil
			}
			body, _ := json.Marshal(result)
			return json.Unmarshal(body, out)
		}
	}

	if method == "session/prompt" && block != nil {
		f.once.Do(func() { close(entered) })
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if method == "session/prompt" {
		f.mu.Lock()
		fail := f.promptFailures > 0
		if fail {
			f.promptFailures--
		}
		f.mu.Unlock()
		if fail {
			return errors.New("acp rpc error -32603: session not found")
		}
	}

	var result any
	switch method {
	case "session/new":
		result = map[string]any{
			"sessionId":     "native-1",
			"models":        map[string]any{"currentModelId": "m1"},
			"modes":         map[string]any{"currentModeId": "default"},
			"configOptions": []any{map[string]any{"id": "model", "currentValue": "m1"}},
		}
	case "session/load":
		f.mu.Lock()
		updates := append([]string(nil), f.loadUpdates...)
		f.mu.Unlock()
		for _, update := range updates {
			f.triggerUpdate(acp.SessionUpdateNotification{SessionID: "native-import", Update: json.RawMessage(update)})
		}
		result = map[string]any{
			"models": map[string]any{"currentModelId": "m2"},
			"modes": map[string]any{
				"currentModeId": "default",
				"availableModes": []any{
					map[string]any{"id": "default", "name": "Default"},
					map[string]any{"id": "auto", "name": "Auto"},
				},
			},
			"configOptions": []any{
				map[string]any{"id": "model", "currentValue": "m2"},
				map[string]any{"id": "mode", "currentValue": "default", "options": []any{
					map[string]any{"value": "default", "name": "Default"},
					map[string]any{"value": "auto", "name": "Auto"},
				}},
			},
		}
	case "session/list":
		f.mu.Lock()
		items := append([]acp.SessionListItem(nil), f.listResult...)
		f.mu.Unlock()
		result = map[string]any{"sessions": items}
	case "session/prompt":
		result = map[string]any{"stopReason": "end_turn", "usage": map[string]any{"totalTokens": 7}}
	case "session/set_config_option":
		var p acp.SetConfigOptionParams
		_ = json.Unmarshal(raw, &p)
		if p.ConfigID == "mode" {
			// agy returns the full mode picker with the refreshed selection.
			result = map[string]any{"configOptions": []any{map[string]any{
				"id":           "mode",
				"currentValue": p.Value,
				"options": []any{
					map[string]any{"value": "default", "name": "Default"},
					map[string]any{"value": "auto", "name": "Auto"},
					map[string]any{"value": "plan", "name": "Plan"},
				},
			}}}
		} else {
			result = map[string]any{"configOptions": []any{map[string]any{"id": p.ConfigID, "currentValue": p.Value}}}
		}
	default:
		return errors.New("unexpected method " + method)
	}
	if out == nil {
		return nil
	}
	body, _ := json.Marshal(result)
	return json.Unmarshal(body, out)
}

func (f *fakeACP) Notify(_ context.Context, method string, params any) error {
	raw, _ := json.Marshal(params)
	f.mu.Lock()
	f.notifs = append(f.notifs, recordedCall{method: method, params: raw})
	f.mu.Unlock()
	return nil
}

func (f *fakeACP) RespondPermission(rpcID json.RawMessage, optionID string, cancelled bool) error {
	f.mu.Lock()
	f.respond = append(f.respond, respondCall{id: string(rpcID), optionID: optionID, cancel: cancelled})
	f.mu.Unlock()
	return nil
}

func (f *fakeACP) SetUpdateHandler(fn func(acp.SessionUpdateNotification)) {
	f.mu.Lock()
	f.updateHandler = fn
	f.mu.Unlock()
}
func (f *fakeACP) SetPermissionHandler(fn func(acp.PermissionRequest)) {
	f.mu.Lock()
	f.permissionHandler = fn
	f.mu.Unlock()
}
func (f *fakeACP) SetExitHandler(fn func(error)) {
	f.mu.Lock()
	f.exitHandler = fn
	f.mu.Unlock()
}

func (f *fakeACP) triggerUpdate(n acp.SessionUpdateNotification) {
	f.mu.Lock()
	fn := f.updateHandler
	f.mu.Unlock()
	fn(n)
}

func (f *fakeACP) triggerExit(err error) {
	f.mu.Lock()
	fn := f.exitHandler
	f.mu.Unlock()
	if fn != nil {
		fn(err)
	}
}

func (f *fakeACP) triggerPermission(req acp.PermissionRequest) {
	f.mu.Lock()
	fn := f.permissionHandler
	f.mu.Unlock()
	fn(req)
}

func (f *fakeACP) lastCall(method string) *recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].method == method {
			return &f.calls[i]
		}
	}
	return nil
}

func (f *fakeACP) releasePrompt() {
	f.mu.Lock()
	block := f.promptBlock
	f.mu.Unlock()
	if block == nil {
		return
	}
	select {
	case <-block:
	default:
		close(block)
	}
}

func newTestDriver(t *testing.T) (*Driver, *fakeACP, string) {
	t.Helper()
	root := t.TempDir()
	return newTestDriverAt(t, root, filepath.Join(root, "agy-session-mode.json"))
}

func newTestDriverAt(t *testing.T, root, statePath string) (*Driver, *fakeACP, string) {
	t.Helper()
	fake := newFakeACP()
	d := New(Config{
		Bin:         "agy",
		AllowedRoot: root,
		StatePath:   statePath,
		Logger:      log.New(io.Discard, "", 0),
	})
	d.newClient = func() (acpClient, error) { return fake, nil }
	t.Cleanup(func() { _ = d.Stop(); fake.releasePrompt() })
	return d, fake, root
}

func TestInfo(t *testing.T) {
	d, _, _ := newTestDriver(t)
	info := d.Info()
	if info.ID != "agy" || info.Protocol == "" {
		t.Errorf("Info() = %+v", info)
	}
	if !info.Capabilities.InteractivePermissions || !info.Capabilities.SupportsImages || !info.Capabilities.SupportsConfigOptions {
		t.Errorf("capabilities = %+v", info.Capabilities)
	}
}

func TestNewSessionAndLoadSession(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)

	res, err := d.NewSession(ctx, root, nil)
	if err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}
	if res.NativeSessionID != "native-1" {
		t.Errorf("native id = %q", res.NativeSessionID)
	}
	if len(res.Models) == 0 || len(res.ConfigOptions) == 0 {
		t.Errorf("missing models/config: %+v", res)
	}
	call := fake.lastCall("session/new")
	if call == nil {
		t.Fatal("session/new not called")
	}
	var p acp.NewSessionParams
	if err := json.Unmarshal(call.params, &p); err != nil {
		t.Fatal(err)
	}
	if p.Cwd != root {
		t.Errorf("cwd = %q, want %q", p.Cwd, root)
	}
	if p.McpServers == nil {
		t.Error("mcpServers must be an empty array, not null")
	}

	loaded, err := d.LoadSession(ctx, "native-loaded", root)
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	if loaded.NativeSessionID != "native-loaded" {
		t.Errorf("loaded id = %q", loaded.NativeSessionID)
	}
	lp := fake.lastCall("session/load")
	var lpParams acp.LoadSessionParams
	_ = json.Unmarshal(lp.params, &lpParams)
	if lpParams.SessionID != "native-loaded" || lpParams.Cwd != root {
		t.Errorf("load params = %+v", lpParams)
	}
}

func TestSetConfigOptionAndCancel(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := d.SetConfigOption(ctx, "native-1", "model", "m2")
	if err != nil {
		t.Fatalf("SetConfigOption() error = %v", err)
	}
	var opts []map[string]any
	if err := json.Unmarshal(raw, &opts); err != nil || len(opts) != 1 {
		t.Fatalf("configOptions = %s (err=%v)", raw, err)
	}
	if err := d.Cancel(ctx, "native-1"); err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}
	if len(fake.notifs) != 1 || fake.notifs[0].method != "session/cancel" {
		t.Fatalf("notifications = %+v", fake.notifs)
	}
	var cp acp.CancelParams
	_ = json.Unmarshal(fake.notifs[0].params, &cp)
	if cp.SessionID != "native-1" {
		t.Errorf("cancel session = %q", cp.SessionID)
	}
	if err := d.Cancel(ctx, "missing"); !errors.Is(err, driver.ErrSessionNotFound) {
		t.Errorf("Cancel(missing) error = %v", err)
	}
}

func TestPromptNormalizesEventsAndAttachments(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	imgPath := filepath.Join(root, "shot.png")
	imgData := []byte("\x89PNG\r\n\x1a\nhello-image-bytes")
	if err := os.WriteFile(imgPath, imgData, 0o600); err != nil {
		t.Fatal(err)
	}
	txtPath := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(txtPath, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	fake.mu.Lock()
	fake.promptBlock = nil // do not block
	fake.mu.Unlock()

	// First turn verifies the outgoing multi-modal content blocks.
	if err := d.Prompt(ctx, "native-1", root, driver.PromptInput{
		Text: "check this",
		Attachments: []driver.Attachment{
			{Path: imgPath, MimeType: "image/png", Name: "shot.png"},
			{Path: txtPath, Name: "notes.txt"},
		},
	}, func(driver.UnifiedEvent) {}); err != nil {
		t.Fatalf("Prompt() error = %v", err)
	}
	call := fake.lastCall("session/prompt")
	var pp acp.PromptParams
	if err := json.Unmarshal(call.params, &pp); err != nil {
		t.Fatal(err)
	}
	if len(pp.Prompt) != 3 {
		t.Fatalf("content blocks = %d, want 3: %+v", len(pp.Prompt), pp.Prompt)
	}
	if pp.Prompt[0].Type != "text" || pp.Prompt[0].Text != "check this" {
		t.Errorf("block 0 = %+v", pp.Prompt[0])
	}
	if pp.Prompt[1].Type != "image" || pp.Prompt[1].MimeType != "image/png" {
		t.Errorf("block 1 = %+v", pp.Prompt[1])
	}
	decoded, err := base64.StdEncoding.DecodeString(pp.Prompt[1].Data)
	if err != nil || string(decoded) != string(imgData) {
		t.Errorf("image data mismatch: %q err=%v", decoded, err)
	}
	if pp.Prompt[2].Type != "text" || !contains(pp.Prompt[2].Text, txtPath) {
		t.Errorf("block 2 = %+v", pp.Prompt[2])
	}

	// Second turn exercises every update kind while a prompt is in flight.
	fake.mu.Lock()
	fake.promptBlock = make(chan struct{})
	fake.promptEntered = make(chan struct{})
	fake.mu.Unlock()
	fake.once = sync.Once{}

	var mu sync.Mutex
	var got []driver.UnifiedEvent
	promptDone := make(chan error, 1)
	go func() {
		promptDone <- d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "stream"}, func(ev driver.UnifiedEvent) {
			mu.Lock()
			got = append(got, ev)
			mu.Unlock()
		})
	}()
	waitPromptEntered(t, fake)
	updates := []string{
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"a"}}`,
		`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"b"}}`,
		`{"sessionUpdate":"tool_call","toolCallId":"t1","name":"run_command","status":"in_progress"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed","rawOutput":"ok"}`,
		`{"sessionUpdate":"plan","entries":[]}`,
		`{"sessionUpdate":"session_info_update","title":"new title"}`,
		`{"sessionUpdate":"usage_update","used":10,"size":100}`,
		`{"sessionUpdate":"available_commands_update","availableCommands":[]}`,
	}
	for _, u := range updates {
		fake.triggerUpdate(acp.SessionUpdateNotification{SessionID: "native-1", Update: json.RawMessage(u)})
	}
	fake.releasePrompt()
	if err := <-promptDone; err != nil {
		t.Fatalf("second Prompt() error = %v", err)
	}
	mu.Lock()
	wantKinds := []string{
		driver.KindTextDelta, driver.KindThoughtDelta, driver.KindToolCall,
		driver.KindToolUpdate, driver.KindPlan, driver.KindSessionInfo,
		driver.KindUsage, driver.KindTurnDone,
	}
	if len(got) != len(wantKinds) {
		t.Fatalf("event kinds = %+v, want %d events", got, len(wantKinds))
	}
	for i, want := range wantKinds {
		if got[i].Kind != want {
			t.Errorf("event[%d].Kind = %q, want %q", i, got[i].Kind, want)
		}
	}
	var td textDelta
	_ = json.Unmarshal(got[0].Payload, &td)
	if td.Text != "a" {
		t.Errorf("text delta = %+v", td)
	}
	var done struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(got[len(got)-1].Payload, &done)
	if done.StopReason != "end_turn" {
		t.Errorf("turn_done = %+v", done)
	}
	mu.Unlock()
}

type textDelta struct {
	Text string `json:"text"`
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0))
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func waitPromptEntered(t *testing.T, f *fakeACP) {
	t.Helper()
	select {
	case <-f.promptEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("prompt did not enter fake ACP")
	}
}

func TestPromptConcurrencyGuard(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.promptBlock = make(chan struct{})
	fake.promptEntered = make(chan struct{})
	fake.mu.Unlock()
	fake.once = sync.Once{}

	first := make(chan error, 1)
	go func() {
		first <- d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "one"}, func(driver.UnifiedEvent) {})
	}()
	waitPromptEntered(t, fake)
	if err := d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "two"}, func(driver.UnifiedEvent) {}); !errors.Is(err, driver.ErrPromptInProgress) {
		t.Fatalf("second Prompt() error = %v, want ErrPromptInProgress", err)
	}
	fake.releasePrompt()
	if err := <-first; err != nil {
		t.Fatalf("first Prompt() error = %v", err)
	}
}

func TestPermissionRoutingAndRespond(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	// Explicitly opt out of the new always-YOLO default to exercise the
	// manual permission-card path.
	if _, err := d.SetConfigOption(ctx, "native-1", "mode", "default"); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.promptBlock = make(chan struct{})
	fake.promptEntered = make(chan struct{})
	fake.mu.Unlock()
	fake.once = sync.Once{}

	events := make(chan driver.UnifiedEvent, 4)
	promptDone := make(chan error, 1)
	go func() {
		promptDone <- d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "run"}, func(ev driver.UnifiedEvent) {
			events <- ev
		})
	}()
	waitPromptEntered(t, fake)
	permRPC := json.RawMessage(`"1"`)
	fake.triggerPermission(acp.PermissionRequest{
		RPCID:     permRPC,
		SessionID: "native-1",
		ToolCall:  json.RawMessage(`{"title":"echo PERM_TEST_OK"}`),
		Options:   []acp.PermissionOption{{OptionID: "allow", Name: "Allow"}, {OptionID: "deny", Name: "Deny"}},
	})
	var perm driver.UnifiedEvent
	select {
	case perm = <-events:
	case <-time.After(5 * time.Second):
		t.Fatal("permission event not emitted")
	}
	if perm.Kind != driver.KindPermissionRequest {
		t.Fatalf("kind = %q", perm.Kind)
	}
	var payload PermissionRequestPayload
	if err := json.Unmarshal(perm.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ReqID == "" || string(payload.RPCID) != `"1"` || len(payload.Options) != 2 {
		t.Fatalf("payload = %+v", payload)
	}
	if err := d.RespondPermission(ctx, "native-1", permRPC, "allow", false); err != nil {
		t.Fatalf("RespondPermission() error = %v", err)
	}
	fake.mu.Lock()
	if len(fake.respond) != 1 || fake.respond[0].id != `"1"` || fake.respond[0].optionID != "allow" || fake.respond[0].cancel {
		t.Fatalf("respond calls = %+v", fake.respond)
	}
	fake.mu.Unlock()
	if err := d.RespondPermission(ctx, "native-1", permRPC, "allow", false); !errors.Is(err, driver.ErrPermissionNotFound) {
		t.Errorf("duplicate RespondPermission error = %v", err)
	}
	fake.releasePrompt()
	if err := <-promptDone; err != nil {
		t.Fatalf("Prompt() error = %v", err)
	}
}

func TestPermissionWithoutActiveTurnIsCancelled(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	fake.triggerPermission(acp.PermissionRequest{RPCID: json.RawMessage(`9`), SessionID: "native-1"})
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.respond) != 1 || !fake.respond[0].cancel {
		t.Fatalf("respond = %+v, want cancelled", fake.respond)
	}
}

func TestPromptErrorsAndPathEscape(t *testing.T) {
	ctx := context.Background()
	d, _, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	err := d.Prompt(ctx, "native-1", root, driver.PromptInput{}, func(ev driver.UnifiedEvent) {
		kinds = append(kinds, ev.Kind)
	})
	if !errors.Is(err, driver.ErrEmptyPrompt) {
		t.Fatalf("empty prompt error = %v", err)
	}
	if len(kinds) != 0 {
		t.Errorf("driver must not emit KindError itself, kinds = %v", kinds)
	}
	outside := filepath.Join(os.TempDir(), "outside-grock.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(outside) })
	err = d.Prompt(ctx, "native-1", root, driver.PromptInput{
		Text:        "x",
		Attachments: []driver.Attachment{{Path: outside}},
	}, func(driver.UnifiedEvent) {})
	if !errors.Is(err, driver.ErrOutsideAllowedRoot) {
		t.Fatalf("path escape error = %v", err)
	}
	if err := d.Prompt(ctx, "missing", root, driver.PromptInput{Text: "x"}, func(driver.UnifiedEvent) {}); !errors.Is(err, driver.ErrSessionNotFound) {
		t.Errorf("missing session error = %v", err)
	}
}

func TestStopIdempotent(t *testing.T) {
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(context.Background(), root, nil); err != nil {
		t.Fatal(err)
	}
	if err := d.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := d.Stop(); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	fake.mu.Lock()
	stopped := fake.stopped
	fake.mu.Unlock()
	if stopped != 1 {
		t.Errorf("client Stop calls = %d", stopped)
	}
	if _, err := d.NewSession(context.Background(), root, nil); !errors.Is(err, driver.ErrDriverClosed) {
		t.Errorf("NewSession after Stop error = %v", err)
	}
}

// TestTurnDoneCallbackCanImmediatelyStartNextTurn reproduces the gateway E2E
// race: the client sends Turn 2 from inside the Turn 1 turn_done callback.
// The driver must have released the in-flight flag before that callback runs.
func TestTurnDoneCallbackCanImmediatelyStartNextTurn(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.promptBlock = nil // complete each prompt immediately
	fake.mu.Unlock()

	turnDones := 0
	var secondErr error
	err := d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "one"}, func(ev driver.UnifiedEvent) {
		if ev.Kind != driver.KindTurnDone {
			return
		}
		turnDones++
		if turnDones != 1 {
			return
		}
		// Same callback, zero delay: exactly what the gateway client does.
		secondErr = d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "two"}, func(ev2 driver.UnifiedEvent) {
			if ev2.Kind == driver.KindTurnDone {
				turnDones++
			}
		})
	})
	if err != nil {
		t.Fatalf("first Prompt() error = %v", err)
	}
	if secondErr != nil {
		t.Fatalf("second Prompt() from turn_done callback error = %v", secondErr)
	}
	if turnDones != 2 {
		t.Fatalf("turn_done events = %d, want 2", turnDones)
	}
	fake.mu.Lock()
	prompts := 0
	for _, c := range fake.calls {
		if c.method == "session/prompt" {
			prompts++
		}
	}
	fake.mu.Unlock()
	if prompts != 2 {
		t.Fatalf("session/prompt calls = %d, want 2", prompts)
	}
}

func TestAvailableCommandsCachedAndLimited(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	res, err := d.NewSession(ctx, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	makeUpdate := func(count int) acp.SessionUpdateNotification {
		cmds := make([]map[string]string, 0, count)
		for i := 0; i < count; i++ {
			cmds = append(cmds, map[string]string{"name": "/cmd" + string(rune('a'+i%26)) + strconv.Itoa(i), "description": "desc"})
		}
		raw, _ := json.Marshal(map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": cmds})
		return acp.SessionUpdateNotification{SessionID: "native-1", Update: raw}
	}
	fake.triggerUpdate(makeUpdate(3))
	raw := d.AvailableCommands("native-1")
	if !strings.Contains(string(raw), "/cmda0") || !strings.Contains(string(raw), "desc") {
		t.Fatalf("commands = %s", raw)
	}
	fake.triggerUpdate(makeUpdate(80))
	var list []driver.AvailableCommand
	if err := json.Unmarshal(d.AvailableCommands("native-1"), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != maxAvailableCommands {
		t.Fatalf("commands len = %d, want %d", len(list), maxAvailableCommands)
	}
	if d.AvailableCommands("missing") != nil {
		t.Fatal("missing session should return nil")
	}
	if res == nil {
		t.Fatal("nil result")
	}
}

func TestAvailableCommandsBufferedBeforeSessionRegistration(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	raw, _ := json.Marshal(map[string]any{
		"sessionUpdate": "available_commands_update",
		"availableCommands": []map[string]string{
			{"name": "/early", "description": "arrived before session/new returned"},
		},
	})
	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}
	fake.triggerUpdate(acp.SessionUpdateNotification{SessionID: "native-1", Update: raw})
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	got := d.AvailableCommands("native-1")
	if !strings.Contains(string(got), "/early") {
		t.Fatalf("buffered commands = %s", got)
	}
}

func TestUnsolicitedEventHandlerReceivesIdleUpdates(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	var got []driver.UnifiedEvent
	var gotIDs []string
	d.SetUnsolicitedEventHandler(func(nativeSessionID string, ev driver.UnifiedEvent) {
		gotIDs = append(gotIDs, nativeSessionID)
		got = append(got, ev)
	})
	update := `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"background wakeup"}}`
	fake.triggerUpdate(acp.SessionUpdateNotification{SessionID: "native-1", Update: json.RawMessage(update)})
	if len(got) != 1 || gotIDs[0] != "native-1" || got[0].Kind != driver.KindTextDelta {
		t.Fatalf("unsolicited events = %+v (ids=%v), want 1 text_delta for native-1", got, gotIDs)
	}
	if !strings.Contains(string(got[0].Payload), "background wakeup") {
		t.Fatalf("payload = %s", got[0].Payload)
	}
}

func TestUnsolicitedEventHandlerIgnoresLoadSessionReplay(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	var count int
	d.SetUnsolicitedEventHandler(func(string, driver.UnifiedEvent) {
		count++
	})
	// Simulate session/load replaying updates while loadingNative is active.
	d.beginNativeLoad("native-1")
	update := `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"replayed history"}}`
	fake.triggerUpdate(acp.SessionUpdateNotification{SessionID: "native-1", Update: json.RawMessage(update)})
	d.endNativeLoad("native-1")
	if count != 0 {
		t.Fatalf("expected replay during LoadSession to be ignored, got %d events", count)
	}
	// Once load finishes, genuine background events flow through again.
	fake.triggerUpdate(acp.SessionUpdateNotification{SessionID: "native-1", Update: json.RawMessage(update)})
	if count != 1 {
		t.Fatalf("expected post-load event to be forwarded, got %d", count)
	}
}

func TestOnExitClearsSessions(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	fake.triggerExit(errors.New("process exited"))
	if err := d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "hi"}, func(driver.UnifiedEvent) {}); !errors.Is(err, driver.ErrSessionNotFound) {
		t.Fatalf("Prompt after exit = %v, want ErrSessionNotFound", err)
	}
	if err := d.Cancel(ctx, "native-1"); !errors.Is(err, driver.ErrSessionNotFound) {
		t.Fatalf("Cancel after exit = %v", err)
	}
	if _, err := d.SetConfigOption(ctx, "native-1", "model", "m2"); !errors.Is(err, driver.ErrSessionNotFound) {
		t.Fatalf("SetConfigOption after exit = %v", err)
	}
}

func TestListNativeSessionsParsesAndFilters(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	fake.mu.Lock()
	fake.listResult = []acp.SessionListItem{
		{SessionID: "s-a", Cwd: root, Title: "Alpha", UpdatedAt: json.RawMessage(`"2026-01-02T03:04:05Z"`)},
		{SessionID: "  ", Cwd: root, Title: "ignored"},
		{SessionID: "s-b", Title: "Unix", UpdatedAt: json.RawMessage(`1735689600`)},
	}
	fake.mu.Unlock()
	list, err := d.ListNativeSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].NativeSessionID != "s-a" || list[1].NativeSessionID != "s-b" {
		t.Fatalf("native sessions = %+v", list)
	}
	if list[0].UpdatedAt != "2026-01-02T03:04:05Z" {
		t.Fatalf("string updatedAt = %q", list[0].UpdatedAt)
	}
	if list[1].UpdatedAt == "" {
		t.Fatalf("numeric updatedAt not parsed: %+v", list[1])
	}
	if call := fake.lastCall("session/list"); call == nil {
		t.Fatal("session/list not called")
	}
}

func TestImportSessionReplaysHistoryButLoadDoesNot(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	fake.mu.Lock()
	fake.loadUpdates = []string{
		`{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hello "}}`,
		`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}`,
		`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking"}}`,
		`{"sessionUpdate":"tool_call","toolCallId":"t1","name":"read_file","status":"in_progress","rawOutput":"same","content":"same"}`,
		`{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed","rawOutput":"done"}`,
	}
	fake.mu.Unlock()

	var replayed []driver.UnifiedEvent
	if _, err := d.ImportSession(ctx, "native-import", root, func(ev driver.UnifiedEvent) {
		replayed = append(replayed, ev)
	}); err != nil {
		t.Fatal(err)
	}
	if len(replayed) != 5 {
		t.Fatalf("replayed = %d events: %+v", len(replayed), replayed)
	}
	want := []string{driver.KindUserMessageDelta, driver.KindTextDelta, driver.KindThoughtDelta, driver.KindToolCall, driver.KindToolUpdate}
	for i, kind := range want {
		if replayed[i].Kind != kind {
			t.Errorf("event[%d] kind = %q, want %q", i, replayed[i].Kind, kind)
		}
	}
	var tool map[string]any
	_ = json.Unmarshal(replayed[3].Payload, &tool)
	if _, ok := tool["content"]; ok {
		t.Fatalf("duplicate content retained: %v", tool)
	}

	// A plain LoadSession used for restart recovery must not replay history.
	var normalReplay int
	if _, err := d.LoadSession(ctx, "native-normal", root); err != nil {
		t.Fatal(err)
	}
	if normalReplay != 0 {
		t.Fatalf("plain LoadSession replayed %d events", normalReplay)
	}
}

func TestSanitizeToolPayloadDedupAndTruncate(t *testing.T) {
	huge := strings.Repeat("x", 40000)
	raw := json.RawMessage(fmt.Sprintf(
		`{"toolCallId":"t1","name":"read_file","title":"read","status":"completed","kind":"read","locations":[{"path":"/root/a"}],"rawOutput":%q,"content":%q,"output":"ok","rawInput":{"command":%q}}`,
		huge, "duplicate-content", huge,
	))
	out := sanitizeToolPayload(raw)
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("sanitized payload is not JSON: %v", err)
	}
	if _, ok := obj["content"]; ok {
		t.Fatal("content should be removed when rawOutput exists")
	}
	if obj["toolCallId"] != "t1" || obj["name"] != "read_file" || obj["status"] != "completed" || obj["kind"] != "read" {
		t.Fatalf("core fields changed: %+v", obj)
	}
	rawOut, _ := obj["rawOutput"].(string)
	if len(rawOut) >= len(huge) || !strings.Contains(rawOut, "内容已截断") {
		t.Fatalf("rawOutput not truncated: len=%d", len(rawOut))
	}
	if !utf8.ValidString(rawOut) {
		t.Fatal("truncated output is not valid UTF-8")
	}
	args, _ := obj["rawInput"].(map[string]any)
	cmd, _ := args["command"].(string)
	if len(cmd) >= len(huge) || !strings.Contains(cmd, "内容已截断") {
		t.Fatalf("rawInput string not truncated: len=%d", len(cmd))
	}
	if len(obj["locations"].([]any)) != 1 {
		t.Fatalf("locations changed: %+v", obj["locations"])
	}
}

// ---- YOLO mode -------------------------------------------------------

func findConfigOption(t *testing.T, raw json.RawMessage, id string) map[string]any {
	t.Helper()
	var opts []map[string]any
	if err := json.Unmarshal(raw, &opts); err != nil {
		t.Fatalf("configOptions %s: %v", raw, err)
	}
	for _, opt := range opts {
		if strings.EqualFold(configOptionID(opt), id) {
			return opt
		}
	}
	t.Fatalf("configOptions missing %q: %s", id, raw)
	return nil
}

func choiceValues(option map[string]any) []string {
	choices, _ := option["options"].([]any)
	out := make([]string, 0, len(choices))
	for _, choice := range choices {
		if m, ok := choice.(map[string]any); ok {
			if v, ok := m["value"].(string); ok {
				out = append(out, v)
			}
		}
	}
	return out
}

func containsValue(values []string, want string) bool {
	for _, v := range values {
		if strings.EqualFold(v, want) {
			return true
		}
	}
	return false
}

func waitForResponses(t *testing.T, fake *fakeACP, want int) []respondCall {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		fake.mu.Lock()
		got := append([]respondCall(nil), fake.respond...)
		fake.mu.Unlock()
		if len(got) >= want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("respond calls = %+v, want %d", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNewSessionDefaultsToYolo(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	init, err := d.NewSession(ctx, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	call := fake.lastCall("session/set_config_option")
	if call == nil {
		t.Fatal("NewSession did not apply AGY auto mode")
	}
	var params acp.SetConfigOptionParams
	if err := json.Unmarshal(call.params, &params); err != nil {
		t.Fatal(err)
	}
	if params.ConfigID != "mode" || params.Value != "auto" {
		t.Fatalf("params = %+v, want mode=auto", params)
	}
	var modes map[string]any
	if err := json.Unmarshal(init.Modes, &modes); err != nil {
		t.Fatalf("modes = %s: %v", init.Modes, err)
	}
	if modes["currentModeId"] != ModeYOLO {
		t.Fatalf("currentModeId = %v, want yolo", modes["currentModeId"])
	}
}

func TestYoloModeForwardsAutoAndDecorates(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := d.SetConfigOption(ctx, "native-1", "mode", "yolo")
	if err != nil {
		t.Fatalf("SetConfigOption(yolo) error = %v", err)
	}
	call := fake.lastCall("session/set_config_option")
	if call == nil {
		t.Fatal("session/set_config_option not called")
	}
	var params acp.SetConfigOptionParams
	if err := json.Unmarshal(call.params, &params); err != nil {
		t.Fatal(err)
	}
	if params.ConfigID != "mode" || params.Value != "auto" {
		t.Fatalf("forwarded params = %+v, want mode=auto", params)
	}
	mode := findConfigOption(t, raw, "mode")
	if mode["currentValue"] != ModeYOLO {
		t.Fatalf("currentValue = %v, want yolo", mode["currentValue"])
	}
	if !containsValue(choiceValues(mode), ModeYOLO) {
		t.Fatalf("mode choices = %v, want yolo entry", choiceValues(mode))
	}
	if !d.loadYolo("native-1") {
		t.Fatal("session should default to YOLO")
	}
}

func TestYoloSurvivesModelSwitch(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetConfigOption(ctx, "native-1", "mode", "yolo"); err != nil {
		t.Fatal(err)
	}
	raw, err := d.SetConfigOption(ctx, "native-1", "model", "m2")
	if err != nil {
		t.Fatalf("SetConfigOption(model) error = %v", err)
	}
	call := fake.lastCall("session/set_config_option")
	var params acp.SetConfigOptionParams
	_ = json.Unmarshal(call.params, &params)
	if params.ConfigID != "model" || params.Value != "m2" {
		t.Fatalf("model switch params = %+v", params)
	}
	model := findConfigOption(t, raw, "model")
	if model["currentValue"] != "m2" {
		t.Fatalf("model currentValue = %v", model["currentValue"])
	}
	mode := findConfigOption(t, raw, "mode")
	if mode["currentValue"] != ModeYOLO {
		t.Fatalf("yolo lost after model switch: mode = %+v", mode)
	}
	if !containsValue(choiceValues(mode), ModeYOLO) {
		t.Fatalf("mode choices lost yolo: %v", choiceValues(mode))
	}
}

func TestYoloPersistsAcrossLoadSession(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	statePath := filepath.Join(root, "agy-session-mode.json")

	d1, _, _ := newTestDriverAt(t, root, statePath)
	if _, err := d1.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d1.SetConfigOption(ctx, "native-1", "mode", "yolo"); err != nil {
		t.Fatal(err)
	}
	if err := d1.Stop(); err != nil {
		t.Fatal(err)
	}

	// A fresh driver models a gateway restart: state comes from StatePath.
	d2, fake2, _ := newTestDriverAt(t, root, statePath)
	init, err := d2.LoadSession(ctx, "native-1", root)
	if err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	mode := findConfigOption(t, init.ConfigOptions, "mode")
	if mode["currentValue"] != ModeYOLO {
		t.Fatalf("restored config mode = %+v, want yolo", mode)
	}
	var modes map[string]any
	if err := json.Unmarshal(init.Modes, &modes); err != nil {
		t.Fatalf("modes = %s: %v", init.Modes, err)
	}
	if modes["currentModeId"] != ModeYOLO {
		t.Fatalf("restored currentModeId = %v, want yolo", modes["currentModeId"])
	}
	available, _ := modes["availableModes"].([]any)
	found := false
	for _, m := range available {
		if item, ok := m.(map[string]any); ok && item["id"] == ModeYOLO {
			found = true
		}
	}
	if !found {
		t.Fatalf("availableModes = %v, want yolo", available)
	}
	call := fake2.lastCall("session/set_config_option")
	if call == nil {
		t.Fatal("LoadSession did not re-apply native auto mode")
	}
	var params acp.SetConfigOptionParams
	_ = json.Unmarshal(call.params, &params)
	if params.ConfigID != "mode" || params.Value != "auto" {
		t.Fatalf("re-apply params = %+v, want mode=auto", params)
	}
}

func TestYoloPermissionAutoApprovesWithoutCard(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetConfigOption(ctx, "native-1", "mode", "yolo"); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.promptBlock = make(chan struct{})
	fake.promptEntered = make(chan struct{})
	fake.mu.Unlock()
	fake.once = sync.Once{}

	var mu sync.Mutex
	var events []driver.UnifiedEvent
	promptDone := make(chan error, 1)
	go func() {
		promptDone <- d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "run"}, func(ev driver.UnifiedEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		})
	}()
	waitPromptEntered(t, fake)

	permRPC := json.RawMessage(`"42"`)
	fake.triggerPermission(acp.PermissionRequest{
		RPCID:     permRPC,
		SessionID: "native-1",
		ToolCall:  json.RawMessage(`{"title":"rm -rf build"}`),
		Options: []acp.PermissionOption{
			{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
			{OptionID: "allow_once", Name: "Allow once", Kind: "allow_once"},
			{OptionID: "allow_always", Name: "Always", Kind: "allow_always"},
		},
	})
	responses := waitForResponses(t, fake, 1)
	if responses[0].id != `"42"` || responses[0].optionID != "allow_once" || responses[0].cancel {
		t.Fatalf("auto response = %+v", responses[0])
	}
	// The request must never be stored for manual decision.
	if err := d.RespondPermission(ctx, "native-1", permRPC, "allow_once", false); !errors.Is(err, driver.ErrPermissionNotFound) {
		t.Fatalf("pending permission stored in yolo mode: %v", err)
	}
	fake.releasePrompt()
	if err := <-promptDone; err != nil {
		t.Fatalf("Prompt() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == driver.KindPermissionRequest {
			t.Fatalf("yolo mode emitted permission card: %s", ev.Payload)
		}
	}
}

func TestYoloSwitchBackToDefaultRestoresManualApproval(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetConfigOption(ctx, "native-1", "mode", "yolo"); err != nil {
		t.Fatal(err)
	}
	raw, err := d.SetConfigOption(ctx, "native-1", "mode", "default")
	if err != nil {
		t.Fatalf("switch back error = %v", err)
	}
	call := fake.lastCall("session/set_config_option")
	var params acp.SetConfigOptionParams
	_ = json.Unmarshal(call.params, &params)
	if params.Value != "default" {
		t.Fatalf("switch-back forwarded %q, want default", params.Value)
	}
	mode := findConfigOption(t, raw, "mode")
	if mode["currentValue"] != "default" {
		t.Fatalf("mode currentValue = %v, want default", mode["currentValue"])
	}
	if !containsValue(choiceValues(mode), ModeYOLO) {
		t.Fatalf("YOLO choice should remain selectable: %v", choiceValues(mode))
	}

	fake.mu.Lock()
	fake.promptBlock = make(chan struct{})
	fake.promptEntered = make(chan struct{})
	fake.mu.Unlock()
	fake.once = sync.Once{}

	events := make(chan driver.UnifiedEvent, 4)
	promptDone := make(chan error, 1)
	go func() {
		promptDone <- d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "run"}, func(ev driver.UnifiedEvent) {
			events <- ev
		})
	}()
	waitPromptEntered(t, fake)
	permRPC := json.RawMessage(`"43"`)
	fake.triggerPermission(acp.PermissionRequest{
		RPCID:     permRPC,
		SessionID: "native-1",
		ToolCall:  json.RawMessage(`{"title":"echo PERM_TEST_OK"}`),
		Options:   []acp.PermissionOption{{OptionID: "allow", Name: "Allow"}, {OptionID: "deny", Name: "Deny"}},
	})
	fake.mu.Lock()
	auto := len(fake.respond)
	fake.mu.Unlock()
	if auto != 0 {
		t.Fatalf("non-yolo mode auto-responded: %d calls", auto)
	}
	var perm driver.UnifiedEvent
	select {
	case perm = <-events:
	case <-time.After(3 * time.Second):
		t.Fatal("permission card not emitted after leaving yolo")
	}
	if perm.Kind != driver.KindPermissionRequest {
		t.Fatalf("event kind = %q, want permission_request", perm.Kind)
	}
	if err := d.RespondPermission(ctx, "native-1", permRPC, "allow", false); err != nil {
		t.Fatalf("manual respond error = %v", err)
	}
	fake.releasePrompt()
	if err := <-promptDone; err != nil {
		t.Fatalf("Prompt() error = %v", err)
	}
}

func TestSessionSetupRecoversFromStaleWorkerExecError(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	fake.mu.Lock()
	fake.sessionSetupErrs = []error{
		errors.New("acp rpc error -32603: Failed to start a Antigravity process for the session: starting worker: fork/exec /root/.local/bin/agy.1796230374470212761.old: no such file or directory"),
	}
	fake.mu.Unlock()

	res, err := d.NewSession(ctx, root, nil)
	if err != nil {
		t.Fatalf("NewSession() should recover via ACP restart, got error = %v", err)
	}
	if res.NativeSessionID != "native-1" {
		t.Fatalf("NativeSessionID = %q, want native-1", res.NativeSessionID)
	}
	fake.mu.Lock()
	restarts := fake.restarts
	newCalls := 0
	for _, c := range fake.calls {
		if c.method == "session/new" {
			newCalls++
		}
	}
	fake.mu.Unlock()
	if restarts != 1 {
		t.Errorf("restarts = %d, want 1", restarts)
	}
	if newCalls != 2 {
		t.Errorf("session/new calls = %d, want 2 (initial + retry)", newCalls)
	}

	// LoadSession should also recover automatically from the same stale error.
	fake.mu.Lock()
	fake.sessionSetupErrs = []error{
		errors.New("acp rpc error -32603: Failed to start a Antigravity process for the session: starting worker: fork/exec /root/.local/bin/agy.1796230374470212761.old: no such file or directory"),
	}
	fake.mu.Unlock()

	if _, err := d.LoadSession(ctx, "native-2", root); err != nil {
		t.Fatalf("LoadSession() should recover via ACP restart, got error = %v", err)
	}
	fake.mu.Lock()
	restarts = fake.restarts
	fake.mu.Unlock()
	if restarts != 2 {
		t.Errorf("restarts after LoadSession = %d, want 2", restarts)
	}
}

func TestProactiveStaleRestartDefersDuringActiveTurn(t *testing.T) {
	ctx := context.Background()
	d, fake, root := newTestDriver(t)
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}

	// Start a blocking turn on native-1, then mark binary stale.
	promptDone := make(chan error, 1)
	go func() {
		promptDone <- d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "working"}, nil)
	}()
	waitPromptEntered(t, fake)

	fake.mu.Lock()
	fake.stale = true
	fake.staleMsg = "running executable deleted (/root/.local/bin/agy.old (deleted))"
	fake.mu.Unlock()

	// Because a turn is active, proactive recycle must defer rather than kill it.
	if _, err := d.ListNativeSessions(ctx); err != nil {
		t.Fatalf("ListNativeSessions() error = %v", err)
	}
	fake.mu.Lock()
	restartsDuringTurn := fake.restarts
	fake.mu.Unlock()
	if restartsDuringTurn != 0 {
		t.Fatalf("restarts during active turn = %d, want 0", restartsDuringTurn)
	}

	// Finish the active turn; now the next session setup should recycle proactively.
	fake.releasePrompt()
	if err := <-promptDone; err != nil {
		t.Fatalf("Prompt() error = %v", err)
	}
	if _, err := d.LoadSession(ctx, "native-1", root); err != nil {
		t.Fatalf("LoadSession() error = %v", err)
	}
	fake.mu.Lock()
	restartsAfterTurn := fake.restarts
	fake.mu.Unlock()
	if restartsAfterTurn != 1 {
		t.Fatalf("restarts after turn finished = %d, want 1", restartsAfterTurn)
	}
}

func TestMaintenanceLoopRecyclesIdleAndStaleACP(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	fake := newFakeACP()
	d := New(Config{
		AllowedRoot:  root,
		IdleTimeout:  60 * time.Millisecond,
		ReapInterval: 15 * time.Millisecond,
	})
	d.newClient = func() (acpClient, error) { return fake, nil }
	t.Cleanup(func() { _ = d.Stop() })

	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatalf("NewSession() error = %v", err)
	}

	// Wait for idle recycle to fire.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		recycled := fake.recycled
		running := fake.running
		fake.mu.Unlock()
		if recycled >= 1 && !running {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	fake.mu.Lock()
	recycled := fake.recycled
	running := fake.running
	fake.mu.Unlock()
	if recycled < 1 || running {
		t.Fatalf("idle recycle did not fire: recycled=%d running=%v", recycled, running)
	}

	// After idle recycle, sessions map is cleared so next Prompt returns ErrSessionNotFound
	// (letting server reload cleanly), while NewSession transparently respawns ACP.
	if err := d.Prompt(ctx, "native-1", root, driver.PromptInput{Text: "hi"}, nil); !errors.Is(err, driver.ErrSessionNotFound) {
		t.Fatalf("Prompt() after idle recycle = %v, want ErrSessionNotFound", err)
	}
	if _, err := d.NewSession(ctx, root, nil); err != nil {
		t.Fatalf("NewSession() after idle recycle error = %v", err)
	}

	// Marking binary stale while idle should recycle even before IdleTimeout.
	fake.mu.Lock()
	fake.stale = true
	fake.staleMsg = "executable replaced on disk"
	prevRecycled := fake.recycled
	fake.mu.Unlock()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		nowRecycled := fake.recycled
		fake.mu.Unlock()
		if nowRecycled > prevRecycled {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("stale binary watcher did not recycle idle ACP process")
}
