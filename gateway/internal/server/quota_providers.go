package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"grock/gateway/internal/driver"
)

const (
	bailianTokenPlanID     = "bailian-token-plan"
	bailianTokenPlanName   = "阿里云百炼 Token Plan"
	bailianBlFallbackPath  = "/usr/local/bin/bl"
	bailianMissingAuthNote = "百炼 Console 未登录，请在服务器执行 bl auth login --console 后刷新"
	quotaProvidersFileName = "quota-providers.json"

	bailianCallerType = "script"
	bailianCallerName = "grock-gateway"
)

// quotaProviderSource is an external (non-driver) quota provider. One provider
// may be shared by several agent drivers, giving a clean M:N relationship.
type quotaProviderSource interface {
	ID() string
	Name() string
	LinkedDrivers() []string
	Query(ctx context.Context) (*driver.DriverQuota, error)
}

// ---------------------------------------------------------------------------
// Built-in Aliyun Bailian Token Plan provider
// ---------------------------------------------------------------------------

type bailianTokenPlanProvider struct {
	blPath string
	linked []string
}

func (p *bailianTokenPlanProvider) ID() string   { return bailianTokenPlanID }
func (p *bailianTokenPlanProvider) Name() string { return bailianTokenPlanName }
func (p *bailianTokenPlanProvider) LinkedDrivers() []string {
	return append([]string(nil), p.linked...)
}

// Query runs both `bl usage token-plan` and `bl token-plan harness-quota`
// concurrently and merges the results into one provider card.
func (p *bailianTokenPlanProvider) Query(ctx context.Context) (*driver.DriverQuota, error) {
	var (
		usageOut, harnessOut []byte
		usageErr, harnessErr error
		wg                   sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		usageOut, usageErr = p.run(ctx, "usage", "token-plan", "--output", "json")
	}()
	go func() {
		defer wg.Done()
		harnessOut, harnessErr = p.run(ctx, "token-plan", "harness-quota", "--output", "json")
	}()
	wg.Wait()

	quota, err := buildBailianUsageQuota(usageOut, usageErr)
	if err != nil {
		return nil, err
	}
	quota.DriverID = bailianTokenPlanID
	quota.Kind = "provider"
	quota.Name = bailianTokenPlanName
	quota.LinkedDrivers = append([]string(nil), p.linked...)
	quota.Supported = true
	if quota.FetchedAt == "" {
		quota.FetchedAt = time.Now().UTC().Format(time.RFC3339)
	}
	// Best-effort: harness quotas never fail the whole card.
	if harnessErr == nil {
		if extras := parseBailianHarnessQuota(harnessOut); len(extras) > 0 {
			quota.ExtraBuckets = extras
		}
	}
	return quota, nil
}

func (p *bailianTokenPlanProvider) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, p.blPath, args...)
	env := os.Environ()
	env = append(env,
		"BAILIAN_CALLER_TYPE="+bailianCallerType,
		"BAILIAN_CALLER_NAME="+bailianCallerName,
		"NO_COLOR=1",
	)
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.Bytes(), err
}

// ---------------------------------------------------------------------------
// Parsing (pure functions, unit-testable without invoking `bl`)
// ---------------------------------------------------------------------------

type bailianUsagePayload struct {
	Per1MonthPercentage *float64 `json:"per1MonthPercentage"`
	Per1MonthResetTime  int64    `json:"per1MonthResetTime"`
	Per5HourPercentage  *float64 `json:"per5HourPercentage"`
	Per5HourResetTime   int64    `json:"per5HourResetTime"`
	Per1WeekPercentage  *float64 `json:"per1WeekPercentage"`
	Per1WeekResetTime   int64    `json:"per1WeekResetTime"`
	HasQuotaData        bool     `json:"hasQuotaData"`
}

// buildBailianUsageQuota converts `bl usage token-plan --output json` output
// (or its error stream) into a quota card. A missing console token becomes a
// clean, non-error note instead of a red failure.
func buildBailianUsageQuota(out []byte, runErr error) (*driver.DriverQuota, error) {
	if note := bailianConsoleAuthNote(out, runErr); note != "" {
		return &driver.DriverQuota{Supported: true, Note: note}, nil
	}
	if runErr != nil {
		return nil, fmt.Errorf("bl usage token-plan: %w", runErr)
	}
	var payload bailianUsagePayload
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("bl usage token-plan: empty output")
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, fmt.Errorf("parse bl usage token-plan: %w", err)
	}
	return bailianQuotaFromPayload(&payload), nil
}

func bailianConsoleAuthNote(out []byte, runErr error) string {
	if runErr == nil {
		return ""
	}
	text := strings.ToLower(string(out))
	if strings.Contains(text, "no console access token") || strings.Contains(text, "bl auth login --console") {
		return bailianMissingAuthNote
	}
	return ""
}

func bailianQuotaFromPayload(payload *bailianUsagePayload) *driver.DriverQuota {
	quota := &driver.DriverQuota{Supported: true, Plan: "Token Plan"}
	if payload.Per1MonthPercentage != nil {
		quota.Buckets = append(quota.Buckets, bailianPercentBucket(
			"monthly", "月度配额", "monthly", *payload.Per1MonthPercentage, payload.Per1MonthResetTime,
		))
	}
	if payload.Per5HourPercentage != nil {
		quota.Buckets = append(quota.Buckets, bailianPercentBucket(
			"5h", "5 小时限额", "5h", *payload.Per5HourPercentage, payload.Per5HourResetTime,
		))
	}
	if payload.Per1WeekPercentage != nil {
		quota.Buckets = append(quota.Buckets, bailianPercentBucket(
			"weekly", "每周限额", "weekly", *payload.Per1WeekPercentage, payload.Per1WeekResetTime,
		))
	}
	return quota
}

// bailianPercentBucket normalizes a USED fraction into a remaining-fraction
// bucket. `per1MonthPercentage` is used quota (0.5385 == 53.9% used).
func bailianPercentBucket(id, label, window string, rawUsed float64, resetMillis int64) driver.QuotaBucket {
	used := normalizeUsedFraction(rawUsed)
	remaining := clamp01(1 - used)
	return driver.QuotaBucket{
		ID:                id,
		Label:             label,
		Window:            window,
		RemainingFraction: &remaining,
		ResetAt:           formatResetMillis(resetMillis),
		Detail:            fmt.Sprintf("已用 %.1f%%", used*100),
	}
}

type bailianHarnessItem struct {
	PlanCode        string  `json:"planCode"`
	Title           string  `json:"title"`
	Status          string  `json:"status"`
	QuotaUnit       string  `json:"quotaUnit"`
	TotalQuota      float64 `json:"totalQuota"`
	AvailableQuota  float64 `json:"availableQuota"`
	UsedQuota       float64 `json:"usedQuota"`
	UsedPercent     float64 `json:"usedPercent"`
	InstanceEndTime int64   `json:"instanceEndTime"`
}

type bailianHarnessPayload struct {
	GeneratedAt int64                `json:"generatedAt"`
	Items       []bailianHarnessItem `json:"items"`
}

func parseBailianHarnessQuota(out []byte) []driver.QuotaBucket {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return nil
	}
	var payload bailianHarnessPayload
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil
	}
	buckets := make([]driver.QuotaBucket, 0, len(payload.Items))
	for _, item := range payload.Items {
		used := item.UsedQuota
		total := item.TotalQuota
		available := item.AvailableQuota
		bucket := driver.QuotaBucket{
			ID:        item.PlanCode,
			Label:     item.Title,
			Window:    "tool",
			Used:      &used,
			Limit:     &total,
			Remaining: &available,
			Unit:      item.QuotaUnit,
			ResetAt:   formatResetMillis(item.InstanceEndTime),
		}
		if total > 0 {
			fraction := clamp01(available / total)
			bucket.RemainingFraction = &fraction
		}
		buckets = append(buckets, bucket)
	}
	return buckets
}

func normalizeUsedFraction(value float64) float64 {
	if value > 1 {
		value /= 100
	}
	return clamp01(value)
}

func clamp01(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}

func formatResetMillis(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// ---------------------------------------------------------------------------
// Driver link detection (read-only, graceful on missing files)
// ---------------------------------------------------------------------------

func detectLinkedDrivers(home string) []string {
	if strings.TrimSpace(home) == "" {
		return nil
	}
	var linked []string
	if fileContainsAny(filepath.Join(home, ".codex", "config.toml"), "token-plan.", "dashscope.aliyuncs.com", "Token_Plan") {
		linked = append(linked, "codex")
	}
	if fileContainsAny(filepath.Join(home, ".qoder", "settings.json"), "bailian/", `-tp"`) {
		linked = append(linked, "qoder")
	}
	return linked
}

func fileContainsAny(path string, needles ...string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	text := string(data)
	for _, needle := range needles {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

func resolveBlBinary() string {
	if path, err := exec.LookPath("bl"); err == nil && path != "" {
		return path
	}
	if st, err := os.Stat(bailianBlFallbackPath); err == nil && !st.IsDir() {
		return bailianBlFallbackPath
	}
	return ""
}

// newBailianTokenPlanProvider activates only when `bl` exists AND codex/qoder
// links (or a ~/.bailian/config.json) are present.
func newBailianTokenPlanProvider(home, blPath string) (*bailianTokenPlanProvider, bool) {
	if strings.TrimSpace(blPath) == "" {
		return nil, false
	}
	linked := detectLinkedDrivers(home)
	hasBailianConfig := false
	if strings.TrimSpace(home) != "" {
		if st, err := os.Stat(filepath.Join(home, ".bailian", "config.json")); err == nil && !st.IsDir() {
			hasBailianConfig = true
		}
	}
	if len(linked) == 0 && !hasBailianConfig {
		return nil, false
	}
	return &bailianTokenPlanProvider{blPath: blPath, linked: linked}, true
}

// ---------------------------------------------------------------------------
// Optional <DataDir>/quota-providers.json
// ---------------------------------------------------------------------------

type quotaProviderConfig struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	LinkedDrivers []string `json:"linkedDrivers"`
	Command       []string `json:"command"`
}

type quotaProvidersConfig struct {
	Disabled  []string              `json:"disabled"`
	Providers []quotaProviderConfig `json:"providers"`
}

// loadQuotaProvidersConfig reads <dataDir>/quota-providers.json when present,
// ignoring malformed files.
func loadQuotaProvidersConfig(dataDir string) quotaProvidersConfig {
	if strings.TrimSpace(dataDir) == "" {
		return quotaProvidersConfig{}
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, quotaProvidersFileName))
	if err != nil {
		return quotaProvidersConfig{}
	}
	var cfg quotaProvidersConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return quotaProvidersConfig{}
	}
	return cfg
}

// buildQuotaProviders assembles the active provider list, honoring the
// disabled list and appending custom CLI providers.
func buildQuotaProviders(cfg quotaProvidersConfig, home, blPath string) []quotaProviderSource {
	disabled := make(map[string]bool, len(cfg.Disabled))
	for _, id := range cfg.Disabled {
		disabled[strings.ToLower(strings.TrimSpace(id))] = true
	}

	out := make([]quotaProviderSource, 0, len(cfg.Providers)+1)
	if !disabled[bailianTokenPlanID] {
		if provider, ok := newBailianTokenPlanProvider(home, blPath); ok {
			out = append(out, provider)
		}
	}
	for _, custom := range cfg.Providers {
		id := strings.TrimSpace(custom.ID)
		if id == "" || len(custom.Command) == 0 {
			continue
		}
		if disabled[strings.ToLower(id)] {
			continue
		}
		name := strings.TrimSpace(custom.Name)
		if name == "" {
			name = id
		}
		out = append(out, &cliQuotaProvider{
			id:      id,
			name:    name,
			linked:  append([]string(nil), custom.LinkedDrivers...),
			command: append([]string(nil), custom.Command...),
		})
	}
	return out
}

// cliQuotaProvider runs an arbitrary command that prints a DriverQuota JSON
// object (buckets, plan, note, ...).
type cliQuotaProvider struct {
	id      string
	name    string
	linked  []string
	command []string
}

func (p *cliQuotaProvider) ID() string              { return p.id }
func (p *cliQuotaProvider) Name() string            { return p.name }
func (p *cliQuotaProvider) LinkedDrivers() []string { return append([]string(nil), p.linked...) }

func (p *cliQuotaProvider) Query(ctx context.Context) (*driver.DriverQuota, error) {
	if len(p.command) == 0 {
		return nil, fmt.Errorf("quota provider %s: empty command", p.id)
	}
	cmd := exec.CommandContext(ctx, p.command[0], p.command[1:]...)
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("quota provider %s: %w", p.id, err)
	}
	var quota driver.DriverQuota
	if err := json.Unmarshal(bytes.TrimSpace(out), &quota); err != nil {
		return nil, fmt.Errorf("quota provider %s: parse: %w", p.id, err)
	}
	if quota.DriverID == "" {
		quota.DriverID = p.id
	}
	if quota.Name == "" {
		quota.Name = p.name
	}
	if quota.Kind == "" {
		quota.Kind = "provider"
	}
	if len(quota.LinkedDrivers) == 0 {
		quota.LinkedDrivers = append([]string(nil), p.linked...)
	}
	quota.Supported = true
	if quota.FetchedAt == "" {
		quota.FetchedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return &quota, nil
}

// quotaProviderSources returns the active external quota providers. Tests may
// override this through Server.quotaProvidersOverride.
func (s *Server) quotaProviderSources() []quotaProviderSource {
	if s.quotaProvidersOverride != nil {
		return s.quotaProvidersOverride
	}
	home, _ := os.UserHomeDir()
	cfg := loadQuotaProvidersConfig(s.cfg.DataDir)
	return buildQuotaProviders(cfg, home, resolveBlBinary())
}
