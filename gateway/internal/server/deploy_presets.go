package server

import (
	"fmt"
	"strings"
)

// DeployGPUOption describes one Colab accelerator option for local model
// deployments. It intentionally mirrors the Studio GPU list so the UI stays
// consistent across both Colab-powered features.
type DeployGPUOption struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Desc   string `json:"desc"`
	Paid   bool   `json:"paid,omitempty"`
	VRAMGB int    `json:"vramGb,omitempty"`
}

var deployGPUOptions = []DeployGPUOption{
	{ID: "T4", Label: "T4", Desc: "16GB · 入门最省 CU，跑 4B 刚好", VRAMGB: 16},
	{ID: "L4", Label: "L4", Desc: "24GB · 推荐性价比，8B / 14B-AWQ 稳跑", VRAMGB: 24},
	{ID: "G4", Label: "G4", Desc: "24GB · Colab 新型 GPU，L4 紧张时可选", VRAMGB: 24},
	{ID: "A100", Label: "A100", Desc: "40GB · 大显存，32B-AWQ 可用 (CU 消耗较高)", Paid: true, VRAMGB: 40},
	{ID: "H100", Label: "H100", Desc: "80GB · 旗舰最快 (极高 CU 消耗)", Paid: true, VRAMGB: 80},
}

func findDeployGPU(id string) (DeployGPUOption, bool) {
	key := strings.ToUpper(strings.TrimSpace(id))
	for _, g := range deployGPUOptions {
		if g.ID == key {
			return g, true
		}
	}
	return DeployGPUOption{}, false
}

// DeployPreset is a declarative recipe for serving one open-source model with
// vLLM on a Colab GPU (OpenAI-compatible Responses/Chat API).
type DeployPreset struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Subtitle        string         `json:"subtitle"`
	Description     string         `json:"description"`
	HFRepo          string         `json:"hfRepo"`
	ModelID         string         `json:"modelId"`
	SizeLabel       string         `json:"sizeLabel"`
	ContextLen      int            `json:"contextLen"`
	ContextLenByGPU map[string]int `json:"contextLenByGpu,omitempty"`
	GPUs            []string       `json:"gpus"`
	ToolCallParser  string         `json:"toolCallParser,omitempty"`
	ReasoningParser string         `json:"reasoningParser,omitempty"`
}

var deployPresets = []DeployPreset{
	{
		ID:              "qwen3-4b",
		Name:            "Qwen3 4B",
		Subtitle:        "轻量 · T4 也能跑",
		Description:     "Qwen3 4B 原生 BF16，适合 T4 16GB；支持推理与工具调用。",
		HFRepo:          "Qwen/Qwen3-4B",
		ModelID:         "qwen3-4b",
		SizeLabel:       "4B · ~8GB",
		ContextLen:      32768,
		ContextLenByGPU: map[string]int{"T4": 16384},
		GPUs:            []string{"T4", "L4", "G4", "A100", "H100"},
		ToolCallParser:  "hermes",
		ReasoningParser: "qwen3",
	},
	{
		ID:              "qwen3-8b",
		Name:            "Qwen3 8B",
		Subtitle:        "均衡推荐 · L4 主力",
		Description:     "Qwen3 8B 原生 BF16，L4 24GB 可稳跑 32K 上下文，适合 Codex 编码代理。",
		HFRepo:          "Qwen/Qwen3-8B",
		ModelID:         "qwen3-8b",
		SizeLabel:       "8B · ~16GB",
		ContextLen:      32768,
		ContextLenByGPU: map[string]int{"G4": 32768},
		GPUs:            []string{"L4", "G4", "A100", "H100"},
		ToolCallParser:  "hermes",
		ReasoningParser: "qwen3",
	},
	{
		ID:              "qwen3-14b-awq",
		Name:            "Qwen3 14B (AWQ)",
		Subtitle:        "4bit 量化 · L4 可跑",
		Description:     "Qwen3 14B AWQ 4bit 量化，约 10GB 显存，L4 24GB 稳跑。",
		HFRepo:          "Qwen/Qwen3-14B-AWQ",
		ModelID:         "qwen3-14b-awq",
		SizeLabel:       "14B · AWQ · ~10GB",
		ContextLen:      32768,
		GPUs:            []string{"L4", "G4", "A100", "H100"},
		ToolCallParser:  "hermes",
		ReasoningParser: "qwen3",
	},
	{
		ID:              "qwen3-32b-awq",
		Name:            "Qwen3 32B (AWQ)",
		Subtitle:        "大模型 · 需 A100/H100",
		Description:     "Qwen3 32B AWQ 4bit 量化，约 19GB 显存，需要 A100 40GB 或 H100。",
		HFRepo:          "Qwen/Qwen3-32B-AWQ",
		ModelID:         "qwen3-32b-awq",
		SizeLabel:       "32B · AWQ · ~19GB",
		ContextLen:      32768,
		GPUs:            []string{"A100", "H100"},
		ToolCallParser:  "hermes",
		ReasoningParser: "qwen3",
	},
}

func listDeployPresets() []DeployPreset {
	out := make([]DeployPreset, len(deployPresets))
	copy(out, deployPresets)
	return out
}

func findDeployPreset(id string) (DeployPreset, bool) {
	key := strings.TrimSpace(id)
	for _, p := range deployPresets {
		if p.ID == key {
			return p, true
		}
	}
	return DeployPreset{}, false
}

func presetSupportsGPU(p DeployPreset, gpu string) bool {
	key := strings.ToUpper(strings.TrimSpace(gpu))
	for _, g := range p.GPUs {
		if g == key {
			return true
		}
	}
	return false
}

// presetContextLen returns the max model length to use on the given GPU.
func presetContextLen(p DeployPreset, gpu string) int {
	if n, ok := p.ContextLenByGPU[strings.ToUpper(strings.TrimSpace(gpu))]; ok && n > 0 {
		return n
	}
	if p.ContextLen > 0 {
		return p.ContextLen
	}
	return 8192
}

// dtypeForDeployGPU picks the vLLM --dtype value. T4 (Turing) has no native
// bfloat16, so it needs float16; Ada/Hopper/Ampere cards use bfloat16.
func dtypeForDeployGPU(gpu string) string {
	if strings.EqualFold(strings.TrimSpace(gpu), "T4") {
		return "float16"
	}
	return "bfloat16"
}

func validateDeployRequest(presetID, gpuType string) (DeployPreset, string, error) {
	preset, ok := findDeployPreset(presetID)
	if !ok {
		return DeployPreset{}, "", &studioBadRequestError{Msg: fmt.Sprintf("未知模型预设 %q", presetID)}
	}
	gpu, ok := findDeployGPU(gpuType)
	if !ok {
		return DeployPreset{}, "", &studioBadRequestError{Msg: fmt.Sprintf("未知 GPU 类型 %q", gpuType)}
	}
	if !presetSupportsGPU(preset, gpu.ID) {
		return DeployPreset{}, "", &studioBadRequestError{
			Msg: fmt.Sprintf("模型 %s 不支持 %s（可选：%s）", preset.Name, gpu.ID, strings.Join(preset.GPUs, " / ")),
		}
	}
	return preset, gpu.ID, nil
}
