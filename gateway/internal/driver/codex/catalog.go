package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Standard config option ids exposed by the Codex driver. They match the agy
// (ACP) driver so the mobile UI can render one uniform config surface.
const (
	ConfigModel        = "model"
	ConfigThoughtLevel = "thought_level"
	ConfigMode         = "mode"

	ModeFullAuto       = "full-auto"
	ModeWorkspaceWrite = "workspace-write"
	ModeReadOnly       = "read-only"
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
}

type sessionPrefs struct {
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
// missing or unreadable.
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

// parseTOMLStrings extracts top-level `key = "value"` pairs. Codex config.toml
// is small and user-owned; a full TOML parser would be overkill for reading
// the two keys the gateway needs (model, model_reasoning_effort).
func parseTOMLStrings(data []byte) map[string]string {
	out := make(map[string]string)
	inTable := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inTable = true
			continue
		}
		if inTable {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if i := strings.IndexByte(val, '#'); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		if key != "" {
			out[key] = val
		}
	}
	return out
}

func readConfigTOML(path string) map[string]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]string{}
	}
	return parseTOMLStrings(data)
}

// resolveCatalog merges the local model catalog and config.toml defaults.
func resolveCatalog(catalogPath, configPath string) ([]modelSpec, string, string) {
	models, _ := readModelCatalog(catalogPath)
	if len(models) == 0 {
		models = builtinModels()
	}
	toml := readConfigTOML(configPath)
	defaultModel := strings.TrimSpace(toml["model"])
	if defaultModel == "" {
		defaultModel = models[0].Slug
	}
	foundDefault := false
	for _, m := range models {
		if m.Slug == defaultModel {
			foundDefault = true
			break
		}
	}
	if !foundDefault {
		models = append([]modelSpec{{Slug: defaultModel, DisplayName: defaultModel, Description: "config.toml 默认模型"}}, models...)
	}
	defaultThought := strings.ToLower(strings.TrimSpace(toml["model_reasoning_effort"]))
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
	return models, defaultModel, defaultThought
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

// buildConfigOptions renders the three standard groups in the exact shape the
// mobile UI already understands from the agy driver.
func buildConfigOptions(models []modelSpec, prefs sessionPrefs) json.RawMessage {
	modelChoices := make([]configChoice, 0, len(models))
	for _, m := range models {
		modelChoices = append(modelChoices, configChoice{Value: m.Slug, Name: m.DisplayName, Description: m.Description})
	}
	opts := []configOption{
		{ID: ConfigModel, Name: "Model", Category: ConfigModel, Type: "select", CurrentValue: prefs.Model, Options: modelChoices},
		{ID: ConfigThoughtLevel, Name: "Thinking Level", Category: ConfigThoughtLevel, Type: "select", CurrentValue: prefs.ThoughtLevel, Options: thoughtChoices()},
		{ID: ConfigMode, Name: "Mode", Category: ConfigMode, Type: "select", CurrentValue: prefs.Mode, Options: modeChoices()},
	}
	raw, err := json.Marshal(opts)
	if err != nil {
		return json.RawMessage(`[]`)
	}
	return raw
}

// DefaultConfigOptions implements driver.DefaultConfigProvider. It re-reads
// the catalog and config.toml on every call so edits take effect without a
// gateway restart.
func (d *Driver) DefaultConfigOptions(ctx context.Context) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	models, defModel, defThought := resolveCatalog(d.cfg.CatalogPath, d.cfg.ConfigPath)
	if len(models) == 0 {
		models = builtinModels()
	}
	if defModel == "" {
		defModel = models[0].Slug
	}
	if defThought == "" {
		defThought = "high"
	}
	prefs := sessionPrefs{Model: defModel, ThoughtLevel: defThought, Mode: ModeFullAuto}
	return buildConfigOptions(models, prefs), nil
}

func (d *Driver) catalog() ([]modelSpec, string, string) {
	d.catalogOnce.Do(func() {
		d.models, d.defaultModel, d.defaultThought = resolveCatalog(d.cfg.CatalogPath, d.cfg.ConfigPath)
		if len(d.models) == 0 {
			d.models = builtinModels()
		}
		if d.defaultModel == "" {
			d.defaultModel = d.models[0].Slug
		}
		if d.defaultThought == "" {
			d.defaultThought = "high"
		}
	})
	return d.models, d.defaultModel, d.defaultThought
}

// modelExists reports whether slug is advertised by the catalog.
func (d *Driver) modelExists(slug string) bool {
	models, _, _ := d.catalog()
	for _, m := range models {
		if m.Slug == slug {
			return true
		}
	}
	return false
}

// sessionConfigOptions builds the current configOptions for a session id.
func (d *Driver) sessionConfigOptions(nativeSessionID string) json.RawMessage {
	s := d.lookup(nativeSessionID)
	models, defModel, defThought := d.catalog()
	prefs := sessionPrefs{Model: defModel, ThoughtLevel: defThought, Mode: ModeFullAuto}
	if s != nil {
		s.mu.Lock()
		if s.prefs.Model != "" {
			prefs.Model = s.prefs.Model
		}
		if s.prefs.ThoughtLevel != "" {
			prefs.ThoughtLevel = s.prefs.ThoughtLevel
		}
		if s.prefs.Mode != "" {
			prefs.Mode = s.prefs.Mode
		}
		s.mu.Unlock()
	}
	return buildConfigOptions(models, prefs)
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

// normalizePrefs fills empty fields from catalog defaults and enforces Codex's
// headless full-auto mode. Legacy persisted workspace-write/read-only choices
// are deliberately overridden: an approval prompt would stall every turn.
func (d *Driver) normalizePrefs(prefs sessionPrefs) sessionPrefs {
	_, defModel, defThought := d.catalog()
	if !d.modelExists(prefs.Model) {
		prefs.Model = defModel
	}
	if !validThoughtLevel(prefs.ThoughtLevel) {
		prefs.ThoughtLevel = defThought
	}
	prefs.Mode = ModeFullAuto
	return prefs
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

func configChoiceNames(choices []configChoice) string {
	names := make([]string, 0, len(choices))
	for _, c := range choices {
		names = append(names, c.Value)
	}
	return strings.Join(names, ", ")
}
