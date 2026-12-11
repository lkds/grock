package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPatchSessionRenames(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)

	resp, data := env.do(t, http.MethodPatch, "/api/sessions/"+sess.ID, map[string]any{"title": "  新标题  "})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch status = %d body=%s", resp.StatusCode, data)
	}
	var updated sessionResponse
	if err := json.Unmarshal(data, &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Title != "新标题" {
		t.Fatalf("title = %q", updated.Title)
	}
	stored, err := env.st.GetSession(context.Background(), sess.ID)
	if err != nil || stored.Title != "新标题" {
		t.Fatalf("stored title = %q err=%v", stored.Title, err)
	}

	// Empty/missing titles and unknown ids are rejected.
	if resp, _ := env.do(t, http.MethodPatch, "/api/sessions/"+sess.ID, map[string]any{"title": "   "}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty title status = %d", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodPatch, "/api/sessions/"+sess.ID, map[string]any{}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing title status = %d", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodPatch, "/api/sessions/missing", map[string]any{"title": "x"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing session status = %d", resp.StatusCode)
	}
}

func TestCreateSessionAppliesPresets(t *testing.T) {
	env := newTestEnv(t)
	resp, data := env.do(t, http.MethodPost, "/api/sessions", map[string]any{
		"driverId": "fake", "cwd": env.root, "title": "Preset",
		"model": "m2", "thoughtLevel": "high", "mode": "read-only",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", resp.StatusCode, data)
	}
	var sess sessionResponse
	if err := json.Unmarshal(data, &sess); err != nil {
		t.Fatal(err)
	}
	env.drv.mu.Lock()
	calls := strings.Join(env.drv.configCalls, ",")
	env.drv.mu.Unlock()
	if calls != "model=m2,thought_level=high,mode=read-only" {
		t.Fatalf("config calls = %q", calls)
	}
	// Mode is still accepted through the compatibility API, but it is no
	// longer advertised in user-facing configOptions.
	var opts []map[string]any
	if err := json.Unmarshal(sess.ConfigOptions, &opts); err != nil {
		t.Fatalf("configOptions = %s", sess.ConfigOptions)
	}
	for _, opt := range opts {
		if strings.EqualFold(fmt.Sprint(opt["id"]), "mode") || strings.EqualFold(fmt.Sprint(opt["category"]), "mode") {
			t.Fatalf("mode option leaked into configOptions = %s", sess.ConfigOptions)
		}
	}
}

func TestConfigReloadsNativeSessionBeforeSwitching(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)

	// Simulate a gateway restart: the driver process lost the native session.
	env.srv.loadedMu.Lock()
	delete(env.srv.loadedNative, nativeKey("fake", sess.NativeSessionID))
	env.srv.loadedMu.Unlock()
	env.drv.mu.Lock()
	env.drv.loadCalls = 0
	env.drv.mu.Unlock()

	resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/config", map[string]any{"configId": "model", "value": "m3"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config status = %d body=%s", resp.StatusCode, data)
	}
	env.drv.mu.Lock()
	loads := env.drv.loadCalls
	env.drv.mu.Unlock()
	if loads != 1 {
		t.Fatalf("LoadSession calls = %d, want 1", loads)
	}
	if !env.srv.isNativeLoaded("fake", sess.NativeSessionID) {
		t.Fatal("native session not marked loaded after config reload")
	}

	// A second switch must not reload again.
	if resp, data := env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/config", map[string]any{"configId": "model", "value": "m4"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("second config status = %d body=%s", resp.StatusCode, data)
	}
	env.drv.mu.Lock()
	loads = env.drv.loadCalls
	env.drv.mu.Unlock()
	if loads != 1 {
		t.Fatalf("LoadSession calls after second switch = %d, want 1", loads)
	}
}

func TestAvailableCommandsExposedInGetAndWS(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)
	env.drv.mu.Lock()
	env.drv.commands = json.RawMessage(`[{"name":"/review","description":"审查代码"},{"name":"/test","description":"运行测试"}]`)
	env.drv.mu.Unlock()

	resp, data := env.do(t, http.MethodGet, "/api/sessions/"+sess.ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get status = %d body=%s", resp.StatusCode, data)
	}
	var got sessionResponse
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got.AvailableCommands), "/review") {
		t.Fatalf("GET availableCommands = %s", got.AvailableCommands)
	}

	conn := env.dialWS(t, sess.ID, "")
	// First frame is session_state (dialWS consumed it), but the session
	// object embeds availableCommands. Re-read from a fresh dial instead.
	_ = conn
	_, state := env.dialWSRaw(t, sess.ID, "")
	if state.Type != "session_state" {
		t.Fatalf("frame = %s", state.Type)
	}
	var payload struct {
		Session sessionResponse `json:"session"`
	}
	if err := json.Unmarshal(state.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(payload.Session.AvailableCommands), "/test") {
		t.Fatalf("WS availableCommands = %s", payload.Session.AvailableCommands)
	}
}

func TestRenameEventBroadcast(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)
	conn := env.dialWS(t, sess.ID, "")
	if resp, data := env.do(t, http.MethodPatch, "/api/sessions/"+sess.ID, map[string]any{"title": "Renamed"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("patch status = %d body=%s", resp.StatusCode, data)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		var frame wsFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Kind == kindSessionStatus && strings.Contains(string(frame.Payload), "Renamed") {
			return
		}
	}
	t.Fatal("rename event not broadcast")
}

func TestAuthVerifyIsPublicAndSideEffectFree(t *testing.T) {
	env := newTestEnvWithToken(t, "right-token")
	cases := []struct {
		path       string
		authorized bool
	}{
		{"/api/auth/verify", false},
		{"/api/auth/verify?token=right-token", true},
		{"/api/auth/verify?token=wrong", false},
	}
	for _, tc := range cases {
		resp, data := env.do(t, http.MethodGet, tc.path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", tc.path, resp.StatusCode, data)
		}
		var body struct {
			Required bool `json:"required"`
			OK       bool `json:"ok"`
		}
		if err := json.Unmarshal(data, &body); err != nil {
			t.Fatal(err)
		}
		if !body.Required || body.OK != tc.authorized {
			t.Fatalf("%s body = %+v", tc.path, body)
		}
	}
}
