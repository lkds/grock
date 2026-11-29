# Grock Usage Statistics & Live Quota Query Spec

## 1. Goal

Add a unified **Usage & Quota（「用量与余量」）** dashboard to Grock:
1. **Live Account Quota / Remaining Balance** for drivers that support querying it via their official CLI:
   - **AGY**: `agy -p /usage --output-format json` + `agy -p /credits --output-format json` (zero token cost, structured JSON with Gemini & Claude/GPT 5-hour + weekly remaining fractions, reset timestamps, and AI Credits).
   - **Qoder**: `<qodercli> -i /usage` inside a lightweight pure-Go Linux PTY (zero token cost, leaves zero sessions, returns Qoder Plan, Plan Credits Used, Add-on Credits Used, Expires At, Org Resource Package).
   - **Codex**: honestly reports `supported: false` (no official quota query CLI).
2. **Local Token Usage Analytics** aggregated from Grock's persisted `turn_done` events in SQLite/memory store across `today`, `7d`, and `all` time windows, with per-driver breakdown, 7-day daily trend bars, cache hit rate, and top sessions (tap-to-open).

---

## 2. Backend Design

### 2.1 Driver Interface (`gateway/internal/driver/driver.go`)
Add optional interface and normalized quota models:
```go
// QuotaBucket represents one remaining-quota or credit pool reported by a CLI.
type QuotaBucket struct {
	ID                string   `json:"id"`
	Group             string   `json:"group,omitempty"`
	Label             string   `json:"label"`
	Window            string   `json:"window,omitempty"`            // "5h" | "weekly" | "plan" | "addon" | "credits"
	RemainingFraction *float64 `json:"remainingFraction,omitempty"` // 0..1 when known
	Used              *float64 `json:"used,omitempty"`
	Limit             *float64 `json:"limit,omitempty"`
	Remaining         *float64 `json:"remaining,omitempty"`
	Unit              string   `json:"unit,omitempty"`    // "%" | "credits"
	ResetAt           string   `json:"resetAt,omitempty"` // RFC3339 when valid (> 1971)
	Detail            string   `json:"detail,omitempty"`
}

// DriverQuota is one driver's live quota snapshot.
type DriverQuota struct {
	DriverID  string        `json:"driverId"`
	Name      string        `json:"name,omitempty"`
	Supported bool          `json:"supported"`
	Plan      string        `json:"plan,omitempty"`
	Account   string        `json:"account,omitempty"`
	FetchedAt string        `json:"fetchedAt,omitempty"`
	Buckets   []QuotaBucket `json:"buckets,omitempty"`
	Error     string        `json:"error,omitempty"`
	Note      string        `json:"note,omitempty"`
}

// QuotaProvider is an optional driver capability that queries live account
// remaining quota/credits from the underlying CLI without consuming tokens.
type QuotaProvider interface {
	QueryQuota(ctx context.Context) (*DriverQuota, error)
}
```

### 2.2 AGY Quota Provider (`gateway/internal/driver/agy/quota.go` + `quota_test.go`)
- Implement `func (d *Driver) QueryQuota(ctx context.Context) (*driver.DriverQuota, error)` on `*agy.Driver`:
  - Only active for AGY (`d.cfg.ID == "agy"`). If called when embedded under another ID, return `nil, driver.ErrUnsupported`.
  - Run two commands concurrently with bounded timeout (15s):
    1. `<bin> -p /usage --output-format json`
    2. `<bin> -p /credits --output-format json`
    (Inherit `d.cfg.Env` when non-empty; pass `cmd.Dir = d.cfg.AllowedRoot` if non-empty.)
  - Parse `/usage` JSON: `command.data.groups[]` -> `buckets[]`:
    - `ID`, `Group: group.Name`, `Label: bucket.Name`, `Window: bucket.Window`, `RemainingFraction: &f` (clamped 0..1), `Unit: "%"`, `Detail: bucket.Description`.
    - For `ResetAt`: parse RFC3339; if valid and `t.Year() > 1971`, include `ResetAt`, otherwise leave empty (avoid showing `1970-01-01`).
  - Parse `/credits` JSON: `command.data.remaining_credits`:
    - Append bucket `{ ID: "ai-credits", Group: "AI Credits", Label: "AI Credits", Window: "credits", Remaining: &credits, Unit: "credits" }`.
  - If `/usage` succeeds and `/credits` fails, still return the `/usage` buckets cleanly.
  - Add pure parser unit tests in `gateway/internal/driver/agy/quota_test.go` using captured real JSON frames.

### 2.3 Qoder Quota Provider (`gateway/internal/driver/qoder/quota.go` + `quota_test.go`)
- Override `func (d *Driver) QueryQuota(ctx context.Context) (*driver.DriverQuota, error)` on `*qoder.Driver`:
  - Because `qodercli -p /usage` refuses non-interactive mode, run `<resolvedBin> -i /usage` attached to a lightweight pure-Go Linux PTY (using `/dev/ptmx` + `golang.org/x/sys/unix` `TIOCSPTLCK` & `TIOCGPTN` & `TIOCSWINSZ` 120×40 — zero external deps, `CGO_ENABLED=0` compatible!).
  - Always create child in its own session (`Setsid: true`, `Setctty: true`, `Ctty: 0`) so closing/killing cleanly reaps the whole process group and never leaks orphan `qodercli` processes.
  - Read PTY output up to 10s; once output contains `Add-on Credits Used` AND (`Total Code Changes` or `Esc back` or 600ms quiet after `Add-on Credits Used`), send `\x1b\x03\x03`, close master PTY, and terminate/kill the process cleanly.
  - Strip ANSI CSI/OSC escape sequences and parse:
    - `Qoder Plan\s*:\s*(.+)` -> `Plan`
    - `Expires At\s*:\s*(.+)` (when != `N/A`) -> `Detail` on plan bucket
    - `Plan Credits Used\s*:\s*([0-9.]+)\s*/\s*([0-9.]+)` -> bucket `id: "plan-credits"`, `label: "套餐额度"`, `window: "plan"`, `used`, `limit`, `remaining = max(0, limit-used)`, `remainingFraction` (when `limit > 0`), `unit: "credits"`.
    - `Add-on Credits Used\s*:\s*([0-9.]+)\s*/\s*([0-9.]+)` -> bucket `id: "addon-credits"`, `label: "加量额度"`, `window: "addon"`, `used`, `limit`, `remaining = max(0, limit-used)`, `remainingFraction` (when `limit > 0`), `unit: "credits"`.
    - `Org Resource Package\s*:\s*(.+)` (when != `N/A`) -> extra detail/bucket.
  - Add thorough parser unit tests in `gateway/internal/driver/qoder/quota_test.go` using the real captured ANSI-laden PTY output (both with `0/0` + `0/200` and with active plan credits like `45/500`).

### 2.4 Store Usage Projection (`gateway/internal/store/`)
- Add `UsageEventRow` struct and `ListUsageEvents(ctx context.Context) ([]UsageEventRow, error)` to `store.Store` (`store.go`), implemented in both `sqlite.go` and `memory.go`:
  - Returns all `turn_done` events joined with their session's `driver_id` and `title` (plus session count per driver).
  - Add unit test in `store_test.go` verifying `ListUsageEvents` returns accurate rows for both SQLite and Memory stores.

### 2.5 HTTP Endpoint `GET /api/usage` (`gateway/internal/server/handlers_usage.go` + `handlers_usage_test.go`)
- Register `GET /api/usage` in `server.go` (protected by existing `withAuth` middleware).
- Query params:
  - `refresh=1`: bypasses the 60s in-memory quota cache and queries all `QuotaProvider` drivers concurrently (with 12s timeout).
  - `quota=cached`: returns immediately using only cached quotas (if cache is empty, marks `quotaPending: true` so the UI renders local stats instantly and then fetches `?refresh=1`).
  - Default (`GET /api/usage` without `quota=cached`): uses cached quotas if fresh (<60s), else queries live concurrently.
- Response JSON:
  ```json
  {
    "generatedAt": "2026-11-29T15:50:00Z",
    "quotaPending": false,
    "quotas": [
      { "driverId": "agy", "name": "Antigravity", "supported": true, "fetchedAt": "...", "buckets": [...] },
      { "driverId": "qoder", "name": "Qoder CLI", "supported": true, "plan": "Free Plan", "fetchedAt": "...", "buckets": [...] },
      { "driverId": "codex", "name": "Codex CLI", "supported": false, "note": "Codex CLI 暂未提供余量查询接口" }
    ],
    "ranges": {
      "today": { "totals": {...}, "byDriver": [...], "topSessions": [...] },
      "7d":    { "totals": {...}, "byDriver": [...], "topSessions": [...] },
      "all":   { "totals": {...}, "byDriver": [...], "topSessions": [...] }
    },
    "daily": [
      { "date": "2026-11-23", "turns": 0, "totalTokens": 0 },
      ...
    ]
  }
  ```
- Token parsing must handle BOTH camelCase (`inputTokens`, `outputTokens`, `cachedReadTokens`, `thoughtTokens`, `totalTokens`) and snake_case (`input_tokens`, `output_tokens`, `cached_input_tokens`, `reasoning_output_tokens`, `total_tokens`), computing `totalTokens = inputTokens + outputTokens` when `totalTokens == 0`.
- Compute `cacheHitRate` cleanly (`cachedTokens / (inputTokens + cachedTokens)` when denominator > 0).
- Add unit tests in `gateway/internal/server/handlers_usage_test.go` covering aggregation across `today`/`7d`/`all`, camelCase + snake_case tokens, 7-day daily series, mock `QuotaProvider` caching + `?refresh=1`, and `quota=cached` fast path.

---

## 3. Frontend Design (`gateway/web/index.html`, `app.css`, `app.js`, `web_test.go`)

### 3.1 Entry Points
- **Sidebar footer (`index.html`)**: add `#drawerUsageBtn` right above `#drawerPushBtn` (`用量与余量`, crisp bar-chart SVG icon).
- **Top-right More Menu (`app.js`)**: add `用量与余量` menu row opening the same sheet.

### 3.2 Obsidian Glass 「用量与余量」Sheet (`app.js` + `app.css`)
- Open via `openUsageSheet()`:
  1. Immediately opens bottom sheet (`用量与余量`, kind `'usage'`).
  2. First fetches `GET /api/usage?quota=cached` so local token stats & any cached quotas render in `<50ms`!
  3. If `data.quotaPending` is true (or user taps the `刷新余量` button), fetches `GET /api/usage?refresh=1` in the background and smoothly updates the quota cards in place (showing subtle `查询中…` pulse on the refresh button while loading).
- **Section 1: 实时余量 (Quota Cards)**:
  - Section header with `实时余量` + compact `刷新` button (`#usageRefreshBtn`).
  - One sleek Obsidian Glass card per driver (`.quota-card`, tinted subtle left/top accent by `agy`/`qoder`/`codex`):
    - Card header: agent badge (`AGY` / `QODER` / `CODEX`) + optional plan pill (`Free Plan`) + subtle updated-at time.
    - For AGY: render grouped buckets (`Gemini Models`, `Claude and GPT models`) with sleek progress bars (`.quota-bar`), right-aligned bold remaining percentage (`剩余 68%`), and human-friendly Chinese countdown reset hint (`3 天 15 小时后重置` / `39 分钟后重置`), plus compact `AI Credits` row.
    - For Qoder: render `Add-on Credits` (`加量额度`) & `Plan Credits` (`套餐额度`) with progress bar when `limit > 0` (`剩余 200 / 200`) and quiet row when `limit == 0`.
    - Color thresholds on `.quota-fill`: agent accent color when remaining >= 35%, amber (`--warn`) when 15%–35%, rose (`--danger`) when < 15%.
    - For unsupported drivers (Codex) or error state: clean compact muted note row (never ugly red crash box).
- **Section 2: 用量统计 (Local Token Analytics)**:
  - Segmented range tabs: `今日` | `近 7 天` | `全部` (`.usage-tabs` / `.usage-tab`, instant client-side switching between `ranges.today`, `ranges['7d']`, `ranges.all`).
  - 2×2 Obsidian Glass KPI grid (`.usage-grid` / `.usage-stat`):
    - `总 Token` (formatted compactly e.g. `56.0M`)
    - `对话轮次` (e.g. `33 轮 · 4 会话`)
    - `输入 / 输出` (e.g. `5.4M / 212k`)
    - `缓存命中` (e.g. `90.3%` or `0%`)
  - **7 日趋势柱状图 (`.usage-chart`)**: 7 sleek vertical obsidian bars with height scaled to max daily token count, date label (`MM/DD`), and compact value on active/peak day.
  - **按 Agent 分布 (`.usage-drivers`)**: per-driver horizontal bar + token total + turn count (`AGY` emerald, `CODEX` violet, `QODER` sky blue).
  - **高频会话 (`.usage-sessions`)**: top sessions for the selected range; tapping any row closes the sheet and opens that session (`openSession(item.sessionId)`).

### 3.3 Frontend Tests (`gateway/web/web_test.go`)
- Add `TestUsageAndQuotaFrontend` verifying `#drawerUsageBtn`, `/api/usage`, `openUsageSheet`, `.quota-card`, `.usage-grid`, `.usage-chart`, and keeping all existing tests green!
