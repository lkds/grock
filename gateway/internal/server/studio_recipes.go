package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	engineBailianBL   = "bailian_bl"
	engineColabComfy  = "colab_comfy"
	engineLocalFFmpeg = "local_ffmpeg"
)

var validRecipeIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`)

// StudioRecipeOption defines one selectable option for ratio_chips / select / model inputs.
type StudioRecipeOption struct {
	Value  string `json:"value"`
	Label  string `json:"label"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

// StudioFieldCondition declares a schema-driven visibility rule evaluated by the UI.
type StudioFieldCondition struct {
	Field     string   `json:"field"`
	Equals    any      `json:"equals,omitempty"`
	NotEquals any      `json:"notEquals,omitempty"`
	In        []string `json:"in,omitempty"`
	NotEmpty  bool     `json:"notEmpty,omitempty"`
	Empty     bool     `json:"empty,omitempty"`
	GT        *float64 `json:"gt,omitempty"`
	LTE       *float64 `json:"lte,omitempty"`
}

// StudioRecipeInput describes one declarative UI field rendered by studio.js.
type StudioRecipeInput struct {
	Key         string                 `json:"key"`
	Type        string                 `json:"type"`
	Label       string                 `json:"label"`
	Required    bool                   `json:"required,omitempty"`
	Advanced    bool                   `json:"advanced,omitempty"`
	DualWeight  bool                   `json:"dualWeight,omitempty"`
	Role        string                 `json:"role,omitempty"`
	Placeholder string                 `json:"placeholder,omitempty"`
	Default     any                    `json:"default,omitempty"`
	Min         *float64               `json:"min,omitempty"`
	Max         *float64               `json:"max,omitempty"`
	Step        *float64               `json:"step,omitempty"`
	Options     []StudioRecipeOption   `json:"options,omitempty"`
	ShowWhen    []StudioFieldCondition `json:"showWhen,omitempty"`
}

// StudioRecipePreset is a one-tap parameter snapshot within a recipe.
type StudioRecipePreset struct {
	ID     string         `json:"id"`
	Label  string         `json:"label"`
	Values map[string]any `json:"values"`
}

// StudioRecipe is a pure-configuration recipe for either Bailian or Colab ComfyUI.
type StudioRecipe struct {
	ID                  string               `json:"id"`
	Name                string               `json:"name"`
	Subtitle            string               `json:"subtitle"`
	Engine              string               `json:"engine"`
	MediaType           string               `json:"mediaType"`
	Category            string               `json:"category,omitempty"`
	SchemaVersion       int                  `json:"schemaVersion,omitempty"`
	Family              string               `json:"family,omitempty"`
	Capability          string               `json:"capability,omitempty"`
	MinVRAMGB           int                  `json:"minVramGb,omitempty"`
	Tags                []string             `json:"tags,omitempty"`
	Builtin             bool                 `json:"builtin"`
	UserModified        bool                 `json:"userModified,omitempty"`
	TelaSupported       bool                 `json:"telaSupported,omitempty"`
	CopilotEnhanceStyle string               `json:"copilotEnhanceStyle,omitempty"`
	CopilotContextMode  string               `json:"copilotContextMode,omitempty"`
	RefTagFormat        string               `json:"refTagFormat,omitempty"`
	Order               int                  `json:"order"`
	CustomNodes         []string             `json:"customNodes,omitempty"`
	Defaults            map[string]string    `json:"defaults,omitempty"`
	Presets             []StudioRecipePreset `json:"presets,omitempty"`
	Inputs              []StudioRecipeInput  `json:"inputs"`
	Comfy               json.RawMessage      `json:"comfy,omitempty"`
	Bailian             json.RawMessage      `json:"bailian,omitempty"`
}

func ptrF64(v float64) *float64 { return &v }

func studioRecipesDir(dataDir string) string {
	base := strings.TrimSpace(dataDir)
	if base == "" {
		base = filepath.Join(os.TempDir(), "grock-studio")
	}
	return filepath.Join(base, "studio", "recipes")
}

func ensureSeededStudioRecipes(dataDir string) error {
	dir := studioRecipesDir(dataDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("studio recipes: mkdir: %w", err)
	}
	for _, r := range builtinStudioRecipes() {
		path := filepath.Join(dir, r.ID+".json")
		if rawExisting, err := os.ReadFile(path); err == nil {
			var cur StudioRecipe
			if json.Unmarshal(rawExisting, &cur) == nil && (!cur.Builtin || cur.UserModified || cur.SchemaVersion >= r.SchemaVersion) {
				continue
			}
		}
		if err := writeStudioJSONAtomic(path, r); err != nil {
			return fmt.Errorf("studio recipes: seed %s: %w", r.ID, err)
		}
	}
	return nil
}

func loadStudioRecipes(dataDir string) ([]StudioRecipe, error) {
	dir := studioRecipesDir(dataDir)
	if err := ensureSeededStudioRecipes(dataDir); err != nil {
		// Fall back to in-memory builtins if directory cannot be written.
		return builtinStudioRecipes(), nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return builtinStudioRecipes(), nil
	}
	recipes := make([]StudioRecipe, 0, len(entries))
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			continue
		}
		var r StudioRecipe
		if err := json.Unmarshal(raw, &r); err != nil {
			continue
		}
		if strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.Engine) == "" {
			continue
		}
		if r.MediaType == "" {
			r.MediaType = "image"
		}
		recipes = append(recipes, r)
	}
	if len(recipes) == 0 {
		return builtinStudioRecipes(), nil
	}
	rtCfg := loadStudioRuntimeConfig(dataDir)
	if len(rtCfg.BailianModels.ImageModels) > 0 {
		for i := range recipes {
			if recipes[i].Engine == engineBailianBL && !recipes[i].UserModified {
				for j := range recipes[i].Inputs {
					if recipes[i].Inputs[j].Type == "channel_model_select" {
						recipes[i].Inputs[j].Options = append([]StudioRecipeOption(nil), rtCfg.BailianModels.ImageModels...)
					}
				}
			}
		}
	}
	sort.Slice(recipes, func(i, j int) bool {
		if recipes[i].Order != recipes[j].Order {
			return recipes[i].Order < recipes[j].Order
		}
		return recipes[i].Name < recipes[j].Name
	})
	return recipes, nil
}

func findStudioRecipe(dataDir, id string) (*StudioRecipe, error) {
	recipes, err := loadStudioRecipes(dataDir)
	if err != nil {
		return nil, err
	}
	for i := range recipes {
		if recipes[i].ID == id {
			r := recipes[i]
			return &r, nil
		}
	}
	return nil, errStudioNotFound
}

func saveCustomStudioRecipe(dataDir string, r StudioRecipe) (StudioRecipe, error) {
	r.ID = strings.TrimSpace(r.ID)
	if !validRecipeIDRe.MatchString(r.ID) {
		return StudioRecipe{}, fmt.Errorf("配方 ID 仅支持 2-64 位小写字母、数字、下划线或连字符")
	}
	if strings.TrimSpace(r.Name) == "" {
		return StudioRecipe{}, fmt.Errorf("配方名称不能为空")
	}
	if r.Engine != engineBailianBL && r.Engine != engineColabComfy && r.Engine != engineLocalFFmpeg {
		return StudioRecipe{}, fmt.Errorf("未知引擎: %s", r.Engine)
	}
	if existing, err := findStudioRecipe(dataDir, r.ID); err == nil && existing.Builtin {
		return StudioRecipe{}, fmt.Errorf("内置配方 %s 不允许覆盖", r.ID)
	}
	r.Builtin = false
	if r.MediaType == "" {
		r.MediaType = "image"
	}
	if r.Order == 0 {
		r.Order = 500
	}
	dir := studioRecipesDir(dataDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return StudioRecipe{}, err
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return StudioRecipe{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, r.ID+".json"), append(raw, '\n'), 0o644); err != nil {
		return StudioRecipe{}, err
	}
	return r, nil
}

func updateStudioRecipe(dataDir, id string, req StudioRecipe) (StudioRecipe, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		id = strings.TrimSpace(req.ID)
	}
	if !validRecipeIDRe.MatchString(id) {
		return StudioRecipe{}, fmt.Errorf("配方 ID 仅支持 2-64 位小写字母、数字、下划线或连字符")
	}
	if strings.TrimSpace(req.ID) != "" && strings.TrimSpace(req.ID) != id {
		return StudioRecipe{}, fmt.Errorf("路径 ID (%s) 与请求体 ID (%s) 不一致", id, req.ID)
	}
	req.ID = id
	if strings.TrimSpace(req.Name) == "" {
		return StudioRecipe{}, fmt.Errorf("配方名称不能为空")
	}
	if req.Engine != engineBailianBL && req.Engine != engineColabComfy && req.Engine != engineLocalFFmpeg {
		return StudioRecipe{}, fmt.Errorf("未知引擎: %s", req.Engine)
	}
	existing, err := findStudioRecipe(dataDir, id)
	if err == nil && existing != nil {
		if existing.Builtin {
			req.Builtin = true
			req.UserModified = true
		} else {
			req.Builtin = false
			req.UserModified = false
		}
		if req.Order == 0 {
			req.Order = existing.Order
		}
		if req.SchemaVersion == 0 {
			req.SchemaVersion = existing.SchemaVersion
		}
	} else {
		req.Builtin = false
		req.UserModified = false
		if req.Order == 0 {
			req.Order = 500
		}
	}
	if req.MediaType == "" {
		req.MediaType = "image"
	}
	path := filepath.Join(studioRecipesDir(dataDir), req.ID+".json")
	if err := writeStudioJSONAtomic(path, req); err != nil {
		return StudioRecipe{}, err
	}
	return req, nil
}

func resetBuiltinStudioRecipe(dataDir, id string) (StudioRecipe, error) {
	wantID := strings.TrimSpace(id)
	if wantID == "" {
		return StudioRecipe{}, fmt.Errorf("recipe id required")
	}
	for _, b := range builtinStudioRecipes() {
		if b.ID == wantID {
			b.UserModified = false
			path := filepath.Join(studioRecipesDir(dataDir), b.ID+".json")
			if err := writeStudioJSONAtomic(path, b); err != nil {
				return StudioRecipe{}, err
			}
			return b, nil
		}
	}
	return StudioRecipe{}, errStudioNotFound
}

func slugifyPresetID(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r == '_' || r == '-' || unicode.IsSpace(r):
			if b.Len() > 0 {
				b.WriteByte('_')
			}
		}
	}
	out := strings.Trim(b.String(), "_-")
	if len(out) > 40 {
		out = out[:40]
	}
	if len(out) < 2 {
		out = "custom_preset_" + strings.TrimPrefix(newStudioID("p"), "p_")
	}
	return out
}

func upsertStudioRecipePreset(dataDir, recipeID string, preset StudioRecipePreset) (StudioRecipe, error) {
	r, err := findStudioRecipe(dataDir, recipeID)
	if err != nil {
		return StudioRecipe{}, err
	}
	preset.Label = strings.TrimSpace(preset.Label)
	if preset.Label == "" {
		return StudioRecipe{}, fmt.Errorf("预设名称不能为空")
	}
	preset.ID = strings.TrimSpace(preset.ID)
	if preset.ID == "" {
		baseID := slugifyPresetID(preset.Label)
		preset.ID = baseID
		existingIDs := make(map[string]bool, len(r.Presets))
		for _, p := range r.Presets {
			existingIDs[p.ID] = true
		}
		for n := 2; existingIDs[preset.ID]; n++ {
			preset.ID = fmt.Sprintf("%s_%d", baseID, n)
		}
	}
	if !validRecipeIDRe.MatchString(preset.ID) {
		return StudioRecipe{}, fmt.Errorf("预设 ID 仅支持 2-64 位小写字母、数字、下划线或连字符")
	}
	if preset.Values == nil {
		preset.Values = map[string]any{}
	}
	replaced := false
	for i := range r.Presets {
		if r.Presets[i].ID == preset.ID {
			r.Presets[i] = preset
			replaced = true
			break
		}
	}
	if !replaced {
		r.Presets = append(r.Presets, preset)
	}
	return updateStudioRecipe(dataDir, r.ID, *r)
}

func deleteStudioRecipePreset(dataDir, recipeID, presetID string) (StudioRecipe, error) {
	r, err := findStudioRecipe(dataDir, recipeID)
	if err != nil {
		return StudioRecipe{}, err
	}
	pid := strings.TrimSpace(presetID)
	idx := -1
	for i, p := range r.Presets {
		if p.ID == pid {
			idx = i
			break
		}
	}
	if idx < 0 {
		return StudioRecipe{}, errStudioNotFound
	}
	r.Presets = append(r.Presets[:idx], r.Presets[idx+1:]...)
	return updateStudioRecipe(dataDir, r.ID, *r)
}

func deleteCustomStudioRecipe(dataDir, id string) error {
	r, err := findStudioRecipe(dataDir, id)
	if err != nil {
		return err
	}
	if r.Builtin {
		return errors.New("内置配方不可删除")
	}
	path := filepath.Join(studioRecipesDir(dataDir), id+".json")
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func mustRawJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return json.RawMessage(b)
}

func bailianModelOptions() []StudioRecipeOption {
	opts := defaultStudioRuntimeConfig().BailianModels.ImageModels
	return append([]StudioRecipeOption(nil), opts...)
}

func bailianVideoModelOptions() []StudioRecipeOption {
	return []StudioRecipeOption{
		{Value: "auto_default", Label: "通道默认模型"},
		{Value: "happywan", Label: "HappyWan (音画同步)"},
		{Value: "wan3.0-video", Label: "Wan 3.0 Video"},
		{Value: "happyhorse-1.1-i2v", Label: "HappyHorse 1.1 I2V"},
	}
}

func colabRatioOptions() []StudioRecipeOption {
	return []StudioRecipeOption{
		{Value: "3:4", Label: "3:4 竖图", Width: 896, Height: 1152},
		{Value: "9:16", Label: "9:16 手机", Width: 768, Height: 1344},
		{Value: "1:1", Label: "1:1 方图", Width: 1024, Height: 1024},
		{Value: "16:9", Label: "16:9 横屏", Width: 1344, Height: 768},
		{Value: "custom", Label: "自定义", Width: 1024, Height: 1024},
	}
}

func colabScail2RatioOptions() []StudioRecipeOption {
	return []StudioRecipeOption{
		{Value: "9:16", Label: "9:16 竖屏 (512×896 推荐)", Width: 512, Height: 896},
		{Value: "16:9", Label: "16:9 横屏 (896×512)", Width: 896, Height: 512},
		{Value: "9:16_hd", Label: "9:16 较高 (576×1024 仅动画)", Width: 576, Height: 1024},
		{Value: "16:9_hd", Label: "16:9 较高 (1024×576 仅动画)", Width: 1024, Height: 576},
		{Value: "1:1", Label: "1:1 方屏 (704×704)", Width: 704, Height: 704},
	}
}

func colabMinimaxVideoRatioOptions() []StudioRecipeOption {
	return []StudioRecipeOption{
		{Value: "16:9", Label: "16:9 标清 (864×480 极速)", Width: 864, Height: 480},
		{Value: "9:16", Label: "9:16 竖屏 (480×864 极速)", Width: 480, Height: 864},
		{Value: "1:1", Label: "1:1 方屏 (640×640)", Width: 640, Height: 640},
		{Value: "16:9_hd", Label: "16:9 高清 (1280×736)", Width: 1280, Height: 736},
		{Value: "9:16_hd", Label: "9:16 高清 (736×1280)", Width: 736, Height: 1280},
	}
}

func colabCustomDimInputs() []StudioRecipeInput {
	return []StudioRecipeInput{
		{Key: "custom_width", Type: "number", Label: "自定义宽度 (32倍数)", Default: 1024, Min: ptrF64(512), Max: ptrF64(2048), Step: ptrF64(32), Advanced: true},
		{Key: "custom_height", Type: "number", Label: "自定义高度 (32倍数)", Default: 1024, Min: ptrF64(512), Max: ptrF64(2048), Step: ptrF64(32), Advanced: true},
	}
}

func colabTelaBackendInput(conds ...StudioFieldCondition) StudioRecipeInput {
	return StudioRecipeInput{
		Key:      "runtime_backend",
		Type:     "select",
		Label:    "推理引擎",
		Default:  "auto",
		Advanced: false,
		ShowWhen: conds,
		Options: []StudioRecipeOption{
			{Value: "auto", Label: "自动 (L4/G4 优先 ⚡Tela · A100/H100 走 ComfyUI)"},
			{Value: "tela", Label: "⚡ Tela 极速引擎 (仅 L4 / G4)"},
			{Value: "comfyui", Label: "ComfyUI 标准引擎 (全卡兼容)"},
		},
	}
}

const colabFlux3Sigmas = "1.0000000000, 0.9904716532, 0.9798020602, 0.9677731228, 0.9541073887, 0.9384463868, 0.9203187251, 0.8990918264, 0.8738965952, 0.8435054773, 0.8061264056, 0.7590361446, 0.6978851964, 0.6152707902, 0.4974874372, 0.3160054720, 0.0000000000"

const colabMiniMaxH3Sigmas = "1.0, 0.9675236940383911, 0.8875485062599182, 0.75, 0.5327739119529724, 0.23200887441635132, 0.0"

func builtinStudioRecipes() []StudioRecipe {
	return []StudioRecipe{
		{
			ID:            "bl_t2i",
			Name:          "百炼 · 文生图",
			Subtitle:      "云端秒出，免等 GPU 开机",
			Engine:        engineBailianBL,
			MediaType:     "image",
			Category:      "generate",
			SchemaVersion: 2,
			Capability:    "image.generate",
			Tags:          []string{"云端秒出", "中文强", "零冷启"},
			Builtin:       true,
			Order:         10,
			Inputs: []StudioRecipeInput{
				{Key: "prompt", Type: "textarea", Label: "画面描述", Required: true, Placeholder: "输入画面描述、风格、光线、构图…"},
				{Key: "model", Type: "channel_model_select", Label: "模型", Default: "auto_default", Options: bailianModelOptions()},
				{Key: "size", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: []StudioRecipeOption{
					{Value: "3:4", Label: "3:4 竖图"},
					{Value: "9:16", Label: "9:16 手机"},
					{Value: "1:1", Label: "1:1 方图"},
					{Value: "16:9", Label: "16:9 横屏"},
					{Value: "4:3", Label: "4:3 横图"},
				}},
				{Key: "n", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词", Advanced: true, Placeholder: "不想出现的元素（可选）"},
				{Key: "prompt_extend", Type: "toggle", Label: "智能扩写提示词", Default: true, Advanced: true},
				{Key: "watermark", Type: "toggle", Label: "添加水印", Default: false, Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Bailian: mustRawJSON(map[string]any{
				"command": []string{"image", "generate"},
				"arg_map": map[string]string{
					"prompt":          "--prompt",
					"model":           "--model",
					"size":            "--size",
					"n":               "--n",
					"negative_prompt": "--negative-prompt",
					"prompt_extend":   "--prompt-extend",
					"watermark":       "--watermark",
					"seed":            "--seed",
				},
			}),
		},
		{
			ID:            "bl_img_edit",
			Name:          "百炼 · 改图与融合",
			Subtitle:      "单图精修或多图创意合成",
			Engine:        engineBailianBL,
			MediaType:     "image",
			Category:      "edit",
			SchemaVersion: 2,
			Capability:    "image.edit",
			Tags:          []string{"多图编辑", "云端秒出"},
			Builtin:       true,
			Order:         20,
			Inputs: []StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "参考图", Required: true, Min: ptrF64(1), Max: ptrF64(4), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "修改指令", Required: true, Placeholder: "描述要修改或融合的内容…"},
				{Key: "model", Type: "channel_model_select", Label: "模型", Default: "auto_default", Options: bailianModelOptions()},
				{Key: "size", Type: "ratio_chips", Label: "输出比例", Default: "", Options: []StudioRecipeOption{
					{Value: "", Label: "自动"},
					{Value: "3:4", Label: "3:4"},
					{Value: "9:16", Label: "9:16"},
					{Value: "1:1", Label: "1:1"},
					{Value: "16:9", Label: "16:9"},
				}},
				{Key: "n", Type: "stepper", Label: "张数", Default: 1, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词", Advanced: true, Placeholder: "不想出现的元素（可选）"},
				{Key: "prompt_extend", Type: "toggle", Label: "智能扩写指令", Default: true, Advanced: true},
				{Key: "watermark", Type: "toggle", Label: "添加水印", Default: false, Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Bailian: mustRawJSON(map[string]any{
				"command": []string{"image", "edit"},
				"arg_map": map[string]string{
					"images":          "--image",
					"prompt":          "--prompt",
					"model":           "--model",
					"size":            "--size",
					"n":               "--n",
					"negative_prompt": "--negative-prompt",
					"prompt_extend":   "--prompt-extend",
					"watermark":       "--watermark",
					"seed":            "--seed",
				},
			}),
		},
		{
			ID:            "colab_qwen21_t2i",
			Name:          "千问 2.1 Turbo · 文生图",
			Subtitle:      "8 步极速出图 · 顶级中文理解与文字排版",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "generate",
			SchemaVersion: 2,
			Family:        "qwen_image_2.1",
			MinVRAMGB:     24,
			Tags:          []string{"8步极速", "中文排版", "L4"},
			Builtin:       true,
			Order:         30,
			Defaults: map[string]string{
				"diffusion_model": "qwen_image_2.1_turbo_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_8b_int8_convrot.safetensors",
				"vae":             "qwen_image_2.1_vae_bf16.safetensors",
			},
			Inputs: append([]StudioRecipeInput{
				{Key: "prompt", Type: "textarea", Label: "画面描述", Required: true, Placeholder: "支持长段精准中文描述、人物服饰与画面文字…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "qwen_image_2.1_turbo_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "功能 / 风格 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: colabRatioOptions()},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词", Advanced: true, Default: ""},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			}, colabCustomDimInputs()...),
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "qwen_image", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "QwenImage21Cache", "inputs": map[string]any{"model": []any{"1", 0}, "device": "auto", "dtype": "default"}},
					"5":  map[string]any{"class_type": "TextEncodeQwenImage21", "inputs": map[string]any{"clip": []any{"2", 0}, "vae": []any{"3", 0}, "prompt": "{{prompt}}", "negative_prompt": "{{negative_prompt}}", "resolution": 1024}},
					"6":  map[string]any{"class_type": "EmptyLatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
					"7":  map[string]any{"class_type": "CFGGuider", "inputs": map[string]any{"model": []any{"4", 0}, "positive": []any{"5", 0}, "negative": []any{"5", 1}, "cfg": 1.0}},
					"8":  map[string]any{"class_type": "RandomNoise", "inputs": map[string]any{"noise_seed": "{{seed}}"}},
					"9":  map[string]any{"class_type": "KSamplerSelect", "inputs": map[string]any{"sampler_name": "euler"}},
					"10": map[string]any{"class_type": "ManualSigmas", "inputs": map[string]any{"sigmas": "1.0, 0.978453, 0.95418, 0.926626, 0.89508, 0.845148, 0.704534, 0.414568, 0"}},
					"11": map[string]any{"class_type": "SamplerCustomAdvanced", "inputs": map[string]any{"noise": []any{"8", 0}, "guider": []any{"7", 0}, "sampler": []any{"9", 0}, "sigmas": []any{"10", 0}, "latent_image": []any{"6", 0}}},
					"12": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"11", 0}, "vae": []any{"3", 0}}},
					"13": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"12", 0}, "filename_prefix": "{{prefix}}"}},
				},
				"macros": map[string]any{
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_qwen21_edit",
			Name:          "千问 2.1 Turbo · 多图编辑/换脸/移除",
			Subtitle:      "9 步锁脸 / 多图同框 / 万物移除 / 换头换身",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "edit",
			SchemaVersion: 2,
			Family:        "qwen_image_2.1",
			MinVRAMGB:     24,
			Tags:          []string{"多图锁脸", "万物移除", "换头换身"},
			Builtin:       true,
			Order:         40,
			Defaults: map[string]string{
				"diffusion_model": "qwen_image_2.1_turbo_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_8b_int8_convrot.safetensors",
				"vae":             "qwen_image_2.1_vae_bf16.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "qw21_consistency",
					Label: "一致性锁脸",
					Values: map[string]any{
						"loras": []map[string]any{
							{"name": "Qwen2.1 一致性无偏移_GH_V1.0.safetensors", "strength": 0.7},
						},
					},
				},
				{
					ID:    "qw21_remove",
					Label: "万物移除",
					Values: map[string]any{
						"loras": []map[string]any{
							{"name": "Qwen2.1_万物移除Remove_GH.safetensors", "strength": 1.0},
						},
					},
				},
				{
					ID:    "qw21_outpaint_ref",
					Label: "智能扩图",
					Values: map[string]any{
						"loras": []map[string]any{
							{"name": "Qwen2.1_扩图_GH_3750.safetensors", "strength": 0.7},
						},
					},
				},
				{
					ID:    "qw21_head_swap",
					Label: "人物换头",
					Values: map[string]any{
						"loras": []map[string]any{
							{"name": "Qwen21-换头bfs_head_v1.1_qwen_2.1.safetensors", "strength": 0.8},
						},
					},
				},
				{
					ID:    "qw21_body_swap",
					Label: "人物换身",
					Values: map[string]any{
						"loras": []map[string]any{
							{"name": "Qwen21-换身bfs_body_swap_v1.0_qwen_2.1.safetensors", "strength": 0.8},
						},
					},
				},
				{
					ID:    "qw21_nolora",
					Label: "纯原版编辑",
					Values: map[string]any{
						"loras": []any{},
					},
				},
			},
			Inputs: append([]StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "参考图（按 <image1>、<image2> 顺序）", Required: true, Min: ptrF64(1), Max: ptrF64(4), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "编辑指令", Required: true, Placeholder: "例如：保持<image1>中人物面部特征与服饰一致，置身于…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "qwen_image_2.1_turbo_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "一致性 / 功能 LoRA", Max: ptrF64(4), Default: []map[string]any{
					{"name": "Qwen2.1 一致性无偏移_GH_V1.0.safetensors", "strength": 0.7},
				}},
				{Key: "ratio", Type: "ratio_chips", Label: "输出画幅", Default: "3:4", Options: colabRatioOptions()},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 1, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词", Advanced: true, Default: ""},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			}, colabCustomDimInputs()...),
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "qwen_image", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "QwenImage21Cache", "inputs": map[string]any{"model": []any{"1", 0}, "device": "auto", "dtype": "default"}},
					"5":  map[string]any{"class_type": "TextEncodeQwenImage21", "inputs": map[string]any{"clip": []any{"2", 0}, "vae": []any{"3", 0}, "prompt": "{{prompt}}", "negative_prompt": "{{negative_prompt}}", "resolution": 0}},
					"6":  map[string]any{"class_type": "EmptyLatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
					"7":  map[string]any{"class_type": "CFGGuider", "inputs": map[string]any{"model": []any{"4", 0}, "positive": []any{"5", 0}, "negative": []any{"5", 1}, "cfg": 1.0}},
					"8":  map[string]any{"class_type": "RandomNoise", "inputs": map[string]any{"noise_seed": "{{seed}}"}},
					"9":  map[string]any{"class_type": "KSamplerSelect", "inputs": map[string]any{"sampler_name": "euler"}},
					"10": map[string]any{"class_type": "ManualSigmas", "inputs": map[string]any{"sigmas": "1.0, 0.978453, 0.954180, 0.926626, 0.895080, 0.845148, 0.704534, 0.414568, 0.150000, 0"}},
					"11": map[string]any{"class_type": "SamplerCustomAdvanced", "inputs": map[string]any{"noise": []any{"8", 0}, "guider": []any{"7", 0}, "sampler": []any{"9", 0}, "sigmas": []any{"10", 0}, "latent_image": []any{"6", 0}}},
					"12": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"11", 0}, "vae": []any{"3", 0}}},
					"13": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"12", 0}, "filename_prefix": "{{prefix}}"}},
				},
				"macros": map[string]any{
					"image_list": map[string]any{
						"param":            "images",
						"target_node":      "5",
						"input_prefix":     "images.image_",
						"start_index":      1,
						"megapixels":       1.0,
						"resolution_steps": 32,
						"node_id_start":    200,
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_krea2_t2i",
			Name:          "Krea2 · 唯美 / 图生图",
			Subtitle:      "丰富 LoRA 配方 · 支持图生图与 2K 分阶段双采",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "generate",
			SchemaVersion: 2,
			Family:        "krea2",
			MinVRAMGB:     24,
			Tags:          []string{"唯美人像", "图生图", "双采精修"},
			Builtin:       true,
			Order:         50,
			CustomNodes: []string{
				"https://github.com/nova452/ComfyUI-ConditioningKrea2Rebalance.git",
			},
			Defaults: map[string]string{
				"diffusion_model": "krea2_turbo_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_4b_fp8_scaled.safetensors",
				"vae":             "qwen_image_vae.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "krea2_default",
					Label: "Turbo 原生",
					Values: map[string]any{
						"diffusion_model": "krea2_turbo_int8_convrot.safetensors",
						"loras":           []any{},
						"dual_pass":       false,
					},
				},
				{
					ID:    "krea2_softglow",
					Label: "唯美古风柔光",
					Values: map[string]any{
						"diffusion_model": "krea2_turbo_int8_convrot.safetensors",
						"loras": []map[string]any{
							{"name": "krea2_cc_fengqing_portrait.safetensors", "strength": 0.65},
							{"name": "krea2_xhs_classic.safetensors", "strength": 0.55},
						},
						"dual_pass": false,
					},
				},
				{
					ID:    "krea2_gilded",
					Label: "流金逆光大片",
					Values: map[string]any{
						"diffusion_model": "krea2_turbo_int8_convrot.safetensors",
						"loras": []map[string]any{
							{"name": "krea2_mj_gilded_luminous.safetensors", "strength": 0.7},
							{"name": "krea2_afterlight_v1.safetensors", "strength": 0.6},
							{"name": "krea2_xiaozhi_texture.safetensors", "strength": 0.4},
						},
						"dual_pass": false,
					},
				},
				{
					ID:    "krea2_moody_2pass",
					Label: "Moody 写实双采",
					Values: map[string]any{
						"diffusion_model": "Krea2-Moody-Mix-premium_int8_convrot.safetensors",
						"loras":           []any{},
						"dual_pass":       true,
					},
				},
			},
			Inputs: append([]StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "底图 (可选，传入即图生图精修)", Max: ptrF64(1), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "画面描述", Required: true, Placeholder: "描述人物神态、服饰材质、光线氛围、镜头景深…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "krea2_turbo_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "风格 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: colabRatioOptions()},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "denoise", Type: "number", Label: "重绘幅度 (图生图)", Default: 0.6, Min: ptrF64(0.15), Max: ptrF64(1.0), Step: ptrF64(0.05)},
				{Key: "dual_pass", Type: "toggle", Label: "双采极清放大 (1.5x)", Default: false},
				{Key: "loras_pass2", Type: "lora_stack", Label: "二采阶段追加 LoRA (可选)", Max: ptrF64(3), Default: []any{}, Advanced: true},
				{Key: "steps", Type: "number", Label: "一采步数", Default: 8, Min: ptrF64(4), Max: ptrF64(30), Step: ptrF64(1), Advanced: true},
				{Key: "sampler_name", Type: "select", Label: "采样器", Default: "euler", Advanced: true, Options: []StudioRecipeOption{
					{Value: "euler", Label: "euler"},
					{Value: "heunpp2", Label: "heunpp2"},
					{Value: "er_sde", Label: "er_sde"},
				}},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			}, colabCustomDimInputs()...),
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "krea2", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{prompt}}"}},
					"5":  map[string]any{"class_type": "ConditioningZeroOut", "inputs": map[string]any{"conditioning": []any{"4", 0}}},
					"6":  map[string]any{"class_type": "EmptyLatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
					"20": map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{image_1}}"}},
					"21": map[string]any{"class_type": "ImageScaleToTotalPixels", "inputs": map[string]any{"image": []any{"20", 0}, "upscale_method": "lanczos", "megapixels": 1.0, "resolution_steps": 16}},
					"22": map[string]any{"class_type": "VAEEncode", "inputs": map[string]any{"pixels": []any{"21", 0}, "vae": []any{"3", 0}}},
					"7": map[string]any{
						"class_type": "KSamplerAdvanced",
						"inputs": map[string]any{
							"model": []any{"1", 0}, "add_noise": "enable", "noise_seed": "{{seed}}",
							"steps": "{{steps}}", "cfg": 1.0, "sampler_name": "{{sampler_name}}", "scheduler": "simple",
							"positive": []any{"4", 0}, "negative": []any{"5", 0}, "latent_image": []any{"6", 0},
							"start_at_step": 0, "end_at_step": "{{steps}}", "return_with_leftover_noise": "disable",
						},
					},
					"8":  map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"7", 0}, "vae": []any{"3", 0}}},
					"9":  map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"8", 0}, "filename_prefix": "{{prefix}}"}},
					"10": map[string]any{"class_type": "LatentUpscaleBy", "inputs": map[string]any{"samples": []any{"7", 0}, "upscale_method": "bicubic", "scale_by": 1.5}},
					"11": map[string]any{
						"class_type": "KSamplerAdvanced",
						"inputs": map[string]any{
							"model": []any{"1", 0}, "add_noise": "enable", "noise_seed": "{{seed_plus_1}}",
							"steps": 10, "cfg": 1.0, "sampler_name": "{{sampler_name}}", "scheduler": "simple",
							"positive": []any{"4", 0}, "negative": []any{"5", 0}, "latent_image": []any{"10", 0},
							"start_at_step": 5, "end_at_step": 10, "return_with_leftover_noise": "disable",
						},
					},
					"12": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"11", 0}, "vae": []any{"3", 0}}},
					"13": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"12", 0}, "filename_prefix": "{{prefix}}_2x"}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param": "images",
							"when":  "non_empty",
							"if_true": map[string]any{
								"remove_nodes": []string{"6"},
								"patch_nodes": map[string]any{
									"7": map[string]any{"inputs": map[string]any{"latent_image": []any{"22", 0}, "start_at_step": "{{img2img_start_step}}"}},
								},
							},
							"if_false": map[string]any{
								"remove_nodes": []string{"20", "21", "22"},
								"patch_nodes": map[string]any{
									"7": map[string]any{"inputs": map[string]any{"latent_image": []any{"6", 0}, "start_at_step": 0}},
								},
							},
						},
						{
							"param": "dual_pass",
							"if_true": map[string]any{
								"patch_nodes": map[string]any{
									"7": map[string]any{"inputs": map[string]any{"return_with_leftover_noise": "enable"}},
								},
								"remove_nodes": []string{"8", "9"},
							},
							"if_false": map[string]any{
								"patch_nodes": map[string]any{
									"7": map[string]any{"inputs": map[string]any{"return_with_leftover_noise": "disable"}},
								},
								"remove_nodes": []string{"10", "11", "12", "13"},
							},
						},
					},
					"lora_chains": []map[string]any{
						{
							"param":         "loras",
							"base_ref":      []any{"1", 0},
							"node_id_start": 100,
						},
						{
							"param":             "loras_pass2",
							"follow_node_input": map[string]any{"node": "11", "input": "model"},
							"target_nodes":      []string{"11"},
							"node_id_start":     150,
						},
					},
				},
			}),
		},
		{
			ID:            "colab_krea2_edit",
			Name:          "Krea2 · 身份一致编辑 V2",
			Subtitle:      "保脸换装 / 换景 / 双图融合（Grounded Edit）",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "edit",
			SchemaVersion: 2,
			Family:        "krea2",
			MinVRAMGB:     24,
			Tags:          []string{"保脸编辑", "换装换景", "Krea2"},
			Builtin:       true,
			Order:         52,
			CustomNodes: []string{
				"https://github.com/lbouaraba/comfyui-krea2edit.git",
			},
			Defaults: map[string]string{
				"diffusion_model": "krea2_turbo_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_4b_fp8_scaled.safetensors",
				"vae":             "qwen_image_vae.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "k2_edit_identity",
					Label: "身份一致编辑 V2",
					Values: map[string]any{
						"loras": []map[string]any{
							{"name": "krea2_identity_edit_v2_r128.safetensors", "strength": 0.6},
						},
					},
				},
				{
					ID:    "k2_edit_general",
					Label: "通用图像编辑 V2",
					Values: map[string]any{
						"loras": []map[string]any{
							{"name": "krea2_general_edit_v2_r128.safetensors", "strength": 0.6},
						},
					},
				},
				{
					ID:    "k2_edit_dual",
					Label: "身份+通用双 LoRA",
					Values: map[string]any{
						"loras": []map[string]any{
							{"name": "krea2_general_edit_v2_r128.safetensors", "strength": 0.55},
							{"name": "krea2_identity_edit_v2_r128.safetensors", "strength": 0.55},
						},
					},
				},
			},
			Inputs: append([]StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "参考图 (第1张主图，可选第2张融合图)", Required: true, Min: ptrF64(1), Max: ptrF64(2), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "编辑指令 (推荐英文或简洁中文)", Required: true, Placeholder: "例如：Change her outfit to a silk evening gown under warm lantern light"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "krea2_turbo_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "Krea2 编辑 LoRA", Max: ptrF64(4), Default: []map[string]any{
					{"name": "krea2_identity_edit_v2_r128.safetensors", "strength": 0.6},
				}},
				{Key: "ratio", Type: "ratio_chips", Label: "输出画幅", Default: "3:4", Options: colabRatioOptions()},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 1, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "ref_boost", Type: "number", Label: "参考图保真权重", Default: 2.0, Min: ptrF64(0.5), Max: ptrF64(4.0), Step: ptrF64(0.25), Advanced: true},
				{Key: "steps", Type: "number", Label: "步数", Default: 8, Min: ptrF64(4), Max: ptrF64(20), Step: ptrF64(1), Advanced: true},
				{Key: "sampler_name", Type: "select", Label: "采样器", Default: "er_sde", Advanced: true, Options: []StudioRecipeOption{
					{Value: "er_sde", Label: "er_sde (推荐)"},
					{Value: "euler", Label: "euler"},
				}},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			}, colabCustomDimInputs()...),
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "krea2", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{image_1}}"}},
					"5":  map[string]any{"class_type": "ImageScaleToTotalPixels", "inputs": map[string]any{"image": []any{"4", 0}, "upscale_method": "lanczos", "megapixels": 1.0, "resolution_steps": 16}},
					"6":  map[string]any{"class_type": "VAEEncode", "inputs": map[string]any{"pixels": []any{"5", 0}, "vae": []any{"3", 0}}},
					"20": map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{image_2}}"}},
					"21": map[string]any{"class_type": "ImageScaleToTotalPixels", "inputs": map[string]any{"image": []any{"20", 0}, "upscale_method": "lanczos", "megapixels": 1.0, "resolution_steps": 8}},
					"22": map[string]any{"class_type": "VAEEncode", "inputs": map[string]any{"pixels": []any{"21", 0}, "vae": []any{"3", 0}}},
					"7":  map[string]any{"class_type": "EmptySD3LatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
					"8":  map[string]any{"class_type": "Krea2EditGroundedEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "prompt": "{{prompt}}", "image": []any{"5", 0}, "grounding_px": 768, "system_prompt": ""}},
					"9":  map[string]any{"class_type": "Krea2EditGroundedEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "prompt": "", "image": []any{"5", 0}, "grounding_px": 768, "system_prompt": ""}},
					"10": map[string]any{"class_type": "Krea2EditModelPatch", "inputs": map[string]any{"model": []any{"1", 0}, "source_latent": []any{"6", 0}, "ref_boost": "{{ref_boost}}", "ref_boost_a": 1.0, "fit_mode": "fit", "vae": []any{"3", 0}, "source_image": []any{"5", 0}, "target_latent": []any{"7", 0}, "ref_position": "aligned (trained)", "ref_position_a": "aligned (trained)"}},
					"11": map[string]any{"class_type": "KSampler", "inputs": map[string]any{"model": []any{"10", 0}, "seed": "{{seed}}", "steps": "{{steps}}", "cfg": 1.0, "sampler_name": "{{sampler_name}}", "scheduler": "simple", "positive": []any{"8", 0}, "negative": []any{"9", 0}, "latent_image": []any{"7", 0}, "denoise": 1.0}},
					"12": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"11", 0}, "vae": []any{"3", 0}}},
					"13": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"12", 0}, "filename_prefix": "{{prefix}}"}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param": "images",
							"when":  "len_gte",
							"value": 2,
							"if_true": map[string]any{
								"patch_nodes": map[string]any{
									"8":  map[string]any{"inputs": map[string]any{"image_b": []any{"21", 0}}},
									"9":  map[string]any{"inputs": map[string]any{"image_b": []any{"21", 0}}},
									"10": map[string]any{"inputs": map[string]any{"source_latent_b": []any{"22", 0}, "source_image_b": []any{"21", 0}}},
								},
							},
							"if_false": map[string]any{
								"remove_nodes": []string{"20", "21", "22"},
							},
						},
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_zit_t2i",
			Name:          "Z-Image Turbo (ZIT) · 写实 / 图生图",
			Subtitle:      "8 步极速出图 · 零插件快启 · 支持图生图与正负滑块",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "generate",
			SchemaVersion: 2,
			Family:        "z_image",
			MinVRAMGB:     16,
			Tags:          []string{"8步极速", "写实人像", "滑块LoRA"},
			Builtin:       true,
			Order:         55,
			Defaults: map[string]string{
				"diffusion_model": "z_image_turbo_bf16.safetensors",
				"text_encoder":    "qwen_3_4b.safetensors",
				"vae":             "ae.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "zit_official",
					Label: "官方 ZIT Turbo",
					Values: map[string]any{
						"diffusion_model": "z_image_turbo_bf16.safetensors",
						"loras":           []any{},
						"steps":           8,
						"cfg":             1.0,
						"shift":           3.0,
						"sampler_name":    "euler",
						"scheduler":       "simple",
					},
				},
				{
					ID:    "zit_intorealism_v30",
					Label: "IntoRealism V3 (FP8)",
					Values: map[string]any{
						"diffusion_model": "ZIT-现实主义intorealism_zitV30.safetensors",
						"loras":           []any{},
						"steps":           8,
						"cfg":             1.0,
						"shift":           3.0,
						"sampler_name":    "euler",
						"scheduler":       "simple",
					},
				},
				{
					ID:    "zit_asian_photolab",
					Label: "亚洲写实 + PhotoLab",
					Values: map[string]any{
						"diffusion_model": "zit_intorealism_asian_v20_fp8.safetensors",
						"loras": []map[string]any{
							{"name": "zit_photolab_v2.safetensors", "strength": 0.6},
						},
						"steps":        8,
						"cfg":          1.0,
						"shift":        3.0,
						"sampler_name": "euler",
						"scheduler":    "simple",
					},
				},
				{
					ID:    "zit_moody_chiaroscuro",
					Label: "Moody 电影明暗光",
					Values: map[string]any{
						"diffusion_model": "Z-image-ZiT-moodyRealMix_zitV1-fp8.safetensors",
						"loras": []map[string]any{
							{"name": "zit_chiaroscuro_lighting.safetensors", "strength": 0.7},
						},
						"steps":        8,
						"cfg":          1.0,
						"shift":        3.0,
						"sampler_name": "euler",
						"scheduler":    "simple",
					},
				},
				{
					ID:    "zit_beyond_reality",
					Label: "超越真实 V30",
					Values: map[string]any{
						"diffusion_model": "zit_beyond_reality_v30.safetensors",
						"loras":           []any{},
						"steps":           10,
						"cfg":             1.0,
						"shift":           3.0,
						"sampler_name":    "euler",
						"scheduler":       "simple",
					},
				},
			},
			Inputs: append([]StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "底图 (可选，传入即图生图重绘)", Max: ptrF64(1), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "画面描述", Required: true, Placeholder: "支持中英文写实人像、光影材质、画面文字描述…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "z_image_turbo_bf16.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "风格 / 滑块 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: colabRatioOptions()},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "denoise", Type: "number", Label: "重绘幅度 (图生图)", Default: 0.65, Min: ptrF64(0.15), Max: ptrF64(1.0), Step: ptrF64(0.05)},
				{Key: "steps", Type: "number", Label: "步数", Default: 8, Min: ptrF64(4), Max: ptrF64(30), Step: ptrF64(1), Advanced: true},
				{Key: "cfg", Type: "number", Label: "CFG", Default: 1.0, Min: ptrF64(1.0), Max: ptrF64(5.0), Step: ptrF64(0.5), Advanced: true},
				{Key: "shift", Type: "number", Label: "AuraFlow 位移 (Shift)", Default: 3.0, Min: ptrF64(1.0), Max: ptrF64(7.0), Step: ptrF64(0.5), Advanced: true},
				{Key: "sampler_name", Type: "select", Label: "采样器", Default: "euler", Advanced: true, Options: []StudioRecipeOption{
					{Value: "euler", Label: "euler (推荐)"},
					{Value: "er_sde", Label: "er_sde"},
					{Value: "res_multistep", Label: "res_multistep"},
					{Value: "dpmpp_2m", Label: "dpmpp_2m"},
				}},
				{Key: "scheduler", Type: "select", Label: "调度器", Default: "simple", Advanced: true, Options: []StudioRecipeOption{
					{Value: "simple", Label: "simple"},
					{Value: "sgm_uniform", Label: "sgm_uniform"},
					{Value: "beta", Label: "beta"},
				}},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词（CFG=1 时自动忽略）", Default: "", Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			}, colabCustomDimInputs()...),
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "lumina2", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "ModelSamplingAuraFlow", "inputs": map[string]any{"model": []any{"1", 0}, "shift": "{{shift}}"}},
					"5":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{prompt}}"}},
					"6":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{negative_prompt}}"}},
					"7":  map[string]any{"class_type": "EmptySD3LatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
					"20": map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{image_1}}"}},
					"21": map[string]any{"class_type": "ImageScaleToTotalPixels", "inputs": map[string]any{"image": []any{"20", 0}, "upscale_method": "lanczos", "megapixels": 1.0, "resolution_steps": 16}},
					"22": map[string]any{"class_type": "VAEEncode", "inputs": map[string]any{"pixels": []any{"21", 0}, "vae": []any{"3", 0}}},
					"8":  map[string]any{"class_type": "KSampler", "inputs": map[string]any{"model": []any{"4", 0}, "seed": "{{seed}}", "steps": "{{steps}}", "cfg": "{{cfg}}", "sampler_name": "{{sampler_name}}", "scheduler": "{{scheduler}}", "positive": []any{"5", 0}, "negative": []any{"6", 0}, "latent_image": []any{"7", 0}, "denoise": 1.0}},
					"9":  map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"8", 0}, "vae": []any{"3", 0}}},
					"10": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"9", 0}, "filename_prefix": "{{prefix}}"}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param": "images",
							"when":  "non_empty",
							"if_true": map[string]any{
								"remove_nodes": []string{"7"},
								"patch_nodes": map[string]any{
									"8": map[string]any{"inputs": map[string]any{"latent_image": []any{"22", 0}, "denoise": "{{denoise}}"}},
								},
							},
							"if_false": map[string]any{
								"remove_nodes": []string{"20", "21", "22"},
								"patch_nodes": map[string]any{
									"8": map[string]any{"inputs": map[string]any{"latent_image": []any{"7", 0}, "denoise": 1.0}},
								},
							},
						},
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_moss_t2i",
			Name:          "MOSS-Image · 精绘 / 漫转真",
			Subtitle:      "5.4GB 轻底模 + Qwen3.5-9B · Spectrum 加速与漫转真",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "generate",
			SchemaVersion: 2,
			Family:        "moss_image",
			MinVRAMGB:     24,
			Tags:          []string{"长提示词", "Spectrum加速", "漫转真"},
			Builtin:       true,
			Order:         60,
			CustomNodes: []string{
				"https://github.com/Rkkss/ComfyUI-Spectrum-MOSS.git",
			},
			Defaults: map[string]string{
				"diffusion_model": "moss_image_sft_int8_convrot.safetensors",
				"text_encoder":    "qwen3.5_9b_int8_convrot.safetensors",
				"vae":             "flux2-vae_small.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "moss_sft",
					Label: "官方 SFT + Spectrum",
					Values: map[string]any{
						"diffusion_model": "moss_image_sft_int8_convrot.safetensors",
						"use_spectrum":    true,
						"steps":           25,
					},
				},
				{
					ID:    "moss_paxsinica",
					Label: "PaxSinica V3 古风",
					Values: map[string]any{
						"diffusion_model": "Moss-PaxSinica_V3_int8_convrot.safetensors",
						"use_spectrum":    true,
						"steps":           25,
					},
				},
				{
					ID:    "moss_real2anime",
					Label: "动漫转真实",
					Values: map[string]any{
						"diffusion_model": "Moss-PaxSinica_V3_int8_convrot.safetensors",
						"loras": []map[string]any{
							{"name": "Moss-漫转真real2anime.safetensors", "strength": 1.0},
						},
						"use_spectrum": true,
						"steps":        25,
						"denoise":      0.85,
					},
				},
				{
					ID:    "moss_turbo",
					Label: "MOSS Turbo 8步",
					Values: map[string]any{
						"diffusion_model": "Moss_Turbo-winpic_v1_int8.safetensors",
						"use_spectrum":    false,
						"steps":           8,
					},
				},
			},
			Inputs: append([]StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "底图 (可选，传入即图生图/漫转真)", Max: ptrF64(1), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "画面描述", Required: true, Placeholder: "支持超长中文细节描述与写实柔光人像…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "moss_image_sft_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "风格 / 功能 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: colabRatioOptions()},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "denoise", Type: "number", Label: "重绘幅度 (图生图)", Default: 0.75, Min: ptrF64(0.15), Max: ptrF64(1.0), Step: ptrF64(0.05)},
				{Key: "use_spectrum", Type: "toggle", Label: "Spectrum 自适应加速", Default: true},
				{Key: "steps", Type: "number", Label: "步数", Default: 25, Min: ptrF64(6), Max: ptrF64(40), Step: ptrF64(1), Advanced: true},
				{Key: "cfg", Type: "number", Label: "CFG", Default: 2.5, Min: ptrF64(1.0), Max: ptrF64(7.0), Step: ptrF64(0.5), Advanced: true},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词（柔光建议留空）", Default: "", Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			}, colabCustomDimInputs()...),
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "moss_image", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "ModelAttentionBackend", "inputs": map[string]any{"model": []any{"1", 0}, "attention": "comfy kitchen attention"}},
					"5":  map[string]any{"class_type": "SkipLayerGuidanceDiTSimple", "inputs": map[string]any{"model": []any{"4", 0}, "double_layers": "", "single_layers": "22", "start_percent": 0.0, "end_percent": 1.0}},
					"6":  map[string]any{"class_type": "SpectrumMOSSImageAdaptive", "inputs": map[string]any{"model": []any{"5", 0}, "warmup_steps": 7, "detail_guard_steps": 1, "tail_actual_steps": 1, "post_guard_horizon_cap": 2, "window_size": 2.0, "flex_window": 0.5, "cache_device": "main_device", "error_tolerance": 1.0, "debug": false, "warn_unverified_sampler": false}},
					"7":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{prompt}}"}},
					"8":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{negative_prompt}}"}},
					"9":  map[string]any{"class_type": "EmptyFlux2LatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
					"20": map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{image_1}}"}},
					"21": map[string]any{"class_type": "ImageScaleToTotalPixels", "inputs": map[string]any{"image": []any{"20", 0}, "upscale_method": "lanczos", "megapixels": 1.2, "resolution_steps": 32}},
					"22": map[string]any{"class_type": "VAEEncode", "inputs": map[string]any{"pixels": []any{"21", 0}, "vae": []any{"3", 0}}},
					"10": map[string]any{"class_type": "KSampler", "inputs": map[string]any{"model": []any{"6", 0}, "seed": "{{seed}}", "steps": "{{steps}}", "cfg": "{{cfg}}", "sampler_name": "er_sde", "scheduler": "simple", "positive": []any{"7", 0}, "negative": []any{"8", 0}, "latent_image": []any{"9", 0}, "denoise": 1.0}},
					"11": map[string]any{"class_type": "VAEDecodeTiled", "inputs": map[string]any{"samples": []any{"10", 0}, "vae": []any{"3", 0}, "tile_size": 512, "overlap": 64, "temporal_size": 64, "temporal_overlap": 8}},
					"12": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"11", 0}, "filename_prefix": "{{prefix}}"}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param":   "use_spectrum",
							"if_true": map[string]any{},
							"if_false": map[string]any{
								"remove_nodes": []string{"6"},
								"patch_nodes": map[string]any{
									"10": map[string]any{"inputs": map[string]any{"model": []any{"5", 0}}},
								},
							},
						},
						{
							"param": "images",
							"when":  "non_empty",
							"if_true": map[string]any{
								"remove_nodes": []string{"9"},
								"patch_nodes": map[string]any{
									"10": map[string]any{"inputs": map[string]any{"latent_image": []any{"22", 0}, "denoise": "{{denoise}}"}},
								},
							},
							"if_false": map[string]any{
								"remove_nodes": []string{"20", "21", "22"},
								"patch_nodes": map[string]any{
									"10": map[string]any{"inputs": map[string]any{"latent_image": []any{"9", 0}, "denoise": 1.0}},
								},
							},
						},
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_flux3_klein",
			Name:          "FLUX.3 Klein · 轻量旗舰 & 编辑",
			Subtitle:      "5.4GB 新代架构 · Qwen3-VL 编码 · 支持文生图与多图融合",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "generate",
			SchemaVersion: 3,
			Family:        "flux3",
			MinVRAMGB:     24,
			Tags:          []string{"FLUX.3", "轻量化", "多图编辑"},
			Builtin:       true,
			Order:         70,
			Defaults: map[string]string{
				"diffusion_model": "flux3_image_klein_sd_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_4b_int8_convrot.safetensors",
				"vae":             "flux2-vae.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "flux3_sd_int8",
					Label: "Klein SD INT8 (5.4GB)",
					Values: map[string]any{
						"diffusion_model": "flux3_image_klein_sd_int8_convrot.safetensors",
					},
				},
				{
					ID:    "flux3_std_int8",
					Label: "Klein 标准版 INT8",
					Values: map[string]any{
						"diffusion_model": "flux3_image_klein_int8_convrot.safetensors",
					},
				},
				{
					ID:    "flux3_sd_bf16",
					Label: "Klein SD BF16 (10.3GB)",
					Values: map[string]any{
						"diffusion_model": "flux3_image_klein_sd_bf16.safetensors",
					},
				},
			},
			Inputs: append([]StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "参考图 (可选，留空文生图，传入即参考编辑)", Max: ptrF64(3), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "画面描述 / 编辑指令", Required: true, Placeholder: "支持中文人物服饰描述，或 image1 与 image2 合影编辑…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "flux3_image_klein_sd_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "FLUX.3 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: colabRatioOptions()},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "sampler_name", Type: "select", Label: "采样器", Default: "euler", Advanced: true, Options: []StudioRecipeOption{
					{Value: "euler", Label: "euler"},
					{Value: "er_sde", Label: "er_sde"},
				}},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			}, colabCustomDimInputs()...),
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "flux3", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{prompt}}"}},
					"5":  map[string]any{"class_type": "ConditioningZeroOut", "inputs": map[string]any{"conditioning": []any{"4", 0}}},
					"6":  map[string]any{"class_type": "EmptyFlux2LatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
					"7":  map[string]any{"class_type": "BasicGuider", "inputs": map[string]any{"model": []any{"1", 0}, "conditioning": []any{"4", 0}}},
					"8":  map[string]any{"class_type": "RandomNoise", "inputs": map[string]any{"noise_seed": "{{seed}}"}},
					"9":  map[string]any{"class_type": "KSamplerSelect", "inputs": map[string]any{"sampler_name": "{{sampler_name}}"}},
					"10": map[string]any{"class_type": "ManualSigmas", "inputs": map[string]any{"sigmas": colabFlux3Sigmas}},
					"11": map[string]any{"class_type": "SamplerCustomAdvanced", "inputs": map[string]any{"noise": []any{"8", 0}, "guider": []any{"7", 0}, "sampler": []any{"9", 0}, "sigmas": []any{"10", 0}, "latent_image": []any{"6", 0}}},
					"12": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"11", 0}, "vae": []any{"3", 0}}},
					"13": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"12", 0}, "filename_prefix": "{{prefix}}"}},
					"20": map[string]any{"class_type": "ReferenceMultiLatent", "inputs": map[string]any{"positive": []any{"4", 0}, "negative": []any{"5", 0}, "vae": []any{"3", 0}, "resolution": "resize", "resolution.megapixels": 1.0}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param": "images",
							"when":  "non_empty",
							"if_true": map[string]any{
								"patch_nodes": map[string]any{
									"7": map[string]any{"inputs": map[string]any{"conditioning": []any{"20", 0}}},
								},
							},
							"if_false": map[string]any{
								"remove_nodes": []string{"5", "20"},
							},
						},
					},
					"image_list": map[string]any{
						"param":         "images",
						"target_node":   "20",
						"input_prefix":  "images.image",
						"start_index":   0,
						"scale_mode":    "none",
						"node_id_start": 200,
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_f2k_klein",
			Name:          "Flux.2 Klein (F2K 9B) · 棚拍写实 & 编辑",
			Subtitle:      "Qwen3-8B 编码 · 棚拍/换头特化/正负滑块通吃",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "generate",
			SchemaVersion: 2,
			Family:        "flux2_klein",
			MinVRAMGB:     24,
			Tags:          []string{"F2K 9B", "棚拍写实", "滑块LoRA"},
			Builtin:       true,
			Order:         75,
			Defaults: map[string]string{
				"diffusion_model": "F2K-9b-kleinova_30_fp8.safetensors",
				"text_encoder":    "qwen_3_8b_fp8mixed.safetensors",
				"vae":             "flux2-vae.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "f2k_kleinova",
					Label: "Kleinova v30 棚拍",
					Values: map[string]any{
						"diffusion_model": "F2K-9b-kleinova_30_fp8.safetensors",
						"steps":           8,
						"cfg":             1.0,
					},
				},
				{
					ID:    "f2k_moody_pro",
					Label: "MoodyDesire PRO",
					Values: map[string]any{
						"diffusion_model": "F2K-9b-moodyDesireMix_v20PRO_fp8.safetensors",
						"steps":           10,
						"cfg":             1.0,
					},
				},
				{
					ID:    "f2k_headswap",
					Label: "换头编辑 EDITHEADSWAP",
					Values: map[string]any{
						"diffusion_model": "F2K-9b-moodyDesireMix_v20EDITHEADSWAP_fp8.safetensors",
						"steps":           8,
						"cfg":             1.0,
					},
				},
				{
					ID:    "f2k_darkbeast",
					Label: "DarkBeast v2",
					Values: map[string]any{
						"diffusion_model": "F2K-9b-darkBeastMar0326Latest_dbkleinv2BFS.safetensors",
						"steps":           8,
						"cfg":             1.0,
					},
				},
			},
			Inputs: append([]StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "参考图 (可选，支持多图一致参考编辑)", Max: ptrF64(3), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "画面描述 / 编辑指令", Required: true, Placeholder: "支持摄影棚光影、服饰造型描述，或搭配参考图融合编辑…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "F2K-9b-kleinova_30_fp8.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "风格 / 滑块 / 一致性 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: colabRatioOptions()},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "steps", Type: "number", Label: "步数", Default: 8, Min: ptrF64(4), Max: ptrF64(30), Step: ptrF64(1), Advanced: true},
				{Key: "cfg", Type: "number", Label: "CFG", Default: 1.0, Min: ptrF64(1.0), Max: ptrF64(5.0), Step: ptrF64(0.5), Advanced: true},
				{Key: "sampler_name", Type: "select", Label: "采样器", Default: "euler", Advanced: true, Options: []StudioRecipeOption{
					{Value: "euler", Label: "euler"},
					{Value: "er_sde", Label: "er_sde"},
				}},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词", Default: "", Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			}, colabCustomDimInputs()...),
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "flux2", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{prompt}}"}},
					"5":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{negative_prompt}}"}},
					"6":  map[string]any{"class_type": "EmptyFlux2LatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
					"7":  map[string]any{"class_type": "CFGGuider", "inputs": map[string]any{"model": []any{"1", 0}, "positive": []any{"4", 0}, "negative": []any{"5", 0}, "cfg": "{{cfg}}"}},
					"8":  map[string]any{"class_type": "RandomNoise", "inputs": map[string]any{"noise_seed": "{{seed}}"}},
					"9":  map[string]any{"class_type": "KSamplerSelect", "inputs": map[string]any{"sampler_name": "{{sampler_name}}"}},
					"10": map[string]any{"class_type": "Flux2Scheduler", "inputs": map[string]any{"steps": "{{steps}}", "width": "{{width}}", "height": "{{height}}"}},
					"11": map[string]any{"class_type": "SamplerCustomAdvanced", "inputs": map[string]any{"noise": []any{"8", 0}, "guider": []any{"7", 0}, "sampler": []any{"9", 0}, "sigmas": []any{"10", 0}, "latent_image": []any{"6", 0}}},
					"12": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"11", 0}, "vae": []any{"3", 0}}},
					"13": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"12", 0}, "filename_prefix": "{{prefix}}"}},
				},
				"macros": map[string]any{
					"image_list": map[string]any{
						"param":            "images",
						"scale_mode":       "reference_latent_chain",
						"guider_node":      "7",
						"vae_ref":          []any{"3", 0},
						"pos_ref":          []any{"4", 0},
						"neg_ref":          []any{"5", 0},
						"megapixels":       1.0,
						"resolution_steps": 8,
						"node_id_start":    200,
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_minimax_h3",
			Name:          "MiniMax H3 Image · 旗舰二合一",
			Subtitle:      "32B VLM 编码 · 6 步文生图与参考编辑（支持 ⚡Tela L4 流式与 ComfyUI）",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "generate",
			SchemaVersion: 5,
			Family:        "minimax_h3",
			MinVRAMGB:     40,
			Tags:          []string{"旗舰32B", "文生图+编辑", "6步极速"},
			Builtin:       true,
			TelaSupported: true,
			Order:         80,
			Defaults: map[string]string{
				"diffusion_model": "minimax_h3_image_pruned_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
				"vae":             "minimax_h3_image_vae_fp16.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "h3_img_std",
					Label: "标准旗舰 int8 (A100/H100)",
					Values: map[string]any{
						"diffusion_model": "minimax_h3_image_pruned_int8_convrot.safetensors",
						"text_encoder":    "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
					},
				},
				{
					ID:    "h3_img_compact",
					Label: "省显存 w4a8 + nvfp4 (24G可试)",
					Values: map[string]any{
						"diffusion_model": "minimax_h3_image_pruned_w4a8.safetensors",
						"text_encoder":    "qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors",
					},
				},
			},
			Inputs: append([]StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "参考图 (可选，传入即参考编辑)", Max: ptrF64(4), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "画面描述 / 编辑指令", Required: true, Placeholder: "支持极细中文语义理解与多主体光影质感调度…"},
				colabTelaBackendInput(),
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "minimax_h3_image_pruned_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "MiniMax H3 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: colabRatioOptions()},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 1, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "text_encoder", Type: "asset_picker", Label: "32B 编码器", Role: "text_encoder", Default: "qwen3vl_32b_minimax_h3_int8_convrot.safetensors", Advanced: true},
				{Key: "sampler_name", Type: "select", Label: "采样器", Default: "euler", Advanced: true, Options: []StudioRecipeOption{
					{Value: "euler", Label: "euler"},
					{Value: "res_multistep", Label: "res_multistep"},
				}},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			}, colabCustomDimInputs()...),
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "minimax", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "MiniMaxH3ImageConditioning", "inputs": map[string]any{"clip": []any{"2", 0}, "vae": []any{"3", 0}, "prompt": "{{prompt}}", "width": "{{width}}", "height": "{{height}}"}},
					"5":  map[string]any{"class_type": "BasicGuider", "inputs": map[string]any{"model": []any{"1", 0}, "conditioning": []any{"4", 0}}},
					"6":  map[string]any{"class_type": "RandomNoise", "inputs": map[string]any{"noise_seed": "{{seed}}"}},
					"7":  map[string]any{"class_type": "KSamplerSelect", "inputs": map[string]any{"sampler_name": "{{sampler_name}}"}},
					"8":  map[string]any{"class_type": "ManualSigmas", "inputs": map[string]any{"sigmas": colabMiniMaxH3Sigmas}},
					"9":  map[string]any{"class_type": "SamplerCustomAdvanced", "inputs": map[string]any{"noise": []any{"6", 0}, "guider": []any{"5", 0}, "sampler": []any{"7", 0}, "sigmas": []any{"8", 0}, "latent_image": []any{"4", 1}}},
					"10": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"9", 0}, "vae": []any{"3", 0}}},
					"11": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"10", 0}, "filename_prefix": "{{prefix}}"}},
				},
				"macros": map[string]any{
					"image_list": map[string]any{
						"param":            "images",
						"target_node":      "4",
						"input_prefix":     "images.image_",
						"start_index":      0,
						"scale_mode":       "multiple_32",
						"resolution_steps": 32,
						"node_id_start":    200,
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_ideogram46",
			Name:          "Ideogram 4.6 · 排版 & 精准编辑",
			Subtitle:      "平面排版 / 文字海报 / MagicPrompt 与 Snapback 防走样",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "generate",
			SchemaVersion: 4,
			Family:        "ideogram_46",
			MinVRAMGB:     24,
			Tags:          []string{"文字排版", "MagicPrompt", "精准编辑"},
			Builtin:       true,
			TelaSupported: true,
			Order:         85,
			Defaults: map[string]string{
				"diffusion_model": "ideogram_4.6_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_8b_int8_convrot.safetensors",
				"vae":             "flux2-vae.safetensors",
			},
			Inputs: append([]StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "参考图 (可选，留空文生图，传入即精准编辑)", Max: ptrF64(2), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "排版描述 / 修改指令", Required: true, Placeholder: "支持精准中英文文字渲染与平面设计，如：把左侧长椅路人去掉并补全栏杆…"},
				colabTelaBackendInput(),
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "ideogram_4.6_int8_convrot.safetensors"},
				{Key: "use_magic_prompt", Type: "toggle", Label: "MagicPrompt 自动扩写 (ComfyUI 专用)", Default: true},
				{Key: "use_snapback", Type: "toggle", Label: "Snapback 未改区域防走样 (仅编辑)", Default: true, ShowWhen: []StudioFieldCondition{{Field: "images", NotEmpty: true}}},
				{Key: "loras", Type: "lora_stack", Label: "Ideogram LoRA (支持 Model+CLIP 双权重)", DualWeight: true, Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: colabRatioOptions()},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 1, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "steps", Type: "number", Label: "步数", Default: 12, Min: ptrF64(6), Max: ptrF64(24), Step: ptrF64(1), Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			}, colabCustomDimInputs()...),
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "ideogram4", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "LoraLoader", "inputs": map[string]any{"model": []any{"1", 0}, "clip": []any{"2", 0}, "lora_name": "qwen3vl_8b_ideogram_4.6_magic_prompt_lora_bf16.safetensors", "strength_model": 0.0, "strength_clip": 1.0}},
					"5":  map[string]any{"class_type": "Ideogram46MagicPrompt", "inputs": map[string]any{"clip": []any{"4", 1}, "prompt": "{{prompt}}", "seed": "{{seed}}", "max_length": 8192, "temperature": 0.7, "top_k": 20, "top_p": 0.8, "width": "{{width}}", "height": "{{height}}"}},
					"6":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": []any{"5", 0}}},
					"7":  map[string]any{"class_type": "ConditioningZeroOut", "inputs": map[string]any{"conditioning": []any{"6", 0}}},
					"8":  map[string]any{"class_type": "EmptyFlux2LatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
					"9":  map[string]any{"class_type": "BasicGuider", "inputs": map[string]any{"model": []any{"1", 0}, "conditioning": []any{"6", 0}}},
					"10": map[string]any{"class_type": "RandomNoise", "inputs": map[string]any{"noise_seed": "{{seed}}"}},
					"11": map[string]any{"class_type": "KSamplerSelect", "inputs": map[string]any{"sampler_name": "euler"}},
					"12": map[string]any{"class_type": "Ideogram4Scheduler", "inputs": map[string]any{"steps": "{{steps}}", "width": "{{width}}", "height": "{{height}}", "mu": 1.25, "std": 2.25, "alpha": 0.25}},
					"13": map[string]any{"class_type": "SamplerCustomAdvanced", "inputs": map[string]any{"noise": []any{"10", 0}, "guider": []any{"9", 0}, "sampler": []any{"11", 0}, "sigmas": []any{"12", 0}, "latent_image": []any{"8", 0}}},
					"14": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"13", 0}, "vae": []any{"3", 0}}},
					"15": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"14", 0}, "filename_prefix": "{{prefix}}"}},
					"20": map[string]any{"class_type": "ReferenceMultiLatent", "inputs": map[string]any{"positive": []any{"6", 0}, "negative": []any{"7", 0}, "vae": []any{"3", 0}, "resolution": "keep resolution"}},
					"21": map[string]any{"class_type": "Ideogram46Snapback", "inputs": map[string]any{"image": []any{"14", 0}, "change_threshold": 15.0, "blur": 8.0, "feather": 60.0, "shade_match": true}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param":   "use_magic_prompt",
							"if_true": map[string]any{},
							"if_false": map[string]any{
								"remove_nodes": []string{"4", "5"},
								"patch_nodes": map[string]any{
									"6": map[string]any{"inputs": map[string]any{"text": "{{prompt}}"}},
								},
							},
						},
						{
							"param": "images",
							"when":  "non_empty",
							"if_true": map[string]any{
								"patch_nodes": map[string]any{
									"9":  map[string]any{"inputs": map[string]any{"conditioning": []any{"20", 0}}},
									"13": map[string]any{"inputs": map[string]any{"latent_image": []any{"20", 2}}},
									"15": map[string]any{"inputs": map[string]any{"images": []any{"21", 0}}},
								},
							},
							"if_false": map[string]any{
								"remove_nodes": []string{"7", "20", "21"},
								"patch_nodes": map[string]any{
									"15": map[string]any{"inputs": map[string]any{"images": []any{"14", 0}}},
								},
							},
						},
						{
							"param":   "use_snapback",
							"if_true": map[string]any{},
							"if_false": map[string]any{
								"remove_nodes": []string{"21"},
								"patch_nodes": map[string]any{
									"15": map[string]any{"inputs": map[string]any{"images": []any{"14", 0}}},
								},
							},
						},
					},
					"image_list": map[string]any{
						"param":            "images",
						"target_node":      "20",
						"input_prefix":     "images.image",
						"start_index":      0,
						"scale_mode":       "stretch_multiple_32",
						"resolution_steps": 32,
						"node_id_start":    200,
						"extra_targets": []map[string]any{
							{"target_node": "5", "input_prefix": "images.image", "start_index": 1, "raw_load_node": true},
							{"target_node": "21", "input_name": "reference", "first_only": true},
						},
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"mode":          "model_and_clip",
						"base_ref":      []any{"1", 0},
						"clip_ref":      []any{"2", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_seedvr2_upscale",
			Name:          "高清放大 · SeedVR2 扩散 / 4x 超分",
			Subtitle:      "一步扩散重绘细节 · 或 4x-UltraSharp / AnimeSharp 快速超分",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "tools",
			SchemaVersion: 4,
			Family:        "seedvr2",
			MinVRAMGB:     16,
			Tags:          []string{"SeedVR2", "高清放大", "细节重绘"},
			Builtin:       true,
			TelaSupported: true,
			Order:         90,
			Defaults: map[string]string{
				"seedvr2_vae":  "seedvr2_ema_vae_fp16.safetensors",
				"esrgan_model": "4x-UltraSharp.pth",
			},
			Inputs: []StudioRecipeInput{
				{Key: "source_image", Type: "image_single", Label: "待放大图片", Required: true, Default: ""},
				{Key: "upscale_engine", Type: "select", Label: "放大引擎", Default: "seedvr2", Options: []StudioRecipeOption{
					{Value: "seedvr2", Label: "SeedVR2 扩散重绘 (画质最佳)"},
					{Value: "esrgan", Label: "ESRGAN 经典超分 (极速)"},
				}},
				colabTelaBackendInput(StudioFieldCondition{Field: "upscale_engine", Equals: "seedvr2"}),
				{Key: "scale", Type: "number", Label: "放大倍数 (SeedVR2)", Default: 1.5, Min: ptrF64(1.2), Max: ptrF64(3.0), Step: ptrF64(0.25), ShowWhen: []StudioFieldCondition{{Field: "upscale_engine", Equals: "seedvr2"}}},
				{Key: "seedvr2_model", Type: "asset_picker", Label: "SeedVR2 模型", Role: "diffusion_model", Default: "seedvr2_7b_int8_convrot.safetensors", ShowWhen: []StudioFieldCondition{{Field: "upscale_engine", Equals: "seedvr2"}}},
				{Key: "esrgan_model", Type: "asset_picker", Label: "ESRGAN 超分模型", Role: "upscaler", Default: "4x-UltraSharp.pth", ShowWhen: []StudioFieldCondition{{Field: "upscale_engine", Equals: "esrgan"}}},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{source_image}}"}},
					"2":  map[string]any{"class_type": "ResizeImageMaskNode", "inputs": map[string]any{"input": []any{"1", 0}, "resize_type": "scale by multiplier", "resize_type.multiplier": "{{scale}}", "scale_method": "lanczos"}},
					"3":  map[string]any{"class_type": "SeedVR2Preprocess", "inputs": map[string]any{"resized_images": []any{"2", 0}}},
					"4":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{seedvr2_vae}}"}},
					"5":  map[string]any{"class_type": "VAEEncodeTiled", "inputs": map[string]any{"pixels": []any{"3", 0}, "vae": []any{"4", 0}, "tile_size": 512, "overlap": 128, "temporal_size": 4096, "temporal_overlap": 8}},
					"6":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{seedvr2_model}}", "weight_dtype": "default"}},
					"7":  map[string]any{"class_type": "SeedVR2Conditioning", "inputs": map[string]any{"model": []any{"6", 0}, "vae_conditioning": []any{"5", 0}}},
					"8":  map[string]any{"class_type": "KSampler", "inputs": map[string]any{"model": []any{"6", 0}, "seed": "{{seed}}", "steps": 1, "cfg": 1.0, "sampler_name": "euler", "scheduler": "simple", "positive": []any{"7", 0}, "negative": []any{"7", 1}, "latent_image": []any{"5", 0}, "denoise": 1.0}},
					"9":  map[string]any{"class_type": "VAEDecodeTiled", "inputs": map[string]any{"samples": []any{"8", 0}, "vae": []any{"4", 0}, "tile_size": 512, "overlap": 128, "temporal_size": 4096, "temporal_overlap": 8}},
					"10": map[string]any{"class_type": "SeedVR2PostProcessing", "inputs": map[string]any{"images": []any{"9", 0}, "original_resized_images": []any{"2", 0}, "color_correction_method": "adain"}},
					"20": map[string]any{"class_type": "UpscaleModelLoader", "inputs": map[string]any{"model_name": "{{esrgan_model}}"}},
					"21": map[string]any{"class_type": "ImageUpscaleWithModel", "inputs": map[string]any{"upscale_model": []any{"20", 0}, "image": []any{"1", 0}}},
					"30": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"10", 0}, "filename_prefix": "{{prefix}}"}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param": "upscale_engine",
							"cases": map[string]any{
								"seedvr2": map[string]any{
									"remove_nodes": []string{"20", "21"},
									"patch_nodes":  map[string]any{"30": map[string]any{"inputs": map[string]any{"images": []any{"10", 0}}}},
								},
								"esrgan": map[string]any{
									"remove_nodes": []string{"2", "3", "4", "5", "6", "7", "8", "9", "10"},
									"patch_nodes":  map[string]any{"30": map[string]any{"inputs": map[string]any{"images": []any{"21", 0}}}},
								},
							},
						},
					},
				},
			}),
		},
		{
			ID:            "colab_inpaint_outpaint",
			Name:          "局部重绘 & 四向扩图",
			Subtitle:      "手绘遮罩 / AI 一句话自动选区(WeVisOne) / 四向扩图",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "edit",
			SchemaVersion: 3,
			Family:        "flux2_klein",
			MinVRAMGB:     24,
			Tags:          []string{"局部重绘", "AI选区", "四向扩图"},
			Builtin:       true,
			Order:         95,
			Defaults: map[string]string{
				"diffusion_model": "F2K-9b-kleinova_30_fp8.safetensors",
				"text_encoder":    "qwen_3_8b_fp8mixed.safetensors",
				"vae":             "flux2-vae.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "inp_hand",
					Label: "手绘涂抹重绘",
					Values: map[string]any{
						"edit_mode": "hand_mask",
					},
				},
				{
					ID:    "inp_auto",
					Label: "AI 语义选区重绘",
					Values: map[string]any{
						"edit_mode":   "auto_mask",
						"mask_prompt": "衣服",
					},
				},
				{
					ID:    "inp_outpaint",
					Label: "左右对称扩图",
					Values: map[string]any{
						"edit_mode":  "outpaint",
						"pad_left":   256,
						"pad_right":  256,
						"pad_top":    0,
						"pad_bottom": 0,
					},
				},
			},
			Inputs: []StudioRecipeInput{
				{Key: "source_image", Type: "image_single", Label: "待编辑原图", Required: true, Default: ""},
				{Key: "edit_mode", Type: "select", Label: "模式", Default: "hand_mask", Options: []StudioRecipeOption{
					{Value: "hand_mask", Label: "手绘遮罩重绘"},
					{Value: "auto_mask", Label: "AI 一句话选区重绘 (WeVisOne)"},
					{Value: "outpaint", Label: "四向扩图 (Outpaint)"},
				}},
				{Key: "mask_image", Type: "mask_canvas", Label: "涂抹遮罩区域", Default: "", ShowWhen: []StudioFieldCondition{{Field: "edit_mode", Equals: "hand_mask"}}},
				{Key: "mask_prompt", Type: "text", Label: "自动识别物体名", Default: "衣服", Placeholder: "如：衣服、长发、背景、手中的物体", ShowWhen: []StudioFieldCondition{{Field: "edit_mode", Equals: "auto_mask"}}},
				{Key: "prompt", Type: "textarea", Label: "重绘 / 扩图描述", Required: true, Placeholder: "描述重绘区域的新内容，或扩图衔接环境…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模 (F2K 9B)", Role: "diffusion_model", Default: "F2K-9b-kleinova_30_fp8.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "F2K LoRA (可选)", Max: ptrF64(4), Default: []any{}},
				{Key: "pad_left", Type: "number", Label: "向左扩宽 (px)", Default: 256, Min: ptrF64(0), Max: ptrF64(1024), Step: ptrF64(32), ShowWhen: []StudioFieldCondition{{Field: "edit_mode", Equals: "outpaint"}}},
				{Key: "pad_right", Type: "number", Label: "向右扩宽 (px)", Default: 256, Min: ptrF64(0), Max: ptrF64(1024), Step: ptrF64(32), ShowWhen: []StudioFieldCondition{{Field: "edit_mode", Equals: "outpaint"}}},
				{Key: "pad_top", Type: "number", Label: "向上扩高 (px)", Default: 0, Min: ptrF64(0), Max: ptrF64(1024), Step: ptrF64(32), ShowWhen: []StudioFieldCondition{{Field: "edit_mode", Equals: "outpaint"}}},
				{Key: "pad_bottom", Type: "number", Label: "向下扩高 (px)", Default: 0, Min: ptrF64(0), Max: ptrF64(1024), Step: ptrF64(32), ShowWhen: []StudioFieldCondition{{Field: "edit_mode", Equals: "outpaint"}}},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 1, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "mask_expand", Type: "number", Label: "遮罩羽化扩展 (px)", Default: 8, Min: ptrF64(0), Max: ptrF64(64), Step: ptrF64(2), Advanced: true},
				{Key: "steps", Type: "number", Label: "步数", Default: 10, Min: ptrF64(4), Max: ptrF64(30), Step: ptrF64(1), Advanced: true},
				{Key: "cfg", Type: "number", Label: "CFG", Default: 1.0, Min: ptrF64(1.0), Max: ptrF64(5.0), Step: ptrF64(0.5), Advanced: true},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词", Default: "", Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "flux2", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{source_image}}"}},
					"20": map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{mask_image}}"}},
					"21": map[string]any{"class_type": "ImageToMask", "inputs": map[string]any{"image": []any{"20", 0}, "channel": "red"}},
					"22": map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "wevisone_vl_2b_int8_convrot.safetensors", "type": "stable_diffusion", "device": "default"}},
					"23": map[string]any{"class_type": "WeVisOneDetect", "inputs": map[string]any{"clip": []any{"22", 0}, "image": []any{"4", 0}, "task": "segmentation", "query": "{{mask_prompt}}", "individual_masks": false, "max_length": 4096}},
					"24": map[string]any{"class_type": "ImagePadForOutpaint", "inputs": map[string]any{"image": []any{"4", 0}, "left": "{{pad_left}}", "top": "{{pad_top}}", "right": "{{pad_right}}", "bottom": "{{pad_bottom}}", "feathering": 24}},
					"25": map[string]any{"class_type": "GrowMask", "inputs": map[string]any{"mask": []any{"21", 0}, "expand": "{{mask_expand}}", "tapered_corners": true}},
					"5":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{prompt}}"}},
					"6":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{negative_prompt}}"}},
					"7":  map[string]any{"class_type": "InpaintModelConditioning", "inputs": map[string]any{"positive": []any{"5", 0}, "negative": []any{"6", 0}, "vae": []any{"3", 0}, "pixels": []any{"4", 0}, "mask": []any{"25", 0}, "noise_mask": true}},
					"8":  map[string]any{"class_type": "ReferenceLatent", "inputs": map[string]any{"conditioning": []any{"7", 0}, "latent": []any{"7", 2}}},
					"9":  map[string]any{"class_type": "ReferenceLatent", "inputs": map[string]any{"conditioning": []any{"7", 1}, "latent": []any{"7", 2}}},
					"10": map[string]any{"class_type": "CFGGuider", "inputs": map[string]any{"model": []any{"1", 0}, "positive": []any{"8", 0}, "negative": []any{"9", 0}, "cfg": "{{cfg}}"}},
					"11": map[string]any{"class_type": "RandomNoise", "inputs": map[string]any{"noise_seed": "{{seed}}"}},
					"12": map[string]any{"class_type": "KSamplerSelect", "inputs": map[string]any{"sampler_name": "euler"}},
					"13": map[string]any{"class_type": "GetImageSize", "inputs": map[string]any{"image": []any{"4", 0}}},
					"14": map[string]any{"class_type": "Flux2Scheduler", "inputs": map[string]any{"steps": "{{steps}}", "width": []any{"13", 0}, "height": []any{"13", 1}}},
					"15": map[string]any{"class_type": "SamplerCustomAdvanced", "inputs": map[string]any{"noise": []any{"11", 0}, "guider": []any{"10", 0}, "sampler": []any{"12", 0}, "sigmas": []any{"14", 0}, "latent_image": []any{"7", 2}}},
					"16": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"15", 0}, "vae": []any{"3", 0}}},
					"17": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"16", 0}, "filename_prefix": "{{prefix}}"}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param": "edit_mode",
							"cases": map[string]any{
								"hand_mask": map[string]any{
									"remove_nodes": []string{"22", "23", "24"},
									"patch_nodes": map[string]any{
										"25": map[string]any{"inputs": map[string]any{"mask": []any{"21", 0}}},
										"7":  map[string]any{"inputs": map[string]any{"pixels": []any{"4", 0}}},
										"13": map[string]any{"inputs": map[string]any{"image": []any{"4", 0}}},
									},
								},
								"auto_mask": map[string]any{
									"remove_nodes": []string{"20", "21", "24"},
									"patch_nodes": map[string]any{
										"25": map[string]any{"inputs": map[string]any{"mask": []any{"23", 0}}},
										"7":  map[string]any{"inputs": map[string]any{"pixels": []any{"4", 0}}},
										"13": map[string]any{"inputs": map[string]any{"image": []any{"4", 0}}},
									},
								},
								"outpaint": map[string]any{
									"remove_nodes": []string{"20", "21", "22", "23"},
									"patch_nodes": map[string]any{
										"25": map[string]any{"inputs": map[string]any{"mask": []any{"24", 1}}},
										"7":  map[string]any{"inputs": map[string]any{"pixels": []any{"24", 0}}},
										"13": map[string]any{"inputs": map[string]any{"image": []any{"24", 0}}},
									},
								},
							},
						},
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_segment_cutout",
			Name:          "语义智能抠图 / 去背景",
			Subtitle:      "WeVisOne-VL 一句话抠出主体或剔除物体（透明 PNG）",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "tools",
			SchemaVersion: 2,
			Family:        "utility_vlm_tagger",
			MinVRAMGB:     12,
			Tags:          []string{"智能抠图", "去背景", "透明PNG"},
			Builtin:       true,
			Order:         100,
			Inputs: []StudioRecipeInput{
				{Key: "source_image", Type: "image_single", Label: "待抠图原图", Required: true, Default: ""},
				{Key: "mask_prompt", Type: "text", Label: "要识别的主体描述", Required: true, Default: "人物", Placeholder: "例如：人物、女孩、衣服、汽车、背景建筑…"},
				{Key: "cutout_mode", Type: "select", Label: "输出模式", Default: "keep", Options: []StudioRecipeOption{
					{Value: "keep", Label: "保留主体（透明去背景）"},
					{Value: "remove", Label: "移除所选主体（透明挖空）"},
				}},
			},
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1": map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "wevisone_vl_2b_int8_convrot.safetensors", "type": "stable_diffusion", "device": "default"}},
					"2": map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{source_image}}"}},
					"3": map[string]any{"class_type": "WeVisOneDetect", "inputs": map[string]any{"clip": []any{"1", 0}, "image": []any{"2", 0}, "task": "segmentation", "query": "{{mask_prompt}}", "individual_masks": false, "max_length": 4096}},
					"4": map[string]any{"class_type": "InvertMask", "inputs": map[string]any{"mask": []any{"3", 0}}},
					"5": map[string]any{"class_type": "JoinImageWithAlpha", "inputs": map[string]any{"image": []any{"2", 0}, "alpha": []any{"3", 0}}},
					"6": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"5", 0}, "filename_prefix": "{{prefix}}"}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param": "cutout_mode",
							"cases": map[string]any{
								"keep": map[string]any{
									"remove_nodes": []string{"4"},
									"patch_nodes":  map[string]any{"5": map[string]any{"inputs": map[string]any{"alpha": []any{"3", 0}}}},
								},
								"remove": map[string]any{
									"patch_nodes": map[string]any{"5": map[string]any{"inputs": map[string]any{"alpha": []any{"4", 0}}}},
								},
							},
						},
					},
				},
			}),
		},
		{
			ID:            "bl_video_gen",
			Name:          "百炼 · 云端视频生成",
			Subtitle:      "文生 / 图生 / 首尾帧视频 · 免等 GPU 开机",
			Engine:        engineBailianBL,
			MediaType:     "video",
			Category:      "video",
			SchemaVersion: 2,
			Capability:    "video.generate",
			Tags:          []string{"云端视频", "首尾帧", "零冷启"},
			Builtin:       true,
			Order:         25,
			Inputs: []StudioRecipeInput{
				{Key: "source_image", Type: "image_single", Label: "首帧图 (可选，留空即文生视频)", Default: ""},
				{Key: "end_image", Type: "image_single", Label: "尾帧图 (可选，与首帧组成首尾帧)", Default: ""},
				{Key: "prompt", Type: "textarea", Label: "视频画面与运镜描述", Required: true, Placeholder: "描述镜头运动、人物动作、光影与氛围…"},
				{Key: "model", Type: "channel_model_select", Label: "模型", Default: "auto_default", Options: bailianVideoModelOptions()},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "9:16", Options: []StudioRecipeOption{
					{Value: "9:16", Label: "9:16 竖屏"},
					{Value: "16:9", Label: "16:9 横屏"},
					{Value: "1:1", Label: "1:1 方屏"},
				}},
				{Key: "resolution", Type: "select", Label: "分辨率", Default: "720P", Options: []StudioRecipeOption{
					{Value: "720P", Label: "720P (推荐)"},
					{Value: "1080P", Label: "1080P 高清"},
				}},
				{Key: "duration", Type: "select", Label: "时长", Default: "5", Options: []StudioRecipeOption{
					{Value: "", Label: "模型智能时长"},
					{Value: "5", Label: "5 秒"},
					{Value: "8", Label: "8 秒"},
					{Value: "10", Label: "10 秒"},
				}},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词", Advanced: true, Default: ""},
				{Key: "prompt_extend", Type: "toggle", Label: "智能扩写提示词", Default: true, Advanced: true},
				{Key: "watermark", Type: "toggle", Label: "添加水印", Default: false, Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Bailian: mustRawJSON(map[string]any{
				"command": []string{"video", "generate"},
				"arg_map": map[string]string{
					"source_image":    "--image",
					"end_image":       "--last-frame",
					"prompt":          "--prompt",
					"model":           "--model",
					"ratio":           "--ratio",
					"resolution":      "--resolution",
					"duration":        "--duration",
					"negative_prompt": "--negative-prompt",
					"prompt_extend":   "--prompt-extend",
					"watermark":       "--watermark",
					"seed":            "--seed",
				},
			}),
		},
		{
			ID:            "colab_scail2_video",
			Name:          "SCAIL-2 · 动作迁移 & 视频换人",
			Subtitle:      "参考图驱动跳舞/换主角 · 自动多段续写 + RelayVSR 2× 超分",
			Engine:        engineColabComfy,
			MediaType:     "video",
			Category:      "video",
			SchemaVersion: 2,
			Family:        "scail2",
			MinVRAMGB:     24,
			Tags:          []string{"动作迁移", "视频换人", "长视频分段"},
			Builtin:       true,
			Order:         82,
			Defaults: map[string]string{
				"diffusion_model": "wan2.1_14B_SCAIL_2_int8_convrot.safetensors",
				"text_encoder":    "umt5_xxl_fp8_e4m3fn_scaled.safetensors",
				"vae":             "wan_2.1_vae.safetensors",
				"clip_vision":     "clip_vision_h.safetensors",
				"sam_model":       "sam3.1_multiplex_fp16.safetensors",
				"dpo_lora":        "wan2.1_SCAIL_2_DPO_lora_bf16.safetensors",
				"relight_lora":    "wan2.1_SCAIL_2_relight_lora_bf16.safetensors",
				"turbo_lora":      "lightx2v_I2V_14B_480p_cfg_step_distill_rank64_bf16.safetensors",
				"relayvsr_model":  "relayvsr_x2_lightx2v_int8_convrot.safetensors",
				"relayvsr_vae":    "relayvsr_flash_vae_x2_fp32.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "scail2_animate",
					Label: "动画模式 · 512×896 极速",
					Values: map[string]any{
						"scail_mode":   "animate",
						"ratio":        "9:16",
						"use_turbo":    true,
						"use_dpo":      true,
						"use_relayvsr": true,
					},
				},
				{
					ID:    "scail2_replace",
					Label: "替换模式 · 换人重打光",
					Values: map[string]any{
						"scail_mode":   "replace",
						"ratio":        "9:16",
						"use_turbo":    true,
						"use_dpo":      true,
						"use_relayvsr": true,
					},
				},
				{
					ID:    "scail2_fast_preview",
					Label: "快速预览 (无超分 5s)",
					Values: map[string]any{
						"scail_mode":   "animate",
						"ratio":        "9:16",
						"max_seconds":  "5",
						"use_relayvsr": false,
						"use_turbo":    true,
					},
				},
			},
			Inputs: []StudioRecipeInput{
				{Key: "source_image", Type: "image_single", Label: "人物参考图 (外观/服装/背景)", Required: true, Default: ""},
				{Key: "driving_video", Type: "video_single", Label: "驱动动作视频 (.mp4/.mov)", Required: true, Default: ""},
				{Key: "scail_mode", Type: "select", Label: "驱动模式", Default: "animate", Options: []StudioRecipeOption{
					{Value: "animate", Label: "动画模式 (保留参考图背景)"},
					{Value: "replace", Label: "替换模式 (保留原视频背景 + 重打光)"},
				}},
				{Key: "prompt", Type: "textarea", Label: "生成画面描述 (勿写指令词/动作交由视频驱动)", Required: true, Placeholder: "描述静态人物外观、光影与背景（如：固定机位，室内阳光柔和…），勿写“让人物跳舞”或逐帧动作"},
				{Key: "ratio", Type: "ratio_chips", Label: "基础分辨率", Default: "9:16", Options: colabScail2RatioOptions()},
				{Key: "max_seconds", Type: "select", Label: "截取驱动时长 (自动分段)", Default: "5", Options: []StudioRecipeOption{
					{Value: "3", Label: "3 秒 (1 段快速)"},
					{Value: "5", Label: "5 秒 (2 段标准)"},
					{Value: "8", Label: "8 秒 (3 段)"},
					{Value: "10", Label: "10 秒 (4 段完整)"},
					{Value: "15", Label: "15 秒 (6 段长视频)"},
				}},
				{Key: "use_relayvsr", Type: "toggle", Label: "RelayVSR 2× 高清超分", Default: true},
				{Key: "use_turbo", Type: "toggle", Label: "LightX2V 6步蒸馏加速", Default: true, Advanced: true},
				{Key: "use_dpo", Type: "toggle", Label: "DPO 画质优化 LoRA", Default: true, Advanced: true},
				{Key: "diffusion_model", Type: "asset_picker", Label: "SCAIL-2 底模", Role: "diffusion_model", Default: "wan2.1_14B_SCAIL_2_int8_convrot.safetensors", Advanced: true},
				{Key: "loras", Type: "lora_stack", Label: "追加 Wan/SCAIL LoRA", Max: ptrF64(3), Default: []any{}, Advanced: true},
				{Key: "driving_subject", Type: "text", Label: "驱动视频追踪主体 (SAM3 英文词)", Default: "person", Placeholder: "person / girl / dancer", Advanced: true},
				{Key: "ref_subject", Type: "text", Label: "参考图追踪主体 (SAM3 英文词)", Default: "person", Placeholder: "person / human / woman", Advanced: true},
				{Key: "start_sec", Type: "number", Label: "驱动视频起始秒数", Default: 0, Min: ptrF64(0), Max: ptrF64(300), Step: ptrF64(0.5), Advanced: true},
				{Key: "steps", Type: "number", Label: "步数 (rank64 推荐 6)", Default: 6, Min: ptrF64(4), Max: ptrF64(40), Step: ptrF64(1), Advanced: true},
				{Key: "cfg", Type: "number", Label: "CFG (蒸馏推荐 1.0)", Default: 1.0, Min: ptrF64(1.0), Max: ptrF64(7.0), Step: ptrF64(0.5), Advanced: true},
				{Key: "shift", Type: "number", Label: "Shift (Comfy 模板推荐 5)", Default: 5.0, Min: ptrF64(1.0), Max: ptrF64(12.0), Step: ptrF64(0.5), Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"builder": "scail2_segments",
			}),
		},
		{
			ID:                  "colab_minimax_h3_video",
			Name:                "MiniMax H3 · 文/图/首尾帧音视频",
			Subtitle:            "原生立体声 + 长视频续写 + 声音克隆 · TriPRISM / PRISM / 二采 3D 超分",
			Engine:              engineColabComfy,
			MediaType:           "video",
			Category:            "video",
			SchemaVersion:       6,
			Family:              "minimax_h3_video",
			MinVRAMGB:           40,
			Tags:                []string{"音画同出", "长视频续写", "声音克隆", "TriPRISM"},
			Builtin:             true,
			TelaSupported:       true,
			CopilotEnhanceStyle: "h3_video",
			CopilotContextMode:  "h3_video",
			Order:         84,
			Defaults: map[string]string{
				"diffusion_model": "minimax_h3_fl2va_pruned_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
				"vae":             "minimax_h3_video_vae_int8_convrot.safetensors",
				"audio_vae":       "minimax_h3_audio_vae_fp32.safetensors",
				"latent_upscaler": "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "h3_fl2v_turbo8",
					Label: "8步 Turbo 高质 (官方)",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_fl2va_pruned_int8_convrot.safetensors",
						"steps":            8,
						"two_pass_upscale": false,
						"loras": []map[string]any{
							{"name": "minimax_h3_fl2v_turbo_8step_v1.0_comfyui_bf16.safetensors", "strength": 1.0},
						},
					},
				},
				{
					ID:    "h3_fl2v_prism_4step",
					Label: "PRISM 融合 + 4步 v1.3",
					Values: map[string]any{
						"diffusion_model":  "Minimax-h3_Singularity_x_10Eros-Max_PRISM_int8.safetensors",
						"steps":            4,
						"two_pass_upscale": false,
						"loras": []map[string]any{
							{"name": "minimax_h3_fl2v_turbo_4step_v1.3_768p_comfyui_bf16.safetensors", "strength": 1.0},
						},
					},
				},
				{
					ID:    "h3_video_triprism_sulphur3",
					Label: "Sulphur3 TriPRISM INT8 (4步直出)",
					Values: map[string]any{
						"diffusion_model":  "Sulphur3_10ErosMax_SingularityV2_TriPRISM_TurboFusion_realism_int8_convrot.safetensors",
						"steps":            4,
						"two_pass_upscale": false,
						"loras":            []any{},
					},
				},
				{
					ID:    "h3_video_triprism_sulphur3_w4a8",
					Label: "Sulphur3 TriPRISM W4A8 (省显存 4步)",
					Values: map[string]any{
						"diffusion_model":  "Sulphur3_10ErosMax_SingularityV2_TriPRISM_TurboFusion_realism_pruned_w4a8_mixed.safetensors",
						"steps":            4,
						"two_pass_upscale": false,
						"loras":            []any{},
					},
				},
				{
					ID:    "h3_fl2v_taomate_3step",
					Label: "TaoMate 3步极速预览",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_fl2va_pruned_int8_convrot.safetensors",
						"steps":            3,
						"two_pass_upscale": false,
						"loras": []map[string]any{
							{"name": "minimax_h3_taomate_3step_lora_avg_rank_19_bf16.safetensors", "strength": 1.0},
						},
					},
				},
				{
					ID:    "h3_fl2v_2pass_hd",
					Label: "原生二采 3D 超分 1.5×",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_fl2va_pruned_int8_convrot.safetensors",
						"steps":            8,
						"two_pass_upscale": true,
						"upscale_scale":    "1.5",
						"pass2_steps":      4,
						"pass2_denoise":    0.5,
						"loras": []map[string]any{
							{"name": "minimax_h3_fl2v_turbo_8step_v1.0_comfyui_bf16.safetensors", "strength": 1.0},
						},
					},
				},
				{
					ID:    "h3_fl2v_native",
					Label: "20步 原生无加速",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_fl2va_pruned_int8_convrot.safetensors",
						"steps":            20,
						"two_pass_upscale": false,
						"loras":            []any{},
					},
				},
			},
			Inputs: []StudioRecipeInput{
				{Key: "source_image", Type: "image_single", Label: "首帧参考图 (留空即文生音视频)", Default: ""},
				{Key: "end_image", Type: "image_single", Label: "尾帧图 (可选，与首帧组成首尾帧)", Default: ""},
				{Key: "extend_video", Type: "video_single", Label: "续写前段视频 (可选 · 无缝延长画质与声音)", Default: ""},
				{Key: "extend_overlap_frames", Type: "select", Label: "续写锚定重叠帧", Default: "22", ShowWhen: []StudioFieldCondition{{Field: "extend_video", NotEmpty: true}}, Options: []StudioRecipeOption{
					{Value: "22", Label: "22 帧 (~0.9s · 流畅衔接)"},
					{Value: "39", Label: "39 帧 (~1.6s · 强动作连续)"},
					{Value: "56", Label: "56 帧 (~2.3s · 超长稳态锚定)"},
				}},
				{Key: "reference_audio", Type: "audio_single", Label: "参考人声 / 驱动音频 (可选)", Default: ""},
				{Key: "audio_mode", Type: "select", Label: "音频控制模式", Default: "generate", Options: []StudioRecipeOption{
					{Value: "generate", Label: "自动同步生成音画"},
					{Value: "clone", Label: "克隆参考人声音色 (AI 说新台词)"},
					{Value: "forced", Label: "锁定参考音频对口型/配乐"},
					{Value: "none", Label: "静音画面 (无声)"},
				}},
				{Key: "prompt", Type: "textarea", Label: "镜头画面与声音描述", Required: true, Placeholder: "支持中英文时间轴及声音/台词/环境音描述；15s/20s 分窗支持用 || 分隔多幕剧情…"},
				colabTelaBackendInput(),
				{Key: "diffusion_model", Type: "asset_picker", Label: "H3 视频底模", Role: "diffusion_model", Default: "minimax_h3_fl2va_pruned_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "Turbo / 动作 / 风格 LoRA", Max: ptrF64(4), Default: []map[string]any{
					{"name": "minimax_h3_fl2v_turbo_8step_v1.0_comfyui_bf16.safetensors", "strength": 1.0},
				}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "16:9", Options: colabMinimaxVideoRatioOptions()},
				{Key: "duration_sec", Type: "select", Label: "视频时长 (24fps)", Default: "5", Options: []StudioRecipeOption{
					{Value: "3", Label: "3 秒 (~73帧)"},
					{Value: "5", Label: "5 秒 (124帧 推荐)"},
					{Value: "8", Label: "8 秒 (~192帧)"},
					{Value: "10", Label: "10 秒 (~243帧)"},
					{Value: "15", Label: "15 秒 (362帧 · Tela 长视频分窗)"},
					{Value: "20", Label: "20 秒 (481帧 · Tela 长视频分窗)"},
				}},
				{Key: "two_pass_upscale", Type: "toggle", Label: "原生二采 3D Latent 放大", Default: false},
				{Key: "upscale_scale", Type: "select", Label: "二采放大倍率", Default: "1.5", ShowWhen: []StudioFieldCondition{{Field: "two_pass_upscale", Equals: true}}, Options: []StudioRecipeOption{
					{Value: "1.5", Label: "1.5× 清晰平衡 (推荐)"},
					{Value: "2.0", Label: "2.0× 超清细节"},
				}},
				{Key: "steps", Type: "number", Label: "步数", Default: 8, Min: ptrF64(3), Max: ptrF64(30), Step: ptrF64(1), Advanced: true},
				{Key: "text_encoder", Type: "asset_picker", Label: "32B 编码器", Role: "text_encoder", Default: "qwen3vl_32b_minimax_h3_int8_convrot.safetensors", Advanced: true},
				{Key: "vae", Type: "asset_picker", Label: "视频 VAE (可选 Sol VAE)", Role: "vae", Default: "minimax_h3_video_vae_int8_convrot.safetensors", Advanced: true},
				{Key: "latent_upscaler", Type: "asset_picker", Label: "3D Latent 放大模型", Role: "latent_upscaler", Default: "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors", Advanced: true, ShowWhen: []StudioFieldCondition{{Field: "two_pass_upscale", Equals: true}}},
				{Key: "pass2_steps", Type: "number", Label: "二采步数", Default: 4, Min: ptrF64(2), Max: ptrF64(12), Step: ptrF64(1), Advanced: true, ShowWhen: []StudioFieldCondition{{Field: "two_pass_upscale", Equals: true}}},
				{Key: "pass2_denoise", Type: "number", Label: "二采重绘幅度", Default: 0.5, Min: ptrF64(0.2), Max: ptrF64(0.85), Step: ptrF64(0.05), Advanced: true, ShowWhen: []StudioFieldCondition{{Field: "two_pass_upscale", Equals: true}}},
				{Key: "tela_spark", Type: "toggle", Label: "Tela Spark 稀疏注意力加速", Default: true, Advanced: true, ShowWhen: []StudioFieldCondition{{Field: "runtime_backend", NotEquals: "comfyui"}}},
				{Key: "tela_spectral", Type: "toggle", Label: "Tela Spectral Tracing 提速 (~20%)", Default: false, Advanced: true, ShowWhen: []StudioFieldCondition{{Field: "runtime_backend", NotEquals: "comfyui"}, {Field: "two_pass_upscale", Equals: false}, {Field: "extend_video", Empty: true}, {Field: "duration_sec", LTE: ptrF64(10)}}},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "minimax", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{audio_vae}}"}},
					"20": map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{source_image}}"}},
					"21": map[string]any{"class_type": "LoadImage", "inputs": map[string]any{"image": "{{end_image}}"}},
					"5":  map[string]any{"class_type": "MiniMaxH3ImageToVideo", "inputs": map[string]any{"clip": []any{"2", 0}, "vae": []any{"3", 0}, "prompt": "{{prompt}}", "width": "{{width}}", "height": "{{height}}", "length": "{{video_length}}"}},
					"6":  map[string]any{"class_type": "BasicGuider", "inputs": map[string]any{"model": []any{"1", 0}, "conditioning": []any{"5", 0}}},
					"7":  map[string]any{"class_type": "RandomNoise", "inputs": map[string]any{"noise_seed": "{{seed}}"}},
					"8":  map[string]any{"class_type": "KSamplerSelect", "inputs": map[string]any{"sampler_name": "res_multistep"}},
					"9":  map[string]any{"class_type": "BasicScheduler", "inputs": map[string]any{"model": []any{"1", 0}, "scheduler": "simple", "steps": "{{steps}}", "denoise": 1.0}},
					"10": map[string]any{"class_type": "SamplerCustomAdvanced", "inputs": map[string]any{"noise": []any{"7", 0}, "guider": []any{"6", 0}, "sampler": []any{"8", 0}, "sigmas": []any{"9", 0}, "latent_image": []any{"5", 1}}},
					"11": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"10", 0}, "vae": []any{"3", 0}}},
					"12": map[string]any{"class_type": "VAEDecodeAudio", "inputs": map[string]any{"samples": []any{"10", 0}, "vae": []any{"4", 0}}},
					"13": map[string]any{"class_type": "CreateVideo", "inputs": map[string]any{"images": []any{"11", 0}, "audio": []any{"12", 0}, "fps": 24.0}},
					"14": map[string]any{"class_type": "SaveVideo", "inputs": map[string]any{"video": []any{"13", 0}, "filename_prefix": "{{prefix}}", "format": "mp4", "format.codec": "h264"}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param": "source_image",
							"when":  "non_empty",
							"if_true": map[string]any{
								"patch_nodes": map[string]any{
									"5": map[string]any{"inputs": map[string]any{"first_frame": []any{"20", 0}}},
								},
							},
							"if_false": map[string]any{
								"remove_nodes": []string{"20"},
							},
						},
						{
							"param": "end_image",
							"when":  "non_empty",
							"if_true": map[string]any{
								"patch_nodes": map[string]any{
									"5": map[string]any{"inputs": map[string]any{"last_frame": []any{"21", 0}}},
								},
							},
							"if_false": map[string]any{
								"remove_nodes": []string{"21"},
							},
						},
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:                  "colab_minimax_h3_r2v",
			Name:                "MiniMax H3 · 多图参考音视频 (Ref2VA)",
			Subtitle:            "1–3 张参考图 + 长视频续写 + 声音克隆 (<Picture 1> / <Audio 1>)",
			Engine:              engineColabComfy,
			MediaType:           "video",
			Category:            "video",
			SchemaVersion:       6,
			Family:              "minimax_h3_video",
			MinVRAMGB:           40,
			Tags:                []string{"多图参考", "长视频续写", "声音克隆", "TriPRISM"},
			Builtin:             true,
			TelaSupported:       true,
			CopilotEnhanceStyle: "h3_ref2va",
			CopilotContextMode:  "h3_ref2va",
			RefTagFormat:        "<Picture {n}>",
			Order:         86,
			Defaults: map[string]string{
				"diffusion_model": "minimax_h3_ref2va_pruned_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
				"vae":             "minimax_h3_video_vae_int8_convrot.safetensors",
				"audio_vae":       "minimax_h3_audio_vae_fp32.safetensors",
				"latent_upscaler": "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "h3_r2v_turbo4",
					Label: "4步 Turbo 极速 (官方)",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_ref2va_pruned_int8_convrot.safetensors",
						"steps":            4,
						"two_pass_upscale": false,
						"loras": []map[string]any{
							{"name": "minimax_h3_ref2v_turbo_4step_v0.1_comfyui_bf16.safetensors", "strength": 1.0},
						},
					},
				},
				{
					ID:    "h3_r2v_turbo8",
					Label: "8步 Turbo 768p 高质",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_ref2va_pruned_int8_convrot.safetensors",
						"steps":            8,
						"two_pass_upscale": false,
						"loras": []map[string]any{
							{"name": "minimax_h3_ref2v_turbo_8step_v1.0_768p_comfyui_bf16.safetensors", "strength": 1.0},
						},
					},
				},
				{
					ID:    "h3_r2v_prism_2pass",
					Label: "PRISM 融合 + 二采 3D 高清",
					Values: map[string]any{
						"diffusion_model":  "Minimax-h3_Singularity_x_10Eros-Max_PRISM_int8.safetensors",
						"steps":            4,
						"two_pass_upscale": true,
						"upscale_scale":    "1.5",
						"pass2_steps":      4,
						"pass2_denoise":    0.5,
						"loras": []map[string]any{
							{"name": "minimax_h3_ref2v_turbo_4step_v1.0_768p_comfyui_bf16.safetensors", "strength": 1.0},
						},
					},
				},
				{
					ID:    "h3_r2v_triprism_sulphur3",
					Label: "Sulphur3 TriPRISM INT8 (4步直出)",
					Values: map[string]any{
						"diffusion_model":  "Sulphur3_10ErosMax_SingularityV2_TriPRISM_TurboFusion_realism_int8_convrot.safetensors",
						"steps":            4,
						"two_pass_upscale": false,
						"loras":            []any{},
					},
				},
				{
					ID:    "h3_r2v_triprism_sulphur3_w4a8",
					Label: "Sulphur3 TriPRISM W4A8 (省显存 4步)",
					Values: map[string]any{
						"diffusion_model":  "Sulphur3_10ErosMax_SingularityV2_TriPRISM_TurboFusion_realism_pruned_w4a8_mixed.safetensors",
						"steps":            4,
						"two_pass_upscale": false,
						"loras":            []any{},
					},
				},
				{
					ID:    "h3_r2v_dasiwa_turbo",
					Label: "DaSiWa V5XS Turbo 直出",
					Values: map[string]any{
						"diffusion_model":  "dasiwa_minimax_h3_ref2va_v5xs_pruned_graviton_turbo_int8_row-wise_convrot_runtime_mixed.safetensors",
						"steps":            4,
						"two_pass_upscale": false,
						"loras":            []any{},
					},
				},
				{
					ID:    "h3_r2v_native",
					Label: "20步 原生高质",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_ref2va_pruned_int8_convrot.safetensors",
						"steps":            20,
						"two_pass_upscale": false,
						"loras":            []any{},
					},
				},
			},
			Inputs: []StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "参考图 (按 <Picture 1>, <Picture 2> 引用，纯音频/续写可留空)", Required: false, Min: ptrF64(0), Max: ptrF64(3), Default: []any{}},
				{Key: "extend_video", Type: "video_single", Label: "续写前段视频 (可选 · 无缝延长)", Default: ""},
				{Key: "extend_overlap_frames", Type: "select", Label: "续写锚定重叠帧", Default: "22", ShowWhen: []StudioFieldCondition{{Field: "extend_video", NotEmpty: true}}, Options: []StudioRecipeOption{
					{Value: "22", Label: "22 帧 (~0.9s · 流畅衔接)"},
					{Value: "39", Label: "39 帧 (~1.6s · 强动作连续)"},
					{Value: "56", Label: "56 帧 (~2.3s · 超长稳态锚定)"},
				}},
				{Key: "reference_audio", Type: "audio_single", Label: "参考人声 / 驱动音频 (可选)", Default: ""},
				{Key: "audio_mode", Type: "select", Label: "音频控制模式", Default: "generate", Options: []StudioRecipeOption{
					{Value: "generate", Label: "自动同步生成音画"},
					{Value: "clone", Label: "克隆参考人声音色 (AI 说新台词)"},
					{Value: "forced", Label: "锁定参考音频对口型/配乐"},
					{Value: "none", Label: "静音画面 (无声)"},
				}},
				{Key: "prompt", Type: "textarea", Label: "镜头画面与声音描述", Required: true, Placeholder: "使用 <Picture 1> 指代参考图，可加参考音频与 || 多幕剧情…"},
				colabTelaBackendInput(),
				{Key: "diffusion_model", Type: "asset_picker", Label: "Ref2VA 底模", Role: "diffusion_model", Default: "minimax_h3_ref2va_pruned_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "Turbo / 动作 / 风格 LoRA", Max: ptrF64(4), Default: []map[string]any{
					{"name": "minimax_h3_ref2v_turbo_4step_v0.1_comfyui_bf16.safetensors", "strength": 1.0},
				}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "16:9", Options: colabMinimaxVideoRatioOptions()},
				{Key: "duration_sec", Type: "select", Label: "视频时长 (24fps)", Default: "5", Options: []StudioRecipeOption{
					{Value: "3", Label: "3 秒 (~73帧)"},
					{Value: "5", Label: "5 秒 (124帧 推荐)"},
					{Value: "8", Label: "8 秒 (~192帧)"},
					{Value: "10", Label: "10 秒 (~243帧)"},
					{Value: "15", Label: "15 秒 (362帧 · Tela 长视频分窗)"},
					{Value: "20", Label: "20 秒 (481帧 · Tela 长视频分窗)"},
				}},
				{Key: "two_pass_upscale", Type: "toggle", Label: "原生二采 3D Latent 放大", Default: false},
				{Key: "upscale_scale", Type: "select", Label: "二采放大倍率", Default: "1.5", ShowWhen: []StudioFieldCondition{{Field: "two_pass_upscale", Equals: true}}, Options: []StudioRecipeOption{
					{Value: "1.5", Label: "1.5× 清晰平衡 (推荐)"},
					{Value: "2.0", Label: "2.0× 超清细节"},
				}},
				{Key: "ref_image_size", Type: "select", Label: "参考图编码尺寸", Default: "match", Advanced: true, Options: []StudioRecipeOption{
					{Value: "match", Label: "match (匹配生成像素面积 · 快)"},
					{Value: "max", Label: "max (2048px 最高保真 · 较慢)"},
				}},
				{Key: "steps", Type: "number", Label: "步数", Default: 4, Min: ptrF64(3), Max: ptrF64(30), Step: ptrF64(1), Advanced: true},
				{Key: "text_encoder", Type: "asset_picker", Label: "32B 编码器", Role: "text_encoder", Default: "qwen3vl_32b_minimax_h3_int8_convrot.safetensors", Advanced: true},
				{Key: "vae", Type: "asset_picker", Label: "视频 VAE (可选 Sol VAE)", Role: "vae", Default: "minimax_h3_video_vae_int8_convrot.safetensors", Advanced: true},
				{Key: "latent_upscaler", Type: "asset_picker", Label: "3D Latent 放大模型", Role: "latent_upscaler", Default: "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors", Advanced: true, ShowWhen: []StudioFieldCondition{{Field: "two_pass_upscale", Equals: true}}},
				{Key: "pass2_steps", Type: "number", Label: "二采步数", Default: 4, Min: ptrF64(2), Max: ptrF64(12), Step: ptrF64(1), Advanced: true, ShowWhen: []StudioFieldCondition{{Field: "two_pass_upscale", Equals: true}}},
				{Key: "pass2_denoise", Type: "number", Label: "二采重绘幅度", Default: 0.5, Min: ptrF64(0.2), Max: ptrF64(0.85), Step: ptrF64(0.05), Advanced: true, ShowWhen: []StudioFieldCondition{{Field: "two_pass_upscale", Equals: true}}},
				{Key: "tela_spark", Type: "toggle", Label: "Tela Spark 稀疏注意力加速", Default: true, Advanced: true, ShowWhen: []StudioFieldCondition{{Field: "runtime_backend", NotEquals: "comfyui"}}},
				{Key: "tela_spectral", Type: "toggle", Label: "Tela Spectral Tracing 提速 (~20%)", Default: false, Advanced: true, ShowWhen: []StudioFieldCondition{{Field: "runtime_backend", NotEquals: "comfyui"}, {Field: "two_pass_upscale", Equals: false}, {Field: "extend_video", Empty: true}, {Field: "duration_sec", LTE: ptrF64(10)}}},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "minimax", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{audio_vae}}"}},
					"5":  map[string]any{"class_type": "MiniMaxH3ReferenceToVideo", "inputs": map[string]any{"clip": []any{"2", 0}, "vae": []any{"3", 0}, "audio_vae": []any{"4", 0}, "prompt": "{{prompt}}", "width": "{{width}}", "height": "{{height}}", "length": "{{video_length}}", "ref_image_size": "{{ref_image_size}}"}},
					"6":  map[string]any{"class_type": "BasicGuider", "inputs": map[string]any{"model": []any{"1", 0}, "conditioning": []any{"5", 0}}},
					"7":  map[string]any{"class_type": "RandomNoise", "inputs": map[string]any{"noise_seed": "{{seed}}"}},
					"8":  map[string]any{"class_type": "KSamplerSelect", "inputs": map[string]any{"sampler_name": "res_multistep"}},
					"9":  map[string]any{"class_type": "BasicScheduler", "inputs": map[string]any{"model": []any{"1", 0}, "scheduler": "simple", "steps": "{{steps}}", "denoise": 1.0}},
					"10": map[string]any{"class_type": "SamplerCustomAdvanced", "inputs": map[string]any{"noise": []any{"7", 0}, "guider": []any{"6", 0}, "sampler": []any{"8", 0}, "sigmas": []any{"9", 0}, "latent_image": []any{"5", 1}}},
					"11": map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"10", 0}, "vae": []any{"3", 0}}},
					"12": map[string]any{"class_type": "VAEDecodeAudio", "inputs": map[string]any{"samples": []any{"10", 0}, "vae": []any{"4", 0}}},
					"13": map[string]any{"class_type": "CreateVideo", "inputs": map[string]any{"images": []any{"11", 0}, "audio": []any{"12", 0}, "fps": 24.0}},
					"14": map[string]any{"class_type": "SaveVideo", "inputs": map[string]any{"video": []any{"13", 0}, "filename_prefix": "{{prefix}}", "format": "mp4", "format.codec": "h264"}},
				},
				"macros": map[string]any{
					"image_list": map[string]any{
						"param":         "images",
						"target_node":   "5",
						"input_prefix":  "ref_images.ref_image_",
						"start_index":   0,
						"scale_mode":    "none",
						"node_id_start": 200,
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:            "colab_minimax_h3_upscale",
			Name:          "图像超清修复 · MiniMax H3 4K/8K",
			Subtitle:      "32B 语义理解 + 分块羽化重绘 · 与 SeedVR2 互补（支持提示词修复细节）",
			Engine:        engineColabComfy,
			MediaType:     "image",
			Category:      "tools",
			SchemaVersion: 2,
			Family:        "minimax_h3",
			MinVRAMGB:     24,
			Tags:          []string{"4K/8K超分", "语义修复", "分块重绘"},
			Builtin:       true,
			Order:         91,
			Defaults: map[string]string{
				"diffusion_model": "minimax_h3_image_pruned_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors",
				"vae":             "minimax_h3_image_vae_fp16.safetensors",
				"upscale_lora":    "minimax-H3-image-高清放大_GH.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "h3_up_3k",
					Label: "3K 高清精修 (极速)",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_image_pruned_int8_convrot.safetensors",
						"output_long_edge": "3072",
						"tile_size":        "2048",
						"steps":            6,
					},
				},
				{
					ID:    "h3_up_4k",
					Label: "4K 超清分块修复 (推荐)",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_image_pruned_int8_convrot.safetensors",
						"output_long_edge": "4096",
						"tile_size":        "2048",
						"steps":            6,
					},
				},
				{
					ID:    "h3_up_6k",
					Label: "6K 极致壁纸级分块",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_image_pruned_int8_convrot.safetensors",
						"output_long_edge": "6144",
						"tile_size":        "2048",
						"steps":            6,
					},
				},
				{
					ID:    "h3_up_compact",
					Label: "L4 省显存版 (w4a8)",
					Values: map[string]any{
						"diffusion_model":  "minimax_h3_image_pruned_w4a8.safetensors",
						"output_long_edge": "3072",
						"tile_size":        "1536",
						"steps":            6,
					},
				},
			},
			Inputs: []StudioRecipeInput{
				{Key: "source_image", Type: "image_single", Label: "待修复原图", Required: true, Default: ""},
				{Key: "prompt", Type: "textarea", Label: "修复引导提示词", Default: "保持构图与颜色不变，将图像高清还原为惊人的8K画质。", Placeholder: "可描述需要修复或锐化的细节（五官、织物肌理、光影层次）…"},
				{Key: "output_long_edge", Type: "select", Label: "目标长边分辨率", Default: "4096", Options: []StudioRecipeOption{
					{Value: "2048", Label: "2048 px (2K 单块)"},
					{Value: "3072", Label: "3072 px (3K)"},
					{Value: "4096", Label: "4096 px (4K 推荐)"},
					{Value: "6144", Label: "6144 px (6K 分块)"},
					{Value: "8192", Label: "8192 px (8K 极致)"},
				}},
				{Key: "tile_size", Type: "select", Label: "分块尺寸", Default: "2048", Advanced: true, Options: []StudioRecipeOption{
					{Value: "1536", Label: "1536 px (省显存)"},
					{Value: "2048", Label: "2048 px (均衡推荐)"},
					{Value: "2560", Label: "2560 px (少拼接)"},
				}},
				{Key: "color_match", Type: "select", Label: "色彩还原模式", Default: "wavelet", Options: []StudioRecipeOption{
					{Value: "wavelet", Label: "wavelet 低频保色 (推荐)"},
					{Value: "reinhard_lab", Label: "Lab 色彩对齐"},
					{Value: "mkl_lab", Label: "MKL-Lab 精细调色"},
					{Value: "none", Label: "无 (原生直出)"},
				}},
				{Key: "diffusion_model", Type: "asset_picker", Label: "H3 Image 底模", Role: "diffusion_model", Default: "minimax_h3_image_pruned_int8_convrot.safetensors", Advanced: true},
				{Key: "text_encoder", Type: "asset_picker", Label: "32B 编码器", Role: "text_encoder", Default: "qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors", Advanced: true},
				{Key: "loras", Type: "lora_stack", Label: "追加 H3 Image LoRA", Max: ptrF64(3), Default: []any{}, Advanced: true},
				{Key: "steps", Type: "number", Label: "步数", Default: 6, Min: ptrF64(4), Max: ptrF64(16), Step: ptrF64(1), Advanced: true},
				{Key: "sampler_name", Type: "select", Label: "采样器", Default: "lcm", Advanced: true, Options: []StudioRecipeOption{
					{Value: "lcm", Label: "lcm (孤海6步推荐)"},
					{Value: "euler", Label: "euler"},
					{Value: "res_multistep", Label: "res_multistep"},
				}},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"builder": "minimax_h3_tiled_upscale",
			}),
		},
		{
			ID:            "colab_relayvsr_upscale",
			Name:          "视频高清放大 · RelayVSR 2× / 4×",
			Subtitle:      "关键帧一步扩散 + Flash VAE 极速防闪超分",
			Engine:        engineColabComfy,
			MediaType:     "video",
			Category:      "tools",
			SchemaVersion: 4,
			Family:        "relayvsr",
			MinVRAMGB:     24,
			Tags:          []string{"RelayVSR", "视频超分", "极速防闪"},
			Builtin:       true,
			TelaSupported: true,
			Order:         92,
			Defaults: map[string]string{
				"relayvsr_x2_model": "relayvsr_x2_lightx2v_int8_convrot.safetensors",
				"relayvsr_x2_vae":   "relayvsr_flash_vae_x2_fp32.safetensors",
				"relayvsr_x4_model": "relayvsr_x4_int8_convrot.safetensors",
				"relayvsr_x4_vae":   "relayvsr_flash_vae_x4_fp32.safetensors",
			},
			Inputs: []StudioRecipeInput{
				{Key: "source_video", Type: "video_single", Label: "待放大视频", Required: true, Default: ""},
				colabTelaBackendInput(),
				{Key: "upscale_factor", Type: "select", Label: "放大倍数", Default: "x2", Options: []StudioRecipeOption{
					{Value: "x2", Label: "2× 极速超分 (推荐)"},
					{Value: "x4", Label: "4× 超清放大"},
				}},
				{Key: "detail", Type: "number", Label: "细节增强度", Default: 1.0, Min: ptrF64(0.2), Max: ptrF64(1.0), Step: ptrF64(0.1)},
				{Key: "max_seconds", Type: "select", Label: "处理时长", Default: "0", Advanced: true, Options: []StudioRecipeOption{
					{Value: "0", Label: "完整视频"},
					{Value: "5", Label: "仅前 5 秒"},
					{Value: "10", Label: "仅前 10 秒"},
					{Value: "15", Label: "仅前 15 秒"},
				}},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "LoadVideo", "inputs": map[string]any{"file": "{{source_video}}"}},
					"2":  map[string]any{"class_type": "Video Slice", "inputs": map[string]any{"video": []any{"1", 0}, "start_time": 0.0, "duration": "{{max_seconds_float}}", "strict_duration": false}},
					"3":  map[string]any{"class_type": "GetVideoComponents", "inputs": map[string]any{"video": []any{"2", 0}}},
					"4":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{relayvsr_x2_model}}", "weight_dtype": "default"}},
					"5":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{relayvsr_x2_vae}}"}},
					"6":  map[string]any{"class_type": "RelayVSRConditioning", "inputs": map[string]any{"model": []any{"4", 0}, "images": []any{"3", 0}}},
					"7":  map[string]any{"class_type": "KSampler", "inputs": map[string]any{"model": []any{"4", 0}, "seed": "{{seed}}", "steps": 1, "cfg": 1.0, "sampler_name": "euler", "scheduler": "simple", "positive": []any{"6", 0}, "negative": []any{"6", 0}, "latent_image": []any{"6", 1}, "denoise": 1.0}},
					"8":  map[string]any{"class_type": "VSRDecode", "inputs": map[string]any{"vae": []any{"5", 0}, "samples": []any{"7", 0}, "images": []any{"3", 0}, "detail": "{{detail}}"}},
					"9":  map[string]any{"class_type": "CreateVideo", "inputs": map[string]any{"images": []any{"8", 0}, "audio": []any{"3", 1}, "fps": []any{"3", 2}}},
					"10": map[string]any{"class_type": "SaveVideo", "inputs": map[string]any{"video": []any{"9", 0}, "filename_prefix": "{{prefix}}", "format": "mp4", "format.codec": "h264"}},
				},
				"macros": map[string]any{
					"conditional": []map[string]any{
						{
							"param": "upscale_factor",
							"cases": map[string]any{
								"x2": map[string]any{
									"patch_nodes": map[string]any{
										"4": map[string]any{"inputs": map[string]any{"unet_name": "{{relayvsr_x2_model}}"}},
										"5": map[string]any{"inputs": map[string]any{"vae_name": "{{relayvsr_x2_vae}}"}},
									},
								},
								"x4": map[string]any{
									"patch_nodes": map[string]any{
										"4": map[string]any{"inputs": map[string]any{"unet_name": "{{relayvsr_x4_model}}"}},
										"5": map[string]any{"inputs": map[string]any{"vae_name": "{{relayvsr_x4_vae}}"}},
									},
								},
							},
						},
					},
				},
			}),
		},
		{
			ID:            "colab_viggle_remake",
			Name:          "Viggle Remake · 视频换人 & 道具重绘",
			Subtitle:      "保运镜与原声 · 角色全身替换 (Swap) / 增删物体与场景改绘 (Edit) · L4 INT4 可跑",
			Engine:        engineColabComfy,
			MediaType:     "video",
			Category:      "video",
			SchemaVersion: 3,
			Family:        "viggle_remake",
			MinVRAMGB:     24,
			Tags:          []string{"视频换人", "视频编辑", "Tela INT4", "保原声"},
			Builtin:       true,
			TelaSupported: true,
			Order:         89,
			Defaults: map[string]string{
				"diffusion_model":  "viggle-remake-swap-int4.safetensors",
				"text_encoder":     "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
				"vae":              "minimax_h3_video_vae_int8_convrot.safetensors",
				"audio_vae":        "minimax_h3_audio_vae_fp32.safetensors",
				"comfy_swap_model": "viggle_remake_swap_pruned_int8_convrot.safetensors",
				"comfy_edit_model": "viggle_remake_edit_pruned_int8_convrot.safetensors",
				"comfy_fl2va_base": "minimax_h3_fl2va_pruned_int8_convrot.safetensors",
				"swap_lora":        "viggle_remake_swap_comfyui.safetensors",
				"edit_lora":        "viggle_remake_edit_comfyui.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "viggle_swap_int4",
					Label: "Swap 角色替换 · INT4 (L4 推荐)",
					Values: map[string]any{
						"mode":            "swap",
						"diffusion_model": "viggle-remake-swap-int4.safetensors",
					},
				},
				{
					ID:    "viggle_edit_int4",
					Label: "Edit 物体/环境改绘 · INT4 (L4 推荐)",
					Values: map[string]any{
						"mode":            "edit",
						"diffusion_model": "viggle-remake-edit-int4.safetensors",
					},
				},
				{
					ID:    "viggle_swap_int8",
					Label: "Swap 角色替换 · INT8 (Tela/ComfyUI 通用)",
					Values: map[string]any{
						"mode":            "swap",
						"diffusion_model": "viggle_remake_swap_pruned_int8_convrot.safetensors",
					},
				},
				{
					ID:    "viggle_edit_int8",
					Label: "Edit 物体/环境改绘 · INT8 (Tela/ComfyUI 通用)",
					Values: map[string]any{
						"mode":            "edit",
						"diffusion_model": "viggle_remake_edit_pruned_int8_convrot.safetensors",
					},
				},
				{
					ID:    "viggle_swap_nvfp4",
					Label: "Swap · NVFP4 (G4 Blackwell)",
					Values: map[string]any{
						"mode":            "swap",
						"diffusion_model": "viggle-remake-swap-nvfp4.safetensors",
					},
				},
			},
			Inputs: []StudioRecipeInput{
				{Key: "mode", Type: "select", Label: "重制模式", Default: "swap", Options: []StudioRecipeOption{
					{Value: "swap", Label: "Swap · 视频角色无缝替换"},
					{Value: "edit", Label: "Edit · 增删物体 / 天气 / 场景重绘"},
				}},
				{Key: "source_video", Type: "video_single", Label: "原视频 (自动适配 24fps)", Required: true, Default: ""},
				{Key: "images", Type: "image_list", Label: "参考图 / 关键帧 (1–4 张，<Picture 1..4>)", Required: true, Min: ptrF64(1), Max: ptrF64(4), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "重制描述词 (支持中文或 Viggle 6 段式提示词)", Required: true, Placeholder: "描述 <Video 1> 中如何将人物/物体替换为 <Picture 1>…"},
				colabTelaBackendInput(),
				{Key: "pins", Type: "text", Label: "关键帧钉扎帧号 (可选，逗号分隔如 12,184)", Default: ""},
				{Key: "frames", Type: "select", Label: "输出帧数 (24fps · 17n+5)", Default: "124", Options: []StudioRecipeOption{
					{Value: "90", Label: "90 帧 (~3.8 秒)"},
					{Value: "124", Label: "124 帧 (~5.2 秒 推荐)"},
					{Value: "158", Label: "158 帧 (~6.6 秒)"},
					{Value: "192", Label: "192 帧 (~8.0 秒)"},
					{Value: "226", Label: "226 帧 (~9.4 秒)"},
					{Value: "294", Label: "294 帧 (~12.3 秒)"},
				}},
				{Key: "short_edge", Type: "select", Label: "画布短边分辨率", Default: "480", Options: []StudioRecipeOption{
					{Value: "480", Label: "480p (832×480 快速)"},
					{Value: "736", Label: "736p (1280×736 高清)"},
				}},
				{Key: "keyframe_until", Type: "number", Label: "关键帧释放阈值 (keyframe_until)", Default: 0.9, Min: ptrF64(0.0), Max: ptrF64(1.0), Step: ptrF64(0.05), Advanced: true},
				{Key: "diffusion_model", Type: "asset_picker", Label: "Viggle Remake 底模", Role: "diffusion_model", Default: "viggle-remake-swap-int4.safetensors", Advanced: true},
				{Key: "text_encoder", Type: "asset_picker", Label: "32B 编码器 (H3 Qwen3-VL)", Role: "text_encoder", Default: "qwen3vl_32b_minimax_h3_int8_convrot.safetensors", Advanced: true},
				{Key: "vae", Type: "asset_picker", Label: "视频 VAE (H3 Video VAE)", Role: "vae", Default: "minimax_h3_video_vae_int8_convrot.safetensors", Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"builder":      "viggle_remake",
				"custom_nodes": []string{"hf_dir:Viggle/Viggle-Remake/comfyui/ComfyUI-Viggle-Remake"},
			}),
		},
		{
			ID:            "colab_minimax_h3_dub",
			Name:          "MiniMax H3 · 无损视频配音 / 拟音 (--dub)",
			Subtitle:      "零画质损失重封装原画面 (-c:v copy) · 为静默视频配环境音/人声或克隆音色",
			Engine:        engineColabComfy,
			MediaType:     "video",
			Category:      "video",
			SchemaVersion: 3,
			Family:        "minimax_h3_video",
			MinVRAMGB:     24,
			Tags:          []string{"无损配音", "环境拟音", "声音克隆"},
			Builtin:       true,
			TelaSupported: true,
			Order:         90,
			Defaults: map[string]string{
				"diffusion_model": "minimax_h3_ref2va_pruned_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
				"vae":             "minimax_h3_video_vae_int8_convrot.safetensors",
				"audio_vae":       "minimax_h3_audio_vae_fp32.safetensors",
			},
			Inputs: []StudioRecipeInput{
				{Key: "source_video", Type: "video_single", Label: "待配音视频", Required: true, Default: ""},
				{Key: "prompt", Type: "textarea", Label: "配音 / 环境音 / 台词提示词", Required: true, Placeholder: "例如：细雨落在石板路上的沙沙声、远处低沉车流，角色轻声说…"},
				{Key: "reference_audio", Type: "audio_single", Label: "参考人声音色 (可选 · 声音克隆)", Default: ""},
				{Key: "output_format", Type: "select", Label: "输出封装方式", Default: "mp4", Options: []StudioRecipeOption{
					{Value: "mp4", Label: "MP4 · 无损画质合并音轨 (推荐)"},
					{Value: "wav", Label: "WAV · 仅导出生成音频"},
				}},
				colabTelaBackendInput(),
				{Key: "steps", Type: "number", Label: "步数", Default: 8, Min: ptrF64(3), Max: ptrF64(30), Step: ptrF64(1), Advanced: true},
				{Key: "diffusion_model", Type: "asset_picker", Label: "H3 视频底模", Role: "diffusion_model", Default: "minimax_h3_ref2va_pruned_int8_convrot.safetensors", Advanced: true},
				{Key: "loras", Type: "lora_stack", Label: "加速 / 音画 LoRA", Max: ptrF64(4), Advanced: true, Default: []map[string]any{
					{"name": "pika_h3_flex_ref2va_v1_bf16.safetensors", "strength": 1.0},
				}},
				{Key: "text_encoder", Type: "asset_picker", Label: "32B 编码器", Role: "text_encoder", Default: "qwen3vl_32b_minimax_h3_int8_convrot.safetensors", Advanced: true},
				{Key: "vae", Type: "asset_picker", Label: "视频 VAE", Role: "vae", Default: "minimax_h3_video_vae_int8_convrot.safetensors", Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"builder": "minimax_h3_dub",
			}),
		},
		{
			ID:            "colab_minimax_music3",
			Name:          "AI 音乐创作 · MiniMax Music 3",
			Subtitle:      "纯原生 ComfyUI · L4 24GB 流畅直出带歌词人声完整歌曲或纯音乐 (10–300秒)",
			Engine:        engineColabComfy,
			MediaType:     "audio",
			Category:      "audio",
			SchemaVersion: 2,
			Family:        "minimax_music3",
			MinVRAMGB:     16,
			Tags:          []string{"AI写歌", "人声演唱", "纯原生ComfyUI", "L4可跑"},
			Builtin:       true,
			Order:         95,
			Defaults: map[string]string{
				"diffusion_model": "minimax_music3_dit_int8_convrot.safetensors",
				"text_encoder":    "minimax_music3_text_encoder_pruned_int8_convrot.safetensors",
				"vae":             "minimax_music3_dav.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "music3_int8_fast",
					Label: "INT8 轻量高音质 (L4 推荐)",
					Values: map[string]any{
						"diffusion_model": "minimax_music3_dit_int8_convrot.safetensors",
						"text_encoder":    "minimax_music3_text_encoder_pruned_int8_convrot.safetensors",
						"steps":           30,
						"cfg":             1.7,
					},
				},
				{
					ID:    "music3_fp16_hq",
					Label: "FP16 高精版 (A100/G4)",
					Values: map[string]any{
						"diffusion_model": "minimax_music3_dit_fp16.safetensors",
						"text_encoder":    "minimax_music3_text_encoder_pruned_int8_convrot.safetensors",
						"steps":           35,
						"cfg":             1.7,
					},
				},
			},
			Inputs: []StudioRecipeInput{
				{Key: "prompt", Type: "textarea", Label: "音乐风格描述 (Caption: 曲风/BPM/人声/编曲)", Required: true, Placeholder: "例如：City Pop, 108 BPM, warm female vocal, Rhodes electric piano, slap bass, crisp drums..."},
				{Key: "lyrics", Type: "textarea", Label: "歌词与结构标签 ([Intro] [Verse] [Chorus] [Bridge] [Outro])", Required: false, Default: "[Instrumental]", Placeholder: "[Intro]\n...\n[Verse]\n...\n[Chorus]\n..."},
				{Key: "max_duration", Type: "number", Label: "目标最大时长 (秒)", Default: 60, Min: ptrF64(10), Max: ptrF64(300), Step: ptrF64(5)},
				{Key: "audio_format", Type: "select", Label: "音频格式", Default: "mp3", Options: []StudioRecipeOption{
					{Value: "mp3", Label: "MP3 (V0 高品质通用 · 推荐)"},
					{Value: "flac", Label: "FLAC (无损母带)"},
					{Value: "opus", Label: "Opus (高压缩轻量)"},
				}},
				{Key: "steps", Type: "number", Label: "采样步数", Default: 30, Min: ptrF64(10), Max: ptrF64(60), Step: ptrF64(1), Advanced: true},
				{Key: "cfg", Type: "number", Label: "CFG 引导强度", Default: 1.7, Min: ptrF64(0.5), Max: ptrF64(5.0), Step: ptrF64(0.1), Advanced: true},
				{Key: "top_k", Type: "number", Label: "声学采样 Top-K", Default: 50, Min: ptrF64(1), Max: ptrF64(200), Step: ptrF64(1), Advanced: true},
				{Key: "tiled_decode", Type: "toggle", Label: "分块解码省显存 (Tiled Audio VAE)", Default: true, Advanced: true},
				{Key: "diffusion_model", Type: "asset_picker", Label: "Music 3 DiT 底模", Role: "diffusion_model", Default: "minimax_music3_dit_int8_convrot.safetensors", Advanced: true},
				{Key: "text_encoder", Type: "asset_picker", Label: "Music 3 文本/歌词编码器", Role: "text_encoder", Default: "minimax_music3_text_encoder_pruned_int8_convrot.safetensors", Advanced: true},
				{Key: "vae", Type: "asset_picker", Label: "Music 3 Audio DAV", Role: "vae", Default: "minimax_music3_dav.safetensors", Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1": map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2": map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "minimax", "device": "default"}},
					"3": map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4": map[string]any{"class_type": "MiniMaxMusic3TextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "caption": "{{prompt}}", "lyrics": "{{lyrics}}", "seed": "{{seed}}", "max_duration": "{{max_duration_float}}", "cfg_scale": "{{cfg_float}}", "top_k": "{{top_k_int}}"}},
					"5": map[string]any{"class_type": "ConditioningZeroOut", "inputs": map[string]any{"conditioning": []any{"4", 0}}},
					"6": map[string]any{"class_type": "EmptyMiniMaxMusic3LatentAudio", "inputs": map[string]any{"seconds": []any{"4", 1}, "batch_size": 1}},
					"7": map[string]any{"class_type": "KSampler", "inputs": map[string]any{"model": []any{"1", 0}, "seed": "{{seed}}", "steps": "{{steps}}", "cfg": "{{cfg_float}}", "sampler_name": "euler", "scheduler": "simple", "positive": []any{"4", 0}, "negative": []any{"5", 0}, "latent_image": []any{"6", 0}, "denoise": 1.0}},
					"8": map[string]any{"class_type": "VAEDecodeAudioTiled", "inputs": map[string]any{"samples": []any{"7", 0}, "vae": []any{"3", 0}, "tile_size": 1536, "overlap": 64}},
					"9": map[string]any{"class_type": "SaveAudioAdvanced", "inputs": map[string]any{"audio": []any{"8", 0}, "filename_prefix": "{{prefix}}", "format": "{{audio_format}}"}},
				},
			}),
		},
		{
			ID:            "local_video_tool",
			Name:          "视频裁切 / 分镜 / 拼接 · 本地 FFmpeg",
			Subtitle:      "零算力本地秒出 · 精确裁剪、等长切段、自动镜头切分、多段无缝合并",
			Engine:        engineLocalFFmpeg,
			MediaType:     "video",
			Category:      "tools",
			SchemaVersion: 3,
			Family:        "local_tools",
			MinVRAMGB:     0,
			Tags:          []string{"零算力", "裁切", "分镜拆段", "无缝拼接"},
			Builtin:       true,
			Order:         96,
			Inputs: []StudioRecipeInput{
				{Key: "op", Type: "select", Label: "处理模式", Default: "trim", Options: []StudioRecipeOption{
					{Value: "trim", Label: "精确裁切指定时间段"},
					{Value: "split_even", Label: "按固定时长均匀分段"},
					{Value: "split_scene", Label: "按画面切镜自动拆段 (分镜)"},
					{Value: "merge", Label: "多段视频按顺序无缝拼接"},
				}},
				{Key: "source_video", Type: "video_single", Label: "待处理视频", Required: false, Default: "", ShowWhen: []StudioFieldCondition{{Field: "op", NotEquals: "merge"}}},
				{Key: "videos", Type: "video_list", Label: "待拼接视频列表 (按播放顺序)", Required: false, Default: []any{}, ShowWhen: []StudioFieldCondition{{Field: "op", Equals: "merge"}}},
				{Key: "start_sec", Type: "number", Label: "起始时间 (秒)", Default: 0.0, Min: ptrF64(0.0), Max: ptrF64(7200.0), Step: ptrF64(0.1), ShowWhen: []StudioFieldCondition{{Field: "op", Equals: "trim"}}},
				{Key: "duration_sec", Type: "number", Label: "截取时长 (秒，0=到结尾)", Default: 5.0, Min: ptrF64(0.0), Max: ptrF64(7200.0), Step: ptrF64(0.1), ShowWhen: []StudioFieldCondition{{Field: "op", Equals: "trim"}}},
				{Key: "segment_sec", Type: "number", Label: "每段时长 (秒)", Default: 5.0, Min: ptrF64(1.0), Max: ptrF64(600.0), Step: ptrF64(1.0), ShowWhen: []StudioFieldCondition{{Field: "op", Equals: "split_even"}}},
				{Key: "scene_threshold", Type: "number", Label: "切镜敏感度 (越小越敏锐)", Default: 0.3, Min: ptrF64(0.05), Max: ptrF64(0.9), Step: ptrF64(0.05), ShowWhen: []StudioFieldCondition{{Field: "op", Equals: "split_scene"}}},
				{Key: "reencode", Type: "toggle", Label: "重编码保证帧精确与音画同步 (推荐)", Default: true, Advanced: true},
				{Key: "target_fps", Type: "select", Label: "统一帧率 (可选，适合送给 Viggle/H3)", Default: "keep", Advanced: true, Options: []StudioRecipeOption{
					{Value: "keep", Label: "保持原视频帧率"},
					{Value: "24", Label: "统一转成 24fps (H3/Viggle 推荐)"},
					{Value: "30", Label: "统一转成 30fps"},
				}},
			},
			Comfy: mustRawJSON(map[string]any{}),
		},
	}
}
