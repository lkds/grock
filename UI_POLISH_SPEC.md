# Grock UI Craft Overhaul — Option A: Obsidian Glass (v2.3)

## 1. Design Direction

Transform Grock's mobile PWA (`gateway/web/index.html`, `gateway/web/app.css`, `gateway/web/app.js`) from a utilitarian dark wireframe into a **Linear / Raycast / Apple-grade Obsidian Glass** interface:
- Preserve OLED-true `#09090B` background (`--bg: #09090B`) for battery efficiency and contrast.
- Replace ubiquitous harsh `1px` wireframe boxes with **layered translucent obsidian surfaces, subtle top specular 1px highlights (`inset 0 1px 0 rgba(255,255,255,0.06)`), frosted glass chrome (`backdrop-filter: blur`), and whisper-subtle agent-tinted ambient lighting**.
- Keep **100% functional parity** and **100% compatibility** with all existing unit tests in `gateway/web/web_test.go` and Android WebView hooks (`window.GrockNative`, `window.__grockHandleBack`, etc.).

---

## 2. Hard Contracts (MUST NOT BREAK `gateway/web/web_test.go`)

Verify every single literal below remains intact:
- `index.html`: `<title>Grock</title>`, `id="sessionSearch"`, `id="drawerImportBtn"`, `id="contextMeter"`, `id="filesTabGit"`, `id="gitView"`, `class="composer-bar"` before `id="chips"` and `id="contextMeter"` before `class="composer" id="composer"`, `class="control-left"`, `class="control-right"`, `id="attachBtn"`, `id="slashBtn"`, `id="voiceBtn"`, `id="sendBtn"`, `id="stopBtn"`, `enterkeyhint="enter"`.
- `app.css`: `--bg: #09090B`, `--qoder: #38BDF8;`, `.ctx-meter`, `.git-badge`, `.diff-line.add`, `.composer-bar`, `.chip {`, `height: 28px`, `padding: 0 9px`, `font-size: 11.5px`, `#modelChip { max-width: 142px; }`, `border-radius: 20px`, `min-height: 40px`, `max-height: 168px`, `justify-content: space-between`, `.control-left { gap: 4px; }`, `.control-right { gap: 6px; }`, `.messages > * { flex-shrink: 0; }`, `.tool-card {` block MUST contain `flex-shrink: 0;`, `.s-agent.qoder`, `.agent-badge.qoder`, `.driver-option.qoder .dot`, `.import-tabs`, `.import-tab`.
- `app.js`: keep all existing API paths, `window.__grockHandleBack`, `QODER`, `QODER_MODES`, `acceptedits`, `dontask`, `acceptEdits`, `dontAsk`, `IMPORT_DRIVERS`, `openImportSessions(initialDriverId)`, `loadImportSessions`, `dom.thoughtChip.hidden = !tg || !Array.isArray(tg.choices) || !tg.choices.length`, `(pointer: coarse)`, `isMobileComposer()`, `Math.min(el.scrollHeight || 40, 168)`, `上下文占用 `.

---

## 3. Concrete Visual & Interaction Refinements

### 3.1 Dynamic Agent Ambient Glow & Obsidian Surface System (`app.css` + `app.js`)
- Define refined tokens in `:root`:
  - `--bg: #09090B;`
  - `--surface: #121216;`
  - `--surface-2: #1A1A21;`
  - `--surface-3: #22222B;`
  - `--line: rgba(255, 255, 255, 0.065);`
  - `--line-strong: rgba(255, 255, 255, 0.12);`
  - `--specular: inset 0 1px 0 rgba(255, 255, 255, 0.065);`
  - `--agent-rgb: 16, 185, 129;`
- Support agent-driven theme tint on `.main` via `data-driver` attribute (`agy` -> `16, 185, 129`; `codex` -> `167, 139, 250`; `qoder` -> `56, 189, 248`), updated in `renderHeader()` / `selectDriver()` in `app.js`.
- Add a subtle top atmospheric glow on `.main::before` (`position: absolute; inset: 0 0 auto 0; height: 220px; pointer-events: none; z-index: 0; background: radial-gradient(70% 80% at 50% -18%, rgba(var(--agent-rgb), 0.11), transparent 72%); transition: opacity 280ms ease;`), keeping `.topbar`, `.messages`, `.welcome`, `.composer-wrap` cleanly above (`position: relative; z-index: 1`).

### 3.2 Frosted Glass Topbar (`app.css`)
- Upgrade `.topbar` from opaque flat black to frosted obsidian glass:
  - `background: rgba(9, 9, 11, 0.72);`
  - `backdrop-filter: blur(20px) saturate(160%); -webkit-backdrop-filter: blur(20px) saturate(160%);`
  - `border-bottom: 1px solid rgba(255, 255, 255, 0.055);`
- Refine `.title-line h1` (`font-size: 14.5px; font-weight: 600; letter-spacing: -0.2px;`), `.agent-badge` (`border-radius: 6px; padding: 1px 5px; font-size: 9px;`), and `.icon-btn` tactile press feedback (`transition: transform 110ms ease, background 140ms ease, color 140ms ease;`, `:active { transform: scale(0.92); }`).

### 3.3 De-Wireframed Welcome Screen (`app.css` + `app.js`)
- `.welcome-mark`: add a subtle ambient glow ring + hairline frame (`border: 1px solid rgba(255, 255, 255, 0.09); box-shadow: 0 12px 36px rgba(0, 0, 0, 0.65), 0 0 48px rgba(var(--agent-rgb), 0.18);`).
- `.welcome h2`: subtle metallic silver gradient text (`background: linear-gradient(180deg, #FFFFFF 15%, #A1A1AA 100%); -webkit-background-clip: text; -webkit-text-fill-color: transparent;`).
- `.driver-switch`: sleek recessed capsule (`background: rgba(255, 255, 255, 0.035); border: 1px solid rgba(255, 255, 255, 0.06); box-shadow: inset 0 1px 3px rgba(0, 0, 0, 0.45);`). Active `.driver-option.active` gets frosted elevation (`background: rgba(255, 255, 255, 0.09); box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.13), 0 2px 10px rgba(0, 0, 0, 0.35);`) and glowing indicator dot (`box-shadow: 0 0 8px currentColor;`).
- `.dir-bar`: softer glass pill (`background: rgba(255, 255, 255, 0.028); border: 1px solid rgba(255, 255, 255, 0.055); box-shadow: var(--specular); height: 42px;`).
- `.prompt-list` & `.prompt-item`: replace stark wireframe rectangles with soft translucent glass rows (`background: rgba(255, 255, 255, 0.025); border: 1px solid rgba(255, 255, 255, 0.045); box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.03); transition: transform 110ms ease, background 150ms ease, border-color 150ms ease;`), `:active { transform: scale(0.985); background: rgba(255, 255, 255, 0.055); }`.
- In `app.js` (`renderWelcome`), replace raw Unicode/symbol characters inside `.p-glyph` with crisp inline SVG icons (code/git, check/audit, terminal/spark) so there are zero missing glyphs or mismatched weights across Android/Linux/iOS.

### 3.4 Refined Reading Typography & Timeline Tool Calls (`app.css` + `app.js`)
- **Typography**:
  - `.msg-assistant .md`: `font-size: 14.5px; line-height: 1.72; color: #E8E8EC;` (softer than harsh `#FFFFFF` on OLED; reserve `#FFFFFF` for headings and `strong`).
  - `.md code`: tone down noisy pills — `font-size: 12.5px; color: #D4D4DC; background: rgba(255, 255, 255, 0.055); border: 1px solid rgba(255, 255, 255, 0.045); border-radius: 5px; padding: 1px 5px;`.
  - `.code-block`: `background: #0D0D11; border: 1px solid rgba(255, 255, 255, 0.075); border-radius: 14px; box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.04);`.
  - `.msg-user .bubble`: elevated subtle gradient bubble (`background: linear-gradient(180deg, #272733, #1F1F29); border: 1px solid rgba(255, 255, 255, 0.085); box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.08), 0 4px 16px rgba(0, 0, 0, 0.28); font-size: 14.5px;`).
  - `.msg-meta`: whisper-quiet footer (`opacity: 0.72;`, `:hover`/active `1`, `font-variant-numeric: tabular-nums;`).
- **Tool Calls → Lightweight Execution Timeline** (preserving `flex-shrink: 0;` in `.tool-card`!):
  - Collapsed `.tool-card`: strip away heavy wireframe boxes — `flex-shrink: 0; position: relative; margin: 1px 0; border: 1px solid transparent; border-radius: 10px; background: transparent; overflow: hidden; transition: background 160ms ease, border-color 160ms ease, margin 160ms ease;`.
  - Make `.tool-head` sleek and compact (`min-height: 30px; padding: 4px 8px; gap: 9px;`), with `.tool-head:active { background: rgba(255, 255, 255, 0.04); border-radius: 9px; }`.
  - Add subtle vertical timeline connector between consecutive collapsed tool rows: `.tool-card + .tool-card:not(.expanded)::before` (or subtle left accent line on `.tool-card:not(.expanded)`), visually grouping tool runs as a clean execution rail rather than stacked iron bars!
  - Expanded `.tool-card.expanded`: smoothly blooms into a rich obsidian card (`margin: 6px 0; background: rgba(18, 18, 24, 0.9); border-color: rgba(255, 255, 255, 0.085); box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.05), 0 8px 24px rgba(0, 0, 0, 0.35);`).
- **Thinking Block (`.thought-block`)**:
  - Soften left accent border (`border-left: 1.5px solid rgba(var(--agent-rgb), 0.38);`).
  - When streaming (`.thought-block:not(.done)` or `.thought-block.streaming` — add `.done` when thinking finishes or keep shimmer on `.thought-dots` + `.thought-title` while live), add a refined subtle shimmer sweep (`@keyframes shimmer`) so thinking looks alive and polished.

### 3.5 Quiet Chips, Tasteful YOLO & Harmonized Glass Composer (`index.html` + `app.css`)
- **Config Chips (`.chip`)**:
  - Keep exact contract metrics (`height: 28px`, `padding: 0 9px`, `font-size: 11.5px`, `#modelChip { max-width: 142px; }`).
  - Lower visual noise: `background: rgba(255, 255, 255, 0.045); border: 1px solid rgba(255, 255, 255, 0.06); backdrop-filter: blur(12px); -webkit-backdrop-filter: blur(12px); color: var(--text-2); transition: background 140ms ease, border-color 140ms ease, transform 100ms ease;`.
  - `:active { transform: scale(0.96); background: rgba(255, 255, 255, 0.09); color: var(--text); }`.
  - **Refined `.chip.yolo`**: replace loud red alarm glow with crisp amber obsidian elegance:
    - `border-color: rgba(245, 158, 11, 0.42); background: rgba(245, 158, 11, 0.10); color: #FCD34D; box-shadow: inset 0 1px 0 rgba(251, 191, 36, 0.18), 0 0 10px rgba(245, 158, 11, 0.14); font-weight: 600;`
    - Add a 5px glowing amber dot via `.chip.yolo::before { content: ""; width: 5px; height: 5px; border-radius: 50%; background: #FBBF24; box-shadow: 0 0 6px rgba(251, 191, 36, 0.85); flex: none; }`.
- **Harmonized `/` Icon in `index.html`**:
  - Inside `<button class="icon-btn slash-btn" id="slashBtn" type="button" aria-label="快捷指令">`, replace raw text `/` with a crisp matching SVG keycap-slash icon:
    ```html
    <svg viewBox="0 0 24 24" aria-hidden="true"><rect x="4" y="4" width="16" height="16" rx="4" /><path d="M14 8.5 10 15.5" /></svg>
    ```
- **Obsidian Glass Composer Card (`.composer`)**:
  - `background: linear-gradient(180deg, rgba(24, 24, 31, 0.92), rgba(16, 16, 21, 0.96));`
  - `backdrop-filter: blur(22px); -webkit-backdrop-filter: blur(22px);`
  - `border: 1px solid rgba(255, 255, 255, 0.085);`
  - `border-radius: 20px;`
  - `box-shadow: 0 10px 34px rgba(0, 0, 0, 0.52), inset 0 1px 0 rgba(255, 255, 255, 0.075);`
  - `:focus-within`: subtle agent-tinted border & soft halo (`border-color: rgba(var(--agent-rgb), 0.36); box-shadow: 0 10px 36px rgba(0, 0, 0, 0.56), 0 0 0 3px rgba(var(--agent-rgb), 0.08), inset 0 1px 0 rgba(255, 255, 255, 0.09);`).
- **Primary Send / Stop Buttons**:
  - `.send-btn`: soft glow when active (`box-shadow: 0 2px 12px rgba(255, 255, 255, 0.16), inset 0 1px 0 #FFFFFF;`).
  - `.stop-btn`: refined rose gradient (`background: linear-gradient(180deg, #FB7185, #E11D48); box-shadow: 0 2px 12px rgba(244, 63, 94, 0.34);`).

### 3.6 Refined Sidebar Drawer (`index.html` + `app.css` + `app.js`)
- **Frosted Drawer Surface**: `background: rgba(11, 11, 15, 0.94); backdrop-filter: blur(24px); -webkit-backdrop-filter: blur(24px); box-shadow: 16px 0 56px rgba(0, 0, 0, 0.65);`.
- **Compact Dual Action Row (Eliminating the Blinding White Brick)**:
  - In `index.html`, wrap `#drawerNewBtn` and `#drawerImportBtn` inside `<div class="drawer-actions">`.
  - `.drawer-actions`: `display: flex; gap: 8px;`
  - `.drawer-new`: `flex: 1.3; height: 38px; border-radius: 11px; background: linear-gradient(180deg, rgba(255,255,255,0.14), rgba(255,255,255,0.08)); border: 1px solid rgba(255,255,255,0.14); color: #FAFAFA; box-shadow: inset 0 1px 0 rgba(255,255,255,0.18), 0 2px 8px rgba(0,0,0,0.3); font-size: 13px; font-weight: 600;` (subtle active scale `0.97`).
  - `.drawer-import`: `flex: 1; height: 38px; border-radius: 11px; background: rgba(255,255,255,0.03); border: 1px solid rgba(255,255,255,0.07); color: var(--text-2); font-size: 12.5px; font-weight: 550;` (label text shortened to `导入会话` so both buttons fit cleanly on narrow screens).
- **Time-Grouped Session List (`renderSessions` in `app.js`)**:
  - Group sessions into `今天`, `昨天`, `近 7 天`, `更早` with minimal muted `.session-group-label` headings (`font-size: 10.5px; font-weight: 600; color: var(--text-3); padding: 10px 10px 4px; letter-spacing: 0.3px;`).
- **Active Session Accent & Quiet Delete**:
  - Add `data-driver` class (`agy`/`codex`/`qoder`) on `.session-row` so `.session-row.active::before` renders a sleek 2.5px rounded left accent bar in the session's agent color (`--agy` / `--codex` / `--qoder`), with glass highlight `background: rgba(255, 255, 255, 0.055); box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.06);`.
  - Tone down `.s-delete` to `opacity: 0.22` by default, rising to `opacity: 0.78` on `.session-row.active .s-delete` and `1` on `:hover` / `:active`.

### 3.7 Raycast-Grade Bottom Sheets & Modals (`app.css` + `app.js`)
- `.sheet-card` & `.modal-card`: frosted obsidian glass gradient (`background: linear-gradient(180deg, rgba(24, 24, 31, 0.96), rgba(16, 16, 21, 0.98)); backdrop-filter: blur(28px); -webkit-backdrop-filter: blur(28px); border: 1px solid rgba(255, 255, 255, 0.1); box-shadow: 0 -16px 64px rgba(0, 0, 0, 0.75), inset 0 1px 0 rgba(255, 255, 255, 0.09);`).
- **Clean Option Rows (No Ugly Repetitive `.opt-mark` Boxes)**:
  - In `optionRow()` (`app.js`), do NOT render `.opt-mark` for standard config options (`model`, `mode`, `thought_level`) — render clean left-aligned `.opt-main` (title + description or inline metadata tags) and a crisp SVG checkmark on the right (`.opt-check` with `<svg>` check path instead of raw text `✓`).
  - When a model description contains `·`-separated capability tokens (e.g. `Reasoning · Vision · New · 0.40x Credit`), render them cleanly as subtle micro-badges (`.opt-tags` + `.opt-tag`) inside `.opt-main` so Qoder's 19 models and AGY/Codex models scan effortlessly!
  - In `addProbeOption` and `loadImportSessions`, replace raw Unicode glyphs (`⌁`, `⌂`) inside `.opt-mark` with clean crisp inline SVG icons.
  - Selected `.sheet-option.selected`: subtle glass elevation (`background: rgba(255, 255, 255, 0.065); box-shadow: inset 0 1px 0 rgba(255, 255, 255, 0.08);`) + crisp colored check without any jarring white box.

### 3.8 Micro-Interactions & Reduced Motion (`app.css`)
- Smooth springy transitions (`cubic-bezier(0.22, 1, 0.36, 1)`), active tactile press scales across interactive controls, shimmer keyframe for active thinking state, and `@media (prefers-reduced-motion: reduce)` fallback disabling decorative animations.

### 3.9 Tests (`gateway/web/web_test.go`)
- Keep all existing tests green without weakening any assertions.
- Add `TestObsidianGlassCraft` asserting key v2.3 refinements (`backdrop-filter`, `--agent-rgb`, `.drawer-actions`, `.session-group-label`, `.opt-tags`, and SVG inside `#slashBtn`).
