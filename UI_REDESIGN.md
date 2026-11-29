# Grock v2.0 视觉与交互重构规范（Obsidian Studio）

> **背景**：v1.0 首版功能管道已跑通，但在真机体验中暴露出两类核心问题：
> 1. **视觉与布局问题**：Android 原生顶栏（62dp）与 Web 顶栏（58px）双重堆叠严重挤压 6 寸屏幕；助手消息套在窄气泡内导致代码块/表格拥挤；深蓝青灰配色显廉价；模型/思考强度藏在右上角无文字图标里完全不可见。
> 2. **功能完整性缺口**：`handleConfig` 重启后未自动 `LoadSession` 导致切换配置可能 502；`codex` 驱动未暴露模型/思考强度/模式选择；缺少快捷 `/` 指令面板、会话重命名、空状态一键开聊与浏览器 Token 解锁页。

---

## 1. 后端功能补全规范（`gateway/`）

### 1.1 修复 `handleConfig` 重启后切换配置失败
- `POST /api/sessions/{id}/config` 调用 `drv.SetConfigOption(...)` 之前，若 `!s.isNativeLoaded(sess.DriverID, sess.NativeSessionID)`，必须先自动调用 `drv.LoadSession(ctx, sess.NativeSessionID, sess.Cwd)` 并标记已加载（与 `runPrompt` 保持完全一致），彻底杜绝网关重启后切换模型/模式报错 `driver: session not found`。

### 1.2 为 `codex` 驱动补齐完整的模型 / 思考强度 / 模式选择
- 读取本机 `/root/.codex/model-catalog.local.json`（动态列出模型，例如 `deepseek-v4.1-flash-1017`、`auto`、`qwen4-max`、`qwen3.8-max`、`qwen3.8-flash`、`glm-5.3` 以及推理等级 `low / medium / high / xhigh`）与 `/root/.codex/config.toml` 默认模型（文件缺失时优雅降级到内置默认列表）。
- `codex` 驱动开启 `Capabilities.SupportsConfigOptions = true`。
- `NewSession` 与 `LoadSession` 返回与 `agy` 完全同构的 `configOptions`：
  1. `id: "model"`, `name: "Model"`, `category: "model"`
  2. `id: "thought_level"`, `name: "Thinking Level"`, `category: "thought_level"`（`low` / `medium` / `high` / `xhigh`）
  3. `id: "mode"`, `name: "Mode"`, `category: "mode"`（`full-auto` / `workspace-write` / `read-only`）
- 实现 `codex.Driver.SetConfigOption(ctx, nativeSessionID, configID, value)`：更新内存与持久化配置并返回最新 `configOptions`。
- 在 `codex exec` / `codex exec resume` 构造参数时实际生效：
  - 传入 `-m <model>`（若已选）
  - 传入 `-c model_reasoning_effort="<thought_level>"`（若已选）
  - 按 `mode` 传入：`full-auto` → `--dangerously-bypass-approvals-and-sandbox`；`workspace-write` → `-s workspace-write`（仅首轮 `exec` 支持 `-s`，`resume` 传 `-c sandbox_mode="workspace-write"`）；`read-only` → `-s read-only` / `-c sandbox_mode="read-only"`。

### 1.3 增强会话控制能力
- **会话重命名**：新增 `PATCH /api/sessions/{id}`（请求体 `{"title": "..."}`），更新标题并返回更新后的会话对象。
- **新建会话可选预设配置**：`POST /api/sessions` 支持可选字段 `model`、`thoughtLevel`、`mode`，创建后自动应用。
- **ACP 快捷指令透出**：`agy` 驱动捕获 `available_commands_update` 并缓存在会话对象中（保留 `name` 与 `description`，限制前 60 条），在 `GET /api/sessions/{id}` 与 WS `session_state` 中返回 `availableCommands`，供前端 `/` 指令面板使用。

---

## 2. 移动端 UI/UX 重构规范（`gateway/web/` — Obsidian Studio）

### 2.1 视觉设计语言（对标 Claude / ChatGPT / Linear 移动端）
- **极简深邃 OLED 暗色体系（彻底摒弃浑浊蓝绿底色）**：
  - 主画布：`#09090B`（深曜石黑）
  - 浮层/输入框/抽屉：`#131317`
  - 卡片/悬浮态：`#1B1B22`
  - 极细分割线：`rgba(255, 255, 255, 0.08)`
  - 主文字：`#F4F4F5`；次文字：`#A1A1AA`；弱文字：`#71717A`
  - 主操作按钮（发送/确认）：高对比纯白 `#FAFAFA`（黑字 `#09090B`）
  - 语义点缀色：AGY 翡翠绿 `#10B981`、Codex 紫罗兰 `#A78BFA`、待审批琥珀 `#F59E0B`、停止/拒绝玫瑰红 `#F43F5E`
- **排版**：正文字号 `15px`，行高 `1.65`，代码字体等宽 `13px`，圆角统一（卡片 `16px`、药丸芯片 `999px`、输入框容器 `22px`）。

### 2.2 信息架构与核心布局
1. **单层极简顶部栏（52px，零冗余）**：
   - 左：极简双横线侧边栏按钮（其他会话有待审批时显示琥珀红点）。
   - 中：可点击标题区 —— 第一行会话标题（截断省略）；第二行小字状态：`AGY` / `CODEX` 微标 + 当前模型与思考强度摘要（如 `Gemini 4 Neon · High ▾`）+ 在线绿点。点击直接拉起配置面板！
   - 右：一键 **`+` 新建对话** 图标按钮 + **`⋯` 更多操作** 菜单（重命名当前会话、推送设置、原生服务器设置、下载 APK）。
2. **全宽无边框助手消息流（彻底释放 6 寸屏宽度）**：
   - **用户消息**：右对齐紧凑圆角深灰气泡（`#23232D`，最大宽 `84%`）。
   - **助手消息**：**左对齐全宽无边框排版**（不再被窄气泡挤压，Markdown 表格与代码块获得 100% 屏幕阅读宽度），底部带极轻操作行：「复制」按钮 + 精简 token 统计（如 `14.2k tokens`）。
   - **思考过程块**：极简内联折叠条（`思考过程` + 流式呼吸点，默认流式时展开、正文输出完成后可一键收起）。
   - **工具调用卡片**：收起时仅占 1 行精致紧凑条（状态图标 + 清晰动词标题如 `运行 git status` / `编辑 main.go` + 展开箭头）；点击展开后优先以可读命令行/绿色新增与红色删除 Diff 展示，而非裸塞一大坨原始 JSON。
   - **权限审批卡片**：高辨识度琥珀边框卡片，清晰展示工具名、命令/文件路径与大号触控按钮（允许 / 拒绝 / 取消）。
3. **底部悬浮复合输入卡片（核心亮点 —— 模型 / 思考强度 / 模式永远触手可及！）**：
   - 整合在一个圆角 `22px` 浮起输入卡片内，分三行：
     - **附件区**（有附件时显示，图片带缩略图预览与删除 `×`）。
     - **输入区**：无边框自适应多行输入框。
     - **交互控制条（核心改动）**：
       - **左侧可横向轻滑的配置药丸芯片**（有会话或待建会话时均清晰可见！）：
         1. **模型芯片**（如 `✦ Gemini 4 Neon ▾`）→ 点击弹出底部抽屉单选模型（带分组/搜索或清晰列表 + 勾选标识）。
         2. **思考强度芯片**（如 `思考: High ▾`）→ 点击弹出底部选项（`Low / Medium / High / Extra`），一键切换并立即同步后端！
         3. **执行模式芯片**（如 `模式: Default ▾`）→ 点击弹出带中文说明的模式选项（`Default 询问` / `Accept Edits 自动改文件` / `Auto 自动` / `Plan 仅规划` 或 Codex 模式）！
       - **右侧紧凑图标组**：`/` 快捷指令按钮、回形针附件按钮、麦克风语音按钮、纯白圆形发送 `↑` / 红色停止 `■` 按钮。
4. **零摩擦欢迎首页（开箱即聊）**：
   - 未打开会话时，中央展示简洁欢迎页：顶部 `AGY (Antigravity)` / `Codex (DeepSeek)` 分段切换器 + 当前工作目录选择条（点一下可切换项目目录）+ 3 个可点击快捷示例指令；**用户直接打字点发送即自动创建会话并立即发问**，彻底消除“输入框禁用必须先填表单”的割裂感。
5. **浏览器 Token 解锁弹窗**：
   - 当浏览器访问收到 `401` 时，弹出居中的极简密码解锁卡片（输入框 + 「解锁连接」按钮），输入 Token 后写入 `localStorage` 并自动拉起界面。
6. **保留全部原生 Android JS Bridge 契约**：
   - 完整保持 `window.GrockNative`（`isNativeApp`、`getToken`、`openSettings`、`startVoiceInput`、`vibrate`、`copyText`）与全局钩子 `window.__grockOnVoiceResult`、`window.__grockOpenSession`、`window.__grockHandleBack`。

---

## 3. Android 原生壳视觉统一规范（`android/`）

1. **移除 `activity_main.xml` 顶部 62dp 冗余原生标题栏**：
   - 让 `WebView` 真正全屏铺满（仅保留顶部极细 `2dp` 加载进度条），彻底消除“双顶栏”廉价感！
   - 状态栏与导航栏背景色统一为 `#09090B`，与 Web UI 融为一体，真正达到本机原生 App 观感。
   - 当网络不可达/加载失败展示原生错误兜底卡片时，依然提供「重试」与「修改服务器地址」按钮；正常连接时用户通过 Web 顶栏「⋯ → 服务器设置」或侧边栏「服务器设置」直达原生 `SettingsActivity`。
2. **统一 `SettingsActivity` 与原生错误卡片配色为 Obsidian Studio（`#09090B` / `#131317` / `#FAFAFA` 主按钮 / `#10B981` 成功绿）**。
3. 重新签名构建并校验 `/root/grock/dist/grock-android.apk`。
