package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAssetsAreEmbedded(t *testing.T) {
	for name, want := range map[string]string{
		"index.html":    "<title>Grock</title>",
		"app.css":       "--bg: #09090B",
		"app.js":        "window.__grockHandleBack",
		"manifest.json": `"display": "standalone"`,
		"icon.svg":      "<svg",
	} {
		data, err := Asset(name)
		if err != nil {
			t.Fatalf("Asset(%q): %v", name, err)
		}
		if !strings.Contains(string(data), want) {
			t.Fatalf("Asset(%q) missing %q", name, want)
		}
	}
}

func TestHandlerRoutesAnd404(t *testing.T) {
	h := Handler()
	cases := []struct {
		path  string
		code  int
		ctype string
	}{
		{"/", http.StatusOK, "text/html"},
		{"/app.js", http.StatusOK, "text/javascript"},
		{"/manifest.json", http.StatusOK, "application/manifest+json"},
		{"/icon.svg", http.StatusOK, "image/svg+xml"},
		{"/nope", http.StatusNotFound, ""},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.code {
			t.Fatalf("%s code = %d, want %d", tc.path, rec.Code, tc.code)
		}
		if tc.ctype != "" && !strings.HasPrefix(rec.Header().Get("Content-Type"), tc.ctype) {
			t.Fatalf("%s content-type = %q", tc.path, rec.Header().Get("Content-Type"))
		}
	}
}

// TestV22FrontendFeatures keeps the v2.2 UI contract visible to static
// resource tests: the new drawers, API calls and diff/context renderers must
// stay inside the embedded PWA assets.
func TestV22FrontendFeatures(t *testing.T) {
	checks := map[string][]string{
		"index.html": {
			`id="sessionSearch"`,
			`id="drawerImportBtn"`,
			`id="contextMeter"`,
			`id="filesTabGit"`,
			`id="gitView"`,
		},
		"app.css": {
			`--bg: #09090B`,
			`.ctx-meter`,
			`.git-badge`,
			`.diff-line.add`,
		},
		"app.js": {
			`/config-options`,
			`probe=1`,
			`/native-sessions`,
			`/api/sessions/import`,
			`/api/files/git`,
			`beforeSeq=`,
			`cached_input_tokens`,
			`formatToolOutput`,
			`window.__grockHandleBack`,
		},
	}
	for name, needles := range checks {
		data, err := Asset(name)
		if err != nil {
			t.Fatalf("Asset(%q): %v", name, err)
		}
		body := string(data)
		for _, want := range needles {
			if !strings.Contains(body, want) {
				t.Fatalf("Asset(%q) missing %q", name, want)
			}
		}
	}
}

// TestComposerLayoutContract pins the mobile composer structure: the config
// chips + compact context pill live in their own bar above the input card,
// and the card's controls are split into left/right touch clusters.
func TestComposerLayoutContract(t *testing.T) {
	htmlAsset, err := Asset("index.html")
	if err != nil {
		t.Fatalf("Asset(index.html): %v", err)
	}
	html := string(htmlAsset)

	bar := strings.Index(html, `class="composer-bar"`)
	chips := strings.Index(html, `id="chips"`)
	card := strings.Index(html, `class="composer" id="composer"`)
	right := strings.Index(html, `class="control-right"`)
	meter := strings.Index(html, `id="contextMeter"`)
	voice := strings.Index(html, `id="voiceBtn"`)
	if bar < 0 || chips < 0 || card < 0 || right < 0 || meter < 0 || voice < 0 {
		t.Fatalf("composer markup missing: bar=%d chips=%d card=%d right=%d meter=%d voice=%d", bar, chips, card, right, meter, voice)
	}
	// #chips must stay alone in .composer-bar above the composer card.
	if !(bar < chips && chips < card) {
		t.Fatalf("chips must sit in composer-bar above composer card: bar=%d chips=%d card=%d", bar, chips, card)
	}
	if inBar := html[bar:card]; strings.Contains(inBar, `id="contextMeter"`) {
		t.Fatalf("contextMeter must not live in composer-bar")
	}
	// The ring must sit inside .control-right immediately before the mic.
	if !(card < right && right < meter && meter < voice) {
		t.Fatalf("contextMeter must sit in control-right before voiceBtn: card=%d right=%d meter=%d voice=%d", card, right, meter, voice)
	}
	if !strings.Contains(html, `class="ctx-ring"`) || !strings.Contains(html, `id="contextFill"`) {
		t.Fatalf("context ring svg markup missing")
	}
	// The context meter is a bare ring: no percentage text in the center.
	meterStart := strings.Index(html, `id="contextMeter"`)
	if meterStart < 0 {
		t.Fatal("context meter markup missing")
	}
	meterEnd := strings.Index(html[meterStart:], `</button>`)
	if meterEnd < 0 {
		t.Fatal("context meter markup unterminated")
	}
	meterMarkup := html[meterStart : meterStart+meterEnd]
	if strings.Contains(meterMarkup, `id="contextText"`) {
		t.Fatalf("contextMeter must not contain center text; got:\n%s", meterMarkup)
	}
	if !strings.Contains(meterMarkup, `class="ctx-ring"`) {
		t.Fatalf("contextMeter missing .ctx-ring svg; got:\n%s", meterMarkup)
	}
	for _, want := range []string{
		`class="control-left"`,
		`class="control-right"`,
		`id="attachBtn"`,
		`id="slashBtn"`,
		`id="voiceBtn"`,
		`id="sendBtn"`,
		`id="stopBtn"`,
		`enterkeyhint="enter"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("composer markup missing %q", want)
		}
	}

	cssAsset, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(cssAsset)
	for _, want := range []string{
		`.composer-bar`,
		`.chip {`,
		`height: 28px`,
		`padding: 0 9px`,
		`font-size: 11.5px`,
		`#modelChip { max-width: 142px; }`,
		`border-radius: 20px`,
		`min-height: 40px`,
		`max-height: 168px`,
		`justify-content: space-between`,
		`.control-left { gap: 4px; }`,
		`.control-right { gap: 6px; }`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("composer css missing %q", want)
		}
	}

	// The ring svg must render at the same 18x18 optical size as the sibling
	// composer icons, inside a 36x36 button.
	ringStart := strings.Index(css, `.ctx-ring {`)
	if ringStart < 0 {
		t.Fatal("app.css missing .ctx-ring block")
	}
	ringEnd := strings.Index(css[ringStart:], "}")
	if ringEnd < 0 {
		t.Fatal("app.css has unterminated .ctx-ring block")
	}
	ringRule := css[ringStart : ringStart+ringEnd]
	for _, want := range []string{`width: 18px;`, `height: 18px;`} {
		if !strings.Contains(ringRule, want) {
			t.Fatalf(".ctx-ring must declare %q; got:\n%s", want, ringRule)
		}
	}

	jsAsset, err := Asset("app.js")
	if err != nil {
		t.Fatalf("Asset(app.js): %v", err)
	}
	js := string(jsAsset)
	for _, want := range []string{
		`(pointer: coarse)`,
		`isMobileComposer()`,
		`enterkeyhint`,
		`Math.min(el.scrollHeight || 40, 168)`,
		`上下文占用 `,
		`strokeDasharray`,
		`strokeDashoffset`,
		`Math.PI * CTX_RING_R`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("composer js missing %q", want)
		}
	}
}

// TestMessagesRowsDoNotShrink pins the flex-shrink behaviour of the message
// list: every direct child of .messages must keep its natural height, and
// .tool-card must opt out of flex shrinking explicitly. Without this, a long
// session squashes cards that clip with overflow: hidden into hairlines.
func TestMessagesRowsDoNotShrink(t *testing.T) {
	data, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(data)

	for _, want := range []string{
		`.messages > * { flex-shrink: 0; }`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css missing %q", want)
		}
	}

	start := strings.Index(css, ".tool-card {")
	if start < 0 {
		t.Fatal("app.css missing .tool-card block")
	}
	end := strings.Index(css[start:], "}")
	if end < 0 {
		t.Fatal("app.css has unterminated .tool-card block")
	}
	if card := css[start : start+end]; !strings.Contains(card, "flex-shrink: 0;") {
		t.Fatalf(".tool-card must declare flex-shrink: 0; got:\n%s", card)
	}
}

// TestQoderFrontendFeatures pins the Qoder driver surface added with native
// ACP support: sky-blue badges, driver labels, native modes and the
// multi-driver native-session import sheet.
func TestQoderFrontendFeatures(t *testing.T) {
	checks := map[string][]string{
		"app.css": {
			`--qoder: #38BDF8;`,
			`.s-agent.qoder`,
			`.agent-badge.qoder`,
			`.driver-option.qoder .dot`,
			`.import-tabs`,
			`.import-tab`,
		},
		"app.js": {
			`QODER`,
			`QODER_MODES`,
			`acceptedits`,
			`dontask`,
			`acceptEdits`,
			`dontAsk`,
			`IMPORT_DRIVERS`,
			`openImportSessions(initialDriverId)`,
			`loadImportSessions`,
			`dom.thoughtChip.hidden = !tg || !Array.isArray(tg.choices) || !tg.choices.length`,
		},
	}
	for name, needles := range checks {
		data, err := Asset(name)
		if err != nil {
			t.Fatalf("Asset(%q): %v", name, err)
		}
		body := string(data)
		for _, want := range needles {
			if !strings.Contains(body, want) {
				t.Fatalf("Asset(%q) missing %q", name, want)
			}
		}
	}
}

// TestObsidianGlassCraft pins the v2.3 Obsidian Glass refinements: agent-tinted
// ambient lighting, frosted glass chrome, the compact drawer action row, the
// time-grouped session list, readable option tags and the SVG slash keycap.
func TestObsidianGlassCraft(t *testing.T) {
	cssAsset, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(cssAsset)
	for _, want := range []string{
		`--agent-rgb: 16, 185, 129;`,
		`.main[data-driver="agy"]`,
		`.main[data-driver="codex"]`,
		`.main[data-driver="qoder"]`,
		`.main::before`,
		`backdrop-filter: blur(20px) saturate(160%)`,
		`-webkit-backdrop-filter: blur(20px) saturate(160%)`,
		`.drawer-actions`,
		`.session-group-label`,
		`.session-row.active::before`,
		`.opt-tags`,
		`.opt-tag {`,
		`.chip.yolo::before`,
		`@keyframes shimmer`,
		`prefers-reduced-motion: reduce`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css missing v2.3 refinement %q", want)
		}
	}

	htmlAsset, err := Asset("index.html")
	if err != nil {
		t.Fatalf("Asset(index.html): %v", err)
	}
	html := string(htmlAsset)
	for _, want := range []string{
		`class="drawer-actions"`,
		`id="drawerNewBtn"`,
		`id="drawerImportBtn"`,
		`id="main" data-driver="agy"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html missing v2.3 refinement %q", want)
		}
	}
	slash := strings.Index(html, `id="slashBtn"`)
	if slash < 0 {
		t.Fatal("index.html missing #slashBtn")
	}
	end := strings.Index(html[slash:], "</button>")
	if end < 0 {
		t.Fatal("index.html has unterminated #slashBtn")
	}
	button := html[slash : slash+end]
	if !strings.Contains(button, "<svg") {
		t.Fatalf("#slashBtn must contain a harmonized SVG keycap icon, got:\n%s", button)
	}
	if strings.Contains(button, ">/<") || strings.Contains(button, ">\n              /") {
		t.Fatalf("#slashBtn still contains a raw slash glyph:\n%s", button)
	}

	jsAsset, err := Asset("app.js")
	if err != nil {
		t.Fatalf("Asset(app.js): %v", err)
	}
	js := string(jsAsset)
	for _, want := range []string{
		`function applyAgentTint(driverId)`,
		`dom.main.dataset.driver = target`,
		`row.dataset.driver =`,
		`sessionGroupLabel`,
		`'今天'`,
		`'昨天'`,
		`'近 7 天'`,
		`'更早'`,
		`session-group-label`,
		`opt-tags`,
		`opt-tag`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing v2.3 refinement %q", want)
		}
	}
}

// TestRecentSessionsInstantScrollAndDrafts pins the mobile UX pass:
// the welcome screen surfaces recent sessions (falling back to import),
// session open jumps to the latest message without an animated glide, and
// unsent composer text persists per-session across navigation and reloads.
func TestRecentSessionsInstantScrollAndDrafts(t *testing.T) {
	cssAsset, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(cssAsset)
	for _, want := range []string{
		`.welcome-recent-head`,
		`.recent-session`,
		`.recent-dot`,
		`.recent-dot.agy`,
		`.recent-dot.codex`,
		`.recent-dot.qoder`,
		`.recent-main`,
		`.recent-title`,
		`.recent-meta`,
		`.draft-tag`,
		`color: #FCD34D;`,
		`letter-spacing: 0.4px;`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css missing recent-session/draft rule %q", want)
		}
	}
	if strings.Contains(css, `scroll-behavior: smooth`) {
		t.Fatalf("app.css must not animate .messages with scroll-behavior: smooth")
	}
	msgStart := strings.Index(css, `.messages {`)
	if msgStart < 0 {
		t.Fatal("app.css missing .messages block")
	}
	msgEnd := strings.Index(css[msgStart:], "}")
	if msgEnd < 0 {
		t.Fatal("app.css has unterminated .messages block")
	}
	if block := css[msgStart : msgStart+msgEnd]; !strings.Contains(block, `scroll-behavior: auto;`) {
		t.Fatalf(".messages must use instant scroll-behavior: auto; got:\n%s", block)
	}

	jsAsset, err := Asset("app.js")
	if err != nil {
		t.Fatalf("Asset(app.js): %v", err)
	}
	js := string(jsAsset)
	for _, want := range []string{
		`state.sessions.slice(0, 4)`,
		`welcome-recent-head`,
		`prompt-item recent-session`,
		`recent-dot `,
		`recent-main`,
		`recent-title`,
		`recent-meta`,
		`draft-tag`,
		`'[草稿]'`,
		`openImportSessions()`,
		`function jumpToBottom(initial)`,
		`jumpToBottom(true)`,
		`'grock_drafts_v1'`,
		`'__new__'`,
		`function draftKey(sessionId)`,
		`function loadDrafts()`,
		`function getDraft(sessionId)`,
		`function saveDraft(sessionId, value)`,
		`function clearDraft(sessionId)`,
		`function saveCurrentDraft()`,
		`function restoreDraft(sessionId)`,
		`saveCurrentDraft();`,
		`restoreDraft(null)`,
		`restoreDraft(id)`,
		`clearDraft(sentSessionId)`,
		`clearDraft(null)`,
		`clearDraft(id)`,
		`'pagehide'`,
		`'beforeunload'`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing recent-session/instant-scroll/draft feature %q", want)
		}
	}
}

// TestUsageAndQuotaFrontend pins the unified 「用量与余量」 entry points and
// sheet structure to the embedded PWA assets.
func TestUsageAndQuotaFrontend(t *testing.T) {
	htmlAsset, err := Asset("index.html")
	if err != nil {
		t.Fatalf("Asset(index.html): %v", err)
	}
	html := string(htmlAsset)
	if !strings.Contains(html, `id="drawerUsageBtn"`) {
		t.Fatal("index.html missing #drawerUsageBtn")
	}
	usageBtn := strings.Index(html, `id="drawerUsageBtn"`)
	pushBtn := strings.Index(html, `id="drawerPushBtn"`)
	if usageBtn < 0 || pushBtn < 0 || usageBtn > pushBtn {
		t.Fatalf("#drawerUsageBtn must sit above #drawerPushBtn: usage=%d push=%d", usageBtn, pushBtn)
	}
	usageMarkup := html[usageBtn:]
	if end := strings.Index(usageMarkup, "</button>"); end > 0 {
		usageMarkup = usageMarkup[:end]
	}
	if !strings.Contains(usageMarkup, "<svg") || !strings.Contains(usageMarkup, "用量与余量") {
		t.Fatalf("#drawerUsageBtn must contain a bar-chart SVG + label: %s", usageMarkup)
	}

	jsAsset, err := Asset("app.js")
	if err != nil {
		t.Fatalf("Asset(app.js): %v", err)
	}
	js := string(jsAsset)
	for _, want := range []string{
		`/api/usage?quota=cached`,
		`/api/usage?refresh=1`,
		`function openUsageSheet()`,
		`openUsageSheet()`,
		`quota-card`,
		`usage-tabs`,
		`usage-grid`,
		`usage-chart`,
		`usage-sessions`,
		`formatResetCountdown`,
		`usageRefreshBtn`,
		`linkedDrivers`,
		`extraBuckets`,
		`quota-linked`,
		`quota-extra`,
		`quota-extra-row`,
		`provider-badge`,
		`附赠 MCP 工具权益`,
		`You have used `,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing usage/quota feature %q", want)
		}
	}
	if !strings.Contains(js, `'用量与余量'`) {
		t.Fatal("app.js more menu missing 用量与余量 row")
	}

	cssAsset, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(cssAsset)
	for _, want := range []string{
		`.quota-card`,
		`.quota-bar`,
		`.quota-fill`,
		`.usage-tabs`,
		`.usage-grid`,
		`.usage-stat`,
		`.usage-chart`,
		`.usage-bar`,
		`.usage-drivers`,
		`.usage-sessions`,
		`--provider: #FB923C`,
		`.quota-card[data-kind="provider"]`,
		`.quota-linked`,
		`.quota-extra`,
		`.quota-extra-row`,
		`.quota-extra-bar`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css missing usage/quota rule %q", want)
		}
	}
}

// TestVideoAudioPreviewFrontend pins the mobile media preview feature: chat
// file chips recognize video/audio paths, assistant turns render compact
// inline video cards, and the modal embeds native <video>/<audio> players.
func TestVideoAudioPreviewFrontend(t *testing.T) {
	jsAsset, err := Asset("app.js")
	if err != nil {
		t.Fatalf("Asset(app.js): %v", err)
	}
	js := string(jsAsset)
	for _, want := range []string{
		`const VIDEO_EXT_RE = /\.(mp4|m4v|webm|mov|ogv|mkv|avi|3gp|flv|wmv|mpe?g)$/i;`,
		`const AUDIO_EXT_RE = /\.(mp3|wav|ogg|oga|opus|m4a|aac|flac)$/i;`,
		`function extractVideoPaths(text)`,
		`root.__videoPaths`,
		`inline-video-list`,
		`inline-video-card`,
		`inline-video-bar`,
		`inline-video-name`,
		`inline-video-open`,
		`d.isVideo`,
		`d.isAudio`,
		`preview-video`,
		`preview-audio`,
		`当前浏览器可能不支持该视频编码，可点击右上角下载`,
		`removeAttribute('src')`,
		`'视频'`,
		`'音频'`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing video/audio preview feature %q", want)
		}
	}

	cssAsset, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(cssAsset)
	for _, want := range []string{
		`.preview-video`,
		`.preview-video video`,
		`.preview-audio`,
		`.preview-audio audio`,
		`.inline-video-list`,
		`.inline-video-card`,
		`.inline-video-card video`,
		`.inline-video-bar`,
		`.inline-video-name`,
		`.inline-video-open`,
		`max-height: 62dvh;`,
		`max-height: 280px;`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css missing video/audio preview rule %q", want)
		}
	}
}

// TestWorkspaceCreationFrontend pins the directory-creation affordances added
// to the workspace picker: the inline create row, the footer new-dir button,
// and the JS handlers that create and immediately enter a directory.
func TestWorkspaceCreationFrontend(t *testing.T) {
	htmlAsset, err := Asset("index.html")
	if err != nil {
		t.Fatalf("Asset(index.html): %v", err)
	}
	html := string(htmlAsset)
	for _, want := range []string{
		`class="dir-create-row" id="dirCreateRow"`,
		`id="dirCreateInput"`,
		`placeholder="新目录名（如 my-app）"`,
		`id="dirCreateConfirm"`,
		`id="dirCreateCancel"`,
		`class="btn ghost dir-new-btn" id="dirNewBtn"`,
		`+ 新建目录`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html missing workspace creation markup %q", want)
		}
	}
	// The create row must sit between the path row and the listing.
	row := strings.Index(html, `class="dir-row"`)
	create := strings.Index(html, `id="dirCreateRow"`)
	list := strings.Index(html, `id="dirList"`)
	if !(row >= 0 && row < create && create < list) {
		t.Fatalf("dirCreateRow must sit below dir-row and above dirList: row=%d create=%d list=%d", row, create, list)
	}

	cssAsset, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(cssAsset)
	for _, want := range []string{
		`.dir-create-row { display: flex;`,
		`.dir-create-row .text-input { flex: 1;`,
		`.dir-new-btn { margin-right: auto; }`,
		`.dir-empty-actions {`,
		`flex-direction: column;`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css missing workspace creation rule %q", want)
		}
	}

	jsAsset, err := Asset("app.js")
	if err != nil {
		t.Fatalf("Asset(app.js): %v", err)
	}
	js := string(jsAsset)
	for _, want := range []string{
		`function openDirCreate()`,
		`function closeDirCreate()`,
		`async function submitDirCreate()`,
		`async function chooseDir()`,
		`dom.dirNewBtn.addEventListener('click', openDirCreate)`,
		`dom.dirCreateCancel.addEventListener('click', closeDirCreate)`,
		`dom.dirCreateConfirm.addEventListener('click', submitDirCreate)`,
		`'POST'`,
		`'/api/workspaces'`,
		`'已创建目录：'`,
		`'目录尚不存在'`,
		`'创建并进入此目录'`,
		`'创建并使用'`,
		`e.status === 404`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing workspace creation handler %q", want)
		}
	}
}

// TestMediaGalleryAndUnifiedViewerContract pins the v2.4 media work: mode
// selection is gone, the workspace browser has filter/sort/album controls, and
// one viewer handles both images and videos with native gestures.
func TestMediaGalleryAndUnifiedViewerContract(t *testing.T) {
	htmlAsset, err := Asset("index.html")
	if err != nil {
		t.Fatalf("Asset(index.html): %v", err)
	}
	html := string(htmlAsset)
	for _, gone := range []string{`id="modeChip"`, `id="modeChipValue"`} {
		if strings.Contains(html, gone) {
			t.Fatalf("index.html must not contain removed mode selector %q", gone)
		}
	}
	for _, want := range []string{
		`id="filesToolbar"`,
		`class="files-toolbar"`,
		`data-files-filter="all"`,
		`data-files-filter="media"`,
		`data-files-filter="dirs"`,
		`id="filesSortBtn"`,
		`id="filesViewBtn"`,
		`id="lightboxCounter"`,
		`id="lightboxMeta"`,
		`id="lightboxRateBtn"`,
		`id="lightboxZoomBtn"`,
		`id="lightboxCopyBtn"`,
		`id="lightboxPrev"`,
		`id="lightboxNext"`,
		`id="lightboxSlide"`,
		`id="lightboxVideo"`,
		`id="lightboxVideoError"`,
		`id="lightboxStrip"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html missing media gallery markup %q", want)
		}
	}

	jsAsset, err := Asset("app.js")
	if err != nil {
		t.Fatalf("Asset(app.js): %v", err)
	}
	js := string(jsAsset)
	for _, gone := range []string{`modeChip`, `body.mode =`, `newPrefs.mode =`} {
		if strings.Contains(js, gone) {
			t.Fatalf("app.js must not reference removed mode UI %q", gone)
		}
	}
	for _, want := range []string{
		`heic|heif|tiff?`,
		`3gp|flv|wmv|mpe?g`,
		`function fileThumbURL(path, width)`,
		`'/api/files/thumb?'`,
		`function openMediaViewer(items, startIndex)`,
		`function openLightbox(path, name)`,
		`function collectMessageMedia(root)`,
		`grock_files_view_v1`,
		`grock_files_sort_v1`,
		`state.filesEntries`,
		`grid-mode`,
		`grid-media`,
		`media-tile `,
		`is-video`,
		`lightboxSlide`,
		`lightboxVideo`,
		`pointerdown`,
		`function toggleDoubleTapZoom(`,
		`function onLightboxPointerMove(`,
		`ArrowLeft`,
		`ArrowRight`,
		`全屏`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing media gallery behavior %q", want)
		}
	}

	cssAsset, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(cssAsset)
	for _, want := range []string{
		`.files-toolbar`,
		`.files-filters`,
		`.files-pill`,
		`.file-thumb-wrap`,
		`.file-thumb`,
		`.file-thumb-badge`,
		`.files-list.grid-mode`,
		`.grid-dirs`,
		`.grid-dir-chip`,
		`.grid-media`,
		`.media-tile`,
		`.media-tile-badge`,
		`.media-tile-fallback`,
		`.media-tile-file`,
		`.lightbox-top`,
		`.lightbox-counter`,
		`.lightbox-nav`,
		`.lightbox-stage`,
		`.lightbox-strip`,
		`.lightbox.chrome-hidden`,
		`repeat(3, minmax(0, 1fr))`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css missing media gallery rule %q", want)
		}
	}
}

// TestWaitingQueueTrayContract pins the waiting-queue tray (等待区) surface:
// the tray markup, the WS/HTTP queue protocol wiring, edit/delete/steer
// actions in app.js, and the Obsidian Glass tray styling in app.css.
func TestWaitingQueueTrayContract(t *testing.T) {
	htmlAsset, err := Asset("index.html")
	if err != nil {
		t.Fatalf("Asset(index.html): %v", err)
	}
	html := string(htmlAsset)
	for _, want := range []string{
		`id="queueTray"`,
		`id="queueTitle"`,
		`id="queueList"`,
		`id="queueResumeBtn"`,
		`id="queueToggleBtn"`,
		`class="queue-tray"`,
		`class="queue-dot"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html missing queue tray markup %q", want)
		}
	}
	// The tray must sit above the composer card, not inside it.
	tray := strings.Index(html, `id="queueTray"`)
	card := strings.Index(html, `class="composer" id="composer"`)
	if tray < 0 || card < 0 || tray > card {
		t.Fatalf("queueTray must sit above the composer card: tray=%d card=%d", tray, card)
	}
	// #sendBtn and #stopBtn must coexist so a busy turn offers both.
	if !strings.Contains(html, `id="sendBtn"`) || !strings.Contains(html, `id="stopBtn"`) {
		t.Fatal("sendBtn and stopBtn must both remain in the composer")
	}

	jsAsset, err := Asset("app.js")
	if err != nil {
		t.Fatalf("Asset(app.js): %v", err)
	}
	js := string(jsAsset)
	for _, want := range []string{
		`queueItems: []`,
		`queuePaused: false`,
		`queueCollapsed: false`,
		`queueEditingId: null`,
		`queue_updated`,
		`queue_ack`,
		`function onQueueUpdated(frame)`,
		`function onQueueAck(frame)`,
		`function renderQueueTray()`,
		`function steerQueuedItem(itemId, btn)`,
		`function saveQueueEdit(itemId, newText)`,
		`function deleteQueuedItem(itemId, btn)`,
		`function resumeQueue()`,
		`/queue/`,
		`/queue/resume`,
		`/steer`,
		`classList.toggle('queue-mode', state.busy)`,
		`dom.sendBtn.hidden = false`,
		`dom.sendBtn.disabled = !hasContent`,
		`'已加入等待区'`,
		`'已插话注入当前回合'`,
		`'已更新等待区消息'`,
		`steer-tag`,
		`payload.steered`,
		`bolt: '<path d="M13 2 4 14h7l-1 8 9-12h-7z"/>',`,
		`svg(ICONS.bolt, 'steer-tag-icon')`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing queue tray behavior %q", want)
		}
	}

	cssAsset, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(cssAsset)
	for _, want := range []string{
		`.queue-tray {`,
		`background: rgba(20, 20, 26, 0.88);`,
		`backdrop-filter: blur(16px);`,
		`border-radius: 14px;`,
		`box-shadow: var(--specular);`,
		`.queue-tray.paused`,
		`rgba(245, 158, 11, 0.35)`,
		`.queue-dot {`,
		`.queue-list {`,
		`max-height: 180px;`,
		`overflow-y: auto;`,
		`-webkit-line-clamp: 2;`,
		`.queue-act.steer`,
		`.queue-act.edit`,
		`.queue-act.del`,
		`.queue-edit-input`,
		`.send-btn.queue-mode`,
		`.steer-tag`,
		`.steer-tag-icon svg {`,
		`.msg-user.steered .bubble p:first-of-type`,
		`font-size: 10.5px;`,
		`color: #FBBF24;`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css missing queue tray rule %q", want)
		}
	}
}

// TestCompanionFrontendContract pins the independent Companion entry: the
// pinned drawer card, topbar avatar, profile/brain sheet and the WeChat-style
// bubble renderer must all stay embedded in the PWA assets.
func TestCompanionFrontendContract(t *testing.T) {
	htmlData, err := Asset("index.html")
	if err != nil {
		t.Fatalf("Asset(index.html): %v", err)
	}
	html := string(htmlData)
	for _, want := range []string{
		`id="drawerCompanionBtn"`,
		`id="companionTopBtn"`,
		`id="companionProfileBtn"`,
		`id="companionSheet"`,
		`id="companionSheetBody"`,
		`id="companionTabProfile"`,
		`id="companionTabBrain"`,
		`id="headerCompanionAvatar"`,
		`id="drawerCompanionUnread"`,
		`id="topCompanionDot"`,
		`data-close-companion`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html missing companion markup %q", want)
		}
	}
	// The pinned card must live between the drawer head and session search.
	head := strings.Index(html, `class="drawer-head"`)
	entry := strings.Index(html, `id="drawerCompanionBtn"`)
	search := strings.Index(html, `class="session-search"`)
	if !(head >= 0 && head < entry && entry < search) {
		t.Fatalf("drawer companion card misplaced: head=%d entry=%d search=%d", head, entry, search)
	}

	jsData, err := Asset("app.js")
	if err != nil {
		t.Fatalf("Asset(app.js): %v", err)
	}
	js := string(jsData)
	for _, want := range []string{
		`const COMPANION_SESSION_ID = 'companion_main';`,
		`openCompanion`,
		`splitCompanionBubbles`,
		`cleanCompanionText`,
		`humanizeToolActivity`,
		`renderCompanionAssistantBubbles`,
		`renderCompanionWelcome`,
		`/api/companion`,
		`/api/companion/profile`,
		`/api/companion/memory`,
		`/api/companion/pulse`,
		`companion_updated`,
		`dataset.companion =`,
		`dataset.companionInternals =`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing companion contract %q", want)
		}
	}

	cssData, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(cssData)
	for _, want := range []string{
		`.companion-entry`,
		`.companion-avatar`,
		`.companion-bubble`,
		`.companion-welcome`,
		`.companion-sheet-body`,
		`.companion-mind-editor`,
		`data-companion="true"`,
		`--companion-rgb`,
		`display: none !important;`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css missing companion rule %q", want)
		}
	}
}

// TestMobileWeChatNavigationContract pins the sub-760px WeChat-style
// one-handed navigation: the drawer doubles as a full-screen session-list
// home, #main slides in as the detail screen, and the same #menuBtn becomes a
// back chevron. Desktop drawer behaviour must remain untouched.
func TestMobileWeChatNavigationContract(t *testing.T) {
	htmlData, err := Asset("index.html")
	if err != nil {
		t.Fatalf("Asset(index.html): %v", err)
	}
	html := string(htmlData)
	for _, want := range []string{
		`data-mobile-view="list"`,
		`id="mobileNewBtn"`,
		`id="drawerNewBtn"`,
		`id="drawerImportBtn"`,
		`id="drawerCompanionBtn"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html missing mobile nav markup %q", want)
		}
	}
	// The mobile pill must live inside the drawer footer thumb zone.
	foot := strings.Index(html, `class="drawer-foot"`)
	pill := strings.Index(html, `id="mobileNewBtn"`)
	if foot < 0 || pill < 0 || pill < foot {
		t.Fatalf("mobileNewBtn must sit in .drawer-foot: foot=%d pill=%d", foot, pill)
	}

	jsData, err := Asset("app.js")
	if err != nil {
		t.Fatalf("Asset(app.js): %v", err)
	}
	js := string(jsData)
	for _, want := range []string{
		`function isMobileNav()`,
		`(max-width: 759px)`,
		`function setMobileView(`,
		`function enterMobileDetail(`,
		`function showMobileList(`,
		`function syncMobileNavChrome(`,
		`mobileView: 'list'`,
		`mobileHistoryPushed: false`,
		`MENU_ICON_BACK`,
		`M15 6l-6 6 6 6`,
		`返回会话列表`,
		`dataset.mobileView = next`,
		`grockView: 'detail'`,
		`showMobileList({ fromHistory: true })`,
		`window.addEventListener('popstate'`,
		`dom.mobileNewBtn.addEventListener('click'`,
		`__grockHandleBack`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing mobile nav behavior %q", want)
		}
	}
	// Mobile must not auto-close the drawer when opening usage/push sheets.
	if !strings.Contains(js, `if (!isMobileNav()) closeDrawer(); openUsageSheet();`) {
		t.Fatal("app.js must keep the mobile list visible when opening the usage sheet")
	}

	cssData, err := Asset("app.css")
	if err != nil {
		t.Fatalf("Asset(app.css): %v", err)
	}
	css := string(cssData)
	for _, want := range []string{
		`@media (max-width: 759px)`,
		`#app[data-mobile-view="list"] .drawer`,
		`#app[data-mobile-view="detail"] .drawer`,
		`translateX(-24%)`,
		`min-height: 58px`,
		`.mobile-new-btn`,
		`max(10px, env(safe-area-inset-bottom`,
		`@keyframes mobile-main-in`,
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css missing WeChat-style mobile rule %q", want)
		}
	}

	// Overlay ladder must always paint above the full-screen drawer (z 50).
	wantZ := []struct {
		sel string
		z   int
	}{
		{".drawer {", 50},
		{".sheet {", 65},
		{".modal {", 75},
		{".files-sheet {", 80},
		{".file-modal {", 88},
		{".lightbox {", 95},
		{".toast {", 100},
	}
	for _, tc := range wantZ {
		start := strings.Index(css, tc.sel)
		if start < 0 {
			t.Fatalf("app.css missing %q block", tc.sel)
		}
		end := strings.Index(css[start:], "}")
		if end < 0 {
			t.Fatalf("%q block unterminated", tc.sel)
		}
		block := css[start : start+end]
		got := 0
		if _, err := fmt.Sscanf(block[strings.Index(block, "z-index:"):], "z-index: %d", &got); err != nil || got != tc.z {
			t.Fatalf("%s z-index = %d (err=%v), want %d; block:\n%s", tc.sel, got, err, tc.z, block)
		}
	}

	// Overlay history & popstate back-key interception (lightbox, sheets, modals).
	for _, want := range []string{
		`function popHistorySilently()`,
		`function pushOverlayHistory(tag)`,
		`function popOverlayHistoryIfMatching(tag, opts)`,
		`function hasOpenOverlay()`,
		`function closeTopOverlay(opts)`,
		`pushOverlayHistory('lightbox')`,
		`popOverlayHistoryIfMatching('lightbox', opts)`,
		`if (hasOpenOverlay())`,
		`closeTopOverlay({ fromHistory: true })`,
	} {
		if !strings.Contains(js, want) {
			t.Fatalf("app.js missing overlay back-key contract token %q", want)
		}
	}
}

func TestStudioFrontendAssets(t *testing.T) {
	h := Handler()
	for _, tc := range []struct {
		path  string
		ctype string
		token string
	}{
		{"/studio.css", "text/css", ".studio-view"},
		{"/studio.js", "text/javascript", "window.__grockStudio"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", tc.path, rec.Code)
		}
		if !strings.HasPrefix(rec.Header().Get("Content-Type"), tc.ctype) {
			t.Fatalf("%s content-type = %q", tc.path, rec.Header().Get("Content-Type"))
		}
		if !strings.Contains(rec.Body.String(), tc.token) {
			t.Fatalf("%s missing %q", tc.path, tc.token)
		}
	}

	htmlBytes, err := Asset("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlBytes)
	for _, want := range []string{`id="drawerStudioBtn"`, `id="studioTopBtn"`, `id="studioView"`, `/studio.css`, `/studio.js`} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html missing %q", want)
		}
	}
}

func TestHandlerWithDirLiveOverride(t *testing.T) {
	dir := t.TempDir()
	customJS := []byte("/* live disk override */\nwindow.__grockStudioLiveTest = true;\n")
	if err := os.WriteFile(filepath.Join(dir, "studio.js"), customJS, 0o644); err != nil {
		t.Fatal(err)
	}
	// Non-allowlisted file must still return 404 even if present in dir.
	if err := os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("nope"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := HandlerWithDir(dir)

	// 1. Allowlisted file served from disk with no-store cache control.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/studio.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /studio.js = %d", rec.Code)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control=no-store from disk, got %q", rec.Header().Get("Cache-Control"))
	}
	if !strings.Contains(rec.Body.String(), "__grockStudioLiveTest") {
		t.Fatalf("expected disk override body, got %q", rec.Body.String())
	}

	// 2. Absent file in dir falls back to embedded FS with no-cache.
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/studio.css", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /studio.css fallback = %d", rec2.Code)
	}
	if rec2.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("expected Cache-Control=no-cache for embedded fallback, got %q", rec2.Header().Get("Cache-Control"))
	}
	if !strings.Contains(rec2.Body.String(), ".studio-view") {
		t.Fatalf("expected embedded studio.css fallback content")
	}

	// 3. Non-allowlisted path returns 404.
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/secret.txt", nil))
	if rec3.Code != http.StatusNotFound {
		t.Fatalf("GET /secret.txt = %d, want 404", rec3.Code)
	}
}
