package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"grock/gateway/internal/store"
)

// --- embedded PWA / static routing -------------------------------------

func TestEmbeddedWebUIAssets(t *testing.T) {
	env := newTestEnv(t)

	cases := []struct {
		path     string
		ctype    string
		contains []string
	}{
		{"/", "text/html", []string{"<title>Grock</title>", "/app.css", "/app.js", "/manifest.json"}},
		{"/index.html", "text/html", []string{"Grock"}},
		{"/app.css", "text/css", []string{"#09090B", "#FAFAFA", "env(safe-area-inset-bottom"}},
		{"/app.js", "text/javascript", []string{
			"__grockOnVoiceResult", "__grockOpenSession", "__grockHandleBack",
			"GrockNative", "seq_sync", "lastSeq",
		}},
		{"/manifest.json", "application/manifest+json", []string{`"name": "Grock"`, `"display": "standalone"`, `"theme_color": "#09090B"`}},
		{"/icon.svg", "image/svg+xml", []string{"<svg", "#09090B"}},
	}
	for _, tc := range cases {
		resp, body := env.do(t, http.MethodGet, tc.path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", tc.path, resp.StatusCode, body)
		}
		if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, tc.ctype) {
			t.Fatalf("%s content-type = %q, want prefix %q", tc.path, got, tc.ctype)
		}
		for _, want := range tc.contains {
			if !strings.Contains(string(body), want) {
				t.Fatalf("%s body missing %q", tc.path, want)
			}
		}
	}

	// The manifest must stay valid JSON with the required PWA fields.
	resp, body := env.do(t, http.MethodGet, "/manifest.json", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest status = %d", resp.StatusCode)
	}
	var manifest map[string]any
	if err := json.Unmarshal(body, &manifest); err != nil {
		t.Fatalf("manifest JSON: %v", err)
	}
	if manifest["name"] != "Grock" || manifest["display"] != "standalone" ||
		manifest["theme_color"] != "#09090B" || manifest["background_color"] != "#09090B" {
		t.Fatalf("manifest = %+v", manifest)
	}
}

func TestStaticRoutesDoNotShadowAPIOrUnknownPaths(t *testing.T) {
	env := newTestEnv(t)

	resp, body := env.do(t, http.MethodGet, "/api/health", nil)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("health = %d %s (%s)", resp.StatusCode, body, resp.Header.Get("Content-Type"))
	}

	// Creating a session through the API still works with the UI mounted.
	sess := env.createSession(t)
	if sess.ID == "" {
		t.Fatal("empty session id")
	}

	if resp, _ := env.do(t, http.MethodGet, "/nope", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/nope status = %d, want 404", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodGet, "/api/nope", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/api/nope status = %d, want 404", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodGet, "/ws", nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("/ws status = %d, want 400", resp.StatusCode)
	}
}

func TestStaticShellAccessibleWithToken(t *testing.T) {
	const token = "s3cret-token"
	env := newTestEnvWithToken(t, token)

	// The app shell and its assets must load without an Authorization header
	// so a browser can present a token prompt / read it from the URL.
	for _, p := range []string{"/", "/app.css", "/app.js", "/manifest.json", "/icon.svg"} {
		resp, body := env.do(t, http.MethodGet, p, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s without token = %d %s", p, resp.StatusCode, body)
		}
	}

	// API and downloads stay protected.
	if resp, _ := env.do(t, http.MethodGet, "/api/health", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("api without token = %d", resp.StatusCode)
	}
	if resp, _ := env.do(t, http.MethodGet, "/download/grock.apk", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("download without token = %d", resp.StatusCode)
	}

	// Query-string token (what the WebSocket/APK links use) is accepted.
	resp, body := env.do(t, http.MethodGet, "/api/health?token="+token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("api with query token = %d %s", resp.StatusCode, body)
	}

	// Bearer header is accepted too.
	req, err := http.NewRequest(http.MethodGet, env.ts.URL+"/api/sessions", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = env.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("api with bearer = %d", resp.StatusCode)
	}
}

func TestDownloadAPK(t *testing.T) {
	apk := []byte("PK\x03\x04grock-test-apk-bytes")
	apkPath := filepath.Join(t.TempDir(), "grock-android.apk")
	if err := os.WriteFile(apkPath, apk, 0o644); err != nil {
		t.Fatal(err)
	}
	env := newTestEnvWithConfig(t, "", func(c *Config) { c.APKPath = apkPath })

	resp, body := env.do(t, http.MethodGet, "/download/grock.apk", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("apk status = %d body=%s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/vnd.android.package-archive" {
		t.Fatalf("apk content-type = %q", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "grock-android.apk") {
		t.Fatalf("apk disposition = %q", cd)
	}
	if !bytes.Equal(body, apk) {
		t.Fatalf("apk body mismatch: %q", body)
	}
}

func TestDownloadAPKMissing(t *testing.T) {
	env := newTestEnvWithConfig(t, "", func(c *Config) {
		c.APKPath = filepath.Join(t.TempDir(), "does-not-exist.apk")
	})
	if resp, _ := env.do(t, http.MethodGet, "/download/grock.apk", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing apk status = %d", resp.StatusCode)
	}
}

// --- M2 review fixes ---------------------------------------------------

func TestBindNativeSessionMarksDriverKeyNotSessionID(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)

	payload := json.RawMessage(`{"nativeSessionId":"native-bound-key"}`)
	env.srv.bindNativeSession(sess.ID, payload)

	updated, err := env.st.GetSession(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.NativeSessionID != "native-bound-key" {
		t.Fatalf("native id = %q", updated.NativeSessionID)
	}
	if !env.srv.isNativeLoaded("fake", "native-bound-key") {
		t.Fatal("native session not marked loaded under driver id")
	}
	if env.srv.isNativeLoaded(sess.ID, "native-bound-key") {
		t.Fatal("native session incorrectly keyed by gateway session id")
	}
}

func TestTurnDonePushSuppressedWhileOnline(t *testing.T) {
	env := newTestEnv(t)
	hookCh := make(chan map[string]any, 4)
	hook := newJSONServer(t, hookCh)

	resp, data := env.do(t, http.MethodPut, "/api/settings/push", map[string]any{
		"enabled":            true,
		"webhookUrl":         hook.URL,
		"notifyOnPermission": true,
		"notifyOnTurnDone":   true,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put push = %d %s", resp.StatusCode, data)
	}

	env.drv.mu.Lock()
	env.drv.mode = "block"
	env.drv.mu.Unlock()
	sess := env.createSession(t)

	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "online turn"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	select {
	case <-env.drv.promptStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("driver prompt did not start")
	}

	conn := env.dialWS(t, sess.ID, "")
	env.drv.release()
	waitFor(t, 3*time.Second, "idle", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})

	// Online client: no out-of-band push should arrive.
	select {
	case ev := <-hookCh:
		t.Fatalf("unexpected push while online: %+v", ev)
	case <-time.After(700 * time.Millisecond):
	}

	// Go offline: the next turn must push.
	_ = conn.Close()
	waitFor(t, 2*time.Second, "hub empty", func() bool { return env.srv.hub.Count(sess.ID) == 0 })

	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "offline turn"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("second prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "idle after offline turn", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})

	select {
	case ev := <-hookCh:
		if ev["event"] != "turn_done" || ev["sessionId"] != sess.ID {
			t.Fatalf("push event = %+v", ev)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("offline turn_done push not delivered")
	}
}

func TestVersionIsTwoDotTwo(t *testing.T) {
	if Version != "2.2.0" {
		t.Fatalf("Version = %q, want 2.2.0", Version)
	}
}
