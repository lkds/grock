package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStudioHotCopilotStylesLifecycle(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)

	// 1. Auto-seeding writes copilot_styles.json under <dataDir>/studio/.
	stylesPath := studioCopilotStylesPath(tmpDir)
	raw, err := os.ReadFile(stylesPath)
	if err != nil {
		t.Fatalf("expected seeded copilot_styles.json at %s: %v", stylesPath, err)
	}
	var seeded StudioCopilotStylesFile
	if err := json.Unmarshal(raw, &seeded); err != nil || len(seeded.Styles) < 9 {
		t.Fatalf("unexpected seeded styles file: err=%v count=%d", err, len(seeded.Styles))
	}

	// 2. GET /api/studio/copilot/styles lists both enhance & reverse templates.
	code, listResp, listRaw := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/copilot/styles", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/studio/copilot/styles = %d: %s", code, listRaw)
	}
	enhArr := listResp["enhance"].([]any)
	revArr := listResp["reverse"].([]any)
	if len(enhArr) != 6 || len(revArr) != 3 {
		t.Fatalf("expected 6 enhance & 3 reverse styles, got enh=%d rev=%d", len(enhArr), len(revArr))
	}

	// 3. Direct disk edit hot-reloads on the very next request without restart,
	//    and schema upgrade preserves existing user edits while adding missing builtins.
	seeded.Styles = append(seeded.Styles, StudioCopilotStyle{
		ID:              "disk_custom_enh",
		Kind:            copilotKindEnhance,
		Label:           "Disk Custom Enhance",
		SystemPrompt:    "DISK_CUSTOM_SYSTEM_PROMPT",
		MaxTokens:       2048,
		KeepBaseDefault: true,
		Order:           99,
	})
	for i := range seeded.Styles {
		if seeded.Styles[i].Kind == copilotKindEnhance && seeded.Styles[i].ID == "zh_rich" {
			seeded.Styles[i].Label = "用户自定义中文精绘"
			seeded.Styles[i].UserModified = true
		}
	}
	seeded.SchemaVersion = 0 // Simulate older schema version before upgrade check.
	// Remove one builtin to test upgrade re-seeding missing builtins without clobbering edits.
	filtered := seeded.Styles[:0]
	for _, s := range seeded.Styles {
		if s.Kind == copilotKindEnhance && s.ID == "concise" {
			continue
		}
		filtered = append(filtered, s)
	}
	seeded.Styles = filtered
	if err := writeStudioJSONAtomic(stylesPath, seeded); err != nil {
		t.Fatal(err)
	}

	code, list2, _ := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/copilot/styles", nil)
	if code != http.StatusOK {
		t.Fatalf("GET after disk edit = %d", code)
	}
	var sawDiskCustom, sawRestoredConcise, sawPreservedZhRich bool
	for _, rawItem := range list2["enhance"].([]any) {
		m := rawItem.(map[string]any)
		switch m["id"] {
		case "disk_custom_enh":
			sawDiskCustom = true
		case "concise":
			sawRestoredConcise = true
		case "zh_rich":
			if m["label"] == "用户自定义中文精绘" {
				sawPreservedZhRich = true
			}
		}
	}
	if !sawDiskCustom || !sawRestoredConcise || !sawPreservedZhRich {
		t.Fatalf("upgrade/hot-reload check failed: diskCustom=%v restoredConcise=%v preservedZhRich=%v",
			sawDiskCustom, sawRestoredConcise, sawPreservedZhRich)
	}

	// 4. POST creates/updates custom enhance & reverse styles, and Colab runner specs
	//    receive custom SystemPrompt + MaxTokens cleanly end-to-end.
	code, _, rawPostEnh := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/styles", map[string]any{
		"id":           "anime_cel",
		"kind":         "enhance",
		"label":        "赛璐璐动画",
		"desc":         "Anime cel shading",
		"systemPrompt": "ANIME_CEL_SYS_PROMPT",
		"maxTokens":    1792,
	})
	if code != http.StatusOK {
		t.Fatalf("POST custom enhance style = %d: %s", code, rawPostEnh)
	}
	code, _, rawPostRev := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/styles", map[string]any{
		"id":           "arch_brief",
		"kind":         "reverse",
		"label":        "建筑结构反推",
		"systemPrompt": "ARCH_BRIEF_SYS_PROMPT",
		"maxTokens":    896,
	})
	if code != http.StatusOK {
		t.Fatalf("POST custom reverse style = %d: %s", code, rawPostRev)
	}

	// Seed a dummy GGUF VLM asset so Colab runner path resolves without external disk.
	hubDir := filepath.Join(tmpDir, "hub")
	_ = os.MkdirAll(filepath.Join(hubDir, "catalog"), 0o755)
	idxDoc := map[string]any{
		"families": map[string]any{"utility_vlm_tagger": map[string]any{"name": "utility_vlm_tagger"}},
		"models": []map[string]any{
			{
				"id": "vlm_q4", "canonical_filename": "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf",
				"family": "utility_vlm_tagger", "role": "llm_vlm", "preferred_source": "tier1_url",
				"verified_download_url": "https://example.com/model.gguf",
			},
			{
				"id": "vlm_mm", "canonical_filename": "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-mmproj-F16.gguf",
				"family": "utility_vlm_tagger", "role": "llm_vlm", "preferred_source": "tier1_url",
				"verified_download_url": "https://example.com/mmproj.gguf",
			},
		},
	}
	idxBytes, _ := json.Marshal(idxDoc)
	_ = os.WriteFile(filepath.Join(hubDir, "catalog", "index.json"), idxBytes, 0o644)
	srv.studio.catalog = newStudioCatalogCache(hubDir)
	srv.studio.catalog.dataDir = tmpDir

	var enhSpecCaptured, revSpecCaptured map[string]any
	srv.studio.execRunner = func(ctx context.Context, args []string, onLine func(string)) error {
		if len(args) >= 3 && args[1] == "--spec" {
			specRaw, err := os.ReadFile(args[2])
			if err != nil {
				return err
			}
			var spec map[string]any
			_ = json.Unmarshal(specRaw, &spec)
			switch args[0] {
			case "enhance-prompt-colab":
				enhSpecCaptured = spec
				onLine(`{"event":"enhance_result","prompt":"anime prompt output","model":"Qwen3.5-9B.gguf","gpu_type":"L4","session_name":"studio-l4-1"}`)
				onLine(`{"event":"done"}`)
			case "reverse-prompt-colab":
				revSpecCaptured = spec
				onLine(`{"event":"reverse_result","prompt":"arch brief output","model":"Qwen3.5-9B.gguf","gpu_type":"L4","session_name":"studio-l4-1"}`)
				onLine(`{"event":"done"}`)
			}
		}
		return nil
	}

	codeEnh, enhResp, rawEnh := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/enhance-prompt", map[string]any{
		"prompt":    "girl on rooftop",
		"channelId": "colab_gpu",
		"style":     "anime_cel",
		"gpuType":   "L4",
	})
	if codeEnh != http.StatusOK || enhResp["style"] != "anime_cel" {
		t.Fatalf("custom enhance call failed (%d): %s", codeEnh, rawEnh)
	}
	if enhSpecCaptured["system_prompt"] != "ANIME_CEL_SYS_PROMPT" || enhSpecCaptured["max_tokens"] != float64(1792) {
		t.Fatalf("unexpected enhance spec passed to runner: %#v", enhSpecCaptured)
	}

	upImg := filepath.Join(srv.studio.studioSubdir("uploads"), "ref_arch.png")
	_ = os.MkdirAll(filepath.Dir(upImg), 0o755)
	_ = os.WriteFile(upImg, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x08\x00\x00\x00\x08\x08\x02\x00\x00\x00"), 0o644)

	codeRev, revResp, rawRev := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/reverse-prompt", map[string]any{
		"imagePath": upImg,
		"channelId": "colab_gpu",
		"style":     "arch_brief",
		"gpuType":   "L4",
	})
	if codeRev != http.StatusOK || revResp["style"] != "arch_brief" {
		t.Fatalf("custom reverse call failed (%d): %s", codeRev, rawRev)
	}
	if !strings.Contains(revSpecCaptured["instruction"].(string), "ARCH_BRIEF_SYS_PROMPT") || revSpecCaptured["max_tokens"] != float64(896) {
		t.Fatalf("unexpected reverse spec passed to runner: %#v", revSpecCaptured)
	}

	// 5. Builtin delete rejected (400), reset succeeds, custom delete succeeds.
	cDelBuiltin, _, _ := doStudioJSON(t, http.MethodDelete, ts.URL+"/api/studio/copilot/styles/zh_rich?kind=enhance", nil)
	if cDelBuiltin != http.StatusBadRequest {
		t.Fatalf("expected 400 deleting builtin style, got %d", cDelBuiltin)
	}
	cReset, rReset, rawReset := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/copilot/styles/zh_rich/reset?kind=enhance", nil)
	if cReset != http.StatusOK {
		t.Fatalf("reset zh_rich = %d: %s", cReset, rawReset)
	}
	if rReset["style"].(map[string]any)["label"] != "中文精绘" {
		t.Fatalf("expected reset zh_rich label restored, got %#v", rReset["style"])
	}
	cDelCustom, _, rawDelC := doStudioJSON(t, http.MethodDelete, ts.URL+"/api/studio/copilot/styles/anime_cel?kind=enhance", nil)
	if cDelCustom != http.StatusOK {
		t.Fatalf("delete custom style = %d: %s", cDelCustom, rawDelC)
	}
}

func TestStudioHotRuntimeConfigAndRecipes(t *testing.T) {
	srv, ts, tmpDir := newStudioTestEnv(t)

	// 1. Auto-seeded config.json exists and GET /api/studio/config serves it.
	cfgPath := studioRuntimeConfigPath(tmpDir)
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("expected seeded config.json at %s: %v", cfgPath, err)
	}
	cGet, rGet, rawGet := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/config", nil)
	if cGet != http.StatusOK {
		t.Fatalf("GET /api/studio/config = %d: %s", cGet, rawGet)
	}
	cfgMap := rGet["config"].(map[string]any)
	if len(cfgMap["colabGpus"].([]any)) < 5 {
		t.Fatalf("expected >=5 colabGpus in config, got %#v", cfgMap["colabGpus"])
	}

	// 2. PUT /api/studio/config hot-updates GPU profiles (adding a custom GPU marked paid)
	//    and Bailian model choices + local GGUF label rules.
	cfgMap["colabGpus"] = append(cfgMap["colabGpus"].([]any), map[string]any{
		"id":            "B200",
		"label":         "B200",
		"desc":          "Test custom GPU",
		"vramGb":        192,
		"paid":          true,
		"telaSupported": false,
		"enabled":       true,
	})
	bm := cfgMap["bailianModels"].(map[string]any)
	bm["directTextModels"] = []string{"custom-bailian-text-v9"}
	cfgMap["localModelRules"] = []map[string]any{
		{"filename": "custom-local-vlm.gguf", "label": "我的定制本地 VLM", "recommended": true, "priority": 0},
	}

	cPut, _, rawPut := doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/config", cfgMap)
	if cPut != http.StatusOK {
		t.Fatalf("PUT /api/studio/config = %d: %s", cPut, rawPut)
	}

	// Verify dynamic GPU validation & paid-GPU enforcement on custom B200 without restart!
	cPaid, rPaid, rawPaid := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/jobs", map[string]any{
		"recipeId": "colab_krea2_t2i",
		"gpuType":  "B200",
		"params":   map[string]any{"prompt": "test custom gpu"},
	})
	if cPaid != http.StatusConflict || rPaid["requiresConfirm"] != true || rPaid["gpuType"] != "B200" {
		t.Fatalf("expected 409 paid confirmation for dynamic B200 GPU, got %d: %s", cPaid, rawPaid)
	}

	// Verify local GGUF label rules apply live.
	hubDir := filepath.Join(tmpDir, "hub")
	_ = os.MkdirAll(filepath.Join(hubDir, "catalog"), 0o755)
	idxDoc := map[string]any{
		"families": map[string]any{"utility_vlm_tagger": map[string]any{"name": "utility_vlm_tagger"}},
		"models": []map[string]any{
			{"id": "v1", "canonical_filename": "custom-local-vlm.gguf", "family": "utility_vlm_tagger", "role": "llm_vlm", "preferred_source": "tier1_url"},
			{"id": "m1", "canonical_filename": "custom-local-vlm-mmproj-F16.gguf", "family": "utility_vlm_tagger", "role": "llm_vlm", "preferred_source": "tier1_url"},
		},
	}
	idxBytes, _ := json.Marshal(idxDoc)
	_ = os.WriteFile(filepath.Join(hubDir, "catalog", "index.json"), idxBytes, 0o644)
	srv.studio.catalog = newStudioCatalogCache(hubDir)
	srv.studio.catalog.dataDir = tmpDir
	vlmOpts := srv.studio.catalog.ListColabVLMModels()
	if len(vlmOpts) != 1 || vlmOpts[0].Label != "我的定制本地 VLM" || !vlmOpts[0].Recommended {
		t.Fatalf("expected hot-reloaded localModelRules label, got %#v", vlmOpts)
	}

	// Verify Bailian inspector picks up hot-reloaded directTextModels.
	blCfgPath := filepath.Join(tmpDir, "bailian.json")
	_ = os.WriteFile(blCfgPath, []byte(`{"api_key":"sk-test","base_url":"https://dashscope.aliyuncs.com"}`), 0o600)
	srv.studio.bailian = newStudioBailianInspector(blCfgPath, "bl")
	srv.studio.bailian.dataDir = tmpDir
	srv.studio.bailian.skipQuota = true
	blSt := srv.studio.bailian.Inspect(context.Background(), "")
	if len(blSt.Channels) == 0 || !strings.Contains(strings.Join(blSt.Channels[0].TextModels, ","), "custom-bailian-text-v9") {
		t.Fatalf("expected hot-reloaded Bailian directTextModels, got %#v", blSt.Channels)
	}

	// Reset config restores defaults.
	cRstCfg, rRstCfg, rawRstCfg := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/config/reset", nil)
	if cRstCfg != http.StatusOK {
		t.Fatalf("POST /api/studio/config/reset = %d: %s", cRstCfg, rawRstCfg)
	}
	if len(rRstCfg["config"].(map[string]any)["colabGpus"].([]any)) != 5 {
		t.Fatalf("expected reset config to have 5 default GPUs, got %#v", rRstCfg["config"])
	}

	// 3. Builtin recipes carry declarative UI/Copilot metadata & ShowWhen rules.
	bsCode, bsResp, bsRaw := doStudioJSON(t, http.MethodGet, ts.URL+"/api/studio/bootstrap", nil)
	if bsCode != http.StatusOK {
		t.Fatalf("GET /api/studio/bootstrap = %d: %s", bsCode, bsRaw)
	}
	if bsResp["copilotStyles"] == nil || bsResp["runtimeConfig"] == nil {
		t.Fatalf("expected bootstrap to include copilotStyles & runtimeConfig")
	}
	var h3R2V, inpaintRec map[string]any
	for _, rAny := range bsResp["recipes"].([]any) {
		rm := rAny.(map[string]any)
		if rm["id"] == "colab_minimax_h3_r2v" {
			h3R2V = rm
		} else if rm["id"] == "colab_inpaint_outpaint" {
			inpaintRec = rm
		}
	}
	if h3R2V == nil || h3R2V["telaSupported"] != true || h3R2V["copilotEnhanceStyle"] != "h3_ref2va" || h3R2V["copilotContextMode"] != "h3_ref2va" || h3R2V["refTagFormat"] != "<Picture {n}>" {
		t.Fatalf("unexpected declarative metadata on colab_minimax_h3_r2v: %#v", h3R2V)
	}
	var maskPromptInp map[string]any
	for _, iAny := range inpaintRec["inputs"].([]any) {
		im := iAny.(map[string]any)
		if im["key"] == "mask_prompt" {
			maskPromptInp = im
		}
	}
	if maskPromptInp == nil || len(maskPromptInp["showWhen"].([]any)) == 0 {
		t.Fatalf("expected showWhen condition on mask_prompt input, got %#v", maskPromptInp)
	}

	// 4. PUT /api/studio/recipes/{id} marks builtin userModified=true and survives ensureSeededStudioRecipes,
	//    while POST/DELETE presets and POST reset work cleanly.
	k2, err := findStudioRecipe(tmpDir, "colab_krea2_t2i")
	if err != nil {
		t.Fatal(err)
	}
	k2.Subtitle = "用户自定义副标题"
	cUpdRec, rUpdRec, rawUpdRec := doStudioJSON(t, http.MethodPut, ts.URL+"/api/studio/recipes/colab_krea2_t2i", k2)
	if cUpdRec != http.StatusOK {
		t.Fatalf("PUT recipe = %d: %s", cUpdRec, rawUpdRec)
	}
	if rUpdRec["recipe"].(map[string]any)["userModified"] != true {
		t.Fatalf("expected userModified=true on updated builtin, got %#v", rUpdRec["recipe"])
	}
	if err := ensureSeededStudioRecipes(tmpDir); err != nil {
		t.Fatal(err)
	}
	k2After, err := findStudioRecipe(tmpDir, "colab_krea2_t2i")
	if err != nil || k2After.Subtitle != "用户自定义副标题" {
		t.Fatalf("expected userModified builtin edit preserved after ensureSeeded, got %+v err=%v", k2After, err)
	}

	cPreAdd, rPreAdd, rawPreAdd := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/recipes/colab_krea2_t2i/presets", map[string]any{
		"label":  "夜景预设",
		"values": map[string]any{"steps": 6},
	})
	if cPreAdd != http.StatusOK {
		t.Fatalf("POST preset = %d: %s", cPreAdd, rawPreAdd)
	}
	preList := rPreAdd["recipe"].(map[string]any)["presets"].([]any)
	addedID := preList[len(preList)-1].(map[string]any)["id"].(string)

	cPreDel, rPreDel, rawPreDel := doStudioJSON(t, http.MethodDelete, ts.URL+"/api/studio/recipes/colab_krea2_t2i/presets/"+addedID, nil)
	if cPreDel != http.StatusOK {
		t.Fatalf("DELETE preset = %d: %s", cPreDel, rawPreDel)
	}
	if len(rPreDel["recipe"].(map[string]any)["presets"].([]any)) != len(preList)-1 {
		t.Fatalf("expected preset count reduced after delete")
	}

	cRecRst, rRecRst, rawRecRst := doStudioJSON(t, http.MethodPost, ts.URL+"/api/studio/recipes/colab_krea2_t2i/reset", nil)
	if cRecRst != http.StatusOK {
		t.Fatalf("POST reset recipe = %d: %s", cRecRst, rawRecRst)
	}
	if rRecRst["recipe"].(map[string]any)["userModified"] == true || rRecRst["recipe"].(map[string]any)["subtitle"] == "用户自定义副标题" {
		t.Fatalf("expected builtin recipe restored on reset, got %#v", rRecRst["recipe"])
	}
}
