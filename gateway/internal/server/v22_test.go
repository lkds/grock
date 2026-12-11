package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

func newEnvWithDriver(t *testing.T, drv driver.AgentDriver) *testEnv {
	t.Helper()
	return newTestEnvWithConfig(t, "", func(cfg *Config) {
		reg := driver.NewRegistry()
		if err := reg.Register(drv); err != nil {
			t.Fatal(err)
		}
		cfg.Registry = reg
	})
}

type v22Driver struct {
	*fakeDriver
	id         string
	configOpts json.RawMessage
	native     []driver.NativeSessionInfo
	replay     []driver.UnifiedEvent
	imports    int
	mu         sync.Mutex
}

func newV22Driver(root, id string) *v22Driver {
	return &v22Driver{
		fakeDriver: newFakeDriver("stream", root),
		id:         id,
		configOpts: json.RawMessage(`[{"id":"model","currentValue":"m1"}]`),
	}
}

func (d *v22Driver) Info() driver.DriverInfo {
	info := d.fakeDriver.Info()
	info.ID = d.id
	info.Name = d.id
	return info
}

func (d *v22Driver) ListNativeSessions(context.Context) ([]driver.NativeSessionInfo, error) {
	return d.native, nil
}

func (d *v22Driver) ImportSession(ctx context.Context, nativeSessionID, cwd string, onReplay func(driver.UnifiedEvent)) (*driver.SessionInitResult, error) {
	d.mu.Lock()
	d.imports++
	replay := append([]driver.UnifiedEvent(nil), d.replay...)
	d.mu.Unlock()
	for _, ev := range replay {
		onReplay(ev)
	}
	return &driver.SessionInitResult{
		NativeSessionID: nativeSessionID,
		ConfigOptions:   d.configOpts,
	}, nil
}

type v22Provider struct {
	*fakeDriver
	id    string
	opts  json.RawMessage
	calls int
	mu    sync.Mutex
}

func (d *v22Provider) Info() driver.DriverInfo {
	info := d.fakeDriver.Info()
	info.ID = d.id
	info.Name = d.id
	return info
}

func (d *v22Provider) DefaultConfigOptions(context.Context) (json.RawMessage, error) {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	return d.opts, nil
}

// ---- 1.1 sensitive paths + active-document headers --------------------

func TestAllFilePathsVisibleToAuthenticatedUsers(t *testing.T) {
	env := newTestEnv(t)
	files := []string{
		filepath.Join(env.root, ".ssh", "id_rsa"),
		filepath.Join(env.root, ".gemini", "settings.json"),
		filepath.Join(env.root, ".aws", "credentials"),
		filepath.Join(env.root, "grock-release.jks"),
		filepath.Join(env.root, "grock.db"),
		filepath.Join(env.root, "prod.env"),
		filepath.Join(env.root, "server.pem"),
	}
	for _, path := range files {
		writeTestFile(t, path, []byte("secret"))
	}
	for _, path := range files {
		for _, ep := range []string{"/api/files/raw", "/api/files/preview"} {
			resp, body := rawGet(t, env.ts.URL, ep+"?path="+url.QueryEscape(path))
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "secret") {
				t.Fatalf("%s %s status = %d body=%s", ep, path, resp.StatusCode, body)
			}
		}
	}

	sshDir := filepath.Join(env.root, ".ssh")
	for _, ep := range []string{"/api/files/tree", "/api/workspaces"} {
		resp, body := rawGet(t, env.ts.URL, ep+"?dir="+url.QueryEscape(sshDir))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s sensitive dir status = %d body=%s", ep, resp.StatusCode, body)
		}
	}

	resp, body := rawGet(t, env.ts.URL, "/api/files/tree")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tree status = %d body=%s", resp.StatusCode, body)
	}
	var tree struct {
		Entries []fileTreeEntry `json:"entries"`
	}
	if err := json.Unmarshal(body, &tree); err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, entry := range tree.Entries {
		seen[entry.Name] = true
	}
	for _, name := range []string{".ssh", ".gemini", ".aws", "grock.db", "grock-release.jks", "prod.env", "server.pem"} {
		if !seen[name] {
			t.Fatalf("entry %q missing from tree: %+v", name, tree.Entries)
		}
	}
}

func TestActiveDocumentHeaders(t *testing.T) {
	env := newTestEnv(t)
	writeTestFile(t, filepath.Join(env.root, "page.html"), []byte(`<html><body><script>alert(1)</script></body></html>`))
	writeTestFile(t, filepath.Join(env.root, "page.xhtml"), []byte(`<html xmlns="http://www.w3.org/1999/xhtml"></html>`))
	writeTestFile(t, filepath.Join(env.root, "vector.svg"), []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
	writeTestFile(t, filepath.Join(env.root, "data.xml"), []byte(`<root/>`))

	cases := []struct {
		name       string
		wantAttach bool
	}{
		{"page.html", false},
		{"page.xhtml", false},
		{"vector.svg", false},
		{"data.xml", false},
	}
	for _, tc := range cases {
		path := filepath.Join(env.root, tc.name)
		resp, body := rawGet(t, env.ts.URL, "/api/files/raw?path="+url.QueryEscape(path))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", tc.name, resp.StatusCode, body)
		}
		if got := resp.Header.Get("Content-Security-Policy"); got != "sandbox" {
			t.Errorf("%s CSP = %q", tc.name, got)
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s nosniff = %q", tc.name, got)
		}
		cd := resp.Header.Get("Content-Disposition")
		if tc.wantAttach && !strings.HasPrefix(cd, "attachment") {
			t.Errorf("%s content-disposition = %q, want attachment", tc.name, cd)
		}
		if !tc.wantAttach && cd != "" {
			t.Errorf("%s content-disposition = %q, want empty", tc.name, cd)
		}
	}
}

func TestConfigOptionsStripModeGroup(t *testing.T) {
	root := t.TempDir()
	provider := &v22Provider{
		fakeDriver: newFakeDriver("stream", root),
		id:         "modeprov",
		opts:       json.RawMessage(`[{"id":"model","currentValue":"m1"},{"id":"mode","category":"mode","currentValue":"default","options":[{"value":"default"}]}]`),
	}
	env := newEnvWithDriver(t, provider)
	resp, data := env.do(t, http.MethodGet, "/api/drivers/"+provider.id+"/config-options", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config-options = %d %s", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), "m1") {
		t.Fatalf("model option missing: %s", data)
	}
	if strings.Contains(string(data), `"mode"`) {
		t.Fatalf("mode option leaked into configOptions: %s", data)
	}
}

// ---- 1.2 WS backfill + tail pagination --------------------------------

func TestWSBackfillThousandsNoDrop(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)
	ctx := context.Background()
	const history = 2600
	for i := 0; i < history; i++ {
		if _, err := env.st.AppendEvent(ctx, sess.ID, "text", mustJSON(map[string]string{"text": fmt.Sprintf("e%d", i)})); err != nil {
			t.Fatal(err)
		}
	}

	conn, state := env.dialWSRaw(t, sess.ID, "&lastSeq=0")
	if state.Type != "session_state" {
		t.Fatalf("first frame = %s", state.Type)
	}
	var payload struct {
		LastSeq uint64 `json:"lastSeq"`
	}
	_ = json.Unmarshal(state.Payload, &payload)
	if payload.LastSeq != history {
		t.Fatalf("snapshot lastSeq = %d, want %d", payload.LastSeq, history)
	}

	seqs := make([]uint64, 0, history)
	for len(seqs) < history {
		f := readFrame(t, conn)
		if f.Seq == 0 {
			continue
		}
		seqs = append(seqs, f.Seq)
	}
	for i, seq := range seqs {
		if seq != uint64(i+1) {
			t.Fatalf("backfill gap at %d: got %d", i, seq)
		}
	}

	for i := 0; i < 5; i++ {
		env.srv.appendEvent(sess.ID, "text", mustJSON(map[string]string{"text": "live"}))
	}
	for i := 0; i < 5; i++ {
		f := readFrame(t, conn)
		want := uint64(history + i + 1)
		if f.Seq != want {
			t.Fatalf("live seq[%d] = %d, want %d", i, f.Seq, want)
		}
	}
}

func TestListEventsTailAndBeforeSeq(t *testing.T) {
	env := newTestEnv(t)
	sess := env.createSession(t)
	ctx := context.Background()
	for i := 0; i < 23; i++ {
		if _, err := env.st.AppendEvent(ctx, sess.ID, "text", mustJSON(map[string]string{"text": "x"})); err != nil {
			t.Fatal(err)
		}
	}
	type page struct {
		SessionID string        `json:"sessionId"`
		Events    []store.Event `json:"events"`
		LastSeq   uint64        `json:"lastSeq"`
		OldestSeq uint64        `json:"oldestSeq"`
		HasMore   bool          `json:"hasMore"`
	}
	get := func(query string) page {
		resp, body := env.do(t, http.MethodGet, "/api/sessions/"+sess.ID+"/events?"+query, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", query, resp.StatusCode, body)
		}
		var out page
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	tail := get("tail=1&limit=5")
	if len(tail.Events) != 5 || tail.Events[0].Seq != 19 || tail.Events[4].Seq != 23 {
		t.Fatalf("tail = %+v", tail.Events)
	}
	if tail.LastSeq != 23 || tail.OldestSeq != 19 || !tail.HasMore {
		t.Fatalf("tail metadata = %+v", tail)
	}

	before := get("beforeSeq=19&limit=5")
	if len(before.Events) != 5 || before.Events[0].Seq != 14 || before.Events[4].Seq != 18 {
		t.Fatalf("before = %+v", before.Events)
	}
	if before.LastSeq != 23 || before.OldestSeq != 14 || !before.HasMore {
		t.Fatalf("before metadata = %+v", before)
	}

	// afterSeq remains byte-for-byte compatible.
	after := get("afterSeq=20&limit=2")
	if len(after.Events) != 2 || after.Events[0].Seq != 21 || after.Events[1].Seq != 22 {
		t.Fatalf("after = %+v", after.Events)
	}
}

// ---- 1.3 prompt/config self-heal ---------------------------------------

type retryDriver struct {
	*fakeDriver
	id          string
	promptFails int
	configFails int
	mu          sync.Mutex
	prompts     int
	configs     int
}

func (d *retryDriver) Info() driver.DriverInfo {
	info := d.fakeDriver.Info()
	info.ID = d.id
	info.Name = d.id
	return info
}

func (d *retryDriver) Prompt(ctx context.Context, native, cwd string, input driver.PromptInput, emit func(driver.UnifiedEvent)) error {
	d.mu.Lock()
	d.prompts++
	fail := d.promptFails > 0
	if fail {
		d.promptFails--
	}
	d.mu.Unlock()
	if fail {
		return driver.ErrSessionNotFound
	}
	emit(driver.Event(driver.KindTextDelta, map[string]string{"text": "ok"}))
	emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn"}))
	return nil
}

func (d *retryDriver) SetConfigOption(ctx context.Context, native, configID, value string) (json.RawMessage, error) {
	d.mu.Lock()
	d.configs++
	fail := d.configFails > 0
	if fail {
		d.configFails--
	}
	d.mu.Unlock()
	if fail {
		return nil, driver.ErrSessionNotFound
	}
	return json.RawMessage(fmt.Sprintf(`[{"id":%q,"currentValue":%q}]`, configID, value)), nil
}

func TestPromptRetriesAfterSessionNotFoundWithSingleError(t *testing.T) {
	retry := &retryDriver{fakeDriver: newFakeDriver("stream", t.TempDir()), id: "retryprompt", promptFails: 1}
	env := newEnvWithDriver(t, retry)
	resp, data := env.do(t, http.MethodPost, "/api/sessions", map[string]any{"driverId": retry.id, "cwd": env.root, "title": "retry"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", resp.StatusCode, data)
	}
	var sess sessionResponse
	_ = json.Unmarshal(data, &sess)
	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "go"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "idle after retry", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	events, _ := env.st.ListEvents(context.Background(), sess.ID, 0, 100)
	errorsSeen := 0
	textSeen := false
	for _, ev := range events {
		if ev.Kind == driver.KindError {
			errorsSeen++
		}
		if ev.Kind == driver.KindTurnDone {
			textSeen = true
		}
	}
	if errorsSeen != 0 {
		t.Fatalf("successful retry should not persist errors: %+v", events)
	}
	if !textSeen {
		t.Fatalf("turn_done missing: %+v", events)
	}
	retry.mu.Lock()
	prompts := retry.prompts
	retry.mu.Unlock()
	if prompts != 2 {
		t.Fatalf("prompt attempts = %d, want 2", prompts)
	}

	// Both attempts failing must produce exactly one KindError.
	retry.mu.Lock()
	retry.promptFails = 2
	retry.mu.Unlock()
	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/prompt", map[string]any{"text": "fail"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("second prompt = %d %s", resp.StatusCode, data)
	}
	waitFor(t, 3*time.Second, "idle after failure", func() bool {
		s, err := env.st.GetSession(context.Background(), sess.ID)
		return err == nil && s.Status == store.StatusIdle
	})
	events, _ = env.st.ListEvents(context.Background(), sess.ID, 0, 200)
	errorsSeen = 0
	for _, ev := range events {
		if ev.Kind == driver.KindError {
			errorsSeen++
		}
	}
	if errorsSeen != 1 {
		t.Fatalf("KindError count = %d, want 1: %+v", errorsSeen, events)
	}
}

func TestConfigRetriesAfterSessionNotFound(t *testing.T) {
	retry := &retryDriver{fakeDriver: newFakeDriver("stream", t.TempDir()), id: "retryconfig", configFails: 1}
	env := newEnvWithDriver(t, retry)
	resp, data := env.do(t, http.MethodPost, "/api/sessions", map[string]any{"driverId": retry.id, "cwd": env.root})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", resp.StatusCode, data)
	}
	var sess sessionResponse
	_ = json.Unmarshal(data, &sess)
	resp, data = env.do(t, http.MethodPost, "/api/sessions/"+sess.ID+"/config", map[string]any{"configId": "model", "value": "m2"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config = %d %s", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), "m2") {
		t.Fatalf("config body = %s", data)
	}
	retry.mu.Lock()
	configs := retry.configs
	retry.mu.Unlock()
	if configs != 2 {
		t.Fatalf("config attempts = %d, want 2", configs)
	}
}

// ---- 1.4/1.5 config-options, native sessions, import -------------------

func TestDriverConfigOptionsLiveCacheAndProbe(t *testing.T) {
	root := t.TempDir()

	provider := &v22Provider{fakeDriver: newFakeDriver("stream", root), id: "prov", opts: json.RawMessage(`[{"id":"model","currentValue":"live-model"}]`)}
	env := newEnvWithDriver(t, provider)
	resp, data := env.do(t, http.MethodGet, "/api/drivers/"+provider.id+"/config-options", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"source":"live"`) || !strings.Contains(string(data), "live-model") {
		t.Fatalf("provider config-options = %d %s", resp.StatusCode, data)
	}
	_, _ = env.do(t, http.MethodGet, "/api/drivers/"+provider.id+"/config-options", nil)
	provider.mu.Lock()
	calls := provider.calls
	provider.mu.Unlock()
	if calls != 2 {
		t.Fatalf("provider calls = %d, want 2", calls)
	}

	// Non-provider: creating a session auto-populates the cache.
	cacheDrv := newV22Driver(t.TempDir(), "cacheco")
	cacheEnv := newEnvWithDriver(t, cacheDrv)
	resp, data = cacheEnv.do(t, http.MethodPost, "/api/sessions", map[string]any{"driverId": cacheDrv.id, "cwd": cacheEnv.root})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create cache session = %d %s", resp.StatusCode, data)
	}
	resp, data = cacheEnv.do(t, http.MethodGet, "/api/drivers/"+cacheDrv.id+"/config-options", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"source":"cache"`) || !strings.Contains(string(data), "m1") {
		t.Fatalf("cache config-options = %d %s", resp.StatusCode, data)
	}

	// Probe uses a native session but must not create a Grock session row.
	probe := newV22Driver(t.TempDir(), "probeco")
	probeEnv := newEnvWithDriver(t, probe)
	probe.native = []driver.NativeSessionInfo{{NativeSessionID: "native-probe", Cwd: probeEnv.root, Title: "Probe"}}
	resp, data = probeEnv.do(t, http.MethodGet, "/api/drivers/"+probe.id+"/config-options?probe=1", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"source":"probe"`) || !strings.Contains(string(data), "m1") {
		t.Fatalf("probe config-options = %d %s", resp.StatusCode, data)
	}
	sessions, _ := probeEnv.st.ListSessions(context.Background())
	if len(sessions) != 0 {
		t.Fatalf("probe created Grock sessions: %+v", sessions)
	}
}

func TestNativeSessionsAndImportIdempotentWithReplay(t *testing.T) {
	outside := t.TempDir()
	imp := newV22Driver(t.TempDir(), "importer")
	env := newEnvWithDriver(t, imp)
	root := env.root
	imp.native = []driver.NativeSessionInfo{
		{NativeSessionID: "n-already", Cwd: root, Title: "Already"},
		{NativeSessionID: "n-outside", Cwd: outside, Title: "Outside"},
		{NativeSessionID: "n-empty-cwd", Cwd: "", Title: "Default cwd"},
	}
	imp.replay = []driver.UnifiedEvent{
		driver.Event(driver.KindUserMessageDelta, map[string]string{"text": "Hel"}),
		driver.Event(driver.KindUserMessageDelta, map[string]string{"text": "lo"}),
		driver.Event(driver.KindTextDelta, map[string]string{"text": "A"}),
		driver.Event(driver.KindThoughtDelta, map[string]string{"text": "T"}),
		driver.Event(driver.KindTextDelta, map[string]string{"text": "B"}),
		driver.UnifiedEvent{Kind: driver.KindToolCall, Payload: json.RawMessage(`{"toolCallId":"t1","name":"read"}`)},
		driver.Event(driver.KindTurnDone, map[string]string{"stopReason": "end_turn"}),
	}
	// Import the first native session, then verify idempotency.
	resp, data := env.do(t, http.MethodPost, "/api/sessions/import", map[string]any{
		"driverId": imp.id, "nativeSessionId": "n-already", "cwd": root, "title": "Imported",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import = %d %s", resp.StatusCode, data)
	}
	var imported sessionResponse
	if err := json.Unmarshal(data, &imported); err != nil {
		t.Fatal(err)
	}
	if imported.NativeSessionID != "n-already" || imported.Title != "Imported" {
		t.Fatalf("imported session = %+v", imported)
	}
	resp, data = env.do(t, http.MethodPost, "/api/sessions/import", map[string]any{
		"driverId": imp.id, "nativeSessionId": "n-already", "cwd": root,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second import = %d %s", resp.StatusCode, data)
	}
	var again sessionResponse
	_ = json.Unmarshal(data, &again)
	if again.ID != imported.ID {
		t.Fatalf("idempotent import returned %s, want %s", again.ID, imported.ID)
	}

	events, err := env.st.ListEvents(context.Background(), imported.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 5 {
		t.Fatalf("merged replay events = %+v", events)
	}
	var user struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(events[0].Payload, &user)
	if events[0].Kind != kindUserMessage || user.Text != "Hello" {
		t.Fatalf("merged user message = %+v", events[0])
	}
	if events[1].Kind != "text" || events[2].Kind != "thought" || events[3].Kind != "text" {
		t.Fatalf("replay order = %+v", events)
	}
	if events[4].Kind != driver.KindToolCall {
		t.Fatalf("tool replay = %+v", events[4])
	}

	resp, data = env.do(t, http.MethodGet, "/api/drivers/"+imp.id+"/native-sessions", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("native sessions = %d %s", resp.StatusCode, data)
	}
	var native struct {
		Supported bool                `json:"supported"`
		Sessions  []nativeSessionItem `json:"sessions"`
	}
	if err := json.Unmarshal(data, &native); err != nil {
		t.Fatal(err)
	}
	if !native.Supported || len(native.Sessions) != 3 {
		t.Fatalf("native sessions = %+v", native)
	}
	if native.Sessions[0].NativeSessionID != "n-already" || native.Sessions[0].ImportedSessionID != imported.ID {
		t.Fatalf("imported marker = %+v", native.Sessions[0])
	}
	if native.Sessions[1].NativeSessionID != "n-outside" || native.Sessions[1].Cwd != outside {
		t.Fatalf("outside cwd = %+v", native.Sessions[1])
	}
	if native.Sessions[2].NativeSessionID != "n-empty-cwd" || native.Sessions[2].Cwd != root {
		t.Fatalf("default cwd = %+v", native.Sessions[2])
	}
}

func TestImportSessionOutsideAllowedRoot(t *testing.T) {
	outside := t.TempDir()
	imp := newV22Driver(t.TempDir(), "importer-outside")
	env := newEnvWithDriver(t, imp)
	resp, data := env.do(t, http.MethodPost, "/api/sessions/import", map[string]any{
		"driverId": imp.id, "nativeSessionId": "n-outside", "cwd": outside, "title": "Outside",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("import outside = %d %s", resp.StatusCode, data)
	}
	var imported sessionResponse
	if err := json.Unmarshal(data, &imported); err != nil {
		t.Fatal(err)
	}
	if imported.Cwd != outside {
		t.Fatalf("imported cwd = %q, want %q", imported.Cwd, outside)
	}
}

// ---- 1.6 git status + diff --------------------------------------------

func runGitTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestFileGitStatusAndDiff(t *testing.T) {
	env := newTestEnv(t)
	runGitTest(t, env.root, "init", "-q")
	runGitTest(t, env.root, "config", "user.email", "t@example.com")
	runGitTest(t, env.root, "config", "user.name", "t")
	writeTestFile(t, filepath.Join(env.root, "old.txt"), []byte("one\ntwo\n"))
	runGitTest(t, env.root, "add", "old.txt")
	runGitTest(t, env.root, "commit", "-qm", "init")
	writeTestFile(t, filepath.Join(env.root, "old.txt"), []byte("one\nchanged\n"))
	writeTestFile(t, filepath.Join(env.root, "new.txt"), []byte("a\nb\n"))
	writeTestFile(t, filepath.Join(env.root, "secret.pem"), []byte("secret"))
	writeTestFile(t, filepath.Join(env.root, ".ssh", "id_rsa"), []byte("secret"))

	resp, data := env.do(t, http.MethodGet, "/api/files/git?dir="+url.QueryEscape(env.root), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("git status = %d %s", resp.StatusCode, data)
	}
	var status gitStatusResponse
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	if !status.IsRepo || status.Root != env.root || status.Branch == "" {
		t.Fatalf("git status = %+v", status)
	}
	byPath := make(map[string]gitFileStatus)
	for _, f := range status.Files {
		byPath[f.Path] = f
	}
	if f, ok := byPath["old.txt"]; !ok || f.Status != "M" || f.Added != 1 || f.Deleted != 1 {
		t.Fatalf("old.txt status = %+v", byPath["old.txt"])
	}
	if f, ok := byPath["new.txt"]; !ok || f.Status != "?" || !f.Untracked || f.Added != 2 {
		t.Fatalf("new.txt status = %+v", byPath["new.txt"])
	}
	if _, ok := byPath["secret.pem"]; !ok {
		t.Fatal("untracked secret.pem should be listed")
	}
	foundSSH := false
	for path := range byPath {
		if path == ".ssh" || strings.HasPrefix(path, ".ssh/") {
			foundSSH = true
			break
		}
	}
	if !foundSSH {
		t.Fatalf("untracked .ssh directory should be listed: %+v", byPath)
	}

	resp, data = env.do(t, http.MethodGet, "/api/files/git?dir="+url.QueryEscape(env.root)+"&path=old.txt", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("diff = %d %s", resp.StatusCode, data)
	}
	var diff gitDiffResponse
	if err := json.Unmarshal(data, &diff); err != nil {
		t.Fatal(err)
	}
	if diff.Status != "M" || !strings.Contains(diff.Diff, "-two") || !strings.Contains(diff.Diff, "+changed") || diff.Truncated {
		t.Fatalf("diff = %+v", diff)
	}

	resp, data = env.do(t, http.MethodGet, "/api/files/git?dir="+url.QueryEscape(env.root)+"&path=new.txt", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("untracked diff = %d %s", resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, &diff); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff.Diff, "diff --git") || !strings.Contains(diff.Diff, "+a") {
		t.Fatalf("untracked diff = %+v", diff)
	}

	resp, data = env.do(t, http.MethodGet, "/api/files/git?dir="+url.QueryEscape(env.root)+"&path=secret.pem", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("secret diff status = %d body=%s", resp.StatusCode, data)
	}

	nonRepo := newTestEnv(t)
	resp, data = nonRepo.do(t, http.MethodGet, "/api/files/git?dir="+url.QueryEscape(nonRepo.root), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("non-repo = %d %s", resp.StatusCode, data)
	}
	var notRepo gitStatusResponse
	_ = json.Unmarshal(data, &notRepo)
	if notRepo.IsRepo || len(notRepo.Files) != 0 {
		t.Fatalf("non-repo response = %+v", notRepo)
	}
}
