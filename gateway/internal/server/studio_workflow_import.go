package server

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

type studioInspectWorkflowRequest struct {
	WorkflowJSON string `json:"workflowJson"`
	ImagePath    string `json:"imagePath"`
	Name         string `json:"name"`
	Family       string `json:"family"`
}

type studioInspectWorkflowAsset struct {
	Filename        string `json:"filename"`
	Subdir          string `json:"subdir"`
	NodeType        string `json:"nodeType"`
	Found           bool   `json:"found"`
	PreferredSource string `json:"preferredSource,omitempty"`
	Family          string `json:"family,omitempty"`
}

type studioInspectWorkflowResult struct {
	Format          string                       `json:"format"` // "api_json" | "png_prompt" | "ui_json"
	Message         string                       `json:"message,omitempty"`
	NodeCount       int                          `json:"nodeCount"`
	NodeTypes       []string                     `json:"nodeTypes"`
	CustomNodes     []string                     `json:"customNodes"`
	Assets          []studioInspectWorkflowAsset `json:"assets"`
	MissingAssets   []string                     `json:"missingAssets"`
	ExtractedParams map[string]any               `json:"extractedParams"`
	DraftRecipe     *StudioRecipe                `json:"draftRecipe,omitempty"`
}

type workflowAssetFieldRule struct {
	ClassType string
	Field     string
	Subdir    string
}

var studioWorkflowAssetRules = []workflowAssetFieldRule{
	{ClassType: "UNETLoader", Field: "unet_name", Subdir: "diffusion_models"},
	{ClassType: "CheckpointLoaderSimple", Field: "ckpt_name", Subdir: "checkpoints"},
	{ClassType: "CLIPLoader", Field: "clip_name", Subdir: "text_encoders"},
	{ClassType: "DualCLIPLoader", Field: "clip_name1", Subdir: "text_encoders"},
	{ClassType: "DualCLIPLoader", Field: "clip_name2", Subdir: "text_encoders"},
	{ClassType: "VAELoader", Field: "vae_name", Subdir: "vae"},
	{ClassType: "LoraLoaderModelOnly", Field: "lora_name", Subdir: "loras"},
	{ClassType: "LoraLoader", Field: "lora_name", Subdir: "loras"},
	{ClassType: "UpscaleModelLoader", Field: "model_name", Subdir: "upscale_models"},
	{ClassType: "ControlNetLoader", Field: "control_net_name", Subdir: "controlnet"},
	{ClassType: "CLIPVisionLoader", Field: "clip_name", Subdir: "clip_vision"},
	{ClassType: "StyleModelLoader", Field: "style_model_name", Subdir: "style_models"},
	{ClassType: "SAMLoader", Field: "model_name", Subdir: "sams"},
	{ClassType: "UltralyticsDetectorProvider", Field: "model_name", Subdir: "ultralytics"},
	{ClassType: "FaceRestoreModelLoader", Field: "model_name", Subdir: "facerestore_models"},
	{ClassType: "BiRefNetModelLoader", Field: "model_name", Subdir: "birefnet"},
}

var knownCustomNodeRepoPrefixes = []struct {
	Prefix string
	Repo   string
}{
	{Prefix: "Krea2Edit", Repo: "https://github.com/lbouaraba/comfyui-krea2edit.git"},
	{Prefix: "Krea2AnyPaint", Repo: "https://github.com/alexw5702-afk/krea2-anypaint.git"},
	{Prefix: "ConditioningKrea2Rebalance", Repo: "https://github.com/nova452/ComfyUI-ConditioningKrea2Rebalance.git"},
	{Prefix: "SpectrumMOSS", Repo: "https://github.com/Rkkss/ComfyUI-Spectrum-MOSS.git"},
	{Prefix: "UltimateSDUpscale", Repo: "https://github.com/ssitu/ComfyUI_UltimateSDUpscale.git"},
	{Prefix: "InpaintCropImproved", Repo: "https://github.com/lquesada/ComfyUI-Inpaint-CropAndStitch.git"},
	{Prefix: "InpaintStitchImproved", Repo: "https://github.com/lquesada/ComfyUI-Inpaint-CropAndStitch.git"},
	{Prefix: "INPAINT_", Repo: "https://github.com/Acly/comfyui-inpaint-nodes.git"},
	{Prefix: "ImageAndMaskPreview", Repo: "https://github.com/kijai/ComfyUI-KJNodes.git"},
	{Prefix: "LayerUtility:", Repo: "https://github.com/chflame163/ComfyUI_LayerStyle.git"},
	{Prefix: "LayerColor:", Repo: "https://github.com/chflame163/ComfyUI_LayerStyle.git"},
	{Prefix: "WD14Tagger", Repo: "https://github.com/pythongosssss/ComfyUI-WD14-Tagger.git"},
	{Prefix: "ImageSmartSharpen+", Repo: "https://github.com/cubiq/ComfyUI_essentials.git"},
	{Prefix: "MaskBlur+", Repo: "https://github.com/cubiq/ComfyUI_essentials.git"},
}

func normalizeComfyAssetName(raw string) (cleaned, base string) {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	return s, path.Base(s)
}

func extractPNGComfyChunks(imgPath string) (string, string, error) {
	f, err := os.Open(imgPath)
	if err != nil {
		return "", "", err
	}
	defer f.Close()

	var sig [8]byte
	if _, err := io.ReadFull(f, sig[:]); err != nil {
		return "", "", fmt.Errorf("读取 PNG 文件头失败: %w", err)
	}
	if string(sig[:]) != "\x89PNG\r\n\x1a\n" {
		return "", "", &studioBadRequestError{Msg: "仅支持从 PNG 图片中读取 ComfyUI 内嵌工作流元数据"}
	}

	var promptJSON, workflowJSON string
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return "", "", err
		}
		length := binary.BigEndian.Uint32(hdr[:4])
		ctype := string(hdr[4:8])
		if length > 32<<20 {
			return "", "", &studioBadRequestError{Msg: "PNG 元数据块过大"}
		}
		data := make([]byte, length)
		if length > 0 {
			if _, err := io.ReadFull(f, data); err != nil {
				break
			}
		}
		var crc [4]byte
		if _, err := io.ReadFull(f, crc[:]); err != nil {
			break
		}
		switch ctype {
		case "tEXt":
			if idx := bytes.IndexByte(data, 0); idx > 0 {
				kw := string(data[:idx])
				val := string(data[idx+1:])
				if kw == "prompt" {
					promptJSON = val
				} else if kw == "workflow" {
					workflowJSON = val
				}
			}
		case "zTXt":
			if idx := bytes.IndexByte(data, 0); idx > 0 && idx+2 <= len(data) {
				kw := string(data[:idx])
				if data[idx+1] == 0 {
					if val, zerr := inflateZlibString(data[idx+2:]); zerr == nil {
						if kw == "prompt" {
							promptJSON = val
						} else if kw == "workflow" {
							workflowJSON = val
						}
					}
				}
			}
		case "iTXt":
			if kw, val, ok := parseITXtChunk(data); ok {
				if kw == "prompt" {
					promptJSON = val
				} else if kw == "workflow" {
					workflowJSON = val
				}
			}
		case "IEND":
			return promptJSON, workflowJSON, nil
		}
	}
	return promptJSON, workflowJSON, nil
}

func inflateZlibString(compressed []byte) (string, error) {
	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return "", err
	}
	defer zr.Close()
	b, err := io.ReadAll(io.LimitReader(zr, 32<<20))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func parseITXtChunk(data []byte) (string, string, bool) {
	idx0 := bytes.IndexByte(data, 0)
	if idx0 <= 0 || idx0+3 > len(data) {
		return "", "", false
	}
	kw := string(data[:idx0])
	compFlag := data[idx0+1]
	compMethod := data[idx0+2]
	rest := data[idx0+3:]
	// Skip language tag (\0) and translated keyword (\0)
	idx1 := bytes.IndexByte(rest, 0)
	if idx1 < 0 {
		return "", "", false
	}
	rest = rest[idx1+1:]
	idx2 := bytes.IndexByte(rest, 0)
	if idx2 < 0 {
		return "", "", false
	}
	textBytes := rest[idx2+1:]
	if compFlag == 1 && compMethod == 0 {
		val, err := inflateZlibString(textBytes)
		if err != nil {
			return "", "", false
		}
		return kw, val, true
	}
	return kw, string(textBytes), true
}

func sortStudioNodeIDs(ids []string) {
	sort.Slice(ids, func(i, j int) bool {
		ai, erri := strconv.Atoi(ids[i])
		aj, errj := strconv.Atoi(ids[j])
		if erri == nil && errj == nil {
			return ai < aj
		}
		if erri == nil {
			return true
		}
		if errj == nil {
			return false
		}
		return ids[i] < ids[j]
	})
}

func matchCustomNodeRepo(classType string) string {
	for _, rule := range knownCustomNodeRepoPrefixes {
		if strings.HasPrefix(classType, rule.Prefix) || classType == rule.Prefix {
			return rule.Repo
		}
	}
	return ""
}

func rewireGraphNodeRef(graph map[string]map[string]any, oldRef, newRef []any, skipIDs map[string]bool) {
	for nid, node := range graph {
		if skipIDs[nid] {
			continue
		}
		inputs, _ := node["inputs"].(map[string]any)
		for k, v := range inputs {
			arr, ok := v.([]any)
			if ok && len(arr) >= 2 && fmt.Sprint(arr[0]) == fmt.Sprint(oldRef[0]) && fmt.Sprint(arr[1]) == fmt.Sprint(oldRef[1]) {
				inputs[k] = append([]any(nil), newRef...)
			}
		}
	}
}

func (m *studioManager) lookupWorkflowAsset(raw string) (string, StudioAssetItem, bool) {
	cleaned, base := normalizeComfyAssetName(raw)
	if item, ok := m.catalog.FindAsset(cleaned); ok {
		return item.CanonicalFilename, item, true
	}
	if base != "" && base != cleaned {
		if item, ok := m.catalog.FindAsset(base); ok {
			return item.CanonicalFilename, item, true
		}
	}
	return base, StudioAssetItem{}, false
}

func (m *studioManager) InspectComfyWorkflow(ctx context.Context, req studioInspectWorkflowRequest) (studioInspectWorkflowResult, error) {
	rawText := strings.TrimSpace(req.WorkflowJSON)
	format := "api_json"

	if imgPath := strings.TrimSpace(req.ImagePath); imgPath != "" {
		cleanPath, err := m.validateStudioImagePath(imgPath)
		if err != nil {
			return studioInspectWorkflowResult{}, err
		}
		pChunk, wChunk, err := extractPNGComfyChunks(cleanPath)
		if err != nil {
			return studioInspectWorkflowResult{}, err
		}
		if strings.TrimSpace(pChunk) != "" {
			rawText = pChunk
			format = "png_prompt"
		} else if strings.TrimSpace(wChunk) != "" {
			rawText = wChunk
			format = "ui_json"
		} else {
			return studioInspectWorkflowResult{}, &studioBadRequestError{Msg: "未在该 PNG 中检测到 ComfyUI workflow / prompt 元数据"}
		}
	}
	if rawText == "" {
		return studioInspectWorkflowResult{}, &studioBadRequestError{Msg: "请粘贴 ComfyUI Workflow JSON 或选择包含元数据的 PNG 图片"}
	}

	var topRaw any
	if err := json.Unmarshal([]byte(rawText), &topRaw); err != nil {
		return studioInspectWorkflowResult{}, &studioBadRequestError{Msg: "JSON 解析失败: " + err.Error()}
	}
	topMap, ok := topRaw.(map[string]any)
	if !ok {
		return studioInspectWorkflowResult{}, &studioBadRequestError{Msg: "工作流 JSON 根节点必须是对象"}
	}

	// Detect ComfyUI editor UI JSON (has top-level "nodes" array instead of API map).
	if nodesArr, hasNodes := topMap["nodes"].([]any); hasNodes {
		return inspectUIWorkflowSummary(nodesArr, topMap)
	}

	graph := make(map[string]map[string]any, len(topMap))
	nodeIDs := make([]string, 0, len(topMap))
	for nid, rawNode := range topMap {
		nm, ok := rawNode.(map[string]any)
		if !ok {
			continue
		}
		ct, _ := nm["class_type"].(string)
		if strings.TrimSpace(ct) == "" {
			continue
		}
		// Copy shallowly through JSON roundtrip for isolated mutation.
		b, _ := json.Marshal(nm)
		var cp map[string]any
		_ = json.Unmarshal(b, &cp)
		graph[nid] = cp
		nodeIDs = append(nodeIDs, nid)
	}
	if len(graph) == 0 {
		return studioInspectWorkflowResult{}, &studioBadRequestError{Msg: "未识别到有效的 ComfyUI API 工作流节点"}
	}
	sortStudioNodeIDs(nodeIDs)

	nodeTypeSet := make(map[string]bool)
	customRepoSet := make(map[string]bool)
	assetSeen := make(map[string]bool)
	var assets []studioInspectWorkflowAsset
	var missingAssets []string
	extractedParams := make(map[string]any)

	// Identify negative conditioning targets connected to KSampler/CFGGuider.
	negNodeIDs := make(map[string]bool)
	for _, nid := range nodeIDs {
		node := graph[nid]
		ct, _ := node["class_type"].(string)
		inputs, _ := node["inputs"].(map[string]any)
		if ct == "KSampler" || ct == "KSamplerAdvanced" || ct == "CFGGuider" {
			if negRef, ok := inputs["negative"].([]any); ok && len(negRef) >= 1 {
				negNodeIDs[fmt.Sprint(negRef[0])] = true
			}
		}
	}

	var inferredFamily = strings.TrimSpace(req.Family)
	var defaultDiffusionModel string
	var unetNodeID string
	var clipNodeID string
	var unetOutIdx = 0
	var clipOutIdx = 0
	var hasLoadImage bool
	var hasDualWeightLoRA bool
	var loadImageCount int
	var extractedLoras []map[string]any
	loraSkipIDs := make(map[string]bool)

	for _, nid := range nodeIDs {
		node := graph[nid]
		ct, _ := node["class_type"].(string)
		nodeTypeSet[ct] = true
		if repo := matchCustomNodeRepo(ct); repo != "" {
			customRepoSet[repo] = true
		}
		inputs, _ := node["inputs"].(map[string]any)
		if inputs == nil {
			inputs = map[string]any{}
			node["inputs"] = inputs
		}

		// Record and verify model/LoRA assets.
		for _, rule := range studioWorkflowAssetRules {
			if ct != rule.ClassType {
				continue
			}
			valStr, _ := inputs[rule.Field].(string)
			valStr = strings.TrimSpace(valStr)
			if valStr == "" || strings.Contains(valStr, "{{") {
				continue
			}
			canon, foundItem, found := m.lookupWorkflowAsset(valStr)
			key := rule.Subdir + ":" + canon
			if !assetSeen[key] {
				assetSeen[key] = true
				assets = append(assets, studioInspectWorkflowAsset{
					Filename:        canon,
					Subdir:          rule.Subdir,
					NodeType:        ct,
					Found:           found,
					PreferredSource: foundItem.PreferredSource,
					Family:          foundItem.Family,
				})
				if !found {
					missingAssets = append(missingAssets, canon)
				}
			}
			if found && canon != "" {
				inputs[rule.Field] = canon
			}
			if (ct == "UNETLoader" || ct == "CheckpointLoaderSimple") && defaultDiffusionModel == "" {
				defaultDiffusionModel = canon
				unetNodeID = nid
				inputs[rule.Field] = "{{diffusion_model}}"
				extractedParams["diffusion_model"] = canon
				if inferredFamily == "" && foundItem.Family != "" {
					inferredFamily = foundItem.Family
				}
				if ct == "CheckpointLoaderSimple" {
					clipNodeID = nid
					clipOutIdx = 1
				}
			}
			if (ct == "CLIPLoader" || ct == "DualCLIPLoader") && clipNodeID == "" {
				clipNodeID = nid
				clipOutIdx = 0
				if ct == "CLIPLoader" {
					inputs[rule.Field] = "{{text_encoder}}"
					extractedParams["text_encoder"] = canon
				}
			}
		}

		switch ct {
		case "LoraLoaderModelOnly", "LoraLoader":
			lname, _ := inputs["lora_name"].(string)
			canon, _, found := m.lookupWorkflowAsset(lname)
			if found && canon != "" {
				lname = canon
			}
			sm := 1.0
			if f, ok := toFloat64(inputs["strength_model"]); ok {
				sm = f
			}
			entry := map[string]any{"name": lname, "strength": sm}
			if ct == "LoraLoader" {
				hasDualWeightLoRA = true
				sc := sm
				if f, ok := toFloat64(inputs["strength_clip"]); ok {
					sc = f
				}
				entry["strength_clip"] = sc
			}
			extractedLoras = append(extractedLoras, entry)
			loraSkipIDs[nid] = true
			// Splice static LoRA node out and attach lora_chain macro instead.
			if mRef, ok := inputs["model"].([]any); ok && len(mRef) >= 2 {
				rewireGraphNodeRef(graph, []any{nid, 0}, mRef, loraSkipIDs)
			}
			if ct == "LoraLoader" {
				if cRef, ok := inputs["clip"].([]any); ok && len(cRef) >= 2 {
					rewireGraphNodeRef(graph, []any{nid, 1}, cRef, loraSkipIDs)
				}
			}
		case "CLIPTextEncode", "TextEncodeMOSSImageEdit", "Krea2EditGroundedEncode":
			txt, ok := inputs["text"].(string)
			if !ok {
				txt, ok = inputs["prompt"].(string)
			}
			if !ok {
				break
			}
			fieldName := "text"
			if _, exists := inputs["prompt"]; exists {
				fieldName = "prompt"
			}
			if negNodeIDs[nid] {
				if _, already := extractedParams["negative_prompt"]; !already {
					extractedParams["negative_prompt"] = txt
					inputs[fieldName] = "{{negative_prompt}}"
				}
			} else if _, already := extractedParams["prompt"]; !already {
				extractedParams["prompt"] = txt
				inputs[fieldName] = "{{prompt}}"
			}
		case "TextEncodeQwenImage21":
			if txt, ok := inputs["prompt"].(string); ok {
				if _, already := extractedParams["prompt"]; !already {
					extractedParams["prompt"] = txt
					inputs["prompt"] = "{{prompt}}"
				}
			}
			if ntxt, ok := inputs["negative_prompt"].(string); ok {
				if _, already := extractedParams["negative_prompt"]; !already {
					extractedParams["negative_prompt"] = ntxt
					inputs["negative_prompt"] = "{{negative_prompt}}"
				}
			}
		case "MiniMaxH3ImageConditioning":
			if txt, ok := inputs["prompt"].(string); ok {
				if _, already := extractedParams["prompt"]; !already {
					extractedParams["prompt"] = txt
					inputs["prompt"] = "{{prompt}}"
				}
			}
			if w, ok := toFloat64(inputs["width"]); ok && w > 0 {
				extractedParams["custom_width"] = int(w)
				inputs["width"] = "{{width}}"
			}
			if h, ok := toFloat64(inputs["height"]); ok && h > 0 {
				extractedParams["custom_height"] = int(h)
				inputs["height"] = "{{height}}"
			}
		case "EmptyLatentImage", "EmptySD3LatentImage", "EmptyFlux2LatentImage":
			if w, ok := toFloat64(inputs["width"]); ok && w > 0 {
				if _, already := extractedParams["custom_width"]; !already {
					extractedParams["custom_width"] = int(w)
					inputs["width"] = "{{width}}"
				}
			}
			if h, ok := toFloat64(inputs["height"]); ok && h > 0 {
				if _, already := extractedParams["custom_height"]; !already {
					extractedParams["custom_height"] = int(h)
					inputs["height"] = "{{height}}"
				}
			}
		case "LoadImage":
			if _, ok := inputs["image"].(string); ok {
				hasLoadImage = true
				loadImageCount++
				if loadImageCount == 1 {
					inputs["image"] = "{{image_1}}"
				} else {
					inputs["image"] = fmt.Sprintf("{{image_%d}}", loadImageCount)
				}
			}
		case "KSampler", "KSamplerAdvanced":
			if f, ok := toFloat64(inputs["seed"]); ok {
				if _, already := extractedParams["seed"]; !already {
					extractedParams["seed"] = int64(f)
					inputs["seed"] = "{{seed}}"
				}
			}
			if f, ok := toFloat64(inputs["noise_seed"]); ok {
				if _, already := extractedParams["seed"]; !already {
					extractedParams["seed"] = int64(f)
					inputs["noise_seed"] = "{{seed}}"
				}
			}
			if f, ok := toFloat64(inputs["steps"]); ok {
				if _, already := extractedParams["steps"]; !already {
					extractedParams["steps"] = int(f)
					inputs["steps"] = "{{steps}}"
				}
			}
			if f, ok := toFloat64(inputs["cfg"]); ok {
				if _, already := extractedParams["cfg"]; !already {
					extractedParams["cfg"] = f
					inputs["cfg"] = "{{cfg}}"
				}
			}
			if f, ok := toFloat64(inputs["denoise"]); ok {
				if _, already := extractedParams["denoise"]; !already {
					extractedParams["denoise"] = f
				}
			}
		case "RandomNoise":
			if f, ok := toFloat64(inputs["noise_seed"]); ok {
				if _, already := extractedParams["seed"]; !already {
					extractedParams["seed"] = int64(f)
					inputs["noise_seed"] = "{{seed}}"
				}
			}
		case "SaveImage":
			inputs["filename_prefix"] = "{{prefix}}"
		}
	}

	// Remove static LoRA nodes safely after splicing.
	for lid := range loraSkipIDs {
		delete(graph, lid)
	}
	if len(extractedLoras) > 0 {
		extractedParams["loras"] = extractedLoras
	}

	// Single LoadImage uses {{source_image}} when not multi-ref edit, or keep image_list {{image_1}}..
	if loadImageCount == 1 {
		for _, nid := range nodeIDs {
			if node, ok := graph[nid]; ok {
				if ct, _ := node["class_type"].(string); ct == "LoadImage" {
					if inps, ok := node["inputs"].(map[string]any); ok {
						inps["image"] = "{{image_1}}"
					}
				}
			}
		}
	}

	nodeTypes := make([]string, 0, len(nodeTypeSet))
	for ct := range nodeTypeSet {
		nodeTypes = append(nodeTypes, ct)
	}
	sort.Strings(nodeTypes)
	customNodes := make([]string, 0, len(customRepoSet))
	for u := range customRepoSet {
		customNodes = append(customNodes, u)
	}
	sort.Strings(customNodes)

	if assets == nil {
		assets = []studioInspectWorkflowAsset{}
	}
	if missingAssets == nil {
		missingAssets = []string{}
	}

	if _, ok := extractedParams["prompt"]; !ok {
		extractedParams["prompt"] = ""
	}
	recipeName := strings.TrimSpace(req.Name)
	if recipeName == "" {
		if inferredFamily != "" {
			recipeName = fmt.Sprintf("导入流 · %s", inferredFamily)
		} else {
			recipeName = "导入 ComfyUI 工作流"
		}
	}
	category := "generate"
	if hasLoadImage {
		category = "edit"
	}
	if nodeTypeSet["WeVisOneDetect"] || nodeTypeSet["UpscaleModelLoader"] || nodeTypeSet["SeedVR2Preprocess"] {
		if category == "generate" {
			category = "tools"
		}
	}

	defaults := map[string]string{}
	if defaultDiffusionModel != "" {
		defaults["diffusion_model"] = defaultDiffusionModel
	}
	if te, ok := extractedParams["text_encoder"].(string); ok && te != "" {
		defaults["text_encoder"] = te
	}

	inputsList := make([]StudioRecipeInput, 0, 8)
	if hasLoadImage {
		inputsList = append(inputsList, StudioRecipeInput{
			Key: "images", Type: "image_list", Label: "输入参考图", Required: true, Min: ptrF64(float64(loadImageCount)), Max: ptrF64(float64(loadImageCount)), Default: []any{},
		})
	}
	inputsList = append(inputsList, StudioRecipeInput{
		Key: "prompt", Type: "textarea", Label: "画面描述 / 指令", Required: false, Default: extractedParams["prompt"],
	})
	if defaultDiffusionModel != "" {
		inputsList = append(inputsList, StudioRecipeInput{
			Key: "diffusion_model", Type: "asset_picker", Label: "底模", Role: "diffusion_model", Default: defaultDiffusionModel,
		})
	}
	if unetNodeID != "" {
		loraDef := any([]any{})
		if len(extractedLoras) > 0 {
			loraDef = extractedLoras
		}
		inputsList = append(inputsList, StudioRecipeInput{
			Key: "loras", Type: "lora_stack", Label: "LoRA 叠加", DualWeight: hasDualWeightLoRA, Max: ptrF64(4), Default: loraDef,
		})
	}
	ratioOpts := colabRatioOptions()
	defaultRatio := "3:4"
	if cw, okW := extractedParams["custom_width"].(int); okW {
		if ch, okH := extractedParams["custom_height"].(int); okH {
			defaultRatio = "custom"
			inputsList = append(inputsList,
				StudioRecipeInput{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: defaultRatio, Options: ratioOpts},
				StudioRecipeInput{Key: "custom_width", Type: "number", Label: "自定义宽度 (32倍数)", Default: cw, Min: ptrF64(512), Max: ptrF64(2048), Step: ptrF64(32), Advanced: true},
				StudioRecipeInput{Key: "custom_height", Type: "number", Label: "自定义高度 (32倍数)", Default: ch, Min: ptrF64(512), Max: ptrF64(2048), Step: ptrF64(32), Advanced: true},
			)
		}
	} else {
		inputsList = append(inputsList, StudioRecipeInput{Key: "ratio", Type: "ratio_chips", Label: "画幅", Default: defaultRatio, Options: ratioOpts})
		inputsList = append(inputsList, colabCustomDimInputs()...)
	}
	inputsList = append(inputsList, StudioRecipeInput{Key: "batch", Type: "stepper", Label: "张数", Default: 1, Min: ptrF64(1), Max: ptrF64(4), Step: ptrF64(1)})
	if stepsVal, ok := extractedParams["steps"]; ok {
		inputsList = append(inputsList, StudioRecipeInput{Key: "steps", Type: "number", Label: "步数", Default: stepsVal, Min: ptrF64(1), Max: ptrF64(50), Step: ptrF64(1), Advanced: true})
	}
	if cfgVal, ok := extractedParams["cfg"]; ok {
		inputsList = append(inputsList, StudioRecipeInput{Key: "cfg", Type: "number", Label: "CFG", Default: cfgVal, Min: ptrF64(1.0), Max: ptrF64(12.0), Step: ptrF64(0.5), Advanced: true})
	}
	if negVal, ok := extractedParams["negative_prompt"]; ok {
		inputsList = append(inputsList, StudioRecipeInput{Key: "negative_prompt", Type: "textarea", Label: "负向提示词", Default: negVal, Advanced: true})
	}
	inputsList = append(inputsList, StudioRecipeInput{Key: "seed", Type: "seed", Label: "随机种子", Default: -1, Advanced: true})

	macros := map[string]any{}
	if unetNodeID != "" {
		lc := map[string]any{
			"param":         "loras",
			"base_ref":      []any{unetNodeID, unetOutIdx},
			"node_id_start": 900,
		}
		if hasDualWeightLoRA && clipNodeID != "" {
			lc["mode"] = "model_and_clip"
			lc["clip_ref"] = []any{clipNodeID, clipOutIdx}
		}
		macros["lora_chain"] = lc
	}

	draft := &StudioRecipe{
		ID:          fmt.Sprintf("wf_%d", time.Now().UnixMilli()),
		Name:        recipeName,
		Subtitle:    fmt.Sprintf("从 ComfyUI 工作流导入 · %d 节点", len(graph)),
		Engine:      engineColabComfy,
		MediaType:   "image",
		Category:    category,
		Family:      inferredFamily,
		MinVRAMGB:   24,
		Tags:        []string{"导入工作流"},
		Builtin:     false,
		Order:       500,
		CustomNodes: customNodes,
		Defaults:    defaults,
		Inputs:      inputsList,
		Comfy: mustRawJSON(map[string]any{
			"graph":  graph,
			"macros": macros,
		}),
	}

	return studioInspectWorkflowResult{
		Format:          format,
		Message:         fmt.Sprintf("已解析 %d 个 API 节点，检测到 %d 个模型依赖", len(graph), len(assets)),
		NodeCount:       len(graph),
		NodeTypes:       nodeTypes,
		CustomNodes:     customNodes,
		Assets:          assets,
		MissingAssets:   missingAssets,
		ExtractedParams: extractedParams,
		DraftRecipe:     draft,
	}, nil
}

func inspectUIWorkflowSummary(nodesArr []any, _ map[string]any) (studioInspectWorkflowResult, error) {
	nodeTypeSet := make(map[string]bool)
	customRepoSet := make(map[string]bool)
	for _, item := range nodesArr {
		nm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		ct, _ := nm["type"].(string)
		if strings.TrimSpace(ct) != "" {
			nodeTypeSet[ct] = true
			if repo := matchCustomNodeRepo(ct); repo != "" {
				customRepoSet[repo] = true
			}
		}
	}
	nodeTypes := make([]string, 0, len(nodeTypeSet))
	for ct := range nodeTypeSet {
		nodeTypes = append(nodeTypes, ct)
	}
	sort.Strings(nodeTypes)
	customNodes := make([]string, 0, len(customRepoSet))
	for u := range customRepoSet {
		customNodes = append(customNodes, u)
	}
	sort.Strings(customNodes)

	return studioInspectWorkflowResult{
		Format:          "ui_json",
		Message:         "检测到 ComfyUI 编辑器界面 JSON（不含直接可执行的 API 拓扑）。请在 ComfyUI 菜单选择「导出 (API 格式)」，或直接上传一张由该工作流生成的 PNG 原图，系统会自动读取内嵌 API 图。",
		NodeCount:       len(nodesArr),
		NodeTypes:       nodeTypes,
		CustomNodes:     customNodes,
		Assets:          []studioInspectWorkflowAsset{},
		MissingAssets:   []string{},
		ExtractedParams: map[string]any{},
		DraftRecipe:     nil,
	}, nil
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}
