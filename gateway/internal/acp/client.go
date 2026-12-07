package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Transport related errors.
var (
	ErrClosed      = errors.New("acp: client is closed")
	ErrNotRunning  = errors.New("acp: agent process is not running")
	ErrLineTooLong = errors.New("acp: incoming line exceeds max line size")
	ErrEmptyRPCID  = errors.New("acp: empty JSON-RPC id")
	ErrBadResponse = errors.New("acp: malformed JSON-RPC response")
)

const (
	defaultMaxLineBytes = 64 << 20 // 64 MiB, comfortably above the >=16 MiB requirement
	defaultInitTimeout  = 30 * time.Second
	defaultRestartDelay = 200 * time.Millisecond
)

// Options configures a Client. Command (when non-empty) replaces the
// generated `agy acp ...` command line; this is used by tests.
type Options struct {
	Bin           string
	Args          []string
	Command       []string
	WorkDir       string
	Env           []string
	Sandbox       bool
	LogFile       string
	Logger        *log.Logger
	Stderr        io.Writer
	InitTimeout   time.Duration
	RestartDelay  time.Duration
	MaxLineBytes  int
	ClientName    string
	ClientVersion string
}

// Client is a single ACP stdio JSON-RPC connection. It is safe for concurrent
// use. Reverse requests, notifications, responses and process lifecycle are
// multiplexed by one dedicated reader goroutine.
type Client struct {
	cfg Options
	log *log.Logger

	startMu sync.Mutex // serializes spawn + initialize
	writeMu sync.Mutex // serializes NDJSON writes to stdin
	stateMu sync.Mutex // guards the fields below

	cmd            *exec.Cmd
	stdin          io.WriteCloser
	running        bool
	closed         bool
	runID          uint64
	done           chan struct{}
	waitErr        error
	lastRun        time.Time
	spawnedBin     string
	spawnedBinPath string
	spawnedBinInfo os.FileInfo

	pending map[string]*pendingCall
	nextID  atomic.Int64

	handlerMu    sync.RWMutex
	onUpdate     func(SessionUpdateNotification)
	onPermission func(PermissionRequest)
	onExit       func(error)

	closedCh  chan struct{}
	closeOnce sync.Once
}

type pendingCall struct {
	ch    chan *Response
	runID uint64
}

// New creates a client without starting the child process.
func New(opts Options) (*Client, error) {
	if len(opts.Command) == 0 && opts.Bin == "" {
		opts.Bin = "agy"
	}
	if opts.Logger == nil {
		opts.Logger = log.New(io.Discard, "", 0)
	}
	if opts.InitTimeout <= 0 {
		opts.InitTimeout = defaultInitTimeout
	}
	if opts.RestartDelay <= 0 {
		opts.RestartDelay = defaultRestartDelay
	}
	if opts.MaxLineBytes <= 0 {
		opts.MaxLineBytes = defaultMaxLineBytes
	}
	if opts.ClientName == "" {
		opts.ClientName = "grock-gateway"
	}
	if opts.ClientVersion == "" {
		opts.ClientVersion = "1.0.0"
	}
	return &Client{
		cfg:      opts,
		log:      opts.Logger,
		pending:  make(map[string]*pendingCall),
		closedCh: make(chan struct{}),
	}, nil
}

// SetUpdateHandler registers the session/update notification callback. The
// callback runs on the reader goroutine and must not block.
func (c *Client) SetUpdateHandler(fn func(SessionUpdateNotification)) {
	c.handlerMu.Lock()
	c.onUpdate = fn
	c.handlerMu.Unlock()
}

// SetPermissionHandler registers the reverse session/request_permission
// callback. The callback must call RespondPermission with the supplied RPCID.
func (c *Client) SetPermissionHandler(fn func(PermissionRequest)) {
	c.handlerMu.Lock()
	c.onPermission = fn
	c.handlerMu.Unlock()
}

// SetExitHandler registers a callback invoked when the child exits.
func (c *Client) SetExitHandler(fn func(error)) {
	c.handlerMu.Lock()
	c.onExit = fn
	c.handlerMu.Unlock()
}

// Start spawns the child and performs initialize. It is idempotent.
func (c *Client) Start(ctx context.Context) error {
	return c.ensureStarted(ctx)
}

// Running reports whether a child process is currently alive.
func (c *Client) Running() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.running && !c.closed
}

// PID returns the child pid, or 0 when not running.
func (c *Client) PID() int {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.cmd == nil || c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
}

// BinaryStale reports whether the running child's executable has been deleted
// or replaced on disk (for example, after an in-place CLI auto-update). When
// no child is running, it returns false.
func (c *Client) BinaryStale() (bool, string) {
	c.stateMu.Lock()
	if !c.running || c.closed || c.cmd == nil || c.cmd.Process == nil {
		c.stateMu.Unlock()
		return false, ""
	}
	pid := c.cmd.Process.Pid
	origBin := c.spawnedBin
	spawnedPath := c.spawnedBinPath
	spawnedInfo := c.spawnedBinInfo
	c.stateMu.Unlock()

	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		if strings.HasSuffix(exe, " (deleted)") {
			return true, fmt.Sprintf("running executable deleted (%s)", exe)
		}
	}

	curPath := spawnedPath
	if origBin != "" {
		if filepath.IsAbs(origBin) {
			curPath = origBin
		} else if p, err := exec.LookPath(origBin); err == nil {
			curPath = p
		}
	}
	if curPath != "" && spawnedInfo != nil {
		curInfo, err := os.Stat(curPath)
		if err != nil {
			if os.IsNotExist(err) {
				return true, fmt.Sprintf("executable missing on disk (%s)", curPath)
			}
			return false, ""
		}
		if !os.SameFile(spawnedInfo, curInfo) {
			return true, fmt.Sprintf("executable replaced on disk (%s)", curPath)
		}
	}
	return false, ""
}

// Recycle terminates the currently running child process group without closing
// the client, so the next Start/Call transparently spawns a fresh process.
func (c *Client) Recycle() error {
	c.startMu.Lock()
	defer c.startMu.Unlock()
	return c.recycleLocked()
}

// Restart terminates any running child process group and immediately starts
// and initializes a fresh child process.
func (c *Client) Restart(ctx context.Context) error {
	c.startMu.Lock()
	defer c.startMu.Unlock()

	c.stateMu.Lock()
	closed := c.closed
	c.stateMu.Unlock()
	if closed {
		return ErrClosed
	}
	if err := c.recycleLocked(); err != nil {
		return err
	}
	return c.startLocked(ctx)
}

func (c *Client) recycleLocked() error {
	c.stateMu.Lock()
	if c.closed || !c.running || c.cmd == nil || c.cmd.Process == nil {
		c.stateMu.Unlock()
		return nil
	}
	cmd := c.cmd
	done := c.done
	stdin := c.stdin
	c.stateMu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	_ = signalProcessGroup(cmd, syscall.SIGTERM, c.log)
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = signalProcessGroup(cmd, syscall.SIGKILL, c.log)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				return fmt.Errorf("acp: process %d did not exit", cmd.Process.Pid)
			}
		}
	}
	c.stateMu.Lock()
	c.lastRun = time.Time{}
	c.stateMu.Unlock()
	return nil
}

// Call sends a JSON-RPC request and decodes its result into out (if non-nil).
// A dead child is restarted and re-initialized transparently; the in-flight
// call itself returns an error when the process dies.
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	if err := c.ensureStarted(ctx); err != nil {
		return err
	}
	return c.invoke(ctx, method, params, out)
}

// Notify sends an id-less JSON-RPC notification to a running child.
func (c *Client) Notify(ctx context.Context, method string, params any) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closedCh:
		return ErrClosed
	default:
	}
	raw, err := marshalParams(params)
	if err != nil {
		return err
	}
	msg, err := json.Marshal(Notification{JSONRPC: JSONRPCVersion, Method: method, Params: raw})
	if err != nil {
		return fmt.Errorf("acp: marshal notification: %w", err)
	}
	stdin, err := c.currentStdin()
	if err != nil {
		return err
	}
	return c.writeLine(stdin, msg)
}

// RespondPermission writes the standard JSON-RPC result for a reverse
// session/request_permission request. rpcID is echoed byte-for-byte, which is
// mandatory because agy uses string ids such as "1".
func (c *Client) RespondPermission(rpcID json.RawMessage, optionID string, cancelled bool) error {
	if len(bytes.TrimSpace(rpcID)) == 0 {
		return ErrEmptyRPCID
	}
	result, err := json.Marshal(NewPermissionResult(optionID, cancelled))
	if err != nil {
		return fmt.Errorf("acp: marshal permission result: %w", err)
	}
	resp := Response{JSONRPC: JSONRPCVersion, ID: cloneRaw(rpcID), Result: result}
	msg, err := json.Marshal(resp)
	if err != nil {
		return fmt.Errorf("acp: marshal permission response: %w", err)
	}
	stdin, err := c.currentStdin()
	if err != nil {
		return err
	}
	return c.writeLine(stdin, msg)
}

// Stop terminates the child process group and waits for it to be reaped. It
// is safe to call multiple times.
func (c *Client) Stop() error {
	c.closeOnce.Do(func() { close(c.closedCh) })

	c.startMu.Lock()
	c.stateMu.Lock()
	c.closed = true
	cmd := c.cmd
	done := c.done
	stdin := c.stdin
	running := c.running
	c.stateMu.Unlock()
	c.startMu.Unlock()

	if !running || cmd == nil || cmd.Process == nil {
		return nil
	}

	if stdin != nil {
		_ = stdin.Close()
	}
	signalProcessGroup(cmd, syscall.SIGTERM, c.log)

	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			signalProcessGroup(cmd, syscall.SIGKILL, c.log)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				return fmt.Errorf("acp: process %d did not exit", cmd.Process.Pid)
			}
		}
	}
	c.stateMu.Lock()
	waitErr := c.waitErr
	c.stateMu.Unlock()
	if waitErr != nil && !isSignalExit(waitErr) {
		return waitErr
	}
	return nil
}

func (c *Client) ensureStarted(ctx context.Context) error {
	c.startMu.Lock()
	defer c.startMu.Unlock()
	return c.startLocked(ctx)
}

func (c *Client) startLocked(ctx context.Context) error {
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return ErrClosed
	}
	if c.running {
		c.stateMu.Unlock()
		return nil
	}
	lastRun := c.lastRun
	c.stateMu.Unlock()

	// Back off a little to avoid a tight crash-restart loop.
	if !lastRun.IsZero() {
		if wait := c.cfg.RestartDelay - time.Since(lastRun); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-c.closedCh:
				timer.Stop()
				return ErrClosed
			}
		}
	}

	if err := c.spawn(); err != nil {
		return err
	}

	initCtx, cancel := context.WithTimeout(ctx, c.cfg.InitTimeout)
	defer cancel()
	params := DefaultInitializeParams(c.cfg.ClientName, c.cfg.ClientVersion)
	var result InitializeResult
	if err := c.invoke(initCtx, "initialize", params, &result); err != nil {
		c.terminateStarted()
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("acp: initialize timed out after %s: %w", c.cfg.InitTimeout, err)
		}
		return fmt.Errorf("acp: initialize: %w", err)
	}
	c.log.Printf("acp: initialized agent (protocol=%d, pid=%d)", result.ProtocolVersion, c.PID())
	return nil
}

func (c *Client) spawn() error {
	cmd := c.buildCmd()
	origBin := cmd.Path
	if len(cmd.Args) > 0 && cmd.Args[0] != "" {
		origBin = cmd.Args[0]
	}
	resolvedPath := cmd.Path
	binInfo, _ := os.Stat(resolvedPath)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("acp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("acp: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("acp: stderr pipe: %w", err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("acp: start %q: %w", cmd.Path, err)
	}

	c.stateMu.Lock()
	c.cmd = cmd
	c.stdin = stdin
	c.running = true
	c.runID++
	c.done = make(chan struct{})
	runID := c.runID
	done := c.done
	c.lastRun = time.Now()
	c.spawnedBin = origBin
	c.spawnedBinPath = resolvedPath
	c.spawnedBinInfo = binInfo
	c.stateMu.Unlock()

	go c.readLoop(runID, stdout, cmd, done)
	go c.drainStderr(stderr)
	c.log.Printf("acp: spawned pid=%d cmd=%q", cmd.Process.Pid, cmd.Args)
	return nil
}

func (c *Client) buildCmd() *exec.Cmd {
	var argv []string
	if len(c.cfg.Command) > 0 {
		argv = append(argv, c.cfg.Command...)
	} else {
		argv = append(argv, c.cfg.Bin, "acp", "--process-per-session")
		argv = append(argv, c.cfg.Args...)
		if c.cfg.Sandbox {
			argv = append(argv, "--sandbox")
		}
		if c.cfg.LogFile != "" {
			argv = append(argv, "--log-file", c.cfg.LogFile)
		}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = c.cfg.WorkDir
	if len(c.cfg.Env) > 0 {
		cmd.Env = append([]string(nil), c.cfg.Env...)
	} else {
		cmd.Env = os.Environ()
	}
	return cmd
}

func (c *Client) readLoop(runID uint64, stdout io.Reader, cmd *exec.Cmd, done chan struct{}) {
	defer close(done)
	reader := bufio.NewReaderSize(stdout, 64*1024)
	var fatalErr error
	for {
		line, err := reader.ReadBytes('\n') // deliberately unbounded-ish: large diffs/commands exceed 16 MiB
		if len(line) > 0 {
			if len(line) > c.cfg.MaxLineBytes {
				fatalErr = ErrLineTooLong
				c.log.Printf("acp: dropping oversized input line (%d bytes)", len(line))
				if killErr := signalProcessGroup(cmd, syscall.SIGKILL, c.log); killErr != nil {
					c.log.Printf("acp: kill after oversized line: %v", killErr)
				}
				break
			}
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				c.handleLine(runID, trimmed)
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.log.Printf("acp: read stdout: %v", err)
			}
			if fatalErr == nil {
				fatalErr = err
			}
			break
		}
	}
	waitErr := cmd.Wait()
	if errors.Is(fatalErr, ErrLineTooLong) {
		waitErr = fatalErr
	}
	c.handleExit(runID, waitErr)
}

func (c *Client) drainStderr(stderr io.Reader) {
	reader := bufio.NewReaderSize(stderr, 32*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			text := string(bytes.TrimRight(line, "\r\n"))
			if c.cfg.Stderr != nil {
				_, _ = fmt.Fprintln(c.cfg.Stderr, text)
			} else {
				c.log.Printf("acp stderr: %s", text)
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *Client) handleLine(runID uint64, line []byte) {
	var msg Incoming
	if err := json.Unmarshal(line, &msg); err != nil {
		c.log.Printf("acp: invalid JSON line (%d bytes): %v", len(line), err)
		return
	}
	switch {
	case msg.Method != "" && msg.HasID():
		c.dispatchRequest(runID, &msg)
	case msg.Method != "":
		c.dispatchNotification(&msg)
	default:
		c.dispatchResponse(&msg)
	}
}

func (c *Client) dispatchResponse(msg *Incoming) {
	key := canonicalID(msg.ID)
	if key == "" {
		c.log.Printf("acp: response without id: %s", string(msg.Result))
		return
	}
	c.stateMu.Lock()
	p := c.pending[key]
	c.stateMu.Unlock()
	if p == nil {
		c.log.Printf("acp: response for unknown id %s", string(msg.ID))
		return
	}
	select {
	case p.ch <- &Response{JSONRPC: msg.JSONRPC, ID: msg.ID, Result: msg.Result, Error: msg.Error}:
	default:
		// A second response for the same id is a protocol violation; ignore.
	}
}

func (c *Client) dispatchNotification(msg *Incoming) {
	switch msg.Method {
	case "session/update":
		var n SessionUpdateNotification
		if err := json.Unmarshal(msg.Params, &n); err != nil {
			c.log.Printf("acp: bad session/update params: %v", err)
			return
		}
		c.handlerMu.RLock()
		fn := c.onUpdate
		c.handlerMu.RUnlock()
		if fn != nil {
			func() {
				defer func() {
					if r := recover(); r != nil {
						c.log.Printf("acp: update handler panic: %v", r)
					}
				}()
				fn(n)
			}()
		}
	default:
		c.log.Printf("acp: ignoring notification %q", msg.Method)
	}
}

func (c *Client) dispatchRequest(runID uint64, msg *Incoming) {
	if msg.Method != "session/request_permission" {
		c.respondRPCError(msg.ID, -32601, "method not found: "+msg.Method)
		return
	}
	var params RequestPermissionParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		c.respondRPCError(msg.ID, -32602, "invalid params: "+err.Error())
		return
	}
	req := PermissionRequest{
		RPCID:     cloneRaw(msg.ID),
		SessionID: params.SessionID,
		ToolCall:  cloneRaw(params.ToolCall),
		Options:   params.Options,
	}
	c.handlerMu.RLock()
	fn := c.onPermission
	c.handlerMu.RUnlock()
	if fn == nil {
		// Never leave the agent blocked on a request nobody can answer.
		c.log.Printf("acp: no permission handler; auto-cancelling request %s", string(msg.ID))
		if err := c.RespondPermission(req.RPCID, "", true); err != nil {
			c.log.Printf("acp: auto-cancel permission: %v", err)
		}
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				c.log.Printf("acp: permission handler panic: %v", r)
				_ = c.RespondPermission(req.RPCID, "", true)
			}
		}()
		fn(req)
	}()
}

func (c *Client) respondRPCError(id json.RawMessage, code int, message string) {
	resp := Response{JSONRPC: JSONRPCVersion, ID: cloneRaw(id), Error: &RPCError{Code: code, Message: message}}
	msg, err := json.Marshal(resp)
	if err != nil {
		return
	}
	stdin, err := c.currentStdin()
	if err != nil {
		return
	}
	if err := c.writeLine(stdin, msg); err != nil {
		c.log.Printf("acp: write rpc error: %v", err)
	}
}

func (c *Client) invoke(ctx context.Context, method string, params any, out any) error {
	rawParams, err := marshalParams(params)
	if err != nil {
		return err
	}
	id := c.nextID.Add(1)
	key := canonicalID(MarshalID(id))
	req := Request{JSONRPC: JSONRPCVersion, ID: MarshalID(id), Method: method, Params: rawParams}
	msg, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("acp: marshal request: %w", err)
	}

	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return ErrClosed
	}
	if !c.running || c.stdin == nil {
		c.stateMu.Unlock()
		return ErrNotRunning
	}
	runID := c.runID
	stdin := c.stdin
	call := &pendingCall{ch: make(chan *Response, 1), runID: runID}
	c.pending[key] = call
	c.stateMu.Unlock()
	defer c.removePending(key)

	if err := c.writeLine(stdin, msg); err != nil {
		return fmt.Errorf("acp: write %s: %w", method, err)
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closedCh:
		return ErrClosed
	case resp := <-call.ch:
		if resp == nil {
			return ErrBadResponse
		}
		if resp.Error != nil {
			return resp.Error
		}
		if out == nil {
			return nil
		}
		if len(resp.Result) == 0 || string(resp.Result) == "null" {
			return nil
		}
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("acp: decode %s result: %w", method, err)
		}
		return nil
	}
}

func (c *Client) removePending(key string) {
	c.stateMu.Lock()
	delete(c.pending, key)
	c.stateMu.Unlock()
}

func (c *Client) currentStdin() (io.WriteCloser, error) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	if !c.running || c.stdin == nil {
		return nil, ErrNotRunning
	}
	return c.stdin, nil
}

func (c *Client) writeLine(stdin io.WriteCloser, msg []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := stdin.Write(append(msg, '\n')); err != nil {
		return err
	}
	return nil
}

func (c *Client) handleExit(runID uint64, cause error) {
	c.stateMu.Lock()
	if c.runID != runID {
		c.stateMu.Unlock()
		return
	}
	wasRunning := c.running
	c.running = false
	c.stdin = nil
	c.waitErr = cause
	var failed []*pendingCall
	for key, p := range c.pending {
		if p.runID == runID {
			failed = append(failed, p)
			delete(c.pending, key)
		}
	}
	c.stateMu.Unlock()

	if !wasRunning {
		return
	}
	err := fmt.Errorf("acp: agent process exited: %v", cause)
	for _, p := range failed {
		select {
		case p.ch <- &Response{Error: &RPCError{Code: -32000, Message: err.Error()}}:
		default:
		}
	}
	if cause != nil && !isSignalExit(cause) {
		c.log.Printf("acp: process exited: %v", cause)
	}
	c.handlerMu.RLock()
	fn := c.onExit
	c.handlerMu.RUnlock()
	if fn != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					c.log.Printf("acp: exit handler panic: %v", r)
				}
			}()
			fn(cause)
		}()
	}
}

func (c *Client) terminateStarted() {
	c.stateMu.Lock()
	cmd := c.cmd
	done := c.done
	c.stateMu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = signalProcessGroup(cmd, syscall.SIGTERM, c.log)
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = signalProcessGroup(cmd, syscall.SIGKILL, c.log)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				c.log.Printf("acp: process %d did not exit after SIGKILL", cmd.Process.Pid)
			}
		}
	}
}

func signalProcessGroup(cmd *exec.Cmd, sig syscall.Signal, logger *log.Logger) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	// The child was started with Setpgid, so its pgid equals its pid. Kill the
	// whole group to avoid zombie worker processes from --process-per-session.
	if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if logger != nil {
			logger.Printf("acp: signal process group %d: %v", cmd.Process.Pid, err)
		}
		return err
	}
	return nil
}

func isSignalExit(err error) bool {
	if err == nil {
		return false
	}
	var ee *exec.ExitError
	return errors.As(err, &ee)
}

func marshalParams(params any) (json.RawMessage, error) {
	if params == nil {
		return nil, nil
	}
	if raw, ok := params.(json.RawMessage); ok {
		return raw, nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("acp: marshal params: %w", err)
	}
	return raw, nil
}

func canonicalID(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	return string(trimmed)
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

// CanonicalID normalizes a JSON-RPC id for map matching. String and numeric
// forms with the same textual value are treated as equal, which tolerates
// peers that re-encode ids.
func CanonicalID(raw json.RawMessage) string {
	return canonicalID(raw)
}
