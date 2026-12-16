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
)

const (
	engineBailianBL  = "bailian_bl"
	engineColabComfy = "colab_comfy"
)

var validRecipeIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`)

// StudioRecipeOption defines one selectable option for ratio_chips / select / model inputs.
type StudioRecipeOption struct {
	Value  string `json:"value"`
	Label  string `json:"label"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

// StudioRecipeInput describes one declarative UI field rendered by studio.js.
type StudioRecipeInput struct {
	Key         string               `json:"key"`
	Type        string               `json:"type"`
	Label       string               `json:"label"`
	Required    bool                 `json:"required,omitempty"`
	Advanced    bool                 `json:"advanced,omitempty"`
	Role        string               `json:"role,omitempty"`
	Placeholder string               `json:"placeholder,omitempty"`
	Default     any                  `json:"default,omitempty"`
	Min         *float64             `json:"min,omitempty"`
	Max         *float64             `json:"max,omitempty"`
	Step        *float64             `json:"step,omitempty"`
	Options     []StudioRecipeOption `json:"options,omitempty"`
}

// StudioRecipePreset is a one-tap parameter snapshot within a recipe.
type StudioRecipePreset struct {
	ID     string         `json:"id"`
	Label  string         `json:"label"`
	Values map[string]any `json:"values"`
}

// StudioRecipe is a pure-configuration recipe for either Bailian or Colab ComfyUI.
type StudioRecipe struct {
	ID          string               `json:"id"`
	Name        string               `json:"name"`
	Subtitle    string               `json:"subtitle"`
	Engine      string               `json:"engine"`
	MediaType   string               `json:"mediaType"`
	Family      string               `json:"family,omitempty"`
	Capability  string               `json:"capability,omitempty"`
	MinVRAMGB   int                  `json:"minVramGb,omitempty"`
	Tags        []string             `json:"tags,omitempty"`
	Builtin     bool                 `json:"builtin"`
	Order       int                  `json:"order"`
	CustomNodes []string             `json:"customNodes,omitempty"`
	Defaults    map[string]string    `json:"defaults,omitempty"`
	Presets     []StudioRecipePreset `json:"presets,omitempty"`
	Inputs      []StudioRecipeInput  `json:"inputs"`
	Comfy       json.RawMessage      `json:"comfy,omitempty"`
	Bailian     json.RawMessage      `json:"bailian,omitempty"`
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
		if _, err := os.Stat(path); err == nil {
			continue
		}
		raw, err := json.MarshalIndent(r, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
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
	if r.Engine != engineBailianBL && r.Engine != engineColabComfy {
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
	return []StudioRecipeOption{
		{Value: "auto_default", Label: "通道默认模型"},
		{Value: "qwen-image-3.0-pro", Label: "Qwen-Image 3.0 Pro"},
		{Value: "qwen-image-3.0", Label: "Qwen-Image 3.0"},
		{Value: "wan2.7-image", Label: "Wan 2.7 Image"},
		{Value: "qwen-image-2.0-pro", Label: "Qwen-Image 2.0 Pro"},
	}
}

func builtinStudioRecipes() []StudioRecipe {
	return []StudioRecipe{
		{
			ID:         "bl_t2i",
			Name:       "百炼 · 文生图",
			Subtitle:   "云端秒出，免等 GPU 开机",
			Engine:     engineBailianBL,
			MediaType:  "image",
			Capability: "image.generate",
			Tags:       []string{"云端秒出", "中文强", "零冷启"},
			Builtin:    true,
			Order:      10,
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
			ID:         "bl_img_edit",
			Name:       "百炼 · 改图与融合",
			Subtitle:   "单图精修或多图创意合成",
			Engine:     engineBailianBL,
			MediaType:  "image",
			Capability: "image.edit",
			Tags:       []string{"多图编辑", "云端秒出"},
			Builtin:    true,
			Order:      20,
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
			ID:        "colab_qwen21_t2i",
			Name:      "千问 2.1 Turbo · 文生图",
			Subtitle:  "8 步极速出图 · 顶级中文理解与文字排版",
			Engine:    engineColabComfy,
			MediaType: "image",
			Family:    "qwen_image_2.1",
			MinVRAMGB: 24,
			Tags:      []string{"8步极速", "中文排版", "L4"},
			Builtin:   true,
			Order:     30,
			Defaults: map[string]string{
				"diffusion_model": "qwen_image_2.1_turbo_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_8b_int8_convrot.safetensors",
				"vae":             "qwen_image_2.1_vae_bf16.safetensors",
			},
			Inputs: []StudioRecipeInput{
				{Key: "prompt", Type: "textarea", Label: "画面描述", Required: true, Placeholder: "支持长段精准中文描述、人物服饰与画面文字…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "qwen_image_2.1_turbo_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "功能 / 风格 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: []StudioRecipeOption{
					{Value: "3:4", Label: "3:4 竖图", Width: 896, Height: 1152},
					{Value: "9:16", Label: "9:16 手机", Width: 768, Height: 1344},
					{Value: "1:1", Label: "1:1 方图", Width: 1024, Height: 1024},
					{Value: "16:9", Label: "16:9 横屏", Width: 1344, Height: 768},
				}},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词", Advanced: true, Default: ""},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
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
			ID:        "colab_qwen21_edit",
			Name:      "千问 2.1 Turbo · 多图参考编辑",
			Subtitle:  "9 步锁脸 / 多图同框 / 万物移除 / 扩图",
			Engine:    engineColabComfy,
			MediaType: "image",
			Family:    "qwen_image_2.1",
			MinVRAMGB: 24,
			Tags:      []string{"多图锁脸", "9步编辑", "一致性"},
			Builtin:   true,
			Order:     40,
			Defaults: map[string]string{
				"diffusion_model": "qwen_image_2.1_turbo_int8_convrot.safetensors",
				"text_encoder":    "qwen3vl_8b_int8_convrot.safetensors",
				"vae":             "qwen_image_2.1_vae_bf16.safetensors",
			},
			Presets: []StudioRecipePreset{
				{
					ID:    "qw21_consistency",
					Label: "开启 GH 一致性锁脸",
					Values: map[string]any{
						"loras": []map[string]any{
							{"name": "Qwen2.1 一致性无偏移_GH_V1.0.safetensors", "strength": 0.7},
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
			Inputs: []StudioRecipeInput{
				{Key: "images", Type: "image_list", Label: "参考图（按 <image1>、<image2> 顺序）", Required: true, Min: ptrF64(1), Max: ptrF64(4), Default: []any{}},
				{Key: "prompt", Type: "textarea", Label: "编辑指令", Required: true, Placeholder: "例如：保持<image1>中人物面部特征与服饰一致，置身于…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "qwen_image_2.1_turbo_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "一致性 / 编辑 LoRA", Max: ptrF64(4), Default: []map[string]any{
					{"name": "Qwen2.1 一致性无偏移_GH_V1.0.safetensors", "strength": 0.7},
				}},
				{Key: "ratio", Type: "ratio_chips", Label: "输出画幅", Default: "3:4", Options: []StudioRecipeOption{
					{Value: "3:4", Label: "3:4 竖图", Width: 896, Height: 1152},
					{Value: "9:16", Label: "9:16 手机", Width: 768, Height: 1344},
					{Value: "1:1", Label: "1:1 方图", Width: 1024, Height: 1024},
					{Value: "16:9", Label: "16:9 横屏", Width: 1344, Height: 768},
				}},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 1, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词", Advanced: true, Default: ""},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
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
			ID:        "colab_krea2_t2i",
			Name:      "Krea2 · 唯美 / 写实人像",
			Subtitle:  "丰富 LoRA 配方 · 支持 2K 双采精修",
			Engine:    engineColabComfy,
			MediaType: "image",
			Family:    "krea2",
			MinVRAMGB: 24,
			Tags:      []string{"唯美人像", "多LoRA", "双采精修"},
			Builtin:   true,
			Order:     50,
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
			Inputs: []StudioRecipeInput{
				{Key: "prompt", Type: "textarea", Label: "画面描述", Required: true, Placeholder: "描述人物神态、服饰材质、光线氛围、镜头景深…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "krea2_turbo_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "风格 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: []StudioRecipeOption{
					{Value: "3:4", Label: "3:4 竖图", Width: 896, Height: 1152},
					{Value: "9:16", Label: "9:16 手机", Width: 768, Height: 1344},
					{Value: "1:1", Label: "1:1 方图", Width: 1024, Height: 1024},
					{Value: "16:9", Label: "16:9 横屏", Width: 1344, Height: 768},
				}},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "dual_pass", Type: "toggle", Label: "双采极清放大 (1.5x)", Default: false},
				{Key: "steps", Type: "number", Label: "一采步数", Default: 8, Min: ptrF64(4), Max: ptrF64(30), Step: ptrF64(1), Advanced: true},
				{Key: "sampler_name", Type: "select", Label: "采样器", Default: "euler", Advanced: true, Options: []StudioRecipeOption{
					{Value: "euler", Label: "euler"},
					{Value: "heunpp2", Label: "heunpp2"},
					{Value: "er_sde", Label: "er_sde"},
				}},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1": map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2": map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "krea2", "device": "default"}},
					"3": map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4": map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{prompt}}"}},
					"5": map[string]any{"class_type": "ConditioningZeroOut", "inputs": map[string]any{"conditioning": []any{"4", 0}}},
					"6": map[string]any{"class_type": "EmptyLatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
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
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
		{
			ID:        "colab_zit_t2i",
			Name:      "Z-Image Turbo (ZIT) · 写实人像",
			Subtitle:  "8 步极速出图 · 零插件快启 · 支持滑块 LoRA",
			Engine:    engineColabComfy,
			MediaType: "image",
			Family:    "z_image",
			MinVRAMGB: 16,
			Tags:      []string{"8步极速", "写实人像", "滑块LoRA"},
			Builtin:   true,
			Order:     55,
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
			Inputs: []StudioRecipeInput{
				{Key: "prompt", Type: "textarea", Label: "画面描述", Required: true, Placeholder: "支持中英文写实人像、光影材质、画面文字描述…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "z_image_turbo_bf16.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "风格 / 滑块 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: []StudioRecipeOption{
					{Value: "3:4", Label: "3:4 竖图", Width: 896, Height: 1152},
					{Value: "9:16", Label: "9:16 手机", Width: 768, Height: 1344},
					{Value: "1:1", Label: "1:1 方图", Width: 1024, Height: 1024},
					{Value: "16:9", Label: "16:9 横屏", Width: 1344, Height: 768},
				}},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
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
			},
			Comfy: mustRawJSON(map[string]any{
				"graph": map[string]any{
					"1":  map[string]any{"class_type": "UNETLoader", "inputs": map[string]any{"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
					"2":  map[string]any{"class_type": "CLIPLoader", "inputs": map[string]any{"clip_name": "{{text_encoder}}", "type": "lumina2", "device": "default"}},
					"3":  map[string]any{"class_type": "VAELoader", "inputs": map[string]any{"vae_name": "{{vae}}"}},
					"4":  map[string]any{"class_type": "ModelSamplingAuraFlow", "inputs": map[string]any{"model": []any{"1", 0}, "shift": "{{shift}}"}},
					"5":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{prompt}}"}},
					"6":  map[string]any{"class_type": "CLIPTextEncode", "inputs": map[string]any{"clip": []any{"2", 0}, "text": "{{negative_prompt}}"}},
					"7":  map[string]any{"class_type": "EmptySD3LatentImage", "inputs": map[string]any{"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
					"8":  map[string]any{"class_type": "KSampler", "inputs": map[string]any{"model": []any{"4", 0}, "seed": "{{seed}}", "steps": "{{steps}}", "cfg": "{{cfg}}", "sampler_name": "{{sampler_name}}", "scheduler": "{{scheduler}}", "positive": []any{"5", 0}, "negative": []any{"6", 0}, "latent_image": []any{"7", 0}, "denoise": 1.0}},
					"9":  map[string]any{"class_type": "VAEDecode", "inputs": map[string]any{"samples": []any{"8", 0}, "vae": []any{"3", 0}}},
					"10": map[string]any{"class_type": "SaveImage", "inputs": map[string]any{"images": []any{"9", 0}, "filename_prefix": "{{prefix}}"}},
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
			ID:        "colab_moss_t2i",
			Name:      "MOSS-Image · 精绘 / 柔光",
			Subtitle:  "5.4GB 轻底模 + Qwen3.5-9B · Spectrum 自适应加速",
			Engine:    engineColabComfy,
			MediaType: "image",
			Family:    "moss_image",
			MinVRAMGB: 24,
			Tags:      []string{"长提示词", "Spectrum加速", "PagedVAE"},
			Builtin:   true,
			Order:     60,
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
					Label: "PaxSinica V3 古风特调",
					Values: map[string]any{
						"diffusion_model": "Moss-PaxSinica_V3_int8_convrot.safetensors",
						"use_spectrum":    true,
						"steps":           25,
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
			Inputs: []StudioRecipeInput{
				{Key: "prompt", Type: "textarea", Label: "画面描述", Required: true, Placeholder: "支持超长中文细节描述与写实柔光人像…"},
				{Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: "moss_image_sft_int8_convrot.safetensors"},
				{Key: "loras", Type: "lora_stack", Label: "风格 / 功能 LoRA", Max: ptrF64(4), Default: []any{}},
				{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: "3:4", Options: []StudioRecipeOption{
					{Value: "3:4", Label: "3:4 竖图", Width: 896, Height: 1152},
					{Value: "9:16", Label: "9:16 手机", Width: 768, Height: 1344},
					{Value: "1:1", Label: "1:1 方图", Width: 1024, Height: 1024},
					{Value: "16:9", Label: "16:9 横屏", Width: 1344, Height: 768},
				}},
				{Key: "batch", Type: "stepper", Label: "张数", Default: 2, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)},
				{Key: "use_spectrum", Type: "toggle", Label: "Spectrum 自适应加速", Default: true},
				{Key: "steps", Type: "number", Label: "步数", Default: 25, Min: ptrF64(6), Max: ptrF64(40), Step: ptrF64(1), Advanced: true},
				{Key: "cfg", Type: "number", Label: "CFG", Default: 2.5, Min: ptrF64(1.0), Max: ptrF64(7.0), Step: ptrF64(0.5), Advanced: true},
				{Key: "negative_prompt", Type: "textarea", Label: "负向提示词（柔光建议留空）", Default: "", Advanced: true},
				{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true},
			},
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
					},
					"lora_chain": map[string]any{
						"param":         "loras",
						"base_ref":      []any{"1", 0},
						"node_id_start": 100,
					},
				},
			}),
		},
	}
}
