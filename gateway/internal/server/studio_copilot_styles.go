package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	currentCopilotStylesSchemaVersion = 1

	copilotKindEnhance = "enhance"
	copilotKindReverse = "reverse"
)

var validCopilotStyleIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`)

// StudioCopilotStyle defines a hot-reloadable prompt enhancement or reverse-engineering template.
type StudioCopilotStyle struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"` // "enhance" | "reverse"
	Label           string   `json:"label"`
	Desc            string   `json:"desc,omitempty"`
	SystemPrompt    string   `json:"systemPrompt"`
	MatchRecipeIDs  []string `json:"matchRecipeIds,omitempty"`
	MatchFamilies   []string `json:"matchFamilies,omitempty"`
	KeepBaseDefault bool     `json:"keepBaseDefault,omitempty"`
	MaxTokens       int      `json:"maxTokens,omitempty"`
	Order           int      `json:"order,omitempty"`
	Builtin         bool     `json:"builtin,omitempty"`
	UserModified    bool     `json:"userModified,omitempty"`
}

// StudioCopilotStylesFile persists builtin and custom prompt templates cleanly on disk.
type StudioCopilotStylesFile struct {
	SchemaVersion int                  `json:"schemaVersion"`
	Styles        []StudioCopilotStyle `json:"styles"`
}

func studioCopilotStylesPath(dataDir string) string {
	base := strings.TrimSpace(dataDir)
	if base == "" {
		base = filepath.Join(os.TempDir(), "grock-studio")
	}
	return filepath.Join(base, "studio", "copilot_styles.json")
}

func builtinStudioCopilotStyles() []StudioCopilotStyle {
	return []StudioCopilotStyle{
		// Reverse styles
		{
			ID:           "zh_natural",
			Kind:         copilotKindReverse,
			Label:        "中文自然语言",
			Desc:         "适配千问 2.1 / MOSS / ZIT / Krea2 / 百炼",
			SystemPrompt: "你是资深 AI 绘画与摄影提示词反推专家。请仔细分析这张图片的全部视觉要素，反推出一段可直接用于千问 2.1 / MOSS / ZIT / Krea2 / 百炼等模型的详尽中文自然语言生图提示词。需涵盖：主体外貌特征、神态动作与构图视角；服装材质纹理与配饰细节；环境场景、空间层次与背景元素；光线方向、明暗对比、色彩氛围与镜头景深质感。只输出最终提示词正文，不要任何标题、分点序号、解释或引号。",
			Order:        10,
			Builtin:      true,
		},
		{
			ID:           "en_natural",
			Kind:         copilotKindReverse,
			Label:        "英文自然语言",
			Desc:         "适配英文写实 / Flux / ZIT",
			SystemPrompt: "You are an expert AI image prompt engineer. Analyze this image thoroughly and reverse-engineer a high-precision English natural-language image generation prompt (suitable for Flux, Z-Image, Krea2, etc.). Describe: subject appearance, age, expression and pose; clothing fabrics, folds and accessories; foreground/background environment; camera angle, framing, focal length and depth of field; lighting direction, color temperature and shadow quality; photographic or artistic medium texture. Output ONLY the final prompt text with no titles, explanations, markdown code blocks or quotes.",
			Order:        20,
			Builtin:      true,
		},
		{
			ID:           "en_tags",
			Kind:         copilotKindReverse,
			Label:        "英文 Tag",
			Desc:         "逗号分隔短标签（动漫 / SDXL）",
			SystemPrompt: "You are an expert Danbooru/SDXL image tagger. Analyze this image and output concise comma-separated English prompt tags ordered by importance: subject count and appearance, pose and expression, clothing and accessories, setting/background, lighting and color palette, camera shot/angle, medium/style quality. Output ONLY the comma-separated English tags with no explanations, numbering, markdown or quotes.",
			Order:        30,
			Builtin:      true,
		},
		// Enhance styles
		{
			ID:           "zh_rich",
			Kind:         copilotKindEnhance,
			Label:        "中文精绘",
			Desc:         "扩写为光影与质感详尽的中文生图提示词（千问 / MOSS / 百炼）",
			SystemPrompt: "你是资深 AI 生图提示词专家。请将用户的简短描述润色扩写为画面细节丰富、光影质感明确、镜头语言自然、可直接用于千问 2.1 / MOSS / ZIT / Krea2 / 百炼等模型的中文高质量提示词。只输出最终提示词正文，不要任何解释、标题或引号。",
			Order:        10,
			Builtin:      true,
		},
		{
			ID:           "en_natural",
			Kind:         copilotKindEnhance,
			Label:        "英文自然语言",
			Desc:         "翻译并润色为高质量英文自然语言提示词（Flux / ZIT / Krea2）",
			SystemPrompt: "You are an expert AI image prompt engineer. Rewrite, translate (if needed), and enrich the user's description into a vivid, coherent, high-precision English natural-language image generation prompt (suitable for Flux, Z-Image, Krea2, MOSS, etc.), specifying subject details, expression/pose, wardrobe textures, environment depth, lighting direction, color palette, and lens aesthetics. Output ONLY the final prompt text with no titles, markdown, explanations or quotes.",
			Order:        20,
			Builtin:      true,
		},
		{
			ID:           "detail_light",
			Kind:         copilotKindEnhance,
			Label:        "光影质感强化",
			Desc:         "保留原意与原语言，重点补充光影、材质与镜头细节",
			SystemPrompt: "你是资深 AI 绘画提示词与摄影灯光师。请严格保留用户原本的画面主体与语言风格，重点补充环境光影方向、冷暖对比、材质肌理细节、构图视角与景深空气感，使画面更有高级摄影/绘画质感。只输出最终提示词正文，不要任何解释、标题或引号。",
			Order:        30,
			Builtin:      true,
		},
		{
			ID:           "concise",
			Kind:         copilotKindEnhance,
			Label:        "精炼去冗余",
			Desc:         "去除废话与冲突词，提炼清晰高效的提示词",
			SystemPrompt: "你是 AI 生图提示词精炼专家。请在保留核心主体、动作与氛围的前提下，去除冗余修饰、重复词和相互冲突的形容词，重组为结构清晰、权重紧凑的高效生图提示词。只输出最终提示词正文，不要任何解释、标题或引号。",
			Order:        40,
			Builtin:      true,
		},
		{
			ID:              "h3_video",
			Kind:            copilotKindEnhance,
			Label:           "H3 音视频导演",
			Desc:            "MiniMax H3 官方三段式协议（T2VA / I2VA / FL2VA / L2VA：画面时间线 + 环境音 + 配乐）",
			SystemPrompt:    "You are an expert MiniMax H3 video prompt director for T2VA, I2VA, FL2VA, and L2VA modes. Write the rewritten prompt in natural English; preserve the original language verbatim ONLY for spoken dialogue/lyrics inside <d>[Language] ...</d> and visible on-screen text. Output ONLY the final ready-to-paste prompt with NO markdown fences, headings, quotes, or commentary.\n\nPart 1 (Alignment instruction line + one blank line, included ONLY when context/recipe hint indicates I2VA, FL2VA, or L2VA; omit completely for pure T2VA):\n- I2VA: For the target video, at 0.00 seconds into the target video, <Picture 1> (from [Shot 1]) is fully referenced.\n- FL2VA: How the reference pictures align with the target video — Picture 1 (from Shot 1) aligns with the 0.00-second mark of the target video; Picture 2 (from Shot N) aligns with the S.SS-second mark of the target video.\n- L2VA: How the reference pictures align with the target video — <Picture 1> (from [Shot N]) aligns with the S.SS-second mark of the target video.\n(Use the actual final shot index N and two-decimal duration S.SS from context, defaulting to 5.00 if unspecified.)\n\nPart 2 (Exact 3 core fields in this exact order, separated by blank lines):\nintegrated_multimodal_description: [Shot 1] ... (Begin [Shot 1] with visual style + initial composition and no timestamp; for later cuts use strictly increasing timestamps within duration like '[Shot 2] At 00:02.500, the camera cuts to...'; weave natural English camera motion such as Push In, Pull Out, Pan Left/Right, Tracking Shot, or Static Shot with amplitude/speed when meaningful; identify speakers consistently as (S1), (S2) with <d>[Language] verbatim text</d> and synchronized diegetic sound.)\n\noverall_soundscape: ... (Summarize ambient sound, physical action Foley, and non-verbal human sounds; respect mute/silent if audio mode is none.)\n\nnon_diegetic_music: ... (Describe background score audible only to the audience, or explicitly state no background music if silent/none.)",
			MatchRecipeIDs:  []string{"colab_minimax_h3_video"},
			KeepBaseDefault: true,
			MaxTokens:       1536,
			Order:           50,
			Builtin:         true,
		},
		{
			ID:              "h3_ref2va",
			Kind:            copilotKindEnhance,
			Label:           "H3 多参考 (Ref2VA)",
			Desc:            "MiniMax H3 官方六段式参考协议（<Picture N>/<Subject N> 角色与场景保留度分析）",
			SystemPrompt:    "You are an expert MiniMax H3 full-reference (Ref2VA) video prompt director. Write all 6 sections in natural English; preserve the original language verbatim ONLY for spoken dialogue/lyrics inside <d>[Language] ...</d> and visible on-screen text. Output ONLY the final prompt text with NO markdown fences, explanations, or quotes.\n\nUse these exact 6 sections in this exact order, separated by blank lines:\nsubject_definitions:\nOne line per tracked reference using consistent labels (<Subject N>, <Picture N>, <Video N>, <Audio N>) matching the user's reference inputs; keep label meanings consistent across all sections.\n\nsummary:\nOne short paragraph starting with a bracketed task-type prefix ([reference generation], [keyframe completion], [video editing], [video continuation], [audio reuse], [audio reference], combined with ' + ' as needed).\n\nretention_analysis:\nOne line per label noting where it appears (e.g., [Shot 1]) and its fixed relationship marker (fully_preserved, partially_preserved, attribute_transfer, weak_reference; or copied / referenced for audio).\n\ndetailed_description:\nChronological [Shot 1] ... (no timestamp on Shot 1), [Shot 2] At 00:XX.XXX, ... detailing composition, subject appearance/position, environment/lighting, actions, natural English camera motion, synchronized sound, speaker IDs (S1)/(S2) + <d>[Language] verbatim text</d>, and the exact moments referenced content takes effect.\n\noverall_soundscape:\nSummarize ambient sound, physical action sounds, and non-verbal human sounds.\n\nnon_diegetic_music:\nDescribe background music audible only to the audience (or explicitly state none).",
			MatchRecipeIDs:  []string{"colab_minimax_h3_r2v"},
			KeepBaseDefault: true,
			MaxTokens:       1536,
			Order:           60,
			Builtin:         true,
		},
	}
}

func copilotStyleCompositeKey(kind, id string) string {
	return strings.ToLower(strings.TrimSpace(kind)) + ":" + strings.ToLower(strings.TrimSpace(id))
}

func writeStudioJSONAtomic(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-studio-*.json")
	if err != nil {
		return os.WriteFile(path, append(raw, '\n'), 0o644)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

func ensureSeededCopilotStyles(dataDir string) error {
	if strings.TrimSpace(dataDir) == "" {
		return nil
	}
	path := studioCopilotStylesPath(dataDir)
	builtins := builtinStudioCopilotStyles()

	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		doc := StudioCopilotStylesFile{
			SchemaVersion: currentCopilotStylesSchemaVersion,
			Styles:        builtins,
		}
		return writeStudioJSONAtomic(path, doc)
	}

	var doc StudioCopilotStylesFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if doc.SchemaVersion >= currentCopilotStylesSchemaVersion {
		return nil
	}

	existing := make(map[string]bool, len(doc.Styles))
	for _, s := range doc.Styles {
		existing[copilotStyleCompositeKey(s.Kind, s.ID)] = true
	}
	for _, b := range builtins {
		key := copilotStyleCompositeKey(b.Kind, b.ID)
		if !existing[key] {
			doc.Styles = append(doc.Styles, b)
		}
	}
	doc.SchemaVersion = currentCopilotStylesSchemaVersion
	return writeStudioJSONAtomic(path, doc)
}

func sortCopilotStyles(styles []StudioCopilotStyle) {
	sort.SliceStable(styles, func(i, j int) bool {
		if styles[i].Kind != styles[j].Kind {
			return styles[i].Kind < styles[j].Kind
		}
		oi, oj := styles[i].Order, styles[j].Order
		if oi == 0 {
			oi = 500
		}
		if oj == 0 {
			oj = 500
		}
		if oi != oj {
			return oi < oj
		}
		return styles[i].ID < styles[j].ID
	})
}

func loadStudioCopilotStyles(dataDir string) []StudioCopilotStyle {
	if strings.TrimSpace(dataDir) == "" {
		out := builtinStudioCopilotStyles()
		sortCopilotStyles(out)
		return out
	}
	path := studioCopilotStylesPath(dataDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		if err := ensureSeededCopilotStyles(dataDir); err == nil {
			raw, err = os.ReadFile(path)
		}
	}
	if err != nil {
		out := builtinStudioCopilotStyles()
		sortCopilotStyles(out)
		return out
	}

	var doc StudioCopilotStylesFile
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Styles) == 0 {
		out := builtinStudioCopilotStyles()
		sortCopilotStyles(out)
		return out
	}
	if doc.SchemaVersion < currentCopilotStylesSchemaVersion {
		_ = ensureSeededCopilotStyles(dataDir)
		if refreshed, rerr := os.ReadFile(path); rerr == nil {
			var doc2 StudioCopilotStylesFile
			if json.Unmarshal(refreshed, &doc2) == nil && len(doc2.Styles) > 0 {
				doc = doc2
			}
		}
	}
	out := make([]StudioCopilotStyle, 0, len(doc.Styles))
	for _, s := range doc.Styles {
		s.ID = strings.ToLower(strings.TrimSpace(s.ID))
		s.Kind = strings.ToLower(strings.TrimSpace(s.Kind))
		if s.ID == "" || (s.Kind != copilotKindEnhance && s.Kind != copilotKindReverse) {
			continue
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		out = builtinStudioCopilotStyles()
	}
	sortCopilotStyles(out)
	return out
}

func splitCopilotStyles(styles []StudioCopilotStyle) (enhance, reverse []StudioCopilotStyle) {
	enhance = make([]StudioCopilotStyle, 0, len(styles))
	reverse = make([]StudioCopilotStyle, 0, len(styles))
	for _, s := range styles {
		switch s.Kind {
		case copilotKindEnhance:
			enhance = append(enhance, s)
		case copilotKindReverse:
			reverse = append(reverse, s)
		}
	}
	return enhance, reverse
}

func resolveCopilotStyle(dataDir, kind, rawID string) StudioCopilotStyle {
	wantKind := strings.ToLower(strings.TrimSpace(kind))
	if wantKind != copilotKindReverse {
		wantKind = copilotKindEnhance
	}
	styles := loadStudioCopilotStyles(dataDir)
	filtered := make([]StudioCopilotStyle, 0, len(styles))
	for _, s := range styles {
		if s.Kind == wantKind {
			filtered = append(filtered, s)
		}
	}
	target := strings.ToLower(strings.TrimSpace(rawID))
	if target != "" {
		for _, s := range filtered {
			if s.ID == target {
				return s
			}
		}
	}
	defID := "zh_rich"
	if wantKind == copilotKindReverse {
		defID = "zh_natural"
	}
	for _, s := range filtered {
		if s.ID == defID {
			return s
		}
	}
	if len(filtered) > 0 {
		return filtered[0]
	}
	// Ultimate fallback if a malformed disk file somehow removed all entries of wantKind.
	for _, b := range builtinStudioCopilotStyles() {
		if b.Kind == wantKind && b.ID == defID {
			return b
		}
	}
	return builtinStudioCopilotStyles()[0]
}

func cleanStringList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		t := strings.TrimSpace(raw)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

func clampCopilotMaxTokens(v int) int {
	if v <= 0 {
		return 0
	}
	if v < 128 {
		return 128
	}
	if v > 4096 {
		return 4096
	}
	return v
}

func saveStudioCopilotStyle(dataDir string, in StudioCopilotStyle) (StudioCopilotStyle, error) {
	if strings.TrimSpace(dataDir) == "" {
		return StudioCopilotStyle{}, fmt.Errorf("未配置 dataDir，无法保存模板")
	}
	in.ID = strings.ToLower(strings.TrimSpace(in.ID))
	if !validCopilotStyleIDRe.MatchString(in.ID) {
		return StudioCopilotStyle{}, fmt.Errorf("模板 ID 仅支持 2-64 位小写字母、数字、下划线或连字符")
	}
	in.Kind = strings.ToLower(strings.TrimSpace(in.Kind))
	if in.Kind != copilotKindEnhance && in.Kind != copilotKindReverse {
		return StudioCopilotStyle{}, fmt.Errorf("模板类型必须是 enhance 或 reverse")
	}
	in.Label = strings.TrimSpace(in.Label)
	if in.Label == "" {
		return StudioCopilotStyle{}, fmt.Errorf("模板名称不能为空")
	}
	in.Desc = strings.TrimSpace(in.Desc)
	in.SystemPrompt = strings.TrimSpace(in.SystemPrompt)
	if in.SystemPrompt == "" {
		return StudioCopilotStyle{}, fmt.Errorf("System Prompt 不能为空")
	}
	in.MatchRecipeIDs = cleanStringList(in.MatchRecipeIDs)
	in.MatchFamilies = cleanStringList(in.MatchFamilies)
	in.MaxTokens = clampCopilotMaxTokens(in.MaxTokens)

	_ = ensureSeededCopilotStyles(dataDir)
	styles := loadStudioCopilotStyles(dataDir)

	updated := false
	for i := range styles {
		if styles[i].Kind == in.Kind && styles[i].ID == in.ID {
			in.Builtin = styles[i].Builtin
			if styles[i].Builtin {
				in.UserModified = true
			} else {
				in.UserModified = false
			}
			if in.Order == 0 {
				in.Order = styles[i].Order
			}
			styles[i] = in
			updated = true
			break
		}
	}
	if !updated {
		in.Builtin = false
		in.UserModified = false
		if in.Order == 0 {
			in.Order = 500
		}
		styles = append(styles, in)
	}
	sortCopilotStyles(styles)
	doc := StudioCopilotStylesFile{
		SchemaVersion: currentCopilotStylesSchemaVersion,
		Styles:        styles,
	}
	if err := writeStudioJSONAtomic(studioCopilotStylesPath(dataDir), doc); err != nil {
		return StudioCopilotStyle{}, err
	}
	return in, nil
}

func deleteStudioCopilotStyle(dataDir, kind, id string) error {
	if strings.TrimSpace(dataDir) == "" {
		return fmt.Errorf("未配置 dataDir")
	}
	wantID := strings.ToLower(strings.TrimSpace(id))
	wantKind := strings.ToLower(strings.TrimSpace(kind))
	if wantID == "" {
		return fmt.Errorf("style id required")
	}
	_ = ensureSeededCopilotStyles(dataDir)
	styles := loadStudioCopilotStyles(dataDir)

	var matches []int
	for i, s := range styles {
		if s.ID == wantID && (wantKind == "" || s.Kind == wantKind) {
			matches = append(matches, i)
		}
	}
	if len(matches) == 0 {
		return errStudioNotFound
	}
	if len(matches) > 1 {
		return fmt.Errorf("存在同名模板 (%s)，请指定 ?kind=enhance 或 ?kind=reverse", wantID)
	}
	idx := matches[0]
	if styles[idx].Builtin {
		return fmt.Errorf("内置模板 %s 不允许删除，请使用重置恢复默认", wantID)
	}
	styles = append(styles[:idx], styles[idx+1:]...)
	sortCopilotStyles(styles)
	doc := StudioCopilotStylesFile{
		SchemaVersion: currentCopilotStylesSchemaVersion,
		Styles:        styles,
	}
	return writeStudioJSONAtomic(studioCopilotStylesPath(dataDir), doc)
}

func resetStudioCopilotStyle(dataDir, kind, id string) (StudioCopilotStyle, error) {
	if strings.TrimSpace(dataDir) == "" {
		return StudioCopilotStyle{}, fmt.Errorf("未配置 dataDir")
	}
	wantID := strings.ToLower(strings.TrimSpace(id))
	wantKind := strings.ToLower(strings.TrimSpace(kind))
	if wantID == "" {
		return StudioCopilotStyle{}, fmt.Errorf("style id required")
	}

	var builtinMatches []StudioCopilotStyle
	for _, b := range builtinStudioCopilotStyles() {
		if b.ID == wantID && (wantKind == "" || b.Kind == wantKind) {
			builtinMatches = append(builtinMatches, b)
		}
	}
	if len(builtinMatches) == 0 {
		return StudioCopilotStyle{}, errStudioNotFound
	}
	if len(builtinMatches) > 1 {
		return StudioCopilotStyle{}, fmt.Errorf("存在同名内置模板 (%s)，请指定 ?kind=enhance 或 ?kind=reverse", wantID)
	}
	target := builtinMatches[0]
	target.UserModified = false

	_ = ensureSeededCopilotStyles(dataDir)
	styles := loadStudioCopilotStyles(dataDir)
	replaced := false
	for i := range styles {
		if styles[i].Kind == target.Kind && styles[i].ID == target.ID {
			styles[i] = target
			replaced = true
			break
		}
	}
	if !replaced {
		styles = append(styles, target)
	}
	sortCopilotStyles(styles)
	doc := StudioCopilotStylesFile{
		SchemaVersion: currentCopilotStylesSchemaVersion,
		Styles:        styles,
	}
	if err := writeStudioJSONAtomic(studioCopilotStylesPath(dataDir), doc); err != nil {
		return StudioCopilotStyle{}, err
	}
	return target, nil
}

func buildEnhancePromptFromStyle(s StudioCopilotStyle, rawPrompt, extra, recipeHint string) (string, string) {
	sysPrompt := strings.TrimSpace(s.SystemPrompt)
	var ub strings.Builder
	if rh := strings.TrimSpace(recipeHint); rh != "" {
		ub.WriteString("目标配方：")
		ub.WriteString(rh)
		ub.WriteString("\n")
	}
	if ex := strings.TrimSpace(extra); ex != "" {
		ub.WriteString("额外润色要求：")
		ub.WriteString(ex)
		ub.WriteString("\n")
	}
	ub.WriteString("原始描述：")
	ub.WriteString(rawPrompt)
	return sysPrompt, ub.String()
}

func buildReversePromptFromStyle(s StudioCopilotStyle, extra, recipeHint string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(s.SystemPrompt))
	if rh := strings.TrimSpace(recipeHint); rh != "" {
		b.WriteString("\n目标生图配方参考：")
		b.WriteString(rh)
	}
	if ex := strings.TrimSpace(extra); ex != "" {
		b.WriteString("\n用户补充反推要求：")
		b.WriteString(ex)
	}
	return b.String()
}
