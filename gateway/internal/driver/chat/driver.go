// Package chat implements a lightweight direct-chat driver that speaks to a
// locally deployed OpenAI-compatible model endpoint (no agent CLI involved).
// It plugs into the same session/composer/streaming UI as the AGY, Codex and
// Qoder drivers, appearing as a peer "CHAT" mode.
package chat

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"grock/gateway/internal/driver"
)

const (
	ConfigModel = "model"

	maxHistoryMessages = 60
	maxHistoryChars    = 48000
	maxResponseBytes   = 64 << 10
)

// Target describes one ready local model deployment that chat sessions can
// talk to. It is supplied dynamically by the gateway's deployment manager.
type Target struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	ModelID string `json:"modelId"`
	BaseURL string `json:"baseUrl"`
	GPUType string `json:"gpuType,omitempty"`
	Status  string `json:"status,omitempty"`
}

// Config configures the chat driver.
type Config struct {
	// StatePath persists per-session conversation history and model selection.
	// Empty keeps everything in memory.
	StatePath string
	// Logger receives diagnostics; nil discards.
	Logger *log.Logger
	// HTTPClient overrides the client used for streaming chat completions.
	HTTPClient *http.Client
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type sessionData struct {
	Messages []message `json:"messages"`
	Model    string    `json:"model,omitempty"`
}

type stateFile struct {
	Sessions map[string]*sessionData `json:"sessions"`
}

// Driver is the direct-chat implementation of driver.AgentDriver.
type Driver struct {
	cfg Config

	mu       sync.Mutex
	targets  func() []Target
	sessions map[string]*sessionData
	cancels  map[string]context.CancelFunc
	loaded   bool
	closed   bool
}

// New returns a chat driver.
func New(cfg Config) *Driver {
	if cfg.Logger == nil {
		cfg.Logger = log.New(io.Discard, "", 0)
	}
	return &Driver{
		cfg:      cfg,
		sessions: make(map[string]*sessionData),
		cancels:  make(map[string]context.CancelFunc),
	}
}

// SetTargetsFunc wires the driver to the current list of ready deployments.
func (d *Driver) SetTargetsFunc(fn func() []Target) {
	d.mu.Lock()
	d.targets = fn
	d.mu.Unlock()
}

// Info implements driver.AgentDriver.
func (d *Driver) Info() driver.DriverInfo {
	return driver.DriverInfo{
		ID:        "chat",
		Name:      "Chat (本地模型)",
		Protocol:  "openai-chat",
		Available: true,
		Capabilities: driver.DriverCapabilities{
			InteractivePermissions: false,
			SupportsCancel:         true,
			SupportsResume:         true,
			SupportsImages:         false,
			SupportsConfigOptions:  true,
		},
	}
}

// Start implements driver.AgentDriver.
func (d *Driver) Start(ctx context.Context) error { return nil }

// Stop implements driver.AgentDriver.
func (d *Driver) Stop() error {
	d.mu.Lock()
	d.closed = true
	for id, cancel := range d.cancels {
		cancel()
		delete(d.cancels, id)
	}
	d.mu.Unlock()
	return nil
}

func (d *Driver) listTargets() []Target {
	d.mu.Lock()
	fn := d.targets
	d.mu.Unlock()
	if fn == nil {
		return nil
	}
	src := fn()
	out := make([]Target, 0, len(src))
	for _, t := range src {
		if strings.TrimSpace(t.ID) == "" || strings.TrimSpace(t.BaseURL) == "" {
			continue
		}
		out = append(out, t)
	}
	return out
}

func (d *Driver) findTarget(id string) (Target, bool) {
	for _, t := range d.listTargets() {
		if t.ID == id {
			return t, true
		}
	}
	return Target{}, false
}

func (d *Driver) buildConfigOptions(current string) json.RawMessage {
	targets := d.listTargets()
	choices := make([]map[string]any, 0, len(targets))
	valid := ""
	for _, t := range targets {
		label := strings.TrimSpace(t.Name)
		if label == "" {
			label = t.ModelID
		}
		if t.GPUType != "" {
			label += " · " + t.GPUType
		}
		desc := t.ModelID
		choices = append(choices, map[string]any{
			"value":       t.ID,
			"name":        label,
			"description": desc,
		})
		if t.ID == current {
			valid = t.ID
		}
	}
	if valid == "" && len(targets) > 0 {
		valid = targets[0].ID
	}
	opts := []map[string]any{{
		"id":           ConfigModel,
		"name":         "Model",
		"category":     ConfigModel,
		"type":         "select",
		"currentValue": valid,
		"options":      choices,
	}}
	raw, err := json.Marshal(opts)
	if err != nil {
		return json.RawMessage(`[]`)
	}
	return raw
}

// DefaultConfigOptions implements driver.DefaultConfigProvider.
func (d *Driver) DefaultConfigOptions(ctx context.Context) (json.RawMessage, error) {
	return d.buildConfigOptions(""), nil
}

// ConfigOptionsFor implements driver.DynamicConfigProvider so the model picker
// can be refreshed without recreating the session.
func (d *Driver) ConfigOptionsFor(ctx context.Context, query driver.ConfigOptionsQuery) (json.RawMessage, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return d.buildConfigOptions(""), nil
}

func newNativeID() string {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("chat_%d", os.Getpid())
	}
	return "chat_" + hex.EncodeToString(b[:])
}

// NewSession implements driver.AgentDriver.
func (d *Driver) NewSession(ctx context.Context, cwd string, opts map[string]any) (*driver.SessionInitResult, error) {
	id := newNativeID()
	targets := d.listTargets()
	model := ""
	if len(targets) > 0 {
		model = targets[0].ID
	}
	d.mu.Lock()
	d.loadStateLocked()
	d.sessions[id] = &sessionData{Model: model}
	d.saveStateLocked()
	d.mu.Unlock()
	return &driver.SessionInitResult{
		NativeSessionID: id,
		ConfigOptions:   d.buildConfigOptions(model),
	}, nil
}

// LoadSession implements driver.AgentDriver.
func (d *Driver) LoadSession(ctx context.Context, nativeSessionID, cwd string) (*driver.SessionInitResult, error) {
	id := strings.TrimSpace(nativeSessionID)
	if id == "" {
		return nil, driver.ErrSessionNotFound
	}
	d.mu.Lock()
	d.loadStateLocked()
	sess, ok := d.sessions[id]
	if !ok {
		sess = &sessionData{}
		d.sessions[id] = sess
		d.saveStateLocked()
	}
	model := sess.Model
	d.mu.Unlock()
	return &driver.SessionInitResult{
		NativeSessionID: id,
		ConfigOptions:   d.buildConfigOptions(model),
	}, nil
}

// SetConfigOption implements driver.AgentDriver (only the model selector).
func (d *Driver) SetConfigOption(ctx context.Context, nativeSessionID, configID, value string) (json.RawMessage, error) {
	cfgID := strings.ToLower(strings.TrimSpace(configID))
	if cfgID != ConfigModel && cfgID != "model_id" {
		return nil, fmt.Errorf("chat: unsupported config option %q", configID)
	}
	val := strings.TrimSpace(value)
	if val != "" {
		if _, ok := d.findTarget(val); !ok {
			return nil, fmt.Errorf("chat: unknown model %q (no ready deployment)", val)
		}
	}
	d.mu.Lock()
	d.loadStateLocked()
	sess, ok := d.sessions[nativeSessionID]
	if !ok {
		sess = &sessionData{}
		d.sessions[nativeSessionID] = sess
	}
	sess.Model = val
	d.saveStateLocked()
	d.mu.Unlock()
	return d.buildConfigOptions(val), nil
}

// RespondPermission implements driver.AgentDriver (chat has no permissions).
func (d *Driver) RespondPermission(ctx context.Context, nativeSessionID string, rpcID json.RawMessage, optionID string, cancelled bool) error {
	return driver.ErrPermissionNotFound
}

// Cancel implements driver.AgentDriver.
func (d *Driver) Cancel(ctx context.Context, nativeSessionID string) error {
	d.mu.Lock()
	cancel := d.cancels[nativeSessionID]
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// Prompt implements driver.AgentDriver: one streaming OpenAI chat completion.
func (d *Driver) Prompt(ctx context.Context, nativeSessionID string, cwd string, input driver.PromptInput, emit func(driver.UnifiedEvent)) error {
	if emit == nil {
		emit = func(driver.UnifiedEvent) {}
	}
	text := strings.TrimSpace(input.Text)
	if text == "" && len(input.Attachments) == 0 {
		return driver.ErrEmptyPrompt
	}
	if text == "" {
		text = "请查看以下附件。"
	}
	for _, att := range input.Attachments {
		if name := strings.TrimSpace(att.Name); name != "" {
			text += "\n\n[附件: " + name + "]"
		}
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return driver.ErrDriverClosed
	}
	d.loadStateLocked()
	sess, ok := d.sessions[nativeSessionID]
	if !ok {
		sess = &sessionData{}
		d.sessions[nativeSessionID] = sess
	}
	modelID := sess.Model
	history := append([]message(nil), sess.Messages...)
	d.mu.Unlock()

	targets := d.listTargets()
	if len(targets) == 0 {
		return errors.New("暂无就绪的本地模型，请先在「模型」页部署一个模型")
	}
	target, found := d.findTarget(modelID)
	if !found {
		target = targets[0]
	}
	history = append(history, message{Role: "user", Content: text})
	trimmed := trimHistory(history)

	reqCtx, cancel := context.WithCancel(ctx)
	d.mu.Lock()
	d.cancels[nativeSessionID] = cancel
	d.mu.Unlock()
	defer func() {
		cancel()
		d.mu.Lock()
		delete(d.cancels, nativeSessionID)
		d.mu.Unlock()
	}()

	payload := map[string]any{
		"model":    target.ModelID,
		"messages": trimmed,
		"stream":   true,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, strings.TrimRight(target.BaseURL, "/")+"/chat/completions", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	client := d.cfg.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		if reqCtx.Err() != nil {
			emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "cancelled"}))
			return nil
		}
		return fmt.Errorf("chat: 请求模型失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return fmt.Errorf("chat: 模型返回错误: %s", msg)
	}

	var content, reasoning strings.Builder
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		for _, ch := range chunk.Choices {
			reason := ch.Delta.ReasoningContent
			if reason == "" {
				reason = ch.Delta.Reasoning
			}
			if reason != "" {
				reasoning.WriteString(reason)
				emit(driver.Event(driver.KindThoughtDelta, map[string]string{"text": reason}))
			}
			if ch.Delta.Content != "" {
				content.WriteString(ch.Delta.Content)
				emit(driver.Event(driver.KindTextDelta, map[string]string{"text": ch.Delta.Content}))
			}
		}
	}
	if err := scanner.Err(); err != nil {
		if reqCtx.Err() != nil {
			emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "cancelled"}))
			return nil
		}
		return fmt.Errorf("chat: 读取模型响应失败: %w", err)
	}
	if reqCtx.Err() != nil {
		emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "cancelled"}))
		return nil
	}

	reply := strings.TrimSpace(content.String())
	if reply != "" || len(trimmed) > 0 {
		d.mu.Lock()
		d.loadStateLocked()
		sess := d.sessions[nativeSessionID]
		if sess == nil {
			sess = &sessionData{}
			d.sessions[nativeSessionID] = sess
		}
		sess.Model = target.ID
		sess.Messages = trimHistory(append(trimmed, message{Role: "assistant", Content: reply}))
		d.saveStateLocked()
		d.mu.Unlock()
	}
	emit(driver.Event(driver.KindTurnDone, map[string]any{"stopReason": "end_turn"}))
	return nil
}

// trimHistory caps conversation history so requests stay inside the deployed
// model's configured context window while always keeping the newest turn.
func trimHistory(msgs []message) []message {
	if len(msgs) == 0 {
		return msgs
	}
	start := 0
	if len(msgs) > maxHistoryMessages {
		start = len(msgs) - maxHistoryMessages
	}
	total := 0
	for i := len(msgs) - 1; i >= start; i-- {
		total += len(msgs[i].Content) + 16
		if total > maxHistoryChars && i < len(msgs)-1 {
			start = i + 1
			break
		}
	}
	return append([]message(nil), msgs[start:]...)
}

// ---- state persistence ----------------------------------------------------

func (d *Driver) loadStateLocked() {
	if d.loaded {
		return
	}
	d.loaded = true
	path := strings.TrimSpace(d.cfg.StatePath)
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return
	}
	var doc stateFile
	if json.Unmarshal(data, &doc) != nil || doc.Sessions == nil {
		return
	}
	for id, sess := range doc.Sessions {
		if id == "" || sess == nil {
			continue
		}
		d.sessions[id] = sess
	}
}

func (d *Driver) saveStateLocked() {
	path := strings.TrimSpace(d.cfg.StatePath)
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		d.cfg.Logger.Printf("chat: mkdir state dir: %v", err)
		return
	}
	raw, err := json.Marshal(stateFile{Sessions: d.sessions})
	if err != nil {
		d.cfg.Logger.Printf("chat: marshal state: %v", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		d.cfg.Logger.Printf("chat: write state: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		d.cfg.Logger.Printf("chat: rename state: %v", err)
	}
}
