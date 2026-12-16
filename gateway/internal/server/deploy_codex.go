package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// grockCodexProvider is one entry in ~/.codex/grock-providers.json. The Codex
// driver merges these into its provider list; per-session `-c` overrides carry
// the same definition to `codex exec` without touching config.toml.
type grockCodexProvider struct {
	ID                      string `json:"id"`
	Name                    string `json:"name"`
	BaseURL                 string `json:"base_url"`
	WireAPI                 string `json:"wire_api"`
	RequiresOpenAIAuth      bool   `json:"requires_openai_auth"`
	ExperimentalBearerToken string `json:"experimental_bearer_token,omitempty"`
}

type grockCodexCatalog struct {
	Models []map[string]any `json:"models"`
}

const grockCodexProvidersFile = "grock-providers.json"
const grockCodexCatalogFile = "grock-deployments-catalog.json"

func codexProviderIDForDeployment(dep ModelDeployment) string {
	if strings.TrimSpace(dep.ProviderID) != "" {
		return dep.ProviderID
	}
	return "colab_" + dep.ID
}

func codexDeployProviderName(dep ModelDeployment) string {
	name := strings.TrimSpace(dep.Name)
	if name == "" {
		name = dep.ModelID
	}
	return "Colab · " + name
}

func buildCodexDeployCatalogEntry(dep ModelDeployment, priority int) map[string]any {
	preset, _ := findDeployPreset(dep.PresetID)
	ctxLen := presetContextLen(preset, dep.GPUType)
	if ctxLen <= 0 {
		ctxLen = 32768
	}
	levelDescriptions := map[string]string{
		"low":    "Fast responses with lighter reasoning",
		"medium": "Balances speed and reasoning depth",
		"high":   "Greater reasoning depth for complex problems",
		"xhigh":  "Extra high reasoning depth for complex problems",
	}
	levelOrder := []string{"low", "medium", "high", "xhigh"}
	if len(preset.ReasoningLevels) > 0 {
		levelOrder = preset.ReasoningLevels
	}
	levels := make([]map[string]string, 0, len(levelOrder))
	for _, lv := range levelOrder {
		desc := levelDescriptions[lv]
		if desc == "" {
			desc = lv
		}
		levels = append(levels, map[string]string{"effort": lv, "description": desc})
	}
	defaultLevel := "medium"
	if preset.DefaultReasoningLevel != "" {
		defaultLevel = preset.DefaultReasoningLevel
	}
	return map[string]any{
		"slug":                             dep.ModelID,
		"display_name":                     dep.Name,
		"description":                      "Grock 本机部署 · Colab " + dep.GPUType,
		"default_reasoning_level":          defaultLevel,
		"supported_reasoning_levels":       levels,
		"context_window":                   ctxLen,
		"effective_context_window_percent": 90,
		"supports_parallel_tool_calls":     false,
		"supports_image_detail_original":   false,
		"input_modalities":                 []string{"text"},
		"shell_type":                       "default",
		"visibility":                       "list",
		"supported_in_api":                 true,
		"priority":                         priority,
		"base_instructions":                "",
		"support_verbosity":                false,
		"supports_reasoning_summaries":     false,
		"experimental_supported_tools":     []string{},
		"truncation_policy":                map[string]any{"mode": "bytes", "limit": 10000},
	}
}

func writeJSONAtomic(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	// The provider feed may contain API keys for third-party services.
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// syncCodexProviders publishes ready/degraded deployments to the Codex driver
// provider feed so they show up as selectable providers in Grock sessions.
func (m *deployManager) syncCodexProviders(ctx context.Context) {
	if m.codexHome == "" {
		return
	}
	deps, err := m.store.ListDeployments(ctx, 100)
	if err != nil {
		return
	}
	providers := make([]grockCodexProvider, 0)
	models := make([]map[string]any, 0)
	priority := 1
	for _, dep := range deps {
		if dep.Status != deployStatusReady && dep.Status != deployStatusDegraded {
			continue
		}
		providers = append(providers, grockCodexProvider{
			ID:                 codexProviderIDForDeployment(dep),
			Name:               codexDeployProviderName(dep),
			BaseURL:            dep.LocalBaseURL(),
			WireAPI:            "responses",
			RequiresOpenAIAuth: false,
		})
		models = append(models, buildCodexDeployCatalogEntry(dep, priority))
		priority++
	}
	if provs, perr := m.store.ListExternalProviders(ctx); perr == nil {
		for _, p := range provs {
			if !p.ForCodex || strings.TrimSpace(p.ModelID) == "" {
				continue
			}
			name := strings.TrimSpace(p.Name)
			if name == "" {
				name = p.ModelID
			}
			providers = append(providers, grockCodexProvider{
				ID:                      p.ID,
				Name:                    "API · " + name,
				BaseURL:                 p.BaseURL,
				WireAPI:                 "responses",
				RequiresOpenAIAuth:      false,
				ExperimentalBearerToken: p.APIKey,
			})
			models = append(models, buildExternalCodexCatalogEntry(p, priority))
			priority++
		}
	}
	_ = writeJSONAtomic(filepath.Join(m.codexHome, grockCodexProvidersFile), providers)
	_ = writeJSONAtomic(filepath.Join(m.codexHome, grockCodexCatalogFile), grockCodexCatalog{Models: models})
}

func buildExternalCodexCatalogEntry(p ExternalProvider, priority int) map[string]any {
	ctxLen := p.ContextLen
	if ctxLen <= 0 {
		ctxLen = 32768
	}
	levels := []map[string]string{
		{"effort": "low", "description": "Fast responses with lighter reasoning"},
		{"effort": "medium", "description": "Balances speed and reasoning depth"},
		{"effort": "high", "description": "Greater reasoning depth for complex problems"},
		{"effort": "xhigh", "description": "Extra high reasoning depth for complex problems"},
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = p.ModelID
	}
	return map[string]any{
		"slug":                             p.ModelID,
		"display_name":                     name,
		"description":                      "第三方 API · " + strings.TrimSpace(p.BaseURL),
		"default_reasoning_level":          "medium",
		"supported_reasoning_levels":       levels,
		"context_window":                   ctxLen,
		"effective_context_window_percent": 90,
		"supports_parallel_tool_calls":     false,
		"supports_image_detail_original":   false,
		"input_modalities":                 []string{"text"},
		"shell_type":                       "default",
		"visibility":                       "list",
		"supported_in_api":                 true,
		"priority":                         priority,
		"base_instructions":                "",
		"support_verbosity":                false,
		"supports_reasoning_summaries":     false,
		"experimental_supported_tools":     []string{},
		"truncation_policy":                map[string]any{"mode": "bytes", "limit": 10000},
	}
}
