package server

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

// restoreOption mirrors one ACP configOptions element. It is distinct from
// configOptionEntry so tests can build fixtures verbatim.
type restoreOption struct {
	ID           string `json:"id"`
	CurrentValue string `json:"currentValue"`
}

// restoreDriver is a deterministic fake that models a real ACP agent losing
// config state on session/load: LoadSession resets options to resetOptions.
type restoreDriver struct {
	id string

	mu           sync.Mutex
	resetOptions []restoreOption
	options      []restoreOption
	loadCalls    int
	configCalls  []string
	promptCalls  int
}

func newRestoreDriver(reset []restoreOption) *restoreDriver {
	return &restoreDriver{id: "fake", resetOptions: reset, options: cloneRestoreOptions(reset)}
}

func cloneRestoreOptions(in []restoreOption) []restoreOption {
	out := make([]restoreOption, len(in))
	copy(out, in)
	return out
}

func (d *restoreDriver) optionsJSONLocked() json.RawMessage {
	raw, _ := json.Marshal(d.options)
	return raw
}

func (d *restoreDriver) Info() driver.DriverInfo {
	return driver.DriverInfo{
		ID:        d.id,
		Name:      "Restore Agent",
		Protocol:  "test",
		Available: true,
		Capabilities: driver.DriverCapabilities{
			SupportsResume:        true,
			SupportsConfigOptions: true,
		},
	}
}
func (d *restoreDriver) Start(context.Context) error { return nil }
func (d *restoreDriver) Stop() error                 { return nil }

func (d *restoreDriver) NewSession(context.Context, string, map[string]any) (*driver.SessionInitResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return &driver.SessionInitResult{NativeSessionID: "native-1", ConfigOptions: d.optionsJSONLocked()}, nil
}

func (d *restoreDriver) LoadSession(context.Context, string, string) (*driver.SessionInitResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadCalls++
	// session/load resets driver state to the agent defaults.
	d.options = cloneRestoreOptions(d.resetOptions)
	return &driver.SessionInitResult{NativeSessionID: "native-1", ConfigOptions: d.optionsJSONLocked()}, nil
}

func (d *restoreDriver) Prompt(context.Context, string, string, driver.PromptInput, func(driver.UnifiedEvent)) error {
	d.mu.Lock()
	d.promptCalls++
	d.mu.Unlock()
	return nil
}

func (d *restoreDriver) Cancel(context.Context, string) error { return nil }

func (d *restoreDriver) SetConfigOption(_ context.Context, _, configID, value string) (json.RawMessage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.configCalls = append(d.configCalls, configID+"="+value)
	found := false
	for i := range d.options {
		if strings.EqualFold(d.options[i].ID, configID) {
			d.options[i].CurrentValue = value
			found = true
			break
		}
	}
	if !found {
		d.options = append(d.options, restoreOption{ID: configID, CurrentValue: value})
	}
	return d.optionsJSONLocked(), nil
}

func (d *restoreDriver) RespondPermission(context.Context, string, json.RawMessage, string, bool) error {
	return nil
}

func (d *restoreDriver) configCallSnapshot() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.configCalls))
	copy(out, d.configCalls)
	return out
}

func newRestoreTestServer(t *testing.T, drv *restoreDriver) (*Server, *store.Memory, *httptest.Server) {
	t.Helper()
	reg := driver.NewRegistry()
	if err := reg.Register(drv); err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory()
	srv := New(Config{
		Addr:        "127.0.0.1:0",
		AllowedRoot: t.TempDir(),
		DataDir:     t.TempDir(),
		Registry:    reg,
		Store:       st,
		Logger:      log.New(io.Discard, "", 0),
	})
	srv.quotaProvidersOverride = []quotaProviderSource{}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})
	return srv, st, ts
}

func seedRestoreSession(t *testing.T, st *store.Memory, desired []restoreOption) store.Session {
	t.Helper()
	raw, err := json.Marshal(sessionConfig{ConfigOptions: mustMarshal(desired)})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sess := store.Session{
		ID:              "s1",
		DriverID:        "fake",
		NativeSessionID: "native-1",
		Cwd:             t.TempDir(),
		Title:           "Restore",
		Status:          store.StatusIdle,
		Config:          raw,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := st.CreateSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	return sess
}

func mustMarshal(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

func storedOptionValues(t *testing.T, st *store.Memory, sessionID string) map[string]string {
	t.Helper()
	sess, err := st.GetSession(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	var cfg sessionConfig
	if err := json.Unmarshal(sess.Config, &cfg); err != nil {
		t.Fatalf("config json = %s: %v", sess.Config, err)
	}
	return configOptionValueMap(cfg.ConfigOptions)
}

var restoreDesired = []restoreOption{
	{ID: "model", CurrentValue: "gemini-4-neon"},
	{ID: "thought_level", CurrentValue: "xhigh"},
	{ID: "mode", CurrentValue: "yolo"},
}

// runPrompt's reload must replay saved config in model -> thought_level order
// and never leave the DB carrying the driver's reloaded defaults.
func TestRunPromptRestoresSessionConfigOnReload(t *testing.T) {
	drv := newRestoreDriver([]restoreOption{
		{ID: "model", CurrentValue: "gemini-default"},
		{ID: "thought_level", CurrentValue: "high"},
		{ID: "mode", CurrentValue: "yolo"},
	})
	srv, st, _ := newRestoreTestServer(t, drv)
	sess := seedRestoreSession(t, st, restoreDesired)

	srv.runPrompt(context.Background(), sess, driver.PromptInput{Text: "hi"})

	calls := drv.configCallSnapshot()
	want := []string{"model=gemini-4-neon", "thought_level=xhigh"}
	if strings.Join(calls, ",") != strings.Join(want, ",") {
		t.Fatalf("SetConfigOption calls = %v, want %v", calls, want)
	}
	values := storedOptionValues(t, st, sess.ID)
	if values["thought_level"] != "xhigh" {
		t.Fatalf("persisted thought_level = %q, want xhigh (options=%v)", values["thought_level"], values)
	}
	if values["model"] != "gemini-4-neon" {
		t.Fatalf("persisted model = %q, want gemini-4-neon", values["model"])
	}
	if drv.loadCalls == 0 {
		t.Fatal("expected LoadSession to be called on reload")
	}
}

// handleConfig changing mode must still restore thought_level, and must not
// replay the stale mode before applying the user's new mode.
func TestHandleConfigRestoresOtherOptionsWithoutReplayingChangedOne(t *testing.T) {
	drv := newRestoreDriver([]restoreOption{
		{ID: "model", CurrentValue: "gemini-default"},
		{ID: "thought_level", CurrentValue: "high"},
		{ID: "mode", CurrentValue: "yolo"},
	})
	srv, st, ts := newRestoreTestServer(t, drv)
	seedRestoreSession(t, st, restoreDesired)

	body := strings.NewReader(`{"configId":"mode","value":"review"}`)
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions/s1/config", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("config status = %d body=%s", resp.StatusCode, raw)
	}

	calls := drv.configCallSnapshot()
	joined := strings.Join(calls, ",")
	if strings.Contains(joined, "mode=yolo") {
		t.Fatalf("stale mode replayed before user change: %v", calls)
	}
	if !strings.Contains(joined, "thought_level=xhigh") {
		t.Fatalf("thought_level not restored: %v", calls)
	}
	if calls[len(calls)-1] != "mode=review" {
		t.Fatalf("user mode change must be applied last: %v", calls)
	}

	values := storedOptionValues(t, st, "s1")
	if values["thought_level"] != "xhigh" {
		t.Fatalf("persisted thought_level = %q, want xhigh", values["thought_level"])
	}
	if values["mode"] != "review" {
		t.Fatalf("persisted mode = %q, want review", values["mode"])
	}
	_ = srv
}
