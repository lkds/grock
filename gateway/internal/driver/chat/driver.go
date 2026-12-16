// Package chat implements a lightweight direct-chat driver that speaks to a
// locally deployed OpenAI-compatible model endpoint (no agent CLI involved).
// It plugs into the same session/composer/streaming UI as the AGY, Codex and
// Qoder drivers, appearing as a peer "CHAT" mode.
package chat

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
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
	"time"

	"grock/gateway/internal/driver"
)

const (
	ConfigModel        = "model"
	ConfigThoughtLevel = "thought_level"

	ThoughtAuto = "auto"
	ThoughtOff  = "off"

	maxHistoryMessages = 60
	maxHistoryChars    = 48000
	maxResponseBytes   = 64 << 10
	capsCacheTTL       = 30 * time.Second

	maxAttachmentImages     = 4
	maxAttachmentImageBytes = 10 << 20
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
	APIKey  string `json:"-"`
	// Source is "deploy" for Colab deployments and "external" for
	// user-configured third-party OpenAI-compatible APIs.
	Source string `json:"source,omitempty"`
	// ImageDetail is the OpenAI image_url.detail hint for external providers
	// ("low" | "high" | "original"); empty means provider default.
	ImageDetail string `json:"-"`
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
	Thought  string    `json:"thought,omitempty"`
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

	capsMu    sync.Mutex
	capsCache map[string]reasoningCaps
}

type reasoningCaps struct {
	supportsEffort bool
	levels         []string
	fetchedAt      time.Time
}

// New returns a chat driver.
func New(cfg Config) *Driver {
	if cfg.Logger == nil {
		cfg.Logger = log.New(io.Discard, "", 0)
	}
	return &Driver{
		cfg:       cfg,
		sessions:  make(map[string]*sessionData),
		cancels:   make(map[string]context.CancelFunc),
		capsCache: make(map[string]reasoningCaps),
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

func (d *Driver) buildConfigOptions(currentModel, currentThought string) json.RawMessage {
	targets := d.listTargets()
	choices := make([]map[string]any, 0, len(targets))
	validModel := ""
	var selected Target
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
		if t.ID == currentModel {
			validModel = t.ID
			selected = t
		}
	}
	if validModel == "" && len(targets) > 0 {
		validModel = targets[0].ID
		selected = targets[0]
	}
	opts := []map[string]any{{
		"id":           ConfigModel,
		"name":         "Model",
		"category":     ConfigModel,
		"type":         "select",
		"currentValue": validModel,
		"options":      choices,
	}}
	// Thinking-level control is model-specific (llama-server template / vLLM
	// chat_template_kwargs); third-party APIs only get the plain chat modes.
	if len(targets) > 0 && selected.Source != "external" {
		thoughtChoices := d.thoughtChoicesFor(selected)
		thought := d.clampThought(selected, currentThought)
		opts = append(opts, map[string]any{
			"id":           ConfigThoughtLevel,
			"name":         "Thinking Level",
			"category":     ConfigThoughtLevel,
			"type":         "select",
			"currentValue": thought,
			"options":      thoughtChoices,
		})
	}
	raw, err := json.Marshal(opts)
	if err != nil {
		return json.RawMessage(`[]`)
	}
	return raw
}

// thoughtChoicesFor exposes an "auto/off" switch on every deployment and, when
// the served chat template advertises reasoning-effort levels (e.g. Qwen4
// supports low/high/xhigh), adds those levels too.
func (d *Driver) thoughtChoicesFor(target Target) []map[string]any {
	choices := []map[string]any{
		{"value": ThoughtAuto, "name": "自动（默认）", "description": "使用模型默认的思考行为"},
		{"value": ThoughtOff, "name": "关闭思考", "description": "跳过思考过程，直接回答（更快）"},
	}
	caps := d.reasoningCaps(target)
	if caps.supportsEffort {
		labels := map[string]string{
			"minimal": "极简",
			"low":     "低",
			"medium":  "中",
			"high":    "高",
			"xhigh":   "极高",
			"max":     "最大",
		}
		for _, lv := range caps.levels {
			label := labels[lv]
			if label == "" {
				label = lv
			}
			choices = append(choices, map[string]any{
				"value":       lv,
				"name":        label,
				"description": "推理强度：" + lv,
			})
		}
	}
	return choices
}

// clampThought returns a valid thought value for the target.
func (d *Driver) clampThought(target Target, want string) string {
	v := strings.ToLower(strings.TrimSpace(want))
	if v == "" || v == ThoughtAuto || v == "default" {
		return ThoughtAuto
	}
	if v == ThoughtOff || v == "none" {
		return ThoughtOff
	}
	caps := d.reasoningCaps(target)
	if caps.supportsEffort {
		for _, lv := range caps.levels {
			if lv == v {
				return v
			}
		}
	}
	return ThoughtAuto
}

// reasoningCaps queries llama-server's /props chat_template_caps once per TTL.
// vLLM endpoints (no /props) fall back to auto/off only.
func (d *Driver) reasoningCaps(target Target) reasoningCaps {
	if target.Source == "external" {
		return reasoningCaps{}
	}
	root := strings.TrimSuffix(strings.TrimRight(target.BaseURL, "/"), "/v1")
	if root == "" {
		return reasoningCaps{}
	}
	d.capsMu.Lock()
	if c, ok := d.capsCache[root]; ok && time.Since(c.fetchedAt) < capsCacheTTL {
		d.capsMu.Unlock()
		return c
	}
	d.capsMu.Unlock()

	caps := reasoningCaps{fetchedAt: time.Now()}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"/props", nil)
	if err == nil {
		client := d.cfg.HTTPClient
		if client == nil {
			client = &http.Client{Timeout: 2 * time.Second}
		}
		if resp, err := client.Do(req); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var props struct {
					ChatTemplateCaps struct {
						SupportsReasoningEffort bool     `json:"supports_reasoning_effort"`
						ReasoningEffortLevels   []string `json:"reasoning_effort_levels"`
					} `json:"chat_template_caps"`
				}
				if json.NewDecoder(io.LimitReader(resp.Body, 512<<10)).Decode(&props) == nil {
					caps.supportsEffort = props.ChatTemplateCaps.SupportsReasoningEffort
					for _, lv := range props.ChatTemplateCaps.ReasoningEffortLevels {
						if lv = strings.ToLower(strings.TrimSpace(lv)); lv != "" {
							caps.levels = append(caps.levels, lv)
						}
					}
				}
			}
		}
	}
	d.capsMu.Lock()
	d.capsCache[root] = caps
	d.capsMu.Unlock()
	return caps
}

// DefaultConfigOptions implements driver.DefaultConfigProvider.
func (d *Driver) DefaultConfigOptions(ctx context.Context) (json.RawMessage, error) {
	return d.buildConfigOptions("", ""), nil
}

// ConfigOptionsFor implements driver.DynamicConfigProvider so the model picker
// can be refreshed without recreating the session.
func (d *Driver) ConfigOptionsFor(ctx context.Context, query driver.ConfigOptionsQuery) (json.RawMessage, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return d.buildConfigOptions("", ""), nil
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
		ConfigOptions:   d.buildConfigOptions(model, ThoughtAuto),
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
	model, thought := sess.Model, sess.Thought
	d.mu.Unlock()
	return &driver.SessionInitResult{
		NativeSessionID: id,
		ConfigOptions:   d.buildConfigOptions(model, thought),
	}, nil
}

// SetConfigOption implements driver.AgentDriver (model + thinking level).
func (d *Driver) SetConfigOption(ctx context.Context, nativeSessionID, configID, value string) (json.RawMessage, error) {
	cfgID := strings.ToLower(strings.TrimSpace(configID))
	val := strings.TrimSpace(value)
	switch cfgID {
	case ConfigModel, "model_id":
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
		model, thought := sess.Model, sess.Thought
		d.saveStateLocked()
		d.mu.Unlock()
		return d.buildConfigOptions(model, thought), nil
	case ConfigThoughtLevel, "reasoning_effort", "thought":
		d.mu.Lock()
		d.loadStateLocked()
		sess, ok := d.sessions[nativeSessionID]
		if !ok {
			sess = &sessionData{}
			d.sessions[nativeSessionID] = sess
		}
		model := sess.Model
		d.mu.Unlock()
		target, ok := d.findTarget(model)
		if !ok {
			if targets := d.listTargets(); len(targets) > 0 {
				target = targets[0]
			}
		}
		thought := d.clampThought(target, val)
		d.mu.Lock()
		d.loadStateLocked()
		sess = d.sessions[nativeSessionID]
		if sess == nil {
			sess = &sessionData{}
			d.sessions[nativeSessionID] = sess
		}
		sess.Thought = thought
		d.saveStateLocked()
		d.mu.Unlock()
		return d.buildConfigOptions(model, thought), nil
	default:
		return nil, fmt.Errorf("chat: unsupported config option %q", configID)
	}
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
	rawText := strings.TrimSpace(input.Text)
	if rawText == "" && len(input.Attachments) == 0 {
		return driver.ErrEmptyPrompt
	}
	// Text-only history entry (images are sent on this turn only).
	historyText := rawText
	if historyText == "" {
		historyText = "请查看以下图片。"
	}
	for _, att := range input.Attachments {
		if !strings.HasPrefix(attachmentMime(att), "image/") {
			continue
		}
		if name := strings.TrimSpace(att.Name); name != "" {
			historyText += "\n[图片: " + name + "]"
		} else {
			historyText += "\n[图片]"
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
	thought := sess.Thought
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
	imageDetail := ""
	if target.Source == "external" {
		imageDetail = strings.TrimSpace(target.ImageDetail)
	}
	userContent, cerr := buildUserContent(rawText, input.Attachments, imageDetail)
	if cerr != nil {
		return cerr
	}
	history = append(history, message{Role: "user", Content: historyText})
	trimmed := trimHistory(history)
	apiMessages := make([]any, 0, len(trimmed))
	for i, m := range trimmed {
		if i == len(trimmed)-1 && m.Role == "user" {
			apiMessages = append(apiMessages, map[string]any{"role": "user", "content": userContent})
			continue
		}
		apiMessages = append(apiMessages, m)
	}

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
		"messages": apiMessages,
		"stream":   true,
	}
	if target.Source != "external" {
		switch strings.ToLower(strings.TrimSpace(thought)) {
		case "", ThoughtAuto, "default":
			// model default thinking behavior
		case ThoughtOff, "none":
			payload["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
		default:
			payload["reasoning_effort"] = strings.ToLower(strings.TrimSpace(thought))
		}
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
	if key := strings.TrimSpace(target.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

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

// ---- multimodal helpers ---------------------------------------------------

// attachmentMime resolves an uploaded attachment's MIME type, falling back to
// its file extension when the browser sent application/octet-stream.
func attachmentMime(att driver.Attachment) string {
	if m := strings.ToLower(strings.TrimSpace(att.MimeType)); m != "" && m != "application/octet-stream" {
		return m
	}
	switch strings.ToLower(filepath.Ext(att.Path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	}
	return ""
}

// buildUserContent renders the user turn as plain text or, when image
// attachments are present, as OpenAI-compatible multimodal content parts
// (text + image_url data URLs). Text-only attachments are noted inline.
func buildUserContent(text string, attachments []driver.Attachment, imageDetail string) (any, error) {
	var images []driver.Attachment
	var notes []string
	for _, att := range attachments {
		if strings.HasPrefix(attachmentMime(att), "image/") {
			images = append(images, att)
			continue
		}
		name := strings.TrimSpace(att.Name)
		if name == "" {
			name = filepath.Base(att.Path)
		}
		if name != "" {
			notes = append(notes, "[附件: "+name+"]")
		}
	}
	if len(images) == 0 {
		clean := strings.TrimSpace(text)
		if len(notes) > 0 {
			if clean != "" {
				clean += "\n\n"
			}
			clean += strings.Join(notes, "\n")
		}
		return clean, nil
	}
	if len(images) > maxAttachmentImages {
		return nil, fmt.Errorf("chat: 一次最多发送 %d 张图片", maxAttachmentImages)
	}
	parts := make([]map[string]any, 0, len(images)+2)
	if strings.TrimSpace(text) != "" {
		parts = append(parts, map[string]any{"type": "text", "text": text})
	}
	for _, img := range images {
		data, err := os.ReadFile(img.Path)
		if err != nil {
			return nil, fmt.Errorf("chat: 读取图片附件失败（%s）: %w", img.Name, err)
		}
		if len(data) == 0 {
			return nil, fmt.Errorf("chat: 图片附件为空（%s）", img.Name)
		}
		if len(data) > maxAttachmentImageBytes {
			return nil, fmt.Errorf("chat: 图片 %s 超过 10MB 上限", img.Name)
		}
		dataURL := "data:" + attachmentMime(img) + ";base64," + base64.StdEncoding.EncodeToString(data)
		imageObj := map[string]any{"url": dataURL}
		// OpenAI-compatible detail hint: low = fewer tokens, high = finer detail,
		// original = full resolution when supported. "auto" / empty = omit the
		// field so the provider applies its own default.
		if d := strings.ToLower(strings.TrimSpace(imageDetail)); d != "" && d != "auto" {
			imageObj["detail"] = d
		}
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": imageObj,
		})
	}
	if len(notes) > 0 {
		parts = append(parts, map[string]any{"type": "text", "text": strings.Join(notes, "\n")})
	}
	return parts, nil
}
