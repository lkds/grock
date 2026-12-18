package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const currentRuntimeConfigSchemaVersion = 1

var validGPUIDRe = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{0,15}$`)

// StudioGPUProfile defines a Colab GPU option exposed in the UI and validated by the gateway.
type StudioGPUProfile struct {
	ID            string `json:"id"`
	Label         string `json:"label"`
	Desc          string `json:"desc"`
	VRAMGB        int    `json:"vramGb,omitempty"`
	Paid          bool   `json:"paid,omitempty"`
	TelaSupported bool   `json:"telaSupported,omitempty"`
	Enabled       bool   `json:"enabled"`
}

// StudioBailianModelCatalog holds hot-editable Bailian model presets and defaults.
type StudioBailianModelCatalog struct {
	DefaultImageModel  string               `json:"defaultImageModel"`
	DefaultTextModel   string               `json:"defaultTextModel"`
	DefaultVisionModel string               `json:"defaultVisionModel"`
	SubVisionModels    []string             `json:"subVisionModels"`
	SubTextModels      []string             `json:"subTextModels"`
	DirectVisionModels []string             `json:"directVisionModels"`
	DirectTextModels   []string             `json:"directTextModels"`
	ImageModels        []StudioRecipeOption `json:"imageModels,omitempty"`
}

// StudioLocalModelRule customizes display label, priority, and recommendation badge for a local GGUF model.
type StudioLocalModelRule struct {
	Filename    string `json:"filename"`
	Label       string `json:"label"`
	Recommended bool   `json:"recommended,omitempty"`
	Priority    int    `json:"priority,omitempty"`
}

// StudioRuntimeConfig persists hot-reloadable Studio hardware, Bailian, and local model configuration.
type StudioRuntimeConfig struct {
	SchemaVersion          int                       `json:"schemaVersion"`
	ColabGPUs              []StudioGPUProfile        `json:"colabGpus"`
	BailianModels          StudioBailianModelCatalog `json:"bailianModels"`
	LocalModelRules        []StudioLocalModelRule    `json:"localModelRules,omitempty"`
	LocalEnhanceSubstrings []string                  `json:"localEnhanceSubstrings,omitempty"`
}

func studioRuntimeConfigPath(dataDir string) string {
	base := strings.TrimSpace(dataDir)
	if base == "" {
		base = filepath.Join(os.TempDir(), "grock-studio")
	}
	return filepath.Join(base, "studio", "config.json")
}

func defaultStudioRuntimeConfig() StudioRuntimeConfig {
	return StudioRuntimeConfig{
		SchemaVersion: currentRuntimeConfigSchemaVersion,
		ColabGPUs: []StudioGPUProfile{
			{ID: "L4", Label: "L4", Desc: "均衡推荐 · 性价比高，多数 Turbo/生图配方稳跑", VRAMGB: 24, Paid: false, TelaSupported: true, Enabled: true},
			{ID: "G4", Label: "G4", Desc: "中速备选 · Colab 新型 GPU，L4 紧张时可选", VRAMGB: 48, Paid: false, TelaSupported: true, Enabled: true},
			{ID: "A100", Label: "A100", Desc: "高速大显存 · 出图明显更快，CU 消耗较高 (需确认)", VRAMGB: 40, Paid: true, TelaSupported: false, Enabled: true},
			{ID: "H100", Label: "H100", Desc: "旗舰最快 · 极高 CU 消耗 (需确认)", VRAMGB: 80, Paid: true, TelaSupported: false, Enabled: true},
			{ID: "T4", Label: "T4", Desc: "轻量入门 · 低 CU 消耗，显存偏小", VRAMGB: 16, Paid: false, TelaSupported: false, Enabled: true},
		},
		BailianModels: StudioBailianModelCatalog{
			DefaultImageModel:  "qwen-image-3.0",
			DefaultTextModel:   "qwen3.8-max",
			DefaultVisionModel: "qwen3-vl-plus",
			SubVisionModels:    []string{"qwen3.8-max", "qwen3.8-flash", "qwen4-max", "qwen3.7-plus", "qwen3.6-flash", "qwen3.5-plus"},
			SubTextModels:      []string{"qwen3.8-max", "qwen3.8-flash", "qwen4-max", "qwen3.7-plus", "deepseek-v4.1-flash"},
			DirectVisionModels: []string{"qwen3-vl-plus", "qwen3.8-max", "qwen3.8-flash", "qwen4-max", "qwen3.7-plus", "qwen3.5-plus", "qwen3.5-flash"},
			DirectTextModels:   []string{"qwen3.8-max", "qwen3.8-flash", "qwen4-max", "qwen3.5-plus", "qwen3.5-flash"},
			ImageModels: []StudioRecipeOption{
				{Value: "auto_default", Label: "通道默认模型"},
				{Value: "qwen-image-3.0-pro", Label: "Qwen-Image 3.0 Pro"},
				{Value: "qwen-image-3.0", Label: "Qwen-Image 3.0"},
				{Value: "wan2.7-image", Label: "Wan 2.7 Image"},
				{Value: "qwen-image-2.0-pro", Label: "Qwen-Image 2.0 Pro"},
			},
		},
		LocalModelRules: []StudioLocalModelRule{
			{Filename: "qwen3.5-9b-uncensored-hauhaucs-aggressive-q4_k_m.gguf", Label: "Qwen3.5-9B Uncensored Q4 (推荐)", Recommended: true, Priority: 0},
			{Filename: "deepseek-v4-pro-qwen3.5-9b-uncensored-heretic.q4_k_m.gguf", Label: "DeepSeek-V4-Pro Qwen3.5-9B Q4 (Uncensored)", Priority: 1},
			{Filename: "qwen3.5-9b-uncensored-hauhaucs-aggressive-q6_k.gguf", Label: "Qwen3.5-9B Uncensored Q6", Priority: 2},
			{Filename: "deepseek-v4-pro-qwen3.5-9b-uncensored-heretic.q5_k_m.gguf", Label: "DeepSeek-V4-Pro Qwen3.5-9B Q5", Priority: 3},
			{Filename: "deepseek-v4-pro-qwen3.5-9b-uncensored-heretic.q6_k.gguf", Label: "DeepSeek-V4-Pro Qwen3.5-9B Q6", Priority: 4},
			{Filename: "qwen3.5-9b-uncensored-hauhaucs-aggressive-q8_0.gguf", Label: "Qwen3.5-9B Uncensored Q8", Priority: 5},
			{Filename: "qwen3.5-9b-heretic-v2-q8_0.gguf", Label: "Qwen3.5-9B Heretic V2 Q8", Priority: 6},
			{Filename: "qwen3.5-9b-ud-q4_k_xl.gguf", Label: "Qwen3.5-9B Official Q4", Priority: 7},
			{Filename: "qwen3.5-9b-ud-q6_k_xl.gguf", Label: "Qwen3.5-9B Official Q6", Priority: 8},
			{Filename: "qwen3.5-4b-ud-q4_k_xl.gguf", Label: "Qwen3.5-4B 轻量 Q4", Priority: 9},
			{Filename: "qwen3.5-4b-ud-q6_k_xl.gguf", Label: "Qwen3.5-4B 轻量 Q6", Priority: 10},
			{Filename: "qwen-image-2.1-pe-i2i.q4_k_m.gguf", Label: "Qwen-Image-2.1 PE I2I Q4 (修图反推)", Priority: 11},
			{Filename: "qwen-image-2.1-pe-i2i.q5_k_m.gguf", Label: "Qwen-Image-2.1 PE I2I Q5_K_M", Priority: 12},
			{Filename: "qwen-image-2.1-pe-i2i.q5_k_s.gguf", Label: "Qwen-Image-2.1 PE I2I Q5_K_S", Priority: 13},
		},
		LocalEnhanceSubstrings: []string{"-pe-t2i", "-pe-i2i"},
	}
}

func fillRuntimeConfigDefaults(cfg StudioRuntimeConfig) StudioRuntimeConfig {
	def := defaultStudioRuntimeConfig()
	if cfg.SchemaVersion <= 0 {
		cfg.SchemaVersion = currentRuntimeConfigSchemaVersion
	}
	if len(cfg.ColabGPUs) == 0 {
		cfg.ColabGPUs = def.ColabGPUs
	} else {
		seen := make(map[string]bool, len(cfg.ColabGPUs))
		cleaned := make([]StudioGPUProfile, 0, len(cfg.ColabGPUs))
		for _, g := range cfg.ColabGPUs {
			id := strings.ToUpper(strings.TrimSpace(g.ID))
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			g.ID = id
			if strings.TrimSpace(g.Label) == "" {
				g.Label = id
			}
			cleaned = append(cleaned, g)
		}
		if len(cleaned) == 0 {
			cfg.ColabGPUs = def.ColabGPUs
		} else {
			cfg.ColabGPUs = cleaned
		}
	}

	if strings.TrimSpace(cfg.BailianModels.DefaultImageModel) == "" {
		cfg.BailianModels.DefaultImageModel = def.BailianModels.DefaultImageModel
	}
	if strings.TrimSpace(cfg.BailianModels.DefaultTextModel) == "" {
		cfg.BailianModels.DefaultTextModel = def.BailianModels.DefaultTextModel
	}
	if strings.TrimSpace(cfg.BailianModels.DefaultVisionModel) == "" {
		cfg.BailianModels.DefaultVisionModel = def.BailianModels.DefaultVisionModel
	}
	if len(cfg.BailianModels.SubVisionModels) == 0 {
		cfg.BailianModels.SubVisionModels = def.BailianModels.SubVisionModels
	} else {
		cfg.BailianModels.SubVisionModels = cleanStringList(cfg.BailianModels.SubVisionModels)
	}
	if len(cfg.BailianModels.SubTextModels) == 0 {
		cfg.BailianModels.SubTextModels = def.BailianModels.SubTextModels
	} else {
		cfg.BailianModels.SubTextModels = cleanStringList(cfg.BailianModels.SubTextModels)
	}
	if len(cfg.BailianModels.DirectVisionModels) == 0 {
		cfg.BailianModels.DirectVisionModels = def.BailianModels.DirectVisionModels
	} else {
		cfg.BailianModels.DirectVisionModels = cleanStringList(cfg.BailianModels.DirectVisionModels)
	}
	if len(cfg.BailianModels.DirectTextModels) == 0 {
		cfg.BailianModels.DirectTextModels = def.BailianModels.DirectTextModels
	} else {
		cfg.BailianModels.DirectTextModels = cleanStringList(cfg.BailianModels.DirectTextModels)
	}
	if len(cfg.BailianModels.ImageModels) == 0 {
		cfg.BailianModels.ImageModels = def.BailianModels.ImageModels
	}
	if cfg.LocalModelRules == nil {
		cfg.LocalModelRules = def.LocalModelRules
	}
	if cfg.LocalEnhanceSubstrings == nil {
		cfg.LocalEnhanceSubstrings = def.LocalEnhanceSubstrings
	}
	return cfg
}

func ensureSeededRuntimeConfig(dataDir string) error {
	if strings.TrimSpace(dataDir) == "" {
		return nil
	}
	path := studioRuntimeConfigPath(dataDir)
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return writeStudioJSONAtomic(path, defaultStudioRuntimeConfig())
}

func loadStudioRuntimeConfig(dataDir string) StudioRuntimeConfig {
	if strings.TrimSpace(dataDir) == "" {
		return defaultStudioRuntimeConfig()
	}
	path := studioRuntimeConfigPath(dataDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		if err := ensureSeededRuntimeConfig(dataDir); err == nil {
			raw, err = os.ReadFile(path)
		}
	}
	if err != nil {
		return defaultStudioRuntimeConfig()
	}
	var cfg StudioRuntimeConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return defaultStudioRuntimeConfig()
	}
	return fillRuntimeConfigDefaults(cfg)
}

func saveStudioRuntimeConfig(dataDir string, cfg StudioRuntimeConfig) (StudioRuntimeConfig, error) {
	if strings.TrimSpace(dataDir) == "" {
		return StudioRuntimeConfig{}, fmt.Errorf("未配置 dataDir，无法保存运行配置")
	}
	seen := make(map[string]bool, len(cfg.ColabGPUs))
	cleanedGPUs := make([]StudioGPUProfile, 0, len(cfg.ColabGPUs))
	enabledCount := 0
	for _, g := range cfg.ColabGPUs {
		id := strings.ToUpper(strings.TrimSpace(g.ID))
		if !validGPUIDRe.MatchString(id) {
			return StudioRuntimeConfig{}, fmt.Errorf("GPU ID %q 无效，仅允许 1-16 位大写字母、数字、下划线或连字符", g.ID)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		g.ID = id
		g.Label = strings.TrimSpace(g.Label)
		if g.Label == "" {
			g.Label = id
		}
		g.Desc = strings.TrimSpace(g.Desc)
		if g.Enabled {
			enabledCount++
		}
		cleanedGPUs = append(cleanedGPUs, g)
	}
	if enabledCount == 0 {
		return StudioRuntimeConfig{}, fmt.Errorf("至少保留 1 个已启用的 Colab GPU 配置")
	}
	cfg.ColabGPUs = cleanedGPUs

	cleanedRules := make([]StudioLocalModelRule, 0, len(cfg.LocalModelRules))
	for _, r := range cfg.LocalModelRules {
		fn := strings.TrimSpace(r.Filename)
		if fn == "" {
			continue
		}
		r.Filename = fn
		r.Label = strings.TrimSpace(r.Label)
		if r.Label == "" {
			r.Label = fn
		}
		cleanedRules = append(cleanedRules, r)
	}
	cfg.LocalModelRules = cleanedRules

	cleanedSubs := make([]string, 0, len(cfg.LocalEnhanceSubstrings))
	for _, sub := range cleanStringList(cfg.LocalEnhanceSubstrings) {
		cleanedSubs = append(cleanedSubs, strings.ToLower(sub))
	}
	cfg.LocalEnhanceSubstrings = cleanedSubs

	cfg = fillRuntimeConfigDefaults(cfg)
	cfg.SchemaVersion = currentRuntimeConfigSchemaVersion
	if err := writeStudioJSONAtomic(studioRuntimeConfigPath(dataDir), cfg); err != nil {
		return StudioRuntimeConfig{}, err
	}
	return cfg, nil
}

func resetStudioRuntimeConfig(dataDir string) (StudioRuntimeConfig, error) {
	if strings.TrimSpace(dataDir) == "" {
		return StudioRuntimeConfig{}, fmt.Errorf("未配置 dataDir")
	}
	def := defaultStudioRuntimeConfig()
	if err := writeStudioJSONAtomic(studioRuntimeConfigPath(dataDir), def); err != nil {
		return StudioRuntimeConfig{}, err
	}
	return def, nil
}

// EnabledGPUIDs returns enabled Colab GPU IDs in configured order.
func (c StudioRuntimeConfig) EnabledGPUIDs() []string {
	out := make([]string, 0, len(c.ColabGPUs))
	for _, g := range c.ColabGPUs {
		if g.Enabled {
			out = append(out, g.ID)
		}
	}
	if len(out) == 0 {
		return []string{"L4", "G4", "T4", "A100", "H100"}
	}
	return out
}

// FindGPU looks up a configured Colab GPU profile (case-insensitive).
func (c StudioRuntimeConfig) FindGPU(id string) (StudioGPUProfile, bool) {
	want := strings.ToUpper(strings.TrimSpace(id))
	for _, g := range c.ColabGPUs {
		if g.ID == want {
			return g, true
		}
	}
	return StudioGPUProfile{}, false
}

// IsValidGPU reports whether id matches an enabled GPU in config.
func (c StudioRuntimeConfig) IsValidGPU(id string) bool {
	g, ok := c.FindGPU(id)
	return ok && g.Enabled
}

// IsPaidGPU reports whether id is flagged as a paid/high-CU GPU in config.
func (c StudioRuntimeConfig) IsPaidGPU(id string) bool {
	g, ok := c.FindGPU(id)
	return ok && g.Paid
}
