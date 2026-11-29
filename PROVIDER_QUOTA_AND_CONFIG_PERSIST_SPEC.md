# Grock Session Config Restoration + External Provider Quotas (Bailian Token Plan) Spec

## 1. Goals

1. **Fix Session Config Reverting on Gateway/Agent Restart**:
   - When `grock-gateway` restarts (or an ACP child exits and reloads), `LoadSession` (`session/load`) resets `thought_level` (and potentially `model`/`mode`) to driver defaults and `refreshSessionConfig` previously overwrote `grock.db` with those defaults.
   - Fix: After `LoadSession`, compare saved per-session `configOptions` from `grock.db` against `init.ConfigOptions` and replay any mismatched values (`model` -> `thought_level` -> `mode` -> others) via `drv.SetConfigOption` before persisting the refreshed config.
2. **Add External Model Provider Quota Layer (Built-in Aliyun Bailian Token Plan + Extensible `data/quota-providers.json`)**:
   - Decouple external provider quotas from agent drivers (`M:N` relationship, e.g., Bailian Token Plan shared by both `codex` and `qoder`).
   - Built-in auto-discovered **阿里云百炼 Token Plan** provider invoking `/usr/local/bin/bl` (`bl usage token-plan --output json` + `bl token-plan harness-quota --output json`), linking `codex` and `qoder` automatically from local configs (`~/.codex/config.toml`, `~/.qoder/settings.json`).
   - Support optional `data/quota-providers.json` for custom CLI quota providers or disabling built-in providers.
   - Hide redundant empty "unsupported" driver cards (like Codex) when that driver is already linked to a provider quota card.
3. **Security**:
   - Add `".bailian": true` to `sensitiveDirSegments` in `gateway/internal/server/handlers_files.go` (+ test in `handlers_files_test.go`).
4. **Frontend Polish**:
   - Render Provider quota cards with warm accent (`--provider: #FB923C`) + linked agent badges (`CODEX`, `QODER`), monthly quota progress bar (`剩余 46%`, `已用 53.9% · 17 天后重置`), and a sleek collapsible `<details class="quota-extra">` for the 7 MCP harness tool quotas (`附赠 MCP 工具权益 · 7 项`).
   - De-duplicate AGY quota row descriptions when `resetAt` already renders a clean Chinese countdown (suppress redundant English `"You have used some of your..."` line so cards stay compact and crisp).

---

## 2. Backend Specification

### 2.1 Session Config Restoration on Reload (`gateway/internal/server/handlers.go` & `handlers_drivers.go`)
- Add helper on `*Server`:
  ```go
  func (s *Server) reloadAndRestoreSession(ctx context.Context, drv driver.AgentDriver, sess store.Session, skipConfigID string) (*driver.SessionInitResult, error)
  ```
  Behavior:
  1. Load the latest session record from `s.store.GetSession(ctx, sess.ID)` (fallback to `sess`) to read its persisted `Config` (`sessionConfig.ConfigOptions`).
  2. Extract desired `(configID -> currentValue)` pairs from the saved `ConfigOptions` JSON array.
  3. Call `init, err := drv.LoadSession(ctx, sess.NativeSessionID, sess.Cwd)`. If error, return error.
  4. Call `s.markNativeLoaded(sess.DriverID, sess.NativeSessionID)`.
  5. Parse `init.ConfigOptions` to check the driver's freshly loaded `currentValue` for each `configID`.
  6. Replay mismatched options in deterministic priority order:
     - First: `model` (because switching model in ACP agents can reset `thought_level`!).
     - Second: `thought_level` (or any id matching `thought`/`reason`).
     - Third: `mode`.
     - Remaining saved config IDs sorted alphabetically.
     - Skip any `configID` equal (case-insensitive) to `skipConfigID`, skip empty desired values, skip if already equal (case-insensitive) to the loaded `currentValue`, and skip if the desired `configID` is not present in `init.ConfigOptions` (unless `init.ConfigOptions` is empty).
     - For each mismatch, call `updated, serr := drv.SetConfigOption(ctx, sess.NativeSessionID, configID, desiredValue)`. If `serr == nil && hasConfigContent(updated)`, set `init.ConfigOptions = updated` and update the tracked current map; if `serr != nil`, log a warning and continue with the remaining options.
  7. Call `s.refreshSessionConfig(ctx, sess.ID, init)`.
  8. Return `init, nil`.
- Replace all 4 `drv.LoadSession` + `markNativeLoaded` + `refreshSessionConfig` blocks in `handlers.go`:
  - `runPrompt` initial load (`skipConfigID = ""`)
  - `runPrompt` retry load (`skipConfigID = ""`)
  - `handleConfig` initial load (`skipConfigID = req.ConfigID`)
  - `handleConfig` retry load (`skipConfigID = req.ConfigID`)
- Add unit tests in `gateway/internal/server/handlers_config_restore_test.go`:
  - Simulates a session whose DB `Config` has `model="gemini-4-neon"`, `thought_level="xhigh"`, `mode="yolo"`, while `drv.LoadSession` resets `thought_level` to `"high"`.
  - Verifies `runPrompt` replays `SetConfigOption("thought_level", "xhigh")` in proper order (`model` before `thought_level` if both differ) and keeps `xhigh` persisted in `store`!
  - Verifies `handleConfig` changing `mode` still restores `thought_level="xhigh"` without replaying `mode` before applying the user's new `mode`!

### 2.2 Extended Quota Data Model (`gateway/internal/driver/driver.go`)
Extend `driver.DriverQuota` (backward-compatible JSON fields):
```go
type DriverQuota struct {
	DriverID      string        `json:"driverId"`
	Kind          string        `json:"kind,omitempty"`          // "driver" | "provider"
	Name          string        `json:"name,omitempty"`
	LinkedDrivers []string      `json:"linkedDrivers,omitempty"` // e.g. ["codex", "qoder"]
	Supported     bool          `json:"supported"`
	Plan          string        `json:"plan,omitempty"`
	Account       string        `json:"account,omitempty"`
	FetchedAt     string        `json:"fetchedAt,omitempty"`
	Buckets       []QuotaBucket `json:"buckets,omitempty"`
	ExtraBuckets  []QuotaBucket `json:"extraBuckets,omitempty"`
	Error         string        `json:"error,omitempty"`
	Note          string        `json:"note,omitempty"`
}
```

### 2.3 External Provider Quota Discovery & Bailian Token Plan (`gateway/internal/server/quota_providers.go` + `quota_providers_test.go`)
- Define `quotaProviderSource` interface (`ID()`, `Name()`, `LinkedDrivers()`, `Query(ctx) (*driver.DriverQuota, error)`).
- Built-in **Bailian Token Plan** provider (`id: "bailian-token-plan"`, `name: "阿里云百炼 Token Plan"`, `kind: "provider"`):
  - Locate `bl` binary via `exec.LookPath("bl")` with fallback `/usr/local/bin/bl`.
  - Auto-detect linked drivers (read-only, graceful on missing files):
    - `~/.codex/config.toml`: if text contains `token-plan.` or `dashscope.aliyuncs.com` or `Token_Plan` → link `"codex"`.
    - `~/.qoder/settings.json`: if text contains `bailian/` or `-tp"` → link `"qoder"`.
  - Activate automatically when `bl` exists AND (`len(linked) > 0` OR `~/.bailian/config.json` exists).
  - Run two commands concurrently with `ctx` (inheriting `os.Environ()` + `BAILIAN_CALLER_TYPE=script` + `BAILIAN_CALLER_NAME=grock-gateway` + `NO_COLOR=1`):
    1. `<bl> usage token-plan --output json`:
       - Real verified JSON format:
         ```json
         {
           "per1MonthPercentage": 0.538534239875,
           "per1MonthResetTime": 1797523200000,
           "hasQuotaData": true
         }
         ```
       - Also support optional `per5HourPercentage`/`per5HourResetTime` and `per1WeekPercentage`/`per1WeekResetTime` if returned.
       - **CRITICAL SEMANTICS**: `per1MonthPercentage` is **USED fraction** (`0.5385` = `53.9% used`). Normalize defensively: if `val > 1`, divide by 100. Then `remainingFraction = clamp(1 - usedFraction, 0, 1)`.
       - `ResetAt`: convert unix milliseconds (> 0) to UTC RFC3339 (`time.UnixMilli(ms).UTC().Format(time.RFC3339)`).
       - `Detail`: `fmt.Sprintf("已用 %.1f%%", usedFraction*100)`.
       - Bucket label: `"月度配额"` (`window: "monthly"`), `"5 小时限额"` (`window: "5h"`), `"每周限额"` (`window: "weekly"`).
       - If command fails and stderr/stdout mentions `No console access token` or `bl auth login --console`, return a clean non-error note: `Note: "百炼 Console 未登录，请在服务器执行 bl auth login --console 后刷新"` (with `Supported: true`, `Error: ""`).
    2. `<bl> token-plan harness-quota --output json`:
       - Real verified JSON format:
         ```json
         {
           "generatedAt": 1795969272685,
           "items": [
             {
               "planCode": "tokenplan_harnesstool_image_generation",
               "title": "图像生成 MCP",
               "status": "issued",
               "quotaUnit": "张",
               "totalQuota": 20,
               "availableQuota": 20,
               "usedQuota": 0,
               "usedPercent": 0,
               "instanceEndTime": 1797609600000
             }
           ]
         }
         ```
       - Map each item into `ExtraBuckets` with `ID: item.PlanCode`, `Label: item.Title`, `Window: "tool"`, `Used: &used`, `Limit: &total`, `Remaining: &avail`, `RemainingFraction: &(avail/total)` (when `total > 0`), `Unit: item.QuotaUnit`, `ResetAt` from `instanceEndTime`.
       - Best-effort: if `harness-quota` fails while `usage token-plan` succeeds, still return the main monthly quota cleanly.
- Optional custom config file `<DataDir>/quota-providers.json` (if present):
  ```json
  {
    "disabled": ["bailian-token-plan"],
    "providers": [
      {
        "id": "my-provider",
        "name": "My Provider",
        "linkedDrivers": ["codex"],
        "command": ["/path/to/script.sh"]
      }
    ]
  }
  ```
  - Custom provider `command` outputs a JSON object matching `driver.DriverQuota` (with `buckets`, `plan`, `note`, etc.).
- Integration into `handlers_usage.go`:
  - `queryQuotas(ctx)` queries all registered `driver.QuotaProvider` drivers AND all active `quotaProviderSource` providers concurrently under the same 12s timeout + 60s cache!
  - If an unsupported driver (e.g. `codex` with `Supported == false`) appears in any returned provider's `LinkedDrivers`, omit that driver's empty unsupported placeholder card from `Quotas` so the panel shows only meaningful cards (AGY + Qoder + 百炼 Token Plan linked to CODEX/QODER).
  - `hasQuotaProviders()` and `placeholderQuotas()` include external providers too.
- Add unit tests in `gateway/internal/server/quota_providers_test.go` covering:
  - Parsing real `bl usage token-plan --output json` (`0.538534239875` -> remaining ~`0.4615`, reset time RFC3339, detail `"已用 53.9%"`).
  - Parsing real `bl token-plan harness-quota --output json` (7 items into `ExtraBuckets`).
  - Friendly note when `bl` reports missing console auth.
  - Detecting `codex` and `qoder` links from temp config files.
  - Hiding redundant unsupported `codex` card when covered by a provider's `linkedDrivers`.
  - Custom `quota-providers.json` loading and disabling built-ins.

### 2.4 Security (`gateway/internal/server/handlers_files.go` & `handlers_files_test.go`)
- Add `".bailian": true` to `sensitiveDirSegments` and add test coverage in `handlers_files_test.go`.

---

## 3. Frontend Specification (`gateway/web/app.js`, `app.css`, `web_test.go`)

- **Provider Quota Cards**:
  - In `renderQuotaCard(q)` (`app.js`):
    - Add `data-kind="provider"` (or `"driver"`) on `.quota-card`.
    - When `q.kind === 'provider'`, show a warm provider badge (`PROVIDER` or provider short badge) + full provider title (`q.name`) + mini linked agent chips (`CODEX`, `QODER`) using existing `.agent-badge` color styling!
    - For each bucket in `q.buckets`:
      - Support `window === 'monthly'` label (`月度配额`), `5h` (`5 小时限额`), `weekly` (`每周限额`).
      - **Clean AGY detail deduplication**: if `b.resetAt` is present and renders a Chinese countdown (`X 天 X 小时后重置`), skip rendering `b.detail` if `b.detail` starts with `"You have used "` (avoiding redundant English text under the Chinese countdown!). Keep short Chinese details like `"已用 53.9%"` combined cleanly on one subtle line (`已用 53.9% · 17 天 23 小时后重置`).
    - When `Array.isArray(q.extraBuckets) && q.extraBuckets.length > 0`:
      - Render a sleek collapsible `<details class="quota-extra">` with `<summary>附赠 MCP 工具权益 · N 项</summary>`, containing compact rows (`.quota-extra-row`) displaying `label` + `剩余 20 / 20 张` and a slim mini bar.
- **CSS (`gateway/web/app.css`)**:
  - Add `--provider: #FB923C;` and `.quota-card[data-kind="provider"]` warm amber-orange Obsidian Glass styling.
  - Style `.quota-linked`, `.quota-extra`, `.quota-extra-row`, `.quota-extra-bar` cleanly to match Obsidian Glass.
- **Tests (`gateway/web/web_test.go`)**:
  - Add assertions for `linkedDrivers`, `extraBuckets`, `quota-extra`, `--provider`, and keep all existing tests green!
