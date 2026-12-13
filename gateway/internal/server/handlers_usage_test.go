package server

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

type quotaStubDriver struct {
	*fakeDriver
	id    string
	name  string
	calls atomic.Int64
	quota driver.DriverQuota
	delay time.Duration
}

func newQuotaStubDriver(id, name string) *quotaStubDriver {
	return &quotaStubDriver{fakeDriver: newFakeDriver("stream", ""), id: id, name: name}
}

func (q *quotaStubDriver) Info() driver.DriverInfo {
	info := q.fakeDriver.Info()
	info.ID = q.id
	info.Name = q.name
	return info
}

func (q *quotaStubDriver) QueryQuota(ctx context.Context) (*driver.DriverQuota, error) {
	q.calls.Add(1)
	if q.delay > 0 {
		select {
		case <-time.After(q.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	cp := q.quota
	cp.DriverID = q.id
	return &cp, nil
}

type usageStubDriver struct {
	*fakeDriver
	id string
}

func newUsageStubDriver(id string) *usageStubDriver {
	return &usageStubDriver{fakeDriver: newFakeDriver("stream", ""), id: id}
}

func (u *usageStubDriver) Info() driver.DriverInfo {
	info := u.fakeDriver.Info()
	info.ID = u.id
	info.Name = strings.ToUpper(u.id) + " Agent"
	return info
}

func newUsageTestServer(t *testing.T, st store.Store, drivers ...driver.AgentDriver) *httptest.Server {
	t.Helper()
	reg := driver.NewRegistry()
	for _, d := range drivers {
		if err := reg.Register(d); err != nil {
			t.Fatal(err)
		}
	}
	srv := New(Config{
		Addr:     "127.0.0.1:0",
		Registry: reg,
		Store:    st,
		Logger:   log.New(io.Discard, "", 0),
	})
	// Keep quota queries hermetic: never auto-discover live external
	// providers (which would shell out to `bl`) from unit tests.
	srv.quotaProvidersOverride = []quotaProviderSource{}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})
	return ts
}

func seedUsageSession(t *testing.T, st *store.SQLite, sessionID, driverID, title string, when time.Time) {
	t.Helper()
	_, err := st.DB().ExecContext(context.Background(), `INSERT INTO sessions
		(id, driver_id, native_session_id, cwd, title, status, config_json, last_seq, created_at, updated_at)
		VALUES (?, ?, '', '/tmp', ?, 'idle', '', 0, ?, ?)`,
		sessionID, driverID, title, when.UTC().Format(time.RFC3339Nano), when.UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
}

func seedUsageEvent(t *testing.T, st *store.SQLite, sessionID string, seq int, when time.Time, payload string) {
	t.Helper()
	_, err := st.DB().ExecContext(context.Background(), `INSERT INTO session_events
		(session_id, seq, kind, payload_json, created_at) VALUES (?, ?, 'turn_done', ?, ?)`,
		sessionID, seq, payload, when.UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
}

func getUsage(t *testing.T, ts *httptest.Server, path string) usageResponse {
	t.Helper()
	resp, err := ts.Client().Get(ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s status = %d", path, resp.StatusCode)
	}
	var out usageResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestUsageAggregationAcrossRanges(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "grock.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	at := func(dayOffset int) time.Time { return today.AddDate(0, 0, dayOffset).Add(12 * time.Hour) }

	seedUsageSession(t, st, "s1", "agy", "Alpha", at(0))
	seedUsageSession(t, st, "s2", "codex", "Beta", at(-2))
	seedUsageSession(t, st, "s3", "qoder", "Gamma", at(-10))
	seedUsageEvent(t, st, "s1", 1, at(0), `{"stopReason":"end_turn","usage":{"inputTokens":100,"outputTokens":50,"cachedReadTokens":40,"totalTokens":150}}`)
	seedUsageEvent(t, st, "s2", 1, at(-2), `{"usage":{"input_tokens":200,"output_tokens":80,"cached_input_tokens":100,"reasoning_output_tokens":0}}`)
	seedUsageEvent(t, st, "s3", 1, at(-10), `{"usage":{"input_tokens":1000,"output_tokens":500,"reasoning_output_tokens":20,"total_tokens":1520}}`)

	ts := newUsageTestServer(t, st,
		newUsageStubDriver("agy"), newUsageStubDriver("codex"), newUsageStubDriver("qoder"))
	resp := getUsage(t, ts, "/api/usage")

	if len(resp.Ranges) != 3 {
		t.Fatalf("ranges = %d", len(resp.Ranges))
	}
	todayRange := resp.Ranges["today"]
	if todayRange.Totals.Turns != 1 || todayRange.Totals.Sessions != 1 {
		t.Fatalf("today turns/sessions = %d/%d", todayRange.Totals.Turns, todayRange.Totals.Sessions)
	}
	if todayRange.Totals.TotalTokens != 150 || todayRange.Totals.InputTokens != 100 || todayRange.Totals.OutputTokens != 50 || todayRange.Totals.CachedTokens != 40 {
		t.Fatalf("today totals = %+v", todayRange.Totals)
	}
	if got, want := todayRange.Totals.CacheHitRate, 40.0/140.0; absFloat(got-want) > 1e-9 {
		t.Fatalf("today cache hit = %v, want %v", got, want)
	}

	week := resp.Ranges["7d"]
	if week.Totals.Turns != 2 || week.Totals.Sessions != 2 {
		t.Fatalf("7d turns/sessions = %d/%d", week.Totals.Turns, week.Totals.Sessions)
	}
	if week.Totals.TotalTokens != 430 || week.Totals.InputTokens != 300 || week.Totals.OutputTokens != 130 || week.Totals.CachedTokens != 140 {
		t.Fatalf("7d totals = %+v", week.Totals)
	}
	if got, want := week.Totals.CacheHitRate, 140.0/440.0; absFloat(got-want) > 1e-9 {
		t.Fatalf("7d cache hit = %v, want %v", got, want)
	}
	if len(week.TopSessions) != 2 || week.TopSessions[0].SessionID != "s2" || week.TopSessions[1].SessionID != "s1" {
		t.Fatalf("7d top sessions = %+v", week.TopSessions)
	}
	if len(week.ByDriver) != 2 || week.ByDriver[0].DriverID != "codex" || week.ByDriver[0].TotalTokens != 280 {
		t.Fatalf("7d by driver = %+v", week.ByDriver)
	}

	all := resp.Ranges["all"]
	if all.Totals.Turns != 3 || all.Totals.Sessions != 3 {
		t.Fatalf("all turns/sessions = %d/%d", all.Totals.Turns, all.Totals.Sessions)
	}
	if all.Totals.TotalTokens != 1950 || all.Totals.InputTokens != 1300 || all.Totals.OutputTokens != 630 || all.Totals.ThoughtTokens != 20 {
		t.Fatalf("all totals = %+v", all.Totals)
	}
	if got, want := all.Totals.CacheHitRate, 140.0/1440.0; absFloat(got-want) > 1e-9 {
		t.Fatalf("all cache hit = %v, want %v", got, want)
	}
	if len(all.TopSessions) != 3 || all.TopSessions[0].SessionID != "s3" || all.TopSessions[0].TotalTokens != 1520 {
		t.Fatalf("all top sessions = %+v", all.TopSessions)
	}

	if len(resp.Daily) != 7 {
		t.Fatalf("daily = %d", len(resp.Daily))
	}
	if resp.Daily[6].Date != today.Format("2006-01-02") || resp.Daily[6].TotalTokens != 150 {
		t.Fatalf("daily today = %+v", resp.Daily[6])
	}
	if resp.Daily[4].Date != today.AddDate(0, 0, -2).Format("2006-01-02") || resp.Daily[4].TotalTokens != 280 {
		t.Fatalf("daily -2d = %+v", resp.Daily[4])
	}
}

func TestUsageQuotaCacheAndCachedFastPath(t *testing.T) {
	st := store.NewMemory()
	stub := newQuotaStubDriver("quota-test", "Quota Test")
	stub.quota = driver.DriverQuota{
		Supported: true,
		Plan:      "Free Plan",
		Buckets: []driver.QuotaBucket{{
			ID: "plan-credits", Label: "套餐额度", Window: "plan", Unit: "credits",
		}},
	}
	plain := newUsageStubDriver("plain")
	ts := newUsageTestServer(t, st, stub, plain)

	// Cold cached-only request must answer instantly with placeholders.
	first := getUsage(t, ts, "/api/usage?quota=cached")
	if !first.QuotaPending {
		t.Fatal("cold quota=cached must mark quotaPending")
	}
	if stub.calls.Load() != 0 {
		t.Fatalf("cold cached path queried live: calls=%d", stub.calls.Load())
	}
	q := findQuota(first.Quotas, "quota-test")
	if q == nil || !q.Supported || q.FetchedAt != "" {
		t.Fatalf("placeholder = %+v", q)
	}
	if p := findQuota(first.Quotas, "plain"); p == nil || p.Supported || p.Note == "" {
		t.Fatalf("unsupported placeholder = %+v", p)
	}

	// Explicit refresh queries live once.
	live := getUsage(t, ts, "/api/usage?refresh=1")
	if live.QuotaPending {
		t.Fatal("refresh response must not be pending")
	}
	if stub.calls.Load() != 1 {
		t.Fatalf("refresh calls = %d", stub.calls.Load())
	}
	q = findQuota(live.Quotas, "quota-test")
	if q == nil || !q.Supported || q.FetchedAt == "" || len(q.Buckets) != 1 || q.Plan != "Free Plan" {
		t.Fatalf("live quota = %+v", q)
	}

	// Cached-only now returns the same snapshot without another live call.
	cached := getUsage(t, ts, "/api/usage?quota=cached")
	if cached.QuotaPending {
		t.Fatal("warm quota=cached must not be pending")
	}
	if stub.calls.Load() != 1 {
		t.Fatalf("warm cached calls = %d", stub.calls.Load())
	}
	if q = findQuota(cached.Quotas, "quota-test"); q == nil || len(q.Buckets) != 1 {
		t.Fatalf("cached quota = %+v", q)
	}

	// The default endpoint reuses the fresh (<60s) cache.
	defaultResp := getUsage(t, ts, "/api/usage")
	if stub.calls.Load() != 1 {
		t.Fatalf("default fresh calls = %d", stub.calls.Load())
	}
	if q = findQuota(defaultResp.Quotas, "quota-test"); q == nil || len(q.Buckets) != 1 {
		t.Fatalf("default quota = %+v", q)
	}

	// refresh=1 always bypasses the cache.
	_ = getUsage(t, ts, "/api/usage?refresh=1")
	if stub.calls.Load() != 2 {
		t.Fatalf("second refresh calls = %d", stub.calls.Load())
	}
}

func TestMergeQuotasWithPreviousPreservesStaleData(t *testing.T) {
	prev := []driver.DriverQuota{{
		DriverID:     bailianTokenPlanID,
		Kind:         "provider",
		Name:         bailianTokenPlanName,
		Supported:    true,
		Plan:         "Token Plan Pro",
		FetchedAt:    "2026-12-13T00:00:00Z",
		Buckets:      []driver.QuotaBucket{{ID: "monthly", Label: "月度配额", Window: "monthly"}},
		ExtraBuckets: []driver.QuotaBucket{{ID: "tts", Label: "语音合成 MCP", Window: "tool"}},
	}}
	fresh := []driver.DriverQuota{
		{DriverID: bailianTokenPlanID, Kind: "provider", Name: bailianTokenPlanName, Supported: true, Error: quotaTimeoutError},
		{DriverID: "agy", Kind: "driver", Supported: true, Error: "context deadline exceeded"},
	}

	merged := mergeQuotasWithPrevious(fresh, prev)

	q := findQuota(merged, bailianTokenPlanID)
	if q == nil {
		t.Fatal("stale provider card disappeared during merge")
	}
	if q.Error != "" {
		t.Fatalf("stale card must clear Error so bars still render: %+v", q)
	}
	if !strings.Contains(q.Note, "显示上次缓存") {
		t.Fatalf("stale card note = %q, want fallback note", q.Note)
	}
	if len(q.Buckets) != 1 || len(q.ExtraBuckets) != 1 {
		t.Fatalf("stale buckets lost: %+v", q)
	}
	if q.Plan != "Token Plan Pro" || q.FetchedAt != "2026-12-13T00:00:00Z" {
		t.Fatalf("stale metadata lost: %+v", q)
	}
	if allQuotasErrored(merged) {
		t.Fatal("merged snapshot with a recovered card must not count as all-error")
	}

	// A card with no previous good data keeps its fresh error.
	if agy := findQuota(merged, "agy"); agy == nil || agy.Error == "" {
		t.Fatalf("card without previous data should keep its error: %+v", agy)
	}

	// When there is no previous snapshot at all, fresh errors pass through and
	// the snapshot is recognised as all-error (so it is only cached briefly).
	bare := mergeQuotasWithPrevious(fresh, nil)
	if bare[0].Error != quotaTimeoutError {
		t.Fatalf("no-previous merge should keep error: %+v", bare[0])
	}
	if !allQuotasErrored(bare) {
		t.Fatal("all-errored snapshot not detected")
	}
}

func TestParseUsageTokensCamelAndSnake(t *testing.T) {
	camel := parseUsageTokens(json.RawMessage(`{"usage":{"inputTokens":10,"outputTokens":5,"cachedReadTokens":3,"thoughtTokens":2}}`))
	if camel.input != 10 || camel.output != 5 || camel.cached != 3 || camel.thought != 2 || camel.total != 15 {
		t.Fatalf("camel = %+v", camel)
	}
	snake := parseUsageTokens(json.RawMessage(`{"input_tokens":7,"output_tokens":4,"cached_input_tokens":2,"reasoning_output_tokens":1,"total_tokens":11}`))
	if snake.input != 7 || snake.output != 4 || snake.cached != 2 || snake.thought != 1 || snake.total != 11 {
		t.Fatalf("snake = %+v", snake)
	}
	empty := parseUsageTokens(json.RawMessage(`{"stopReason":"end_turn"}`))
	if empty.total != 0 {
		t.Fatalf("empty = %+v", empty)
	}
}

func findQuota(quotas []driver.DriverQuota, id string) *driver.DriverQuota {
	for i := range quotas {
		if quotas[i].DriverID == id {
			return &quotas[i]
		}
	}
	return nil
}

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
