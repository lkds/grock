package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const defaultAssetHubDir = "/root/comfy-asset-hub"

// StudioFamilyInfo mirrors catalog/families.yaml metadata for a model family.
type StudioFamilyInfo struct {
	DisplayName        string            `json:"display_name"`
	Architecture       string            `json:"architecture"`
	RequiredComponents map[string]string `json:"required_components,omitempty"`
	KeyCustomNodes     []string          `json:"key_custom_nodes,omitempty"`
	LoraCompatibility  string            `json:"lora_compatibility,omitempty"`
	TypicalParams      map[string]any    `json:"typical_params,omitempty"`
	Strengths          []string          `json:"strengths,omitempty"`
	Caveats            []string          `json:"caveats,omitempty"`
}

// StudioAssetSources summarizes where an asset lives across the 3 tiers.
type StudioAssetSources struct {
	RemoteURL string   `json:"remote_url,omitempty"`
	GDrive    []string `json:"gdrive,omitempty"`
	Quark     []string `json:"quark,omitempty"`
}

// StudioAssetItem is a UI-safe model/LoRA entry from catalog/index.json.
type StudioAssetItem struct {
	ID                  string             `json:"id"`
	CanonicalFilename   string             `json:"canonical_filename"`
	Family              string             `json:"family"`
	Role                string             `json:"role"`
	Precision           string             `json:"precision"`
	SizeBytes           int64              `json:"size_bytes"`
	SizeHuman           string             `json:"size_human"`
	PreferredSource     string             `json:"preferred_source"`
	Aliases             []string           `json:"aliases,omitempty"`
	RequiresHFToken     bool               `json:"requires_hf_token,omitempty"`
	VerifiedDownloadURL string             `json:"verified_download_url,omitempty"`
	HFRepo              string             `json:"hf_repo,omitempty"`
	Notes               string             `json:"notes,omitempty"`
	StyleTags           []string           `json:"style_tags,omitempty"`
	TriggerWords        []string           `json:"trigger_words,omitempty"`
	RecommendedWeight   any                `json:"recommended_weight,omitempty"`
	Sources             StudioAssetSources `json:"sources"`
}

// StudioFamilyAssets groups pickable assets for one model family.
type StudioFamilyAssets struct {
	DiffusionModels []StudioAssetItem `json:"diffusion_models"`
	Loras           []StudioAssetItem `json:"loras"`
	TextEncoders    []StudioAssetItem `json:"text_encoders"`
	VAEs            []StudioAssetItem `json:"vaes"`
	Upscalers       []StudioAssetItem `json:"upscalers"`
	ControlNets     []StudioAssetItem `json:"controlnets"`
	AuxModels       []StudioAssetItem `json:"aux_models"`
}

// StudioCatalogSummary gives lightweight counts for UI status headers.
type StudioCatalogSummary struct {
	Available     bool   `json:"available"`
	GeneratedAt   string `json:"generatedAt,omitempty"`
	TotalModels   int    `json:"totalModels"`
	FamiliesCount int    `json:"familiesCount"`
	Error         string `json:"error,omitempty"`
}

// StudioCatalogResponse is returned by /api/studio/catalog and embedded in bootstrap.
type StudioCatalogResponse struct {
	Summary        StudioCatalogSummary          `json:"summary"`
	Families       map[string]StudioFamilyInfo   `json:"families"`
	AssetsByFamily map[string]StudioFamilyAssets `json:"assetsByFamily"`
}

type rawCatalogIndex struct {
	SchemaVersion int                         `json:"schema_version"`
	GeneratedAt   string                      `json:"generated_at"`
	Families      map[string]StudioFamilyInfo `json:"families"`
	Models        []StudioAssetItem           `json:"models"`
}

type studioCatalogCache struct {
	mu          sync.Mutex
	hubDir      string
	dataDir     string
	lastModTime time.Time
	hasSnapshot bool
	snapshot    StudioCatalogResponse
	byID        map[string]StudioAssetItem
	byExactName map[string]StudioAssetItem
	byLowerName map[string]StudioAssetItem
}

func newStudioCatalogCache(hubDir string) *studioCatalogCache {
	dir := strings.TrimSpace(hubDir)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("GROCK_ASSET_HUB_DIR"))
	}
	if dir == "" {
		dir = defaultAssetHubDir
	}
	return &studioCatalogCache{
		hubDir:      dir,
		byID:        make(map[string]StudioAssetItem),
		byExactName: make(map[string]StudioAssetItem),
		byLowerName: make(map[string]StudioAssetItem),
	}
}

func (c *studioCatalogCache) HubDir() string {
	return c.hubDir
}

func (c *studioCatalogCache) IndexPath() string {
	return filepath.Join(c.hubDir, "catalog", "index.json")
}

func emptyCatalogResponse(errMsg string) StudioCatalogResponse {
	return StudioCatalogResponse{
		Summary: StudioCatalogSummary{
			Available: false,
			Error:     errMsg,
		},
		Families:       map[string]StudioFamilyInfo{},
		AssetsByFamily: map[string]StudioFamilyAssets{},
	}
}

func sourcePriority(pref string) int {
	switch pref {
	case "tier1_url":
		return 0
	case "tier2_gdrive":
		return 1
	case "tier3_quark":
		return 2
	default:
		return 3
	}
}

func sortAssetItems(items []StudioAssetItem) {
	sort.Slice(items, func(i, j int) bool {
		pi, pj := sourcePriority(items[i].PreferredSource), sourcePriority(items[j].PreferredSource)
		if pi != pj {
			return pi < pj
		}
		return strings.ToLower(items[i].CanonicalFilename) < strings.ToLower(items[j].CanonicalFilename)
	})
}

type hubLoraMeta struct {
	TrainedWords []string
	Notes        string
}

func loadHubLoraMetadata(hubDir string) map[string]hubLoraMeta {
	out := make(map[string]hubLoraMeta)
	if strings.TrimSpace(hubDir) == "" {
		return out
	}
	dir := filepath.Join(hubDir, "workflows", "raw", "quark_ai_pool", "02_Workflows")
	if _, err := os.Stat(dir); err != nil {
		return out
	}
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".metadata.json") {
			return nil
		}
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			return nil
		}
		var doc struct {
			FileName  string `json:"file_name"`
			ModelName string `json:"model_name"`
			Notes     string `json:"notes"`
			Civitai   struct {
				TrainedWords []string `json:"trainedWords"`
			} `json:"civitai"`
		}
		if json.Unmarshal(raw, &doc) != nil {
			return nil
		}
		stem := strings.TrimSpace(doc.FileName)
		if stem == "" {
			stem = strings.TrimSuffix(d.Name(), ".metadata.json")
		}
		if stem == "" {
			return nil
		}
		words := make([]string, 0, len(doc.Civitai.TrainedWords))
		seen := make(map[string]bool)
		for _, w := range doc.Civitai.TrainedWords {
			tw := strings.TrimSpace(w)
			if tw != "" && !seen[tw] {
				seen[tw] = true
				words = append(words, tw)
			}
		}
		notes := strings.TrimSpace(doc.Notes)
		if notes == "" {
			notes = strings.TrimSpace(doc.ModelName)
		}
		out[strings.ToLower(stem)] = hubLoraMeta{
			TrainedWords: words,
			Notes:        notes,
		}
		return nil
	})
	return out
}

// Get returns the cached catalog snapshot, automatically reloading when catalog/index.json changes.
func (c *studioCatalogCache) Get(forceRefresh bool) StudioCatalogResponse {
	c.mu.Lock()
	defer c.mu.Unlock()

	idxPath := c.IndexPath()
	st, err := os.Stat(idxPath)
	if err != nil {
		resp := emptyCatalogResponse("未找到资产索引 " + idxPath)
		c.snapshot = resp
		c.hasSnapshot = false
		return resp
	}
	if !forceRefresh && c.hasSnapshot && st.ModTime().Equal(c.lastModTime) {
		return c.snapshot
	}

	raw, err := os.ReadFile(idxPath)
	if err != nil {
		return emptyCatalogResponse("读取资产索引失败: " + err.Error())
	}
	var parsed rawCatalogIndex
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return emptyCatalogResponse("解析资产索引失败: " + err.Error())
	}

	if parsed.Families == nil {
		parsed.Families = map[string]StudioFamilyInfo{}
	}
	metaByStem := loadHubLoraMetadata(c.hubDir)
	assetsByFam := make(map[string]StudioFamilyAssets)
	byIDMap := make(map[string]StudioAssetItem, len(parsed.Models))
	exactMap := make(map[string]StudioAssetItem, len(parsed.Models)*2)
	lowerMap := make(map[string]StudioAssetItem, len(parsed.Models)*2)

	for _, m := range parsed.Models {
		if m.CanonicalFilename != "" && len(metaByStem) > 0 {
			stem := strings.ToLower(strings.TrimSuffix(filepath.Base(m.CanonicalFilename), filepath.Ext(m.CanonicalFilename)))
			if meta, ok := metaByStem[stem]; ok {
				if len(m.TriggerWords) == 0 && len(meta.TrainedWords) > 0 {
					m.TriggerWords = append([]string(nil), meta.TrainedWords...)
				}
				if strings.TrimSpace(m.Notes) == "" && meta.Notes != "" {
					m.Notes = meta.Notes
				}
			}
		}
		if m.ID != "" {
			byIDMap[m.ID] = m
		}
		if m.CanonicalFilename != "" {
			if _, exists := exactMap[m.CanonicalFilename]; !exists {
				exactMap[m.CanonicalFilename] = m
			}
			lk := strings.ToLower(m.CanonicalFilename)
			if _, exists := lowerMap[lk]; !exists {
				lowerMap[lk] = m
			}
		}
		for _, alias := range m.Aliases {
			if alias == "" {
				continue
			}
			if _, exists := exactMap[alias]; !exists {
				exactMap[alias] = m
			}
			lk := strings.ToLower(alias)
			if _, exists := lowerMap[lk]; !exists {
				lowerMap[lk] = m
			}
		}

		group := assetsByFam[m.Family]
		switch m.Role {
		case "diffusion_model", "checkpoint":
			group.DiffusionModels = append(group.DiffusionModels, m)
		case "upscaler_diffusion":
			group.DiffusionModels = append(group.DiffusionModels, m)
			group.Upscalers = append(group.Upscalers, m)
		case "upscaler", "latent_upscaler":
			group.Upscalers = append(group.Upscalers, m)
		case "adapter_or_aux":
			lowFn := strings.ToLower(m.CanonicalFilename)
			if strings.Contains(lowFn, "controlnet") || strings.Contains(lowFn, "t2i-adapter") || strings.Contains(lowFn, "openpose") {
				group.ControlNets = append(group.ControlNets, m)
			} else {
				group.AuxModels = append(group.AuxModels, m)
			}
		case "model_other":
			lowFn := strings.ToLower(m.CanonicalFilename)
			if strings.Contains(lowFn, "control_") || strings.Contains(lowFn, "t2i-adapter") {
				group.ControlNets = append(group.ControlNets, m)
			} else if strings.Contains(lowFn, "gfpgan") || strings.Contains(lowFn, "codeformer") || strings.Contains(lowFn, "ben2") {
				group.AuxModels = append(group.AuxModels, m)
			}
			if m.Family == "z_image" {
				for _, gd := range m.Sources.GDrive {
					if strings.HasPrefix(gd, "zit_bases/") {
						group.DiffusionModels = append(group.DiffusionModels, m)
						break
					}
				}
			}
		case "lora":
			group.Loras = append(group.Loras, m)
		case "text_encoder", "llm_vlm":
			group.TextEncoders = append(group.TextEncoders, m)
		case "vae":
			group.VAEs = append(group.VAEs, m)
		}
		assetsByFam[m.Family] = group
	}

	for fam, grp := range assetsByFam {
		sortAssetItems(grp.DiffusionModels)
		sortAssetItems(grp.Loras)
		sortAssetItems(grp.TextEncoders)
		sortAssetItems(grp.VAEs)
		sortAssetItems(grp.Upscalers)
		sortAssetItems(grp.ControlNets)
		sortAssetItems(grp.AuxModels)
		if grp.DiffusionModels == nil {
			grp.DiffusionModels = []StudioAssetItem{}
		}
		if grp.Loras == nil {
			grp.Loras = []StudioAssetItem{}
		}
		if grp.TextEncoders == nil {
			grp.TextEncoders = []StudioAssetItem{}
		}
		if grp.VAEs == nil {
			grp.VAEs = []StudioAssetItem{}
		}
		if grp.Upscalers == nil {
			grp.Upscalers = []StudioAssetItem{}
		}
		if grp.ControlNets == nil {
			grp.ControlNets = []StudioAssetItem{}
		}
		if grp.AuxModels == nil {
			grp.AuxModels = []StudioAssetItem{}
		}
		assetsByFam[fam] = grp
	}

	resp := StudioCatalogResponse{
		Summary: StudioCatalogSummary{
			Available:     true,
			GeneratedAt:   parsed.GeneratedAt,
			TotalModels:   len(parsed.Models),
			FamiliesCount: len(parsed.Families),
		},
		Families:       parsed.Families,
		AssetsByFamily: assetsByFam,
	}
	c.snapshot = resp
	c.lastModTime = st.ModTime()
	c.hasSnapshot = true
	c.byID = byIDMap
	c.byExactName = exactMap
	c.byLowerName = lowerMap
	return resp
}

// FindAsset resolves a model/LoRA/VAE/TextEncoder by filename or alias across all families.
func (c *studioCatalogCache) FindAsset(filename string) (StudioAssetItem, bool) {
	c.Get(false)
	fn := strings.TrimSpace(filename)
	if fn == "" {
		return StudioAssetItem{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if item, ok := c.byExactName[fn]; ok {
		return item, true
	}
	item, ok := c.byLowerName[strings.ToLower(fn)]
	return item, ok
}

// FindAssetByID resolves an asset strictly by its catalog ID.
func (c *studioCatalogCache) FindAssetByID(id string) (StudioAssetItem, bool) {
	c.Get(false)
	aid := strings.TrimSpace(id)
	if aid == "" {
		return StudioAssetItem{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.byID[aid]
	return item, ok
}

// GDriveTargetRelForAsset maps a catalog asset into its canonical relative path under gdrive:comfy_models/.
func GDriveTargetRelForAsset(m StudioAssetItem) string {
	fn := filepath.Base(strings.TrimSpace(m.CanonicalFilename))
	fam := strings.ToLower(strings.TrimSpace(m.Family))
	switch m.Role {
	case "lora":
		switch fam {
		case "z_image":
			return "zit_loras/" + fn
		case "krea2":
			return "krea2_loras/" + fn
		case "qwen_image_2.1":
			return "qwen21_loras/" + fn
		case "moss_image":
			return "moss_loras/" + fn
		case "flux2_klein":
			return "f2k_loras/" + fn
		default:
			if fam != "" && fam != "unknown" {
				return fam + "_loras/" + fn
			}
			return "loras/" + fn
		}
	case "diffusion_model", "checkpoint":
		switch fam {
		case "z_image":
			return "zit_models/" + fn
		case "krea2":
			return "krea2_models/" + fn
		case "qwen_image_2.1":
			return "qwen21_models/" + fn
		case "moss_image":
			return "moss_models/" + fn
		case "flux2_klein":
			return "f2k_models/" + fn
		default:
			if fam != "" && fam != "unknown" {
				return fam + "_models/" + fn
			}
			return "models/" + fn
		}
	case "model_other":
		if fam == "z_image" {
			return "zit_models/" + fn
		}
		return "models/" + fn
	case "text_encoder", "llm_vlm":
		switch fam {
		case "z_image":
			return "zit_text_encoders/" + fn
		case "moss_image":
			return "moss_text_encoders/" + fn
		case "flux2_klein":
			return "f2k_text_encoders/" + fn
		case "krea2":
			return "krea2_text_encoders/" + fn
		default:
			return "text_encoders/" + fn
		}
	case "vae":
		return "vae/" + fn
	case "upscaler", "upscaler_diffusion":
		return "upscale_models/" + fn
	case "latent_upscaler":
		return "latent_upscale_models/" + fn
	default:
		if fam != "" && fam != "unknown" {
			return fam + "/" + fn
		}
		return fn
	}
}

// StudioColabVLMOption describes a selectable local VLM model for Colab GPU reverse prompting.
type StudioColabVLMOption struct {
	ID              string `json:"id"`
	Filename        string `json:"filename"`
	Label           string `json:"label"`
	MmprojFilename  string `json:"mmprojFilename"`
	SizeHuman       string `json:"sizeHuman"`
	PreferredSource string `json:"preferredSource"`
	Recommended     bool   `json:"recommended,omitempty"`
}

func pairColabVLMMmproj(filename string, all []StudioAssetItem) string {
	low := strings.ToLower(strings.TrimSpace(filename))
	if low == "" || strings.Contains(low, "mmproj") {
		return ""
	}
	byLower := make(map[string]StudioAssetItem, len(all))
	for _, item := range all {
		cf := strings.TrimSpace(item.CanonicalFilename)
		if cf != "" {
			byLower[strings.ToLower(cf)] = item
		}
	}
	pickFirst := func(cands ...string) string {
		for _, c := range cands {
			if hit, ok := byLower[strings.ToLower(c)]; ok {
				return hit.CanonicalFilename
			}
		}
		return ""
	}
	switch {
	case strings.Contains(low, "deepseek-v4-pro-qwen3.5-9b"):
		if strings.Contains(low, "q6_k") {
			if mm := pickFirst("DeepSeek-V4-Pro-Qwen3.5-9B-UNCENSORED-heretic.mmproj-f16.gguf", "DeepSeek-V4-Pro-Qwen3.5-9B-UNCENSORED-heretic.mmproj-Q8_0.gguf"); mm != "" {
				return mm
			}
		} else if mm := pickFirst("DeepSeek-V4-Pro-Qwen3.5-9B-UNCENSORED-heretic.mmproj-Q8_0.gguf", "DeepSeek-V4-Pro-Qwen3.5-9B-UNCENSORED-heretic.mmproj-f16.gguf"); mm != "" {
			return mm
		}
	case strings.Contains(low, "qwen-image-2.1-pe-i2i"):
		if mm := pickFirst("Qwen-Image-2.1-PE-I2I.mmproj-bf16.gguf"); mm != "" {
			return mm
		}
	case strings.Contains(low, "hauhaucs") || strings.Contains(low, "heretic-v2"):
		if mm := pickFirst("mmproj-Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-BF16.gguf", "mmproj-Qwen3.5-9B-BF16.gguf"); mm != "" {
			return mm
		}
	case strings.Contains(low, "qwen3.5-4b"):
		if mm := pickFirst("mmproj-Qwen3.5-4B-BF16.gguf", "mmproj-Qwen3.5-4B-F16.gguf"); mm != "" {
			return mm
		}
	case strings.Contains(low, "qwen3.5-9b"):
		if mm := pickFirst("mmproj-Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-BF16.gguf", "mmproj-Qwen3.5-9B-BF16.gguf"); mm != "" {
			return mm
		}
	}
	sizeTag := ""
	if strings.Contains(low, "4b") {
		sizeTag = "4b"
	} else if strings.Contains(low, "9b") {
		sizeTag = "9b"
	}
	for _, tierPref := range []string{"tier1_url", ""} {
		for _, item := range all {
			cfLow := strings.ToLower(item.CanonicalFilename)
			if !strings.Contains(cfLow, "mmproj") {
				continue
			}
			if sizeTag != "" && !strings.Contains(cfLow, sizeTag) {
				continue
			}
			if tierPref != "" && item.PreferredSource != tierPref {
				continue
			}
			return item.CanonicalFilename
		}
	}
	return ""
}

func formatColabVLMLabel(fn string) (string, bool, int) {
	return formatColabVLMLabelWithRules(fn, defaultStudioRuntimeConfig().LocalModelRules)
}

func formatColabVLMLabelWithRules(fn string, rules []StudioLocalModelRule) (string, bool, int) {
	low := strings.ToLower(strings.TrimSpace(fn))
	for i, r := range rules {
		if strings.ToLower(strings.TrimSpace(r.Filename)) == low {
			prio := r.Priority
			if prio == 0 && i > 0 {
				prio = i
			}
			lbl := strings.TrimSpace(r.Label)
			if lbl == "" {
				lbl = strings.TrimSuffix(fn, filepath.Ext(fn))
			}
			return lbl, r.Recommended, prio
		}
	}
	base := strings.TrimSuffix(fn, filepath.Ext(fn))
	return base, false, 50
}

// ListColabVLMModels returns runnable GGUF local VLM candidates paired with their mmproj files.
func (c *studioCatalogCache) ListColabVLMModels() []StudioColabVLMOption {
	rtCfg := loadStudioRuntimeConfig(c.dataDir)
	cat := c.Get(false)
	var vlmPool []StudioAssetItem
	if grp, ok := cat.AssetsByFamily["utility_vlm_tagger"]; ok {
		for _, item := range grp.TextEncoders {
			if strings.EqualFold(item.Role, "llm_vlm") {
				vlmPool = append(vlmPool, item)
			}
		}
	}
	if len(vlmPool) == 0 {
		for _, grp := range cat.AssetsByFamily {
			for _, item := range grp.TextEncoders {
				if strings.EqualFold(item.Role, "llm_vlm") {
					vlmPool = append(vlmPool, item)
				}
			}
		}
	}
	type rankedOpt struct {
		rank int
		opt  StudioColabVLMOption
	}
	var ranked []rankedOpt
	for _, item := range vlmPool {
		fn := strings.TrimSpace(item.CanonicalFilename)
		low := strings.ToLower(fn)
		if !strings.HasSuffix(low, ".gguf") || strings.Contains(low, "mmproj") {
			continue
		}
		mm := pairColabVLMMmproj(fn, vlmPool)
		if mm == "" {
			continue
		}
		lbl, rec, prio := formatColabVLMLabelWithRules(fn, rtCfg.LocalModelRules)
		if item.PreferredSource != "tier1_url" {
			prio += 100
		}
		ranked = append(ranked, rankedOpt{
			rank: prio,
			opt: StudioColabVLMOption{
				ID:              item.ID,
				Filename:        fn,
				Label:           lbl,
				MmprojFilename:  mm,
				SizeHuman:       item.SizeHuman,
				PreferredSource: item.PreferredSource,
				Recommended:     rec,
			},
		})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].rank != ranked[j].rank {
			return ranked[i].rank < ranked[j].rank
		}
		return ranked[i].opt.Filename < ranked[j].opt.Filename
	})
	out := make([]StudioColabVLMOption, len(ranked))
	for i := range ranked {
		out[i] = ranked[i].opt
	}
	return out
}

// ListColabEnhanceModels returns selectable local GGUF models for prompt enhancement
// (all runnable VLM models for hot reuse plus dedicated text-only prompt enhancers from runtime config).
func (c *studioCatalogCache) ListColabEnhanceModels() []StudioColabVLMOption {
	rtCfg := loadStudioRuntimeConfig(c.dataDir)
	enhSubs := rtCfg.LocalEnhanceSubstrings
	base := c.ListColabVLMModels()
	seen := make(map[string]struct{}, len(base)+4)
	for _, opt := range base {
		seen[strings.ToLower(opt.Filename)] = struct{}{}
	}

	c.mu.Lock()
	var extras []StudioColabVLMOption
	for _, item := range c.byExactName {
		cf := strings.TrimSpace(item.CanonicalFilename)
		if cf == "" {
			continue
		}
		low := strings.ToLower(cf)
		if !strings.HasSuffix(low, ".gguf") || strings.Contains(low, "mmproj") {
			continue
		}
		matched := false
		for _, sub := range enhSubs {
			subLow := strings.ToLower(strings.TrimSpace(sub))
			if subLow != "" && strings.Contains(low, subLow) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if _, exists := seen[low]; exists {
			continue
		}
		seen[low] = struct{}{}
		lbl, rec, _ := formatColabVLMLabelWithRules(cf, rtCfg.LocalModelRules)
		if lbl == strings.TrimSuffix(cf, filepath.Ext(cf)) {
			if strings.Contains(low, "-pe-t2i") {
				lbl = "Qwen-Image-2.1 专用文生图扩写 PE-T2I Q5"
			} else if strings.Contains(low, "-pe-i2i") {
				lbl = "Qwen-Image-2.1 专用改图扩写 PE-I2I Q5"
			}
		}
		extras = append(extras, StudioColabVLMOption{
			ID:              item.ID,
			Filename:        cf,
			Label:           lbl,
			MmprojFilename:  "",
			SizeHuman:       item.SizeHuman,
			PreferredSource: item.PreferredSource,
			Recommended:     rec,
		})
	}
	c.mu.Unlock()

	if len(extras) == 0 {
		return base
	}
	sort.Slice(extras, func(i, j int) bool {
		ti := strings.Contains(strings.ToLower(extras[i].Filename), "-pe-t2i")
		tj := strings.Contains(strings.ToLower(extras[j].Filename), "-pe-t2i")
		if ti != tj {
			return ti
		}
		return extras[i].Filename < extras[j].Filename
	})

	insertAt := 2
	if len(base) < insertAt {
		insertAt = len(base)
	}
	out := make([]StudioColabVLMOption, 0, len(base)+len(extras))
	out = append(out, base[:insertAt]...)
	out = append(out, extras...)
	out = append(out, base[insertAt:]...)
	return out
}
