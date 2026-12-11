package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"grock/gateway/internal/driver"
)

func script(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-codex.sh")
	content := "#!/bin/sh\n" + body
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func newDriver(t *testing.T, bin, root, argsFile string) *Driver {
	t.Helper()
	env := append(os.Environ(), "CODEX_ARGS_FILE="+argsFile)
	return New(Config{Bin: bin, AllowedRoot: root, Env: env})
}

func readArgs(t *testing.T, path string) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && len(data) > 0 {
			return strings.Split(strings.TrimSpace(string(data)), "\n")
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out reading args file %s", path)
	return nil
}

func collectKinds(events []driver.UnifiedEvent) []string {
	out := make([]string, len(events))
	for i, ev := range events {
		out[i] = ev.Kind
	}
	return out
}

func TestInfoExactM2Contract(t *testing.T) {
	d := New(Config{Bin: "definitely-not-a-real-codex-binary"})
	info := d.Info()
	if info.ID != "codex" || info.Name != "Codex CLI (DeepSeek)" || info.Protocol != "codex-exec-jsonl" {
		t.Fatalf("info = %+v", info)
	}
	want := driver.DriverCapabilities{
		InteractivePermissions: false,
		SupportsCancel:         true,
		SupportsResume:         true,
		SupportsImages:         true,
		SupportsConfigOptions:  true,
	}
	if info.Capabilities != want {
		t.Fatalf("capabilities = %+v", info.Capabilities)
	}
	if info.Available {
		t.Fatal("unexpected availability for missing binary")
	}
}

func TestNewSessionValidatesCwd(t *testing.T) {
	root := t.TempDir()
	d := New(Config{Bin: "codex", AllowedRoot: root})
	res, err := d.NewSession(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.NativeSessionID, NewSessionPrefix) {
		t.Fatalf("native id = %q", res.NativeSessionID)
	}
	outside := t.TempDir()
	if _, err := d.NewSession(context.Background(), outside, nil); !errors.Is(err, driver.ErrOutsideAllowedRoot) {
		t.Fatalf("outside cwd error = %v", err)
	}
}

func TestPromptFirstTurnBindsThreadAndNormalizes(t *testing.T) {
	root := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := script(t, `printf '%s\n' "$@" > "$CODEX_ARGS_FILE"
echo '{"type":"thread.started","thread_id":"11111111-1111-1111-1111-111111111111"}'
echo '{"type":"turn.started"}'
echo '{"type":"item.started","item":{"id":"item_0","type":"command_execution","command":"echo HI","status":"in_progress"}}'
echo '{"type":"item.completed","item":{"id":"item_0","type":"command_execution","command":"echo HI","aggregated_output":"HI\n","exit_code":0,"status":"completed"}}'
echo '{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"OK"}}'
echo '{"type":"item.completed","item":{"id":"item_2","type":"reasoning","text":"thinking"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":2}}'
`)
	d := newDriver(t, bin, root, argsFile)
	res, err := d.NewSession(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	var events []driver.UnifiedEvent
	if err := d.Prompt(context.Background(), res.NativeSessionID, root, driver.PromptInput{Text: "hello"}, func(ev driver.UnifiedEvent) {
		events = append(events, ev)
	}); err != nil {
		t.Fatal(err)
	}
	kinds := strings.Join(collectKinds(events), ",")
	for _, want := range []string{
		driver.KindNativeSessionBound, driver.KindToolCall, driver.KindToolUpdate,
		driver.KindTextDelta, driver.KindThoughtDelta, driver.KindUsage, driver.KindTurnDone,
	} {
		if !strings.Contains(kinds, want) {
			t.Errorf("missing %s in %s", want, kinds)
		}
	}
	args := readArgs(t, argsFile)
	if args[0] != "exec" || args[1] != "--skip-git-repo-check" {
		t.Fatalf("args = %v", args)
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, " resume ") || !strings.Contains(joined, "-C "+root) {
		t.Fatalf("first-turn args = %v", args)
	}
	if args[len(args)-1] != "hello" {
		t.Fatalf("prompt missing from args: %v", args)
	}

	// Bind the real thread id and verify the next turn uses resume.
	thread := "11111111-1111-1111-1111-111111111111"
	os.Remove(argsFile)
	events = nil
	if err := d.Prompt(context.Background(), thread, root, driver.PromptInput{Text: "again"}, func(ev driver.UnifiedEvent) {
		events = append(events, ev)
	}); err != nil {
		t.Fatal(err)
	}
	args = readArgs(t, argsFile)
	if len(args) < 2 || args[1] != "resume" {
		t.Fatalf("resume args = %v", args)
	}
	found := false
	for _, a := range args {
		if a == thread {
			found = true
		}
	}
	if !found {
		t.Fatalf("thread id missing from resume args: %v", args)
	}
}

func TestPromptIncrementalTextDedup(t *testing.T) {
	root := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := script(t, `printf '%s\n' "$@" > "$CODEX_ARGS_FILE"
echo '{"type":"thread.started","thread_id":"22222222-2222-2222-2222-222222222222"}'
echo '{"type":"item.started","item":{"id":"m","type":"agent_message","text":"Hel"}}'
echo '{"type":"item.updated","item":{"id":"m","type":"agent_message","text":"Hello"}}'
echo '{"type":"item.completed","item":{"id":"m","type":"agent_message","text":"Hello"}}'
echo '{"type":"turn.completed","usage":{}}'
`)
	d := newDriver(t, bin, root, argsFile)
	res, _ := d.NewSession(context.Background(), root, nil)
	var text strings.Builder
	if err := d.Prompt(context.Background(), res.NativeSessionID, root, driver.PromptInput{Text: "hi"}, func(ev driver.UnifiedEvent) {
		if ev.Kind == driver.KindTextDelta {
			var p struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			text.WriteString(p.Text)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if text.String() != "Hello" {
		t.Fatalf("deduped text = %q", text.String())
	}
}

func TestPromptImagesAndFailedTurn(t *testing.T) {
	root := t.TempDir()
	image := filepath.Join(root, "a.png")
	if err := os.WriteFile(image, []byte("\x89PNG\r\n\x1a\nhello"), 0o644); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := script(t, `printf '%s\n' "$@" > "$CODEX_ARGS_FILE"
echo '{"type":"thread.started","thread_id":"33333333-3333-3333-3333-333333333333"}'
echo '{"type":"turn.failed","message":"boom"}'
`)
	d := newDriver(t, bin, root, argsFile)
	res, _ := d.NewSession(context.Background(), root, nil)
	var events []driver.UnifiedEvent
	err := d.Prompt(context.Background(), res.NativeSessionID, root, driver.PromptInput{
		Text:        "look",
		Attachments: []driver.Attachment{{Path: image, MimeType: "image/png", Name: "a.png"}},
	}, func(ev driver.UnifiedEvent) { events = append(events, ev) })
	if err != nil {
		t.Fatalf("failed turn should be normalized, got %v", err)
	}
	args := strings.Join(readArgs(t, argsFile), " ")
	if !strings.Contains(args, "-i "+image) {
		t.Fatalf("image arg missing: %s", args)
	}
	kinds := strings.Join(collectKinds(events), ",")
	if !strings.Contains(kinds, driver.KindError) || !strings.Contains(kinds, driver.KindTurnDone) {
		t.Fatalf("events = %s", kinds)
	}
	var done struct {
		StopReason string `json:"stopReason"`
	}
	for _, ev := range events {
		if ev.Kind == driver.KindTurnDone {
			_ = json.Unmarshal(ev.Payload, &done)
		}
	}
	if done.StopReason != "error" {
		t.Fatalf("stopReason = %q", done.StopReason)
	}
}

func TestCancelKillsProcessGroup(t *testing.T) {
	root := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := script(t, `printf '%s\n' "$@" > "$CODEX_ARGS_FILE"
echo '{"type":"thread.started","thread_id":"44444444-4444-4444-4444-444444444444"}'
echo '{"type":"turn.started"}'
sleep 30
`)
	d := newDriver(t, bin, root, argsFile)
	res, _ := d.NewSession(context.Background(), root, nil)
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Prompt(context.Background(), res.NativeSessionID, root, driver.PromptInput{Text: "long"}, func(driver.UnifiedEvent) {})
	}()
	deadline := time.Now().Add(5 * time.Second)
	var state *sessionState
	for time.Now().Before(deadline) {
		state = d.lookup(res.NativeSessionID)
		if state != nil {
			state.mu.Lock()
			started := state.cmd != nil && state.active
			state.mu.Unlock()
			if started {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state == nil {
		t.Fatal("session state missing")
	}
	boundDeadline := time.Now().Add(2 * time.Second)
	for d.lookup("44444444-4444-4444-4444-444444444444") == nil && time.Now().Before(boundDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if d.lookup("44444444-4444-4444-4444-444444444444") == nil {
		t.Fatal("bound thread id is not cancelable during the first turn")
	}
	if err := d.Cancel(context.Background(), res.NativeSessionID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-errCh:
	case <-time.After(8 * time.Second):
		t.Fatal("Prompt did not return after Cancel")
	}
	if err := d.Cancel(context.Background(), "missing"); !errors.Is(err, driver.ErrSessionNotFound) {
		t.Fatalf("cancel missing = %v", err)
	}
	if _, err := d.SetConfigOption(context.Background(), res.NativeSessionID, "bogus", "x"); err == nil {
		t.Fatal("unknown config id should be rejected")
	}
	var id json.RawMessage
	if err := d.RespondPermission(context.Background(), res.NativeSessionID, id, "allow", false); !errors.Is(err, driver.ErrUnsupported) {
		t.Fatalf("permission = %v", err)
	}
}

func TestParserSupportsChunkAndSnapshotSemantics(t *testing.T) {
	var got strings.Builder
	p := newJSONLParser(func(ev driver.UnifiedEvent) {
		if ev.Kind == driver.KindTextDelta {
			var v struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(ev.Payload, &v)
			got.WriteString(v.Text)
		}
	}, log.New(io.Discard, "", 0))
	s := &sessionState{id: "s"}
	lines := []string{
		`{"type":"item.updated","item":{"id":"m","type":"agent_message","text":"Hel"}}`,
		`{"type":"item.updated","item":{"id":"m","type":"agent_message","text":"lo"}}`,
		`{"type":"item.completed","item":{"id":"m","type":"agent_message","text":"Hello"}}`,
	}
	for _, line := range lines {
		if err := p.handle([]byte(line), s); err != nil {
			t.Fatal(err)
		}
	}
	if got.String() != "Hello" {
		t.Fatalf("chunk text = %q", got.String())
	}
}

// TestTurnDoneCallbackCanImmediatelyStartNextTurn reproduces the gateway E2E
// race: the client sends Turn 2 from inside the Turn 1 turn_done callback.
// The driver must have released the in-flight flag before that callback runs.
func TestTurnDoneCallbackCanImmediatelyStartNextTurn(t *testing.T) {
	const threadID = "55555555-5555-5555-5555-555555555555"
	root := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := script(t, `echo '{"type":"thread.started","thread_id":"55555555-5555-5555-5555-555555555555"}'
echo '{"type":"turn.completed"}'
`)
	d := newDriver(t, bin, root, argsFile)
	res, err := d.NewSession(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}

	turnDones := 0
	threadRegistered := false
	var secondErr error
	err = d.Prompt(context.Background(), res.NativeSessionID, root, driver.PromptInput{Text: "one"}, func(ev driver.UnifiedEvent) {
		if ev.Kind != driver.KindTurnDone {
			return
		}
		turnDones++
		if turnDones != 1 {
			return
		}
		// The gateway has already persisted this thread id from
		// native_session_bound and sends Turn 2 against it.
		threadRegistered = d.lookup(threadID) != nil
		// Same callback, zero delay: exactly what the gateway client does.
		secondErr = d.Prompt(context.Background(), threadID, root, driver.PromptInput{Text: "two"}, func(ev2 driver.UnifiedEvent) {
			if ev2.Kind == driver.KindTurnDone {
				turnDones++
			}
		})
	})
	if err != nil {
		t.Fatalf("first Prompt() error = %v", err)
	}
	if !threadRegistered {
		t.Fatal("thread id was not registered when turn_done fired")
	}
	if secondErr != nil {
		t.Fatalf("second Prompt() from turn_done callback error = %v", secondErr)
	}
	if turnDones != 2 {
		t.Fatalf("turn_done events = %d, want 2", turnDones)
	}
}

// ---- config options / catalog ----------------------------------------

func writeCatalog(t *testing.T, dir string) (catalogPath, configPath, statePath string) {
	t.Helper()
	catalogPath = filepath.Join(dir, "model-catalog.local.json")
	configPath = filepath.Join(dir, "config.toml")
	statePath = filepath.Join(dir, "sessions.json")
	catalog := `{
  "models": [
    {"slug":"auto","display_name":"Auto","description":"auto model","default_reasoning_level":"medium"},
    {"slug":"m2","display_name":"Model Two","description":"second","default_reasoning_level":"xhigh"}
  ]
}`
	if err := os.WriteFile(catalogPath, []byte(catalog), 0o644); err != nil {
		t.Fatal(err)
	}
	toml := "model = \"m2\"\nmodel_reasoning_effort = \"low\"\n\n[model_providers.x]\nmodel = \"ignored\"\n"
	if err := os.WriteFile(configPath, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	return catalogPath, configPath, statePath
}

func decodeOptions(t *testing.T, raw json.RawMessage) map[string]struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Category     string `json:"category"`
	Type         string `json:"type"`
	CurrentValue string `json:"currentValue"`
	Options      []struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	} `json:"options"`
} {
	t.Helper()
	var list []struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		Category     string `json:"category"`
		Type         string `json:"type"`
		CurrentValue string `json:"currentValue"`
		Options      []struct {
			Value string `json:"value"`
			Name  string `json:"name"`
		} `json:"options"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("configOptions %s: %v", raw, err)
	}
	out := make(map[string]struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		Category     string `json:"category"`
		Type         string `json:"type"`
		CurrentValue string `json:"currentValue"`
		Options      []struct {
			Value string `json:"value"`
			Name  string `json:"name"`
		} `json:"options"`
	})
	for _, o := range list {
		out[o.ID] = o
	}
	return out
}

func TestCatalogDefaultsAndConfigOptions(t *testing.T) {
	dir := t.TempDir()
	catalogPath, configPath, statePath := writeCatalog(t, dir)
	root := t.TempDir()
	d := New(Config{Bin: "codex", AllowedRoot: root, CatalogPath: catalogPath, ConfigPath: configPath, StatePath: statePath})
	res, err := d.NewSession(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	opts := decodeOptions(t, res.ConfigOptions)
	if len(opts) != 3 {
		t.Fatalf("config groups = %d (%s)", len(opts), res.ConfigOptions)
	}
	if opts["model"].Category != "model" || opts["model"].CurrentValue != "m2" {
		t.Fatalf("model option = %+v", opts["model"])
	}
	if len(opts["model"].Options) != 2 || opts["model"].Options[1].Value != "m2" {
		t.Fatalf("model choices = %+v", opts["model"].Options)
	}
	if opts["thought_level"].CurrentValue != "low" || len(opts["thought_level"].Options) != 4 {
		t.Fatalf("thought option = %+v", opts["thought_level"])
	}
	if opts["mode"].CurrentValue != "full-auto" || len(opts["mode"].Options) != 3 {
		t.Fatalf("mode option = %+v", opts["mode"])
	}
}

func TestCatalogFallbackWhenFilesMissing(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(t.TempDir(), "nope")
	d := New(Config{Bin: "codex", AllowedRoot: root, CatalogPath: missing, ConfigPath: missing, StatePath: filepath.Join(t.TempDir(), "s.json")})
	res, err := d.NewSession(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	opts := decodeOptions(t, res.ConfigOptions)
	if len(opts["model"].Options) < 5 {
		t.Fatalf("fallback models = %+v", opts["model"].Options)
	}
	if opts["model"].CurrentValue == "" || opts["thought_level"].CurrentValue == "" || opts["mode"].CurrentValue == "" {
		t.Fatalf("fallback config missing defaults: %s", res.ConfigOptions)
	}
}

func TestSetConfigOptionPersistsAcrossReload(t *testing.T) {
	dir := t.TempDir()
	catalogPath, configPath, statePath := writeCatalog(t, dir)
	root := t.TempDir()
	d := New(Config{Bin: "codex", AllowedRoot: root, CatalogPath: catalogPath, ConfigPath: configPath, StatePath: statePath})
	res, err := d.NewSession(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ id, value, want string }{
		{"model", "auto", "auto"},
		{"thought_level", "xhigh", "xhigh"},
		// Persisted legacy modes are overridden to full-auto.
		{"mode", "read-only", ModeFullAuto},
	}
	for _, c := range cases {
		raw, err := d.SetConfigOption(context.Background(), res.NativeSessionID, c.id, c.value)
		if err != nil {
			t.Fatalf("set %s: %v", c.id, err)
		}
		if got := decodeOptions(t, raw)[c.id].CurrentValue; got != c.want {
			t.Fatalf("%s not applied: got %q want %q: %s", c.id, got, c.want, raw)
		}
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("state file: %v", err)
	}
	if !strings.Contains(string(data), ModeFullAuto) || !strings.Contains(string(data), "xhigh") {
		t.Fatalf("state file = %s", data)
	}

	// A fresh driver (gateway restart) must restore the persisted choices,
	// while mode remains pinned to full-auto.
	d2 := New(Config{Bin: "codex", AllowedRoot: root, CatalogPath: catalogPath, ConfigPath: configPath, StatePath: statePath})
	loaded, err := d2.LoadSession(context.Background(), res.NativeSessionID, root)
	if err != nil {
		t.Fatal(err)
	}
	opts := decodeOptions(t, loaded.ConfigOptions)
	if opts["model"].CurrentValue != "auto" || opts["thought_level"].CurrentValue != "xhigh" || opts["mode"].CurrentValue != ModeFullAuto {
		t.Fatalf("restored options = %s", loaded.ConfigOptions)
	}
}

func TestSetConfigOptionRejectsInvalidValues(t *testing.T) {
	dir := t.TempDir()
	catalogPath, configPath, statePath := writeCatalog(t, dir)
	root := t.TempDir()
	d := New(Config{Bin: "codex", AllowedRoot: root, CatalogPath: catalogPath, ConfigPath: configPath, StatePath: statePath})
	res, _ := d.NewSession(context.Background(), root, nil)
	for _, c := range []struct{ id, value string }{
		{"model", "nope"}, {"thought_level", "ultra"}, {"mode", "yolo"}, {"other", "x"},
	} {
		if _, err := d.SetConfigOption(context.Background(), res.NativeSessionID, c.id, c.value); err == nil {
			t.Fatalf("%s=%s should fail", c.id, c.value)
		}
	}
	if _, err := d.SetConfigOption(context.Background(), "missing", "model", "auto"); !errors.Is(err, driver.ErrSessionNotFound) {
		t.Fatalf("missing session = %v", err)
	}
}

func TestBuildArgsAppliesModelThoughtAndMode(t *testing.T) {
	cwd := "/work"
	base := sessionPrefs{Model: "m2", ThoughtLevel: "high"}
	cases := []struct {
		name   string
		thread string
		prefs  sessionPrefs
		want   []string
		absent []string
	}{
		{
			name:   "first-full-auto",
			prefs:  sessionPrefs{Model: "m2", ThoughtLevel: "high", Mode: ModeFullAuto},
			want:   []string{"--dangerously-bypass-approvals-and-sandbox", "-m", "m2", "model_reasoning_effort=\"high\"", "-C", cwd},
			absent: []string{"-s", "sandbox_mode"},
		},
		{
			name:   "first-workspace-write",
			prefs:  sessionPrefs{Model: base.Model, ThoughtLevel: base.ThoughtLevel, Mode: ModeWorkspaceWrite},
			want:   []string{"-s", "workspace-write", "-m", "m2"},
			absent: []string{"--dangerously-bypass-approvals-and-sandbox", "sandbox_mode"},
		},
		{
			name:   "resume-read-only",
			thread: "11111111-1111-1111-1111-111111111111",
			prefs:  sessionPrefs{Model: base.Model, ThoughtLevel: base.ThoughtLevel, Mode: ModeReadOnly},
			want:   []string{"resume", "-c", "sandbox_mode=\"read-only\"", "-m", "m2", "11111111-1111-1111-1111-111111111111"},
			absent: []string{"-s", "--dangerously-bypass-approvals-and-sandbox", "-C"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := buildArgs(cwd, tc.thread, tc.prefs, nil, "hi")
			joined := strings.Join(args, "\x00")
			for _, w := range tc.want {
				if !strings.Contains(joined, w) {
					t.Fatalf("args missing %q: %v", w, args)
				}
			}
			for _, a := range tc.absent {
				if a == "-s" {
					for _, arg := range args {
						if arg == "-s" {
							t.Fatalf("args unexpectedly contain -s: %v", args)
						}
					}
					continue
				}
				if strings.Contains(joined, a) {
					t.Fatalf("args unexpectedly contain %q: %v", a, args)
				}
			}
			if args[0] != "exec" || args[len(args)-1] != "hi" {
				t.Fatalf("args = %v", args)
			}
		})
	}
}

func TestPromptPassesConfiguredFlags(t *testing.T) {
	dir := t.TempDir()
	catalogPath, configPath, statePath := writeCatalog(t, dir)
	root := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := script(t, `printf '%s\n' "$@" > "$CODEX_ARGS_FILE"
echo '{"type":"thread.started","thread_id":"77777777-7777-7777-7777-777777777777"}'
echo '{"type":"turn.completed"}'
`)
	d := newDriver(t, bin, root, argsFile)
	d.cfg.CatalogPath = catalogPath
	d.cfg.ConfigPath = configPath
	d.cfg.StatePath = statePath
	res, err := d.NewSession(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetConfigOption(context.Background(), res.NativeSessionID, "mode", "workspace-write"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetConfigOption(context.Background(), res.NativeSessionID, "thought_level", "xhigh"); err != nil {
		t.Fatal(err)
	}
	if err := d.Prompt(context.Background(), res.NativeSessionID, root, driver.PromptInput{Text: "hi"}, func(driver.UnifiedEvent) {}); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(readArgs(t, argsFile), "\x00")
	for _, want := range []string{"--dangerously-bypass-approvals-and-sandbox", "-m", "m2", "model_reasoning_effort=\"xhigh\""} {
		if !strings.Contains(joined, want) {
			t.Fatalf("prompt args missing %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "-s\x00workspace-write") {
		t.Fatalf("legacy workspace-write mode leaked into args: %s", joined)
	}
}

func TestConfigPrefsMigrateToBoundThread(t *testing.T) {
	dir := t.TempDir()
	catalogPath, configPath, statePath := writeCatalog(t, dir)
	root := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args")
	const threadID = "88888888-8888-8888-8888-888888888888"
	bin := script(t, `printf '%s\n' "$@" > "$CODEX_ARGS_FILE"
echo '{"type":"thread.started","thread_id":"88888888-8888-8888-8888-888888888888"}'
echo '{"type":"turn.completed"}'
`)
	d := newDriver(t, bin, root, argsFile)
	d.cfg.CatalogPath = catalogPath
	d.cfg.ConfigPath = configPath
	d.cfg.StatePath = statePath
	res, err := d.NewSession(context.Background(), root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetConfigOption(context.Background(), res.NativeSessionID, "model", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := d.Prompt(context.Background(), res.NativeSessionID, root, driver.PromptInput{Text: "hi"}, func(driver.UnifiedEvent) {}); err != nil {
		t.Fatal(err)
	}
	snapshot := d.stateSnapshot()
	if _, ok := snapshot[res.NativeSessionID]; ok {
		t.Fatalf("deferred key still present in %+v", snapshot)
	}
	if prefs, ok := snapshot[threadID]; !ok || prefs.Model != "auto" {
		t.Fatalf("thread prefs = %+v", snapshot)
	}

	d2 := New(Config{Bin: "codex", AllowedRoot: root, CatalogPath: catalogPath, ConfigPath: configPath, StatePath: statePath})
	loaded, err := d2.LoadSession(context.Background(), threadID, root)
	if err != nil {
		t.Fatal(err)
	}
	if decodeOptions(t, loaded.ConfigOptions)["model"].CurrentValue != "auto" {
		t.Fatalf("restored = %s", loaded.ConfigOptions)
	}
}
