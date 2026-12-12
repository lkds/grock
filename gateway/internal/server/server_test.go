package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

type fakeRespond struct {
	rpcID    string
	optionID string
	cancel   bool
}

type fakeDriver struct {
	mu   sync.Mutex
	mode string
	root string

	promptStarted    chan struct{}
	promptStartedOne sync.Once
	promptRelease    chan struct{}
	permDecided      chan struct{}
	permDecidedOne   sync.Once

	responds     []fakeRespond
	cancels      int
	loadCalls    int
	configCalls  []string
	promptCalls  int
	promptInput  driver.PromptInput
	promptInputs []driver.PromptInput
	commands     json.RawMessage

	cancelCh   chan struct{}
	cancelOnce sync.Once
}

func newFakeDriver(mode, root string) *fakeDriver {
	return &fakeDriver{
		mode:          mode,
		root:          root,
		promptStarted: make(chan struct{}),
		promptRelease: make(chan struct{}),
		permDecided:   make(chan struct{}),
		cancelCh:      make(chan struct{}),
	}
}

func (f *fakeDriver) Info() driver.DriverInfo {
	return driver.DriverInfo{
		ID:        "fake",
		Name:      "Fake Agent",
		Protocol:  "test",
		Available: true,
		Capabilities: driver.DriverCapabilities{
			InteractivePermissions: true,
			SupportsCancel:         true,
			SupportsResume:         true,
			SupportsImages:         true,
			SupportsConfigOptions:  true,
		},
	}
}

func (f *fakeDriver) Start(context.Context) error { return nil }
func (f *fakeDriver) Stop() error                 { return nil }

func (f *fakeDriver) NewSession(context.Context, string, map[string]any) (*driver.SessionInitResult, error) {
	return &driver.SessionInitResult{
		NativeSessionID: "native-1",
		Models:          json.RawMessage(`{"availableModels":[{"modelId":"m1"}],"currentModelId":"m1"}`),
		Modes:           json.RawMessage(`{"currentModeId":"default"}`),
		ConfigOptions:   json.RawMessage(`[{"id":"model","currentValue":"m1"}]`),
	}, nil
}

func (f *fakeDriver) LoadSession(context.Context, string, string) (*driver.SessionInitResult, error) {
	f.mu.Lock()
	f.loadCalls++
	f.mu.Unlock()
	return f.NewSession(context.Background(), "", nil)
}

func (f *fakeDriver) Prompt(_ context.Context, _, _ string, input driver.PromptInput, emit func(driver.UnifiedEvent)) error {
	f.mu.Lock()
	mode := f.mode
	f.promptCalls++
	f.promptInput = input
	f.promptInputs = append(f.promptInputs, input)
	f.mu.Unlock()
	f.promptStartedOne.Do(func() { close(f.promptStarted) })

	switch mode {
	case "block":
		<-f.promptRelease
		emit(driver.Event(driver.KindTextDelta, map[string]string{"text": "released"}))
		emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn"}))
	case "session_info":
		emit(driver.Event(driver.KindSessionInfo, map[string]string{"title": "Synced Title"}))
		emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn"}))
	case "bind":
		emit(driver.Event(driver.KindNativeSessionBound, map[string]string{"nativeSessionId": "native-bound"}))
		emit(driver.Event(driver.KindTextDelta, map[string]string{"text": "bound"}))
		emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn"}))
	case "many_text":
		for _, chunk := range []string{"a", "b", "c"} {
			emit(driver.Event(driver.KindTextDelta, map[string]string{"text": chunk}))
		}
		emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn"}))
	case "cancelable":
		select {
		case <-f.cancelCh:
			emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "cancelled"}))
		case <-time.After(5 * time.Second):
			return errors.New("cancel timeout")
		}
	case "permission":
		emit(driver.UnifiedEvent{Kind: driver.KindPermissionRequest, Payload: json.RawMessage(`{
			"reqId":"perm-1","rpcId":"1","sessionId":"native-1",
			"toolCall":{"sessionUpdate":"tool_call","toolCallId":"call_1","name":"run_command","title":"echo PERM_TEST_OK","status":"pending"},
			"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]
		}`)})
		select {
		case <-f.permDecided:
		case <-time.After(5 * time.Second):
			return errors.New("permission decision timeout")
		}
		emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn"}))
	default:
		emit(driver.Event(driver.KindTextDelta, map[string]string{"text": "hello"}))
		emit(driver.Event(driver.KindThoughtDelta, map[string]string{"text": "thinking"}))
		emit(driver.UnifiedEvent{Kind: driver.KindToolCall, Payload: json.RawMessage(`{"toolCallId":"call_1","name":"run_command","status":"in_progress"}`)})
		emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn", "usage": map[string]int{"totalTokens": 9}}))
	}
	return nil
}

func (f *fakeDriver) Cancel(context.Context, string) error {
	f.mu.Lock()
	f.cancels++
	f.mu.Unlock()
	f.cancelOnce.Do(func() { close(f.cancelCh) })
	return nil
}

func (f *fakeDriver) SetConfigOption(_ context.Context, _, configID, value string) (json.RawMessage, error) {
	f.mu.Lock()
	f.configCalls = append(f.configCalls, configID+"="+value)
	f.mu.Unlock()
	return json.RawMessage(fmt.Sprintf(`[{"id":%q,"currentValue":%q}]`, configID, value)), nil
}

func (f *fakeDriver) AvailableCommands(string) json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append(json.RawMessage(nil), f.commands...)
}

func (f *fakeDriver) RespondPermission(_ context.Context, _ string, rpcID json.RawMessage, optionID string, cancelled bool) error {
	f.mu.Lock()
	f.responds = append(f.responds, fakeRespond{rpcID: string(rpcID), optionID: optionID, cancel: cancelled})
	f.mu.Unlock()
	f.permDecidedOne.Do(func() { close(f.permDecided) })
	return nil
}

func (f *fakeDriver) release() {
	select {
	case <-f.promptRelease:
	default:
		close(f.promptRelease)
	}
	f.cancelOnce.Do(func() { close(f.cancelCh) })
}

func (f *fakeDriver) respondSnapshot() []fakeRespond {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeRespond, len(f.responds))
	copy(out, f.responds)
	return out
}

type testEnv struct {
	srv  *Server
	ts   *httptest.Server
	drv  *fakeDriver
	root string
	st   *store.Memory
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWithToken(t, "")
}

func newTestEnvWithToken(t *testing.T, token string) *testEnv {
	t.Helper()
	return newTestEnvWithConfig(t, token, nil)
}

// newTestEnvWithConfig builds the standard fake-driver environment and lets a
// test tweak the server config (e.g. APKPath) before the server starts.
func newTestEnvWithConfig(t *testing.T, token string, mutate func(*Config)) *testEnv {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	drv := newFakeDriver("stream", root)
	reg := driver.NewRegistry()
	if err := reg.Register(drv); err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory()
	cfg := Config{
		Addr:        "127.0.0.1:0",
		Token:       token,
		AllowedRoot: root,
		DataDir:     dataDir,
		Registry:    reg,
		Store:       st,
		Logger:      log.New(io.Discard, "", 0),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv := New(cfg)
	ts := httptest.NewServer(srv.Handler())
	env := &testEnv{srv: srv, ts: ts, drv: drv, root: root, st: st}
	t.Cleanup(func() {
		drv.release()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})
	return env
}

func (e *testEnv) do(t *testing.T, method, path string, body any) (*http.Response, []byte) {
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

func (e *testEnv) createSession(t *testing.T) sessionResponse {
	t.Helper()
	resp, data := e.do(t, http.MethodPost, "/api/sessions", map[string]any{"driverId": "fake", "cwd": e.root, "title": "Test"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session status = %d body=%s", resp.StatusCode, data)
	}
	var sess sessionResponse
	if err := json.Unmarshal(data, &sess); err != nil {
		t.Fatal(err)
	}
	return sess
}

func (e *testEnv) dialWS(t *testing.T, sessionID string, query string) *websocket.Conn {
	t.Helper()
	conn, state := e.dialWSRaw(t, sessionID, query)
	if state.Type != "session_state" {
		t.Fatalf("first ws frame = %s, want session_state", state.Type)
	}
	return conn
}

func (e *testEnv) dialWSRaw(t *testing.T, sessionID string, query string) (*websocket.Conn, wsFrame) {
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

func readFrame(t *testing.T, conn *websocket.Conn) wsFrame {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ws read: %v", err)
	}
	var f wsFrame
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("ws frame decode: %v (%s)", err, data)
	}
	return f
}

func writeFrame(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	if err := conn.WriteJSON(v); err != nil {
		t.Fatalf("ws write: %v", err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestHealthDriversAndCORS(t *testing.T) {
	env := newTestEnv(t)

	resp, data := env.do(t, http.MethodGet, "/api/health", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d body=%s", resp.StatusCode, data)
	}
	var health healthResponse
	if err := json.Unmarshal(data, &health); err != nil {
		t.Fatal(err)
	}
	if health.Status != "ok" || health.Version == "" || len(health.Drivers) != 1 || health.Drivers[0].ID != "fake" {
		t.Errorf("health = %+v", health)
	}

	resp, data = env.do(t, http.MethodGet, "/api/drivers", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("drivers status = %d", resp.StatusCode)
	}
	var drivers struct {
		Drivers []driver.DriverInfo `json:"drivers"`
	}
	if err := json.Unmarshal(data, &drivers); err != nil {
		t.Fatal(err)
	}
	if len(drivers.Drivers) != 1 || !drivers.Drivers[0].Capabilities.InteractivePermissions {
		t.Errorf("drivers = %+v", drivers)
	}

	req, _ := http.NewRequest(http.MethodOptions, env.ts.URL+"/api/health", nil)
	req.Header.Set("Origin", "http://example.com")
	resp, err := env.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("OPTIONS status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("CORS origin = %q", got)
	}
}

func TestBearerAuth(t *testing.T) {
	env := newTestEnvWithToken(t, "secret")
	resp, _ := env.do(t, http.MethodGet, "/api/health", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no-token status = %d, want 401", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/health", nil)
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := env.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("bearer status = %d", resp.StatusCode)
	}

	resp, _ = env.do(t, http.MethodGet, "/api/health?token=wrong", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong query token status = %d", resp.StatusCode)
	}
	resp, err = env.ts.Client().Get(env.ts.URL + "/api/health?token=secret")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("query token status = %d", resp.StatusCode)
	}
}

func TestSessionLifecycleAndPrompt(t *testing.T) {
	env := newTestEnv(t)

	sess := env.createSession(t)
	if sess.Status != store.StatusIdle || sess.Title != "Test" || sess.NativeSessionID != "native-1" {
		t.Errorf("session = %+v", sess)
	}
	if len(sess.ConfigOptions) == 0 {
		t.Error("configOptions missing")
	}

	resp, data := env.do(t, http.MethodGet, "/api/sessions", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d", resp.StatusCode)
	}
	var list struct {
		Sessions []sessionResponse `json:"sessions"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Sessions) != 1 || list.Sessions[0].PendingPermissionCount != 0 {
		t.Errorf("list = %+v", list)
	}

	resp, data = env.do(t, http.MethodPost, "/api/sessions", map[string]any{"driverId": "missing", "cwd": env.root})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown driver status = %d body=%s", resp.StatusCode, data)
	}
	outside := t.TempDir()
	resp, _ = env.do(t, http.MethodPost, "/api/sessions", map[string]any{"driverId": "fake", "cwd": outside})
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("outside cwd status = %d, want 201", resp.StatusCode)
	}

	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/config", map[string]any{"configId": "model", "value": "m2"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "m2") {
		t.Errorf("config status = %d body=%s", resp.StatusCode, data)
	}

	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "do it"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt status = %d body=%s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "turn done", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle && s.LastSeq >= 4
	})
	events, err := env.st.ListEvents(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, ev := range events {
		kinds = append(kinds, ev.Kind)
	}
	want := []string{kindUserMessage, kindSessionStatus, "text", "thought", driver.KindToolCall, driver.KindTurnDone}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Errorf("event kinds = %v, want %v", kinds, want)
	}
	for i := 1; i < len(events); i++ {
		if events[i].Seq != events[i-1].Seq+1 {
			t.Errorf("seq not contiguous at %d: %+v", i, events)
		}
	}

	resp, _ = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/cancel", nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("cancel status = %d", resp.StatusCode)
	}
	env.drv.mu.Lock()
	cancels := env.drv.cancels
	env.drv.mu.Unlock()
	if cancels != 1 {
		t.Errorf("cancel calls = %d", cancels)
	}

	if resp, _ := env.do(t, http.MethodPost, "/api/sessions/missing/prompt", map[string]any{"text": "x"}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing session prompt status = %d", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": ""}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("empty prompt status = %d", resp.StatusCode)
	}
}

func TestPromptWhileBusyQueuesAndAutoDrains(t *testing.T) {
	env := newTestEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "block"
	env.drv.mu.Unlock()
	sess := env.createSession(t)

	conn := env.dialWS(t, sess.ID, "")

	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "long"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first prompt status = %d body=%s", resp.StatusCode, data)
	}
	select {
	case <-env.drv.promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("prompt did not start")
	}

	// A second prompt while busy joins the waiting area instead of 409.
	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "second"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("second prompt status = %d body=%s", resp.StatusCode, data)
	}
	var queued struct {
		Accepted  bool                  `json:"accepted"`
		Queued    bool                  `json:"queued"`
		SessionID string                `json:"sessionId"`
		Item      store.QueuedMessage   `json:"item"`
		Items     []store.QueuedMessage `json:"items"`
		Paused    bool                  `json:"paused"`
	}
	if err := json.Unmarshal(data, &queued); err != nil {
		t.Fatal(err)
	}
	if !queued.Queued || !queued.Accepted || queued.SessionID != sess.ID || queued.Item.Text != "second" || len(queued.Items) != 1 {
		t.Fatalf("queue response = %+v", queued)
	}

	// queue_updated reaches connected clients immediately (after any pending
	// user_msg/session_status frames from the already-running turn).
	var frame wsFrame
	for i := 0; i < 20; i++ {
		frame = readFrame(t, conn)
		if frame.Type == "queue_updated" {
			break
		}
	}
	if frame.Type != "queue_updated" {
		t.Fatalf("ws frame = %s, want queue_updated", frame.Type)
	}
	var qstate struct {
		Items  []store.QueuedMessage `json:"items"`
		Paused bool                  `json:"paused"`
	}
	if err := json.Unmarshal(frame.Payload, &qstate); err != nil {
		t.Fatal(err)
	}
	if len(qstate.Items) != 1 || qstate.Items[0].Text != "second" || qstate.Paused {
		t.Fatalf("queue_updated payload = %+v", qstate)
	}

	// GET exposes the same waiting area.
	resp, data = env.do(t, http.MethodGet, "/api/sessions/"+sess.ID+"/queue", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get queue status = %d body=%s", resp.StatusCode, data)
	}

	env.drv.release()
	waitFor(t, 5*time.Second, "second turn drained", func() bool {
		env.drv.mu.Lock()
		calls := env.drv.promptCalls
		input := env.drv.promptInput
		env.drv.mu.Unlock()
		if calls < 2 || input.Text != "second" {
			return false
		}
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	items, err := env.st.ListQueuedMessages(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("queue not drained: %+v", items)
	}
}

func TestWebSocketPromptPingAndFrames(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)
	conn := env.dialWS(t, sess.ID, "")

	writeFrame(t, conn, map[string]any{"type": "ping", "requestId": "p1"})
	pong := readFrame(t, conn)
	if pong.Type != "pong" || pong.RequestID != "p1" {
		t.Errorf("pong = %+v", pong)
	}

	writeFrame(t, conn, map[string]any{"type": "prompt", "prompt": map[string]any{"text": "stream please"}})

	var types, kinds []string
	var seqs []uint64
	for {
		f := readFrame(t, conn)
		types = append(types, f.Type)
		kinds = append(kinds, f.Kind)
		seqs = append(seqs, f.Seq)
		if f.Type == "turn_done" {
			break
		}
	}
	var eventKinds []string
	for i, typ := range types {
		if typ == "event" {
			eventKinds = append(eventKinds, kinds[i])
		}
	}
	if len(eventKinds) < 2 || eventKinds[0] != kindUserMessage || eventKinds[1] != kindSessionStatus {
		t.Errorf("event kinds = %v", eventKinds)
	}
	joinedTypes := strings.Join(types, ",")
	if !strings.Contains(joinedTypes, "delta,delta") || !strings.Contains(joinedTypes, "seq_sync") || !strings.Contains(joinedTypes, "turn_done") {
		t.Errorf("frame types = %v", types)
	}
	last := uint64(0)
	for _, sq := range seqs {
		if sq == 0 {
			continue
		}
		if sq <= last {
			t.Errorf("seq not increasing: %v", seqs)
			break
		}
		last = sq
	}
	waitFor(t, 2*time.Second, "session idle", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
}

func TestWebSocketPermissionFlowREST(t *testing.T) {
	env := newTestEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "permission"
	env.drv.mu.Unlock()
	sess := env.createSession(t)
	conn := env.dialWS(t, sess.ID, "")
	writeFrame(t, conn, map[string]any{"type": "prompt", "text": "run command"})

	var permFrame wsFrame
	for {
		f := readFrame(t, conn)
		if f.Type == "permission_request" {
			permFrame = f
			break
		}
	}
	var payload permissionRequestPayload
	if err := json.Unmarshal(permFrame.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ReqID != "perm-1" || string(payload.RPCID) != `"1"` {
		t.Fatalf("permission payload = %+v", payload)
	}
	waitFor(t, 2*time.Second, "waiting_permission", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusWaitingPermission
	})
	resp, data := env.do(t, http.MethodPost, "/api/permissions/"+payload.ReqID+"/decide", map[string]any{"optionId": "allow"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("decide status = %d body=%s", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), `"status":"approved"`) {
		t.Errorf("decide body = %s", data)
	}
	responses := env.drv.respondSnapshot()
	if len(responses) != 1 || responses[0].rpcID != `"1"` || responses[0].optionID != "allow" || responses[0].cancel {
		t.Fatalf("respond calls = %+v", responses)
	}
	for {
		f := readFrame(t, conn)
		if f.Type == "turn_done" {
			break
		}
	}
	pending, _ := env.st.CountPending(context.Background(), sess.ID)
	if pending != 0 {
		t.Errorf("pending = %d", pending)
	}
	resp, data = env.do(t, http.MethodPost, "/api/permissions/"+payload.ReqID+"/decide", map[string]any{"optionId": "allow"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"idempotent":true`) {
		t.Errorf("idempotent decide = %d %s", resp.StatusCode, data)
	}
}

func TestWebSocketPermissionDecisionUpstream(t *testing.T) {
	env := newTestEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "permission"
	env.drv.mu.Unlock()
	sess := env.createSession(t)
	conn := env.dialWS(t, sess.ID, "")
	writeFrame(t, conn, map[string]any{"type": "prompt", "text": "run command"})

	for {
		f := readFrame(t, conn)
		if f.Type != "permission_request" {
			continue
		}
		var payload permissionRequestPayload
		_ = json.Unmarshal(f.Payload, &payload)
		writeFrame(t, conn, map[string]any{"type": "permission_decision", "reqId": payload.ReqID, "optionId": "deny"})
		break
	}
	for {
		f := readFrame(t, conn)
		if f.Type == "turn_done" {
			break
		}
	}
	responses := env.drv.respondSnapshot()
	if len(responses) != 1 || responses[0].optionID != "deny" {
		t.Fatalf("respond calls = %+v", responses)
	}
}

func TestWebSocketAuthAndValidation(t *testing.T) {
	env := newTestEnvWithToken(t, "secret")
	sess := env.createSessionWithAuth(t)

	url := "ws" + strings.TrimPrefix(env.ts.URL, "http") + "/ws?sessionId=" + sess.ID
	_, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err == nil {
		t.Fatal("dial without token unexpectedly succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("dial without token status = %v", resp)
	}

	conn := env.dialWS(t, sess.ID, "&token=secret")
	writeFrame(t, conn, map[string]any{"type": "bogus"})
	f := readFrame(t, conn)
	if f.Type != "error" || !strings.Contains(f.Error, "unknown frame type") {
		t.Errorf("bogus frame = %+v", f)
	}
	writeFrame(t, conn, map[string]any{"type": "prompt", "text": ""})
	f = readFrame(t, conn)
	if f.Type != "error" {
		t.Errorf("empty prompt frame = %+v", f)
	}
}

func (e *testEnv) createSessionWithAuth(t *testing.T) sessionResponse {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"driverId": "fake", "cwd": e.root})
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/api/sessions", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create with auth = %d %s", resp.StatusCode, data)
	}
	var sess sessionResponse
	if err := json.Unmarshal(data, &sess); err != nil {
		t.Fatal(err)
	}
	return sess
}

func TestUnknownRoutesAndAPK(t *testing.T) {
	env := newTestEnv(t)
	if resp, _ := env.do(t, http.MethodGet, "/nope", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown route status = %d", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodGet, "/download/grock.apk", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("apk status = %d", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodGet, "/ws", nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("ws without session status = %d", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodGet, "/ws?sessionId=missing", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("ws missing session status = %d", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodPost, "/api/permissions/nope/decide", map[string]any{"optionId": "allow"}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing permission status = %d", resp.StatusCode)
	}
}

func TestDefaultTitle(t *testing.T) {
	if got := defaultTitle(filepath.Join("/root", "proj")); got != "proj" {
		t.Errorf("defaultTitle = %q", got)
	}
	if got := defaultTitle("/"); got != "session" {
		t.Errorf("defaultTitle(/) = %q", got)
	}
}
