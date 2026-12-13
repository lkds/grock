package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

// companionScriptDriver is a deterministic AgentDriver used only by the
// companion tests. Its mode selects a scripted reply; every Prompt call is
// recorded so tests can inspect the wrapped envelope actually seen by a driver.
type companionScriptDriver struct {
	mu   sync.Mutex
	mode string
	root string

	inputs   []driver.PromptInput
	started  chan struct{}
	finished chan struct{}
	canceled chan struct{}
	cancelOn sync.Once

	nextNative int

	promptNotFound int
	loadErrs       int
	loadCalls      int
}

func newCompanionScriptDriver(root string) *companionScriptDriver {
	return &companionScriptDriver{
		mode:     "chat",
		root:     root,
		started:  make(chan struct{}, 32),
		finished: make(chan struct{}, 32),
		canceled: make(chan struct{}, 32),
	}
}

func (d *companionScriptDriver) setMode(mode string) {
	d.mu.Lock()
	d.mode = mode
	d.mu.Unlock()
}

// failNextPrompts makes the next n Prompt calls return ErrSessionNotFound
// without emitting any events, simulating an ACP idle/stale-binary recycle.
func (d *companionScriptDriver) failNextPrompts(n int) {
	d.mu.Lock()
	d.promptNotFound = n
	d.mu.Unlock()
}

// failNextLoads makes the next n LoadSession calls return ErrSessionNotFound,
// simulating a native session that is gone from disk.
func (d *companionScriptDriver) failNextLoads(n int) {
	d.mu.Lock()
	d.loadErrs = n
	d.mu.Unlock()
}

func (d *companionScriptDriver) loadSessionCalls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.loadCalls
}

func (d *companionScriptDriver) Info() driver.DriverInfo {
	return driver.DriverInfo{
		ID:        "agy",
		Name:      "Companion Test Agent",
		Protocol:  "test",
		Available: true,
		Capabilities: driver.DriverCapabilities{
			SupportsCancel:         true,
			SupportsResume:         true,
			SupportsImages:         true,
			SupportsConfigOptions:  true,
			InteractivePermissions: true,
		},
	}
}

func (d *companionScriptDriver) Start(context.Context) error { return nil }
func (d *companionScriptDriver) Stop() error                 { return nil }

func (d *companionScriptDriver) newNative() string {
	d.mu.Lock()
	d.nextNative++
	n := d.nextNative
	d.mu.Unlock()
	return fmt.Sprintf("companion-native-%d", n)
}

func (d *companionScriptDriver) NewSession(context.Context, string, map[string]any) (*driver.SessionInitResult, error) {
	return &driver.SessionInitResult{
		NativeSessionID: d.newNative(),
		ConfigOptions:   json.RawMessage(`[{"id":"model","currentValue":"m1"}]`),
	}, nil
}

func (d *companionScriptDriver) LoadSession(_ context.Context, nativeSessionID, _ string) (*driver.SessionInitResult, error) {
	d.mu.Lock()
	d.loadCalls++
	fail := d.loadErrs > 0
	if fail {
		d.loadErrs--
	}
	d.mu.Unlock()
	if fail {
		return nil, driver.ErrSessionNotFound
	}
	return &driver.SessionInitResult{NativeSessionID: nativeSessionID}, nil
}

func (d *companionScriptDriver) Prompt(ctx context.Context, _, _ string, input driver.PromptInput, emit func(driver.UnifiedEvent)) error {
	d.mu.Lock()
	mode := d.mode
	d.inputs = append(d.inputs, input)
	failNotFound := d.promptNotFound > 0
	if failNotFound {
		d.promptNotFound--
	}
	d.mu.Unlock()
	select {
	case d.started <- struct{}{}:
	default:
	}
	defer func() {
		select {
		case d.finished <- struct{}{}:
		default:
		}
	}()

	if failNotFound {
		return driver.ErrSessionNotFound
	}

	switch mode {
	case "silent":
		emit(driver.Event(driver.KindTextDelta, map[string]string{
			"text": "[[SILENT]]<companion_meta>{\"next_wakeup_minutes\":45,\"reason\":\"夜深了\",\"mood\":\"安静\"}</companion_meta>",
		}))
		emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn"}))
	case "speak":
		emit(driver.Event(driver.KindTextDelta, map[string]string{
			"text": "嘿，在忙吗？|||刚看到一个挺有意思的东西<companion_meta>{\"next_wakeup_minutes\":120,\"reason\":\"晚点继续\",\"mood\":\"兴奋\"}</companion_meta>",
		}))
		emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn"}))
	case "pulse_block":
		select {
		case <-ctx.Done():
			d.cancelOn.Do(func() { d.canceled <- struct{}{} })
			return ctx.Err()
		case <-time.After(10 * time.Second):
			return fmt.Errorf("pulse was not cancelled")
		}
	default: // "chat"
		// Split the hidden control tag across deltas so the stream filter must
		// hold back a partial "<companion_meta" without leaking it.
		emit(driver.Event(driver.KindTextDelta, map[string]string{
			"text": "别熬太晚，先喝口水。|||对了，明天那事我帮你记着。<companion_meta>",
		}))
		emit(driver.Event(driver.KindTextDelta, map[string]string{
			"text": "{\"next_wakeup_minutes\": 2, \"reason\": \"测试\", \"mood\": \"心疼你\"}</companion_meta>",
		}))
		emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn"}))
	}
	return nil
}

func (d *companionScriptDriver) Cancel(context.Context, string) error { return nil }

func (d *companionScriptDriver) SetConfigOption(_ context.Context, _, configID, value string) (json.RawMessage, error) {
	return json.RawMessage(fmt.Sprintf(`[{"id":%q,"currentValue":%q}]`, configID, value)), nil
}

func (d *companionScriptDriver) RespondPermission(context.Context, string, json.RawMessage, string, bool) error {
	return nil
}

func (d *companionScriptDriver) snapshotInputs() []driver.PromptInput {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]driver.PromptInput, len(d.inputs))
	copy(out, d.inputs)
	return out
}

type companionEnv struct {
	srv     *Server
	ts      *httptest.Server
	drv     *companionScriptDriver
	root    string
	dataDir string
	st      *store.Memory
}

func newCompanionEnv(t *testing.T) *companionEnv {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	drv := newCompanionScriptDriver(root)
	reg := driver.NewRegistry()
	if err := reg.Register(drv); err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory()
	srv := New(Config{
		Addr:        "127.0.0.1:0",
		AllowedRoot: root,
		DataDir:     dataDir,
		Registry:    reg,
		Store:       st,
		Logger:      log.New(io.Discard, "", 0),
	})
	ts := httptest.NewServer(srv.Handler())
	env := &companionEnv{srv: srv, ts: ts, drv: drv, root: root, dataDir: dataDir, st: st}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})
	return env
}

func (e *companionEnv) do(t *testing.T, method, path string, body any) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

type companionView struct {
	Profile  CompanionProfile         `json:"profile"`
	Session  sessionResponse          `json:"session"`
	PulseLog []CompanionPulseLogEntry `json:"pulseLog"`
}

func (e *companionEnv) getCompanion(t *testing.T) companionView {
	t.Helper()
	resp, data := e.do(t, http.MethodGet, "/api/companion", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/companion = %d body=%s", resp.StatusCode, data)
	}
	var out companionView
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *companionEnv) dialWSRaw(t *testing.T, sessionID string, query string) (*websocket.Conn, wsFrame) {
	t.Helper()
	url := "ws" + strings.TrimPrefix(e.ts.URL, "http") + "/ws?sessionId=" + sessionID + query
	conn, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("ws dial error = %v (status=%d)", err, status)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, readFrame(t, conn)
}

func (e *companionEnv) events(t *testing.T, sessionID string) []store.Event {
	t.Helper()
	resp, data := e.do(t, http.MethodGet, "/api/sessions/"+sessionID+"/events?limit=5000", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list events = %d body=%s", resp.StatusCode, data)
	}
	var out struct {
		Events []store.Event `json:"events"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out.Events
}

func waitCompanionSignal(t *testing.T, ch chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestCompanionInitializationSeedsBrainAndHidesSession(t *testing.T) {
	env := newCompanionEnv(t)
	view := env.getCompanion(t)

	if view.Profile.Name != "林澈" || view.Profile.AvatarText != "澈" {
		t.Fatalf("default profile = %+v", view.Profile)
	}
	if !view.Profile.ProactiveEnabled || view.Profile.Preset != "friend" || view.Profile.MaxDailyPulses != 12 {
		t.Fatalf("unexpected defaults: %+v", view.Profile)
	}
	if view.Session.ID != CompanionSessionID {
		t.Fatalf("session id = %q want %q", view.Session.ID, CompanionSessionID)
	}
	if view.Session.Status != store.StatusIdle {
		t.Fatalf("session status = %q", view.Session.Status)
	}

	for _, name := range []string{"profile.json", "SOUL.md", "USER.md", "MEMORY.md", "MOOD.md", "KNOWLEDGE.md", "LESSONS.md"} {
		if _, err := os.Stat(filepath.Join(env.dataDir, "companion", name)); err != nil {
			t.Fatalf("missing brain file %s: %v", name, err)
		}
	}

	// Create a normal workbench session, then prove the companion is hidden.
	resp, data := env.do(t, http.MethodPost, "/api/sessions", map[string]any{
		"driverId": "agy", "cwd": env.root, "title": "Workbench Project",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session = %d body=%s", resp.StatusCode, data)
	}
	resp, data = env.do(t, http.MethodGet, "/api/sessions", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list sessions = %d", resp.StatusCode)
	}
	var list struct {
		Sessions []sessionResponse `json:"sessions"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Sessions) != 1 {
		t.Fatalf("workbench sessions = %d (%+v), want exactly 1", len(list.Sessions), list.Sessions)
	}
	for _, sess := range list.Sessions {
		if sess.ID == CompanionSessionID {
			t.Fatalf("companion leaked into workbench session list")
		}
	}
}

func TestCompanionProfileMemoryAPIs(t *testing.T) {
	env := newCompanionEnv(t)
	env.getCompanion(t)

	resp, data := env.do(t, http.MethodGet, "/api/companion/memory", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET memory = %d body=%s", resp.StatusCode, data)
	}
	var mem struct {
		Files []CompanionMindFile `json:"files"`
		Soul  CompanionMindFile   `json:"soul"`
	}
	if err := json.Unmarshal(data, &mem); err != nil {
		t.Fatal(err)
	}
	if len(mem.Files) != 6 {
		t.Fatalf("memory files = %d, want 6", len(mem.Files))
	}
	if mem.Soul.Filename != "SOUL.md" || !strings.Contains(mem.Soul.Content, "灵魂") {
		t.Fatalf("unexpected soul file: %+v", mem.Soul)
	}

	// Write one mind file.
	resp, data = env.do(t, http.MethodPut, "/api/companion/memory/soul", map[string]any{
		"content": "# 我改过的灵魂\n\n温柔但要有主见。",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT memory = %d body=%s", resp.StatusCode, data)
	}
	var saved struct {
		File CompanionMindFile `json:"file"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(saved.File.Content, "我改过的灵魂") {
		t.Fatalf("saved content = %q", saved.File.Content)
	}
	resp, data = env.do(t, http.MethodGet, "/api/companion/memory", nil)
	if resp.StatusCode != http.StatusOK || !bytes.Contains(data, []byte("我改过的灵魂")) {
		t.Fatalf("GET memory after write = %d body=%s", resp.StatusCode, data)
	}

	// Update profile and apply the butler preset, which rewrites SOUL.md.
	resp, data = env.do(t, http.MethodPut, "/api/companion/profile", map[string]any{
		"name":             "小澈",
		"avatarText":       "小",
		"avatarAccent":     "violet",
		"preset":           "butler",
		"applyPreset":      true,
		"proactiveEnabled": false,
		"showInternals":    true,
		"maxDailyPulses":   99,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT profile = %d body=%s", resp.StatusCode, data)
	}
	var prof struct {
		Profile CompanionProfile `json:"profile"`
	}
	if err := json.Unmarshal(data, &prof); err != nil {
		t.Fatal(err)
	}
	if prof.Profile.Name != "小澈" || prof.Profile.AvatarAccent != "violet" || prof.Profile.Preset != "butler" {
		t.Fatalf("updated profile = %+v", prof.Profile)
	}
	if prof.Profile.MaxDailyPulses != 48 {
		t.Fatalf("maxDailyPulses clamp = %d, want 48", prof.Profile.MaxDailyPulses)
	}
	if prof.Profile.ProactiveEnabled || !prof.Profile.ShowInternals {
		t.Fatalf("boolean updates not applied: %+v", prof.Profile)
	}

	resp, data = env.do(t, http.MethodGet, "/api/companion/memory", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET memory = %d", resp.StatusCode)
	}
	if err := json.Unmarshal(data, &mem); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mem.Soul.Content, "我改过的灵魂") || !strings.Contains(mem.Soul.Content, "幕僚") {
		t.Fatalf("butler preset did not rewrite SOUL.md: %q", mem.Soul.Content)
	}

	// Unknown keys are 404 and invalid enums are 400.
	if resp, _ := env.do(t, http.MethodPut, "/api/companion/memory/nope", map[string]any{"content": "x"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown memory key status = %d", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodPut, "/api/companion/profile", map[string]any{"preset": "wizard"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid preset status = %d", resp.StatusCode)
	}
}

func TestCompanionInteractiveChatWrapsAndStripsMeta(t *testing.T) {
	env := newCompanionEnv(t)
	env.getCompanion(t)
	env.drv.setMode("chat")

	// Subscribe to the companion stream so we can assert no raw meta flashes.
	conn, _ := env.dialWSRaw(t, CompanionSessionID, "")

	resp, data := env.do(t, http.MethodPost, "/api/sessions/companion_main/prompt", map[string]any{
		"text": "今天有点累",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d body=%s", resp.StatusCode, data)
	}
	waitCompanionSignal(t, env.drv.finished, "interactive turn")

	// The driver must have received the rich envelope, not the raw text.
	inputs := env.drv.snapshotInputs()
	if len(inputs) == 0 {
		t.Fatal("driver received no prompt")
	}
	envelope := inputs[len(inputs)-1].Text
	if !strings.Contains(envelope, "Grock Companion") || !strings.Contains(envelope, "今天有点累") {
		t.Fatalf("driver envelope missing companion context: %q", envelope)
	}
	if envelope == "今天有点累" {
		t.Fatal("driver received raw user text instead of the companion envelope")
	}

	// Wait until the assistant turn is fully persisted.
	deadline := time.Now().Add(3 * time.Second)
	var events []store.Event
	for {
		events = env.events(t, CompanionSessionID)
		var text string
		for _, ev := range events {
			if ev.Kind == "text" {
				var p struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				text += p.Text
			}
		}
		if strings.Contains(text, "别熬太晚") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("assistant text never persisted; events=%+v", events)
		}
		time.Sleep(20 * time.Millisecond)
	}

	var userText, assistantText string
	for _, ev := range events {
		switch ev.Kind {
		case "user_msg":
			var p struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			userText += p.Text
			if strings.Contains(p.Text, "Grock Companion") || strings.Contains(p.Text, "<companion_meta") {
				t.Fatalf("user_msg was wrapped/stained: %q", p.Text)
			}
		case "text":
			var p struct {
				Text      string `json:"text"`
				Proactive bool   `json:"proactive"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			if !p.Proactive {
				assistantText += p.Text
			}
		}
	}
	if userText != "今天有点累" {
		t.Fatalf("persisted user text = %q, want raw text", userText)
	}
	if !strings.Contains(assistantText, "先喝口水") {
		t.Fatalf("assistant text = %q", assistantText)
	}
	if strings.Contains(assistantText, "companion_meta") {
		t.Fatalf("persisted assistant text leaked meta: %q", assistantText)
	}

	// Streamed deltas must also be clean.
	var streamed strings.Builder
	for i := 0; i < 80; i++ {
		frame := readFrame(t, conn)
		if frame.Type == "delta" && frame.Kind == driver.KindTextDelta {
			var p struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(frame.Payload, &p)
			streamed.WriteString(p.Text)
			if strings.Contains(p.Text, "<companion_meta") {
				t.Fatalf("streamed delta leaked meta tag: %q", p.Text)
			}
		}
		if frame.Type == "turn_done" {
			break
		}
	}
	if !strings.Contains(streamed.String(), "先喝口水") {
		t.Fatalf("streamed text = %q", streamed.String())
	}
	if strings.Contains(streamed.String(), "companion_meta") {
		t.Fatalf("streamed text leaked meta: %q", streamed.String())
	}

	// Meta updates mood and schedules with the 10-minute safety clamp.
	view := env.getCompanion(t)
	if view.Profile.Mood != "心疼你" {
		t.Fatalf("mood = %q", view.Profile.Mood)
	}
	next, err := time.Parse(time.RFC3339, view.Profile.NextWakeupAt)
	if err != nil {
		t.Fatalf("nextWakeupAt %q: %v", view.Profile.NextWakeupAt, err)
	}
	if d := time.Until(next); d < 9*time.Minute || d > 11*time.Minute {
		t.Fatalf("nextWakeupAt clamp = %v, want ~10m", d)
	}
	if view.Profile.NextWakeupReason != "测试" {
		t.Fatalf("nextWakeupReason = %q", view.Profile.NextWakeupReason)
	}
	if !strings.HasPrefix(view.Profile.LastMessagePreview, "别熬太晚") {
		t.Fatalf("lastMessagePreview = %q", view.Profile.LastMessagePreview)
	}
}

func TestCompanionSilentPulse(t *testing.T) {
	env := newCompanionEnv(t)
	env.getCompanion(t)
	env.drv.setMode("silent")

	resp, data := env.do(t, http.MethodPost, "/api/companion/pulse?sync=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pulse = %d body=%s", resp.StatusCode, data)
	}
	var out struct {
		Outcome string           `json:"outcome"`
		Message string           `json:"message"`
		Profile CompanionProfile `json:"profile"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Outcome != "silent" || out.Message != "" {
		t.Fatalf("pulse outcome=%q message=%q", out.Outcome, out.Message)
	}

	// Zero chat events: a silent pulse must be invisible.
	for _, ev := range env.events(t, CompanionSessionID) {
		if ev.Kind == "text" {
			t.Fatalf("silent pulse persisted a text event: %s", string(ev.Payload))
		}
	}

	view := env.getCompanion(t)
	if view.Profile.DailyPulseCount != 1 {
		t.Fatalf("dailyPulseCount = %d, want 1", view.Profile.DailyPulseCount)
	}
	next, err := time.Parse(time.RFC3339, view.Profile.NextWakeupAt)
	if err != nil || time.Until(next) < 40*time.Minute {
		t.Fatalf("nextWakeupAt = %q (err=%v)", view.Profile.NextWakeupAt, err)
	}
	if view.Profile.Mood != "安静" {
		t.Fatalf("mood = %q", view.Profile.Mood)
	}
	if len(view.PulseLog) == 0 || view.PulseLog[len(view.PulseLog)-1].Outcome != "silent" {
		t.Fatalf("pulse log = %+v", view.PulseLog)
	}
	raw, err := os.ReadFile(filepath.Join(env.dataDir, "companion", "pulse_log.jsonl"))
	if err != nil || !strings.Contains(string(raw), `"outcome":"silent"`) {
		t.Fatalf("pulse_log.jsonl = %q err=%v", string(raw), err)
	}
}

func TestCompanionPulsePromptLateNightDoesNotClaimDaytime(t *testing.T) {
	env := newCompanionEnv(t)
	env.getCompanion(t)
	profile, err := env.srv.loadCompanionProfile()
	if err != nil {
		t.Fatal(err)
	}
	profile.UnansweredProactiveCount = 0
	sess := store.Session{ID: CompanionSessionID}

	late := env.srv.companionPulsePrompt(profile, sess, time.Date(2026, 12, 13, 2, 30, 0, 0, companionTZ))
	if strings.Contains(late, "正常清醒时段") {
		t.Fatalf("02:30 pulse prompt still claims normal waking hours:\n%s", late)
	}
	if !strings.Contains(late, "优先用 `[[SILENT]]`") {
		t.Fatalf("02:30 pulse prompt missing late-night quiet guidance:\n%s", late)
	}

	day := env.srv.companionPulsePrompt(profile, sess, time.Date(2026, 12, 13, 14, 30, 0, 0, companionTZ))
	if !strings.Contains(day, "正常清醒时段") {
		t.Fatalf("14:30 pulse prompt missing daytime wording:\n%s", day)
	}
}

func TestCompanionSpeakingPulseAndRead(t *testing.T) {
	env := newCompanionEnv(t)
	env.getCompanion(t)
	env.drv.setMode("speak")

	resp, data := env.do(t, http.MethodPost, "/api/companion/pulse?sync=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pulse = %d body=%s", resp.StatusCode, data)
	}
	var out struct {
		Outcome string `json:"outcome"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Outcome != "sent" || !strings.Contains(out.Message, "嘿，在忙吗") {
		t.Fatalf("pulse outcome=%q message=%q", out.Outcome, out.Message)
	}

	var proactive string
	for _, ev := range env.events(t, CompanionSessionID) {
		if ev.Kind != "text" {
			continue
		}
		var p struct {
			Text      string `json:"text"`
			Proactive bool   `json:"proactive"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		if p.Proactive {
			proactive = p.Text
			if strings.Contains(p.Text, "companion_meta") {
				t.Fatalf("proactive message leaked meta: %q", p.Text)
			}
		}
	}
	if !strings.Contains(proactive, "嘿，在忙吗") {
		t.Fatalf("proactive message = %q", proactive)
	}

	view := env.getCompanion(t)
	if view.Profile.UnreadCount != 1 || view.Profile.UnansweredProactiveCount != 1 {
		t.Fatalf("counters = unread %d unanswered %d", view.Profile.UnreadCount, view.Profile.UnansweredProactiveCount)
	}
	if view.Profile.LastProactiveAt == "" {
		t.Fatal("LastProactiveAt not stamped")
	}

	resp, data = env.do(t, http.MethodPost, "/api/companion/read", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read = %d body=%s", resp.StatusCode, data)
	}
	var read struct {
		OK          bool `json:"ok"`
		UnreadCount int  `json:"unreadCount"`
	}
	if err := json.Unmarshal(data, &read); err != nil {
		t.Fatal(err)
	}
	if !read.OK || read.UnreadCount != 0 {
		t.Fatalf("read response = %+v", read)
	}
	if view := env.getCompanion(t); view.Profile.UnreadCount != 0 {
		t.Fatalf("unread after read = %d", view.Profile.UnreadCount)
	}
}

func TestCompanionPulseRecoversAfterACPRecycle(t *testing.T) {
	env := newCompanionEnv(t)
	env.getCompanion(t)
	before, err := env.st.GetSession(context.Background(), CompanionSessionID)
	if err != nil {
		t.Fatal(err)
	}

	// The native session is still marked loaded, but the recycled ACP process
	// no longer knows it: the first Prompt reports session-not-found.
	env.drv.setMode("speak")
	env.drv.failNextPrompts(1)

	resp, data := env.do(t, http.MethodPost, "/api/companion/pulse?sync=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pulse = %d body=%s", resp.StatusCode, data)
	}
	var out struct {
		Outcome string `json:"outcome"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Outcome != "sent" || !strings.Contains(out.Message, "嘿，在忙吗") {
		t.Fatalf("pulse outcome=%q message=%q", out.Outcome, out.Message)
	}
	if got := env.drv.loadSessionCalls(); got != 1 {
		t.Fatalf("LoadSession calls = %d, want 1", got)
	}
	if inputs := env.drv.snapshotInputs(); len(inputs) != 2 {
		t.Fatalf("Prompt inputs = %d, want failed attempt + clean retry", len(inputs))
	}
	after, err := env.st.GetSession(context.Background(), CompanionSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if after.NativeSessionID != before.NativeSessionID {
		t.Fatalf("native session changed on reload: %q -> %q", before.NativeSessionID, after.NativeSessionID)
	}
	view := env.getCompanion(t)
	if len(view.PulseLog) == 0 || view.PulseLog[len(view.PulseLog)-1].Outcome != "sent" {
		t.Fatalf("pulse log = %+v", view.PulseLog)
	}
}

func TestCompanionPulseRebuildsSessionWhenLoadFails(t *testing.T) {
	env := newCompanionEnv(t)
	env.getCompanion(t)
	before, err := env.st.GetSession(context.Background(), CompanionSessionID)
	if err != nil {
		t.Fatal(err)
	}

	// Both the in-memory session and its on-disk copy are gone: Prompt and
	// LoadSession both report ErrSessionNotFound.
	env.drv.setMode("speak")
	env.drv.failNextPrompts(1)
	env.drv.failNextLoads(1)

	resp, data := env.do(t, http.MethodPost, "/api/companion/pulse?sync=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pulse = %d body=%s", resp.StatusCode, data)
	}
	var out struct {
		Outcome string `json:"outcome"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Outcome != "sent" || !strings.Contains(out.Message, "嘿，在忙吗") {
		t.Fatalf("pulse outcome=%q message=%q", out.Outcome, out.Message)
	}
	if got := env.drv.loadSessionCalls(); got != 1 {
		t.Fatalf("LoadSession calls = %d, want 1", got)
	}
	after, err := env.st.GetSession(context.Background(), CompanionSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if after.NativeSessionID == "" || after.NativeSessionID == before.NativeSessionID {
		t.Fatalf("native session not rebuilt: %q -> %q", before.NativeSessionID, after.NativeSessionID)
	}
	if inputs := env.drv.snapshotInputs(); len(inputs) != 2 {
		t.Fatalf("Prompt inputs = %d, want failed attempt + clean retry", len(inputs))
	}
	view := env.getCompanion(t)
	if len(view.PulseLog) == 0 || view.PulseLog[len(view.PulseLog)-1].Outcome != "sent" {
		t.Fatalf("pulse log = %+v", view.PulseLog)
	}
	for _, entry := range view.PulseLog {
		if entry.Outcome == "error" {
			t.Fatalf("pulse unexpectedly logged an infrastructure error: %+v", entry)
		}
	}
}

func TestCompanionUserMessageCancelsSilentPulse(t *testing.T) {
	env := newCompanionEnv(t)
	env.getCompanion(t)
	env.drv.setMode("pulse_block")

	resp, data := env.do(t, http.MethodPost, "/api/companion/pulse", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("async pulse = %d body=%s", resp.StatusCode, data)
	}
	waitCompanionSignal(t, env.drv.started, "pulse to start")

	// The user comes back while the pulse is thinking: it must be cancelled
	// and their turn gets priority.
	env.drv.setMode("chat")
	resp, data = env.do(t, http.MethodPost, "/api/sessions/companion_main/prompt", map[string]any{
		"text": "我回来啦",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("user prompt = %d body=%s", resp.StatusCode, data)
	}
	waitCompanionSignal(t, env.drv.canceled, "pulse cancellation")
	waitCompanionSignal(t, env.drv.finished, "pulse to finish")
	waitCompanionSignal(t, env.drv.finished, "user turn")

	inputs := env.drv.snapshotInputs()
	if len(inputs) < 2 {
		t.Fatalf("driver inputs = %d, want pulse + user turn", len(inputs))
	}
	if !strings.Contains(inputs[len(inputs)-1].Text, "我回来啦") {
		t.Fatalf("user turn did not reach driver: %q", inputs[len(inputs)-1].Text)
	}

	var user, proactive, assistant string
	for _, ev := range env.events(t, CompanionSessionID) {
		switch ev.Kind {
		case "user_msg":
			var p struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			user += p.Text
		case "text":
			var p struct {
				Text      string `json:"text"`
				Proactive bool   `json:"proactive"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			if p.Proactive {
				proactive += p.Text
			} else {
				assistant += p.Text
			}
		}
	}
	if !strings.Contains(user, "我回来啦") {
		t.Fatalf("user_msg = %q", user)
	}
	if proactive != "" {
		t.Fatalf("cancelled pulse still wrote a proactive message: %q", proactive)
	}
	if !strings.Contains(assistant, "先喝口水") {
		t.Fatalf("user turn assistant text = %q", assistant)
	}
	if view := env.getCompanion(t); view.Profile.UnreadCount != 0 || view.Profile.UnansweredProactiveCount != 0 {
		t.Fatalf("user activity did not clear counters: %+v", view.Profile)
	}
}

func (e *companionEnv) waitCompanionIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		sess, err := e.st.GetSession(ctx, CompanionSessionID)
		cancel()
		if err == nil && sess.Status == store.StatusIdle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("companion session never became idle; last status=%q err=%v", sess.Status, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *companionEnv) sendCompanionPrompt(t *testing.T, body map[string]any) string {
	t.Helper()
	resp, data := e.do(t, http.MethodPost, "/api/sessions/companion_main/prompt", body)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d body=%s", resp.StatusCode, data)
	}
	waitCompanionSignal(t, e.drv.finished, "interactive turn")
	e.waitCompanionIdle(t)
	inputs := e.drv.snapshotInputs()
	if len(inputs) == 0 {
		t.Fatal("driver received no prompt")
	}
	return inputs[len(inputs)-1].Text
}

func TestCompanionFollowUpUsesSlimContextAndEditsReinject(t *testing.T) {
	env := newCompanionEnv(t)
	env.getCompanion(t)
	env.drv.setMode("chat")

	// Turn 1 seeds the live native session with the full snapshot.
	first := env.sendCompanionPrompt(t, map[string]any{"text": "在干嘛"})
	if !strings.Contains(first, "SOUL.md 快照") || !strings.Contains(first, "你的大脑目录") {
		t.Fatalf("first turn missing full companion context: %q", first)
	}
	if !strings.Contains(first, "时间仅作参考") {
		t.Fatalf("first turn missing quiet time guidance: %q", first)
	}

	// Turn 2 on the same live session is whisper-light, not a full re-dump.
	second := env.sendCompanionPrompt(t, map[string]any{"text": "随便聊聊"})
	if strings.Contains(second, "SOUL.md 快照") || strings.Contains(second, "你的大脑目录") {
		t.Fatalf("follow-up turn re-injected the full snapshot: %q", second)
	}
	if !strings.Contains(second, "保持简短自然微信口吻") {
		t.Fatalf("follow-up turn missing slim wrapper: %q", second)
	}
	if !strings.Contains(second, "随便聊聊") || !strings.HasPrefix(second, "[") {
		t.Fatalf("slim wrapper should start with [time] and keep raw text: %q", second)
	}

	// An image-only follow-up must not leave an awkward blank user line.
	imageTurn := env.sendCompanionPrompt(t, map[string]any{
		"text": "",
		"attachments": []map[string]any{{
			"path":     "/tmp/pool-table.jpg",
			"mimeType": "image/jpeg",
			"name":     "pool-table.jpg",
		}},
	})
	if !strings.Contains(imageTurn, "[发来一张图片]") {
		t.Fatalf("image-only follow-up missing natural placeholder: %q", imageTurn)
	}

	// Editing SOUL.md invalidates the seed: the next turn gets the full context
	// again so the new personality actually reaches the live native session.
	resp, data := env.do(t, http.MethodPut, "/api/companion/memory/soul", map[string]any{
		"content": "# 新灵魂\n\n别端着，话少一点。",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT memory = %d body=%s", resp.StatusCode, data)
	}
	third := env.sendCompanionPrompt(t, map[string]any{"text": "那现在呢"})
	if !strings.Contains(third, "SOUL.md 快照") || !strings.Contains(third, "新灵魂") {
		t.Fatalf("SOUL.md edit did not trigger re-injection: %q", third)
	}
}

func TestCompanionResetContextKeepsHistoryAndReseeds(t *testing.T) {
	env := newCompanionEnv(t)
	env.getCompanion(t)
	env.drv.setMode("chat")

	first := env.sendCompanionPrompt(t, map[string]any{"text": "今天有点累"})
	if !strings.Contains(first, "SOUL.md 快照") {
		t.Fatalf("first turn missing full context: %q", first)
	}
	before := env.getCompanion(t)
	if strings.TrimSpace(before.Session.NativeSessionID) == "" {
		t.Fatal("expected a native session before reset")
	}
	eventsBefore := len(env.events(t, CompanionSessionID))

	resp, data := env.do(t, http.MethodPost, "/api/companion/reset-context", map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset-context = %d body=%s", resp.StatusCode, data)
	}
	var out struct {
		OK    bool `json:"ok"`
		Reset bool `json:"reset"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || !out.Reset {
		t.Fatalf("reset-context response = %s", data)
	}

	after := env.getCompanion(t)
	if after.Session.NativeSessionID != "" {
		t.Fatalf("native session id still set after reset: %q", after.Session.NativeSessionID)
	}
	if got := len(env.events(t, CompanionSessionID)); got != eventsBefore {
		t.Fatalf("reset-context changed chat history: %d -> %d events", eventsBefore, got)
	}
	// Mind files are preserved.
	memResp, memData := env.do(t, http.MethodGet, "/api/companion/memory", nil)
	if memResp.StatusCode != http.StatusOK || !bytes.Contains(memData, []byte("灵魂")) {
		t.Fatalf("mind files missing after reset: %d body=%s", memResp.StatusCode, memData)
	}

	// The next turn spawns a fresh native session and seeds full context again.
	second := env.sendCompanionPrompt(t, map[string]any{"text": "重新开始"})
	if !strings.Contains(second, "SOUL.md 快照") {
		t.Fatalf("turn after reset did not re-seed full context: %q", second)
	}
	view := env.getCompanion(t)
	if strings.TrimSpace(view.Session.NativeSessionID) == "" {
		t.Fatal("expected a new native session after reset + next turn")
	}
	if view.Session.NativeSessionID == before.Session.NativeSessionID {
		t.Fatalf("native session was reused after reset: %q", view.Session.NativeSessionID)
	}
}
