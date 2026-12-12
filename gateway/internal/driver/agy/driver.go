// Package agy implements driver.AgentDriver on top of the Antigravity
// `agy acp` JSON-RPC server (see DESIGN.md section 1.1).
package agy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"grock/gateway/internal/acp"
	"grock/gateway/internal/driver"
)

// DefaultMaxImageBytes bounds the raw image size read for base64 embedding.
const DefaultMaxImageBytes = 15 << 20

// Config configures the Agy driver.
type Config struct {
	// ID and Name identify the driver in /api/drivers and the agent badge.
	// Empty values default to "agy" / "Antigravity (agy acp)".
	ID   string
	Name string
	// Bin is the agy executable (default "agy").
	Bin string
	// Command, when non-empty, replaces the generated `agy acp ...` argv.
	// It is used by wrappers such as the Qoder driver.
	Command []string
	// Sandbox adds --sandbox to `agy acp`.
	Sandbox bool
	// LogFile is passed as --log-file.
	LogFile string
	// StatePath persists per-session YOLO mode toggles so a gateway restart
	// (or a session reload) keeps the session in YOLO. Empty disables it.
	StatePath string
	// Env is the child environment; nil inherits os.Environ().
	Env []string
	// AllowedRoot restricts session cwd and attachment paths; empty disables.
	AllowedRoot string
	// MaxImageBytes bounds embedded images (default 15 MiB).
	MaxImageBytes int64
	// Logger receives ACP diagnostics; nil discards.
	Logger *log.Logger
	// NativeYOLO disables the gateway-side virtual YOLO decoration, the
	// yolo->auto rewrite, per-session state persistence and gateway-side
	// auto-approval. Agents with a real `yolo` mode receive it verbatim.
	NativeYOLO bool
	// SupportsDeleteSession enables DeleteNativeSession via `session/delete`.
	SupportsDeleteSession bool
	// ClientName/ClientVersion identify the gateway during initialize.
	ClientName    string
	ClientVersion string
	// IdleTimeout recycles the idle ACP child process (and its per-session
	// workers) after this duration with no active turns or requests. Zero
	// disables idle recycling.
	IdleTimeout time.Duration
	// ReapInterval controls how often the background watcher checks for stale
	// binaries and idle recycling. Zero picks a sensible default when
	// IdleTimeout > 0.
	ReapInterval time.Duration
}

// acpClient is the subset of *acp.Client used by the driver. Keeping it an
// interface allows deterministic unit tests without spawning processes.
type acpClient interface {
	Start(ctx context.Context) error
	Stop() error
	Running() bool
	BinaryStale() (bool, string)
	Recycle() error
	Restart(ctx context.Context) error
	Call(ctx context.Context, method string, params any, result any) error
	Notify(ctx context.Context, method string, params any) error
	RespondPermission(rpcID json.RawMessage, optionID string, cancelled bool) error
	SetUpdateHandler(fn func(acp.SessionUpdateNotification))
	SetPermissionHandler(fn func(acp.PermissionRequest))
	SetExitHandler(fn func(error))
}

// Driver is the Agy ACP implementation of driver.AgentDriver.
type Driver struct {
	cfg       Config
	newClient func() (acpClient, error)

	startMu sync.Mutex
	mu      sync.RWMutex
	client  acpClient
	started bool
	closed  bool

	sessions      map[string]*sessionState
	pendingCmds   map[string][]driver.AvailableCommand
	loadingNative map[string]int
	unsolicitedFn func(nativeSessionID string, ev driver.UnifiedEvent)
	permSeq       atomic.Uint64

	lastActivity atomic.Int64
	reaperOnce   sync.Once
	stopCh       chan struct{}
	stopOnce     sync.Once

	// modeMu guards the persisted per-native-session YOLO map.
	modeMu     sync.Mutex
	modeLoaded bool
	yoloByID   map[string]bool
}

// maxAvailableCommands bounds the slash-command catalog cached per session.
const maxAvailableCommands = 60

// ModeYOLO is the virtual execution mode exposed by the gateway on top of the
// native ACP `auto` mode: it auto-approves every tool/permission request for
// one session without the client seeing approval cards.
const ModeYOLO = "yolo"

// yoloModeDescription is shown in the mode picker and config option list.
const yoloModeDescription = "全自动免审批：自动放行所有工具与命令请求"

type sessionState struct {
	id     string
	cwd    string
	models json.RawMessage
	modes  json.RawMessage
	config json.RawMessage

	mu           sync.Mutex
	active       bool
	turnGen      uint64 // bumped on begin and every steering handoff
	yolo         bool   // per-session YOLO: auto-approve every permission
	emit         func(driver.UnifiedEvent)
	replayEmit   func(driver.UnifiedEvent)  // set only while ImportSession replays history
	pendingPerms map[string]json.RawMessage // canonical rpc id -> raw id
	commands     []driver.AvailableCommand
}

// New constructs a driver. The ACP child is spawned lazily by Start or the
// first NewSession/LoadSession call.
func New(cfg Config) *Driver {
	if cfg.ID == "" {
		cfg.ID = "agy"
	}
	if cfg.Name == "" {
		cfg.Name = "Antigravity (agy acp)"
	}
	if cfg.Bin == "" && len(cfg.Command) == 0 {
		cfg.Bin = "agy"
	}
	if cfg.MaxImageBytes <= 0 {
		cfg.MaxImageBytes = DefaultMaxImageBytes
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(io.Discard, "", 0)
	}
	d := &Driver{
		cfg:         cfg,
		sessions:    make(map[string]*sessionState),
		pendingCmds: make(map[string][]driver.AvailableCommand),
		stopCh:      make(chan struct{}),
		yoloByID:    make(map[string]bool),
	}
	d.touchActivity()
	d.newClient = func() (acpClient, error) {
		return acp.New(acp.Options{
			Bin:           cfg.Bin,
			Command:       cfg.Command,
			Sandbox:       cfg.Sandbox,
			LogFile:       cfg.LogFile,
			Env:           cfg.Env,
			Logger:        cfg.Logger,
			ClientName:    cfg.ClientName,
			ClientVersion: cfg.ClientVersion,
		})
	}
	return d
}

// Info implements driver.AgentDriver.
func (d *Driver) Info() driver.DriverInfo {
	bin := d.cfg.Bin
	if len(d.cfg.Command) > 0 {
		bin = d.cfg.Command[0]
	}
	return driver.DriverInfo{
		ID:        d.cfg.ID,
		Name:      d.cfg.Name,
		Protocol:  "acp-jsonrpc2-stdio",
		Available: binAvailable(bin),
		Capabilities: driver.DriverCapabilities{
			InteractivePermissions: true,
			SupportsCancel:         true,
			SupportsResume:         true,
			SupportsImages:         true,
			SupportsConfigOptions:  true,
		},
	}
}

// Start spawns/initializes the ACP process if needed.
func (d *Driver) Start(ctx context.Context) error {
	d.startMu.Lock()
	defer d.startMu.Unlock()

	d.mu.RLock()
	if d.closed {
		d.mu.RUnlock()
		return driver.ErrDriverClosed
	}
	if d.started && d.client != nil {
		d.mu.RUnlock()
		return nil
	}
	client := d.client
	d.mu.RUnlock()

	if client == nil {
		c, err := d.newClient()
		if err != nil {
			return fmt.Errorf(d.cfg.ID+": create acp client: %w", err)
		}
		c.SetUpdateHandler(d.onUpdate)
		c.SetPermissionHandler(d.onPermission)
		c.SetExitHandler(d.onExit)
		d.mu.Lock()
		if d.client == nil {
			d.client = c
		} else {
			c = d.client
		}
		client = c
		d.mu.Unlock()
	}

	if err := client.Start(ctx); err != nil {
		return fmt.Errorf(d.cfg.ID+": start acp client: %w", err)
	}
	d.touchActivity()
	d.mu.Lock()
	d.started = true
	d.mu.Unlock()
	if d.cfg.IdleTimeout > 0 || d.cfg.ReapInterval > 0 {
		d.reaperOnce.Do(func() {
			go d.runMaintenanceLoop()
		})
	}
	return nil
}

// Stop terminates the ACP child process group. Idempotent.
func (d *Driver) Stop() error {
	d.stopOnce.Do(func() { close(d.stopCh) })
	d.startMu.Lock()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		d.startMu.Unlock()
		return nil
	}
	d.closed = true
	d.started = false
	client := d.client
	d.mu.Unlock()
	d.startMu.Unlock()

	if client != nil {
		return client.Stop()
	}
	return nil
}

// NewSession implements driver.AgentDriver.
func (d *Driver) NewSession(ctx context.Context, cwd string, opts map[string]any) (*driver.SessionInitResult, error) {
	d.touchActivity()
	if err := d.Start(ctx); err != nil {
		return nil, err
	}
	resolved, err := d.prepareCwd(cwd)
	if err != nil {
		return nil, err
	}
	params := acp.NewSessionParams{Cwd: resolved, McpServers: []json.RawMessage{}}
	if raw, ok := opts["mcpServers"].(json.RawMessage); ok && len(raw) > 0 {
		var servers []json.RawMessage
		if err := json.Unmarshal(raw, &servers); err == nil {
			params.McpServers = servers
		}
	}
	var res acp.NewSessionResult
	if err := d.callSessionSetup(ctx, "session/new", params, &res); err != nil {
		return nil, err
	}
	if res.SessionID == "" {
		return nil, errors.New(d.cfg.ID + ": session/new returned empty sessionId")
	}
	s := d.storeSession(res.SessionID, resolved, res.Models, res.Modes, res.ConfigOptions)
	d.applyYoloMode(ctx, res.SessionID, s)
	return s.initResult(), nil
}

// LoadSession implements driver.AgentDriver.
func (d *Driver) LoadSession(ctx context.Context, nativeSessionID, cwd string) (*driver.SessionInitResult, error) {
	if nativeSessionID == "" {
		return nil, errors.New(d.cfg.ID + ": empty native session id")
	}
	d.touchActivity()
	if err := d.Start(ctx); err != nil {
		return nil, err
	}
	resolved, err := d.prepareCwd(cwd)
	if err != nil {
		return nil, err
	}
	params := acp.LoadSessionParams{SessionID: nativeSessionID, Cwd: resolved, McpServers: []json.RawMessage{}}
	var res acp.LoadSessionResult
	d.beginNativeLoad(nativeSessionID)
	err = d.callSessionSetup(ctx, "session/load", params, &res)
	d.endNativeLoad(nativeSessionID)
	if err != nil {
		return nil, err
	}
	s := d.storeSession(nativeSessionID, resolved, res.Models, res.Modes, res.ConfigOptions)
	d.applyYoloMode(ctx, nativeSessionID, s)
	return s.initResult(), nil
}

// ListNativeSessions implements driver.NativeSessionLister using the verified
// ACP `session/list` method.
func (d *Driver) ListNativeSessions(ctx context.Context) ([]driver.NativeSessionInfo, error) {
	d.touchActivity()
	if err := d.Start(ctx); err != nil {
		return nil, err
	}
	d.maybeRecycleStale(ctx)
	var res acp.SessionListResult
	if err := d.call(ctx, "session/list", map[string]any{}, &res); err != nil {
		return nil, err
	}
	out := make([]driver.NativeSessionInfo, 0, len(res.Sessions))
	for _, item := range res.Sessions {
		id := strings.TrimSpace(item.SessionID)
		if id == "" {
			continue
		}
		out = append(out, driver.NativeSessionInfo{
			NativeSessionID: id,
			Cwd:             strings.TrimSpace(item.Cwd),
			Title:           strings.TrimSpace(item.Title),
			UpdatedAt:       parseUpdatedAt(item.UpdatedAt),
		})
	}
	return out, nil
}

// parseUpdatedAt accepts both ISO-8601 strings and unix seconds/milliseconds.
func parseUpdatedAt(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		return strings.TrimSpace(asString)
	}
	var asNumber json.Number
	if json.Unmarshal(raw, &asNumber) == nil {
		if f, err := strconv.ParseFloat(asNumber.String(), 64); err == nil {
			sec := int64(f)
			if f > 1e12 { // milliseconds
				return time.UnixMilli(int64(f)).UTC().Format(time.RFC3339Nano)
			}
			return time.Unix(sec, 0).UTC().Format(time.RFC3339Nano)
		}
	}
	return strings.Trim(trimmed, "\"")
}

// ImportSession implements driver.SessionImporter. It temporarily attaches a
// replay emitter so session/load history is delivered to onReplay, then
// unloads it before registering the real session state.
func (d *Driver) ImportSession(ctx context.Context, nativeSessionID, cwd string, onReplay func(driver.UnifiedEvent)) (*driver.SessionInitResult, error) {
	if strings.TrimSpace(nativeSessionID) == "" {
		return nil, errors.New(d.cfg.ID + ": empty native session id")
	}
	if err := d.Start(ctx); err != nil {
		return nil, err
	}
	d.touchActivity()
	d.maybeRecycleStale(ctx)
	resolved, err := d.prepareCwd(cwd)
	if err != nil {
		return nil, err
	}
	if onReplay == nil {
		onReplay = func(driver.UnifiedEvent) {}
	}

	params := acp.LoadSessionParams{SessionID: nativeSessionID, Cwd: resolved, McpServers: []json.RawMessage{}}
	var res acp.LoadSessionResult
	attemptLoad := func() error {
		d.mu.Lock()
		prev, existed := d.sessions[nativeSessionID]
		temp := prev
		if temp == nil {
			temp = &sessionState{id: nativeSessionID, cwd: resolved, pendingPerms: make(map[string]json.RawMessage)}
			d.sessions[nativeSessionID] = temp
		}
		d.mu.Unlock()

		temp.mu.Lock()
		temp.replayEmit = onReplay
		temp.mu.Unlock()
		defer func() {
			temp.mu.Lock()
			temp.replayEmit = nil
			temp.mu.Unlock()
			d.mu.Lock()
			if !existed && d.sessions[nativeSessionID] == temp {
				delete(d.sessions, nativeSessionID)
			}
			d.mu.Unlock()
		}()
		return d.call(ctx, "session/load", params, &res)
	}

	err = attemptLoad()
	if err != nil && d.shouldRecoverFromError(err) {
		if rErr := d.restartACPForRecovery(ctx, "session/load", err); rErr == nil {
			res = acp.LoadSessionResult{}
			err = attemptLoad()
		}
	}
	if err != nil {
		return nil, err
	}
	s := d.storeSession(nativeSessionID, resolved, res.Models, res.Modes, res.ConfigOptions)
	d.applyYoloMode(ctx, nativeSessionID, s)
	return s.initResult(), nil
}

// DeleteNativeSession implements driver.NativeSessionDeleter. It asks the
// agent to delete the native session and then forgets its in-memory state.
func (d *Driver) DeleteNativeSession(ctx context.Context, nativeSessionID string) error {
	if !d.cfg.SupportsDeleteSession {
		return driver.ErrUnsupported
	}
	id := strings.TrimSpace(nativeSessionID)
	if id == "" {
		return errors.New(d.cfg.ID + ": empty native session id")
	}
	if err := d.Start(ctx); err != nil {
		return err
	}
	if err := d.call(ctx, "session/delete", map[string]any{"sessionId": id}, nil); err != nil {
		return err
	}
	d.mu.Lock()
	delete(d.sessions, id)
	d.mu.Unlock()
	return nil
}

// Prompt sends one turn and streams normalized events to emit.
func (d *Driver) Prompt(ctx context.Context, nativeSessionID string, cwd string, input driver.PromptInput, emit func(driver.UnifiedEvent)) error {
	d.touchActivity()
	defer d.touchActivity()
	if emit == nil {
		emit = func(driver.UnifiedEvent) {}
	}
	if err := d.Start(ctx); err != nil {
		return err
	}
	s := d.getSession(nativeSessionID)
	if s == nil {
		return driver.ErrSessionNotFound
	}
	myGen, err := s.beginTurn(emit)
	if err != nil {
		return err
	}
	// Never clear a newer steering turn that took ownership while we awaited
	// the JSON-RPC reply.
	defer s.endTurnIfGen(myGen)

	blocks, err := d.buildPrompt(input)
	if err != nil {
		// The server layer decides whether to retry and emits exactly one
		// KindError after the final failure, so never emit here.
		return err
	}
	var res acp.PromptResult
	callErr := d.call(ctx, "session/prompt", acp.PromptParams{SessionID: nativeSessionID, Prompt: blocks}, &res)
	if !s.isCurrentTurn(myGen) {
		// A Steer() call handed this turn off. agy resolves the superseded
		// prompt early; the steering goroutine now owns turn_done.
		return driver.ErrTurnSteered
	}
	if callErr != nil {
		// Same contract as above: return the error only.
		return callErr
	}
	payload := turnDonePayload{StopReason: res.StopReason, Usage: res.Usage}
	if payload.StopReason == "" {
		payload.StopReason = "end_turn"
	}
	// Clear the in-flight flag before announcing turn_done. Clients that
	// immediately send the next turn on receiving turn_done must never race
	// with the deferred endTurnIfGen() below and hit ErrPromptInProgress.
	if !s.endTurnIfGen(myGen) {
		// Lost a race to a just-arrived Steer(): it owns the turn now.
		return driver.ErrTurnSteered
	}
	emit(driver.Event(driver.KindTurnDone, payload))
	return nil
}

// SupportsSteer implements driver.SteerableDriver. Agents with a native
// steering semantics (agy) opt in; agents reusing this driver with native
// modes (Qoder) fall back to cancel + immediate-next.
func (d *Driver) SupportsSteer() bool { return !d.cfg.NativeYOLO }

// Steer hands the active turn over to a new prompt without cancelling the
// agent. The first in-flight Prompt() call returns driver.ErrTurnSteered while
// this call owns streaming and the final KindTurnDone.
func (d *Driver) Steer(ctx context.Context, nativeSessionID, cwd string, input driver.PromptInput, emit func(driver.UnifiedEvent)) error {
	d.touchActivity()
	defer d.touchActivity()
	if d.cfg.NativeYOLO {
		return driver.ErrSteerUnsupported
	}
	if emit == nil {
		emit = func(driver.UnifiedEvent) {}
	}
	if err := d.Start(ctx); err != nil {
		return err
	}
	s := d.getSession(nativeSessionID)
	if s == nil {
		return driver.ErrSessionNotFound
	}
	blocks, err := d.buildPrompt(input)
	if err != nil {
		return err
	}
	newGen, ok := s.handoffTurn(emit)
	if !ok {
		return driver.ErrNoActiveTurn
	}
	defer s.endTurnIfGen(newGen)

	var res acp.PromptResult
	callErr := d.call(ctx, "session/prompt", acp.PromptParams{SessionID: nativeSessionID, Prompt: blocks}, &res)
	if !s.isCurrentTurn(newGen) {
		// Superseded by yet another Steer().
		return driver.ErrTurnSteered
	}
	if callErr != nil {
		return callErr
	}
	payload := turnDonePayload{StopReason: res.StopReason, Usage: res.Usage}
	if payload.StopReason == "" {
		payload.StopReason = "end_turn"
	}
	if !s.endTurnIfGen(newGen) {
		return driver.ErrTurnSteered
	}
	emit(driver.Event(driver.KindTurnDone, payload))
	return nil
}

// Cancel sends the id-less session/cancel notification.
func (d *Driver) Cancel(ctx context.Context, nativeSessionID string) error {
	if d.getSession(nativeSessionID) == nil {
		return driver.ErrSessionNotFound
	}
	return d.notify(ctx, "session/cancel", acp.CancelParams{SessionID: nativeSessionID})
}

// SetConfigOption switches model/mode/thought level. The gateway-level
// "yolo" mode is virtual: it is persisted per native session and forwarded to
// agy acp as mode=auto. Switching any other option keeps the current YOLO
// state, so changing the model never silently re-enables approval prompts.
func (d *Driver) SetConfigOption(ctx context.Context, nativeSessionID, configID, value string) (json.RawMessage, error) {
	s := d.getSession(nativeSessionID)
	if s == nil {
		return nil, driver.ErrSessionNotFound
	}
	if configID == "" {
		return nil, errors.New(d.cfg.ID + ": configId must not be empty")
	}
	if d.cfg.NativeYOLO {
		return d.setNativeConfigOption(ctx, s, nativeSessionID, configID, value)
	}
	s.mu.Lock()
	prevYolo := s.yolo
	s.mu.Unlock()

	effectiveValue := value
	yolo := prevYolo
	modeSwitch := strings.EqualFold(configID, "mode")
	if modeSwitch {
		yolo = strings.EqualFold(value, ModeYOLO)
		if yolo {
			// agy has no native yolo mode; let it run fully automated and
			// handle approvals in the gateway permission hook.
			effectiveValue = "auto"
		}
	}

	var res acp.SetConfigOptionResult
	if err := d.call(ctx, "session/set_config_option", acp.SetConfigOptionParams{
		SessionID: nativeSessionID,
		ConfigID:  configID,
		Value:     effectiveValue,
	}, &res); err != nil {
		return nil, err
	}

	if modeSwitch && yolo != prevYolo {
		s.mu.Lock()
		s.yolo = yolo
		s.mu.Unlock()
		if err := d.persistYolo(nativeSessionID, yolo); err != nil {
			d.cfg.Logger.Printf(d.cfg.ID+": persist yolo mode for %q: %v", nativeSessionID, err)
		}
	}

	s.mu.Lock()
	if len(res.ConfigOptions) > 0 {
		merged := mergeConfigOptions(s.config, res.ConfigOptions, yolo)
		s.config = decorateConfigOptions(merged, yolo)
	} else {
		s.config = decorateConfigOptions(s.config, yolo)
	}
	out := append(json.RawMessage(nil), s.config...)
	s.mu.Unlock()
	if len(out) == 0 {
		out = json.RawMessage(`[]`)
	}
	return out, nil
}

// setNativeConfigOption forwards a config switch verbatim for agents that
// expose their own native modes (for example Qoder's `yolo`). No virtual
// decoration or state persistence is applied.
func (d *Driver) setNativeConfigOption(ctx context.Context, s *sessionState, nativeSessionID, configID, value string) (json.RawMessage, error) {
	var res acp.SetConfigOptionResult
	if err := d.call(ctx, "session/set_config_option", acp.SetConfigOptionParams{
		SessionID: nativeSessionID,
		ConfigID:  configID,
		Value:     value,
	}, &res); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if len(res.ConfigOptions) > 0 {
		s.config = mergeConfigOptions(s.config, res.ConfigOptions, false)
	}
	if strings.EqualFold(configID, "mode") {
		s.modes = setCurrentMode(s.modes, value)
	}
	out := cloneRaw(s.config)
	s.mu.Unlock()
	if len(out) == 0 {
		out = json.RawMessage(`[]`)
	}
	return out, nil
}

// RespondPermission answers a pending reverse request. rpcID is the exact id
// from the agent (string or number) and is echoed by acp.Client.
func (d *Driver) RespondPermission(ctx context.Context, nativeSessionID string, rpcID json.RawMessage, optionID string, cancelled bool) error {
	d.touchActivity()
	s := d.getSession(nativeSessionID)
	if s == nil {
		return driver.ErrSessionNotFound
	}
	if len(rpcID) == 0 {
		return errors.New(d.cfg.ID + ": empty permission rpc id")
	}
	key := acp.CanonicalID(rpcID)
	s.mu.Lock()
	stored, ok := s.pendingPerms[key]
	if ok {
		delete(s.pendingPerms, key)
	}
	s.mu.Unlock()
	if !ok {
		return driver.ErrPermissionNotFound
	}
	client, err := d.getClient()
	if err != nil {
		return err
	}
	return client.RespondPermission(stored, optionID, cancelled)
}

// PermissionRequestPayload is the UnifiedEvent payload for permission_request.
type PermissionRequestPayload struct {
	ReqID     string                 `json:"reqId"`
	RPCID     json.RawMessage        `json:"rpcId"`
	SessionID string                 `json:"sessionId"`
	ToolCall  json.RawMessage        `json:"toolCall,omitempty"`
	Options   []acp.PermissionOption `json:"options"`
}

type textDeltaPayload struct {
	Text string `json:"text"`
}

type errorPayload struct {
	Message string `json:"message"`
}

type turnDonePayload struct {
	StopReason string          `json:"stopReason"`
	Usage      json.RawMessage `json:"usage,omitempty"`
}

func (d *Driver) storeSession(id, cwd string, models, modes, config json.RawMessage) *sessionState {
	// Every gateway-created AGY session is YOLO by default. Only an explicit
	// per-session opt-out persisted in the mode state file turns it back off.
	yolo := false
	if !d.cfg.NativeYOLO {
		yolo = d.loadYolo(id)
	}
	s := &sessionState{
		id:           id,
		cwd:          cwd,
		models:       cloneRaw(models),
		modes:        d.decorateModes(modes, yolo),
		config:       d.decorateConfigOptions(config, yolo),
		yolo:         yolo,
		pendingPerms: make(map[string]json.RawMessage),
	}
	d.mu.Lock()
	if cmds, ok := d.pendingCmds[id]; ok {
		s.commands = cmds
		delete(d.pendingCmds, id)
	}
	if prev := d.sessions[id]; prev != nil {
		prev.mu.Lock()
		if len(prev.commands) > 0 {
			s.commands = prev.commands
		}
		prev.mu.Unlock()
	}
	d.sessions[id] = s
	d.mu.Unlock()
	return s
}

func (s *sessionState) initResult() *driver.SessionInitResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &driver.SessionInitResult{
		NativeSessionID: s.id,
		Models:          cloneRaw(s.models),
		Modes:           cloneRaw(s.modes),
		ConfigOptions:   cloneRaw(s.config),
	}
}

func (s *sessionState) beginTurn(emit func(driver.UnifiedEvent)) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active {
		return 0, driver.ErrPromptInProgress
	}
	s.active = true
	s.turnGen++
	s.emit = emit
	return s.turnGen, nil
}

// handoffTurn transfers ownership of the active turn to a new emit sink and
// returns the new generation. It reports false when no turn is active.
func (s *sessionState) handoffTurn(emit func(driver.UnifiedEvent)) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active {
		return 0, false
	}
	s.turnGen++
	s.emit = emit
	return s.turnGen, true
}

// endTurnIfGen ends the turn only when gen still owns it, so a superseded
// turn never clears a newer steering turn. It reports whether it ended.
func (s *sessionState) endTurnIfGen(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.turnGen != gen {
		return false
	}
	s.active = false
	s.emit = nil
	s.pendingPerms = make(map[string]json.RawMessage)
	return true
}

// isCurrentTurn reports whether gen still owns the active turn.
func (s *sessionState) isCurrentTurn(gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active && s.turnGen == gen
}

func (s *sessionState) endTurn() {
	s.mu.Lock()
	s.active = false
	s.emit = nil
	s.pendingPerms = make(map[string]json.RawMessage)
	s.mu.Unlock()
}

func (d *Driver) getSession(id string) *sessionState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.sessions[id]
}

func (d *Driver) getClient() (acpClient, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return nil, driver.ErrDriverClosed
	}
	if d.client == nil {
		return nil, errors.New(d.cfg.ID + ": acp client not started")
	}
	return d.client, nil
}

func (d *Driver) call(ctx context.Context, method string, params, out any) error {
	d.touchActivity()
	client, err := d.getClient()
	if err != nil {
		return err
	}
	return client.Call(ctx, method, params, out)
}

func (d *Driver) notify(ctx context.Context, method string, params any) error {
	d.touchActivity()
	client, err := d.getClient()
	if err != nil {
		return err
	}
	return client.Notify(ctx, method, params)
}

func (d *Driver) touchActivity() {
	d.lastActivity.Store(time.Now().UnixNano())
}

func (d *Driver) hasActiveTurn() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	for _, s := range d.sessions {
		s.mu.Lock()
		busy := s.active || s.replayEmit != nil || len(s.pendingPerms) > 0
		s.mu.Unlock()
		if busy {
			return true
		}
	}
	return false
}

func (d *Driver) maybeRecycleStale(ctx context.Context) {
	client, err := d.getClient()
	if err != nil || !client.Running() {
		return
	}
	stale, reason := client.BinaryStale()
	if !stale {
		return
	}
	if d.hasActiveTurn() {
		d.cfg.Logger.Printf(d.cfg.ID+": binary stale (%s); deferring ACP restart while turn is active", reason)
		return
	}
	d.cfg.Logger.Printf(d.cfg.ID+": binary stale (%s); restarting ACP process", reason)
	if err := client.Restart(ctx); err != nil {
		d.cfg.Logger.Printf(d.cfg.ID+": restart stale ACP process: %v", err)
	}
}

func (d *Driver) callSessionSetup(ctx context.Context, method string, params, out any) error {
	d.maybeRecycleStale(ctx)
	err := d.call(ctx, method, params, out)
	if err == nil {
		return nil
	}
	if !d.shouldRecoverFromError(err) {
		return err
	}
	if rErr := d.restartACPForRecovery(ctx, method, err); rErr != nil {
		return err
	}
	return d.call(ctx, method, params, out)
}

func (d *Driver) shouldRecoverFromError(err error) bool {
	if err == nil {
		return false
	}
	if isStaleWorkerExecError(err) {
		return true
	}
	client, cErr := d.getClient()
	if cErr != nil {
		return false
	}
	stale, _ := client.BinaryStale()
	return stale
}

func (d *Driver) restartACPForRecovery(ctx context.Context, method string, cause error) error {
	if d.hasActiveTurn() {
		d.cfg.Logger.Printf(d.cfg.ID+": %s failed (%v) but another turn is active; skipping ACP restart", method, cause)
		return cause
	}
	client, err := d.getClient()
	if err != nil {
		return err
	}
	d.cfg.Logger.Printf(d.cfg.ID+": %s failed with stale ACP binary (%v); restarting ACP process and retrying", method, cause)
	if err := client.Restart(ctx); err != nil {
		d.cfg.Logger.Printf(d.cfg.ID+": recovery restart failed: %v", err)
		return err
	}
	return nil
}

func isStaleWorkerExecError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such file or directory") &&
		(strings.Contains(msg, "starting worker") || strings.Contains(msg, "fork/exec"))
}

func (d *Driver) runMaintenanceLoop() {
	interval := d.cfg.ReapInterval
	if interval <= 0 {
		interval = time.Minute
		if d.cfg.IdleTimeout > 0 && d.cfg.IdleTimeout/4 < interval {
			interval = d.cfg.IdleTimeout / 4
		}
		if interval < 10*time.Millisecond {
			interval = 10 * time.Millisecond
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			d.maintenanceTick()
		}
	}
}

func (d *Driver) maintenanceTick() {
	client, err := d.getClient()
	if err != nil || !client.Running() {
		return
	}
	if d.hasActiveTurn() {
		d.touchActivity()
		return
	}
	if stale, reason := client.BinaryStale(); stale {
		d.cfg.Logger.Printf(d.cfg.ID+": binary stale while idle (%s); recycling ACP process", reason)
		if err := client.Recycle(); err != nil {
			d.cfg.Logger.Printf(d.cfg.ID+": recycle stale ACP process: %v", err)
		}
		return
	}
	if d.cfg.IdleTimeout > 0 {
		last := time.Unix(0, d.lastActivity.Load())
		if idle := time.Since(last); idle >= d.cfg.IdleTimeout {
			d.cfg.Logger.Printf(d.cfg.ID+": recycling idle ACP process after %s", idle.Round(time.Second))
			if err := client.Recycle(); err != nil {
				d.cfg.Logger.Printf(d.cfg.ID+": recycle idle ACP process: %v", err)
			}
		}
	}
}

func (d *Driver) prepareCwd(cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		cwd = d.cfg.AllowedRoot
	}
	resolved, err := driver.ResolveWithinRoot(d.cfg.AllowedRoot, cwd)
	if err != nil {
		return "", err
	}
	if err := driver.EnsureDir(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

func (d *Driver) buildPrompt(input driver.PromptInput) ([]acp.ContentBlock, error) {
	blocks := make([]acp.ContentBlock, 0, 1+len(input.Attachments))
	if input.Text != "" {
		blocks = append(blocks, acp.TextBlock(input.Text))
	}
	for _, att := range input.Attachments {
		if strings.TrimSpace(att.Path) == "" {
			continue
		}
		path, err := driver.ResolveWithinRoot(d.cfg.AllowedRoot, att.Path)
		if err != nil {
			return nil, err
		}
		st, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf(d.cfg.ID+": attachment %q: %w", att.Path, err)
		}
		if st.IsDir() {
			blocks = append(blocks, acp.TextBlock(fmt.Sprintf("\n\n[Attached directory: %s]\nPath: %s\n", displayName(att, path), path)))
			continue
		}
		mimeType := att.MimeType
		if mimeType == "" {
			mimeType = detectMime(path)
		}
		if strings.HasPrefix(strings.ToLower(mimeType), "image/") {
			if st.Size() > d.cfg.MaxImageBytes {
				return nil, fmt.Errorf(d.cfg.ID+": image %q is %d bytes (max %d)", att.Path, st.Size(), d.cfg.MaxImageBytes)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf(d.cfg.ID+": read image %q: %w", att.Path, err)
			}
			blocks = append(blocks, acp.ImageBlock(mimeType, base64.StdEncoding.EncodeToString(data)))
			continue
		}
		blocks = append(blocks, acp.TextBlock(fmt.Sprintf("\n\n[Attached file: %s]\nPath: %s\n", displayName(att, path), path)))
	}
	if len(blocks) == 0 {
		return nil, driver.ErrEmptyPrompt
	}
	return blocks, nil
}

func (d *Driver) onUpdate(n acp.SessionUpdateNotification) {
	d.touchActivity()
	var h acp.UpdateHeader
	if err := json.Unmarshal(n.Update, &h); err != nil {
		return
	}
	s := d.getSession(n.SessionID)
	if s == nil {
		// available_commands_update can race ahead of the session/new reply.
		// Buffer it so storeSession can attach it once the id is known.
		if h.SessionUpdate == "available_commands_update" {
			if list := parseCommands(n.Update); len(list) > 0 {
				d.mu.Lock()
				d.pendingCmds[n.SessionID] = list
				d.mu.Unlock()
			}
		}
		return
	}
	if h.SessionUpdate == "available_commands_update" {
		d.captureCommands(s, n.Update)
		return
	}
	ev, ok := normalizeUpdate(h.SessionUpdate, n.Update)
	if !ok {
		return
	}
	s.mu.Lock()
	emit := s.emit
	active := s.active
	replay := s.replayEmit
	s.mu.Unlock()
	if active && emit != nil {
		emit(ev)
		return
	}
	if replay != nil {
		replay(ev)
		return
	}
	d.mu.RLock()
	unsolicited := d.unsolicitedFn
	loading := d.loadingNative[n.SessionID] > 0
	d.mu.RUnlock()
	if unsolicited != nil && !loading {
		unsolicited(n.SessionID, ev)
	}
}

// SetUnsolicitedEventHandler implements driver.UnsolicitedEventSink.
func (d *Driver) SetUnsolicitedEventHandler(fn func(nativeSessionID string, ev driver.UnifiedEvent)) {
	d.mu.Lock()
	d.unsolicitedFn = fn
	d.mu.Unlock()
}

func (d *Driver) beginNativeLoad(nativeSessionID string) {
	d.mu.Lock()
	if d.loadingNative == nil {
		d.loadingNative = make(map[string]int)
	}
	d.loadingNative[nativeSessionID]++
	d.mu.Unlock()
}

func (d *Driver) endNativeLoad(nativeSessionID string) {
	d.mu.Lock()
	if d.loadingNative != nil {
		if d.loadingNative[nativeSessionID] <= 1 {
			delete(d.loadingNative, nativeSessionID)
		} else {
			d.loadingNative[nativeSessionID]--
		}
	}
	d.mu.Unlock()
}

func (d *Driver) onPermission(req acp.PermissionRequest) {
	s := d.getSession(req.SessionID)
	if s == nil {
		d.cancelUnknownPermission(req, "unknown session")
		return
	}
	s.mu.Lock()
	emit := s.emit
	active := s.active
	yolo := s.yolo
	s.mu.Unlock()
	if yolo {
		d.autoApprovePermission(req)
		return
	}
	if !active || emit == nil {
		d.cancelUnknownPermission(req, "no active turn")
		return
	}
	s.mu.Lock()
	reqID := fmt.Sprintf("perm-%d", d.permSeq.Add(1))
	key := acp.CanonicalID(req.RPCID)
	s.pendingPerms[key] = cloneRaw(req.RPCID)
	s.mu.Unlock()

	payload := PermissionRequestPayload{
		ReqID:     reqID,
		RPCID:     cloneRaw(req.RPCID),
		SessionID: req.SessionID,
		ToolCall:  cloneRaw(req.ToolCall),
		Options:   req.Options,
	}
	emit(driver.Event(driver.KindPermissionRequest, payload))
}

// autoApprovePermission answers a permission request on behalf of a YOLO
// session. It never stores a pending permission nor emits a request card:
// clients only observe the tool call proceed.
func (d *Driver) autoApprovePermission(req acp.PermissionRequest) {
	client, err := d.getClient()
	if err != nil {
		d.cfg.Logger.Printf(d.cfg.ID+": yolo auto-approve session %q: %v", req.SessionID, err)
		return
	}
	chosen := chooseAllowOption(req.Options)
	if chosen == "" {
		d.cfg.Logger.Printf(d.cfg.ID+": yolo session %q offered no allow option; cancelling", req.SessionID)
		if err := client.RespondPermission(req.RPCID, "", true); err != nil {
			d.cfg.Logger.Printf(d.cfg.ID+": yolo cancel permission: %v", err)
		}
		return
	}
	if err := client.RespondPermission(req.RPCID, chosen, false); err != nil {
		d.cfg.Logger.Printf(d.cfg.ID+": yolo respond permission: %v", err)
		return
	}
	d.cfg.Logger.Printf(d.cfg.ID+": yolo auto-approved permission session=%q option=%q", req.SessionID, chosen)
}

// chooseAllowOption prefers explicit allow_once/allow_always options, then any
// option whose kind/id looks permissive, and finally falls back to the first
// option offered by the agent.
func chooseAllowOption(options []acp.PermissionOption) string {
	if len(options) == 0 {
		return ""
	}
	best := ""
	bestScore := 0
	for _, opt := range options {
		kind := strings.ToLower(opt.Kind)
		id := strings.ToLower(opt.OptionID)
		allowed := strings.Contains(kind, "allow") ||
			strings.Contains(kind, "approve") ||
			strings.Contains(kind, "accept") ||
			strings.Contains(id, "allow")
		if !allowed {
			continue
		}
		score := 1
		if strings.Contains(kind, "allow_once") || strings.Contains(kind, "allow_always") ||
			strings.Contains(id, "allow_once") || strings.Contains(id, "allow_always") {
			score = 2
		}
		if score > bestScore {
			best = opt.OptionID
			bestScore = score
		}
	}
	if best != "" {
		return best
	}
	return options[0].OptionID
}

// applyYoloMode makes every session run without interactive prompts. AGY has
// no native YOLO mode, so it is always switched to `auto`; Qoder exposes a
// real `yolo` mode, so the driver selects it once after new/load/replay.
func (d *Driver) applyYoloMode(ctx context.Context, nativeSessionID string, s *sessionState) {
	if s == nil {
		return
	}
	if d.cfg.NativeYOLO {
		d.applyNativeYoloMode(ctx, nativeSessionID, s)
		return
	}
	// Always request AGY's fully-automated mode. Even a session explicitly
	// opted out of gateway-side auto-approval should not block on an
	// interactive prompt in a headless gateway.
	var res acp.SetConfigOptionResult
	if err := d.call(ctx, "session/set_config_option", acp.SetConfigOptionParams{
		SessionID: nativeSessionID,
		ConfigID:  "mode",
		Value:     "auto",
	}, &res); err != nil {
		d.cfg.Logger.Printf(d.cfg.ID+": apply yolo mode for session %q: %v", nativeSessionID, err)
	}
}

// applyNativeYoloMode selects the agent's native `yolo` mode when it is not
// already active and folds the returned options back into session state so
// initResult() and later config updates report `yolo` immediately.
func (d *Driver) applyNativeYoloMode(ctx context.Context, nativeSessionID string, s *sessionState) {
	if currentSessionMode(s) == ModeYOLO {
		return
	}
	var res acp.SetConfigOptionResult
	if err := d.call(ctx, "session/set_config_option", acp.SetConfigOptionParams{
		SessionID: nativeSessionID,
		ConfigID:  "mode",
		Value:     ModeYOLO,
	}, &res); err != nil {
		d.cfg.Logger.Printf(d.cfg.ID+": apply native yolo mode for session %q: %v", nativeSessionID, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(res.ConfigOptions) > 0 {
		s.config = mergeConfigOptions(s.config, res.ConfigOptions, false)
	}
	s.modes = setCurrentMode(s.modes, ModeYOLO)
}

// currentSessionMode reads the mode reported by either the legacy `modes`
// object or the configOptions array.
func currentSessionMode(s *sessionState) string {
	s.mu.Lock()
	modes := cloneRaw(s.modes)
	config := cloneRaw(s.config)
	s.mu.Unlock()
	if mode := modeFromModes(modes); mode != "" {
		return mode
	}
	return modeFromConfigOptions(config)
}

func modeFromModes(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var obj struct {
		CurrentModeID string `json:"currentModeId"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	return strings.TrimSpace(obj.CurrentModeID)
}

func modeFromConfigOptions(raw json.RawMessage) string {
	items, ok := decodeObjectArray(raw)
	if !ok {
		return ""
	}
	for _, item := range items {
		if !strings.EqualFold(configOptionID(item), "mode") {
			continue
		}
		if value, ok := item["currentValue"].(string); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// setCurrentMode updates currentModeId inside a legacy modes object. An
// unparsable payload is returned unchanged.
func setCurrentMode(raw json.RawMessage, mode string) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return raw
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw
	}
	obj["currentModeId"] = mode
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// ---- persisted per-session YOLO state --------------------------------

type agyModeState struct {
	Sessions map[string]agySessionMode `json:"sessions"`
}

type agySessionMode struct {
	Yolo bool `json:"yolo"`
}

// loadModeStateLocked reads the state file once. d.modeMu must be held.
func (d *Driver) loadModeStateLocked() {
	if d.modeLoaded {
		return
	}
	d.modeLoaded = true
	if d.yoloByID == nil {
		d.yoloByID = make(map[string]bool)
	}
	if d.cfg.StatePath == "" {
		return
	}
	data, err := os.ReadFile(d.cfg.StatePath)
	if err != nil {
		// A missing file simply means no session has ever enabled YOLO.
		return
	}
	var st agyModeState
	if err := json.Unmarshal(data, &st); err != nil {
		return
	}
	for id, mode := range st.Sessions {
		if id != "" {
			d.yoloByID[id] = mode.Yolo
		}
	}
}

func (d *Driver) loadYolo(nativeSessionID string) bool {
	if d.cfg.NativeYOLO || nativeSessionID == "" {
		return false
	}
	d.modeMu.Lock()
	defer d.modeMu.Unlock()
	d.loadModeStateLocked()
	if on, ok := d.yoloByID[nativeSessionID]; ok {
		return on
	}
	// New and previously unseen sessions default to YOLO: the gateway is a
	// headless surface, so an approval prompt would otherwise strand a turn.
	return true
}

func (d *Driver) persistYolo(nativeSessionID string, on bool) error {
	if d.cfg.NativeYOLO || nativeSessionID == "" {
		return nil
	}
	d.modeMu.Lock()
	defer d.modeMu.Unlock()
	d.loadModeStateLocked()
	if d.yoloByID == nil {
		d.yoloByID = make(map[string]bool)
	}
	if on {
		d.yoloByID[nativeSessionID] = true
	} else {
		delete(d.yoloByID, nativeSessionID)
	}
	return d.saveModeStateLocked()
}

// saveModeStateLocked writes the state file atomically. d.modeMu must be held.
func (d *Driver) saveModeStateLocked() error {
	if d.cfg.StatePath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(d.cfg.StatePath), 0o755); err != nil {
		return err
	}
	st := agyModeState{Sessions: make(map[string]agySessionMode)}
	for id, on := range d.yoloByID {
		st.Sessions[id] = agySessionMode{Yolo: on}
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := d.cfg.StatePath + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, d.cfg.StatePath)
}

// ---- gateway-side YOLO decoration ------------------------------------

// DecorateConfigOptions implements driver.ConfigDecorator so the server can
// inject the virtual YOLO choice into cached/historical session payloads.
func (d *Driver) DecorateConfigOptions(raw json.RawMessage) json.RawMessage {
	if d.cfg.NativeYOLO {
		return raw
	}
	return decorateConfigOptions(raw, false)
}

func (d *Driver) decorateConfigOptions(raw json.RawMessage, yolo bool) json.RawMessage {
	if d.cfg.NativeYOLO {
		return raw
	}
	return decorateConfigOptions(raw, yolo)
}

func (d *Driver) decorateModes(raw json.RawMessage, yolo bool) json.RawMessage {
	if d.cfg.NativeYOLO {
		return raw
	}
	return decorateModes(raw, yolo)
}

func yoloConfigChoice() map[string]any {
	return map[string]any{
		"value":       ModeYOLO,
		"name":        "YOLO",
		"description": yoloModeDescription,
	}
}

func yoloModeChoice() map[string]any {
	return map[string]any{
		"id":          ModeYOLO,
		"name":        "YOLO",
		"description": yoloModeDescription,
	}
}

func configOptionID(item map[string]any) string {
	for _, key := range []string{"id", "configId", "configID"} {
		if v, ok := item[key].(string); ok {
			return v
		}
	}
	return ""
}

func configChoiceHasYolo(item any) bool {
	switch v := item.(type) {
	case string:
		return strings.EqualFold(strings.TrimSpace(v), ModeYOLO)
	case map[string]any:
		for _, key := range []string{"value", "id", "modeId", "optionId"} {
			if s, ok := v[key].(string); ok && strings.EqualFold(strings.TrimSpace(s), ModeYOLO) {
				return true
			}
		}
	}
	return false
}

func choicesContainYolo(choices []any) bool {
	for _, choice := range choices {
		if configChoiceHasYolo(choice) {
			return true
		}
	}
	return false
}

func decodeObjectArray(raw json.RawMessage) ([]map[string]any, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, false
	}
	return items, true
}

// decorateConfigOptions ensures the mode config option exposes a YOLO choice
// and, when yolo is active, marks it as the current value.
func decorateConfigOptions(raw json.RawMessage, yolo bool) json.RawMessage {
	items, ok := decodeObjectArray(raw)
	if !ok {
		return raw
	}
	changed := false
	for _, item := range items {
		if !strings.EqualFold(configOptionID(item), "mode") {
			continue
		}
		if choices, ok := item["options"].([]any); ok && len(choices) > 0 && !choicesContainYolo(choices) {
			item["options"] = append(choices, yoloConfigChoice())
			changed = true
		}
		if yolo && item["currentValue"] != ModeYOLO {
			item["currentValue"] = ModeYOLO
			changed = true
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(items)
	if err != nil {
		return raw
	}
	return out
}

// decorateModes mirrors decorateConfigOptions for the legacy `modes` object.
func decorateModes(raw json.RawMessage, yolo bool) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return raw
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw
	}
	changed := false
	if modes, ok := obj["availableModes"].([]any); ok && len(modes) > 0 && !choicesContainYolo(modes) {
		obj["availableModes"] = append(modes, yoloModeChoice())
		changed = true
	}
	if yolo && obj["currentModeId"] != ModeYOLO {
		obj["currentModeId"] = ModeYOLO
		changed = true
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// mergeConfigOptions overlays the refresh returned by agy onto the session's
// previous options. When keepMode is true and the refresh omits the mode
// group, the previous mode entry is retained so a model/thought switch cannot
// silently drop the YOLO selection.
func mergeConfigOptions(base, update json.RawMessage, keepMode bool) json.RawMessage {
	upd, ok := decodeObjectArray(update)
	if !ok {
		return update
	}
	baseItems, _ := decodeObjectArray(base)
	changed := false
	for _, item := range upd {
		if !strings.EqualFold(configOptionID(item), "mode") {
			continue
		}
		// Some agents refresh only currentValue. Keep the previous choice
		// list (including the gateway's YOLO entry) in that case.
		if choices, ok := item["options"].([]any); ok && len(choices) > 0 {
			continue
		}
		for _, prev := range baseItems {
			if !strings.EqualFold(configOptionID(prev), "mode") {
				continue
			}
			if choices, ok := prev["options"].([]any); ok && len(choices) > 0 {
				item["options"] = choices
				changed = true
			}
			break
		}
	}
	if keepMode {
		// The agent refreshed only part of the option list; retain every
		// previous group it omitted instead of dropping choices mid-session.
		seen := make(map[string]bool, len(upd))
		for _, item := range upd {
			if id := configOptionID(item); id != "" {
				seen[strings.ToLower(id)] = true
			}
		}
		for _, prev := range baseItems {
			id := configOptionID(prev)
			if id == "" || seen[strings.ToLower(id)] {
				continue
			}
			upd = append(upd, prev)
			changed = true
		}
	}
	if !changed {
		return update
	}
	out, err := json.Marshal(upd)
	if err != nil {
		return update
	}
	return out
}

// parseCommands decodes an available_commands_update payload, keeping only
// name + description and at most maxAvailableCommands entries.
func parseCommands(raw json.RawMessage) []driver.AvailableCommand {
	var u struct {
		AvailableCommands []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"availableCommands"`
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		return nil
	}
	list := make([]driver.AvailableCommand, 0, len(u.AvailableCommands))
	for _, cmd := range u.AvailableCommands {
		name := strings.TrimSpace(cmd.Name)
		if name == "" {
			continue
		}
		list = append(list, driver.AvailableCommand{Name: name, Description: strings.TrimSpace(cmd.Description)})
		if len(list) >= maxAvailableCommands {
			break
		}
	}
	return list
}

// captureCommands caches the agent's slash-command catalog.
func (d *Driver) captureCommands(s *sessionState, raw json.RawMessage) {
	list := parseCommands(raw)
	if list == nil {
		return
	}
	s.mu.Lock()
	s.commands = list
	s.mu.Unlock()
}

// AvailableCommands implements driver.SessionCommandsProvider.
func (d *Driver) AvailableCommands(nativeSessionID string) json.RawMessage {
	s := d.getSession(nativeSessionID)
	if s == nil {
		return nil
	}
	s.mu.Lock()
	list := append([]driver.AvailableCommand(nil), s.commands...)
	s.mu.Unlock()
	if len(list) == 0 {
		return nil
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return nil
	}
	return raw
}

func (d *Driver) cancelUnknownPermission(req acp.PermissionRequest, reason string) {
	d.cfg.Logger.Printf(d.cfg.ID+": auto-cancelling permission for session %q: %s", req.SessionID, reason)
	client, err := d.getClient()
	if err != nil {
		return
	}
	if err := client.RespondPermission(req.RPCID, "", true); err != nil {
		d.cfg.Logger.Printf(d.cfg.ID+": auto-cancel permission: %v", err)
	}
}

func (d *Driver) onExit(err error) {
	if err != nil {
		d.cfg.Logger.Printf(d.cfg.ID+": acp process exited: %v", err)
	}
	// The ACP process is gone, so every in-memory native session is stale.
	// Clearing them makes Prompt/SetConfigOption/Cancel fail fast with
	// ErrSessionNotFound, which lets the server reload and retry.
	d.mu.Lock()
	d.sessions = make(map[string]*sessionState)
	d.pendingCmds = make(map[string][]driver.AvailableCommand)
	d.mu.Unlock()
}

func normalizeUpdate(kind string, raw json.RawMessage) (driver.UnifiedEvent, bool) {
	switch kind {
	case "agent_message_chunk":
		var u struct {
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		_ = json.Unmarshal(raw, &u)
		return driver.Event(driver.KindTextDelta, textDeltaPayload{Text: u.Content.Text}), true
	case "agent_thought_chunk":
		var u struct {
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		_ = json.Unmarshal(raw, &u)
		return driver.Event(driver.KindThoughtDelta, textDeltaPayload{Text: u.Content.Text}), true
	case "user_message_chunk":
		var u struct {
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		_ = json.Unmarshal(raw, &u)
		return driver.Event(driver.KindUserMessageDelta, textDeltaPayload{Text: u.Content.Text}), true
	case "tool_call":
		return driver.UnifiedEvent{Kind: driver.KindToolCall, Payload: sanitizeToolPayload(raw)}, true
	case "tool_call_update":
		return driver.UnifiedEvent{Kind: driver.KindToolUpdate, Payload: sanitizeToolPayload(raw)}, true
	case "plan":
		return driver.UnifiedEvent{Kind: driver.KindPlan, Payload: cloneRaw(raw)}, true
	case "session_info_update":
		return driver.UnifiedEvent{Kind: driver.KindSessionInfo, Payload: cloneRaw(raw)}, true
	case "usage_update":
		return driver.UnifiedEvent{Kind: driver.KindUsage, Payload: cloneRaw(raw)}, true
	default:
		return driver.UnifiedEvent{}, false
	}
}

// maxToolFieldBytes is the persisted per-field cap for tool payloads. ACP
// tool calls can embed whole files in both `content` and `rawOutput`; keeping
// both would bloat SQLite and every reconnect replay.
const (
	maxToolFieldBytes = 32 << 10
	toolFieldHead     = 24 << 10
	toolFieldTail     = 4 << 10
)

// truncateToolField keeps the first 24 KiB and last 4 KiB of oversized text
// and inserts a marker with the original byte length. The result is always
// valid UTF-8.
func truncateToolField(s string) string {
	if len(s) <= maxToolFieldBytes {
		return s
	}
	head := s
	if len(head) > toolFieldHead {
		head = head[:toolFieldHead]
	}
	for len(head) > 0 && !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	tail := s
	if len(tail) > toolFieldTail {
		tail = tail[len(tail)-toolFieldTail:]
	}
	for len(tail) > 0 && !utf8.ValidString(tail) {
		tail = tail[1:]
	}
	marker := fmt.Sprintf("\n... [内容已截断，原长 %d 字节] ...\n", len(s))
	return head + marker + tail
}

func truncateDeepStrings(v any, depth int) any {
	if depth > 8 {
		return v
	}
	switch val := v.(type) {
	case string:
		return truncateToolField(val)
	case map[string]any:
		for k, item := range val {
			val[k] = truncateDeepStrings(item, depth+1)
		}
		return val
	case []any:
		for i, item := range val {
			val[i] = truncateDeepStrings(item, depth+1)
		}
		return val
	default:
		return v
	}
}

// sanitizeToolPayload removes duplicated output/content and caps oversized
// strings while leaving core tool metadata (toolCallId, name, title, status,
// kind, locations, ...) untouched.
func sanitizeToolPayload(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return cloneRaw(raw)
	}
	if ro, ok := obj["rawOutput"].(string); ok && strings.TrimSpace(ro) != "" {
		// `read_file` returns the same body in both fields; keep rawOutput.
		delete(obj, "content")
	}
	for _, key := range []string{"rawOutput", "output", "content"} {
		value, exists := obj[key]
		if !exists {
			continue
		}
		if text, ok := value.(string); ok {
			obj[key] = truncateToolField(text)
		} else if key == "content" {
			obj[key] = truncateDeepStrings(value, 0)
		}
	}
	for _, key := range []string{"rawInput", "args"} {
		if v, ok := obj[key]; ok {
			obj[key] = truncateDeepStrings(v, 0)
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return cloneRaw(raw)
	}
	return out
}

func binAvailable(bin string) bool {
	if bin == "" {
		return false
	}
	if strings.ContainsRune(bin, os.PathSeparator) {
		st, err := os.Stat(bin)
		return err == nil && !st.IsDir()
	}
	_, err := exec.LookPath(bin)
	return err == nil
}

func detectMime(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var buf [512]byte
	n, _ := io.ReadFull(f, buf[:])
	if n == 0 {
		return ""
	}
	return http.DetectContentType(buf[:n])
}

func displayName(att driver.Attachment, path string) string {
	if att.Name != "" {
		return att.Name
	}
	return filepath.Base(path)
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}
