# Grock Qoder CLI (ACP) Integration Spec

## 1. Goal

Add first-class support for Qoder CLI (`qodercli --acp`, verified live on `1.1.101`) as a third agent driver (`id: "qoder"`) alongside `agy` and `codex`, reusing Grock's existing ACP JSON-RPC 2.0 transport (`gateway/internal/acp`) and ACP driver implementation (`gateway/internal/driver/agy`).

### Verified Live Wire Facts (`qodercli --acp`, version `1.1.101`)
- Binary location on this host: `/root/.local/bin/qodercli` (not in default `systemd` `PATH`).
- Startup command: `qodercli --acp` (no `acp` subcommand, no `--process-per-session`, no `--sandbox`).
- `initialize` returns `protocolVersion: 1`, `agentCapabilities.loadSession: true`, `promptCapabilities.image: true`, `sessionCapabilities.{list,load,delete,close,fork,resume}`.
- `session/new` returns `sessionId`, `modes`, `models` (19 models including custom Bailian models), and `configOptions` with two select groups:
  - `id: "mode"` (`default`, `acceptEdits`, `auto`, `dontAsk`, `yolo` — **native YOLO**, no virtual gateway override needed).
  - `id: "model"` (19 models).
- `session/set_config_option` works for both `mode` and `model` and returns updated `configOptions`.
- `session/list` with `{}` returns native Qoder sessions (`sessionId`, `cwd`, `title`, `updatedAt`).
- `session/load` replays `user_message_chunk` + `agent_message_chunk` notifications and returns `modes`, `models`, `configOptions`.
- `session/delete` with `{"sessionId": "..."}` deletes a session cleanly (`result: {}`).
- `available_commands_update` pushes slash commands immediately after `session/new`.
- `session/request_permission` supports interactive approval cards.

---

## 2. Backend Changes

### 2.1 Configuration (`gateway/internal/config/config.go` & `config_test.go`)
- Add:
  - `DefaultQoderBin = "qodercli"`
  - `EnvQoderBin = "GROCK_QODER_BIN"`
  - `Config.QoderBin string`
  - Flag `--qoder-bin`
- Add helper `ResolveQoderBin(configured string) string` (or handle inside `qoder` driver / `config.go`):
  - If `configured` is an absolute/relative path containing `/` or resolves via `exec.LookPath(configured)`, use it.
  - Otherwise, if `configured == ""` or `configured == "qodercli"`, check `$HOME/.local/bin/qodercli` (when executable) as a fallback so `systemd` services with minimal `PATH` automatically find `/root/.local/bin/qodercli`.
- Keep existing `config_test.go` passing and add tests for `GROCK_QODER_BIN` / `--qoder-bin`.

### 2.2 Parameterize Shared ACP Driver (`gateway/internal/driver/agy/driver.go`)
Rather than duplicating 1,380 lines of `agy/driver.go`, generalize `agy.Config` with backward-compatible defaults so `agy.New(...)` keeps 100% existing behavior while `qoder` wraps/reuses it cleanly:
- Add optional fields to `agy.Config`:
  - `ID string` (default `"agy"`)
  - `Name string` (default `"Antigravity (agy acp)"`)
  - `Command []string` (when non-empty, passed to `acp.Options.Command` instead of `agy acp --process-per-session ...`)
  - `NativeYOLO bool` (default `false` for AGY; when `true`, disable gateway-side virtual YOLO decoration, `yolo -> auto` rewrite, `StatePath` persistence, and gateway-side auto-approval — pass `mode=yolo` straight through to the ACP agent!)
  - `SupportsDeleteSession bool` (when `true`, `DeleteNativeSession(ctx, nativeSessionID)` invokes ACP `session/delete`)
- Ensure `Info()` uses `cfg.ID`, `cfg.Name`, and checks availability using `cfg.Command[0]` when `len(cfg.Command) > 0` else `cfg.Bin`.
- Ensure `DecorateConfigOptions(raw)` is a no-op (returns `raw` unchanged) when `cfg.NativeYOLO == true`.
- Ensure error/log prefixes use `d.cfg.ID` instead of hardcoded `"agy"` where appropriate (without breaking any existing `agy/driver_test.go` assertions).
- Add method on `*agy.Driver`:
  ```go
  func (d *Driver) DeleteNativeSession(ctx context.Context, nativeSessionID string) error
  ```
  When `!d.cfg.SupportsDeleteSession`, return `driver.ErrUnsupported`. Otherwise call `session/delete` with `{"sessionId": nativeSessionID}` and remove `nativeSessionID` from `d.sessions`.

### 2.3 Optional Driver Interface (`gateway/internal/driver/driver.go`)
- Add optional interface:
  ```go
  // NativeSessionDeleter is an optional driver capability used to clean up
  // temporary native sessions created while probing configOptions.
  type NativeSessionDeleter interface {
      DeleteNativeSession(ctx context.Context, nativeSessionID string) error
  }
  ```
- In `gateway/internal/server/handlers_drivers.go` inside `probeDriverConfig`:
  - When falling back to `drv.NewSession(probeCtx, s.cfg.AllowedRoot, nil)` to read `configOptions`, if `drv` implements `driver.NativeSessionDeleter`, call `deleter.DeleteNativeSession(probeCtx, init.NativeSessionID)` (best-effort, logging errors) so probing does not leave empty conversations behind in Qoder!

### 2.4 Qoder Driver Package (`gateway/internal/driver/qoder/driver.go` & `driver_test.go`)
- Create package `gateway/internal/driver/qoder`:
  - `Config`: `Bin string`, `Env []string`, `AllowedRoot string`, `MaxImageBytes int64`, `Logger *log.Logger`, `ClientName string`, `ClientVersion string`.
  - `ResolveBin(bin string) string`: checks explicit path, `exec.LookPath`, and `$HOME/.local/bin/qodercli`.
  - `New(cfg Config) *Driver`: embeds `*agy.Driver` configured with:
    - `ID: "qoder"`
    - `Name: "Qoder CLI (qodercli --acp)"`
    - `Bin: resolvedBin`
    - `Command: []string{resolvedBin, "--acp"}`
    - `NativeYOLO: true`
    - `SupportsDeleteSession: true`
    - `AllowedRoot`, `Env`, `MaxImageBytes`, `Logger`, `ClientName`, `ClientVersion` forwarded cleanly.
  - Because `*agy.Driver` is embedded, `*qoder.Driver` automatically satisfies `driver.AgentDriver`, `driver.NativeSessionLister`, `driver.SessionImporter`, `driver.SessionCommandsProvider`, and `driver.NativeSessionDeleter`!
  - Note: Do NOT implement/expose virtual YOLO decoration for Qoder (`DecorateConfigOptions` returns raw untouched).
- Write thorough unit tests in `gateway/internal/driver/qoder/driver_test.go` using a mock ACP stdio script/fake server (similar to `acp/client_test.go` or `agy/driver_test.go`):
  1. `Info()` returns `ID: "qoder"`, `Protocol: "acp-jsonrpc2-stdio"`, all capabilities true.
  2. `NewSession` returns Qoder's 5 native modes (`default`, `acceptEdits`, `auto`, `dontAsk`, `yolo`) and models untouched (no duplicate `yolo`).
  3. `SetConfigOption(sid, "mode", "yolo")` sends `"yolo"` verbatim to ACP (NOT rewritten to `"auto"`).
  4. `SetConfigOption(sid, "model", "fast")` updates config cleanly.
  5. `Prompt` streams `text_delta`, `thought_delta`, `tool_call`, `tool_update`, `turn_done`, and handles `session/request_permission` interactively (NOT auto-approved by gateway when `mode=yolo` wasn't virtual).
  6. `ListNativeSessions` & `ImportSession` replay `user_msg_delta` and `text_delta`.
  7. `DeleteNativeSession` calls `session/delete` cleanly.
  8. `ResolveBin` finds `$HOME/.local/bin/qodercli` fallback when `PATH` is empty.

### 2.5 Register Qoder Driver in Main (`gateway/cmd/grock-gateway/main.go`)
- Instantiate `qoderDriver := qoder.New(...)` with `cfg.QoderBin`, `cfg.AllowedRoot`, `logger`, `ClientName: "grock-gateway"`, `ClientVersion: server.Version`.
- Register `qoderDriver` into `registry` alongside `agy` and `codex`. (Just like `agy` and `codex`, registration is lazy — no child process is spawned at boot, and `Available` reflects whether the binary exists.)

### 2.6 Security Hardening (`gateway/internal/server/handlers_files.go` & `handlers_files_test.go`)
- Add `".qoder": true` and `".qodersec": true` to `sensitiveDirSegments` in `gateway/internal/server/handlers_files.go` so `/root/.qoder/.auth` and any Qoder credentials cannot be browsed or downloaded via `/api/files*` or `/api/workspaces`.
- Add test coverage in `handlers_files_test.go` verifying `.qoder` and `.qodersec` return `403`.

---

## 3. Frontend Changes (`gateway/web/app.js`, `gateway/web/app.css`, `gateway/web/web_test.go`)

### 3.1 Driver Label, Badge & Theme Color
- `gateway/web/app.css`:
  - Add `--qoder: #38BDF8;` to `:root`.
  - Add `.s-agent.qoder { color: var(--qoder); }`.
  - Add `.agent-badge.qoder { color: var(--qoder); background: rgba(56, 189, 248, 0.12); border-color: rgba(56, 189, 248, 0.3); }`.
  - Add `.driver-option.qoder .dot { color: var(--qoder); }`.
- `gateway/web/app.js`:
  - `agentLabel(driverId)`: return `'CODEX'` for `'codex'`, `'QODER'` for `'qoder'`, `'AGY'` for `'agy'` (or uppercase fallback).
  - `driverList()`: include `{ id: 'qoder', name: 'Qoder CLI', available: true }` in the fallback list.
  - `renderWelcomeDrivers()`: use `agentLabel(id)` instead of `id === 'codex' ? 'CODEX' : 'AGY'`.
  - `renderHeader()`: toggle both `.codex` and `.qoder` classes on `dom.agentBadge` (e.g. `const d = String(s.driverId || '').toLowerCase(); dom.agentBadge.classList.toggle('codex', d === 'codex'); dom.agentBadge.classList.toggle('qoder', d === 'qoder');`).
  - Sidebar session list badge: verify `.s-agent` class already applies `s.driverId.toLowerCase()` so `.s-agent.qoder` lights up in sky blue.

### 3.2 Qoder Modes & Config Chips
- In `MODE_META` (`gateway/web/app.js`):
  - Add `'acceptedits': { label: '改文件', desc: '自动批准编辑类工具' }`
  - Add `'dontask': { label: '拒绝', desc: '不询问，直接拒绝需审批操作' }`
- Add `QODER_MODES` fallback preset array (matching Qoder's 5 native modes: `default`, `acceptEdits`, `auto`, `dontAsk`, `yolo`).
- Update `configGroups()` and `presetGroups(driverId)`:
  - Only call `ensureYoloModeChoice(groups)` for `agy` (since `qoder` already returns native `yolo`, and `codex` doesn't use AGY virtual YOLO).
  - For `presetGroups('qoder')` fallback (before first probe), return `model` and `mode` (using `QODER_MODES`), without a dummy `thought_level` group.
- Update `renderChips()`:
  - Hide `dom.thoughtChip` (`dom.thoughtChip.hidden = !tg || !tg.choices || !tg.choices.length`) when the active session/driver has no `thought_level` config group (e.g. Qoder), and keep it visible for AGY & Codex!
  - `dom.modeChip` continues to toggle `.yolo` whenever current mode is `'yolo'` (so Qoder native `yolo` gets the same amber YOLO badge!).

### 3.3 Native Session Import Sheet (`openImportSessions`)
- Currently `openImportSessions()` hardcodes `const driverId = 'agy'`.
- Upgrade `openImportSessions(initialDriverId)` to support switching between drivers that support native session import (`AGY` and `Qoder`):
  - Default tab: if current session or `state.newDriver` is `'qoder'`, default to `'qoder'`, otherwise `'agy'`.
  - Render a compact segmented selector (`AGY` | `QODER`) at the top of the import sheet so the user can import either AGY or Qoder native server sessions with one tap.
  - Keep existing behavior intact for AGY sessions.

### 3.4 Frontend Tests (`gateway/web/web_test.go`)
- Add assertions checking `app.js` / `app.css` contain Qoder driver badge/styles (`--qoder`, `.agent-badge.qoder`, `QODER`, `acceptedits`, `dontask`, and multi-driver import support).

---

## 4. Verification Checklist

1. `cd /root/grock/gateway && go test -race -count=1 ./...` — all packages pass (including new `internal/driver/qoder` tests).
2. `cd /root/grock/gateway && go vet ./...` — zero warnings.
3. Live staging binary on temporary port:
   - `GET /api/drivers` includes `qoder` with `available: true` and all 5 capabilities `true`.
   - `GET /api/drivers/qoder/config-options?probe=1` returns Qoder's 19 models and 5 modes (`default`, `acceptEdits`, `auto`, `dontAsk`, `yolo`), and leaves no leftover empty conversation.
   - `GET /api/drivers/qoder/native-sessions` returns Qoder's native sessions.
   - `GET /api/files/list?path=/root/.qoder` and `/root/.qodersec` return `403`.
   - Create a real Qoder session, toggle `mode` to `yolo` and back, send a lightweight prompt, verify streaming `text_delta` + `turn_done`, then delete the test session cleanly.
   - Playwright 390×844 mobile viewport check: Qoder driver option visible on welcome screen, selecting Qoder hides `thoughtChip`, shows Qoder models/modes, zero console/page errors, zero horizontal overflow.
