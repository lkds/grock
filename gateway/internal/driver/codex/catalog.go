package codex

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"grock/gateway/internal/driver"
)

// Standard config option ids exposed by the Codex driver. They match the agy
// (ACP) driver so the mobile UI can render one uniform config surface.
const (
	ConfigProvider     = "provider"
	ConfigModel        = "model"
	ConfigThoughtLevel = "thought_level"
	ConfigMode         = "mode"

	ModeFullAuto       = "full-auto"
	ModeWorkspaceWrite = "workspace-write"
	ModeReadOnly       = "read-only"

	defaultRemoteModelsTTL = 5 * time.Minute
	failedRemoteModelsTTL  = 30 * time.Second
	remoteFetchTimeout     = 4 * time.Second
	maxRemoteModelsBytes   = 2 << 20
)

// thoughtLevels is the fixed reasoning ladder advertised by Codex.
var thoughtLevels = []string{"low", "medium", "high", "xhigh"}

type reasoningLevel struct {
	Effort      string `json:"effort"`
	Description string `json:"description"`
}

type catalogModel struct {
	Slug                  string           `json:"slug"`
	DisplayName           string           `json:"display_name"`
	Description           string           `json:"description"`
	DefaultReasoningLevel string           `json:"default_reasoning_level"`
	SupportedLevels       []reasoningLevel `json:"supported_reasoning_levels"`
	Visibility            string           `json:"visibility"`
}

type modelCatalog struct {
	Models []catalogModel `json:"models"`
}

// modelSpec is the normalized catalog entry used to build configOptions.
type modelSpec struct {
	Slug        string
	DisplayName string
	Description string
	Default     string
	// Levels optionally restricts supported reasoning effort levels (e.g.
	// Qwen4 supports low/high/xhigh only). Empty means the default ladder.
	Levels []string
}

// providerSpec describes one `[model_providers.<id>]` section in Codex's
// config.toml.
type providerSpec struct {
	ID                 string
	Name               string
	BaseURL            string
	WireAPI            string
	BearerToken        string
	EnvKey             string
	RequiresOpenAIAuth bool
	// Extra marks providers coming from Grock's deployment feed; they are
	// passed to `codex exec` via -c overrides instead of config.toml.
	Extra bool
}

// codexTOMLConfig captures the subset of ~/.codex/config.toml Grock needs.
type codexTOMLConfig struct {
	Model           string
	ModelProvider   string
	ReasoningEffort string
	CatalogJSON     string
	Providers       []providerSpec
}

type remoteModelCacheEntry struct {
	models    []string
	ok        bool
	expiresAt time.Time
}

type resolvedCatalog struct {
	providers       []providerSpec
	defaultProvider string
	activeProvider  string
	models          []modelSpec
	defaultModel    string
	defaultThought  string
}

type sessionPrefs struct {
	Provider     string `json:"provider,omitempty"`
	Model        string `json:"model,omitempty"`
	ThoughtLevel string `json:"thoughtLevel,omitempty"`
	Mode         string `json:"mode,omitempty"`
}

type configChoice struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type configOption struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Category     string         `json:"category"`
	Type         string         `json:"type"`
	CurrentValue string         `json:"currentValue"`
	Options      []configChoice `json:"options"`
}

// builtinModels is the graceful fallback when model-catalog.local.json is
// missing or unreadable and no remote provider model list is available.
func builtinModels() []modelSpec {
	return []modelSpec{
		{Slug: "auto", DisplayName: "Auto", Description: "DashScope 自动选择模型", Default: "medium"},
		{Slug: "deepseek-v4.1-flash-1017", DisplayName: "DeepSeek V4.1 Flash", Description: "快速通用推理", Default: "medium"},
		{Slug: "qwen4-max", DisplayName: "Qwen 4 Max", Description: "旗舰通用模型", Default: "high"},
		{Slug: "qwen3.8-max", DisplayName: "Qwen 3.8 Max", Description: "深度推理模型", Default: "xhigh"},
		{Slug: "qwen3.8-flash", DisplayName: "Qwen 3.8 Flash", Description: "低延迟模型", Default: "medium"},
		{Slug: "glm-5.3", DisplayName: "GLM 5.3", Description: "智谱通用模型", Default: "high"},
	}
}

// codexHomeDir resolves the Codex home used for default catalog/config paths.
// CODEX_HOME wins; otherwise $HOME/.codex, falling back to /root/.codex.
func codexHomeDir() string {
	if home := strings.TrimSpace(os.Getenv("CODEX_HOME")); home != "" {
		return home
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".codex")
	}
	return "/root/.codex"
}

func defaultCatalogPath() string    { return filepath.Join(codexHomeDir(), "model-catalog.local.json") }
func defaultConfigTOMLPath() string { return filepath.Join(codexHomeDir(), "config.toml") }
func defaultStatePath() string      { return filepath.Join(codexHomeDir(), "grock-session-config.json") }

// readModelCatalog parses model-catalog.local.json. A missing or malformed
// file yields the built-in fallback list (never an error).
func readModelCatalog(path string) ([]modelSpec, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var cat modelCatalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return nil, false
	}
	out := make([]modelSpec, 0, len(cat.Models))
	for _, m := range cat.Models {
		slug := strings.TrimSpace(m.Slug)
		if slug == "" || strings.EqualFold(m.Visibility, "hidden") {
			continue
		}
		name := strings.TrimSpace(m.DisplayName)
		if name == "" {
			name = slug
		}
		def := strings.ToLower(strings.TrimSpace(m.DefaultReasoningLevel))
		if def == "" {
			def = "medium"
		}
		out = append(out, modelSpec{Slug: slug, DisplayName: name, Description: strings.TrimSpace(m.Description), Default: def})
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func stripTOMLComment(s string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if quote != 0 {
			if c == '\\' && quote == '"' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' {
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

func unquoteTOMLValue(val string) string {
	val = stripTOMLComment(val)
	if len(val) >= 2 {
		if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
			return val[1 : len(val)-1]
		}
	}
	return val
}

// parseCodexConfig extracts top-level defaults and `[model_providers.<id>]`
// sections from Codex's config.toml while keeping zero external dependencies.
func parseCodexConfig(data []byte) codexTOMLConfig {
	var cfg codexTOMLConfig
	var rawOrder []string
	rawProviders := make(map[string]*providerSpec)

	section := ""
	currentProvider := ""

	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			hdr := stripTOMLComment(line)
			if strings.HasPrefix(hdr, "[[") {
				section = hdr
				currentProvider = ""
				continue
			}
			if !strings.HasSuffix(hdr, "]") {
				section = hdr
				currentProvider = ""
				continue
			}
			table := strings.TrimSpace(hdr[1 : len(hdr)-1])
			section = table
			currentProvider = ""
			if strings.HasPrefix(table, "model_providers.") {
				id := strings.TrimSpace(strings.TrimPrefix(table, "model_providers."))
				id = unquoteTOMLValue(id)
				// Ignore nested sub-tables like [model_providers.foo.http_headers].
				if id != "" && !strings.Contains(id, ".") {
					currentProvider = id
					if _, exists := rawProviders[id]; !exists {
						rawOrder = append(rawOrder, id)
						rawProviders[id] = &providerSpec{ID: id}
					}
				}
			}
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := unquoteTOMLValue(strings.TrimSpace(line[eq+1:]))
		if key == "" {
			continue
		}
		if section == "" {
			switch key {
			case "model":
				cfg.Model = val
			case "model_provider":
				cfg.ModelProvider = val
			case "model_reasoning_effort":
				cfg.ReasoningEffort = val
			case "model_catalog_json":
				cfg.CatalogJSON = val
			}
			continue
		}
		if currentProvider != "" {
			p := rawProviders[currentProvider]
			switch key {
			case "name":
				p.Name = val
			case "base_url":
				p.BaseURL = val
			case "wire_api":
				p.WireAPI = val
			case "experimental_bearer_token":
				p.BearerToken = val
			case "env_key":
				p.EnvKey = val
			case "requires_openai_auth":
				p.RequiresOpenAIAuth = strings.EqualFold(strings.TrimSpace(val), "true")
			}
		}
	}

	for _, id := range rawOrder {
		p := rawProviders[id]
		// Only advertise real providers configured with a base_url; this ignores
		// stub tables (e.g. test fixtures with `[model_providers.x]`) cleanly.
		if strings.TrimSpace(p.BaseURL) == "" {
			continue
		}
		if strings.TrimSpace(p.Name) == "" {
			p.Name = p.ID
		}
		cfg.Providers = append(cfg.Providers, *p)
	}
	return cfg
}

func readCodexConfig(path string) codexTOMLConfig {
	data, err := os.ReadFile(path)
	if err != nil {
		return codexTOMLConfig{}
	}
	return parseCodexConfig(data)
}

func findProvider(providers []providerSpec, id string) (providerSpec, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return providerSpec{}, false
	}
	for _, p := range providers {
		if p.ID == id {
			return p, true
		}
	}
	for _, p := range providers {
		if strings.EqualFold(p.ID, id) {
			return p, true
		}
	}
	return providerSpec{}, false
}

// isCodexChatModel filters out obvious non-coding media/embedding/rerank models
// from OpenAI-compatible `/models` responses so Codex's picker stays focused on
// chat & reasoning models while automatically picking up newly released LLMs.
func isCodexChatModel(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	if low == "" {
		return false
	}
	excludedTokens := []string{
		"-image", "image-", "dall-e", "flux", "cogview", "sdxl", "stable-diffusion",
		"-video", "video-", "happyhorse", "happywan", "-t2v", "-i2v", "-r2v", "sora", "kling", "vidu", "cogvideo",
		"-audio", "audio-", "-asr", "-tts", "-realtime", "whisper", "cosyvoice", "paraformer", "sensevoice", "sambert", "speech",
		"embedding", "rerank", "moderation", "decision-model", "-ocr", "ocr-", "-mt-", "translate",
	}
	for _, tok := range excludedTokens {
		if strings.Contains(low, tok) {
			return false
		}
	}
	return true
}

func (d *Driver) providerBearerToken(p providerSpec) string {
	if tok := strings.TrimSpace(p.BearerToken); tok != "" {
		return tok
	}
	envKey := strings.TrimSpace(p.EnvKey)
	if envKey == "" {
		return ""
	}
	if d.cfg.Env != nil {
		prefix := envKey + "="
		for _, kv := range d.cfg.Env {
			if strings.HasPrefix(kv, prefix) {
				return strings.TrimSpace(strings.TrimPrefix(kv, prefix))
			}
		}
		return ""
	}
	return strings.TrimSpace(os.Getenv(envKey))
}

func (d *Driver) remoteTTL() time.Duration {
	if d.cfg.RemoteModelsTTL > 0 {
		return d.cfg.RemoteModelsTTL
	}
	return defaultRemoteModelsTTL
}

func (d *Driver) httpClient() *http.Client {
	if d.cfg.HTTPClient != nil {
		return d.cfg.HTTPClient
	}
	return &http.Client{Timeout: remoteFetchTimeout}
}

// fetchRemoteModels queries `{base_url}/models` for the given provider with an
// in-memory TTL cache. Failures never abort session operations; callers fall
// back to the local model catalog.
func (d *Driver) fetchRemoteModels(ctx context.Context, p providerSpec, forceRefresh bool) ([]string, bool) {
	if d.cfg.DisableRemoteModels || strings.TrimSpace(p.BaseURL) == "" {
		return nil, false
	}
	cacheKey := p.ID + "|" + strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	now := time.Now()
	if !forceRefresh {
		d.remoteMu.Lock()
		entry, found := d.remoteCache[cacheKey]
		d.remoteMu.Unlock()
		if found && now.Before(entry.expiresAt) {
			if !entry.ok {
				return nil, false
			}
			cp := append([]string(nil), entry.models...)
			return cp, true
		}
	}

	models, err := d.doFetchRemoteModels(ctx, p)
	if err != nil {
		d.cfg.Logger.Printf("codex: fetch remote models for %s (%s): %v", p.ID, p.BaseURL, err)
		d.remoteMu.Lock()
		if d.remoteCache == nil {
			d.remoteCache = make(map[string]remoteModelCacheEntry)
		}
		// Keep previous successful list if we have one and this was not a
		// forced refresh, otherwise short negative cache to avoid blocking.
		if prev, ok := d.remoteCache[cacheKey]; ok && prev.ok && len(prev.models) > 0 && !forceRefresh {
			prev.expiresAt = now.Add(failedRemoteModelsTTL)
			d.remoteCache[cacheKey] = prev
			cp := append([]string(nil), prev.models...)
			d.remoteMu.Unlock()
			return cp, true
		}
		d.remoteCache[cacheKey] = remoteModelCacheEntry{
			ok:        false,
			expiresAt: now.Add(failedRemoteModelsTTL),
		}
		d.remoteMu.Unlock()
		return nil, false
	}

	d.remoteMu.Lock()
	if d.remoteCache == nil {
		d.remoteCache = make(map[string]remoteModelCacheEntry)
	}
	d.remoteCache[cacheKey] = remoteModelCacheEntry{
		models:    append([]string(nil), models...),
		ok:        true,
		expiresAt: now.Add(d.remoteTTL()),
	}
	d.remoteMu.Unlock()
	return models, true
}

func (d *Driver) doFetchRemoteModels(ctx context.Context, p providerSpec) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, remoteFetchTimeout)
	defer cancel()

	endpoint := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/") + "/models"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if tok := d.providerBearerToken(p); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := d.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteModelsBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(payload.Data))
	out := make([]string, 0, len(payload.Data))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" || seen[id] || !isCodexChatModel(id) {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no chat models returned by %s", endpoint)
	}
	return out, nil
}

// mergeProviderModels combines remote `/models` results with local catalog
// metadata so newly released provider models appear automatically while local
// display names and default reasoning levels are preserved.
func mergeProviderModels(p *providerSpec, localCatalog []modelSpec, remoteIDs []string, remoteOK bool) []modelSpec {
	if !remoteOK || len(remoteIDs) == 0 {
		if len(localCatalog) > 0 {
			return append([]modelSpec(nil), localCatalog...)
		}
		return builtinModels()
	}

	remoteSet := make(map[string]bool, len(remoteIDs))
	for _, id := range remoteIDs {
		remoteSet[id] = true
	}

	used := make(map[string]bool, len(remoteIDs))
	merged := make([]modelSpec, 0, len(remoteIDs))

	// Keep local catalog entries that exist on this provider in their curated order.
	for _, m := range localCatalog {
		if remoteSet[m.Slug] && !used[m.Slug] {
			used[m.Slug] = true
			merged = append(merged, m)
		}
	}

	// Append newly discovered remote models deterministically ("auto" first if
	// not already in local catalog, then alphabetical).
	providerLabel := "Codex"
	if p != nil && strings.TrimSpace(p.Name) != "" {
		providerLabel = p.Name
	}
	extra := make([]string, 0, len(remoteIDs))
	hasAuto := false
	for _, id := range remoteIDs {
		if used[id] {
			continue
		}
		if id == "auto" {
			hasAuto = true
			continue
		}
		extra = append(extra, id)
	}
	sort.Strings(extra)
	if hasAuto {
		merged = append([]modelSpec{{
			Slug:        "auto",
			DisplayName: "auto",
			Description: providerLabel + " model: auto",
			Default:     "medium",
		}}, merged...)
	}
	for _, id := range extra {
		merged = append(merged, modelSpec{
			Slug:        id,
			DisplayName: id,
			Description: providerLabel + " model: " + id,
			Default:     "medium",
		})
	}
	return merged
}

// resolveCatalogFor reads config.toml and model-catalog.local.json fresh on
// every call and overlays the active provider's live `/models` list (cached
// with a short TTL unless forceRefresh is true).
func (d *Driver) resolveCatalogFor(ctx context.Context, providerOverride string, forceRefresh bool) resolvedCatalog {
	localCatalog, _ := readModelCatalog(d.cfg.CatalogPath)
	cfg := readCodexConfig(d.cfg.ConfigPath)
	for _, ep := range d.readExtraProviders() {
		if _, exists := findProvider(cfg.Providers, ep.ID); !exists {
			cfg.Providers = append(cfg.Providers, ep)
		}
	}

	defaultProvider := ""
	if p, ok := findProvider(cfg.Providers, cfg.ModelProvider); ok {
		defaultProvider = p.ID
	} else if len(cfg.Providers) > 0 {
		defaultProvider = cfg.Providers[0].ID
	}

	activeProvider := defaultProvider
	var activeSpec *providerSpec
	if override := strings.TrimSpace(providerOverride); override != "" {
		if p, ok := findProvider(cfg.Providers, override); ok {
			activeProvider = p.ID
			pCopy := p
			activeSpec = &pCopy
		}
	}
	if activeSpec == nil && activeProvider != "" {
		if p, ok := findProvider(cfg.Providers, activeProvider); ok {
			pCopy := p
			activeSpec = &pCopy
		}
	}

	var remoteIDs []string
	remoteOK := false
	if activeSpec != nil {
		remoteIDs, remoteOK = d.fetchRemoteModels(ctx, *activeSpec, forceRefresh)
	}
	models := mergeProviderModels(activeSpec, localCatalog, remoteIDs, remoteOK)
	if len(models) == 0 {
		models = builtinModels()
	}
	if activeSpec != nil && activeSpec.Extra {
		if meta := d.readExtraCatalog(); len(meta) > 0 {
			for i := range models {
				ms, ok := meta[models[i].Slug]
				if !ok {
					continue
				}
				if ms.DisplayName != "" {
					models[i].DisplayName = ms.DisplayName
				}
				if ms.Description != "" {
					models[i].Description = ms.Description
				}
				if ms.Default != "" {
					models[i].Default = ms.Default
				}
				if len(ms.Levels) > 0 {
					models[i].Levels = ms.Levels
				}
			}
		}
	}

	defaultModel := strings.TrimSpace(cfg.Model)
	if defaultModel == "" {
		defaultModel = models[0].Slug
	} else {
		foundDefault := false
		for _, m := range models {
			if m.Slug == defaultModel {
				foundDefault = true
				break
			}
		}
		if !foundDefault {
			if remoteOK && activeProvider != "" && defaultProvider != "" && activeProvider != defaultProvider {
				// Switched to another provider that doesn't host config.toml's
				// global default model: pick the first valid model on that provider.
				defaultModel = models[0].Slug
			} else if !remoteOK {
				models = append([]modelSpec{{Slug: defaultModel, DisplayName: defaultModel, Description: "config.toml 默认模型"}}, models...)
			} else {
				defaultModel = models[0].Slug
			}
		}
	}

	defaultThought := strings.ToLower(strings.TrimSpace(cfg.ReasoningEffort))
	if !validThoughtLevel(defaultThought) {
		defaultThought = ""
		for _, m := range models {
			if m.Slug == defaultModel {
				if validThoughtLevel(m.Default) {
					defaultThought = m.Default
				}
				break
			}
		}
	}
	if defaultThought == "" {
		defaultThought = "high"
	}
	if clamped := clampThoughtForModel(models, defaultModel, defaultThought); clamped != "" {
		defaultThought = clamped
	}

	return resolvedCatalog{
		providers:       cfg.Providers,
		defaultProvider: defaultProvider,
		activeProvider:  activeProvider,
		models:          models,
		defaultModel:    defaultModel,
		defaultThought:  defaultThought,
	}
}

func validThoughtLevel(v string) bool {
	for _, level := range thoughtLevels {
		if level == v {
			return true
		}
	}
	return false
}

func validMode(v string) bool {
	switch v {
	case ModeFullAuto, ModeWorkspaceWrite, ModeReadOnly:
		return true
	default:
		return false
	}
}

func modeChoices() []configChoice {
	return []configChoice{
		{Value: ModeFullAuto, Name: "Full Auto", Description: "跳过审批与沙箱，完全自动执行"},
		{Value: ModeWorkspaceWrite, Name: "Workspace Write", Description: "只允许在当前工作目录写入"},
		{Value: ModeReadOnly, Name: "Read Only", Description: "只读模式，禁止修改任何文件"},
	}
}

func thoughtChoices() []configChoice {
	return []configChoice{
		{Value: "low", Name: "Low", Description: "快速响应，轻量推理"},
		{Value: "medium", Name: "Medium", Description: "速度与深度平衡"},
		{Value: "high", Name: "High", Description: "更深入的推理"},
		{Value: "xhigh", Name: "Extra High", Description: "极致的推理深度"},
	}
}

func providerChoices(providers []providerSpec) []configChoice {
	choices := make([]configChoice, 0, len(providers))
	for _, p := range providers {
		desc := strings.TrimSpace(p.BaseURL)
		if p.WireAPI != "" && desc != "" {
			desc = desc + " (" + p.WireAPI + ")"
		}
		choices = append(choices, configChoice{
			Value:       p.ID,
			Name:        p.Name,
			Description: desc,
		})
	}
	return choices
}

// buildConfigOptions renders the config groups in the shape the mobile/web UI
// understands. When config.toml defines one or more `[model_providers.*]` with
// base_url, the provider selector is included ahead of model.
func buildConfigOptions(providers []providerSpec, models []modelSpec, prefs sessionPrefs) json.RawMessage {
	modelChoices := make([]configChoice, 0, len(models))
	for _, m := range models {
		modelChoices = append(modelChoices, configChoice{Value: m.Slug, Name: m.DisplayName, Description: m.Description})
	}
	opts := make([]configOption, 0, 4)
	if len(providers) > 0 {
		opts = append(opts, configOption{
			ID:           ConfigProvider,
			Name:         "Provider",
			Category:     ConfigProvider,
			Type:         "select",
			CurrentValue: prefs.Provider,
			Options:      providerChoices(providers),
		})
	}
	thoughtOpts := thoughtChoices()
	if m, ok := findModelSpec(models, prefs.Model); ok && len(m.Levels) > 0 {
		thoughtOpts = thoughtChoicesFor(m.Levels)
	}
	thoughtCurrent := prefs.ThoughtLevel
	if len(thoughtOpts) > 0 {
		valid := false
		for _, c := range thoughtOpts {
			if c.Value == thoughtCurrent {
				valid = true
				break
			}
		}
		if !valid {
			thoughtCurrent = thoughtOpts[0].Value
		}
	}
	opts = append(opts,
		configOption{ID: ConfigModel, Name: "Model", Category: ConfigModel, Type: "select", CurrentValue: prefs.Model, Options: modelChoices},
		configOption{ID: ConfigThoughtLevel, Name: "Thinking Level", Category: ConfigThoughtLevel, Type: "select", CurrentValue: thoughtCurrent, Options: thoughtOpts},
		configOption{ID: ConfigMode, Name: "Mode", Category: ConfigMode, Type: "select", CurrentValue: prefs.Mode, Options: modeChoices()},
	)
	raw, err := json.Marshal(opts)
	if err != nil {
		return json.RawMessage(`[]`)
	}
	return raw
}

// DefaultConfigOptions implements driver.DefaultConfigProvider. It re-reads
// the catalog and config.toml and fetches live provider models (TTL cached) so
// edits and newly released models take effect without a gateway restart.
func (d *Driver) DefaultConfigOptions(ctx context.Context) (json.RawMessage, error) {
	return d.ConfigOptionsFor(ctx, driver.ConfigOptionsQuery{})
}

// ConfigOptionsFor implements driver.DynamicConfigProvider, allowing callers to
// query models for a specific provider or force a fresh remote `/models` pull.
func (d *Driver) ConfigOptionsFor(ctx context.Context, query driver.ConfigOptionsQuery) (json.RawMessage, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	cat := d.resolveCatalogFor(ctx, query.Provider, query.Refresh)
	prefs := sessionPrefs{
		Provider:     cat.activeProvider,
		Model:        cat.defaultModel,
		ThoughtLevel: cat.defaultThought,
		Mode:         ModeFullAuto,
	}
	return buildConfigOptions(cat.providers, cat.models, prefs), nil
}

func modelInList(models []modelSpec, slug string) bool {
	for _, m := range models {
		if m.Slug == slug {
			return true
		}
	}
	return false
}

// ---- persisted per-session preferences ---------------------------------

type stateFile struct {
	Sessions map[string]sessionPrefs `json:"sessions"`
}

// loadStateLocked reads the persistence file once. d.stateMu must be held.
func (d *Driver) loadStateLocked() {
	if d.stateLoaded {
		return
	}
	d.stateLoaded = true
	d.state = make(map[string]sessionPrefs)
	if d.cfg.StatePath == "" {
		return
	}
	data, err := os.ReadFile(d.cfg.StatePath)
	if err != nil {
		return
	}
	var st stateFile
	if err := json.Unmarshal(data, &st); err != nil {
		return
	}
	for id, prefs := range st.Sessions {
		if id != "" {
			d.state[id] = prefs
		}
	}
}

// saveStateLocked writes the persistence file atomically. d.stateMu must be held.
func (d *Driver) saveStateLocked() error {
	if d.cfg.StatePath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(d.cfg.StatePath), 0o755); err != nil {
		return err
	}
	// encoding/json sorts string map keys deterministically.
	data, err := json.MarshalIndent(stateFile{Sessions: d.state}, "", "  ")
	if err != nil {
		return err
	}
	tmp := d.cfg.StatePath + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, d.cfg.StatePath)
}

func (d *Driver) persistedPrefs(nativeSessionID string) (sessionPrefs, bool) {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	d.loadStateLocked()
	prefs, ok := d.state[nativeSessionID]
	return prefs, ok
}

func (d *Driver) persistPrefs(nativeSessionID string, prefs sessionPrefs) error {
	if nativeSessionID == "" {
		return nil
	}
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	d.loadStateLocked()
	d.state[nativeSessionID] = prefs
	return d.saveStateLocked()
}

// rekeyPrefs migrates settings from a deferred id to the bound thread id.
func (d *Driver) rekeyPrefs(previous, bound string) {
	if previous == "" || bound == "" || previous == bound {
		return
	}
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	d.loadStateLocked()
	prefs, ok := d.state[previous]
	if !ok {
		return
	}
	d.state[bound] = prefs
	delete(d.state, previous)
	_ = d.saveStateLocked()
}

// stateSnapshot is used by tests/diagnostics.
func (d *Driver) stateSnapshot() map[string]sessionPrefs {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	d.loadStateLocked()
	out := make(map[string]sessionPrefs, len(d.state))
	for k, v := range d.state {
		out[k] = v
	}
	return out
}

// normalizePrefs resolves the catalog for prefs.Provider (or the default
// provider), fills empty/invalid fields from catalog defaults and enforces
// Codex's headless full-auto mode.
func (d *Driver) normalizePrefs(ctx context.Context, prefs sessionPrefs) (sessionPrefs, resolvedCatalog) {
	cat := d.resolveCatalogFor(ctx, prefs.Provider, false)
	if len(cat.providers) > 0 {
		prefs.Provider = cat.activeProvider
	} else {
		prefs.Provider = ""
	}
	if !modelInList(cat.models, prefs.Model) {
		prefs.Model = cat.defaultModel
	}
	if !validThoughtLevel(prefs.ThoughtLevel) {
		prefs.ThoughtLevel = cat.defaultThought
	}
	if clamped := clampThoughtForModel(cat.models, prefs.Model, prefs.ThoughtLevel); clamped != "" {
		prefs.ThoughtLevel = clamped
	}
	prefs.Mode = ModeFullAuto
	return prefs, cat
}

// syncThreadProvider updates Codex's local `state_*.sqlite` threads table so
// an existing thread created under another provider (e.g. Token_Plan) can be
// seamlessly resumed under a newly selected provider (e.g. SWAS_Agentic)
// without hitting Codex CLI's "Cannot change this thread's model provider on
// resume" error.
func (d *Driver) syncThreadProvider(ctx context.Context, threadID, provider string) {
	threadID = strings.TrimSpace(threadID)
	provider = strings.TrimSpace(provider)
	if threadID == "" || provider == "" || strings.HasPrefix(threadID, NewSessionPrefix) {
		return
	}
	home := filepath.Dir(strings.TrimSpace(d.cfg.ConfigPath))
	if home == "" || home == "." {
		home = codexHomeDir()
	}
	matches, err := filepath.Glob(filepath.Join(home, "state_*.sqlite"))
	if err != nil || len(matches) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, dbPath := range matches {
		db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(3000)")
		if err != nil {
			d.cfg.Logger.Printf("codex: open %s for provider sync: %v", dbPath, err)
			continue
		}
		res, err := db.ExecContext(ctx,
			"UPDATE threads SET model_provider = ? WHERE id = ? AND model_provider != ?",
			provider, threadID, provider,
		)
		if err != nil {
			d.cfg.Logger.Printf("codex: sync thread %s provider in %s: %v", threadID, dbPath, err)
		} else if n, _ := res.RowsAffected(); n > 0 {
			d.cfg.Logger.Printf("codex: migrated thread %s model_provider -> %s (%s)", threadID, provider, filepath.Base(dbPath))
		}
		_ = db.Close()
	}
}

// sortedModelSlugs is a small helper used in error messages/tests.
func sortedModelSlugs(models []modelSpec) string {
	slugs := make([]string, 0, len(models))
	for _, m := range models {
		slugs = append(slugs, m.Slug)
	}
	sort.Strings(slugs)
	return strings.Join(slugs, ", ")
}

func sortedProviderIDs(providers []providerSpec) string {
	ids := make([]string, 0, len(providers))
	for _, p := range providers {
		ids = append(ids, p.ID)
	}
	sort.Strings(ids)
	return strings.Join(ids, ", ")
}

func configChoiceNames(choices []configChoice) string {
	names := make([]string, 0, len(choices))
	for _, c := range choices {
		names = append(names, c.Value)
	}
	return strings.Join(names, ", ")
}

// ---- Grock local deployment provider feed ---------------------------------

const maxExtraProviderFileBytes = 1 << 20

type extraProviderEntry struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	BaseURL            string `json:"base_url"`
	WireAPI            string `json:"wire_api"`
	BearerToken        string `json:"experimental_bearer_token,omitempty"`
	EnvKey             string `json:"env_key,omitempty"`
	RequiresOpenAIAuth *bool  `json:"requires_openai_auth,omitempty"`
}

func defaultExtraProvidersPath() string {
	return filepath.Join(codexHomeDir(), "grock-providers.json")
}

func defaultExtraCatalogPath() string {
	return filepath.Join(codexHomeDir(), "grock-deployments-catalog.json")
}

func validProviderID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// readExtraProviders loads Grock's local deployment provider feed. Missing or
// malformed files are ignored so the Codex driver keeps working without them.
// extraFeedPath resolves an explicit feed path, falling back to a file next to
// the active Codex config (~/.codex by default). Deriving from ConfigPath keeps
// tests with temp config paths hermetic.
func (d *Driver) extraFeedPath(explicit, filename string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	if cfgPath := strings.TrimSpace(d.cfg.ConfigPath); cfgPath != "" {
		return filepath.Join(filepath.Dir(cfgPath), filename)
	}
	return filepath.Join(codexHomeDir(), filename)
}

func (d *Driver) readExtraProviders() []providerSpec {
	path := d.extraFeedPath(d.cfg.ExtraProvidersPath, "grock-providers.json")
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 || len(data) > maxExtraProviderFileBytes {
		return nil
	}
	var entries []extraProviderEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil
	}
	out := make([]providerSpec, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		id := strings.TrimSpace(e.ID)
		baseURL := strings.TrimSpace(e.BaseURL)
		if !validProviderID(id) || baseURL == "" || seen[id] {
			continue
		}
		seen[id] = true
		wire := strings.TrimSpace(e.WireAPI)
		if wire == "" {
			wire = "responses"
		}
		name := strings.TrimSpace(e.Name)
		if name == "" {
			name = id
		}
		p := providerSpec{
			ID:          id,
			Name:        name,
			BaseURL:     baseURL,
			WireAPI:     wire,
			BearerToken: strings.TrimSpace(e.BearerToken),
			EnvKey:      strings.TrimSpace(e.EnvKey),
			Extra:       true,
		}
		if e.RequiresOpenAIAuth != nil {
			p.RequiresOpenAIAuth = *e.RequiresOpenAIAuth
		}
		out = append(out, p)
	}
	return out
}

type extraCatalogFile struct {
	Models []struct {
		Slug                     string `json:"slug"`
		DisplayName              string `json:"display_name"`
		Description              string `json:"description"`
		DefaultReasoningLevel    string `json:"default_reasoning_level"`
		SupportedReasoningLevels []struct {
			Effort string `json:"effort"`
		} `json:"supported_reasoning_levels"`
	} `json:"models"`
}

// readExtraCatalog returns model metadata (display name, reasoning levels)
// from Grock's generated deployment catalog.
func (d *Driver) readExtraCatalog() map[string]modelSpec {
	path := d.extraFeedPath(d.cfg.ExtraCatalogPath, "grock-deployments-catalog.json")
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 || len(data) > maxExtraProviderFileBytes {
		return nil
	}
	var doc extraCatalogFile
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	out := make(map[string]modelSpec, len(doc.Models))
	for _, m := range doc.Models {
		slug := strings.TrimSpace(m.Slug)
		if slug == "" {
			continue
		}
		levels := make([]string, 0, len(m.SupportedReasoningLevels))
		for _, lv := range m.SupportedReasoningLevels {
			if e := strings.ToLower(strings.TrimSpace(lv.Effort)); e != "" {
				levels = append(levels, e)
			}
		}
		out[slug] = modelSpec{
			Slug:        slug,
			DisplayName: strings.TrimSpace(m.DisplayName),
			Description: strings.TrimSpace(m.Description),
			Default:     strings.ToLower(strings.TrimSpace(m.DefaultReasoningLevel)),
			Levels:      levels,
		}
	}
	return out
}

func findModelSpec(models []modelSpec, slug string) (modelSpec, bool) {
	for _, m := range models {
		if m.Slug == slug {
			return m, true
		}
	}
	return modelSpec{}, false
}

// clampThoughtForModel returns a reasoning level valid for the model. Models
// with explicit Levels (e.g. Qwen4: low/high/xhigh) reject unsupported values
// at the API level, so medium is mapped to the model default or first level.
func clampThoughtForModel(models []modelSpec, slug, want string) string {
	m, ok := findModelSpec(models, slug)
	if !ok || len(m.Levels) == 0 {
		if validThoughtLevel(want) {
			return want
		}
		return ""
	}
	for _, l := range m.Levels {
		if l == want {
			return want
		}
	}
	if m.Default != "" && validThoughtLevel(m.Default) {
		for _, l := range m.Levels {
			if l == m.Default {
				return m.Default
			}
		}
	}
	return m.Levels[0]
}

func thoughtChoicesFor(levels []string) []configChoice {
	base := thoughtChoices()
	if len(levels) == 0 {
		return base
	}
	byVal := make(map[string]configChoice, len(base))
	for _, c := range base {
		byVal[c.Value] = c
	}
	out := make([]configChoice, 0, len(levels))
	for _, lv := range levels {
		if c, ok := byVal[lv]; ok {
			out = append(out, c)
		} else {
			out = append(out, configChoice{Value: lv, Name: strings.ToUpper(lv[:1]) + lv[1:], Description: lv})
		}
	}
	if len(out) == 0 {
		return base
	}
	return out
}

func (d *Driver) extraCatalogPath() string {
	path := d.extraFeedPath(d.cfg.ExtraCatalogPath, "grock-deployments-catalog.json")
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || st.Size() == 0 {
		return ""
	}
	return path
}

// extraProviderArgs renders the per-invocation `-c` overrides that define a
// Grock deployment provider for `codex exec` without editing config.toml.
func extraProviderArgs(p providerSpec, extraCatalogPath string) []string {
	args := []string{
		"-c", fmt.Sprintf(`model_providers.%s.name=%q`, p.ID, p.Name),
		"-c", fmt.Sprintf(`model_providers.%s.base_url=%q`, p.ID, p.BaseURL),
		"-c", fmt.Sprintf(`model_providers.%s.wire_api=%q`, p.ID, p.WireAPI),
		"-c", fmt.Sprintf(`model_providers.%s.requires_openai_auth=%t`, p.ID, p.RequiresOpenAIAuth),
	}
	// Tokens from the deployment feed are passed via a child env var (not
	// argv) so they do not show up in process listings.
	if p.BearerToken != "" {
		args = append(args, "-c", fmt.Sprintf(`model_providers.%s.env_key=%q`, p.ID, extraProviderEnvVar(p.ID)))
	} else if p.EnvKey != "" {
		args = append(args, "-c", fmt.Sprintf(`model_providers.%s.env_key=%q`, p.ID, p.EnvKey))
	}
	if extraCatalogPath != "" {
		args = append(args, "-c", fmt.Sprintf(`model_catalog_json=%q`, extraCatalogPath))
	}
	return args
}

// extraProviderEnvVar derives a safe environment variable name that carries a
// third-party provider's bearer token to the codex child process.
func extraProviderEnvVar(providerID string) string {
	var b strings.Builder
	for _, r := range providerID {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 32)
		case (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return "GROCK_PROVIDER_KEY_" + b.String()
}
