package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"grock/gateway/internal/driver"
)

const (
	bailianKindSWAS      = "swas"
	bailianKindTokenPlan = "token_plan"
	bailianKindAPIDirect = "api_direct"
)

// StudioBailianChannel describes one redacted, UI-safe Bailian execution channel.
// Credentials (API keys, AK/SK, tokens) are strictly NEVER stored or serialized here.
type StudioBailianChannel struct {
	ID                     string              `json:"id"`
	Label                  string              `json:"label"`
	Kind                   string              `json:"kind"`
	BillingLabel           string              `json:"billingLabel"`
	PayAsYouGo             bool                `json:"payAsYouGo"`
	BaseURL                string              `json:"baseUrl,omitempty"`
	ConsoleSite            string              `json:"consoleSite,omitempty"`
	ConsoleRegion          string              `json:"consoleRegion,omitempty"`
	DefaultImageModel      string              `json:"defaultImageModel,omitempty"`
	DefaultTextModel       string              `json:"defaultTextModel,omitempty"`
	DefaultVisionModel     string              `json:"defaultVisionModel,omitempty"`
	VisionModels           []string            `json:"visionModels,omitempty"`
	TextModels             []string            `json:"textModels,omitempty"`
	Watermark              bool                `json:"watermark"`
	HasAPIKey              bool                `json:"hasApiKey"`
	HasWorkspaceID         bool                `json:"hasWorkspaceId"`
	Capabilities           []string            `json:"capabilities,omitempty"`
	CapabilitiesRestricted bool                `json:"capabilitiesRestricted"`
	Online                 bool                `json:"online"`
	HealthDetail           string              `json:"healthDetail,omitempty"`
	Quota                  *driver.DriverQuota `json:"quota,omitempty"`
	IsActiveGlobal         bool                `json:"isActiveGlobal"`
	IsDefaultStudio        bool                `json:"isDefaultStudio"`
}

// StudioBailianStatus aggregates all discovered channels and the recommended default.
type StudioBailianStatus struct {
	Available      bool                   `json:"available"`
	ActiveGlobal   string                 `json:"activeGlobal,omitempty"`
	DefaultChannel string                 `json:"defaultChannel,omitempty"`
	Channels       []StudioBailianChannel `json:"channels"`
	Error          string                 `json:"error,omitempty"`
}

type rawBailianProfile struct {
	APIKey             string    `json:"api_key"`
	BaseURL            string    `json:"base_url"`
	WorkspaceID        string    `json:"workspace_id"`
	ConsoleSite        string    `json:"console_site"`
	ConsoleRegion      string    `json:"console_region"`
	DefaultImageModel  string    `json:"default_image_model"`
	DefaultTextModel   string    `json:"default_text_model"`
	DefaultVisionModel string    `json:"default_vision_model"`
	Watermark          *bool     `json:"watermark"`
	Capabilities       *[]string `json:"api_key_capabilities"`
}

type studioBailianInspector struct {
	configPath string
	blPath     string

	mu            sync.Mutex
	quotaCachedAt time.Time
	quotaCached   *driver.DriverQuota
	skipQuota     bool
	quotaFn       func(context.Context) (*driver.DriverQuota, error)
}

func newStudioBailianInspector(configPath, blPath string) *studioBailianInspector {
	cfg := strings.TrimSpace(configPath)
	if cfg == "" {
		cfg = strings.TrimSpace(os.Getenv("GROCK_BAILIAN_CONFIG"))
	}
	if cfg == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cfg = filepath.Join(home, ".bailian", "config.json")
		}
	}
	bl := strings.TrimSpace(blPath)
	if bl == "" {
		bl = resolveBailianBin("")
	}
	return &studioBailianInspector{
		configPath: cfg,
		blPath:     bl,
	}
}

func resolveBailianBin(preferred string) string {
	if strings.TrimSpace(preferred) != "" {
		return preferred
	}
	if p := strings.TrimSpace(os.Getenv("GROCK_BL_BIN")); p != "" {
		return p
	}
	if _, err := os.Stat(bailianBlFallbackPath); err == nil {
		return bailianBlFallbackPath
	}
	return "bl"
}

func (b *studioBailianInspector) ConfigPath() string {
	return b.configPath
}

func (b *studioBailianInspector) Inspect(ctx context.Context, savedDefault string) StudioBailianStatus {
	if b.configPath == "" {
		return StudioBailianStatus{Available: false, Channels: []StudioBailianChannel{}, Error: "未配置百炼路径"}
	}
	raw, err := os.ReadFile(b.configPath)
	if err != nil {
		return StudioBailianStatus{
			Available: false,
			Channels:  []StudioBailianChannel{},
			Error:     fmt.Sprintf("未读取到百炼配置 (%s)", b.configPath),
		}
	}

	var topMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &topMap); err != nil {
		return StudioBailianStatus{
			Available: false,
			Channels:  []StudioBailianChannel{},
			Error:     "解析 ~/.bailian/config.json 失败: " + err.Error(),
		}
	}

	var topProfile rawBailianProfile
	_ = json.Unmarshal(raw, &topProfile)

	var activeGlobal string
	if rawActive, ok := topMap["active_config"]; ok {
		_ = json.Unmarshal(rawActive, &activeGlobal)
	}
	activeGlobal = strings.TrimSpace(activeGlobal)
	if activeGlobal == "" {
		activeGlobal = "default"
	}

	channels := make([]StudioBailianChannel, 0, 4)

	// Top-level fields represent the "default" profile if it has an api_key or base_url.
	if strings.TrimSpace(topProfile.APIKey) != "" || strings.TrimSpace(topProfile.BaseURL) != "" {
		channels = append(channels, b.buildChannel(ctx, "default", topProfile, activeGlobal))
	}

	// Discover every nested named profile object containing base_url or api_key.
	for key, val := range topMap {
		trimmed := strings.TrimSpace(string(val))
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var sub rawBailianProfile
		if err := json.Unmarshal(val, &sub); err != nil {
			continue
		}
		if strings.TrimSpace(sub.APIKey) == "" && strings.TrimSpace(sub.BaseURL) == "" {
			continue
		}
		channels = append(channels, b.buildChannel(ctx, key, sub, activeGlobal))
	}

	sort.Slice(channels, func(i, j int) bool {
		oi, oj := channelSortRank(channels[i].Kind), channelSortRank(channels[j].Kind)
		if oi != oj {
			return oi < oj
		}
		return channels[i].ID < channels[j].ID
	})

	def, ok := ResolveStudioBailianChannel(channels, "", savedDefault)
	defID := ""
	if ok {
		defID = def.ID
		for i := range channels {
			channels[i].IsDefaultStudio = channels[i].ID == defID
		}
	}

	return StudioBailianStatus{
		Available:      len(channels) > 0,
		ActiveGlobal:   activeGlobal,
		DefaultChannel: defID,
		Channels:       channels,
	}
}

func channelSortRank(kind string) int {
	switch kind {
	case bailianKindSWAS:
		return 0
	case bailianKindTokenPlan:
		return 1
	default:
		return 2
	}
}

func prependUniqueModel(models []string, preferred string) []string {
	p := strings.TrimSpace(preferred)
	out := make([]string, 0, len(models)+1)
	if p != "" {
		out = append(out, p)
	}
	for _, m := range models {
		if m != "" && m != p {
			out = append(out, m)
		}
	}
	return out
}

func (b *studioBailianInspector) buildChannel(ctx context.Context, id string, prof rawBailianProfile, activeGlobal string) StudioBailianChannel {
	kind := classifyBailianProfile(id, prof.BaseURL)
	label, billing, payg := describeBailianKind(id, kind)
	hasKey := strings.TrimSpace(prof.APIKey) != ""
	hasWS := strings.TrimSpace(prof.WorkspaceID) != ""
	wm := false
	if prof.Watermark != nil {
		wm = *prof.Watermark
	}
	defModel := strings.TrimSpace(prof.DefaultImageModel)
	if defModel == "" {
		defModel = "qwen-image-3.0"
	}
	defTextModel := strings.TrimSpace(prof.DefaultTextModel)
	if defTextModel == "" {
		defTextModel = "qwen3.8-max"
	}
	defVisionModel := strings.TrimSpace(prof.DefaultVisionModel)
	if defVisionModel == "" {
		if kind == bailianKindSWAS || kind == bailianKindTokenPlan {
			defVisionModel = "qwen3.8-max"
		} else {
			defVisionModel = "qwen3-vl-plus"
		}
	}
	var visionChoices, textChoices []string
	if kind == bailianKindSWAS || kind == bailianKindTokenPlan {
		visionChoices = []string{"qwen3.8-max", "qwen3.8-flash", "qwen4-max", "qwen3.7-plus", "qwen3.6-flash", "qwen3.5-plus"}
		textChoices = []string{"qwen3.8-max", "qwen3.8-flash", "qwen4-max", "qwen3.7-plus", "deepseek-v4.1-flash"}
	} else {
		visionChoices = []string{"qwen3-vl-plus", "qwen3.8-max", "qwen3.8-flash", "qwen4-max", "qwen3.7-plus", "qwen3.5-plus", "qwen3.5-flash"}
		textChoices = []string{"qwen3.8-max", "qwen3.8-flash", "qwen4-max", "qwen3.5-plus", "qwen3.5-flash"}
	}
	visionChoices = prependUniqueModel(visionChoices, defVisionModel)
	textChoices = prependUniqueModel(textChoices, defTextModel)

	ch := StudioBailianChannel{
		ID:                 id,
		Label:              label,
		Kind:               kind,
		BillingLabel:       billing,
		PayAsYouGo:         payg,
		BaseURL:            strings.TrimSpace(prof.BaseURL),
		ConsoleSite:        strings.TrimSpace(prof.ConsoleSite),
		ConsoleRegion:      strings.TrimSpace(prof.ConsoleRegion),
		DefaultImageModel:  defModel,
		DefaultTextModel:   defTextModel,
		DefaultVisionModel: defVisionModel,
		VisionModels:       visionChoices,
		TextModels:         textChoices,
		Watermark:          wm,
		HasAPIKey:          hasKey,
		HasWorkspaceID:     hasWS,
		IsActiveGlobal:     id == activeGlobal,
	}
	if prof.Capabilities != nil {
		ch.CapabilitiesRestricted = true
		ch.Capabilities = append([]string(nil), (*prof.Capabilities)...)
	}

	switch kind {
	case bailianKindSWAS:
		online, detail := probeBailianLoopback(ch.BaseURL)
		ch.Online = online && hasKey
		if !hasKey {
			ch.Online = false
			ch.HealthDetail = "未配置 SWAS API Key"
		} else {
			ch.HealthDetail = detail
		}
	case bailianKindTokenPlan:
		ch.Online = hasKey
		if hasKey {
			ch.HealthDetail = "套餐订阅可用"
			ch.Quota = b.cachedTokenPlanQuota(ctx)
		} else {
			ch.HealthDetail = "未配置 Token Plan API Key"
		}
	default:
		ch.Online = hasKey
		if hasKey {
			if hasWS {
				ch.HealthDetail = "API Key + Workspace 就绪"
			} else {
				ch.HealthDetail = "API Key 就绪"
			}
		} else {
			ch.HealthDetail = "未配置 DashScope API Key"
		}
	}

	return ch
}

func classifyBailianProfile(id, baseURL string) string {
	lid := strings.ToLower(strings.TrimSpace(id))
	lurl := strings.ToLower(strings.TrimSpace(baseURL))
	if lid == "swas" || isLoopbackBaseURL(lurl) {
		return bailianKindSWAS
	}
	if lid == "token-plan" || strings.Contains(lurl, "token-plan") {
		return bailianKindTokenPlan
	}
	return bailianKindAPIDirect
}

func describeBailianKind(id, kind string) (label, billing string, payg bool) {
	switch kind {
	case bailianKindSWAS:
		if id != "swas" {
			return "SWAS · " + id, "SWAS 代理", false
		}
		return "SWAS 代理", "轻量实例通道", false
	case bailianKindTokenPlan:
		if id != "token-plan" {
			return "Token Plan · " + id, "Token Plan 套餐", false
		}
		return "Token Plan", "订阅套餐额度", false
	default:
		if id == "default" {
			return "API 直连", "按量计费", true
		}
		return "API · " + id, "按量计费", true
	}
}

func isLoopbackBaseURL(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func probeBailianLoopback(raw string) (bool, string) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false, "代理地址无效"
	}
	addr := u.Host
	if _, _, err := net.SplitHostPort(addr); err != nil {
		port := "80"
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		}
		addr = net.JoinHostPort(u.Hostname(), port)
	}
	conn, err := net.DialTimeout("tcp", addr, 400*time.Millisecond)
	if err != nil {
		return false, fmt.Sprintf("代理端口 %s 未响应", addr)
	}
	_ = conn.Close()
	return true, fmt.Sprintf("本地代理 %s 在线", addr)
}

func (b *studioBailianInspector) cachedTokenPlanQuota(ctx context.Context) *driver.DriverQuota {
	b.mu.Lock()
	if b.skipQuota {
		b.mu.Unlock()
		return nil
	}
	if b.quotaCached != nil && time.Since(b.quotaCachedAt) < 60*time.Second {
		q := b.quotaCached
		b.mu.Unlock()
		return q
	}
	fn := b.quotaFn
	b.mu.Unlock()

	if fn == nil {
		if b.blPath == "" {
			return nil
		}
		prov := &bailianTokenPlanProvider{blPath: b.blPath}
		fn = prov.Query
	}

	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	q, err := fn(qCtx)
	if err != nil || q == nil {
		return nil
	}
	b.mu.Lock()
	b.quotaCached = q
	b.quotaCachedAt = time.Now()
	b.mu.Unlock()
	return q
}

// CheckChannelCapability blocks silent fallback from restricted channels (swas / token-plan)
// onto default pay-as-you-go credentials when a capability is outside api_key_capabilities.
func CheckChannelCapability(ch StudioBailianChannel, capability string) (bool, string) {
	capName := strings.TrimSpace(capability)
	if capName == "" || !ch.CapabilitiesRestricted {
		return true, ""
	}
	if slices.Contains(ch.Capabilities, capName) {
		return true, ""
	}
	return false, fmt.Sprintf("当前通道「%s」未授权 %s，继续调用可能被百炼静默回退至默认按量账户扣费，请切换至「API 直连」", ch.Label, capName)
}

// ResolveStudioBailianChannel picks the requested channel or chooses the smartest online default.
func ResolveStudioBailianChannel(channels []StudioBailianChannel, requestedID, savedDefaultID string) (StudioBailianChannel, bool) {
	if len(channels) == 0 {
		return StudioBailianChannel{}, false
	}
	req := strings.TrimSpace(requestedID)
	if req != "" {
		for _, ch := range channels {
			if ch.ID == req {
				return ch, true
			}
		}
		return StudioBailianChannel{}, false
	}
	if def := strings.TrimSpace(savedDefaultID); def != "" {
		for _, ch := range channels {
			if ch.ID == def && ch.Online {
				return ch, true
			}
		}
	}
	for _, kind := range []string{bailianKindSWAS, bailianKindTokenPlan, bailianKindAPIDirect} {
		for _, ch := range channels {
			if ch.Kind == kind && ch.Online {
				return ch, true
			}
		}
	}
	for _, ch := range channels {
		if ch.HasAPIKey {
			return ch, true
		}
	}
	return channels[0], true
}
