# Grock：多 Agent 移动直连网关（ACP + Gateway）与 Android 客户端架构设计规范

> **项目目录**：`~/grock`（`/root/grock`）  
> **技术选型**：Go（后端网关 + 内嵌 Mobile-First Web UI）+ SQLite WAL（纯 Go 免 CGO）+ 原生 Android App（Gradle + Android SDK，产出可安装 APK）  
> **核心目标**：让无电脑、仅持 Android 手机的用户随时随地直连云端 Linux 服务器上的 **Antigravity (`agy acp`)** 以及未来的多种编程 Agent（如 **Codex CLI**），完整覆盖 **M1（核心管道）+ M2（持久化/断线补推/审批推送/多 Agent）+ M3（移动端 UI + 可安装 Android APK）**。  
> **安全策略说明（验证阶段）**：根据当前需求，验证阶段网关默认监听 `0.0.0.0:8787` 对公开放、放行 CORS、Android 启用明文 HTTP (`usesCleartextTraffic=true`)；代码结构预留可选 `--token` 与鉴权中间件扩展点，后续一键收口。

---

## 1. 实测协议确认（Live Verified Wire Protocol）

在设计本规范前，已对本机 `agy`（Antigravity ACP Server v1.5.19）与 `codex`（codex-cli v0.172.0，DeepSeek 模型）进行了实机协议抓包确认。**所有实现必须严格遵循以下实测报文格式。**

### 1.1 Antigravity ACP（`agy acp`）实测报文规范

- **启动命令**：`agy acp --process-per-session --sandbox --log-file /tmp/grock-agy-acp.log`（`--sandbox` 可通过网关启动参数开关，默认开启）。
- **传输协议**：NDJSON（换行分隔 JSON-RPC 2.0）走子进程 `stdin` / `stdout`。
- **⚠️ 关键避坑 1（扫描缓冲区大小）**：`available_commands_update` 和大文件 Diff 单行可达数百 KB 甚至数 MB，Go 侧读取 `stdout` **严禁使用默认 64KB `bufio.Scanner`**，必须使用 `bufio.Reader.ReadBytes('\n')` 或至少 `16MB` 的 `Scanner.Buffer`。
- **⚠️ 关键避坑 2（JSON-RPC `id` 类型）**：实测 `agy acp` 发出的反向请求 `session/request_permission` 中 `"id"` 为**字符串 `"1"`**，而非数字！因此所有 JSON-RPC 结构体中的 `ID` 字段必须声明为 `json.RawMessage`，回复时原样回传。
- **⚠️ 关键避坑 3（`initialize` 能力声明）**：网关必须显式关闭客户端文件系统与终端委派，让 `agy acp` 直接使用自身在 Linux 上的工具：

#### (1) `initialize` 请求与实测响应
```json
// Gateway -> agy acp
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "initialize",
  "params": {
    "protocolVersion": 1,
    "clientInfo": { "name": "grock-gateway", "version": "1.0.0" },
    "clientCapabilities": {
      "fs": { "readTextFile": false, "writeTextFile": false },
      "terminal": false
    }
  }
}
```
实测响应能力（已验证）：
- `agentCapabilities.loadSession`: `true`
- `agentCapabilities.promptCapabilities`: `{"image": true, "audio": false, "embeddedContext": true}`
- `agentCapabilities.sessionCapabilities`: 支持 `resume`, `close`, `load`, `list`, `additionalDirectories`

#### (2) `session/new` 请求与实测响应
```json
// Gateway -> agy acp
{
  "jsonrpc": "2.0",
  "id": 2,
  "method": "session/new",
  "params": {
    "cwd": "/root/grock",
    "mcpServers": []
  }
}
```
实测响应包含：
- `sessionId` (`string`)
- `models`: `{"availableModels": [{"modelId": "...", "name": "..."}], "currentModelId": "..."}`
- `modes`: `{"currentModeId": "default", "availableModes": [{"id": "default|accept-edits|auto|plan", "name": "...", "description": "..."}]}`
- `configOptions`: `[{"id": "model|thought_level|mode", "name": "...", "category": "...", "type": "select", "currentValue": "...", "options": [...]}]`

#### (3) `session/prompt` 与 `session/cancel`
```json
// Gateway -> agy acp (发送用户输入，支持多模态文本/图片块)
{
  "jsonrpc": "2.0",
  "id": 3,
  "method": "session/prompt",
  "params": {
    "sessionId": "<sessionId>",
    "prompt": [
      { "type": "text", "text": "检查代码并运行测试" }
    ]
  }
}

// Gateway -> agy acp (中断正在进行的回合，Notification 无 id)
{
  "jsonrpc": "2.0",
  "method": "session/cancel",
  "params": { "sessionId": "<sessionId>" }
}
```
回合结束时返回对应 `id` 的 Result：
```json
{
  "jsonrpc": "2.0",
  "id": 3,
  "result": {
    "stopReason": "end_turn",
    "usage": {
      "inputTokens": 16500,
      "outputTokens": 121,
      "cachedReadTokens": 12206,
      "thoughtTokens": 54,
      "totalTokens": 28827
    }
  }
}
```

#### (4) `session/update` 实测通知事件
`params` 格式为 `{"sessionId": "...", "update": {"sessionUpdate": "<kind>", ...}}`：
- `agent_message_chunk`: `{"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "..."}}`
- `agent_thought_chunk`: `{"sessionUpdate": "agent_thought_chunk", "content": {"type": "text", "text": "..."}}`
- `tool_call`: `{"sessionUpdate": "tool_call", "toolCallId": "...", "name": "run_command", "args": {...}, "status": "in_progress", "kind": "execute", "title": "...", "rawInput": {...}}`
- `tool_call_update`: 同上，附带 `status`（`pending|in_progress|completed|failed`）、`rawOutput`、`content`
- `plan`: 计划步骤更新
- `session_info_update`: `{"sessionUpdate": "session_info_update", "title": "..."}`
- `usage_update`: `{"sessionUpdate": "usage_update", "used": 14482, "size": 1048576}`
- `available_commands_update`: 可选缓存，不必全量写入 SQLite 事件流（体积较大）

#### (5) `session/request_permission` 实测双向审批请求与响应
```json
// agy acp -> Gateway (反向 JSON-RPC Request，注意 id 可能是字符串!)
{
  "jsonrpc": "2.0",
  "id": "1",
  "method": "session/request_permission",
  "params": {
    "sessionId": "777b536d-...",
    "toolCall": {
      "sessionUpdate": "tool_call",
      "toolCallId": "call_...",
      "name": "run_command",
      "args": { "CommandLine": "echo PERM_TEST_OK" },
      "status": "pending",
      "kind": "execute",
      "title": "echo PERM_TEST_OK",
      "rawInput": { ... }
    },
    "options": [
      { "optionId": "allow", "name": "Allow", "kind": "allow_once" },
      { "optionId": "deny", "name": "Deny", "kind": "reject_once" }
    ]
  }
}

// Gateway -> agy acp (用户点击允许/拒绝后的标准响应)
{
  "jsonrpc": "2.0",
  "id": "1",
  "result": {
    "outcome": {
      "outcome": "selected",
      "optionId": "allow"
    }
  }
}

// 若用户取消或超时取消:
{
  "jsonrpc": "2.0",
  "id": "1",
  "result": {
    "outcome": { "outcome": "cancelled" }
  }
}
```

#### (6) `session/set_config_option`、`session/load`、`session/list`
- `session/set_config_option`: `params: {"sessionId": "...", "configId": "model|thought_level|mode", "value": "..."}` → 返回最新 `{"configOptions": [...]}`。
- `session/load`: `params: {"sessionId": "...", "cwd": "...", "mcpServers": []}`。
- `session/list`: `params: {}` → 返回 `{"sessions": [{"sessionId", "cwd", "title", "updatedAt"}]}`。

---

### 1.2 Codex CLI（`codex exec --json`）实测报文规范（第二 Agent 驱动）

为验证多 Agent 架构的真实可扩展性，网关同步内置 **`codex` 驱动**：
- **首轮启动**：`codex exec --skip-git-repo-check --json --dangerously-bypass-approvals-and-sandbox -C <cwd> <prompt>`（也可配置 `-s workspace-write`）。
- **多轮续聊**：`codex exec resume --skip-git-repo-check --json --dangerously-bypass-approvals-and-sandbox <thread_id> <prompt>`（在工作目录 `cwd` 下执行）。
- **实测 JSONL 输出事件**：
  - `{"type":"thread.started","thread_id":"01a22326-..."}` → 记录为 `nativeSessionId`
  - `{"type":"turn.started"}`
  - `{"type":"item.started"|"item.updated"|"item.completed","item":{"id":"...","type":"agent_message|reasoning|command_execution|file_change|mcp_tool_call",...}}`
  - `{"type":"turn.completed","usage":{...}}`
  - `{"type":"turn.failed"|"error",...}`
- **取消回合**：向 `codex` 子进程组（`-PGID`）发送 `SIGTERM`（超时 2s 补发 `SIGKILL`）。

---

## 2. 系统总体架构与多 Agent 抽象

```text
[Android 原生 APK (Grock) / 手机浏览器 PWA]
        │  HTTP REST + WebSocket (WSS/WS, 携带 lastSeq 断线补拉)
        ▼
[Go 有状态网关 grock-gateway (:8787, 0.0.0.0)]
  ├── server/        HTTP API + WebSocket Hub + //go:embed Mobile UI + /download/grock.apk
  ├── store/         SQLite (modernc.org/sqlite, WAL 模式, 会话/事件/审批/推送配置)
  ├── permission/    挂起权限审批状态机 + 超时自动取消 + Bark/ntfy/Webhook 推送器
  └── driver/        多 Agent 统一驱动层 (DriverRegistry)
        ├── agy/     AgyACPDriver  ──stdio JSON-RPC 2.0──► agy acp --process-per-session
        └── codex/   CodexDriver   ──JSONL subprocess────► codex exec / resume --json
```

### 2.1 多 Agent 统一接口 (`internal/driver/driver.go`)

所有具体 Agent（`agy`、`codex` 以及未来扩展的 `claude`、`qoder` 等）均实现同一套 `AgentDriver` 接口，向网关暴露统一语义事件（`UnifiedEvent`）：

```go
type DriverCapabilities struct {
    InteractivePermissions bool `json:"interactivePermissions"`
    SupportsCancel         bool `json:"supportsCancel"`
    SupportsResume         bool `json:"supportsResume"`
    SupportsImages         bool `json:"supportsImages"`
    SupportsConfigOptions  bool `json:"supportsConfigOptions"`
}

type DriverInfo struct {
    ID           string             `json:"id"`
    Name         string             `json:"name"`
    Protocol     string             `json:"protocol"`
    Available    bool               `json:"available"`
    Capabilities DriverCapabilities `json:"capabilities"`
}

type Attachment struct {
    Path     string `json:"path"`
    MimeType string `json:"mimeType"`
    Name     string `json:"name"`
}

type PromptInput struct {
    Text        string       `json:"text"`
    Attachments []Attachment `json:"attachments,omitempty"`
}

type SessionInitResult struct {
    NativeSessionID string          `json:"nativeSessionId"`
    Models          json.RawMessage `json:"models,omitempty"`
    Modes           json.RawMessage `json:"modes,omitempty"`
    ConfigOptions   json.RawMessage `json:"configOptions,omitempty"`
}

// Kind 取值:
// "text_delta", "thought_delta", "tool_call", "tool_update", "plan",
// "session_info", "usage", "permission_request", "turn_done", "error"
type UnifiedEvent struct {
    Kind    string          `json:"kind"`
    Payload json.RawMessage `json:"payload"`
}

type AgentDriver interface {
    Info() DriverInfo
    Start(ctx context.Context) error
    Stop() error
    NewSession(ctx context.Context, cwd string, opts map[string]any) (*SessionInitResult, error)
    LoadSession(ctx context.Context, nativeSessionID, cwd string) (*SessionInitResult, error)
    Prompt(ctx context.Context, nativeSessionID string, cwd string, input PromptInput, emit func(UnifiedEvent)) error
    Cancel(ctx context.Context, nativeSessionID string) error
    SetConfigOption(ctx context.Context, nativeSessionID, configID, value string) (json.RawMessage, error)
    RespondPermission(ctx context.Context, nativeSessionID string, rpcID json.RawMessage, optionID string, cancelled bool) error
}
```

### 2.2 环境变量与代理继承要求
云端环境通过 `/etc/profile.d/proxy.sh` 配置本地分流代理（`127.0.0.1:10808`），网关拉起 `agy` 与 `codex` 子进程时必须继承当前进程完整环境变量（含 `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY`/`NO_PROXY`/`HOME`/`PATH`），保证子进程可稳定访问远端模型 API。启动脚本应自动加载 `/etc/profile.d/proxy.sh`。

---

## 3. 分阶段里程碑需求（M1 + M2 + M3 全量实现）

### 3.1 M1：核心网关与协议打通
1. **ACP 客户端 (`internal/acp`)**：
   - 启动 `agy acp --process-per-session`（根据配置附带 `--sandbox` 和 `--log-file`），设置 `SysProcAttr{Setpgid: true}`。
   - 读写分离：独立读取 goroutine 解析 NDJSON，互斥锁保护 `stdin` 写入；支持大行（>= 16MB）；按 `json.RawMessage` 关联请求与响应；将 `session/update` 与 `session/request_permission` 回调给上层。
   - 进程守护：子进程意外退出时自动标记相关待审批单失效并在下次请求或退避后自动重启 + 重新 `initialize`。
2. **Agy 驱动 (`internal/driver/agy`)**：
   - 完整实现 `NewSession`、`LoadSession`、`Prompt`、`Cancel`、`SetConfigOption`、`RespondPermission`。
   - 图片附件支持：读取上传图片 base64 编码，按 ACP `image` content block 格式发送（若非图片则注入文件路径提示）。
   - `Prompt` 并发保护：同一会话同一时间仅允许一个 in-flight turn。
3. **HTTP + WebSocket 入口 (`internal/server`)**：
   - 默认监听 `0.0.0.0:8787`，开启全量 CORS，预留可选 `--token` 鉴权（空字符串时直接放行，方便公网验证）。

### 3.2 M2：有状态持久化、弱网重连、审批推送与多 Agent
1. **SQLite 持久层 (`internal/store`)**：
   - 使用纯 Go 驱动 `modernc.org/sqlite`（无需 CGO），数据库路径默认 `/root/grock/data/grock.db`，开启 `WAL` 与 `busy_timeout=5000`。
   - 数据表：
     - `sessions(id TEXT PK, driver_id TEXT, native_session_id TEXT, cwd TEXT, title TEXT, status TEXT, config_json TEXT, last_seq INTEGER, created_at TEXT, updated_at TEXT)`
     - `session_events(session_id TEXT, seq INTEGER, kind TEXT, payload_json TEXT, created_at TEXT, PRIMARY KEY(session_id, seq))`
     - `pending_permissions(req_id TEXT PK, session_id TEXT, rpc_id_json TEXT, title TEXT, tool_json TEXT, options_json TEXT, status TEXT, decision TEXT, created_at TEXT, expires_at TEXT)`
     - `kv_settings(key TEXT PK, value TEXT, updated_at TEXT)`（保存推送配置如 Bark/ntfy/Webhook URL）
     - `audit_logs(id INTEGER PK AUTOINCREMENT, session_id TEXT, action TEXT, detail_json TEXT, created_at TEXT)`
   - **流式聚合落盘（Coalescing）**：WebSocket 立即推送实时 `delta` 帧；SQLite 侧合并连续的 `text_delta` / `thought_delta`（每 200ms 或 512B 或遇到非 delta 事件时落盘一次并分配递增 `seq`），避免高频写盘锁库。
2. **断线重连与增量补推**：
   - 客户端连接 `WS /ws?sessionId=<id>&lastSeq=<N>` 时，网关立刻按顺序补发：
     1. 当前会话状态快照 `session_state`（含 `status`、`configOptions`、`lastSeq`）
     2. 所有 `seq > lastSeq` 的历史持久化事件
     3. 当前所有 `status='pending'` 的未决权限审批卡片
     4. 随后接入实时事件广播流。
   - 服务端每 25s 发送 ping / 处理客户端 `ping` 返回 `pong`。
3. **权限审批中心与推送 (`internal/permission`)**：
   - 收到 `permission_request` 后写入 `pending_permissions`，分配唯一 `reqId`，向会话在线 WS 广播。
   - 若会话无在线连接（或 15s 未响应），异步调用配置的推送通道（支持 **Bark URL**、**ntfy Topic URL**、**通用 JSON Webhook**）。
   - 超时保护（默认 10 分钟）：超时自动调用 `RespondPermission(..., cancelled=true)` 并更新状态为 `expired`，写入 `audit_logs`。
   - 幂等决议：重复审批返回已处理结果，不二次回写 ACP。
4. **第二 Agent 驱动：Codex CLI (`internal/driver/codex`)**：
   - 实现完整 `AgentDriver` 接口，支持在新建会话时选择 `codex`（DeepSeek 模型）！
   - 首轮运行 `codex exec --skip-git-repo-check --json ...`，解析 `thread.started` 绑定 `nativeSessionId`；后续轮次运行 `codex exec resume --skip-git-repo-check --json <thread_id> ...`。
   - 将 Codex 的 `agent_message`、`reasoning`、`command_execution`、`file_change` 等事件统一转换为 `UnifiedEvent` 流式推送给手机端，与 `agy` 共享同一套 UI 和 SQLite 事件历史！
5. **完整 REST API 清单**：
   - `GET /api/health` — 返回服务状态、版本、当前时间、已注册驱动摘要
   - `GET /api/drivers` — 返回所有驱动详情与能力矩阵
   - `GET /api/workspaces?dir=/root` — 列出指定目录下的子目录（便于手机点选项目路径）
   - `GET /api/sessions` — 返回会话列表（按 `updated_at DESC` 排序，附带 `pendingPermissionCount`）
   - `POST /api/sessions` — 新建会话 `{driverId, cwd, title}`
   - `GET /api/sessions/{id}` — 获取单会话详情与待审批列表
   - `DELETE /api/sessions/{id}` — 删除会话及历史记录
   - `GET /api/sessions/{id}/events?afterSeq=0&limit=500` — 拉取事件流
   - `POST /api/sessions/{id}/prompt` — HTTP 方式提交 prompt（支持无 WS 场景）
   - `POST /api/sessions/{id}/cancel` — 取消当前运行回合
   - `POST /api/sessions/{id}/config` — 调整配置 `{configId, value}`（如切换模型、思考等级、执行模式）
   - `POST /api/sessions/{id}/uploads` — Multipart 上传图片/文件（单文件 <= 15MB），返回附件元数据
   - `GET /api/permissions` — 列出全局所有 `pending` 权限请求（供 Android 后台通知服务轮询/展示）
   - `POST /api/permissions/{reqId}/decide` — 审批决议 `{optionId, cancelled}`
   - `GET /api/settings/push` & `PUT /api/settings/push` — 读取/更新推送配置（Bark/ntfy/Webhook）
   - `GET /download/grock.apk` — 若 `/root/grock/dist/grock-android.apk` 存在，直接提供手机浏览器一键下载！

### 3.3 M3：Mobile-First Web UI + 原生 Android 可安装 APK

#### A. 内嵌 Mobile-First Web UI (`gateway/web/`)
- 使用 Go `//go:embed` 直接打包进 `grock-gateway` 单二进制，同时支持 PWA（`manifest.json` + SVG/PNG 图标）。
- **零复杂构建依赖**：采用原生 HTML5 + 现代 CSS3（深色极客主题，专为 6 寸触屏优化）+ 模块化 Vanilla JS（无需 webpack/vite 即可直接运行和秒级调试）。
- **核心界面能力**：
  1. **侧边抽屉（会话管理）**：会话列表（显示 Agent 标签 `AGY` / `CODEX`、运行中呼吸灯、待审批红色角标）、新建会话弹窗（选择 Agent、浏览选择工作目录 `cwd`、自定义标题）、删除会话。
  2. **顶部导航栏**：当前会话标题、连接状态灯、点击展开 **模型/模式/思考等级切换面板**（动态渲染 ACP `configOptions`）、**推送设置弹窗**、**Android 原生服务器设置入口**（在 APK 内可见）。
  3. **对话消息区**：
     - 流式 Markdown 渲染（标题、列表、表格、加粗、行内代码、围栏代码块 + 一键复制按钮）。
     - 可折叠 **Thinking 思考过程** 区块。
     - **工具调用卡片**（显示工具名、命令/文件名、状态图标、点击展开完整参数与输出/Diff）。
     - **Plan 计划进度卡片**。
     - **醒目琥珀色权限审批卡片**：展示完整命令/操作摘要与大号触控按钮（`Allow` / `Deny` 等来自 ACP `options`），点完实时回显审批结果。
  4. **底部输入栏**：自适应多行输入框、图片上传按钮、语音输入按钮（优先调用 Android `window.GrockNative.startVoiceInput()`，浏览器回退 Web Speech API）、发送 / 停止（`cancel`）动态切换按钮。
  5. **弱网韧性**：WebSocket 指数退避自动重连 + 切回前台 (`visibilitychange`) 立即校验并按 `lastSeq` 增量拉取 + 断线横幅提示。

#### B. 原生 Android 客户端 (`android/`)
- **工程形态**：标准 Gradle Android 工程（纯 Java + Android SDK 34，兼容 JDK 17，无需重型 Kotlin/Flutter 依赖，编译快且极稳定），包名 `com.grock.mobile`，应用名 **Grock**，`minSdk 26`，`targetSdk 34`。
- **关键原生能力**：
  1. **明文 HTTP 支持**：`AndroidManifest.xml` 配置 `android:usesCleartextTraffic="true"` 与 `INTERNET`、`POST_NOTIFICATIONS`、`FOREGROUND_SERVICE`、`FOREGROUND_SERVICE_DATA_SYNC`、`VIBRATE` 权限，确保直连公网 HTTP IP:8787 畅通无阻。
  2. **原生服务器配置页 (`SettingsActivity`)**：
     - 默认预置服务器地址 `http://<your-server-ip>:8787`（用户可随时修改并持久化在 `SharedPreferences`）。
     - 内置「测试连接」按钮，原生发起 `GET /api/health` 显示服务器延迟与可用 Agent 列表（`agy` / `codex`）。
     - 独立开关：是否启用后台常驻通知监控。
  3. **主界面 (`MainActivity`)**：
     - 原生顶部状态/快捷切换条（可隐藏或集成工具栏按钮直达服务器设置）+ 全屏配置完善的 `WebView`（开启 JS、DOM Storage、Cookie、WebSocket、文件选择器 `onShowFileChooser` 支持选图上传）。
     - 注入原生桥接对象 `window.GrockNative`：
       - `openSettings()`：打开原生服务器设置页
       - `getServerUrl()`：返回当前配置的服务器地址
       - `startVoiceInput()`：拉起 Android 原生 `RecognizerIntent` 语音识别，并将识别文本回调给 `window.__grockOnVoiceResult(text)`
       - `vibrate(ms)` / `copyText(text)`
       - `notifyLocal(title, body, sessionId)`：触发原生系统通知
     - 连接失败/断网时展示友好的原生错误页，提供「重试」和「修改服务器地址」按钮。
     - 正确处理系统返回键与深链（点击通知直达对应 `sessionId`）。
  4. **原生后台权限审批通知服务 (`MonitorService`)**：
     - 轻量级 Android 前台服务（带静默常驻状态栏提示），后台每 8 秒轮询一次 `{serverUrl}/api/permissions` 与会话状态。
     - 发现新的待审批权限请求（`pending`）或会话从 `running` 变为 `idle` 时，立即弹出高优先级 Android 通知（震动 + 铃声），点击通知直接唤起 `MainActivity` 并跳转到对应会话审批！
  5. **打包与签名**：
     - 生成标准签名 APK 至 `/root/grock/dist/grock-android.apk`，并通过 `apksigner verify` 校验 V1/V2/V3 签名完整有效。

---

## 4. 目录结构与交付产物清单

```text
/root/grock/
├── DESIGN.md                      # 本文档（架构与协议设计规范）
├── gateway/                       # Go 网关源码（由 Codex 编写）
│   ├── go.mod
│   ├── go.sum
│   ├── cmd/grock-gateway/main.go
│   ├── internal/
│   │   ├── config/
│   │   ├── acp/
│   │   ├── driver/
│   │   │   ├── driver.go
│   │   │   ├── registry.go
│   │   │   ├── agy/
│   │   │   └── codex/
│   │   ├── store/
│   │   ├── permission/
│   │   └── server/
│   └── web/                       # 内嵌 Mobile-First Web UI / PWA
├── android/                       # 原生 Android Gradle 工程（由 Codex 编写）
│   ├── settings.gradle
│   ├── build.gradle
│   ├── gradle.properties
│   └── app/
│       ├── build.gradle
│       └── src/main/...
├── scripts/
│   ├── build-all.sh               # 一键编译 Go 网关 + Android APK 到 dist/
│   ├── run-gateway.sh             # 启动网关脚本（自动加载 proxy.sh）
│   └── grock-gateway.service      # systemd 常驻服务模板
├── data/                          # 运行时 SQLite 数据与上传附件
└── dist/
    ├── grock-gateway              # 编译产物：Linux amd64 可执行二进制
    └── grock-android.apk          # 编译产物：已签名的可安装 Android APK
```

---

## 5. 验收测试标准（审核验证清单）

所有代码由本机 **Codex (DeepSeek)** 实现，架构师负责逐阶段审核与实机验证：
1. **单元测试与编译**：`go test ./...` 全部通过；`go build` 产出无 CGO 单二进制。
2. **M1 实机 ACP 验收**：启动网关 → `POST /api/sessions` (`driverId: "agy"`) → WebSocket 发送触发 `run_command` 的 prompt → 捕获真实 `permission_request` → 调用决议接口回复 `allow` → 验证命令执行成功并返回 `turn_done`。
3. **M2 实机持久化与多 Agent 验收**：
   - 模拟断线重连携带 `lastSeq`，验证精准补推遗漏事件且不重复；
   - 创建 `driverId: "codex"` 会话并连续发 2 轮对话，验证 `codex exec` + `resume` 上下文记忆正常；
   - 验证 `session/cancel` 与 `POST /api/sessions/{id}/config` 切换模型/模式生效；
   - 验证离线审批触发 Webhook 推送回调。
4. **M3 端到端与 APK 验收**：
   - 验证内嵌 Web UI 与 `/download/grock.apk` 正常可访问；
   - Gradle 成功编出 `grock-android.apk`，`apksigner verify` 通过，`aapt2 dump badging` 确认包名、minSdk/targetSdk、权限、`usesCleartextTraffic` 与主 Activity 完整正确。
