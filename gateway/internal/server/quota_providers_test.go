package server

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

// realBailianUsage is the verified `bl usage token-plan --output json` shape.
const realBailianUsage = `{
  "per1MonthPercentage": 0.538534239875,
  "per1MonthResetTime": 1797523200000,
  "hasQuotaData": true
}`

// realBailianHarness is the verified `bl token-plan harness-quota --output json`
// shape (all 7 tool entitlements).
const realBailianHarness = `{
  "generatedAt": 1795969272685,
  "items": [
    {"planCode":"tokenplan_harnesstool_image_generation","title":"图像生成 MCP","status":"issued","quotaUnit":"张","totalQuota":20,"availableQuota":20,"usedQuota":0,"usedPercent":0,"instanceEndTime":1797609600000},
    {"planCode":"tokenplan_mcp_codeinterpreter","title":"代码解释器 MCP","status":"issued","quotaUnit":"次","totalQuota":100,"availableQuota":100,"usedQuota":0,"usedPercent":0,"instanceEndTime":1797609600000},
    {"planCode":"tokenplan_harnesstool_search_pro","title":"联网搜索增强版 MCP","status":"issued","quotaUnit":"次","totalQuota":100,"availableQuota":100,"usedQuota":0,"usedPercent":0,"instanceEndTime":1797609600000},
    {"planCode":"tokenplan_harnesstool_webfetch","title":"网页解析 MCP","status":"issued","quotaUnit":"次","totalQuota":1000,"availableQuota":1000,"usedQuota":0,"usedPercent":0,"instanceEndTime":1797609600000},
    {"planCode":"tokenplan_harnesstool_vertical_search","title":"垂类搜索 MCP","status":"issued","quotaUnit":"次","totalQuota":100,"availableQuota":100,"usedQuota":0,"usedPercent":0,"instanceEndTime":1797609600000},
    {"planCode":"tokenplan_harnesstool_tts","title":"语音合成 MCP","status":"issued","quotaUnit":"字符","totalQuota":10000,"availableQuota":10000,"usedQuota":0,"usedPercent":0,"instanceEndTime":1797609600000},
    {"planCode":"tokenplan_harnesstool_asr","title":"语音识别 MCP","status":"issued","quotaUnit":"秒","totalQuota":18000,"availableQuota":18000,"usedQuota":0,"usedPercent":0,"instanceEndTime":1797609600000}
  ]
}`

func TestBuildBailianUsageQuotaParsesRealPayload(t *testing.T) {
	quota, err := buildBailianUsageQuota([]byte(realBailianUsage), nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !quota.Supported || len(quota.Buckets) != 1 {
		t.Fatalf("quota = %+v", quota)
	}
	bucket := quota.Buckets[0]
	if bucket.Window != "monthly" || bucket.Label != "月度配额" {
		t.Fatalf("bucket = %+v", bucket)
	}
	if bucket.Detail != "已用 53.9%" {
		t.Fatalf("detail = %q, want 已用 53.9%%", bucket.Detail)
	}
	if bucket.RemainingFraction == nil || absFloat(*bucket.RemainingFraction-0.461465760125) > 1e-9 {
		t.Fatalf("remaining fraction = %v", bucket.RemainingFraction)
	}
	if bucket.ResetAt != "2026-12-17T16:00:00Z" {
		t.Fatalf("resetAt = %q", bucket.ResetAt)
	}
}

func TestBailianPercentageNormalization(t *testing.T) {
	// A value > 1 is interpreted as an already-percentage number.
	quota := bailianQuotaFromPayload(&bailianUsagePayload{Per1MonthPercentage: ptrFloat(53.9)})
	if len(quota.Buckets) != 1 {
		t.Fatalf("buckets = %+v", quota.Buckets)
	}
	b := quota.Buckets[0]
	if b.RemainingFraction == nil || absFloat(*b.RemainingFraction-0.461) > 1e-6 {
		t.Fatalf("remaining = %v", b.RemainingFraction)
	}
	if b.Detail != "已用 53.9%" {
		t.Fatalf("detail = %q", b.Detail)
	}
}

func TestParseBailianHarnessQuota(t *testing.T) {
	extras := parseBailianHarnessQuota([]byte(realBailianHarness))
	if len(extras) != 7 {
		t.Fatalf("extra buckets = %d, want 7", len(extras))
	}
	first := extras[0]
	if first.ID != "tokenplan_harnesstool_image_generation" || first.Label != "图像生成 MCP" || first.Window != "tool" {
		t.Fatalf("first extra = %+v", first)
	}
	if first.Unit != "张" || first.Limit == nil || *first.Limit != 20 || first.Remaining == nil || *first.Remaining != 20 {
		t.Fatalf("first extra numbers = %+v", first)
	}
	if first.RemainingFraction == nil || *first.RemainingFraction != 1 {
		t.Fatalf("first extra fraction = %v", first.RemainingFraction)
	}
	if first.ResetAt != "2026-12-18T16:00:00Z" {
		t.Fatalf("first extra resetAt = %q", first.ResetAt)
	}
	// A partial-used tool keeps its fraction.
	partial := parseBailianHarnessQuota([]byte(`{"items":[{"planCode":"x","title":"X","quotaUnit":"次","totalQuota":10,"availableQuota":5,"usedQuota":5,"instanceEndTime":0}]}`))
	if len(partial) != 1 || partial[0].RemainingFraction == nil || *partial[0].RemainingFraction != 0.5 {
		t.Fatalf("partial = %+v", partial)
	}
}

func TestBuildBailianUsageQuotaMissingConsoleAuth(t *testing.T) {
	out := []byte("Error: No console access token found. Run `bl auth login --console` first.")
	quota, err := buildBailianUsageQuota(out, errors.New("exit status 1"))
	if err != nil {
		t.Fatalf("should be a clean note, got error: %v", err)
	}
	if !quota.Supported || quota.Error != "" {
		t.Fatalf("quota = %+v", quota)
	}
	if quota.Note != bailianMissingAuthNote {
		t.Fatalf("note = %q", quota.Note)
	}
	if !strings.Contains(quota.Note, "bl auth login --console") {
		t.Fatalf("note missing remedy: %q", quota.Note)
	}
}

func TestDetectLinkedDriversFromConfigFiles(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".qoder"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte(`model_provider = "Token_Plan"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".qoder", "settings.json"), []byte(`{"models":{"qoder/bailian/qwen4-max-tp":{"x":1}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := detectLinkedDrivers(home)
	if strings.Join(got, ",") != "codex,qoder" {
		t.Fatalf("linked = %v, want [codex qoder]", got)
	}

	// Missing files are graceful.
	if linked := detectLinkedDrivers(t.TempDir()); len(linked) != 0 {
		t.Fatalf("empty home linked = %v", linked)
	}
}

func TestBailianProviderActivation(t *testing.T) {
	home := t.TempDir()
	if _, ok := newBailianTokenPlanProvider(home, "bl"); ok {
		t.Fatal("provider should not activate without links or ~/.bailian/config.json")
	}
	if _, ok := newBailianTokenPlanProvider(home, ""); ok {
		t.Fatal("provider should not activate without a bl binary")
	}
	if err := os.MkdirAll(filepath.Join(home, ".bailian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".bailian", "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if p, ok := newBailianTokenPlanProvider(home, "bl"); !ok || p.Name() != bailianTokenPlanName {
		t.Fatalf("provider should activate: ok=%v", ok)
	}
}

// fakeQuotaSource is a hermetic in-memory provider for query integration tests.
type fakeQuotaSource struct {
	id     string
	name   string
	linked []string
	quota  driver.DriverQuota
	err    error
}

func (f *fakeQuotaSource) ID() string              { return f.id }
func (f *fakeQuotaSource) Name() string            { return f.name }
func (f *fakeQuotaSource) LinkedDrivers() []string { return append([]string(nil), f.linked...) }
func (f *fakeQuotaSource) Query(context.Context) (*driver.DriverQuota, error) {
	if f.err != nil {
		return nil, f.err
	}
	q := f.quota
	return &q, nil
}

// blockingQuotaSource simulates an external provider that never answers before
// the caller's deadline, like a stalled `bl` CLI probe on a busy host.
type blockingQuotaSource struct {
	id     string
	name   string
	linked []string
}

func (b *blockingQuotaSource) ID() string              { return b.id }
func (b *blockingQuotaSource) Name() string            { return b.name }
func (b *blockingQuotaSource) LinkedDrivers() []string { return append([]string(nil), b.linked...) }
func (b *blockingQuotaSource) Query(ctx context.Context) (*driver.DriverQuota, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestQueryQuotasRetainsTimedOutProviderCard(t *testing.T) {
	reg := driver.NewRegistry()
	srv := New(Config{
		Registry: reg,
		Store:    store.NewMemory(),
		Logger:   log.New(io.Discard, "", 0),
	})
	srv.quotaProvidersOverride = []quotaProviderSource{&blockingQuotaSource{
		id:     bailianTokenPlanID,
		name:   bailianTokenPlanName,
		linked: []string{"codex", "qoder"},
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	cards := srv.queryQuotas(ctx)

	q := findQuota(cards, bailianTokenPlanID)
	if q == nil {
		t.Fatal("timed-out provider card disappeared from results")
	}
	if q.Kind != "provider" || q.Name != bailianTokenPlanName {
		t.Fatalf("timed-out provider card identity = %+v", q)
	}
	if strings.Join(q.LinkedDrivers, ",") != "codex,qoder" {
		t.Fatalf("timed-out provider linked = %v", q.LinkedDrivers)
	}
	if q.Error == "" {
		t.Fatalf("timed-out provider card should carry an error: %+v", q)
	}
}

func TestQueryQuotasHidesLinkedUnsupportedDriver(t *testing.T) {
	reg := driver.NewRegistry()
	reg.MustRegister(newUsageStubDriver("codex")) // plain driver: no QuotaProvider
	reg.MustRegister(newUsageStubDriver("agy"))

	srv := New(Config{
		Registry: reg,
		Store:    store.NewMemory(),
		Logger:   log.New(io.Discard, "", 0),
	})
	srv.quotaProvidersOverride = []quotaProviderSource{&fakeQuotaSource{
		id:     bailianTokenPlanID,
		name:   bailianTokenPlanName,
		linked: []string{"codex", "qoder"},
		quota: driver.DriverQuota{
			Kind:          "provider",
			Supported:     true,
			LinkedDrivers: []string{"codex", "qoder"},
			Buckets:       []driver.QuotaBucket{{ID: "monthly", Label: "月度配额", Window: "monthly"}},
		},
	}}

	cards := srv.queryQuotas(context.Background())
	var sawCodex, sawProvider bool
	for _, card := range cards {
		if card.DriverID == "codex" {
			sawCodex = true
		}
		if card.DriverID == bailianTokenPlanID {
			sawProvider = true
			if card.Kind != "provider" {
				t.Fatalf("provider kind = %q", card.Kind)
			}
			if strings.Join(card.LinkedDrivers, ",") != "codex,qoder" {
				t.Fatalf("provider linked = %v", card.LinkedDrivers)
			}
		}
	}
	if sawCodex {
		t.Fatal("unsupported codex card should be hidden when covered by a provider")
	}
	if !sawProvider {
		t.Fatal("provider card missing from results")
	}
}

func TestOmitLinkedUnsupportedDirect(t *testing.T) {
	cards := []driver.DriverQuota{
		{DriverID: "codex", Kind: "driver", Supported: false},
		{DriverID: "agy", Kind: "driver", Supported: true},
		{DriverID: "bailian-token-plan", Kind: "provider", Supported: true, LinkedDrivers: []string{"codex"}},
	}
	out := omitLinkedUnsupported(cards)
	if len(out) != 2 {
		t.Fatalf("len = %d, want 2 (%+v)", len(out), out)
	}
	for _, card := range out {
		if card.DriverID == "codex" {
			t.Fatal("codex should have been omitted")
		}
	}
}

func TestLoadAndBuildCustomQuotaProviders(t *testing.T) {
	dataDir := t.TempDir()
	cfg := `{
	  "disabled": ["bailian-token-plan"],
	  "providers": [
	    {"id":"my-provider","name":"My Provider","linkedDrivers":["codex"],"command":["/bin/echo","{}"]}
	  ]
	}`
	if err := os.WriteFile(filepath.Join(dataDir, quotaProvidersFileName), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded := loadQuotaProvidersConfig(dataDir)
	if len(loaded.Disabled) != 1 || loaded.Disabled[0] != bailianTokenPlanID {
		t.Fatalf("disabled = %v", loaded.Disabled)
	}
	if len(loaded.Providers) != 1 || loaded.Providers[0].ID != "my-provider" {
		t.Fatalf("providers = %+v", loaded.Providers)
	}

	// With a bailian-eligible home, disabling removes the built-in.
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".bailian"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".bailian", "config.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	providers := buildQuotaProviders(loaded, home, "bl")
	var ids []string
	for _, p := range providers {
		ids = append(ids, p.ID())
	}
	if strings.Join(ids, ",") != "my-provider" {
		t.Fatalf("providers = %v, want only my-provider", ids)
	}

	// Without disabling, the built-in comes first.
	providers = buildQuotaProviders(quotaProvidersConfig{Providers: loaded.Providers}, home, "bl")
	ids = nil
	for _, p := range providers {
		ids = append(ids, p.ID())
	}
	if strings.Join(ids, ",") != bailianTokenPlanID+",my-provider" {
		t.Fatalf("providers = %v", ids)
	}
}

func TestCLIQuotaProviderParsesJSON(t *testing.T) {
	provider := &cliQuotaProvider{
		id:      "script-provider",
		name:    "Script Provider",
		linked:  []string{"qoder"},
		command: []string{"/bin/sh", "-c", `printf '%s' '{"plan":"Pro","buckets":[{"id":"b1","label":"额度","window":"monthly","remainingFraction":0.5}]}'`},
	}
	quota, err := provider.Query(context.Background())
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if quota.Kind != "provider" || quota.Name != "Script Provider" || quota.Plan != "Pro" {
		t.Fatalf("quota = %+v", quota)
	}
	if strings.Join(quota.LinkedDrivers, ",") != "qoder" {
		t.Fatalf("linked = %v", quota.LinkedDrivers)
	}
	if len(quota.Buckets) != 1 {
		t.Fatalf("buckets = %+v", quota.Buckets)
	}
}

func ptrFloat(v float64) *float64 { return &v }
