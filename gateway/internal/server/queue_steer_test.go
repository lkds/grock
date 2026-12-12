package server

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

// ---- helpers -----------------------------------------------------------

// newCustomDriverEnv builds an HTTP test server around an arbitrary driver.
func newCustomDriverEnv(t *testing.T, drv driver.AgentDriver) *testEnv {
	t.Helper()
	root := t.TempDir()
	reg := driver.NewRegistry()
	if err := reg.Register(drv); err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory()
	srv := New(Config{
		Addr:        "127.0.0.1:0",
		AllowedRoot: root,
		DataDir:     t.TempDir(),
		Registry:    reg,
		Store:       st,
		Logger:      log.New(io.Discard, "", 0),
	})
	ts := httptest.NewServer(srv.Handler())
	env := &testEnv{srv: srv, ts: ts, root: root, st: st}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})
	return env
}

// newSQLiteQueueEnv builds the standard fake-driver env backed by SQLite so
// queue mutations are verified against durable storage.
func newSQLiteQueueEnv(t *testing.T) (*testEnv, *store.SQLite) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "grock.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	env := newTestEnvWithConfig(t, "", func(cfg *Config) { cfg.Store = st })
	return env, st
}

func (e *testEnv) createSessionWithDriver(t *testing.T, driverID string) sessionResponse {
	t.Helper()
	resp, data := e.do(t, http.MethodPost, "/api/sessions", map[string]any{"driverId": driverID, "cwd": e.root, "title": "T"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session status = %d body=%s", resp.StatusCode, data)
	}
	var sess sessionResponse
	if err := json.Unmarshal(data, &sess); err != nil {
		t.Fatal(err)
	}
	return sess
}

type queueBody struct {
	Accepted  bool                  `json:"accepted"`
	Queued    bool                  `json:"queued"`
	Mode      string                `json:"mode"`
	SessionID string                `json:"sessionId"`
	Deleted   bool                  `json:"deleted"`
	Resumed   bool                  `json:"resumed"`
	Paused    bool                  `json:"paused"`
	Item      store.QueuedMessage   `json:"item"`
	Items     []store.QueuedMessage `json:"items"`
}

func decodeQueueBody(t *testing.T, data []byte) queueBody {
	t.Helper()
	var q queueBody
	if err := json.Unmarshal(data, &q); err != nil {
		t.Fatalf("decode queue body: %v (%s)", err, data)
	}
	return q
}

func enqueuePrompt(t *testing.T, env *testEnv, sessionID, text string) store.QueuedMessage {
	t.Helper()
	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sessionID+"/prompt", map[string]any{"text": text})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("enqueue prompt status = %d body=%s", resp.StatusCode, data)
	}
	q := decodeQueueBody(t, data)
	if !q.Queued || q.Item.Text != text {
		t.Fatalf("prompt was not queued: %+v", q)
	}
	return q.Item
}

func countEventKind(events []store.Event, kind string) int {
	n := 0
	for _, ev := range events {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

func steeredUserMessages(events []store.Event) int {
	n := 0
	for _, ev := range events {
		if ev.Kind != kindUserMessage {
			continue
		}
		var p struct {
			Steered *bool `json:"steered"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err == nil && p.Steered != nil && *p.Steered {
			n++
		}
	}
	return n
}

func hasTextEvent(events []store.Event, want string) bool {
	for _, ev := range events {
		if ev.Kind == "text" {
			var p struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err == nil && p.Text == want {
				return true
			}
		}
	}
	return false
}

func readFrameUntil(t *testing.T, conn *websocket.Conn, pred func(wsFrame) bool) wsFrame {
	t.Helper()
	for i := 0; i < 200; i++ {
		f := readFrame(t, conn)
		if pred(f) {
			return f
		}
	}
	t.Fatal("frame not found")
	return wsFrame{}
}

func promptInputs(env *testEnv) []string {
	env.drv.mu.Lock()
	defer env.drv.mu.Unlock()
	out := make([]string, 0, len(env.drv.promptInputs))
	for _, in := range env.drv.promptInputs {
		out = append(out, in.Text)
	}
	return out
}

// ---- tests -------------------------------------------------------------

func TestQueueEditDeleteControlsNextTurn(t *testing.T) {
	env, st := newSQLiteQueueEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "block"
	env.drv.mu.Unlock()
	sess := env.createSession(t)
	conn := env.dialWS(t, sess.ID, "")

	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "first"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first prompt = %d %s", resp.StatusCode, data)
	}
	select {
	case <-env.drv.promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("prompt did not start")
	}

	second := enqueuePrompt(t, env, sess.ID, "second")
	third := enqueuePrompt(t, env, sess.ID, "third")

	// PATCH edits the waiting text and broadcasts queue_updated.
	resp, data = env.do(t, http.MethodPatch, "/api/sessions/"+sess.ID+"/queue/"+second.ID, map[string]any{"text": "second-edited"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch status = %d body=%s", resp.StatusCode, data)
	}
	patched := decodeQueueBody(t, data)
	if patched.Item.Text != "second-edited" || len(patched.Items) != 2 {
		t.Fatalf("patch body = %+v", patched)
	}
	frame := readFrameUntil(t, conn, func(f wsFrame) bool {
		if f.Type != "queue_updated" {
			return false
		}
		var p struct {
			Items []store.QueuedMessage `json:"items"`
		}
		_ = json.Unmarshal(f.Payload, &p)
		for _, it := range p.Items {
			if it.Text == "second-edited" {
				return true
			}
		}
		return false
	})
	_ = frame

	// The durable store already reflects the edit.
	durable, err := st.ListQueuedMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(durable) != 2 || durable[0].Text != "second-edited" || durable[1].ID != third.ID {
		t.Fatalf("sqlite queue after patch = %+v", durable)
	}

	// DELETE removes the third item.
	resp, data = env.do(t, http.MethodDelete, "/api/sessions/"+sess.ID+"/queue/"+third.ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d body=%s", resp.StatusCode, data)
	}
	deleted := decodeQueueBody(t, data)
	if !deleted.Deleted || len(deleted.Items) != 1 || deleted.Items[0].Text != "second-edited" {
		t.Fatalf("delete body = %+v", deleted)
	}
	durable, _ = st.ListQueuedMessages(context.Background(), sess.ID)
	if len(durable) != 1 {
		t.Fatalf("sqlite queue after delete = %+v", durable)
	}

	// The edited text is what actually runs next (FIFO head).
	env.drv.release()
	waitFor(t, 5*time.Second, "edited item to run", func() bool {
		inputs := promptInputs(env)
		if len(inputs) < 2 || inputs[1] != "second-edited" {
			return false
		}
		s, err := st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	durable, _ = st.ListQueuedMessages(context.Background(), sess.ID)
	if len(durable) != 0 {
		t.Fatalf("queue not drained: %+v", durable)
	}
}

// steerFake implements AgentDriver + SteerableDriver and reproduces agy's
// handoff: the first Prompt returns ErrTurnSteered once Steer takes over.
type steerFake struct {
	mu            sync.Mutex
	promptCalls   int
	steerCalls    int
	promptTexts   []string
	steerTexts    []string
	promptStarted chan struct{}
	steerStarted  chan struct{}
	steerSignal   chan struct{}
	steerRelease  chan struct{}
	promptReturn  chan error
	startOnce     sync.Once
	signalOnce    sync.Once
	steerOnce     sync.Once
}

func newSteerFake() *steerFake {
	return &steerFake{
		promptStarted: make(chan struct{}),
		steerStarted:  make(chan struct{}),
		steerSignal:   make(chan struct{}),
		steerRelease:  make(chan struct{}),
		promptReturn:  make(chan error, 4),
	}
}

func (d *steerFake) Info() driver.DriverInfo {
	return driver.DriverInfo{ID: "steerfake", Name: "Steer Fake", Protocol: "test", Available: true,
		Capabilities: driver.DriverCapabilities{SupportsCancel: true}}
}
func (d *steerFake) Start(context.Context) error { return nil }
func (d *steerFake) Stop() error                 { return nil }
func (d *steerFake) NewSession(context.Context, string, map[string]any) (*driver.SessionInitResult, error) {
	return &driver.SessionInitResult{NativeSessionID: "native-steer", ConfigOptions: json.RawMessage(`[]`)}, nil
}
func (d *steerFake) LoadSession(context.Context, string, string) (*driver.SessionInitResult, error) {
	return &driver.SessionInitResult{NativeSessionID: "native-steer", ConfigOptions: json.RawMessage(`[]`)}, nil
}
func (d *steerFake) SetConfigOption(context.Context, string, string, string) (json.RawMessage, error) {
	return json.RawMessage(`[]`), nil
}
func (d *steerFake) RespondPermission(context.Context, string, json.RawMessage, string, bool) error {
	return nil
}
func (d *steerFake) Cancel(context.Context, string) error { return nil }

func (d *steerFake) Prompt(ctx context.Context, _, _ string, input driver.PromptInput, emit func(driver.UnifiedEvent)) error {
	d.mu.Lock()
	d.promptCalls++
	d.promptTexts = append(d.promptTexts, input.Text)
	d.mu.Unlock()
	d.startOnce.Do(func() { close(d.promptStarted) })
	select {
	case <-d.steerSignal:
	case <-ctx.Done():
	}
	d.promptReturn <- driver.ErrTurnSteered
	return driver.ErrTurnSteered
}

func (d *steerFake) SupportsSteer() bool { return true }

func (d *steerFake) Steer(ctx context.Context, _, _ string, input driver.PromptInput, emit func(driver.UnifiedEvent)) error {
	d.mu.Lock()
	d.steerCalls++
	d.steerTexts = append(d.steerTexts, input.Text)
	d.mu.Unlock()
	d.steerOnce.Do(func() { close(d.steerStarted) })
	d.signalOnce.Do(func() { close(d.steerSignal) })
	select {
	case <-d.steerRelease:
	case <-ctx.Done():
		return ctx.Err()
	}
	emit(driver.Event(driver.KindTextDelta, map[string]string{"text": "steered-output"}))
	emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn", "usage": map[string]int{"totalTokens": 4}}))
	return nil
}

func TestNativeSteerHandsOffTurn(t *testing.T) {
	drv := newSteerFake()
	env := newCustomDriverEnv(t, drv)
	sess := env.createSessionWithDriver(t, "steerfake")

	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "first"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first prompt = %d %s", resp.StatusCode, data)
	}
	select {
	case <-drv.promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("prompt did not start")
	}

	item := enqueuePrompt(t, env, sess.ID, "please interject")
	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/queue/"+item.ID+"/steer", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("steer status = %d body=%s", resp.StatusCode, data)
	}
	if q := decodeQueueBody(t, data); q.Mode != "steered" {
		t.Fatalf("steer mode = %q", q.Mode)
	}
	select {
	case <-drv.steerStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("steer did not start")
	}

	// The superseded Prompt returns ErrTurnSteered.
	select {
	case err := <-drv.promptReturn:
		if err == nil {
			t.Fatal("superseded prompt returned nil")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("superseded prompt did not return")
	}

	// user_msg steered=true persisted, and no premature turn_done yet.
	waitFor(t, 2*time.Second, "steered user_msg", func() bool {
		events, err := env.st.ListEvents(context.Background(), sess.ID, 0, 500)
		return err == nil && steeredUserMessages(events) == 1
	})
	events, _ := env.st.ListEvents(context.Background(), sess.ID, 0, 500)
	if n := countEventKind(events, driver.KindTurnDone); n != 0 {
		t.Fatalf("premature turn_done count = %d (%+v)", n, events)
	}

	// Release the steered turn; exactly one final turn_done lands.
	close(drv.steerRelease)
	waitFor(t, 5*time.Second, "steer turn done", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	events, _ = env.st.ListEvents(context.Background(), sess.ID, 0, 500)
	if n := countEventKind(events, driver.KindTurnDone); n != 1 {
		t.Fatalf("turn_done count = %d (%+v)", n, events)
	}
	if !hasTextEvent(events, "steered-output") {
		t.Fatalf("steered text missing: %+v", events)
	}
	if steeredUserMessages(events) != 1 {
		t.Fatalf("steered user_msg count wrong: %+v", events)
	}
}

func TestFallbackSteerCancelsAndRunsAhead(t *testing.T) {
	env := newTestEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "block"
	env.drv.mu.Unlock()
	sess := env.createSession(t)

	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "first"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first prompt = %d %s", resp.StatusCode, data)
	}
	select {
	case <-env.drv.promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("prompt did not start")
	}

	enqueuePrompt(t, env, sess.ID, "queued-a")
	steerItem := enqueuePrompt(t, env, sess.ID, "steered-now")

	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/queue/"+steerItem.ID+"/steer", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("steer status = %d body=%s", resp.StatusCode, data)
	}
	if q := decodeQueueBody(t, data); q.Mode != "interrupt_and_run" {
		t.Fatalf("steer mode = %q, want interrupt_and_run", q.Mode)
	}
	env.drv.mu.Lock()
	cancels := env.drv.cancels
	env.drv.mu.Unlock()
	if cancels < 1 {
		t.Fatalf("driver Cancel calls = %d", cancels)
	}

	env.drv.release()
	waitFor(t, 5*time.Second, "queue drained", func() bool {
		inputs := promptInputs(env)
		if len(inputs) < 3 {
			return false
		}
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})

	got := promptInputs(env)
	want := []string{"first", "steered-now", "queued-a"}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("prompt order = %v, want %v", got, want)
	}
	events, _ := env.st.ListEvents(context.Background(), sess.ID, 0, 500)
	if steeredUserMessages(events) != 1 {
		t.Fatalf("fallback steered user_msg count wrong: %+v", events)
	}
}

func TestManualCancelPausesQueueThenResumeDrains(t *testing.T) {
	env := newTestEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "cancelable"
	env.drv.mu.Unlock()
	sess := env.createSession(t)

	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "first"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first prompt = %d %s", resp.StatusCode, data)
	}
	select {
	case <-env.drv.promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("prompt did not start")
	}

	enqueuePrompt(t, env, sess.ID, "q1")
	enqueuePrompt(t, env, sess.ID, "q2")

	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/cancel", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("cancel status = %d body=%s", resp.StatusCode, data)
	}

	waitFor(t, 5*time.Second, "paused queue after cancel", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		if err != nil || s.Status != store.StatusIdle {
			return false
		}
		resp, data := env.do(t, http.MethodGet, "/api/sessions/"+sess.ID+"/queue", nil)
		if resp.StatusCode != http.StatusOK {
			return false
		}
		q := decodeQueueBody(t, data)
		return q.Paused && len(q.Items) == 2
	})
	// Nothing else ran while paused.
	if got := promptInputs(env); len(got) != 1 {
		t.Fatalf("prompts ran while paused: %v", got)
	}

	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/queue/resume", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resume status = %d body=%s", resp.StatusCode, data)
	}
	if q := decodeQueueBody(t, data); !q.Resumed || q.Paused {
		t.Fatalf("resume body = %+v", q)
	}

	waitFor(t, 5*time.Second, "resume drains queue", func() bool {
		if len(promptInputs(env)) < 3 {
			return false
		}
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	got := promptInputs(env)
	want := []string{"first", "q1", "q2"}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("prompt order after resume = %v, want %v", got, want)
	}
	items, err := env.st.ListQueuedMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("queue not drained: %+v", items)
	}
}
