package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

func TestUserMessagePersistedWithAttachments(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)
	input := map[string]any{
		"text": "hello with file",
		"attachments": []map[string]any{{
			"path": filepath.Join(env.root, "note.txt"), "name": "note.txt", "mimeType": "text/plain",
		}},
	}
	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", input)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "idle", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	events, err := env.st.ListEvents(context.Background(), sess.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || events[0].Kind != kindUserMessage {
		t.Fatalf("first event = %+v", events)
	}
	var payload struct {
		Text        string              `json:"text"`
		Attachments []driver.Attachment `json:"attachments"`
	}
	if err := json.Unmarshal(events[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Text != "hello with file" || len(payload.Attachments) != 1 || payload.Attachments[0].Name != "note.txt" {
		t.Fatalf("user_msg payload = %+v", payload)
	}
}

func TestSessionInfoTitleSync(t *testing.T) {
	env := newTestEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "session_info"
	env.drv.mu.Unlock()
	sess := env.createSession(t)
	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "rename"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "title sync", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Title == "Synced Title" && s.Status == store.StatusIdle
	})
}

func TestPermissionWaitingDenyAndAudit(t *testing.T) {
	env := newTestEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "permission"
	env.drv.mu.Unlock()
	sess := env.createSession(t)
	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "run"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "waiting permission", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusWaitingPermission
	})
	resp, data = env.do(t, http.MethodGet, "/api/permissions?sessionId="+sess.ID+"&status=pending", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list permissions = %d %s", resp.StatusCode, data)
	}
	var listed struct {
		Permissions []store.Permission `json:"permissions"`
	}
	if err := json.Unmarshal(data, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Permissions) != 1 || listed.Permissions[0].ReqID != "perm-1" {
		t.Fatalf("permissions = %+v", listed)
	}
	resp, data = env.do(t, http.MethodPost, "/api/permissions/perm-1/decide", map[string]any{"optionId": "deny"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("decide = %d %s", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), `"status":"denied"`) {
		t.Fatalf("decide body = %s", data)
	}
	waitFor(t, 3*time.Second, "idle after deny", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	perm, err := env.st.GetPermission(context.Background(), "perm-1")
	if err != nil || perm.Status != store.PermissionDenied || perm.Decision != "deny" {
		t.Fatalf("permission = %+v err=%v", perm, err)
	}
	responses := env.drv.respondSnapshot()
	if len(responses) != 1 || responses[0].optionID != "deny" || responses[0].cancel {
		t.Fatalf("responses = %+v", responses)
	}
	logs, _ := env.st.ListAuditLogs(context.Background(), sess.ID, 20)
	var actions []string
	for _, a := range logs {
		actions = append(actions, a.Action)
	}
	joined := strings.Join(actions, ",")
	if !strings.Contains(joined, "permission_created") || !strings.Contains(joined, "permission_decided") {
		t.Fatalf("audit actions = %v", actions)
	}
}

func TestReconnectBackfillZeroDuplicate(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)
	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "stream"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "idle", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	events, _ := env.st.ListEvents(context.Background(), sess.ID, 0, 100)
	if len(events) < 5 {
		t.Fatalf("events = %+v", events)
	}
	last := events[1].Seq // skip the first two events

	conn, state := env.dialWSRaw(t, sess.ID, fmt.Sprintf("&lastSeq=%d", last))
	var statePayload struct {
		Session            sessionResponse    `json:"session"`
		PendingPermissions []store.Permission `json:"pendingPermissions"`
		LastSeq            uint64             `json:"lastSeq"`
	}
	if err := json.Unmarshal(state.Payload, &statePayload); err != nil {
		t.Fatal(err)
	}
	if statePayload.Session.ID != sess.ID || statePayload.LastSeq != events[len(events)-1].Seq {
		t.Fatalf("state = %+v", statePayload)
	}
	var seqs []uint64
	var kinds []string
	for {
		f := readFrame(t, conn)
		if f.Seq != 0 {
			seqs = append(seqs, f.Seq)
		}
		kinds = append(kinds, f.Kind)
		if f.Type == "turn_done" {
			break
		}
	}
	prev := last
	for _, seq := range seqs {
		if seq <= last {
			t.Fatalf("backfill replayed seq %d <= %d (%v)", seq, last, seqs)
		}
		if seq <= prev && seq != last {
			t.Fatalf("backfill out of order: %v", seqs)
		}
		prev = seq
	}
	if len(seqs) == 0 || strings.Contains(strings.Join(kinds, ","), driver.KindTextDelta) {
		t.Fatalf("backfill kinds = %v", kinds)
	}
}

func TestDeltaCoalescingPersistsSingleTextEvent(t *testing.T) {
	env := newTestEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "many_text"
	env.drv.mu.Unlock()
	sess := env.createSession(t)
	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "abc"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "idle", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	events, _ := env.st.ListEvents(context.Background(), sess.ID, 0, 100)
	var textEvents []store.Event
	for _, ev := range events {
		if ev.Kind == "text" {
			textEvents = append(textEvents, ev)
		}
		if ev.Kind == driver.KindTextDelta {
			t.Fatalf("raw delta persisted: %+v", ev)
		}
	}
	if len(textEvents) != 1 {
		t.Fatalf("text events = %+v", textEvents)
	}
	var payload struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(textEvents[0].Payload, &payload)
	if payload.Text != "abc" {
		t.Fatalf("coalesced text = %q", payload.Text)
	}
}

func TestWorkspacesAPI(t *testing.T) {
	env := newTestEnv(t)
	if err := os.MkdirAll(filepath.Join(env.root, "zeta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(env.root, "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.root, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, data := env.do(t, http.MethodGet, "/api/workspaces?dir="+env.root, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("workspaces = %d %s", resp.StatusCode, data)
	}
	var ws struct {
		Dir    string           `json:"dir"`
		Parent string           `json:"parent"`
		Dirs   []workspaceEntry `json:"dirs"`
	}
	if err := json.Unmarshal(data, &ws); err != nil {
		t.Fatal(err)
	}
	if ws.Dir != env.root || ws.Parent != filepath.Dir(env.root) {
		t.Fatalf("workspace meta = %+v", ws)
	}
	if len(ws.Dirs) != 2 || ws.Dirs[0].Name != "alpha" || ws.Dirs[1].Name != "zeta" {
		t.Fatalf("dirs = %+v", ws.Dirs)
	}
	resp, data = env.do(t, http.MethodGet, "/api/workspaces?dir="+filepath.Join(env.root, "alpha"), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sub workspace = %d %s", resp.StatusCode, data)
	}
	_ = json.Unmarshal(data, &ws)
	if ws.Parent != env.root {
		t.Fatalf("parent = %q, want %q", ws.Parent, env.root)
	}
	outside := t.TempDir()
	if resp, data := env.do(t, http.MethodGet, "/api/workspaces?dir="+outside, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("outside status = %d body=%s", resp.StatusCode, data)
	}
}

func TestSessionDetailEventsAndDelete(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)
	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "stream"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "idle", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	resp, data = env.do(t, http.MethodGet, "/api/sessions/"+sess.ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail = %d %s", resp.StatusCode, data)
	}
	var detail sessionResponse
	if err := json.Unmarshal(data, &detail); err != nil {
		t.Fatal(err)
	}
	if detail.LastSeq == 0 || detail.PendingPermissions == nil {
		t.Fatalf("detail = %+v", detail)
	}
	resp, data = env.do(t, http.MethodGet, fmt.Sprintf("/api/sessions/%s/events?afterSeq=1&limit=2", sess.ID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events = %d %s", resp.StatusCode, data)
	}
	var evs struct {
		Events  []store.Event `json:"events"`
		LastSeq uint64        `json:"lastSeq"`
	}
	if err := json.Unmarshal(data, &evs); err != nil {
		t.Fatal(err)
	}
	if len(evs.Events) != 2 || evs.Events[0].Seq != 2 || evs.Events[1].Seq != 3 {
		t.Fatalf("events = %+v", evs)
	}
	resp, data = env.do(t, http.MethodDelete, "/api/sessions/"+sess.ID, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"deleted":true`) {
		t.Fatalf("delete = %d %s", resp.StatusCode, data)
	}
	if resp, _ := env.do(t, http.MethodGet, "/api/sessions/"+sess.ID, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted detail status = %d", resp.StatusCode)
	}
}

func TestDeleteRunningSessionCancels(t *testing.T) {
	env := newTestEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "block"
	env.drv.mu.Unlock()
	sess := env.createSession(t)
	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "block"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	select {
	case <-env.drv.promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("prompt did not start")
	}
	resp, data = env.do(t, http.MethodDelete, "/api/sessions/"+sess.ID, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"cancelled":true`) {
		t.Fatalf("delete = %d %s", resp.StatusCode, data)
	}
	env.drv.mu.Lock()
	cancels := env.drv.cancels
	env.drv.mu.Unlock()
	if cancels != 1 {
		t.Fatalf("cancels = %d", cancels)
	}
	env.drv.release()
}

func TestUploadMultipart(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "../../evil name.txt")
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("hello upload")
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/sessions/"+sess.ID+"/uploads", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := env.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload = %d %s", resp.StatusCode, data)
	}
	var out struct {
		Path     string `json:"path"`
		Name     string `json:"name"`
		MimeType string `json:"mimeType"`
		Size     int    `json:"size"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Size != len(content) || out.Name != "evil name.txt" || out.MimeType == "" {
		t.Fatalf("upload = %+v", out)
	}
	if !strings.Contains(out.Path, filepath.Join("uploads", sess.ID)) {
		t.Fatalf("upload path = %q", out.Path)
	}
	saved, err := os.ReadFile(out.Path)
	if err != nil || string(saved) != string(content) {
		t.Fatalf("saved upload = %q err=%v", saved, err)
	}
	if strings.Contains(filepath.Base(out.Path), "evil name.txt") == false {
		t.Fatalf("stored base = %q", filepath.Base(out.Path))
	}
}

func TestPushSettingsAPI(t *testing.T) {
	env := newTestEnv(t)
	resp, data := env.do(t, http.MethodGet, "/api/settings/push", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get push = %d %s", resp.StatusCode, data)
	}
	var defaults map[string]any
	_ = json.Unmarshal(data, &defaults)
	if defaults["enabled"] != false || defaults["delaySeconds"].(float64) != 15 {
		t.Fatalf("defaults = %+v", defaults)
	}

	got := make(chan map[string]any, 1)
	hook := newJSONServer(t, got)
	resp, data = env.do(t, http.MethodPut, "/api/settings/push", map[string]any{
		"enabled": true, "webhookUrl": hook.URL, "notifyOnPermission": true, "notifyOnTurnDone": true, "delaySeconds": 3,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put push = %d %s", resp.StatusCode, data)
	}
	resp, data = env.do(t, http.MethodPost, "/api/settings/push/test", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("test push = %d %s", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), "webhook") {
		t.Fatalf("test response = %s", data)
	}
	select {
	case ev := <-got:
		if ev["event"] != "test" || ev["title"] == "" || ev["timestamp"] == "" {
			t.Fatalf("webhook event = %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("webhook not delivered")
	}
	resp, data = env.do(t, http.MethodPut, "/api/settings/push", map[string]any{"enabled": true, "barkUrl": "ftp://bad"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid put = %d %s", resp.StatusCode, data)
	}
}

func TestRestartRecoveryLoadsNativeSession(t *testing.T) {
	env := newTestEnv(t)
	now := time.Now().UTC()
	sess := store.Session{
		ID: "restart-session", DriverID: "fake", NativeSessionID: "native-from-disk", Cwd: env.root,
		Title: "Restart", Status: store.StatusIdle, CreatedAt: now, UpdatedAt: now,
	}
	if err := env.st.CreateSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "resume"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "idle", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	env.drv.mu.Lock()
	loads := env.drv.loadCalls
	env.drv.mu.Unlock()
	if loads != 1 {
		t.Fatalf("LoadSession calls = %d, want 1", loads)
	}
}

func TestServerPermissionExpiry(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)
	if _, err := env.st.UpdateSession(context.Background(), sess.ID, func(s *store.Session) error {
		s.Status = store.StatusWaitingPermission
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := env.st.CreatePermission(context.Background(), store.Permission{
		ReqID: "exp-1", SessionID: sess.ID, RPCID: json.RawMessage(`"9"`), Title: "expire me",
		Status: store.PermissionPending, CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.PermissionHub().ScanOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	perm, _ := env.st.GetPermission(context.Background(), "exp-1")
	if perm.Status != store.PermissionExpired {
		t.Fatalf("permission = %+v", perm)
	}
	responses := env.drv.respondSnapshot()
	if len(responses) != 1 || !responses[0].cancel {
		t.Fatalf("responses = %+v", responses)
	}
	s, _ := env.st.GetSession(context.Background(), sess.ID)
	if s.Status != store.StatusRunning {
		t.Fatalf("session status = %s", s.Status)
	}
	logs, _ := env.st.ListAuditLogs(context.Background(), sess.ID, 10)
	if len(logs) == 0 || logs[0].Action != "permission_expired" {
		t.Fatalf("audit = %+v", logs)
	}
}

func newJSONServer(t *testing.T, ch chan<- map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		select {
		case ch <- body:
		default:
		}
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBoundNativeSessionIsMarkedLoaded(t *testing.T) {
	env := newTestEnv(t)
	env.drv.mu.Lock()
	env.drv.mode = "bind"
	env.drv.mu.Unlock()
	sess := env.createSession(t)
	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "bind"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "bound idle", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle && s.NativeSessionID == "native-bound"
	})
	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "second"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("second prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "second idle", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	env.drv.mu.Lock()
	loads := env.drv.loadCalls
	env.drv.mu.Unlock()
	if loads != 0 {
		t.Fatalf("LoadSession calls = %d, want 0", loads)
	}
}

func TestPushSettingsPartialUpdateKeepsDefaults(t *testing.T) {
	env := newTestEnv(t)
	resp, data := env.do(t, http.MethodPut, "/api/settings/push", map[string]any{"enabled": true})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put = %d %s", resp.StatusCode, data)
	}
	var cfg struct {
		Enabled            bool `json:"enabled"`
		NotifyOnPermission bool `json:"notifyOnPermission"`
		NotifyOnTurnDone   bool `json:"notifyOnTurnDone"`
		DelaySeconds       int  `json:"delaySeconds"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || !cfg.NotifyOnPermission || !cfg.NotifyOnTurnDone || cfg.DelaySeconds != 15 {
		t.Fatalf("partial update = %+v", cfg)
	}
}

func TestOfflinePermissionPushIsImmediate(t *testing.T) {
	env := newTestEnv(t)
	hookCh := make(chan map[string]any, 4)
	hook := newJSONServer(t, hookCh)
	resp, data := env.do(t, http.MethodPut, "/api/settings/push", map[string]any{
		"enabled": true, "webhookUrl": hook.URL, "notifyOnPermission": true, "delaySeconds": 60,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put push = %d %s", resp.StatusCode, data)
	}
	env.drv.mu.Lock()
	env.drv.mode = "permission"
	env.drv.mu.Unlock()
	sess := env.createSession(t)
	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "run"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	select {
	case ev := <-hookCh:
		if ev["event"] != "permission_request" || ev["sessionId"] != sess.ID || ev["reqId"] != "perm-1" {
			t.Fatalf("push event = %+v", ev)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("offline permission push not delivered immediately")
	}
	resp, data = env.do(t, http.MethodPost, "/api/permissions/perm-1/decide", map[string]any{"cancelled": true})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"status":"cancelled"`) {
		t.Fatalf("cancel decide = %d %s", resp.StatusCode, data)
	}
	perm, _ := env.st.GetPermission(context.Background(), "perm-1")
	if perm.Status != store.PermissionCancelled {
		t.Fatalf("permission = %+v", perm)
	}
}
