# Grock v2.2.0 架构加固与体验升级规范

> **协作分工**：本规范由 AGy 编写并已通过实机 `agy acp` 协议探测核验；全部代码由 Codex 实现，随后由 AGy 进行代码审查、自动化回归与实机验收。
> **范围说明**：不包含 Tailscale Serve / 域名 + Caddy TLS 改造（后续另行安排）；其余安全、稳定性、Bug 修复与高频体验功能全部纳入本版本。
> **版本升级**：Go 网关 `server.Version` 升级为 `"2.2.0"`，Android `versionCode` 升级为 `3`、`versionName` 升级为 `"2.2.0"`（继续使用现有 `grock-release.jks` 签名，支持覆盖安装）。

---

## 一、后端改造规范（`gateway/`）

### 1.1 文件与目录 API 安全加固（`gateway/internal/server/handlers_files.go` & `handlers_m2.go`）
1. **敏感路径黑名单升级**（对 `handleFileRaw`、`handleFilePreview`、`handleFileTree`、`handleWorkspaces` 统一生效）：
   - 保持 `--allowed-root /root` 不变，但新增 `isSensitivePath(path string) bool`（取代仅查文件名的 `isSecretFileName`）：
     - **敏感目录名**（路径中任意分段命中即拒绝，大小写不敏感）：`.ssh`、`.gnupg`、`.aws`、`.kube`、`.gemini`、`.codex`。
     - **敏感文件名 / 后缀**（basename 命中即拒绝，大小写不敏感）：
       - 精确名：`.env`、`gateway.env`、`grock.env`、`id_rsa`、`id_ed25519`、`id_ecdsa`、`id_dsa`、`authorized_keys`、`credentials.json`、`auth.json`、`grock.db`、`grock.db-wal`、`grock.db-shm`、`codex-session-config.json`。
       - 前缀/后缀：`*.env`、`.env.*`、`*.jks`、`*.keystore`、`*.p12`、`*.pfx`、`*.pem`、`*.key`。
   - `resolveUserFile` 命中黑名单一律返回 `403 Forbidden`（`errFileForbidden`）。
   - `handleFileTree` 与 `handleWorkspaces` 遍历目录时跳过所有 `isSensitivePath` 条目，且若请求的 `dir` 本身落入敏感目录（如 `dir=/root/.ssh`），直接返回 `403 Forbidden`。
2. **`/api/files/raw` 同源 XSS 防护**：
   - 当请求的文件扩展名为 `.html`、`.htm`、`.xhtml`、`.svg`、`.xml` 时，始终设置响应头：
     - `Content-Security-Policy: sandbox`
   - 当扩展名为 `.html`、`.htm`、`.xhtml` 时，即使请求未带 `download=1`，也强制设置 `Content-Disposition: attachment; filename="..."`，防止同源执行页面脚本读取 `localStorage`。
   - `.svg` 仍允许内联用于 `<img>` 标签渲染，但必须带 `Content-Security-Policy: sandbox` 和 `X-Content-Type-Options: nosniff`。

### 1.2 WebSocket 长会话回放防断连 + 历史事件反向分页（`gateway/internal/server/ws.go`、`handlers_m2.go`、`store/`）
1. **解决 >512 事件必踢断连接问题（`ws.go`）**：
   - 将 `wsConn.send` 缓冲容量由 `512` 提升至 `2048`。
   - **重构 `handleWS` 回放与订阅流程**，确保海量历史回放既不丢失/乱序实时帧，也绝不会因队列满触发 `c.close()`，且不长时间霸占 `stream.mu` 锁：
     - 新增按连接区分的 `backfilling` 状态或 `enqueueBlocking(ctx, data, timeout)` 机制：
       1. 持 `stream.mu` 锁：`s.flushLocked(sessionID, stream)`，读取 `sess` 与 `pending`，记录 `snapshotSeq := sess.LastSeq`，将连接 `c` 标记为 `backfilling = true` 并注册到 `stream.clients`（处于 `backfilling` 状态时，`broadcastLocked` 将实时帧追加到该连接的临时切片 `c.pendingLive` 而不直接写 `c.send`）。
       2. 释放 `stream.mu` 锁：先通过阻塞带超时（如 15s）的 `sendFrameBlocking` 发送 `session_state`，再分页读取 `seq > lastSeq && seq <= snapshotSeq` 的历史事件逐条阻塞发送（连接关闭或超时则中止）。
       3. 重新获取 `stream.mu` 锁：将 `c.pendingLive` 中所有实时帧（对带 `Seq > 0` 的帧去重跳过 `Seq <= snapshotSeq`）依次推入 `c.send`，清空 `c.pendingLive` 并设 `c.backfilling = false`，释放锁进入正常 readLoop。
     - 这样即使会话有 3,000+ 条历史事件、客户端慢速消费，也能完整平滑回放，零断连、零丢帧、零乱序，且不影响同一会话或其他会话的实时广播。
2. **`GET /api/sessions/{id}/events` 支持尾部加载与向前分页**：
   - 保持现有 `?afterSeq=<N>&limit=<M>` 行为 100% 向后兼容。
   - 新增两个可选查询参数：
     - `tail=1`（或 `beforeSeq=<N>`）：
       - 在 `store.Store` 中新增 `ListEventsBefore(ctx, sessionID string, beforeSeq uint64, limit int) ([]Event, bool, error)`（若 `beforeSeq == 0` 表示从最新往前取 `limit` 条；返回值按 `seq ASC` 升序排列，`bool` 表示 `hasMore` 即是否还有更早事件）。`Memory` 与 `SQLite` 均实现该方法。
       - `handleListEvents` 当传入 `beforeSeq > 0` 或 `tail=1` 时调用 `ListEventsBefore`，返回：
         ```json
         {
           "sessionId": "...",
           "events": [...],
           "lastSeq": 1200,
           "oldestSeq": 1001,
           "hasMore": true
         }
         ```

### 1.3 `agy acp` 崩溃重启自愈 & 消除重复报错 & 工具输出裁剪（`gateway/internal/driver/agy/driver.go` & `server/handlers.go`）
1. **子进程退出清理状态**：
   - `agy.Driver.onExit` 触发时，加锁清空 `d.sessions` 与 `d.pendingCmds`（并可选触发 `onReset` 回调或直接靠清空 `d.sessions` 生效）。
   - 当 `d.sessions` 被清空后，后续任何 `Prompt` / `SetConfigOption` / `Cancel` 对旧 session 调用都会立刻返回 `driver.ErrSessionNotFound`。
2. **修复 `Prompt` 自动 `LoadSession` 重试与重复报错**：
   - `agy.Driver.Prompt` 在 `d.call(ctx, "session/prompt", ...)` 失败时，**不再在函数内部提前 `emit(KindError)`**（仅返回 `err`，由上层 `server.runPrompt` 在重试也失败后统一发一次 `KindError` + `KindTurnDone`；`buildPrompt` 校验错误也直接返回 `err` 不重复 emit）。同步检查并更新 `agy/driver_test.go` 中相关断言（如有）。
   - `server.runPrompt` 在遇到 `err != nil && !done.Load() && !emitted.Load() && !errors.Is(err, context.Canceled)` 时自动调 `drv.LoadSession` 重载会话并重试一次 `Prompt`；重载成功后同时调用 `s.refreshSessionConfig(ctx, sess.ID, init)` 更新数据库里的最新 `configOptions`/`models`/`modes`（若非空）。
   - 首次进入 `runPrompt` 触发 `!s.isNativeLoaded` 调用 `LoadSession` 成功后，同样刷新 `configOptions`。
3. **`handleConfig` 自愈重试**：
   - `POST /api/sessions/{id}/config` 调用 `drv.SetConfigOption` 若失败且错误为 `driver.ErrSessionNotFound` 或底层返回 session not found RPC 错误时，自动执行一次 `drv.LoadSession` + `markNativeLoaded` 并重试 `SetConfigOption`。
4. **工具输出去重与体积裁剪（防 SQLite 膨胀）**：
   - 在 `agy/driver.go` 的 `normalizeUpdate` 处理 `tool_call` / `tool_call_update` 时，新增轻量净化函数 `sanitizeToolPayload(raw json.RawMessage) json.RawMessage`：
     - 解析为 `map[string]any`；若 `rawOutput` 为非空字符串且存在 `content` 字段，剔除冗余的 `content`（避免 `read_file` 完整文件存两份）；
     - 对 `rawOutput`、`output`、`content`（若是字符串）以及 `rawInput`/`args` 中超长的单字段字符串，超过 `32 KiB`（32768 字节）时保留前 24 KiB + `\n... [内容已截断，原长 N 字节] ...\n` + 后 4 KiB（确保 UTF-8 合法）；
     - 同时保留 `toolCallId`、`name`、`title`、`status`、`kind`、`locations` 等核心字段原样不变。
   - 在 `codex/parser.go` 中对 `item.AggregatedOutput` 同样施加 `32 KiB` 截断上限。

### 1.4 驱动预设配置目录接口（让 AGY 建会话前可选模型、Codex 动态化）
1. **新增驱动可选接口（`gateway/internal/driver/driver.go`）**：
   ```go
   // DefaultConfigProvider exposes default/available configOptions before a session exists.
   type DefaultConfigProvider interface {
       DefaultConfigOptions(ctx context.Context) (json.RawMessage, error)
   }
   ```
   - `codex.Driver` 实现 `DefaultConfigOptions`：每次调用重新读取或返回最新 catalog（`resolveCatalog` + `buildConfigOptions`），这样用户改完 `~/.codex/model-catalog.local.json` 或 `config.toml` 后无需重启网关即可生效！
2. **AGY 配置目录缓存 + 按需探测（`gateway/internal/server/`）**：
   - 新增路由：**`GET /api/drivers/{id}/config-options`**（支持可选 query `?probe=1`）：
     - 若驱动实现了 `DefaultConfigProvider`（如 `codex`），直接调用并返回：
       ```json
       { "driverId": "codex", "configOptions": [...], "source": "live" }
       ```
     - 若驱动未实现（如 `agy`）：
       1. 先查 `kv_settings` 键 `driver_config_cache:<driverId>`（同时内存也可缓存）；
       2. 若无，再扫描 SQLite `sessions` 表中最近一条 `driver_id == id` 且 `config_json` 含非空 `configOptions`（或 `models`）的会话，提取并缓存其 `configOptions` / `models` / `modes` 返回（`source: "cache"`）；
       3. 若仍为空且请求带 `?probe=1`：在服务端尝试探测一次（对 `agy` 若支持 `NativeSessionLister` 优先对最近一条原生会话调用只读 `LoadSession` 或必要时创建一个临时探针拿到 `configOptions`/`models`/`modes` 写入缓存，绝不在 Grock `sessions` 表留下垃圾会话！），返回 `source: "probe"`；
       4. 若仍为空且未带 `probe=1`，返回 `{"driverId":"agy","configOptions":[],"source":"none"}`。
   - **自动刷新缓存**：每当 `handleCreateSession`、`handleConfig`、`importSession` 或 `LoadSession` 拿到非空 `configOptions` 时，异步/顺手更新 `kv_settings` 里的 `driver_config_cache:<driverId>`。

### 1.5 导入 / 接管服务器本机已有 AGY 会话
1. **实机已验证的 ACP `session/list` 与 `session/load` 协议**：
   - `session/list` params `{}` 返回 `{"sessions":[{"sessionId","cwd","title","updatedAt"}]}`（[acp/protocol.go](file:///root/grock/gateway/internal/acp/protocol.go#L272-L283) 已有结构体定义）。
   - `session/load` params `{"sessionId","cwd","mcpServers":[]}` 在返回结果前会先通过 `session/update` 依次回放历史事件（实测包含 `user_message_chunk`、`agent_message_chunk`、`agent_thought_chunk`、`tool_call`、`tool_call_update` 等），然后返回 `sessionId`、`models`、`modes`、`configOptions`。
2. **驱动层扩展（`gateway/internal/driver/driver.go` & `agy/driver.go`）**：
   - 定义可选接口：
     ```go
     type NativeSessionInfo struct {
         NativeSessionID string `json:"nativeSessionId"`
         Cwd             string `json:"cwd"`
         Title           string `json:"title"`
         UpdatedAt       string `json:"updatedAt,omitempty"`
     }

     type NativeSessionLister interface {
         ListNativeSessions(ctx context.Context) ([]NativeSessionInfo, error)
     }

     // Optional: LoadSession with replay callback for importing native history.
     type SessionImporter interface {
         ImportSession(ctx context.Context, nativeSessionID, cwd string, onReplay func(UnifiedEvent)) (*SessionInitResult, error)
     }
     ```
   - `agy.Driver` 实现 `ListNativeSessions`：调用 `d.Start(ctx)` + `d.call(ctx, "session/list", map[string]any{}, &res)`，解析 `UpdatedAt`（支持字符串或时间戳），过滤掉空 `SessionID`，返回列表。
   - `agy.Driver` 实现 `ImportSession`：在调用 `session/load` 前为该 `nativeSessionID` 临时挂载 `replayEmit`（捕获 `user_message_chunk` → 自定义 `KindUserMessageDelta` 或 `"user_msg_delta"`，`agent_message_chunk` → `KindTextDelta`，`agent_thought_chunk` → `KindThoughtDelta`，`tool_call`/`tool_call_update` → 对应事件，均经过 `sanitizeToolPayload`），`session/load` 返回后立即卸载 `replayEmit` 并正常 `storeSession`。
   - **重要**：普通 `LoadSession`（用于网关重启后恢复已有 Grock 会话）不挂载 `replayEmit`，绝不会把历史重复写进 SQLite！
3. **服务端路由（`gateway/internal/server/`）**：
   - **`GET /api/drivers/{id}/native-sessions`**：
     - 检查驱动是否实现 `NativeSessionLister`（未实现返回 `{"driverId": id, "supported": false, "sessions": []}`）。
     - 拉取列表后，对照 SQLite 现有 `sessions` 表标记每条的 `importedSessionId`（已导入则填对应 Grock session id，否则为空），过滤掉 `cwd` 不在 `AllowedRoot` 内的项（或 `cwd` 为空时默认用 `AllowedRoot`）。
   - **`POST /api/sessions/import`**：
     - 请求体：`{"driverId": "agy", "nativeSessionId": "...", "cwd": "...", "title": "..."}`。
     - **幂等**：若 SQLite 中已有 `(driver_id, native_session_id)` 相同的会话，直接返回 `200 OK` 和已有会话对象。
     - 校验 `cwd` 在 `AllowedRoot` 内（空则用 `AllowedRoot`），调用 `ImportSession`（或降级 `LoadSession`），将捕获到的回放事件按相邻合并（`user_msg_delta` → `user_msg`，`text_delta` → `text`，`thought_delta` → `thought`；最多保留最近 300 条历史事件避免超大历史卡死）写入 `session_events`，创建 `sessions` 记录并 `markNativeLoaded`，返回 `201 Created` + 会话对象。

### 1.6 工作区 Git 状态与 Diff 接口（`gateway/internal/server/handlers_files.go`）
- 新增只读路由：**`GET /api/files/git`**
  - 查询参数：`dir`（默认 `AllowedRoot`）、可选 `path`（查单个文件的具体 Diff）。
  - 安全校验：对 `dir`（以及 `path`）执行 `ResolveWithinRoot` 与 `isSensitivePath` 校验；执行 `git` 命令使用 `exec.CommandContext`（5 秒超时，禁止 shell 拼接）。
  - 无 `path` 参数时返回：
    ```json
    {
      "isRepo": true,
      "root": "/root/grock",
      "branch": "master",
      "files": [
        { "path": "gateway/web/app.js", "fullPath": "/root/grock/gateway/web/app.js", "status": "M", "staged": false, "untracked": false, "added": 12, "deleted": 3 }
      ]
    }
    ```
    （非 Git 仓库时返回 `200 OK` + `{"isRepo": false, "dir": "...", "files": []}`；过滤敏感文件路径。）
  - 带 `path` 参数时返回该文件的统一 Diff（对已修改文件用 `git diff HEAD -- <rel>` 失败则降级 `git diff -- <rel>`；对未跟踪文本文件构造 `+` 预览；最大截断 256 KiB）：
    ```json
    {
      "path": "gateway/web/app.js",
      "fullPath": "/root/grock/gateway/web/app.js",
      "status": "M",
      "diff": "...",
      "truncated": false
    }
    ```

---

## 二、前端 Web UI 改造规范（`gateway/web/`）

### 2.1 AGY 建会话前选模型 + 动态加载驱动配置
- 在初始化和切换欢迎页 Agent（`selectDriver`）时，调用 `GET /api/drivers/{id}/config-options` 缓存到 `state.driverConfigs[driverId]`。
- `presetGroups()` 优先使用 `state.driverConfigs[state.newDriver]` 返回的真实模型/思考强度/模式选项（Codex 不再依赖过时硬编码，AGY 拿到缓存模型列表后直接可选）。
- **移除 `openChipSheet` 中拦截 AGY 选模型的硬限制**：
  - 若 `state.driverConfigs.agy` 已有模型列表，直接用 `sheetOptionsFor` 展示完整可搜索的 AGY 模型抽屉，选择后写入 `state.newPrefs.model` 并提示「已预设，创建会话后生效」。
  - 仅当 `configOptions` 为空（冷启动且无历史缓存）时，在抽屉里展示一个「探测可用模型」按钮（点击请求 `GET /api/drivers/agy/config-options?probe=1` 成功后原地渲染模型列表），而不是死提示。

### 2.2 补齐「删除会话」与侧边栏会话搜索 & 「导入已有会话」
1. **删除会话**：
   - 在侧边栏每个会话项右侧增加轻量删除按钮（带 `stopPropagation()`，避免误触打开会话），并在顶栏「⋯ 更多操作」底部增加红色危险项「删除当前会话」（仅在有活动会话时显示）。
   - 点击弹出已有的 `confirmAction('删除会话', '确定删除「...」？历史记录与上传附件将被永久清理。', '删除')`，确认后调 `DELETE /api/sessions/{id}`，从列表移除；若删除的是当前会话则调用 `startNewChat()`。
2. **侧边栏会话搜索**：
   - 在侧边栏会话列表顶部加一个紧凑暗色搜索框（`搜索会话…`），按标题 / Agent / 目录实时过滤显示。
3. **导入服务器已有会话**：
   - 在侧边栏顶部「新建对话」旁（或底部操作区 + 更多菜单）增加「导入服务器会话」按钮。
   - 点击打开底部抽屉，调用 `GET /api/drivers/agy/native-sessions`，列出服务器本机 AGY 会话（标题、工作目录、更新时间、若已导入则标 `已导入` 徽章）；点击某条后若已导入直接 `openSession(importedSessionId)`，否则调 `POST /api/sessions/import` 导入并自动打开（带历史记录，立刻可续聊）。

### 2.3 修复所有已定位的前端 Bug
1. **权限审批修复与增强**：
   - `decidePermission()` 使用接口返回体 `res.status` 和 `res.decision` 传给 `markPermissionResolved(rec.reqId, res.status, res.decision)`，彻底消除点「拒绝」误闪「已允许」的 Bug。
   - `renderPermissionCard()` 按 `opts` 动态渲染 ACP 返回的所有选项按钮（如「允许一次」「始终允许」「拒绝」等，按 `kind` 区分绿色/琥珀/红色样式）+「取消」按钮；同时在卡片中展示可读的命令/路径或可展开的参数预览，审批不再盲点。
2. **Token 用量兼容 + 上下文窗口进度条**：
   - 修正 `usageTotal()` 同时兼容：
     - 驼峰：`totalTokens`、`inputTokens`、`outputTokens`、`cachedReadTokens`、`thoughtTokens`
     - 下划线（Codex）：`total_tokens`、`input_tokens`、`output_tokens`、`cached_input_tokens`、`reasoning_output_tokens`
   - 单独识别 AGY `usage_update` 的 `{used, size}`（`used > 0 && size > 0`）：记录到 `state.contextUsage = { used, size }`，在顶栏副标题或输入卡片上方展示紧凑上下文占用条（如 `上下文 1.4% · 14.3k / 1M`，超过 75% 琥珀色、90% 玫瑰红），切换/新建会话时清零。
3. **工具卡片修复**：
   - `toolData(p)` 补回 `kind: String(p.kind || '')`。
   - 新增 `formatToolOutput(output)`：若 `output` 是字符串直接返回；若是数组（如 ACP `content` 块）提取其中 `text` / `content.text` 拼接；若是对象优先取 `stdout`/`stderr`/`text`/`output`，否则 `pretty(output)` —— 彻底杜绝 `[object Object]`。
4. **WS 报错恢复**：
   - 记录最近一次通过 WS 发送的 pending prompt（`requestId`、`text`、`attachments`）；若收到对应 `requestId` 的 `type === 'error'` 帧，恢复 `applyStatus(state.authoritativeStatus || 'idle')` 并在输入框为空时回填未发出成功的文本与附件。
5. **长会话历史分页**：
   - `openSession(id)` 优先调用 `GET /api/sessions/{id}/events?tail=1&limit=200` 拉取最近 200 条历史并渲染，将 `state.lastSeq` 置为返回的最大 `seq` 后再建 WS（`?lastSeq=...`，只补增量！）；
   - 若 `hasMore === true`，在消息流最顶部插入一个紧凑按钮「加载更早消息」，点击调用 `GET /api/sessions/{id}/events?beforeSeq=<oldestSeq>&limit=200` 往前插渲染并维持当前视口滚动位置。

### 2.4 工作区 Git 改动 & Diff 面板
- 在工作区文件浏览器（`#filesSheet`）头部加入两个分段标签：**「文件」** / **「Git 改动」**（也可在「⋯ 更多操作」直达「查看 Git 改动」）。
- 切换到「Git 改动」时调用 `GET /api/files/git?dir=<当前目录或会话cwd>`：
  - 显示当前分支名与变更文件总数；若工作区干净显示「工作区干净，无未提交改动」；若非 Git 仓库给出友好提示。
  - 每个变更文件展示状态徽标（`M` 琥珀、`A`/`?` 翡翠绿、`D` 玫瑰红）、相对路径与 `+N / -M` 行数统计；点击即在文件预览弹窗中以绿增/红删 Diff 视图打开该文件改动！

---

## 三、Android 端轻量优化（`android/`）

1. **`MainActivity.java` & `MonitorService.java`**：
   - `MainActivity` 维护当前前台可见状态（`public static volatile boolean isForeground = false;` 在 `onResume` 置 `true`、`onPause` 置 `false`）。
   - `MonitorService`：
     - 将 `"AGy 请求权限审批: "` 改为通用的 `"请求权限审批: "`；
     - 当 `MainActivity.isForeground == true` 时，抑制「任务已完成」系统通知（避免用户正盯着屏幕还被顶部弹窗打断；权限审批依然提示以防在看其他会话）；
     - 前台轮询 8s，退到后台放宽为 15s，降低后台耗电。
2. **`android/app/build.gradle`**：
   - 升级 `versionCode 3`、`versionName "2.2.0"`。

---

## 四、测试与验收要求

1. **后端新增/补全单元测试（必须全过 `go test -race ./...` & `go vet ./...`）**：
   - 敏感路径黑名单测试（`.ssh/id_rsa`、`.gemini/...`、`grock-release.jks`、`grock.db` 均返回 `403`）+ `.html`/`.svg` `Content-Security-Policy: sandbox` 响应头测试；
   - WS 压测：单会话写入 1500+ 条事件后建连 `lastSeq=0`，必须完整收到所有事件、不断连、不丢帧；
   - `ListEventsBefore` 反向分页与 `tail=1` 单元测试；
   - `agy` 子进程退出后自动 `LoadSession` 重试 `Prompt` 与 `SetConfigOption` 单元测试（且失败时只发一次 `KindError`）；
   - `sanitizeToolPayload` 截断与去重单元测试；
   - `GET /api/drivers/{id}/config-options`、`GET /api/drivers/{id}/native-sessions`、`POST /api/sessions/import`（含幂等与历史回放落库）、`GET /api/files/git` 单元测试。
2. **前端自动化验证（Playwright 手机 390×844 视口）**：
   - 欢迎页 AGY 选模型抽屉可弹出并选择预设模型；
   - 删除会话确认弹窗与实际删除流程；
   - 权限审批拒绝正确显示「已拒绝」且展示多选项；
   - Codex `input_tokens` 与 AGY `used/size` 上下文条正常渲染；
   - 工具卡片对象型输出无 `[object Object]`；
   - 导入已有会话抽屉与 Git 改动 Diff 面板正常展示且零 JS Console 报错。
3. **产物构建与上线**：
   - 跑通 `scripts/build-all.sh`，产出全新 `dist/grock-gateway` 与签名校验通过的 `dist/grock-android.apk`。
   - 重启 `grock-gateway` systemd 服务并做实机接口验证。
