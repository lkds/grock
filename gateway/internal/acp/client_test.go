package acp

import (
	"bufio"
	"context"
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
	"syscall"
	"testing"
	"time"
)

// TestHelperProcess is a mock ACP agent. The real tests re-exec the test
// binary with GO_WANT_ACP_HELPER=1 and a scenario selector, then speak NDJSON
// over stdin/stdout just like `agy acp`.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_ACP_HELPER") != "1" {
		return
	}
	scenario := os.Getenv("ACP_SCENARIO")
	br := bufio.NewReaderSize(os.Stdin, 64*1024)

	initMsg, err := helperRead(br)
	if err != nil {
		os.Exit(2)
	}
	if err := helperValidateInitialize(initMsg); err != nil {
		helperWrite(map[string]any{
			"jsonrpc": "2.0",
			"id":      initMsg.ID,
			"error":   map[string]any{"code": -32001, "message": err.Error()},
		})
		os.Exit(3)
	}
	if mode := os.Getenv("ACP_CAPTURE_FILE"); mode != "" {
		_ = os.WriteFile(mode, initMsg.Params, 0o600)
	}
	helperWrite(map[string]any{
		"jsonrpc": "2.0",
		"id":      initMsg.ID,
		"result": map[string]any{
			"protocolVersion": 1,
			"agentCapabilities": map[string]any{
				"loadSession":        true,
				"promptCapabilities": map[string]any{"image": true, "audio": false, "embeddedContext": true},
			},
		},
	})

	switch scenario {
	case "large":
		helperScenarioLarge(br)
	case "permission":
		helperScenarioPermission(br)
	case "cancel":
		helperScenarioCancel(br)
	case "restart":
		helperScenarioRestart(br)
	case "wait":
		helperScenarioWait(br)
	case "rpcerror":
		helperScenarioRPCError(br)
	case "capture":
		helperScenarioWait(br)
	case "echo":
		for {
			req, err := helperRead(br)
			if err != nil {
				return
			}
			helperWrite(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"sessionId": "s1"},
			})
		}
	default:
		helperWrite(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
			"sessionId": "s1",
			"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "scenario:" + scenario}},
		}})
		time.Sleep(50 * time.Millisecond)
	}
	os.Exit(0)
}

type helperMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

func helperRead(br *bufio.Reader) (*helperMsg, error) {
	line, err := br.ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	var m helperMsg
	if err := json.Unmarshal(line, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func helperWrite(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		os.Exit(4)
	}
	_, _ = os.Stdout.Write(append(data, '\n'))
}

func helperValidateInitialize(m *helperMsg) error {
	if m.Method != "initialize" {
		return fmt.Errorf("first method = %q, want initialize", m.Method)
	}
	var p struct {
		ProtocolVersion int `json:"protocolVersion"`
		ClientInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
		ClientCapabilities struct {
			FS struct {
				ReadTextFile  bool `json:"readTextFile"`
				WriteTextFile bool `json:"writeTextFile"`
			} `json:"fs"`
			Terminal bool `json:"terminal"`
		} `json:"clientCapabilities"`
	}
	if err := json.Unmarshal(m.Params, &p); err != nil {
		return err
	}
	if p.ProtocolVersion != 1 {
		return fmt.Errorf("protocolVersion = %d", p.ProtocolVersion)
	}
	if p.ClientInfo.Name != "grock-gateway" {
		return fmt.Errorf("clientInfo.name = %q", p.ClientInfo.Name)
	}
	if p.ClientCapabilities.FS.ReadTextFile || p.ClientCapabilities.FS.WriteTextFile || p.ClientCapabilities.Terminal {
		return fmt.Errorf("capabilities must disable fs/terminal: %+v", p.ClientCapabilities)
	}
	return nil
}

func helperPrompt(br *bufio.Reader) (*helperMsg, error) {
	for {
		m, err := helperRead(br)
		if err != nil {
			return nil, err
		}
		if m.Method == "session/prompt" {
			return m, nil
		}
		if m.Method != "" {
			continue
		}
	}
}

func helperUpdate(sessionID, kind string, extra map[string]any) {
	update := map[string]any{"sessionUpdate": kind}
	for k, v := range extra {
		update[k] = v
	}
	helperWrite(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params":  map[string]any{"sessionId": sessionID, "update": update},
	})
}

func helperScenarioLarge(br *bufio.Reader) {
	req, err := helperPrompt(br)
	if err != nil {
		return
	}
	size, _ := strconv.Atoi(os.Getenv("ACP_LARGE_SIZE"))
	if size <= 0 {
		size = 20 << 20
	}
	helperUpdate("s1", "agent_message_chunk", map[string]any{
		"content": map[string]any{"type": "text", "text": strings.Repeat("x", size)},
	})
	helperWrite(map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"result":  map[string]any{"stopReason": "end_turn", "usage": map[string]any{"totalTokens": 42}},
	})
}

func helperScenarioPermission(br *bufio.Reader) {
	req, err := helperPrompt(br)
	if err != nil {
		return
	}
	rawID := json.RawMessage(os.Getenv("ACP_PERM_ID_RAW"))
	if len(rawID) == 0 {
		rawID = json.RawMessage(`"1"`)
	}
	helperWrite(map[string]any{
		"jsonrpc": "2.0",
		"id":      rawID,
		"method":  "session/request_permission",
		"params": map[string]any{
			"sessionId": "s1",
			"toolCall": map[string]any{
				"sessionUpdate": "tool_call",
				"toolCallId":    "call_1",
				"name":          "run_command",
				"status":        "pending",
				"title":         "echo PERM_TEST_OK",
			},
			"options": []map[string]any{
				{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
				{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
			},
		},
	})
	resp, err := helperRead(br)
	if err != nil {
		return
	}
	var body struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		} `json:"result"`
	}
	_ = json.Unmarshal(mustJSON(resp), &body)
	ack := fmt.Sprintf("bad:respID=%s outcome=%s option=%s", string(body.ID), body.Result.Outcome.Outcome, body.Result.Outcome.OptionID)
	if canonicalID(body.ID) == canonicalID(rawID) && body.Result.Outcome.Outcome == "selected" && body.Result.Outcome.OptionID == "allow" {
		ack = fmt.Sprintf("ack:%s:%s", body.Result.Outcome.Outcome, body.Result.Outcome.OptionID)
	}
	helperUpdate("s1", "agent_message_chunk", map[string]any{
		"content": map[string]any{"type": "text", "text": ack},
	})
	helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})
}

func mustJSON(m *helperMsg) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"id":%s,"result":%s}`, string(m.ID), string(m.Result)))
}

func helperScenarioCancel(br *bufio.Reader) {
	req, err := helperPrompt(br)
	if err != nil {
		return
	}
	helperUpdate("s1", "agent_message_chunk", map[string]any{
		"content": map[string]any{"type": "text", "text": "first"},
	})
	for {
		m, err := helperRead(br)
		if err != nil {
			return
		}
		if m.Method == "session/cancel" {
			if len(m.ID) != 0 && string(m.ID) != "null" {
				helperUpdate("s1", "agent_message_chunk", map[string]any{
					"content": map[string]any{"type": "text", "text": "cancel-had-id"},
				})
			}
			helperUpdate("s1", "agent_thought_chunk", map[string]any{
				"content": map[string]any{"type": "text", "text": "cancelled-thought"},
			})
			helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "cancelled"}})
			return
		}
	}
}

func helperScenarioRestart(br *bufio.Reader) {
	marker := os.Getenv("ACP_MARKER_FILE")
	starts := 0
	if marker != "" {
		if data, err := os.ReadFile(marker); err == nil {
			starts = strings.Count(string(data), "start\n")
		}
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString("start\ninit\n")
			_ = f.Close()
		}
	}
	req, err := helperPrompt(br)
	if err != nil {
		return
	}
	if starts == 0 {
		os.Exit(7)
	}
	helperWrite(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})
}

func helperScenarioWait(br *bufio.Reader) {
	for {
		if _, err := helperRead(br); err != nil {
			return
		}
	}
}

func helperScenarioRPCError(br *bufio.Reader) {
	req, err := helperPrompt(br)
	if err != nil {
		return
	}
	helperWrite(map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"error":   map[string]any{"code": -32042, "message": "mock failure"},
	})
}

func newTestClient(t *testing.T, scenario string, extraEnv ...string) *Client {
	t.Helper()
	env := append(os.Environ(),
		"GO_WANT_ACP_HELPER=1",
		"ACP_SCENARIO="+scenario,
	)
	env = append(env, extraEnv...)
	c, err := New(Options{
		Command:      []string{os.Args[0], "-test.run=^TestHelperProcess$"},
		Env:          env,
		Logger:       log.New(io.Discard, "", 0),
		InitTimeout:  5 * time.Second,
		RestartDelay: 10 * time.Millisecond,
		MaxLineBytes: 64 << 20,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	return c
}

func TestInitializeAndLargeLine(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const size = 20 << 20
	c := newTestClient(t, "large", "ACP_LARGE_SIZE="+strconv.Itoa(size))
	var gotText int
	var mu sync.Mutex
	c.SetUpdateHandler(func(n SessionUpdateNotification) {
		var h UpdateHeader
		_ = json.Unmarshal(n.Update, &h)
		if h.SessionUpdate != "agent_message_chunk" {
			return
		}
		var u struct {
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		_ = json.Unmarshal(n.Update, &u)
		mu.Lock()
		gotText = len(u.Content.Text)
		mu.Unlock()
	})
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	var res PromptResult
	if err := c.Call(ctx, "session/prompt", PromptParams{SessionID: "s1", Prompt: []ContentBlock{TextBlock("hi")}}, &res); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if res.StopReason != "end_turn" {
		t.Errorf("StopReason = %q", res.StopReason)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotText != size {
		t.Fatalf("large update length = %d, want %d", gotText, size)
	}
}

func TestPermissionLoopbackStringID(t *testing.T) {
	testPermissionLoopback(t, `"1"`)
}

func TestPermissionLoopbackNumericID(t *testing.T) {
	testPermissionLoopback(t, `7`)
}

func testPermissionLoopback(t *testing.T, rawID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newTestClient(t, "permission", "ACP_PERM_ID_RAW="+rawID)

	var ack string
	var seenID string
	var mu sync.Mutex
	c.SetUpdateHandler(func(n SessionUpdateNotification) {
		var h UpdateHeader
		_ = json.Unmarshal(n.Update, &h)
		if h.SessionUpdate != "agent_message_chunk" {
			return
		}
		var u struct {
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		_ = json.Unmarshal(n.Update, &u)
		mu.Lock()
		ack = u.Content.Text
		mu.Unlock()
	})
	permDone := make(chan struct{})
	c.SetPermissionHandler(func(req PermissionRequest) {
		mu.Lock()
		seenID = string(req.RPCID)
		mu.Unlock()
		if len(req.Options) != 2 || req.Options[0].OptionID != "allow" {
			t.Errorf("unexpected options: %+v", req.Options)
		}
		if err := c.RespondPermission(req.RPCID, "allow", false); err != nil {
			t.Errorf("RespondPermission() error = %v", err)
		}
		close(permDone)
	})
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	var res PromptResult
	if err := c.Call(ctx, "session/prompt", PromptParams{SessionID: "s1", Prompt: []ContentBlock{TextBlock("run")}}, &res); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	select {
	case <-permDone:
	case <-ctx.Done():
		t.Fatal("permission handler not invoked")
	}
	mu.Lock()
	defer mu.Unlock()
	if seenID != rawID {
		t.Errorf("RPCID = %q, want %q", seenID, rawID)
	}
	if ack != "ack:selected:allow" {
		t.Errorf("agent ack = %q, want ack:selected:allow", ack)
	}
}

func TestUpdateDispatchAndCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newTestClient(t, "cancel")

	var mu sync.Mutex
	var events []string
	first := make(chan struct{})
	c.SetUpdateHandler(func(n SessionUpdateNotification) {
		var h UpdateHeader
		_ = json.Unmarshal(n.Update, &h)
		var u struct {
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		_ = json.Unmarshal(n.Update, &u)
		mu.Lock()
		events = append(events, h.SessionUpdate+":"+u.Content.Text)
		if len(events) == 1 {
			close(first)
		}
		mu.Unlock()
	})
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	var res PromptResult
	errCh := make(chan error, 1)
	go func() {
		errCh <- c.Call(ctx, "session/prompt", PromptParams{SessionID: "s1", Prompt: []ContentBlock{TextBlock("long task")}}, &res)
	}()
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal("first update not received")
	}
	if err := c.Notify(ctx, "session/cancel", CancelParams{SessionID: "s1"}); err != nil {
		t.Fatalf("Notify(cancel) error = %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("prompt Call() error = %v", err)
	}
	if res.StopReason != "cancelled" {
		t.Errorf("StopReason = %q, want cancelled", res.StopReason)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"agent_message_chunk:first", "agent_thought_chunk:cancelled-thought"}
	if strings.Join(events, "|") != strings.Join(want, "|") {
		t.Errorf("events = %v, want %v", events, want)
	}
}

func TestProcessExitFailsPendingAndRestarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	marker := t.TempDir() + "/marker.txt"
	c := newTestClient(t, "restart", "ACP_MARKER_FILE="+marker)
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	var res PromptResult
	err := c.Call(ctx, "session/prompt", PromptParams{SessionID: "s1"}, &res)
	if err == nil {
		t.Fatal("first Call() expected process-exit error")
	}
	if err := c.Call(ctx, "session/prompt", PromptParams{SessionID: "s1"}, &res); err != nil {
		t.Fatalf("second Call() after restart error = %v", err)
	}
	if res.StopReason != "end_turn" {
		t.Errorf("StopReason = %q", res.StopReason)
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if got := strings.Count(string(data), "start\n"); got != 2 {
		t.Errorf("starts = %d, want 2 (marker=%q)", got, string(data))
	}
	if got := strings.Count(string(data), "init\n"); got != 2 {
		t.Errorf("initializes = %d, want 2 (marker=%q)", got, string(data))
	}
}

func TestRPCErrorAndStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newTestClient(t, "rpcerror")
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	pid := c.PID()
	if pid == 0 {
		t.Fatal("PID() = 0")
	}
	var res PromptResult
	err := c.Call(ctx, "session/prompt", PromptParams{SessionID: "s1"}, &res)
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("Call() error = %v, want *RPCError", err)
	}
	if rpcErr.Code != -32042 {
		t.Errorf("RPC error code = %d", rpcErr.Code)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("process %d still exists (kill err=%v)", pid, err)
	}
	if err := c.Call(ctx, "session/prompt", PromptParams{SessionID: "s1"}, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("Call() after Stop error = %v, want ErrClosed", err)
	}
}

func TestCancelGetNotRunningAfterExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := newTestClient(t, "wait")
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := c.Notify(ctx, "session/cancel", CancelParams{SessionID: "s1"}); !errors.Is(err, ErrClosed) {
		t.Errorf("Notify() error = %v, want ErrClosed", err)
	}
}

func TestCanonicalID(t *testing.T) {
	cases := map[string]string{
		`"1"`:    "1",
		`1`:      "1",
		`"abc"`:  "abc",
		` null `: "",
		``:       "",
	}
	for in, want := range cases {
		if got := canonicalID(json.RawMessage(in)); got != want {
			t.Errorf("canonicalID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildCommandDefaults(t *testing.T) {
	c, err := New(Options{Bin: "agy", Sandbox: true, LogFile: "/tmp/x.log"})
	if err != nil {
		t.Fatal(err)
	}
	argv := c.buildCmd().Args
	want := []string{"agy", "acp", "--process-per-session", "--sandbox", "--log-file", "/tmp/x.log"}
	if strings.Join(argv, " ") != strings.Join(want, " ") {
		t.Errorf("argv = %v, want %v", argv, want)
	}
	c2, _ := New(Options{Bin: "agy", Sandbox: false})
	argv2 := c2.buildCmd().Args
	if strings.Contains(strings.Join(argv2, " "), "--sandbox") {
		t.Errorf("unexpected --sandbox: %v", argv2)
	}
}

func TestRecycleAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c := newTestClient(t, "echo")
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	pid1 := c.PID()
	if pid1 == 0 {
		t.Fatal("initial PID = 0")
	}

	if err := c.Recycle(); err != nil {
		t.Fatalf("Recycle() error = %v", err)
	}
	if c.Running() {
		t.Fatal("Running() = true after Recycle()")
	}
	if err := syscall.Kill(pid1, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("old process %d still alive after Recycle (err=%v)", pid1, err)
	}

	// Next Call should transparently respawn a fresh child process.
	var res NewSessionResult
	if err := c.Call(ctx, "session/new", NewSessionParams{Cwd: "/tmp"}, &res); err != nil {
		t.Fatalf("Call() after Recycle error = %v", err)
	}
	pid2 := c.PID()
	if pid2 == 0 || pid2 == pid1 {
		t.Fatalf("respawned PID = %d, want fresh PID != %d", pid2, pid1)
	}

	// Restart should replace pid2 immediately with pid3.
	if err := c.Restart(ctx); err != nil {
		t.Fatalf("Restart() error = %v", err)
	}
	pid3 := c.PID()
	if !c.Running() || pid3 == 0 || pid3 == pid2 {
		t.Fatalf("restarted PID = %d (running=%v), want new PID != %d", pid3, c.Running(), pid2)
	}
	if err := syscall.Kill(pid2, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("old process %d still alive after Restart (err=%v)", pid2, err)
	}
}

func TestBinaryStaleDetectsReplacedAndDeletedBinary(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}
	binBytes, err := os.ReadFile(selfExe)
	if err != nil {
		t.Fatalf("read test binary: %v", err)
	}
	dir := t.TempDir()
	binPath := filepath.Join(dir, "fake-agy")
	if err := os.WriteFile(binPath, binBytes, 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}

	c, err := New(Options{
		Command: []string{binPath, "-test.run=TestHelperProcess"},
		Env: append(os.Environ(),
			"GO_WANT_ACP_HELPER=1",
			"ACP_SCENARIO=echo",
		),
		Logger:       log.New(io.Discard, "", 0),
		InitTimeout:  5 * time.Second,
		RestartDelay: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if stale, reason := c.BinaryStale(); stale {
		t.Fatalf("BinaryStale() = true (%s) immediately after start", reason)
	}

	// Reproduce agy's in-place upgrade: rename running binary to .old, remove
	// .old, and write a new executable with a new inode at binPath.
	oldPath := binPath + ".old"
	if err := os.Rename(binPath, oldPath); err != nil {
		t.Fatalf("rename to .old: %v", err)
	}
	if err := os.Remove(oldPath); err != nil {
		t.Fatalf("remove .old: %v", err)
	}
	if err := os.WriteFile(binPath, binBytes, 0o755); err != nil {
		t.Fatalf("write upgraded binary: %v", err)
	}

	stale, reason := c.BinaryStale()
	if !stale {
		t.Fatal("BinaryStale() = false after replacing/deleting running executable")
	}
	if reason == "" {
		t.Error("expected non-empty stale reason")
	}

	oldPID := c.PID()
	if err := c.Restart(ctx); err != nil {
		t.Fatalf("Restart() error = %v", err)
	}
	if c.PID() == oldPID {
		t.Fatalf("PID unchanged after Restart (%d)", oldPID)
	}
	if stale, reason := c.BinaryStale(); stale {
		t.Fatalf("BinaryStale() = true (%s) after Restart onto new binary", reason)
	}
	var res NewSessionResult
	if err := c.Call(ctx, "session/new", NewSessionParams{Cwd: dir}, &res); err != nil {
		t.Fatalf("Call() after Restart error = %v", err)
	}
}
