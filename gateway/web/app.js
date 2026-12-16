/* Grock PWA — Obsidian Studio (v2.2)
 *
 * Wire contract with the native Android shell (MainActivity.java):
 *   window.GrockNative.getToken() / openSettings() / startVoiceInput()
 *   window.GrockNative.vibrate(ms) / copyText(text)
 *   window.__grockOnVoiceResult(text)
 *   window.__grockOpenSession(sessionId)
 *   window.__grockHandleBack() -> boolean
 *   window.__grockCloseDrawer() -> boolean  (legacy fallback)
 *
 * Streaming contract: `delta` frames render immediately; `seq_sync` only
 * advances lastSeq so coalesced text is never rendered twice. A reconnect
 * passes lastSeq to /ws and the server backfills from that cursor.
 */
'use strict';

/* ------------------------------------------------------------------ */
/* tiny DOM helpers                                                    */
/* ------------------------------------------------------------------ */

const $ = (id) => document.getElementById(id);
const isNative = () => !!window.GrockNative;
const OPEN = 1;

function mk(tag, cls, text) {
  const node = document.createElement(tag);
  if (cls) node.className = cls;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

function svg(paths, cls) {
  const span = document.createElement('span');
  if (cls) span.className = cls;
  span.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true">' + paths + '</svg>';
  return span;
}

const ICONS = {
  copy: '<path d="M9 9h9v11H9zM6 15H4V4h9v2"/>',
  chevron: '<path d="m6 9 6 6 6-6"/>',
  terminal: '<path d="m5 8 4 4-4 4M12 16h7"/>',
  edit: '<path d="M4 20h4L20 8l-4-4L4 16z"/>',
  close: '<path d="M6 6l12 12M18 6 6 18"/>',
  folder: '<path d="M3 7.5h6L11 10h10v9.5H3z"/>',
  video: '<rect x="3" y="4.5" width="18" height="15" rx="2.5"/><path d="m10 9 5 3-5 3z" fill="currentColor" stroke="none"/>',
  audio: '<path d="M9 18V5l12-2v13"/><circle cx="6" cy="18" r="3"/><circle cx="18" cy="16" r="3"/>',
  check: '<path d="m5 12 4.5 4.5L19 7"/>',
  chevronRight: '<path d="m9 6 6 6-6 6"/>',
  bolt: '<path d="M13 2 4 14h7l-1 8 9-12h-7z"/>',
  x: '<path d="M6 6l12 12M18 6 6 18"/>',
  dot: '<circle cx="12" cy="12" r="3" fill="currentColor" stroke="none"/>'
};

/* ------------------------------------------------------------------ */
/* state                                                               */
/* ------------------------------------------------------------------ */

const state = {
  token: '',
  native: false,
  health: null,
  sessions: [],
  drivers: [],
  driverConfigs: {},
  driverConfigLoading: {},
  sessionId: null,
  session: null,
  newDriver: 'agy',
  newCwd: '',
  newPrefs: { provider: '', model: '', thought_level: '' },
  creating: null,
  dirCurrent: '',
  dirParent: '',
  attachments: [],
  lastSeq: 0,
  ws: null,
  wsState: 'offline',
  lastFrameAt: 0,
  reconnectAttempt: 0,
  reconnectTimer: null,
  pingTimer: null,
  refreshTimer: null,
  busy: false,
  usageSinceTurn: false,
  hydrateUntil: 0,
  authoritativeStatus: '',
  queuedPerms: [],
  hydrateTimer: null,
  streamBubbles: { text: null, thought: null },
  toolCards: new Map(),
  permCards: new Map(),
  pendingPerms: new Map(),
  codeStore: new Map(),
  codeSeq: 0,
  confirmResolve: null,
  toastTimer: null,
  sheetKind: '',
  usageRange: 'today',
  usageToken: 0,
  sessionSearch: '',
  contextUsage: null,
  pendingPrompt: null,
  queueItems: [],
  queuePaused: false,
  queueCollapsed: false,
  queueEditingId: null,
  historySessionId: '',
  historyOldestSeq: 0,
  historyHasMore: false,
  historyLoading: false,
  historyPrepend: false,
  historyPrependKeys: null,
  historicalRender: false,
  suppressScroll: false,
  filesDir: '',
  filesParent: '',
  filesRoot: '',
  filesTab: 'files',
  filesEntries: [],
  filesFilter: 'all',
  filesView: 'list',
  filesSort: 'name',
  gitDir: '',
  gitData: null,
  filePreview: null,
  mediaViewer: null,
  companionMode: false,
  mobileView: 'list',
  mobileHistoryPushed: false,
  ignorePopstate: 0,
  ignorePopstateTimer: null,
  companionProfile: null,
  companionPulseLog: [],
  companionLiveActivity: '',
  companionTab: 'profile',
  companionMemoryFiles: [],
  companionActiveMindKey: 'soul'
};

const FILES_VIEW_KEY = 'grock_files_view_v1';
const FILES_SORT_KEY = 'grock_files_sort_v1';
const COMPANION_SESSION_ID = 'companion_main';

let dom = {};

/* Mobile/native shells get soft-keyboard-friendly Enter semantics. */
function isCoarsePointer() {
  try { return !!(window.matchMedia && window.matchMedia('(pointer: coarse)').matches); } catch (e) { return false; }
}
function isMobileComposer() { return !!state.native || isCoarsePointer(); }

/* WeChat-style one-handed home <-> detail navigation kicks in below 760px.
 * Keep this in sync with the `@media (max-width: 759px)` block in app.css. */
function isMobileNav() {
  try { return !!(window.matchMedia && window.matchMedia('(max-width: 759px)').matches); } catch (e) { return false; }
}

const MENU_ICON_HAMBURGER = '<path d="M4 9h16M4 15h16" />';
const MENU_ICON_BACK = '<path d="M15 6l-6 6 6 6" />';

const THOUGHT = [
  { value: 'low', name: 'Low', label: '低', desc: '快速响应，轻量推理' },
  { value: 'medium', name: 'Medium', label: '中', desc: '速度与深度平衡' },
  { value: 'high', name: 'High', label: '高', desc: '更深入的推理' },
  { value: 'xhigh', name: 'Extra High', label: '极高', desc: '极致推理深度，适合难题' }
];

const MODE_META = {
  'default': { label: '询问', desc: '每次修改前询问你' },
  'accept-edits': { label: '改文件', desc: '自动接受文件编辑' },
  'accept_edits': { label: '改文件', desc: '自动接受文件编辑' },
  'acceptedits': { label: '改文件', desc: '自动批准编辑类工具' },
  'dontask': { label: '拒绝', desc: '不询问，直接拒绝需审批操作' },
  'auto': { label: '自动', desc: '自动执行命令与修改' },
  'plan': { label: '仅规划', desc: '只规划步骤，不修改代码' },
  'full-auto': { label: '自动', desc: '跳过审批与沙箱，完全自动执行' },
  'full_auto': { label: '自动', desc: '跳过审批与沙箱，完全自动执行' },
  'workspace-write': { label: '工作区', desc: '仅允许在当前工作目录写入' },
  'workspace_write': { label: '工作区', desc: '仅允许在当前工作目录写入' },
  'read-only': { label: '只读', desc: '只读模式，禁止修改文件' },
  'read_only': { label: '只读', desc: '只读模式，禁止修改文件' },
  'yolo': { label: 'YOLO', desc: '全自动免审批：自动放行所有工具与命令请求' }
};

const AGY_MODES = [
  { value: 'default', name: 'Default', desc: '每次操作前询问你' },
  { value: 'accept-edits', name: 'Accept Edits', desc: '自动修改文件，命令仍需确认' },
  { value: 'auto', name: 'Auto', desc: '自动执行，尽量减少打断' },
  { value: 'plan', name: 'Plan', desc: '仅规划步骤，不改动代码' },
  { value: 'yolo', name: 'YOLO', desc: '全自动免审批：自动放行所有工具与命令请求' }
];

const QODER_MODES = [
  { value: 'default', name: 'Default', desc: '每次操作前询问你' },
  { value: 'acceptEdits', name: 'Accept Edits', desc: '自动批准编辑类工具' },
  { value: 'auto', name: 'Auto', desc: '自动执行，尽量减少打断' },
  { value: 'dontAsk', name: 'Don\'t Ask', desc: '不询问，直接拒绝需审批操作' },
  { value: 'yolo', name: 'YOLO', desc: '全自动免审批：自动放行所有工具与命令请求' }
];

const CODEX_MODES = [
  { value: 'full-auto', name: 'Full Auto', desc: '跳过审批与沙箱，完全自动执行' },
  { value: 'workspace-write', name: 'Workspace Write', desc: '仅允许在当前工作目录写入' },
  { value: 'read-only', name: 'Read Only', desc: '只读模式，禁止修改文件' }
];

/* ------------------------------------------------------------------ */
/* token / api                                                         */
/* ------------------------------------------------------------------ */

const TOKEN_KEY = 'grock_token';

function resolveToken() {
  let fromUrl = '';
  try { fromUrl = new URL(location.href).searchParams.get('token') || ''; } catch (e) { /* ignore */ }
  let fromNative = '';
  try {
    if (window.GrockNative && typeof window.GrockNative.getToken === 'function') {
      fromNative = String(window.GrockNative.getToken() || '');
    }
  } catch (e) { /* bridge may throw on old shells */ }
  let stored = '';
  try { stored = localStorage.getItem(TOKEN_KEY) || ''; } catch (e) { /* private mode */ }
  const token = (fromUrl || fromNative || stored || '').trim();
  state.token = token;
  state.native = isNative();
  if (token) {
    try { localStorage.setItem(TOKEN_KEY, token); } catch (e) { /* ignore */ }
  }
}

class ApiError extends Error {
  constructor(message, status) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
  }
}

async function api(path, opts = {}) {
  const headers = Object.assign({}, opts.headers || {});
  if (state.token) headers.Authorization = 'Bearer ' + state.token;
  let body = opts.body;
  if (body !== undefined && body !== null && !(body instanceof FormData)) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(body);
  }
  const res = await fetch(path, {
    method: opts.method || 'GET',
    headers,
    body,
    cache: 'no-store'
  });
  const text = await res.text();
  let data = null;
  if (text) {
    try { data = JSON.parse(text); } catch (e) { data = text; }
  }
  if (!res.ok) {
    const msg = data && typeof data === 'object' && data.error ? data.error : (res.status + ' ' + res.statusText);
    if (res.status === 401 && !opts.noUnlock) showUnlock('');
    throw new ApiError(String(msg), res.status);
  }
  return data;
}

function setToken(value) {
  state.token = String(value || '').trim();
  try { localStorage.setItem(TOKEN_KEY, state.token); } catch (e) { /* ignore */ }
  updateApkLink();
}

/* ------------------------------------------------------------------ */
/* per-session composer drafts                                         */
/* ------------------------------------------------------------------ */

const DRAFTS_KEY = 'grock_drafts_v1';
const DRAFTS_LIMIT = 50;

function draftKey(sessionId) {
  return sessionId || '__new__';
}

function loadDrafts() {
  try {
    const raw = localStorage.getItem(DRAFTS_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw);
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return {};
    const out = {};
    for (const key of Object.keys(parsed)) {
      if (typeof parsed[key] === 'string') out[key] = parsed[key];
    }
    return out;
  } catch (e) {
    return {};
  }
}

function persistDrafts(map) {
  try {
    const keys = Object.keys(map);
    if (!keys.length) { localStorage.removeItem(DRAFTS_KEY); return; }
    localStorage.setItem(DRAFTS_KEY, JSON.stringify(map));
  } catch (e) { /* private mode / quota */ }
}

function getDraft(sessionId) {
  const map = loadDrafts();
  return map[draftKey(sessionId)] || '';
}

function saveDraft(sessionId, value) {
  const key = draftKey(sessionId);
  const text = String(value === undefined || value === null ? '' : value);
  const map = loadDrafts();
  // Re-insert on every write so the insertion order tracks recency.
  delete map[key];
  if (text.trim()) map[key] = text;
  const keys = Object.keys(map);
  if (keys.length > DRAFTS_LIMIT) {
    for (const stale of keys.slice(0, keys.length - DRAFTS_LIMIT)) delete map[stale];
  }
  persistDrafts(map);
}

function clearDraft(sessionId) {
  const key = draftKey(sessionId);
  const map = loadDrafts();
  if (!Object.prototype.hasOwnProperty.call(map, key)) return;
  delete map[key];
  persistDrafts(map);
}

function saveCurrentDraft() {
  if (!dom.promptInput) return;
  saveDraft(state.sessionId, dom.promptInput.value || '');
}

function restoreDraft(sessionId) {
  if (!dom.promptInput) return;
  dom.promptInput.value = getDraft(sessionId);
  resizeInput();
  updateSendEnabled();
}

/* ------------------------------------------------------------------ */
/* feedback                                                            */
/* ------------------------------------------------------------------ */

function toast(message, kind) {
  if (!dom.toast) return;
  dom.toast.textContent = String(message || '');
  dom.toast.className = 'toast' + (kind === 'error' ? ' error' : '');
  dom.toast.hidden = false;
  clearTimeout(state.toastTimer);
  state.toastTimer = setTimeout(() => { dom.toast.hidden = true; }, kind === 'error' ? 3600 : 2100);
}

function buzz(ms) {
  try {
    if (window.GrockNative && typeof window.GrockNative.vibrate === 'function') {
      window.GrockNative.vibrate(Math.max(20, Math.min(35, ms || 24)));
    }
  } catch (e) { /* ignore */ }
}

async function copyText(text) {
  const value = String(text === undefined || text === null ? '' : text);
  buzz(20);
  if (window.GrockNative && typeof window.GrockNative.copyText === 'function') {
    try { window.GrockNative.copyText(value); toast('已复制'); return; } catch (e) { /* fall through */ }
  }
  try { await navigator.clipboard.writeText(value); toast('已复制'); return; } catch (e) { /* fall through */ }
  const ta = mk('textarea');
  ta.value = value;
  ta.style.position = 'fixed';
  ta.style.opacity = '0';
  document.body.appendChild(ta);
  ta.select();
  try { document.execCommand('copy'); toast('已复制'); } catch (e) { toast('复制失败', 'error'); }
  document.body.removeChild(ta);
}

function showBanner(text, error) {
  if (!dom.banner) return;
  dom.banner.textContent = String(text || '');
  dom.banner.className = 'banner' + (error ? ' error' : '');
  dom.banner.hidden = false;
}

function hideBanner() { if (dom.banner) dom.banner.hidden = true; }

/* ------------------------------------------------------------------ */
/* markdown (escape first, then a deliberately small subset)           */
/* ------------------------------------------------------------------ */

function escapeHtml(value) {
  return String(value === undefined || value === null ? '' : value)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

const IMAGE_EXT_RE = /\.(png|jpe?g|webp|gif|svg|bmp|avif|heic|heif|tiff?)$/i;
const VIDEO_EXT_RE = /\.(mp4|m4v|webm|mov|ogv|mkv|avi|3gp|flv|wmv|mpe?g)$/i;
const AUDIO_EXT_RE = /\.(mp3|wav|ogg|oga|opus|m4a|aac|flac)$/i;
const FILE_EXT_RE = /\.(md|markdown|txt|log|json|jsonl|ya?ml|toml|ini|conf|sh|bash|zsh|py|go|rs|c|h|cc|cpp|java|kt|ts|tsx|js|jsx|mjs|css|scss|html?|xml|svg|pdf|csv|tsv|sql|env)$/i;

function baseName(p) {
  const parts = String(p || '').split(/[\\/]/).filter(Boolean);
  return parts.length ? parts[parts.length - 1] : String(p || '');
}

function sessionCwd() {
  if (state.session && state.session.cwd) return state.session.cwd;
  return state.newCwd || '';
}

function joinFsPath(base, rel) {
  let r = String(rel || '').replace(/\\/g, '/');
  if (!r) return '';
  if (r.startsWith('/')) return r;
  if (/^[A-Za-z]:\//.test(r)) return r;
  const b = String(base || '').replace(/\\/g, '/').replace(/\/+$/, '');
  return b ? b + '/' + r.replace(/^\.\//, '') : '';
}

function fileUrlToPath(href) {
  let s = String(href || '').trim();
  const hashIdx = s.indexOf('#');
  if (hashIdx >= 0) s = s.slice(0, hashIdx);
  const m = /^file:\/\/([^/]*)?(\/.*)$/i.exec(s);
  if (!m) return '';
  let p = m[2] || '';
  try { p = decodeURIComponent(p); } catch (e) { /* keep raw */ }
  if (/^\/[A-Za-z]:\//.test(p)) p = p.slice(1);
  return p;
}

function parseLineRange(value) {
  const m = /#?L(\d+)(?:-L?(\d+))?/.exec(String(value || ''));
  if (!m) return null;
  const start = Number(m[1]) || 0;
  const end = Number(m[2] || m[1]) || start;
  return start > 0 ? { start: start, end: Math.max(start, end) } : null;
}

// localPathFromRef maps a markdown link/image target to an absolute local
// path. http(s), data and blob URLs deliberately return ''.
function localPathFromRef(raw) {
  let s = String(raw || '').trim();
  if (!s) return '';
  if (/^(https?:|data:|blob:|mailto:)/i.test(s)) return '';
  const hashIdx = s.indexOf('#');
  if (hashIdx >= 0) s = s.slice(0, hashIdx);
  if (/^file:/i.test(s)) return fileUrlToPath(s);
  let path = s;
  try { path = decodeURIComponent(s); } catch (e) { /* keep raw */ }
  if (!path || path.startsWith('//')) return '';
  if (path.startsWith('/')) return path;
  if (!FILE_EXT_RE.test(path) && !IMAGE_EXT_RE.test(path) && !VIDEO_EXT_RE.test(path) && !AUDIO_EXT_RE.test(path)) return '';
  return joinFsPath(sessionCwd(), path);
}

function isLocalFileRef(raw) {
  const s = String(raw || '').trim();
  if (/^file:/i.test(s)) return true;
  if (/^(https?:|data:|blob:|mailto:)/i.test(s)) return false;
  const p = s.split('#')[0];
  if (!p || p.startsWith('//')) return false;
  return FILE_EXT_RE.test(p) || IMAGE_EXT_RE.test(p) || VIDEO_EXT_RE.test(p) || AUDIO_EXT_RE.test(p);
}

function fileRawURL(path, download) {
  const q = new URLSearchParams();
  q.set('path', String(path || ''));
  if (state.token) q.set('token', state.token);
  if (download) q.set('download', '1');
  return '/api/files/raw?' + q.toString();
}

function fileThumbURL(path, width) {
  const q = new URLSearchParams();
  q.set('path', String(path || ''));
  q.set('w', String(width || 360));
  if (state.token) q.set('token', state.token);
  return '/api/files/thumb?' + q.toString();
}

function readStoredPref(key, allowed, fallback) {
  try {
    const value = localStorage.getItem(key);
    if (value && allowed.indexOf(value) >= 0) return value;
  } catch (e) { /* storage unavailable */ }
  return fallback;
}

function loadFilesPrefs() {
  state.filesView = readStoredPref(FILES_VIEW_KEY, ['list', 'grid'], 'list');
  state.filesSort = readStoredPref(FILES_SORT_KEY, ['name', 'time', 'size'], 'name');
}

function saveFilesPrefs() {
  try { localStorage.setItem(FILES_VIEW_KEY, state.filesView); } catch (e) { /* ignore */ }
  try { localStorage.setItem(FILES_SORT_KEY, state.filesSort); } catch (e) { /* ignore */ }
}

function fileChipHtml(label, path, range) {
  let attrs = ' href="#" class="file-chip" data-file-path="' + escapeHtml(path) + '"';
  if (range) attrs += ' data-line-start="' + range.start + '" data-line-end="' + range.end + '"';
  return '<a' + attrs + '>' + (label || escapeHtml(baseName(path))) + '</a>';
}

function renderInlineImage(alt, src) {
  const safeAlt = escapeHtml(alt || '');
  const raw = String(src || '').trim().replace(/&amp;/g, '&');
  if (/^https?:\/\//i.test(raw)) {
    const remoteName = baseName(raw.split('?')[0].split('#')[0]);
    return '<img class="md-img" data-lightbox-path="' + escapeHtml(raw) + '" data-file-name="' +
      escapeHtml(remoteName) + '" src="' + escapeHtml(raw) + '" alt="' + safeAlt + '" loading="lazy"/>';
  }
  if (/^(data:image\/|blob:)/i.test(raw)) {
    return '<img class="md-img" src="' + escapeHtml(raw) + '" alt="' + safeAlt + '" loading="lazy"/>';
  }
  const path = localPathFromRef(raw);
  if (!path) return escapeHtml(alt || raw);
  if (VIDEO_EXT_RE.test(path) || AUDIO_EXT_RE.test(path)) {
    return fileChipHtml(escapeHtml(alt || baseName(path)), path);
  }
  return '<img class="md-img" data-lightbox-path="' + escapeHtml(path) +
    '" data-file-name="' + escapeHtml(baseName(path)) + '" src="' + escapeHtml(fileRawURL(path)) +
    '" alt="' + safeAlt + '" loading="lazy"/>';
}

function inlineFormat(text) {
  const codes = [];
  const images = [];
  let s = String(text || '');
  s = s.replace(/!\[([^\]]*)\]\(([^)\s]+)\)/g, (m, alt, src) => {
    images.push({ alt: alt, src: src });
    return '\u0001IM' + (images.length - 1) + '\u0001';
  });
  s = s.replace(/`([^`\n]+)`/g, (m, code) => {
    codes.push(code);
    return '\u0001IC' + (codes.length - 1) + '\u0001';
  });
  s = s.replace(/\*\*([^*\n]+)\*\*/g, '<strong>$1</strong>');
  s = s.replace(/__([^_\n]+)__/g, '<strong>$1</strong>');
  s = s.replace(/(^|[\s(（])\*([^*\n]+)\*/g, '$1<em>$2</em>');
  s = s.replace(/~~([^~\n]+)~~/g, '<del>$1</del>');
  s = s.replace(/\[([^\]]+)\]\(([^)\s]+)\)/g, (m, label, href) => {
    const raw = href.replace(/&amp;/g, '&');
    if (isLocalFileRef(raw)) {
      const path = localPathFromRef(raw);
      if (!path) return label;
      return fileChipHtml(label, path, parseLineRange(raw));
    }
    if (!/^(https?:\/\/|mailto:|\/|#)/i.test(raw)) return label;
    return '<a href="' + escapeHtml(raw) + '" target="_blank" rel="noopener noreferrer">' + label + '</a>';
  });
  s = s.replace(/\u0001IM(\d+)\u0001/g, (m, i) => renderInlineImage(images[Number(i)].alt, images[Number(i)].src));
  s = s.replace(/\u0001IC(\d+)\u0001/g, (m, i) => '<code>' + codes[Number(i)] + '</code>');
  return s;
}

// decorateRendered turns bare absolute local paths in rendered markdown into
// tappable file chips without ever touching code blocks or links.
const PATH_CHIP_RE = /(^|[\s(（\[>"'`])((?:\/(?:[A-Za-z0-9._@+-]+\/)*[A-Za-z0-9._@+-]+\.[A-Za-z0-9]{1,8})(?::(\d+)(?:-(\d+))?)?)(?=$|[\s)）\]"'`.,;:!?，。；：])/g;

function chipifyTextNode(node) {
  const text = node.nodeValue || '';
  if (text.length < 4) return;
  PATH_CHIP_RE.lastIndex = 0;
  if (!PATH_CHIP_RE.test(text)) return;
  const frag = document.createDocumentFragment();
  let last = 0;
  let m;
  PATH_CHIP_RE.lastIndex = 0;
  while ((m = PATH_CHIP_RE.exec(text))) {
    const full = m[2];
    const pathOnly = full.replace(/:\d+(?:-\d+)?$/, '');
    if (!(FILE_EXT_RE.test(pathOnly) || IMAGE_EXT_RE.test(pathOnly) || VIDEO_EXT_RE.test(pathOnly) || AUDIO_EXT_RE.test(pathOnly))) continue;
    if (/^\/(api|ws|download)\//.test(pathOnly)) continue;
    const start = m.index + m[1].length;
    if (start > last) frag.appendChild(document.createTextNode(text.slice(last, start)));
    const a = document.createElement('a');
    a.href = '#';
    a.className = 'file-chip';
    a.dataset.filePath = pathOnly;
    if (m[3]) {
      a.dataset.lineStart = m[3];
      a.dataset.lineEnd = m[4] || m[3];
    }
    a.textContent = full;
    frag.appendChild(a);
    last = start + full.length;
  }
  if (last === 0) return;
  if (last < text.length) frag.appendChild(document.createTextNode(text.slice(last)));
  node.parentNode.replaceChild(frag, node);
}

function decorateRendered(root) {
  if (!root) return;
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT, {
    acceptNode(node) {
      const p = node.parentElement;
      if (!p) return NodeFilter.FILTER_REJECT;
      if (p.closest('a,code,pre,button,textarea')) return NodeFilter.FILTER_REJECT;
      if (!node.nodeValue || node.nodeValue.indexOf('/') < 0) return NodeFilter.FILTER_REJECT;
      return NodeFilter.FILTER_ACCEPT;
    }
  });
  const nodes = [];
  while (walker.nextNode()) nodes.push(walker.currentNode);
  nodes.forEach(chipifyTextNode);
}

function extractImagePaths(text) {
  const src = String(text || '');
  const out = [];
  const seen = new Set();
  const push = (raw) => {
    const p = localPathFromRef(raw);
    if (!p || !IMAGE_EXT_RE.test(p) || seen.has(p)) return;
    seen.add(p);
    out.push(p);
  };
  let m;
  const mdRe = /!\[[^\]]*\]\(([^)\s]+)\)/g;
  while ((m = mdRe.exec(src))) push(m[1]);
  const fileRe = /file:\/\/\/[^\s)'"<>]+?\.(?:png|jpe?g|webp|gif|svg|bmp|avif)(?:[?#][^\s)'"<>]*)?/gi;
  while ((m = fileRe.exec(src))) push(m[0]);
  const absRe = /(?:^|[\s(（\[>"'`])((?:\/(?:[A-Za-z0-9._@+-]+\/)*[A-Za-z0-9._@+-]+\.(?:png|jpe?g|webp|gif|svg|bmp|avif)))(?=$|[\s)）\]"'`.,;:!?，。；：])/gi;
  while ((m = absRe.exec(src))) push(m[1]);
  const relRe = /(?:^|[\s(（\[>"'`])((?:\.{1,2}\/)?(?:[A-Za-z0-9._@+-]+\/)+[A-Za-z0-9._@+-]+\.(?:png|jpe?g|webp|gif|svg|bmp|avif))(?=$|[\s)）\]"'`.,;:!?，。；：])/gi;
  while ((m = relRe.exec(src))) push(m[1]);
  return out;
}

function extractVideoPaths(text) {
  const src = String(text || '');
  const out = [];
  const seen = new Set();
  const push = (raw) => {
    const p = localPathFromRef(raw);
    if (!p || !VIDEO_EXT_RE.test(p) || seen.has(p)) return;
    seen.add(p);
    out.push(p);
  };
  let m;
  const mdRe = /!?\[[^\]]*\]\(([^)\s]+)\)/g;
  while ((m = mdRe.exec(src))) push(m[1]);
  const fileRe = /file:\/\/\/[^\s)'"<>]+?\.(?:mp4|m4v|webm|mov|ogv|mkv|avi)(?:[?#][^\s)'"<>]*)?/gi;
  while ((m = fileRe.exec(src))) push(m[0]);
  const absRe = /(?:^|[\s(（\[>"'`])((?:\/(?:[A-Za-z0-9._@+-]+\/)*[A-Za-z0-9._@+-]+\.(?:mp4|m4v|webm|mov|ogv|mkv|avi)))(?=$|[\s)）\]"'`.,;:!?，。；：])/gi;
  while ((m = absRe.exec(src))) push(m[1]);
  const relRe = /(?:^|[\s(（\[>"'`])((?:\.{1,2}\/)?(?:[A-Za-z0-9._@+-]+\/)+[A-Za-z0-9._@+-]+\.(?:mp4|m4v|webm|mov|ogv|mkv|avi))(?=$|[\s)）\]"'`.,;:!?，。；：])/gi;
  while ((m = relRe.exec(src))) push(m[1]);
  return out;
}

function humanSize(n) {
  let num = Number(n) || 0;
  if (num < 1024) return num + ' B';
  const units = ['KB', 'MB', 'GB', 'TB'];
  let i = -1;
  do { num /= 1024; i++; } while (num >= 1024 && i < units.length - 1);
  return (num >= 10 ? num.toFixed(0) : num.toFixed(1)) + ' ' + units[i];
}

function formatWhen(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d.getTime())) return '';
  try {
    return d.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' });
  } catch (e) { return d.toISOString().slice(0, 16).replace('T', ' '); }
}

function renderFence(fence) {
  const key = 'code' + (++state.codeSeq);
  state.codeStore.set(key, fence.code);
  if (state.codeStore.size > 800) {
    const oldest = state.codeStore.keys().next().value;
    state.codeStore.delete(oldest);
  }
  const lang = (fence.lang || '').trim();
  let body = escapeHtml(fence.code);
  if (/^(diff|patch)$/i.test(lang)) {
    body = body.split('\n').map((line) => {
      if (/^\+/.test(line) && !/^\+\+\+/.test(line)) return '<span class="diff-add">' + line + '</span>';
      if (/^-/.test(line) && !/^---/.test(line)) return '<span class="diff-del">' + line + '</span>';
      if (/^@@/.test(line)) return '<span class="diff-hunk">' + line + '</span>';
      return line;
    }).join('\n');
  }
  return '<div class="code-block"><div class="code-head"><span class="code-lang">' +
    escapeHtml(lang || 'code') + '</span><button class="copy-code" type="button" data-code-key="' +
    key + '">复制</button></div><pre><code>' + body + '</code></pre></div>';
}

function splitTableRow(line) {
  let s = String(line).trim();
  if (s.startsWith('|')) s = s.slice(1);
  if (s.endsWith('|')) s = s.slice(0, -1);
  return s.split('|').map((c) => c.trim());
}

function renderMarkdown(source) {
  const text = String(source === undefined || source === null ? '' : source).replace(/\r\n?/g, '\n');
  const fences = [];
  const work = text.replace(/```([^\n`]*)\n?([\s\S]*?)(?:```|$)/g, (m, lang, code) => {
    fences.push({ lang: (lang || '').trim(), code: code.replace(/\n$/, '') });
    return '\u0002FENCE' + (fences.length - 1) + '\u0002';
  });

  const lines = work.split('\n');
  const fenceRe = /^\u0002FENCE(\d+)\u0002$/;
  let html = '';
  let i = 0;

  while (i < lines.length) {
    const line = lines[i];
    if (!line.trim()) { i++; continue; }

    const fm = line.match(fenceRe);
    if (fm) { html += renderFence(fences[Number(fm[1])]); i++; continue; }

    const hm = line.match(/^(#{1,6})\s+(.*)$/);
    if (hm) {
      const level = Math.min(6, hm[1].length);
      html += '<h' + level + '>' + inlineFormat(escapeHtml(hm[2])) + '</h' + level + '>';
      i++;
      continue;
    }

    if (/^(-{3,}|\*{3,})\s*$/.test(line)) { html += '<hr/>'; i++; continue; }

    if (/^>\s?/.test(line)) {
      const buf = [];
      while (i < lines.length && /^>\s?/.test(lines[i])) { buf.push(lines[i].replace(/^>\s?/, '')); i++; }
      html += '<blockquote>' + inlineFormat(escapeHtml(buf.join('\n'))).replace(/\n/g, '<br/>') + '</blockquote>';
      continue;
    }

    if (line.includes('|') && i + 1 < lines.length &&
        /^\s*\|?[\s:|-]*-[\s:|-]*\|?\s*$/.test(lines[i + 1]) && lines[i + 1].includes('-')) {
      const header = splitTableRow(line);
      i += 2;
      const rows = [];
      while (i < lines.length && lines[i].includes('|') && lines[i].trim()) { rows.push(splitTableRow(lines[i])); i++; }
      html += '<div class="table-wrap"><table><thead><tr>' +
        header.map((c) => '<th>' + inlineFormat(escapeHtml(c)) + '</th>').join('') +
        '</tr></thead><tbody>' +
        rows.map((r) => '<tr>' + r.map((c) => '<td>' + inlineFormat(escapeHtml(c)) + '</td>').join('') + '</tr>').join('') +
        '</tbody></table></div>';
      continue;
    }

    if (/^\s*([-*+]|\d+\.)\s+/.test(line)) {
      const ordered = /^\s*\d+\.\s+/.test(line);
      const items = [];
      while (i < lines.length && /^\s*([-*+]|\d+\.)\s+/.test(lines[i])) {
        let item = lines[i].replace(/^\s*([-*+]|\d+\.)\s+/, '');
        i++;
        while (i < lines.length && /^\s{2,}\S/.test(lines[i]) && !/^\s*([-*+]|\d+\.)\s+/.test(lines[i])) {
          item += ' ' + lines[i].trim();
          i++;
        }
        items.push(item);
      }
      const tag = ordered ? 'ol' : 'ul';
      html += '<' + tag + '>' + items.map((it) => '<li>' + inlineFormat(escapeHtml(it)) + '</li>').join('') + '</' + tag + '>';
      continue;
    }

    const buf = [line];
    i++;
    while (i < lines.length && lines[i].trim() && !fenceRe.test(lines[i]) &&
           !/^(#{1,6})\s|^\s*([-*+]|\d+\.)\s+|^>|^\s*\|/.test(lines[i])) {
      buf.push(lines[i]);
      i++;
    }
    html += '<p>' + inlineFormat(escapeHtml(buf.join('\n'))).replace(/\n/g, '<br/>') + '</p>';
  }
  return html || '';
}

/* ------------------------------------------------------------------ */
/* messages                                                            */
/* ------------------------------------------------------------------ */

function nearBottom() {
  const el = dom.messages;
  return el.scrollHeight - el.scrollTop - el.clientHeight < 120;
}

function scrollBottom(force) {
  if (!dom.messages || state.suppressScroll) return;
  if (force || nearBottom()) {
    // .messages uses scroll-behavior: auto, so this is an instant jump (no glide).
    dom.messages.scrollTop = dom.messages.scrollHeight;
  }
}

function jumpToBottom(initial) {
  if (!dom.messages) return;
  dom.messages.scrollTop = dom.messages.scrollHeight;
  // One follow-up snap lets late layout reflows (fonts/images/cards) stay
  // pinned at the very latest message on initial session load.
  requestAnimationFrame(() => {
    if (!dom.messages) return;
    if (initial || nearBottom()) dom.messages.scrollTop = dom.messages.scrollHeight;
  });
}

function setWelcome(show) {
  if (dom.welcome) dom.welcome.hidden = !show;
  if (dom.messages) dom.messages.hidden = show;
  if (show) renderWelcome();
}

function copyButton(getText) {
  const btn = mk('button', 'meta-btn');
  btn.type = 'button';
  btn.appendChild(svg(ICONS.copy));
  btn.appendChild(mk('span', null, '复制'));
  btn.addEventListener('click', () => copyText(getText()));
  return btn;
}

function createAssistantBlock() {
  const root = mk('div', 'msg-assistant');
  const md = mk('div', 'md');
  const meta = mk('div', 'msg-meta');
  const tokens = mk('span', 'tokens');
  meta.appendChild(copyButton(() => md.dataset.raw || md.textContent || ''));
  meta.appendChild(tokens);
  root.appendChild(md);
  root.appendChild(meta);
  dom.messages.appendChild(root);
  return { root, md, meta, tokens };
}

function messageRow(role) {
  if (role === 'user') {
    const row = mk('div', 'msg-user');
    const bubble = mk('div', 'bubble');
    row.appendChild(bubble);
    dom.messages.appendChild(row);
    return { row, bubble };
  }
  return createAssistantBlock();
}

function addTextMessage(role, text, opts) {
  const proactive = !!(opts && opts.proactive);
  if (role === 'user') {
    removeCompanionWelcome();
    const { bubble } = messageRow('user');
    bubble.innerHTML = renderMarkdown(text || '');
    decorateRendered(bubble);
    scrollBottom(true);
    return;
  }
  if (state.companionMode) {
    removeCompanionWelcome();
    // WeChat-style replay: merge adjacent persisted `text` events into the
    // same assistant group (raw stored on the root) and re-split cleanly.
    // A closed turn or a proactive message must always start a fresh group.
    const prev = dom.messages.lastElementChild;
    if (!proactive && prev && prev.classList.contains('msg-assistant') && prev.dataset.companionRaw !== undefined && prev.dataset.turnClosed !== '1') {
      const raw = String(prev.dataset.companionRaw || '') + String(text || '');
      renderCompanionAssistantBubbles(prev, raw);
      return;
    }
    const rec = createAssistantBlock();
    if (proactive) {
      rec.root.dataset.turnClosed = '1';
      rec.root.classList.add('is-proactive');
    }
    renderCompanionAssistantBubbles(rec.root, String(text || ''));
    return;
  }
  // Persisted text can be split into several adjacent `text` events when the
  // stream flushes a partial delta. Merge them so a replayed turn renders as
  // one uninterrupted markdown block (never duplicated, never broken). Never
  // merge across a finished turn or into a proactive (unsolicited) message.
  const last = dom.messages.lastElementChild;
  if (!proactive && last && last.classList.contains('msg-assistant') && last.dataset.turnClosed !== '1') {
    const md = last.querySelector('.md');
    if (md) {
      const raw = String(md.dataset.raw || '') + String(text || '');
      md.dataset.raw = raw;
      md.innerHTML = renderMarkdown(raw);
      decorateRendered(md);
      attachInlineGallery(last, raw);
      scrollBottom(true);
      return;
    }
  }
  const rec = createAssistantBlock();
  if (proactive) {
    rec.root.dataset.turnClosed = '1';
    rec.root.classList.add('is-proactive');
  }
  rec.md.dataset.raw = String(text || '');
  rec.md.innerHTML = renderMarkdown(text || '');
  decorateRendered(rec.md);
  attachInlineGallery(rec.root, rec.md.dataset.raw);
  scrollBottom(true);
}

// markLastAssistantTurnClosed seals the current assistant bubble group so the
// next turn (or a proactive message) starts a clean block with its own avatar.
function markLastAssistantTurnClosed() {
  if (!dom.messages) return;
  const last = dom.messages.lastElementChild;
  if (last && last.classList.contains('msg-assistant')) last.dataset.turnClosed = '1';
}

function addError(message) {
  const card = mk('div', 'error-card', message || '发生错误');
  dom.messages.appendChild(card);
  scrollBottom(true);
}

// attachInlineGallery scans a completed assistant message for local image,
// video and audio paths mentioned in prose/inline code and renders compact
// preview cards below the body. Missing paths disappear silently (media error
// handlers remove the card), and Set-based de-duplication keeps streaming or
// replayed turns from rendering the same asset twice.
function collectMessageMedia(root) {
  const out = [];
  const seen = new Set();
  if (!root || !root.querySelectorAll) return out;
  root.querySelectorAll('.md-img[data-lightbox-path], .gallery-item[data-lightbox-path], .msg-image-card[data-lightbox-path], .inline-video-card[data-media-path], .file-chip[data-file-path], .msg-attachment[data-file-path]').forEach((el) => {
    const path = String(el.dataset.mediaPath || el.dataset.lightboxPath || el.dataset.filePath || '');
    if (!path || seen.has(path)) return;
    const video = VIDEO_EXT_RE.test(path.split('?')[0]);
    if (!video && !IMAGE_EXT_RE.test(path.split('?')[0]) && !el.classList.contains('inline-video-card')) return;
    seen.add(path);
    out.push(normalizeMediaItem({
      path: path,
      name: el.dataset.fileName || baseName(path),
      isVideo: video || (!!el.dataset.mediaPath && el.classList.contains('inline-video-card'))
    }));
  });
  return out.filter(Boolean);
}

function attachInlineGallery(root, raw) {
  if (!root || !raw) return;

  if (!root.__galleryPaths) root.__galleryPaths = new Set();
  const rendered = new Set();
  root.querySelectorAll('.md-img[data-lightbox-path]').forEach((img) => {
    rendered.add(img.getAttribute('data-lightbox-path'));
  });
  const paths = extractImagePaths(raw).filter((p) => !rendered.has(p) && !root.__galleryPaths.has(p));
  if (paths.length) {
    let gallery = root.querySelector('.inline-gallery');
    if (!gallery) {
      gallery = mk('div', 'inline-gallery');
      const meta = root.querySelector('.msg-meta');
      if (meta) root.insertBefore(gallery, meta);
      else root.appendChild(gallery);
    }
    paths.forEach((path) => {
      root.__galleryPaths.add(path);
      const btn = mk('button', 'gallery-item');
      btn.type = 'button';
      btn.dataset.lightboxPath = path;
      btn.dataset.fileName = baseName(path);
      const img = mk('img');
      img.loading = 'lazy';
      img.alt = baseName(path);
      img.src = fileRawURL(path);
      img.addEventListener('error', () => {
        btn.remove();
        if (gallery && !gallery.children.length) gallery.remove();
      }, { once: true });
      btn.appendChild(img);
      btn.appendChild(mk('span', 'gallery-cap', baseName(path)));
      gallery.appendChild(btn);
    });
  }

  if (!root.__videoPaths) root.__videoPaths = new Set();
  const videos = extractVideoPaths(raw).filter((p) => !root.__videoPaths.has(p));
  if (!videos.length) return;
  let list = root.querySelector('.inline-video-list');
  if (!list) {
    list = mk('div', 'inline-video-list');
    const meta = root.querySelector('.msg-meta');
    if (meta) root.insertBefore(list, meta);
    else root.appendChild(list);
  }
  videos.forEach((path) => {
    root.__videoPaths.add(path);
    const card = mk('div', 'inline-video-card');
    card.dataset.mediaPath = path;
    card.dataset.fileName = baseName(path);
    const video = mk('video');
    video.controls = true;
    video.playsInline = true;
    video.preload = 'metadata';
    video.dataset.mediaPath = path;
    video.dataset.fileName = baseName(path);
    video.src = fileRawURL(path);
    video.addEventListener('error', () => {
      card.remove();
      if (list && !list.children.length) list.remove();
    }, { once: true });
    card.appendChild(video);

    const bar = mk('div', 'inline-video-bar');
    bar.appendChild(mk('span', 'inline-video-name', baseName(path)));
    const open = mk('button', 'inline-video-open', '全屏');
    open.type = 'button';
    open.dataset.mediaPath = path;
    open.dataset.fileName = baseName(path);
    open.addEventListener('click', (ev) => {
      ev.preventDefault();
      ev.stopPropagation();
      // Pause the inline player so audio never doubles inside the viewer.
      try { video.pause(); } catch (e) { /* ignore */ }
      const scope = card.closest('.msg, .msg-assistant, .msg-user') || root;
      const items = collectMessageMedia(scope);
      let idx = items.findIndex((item) => item.path === path);
      if (idx < 0) {
        items.push(normalizeMediaItem({ path: path, name: baseName(path), isVideo: true }));
        idx = items.length - 1;
      }
      openMediaViewer(items, idx);
    });
    bar.appendChild(open);
    const dl = mk('a', 'inline-video-open', '下载');
    dl.href = fileRawURL(path, true);
    dl.setAttribute('download', baseName(path));
    bar.appendChild(dl);
    card.appendChild(bar);
    list.appendChild(card);
  });
}

// streaming=true is reserved for a live thought_delta stream. Historical
// replay (streaming omitted/false) must never render the blinking dots.
function createThoughtBlock(text, streaming) {
  const block = mk('div', 'thought-block' + (streaming === true ? '' : ' done collapsed'));
  const head = mk('button', 'thought-head');
  head.type = 'button';
  const titleEl = mk('span', 'thought-title', streaming === true ? '正在思考' : '思考过程');
  head.appendChild(titleEl);
  let dots = null;
  if (streaming === true) {
    dots = mk('span', 'thought-dots');
    dots.innerHTML = '<i></i><i></i><i></i>';
    head.appendChild(dots);
  }
  const chev = svg(ICONS.chevron, 'thought-chevron');
  head.appendChild(chev);
  const body = mk('div', 'thought-body', text || '');
  head.addEventListener('click', () => block.classList.toggle('collapsed'));
  block.appendChild(head);
  block.appendChild(body);
  dom.messages.appendChild(block);
  return { block, body, head, dots, titleEl };
}

function addThought(text) {
  const chunk = String(text === undefined || text === null ? '' : text);
  if (state.companionMode) removeCompanionWelcome();
  if (state.companionMode && state.busy) setCompanionLiveActivity('正在思考…');
  const last = dom.messages.lastElementChild;
  // SQLite flushes long thoughts as multiple adjacent `thought` events.
  // Merge them into the existing block instead of stacking duplicate titles.
  if (last && last.classList.contains('thought-block')) {
    if (state.streamBubbles.thought && state.streamBubbles.thought.el === last) {
      // Deltas already rendered this chunk live; do not duplicate it.
      return;
    }
    const body = last.querySelector('.thought-body');
    if (body) {
      body.textContent = String(body.textContent || '') + chunk;
      scrollBottom();
      return;
    }
  }
  createThoughtBlock(chunk, false);
  scrollBottom();
}

function streamBubble(kind) {
  const key = kind === 'thought' ? 'thought' : 'text';
  let rec = state.streamBubbles[key];
  if (rec && rec.el && rec.el.isConnected) return rec;
  if (key === 'thought') {
    const t = createThoughtBlock('', true);
    rec = { kind: key, el: t.block, body: t.body, head: t.head, dots: t.dots, titleEl: t.titleEl, raw: '', timer: null };
  } else {
    const a = createAssistantBlock();
    rec = { kind: key, el: a.root, body: a.md, md: a.md, meta: a.meta, tokens: a.tokens, raw: '', timer: null };
  }
  state.streamBubbles[key] = rec;
  return rec;
}

function renderStream(rec) {
  if (!rec || !rec.el || !rec.el.isConnected) return;
  if (rec.kind === 'text' && state.companionMode) {
    renderCompanionAssistantBubbles(rec.el, rec.raw, false);
    scrollBottom();
    return;
  }
  rec.body.innerHTML = renderMarkdown(rec.raw);
  rec.body.dataset.raw = rec.raw;
  decorateRendered(rec.body);
  scrollBottom();
}

function appendDelta(kind, text) {
  const chunk = String(text === undefined || text === null ? '' : text);
  if (!chunk) return;
  const rec = streamBubble(kind);
  rec.raw += chunk;
  if (kind === 'thought') {
    rec.body.textContent = rec.raw;
    if (state.companionMode && state.busy) setCompanionLiveActivity('正在思考…');
    scrollBottom();
    return;
  }
  if (state.companionMode) setCompanionLiveActivity('对方正在输入…');
  rec.body.dataset.raw = rec.raw;
  if (!rec.timer) {
    rec.timer = setTimeout(() => {
      rec.timer = null;
      renderStream(rec);
    }, 45);
  }
  scrollBottom();
}

function finalizeStream(kind) {
  const key = kind === 'thought' ? 'thought' : 'text';
  const rec = state.streamBubbles[key];
  if (!rec) return;
  if (rec.timer) { clearTimeout(rec.timer); rec.timer = null; }
  if (key === 'text') {
    renderStream(rec);
    rec.el.classList.remove('streaming');
    attachInlineGallery(rec.el, rec.raw);
  } else {
    rec.body.textContent = rec.raw;
    if (rec.titleEl) rec.titleEl.textContent = '思考过程';
    if (rec.dots) { rec.dots.remove(); rec.dots = null; }
    rec.el.classList.add('done', 'collapsed');
  }
  state.streamBubbles[key] = null;
}

function finalizeStreams() {
  finalizeStream('text');
  finalizeStream('thought');
}

/* usage */
function formatTokens(n) {
  const num = Number(n) || 0;
  if (num >= 1000000) return (num / 1000000).toFixed(1).replace(/\.0$/, '') + 'm tokens';
  if (num >= 1000) return (num / 1000).toFixed(1).replace(/\.0$/, '') + 'k tokens';
  return num + ' tokens';
}

function numValue(value) {
  const n = Number(value);
  return Number.isFinite(n) ? n : 0;
}

function usageTotal(usage) {
  if (!usage || typeof usage !== 'object') return 0;
  const u = usage.usage && typeof usage.usage === 'object' ? usage.usage : usage;
  const total = numValue(u.totalTokens !== undefined ? u.totalTokens : u.total_tokens);
  if (total > 0) return total;
  let sum = 0;
  for (const key of [
    'inputTokens', 'input_tokens',
    'outputTokens', 'output_tokens',
    'cachedReadTokens', 'cached_input_tokens',
    'thoughtTokens', 'reasoning_output_tokens'
  ]) {
    if (u[key] !== undefined && u[key] !== null) sum += numValue(u[key]);
  }
  return sum;
}

function contextUsageFrom(usage) {
  if (!usage || typeof usage !== 'object') return null;
  const u = usage.usage && typeof usage.usage === 'object' ? usage.usage : usage;
  const used = numValue(u.used !== undefined ? u.used : (u.usedTokens !== undefined ? u.usedTokens : u.contextUsed));
  const size = numValue(u.size !== undefined ? u.size : (u.contextSize !== undefined ? u.contextSize : u.maxTokens));
  if (used > 0 && size > 0) return { used: used, size: size };
  return null;
}

function formatCtxTokens(n) {
  const num = Number(n) || 0;
  const compact = (value, suffix) => {
    if (value >= 100) return String(Math.round(value)) + suffix;
    return value.toFixed(1).replace(/\.0$/, '') + suffix;
  };
  if (num >= 1000000) return compact(num / 1000000, 'M');
  if (num >= 1000) return compact(num / 1000, 'k');
  return String(Math.round(num));
}

function contextPctText(pct) {
  const safe = Math.max(0, Math.min(100, Number(pct) || 0));
  return safe >= 10 ? Math.round(safe) + '%' : safe.toFixed(1).replace(/\.0$/, '') + '%';
}

function contextUsageDetail() {
  const cu = state.contextUsage;
  if (!cu || !(cu.used > 0) || !(cu.size > 0)) return '';
  return '上下文占用 ' + contextPctText((cu.used / cu.size) * 100) + ' · ' +
    formatCtxTokens(cu.used) + ' / ' + formatCtxTokens(cu.size);
}

const CTX_RING_R = 8.5;
const CTX_RING_C = 2 * Math.PI * CTX_RING_R;

function renderContextUsage() {
  const meter = dom.contextMeter;
  const fill = dom.contextFill;
  if (!meter || !fill) return;
  const cu = state.contextUsage;
  if (!cu || !(cu.used > 0) || !(cu.size > 0)) {
    meter.hidden = true;
    meter.removeAttribute('data-level');
    meter.removeAttribute('title');
    fill.style.strokeDasharray = String(CTX_RING_C);
    fill.style.strokeDashoffset = String(CTX_RING_C);
    return;
  }
  const pct = Math.max(0, Math.min(100, (cu.used / cu.size) * 100));
  meter.hidden = false;
  meter.dataset.level = pct > 90 ? 'danger' : (pct > 75 ? 'warn' : 'ok');
  const detail = contextUsageDetail();
  meter.title = detail;
  meter.setAttribute('aria-label', detail || '上下文占用详情');
  fill.style.strokeDasharray = String(CTX_RING_C);
  fill.style.strokeDashoffset = String(CTX_RING_C * (1 - Math.max(2, pct) / 100));
}

function renderUsage(usage) {
  const cu = contextUsageFrom(usage);
  if (cu && !state.historyPrepend) {
    state.contextUsage = cu;
    renderContextUsage();
  }
  const total = usageTotal(usage);
  if (!total) return total;
  const blocks = dom.messages.querySelectorAll('.msg-assistant');
  if (blocks.length) {
    const last = blocks[blocks.length - 1];
    const tokens = last.querySelector('.tokens');
    if (tokens) { tokens.textContent = formatTokens(total); return total; }
  }
  dom.messages.appendChild(mk('div', 'usage-line', formatTokens(total)));
  scrollBottom();
  return total;
}

/* ------------------------------------------------------------------ */
/* tool cards                                                          */
/* ------------------------------------------------------------------ */

function pretty(value) {
  if (typeof value === 'string') return value;
  try { return JSON.stringify(value, null, 2); } catch (e) { return String(value); }
}

function shortCommand(cmd) {
  const first = String(cmd || '').split('\n')[0].trim();
  return first.length > 68 ? first.slice(0, 67) + '…' : first;
}

function formatToolOutput(output) {
  if (output === undefined || output === null) return '';
  if (typeof output === 'string') return output;
  if (typeof output === 'number' || typeof output === 'boolean') return String(output);
  const readBlock = (item) => {
    if (item === undefined || item === null) return '';
    if (typeof item === 'string') return item;
    if (typeof item === 'number' || typeof item === 'boolean') return String(item);
    if (Array.isArray(item)) return formatToolOutput(item);
    if (typeof item === 'object') {
      if (typeof item.text === 'string') return item.text;
      if (typeof item.content === 'string') return item.content;
      if (item.content && typeof item.content === 'object' && typeof item.content.text === 'string') return item.content.text;
      if (typeof item.stdout === 'string') return item.stdout;
      if (typeof item.stderr === 'string') return item.stderr;
      if (typeof item.output === 'string') return item.output;
    }
    return pretty(item);
  };
  if (Array.isArray(output)) {
    const parts = [];
    for (const item of output) {
      const text = readBlock(item);
      if (text !== '') parts.push(text);
    }
    return parts.join('\n');
  }
  if (typeof output === 'object') {
    for (const key of ['stdout', 'stderr', 'text', 'output', 'content']) {
      const value = output[key];
      if (typeof value === 'string' && value !== '') return value;
      if (value !== undefined && value !== null && typeof value === 'object') return readBlock(value);
    }
    return pretty(output);
  }
  return String(output);
}

function toText(value) {
  if (value === undefined || value === null) return '';
  if (typeof value === 'string') return value;
  if (typeof value === 'number' || typeof value === 'boolean') return String(value);
  return formatToolOutput(value);
}

function toolData(p) {
  const name = toText(p.name || p.kind || p.type || 'tool');
  const command = toText(p.command || p.cmd || '');
  const path = toText(p.path || p.file || '');
  return {
    id: String(p.toolCallId || p.id || p.toolCallID || ''),
    name,
    kind: String(p.kind || ''),
    command,
    path,
    title: toText(p.title || command || path || p.name || p.kind || ''),
    status: String(p.status || '').toLowerCase()
  };
}

function toolVerb(info) {
  const name = info.name.toLowerCase();
  const kind = String(info.kind || '').toLowerCase();
  if (info.command) return { verb: '运行', detail: shortCommand(info.command), icon: 'terminal' };
  if (info.path) return { verb: '编辑', detail: info.path.split('/').pop() || info.path, icon: 'edit' };
  if (name.includes('command') || name.includes('shell') || kind === 'execute') {
    return { verb: '运行', detail: shortCommand(info.title) || '命令', icon: 'terminal' };
  }
  if (name.includes('file') || kind === 'edit') {
    return { verb: '编辑', detail: info.title.split('/').pop() || info.title || '文件', icon: 'edit' };
  }
  if (name.includes('mcp') || kind === 'mcp') return { verb: '调用', detail: info.title || info.name, icon: 'terminal' };
  if (name.includes('read')) return { verb: '读取', detail: info.title || info.name, icon: 'terminal' };
  return { verb: '调用', detail: info.title || info.name, icon: 'terminal' };
}

function statusIcon(status) {
  if (status === 'completed' || status === 'success' || status === 'done') {
    const s = svg(ICONS.check, 'tool-icon ok'); return s;
  }
  if (status === 'failed' || status === 'error' || status === 'cancelled' || status === 'denied') {
    return svg(ICONS.x, 'tool-icon fail');
  }
  if (status === 'pending' || status === 'waiting' || status === 'waiting_permission') {
    return svg(ICONS.dot, 'tool-icon wait');
  }
  const s = mk('span', 'tool-icon');
  s.appendChild(mk('span', 'spin'));
  return s;
}

function fillDiff(pre, text) {
  const value = String(text === undefined || text === null ? '' : text);
  if (/^(diff|patch|---|\+\+\+|@@)/m.test(value) && /^[+-]/m.test(value)) {
    pre.innerHTML = escapeHtml(value).split('\n').map((line) => {
      if (/^\+/.test(line) && !/^\+\+\+/.test(line)) return '<span class="diff-add">' + line + '</span>';
      if (/^-/.test(line) && !/^---/.test(line)) return '<span class="diff-del">' + line + '</span>';
      if (/^@@/.test(line)) return '<span class="diff-hunk">' + line + '</span>';
      return line;
    }).join('\n');
  } else {
    pre.textContent = value;
  }
}

function renderToolBody(rec) {
  const p = rec.data;
  const body = rec.bodyEl;
  body.innerHTML = '';
  let command = toText(p.command || p.cmd || '');
  const nameKind = toText(p.name || p.kind || '').toLowerCase();
  if (!command && p.title && /command|run|shell|execute|terminal/.test(nameKind)) {
    command = toText(p.title);
  }
  const output = p.rawOutput !== undefined ? p.rawOutput : (p.output !== undefined ? p.output : (p.aggregatedOutput !== undefined ? p.aggregatedOutput : (p.result !== undefined ? p.result : p.content)));
  if (command) {
    const sec = mk('div', 'tool-section');
    sec.appendChild(mk('div', 'tool-label', '命令'));
    const pre = mk('pre', 'cmd-line');
    pre.textContent = '$ ' + command;
    sec.appendChild(pre);
    body.appendChild(sec);
  }
  if (Array.isArray(p.changes) && p.changes.length) {
    const sec = mk('div', 'tool-section');
    sec.appendChild(mk('div', 'tool-label', '变更'));
    p.changes.forEach((c) => {
      if (!c || typeof c !== 'object') { sec.appendChild(mk('pre', null, String(c))); return; }
      const path = toText(c.path || c.file || '');
      if (path) sec.appendChild(mk('div', 'tool-label', path));
      const pre = mk('pre');
      const changeBody = c.diff !== undefined ? c.diff : (c.patch !== undefined ? c.patch : c);
      fillDiff(pre, formatToolOutput(changeBody) || pretty(c));
      sec.appendChild(pre);
    });
    body.appendChild(sec);
  }
  if (output !== undefined && output !== null && output !== '') {
    const textOutput = formatToolOutput(output);
    if (textOutput !== '') {
      const sec = mk('div', 'tool-section');
      sec.appendChild(mk('div', 'tool-label', '输出'));
      const pre = mk('pre');
      fillDiff(pre, textOutput);
      sec.appendChild(pre);
      body.appendChild(sec);
    }
  }
  if (!command && !(Array.isArray(p.changes) && p.changes.length) && (output === undefined || output === null || output === '')) {
    const sec = mk('div', 'tool-section');
    sec.appendChild(mk('div', 'tool-label', '详情'));
    const pre = mk('pre', null, pretty(p));
    sec.appendChild(pre);
    body.appendChild(sec);
  }
  const args = p.rawInput !== undefined ? p.rawInput : (p.args !== undefined ? p.args : (p.input !== undefined ? p.input : p.arguments));
  if (args !== undefined && args !== null && typeof args !== 'string') {
    const details = mk('details');
    details.appendChild(mk('summary', null, '原始参数'));
    const pre = mk('pre', null, pretty(args));
    details.appendChild(pre);
    body.appendChild(details);
  }
}

function createToolCard(payload) {
  const card = mk('div', 'tool-card');
  const head = mk('button', 'tool-head');
  head.type = 'button';
  const icon = mk('span', 'tool-icon');
  const verb = mk('span', 'tool-verb');
  const chev = svg(ICONS.chevron, 'tool-chevron');
  head.appendChild(icon);
  head.appendChild(verb);
  head.appendChild(chev);
  const bodyEl = mk('div', 'tool-body');
  card.appendChild(head);
  card.appendChild(bodyEl);
  dom.messages.appendChild(card);
  const rec = { el: card, head, icon, verb, bodyEl, data: Object.assign({}, payload) };
  updateToolCard(rec);
  head.addEventListener('click', () => {
    card.classList.toggle('expanded');
    if (card.classList.contains('expanded')) renderToolBody(rec);
  });
  scrollBottom();
  return rec;
}

function updateToolCard(rec) {
  const info = toolData(rec.data);
  const v = toolVerb(info);
  rec.icon.replaceWith(statusIcon(info.status));
  rec.icon = rec.el.querySelector('.tool-icon');
  rec.verb.innerHTML = '';
  rec.verb.appendChild(mk('b', null, v.verb));
  rec.verb.appendChild(document.createTextNode(' ' + v.detail));
  rec.head.title = v.verb + ' ' + v.detail;
  if (rec.el.classList.contains('expanded')) renderToolBody(rec);
}

function mergeTool(rec, payload) {
  const merged = Object.assign({}, rec.data);
  for (const key of Object.keys(payload)) {
    if (payload[key] !== undefined && payload[key] !== null && payload[key] !== '') merged[key] = payload[key];
  }
  rec.data = merged;
  updateToolCard(rec);
}

function upsertTool(payload) {
  if (state.companionMode) {
    if (state.busy) setCompanionLiveActivity(humanizeToolActivity(payload));
    removeCompanionWelcome();
  }
  const info = toolData(payload);
  const key = info.id || 'tool-anon-' + (++state.codeSeq);
  let rec = state.toolCards.get(key);
  if (!rec) {
    rec = createToolCard(payload);
    state.toolCards.set(key, rec);
  } else if (state.historyPrepend && state.historyPrependKeys && state.historyPrependKeys.has(key)) {
    // An older page must not overwrite a newer tool card that is already on
    // screen; the later tool_update carries the freshest state.
  } else {
    mergeTool(rec, payload);
  }
}

/* plan */
function planItems(payload) {
  let list = payload.entries || payload.steps || payload.plan || payload.items || payload.todos;
  if (!Array.isArray(list)) {
    if (Array.isArray(payload)) list = payload;
    else if (payload && (payload.content || payload.text || payload.title)) list = [payload];
    else return [];
  }
  return list.map((it) => {
    if (typeof it === 'string') return { text: it, status: '' };
    if (!it || typeof it !== 'object') return { text: String(it), status: '' };
    return {
      text: String(it.content || it.text || it.title || it.step || it.description || ''),
      status: String(it.status || '').toLowerCase()
    };
  }).filter((it) => it.text);
}

function renderPlan(payload) {
  const items = planItems(payload);
  if (!items.length) return;
  const card = mk('div', 'plan-card');
  card.appendChild(mk('div', 'plan-head', '执行计划'));
  const ul = mk('ul');
  items.forEach((item) => {
    const li = mk('li');
    if (item.status) li.classList.add(item.status.replace(/\s+/g, '_'));
    li.appendChild(mk('span', 'plan-dot'));
    li.appendChild(mk('span', null, item.text));
    ul.appendChild(li);
  });
  card.appendChild(ul);
  dom.messages.appendChild(card);
  scrollBottom();
}

/* permissions */
function parseOptions(raw) {
  let value = raw;
  if (typeof value === 'string') { try { value = JSON.parse(value); } catch (e) { return []; } }
  if (!Array.isArray(value)) return [];
  return value.map((o, i) => {
    if (typeof o === 'string') return { optionId: o, name: o, kind: '' };
    if (!o || typeof o !== 'object') return null;
    const id = o.optionId || o.id || o.value || ('opt' + i);
    return { optionId: String(id), name: String(o.name || o.label || id), kind: String(o.kind || '') };
  }).filter(Boolean);
}

function permissionToolObject(tool) {
  let t = tool;
  if (typeof t === 'string') {
    try { t = JSON.parse(t); } catch (e) { return { title: t }; }
  }
  if (!t || typeof t !== 'object') return {};
  if (t.toolCall && typeof t.toolCall === 'object') t = t.toolCall;
  return t;
}

function permissionCommand(tool) {
  const t = permissionToolObject(tool);
  const raw = t.rawInput !== undefined ? t.rawInput : (t.args !== undefined ? t.args : (t.input !== undefined ? t.input : t.arguments));
  const fromRaw = (v) => {
    if (!v || typeof v !== 'object') return '';
    const cmd = v.command !== undefined ? v.command : (v.cmd !== undefined ? v.cmd : (v.script !== undefined ? v.script : (v.shell !== undefined ? v.shell : v.commandLine)));
    if (typeof cmd === 'string') return cmd;
    if (Array.isArray(cmd)) return cmd.map((x) => toText(x)).join(' ');
    const p = v.path !== undefined ? v.path : (v.file !== undefined ? v.file : (v.filePath !== undefined ? v.filePath : (v.target_file !== undefined ? v.target_file : v.targetFile)));
    return toText(p);
  };
  let command = toText(t.command || t.cmd || '');
  if (!command) command = fromRaw(raw);
  if (!command) {
    const locs = Array.isArray(t.locations) ? t.locations : [];
    for (const l of locs) {
      if (l && (l.path || l.file)) { command = toText(l.path || l.file); break; }
    }
  }
  if (!command) command = toText(t.path || t.file || '');
  return command;
}

function permissionRawArgs(tool) {
  const t = permissionToolObject(tool);
  const raw = t.rawInput !== undefined ? t.rawInput : (t.args !== undefined ? t.args : (t.input !== undefined ? t.input : t.arguments));
  if (raw === undefined || raw === null || raw === '') return null;
  if (typeof raw === 'string') {
    try {
      const parsed = JSON.parse(raw);
      return parsed && typeof parsed === 'object' ? parsed : null;
    } catch (e) { return null; }
  }
  return typeof raw === 'object' ? raw : null;
}

function permissionSummary(tool) {
  const t = permissionToolObject(tool);
  return permissionCommand(t) || toText(t.title || t.name || t.kind || t.toolCallId || '需要确认的操作');
}

function permissionOptionLabel(option) {
  const name = String(option && option.name || '').trim();
  if (name) return name;
  const key = (String(option && option.kind || '') + ' ' + String(option && option.optionId || '')).toLowerCase();
  if (/allow_always|always_allow|approve_always/.test(key)) return '始终允许';
  if (/reject_always|deny_always/.test(key)) return '始终拒绝';
  if (/allow|approve|accept/.test(key)) return '允许一次';
  if (/reject|deny/.test(key)) return '拒绝';
  return String(option && option.optionId || '选择');
}

function permissionOptionClass(option) {
  const key = (String(option && option.kind || '') + ' ' + String(option && option.optionId || '') + ' ' + String(option && option.name || '')).toLowerCase();
  if (/reject|deny/.test(key)) return 'deny';
  if (/always/.test(key) && /allow|approve|accept/.test(key)) return 'always';
  if (/allow|approve|accept/.test(key)) return 'allow';
  return 'cancel';
}

function pickPermissionOption(options, allow) {
  const list = options || [];
  const match = list.find((o) => allow ? /allow|approve|accept/i.test(o.kind) : /reject|deny/i.test(o.kind));
  if (match) return match;
  return allow ? list[0] : (list[1] || list[0]);
}

function renderPermissionCard(reqId, tool, options, titleOverride) {
  if (!reqId) return;
  const existing = state.permCards.get(reqId);
  if (existing && existing.el.isConnected) return;
  const opts = parseOptions(options);
  const toolObj = permissionToolObject(tool);
  const command = permissionCommand(tool);
  const toolName = toText(toolObj.name || toolObj.kind || 'tool');
  const rawArgs = permissionRawArgs(tool);
  const card = mk('div', 'perm-card');
  const top = mk('div', 'perm-top');
  top.appendChild(mk('span', 'perm-dot'));
  top.appendChild(mk('span', 'perm-kicker', '需要审批'));
  top.appendChild(mk('span', 'perm-tool', toolName));
  const fallbackTitle = command ? '是否允许执行此操作？' : '需要确认的操作';
  const ownTitle = toText(toolObj.title);
  const titleText = titleOverride || ((ownTitle && ownTitle !== command) ? ownTitle : fallbackTitle);
  const title = mk('p', 'perm-title', titleText);
  card.appendChild(top);
  card.appendChild(title);
  if (command) {
    const detail = mk('div', 'perm-detail');
    const pre = mk('pre', 'perm-cmd');
    pre.textContent = command;
    detail.appendChild(pre);
    card.appendChild(detail);
  }
  if (rawArgs) {
    const details = mk('details', 'perm-raw');
    details.appendChild(mk('summary', null, '参数详情'));
    const pre = mk('pre', null, pretty(rawArgs));
    details.appendChild(pre);
    card.appendChild(details);
  }
  const actions = mk('div', 'perm-actions');
  const buttons = [];
  for (const o of opts) {
    const btn = mk('button', 'perm-btn ' + permissionOptionClass(o), permissionOptionLabel(o));
    btn.type = 'button';
    btn.title = o.optionId + (o.kind ? ' · ' + o.kind : '');
    const optId = o.optionId;
    btn.addEventListener('click', () => decidePermission(rec, optId, false));
    actions.appendChild(btn);
    buttons.push(btn);
  }
  const cancelBtn = mk('button', 'perm-btn cancel', '取消');
  cancelBtn.type = 'button';
  actions.appendChild(cancelBtn);
  buttons.push(cancelBtn);
  card.appendChild(actions);
  const status = mk('div', 'perm-status');
  status.hidden = true;
  card.appendChild(status);
  dom.messages.appendChild(card);

  const rec = {
    el: card,
    reqId,
    submitted: false,
    statusEl: status,
    buttons,
    options: opts
  };
  cancelBtn.addEventListener('click', () => decidePermission(rec, '', true));
  state.permCards.set(reqId, rec);
  state.pendingPerms.set(reqId, rec);
  scrollBottom(true);
}

function lockPermissionCard(rec) {
  rec.submitted = true;
  rec.buttons.forEach((b) => { b.disabled = true; });
  rec.statusEl.hidden = false;
  rec.statusEl.textContent = '正在提交…';
}

function markPermissionResolved(reqId, statusText, decision) {
  const rec = state.permCards.get(reqId);
  if (!rec) return;
  state.pendingPerms.delete(reqId);
  rec.buttons.forEach((b) => { b.disabled = true; });
  rec.statusEl.hidden = false;
  const map = { approved: '已允许', denied: '已拒绝', cancelled: '已取消', expired: '已过期' };
  rec.statusEl.textContent = map[statusText] || (decision ? '已处理：' + decision : '已处理');
  rec.el.dataset.locked = '1';
}

async function decidePermission(rec, optionId, cancelled) {
  if (!rec || rec.submitted) return;
  lockPermissionCard(rec);
  buzz(22);
  try {
    const res = await api('/api/permissions/' + encodeURIComponent(rec.reqId) + '/decide', {
      method: 'POST',
      body: { optionId: optionId, cancelled: cancelled }
    });
    const statusText = res && res.status ? String(res.status) : (cancelled ? 'cancelled' : '');
    const decision = res && res.decision !== undefined && res.decision !== null ? String(res.decision) : '';
    markPermissionResolved(rec.reqId, statusText, decision);
  } catch (e) {
    rec.submitted = false;
    rec.buttons.forEach((b) => { b.disabled = false; });
    rec.statusEl.hidden = true;
    toast('审批失败：' + e.message, 'error');
  }
}

/* ------------------------------------------------------------------ */
/* session list / header                                               */
/* ------------------------------------------------------------------ */

function agentLabel(driverId) {
  const id = String(driverId || '').toLowerCase();
  if (id === 'codex') return 'CODEX';
  if (id === 'qoder') return 'QODER';
  if (id === 'chat') return 'CHAT';
  if (id === 'agy') return 'AGY';
  return id ? id.toUpperCase() : 'AGY';
}

function timeAgo(value) {
  const t = Date.parse(value || '');
  if (!isFinite(t)) return '';
  const sec = Math.max(0, Math.round((Date.now() - t) / 1000));
  if (sec < 60) return '刚刚';
  const min = Math.round(sec / 60);
  if (min < 60) return min + ' 分钟前';
  const hr = Math.round(min / 60);
  if (hr < 24) return hr + ' 小时前';
  return Math.round(hr / 24) + ' 天前';
}

function sessionMatches(session, query) {
  if (!query) return true;
  const hay = [
    session.title || '',
    session.driverId || '',
    agentLabel(session.driverId),
    session.cwd || '',
    session.nativeSessionId || ''
  ].join(' ').toLowerCase();
  return hay.includes(query);
}

function sessionGroupLabel(session) {
  const t = Date.parse(session.updatedAt || session.createdAt || '');
  if (!isFinite(t)) return '更早';
  const now = new Date();
  const startOfToday = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  if (t >= startOfToday) return '今天';
  if (t >= startOfToday - 86400000) return '昨天';
  if (t >= startOfToday - 6 * 86400000) return '近 7 天';
  return '更早';
}

function renderSessions() {
  if (!dom.sessionList) return;
  dom.sessionList.innerHTML = '';
  const query = String(state.sessionSearch || '').trim().toLowerCase();
  const visible = state.sessions.filter((s) => sessionMatches(s, query));
  if (!state.sessions.length) {
    dom.sessionList.appendChild(mk('div', 'session-empty', '还没有会话'));
    updateMenuBadge();
    return;
  }
  if (!visible.length) {
    dom.sessionList.appendChild(mk('div', 'session-empty', '没有匹配的会话'));
    updateMenuBadge();
    return;
  }
  let lastGroup = '';
  for (const s of visible) {
    const group = sessionGroupLabel(s);
    if (group !== lastGroup) {
      dom.sessionList.appendChild(mk('div', 'session-group-label', group));
      lastGroup = group;
    }
    const active = s.id === state.sessionId;
    const driverId = String(s.driverId || 'agy').toLowerCase();
    const row = mk('div', 'session-row' + (active ? ' active' : ''));
    row.dataset.driver = driverId === 'codex' || driverId === 'qoder' ? driverId : 'agy';
    const item = mk('button', 'session-item' + (active ? ' active' : ''));
    item.type = 'button';
    item.dataset.sessionId = s.id;
    const title = mk('span', 's-title', s.title || '未命名会话');
    const meta = mk('span', 's-meta');
    const agent = mk('span', 's-agent ' + String(s.driverId || '').toLowerCase(), agentLabel(s.driverId));
    meta.appendChild(agent);
    const ago = timeAgo(s.updatedAt || s.createdAt);
    if (ago) meta.appendChild(mk('span', null, '· ' + ago));
    if (s.status === 'running') meta.appendChild(mk('span', null, '· 运行中'));
    if (s.status === 'waiting_permission') meta.appendChild(mk('span', null, '· 待审批'));
    if (!active && getDraft(s.id)) meta.appendChild(mk('span', 'draft-tag', '[草稿]'));
    item.appendChild(title);
    item.appendChild(meta);
    const pending = Number(s.pendingPermissionCount || 0) > 0 || s.status === 'waiting_permission';
    if (pending) item.appendChild(mk('span', 's-pending'));
    item.addEventListener('click', () => openSession(s.id));
    const del = mk('button', 's-delete');
    del.type = 'button';
    del.setAttribute('aria-label', '删除会话');
    del.title = '删除会话';
    del.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M4 7h16M9 7V5h6v2M7 7l1 13h8l1-13M10 11v6M14 11v6"/></svg>';
    del.addEventListener('click', (ev) => {
      ev.preventDefault();
      ev.stopPropagation();
      deleteSession(s);
    });
    row.appendChild(item);
    row.appendChild(del);
    dom.sessionList.appendChild(row);
  }
  updateMenuBadge();
}

async function deleteSession(sessionOrId) {
  const id = typeof sessionOrId === 'string' ? sessionOrId : (sessionOrId && sessionOrId.id);
  if (!id) return;
  const live = state.sessions.find((s) => s.id === id) || (state.session && state.session.id === id ? state.session : null);
  const title = (live && live.title) || '当前会话';
  const ok = await confirmAction('删除会话', '确定删除「' + title + '」？历史记录与上传附件将被永久清理。', '删除');
  if (!ok) return;
  try {
    const res = await api('/api/sessions/' + encodeURIComponent(id), { method: 'DELETE' });
    state.sessions = state.sessions.filter((s) => s.id !== id);
    if (state.sessionId === id) {
      state.queueItems = [];
      state.queuePaused = false;
      state.queueEditingId = null;
      renderQueueTray();
      startNewChat();
      clearDraft(id);
    } else {
      clearDraft(id);
      renderSessions();
    }
    if (dom.welcome && !dom.welcome.hidden) renderWelcome();
    toast(res && res.cancelled ? '会话已删除（进行中的回合已取消）' : '会话已删除');
  } catch (e) {
    toast('删除失败：' + e.message, 'error');
  }
}

function updateMenuBadge() {
  if (!dom.menuDot) return;
  const anyPerm = state.sessions.some((s) => Number(s.pendingPermissionCount || 0) > 0 || s.status === 'waiting_permission');
  const companionUnread = !!(state.companionProfile && Number(state.companionProfile.unreadCount || 0) > 0);
  dom.menuDot.hidden = !(anyPerm || companionUnread);
}

function parseMaybeJSON(value) {
  if (typeof value !== 'string') return value;
  const trimmed = value.trim();
  if (!trimmed) return null;
  try { return JSON.parse(trimmed); } catch (e) { return null; }
}

function normalizeDriverConfig(driverId, data) {
  return {
    driverId: driverId,
    configOptions: data && data.configOptions !== undefined ? data.configOptions : [],
    models: data && data.models !== undefined ? data.models : null,
    modes: data && data.modes !== undefined ? data.modes : null,
    source: (data && data.source) || 'none',
    at: Date.now()
  };
}

function ensureDriverConfig(driverId, opts) {
  const key = String(driverId || '').toLowerCase();
  if (!key) return Promise.resolve(null);
  const o = opts || {};
  const provider = String(o.provider || '').trim();
  const force = !!(o.probe || o.force || o.refresh || provider);
  if (!force && state.driverConfigs[key]) return Promise.resolve(state.driverConfigs[key]);
  const loadKey = provider ? (key + ':' + provider) : key;
  if (state.driverConfigLoading[loadKey]) {
    const inflight = state.driverConfigLoading[loadKey];
    if (!o.probe && !o.refresh) return inflight;
    return inflight.then(() => ensureDriverConfig(key, { probe: !!o.probe, refresh: !!o.refresh, provider, force: true, silent: o.silent })).catch(() => null);
  }
  const params = [];
  if (o.probe) params.push('probe=1');
  if (o.refresh) params.push('refresh=1');
  if (provider) params.push('provider=' + encodeURIComponent(provider));
  const qs = params.length ? ('?' + params.join('&')) : '';
  const task = api('/api/drivers/' + encodeURIComponent(key) + '/config-options' + qs)
    .then((data) => {
      const cfg = normalizeDriverConfig(key, data);
      state.driverConfigs[key] = cfg;
      return cfg;
    })
    .catch((e) => {
      if (!o.silent) toast('读取 ' + agentLabel(key) + ' 配置失败：' + e.message, 'error');
      return state.driverConfigs[key] || null;
    })
    .finally(() => { delete state.driverConfigLoading[loadKey]; });
  state.driverConfigLoading[loadKey] = task;
  return task;
}

function mergeRefreshedConfigOptions(existingRaw, freshRaw) {
  const existing = parseMaybeJSON(existingRaw);
  const fresh = parseMaybeJSON(freshRaw);
  if (!Array.isArray(fresh) || !fresh.length) return existingRaw;
  if (!Array.isArray(existing) || !existing.length) return fresh;
  const currentById = {};
  for (const item of existing) {
    if (item && typeof item === 'object' && item.id) {
      currentById[String(item.id).toLowerCase()] = item.currentValue !== undefined ? item.currentValue : item.current;
    }
  }
  return fresh.map((item) => {
    if (!item || typeof item !== 'object' || !item.id) return item;
    const key = String(item.id).toLowerCase();
    const prevVal = currentById[key];
    if (prevVal !== undefined && prevVal !== '') {
      const opts = Array.isArray(item.options) ? item.options : [];
      const stillValid = !opts.length || opts.some((c) => {
        const v = (c && typeof c === 'object') ? (c.value !== undefined ? c.value : c.id) : c;
        return String(v || '').toLowerCase() === String(prevVal).toLowerCase();
      });
      if (stillValid) return Object.assign({}, item, { currentValue: prevVal });
    }
    return item;
  });
}

function groupKindForId(id) {
  const low = String(id || '').toLowerCase();
  if (/provider/.test(low)) return 'provider';
  if (/thought|reason/.test(low)) return 'thought_level';
  if (/model/.test(low)) return 'model';
  if (/mode/.test(low)) return 'mode';
  return '';
}

function modelsChoices(raw) {
  const m = parseMaybeJSON(raw);
  let list = [];
  if (Array.isArray(m)) list = m;
  else if (m && typeof m === 'object') list = m.availableModels || m.models || [];
  if (!Array.isArray(list)) return [];
  return list.map((x) => {
    if (typeof x === 'string') return { value: x, name: x, desc: '' };
    if (!x || typeof x !== 'object') return null;
    const v = x.modelId || x.id || x.value;
    if (!v) return null;
    return { value: String(v), name: String(x.name || x.displayName || v), desc: String(x.description || x.desc || '') };
  }).filter(Boolean);
}

function currentModelFrom(raw) {
  const m = parseMaybeJSON(raw);
  if (!m || typeof m !== 'object' || Array.isArray(m)) return '';
  return String(m.currentModelId || m.currentModel || m.current || '');
}

function modesChoices(raw) {
  const m = parseMaybeJSON(raw);
  let list = [];
  if (Array.isArray(m)) list = m;
  else if (m && typeof m === 'object') list = m.availableModes || m.modes || [];
  if (!Array.isArray(list)) return [];
  return list.map((x) => {
    if (typeof x === 'string') return { value: x, name: x, desc: '' };
    if (!x || typeof x !== 'object') return null;
    const v = x.id || x.modeId || x.value;
    if (!v) return null;
    return { value: String(v), name: String(x.name || x.displayName || v), desc: String(x.description || x.desc || '') };
  }).filter(Boolean);
}

function currentModeFrom(raw) {
  const m = parseMaybeJSON(raw);
  if (!m || typeof m !== 'object' || Array.isArray(m)) return '';
  return String(m.currentModeId || m.currentMode || m.current || '');
}

function groupsFromOptions(rawOptions, modelsRaw, modesRaw, prefs) {
  const raw = parseMaybeJSON(rawOptions);
  const list = Array.isArray(raw) ? raw : [];
  const groups = list.map((o) => {
    if (!o || typeof o !== 'object') return null;
    const id = String(o.id || o.configId || o.configID || '');
    if (!id) return null;
    let choices = Array.isArray(o.options) ? o.options : (Array.isArray(o.choices) ? o.choices : []);
    choices = choices.map((c) => {
      if (typeof c === 'string') return { value: c, name: c, desc: '' };
      if (!c || typeof c !== 'object') return null;
      const value = c.value !== undefined ? c.value : (c.id !== undefined ? c.id : c.optionId);
      if (value === undefined || value === null) return null;
      return { value: String(value), name: String(c.name || c.label || c.title || value), desc: String(c.description || c.desc || '') };
    }).filter(Boolean);
    const kind = groupKindForId(id);
    if (!choices.length) {
      if (kind === 'model') choices = modelsChoices(modelsRaw);
      else if (kind === 'mode') choices = modesChoices(modesRaw);
    }
    let current = String(o.currentValue !== undefined ? o.currentValue : (o.current !== undefined ? o.current : ''));
    if (!current && kind === 'model') current = currentModelFrom(modelsRaw);
    if (!current && kind === 'mode') current = currentModeFrom(modesRaw);
    if (prefs && kind && prefs[kind]) current = String(prefs[kind]);
    return {
      id,
      name: String(o.name || o.label || id),
      category: String(o.category || id),
      kind,
      current,
      choices
    };
  }).filter(Boolean);

  const modelChoices = modelsChoices(modelsRaw);
  if (modelChoices.length) {
    let mg = groups.find((g) => groupKindForId(g.id) === 'model');
    if (!mg) {
      mg = { id: 'model', name: 'Model', category: 'model', kind: 'model', current: '', choices: [] };
      groups.unshift(mg);
    }
    if (!mg.choices.length) mg.choices = modelChoices;
    if (!mg.current) mg.current = (prefs && prefs.model) || currentModelFrom(modelsRaw);
  }
  const modeList = modesChoices(modesRaw);
  if (modeList.length) {
    let mg = groups.find((g) => groupKindForId(g.id) === 'mode');
    if (!mg) {
      mg = { id: 'mode', name: 'Mode', category: 'mode', kind: 'mode', current: '', choices: [] };
      groups.push(mg);
    }
    if (!mg.choices.length) mg.choices = modeList;
    if (!mg.current) mg.current = (prefs && prefs.mode) || currentModeFrom(modesRaw);
  }
  return groups;
}

function ensureYoloModeChoice(groups) {
  const mg = groupFor('mode', groups);
  if (!mg) return groups;
  if (!Array.isArray(mg.choices)) mg.choices = [];
  const hasYolo = mg.choices.some((c) => String(c.value).toLowerCase() === 'yolo');
  if (!hasYolo) mg.choices.push({ value: 'yolo', name: 'YOLO', desc: '全自动免审批：自动放行所有工具与命令请求' });
  return groups;
}

function configGroups() {
  if (!state.session) return presetGroups();
  let groups = groupsFromOptions(state.session.configOptions, state.session.models, state.session.modes, null);
  if (!groups.length) {
    const cache = state.driverConfigs[String(state.session.driverId || '').toLowerCase()];
    if (cache) groups = groupsFromOptions(cache.configOptions, cache.models, cache.modes, null);
  }
  if (!groups.length) return presetGroups(state.session.driverId);
  // AGY sessions can always switch into the gateway-side YOLO mode, even when
  // their historical configOptions predate it. Qoder exposes native yolo and
  // Codex has no AGY-style virtual mode.
  if (String(state.session.driverId || '').toLowerCase() === 'agy') ensureYoloModeChoice(groups);
  return groups;
}

function presetGroups(driverId) {
  const driver = String(driverId || state.newDriver || '').toLowerCase();
  const usePrefs = driver === String(state.newDriver || '').toLowerCase();
  const cache = state.driverConfigs[driver];
  if (cache) {
    const dynamic = groupsFromOptions(cache.configOptions, cache.models, cache.modes, usePrefs ? state.newPrefs : null);
    if (dynamic.length) return driver === 'agy' ? ensureYoloModeChoice(dynamic) : dynamic;
  }
  if (driver === 'qoder') {
    // Qoder's first probe can take a moment; show its real native modes
    // without inventing a thought_level group.
    return [
      { id: 'model', name: 'Model', category: 'model', kind: 'model', current: usePrefs ? (state.newPrefs.model || '') : '', choices: [] },
      { id: 'mode', name: 'Mode', category: 'mode', kind: 'mode', current: '', choices: modeChoices('qoder') }
    ];
  }
  return [
    { id: 'model', name: 'Model', category: 'model', kind: 'model', current: usePrefs ? (state.newPrefs.model || '') : '', choices: [] },
    { id: 'thought_level', name: 'Thinking Level', category: 'thought_level', kind: 'thought_level', current: usePrefs ? (state.newPrefs.thought_level || '') : '', choices: thoughtChoices() },
    { id: 'mode', name: 'Mode', category: 'mode', kind: 'mode', current: '', choices: modeChoices(driver) }
  ];
}

function thoughtChoices() {
  return THOUGHT.map((t) => ({ value: t.value, name: t.name, desc: t.desc }));
}

function modeChoices(driverId) {
  const id = String(driverId || '').toLowerCase();
  const list = id === 'codex' ? CODEX_MODES : (id === 'qoder' ? QODER_MODES : AGY_MODES);
  return list.map((m) => ({ value: m.value, name: m.name, desc: m.desc }));
}

function groupFor(kind, groups) {
  const list = groups || configGroups();
  return list.find((g) => g.id === kind) ||
    list.find((g) => g.kind === kind) ||
    list.find((g) => groupKindForId(g.id) === kind) || null;
}

function choiceFor(group) {
  if (!group) return null;
  const cur = String(group.current || '').toLowerCase();
  return group.choices.find((c) => String(c.value).toLowerCase() === cur) || null;
}

function thoughtLabel(value) {
  const v = String(value || '').toLowerCase();
  if (v === 'off' || v === 'none') return '关闭';
  if (v === 'auto' || v === 'default') return '默认';
  const hit = THOUGHT.find((t) => t.value === v);
  return hit ? hit.label : (value || '默认');
}

function modeLabel(value) {
  const v = String(value || '').toLowerCase();
  const meta = MODE_META[v];
  if (meta) return meta.label;
  const hit = AGY_MODES.concat(QODER_MODES, CODEX_MODES).find((m) => m.value.toLowerCase() === v);
  return hit ? hit.name : (value || '默认');
}

function modelLabel(session) {
  if (!session) return String(state.newDriver).toLowerCase() === 'codex' ? '模型' : '默认模型';
  const g = groupFor('model', configGroups());
  const c = choiceFor(g);
  if (c && c.name) return c.name;
  if (g && g.current) return g.current;
  const models = parseMaybeJSON(session.models);
  if (models && models.currentModelId) return String(models.currentModelId);
  return '模型';
}

function applyAgentTint(driverId) {
  const d = String(driverId || '').toLowerCase();
  const target = (d === 'codex' || d === 'qoder' || d === 'chat') ? d : 'agy';
  if (dom.main) dom.main.dataset.driver = target;
  else {
    const main = document.querySelector('.main');
    if (main) main.dataset.driver = target;
  }
}

function renderHeader() {
  if (!dom.sessionTitle) return;
  if (state.companionMode) { renderCompanionHeader(); return; }
  const s = state.session;
  applyAgentTint(s ? s.driverId : state.newDriver);
  dom.sessionTitle.textContent = s ? (s.title || '未命名会话') : 'Grock';
  if (s) {
    dom.agentBadge.hidden = false;
    dom.agentBadge.textContent = agentLabel(s.driverId);
    const d = String(s.driverId || '').toLowerCase();
    dom.agentBadge.classList.toggle('codex', d === 'codex');
    dom.agentBadge.classList.toggle('qoder', d === 'qoder');
    const groups = configGroups();
    const tg = groupFor('thought_level', groups);
    const tc = choiceFor(tg);
    const thought = tc ? (THOUGHT.find((t) => t.value === String(tc.value).toLowerCase()) || {}).label || tc.name : '';
    dom.modelSummary.textContent = modelLabel(s) + (thought ? ' · ' + thought : '');
  } else {
    dom.agentBadge.hidden = true;
    const base = state.newCwd ? state.newCwd.split('/').filter(Boolean).pop() : '';
    dom.modelSummary.textContent = agentLabel(state.newDriver) + (base ? ' · ' + base : ' · 待创建');
  }
  setConn(state.wsState || 'offline');
}

function renderChips() {
  if (!dom.modelChipValue) return;
  const groups = configGroups();
  const pg = groupFor('provider', groups);
  const pc = choiceFor(pg);
  if (dom.providerChipValue) dom.providerChipValue.textContent = pc && pc.name ? pc.name : (pg && pg.current ? pg.current : 'Provider');
  if (dom.providerChip) dom.providerChip.hidden = !pg || !Array.isArray(pg.choices) || !pg.choices.length;

  const mg = groupFor('model', groups);
  const mc = choiceFor(mg);
  dom.modelChipValue.textContent = mc && mc.name ? mc.name : (mg && mg.current ? mg.current : (state.session ? '模型' : (String(state.newDriver).toLowerCase() === 'codex' ? '模型' : '默认模型')));

  const tg = groupFor('thought_level', groups);
  const tc = choiceFor(tg);
  dom.thoughtChipValue.textContent = '思考: ' + (tc ? thoughtLabel(tc.value) : '默认');
  if (dom.thoughtChip) dom.thoughtChip.hidden = !tg || !Array.isArray(tg.choices) || !tg.choices.length;
  if (dom.chips) dom.chips.scrollLeft = 0;
}

function applySession(sess) {
  if (!sess || !sess.id) return;
  if (state.sessionId && sess.id !== state.sessionId) return;
  const prev = state.session || {};
  const merged = Object.assign({}, prev, sess);
  if (!sess.availableCommands && prev.availableCommands) merged.availableCommands = prev.availableCommands;
  state.session = merged;
  const driverKey = String(merged.driverId || '').toLowerCase();
  if (driverKey && (merged.configOptions !== undefined || merged.models !== undefined || merged.modes !== undefined)) {
    const prevCfg = state.driverConfigs[driverKey] || {};
    state.driverConfigs[driverKey] = {
      driverId: driverKey,
      configOptions: merged.configOptions !== undefined ? merged.configOptions : prevCfg.configOptions,
      models: merged.models !== undefined ? merged.models : prevCfg.models,
      modes: merged.modes !== undefined ? merged.modes : prevCfg.modes,
      source: prevCfg.source || 'cache',
      at: Date.now()
    };
  }
  if (Array.isArray(sess.queuedMessages)) state.queueItems = sess.queuedMessages;
  if (typeof sess.queuePaused === 'boolean') state.queuePaused = sess.queuePaused;
  renderQueueTray();
  renderHeader();
  renderChips();
  applyStatus(state.session.status || 'idle');
}

function applyStatus(status) {
  const value = status || 'idle';
  if (state.session) state.session.status = value;
  state.busy = value === 'running' || value === 'waiting_permission' || value === 'cancelling';
  if (dom.stopBtn) dom.stopBtn.hidden = !state.busy;
  if (dom.sendBtn) {
    // Keep the send button visible while busy: the user can either stop the
    // current turn or push another message straight into the waiting area.
    dom.sendBtn.hidden = false;
    dom.sendBtn.classList.toggle('queue-mode', state.busy);
    dom.sendBtn.setAttribute('aria-label', state.busy ? '加入等待区' : '发送');
    dom.sendBtn.title = state.busy ? '加入等待区' : '发送';
  }
  if (dom.promptInput) {
    dom.promptInput.placeholder = state.companionMode
      ? (state.busy ? '可以直接发，会先放进等待区…' : '发条消息聊聊…')
      : (state.busy ? '运行中可继续发消息，将进入等待区…' : '输入消息，或输入 / 查看指令…');
  }
  renderQueueTray();
  updateSendEnabled();
  if (state.companionMode && (value === 'idle' || value === 'error')) {
    state.companionLiveActivity = '';
    renderHeader();
  }
  const live = state.sessions.find((s) => s.id === state.sessionId);
  if (live) live.status = value;
  renderSessions();
}

function setConn(kind) {
  state.wsState = kind || 'offline';
  if (dom.connDot) {
    dom.connDot.dataset.state = state.wsState;
    dom.connDot.title = state.wsState === 'online' ? '已连接' : state.wsState === 'connecting' ? '连接中' : '离线';
  }
}

function titleFromList(id) {
  const s = state.sessions.find((x) => x.id === id);
  return s ? s.title : '';
}

function updateHash(id) {
  try {
    history.replaceState(Object.assign({}, history.state || {}, { grockView: state.mobileView === 'detail' ? 'detail' : 'list' }), '', location.pathname + location.search + '#session=' + encodeURIComponent(id));
  } catch (e) {
    try { location.hash = 'session=' + encodeURIComponent(id); } catch (e2) { /* ignore */ }
  }
}

function clearHash() {
  try {
    const nextState = Object.assign({}, history.state || {}, { grockView: state.mobileView === 'detail' ? 'detail' : 'list' });
    delete nextState.grockOverlay;
    history.replaceState(nextState, '', location.pathname + location.search);
  } catch (e) { /* ignore */ }
}

function parseHashSession() {
  const m = /(?:^|[#&])session=([^&]+)/.exec(location.hash || '');
  if (!m) return '';
  try { return decodeURIComponent(m[1]); } catch (e) { return m[1]; }
}

/* ------------------------------------------------------------------ */
/* overlay history (Android back key / browser swipe-back)             */
/* ------------------------------------------------------------------ */

/* Walk one history entry back without letting the resulting popstate close
 * anything else. The 400ms safety reset guarantees a swallowed/missing
 * popstate can never eat a future user back press. */
function popHistorySilently() {
  state.ignorePopstate++;
  if (state.ignorePopstateTimer) clearTimeout(state.ignorePopstateTimer);
  state.ignorePopstateTimer = setTimeout(() => {
    state.ignorePopstate = 0;
    state.ignorePopstateTimer = null;
  }, 400);
  try { history.back(); } catch (e) { /* ignore */ }
}

/* Overlay entries remember the active mobile view so unwinding an overlay
 * never accidentally flips the WeChat-style list <-> detail layout. */
function pushOverlayHistory(tag) {
  try {
    history.pushState({ grockView: state.mobileView === 'detail' ? 'detail' : 'list', grockOverlay: tag }, '', location.href);
  } catch (e) { /* some WebViews reject pushState */ }
}

function popOverlayHistoryIfMatching(tag, opts) {
  if (opts && opts.fromHistory === true) return;
  if (history.state && history.state.grockOverlay === tag) popHistorySilently();
}

function hasOpenOverlay() {
  for (const el of [dom.lightbox, dom.filePreviewModal, dom.filesSheet, dom.companionSheet, dom.sheet, dom.confirmModal, dom.renameModal, dom.pushModal, dom.dirModal, dom.unlockModal]) {
    if (el && !el.hidden) return true;
  }
  return false;
}

function closeModalOverlay(modal, opts) {
  if (!modal || modal.hidden) return false;
  modal.hidden = true;
  popOverlayHistoryIfMatching(modal.id, opts);
  return true;
}

function closeTopOverlay(opts) {
  if (dom.lightbox && !dom.lightbox.hidden) { closeLightbox(opts); return true; }
  if (dom.filePreviewModal && !dom.filePreviewModal.hidden) { closeFilePreview(opts); return true; }
  if (dom.filesSheet && !dom.filesSheet.hidden) { closeFilesSheet(opts); return true; }
  if (dom.companionSheet && !dom.companionSheet.hidden) { closeCompanionSheet(opts); return true; }
  if (dom.sheet && !dom.sheet.hidden) { closeSheet(opts); return true; }
  for (const modal of [dom.confirmModal, dom.renameModal, dom.pushModal, dom.dirModal, dom.unlockModal]) {
    if (modal && !modal.hidden) {
      if (modal === dom.confirmModal) resolveConfirm(false, opts);
      else closeModalOverlay(modal, opts);
      return true;
    }
  }
  return false;
}

/* ------------------------------------------------------------------ */
/* mobile WeChat-style navigation                                      */
/* ------------------------------------------------------------------ */

function updateMenuBtnIcon() {
  if (!dom.menuBtn) return;
  const back = isMobileNav() && state.mobileView === 'detail';
  const icon = dom.menuBtn.querySelector('svg');
  if (icon) icon.innerHTML = back ? MENU_ICON_BACK : MENU_ICON_HAMBURGER;
  dom.menuBtn.setAttribute('aria-label', back ? '返回会话列表' : '打开会话列表');
  dom.menuBtn.classList.toggle('is-back', back);
}

function setMobileView(view, opts) {
  const next = view === 'detail' ? 'detail' : 'list';
  state.mobileView = next;
  if (dom.app) dom.app.dataset.mobileView = next;
  updateMenuBtnIcon();
  if (!isMobileNav()) return;
  if (dom.scrim) dom.scrim.hidden = true;
  if (dom.drawer) dom.drawer.classList.toggle('open', next === 'list');
}

function enterMobileDetail(historyHash, opts) {
  if (!isMobileNav()) return;
  const options = opts || {};
  const wasList = state.mobileView !== 'detail';
  if (wasList && !options.fromHistory) {
    try {
      history.pushState({ grockView: 'detail' }, '', historyHash || location.href);
      state.mobileHistoryPushed = true;
    } catch (e) { /* some WebViews reject pushState; the UI still switches */ }
  }
  setMobileView('detail');
}

function showMobileList(opts) {
  if (window.__grockStudio) window.__grockStudio.close();
  const options = opts || {};
  // Hide overlay chrome without spawning extra history.back() loops; the
  // single detail-entry unwind below owns the back step.
  closeTopOverlay({ fromHistory: true });
  let poppedDetail = false;
  if (!(options.fromHistory === true) && history.state && history.state.grockView === 'detail' && !history.state.grockOverlay) {
    // Tapping the top-left '<' must consume the detail entry we pushed on
    // enterMobileDetail so webView.canGoBack() is false on the home list.
    popHistorySilently();
    poppedDetail = true;
  }
  saveCurrentDraft();
  closeWS();
  state.sessionId = null;
  state.session = null;
  state.companionMode = false;
  state.mobileHistoryPushed = false;
  state.busy = false;
  state.attachments = [];
  state.queueItems = [];
  state.queuePaused = false;
  state.queueEditingId = null;
  if (dom.messages) dom.messages.innerHTML = '';
  if (dom.stopBtn) dom.stopBtn.hidden = true;
  renderQueueTray();
  renderAttachments();
  applyCompanionModeUI();
  setWelcome(false);
  renderHeader();
  renderSessions();
  setMobileView('list');
  if (options.clearHash !== false && !poppedDetail) clearHash();
  // Quiet refreshes keep drafts, running spinners and unread counts current.
  loadSessions().catch(() => {});
  loadCompanion().catch(() => {});
  return true;
}

function syncMobileNavChrome() {
  updateMenuBtnIcon();
  if (!isMobileNav()) {
    if (dom.drawer) dom.drawer.classList.remove('open');
    if (dom.scrim) dom.scrim.hidden = true;
    return;
  }
  if (dom.scrim) dom.scrim.hidden = true;
  if (dom.drawer) dom.drawer.classList.toggle('open', state.mobileView !== 'detail');
}

async function loadSessions() {
  try {
    const data = await api('/api/sessions');
    state.sessions = Array.isArray(data && data.sessions) ? data.sessions : [];
    renderSessions();
    if (dom.welcome && !dom.welcome.hidden) renderWelcome();
    return true;
  } catch (e) {
    if (e.status !== 401) toast('读取会话失败：' + e.message, 'error');
    return false;
  }
}

function refreshSessionsSoon() {
  clearTimeout(state.refreshTimer);
  state.refreshTimer = setTimeout(() => { loadSessions().catch(() => {}); }, 260);
}

function parseEventPayload(ev) {
  let payload = ev && ev.payload;
  if (typeof payload === 'string') {
    try { payload = JSON.parse(payload); } catch (e) { payload = {}; }
  }
  return payload && typeof payload === 'object' ? payload : {};
}

function renderHistoryEvents(events, prepend) {
  const host = dom.messages;
  const temp = document.createElement('div');
  dom.messages = temp;
  state.historicalRender = true;
  state.suppressScroll = true;
  state.historyPrepend = !!prepend;
  state.historyPrependKeys = prepend ? new Set(state.toolCards.keys()) : null;
  const skip = new Set(['permission_request', 'permission_resolved', 'session_status', 'session_info', 'available_commands', 'native_session_bound']);
  try {
    for (const ev of events) {
      if (!ev) continue;
      const kind = String(ev.kind || '');
      if (skip.has(kind)) continue;
      renderEventKind(kind, parseEventPayload(ev), Number(ev.seq || 0));
    }
  } finally {
    state.suppressScroll = false;
    state.historicalRender = false;
    state.historyPrepend = false;
    state.historyPrependKeys = null;
    dom.messages = host;
  }
  const frag = document.createDocumentFragment();
  while (temp.firstChild) frag.appendChild(temp.firstChild);
  return frag;
}

function clearHistoryMoreButton() {
  const btn = document.getElementById('historyMoreBtn');
  if (btn) btn.remove();
}

function updateHistoryMoreButton() {
  if (!state.historyHasMore || !state.sessionId) {
    clearHistoryMoreButton();
    return;
  }
  let btn = document.getElementById('historyMoreBtn');
  if (!btn) {
    btn = mk('button', 'history-more', '加载更早消息');
    btn.type = 'button';
    btn.id = 'historyMoreBtn';
    btn.addEventListener('click', () => { loadOlderMessages(); });
  }
  dom.messages.insertBefore(btn, dom.messages.firstChild);
}

async function loadSessionTail(id) {
  const data = await api('/api/sessions/' + encodeURIComponent(id) + '/events?tail=1&limit=200');
  if (state.sessionId !== id) return;
  const events = Array.isArray(data && data.events) ? data.events : [];
  const firstSeq = events.length ? Number(events[0].seq || 0) : 0;
  const lastEventSeq = events.length ? Number(events[events.length - 1].seq || 0) : 0;
  state.historySessionId = id;
  state.historyOldestSeq = Number(data && data.oldestSeq || 0) || firstSeq;
  state.historyHasMore = !!(data && data.hasMore);
  state.lastSeq = lastEventSeq;
  const frag = renderHistoryEvents(events);
  dom.messages.innerHTML = '';
  dom.messages.appendChild(frag);
  updateHistoryMoreButton();
  jumpToBottom(true);
}

async function loadOlderMessages() {
  if (state.historyLoading || !state.sessionId || !state.historyHasMore) return;
  const id = state.sessionId;
  const before = state.historyOldestSeq;
  if (!before) return;
  state.historyLoading = true;
  const oldBtn = document.getElementById('historyMoreBtn');
  if (oldBtn) { oldBtn.disabled = true; oldBtn.textContent = '加载中…'; }
  try {
    const data = await api('/api/sessions/' + encodeURIComponent(id) + '/events?beforeSeq=' + encodeURIComponent(String(before)) + '&limit=200');
    if (state.sessionId !== id) return;
    const host = dom.messages;
    const prevHeight = host.scrollHeight;
    const prevTop = host.scrollTop;
    const events = Array.isArray(data && data.events) ? data.events : [];
    const firstSeq = events.length ? Number(events[0].seq || 0) : 0;
    state.historyOldestSeq = Number(data && data.oldestSeq || 0) || firstSeq;
    state.historyHasMore = !!(data && data.hasMore);
    const frag = renderHistoryEvents(events, true);
    clearHistoryMoreButton();
    host.insertBefore(frag, host.firstChild);
    updateHistoryMoreButton();
    const delta = host.scrollHeight - prevHeight;
    host.scrollTop = prevTop + Math.max(0, delta);
  } catch (e) {
    if (oldBtn && oldBtn.isConnected) {
      oldBtn.disabled = false;
      oldBtn.textContent = '加载更早消息';
    }
    toast('加载更早消息失败：' + e.message, 'error');
  } finally {
    state.historyLoading = false;
  }
}

async function openSession(id) {
  if (!id) return;
  if (window.__grockStudio) window.__grockStudio.close();
  const changed = state.sessionId !== id;
  const companion = isCompanionSession(id);
  state.companionMode = companion;
  if (isMobileNav()) enterMobileDetail();
  applyCompanionModeUI();
  closeDrawer();

  if (!changed && state.ws && state.ws.readyState <= OPEN) return;

  if (changed) {
    saveCurrentDraft();
    closeWS();
    state.sessionId = id;
    state.session = null;
    state.lastSeq = 0;
    state.busy = false;
    state.streamBubbles = { text: null, thought: null };
    state.toolCards.clear();
    state.permCards.clear();
    state.pendingPerms.clear();
    clearTimeout(state.hydrateTimer);
    state.hydrateTimer = null;
    state.hydrateUntil = 0;
    state.authoritativeStatus = '';
    state.queuedPerms = [];
    state.attachments = [];
    state.pendingPrompt = null;
    state.queueItems = [];
    state.queuePaused = false;
    state.queueEditingId = null;
    renderQueueTray();
    state.contextUsage = null;
    state.historySessionId = '';
    state.historyOldestSeq = 0;
    state.historyHasMore = false;
    state.historyLoading = false;
    state.filesDir = '';
    state.gitDir = '';
    state.gitData = null;
    renderContextUsage();
    renderAttachments();
    dom.messages.innerHTML = '';
    setWelcome(false);
    restoreDraft(id);
    dom.sessionTitle.textContent = titleFromList(id) || '加载中…';
    dom.agentBadge.hidden = true;
    dom.modelSummary.textContent = '加载中…';
    dom.stopBtn.hidden = true;
    dom.sendBtn.hidden = false;
    updateSendEnabled();
    renderSessions();
    updateHash(id);
  }

  let tailPromise = Promise.resolve();
  if (changed) {
    tailPromise = loadSessionTail(id).catch((e) => {
      if (e && e.status === 401) return;
      toast('加载历史消息失败：' + e.message, 'error');
    });
  }

  try {
    const sess = await api('/api/sessions/' + encodeURIComponent(id));
    if (state.sessionId !== id) return;
    applySession(sess);
  } catch (e) {
    if (e && e.status === 401) return;
    toast('加载会话失败：' + e.message, 'error');
    return;
  }
  if (changed) await tailPromise;
  if (state.sessionId !== id) return;
  setWelcome(false);
  if (state.companionMode && dom.messages && !dom.messages.children.length) {
    renderCompanionWelcome();
  }
  connectWS();
  refreshSessionsSoon();
}

async function loadHealth() {
  try {
    const health = await api('/api/health');
    state.health = health;
    const version = (health && health.version) || '2.1.0';
    if (dom.versionLine) dom.versionLine.textContent = 'Obsidian Studio · v' + version;
    if (dom.drawerNote) dom.drawerNote.textContent = 'Grock · v' + version + ' · ' + ((health.drivers || []).length || 0) + ' agents';
    return true;
  } catch (e) {
    return false;
  }
}

/* ------------------------------------------------------------------ */
/* WebSocket                                                           */
/* ------------------------------------------------------------------ */

function wsURL() {
  const proto = location.protocol === 'https:' ? 'wss' : 'ws';
  const qs = new URLSearchParams();
  qs.set('sessionId', state.sessionId);
  qs.set('lastSeq', String(state.lastSeq || 0));
  if (state.token) qs.set('token', state.token);
  return proto + '://' + location.host + '/ws?' + qs.toString();
}

function connectWS() {
  if (!state.sessionId) return;
  if (state.ws && (state.ws.readyState === 0 || state.ws.readyState === OPEN)) return;
  clearTimeout(state.reconnectTimer);

  let ws;
  try { ws = new WebSocket(wsURL()); } catch (e) { setConn('offline'); scheduleReconnect(); return; }
  state.ws = ws;
  setConn('connecting');

  ws.onopen = () => {
    if (state.ws !== ws) return;
    state.lastFrameAt = Date.now();
    state.reconnectAttempt = 0;
    setConn('online');
    hideBanner();
    startPing();
    refreshSessionsSoon();
  };
  ws.onmessage = (ev) => {
    if (state.ws !== ws) return;
    state.lastFrameAt = Date.now();
    let frame;
    try { frame = JSON.parse(ev.data); } catch (e) { return; }
    handleFrame(frame);
  };
  ws.onerror = () => { try { ws.close(); } catch (e) { /* ignore */ } };
  ws.onclose = () => {
    if (state.ws !== ws) return;
    state.ws = null;
    stopPing();
    onSocketDrop();
  };
}

function closeWS() {
  if (state.ws) {
    const ws = state.ws;
    state.ws = null;
    try { ws.close(); } catch (e) { /* ignore */ }
  }
  stopPing();
  setConn('offline');
}

function scheduleReconnect() {
  if (!state.sessionId || document.visibilityState !== 'visible') return;
  clearTimeout(state.reconnectTimer);
  const delay = Math.min(8000, 700 * Math.pow(1.7, state.reconnectAttempt++));
  state.reconnectTimer = setTimeout(() => {
    if (!state.ws || state.ws.readyState > OPEN) connectWS();
  }, delay);
}

function onSocketDrop() {
  setConn('offline');
  scheduleReconnect();
}

function checkConnectionNow() {
  if (!state.sessionId) return;
  if (state.ws && state.ws.readyState === OPEN) {
    if (Date.now() - state.lastFrameAt > 45000) {
      try { state.ws.close(); } catch (e) { /* ignore */ }
      state.ws = null;
    } else {
      return;
    }
  }
  connectWS();
}

function startPing() {
  stopPing();
  state.pingTimer = setInterval(() => {
    if (state.ws && state.ws.readyState === OPEN) {
      try { state.ws.send(JSON.stringify({ type: 'ping' })); } catch (e) { /* ignore */ }
    }
  }, 20000);
}

function stopPing() {
  clearInterval(state.pingTimer);
  state.pingTimer = null;
}

function sendWS(obj) {
  const ws = state.ws;
  if (!ws || ws.readyState !== OPEN) return false;
  try { ws.send(JSON.stringify(obj)); return true; } catch (e) { return false; }
}

function handleFrame(frame) {
  if (!frame || !frame.type) return;
  switch (frame.type) {
    case 'session_state': onSessionState(frame); break;
    case 'delta': onDelta(frame); break;
    case 'seq_sync': onSeqSync(frame); break;
    case 'event': onEventFrame(frame); break;
    case 'permission_request': onPermissionRequest(frame); break;
    case 'turn_done': onTurnDone(frame); break;
    case 'queue_updated': onQueueUpdated(frame); break;
    case 'queue_ack': onQueueAck(frame); break;
    case 'companion_updated': onCompanionUpdated(frame); break;
    case 'pong': break;
    case 'error': {
      const pending = state.pendingPrompt;
      if (pending && frame.requestId && frame.requestId === pending.requestId) {
        state.pendingPrompt = null;
        applyStatus(state.authoritativeStatus || 'idle');
        restorePendingPrompt(pending);
      }
      toast(frame.error || '发生错误', 'error');
      for (const rec of state.permCards.values()) {
        if (rec.submitted) {
          rec.submitted = false;
          rec.buttons.forEach((b) => { b.disabled = false; });
          rec.statusEl.hidden = true;
        }
      }
      break;
    }
    default: break;
  }
}

function queuePendingPermissions(list) {
  clearTimeout(state.hydrateTimer);
  state.hydrateTimer = null;
  state.queuedPerms = Array.isArray(list) ? list.slice() : [];
  if (!state.queuedPerms.length) return;
  state.hydrateTimer = setTimeout(() => {
    state.hydrateTimer = null;
    flushQueuedPerms();
  }, 2500);
}

function flushQueuedPerms() {
  if (!state.queuedPerms.length) return;
  const list = state.queuedPerms;
  state.queuedPerms = [];
  state.hydrateUntil = 0;
  clearTimeout(state.hydrateTimer);
  state.hydrateTimer = null;
  for (const p of list) renderPermissionCard(p.reqId, p.tool, p.options, p.title);
  refreshSessionsSoon();
}

function maybeFlushQueuedPerms() {
  if (!state.queuedPerms.length) return;
  if (state.hydrateUntil > 0 && state.lastSeq >= state.hydrateUntil) flushQueuedPerms();
}

function maybeFinishHydration() {
  if (!(state.hydrateUntil > 0) || state.lastSeq < state.hydrateUntil) return;
  state.hydrateUntil = 0;
  finalizeStreams();
  // Replay is caught up: the server snapshot wins over stale historical
  // session_status events (e.g. a crashed turn that never emitted idle).
  applyStatus(state.authoritativeStatus || (state.session && state.session.status) || 'idle');
  maybeFlushQueuedPerms();
}

function onSessionState(frame) {
  const payload = frame.payload || {};
  if (payload.session) {
    state.authoritativeStatus = payload.session.status || 'idle';
    applySession(payload.session);
    if (state.session && state.session.id === state.sessionId) setWelcome(false);
  }
  applyStatus(state.authoritativeStatus || (state.session && state.session.status) || 'idle');

  const queued = payload.queuedMessages !== undefined
    ? payload.queuedMessages
    : (payload.session && payload.session.queuedMessages);
  if (Array.isArray(queued)) state.queueItems = queued;
  const paused = payload.queuePaused !== undefined
    ? payload.queuePaused
    : (payload.session && payload.session.queuePaused);
  if (typeof paused === 'boolean') state.queuePaused = paused;
  if (Array.isArray(queued) || typeof paused === 'boolean') {
    if (state.queueEditingId && !state.queueItems.some((it) => it && it.id === state.queueEditingId)) {
      state.queueEditingId = null;
    }
    renderQueueTray();
  }

  const pending = Array.isArray(payload.pendingPermissions) ? payload.pendingPermissions : [];
  const serverLast = Number(payload.lastSeq || 0);
  if (serverLast > 0 && serverLast < state.lastSeq) state.lastSeq = serverLast;

  if (state.lastSeq >= serverLast) {
    state.hydrateUntil = 0;
    state.queuedPerms = [];
    clearTimeout(state.hydrateTimer);
    state.hydrateTimer = null;
    for (const p of pending) renderPermissionCard(p.reqId, p.tool, p.options, p.title);
    applyStatus(state.authoritativeStatus || (state.session && state.session.status) || 'idle');
  } else {
    state.hydrateUntil = serverLast;
    queuePendingPermissions(pending);
  }
}

function onQueueUpdated(frame) {
  const p = parseEventPayload(frame);
  state.queueItems = Array.isArray(p.items) ? p.items : [];
  state.queuePaused = !!p.paused;
  if (state.queueEditingId && !state.queueItems.some((it) => it && it.id === state.queueEditingId)) {
    // The item being edited was auto-popped and sent: drop the stale editor.
    state.queueEditingId = null;
  }
  renderQueueTray();
  updateSendEnabled();
}

function onQueueAck(frame) {
  const p = parseEventPayload(frame);
  if (state.pendingPrompt && (!frame.requestId || frame.requestId === state.pendingPrompt.requestId)) {
    state.pendingPrompt = null;
  }
  state.queueItems = Array.isArray(p.items) ? p.items : [];
  state.queuePaused = !!p.paused;
  if (state.queueEditingId && !state.queueItems.some((it) => it && it.id === state.queueEditingId)) {
    state.queueEditingId = null;
  }
  renderQueueTray();
  updateSendEnabled();
}

function onDelta(frame) {
  if (frame.kind === 'text_delta') {
    // Body text has started: the thought stream is over. Remove the
    // blinking dots immediately instead of waiting for turn_done.
    if (state.streamBubbles.thought) finalizeStream('thought');
    appendDelta('text', frame.payload && frame.payload.text);
    if (state.companionMode && state.sessionId === COMPANION_SESSION_ID) markCompanionRead();
  } else if (frame.kind === 'thought_delta') {
    appendDelta('thought', frame.payload && frame.payload.text);
  }
}

function onSeqSync(frame) {
  const seq = Number(frame.seq || 0);
  if (seq > state.lastSeq) state.lastSeq = seq;
  // Deltas were already rendered; seq_sync only advances the cursor.
  const key = frame.kind === 'thought_delta' ? 'thought' : 'text';
  const rec = state.streamBubbles[key];
  if (rec) rec.synced = true;
  maybeFinishHydration();
}

function onEventFrame(frame) {
  const seq = Number(frame.seq || 0);
  const kind = frame.kind || '';
  // Any non-delta activity (tool call, plan, permission, error, user msg,
  // status…) means the current thought/text stream is finished. Never let a
  // thought animation survive into the next phase.
  if (kind !== 'thought' && kind !== 'text') finalizeStreams();
  if (seq && seq <= state.lastSeq) return;
  renderEventKind(kind, frame.payload || {}, seq);
  if (kind === 'text' && state.companionMode && state.sessionId === COMPANION_SESSION_ID) markCompanionRead();
  if (seq) state.lastSeq = seq;
  maybeFinishHydration();
  maybeFlushQueuedPerms();
}

function onPermissionRequest(frame) {
  finalizeStreams();
  const payload = frame.payload || {};
  renderPermissionCard(payload.reqId, payload.toolCall, payload.options, payload.title);
  const seq = Number(frame.seq || 0);
  const replaying = state.hydrateUntil > 0 && seq > 0 && seq <= state.hydrateUntil;
  if (!replaying) {
    if (state.session) state.session.status = 'waiting_permission';
    state.authoritativeStatus = 'waiting_permission';
    applyStatus('waiting_permission');
  }
  refreshSessionsSoon();
  if (seq > state.lastSeq) state.lastSeq = seq;
  maybeFinishHydration();
  maybeFlushQueuedPerms();
}

function onTurnDone(frame) {
  finalizeStreams();
  const seq = Number(frame.seq || 0);
  if (seq && seq <= state.lastSeq) return;
  const payload = frame.payload || {};
  if (!state.usageSinceTurn && payload.usage) renderUsage(payload.usage);
  state.usageSinceTurn = false;
  const replaying = state.hydrateUntil > 0 && seq > 0 && seq <= state.hydrateUntil;
  if (seq > state.lastSeq) state.lastSeq = seq;
  if (!replaying) {
    if (state.session) state.session.status = 'idle';
    state.authoritativeStatus = 'idle';
    applyStatus('idle');
    state.pendingPrompt = null;
    if (state.companionMode) {
      setCompanionLiveActivity('');
      if (state.sessionId === COMPANION_SESSION_ID) {
        markCompanionRead();
        loadCompanion().catch(() => {});
      }
    }
  }
  markLastAssistantTurnClosed();
  maybeFinishHydration();
  maybeFlushQueuedPerms();
  refreshSessionsSoon();
}

function renderEventKind(kind, payload, seq) {
  switch (kind) {
    case 'user_msg': renderUserMessage(payload); break;
    case 'text': addTextMessage('assistant', payload.text || payload.content || '', { proactive: !!(payload && payload.proactive) }); break;
    case 'thought': addThought(payload.text || payload.content || ''); break;
    case 'tool_call': upsertTool(payload); break;
    case 'tool_update': upsertTool(payload); break;
    case 'plan': renderPlan(payload); break;
    case 'permission_request':
      renderPermissionCard(payload.reqId, payload.toolCall, payload.options, payload.title);
      break;
    case 'permission_resolved':
      markPermissionResolved(payload.reqId, payload.status, payload.decision);
      break;
    case 'usage':
      if (renderUsage(payload) > 0) state.usageSinceTurn = true;
      break;
    case 'turn_done':
      if (payload && payload.usage && !state.usageSinceTurn) renderUsage(payload.usage);
      state.usageSinceTurn = false;
      markLastAssistantTurnClosed();
      break;
    case 'error': addError(payload.message || payload.error || '发生错误'); break;
    case 'session_info':
      if (payload.title) {
        if (state.session) state.session.title = payload.title;
        renderHeader();
        refreshSessionsSoon();
      }
      break;
    case 'available_commands':
      if (state.session && Array.isArray(payload.commands)) {
        state.session.availableCommands = payload.commands;
      }
      break;
    case 'session_status': {
      // While replaying historical events, a persisted `running` status must
      // not clobber the server's authoritative current status.
      const replaying = state.historicalRender || (state.hydrateUntil > 0 && Number(seq || 0) > 0 && Number(seq) <= state.hydrateUntil);
      if (payload.status && !replaying) applyStatus(payload.status);
      if (payload.title && state.session) {
        state.session.title = payload.title;
        renderHeader();
        refreshSessionsSoon();
      }
      break;
    }
    case 'native_session_bound': break;
    default: break;
  }
}

function isImageAttachment(a) {
  if (!a) return false;
  const mime = String(a.mimeType || '');
  if (/^image\//i.test(mime)) return true;
  return IMAGE_EXT_RE.test(String(a.path || a.name || ''));
}

function renderUserMessage(payload) {
  if (state.companionMode) removeCompanionWelcome();
  const steered = !!(payload && payload.steered);
  const { row, bubble } = messageRow('user');
  bubble.innerHTML = renderMarkdown(payload.text || '');
  if (steered) {
    row.classList.add('steered');
    bubble.classList.add('steered');
    const tag = mk('span', 'steer-tag');
    tag.appendChild(svg(ICONS.bolt, 'steer-tag-icon'));
    tag.appendChild(document.createTextNode('插话'));
    bubble.insertBefore(tag, bubble.firstChild);
  }
  decorateRendered(bubble);
  const list = Array.isArray(payload.attachments) ? payload.attachments : [];
  if (list.length) {
    const wrap = mk('div', 'msg-attachments');
    list.forEach((a) => {
      const path = String(a.path || '');
      const name = String(a.name || (path ? baseName(path) : '') || '附件');
      if (path && isImageAttachment(a)) {
        const card = mk('button', 'msg-image-card');
        card.type = 'button';
        card.dataset.lightboxPath = path;
        card.dataset.fileName = name;
        const img = mk('img');
        img.loading = 'lazy';
        img.alt = name;
        img.src = fileRawURL(path);
        img.addEventListener('error', () => { card.remove(); }, { once: true });
        card.appendChild(img);
        card.appendChild(mk('span', 'msg-image-name', name));
        wrap.appendChild(card);
        return;
      }
      const chip = mk('button', 'msg-attachment');
      chip.type = 'button';
      chip.appendChild(mk('span', null, '📎'));
      chip.appendChild(mk('span', null, name));
      if (path) {
        chip.dataset.filePath = path;
        chip.dataset.fileName = name;
      }
      wrap.appendChild(chip);
    });
    bubble.appendChild(wrap);
  }
  scrollBottom(true);
}



/* ------------------------------------------------------------------ */
/* companion — independent WeChat-style human-like AI friend           */
/* ------------------------------------------------------------------ */

const COMPANION_ACCENTS = ['amber', 'emerald', 'violet', 'sky', 'rose'];
const COMPANION_PRESETS = [
  { id: 'friend', title: '很熟的朋友', desc: '话不多、不端着，正事靠谱，闲聊随意' },
  { id: 'butler', title: '私人幕僚', desc: '话简短，直接给结论和一步建议' },
  { id: 'curious', title: '一起折腾的搭子', desc: '碰到有意思的东西随口甩你一句' }
];
const COMPANION_MIND_LABELS = {
  soul: '性格 (SOUL)',
  user: '眼中的你 (USER)',
  memory: '长期记忆 (MEMORY)',
  mood: '当下心境 (MOOD)',
  knowledge: '自学笔记 (KNOWLEDGE)',
  lessons: '自我反思 (LESSONS)'
};

function isCompanionSession(id) {
  return String(id || '') === COMPANION_SESSION_ID;
}

function companionPreviewText(p) {
  const profile = p || state.companionProfile || {};
  return profile.lastMessagePreview || '随时聊，不打扰的时候我在自己逛世界';
}

function setCompanionAvatarEl(el, avatar, accent) {
  if (!el) return;
  el.textContent = avatar || '澈';
  el.dataset.accent = accent || 'amber';
}

// updateCompanionChrome mirrors the profile into every entry point: drawer
// card, topbar avatar, unread badges, sheet header and the menu dot.
function updateCompanionChrome() {
  const p = state.companionProfile || {};
  const name = p.name || '林澈';
  const avatar = p.avatarText || '澈';
  const accent = p.avatarAccent || 'amber';
  const unread = Number(p.unreadCount || 0);
  setCompanionAvatarEl(dom.drawerCompanionAvatar, avatar, accent);
  setCompanionAvatarEl(dom.topCompanionAvatar, avatar, accent);
  setCompanionAvatarEl(dom.sheetCompanionAvatar, avatar, accent);
  setCompanionAvatarEl(dom.headerCompanionAvatar, avatar, accent);
  if (dom.drawerCompanionName) dom.drawerCompanionName.textContent = name;
  if (dom.drawerCompanionPreview) dom.drawerCompanionPreview.textContent = companionPreviewText(p);
  if (dom.drawerCompanionUnread) {
    dom.drawerCompanionUnread.hidden = unread <= 0;
    dom.drawerCompanionUnread.textContent = unread > 99 ? '99+' : String(unread);
  }
  if (dom.topCompanionDot) dom.topCompanionDot.hidden = unread <= 0;
  if (dom.sheetCompanionName) dom.sheetCompanionName.textContent = name;
  if (dom.sheetCompanionMood) dom.sheetCompanionMood.textContent = p.mood || '正在自己琢磨点东西';
  updateMenuBadge();
}

async function loadCompanion() {
  const data = await api('/api/companion');
  if (data && data.profile) {
    state.companionProfile = data.profile;
    state.companionPulseLog = Array.isArray(data.pulseLog) ? data.pulseLog : [];
    updateCompanionChrome();
    if (state.companionMode) applyCompanionModeUI();
  }
  return data;
}

// applyCompanionModeUI toggles the whole workbench chrome. When off, every
// developer affordance returns exactly as it was.
function applyCompanionModeUI() {
  if (!dom.main) return;
  const on = !!state.companionMode;
  const p = state.companionProfile || {};
  dom.main.dataset.companion = on ? 'true' : 'false';
  dom.main.dataset.companionInternals = p.showInternals ? 'true' : 'false';
  dom.main.dataset.companionAccent = p.avatarAccent || 'amber';
  if (dom.companionProfileBtn) dom.companionProfileBtn.hidden = !on;
  if (dom.companionTopBtn) dom.companionTopBtn.hidden = on;
  if (dom.filesBtn) dom.filesBtn.hidden = on;
  if (dom.newChatBtn) dom.newChatBtn.hidden = on;
  if (dom.moreBtn) dom.moreBtn.hidden = on;
  if (dom.headerCompanionAvatar) {
    dom.headerCompanionAvatar.hidden = !on;
    setCompanionAvatarEl(dom.headerCompanionAvatar, p.avatarText || '澈', p.avatarAccent || 'amber');
  }
  if (dom.agentBadge && on) dom.agentBadge.hidden = true;
  if (dom.promptInput) {
    dom.promptInput.placeholder = on
      ? (state.busy ? '可以直接发，会先放进等待区…' : '发条消息聊聊…')
      : (state.busy ? '运行中可继续发消息，将进入等待区…' : '输入消息，或输入 / 查看指令…');
  }
  if (dom.sessionTitle) renderHeader();
}

function companionLiveStatus() {
  if (state.companionLiveActivity) return state.companionLiveActivity;
  if (state.busy) return '正在处理…';
  const p = state.companionProfile || {};
  return p.mood || '在线';
}

function renderCompanionHeader() {
  const p = state.companionProfile || {};
  applyAgentTint(p.driverId || state.newDriver || 'agy');
  if (dom.sessionTitle) dom.sessionTitle.textContent = p.name || '林澈';
  if (dom.headerCompanionAvatar) {
    dom.headerCompanionAvatar.hidden = false;
    setCompanionAvatarEl(dom.headerCompanionAvatar, p.avatarText || '澈', p.avatarAccent || 'amber');
  }
  if (dom.agentBadge) dom.agentBadge.hidden = true;
  if (dom.modelSummary) dom.modelSummary.textContent = companionLiveStatus();
  setConn(state.wsState || 'offline');
}

function setCompanionLiveActivity(phrase) {
  if (!state.companionMode) return;
  const next = phrase || '';
  if (state.companionLiveActivity === next) return;
  state.companionLiveActivity = next;
  renderHeader();
}

// humanizeToolActivity turns backend tool payloads into the natural Chinese
// status line a friend would show ("正在翻资料…"), never raw tool names.
function humanizeToolActivity(payload) {
  const info = toolData(payload || {});
  const hay = [info.name, info.kind, info.command, info.path, info.title].join(' ').toLowerCase();
  if (/(web|search|fetch|http|url|browse|crawl|mcp)/.test(hay)) return '正在翻资料…';
  if (/(bash|exec|terminal|command|shell|run\b|cmd)/.test(hay)) return '正在帮你处理…';
  if (/(read|grep|find|glob|cat\b|ls\b|list)/.test(hay)) return '正在翻笔记…';
  if (/(write|edit|patch|apply|save|create)/.test(hay)) return '正在记点东西…';
  if (/(image|video|speech|audio|media|photo|draw|picture)/.test(hay)) return '正在捣鼓点素材…';
  return '正在帮你处理…';
}

// cleanCompanionText removes the hidden <companion_meta> block and SILENT
// marker. The trailing open-tag rule prevents raw tags flashing mid-stream.
function cleanCompanionText(raw) {
  let out = String(raw === undefined || raw === null ? '' : raw);
  out = out.replace(/<companion_meta>[\s\S]*?<\/companion_meta>/gi, '');
  out = out.replace(/<companion_meta[\s\S]*$/i, '');
  out = out.replace(/\[\[SILENT\]\]/g, '');
  return out;
}

function splitCompanionBubbles(raw) {
  return cleanCompanionText(raw)
    .split(/\n?\s*\|\|\|\s*\n?/)
    .map((seg) => seg.trim())
    .filter((seg) => seg.length > 0);
}

// renderCompanionAssistantBubbles renders one WeChat-style group beneath the
// assistant row: each `|||` segment becomes its own crisp bubble, with the
// mini avatar only on the first. It is idempotent so streaming ticks and
// replayed `text` events never duplicate bubbles.
function renderCompanionAssistantBubbles(root, raw, attachMedia) {
  if (!root) return;
  const value = String(raw === undefined || raw === null ? '' : raw);
  root.dataset.companionRaw = value;
  const cleaned = cleanCompanionText(value);
  const rawEl = root.querySelector('.md');
  if (rawEl) rawEl.dataset.raw = cleaned;
  Array.from(root.children).forEach((child) => {
    if (child.classList.contains('md')) child.remove();
  });
  let group = null;
  Array.from(root.children).forEach((child) => {
    if (child.classList.contains('companion-group')) group = child;
  });
  if (!group) {
    group = mk('div', 'companion-group');
    root.insertBefore(group, root.firstChild);
  }
  group.innerHTML = '';
  const p = state.companionProfile || {};
  const avatar = p.avatarText || '澈';
  const accent = p.avatarAccent || 'amber';
  const bubbles = splitCompanionBubbles(value);
  bubbles.forEach((seg, idx) => {
    const row = mk('div', 'companion-row');
    if (idx === 0) {
      const av = mk('span', 'companion-avatar mini');
      av.dataset.accent = accent;
      av.textContent = avatar;
      row.appendChild(av);
    } else {
      row.appendChild(mk('span', 'companion-avatar-spacer'));
    }
    const bubble = mk('div', 'companion-bubble');
    bubble.innerHTML = renderMarkdown(seg);
    decorateRendered(bubble);
    row.appendChild(bubble);
    group.appendChild(row);
  });
  if (bubbles.length && attachMedia !== false) attachInlineGallery(root, cleaned);
  scrollBottom();
}

function removeCompanionWelcome() {
  if (!dom.messages) return;
  dom.messages.querySelectorAll('.companion-welcome').forEach((el) => el.remove());
}

function renderCompanionWelcome() {
  if (!dom.messages) return;
  removeCompanionWelcome();
  const p = state.companionProfile || {};
  const card = mk('div', 'companion-welcome');
  const av = mk('span', 'companion-avatar lg');
  av.dataset.accent = p.avatarAccent || 'amber';
  av.textContent = p.avatarText || '澈';
  card.appendChild(av);
  card.appendChild(mk('h2', 'companion-welcome-name', p.name || '林澈'));
  card.appendChild(mk('div', 'companion-welcome-mood', p.mood || '正在自己琢磨点东西'));
  card.appendChild(mk('p', 'companion-welcome-greet', '嗨，我在这儿呢。有事直接甩给我，没事也可以随便扯两句。'));
  const starters = mk('div', 'companion-starters');
  ['最近有什么好玩的新鲜事？', '帮我顺手看看服务器状态', '记住我的一些习惯'].forEach((text) => {
    const pill = mk('button', 'companion-starter', text);
    pill.type = 'button';
    pill.addEventListener('click', () => {
      if (!dom.promptInput) return;
      dom.promptInput.value = text;
      resizeInput();
      updateSendEnabled();
      removeCompanionWelcome();
      sendPrompt();
    });
    starters.appendChild(pill);
  });
  card.appendChild(starters);
  dom.messages.appendChild(card);
  scrollBottom(true);
}

async function openCompanion() {
  if (window.__grockStudio) window.__grockStudio.close();
  if (isMobileNav()) enterMobileDetail();
  closeDrawer();
  try { await loadCompanion(); } catch (e) { /* keep going with defaults */ }
  state.companionMode = true;
  applyCompanionModeUI();
  await openSession(COMPANION_SESSION_ID);
  markCompanionRead();
}

function markCompanionRead() {
  const p = state.companionProfile;
  if (!p || Number(p.unreadCount || 0) === 0) return;
  p.unreadCount = 0;
  updateCompanionChrome();
  api('/api/companion/read', { method: 'POST', body: {} }).catch(() => {});
}

function onCompanionUpdated(frame) {
  const raw = frame && frame.payload ? frame.payload : null;
  const p = raw && (raw.profile || raw);
  if (!p || (!p.name && !p.avatarText && p.mood === undefined)) return;
  state.companionProfile = p;
  updateCompanionChrome();
  if (state.companionMode) applyCompanionModeUI();
}

/* ---- companion profile & brain sheet ----------------------------- */

async function openCompanionSheet() {
  if (!state.companionProfile) {
    try { await loadCompanion(); } catch (e) { /* ignore */ }
  }
  if (!state.companionTab) state.companionTab = 'profile';
  updateCompanionChrome();
  if (dom.companionSheet && !dom.companionSheet.hidden) {
    renderCompanionSheet().catch(() => {});
    return;
  }
  if (dom.companionSheet) {
    dom.companionSheet.hidden = false;
    pushOverlayHistory('companionSheet');
  }
  renderCompanionSheet().catch(() => {});
}

function closeCompanionSheet(opts) {
  if (!dom.companionSheet || dom.companionSheet.hidden) return;
  dom.companionSheet.hidden = true;
  popOverlayHistoryIfMatching('companionSheet', opts);
}

function setCompanionTab(tab) {
  state.companionTab = tab === 'brain' ? 'brain' : 'profile';
  renderCompanionSheet().catch(() => {});
}

async function renderCompanionSheet() {
  if (!dom.companionSheetBody) return;
  const active = state.companionTab === 'brain' ? 'brain' : 'profile';
  if (dom.companionTabProfile) {
    dom.companionTabProfile.classList.toggle('active', active === 'profile');
    dom.companionTabProfile.setAttribute('aria-selected', active === 'profile' ? 'true' : 'false');
  }
  if (dom.companionTabBrain) {
    dom.companionTabBrain.classList.toggle('active', active === 'brain');
    dom.companionTabBrain.setAttribute('aria-selected', active === 'brain' ? 'true' : 'false');
  }
  updateCompanionChrome();
  dom.companionSheetBody.innerHTML = '';
  if (active === 'brain') await renderCompanionBrainTab();
  else renderCompanionProfileTab();
}

async function ensureCompanionMemory() {
  if (state.companionMemoryFiles && state.companionMemoryFiles.length) return;
  const data = await api('/api/companion/memory');
  const list = Array.isArray(data && data.files) ? data.files : [];
  state.companionMemoryFiles = list;
  if (list.length && !list.some((f) => f.key === state.companionActiveMindKey)) {
    state.companionActiveMindKey = list[0].key;
  }
}

async function renderCompanionBrainTab() {
  const body = dom.companionSheetBody;
  if (!body) return;
  body.innerHTML = '<div class="companion-loading">正在读取 TA 的大脑…</div>';
  try {
    await ensureCompanionMemory();
  } catch (e) {
    body.innerHTML = '';
    body.appendChild(mk('div', 'companion-loading', '读取记忆失败：' + e.message));
    return;
  }
  body.innerHTML = '';
  const pills = mk('div', 'companion-mind-pills');
  const byKey = {};
  state.companionMemoryFiles.forEach((f) => { byKey[f.key] = f; });
  if (!state.companionMemoryFiles.some((f) => f.key === state.companionActiveMindKey) && state.companionMemoryFiles.length) {
    state.companionActiveMindKey = state.companionMemoryFiles[0].key;
  }
  state.companionMemoryFiles.forEach((f) => {
    const pill = mk('button', 'companion-mind-pill' + (f.key === state.companionActiveMindKey ? ' active' : ''),
      COMPANION_MIND_LABELS[f.key] || f.title || f.key);
    pill.type = 'button';
    pill.dataset.mindKey = f.key;
    pill.addEventListener('click', () => {
      state.companionActiveMindKey = f.key;
      renderCompanionBrainTab().catch(() => {});
    });
    pills.appendChild(pill);
  });
  body.appendChild(pills);
  const activeFile = byKey[state.companionActiveMindKey] || state.companionMemoryFiles[0] || null;
  const editor = mk('textarea', 'companion-mind-editor');
  editor.spellcheck = false;
  editor.value = activeFile ? (activeFile.content || '') : '';
  editor.setAttribute('aria-label', '编辑记忆文件');
  body.appendChild(editor);
  const save = mk('button', 'btn primary wide companion-mind-save', '保存这份记忆');
  save.type = 'button';
  if (!activeFile) save.disabled = true;
  save.addEventListener('click', async () => {
    if (!activeFile) return;
    save.disabled = true;
    try {
      const res = await api('/api/companion/memory/' + encodeURIComponent(activeFile.key), {
        method: 'PUT',
        body: { content: editor.value }
      });
      if (res && res.file) {
        const idx = state.companionMemoryFiles.findIndex((f) => f.key === activeFile.key);
        if (idx >= 0) state.companionMemoryFiles[idx] = res.file;
      }
      toast('已保存');
    } catch (e) {
      toast('保存失败：' + e.message, 'error');
    } finally {
      save.disabled = false;
    }
  });
  body.appendChild(save);
}

function renderCompanionProfileTab() {
  const body = dom.companionSheetBody;
  if (!body) return;
  const p = state.companionProfile || {};
  const accent = p.avatarAccent || 'amber';
  const preset = p.preset || 'friend';
  const swatches = COMPANION_ACCENTS.map((a) =>
    `<button class="companion-swatch${a === accent ? ' active' : ''}" data-accent="${a}" type="button" aria-label="${a}"></button>`
  ).join('');
  const presets = COMPANION_PRESETS.map((pre) =>
    `<button class="companion-preset${pre.id === preset ? ' active' : ''}" data-preset="${pre.id}" type="button"><strong>${pre.title}</strong><span>${pre.desc}</span></button>`
  ).join('');
  const entries = (state.companionPulseLog || []).slice(0, 8).map((e) => {
    const when = e.timestamp ? formatWhen(e.timestamp) : '';
    const head = [when, e.trigger, e.outcome].filter(Boolean).join(' · ');
    const text = e.preview || e.reason || '';
    return `<div class="companion-pulse-entry"><div class="companion-pulse-entry-head">${escapeHtml(head)}</div>${text ? `<div class="companion-pulse-entry-body">${escapeHtml(text)}</div>` : ''}</div>`;
  }).join('');
  body.innerHTML = `
    <div class="companion-field">
      <label class="companion-label" for="companionNameInput">名字</label>
      <input class="text-input" id="companionNameInput" maxlength="24" value="${escapeHtml(p.name || '林澈')}" />
    </div>
    <div class="companion-field">
      <label class="companion-label" for="companionAvatarInput">头像字（单字）</label>
      <input class="text-input" id="companionAvatarInput" maxlength="1" value="${escapeHtml(p.avatarText || '澈')}" />
    </div>
    <div class="companion-field">
      <span class="companion-label">头像颜色</span>
      <div class="companion-swatches">${swatches}</div>
    </div>
    <div class="companion-field">
      <span class="companion-label">性格预设</span>
      <div class="companion-presets">${presets}</div>
      <label class="companion-check"><input type="checkbox" id="companionApplyPreset" /> 应用预设性格到 SOUL.md</label>
    </div>
    <label class="companion-toggle-row">
      <span class="companion-toggle-text">
        <strong>自主主动发消息</strong>
        <small>开启后由 TA 自己决定何时自学、何时找你聊天，不按固定规律打卡</small>
      </span>
      <input type="checkbox" id="companionProactiveToggle" ${p.proactiveEnabled ? 'checked' : ''} />
    </label>
    <label class="companion-toggle-row">
      <span class="companion-toggle-text">
        <strong>透视后台执行过程</strong>
        <small>开启后能看到 TA 在后台的思考和工具调用</small>
      </span>
      <input type="checkbox" id="companionShowInternalsToggle" ${p.showInternals ? 'checked' : ''} />
    </label>
    <div class="companion-field">
      <label class="companion-label" for="companionMaxPulses">每日后台自转熔断上限</label>
      <input class="text-input" id="companionMaxPulses" type="number" min="1" max="48" value="${Number(p.maxDailyPulses) || 12}" />
      <small class="companion-hint">防异常循环烧 Token，超过上限当天自动休息。</small>
    </div>
    <button class="btn primary wide" id="companionSaveProfileBtn" type="button">保存资料</button>
    <div class="companion-pulse-card">
      <div class="companion-pulse-head">
        <span class="companion-pulse-mood">${escapeHtml(p.mood || '正在自己琢磨点东西')}</span>
        <span class="companion-pulse-count">未回应的主动消息 ${Number(p.unansweredProactiveCount) || 0}</span>
      </div>
      <button class="btn ghost wide" id="companionPulseBtn" type="button">现在唤醒 TA 逛一圈</button>
      <button class="btn ghost wide" id="companionResetContextBtn" type="button">刷新对话上下文（保留记忆）</button>
      <details class="companion-pulse-details">
        <summary>最近的自主轨迹</summary>
        <div class="companion-pulse-log">${entries || '<div class="companion-pulse-empty">还没有自主轨迹，TA 可能正在安静地发呆。</div>'}</div>
      </details>
    </div>
  `;

  let pendingPreset = '';
  body.querySelectorAll('.companion-swatch').forEach((btn) => {
    btn.addEventListener('click', () => {
      const next = btn.dataset.accent;
      if (!next) return;
      state.companionProfile = state.companionProfile || {};
      state.companionProfile.avatarAccent = next;
      body.querySelectorAll('.companion-swatch').forEach((b) => b.classList.toggle('active', b.dataset.accent === next));
      updateCompanionChrome();
      applyCompanionModeUI();
    });
  });
  body.querySelectorAll('.companion-preset').forEach((card) => {
    card.addEventListener('click', () => {
      pendingPreset = card.dataset.preset || '';
      body.querySelectorAll('.companion-preset').forEach((c) => c.classList.toggle('active', c === card));
    });
  });
  const internalsToggle = body.querySelector('#companionShowInternalsToggle');
  if (internalsToggle) {
    internalsToggle.addEventListener('change', () => {
      state.companionProfile = state.companionProfile || {};
      state.companionProfile.showInternals = internalsToggle.checked;
      applyCompanionModeUI();
    });
  }
  const saveBtn = body.querySelector('#companionSaveProfileBtn');
  if (saveBtn) {
    saveBtn.addEventListener('click', async () => {
      const name = (body.querySelector('#companionNameInput').value || '').trim();
      const avatarText = (body.querySelector('#companionAvatarInput').value || '').trim();
      const maxDailyPulses = Number(body.querySelector('#companionMaxPulses').value) || 12;
      const proactiveEnabled = body.querySelector('#companionProactiveToggle').checked;
      const showInternals = body.querySelector('#companionShowInternalsToggle').checked;
      const applyPreset = body.querySelector('#companionApplyPreset').checked && !!pendingPreset;
      const payload = {
        name: name || '林澈',
        avatarText: avatarText || '澈',
        avatarAccent: (state.companionProfile && state.companionProfile.avatarAccent) || 'amber',
        proactiveEnabled,
        showInternals,
        maxDailyPulses
      };
      if (pendingPreset) payload.preset = pendingPreset;
      if (applyPreset) payload.applyPreset = true;
      saveBtn.disabled = true;
      try {
        const res = await api('/api/companion/profile', { method: 'PUT', body: payload });
        if (res && res.profile) state.companionProfile = res.profile;
        updateCompanionChrome();
        applyCompanionModeUI();
        renderCompanionProfileTab();
        toast('已保存');
      } catch (e) {
        toast('保存失败：' + e.message, 'error');
      } finally {
        saveBtn.disabled = false;
      }
    });
  }
  const pulseBtn = body.querySelector('#companionPulseBtn');
  if (pulseBtn) {
    pulseBtn.addEventListener('click', async () => {
      pulseBtn.disabled = true;
      pulseBtn.textContent = '正在唤醒…';
      try {
        await api('/api/companion/pulse', { method: 'POST', body: {} });
        toast('已经唤醒 TA，稍等它逛一圈');
        setTimeout(() => {
          loadCompanion().then(() => {
            if (state.companionTab === 'profile' && dom.companionSheet && !dom.companionSheet.hidden) renderCompanionProfileTab();
          }).catch(() => {});
        }, 2600);
      } catch (e) {
        toast('唤醒失败：' + e.message, 'error');
        pulseBtn.disabled = false;
        pulseBtn.textContent = '现在唤醒 TA 逛一圈';
      }
    });
  }
  const resetContextBtn = body.querySelector('#companionResetContextBtn');
  if (resetContextBtn) {
    resetContextBtn.addEventListener('click', async () => {
      resetContextBtn.disabled = true;
      try {
        await api('/api/companion/reset-context', { method: 'POST', body: {} });
        toast('已刷新上下文，下次聊天按最新性格开聊');
      } catch (e) {
        toast('刷新失败：' + e.message, 'error');
      } finally {
        resetContextBtn.disabled = false;
      }
    });
  }
}

/* ------------------------------------------------------------------ */
/* sheets                                                              */
/* ------------------------------------------------------------------ */

function openSheet(title, kind) {
  state.sheetKind = kind || '';
  dom.sheetTitle.textContent = title || '';
  dom.sheetBody.innerHTML = '';
  const wasHidden = dom.sheet.hidden;
  dom.sheet.hidden = false;
  if (wasHidden) pushOverlayHistory('sheet');
}

function closeSheet(opts) {
  state.sheetKind = '';
  dom.sheet.hidden = true;
  dom.sheetBody.innerHTML = '';
  popOverlayHistoryIfMatching('sheet', opts);
}

function sheetEmpty(text) {
  dom.sheetBody.appendChild(mk('div', 'sheet-note', text));
}

function sheetSection(text) {
  dom.sheetBody.appendChild(mk('div', 'sheet-section-title', text));
}

function descTags(desc) {
  if (!desc || String(desc).indexOf('·') < 0) return null;
  const parts = String(desc).split('·').map((part) => part.trim()).filter(Boolean);
  return parts.length > 1 ? parts : null;
}

function optionRow(title, desc, selected, onPick, opts) {
  const btn = mk('button', 'sheet-option' + (selected ? ' selected' : ''));
  btn.type = 'button';
  const main = mk('span', 'opt-main');
  main.appendChild(mk('span', 'opt-title', title));
  const tags = opts && opts.tags ? descTags(desc) : null;
  if (tags) {
    const tagWrap = mk('span', 'opt-tags');
    for (const tag of tags) tagWrap.appendChild(mk('span', 'opt-tag', tag));
    main.appendChild(tagWrap);
  } else if (desc) {
    main.appendChild(mk('span', 'opt-desc', desc));
  }
  btn.appendChild(main);
  btn.appendChild(svg(ICONS.check, 'opt-check'));
  btn.addEventListener('click', onPick);
  dom.sheetBody.appendChild(btn);
  return btn;
}

function sheetOptionsFor(group, kind) {
  if (!group || !group.choices || !group.choices.length) {
    sheetEmpty('当前 Agent 没有提供可选项。');
    return;
  }
  const selectedValue = String(group.current || '').toLowerCase();
  const render = (filter) => {
    const old = dom.sheetBody.querySelectorAll('.sheet-option');
    old.forEach((n) => n.remove());
    let shown = 0;
    for (const c of group.choices) {
      if (filter && !(String(c.name) + ' ' + String(c.value) + ' ' + String(c.desc || '')).toLowerCase().includes(filter)) continue;
      shown++;
      const value = String(c.value);
      const selected = value.toLowerCase() === selectedValue;
      let title = c.name || value;
      let desc = c.desc || '';
      if (kind === 'thought_level') {
        const meta = THOUGHT.find((t) => t.value === value.toLowerCase());
        if (meta) { title = meta.name; desc = meta.desc; }
      } else if (kind === 'mode') {
        const meta = MODE_META[value.toLowerCase()];
        if (meta) { title = c.name || value; desc = meta.desc; }
      }
      optionRow(title, desc, selected, () => chooseConfig(kind, group.id, value), { tags: kind === 'model' });
    }
    if (!shown) sheetEmpty('没有匹配项');
  };
  if (group.choices.length > 7 || kind === 'model') {
    const input = mk('input', 'sheet-search');
    input.type = 'text';
    input.placeholder = kind === 'model' ? '搜索模型…' : '搜索选项…';
    input.addEventListener('input', () => render(input.value.trim().toLowerCase()));
    dom.sheetBody.appendChild(input);
  }
  render('');
}

function addProbeOption(driverId, kind) {
  const btn = mk('button', 'sheet-option probe-row');
  btn.type = 'button';
  btn.appendChild(svg('<path d="M4 12a8 8 0 0 1 8-8"/><path d="M8 12a4 4 0 0 1 4-4"/><circle cx="12" cy="12" r="1.2" fill="currentColor" stroke="none"/>', 'opt-mark'));
  const main = mk('span', 'opt-main');
  main.appendChild(mk('span', 'opt-title', '探测可用模型'));
  const desc = mk('span', 'opt-desc', '向 ' + agentLabel(driverId) + ' 请求一次配置信息');
  main.appendChild(desc);
  btn.appendChild(main);
  btn.appendChild(svg(ICONS.chevronRight, 'opt-check'));
  btn.addEventListener('click', async () => {
    if (btn.dataset.busy) return;
    btn.dataset.busy = '1';
    btn.disabled = true;
    desc.textContent = '正在探测，请稍候…';
    const cfg = await ensureDriverConfig(driverId, { probe: true });
    const groups = cfg ? groupsFromOptions(cfg.configOptions, cfg.models, cfg.modes, state.newPrefs) : [];
    if (!groups.length) {
      btn.disabled = false;
      delete btn.dataset.busy;
      desc.textContent = '未探测到可用模型，可稍后重试';
      toast('未探测到可用模型', 'error');
      return;
    }
    toast('已获取 ' + agentLabel(driverId) + ' 可用配置');
    renderHeader();
    renderChips();
    if (state.sheetKind === kind) openChipSheet(kind);
  });
  dom.sheetBody.appendChild(btn);
}

function addRefreshModelsOption(driverId, providerId) {
  const btn = mk('button', 'sheet-option probe-row');
  btn.type = 'button';
  btn.appendChild(svg('<path d="M4 12a8 8 0 0 1 8-8"/><path d="M8 12a4 4 0 0 1 4-4"/><circle cx="12" cy="12" r="1.2" fill="currentColor" stroke="none"/>', 'opt-mark'));
  const main = mk('span', 'opt-main');
  main.appendChild(mk('span', 'opt-title', '刷新最新模型'));
  const desc = mk('span', 'opt-desc', providerId ? ('从 ' + providerId + ' 拉取最新 /v1/models') : ('重新拉取 ' + agentLabel(driverId) + ' 模型列表'));
  main.appendChild(desc);
  btn.appendChild(main);
  btn.appendChild(svg(ICONS.chevronRight, 'opt-check'));
  btn.addEventListener('click', async () => {
    if (btn.dataset.busy) return;
    btn.dataset.busy = '1';
    btn.disabled = true;
    desc.textContent = '正在拉取最新模型…';
    const cfg = await ensureDriverConfig(driverId, { refresh: true, force: true, provider: providerId || '' });
    if (!cfg || !cfg.configOptions) {
      btn.disabled = false;
      delete btn.dataset.busy;
      desc.textContent = '刷新失败，可稍后重试';
      return;
    }
    if (state.session && String(state.session.driverId || '').toLowerCase() === String(driverId || '').toLowerCase()) {
      const merged = mergeRefreshedConfigOptions(state.session.configOptions, cfg.configOptions);
      state.session.configOptions = merged;
      const live = state.sessions.find((s) => s.id === state.sessionId);
      if (live) live.configOptions = merged;
    }
    toast('已刷新 ' + (providerId || agentLabel(driverId)) + ' 模型列表');
    renderHeader();
    renderChips();
    if (state.sheetKind === 'model') openChipSheet('model');
  });
  dom.sheetBody.appendChild(btn);
}

function addRefreshProvidersOption(driverId) {
  const btn = mk('button', 'sheet-option probe-row');
  btn.type = 'button';
  btn.appendChild(svg('<path d="M4 12a8 8 0 0 1 8-8"/><path d="M8 12a4 4 0 0 1 4-4"/><circle cx="12" cy="12" r="1.2" fill="currentColor" stroke="none"/>', 'opt-mark'));
  const main = mk('span', 'opt-main');
  main.appendChild(mk('span', 'opt-title', '刷新 Provider 列表'));
  const desc = mk('span', 'opt-desc', '重新读取本机部署模型与 config.toml 的 Provider');
  main.appendChild(desc);
  btn.appendChild(main);
  btn.appendChild(svg(ICONS.chevronRight, 'opt-check'));
  btn.addEventListener('click', async () => {
    if (btn.dataset.busy) return;
    btn.dataset.busy = '1';
    btn.disabled = true;
    desc.textContent = '正在刷新…';
    const cfg = await ensureDriverConfig(driverId, { force: true, silent: true });
    if (!cfg || !cfg.configOptions) {
      btn.disabled = false;
      delete btn.dataset.busy;
      desc.textContent = '刷新失败，可稍后重试';
      return;
    }
    if (state.session && String(state.session.driverId || '').toLowerCase() === String(driverId || '').toLowerCase()) {
      const merged = mergeRefreshedConfigOptions(state.session.configOptions, cfg.configOptions);
      state.session.configOptions = merged;
      const live = state.sessions.find((s) => s.id === state.sessionId);
      if (live) live.configOptions = merged;
    }
    toast('已刷新 Provider 列表');
    renderHeader();
    renderChips();
    if (state.sheetKind === 'provider') openChipSheet('provider');
  });
  dom.sheetBody.appendChild(btn);
}

function openChipSheet(kind) {
  const groups = configGroups();
  const group = groupFor(kind, groups);
  const titles = { provider: '选择 Provider', model: '选择模型', thought_level: '思考强度', mode: '执行模式' };
  openSheet(titles[kind] || '配置', kind);
  const driverId = String(state.session ? state.session.driverId : state.newDriver || '').toLowerCase();
  if (!group || !group.choices || !group.choices.length) {
    if (kind === 'model') {
      sheetEmpty('尚无可用模型列表。探测后会直接显示该 Agent 的真实模型。');
      addProbeOption(driverId, kind);
      return;
    }
    sheetEmpty('当前 Agent 没有提供这项配置。');
    return;
  }
  sheetOptionsFor(group, kind);
  if (kind === 'provider' && driverId === 'codex') {
    addRefreshProvidersOption(driverId);
  }
  if (kind === 'model' && (driverId === 'codex' || driverId === 'chat')) {
    const pg = groupFor('provider', groups);
    addRefreshModelsOption(driverId, driverId === 'codex' && pg ? pg.current : '');
  }
}

function openAllConfig() {
  const groups = configGroups();
  openSheet('对话配置', 'all');
  const labels = { provider: 'Provider', model: '模型', thought_level: '思考强度' };
  const visible = groups.filter((g) => {
    const id = String((g && g.id) || '').toLowerCase();
    const cat = String((g && g.category) || '').toLowerCase();
    return id !== 'mode' && cat !== 'mode';
  });
  for (const kind of ['provider', 'model', 'thought_level']) {
    const group = groupFor(kind, visible);
    if (!group) continue;
    sheetSection(labels[kind]);
    const current = choiceFor(group);
    const btn = mk('button', 'sheet-option');
    btn.type = 'button';
    const main = mk('span', 'opt-main');
    main.appendChild(mk('span', 'opt-title', current ? current.name : (group.current || '默认')));
    if (kind === 'provider' && current && current.desc) {
      main.appendChild(mk('span', 'opt-desc', current.desc));
    } else if (kind === 'mode') {
      const meta = MODE_META[String(group.current || '').toLowerCase()];
      if (meta) main.appendChild(mk('span', 'opt-desc', meta.desc));
    } else if (kind === 'thought_level') {
      const meta = THOUGHT.find((t) => t.value === String(group.current || '').toLowerCase());
      if (meta) main.appendChild(mk('span', 'opt-desc', meta.desc));
    }
    btn.appendChild(main);
    const chevron = svg(ICONS.chevronRight, 'opt-check');
    chevron.style.opacity = '1';
    btn.appendChild(chevron);
    btn.addEventListener('click', () => { closeSheet(); setTimeout(() => openChipSheet(kind), 40); });
    dom.sheetBody.appendChild(btn);
  }
}

async function chooseConfig(kind, configId, value) {
  buzz(22);
  closeSheet();
  if (!state.sessionId) {
    state.newPrefs[kind] = value;
    if (kind === 'provider') {
      state.newPrefs.model = '';
      renderChips();
      renderHeader();
      toast('已切换预设 Provider，正在加载模型…');
      await ensureDriverConfig(state.newDriver, { force: true, provider: value, silent: true });
      renderChips();
      renderHeader();
      return;
    }
    renderChips();
    renderHeader();
    toast('已预设，创建会话后生效');
    return;
  }
  try {
    const res = await api('/api/sessions/' + encodeURIComponent(state.sessionId) + '/config', {
      method: 'POST',
      body: { configId: configId || kind, value: value }
    });
    if (state.session && res && res.configOptions) {
      state.session.configOptions = res.configOptions;
      const live = state.sessions.find((s) => s.id === state.sessionId);
      if (live) live.configOptions = res.configOptions;
      const driverKey = String(state.session.driverId || '').toLowerCase();
      if (driverKey) {
        const prevCfg = state.driverConfigs[driverKey] || {};
        state.driverConfigs[driverKey] = {
          driverId: driverKey,
          configOptions: res.configOptions,
          models: prevCfg.models,
          modes: prevCfg.modes,
          source: prevCfg.source || 'cache',
          at: Date.now()
        };
      }
    }
    renderChips();
    renderHeader();
    toast('已切换' + (kind === 'provider' ? ' Provider' : kind === 'model' ? '模型' : kind === 'mode' ? '模式' : '思考强度'));
  } catch (e) {
    toast('切换失败：' + e.message, 'error');
  }
}

/* more menu */
function openMoreMenu() {
  openSheet('更多操作', 'more');
  const addRow = (icon, label, onClick, opts = {}) => {
    const tag = opts.href ? 'a' : 'button';
    const row = mk(tag, 'menu-row' + (opts.danger ? ' danger' : ''));
    if (tag === 'button') row.type = 'button';
    else row.href = opts.href;
    row.appendChild(svg(icon));
    row.appendChild(mk('span', null, label));
    if (onClick) row.addEventListener('click', onClick);
    dom.sheetBody.appendChild(row);
  };
  addRow('<path d="M4 20h4L20 8l-4-4L4 16z"/>', '重命名当前会话', () => { closeSheet(); openRename(); }, {});
  addRow('<path d="M12 3v10m0 0 4-4m-4 4-4-4M4 17v3h16v-3"/>', '导入服务器会话', () => { closeSheet(); openImportSessions(); });
  addRow('<path d="M3 7.5h6L11 10h10v9.5H3z"/>', '浏览工作区文件', () => { closeSheet(); openFilesSheet(); });
  addRow('<path d="M6 3v12a3 3 0 0 0 3 3h9M6 3l4 4M6 3 2 7M12 9l3 3-3 3"/>', '查看 Git 改动', () => { closeSheet(); openFilesSheet('', 'git'); });
  addRow('<path d="M4 20V10M9 20V4M14 20v-7M19 20V7"/>', '用量与余量', () => { closeSheet(); openUsageSheet(); });
  addRow('<path d="M18 8a6 6 0 1 0-12 0c0 7-3 8-3 8h18s-3-1-3-8M10.3 21a1.9 1.9 0 0 0 3.4 0"/>', '推送设置', () => { closeSheet(); openPushSettings(); });
  if (state.native) {
    addRow('<circle cx="12" cy="12" r="3"/><path d="M4 12h2m12 0h2M12 4v2m0 12v2"/>', '原生服务器设置', () => {
      closeSheet();
      try { window.GrockNative.openSettings(); } catch (e) { toast('无法打开原生设置', 'error'); }
    });
  }
  addRow('<path d="M12 3v12m0 0 4-4m-4 4-4-4M4 19h16"/>', '下载 Android APK', null, { href: '/download/grock.apk' + (state.token ? '?token=' + encodeURIComponent(state.token) : '') });
  if (state.sessionId) {
    addRow('<path d="M4 7h16M9 7V5h6v2M7 7l1 13h8l1-13M10 11v6M14 11v6"/>', '删除当前会话', () => {
      closeSheet();
      deleteSession(state.sessionId);
    }, { danger: true });
  }
}

/* ------------------------------------------------------------------ */
/* usage & quota                                                       */
/* ------------------------------------------------------------------ */

function clampNumber(value, min, max) {
  const n = Number(value);
  if (!Number.isFinite(n)) return min;
  return Math.max(min, Math.min(max, n));
}

function formatUsageTokens(value) {
  const n = Math.max(0, Number(value) || 0);
  if (n >= 1000000000) return (n / 1000000000).toFixed(1).replace(/\.0$/, '') + 'B';
  if (n >= 1000000) return (n / 1000000).toFixed(1).replace(/\.0$/, '') + 'M';
  if (n >= 1000) return (n / 1000).toFixed(1).replace(/\.0$/, '') + 'k';
  return String(Math.round(n));
}

function formatCacheRate(value) {
  const pct = Math.max(0, (Number(value) || 0) * 100);
  if (pct <= 0) return '0%';
  if (pct >= 100) return '100%';
  if (pct >= 10) return (Math.round(pct * 10) / 10).toFixed(1).replace(/\.0$/, '') + '%';
  return pct.toFixed(1) + '%';
}

function formatQuotaAmount(value, unit) {
  const n = Number(value) || 0;
  const text = Number.isInteger(n) ? String(n) : n.toFixed(1).replace(/\.0$/, '');
  if (!unit) return text;
  return text + ' ' + unit;
}

function formatResetCountdown(iso) {
  const target = Date.parse(iso || '');
  if (!Number.isFinite(target)) return '';
  const diff = target - Date.now();
  if (diff <= 0) return '即将重置';
  const mins = Math.max(1, Math.round(diff / 60000));
  if (mins < 60) return mins + ' 分钟后重置';
  const hours = Math.floor(mins / 60);
  const remM = mins % 60;
  if (hours < 24) return hours + ' 小时' + (remM ? ' ' + remM + ' 分钟' : '') + '后重置';
  const days = Math.floor(hours / 24);
  const remH = hours % 24;
  return days + ' 天' + (remH ? ' ' + remH + ' 小时' : '') + '后重置';
}

function quotaBucketLabel(bucket) {
  const label = String(bucket.label || '');
  const win = String(bucket.window || '').toLowerCase();
  if (label === 'Weekly Limit Remaining') return '周额度';
  if (label === 'Five Hour Limit Remaining') return '5 小时额度';
  if (win === 'monthly') return label || '月度配额';
  if (win === '5h') return label || '5 小时限额';
  if (win === 'weekly') return label || '每周限额';
  if (label) return label;
  return String(bucket.id || '额度');
}

// quotaDetailText suppresses redundant English AGY descriptions once a clean
// Chinese reset countdown is already shown, and otherwise returns the detail.
function quotaDetailText(bucket, reset) {
  const detail = String(bucket.detail || '').trim();
  if (!detail) return '';
  if (reset && detail.startsWith('You have used ')) return '';
  return detail;
}

function quotaBucketRow(bucket) {
  const row = mk('div', 'quota-row');
  const head = mk('div', 'quota-row-head');
  head.appendChild(mk('span', 'quota-label', quotaBucketLabel(bucket)));

  const hasFraction = bucket.remainingFraction !== undefined && bucket.remainingFraction !== null && Number.isFinite(Number(bucket.remainingFraction));
  const limit = bucket.limit !== undefined && bucket.limit !== null ? Number(bucket.limit) : null;
  const used = bucket.used !== undefined && bucket.used !== null ? Number(bucket.used) : null;
  const remaining = bucket.remaining !== undefined && bucket.remaining !== null ? Number(bucket.remaining) : null;

  // Credit pools (Qoder plan/add-on, AI credits) read better as absolute
  // amounts; percentage bars are reserved for AGY's fraction buckets.
  if (limit !== null && limit > 0) {
    const rem = remaining !== null ? remaining : Math.max(0, limit - (used || 0));
    head.appendChild(mk('span', 'quota-value', '剩余 ' + formatQuotaAmount(rem, '') + ' / ' + formatQuotaAmount(limit, '')));
    row.appendChild(head);
    const frac = clampNumber(rem / limit, 0, 1);
    const bar = mk('div', 'quota-bar');
    const fill = mk('div', 'quota-fill' + (frac < 0.15 ? ' danger' : frac < 0.35 ? ' warn' : ''));
    fill.style.width = Math.max(2, Math.round(frac * 100)) + '%';
    bar.appendChild(fill);
    row.appendChild(bar);
    if (bucket.detail) row.appendChild(mk('div', 'quota-detail', bucket.detail));
    return row;
  }

  if (hasFraction) {
    const frac = clampNumber(bucket.remainingFraction, 0, 1);
    head.appendChild(mk('span', 'quota-value', '剩余 ' + Math.round(frac * 100) + '%'));
    row.appendChild(head);
    const bar = mk('div', 'quota-bar');
    const fill = mk('div', 'quota-fill' + (frac < 0.15 ? ' danger' : frac < 0.35 ? ' warn' : ''));
    fill.style.width = Math.max(2, Math.round(frac * 100)) + '%';
    bar.appendChild(fill);
    row.appendChild(bar);
    const reset = formatResetCountdown(bucket.resetAt);
    const detail = quotaDetailText(bucket, reset);
    const meta = [];
    if (detail) meta.push(detail);
    if (reset) meta.push(reset);
    if (meta.length) row.appendChild(mk('div', 'quota-reset', meta.join(' · ')));
    return row;
  }

  // A zero-limit credit pool (for example Qoder's free plan) is intentionally
  // a quiet "not enabled" row rather than a misleading empty progress bar.
  if (limit !== null) {
    row.classList.add('quiet');
    head.appendChild(mk('span', 'quota-value quiet', formatQuotaAmount(used || 0, '') + ' / ' + formatQuotaAmount(limit, '') + ' · 未启用'));
    row.appendChild(head);
    if (bucket.detail) row.appendChild(mk('div', 'quota-detail', bucket.detail));
    return row;
  }

  if (remaining !== null) {
    head.appendChild(mk('span', 'quota-value', formatQuotaAmount(remaining, bucket.unit === 'credits' ? 'credits' : bucket.unit || '')));
    row.appendChild(head);
    if (bucket.detail) row.appendChild(mk('div', 'quota-detail', bucket.detail));
    return row;
  }

  row.classList.add('quiet');
  head.appendChild(mk('span', 'quota-value quiet', '—'));
  row.appendChild(head);
  if (bucket.detail) row.appendChild(mk('div', 'quota-detail', bucket.detail));
  return row;
}

function quotaLinkedChips(linkedDrivers) {
  const wrap = mk('span', 'quota-linked');
  for (const id of linkedDrivers) {
    const key = String(id || '').toLowerCase();
    if (!key) continue;
    wrap.appendChild(mk('span', 'agent-badge ' + key, agentLabel(key)));
  }
  return wrap;
}

function quotaExtraRow(bucket) {
  const row = mk('div', 'quota-extra-row');
  const head = mk('div', 'quota-extra-head');
  head.appendChild(mk('span', 'quota-extra-label', quotaBucketLabel(bucket)));

  const limit = bucket.limit !== undefined && bucket.limit !== null ? Number(bucket.limit) : null;
  const remaining = bucket.remaining !== undefined && bucket.remaining !== null ? Number(bucket.remaining) : null;
  const unit = bucket.unit || '';
  let text;
  if (remaining !== null && limit !== null) {
    text = '剩余 ' + formatQuotaAmount(remaining, '') + ' / ' + formatQuotaAmount(limit, '');
    if (unit) text += ' ' + unit;
  } else if (remaining !== null) {
    text = '剩余 ' + formatQuotaAmount(remaining, unit);
  } else {
    text = '—';
  }
  head.appendChild(mk('span', 'quota-extra-value', text));
  row.appendChild(head);

  if (limit !== null && limit > 0 && remaining !== null) {
    const frac = clampNumber(remaining / limit, 0, 1);
    const bar = mk('div', 'quota-extra-bar');
    const fill = mk('div', 'quota-extra-fill' + (frac < 0.15 ? ' danger' : frac < 0.35 ? ' warn' : ''));
    fill.style.width = Math.max(2, Math.round(frac * 100)) + '%';
    bar.appendChild(fill);
    row.appendChild(bar);
  }
  return row;
}

function quotaExtraDetails(extraBuckets) {
  const details = mk('details', 'quota-extra');
  const summary = mk('summary', 'quota-extra-summary');
  summary.appendChild(mk('span', 'quota-extra-title', '附赠 MCP 工具权益'));
  summary.appendChild(mk('span', 'quota-extra-count', ' · ' + extraBuckets.length + ' 项'));
  details.appendChild(summary);
  const list = mk('div', 'quota-extra-list');
  for (const bucket of extraBuckets) list.appendChild(quotaExtraRow(bucket || {}));
  details.appendChild(list);
  return details;
}

function quotaCard(q) {
  const driverId = String(q.driverId || '').toLowerCase();
  const isProvider = String(q.kind || '') === 'provider';
  const card = mk('div', 'quota-card');
  card.dataset.driver = driverId || 'other';
  card.dataset.kind = isProvider ? 'provider' : 'driver';

  const head = mk('div', 'quota-head');
  if (isProvider) {
    head.appendChild(mk('span', 'quota-badge provider-badge', 'PROVIDER'));
    if (q.name) head.appendChild(mk('span', 'quota-plan provider-name', q.name));
    if (Array.isArray(q.linkedDrivers) && q.linkedDrivers.length) {
      head.appendChild(quotaLinkedChips(q.linkedDrivers));
    }
  } else {
    head.appendChild(mk('span', 'quota-badge', agentLabel(driverId)));
    if (q.plan) head.appendChild(mk('span', 'quota-plan', q.plan));
  }
  head.appendChild(mk('span', 'quota-at', q.fetchedAt ? timeAgo(q.fetchedAt) : (q.supported ? '待查询' : '')));
  card.appendChild(head);

  if (!q.supported) {
    card.appendChild(mk('div', 'quota-note', q.note || '该 Agent 暂不支持余量查询'));
    return card;
  }
  if (q.error) card.appendChild(mk('div', 'quota-note error-note', '余量查询失败：' + q.error));
  if (q.note) card.appendChild(mk('div', 'quota-note quiet', q.note));

  const buckets = Array.isArray(q.buckets) ? q.buckets : [];
  const extraBuckets = Array.isArray(q.extraBuckets) ? q.extraBuckets : [];
  if (!buckets.length && !extraBuckets.length) {
    if (!q.error && !q.note) card.appendChild(mk('div', 'quota-note quiet', '暂无余量数据'));
    return card;
  }
  const order = [];
  const groups = {};
  for (const bucket of buckets) {
    const group = String(bucket.group || '');
    if (!groups[group]) { groups[group] = []; order.push(group); }
    groups[group].push(bucket);
  }
  for (const group of order) {
    // The AI Credits row already names itself; don't repeat its group header.
    if (group && group !== 'AI Credits') card.appendChild(mk('div', 'quota-group-title', group));
    for (const bucket of groups[group]) card.appendChild(quotaBucketRow(bucket));
  }
  if (extraBuckets.length) card.appendChild(quotaExtraDetails(extraBuckets));
  return card;
}

function renderQuotaCards(list, quotas) {
  if (!list) return;
  list.innerHTML = '';
  if (!Array.isArray(quotas) || !quotas.length) {
    list.appendChild(mk('div', 'sheet-note', '暂无余量数据'));
    return;
  }
  for (const quota of quotas) list.appendChild(quotaCard(quota || {}));
}

function usageStatCard(label, value, sub) {
  const card = mk('div', 'usage-stat');
  card.appendChild(mk('span', 'usage-stat-label', label));
  card.appendChild(mk('span', 'usage-stat-value', value));
  if (sub) card.appendChild(mk('span', 'usage-stat-sub', sub));
  return card;
}

function renderUsageRange(body, data) {
  if (!body) return;
  body.innerHTML = '';
  const range = (data && data.ranges && (data.ranges[state.usageRange] || data.ranges.today)) || { totals: {}, byDriver: [], topSessions: [] };
  const totals = range.totals || {};

  const grid = mk('div', 'usage-grid');
  grid.appendChild(usageStatCard('总 Token', formatUsageTokens(totals.totalTokens), ''));
  grid.appendChild(usageStatCard('对话轮次', String(totals.turns || 0) + ' 轮', String(totals.sessions || 0) + ' 会话'));
  grid.appendChild(usageStatCard('输入 / 输出', formatUsageTokens(totals.inputTokens) + ' / ' + formatUsageTokens(totals.outputTokens), ''));
  grid.appendChild(usageStatCard('缓存命中', formatCacheRate(totals.cacheHitRate), ''));
  body.appendChild(grid);

  body.appendChild(mk('div', 'usage-subhead', '7 日趋势'));
  const chart = mk('div', 'usage-chart');
  const daily = data && Array.isArray(data.daily) ? data.daily : [];
  const maxDaily = daily.reduce((m, day) => Math.max(m, Number(day.totalTokens) || 0), 0);
  const bars = mk('div', 'usage-chart-bars');
  for (const day of daily) {
    const tokens = Number(day.totalTokens) || 0;
    const col = mk('div', 'usage-bar-col');
    if (maxDaily > 0 && tokens === maxDaily) {
      col.appendChild(mk('span', 'usage-bar-value', formatUsageTokens(tokens)));
    } else {
      col.appendChild(mk('span', 'usage-bar-value empty', ''));
    }
    const track = mk('div', 'usage-bar-track');
    const bar = mk('div', 'usage-bar' + (tokens > 0 ? ' active' : ''));
    const height = maxDaily > 0 ? Math.max(tokens > 0 ? 8 : 3, Math.round((tokens / maxDaily) * 100)) : 3;
    bar.style.height = height + '%';
    track.appendChild(bar);
    col.appendChild(track);
    const date = String(day.date || '');
    col.appendChild(mk('span', 'usage-bar-date', date.length >= 10 ? date.slice(5, 7) + '/' + date.slice(8, 10) : date));
    if (tokens > 0) col.title = date + ' · ' + formatUsageTokens(tokens) + ' · ' + (day.turns || 0) + ' 轮';
    bars.appendChild(col);
  }
  chart.appendChild(bars);
  body.appendChild(chart);

  body.appendChild(mk('div', 'usage-subhead', '按 Agent 分布'));
  const driverList = mk('div', 'usage-drivers');
  const byDriver = Array.isArray(range.byDriver) ? range.byDriver : [];
  if (!byDriver.length) driverList.appendChild(mk('div', 'sheet-note', '该时段暂无用量'));
  const maxDriver = byDriver.reduce((m, item) => Math.max(m, Number(item.totalTokens) || 0), 0);
  for (const item of byDriver) {
    const row = mk('div', 'usage-driver');
    row.dataset.driver = String(item.driverId || '').toLowerCase();
    row.appendChild(mk('span', 'usage-driver-badge', agentLabel(item.driverId)));
    const main = mk('div', 'usage-driver-main');
    const top = mk('div', 'usage-driver-top');
    top.appendChild(mk('span', 'usage-driver-name', item.name || agentLabel(item.driverId)));
    top.appendChild(mk('span', 'usage-driver-total', formatUsageTokens(item.totalTokens) + ' · ' + (item.turns || 0) + ' 轮'));
    main.appendChild(top);
    const bar = mk('div', 'usage-driver-bar');
    const fill = mk('div', 'usage-driver-fill');
    fill.style.width = Math.max(3, Math.round(((Number(item.totalTokens) || 0) / (maxDriver || 1)) * 100)) + '%';
    bar.appendChild(fill);
    main.appendChild(bar);
    if (item.sessions) main.appendChild(mk('div', 'usage-driver-meta', (item.sessions || 0) + ' 会话 · 缓存命中 ' + formatCacheRate(item.cacheHitRate)));
    row.appendChild(main);
    driverList.appendChild(row);
  }
  body.appendChild(driverList);

  body.appendChild(mk('div', 'usage-subhead', '高频会话'));
  const sessionList = mk('div', 'usage-sessions');
  const sessions = Array.isArray(range.topSessions) ? range.topSessions : [];
  if (!sessions.length) sessionList.appendChild(mk('div', 'sheet-note', '该时段暂无会话'));
  for (const item of sessions) {
    const row = mk('button', 'usage-session');
    row.type = 'button';
    const main = mk('div', 'usage-session-main');
    main.appendChild(mk('span', 'usage-session-title', item.title || item.sessionId || '未命名会话'));
    main.appendChild(mk('span', 'usage-session-meta', agentLabel(item.driverId) + ' · ' + (item.turns || 0) + ' 轮 · ' + formatUsageTokens(item.totalTokens)));
    row.appendChild(main);
    row.appendChild(svg('<path d="m9 6 6 6-6 6"/>', 'usage-session-chevron'));
    row.addEventListener('click', () => {
      if (!item.sessionId) return;
      buzz(22);
      closeSheet();
      openSession(item.sessionId);
    });
    sessionList.appendChild(row);
  }
  body.appendChild(sessionList);
}

function renderUsageSheet(wrap, data, token) {
  wrap.innerHTML = '';
  wrap.dataset.token = String(token);
  wrap._usageData = data;

  const quotaBlock = mk('section', 'usage-block');
  const quotaHead = mk('div', 'usage-section-head');
  quotaHead.appendChild(mk('span', 'usage-section-title', '实时余量'));
  const refreshBtn = mk('button', 'usage-refresh', '刷新');
  refreshBtn.id = 'usageRefreshBtn';
  refreshBtn.type = 'button';
  refreshBtn.setAttribute('aria-label', '刷新余量');
  refreshBtn.addEventListener('click', () => fetchUsageLive(wrap, token, true));
  quotaHead.appendChild(refreshBtn);
  quotaBlock.appendChild(quotaHead);
  const quotaList = mk('div', 'quota-list');
  renderQuotaCards(quotaList, data && data.quotas);
  quotaBlock.appendChild(quotaList);
  wrap.appendChild(quotaBlock);
  wrap._usageQuotaList = quotaList;

  const statsBlock = mk('section', 'usage-block');
  const statsHead = mk('div', 'usage-section-head');
  statsHead.appendChild(mk('span', 'usage-section-title', '用量统计'));
  statsBlock.appendChild(statsHead);
  const tabs = mk('div', 'usage-tabs');
  const rangeBody = mk('div', 'usage-range-body');
  const ranges = [['today', '今日'], ['7d', '近 7 天'], ['all', '全部']];
  for (const pair of ranges) {
    const key = pair[0];
    const btn = mk('button', 'usage-tab' + (state.usageRange === key ? ' active' : ''), pair[1]);
    btn.type = 'button';
    btn.dataset.range = key;
    btn.addEventListener('click', () => {
      state.usageRange = key;
      for (const other of tabs.querySelectorAll('.usage-tab')) {
        other.classList.toggle('active', other.dataset.range === key);
      }
      renderUsageRange(rangeBody, wrap._usageData || data);
    });
    tabs.appendChild(btn);
  }
  statsBlock.appendChild(tabs);
  statsBlock.appendChild(rangeBody);
  wrap.appendChild(statsBlock);
  renderUsageRange(rangeBody, data);
}

async function fetchUsageLive(wrap, token, manual) {
  if (!wrap || wrap._usageLoading) return;
  wrap._usageLoading = true;
  const btn = wrap.querySelector('#usageRefreshBtn');
  if (btn) {
    btn.disabled = true;
    btn.classList.add('loading');
    btn.textContent = '查询中…';
  }
  try {
    const data = await api('/api/usage?refresh=1');
    if (state.sheetKind !== 'usage' || token !== state.usageToken || !wrap.isConnected) return;
    wrap._usageData = data;
    if (wrap._usageQuotaList) renderQuotaCards(wrap._usageQuotaList, data && data.quotas);
    const rangeBody = wrap.querySelector('.usage-range-body');
    if (rangeBody) renderUsageRange(rangeBody, data);
    if (manual) toast('余量已刷新');
  } catch (e) {
    if (state.sheetKind === 'usage' && token === state.usageToken) {
      if (wrap._usageQuotaList) {
        wrap._usageQuotaList.appendChild(mk('div', 'quota-live-error', '余量刷新失败：' + (e && e.message ? e.message : '未知错误')));
      }
      if (manual) toast('余量刷新失败', 'error');
    }
  } finally {
    wrap._usageLoading = false;
    if (btn) {
      btn.disabled = false;
      btn.classList.remove('loading');
      btn.textContent = '刷新';
    }
  }
}

async function openUsageSheet() {
  state.usageToken = (state.usageToken || 0) + 1;
  const token = state.usageToken;
  openSheet('用量与余量', 'usage');
  const wrap = mk('div', 'usage-sheet');
  dom.sheetBody.appendChild(wrap);
  wrap.appendChild(mk('div', 'sheet-note', '正在读取用量…'));
  try {
    const data = await api('/api/usage?quota=cached');
    if (state.sheetKind !== 'usage' || token !== state.usageToken) return;
    renderUsageSheet(wrap, data, token);
    if (data && data.quotaPending) fetchUsageLive(wrap, token, false);
  } catch (e) {
    if (state.sheetKind !== 'usage' || token !== state.usageToken) return;
    wrap.innerHTML = '';
    wrap.appendChild(mk('div', 'usage-error', '读取用量失败：' + (e && e.message ? e.message : '未知错误')));
  }
}

/* slash palette */
function normalizeCommands(raw) {
  if (!Array.isArray(raw)) return [];
  return raw.map((c) => {
    if (typeof c === 'string') return { name: c, description: '' };
    if (!c || typeof c !== 'object') return null;
    const name = String(c.name || c.command || '');
    if (!name) return null;
    return { name: name.startsWith('/') ? name : '/' + name, description: String(c.description || '') };
  }).filter(Boolean);
}

async function openSlashSheet() {
  openSheet('快捷指令', 'slash');
  dom.sheetBody.appendChild(mk('div', 'sheet-note', '加载指令…'));
  if (state.sessionId) {
    try {
      const sess = await api('/api/sessions/' + encodeURIComponent(state.sessionId));
      applySession(sess);
    } catch (e) { /* keep the cached list */ }
  }
  if (state.sheetKind !== 'slash') return;
  dom.sheetBody.innerHTML = '';
  let commands = state.session ? normalizeCommands(state.session.availableCommands) : [];
  if (!commands.length) {
    commands = [
      { name: '/review', description: '审查当前改动' },
      { name: '/test', description: '运行测试并报告结果' },
      { name: '/explain', description: '解释选中的代码或文件' }
    ];
    if (!state.session) sheetEmpty('创建会话后会自动同步 Agent 提供的指令；以下是常用示例。');
  }
  for (const cmd of commands) {
    optionRow(cmd.name, cmd.description, false, () => {
      closeSheet();
      insertCommand(cmd.name);
    }, {});
  }
}

function insertCommand(name) {
  const current = dom.promptInput.value;
  const prefix = current && !current.startsWith('/') ? current.replace(/\s*$/, ' ') : '';
  dom.promptInput.value = prefix + name + ' ';
  dom.promptInput.focus();
  const end = dom.promptInput.value.length;
  try { dom.promptInput.setSelectionRange(end, end); } catch (e) { /* ignore */ }
  resizeInput();
  updateSendEnabled();
  saveCurrentDraft();
}

/* rename */
function openRename() {
  if (!state.sessionId) { toast('请先选择会话', 'error'); return; }
  dom.renameInput.value = (state.session && state.session.title) || '';
  const wasHidden = dom.renameModal.hidden;
  dom.renameModal.hidden = false;
  if (wasHidden) pushOverlayHistory(dom.renameModal.id);
  setTimeout(() => { dom.renameInput.focus(); dom.renameInput.select(); }, 60);
}

async function saveRename() {
  if (!state.sessionId) return;
  const title = dom.renameInput.value.trim();
  if (!title) { toast('标题不能为空', 'error'); return; }
  dom.renameSaveBtn.disabled = true;
  try {
    const sess = await api('/api/sessions/' + encodeURIComponent(state.sessionId), {
      method: 'PATCH',
      body: { title }
    });
    if (state.session) state.session.title = sess.title;
    const live = state.sessions.find((s) => s.id === state.sessionId);
    if (live) live.title = sess.title;
    renderHeader();
    renderSessions();
    closeModalOverlay(dom.renameModal);
    toast('已重命名');
  } catch (e) {
    toast('重命名失败：' + e.message, 'error');
  } finally {
    dom.renameSaveBtn.disabled = false;
  }
}

/* push settings */
async function openPushSettings() {
  try {
    const cfg = await api('/api/settings/push');
    dom.pushEnabled.checked = !!cfg.enabled;
    dom.pushBark.value = cfg.barkUrl || '';
    dom.pushNtfy.value = cfg.ntfyUrl || '';
    dom.pushWebhook.value = cfg.webhookUrl || '';
    dom.pushOnPermission.checked = cfg.notifyOnPermission !== false;
    dom.pushOnTurnDone.checked = cfg.notifyOnTurnDone !== false;
    dom.pushDelay.value = cfg.delaySeconds === undefined ? 15 : cfg.delaySeconds;
    const wasHidden = dom.pushModal.hidden;
    dom.pushModal.hidden = false;
    if (wasHidden) pushOverlayHistory(dom.pushModal.id);
  } catch (e) {
    toast('读取推送设置失败：' + e.message, 'error');
  }
}

function pushForm() {
  const delay = parseInt(dom.pushDelay.value || '0', 10);
  return {
    enabled: dom.pushEnabled.checked,
    barkUrl: dom.pushBark.value.trim(),
    ntfyUrl: dom.pushNtfy.value.trim(),
    webhookUrl: dom.pushWebhook.value.trim(),
    notifyOnPermission: dom.pushOnPermission.checked,
    notifyOnTurnDone: dom.pushOnTurnDone.checked,
    delaySeconds: Number.isFinite(delay) && delay > 0 ? delay : 0
  };
}

async function savePushSettings(quiet) {
  const cfg = await api('/api/settings/push', { method: 'PUT', body: pushForm() });
  if (!quiet) toast('推送设置已保存');
  return cfg;
}

/* directory picker */
async function browseDir(dir) {
  const body = dom.dirList;
  body.innerHTML = '';
  body.appendChild(mk('div', 'dir-empty', '加载中…'));
  try {
    const q = dir ? '/api/workspaces?dir=' + encodeURIComponent(dir) : '/api/workspaces';
    const data = await api(q);
    state.dirCurrent = data.dir || dir || '';
    state.dirParent = data.parent || '';
    dom.dirInput.value = state.dirCurrent;
    dom.dirUp.disabled = !state.dirParent;
    body.innerHTML = '';
    const dirs = Array.isArray(data.dirs) ? data.dirs : [];
    if (!dirs.length) body.appendChild(mk('div', 'dir-empty', '没有子目录，可直接使用当前路径'));
    for (const d of dirs) {
      const item = mk('button', 'dir-item');
      item.type = 'button';
      item.innerHTML = ICONS.folder;
      item.appendChild(mk('span', null, d.name));
      item.addEventListener('click', () => browseDir(d.path));
      body.appendChild(item);
    }
  } catch (e) {
    body.innerHTML = '';
    if (e && e.status === 404 && dir) {
      const box = mk('div', 'dir-empty dir-empty-actions');
      box.appendChild(mk('span', null, '目录尚不存在'));
      const createBtn = mk('button', 'btn primary sm', '创建并进入此目录');
      createBtn.type = 'button';
      createBtn.addEventListener('click', async () => {
        if (createBtn.disabled) return;
        createBtn.disabled = true;
        try {
          const res = await api('/api/workspaces', { method: 'POST', body: { path: dir } });
          await browseDir(res.dir);
        } catch (err) {
          toast('创建目录失败：' + err.message, 'error');
          createBtn.disabled = false;
        }
      });
      box.appendChild(createBtn);
      body.appendChild(box);
      return;
    }
    body.appendChild(mk('div', 'dir-empty', '无法读取目录'));
    toast('目录读取失败：' + e.message, 'error');
  }
}

function openDirCreate() {
  dom.dirCreateRow.hidden = false;
  dom.dirCreateInput.value = '';
  dom.dirCreateInput.focus();
}

function closeDirCreate() {
  dom.dirCreateRow.hidden = true;
  dom.dirCreateInput.value = '';
}

async function submitDirCreate() {
  if (!dom.dirCreateConfirm || dom.dirCreateConfirm.disabled) return;
  const name = (dom.dirCreateInput.value || '').trim();
  if (!name) { toast('请输入目录名', 'error'); dom.dirCreateInput.focus(); return; }
  dom.dirCreateConfirm.disabled = true;
  try {
    const res = await api('/api/workspaces', {
      method: 'POST',
      body: { parent: state.dirCurrent, name }
    });
    toast('已创建目录：' + res.name);
    closeDirCreate();
    await browseDir(res.dir);
  } catch (e) {
    toast('创建目录失败：' + e.message, 'error');
  } finally {
    dom.dirCreateConfirm.disabled = false;
  }
}

function openDirPicker() {
  closeDirCreate();
  const wasHidden = dom.dirModal.hidden;
  dom.dirModal.hidden = false;
  if (wasHidden) pushOverlayHistory(dom.dirModal.id);
  browseDir(state.newCwd || '');
}

async function chooseDir() {
  let dir = (dom.dirInput.value || '').trim() || state.dirCurrent;
  if (dir && dir !== state.dirCurrent) {
    try {
      await api('/api/workspaces?dir=' + encodeURIComponent(dir));
    } catch (e) {
      if (e && e.status === 404) {
        const ok = await confirmAction('创建新目录', '目录 ' + dir + ' 尚不存在，是否立即创建并设为工作区？', '创建并使用');
        if (!ok) return;
        try {
          const created = await api('/api/workspaces', { method: 'POST', body: { path: dir } });
          dir = created.dir;
        } catch (err) {
          toast('无法使用此目录：' + err.message, 'error');
          return;
        }
      } else {
        toast('无法使用此目录：' + e.message, 'error');
        return;
      }
    }
  }
  state.newCwd = dir;
  dom.welcomeDir.textContent = dir || '默认工作区';
  closeModalOverlay(dom.dirModal);
  renderHeader();
}

/* ------------------------------------------------------------------ */
/* native session import                                               */
/* ------------------------------------------------------------------ */

async function importNativeSession(btn, item, driverId) {
  if (!btn || btn.dataset.busy) return;
  btn.disabled = true;
  btn.dataset.busy = '1';
  const desc = btn.querySelector('.opt-desc');
  const oldDesc = desc ? desc.textContent : '';
  if (desc) desc.textContent = '正在导入历史记录，请稍候…';
  try {
    const sess = await api('/api/sessions/import', {
      method: 'POST',
      body: {
        driverId: driverId,
        nativeSessionId: String(item.nativeSessionId || ''),
        cwd: String(item.cwd || ''),
        title: String(item.title || '')
      }
    });
    if (!sess || !sess.id) throw new Error('导入返回为空');
    const existing = state.sessions.findIndex((x) => x.id === sess.id);
    if (existing >= 0) state.sessions[existing] = Object.assign({}, state.sessions[existing], sess);
    else state.sessions.unshift(sess);
    renderSessions();
    closeSheet();
    toast('已导入服务器会话，正在打开…');
    await openSession(sess.id);
  } catch (e) {
    btn.disabled = false;
    delete btn.dataset.busy;
    if (desc) desc.textContent = oldDesc;
    toast('导入失败：' + e.message, 'error');
  }
}

const IMPORT_DRIVERS = [
  { id: 'agy', label: 'AGY' },
  { id: 'qoder', label: 'QODER' }
];

function importDriverDefault(initialDriverId) {
  const explicit = String(initialDriverId || '').toLowerCase();
  if (explicit === 'agy' || explicit === 'qoder') return explicit;
  const current = String((state.session && state.session.driverId) || state.newDriver || '').toLowerCase();
  return current === 'qoder' ? 'qoder' : 'agy';
}

async function openImportSessions(initialDriverId) {
  const driverId = importDriverDefault(initialDriverId);
  openSheet('导入服务器会话', 'import');
  const tabs = mk('div', 'import-tabs');
  tabs.setAttribute('role', 'tablist');
  const list = mk('div', 'import-list');
  for (const opt of IMPORT_DRIVERS) {
    const btn = mk('button', 'import-tab', opt.label);
    btn.type = 'button';
    btn.dataset.driverId = opt.id;
    btn.setAttribute('role', 'tab');
    btn.addEventListener('click', () => {
      if (state.sheetKind !== 'import' || tabs.dataset.driver === opt.id) return;
      setImportTabActive(tabs, opt.id);
      loadImportSessions(opt.id, list);
    });
    tabs.appendChild(btn);
  }
  dom.sheetBody.appendChild(tabs);
  dom.sheetBody.appendChild(list);
  setImportTabActive(tabs, driverId);
  await loadImportSessions(driverId, list);
}

function setImportTabActive(tabs, driverId) {
  tabs.dataset.driver = driverId;
  for (const btn of Array.from(tabs.children)) {
    const on = btn.dataset.driverId === driverId;
    btn.classList.toggle('active', on);
    btn.setAttribute('aria-selected', on ? 'true' : 'false');
  }
}

async function loadImportSessions(driverId, list) {
  const token = String((Number(list.dataset.token) || 0) + 1);
  list.dataset.token = token;
  list.innerHTML = '';
  list.appendChild(mk('div', 'sheet-note', '正在读取服务器 ' + agentLabel(driverId) + ' 会话…'));
  let data;
  try {
    data = await api('/api/drivers/' + encodeURIComponent(driverId) + '/native-sessions');
  } catch (e) {
    if (state.sheetKind !== 'import' || list.dataset.token !== token) return;
    list.innerHTML = '';
    list.appendChild(mk('div', 'sheet-note', '读取服务器会话失败：' + (e && e.message ? e.message : '未知错误')));
    return;
  }
  if (state.sheetKind !== 'import' || list.dataset.token !== token) return;
  list.innerHTML = '';
  if (!data || data.supported === false) {
    list.appendChild(mk('div', 'sheet-note', '当前 ' + agentLabel(driverId) + ' 驱动不支持列出服务器会话。'));
    return;
  }
  const items = Array.isArray(data.sessions) ? data.sessions : [];
  if (!items.length) {
    list.appendChild(mk('div', 'sheet-note', '服务器上还没有可导入的 ' + agentLabel(driverId) + ' 会话。'));
    return;
  }
  list.appendChild(mk('div', 'sheet-note', '服务器本机 ' + agentLabel(driverId) + ' 会话 · 点击导入并继续对话'));
  for (const item of items) {
    const imported = String(item.importedSessionId || '');
    const btn = mk('button', 'sheet-option native-row');
    btn.type = 'button';
    btn.appendChild(svg(ICONS.folder, 'opt-mark'));
    const main = mk('span', 'opt-main');
    main.appendChild(mk('span', 'opt-title', String(item.title || '未命名会话')));
    const meta = [String(item.cwd || '默认目录'), item.updatedAt ? formatWhen(item.updatedAt) : ''].filter(Boolean).join(' · ');
    main.appendChild(mk('span', 'opt-desc native-cwd', meta));
    btn.appendChild(main);
    if (imported) btn.appendChild(mk('span', 'import-badge', '已导入'));
    const chev = svg(ICONS.chevronRight, 'opt-check');
    chev.style.opacity = '1';
    btn.appendChild(chev);
    btn.addEventListener('click', () => {
      if (btn.dataset.busy) return;
      if (imported) {
        closeSheet();
        openSession(imported);
        return;
      }
      importNativeSession(btn, item, String(data.driverId || driverId));
    });
    list.appendChild(btn);
  }
}

/* ------------------------------------------------------------------ */
/* drivers / welcome                                                   */
/* ------------------------------------------------------------------ */

async function ensureDrivers() {
  if (state.drivers.length) return;
  try {
    const data = await api('/api/drivers');
    state.drivers = Array.isArray(data && data.drivers) ? data.drivers : [];
  } catch (e) {
    state.drivers = [];
  }
}

function driverList() {
  if (state.drivers.length) return state.drivers;
  return [
    { id: 'agy', name: 'Antigravity', available: true },
    { id: 'qoder', name: 'Qoder CLI', available: true },
    { id: 'codex', name: 'Codex CLI', available: true },
    { id: 'chat', name: 'Chat (本地模型)', available: true }
  ];
}

function renderWelcomeDrivers() {
  if (!dom.welcomeDrivers) return;
  dom.welcomeDrivers.innerHTML = '';
  for (const d of driverList()) {
    const id = String(d.id || '').toLowerCase();
    const btn = mk('button', 'driver-option ' + id + (state.newDriver === id ? ' active' : '') + (d.available === false ? ' unavailable' : ''));
    btn.type = 'button';
    btn.setAttribute('role', 'tab');
    btn.setAttribute('aria-selected', state.newDriver === id ? 'true' : 'false');
    const dot = mk('span', 'dot');
    btn.appendChild(dot);
    btn.appendChild(mk('span', null, agentLabel(id)));
    if (d.available === false) btn.title = '未安装 / 不可用';
    btn.addEventListener('click', () => selectDriver(id));
    dom.welcomeDrivers.appendChild(btn);
  }
}

function selectDriver(id) {
  const next = String(id || '').toLowerCase();
  if (!next) return;
  applyAgentTint(next);
  if (state.newDriver === next) {
    ensureDriverConfig(next, { silent: true }).then(() => {
      if (state.newDriver !== next) return;
      renderHeader();
      renderChips();
    });
    return;
  }
  state.newDriver = next;
  state.newPrefs = { provider: '', model: '', thought_level: '' };
  renderWelcomeDrivers();
  renderHeader();
  renderChips();
  buzz(18);
  ensureDriverConfig(next, { silent: true }).then(() => {
    if (state.newDriver !== next) return;
    renderHeader();
    renderChips();
    if (!state.sessionId && state.sheetKind === 'model') openChipSheet('model');
  });
}

function renderWelcome() {
  renderWelcomeDrivers();
  if (dom.welcomeDir) dom.welcomeDir.textContent = state.newCwd || '默认工作区';
  if (!dom.welcomePrompts) return;
  dom.welcomePrompts.innerHTML = '';
  const recent = Array.isArray(state.sessions) ? state.sessions.slice(0, 4) : [];
  if (!recent.length) {
    const btn = mk('button', 'prompt-item');
    btn.type = 'button';
    btn.appendChild(svg(ICONS.folder, 'p-glyph'));
    btn.appendChild(mk('span', null, '导入服务器会话'));
    btn.appendChild(svg(ICONS.chevronRight, 'p-arrow'));
    btn.addEventListener('click', () => openImportSessions());
    dom.welcomePrompts.appendChild(btn);
    return;
  }
  dom.welcomePrompts.appendChild(mk('div', 'welcome-recent-head', '最近会话'));
  for (const s of recent) {
    const rawDriver = String(s.driverId || 'agy').toLowerCase();
    const driverId = rawDriver === 'codex' || rawDriver === 'qoder' ? rawDriver : 'agy';
    const btn = mk('button', 'prompt-item recent-session');
    btn.type = 'button';
    btn.dataset.sessionId = s.id;
    btn.appendChild(mk('span', 'recent-dot ' + driverId));
    const main = mk('span', 'recent-main');
    main.appendChild(mk('span', 'recent-title', s.title || '未命名会话'));
    const meta = mk('span', 'recent-meta');
    meta.appendChild(mk('span', null, agentLabel(s.driverId)));
    const ago = timeAgo(s.updatedAt || s.createdAt);
    if (ago) meta.appendChild(mk('span', null, '· ' + ago));
    if (s.status === 'running') meta.appendChild(mk('span', null, '· 运行中'));
    if (s.status === 'waiting_permission') meta.appendChild(mk('span', null, '· 待审批'));
    if (getDraft(s.id)) meta.appendChild(mk('span', 'draft-tag', '[草稿]'));
    main.appendChild(meta);
    btn.appendChild(main);
    btn.appendChild(svg(ICONS.chevronRight, 'p-arrow'));
    btn.addEventListener('click', () => openSession(s.id));
    dom.welcomePrompts.appendChild(btn);
  }
}

/* ------------------------------------------------------------------ */
/* session creation / composer                                         */
/* ------------------------------------------------------------------ */

async function ensureSession() {
  if (state.sessionId) return state.sessionId;
  if (state.creating) return state.creating;
  state.creating = (async () => {
    const body = { driverId: state.newDriver, cwd: state.newCwd || undefined, title: '' };
    if (state.newPrefs.provider) body.provider = state.newPrefs.provider;
    if (state.newPrefs.model) body.model = state.newPrefs.model;
    if (state.newPrefs.thought_level) body.thoughtLevel = state.newPrefs.thought_level;
    const sess = await api('/api/sessions', { method: 'POST', body: body });
    state.sessions.unshift(sess);
    state.newPrefs = { provider: '', model: '', thought_level: '' };
    renderSessions();
    await openSession(sess.id);
    return sess.id;
  })().finally(() => { state.creating = null; });
  return state.creating;
}

function resizeInput() {
  const el = dom.promptInput;
  if (!el) return;
  el.style.height = 'auto';
  el.style.height = Math.max(40, Math.min(el.scrollHeight || 40, 168)) + 'px';
}

function syncComposerInputMode() {
  if (!dom.promptInput) return;
  const mobile = isMobileComposer();
  dom.promptInput.setAttribute('enterkeyhint', mobile ? 'enter' : 'send');
  dom.promptInput.dataset.composer = mobile ? 'mobile' : 'desktop';
}

function updateSendEnabled() {
  if (!dom.sendBtn) return;
  const hasContent = !!dom.promptInput.value.trim() || state.attachments.length > 0;
  // Never disable while busy: sending during a turn queues into 等待区.
  dom.sendBtn.disabled = !hasContent;
}

function restorePendingPrompt(pending) {
  if (!pending) return;
  if (!dom.promptInput.value.trim() && pending.text) {
    dom.promptInput.value = pending.text;
  }
  if (!state.attachments.length && Array.isArray(pending.attachments)) {
    state.attachments = pending.attachments.slice();
  }
  renderAttachments();
  resizeInput();
  updateSendEnabled();
  saveCurrentDraft();
}

async function sendPrompt() {
  const text = dom.promptInput.value.trim();
  if (!text && !state.attachments.length) return;

  const attachments = state.attachments.map((a) => ({ path: a.path, name: a.name, mimeType: a.mimeType }));
  buzz(24);
  const prevText = text;
  const prevAttachments = state.attachments.slice();
  const sentSessionId = state.sessionId;
  const sentFromWelcome = !sentSessionId;
  dom.promptInput.value = '';
  resizeInput();
  clearDraft(sentSessionId);
  if (sentFromWelcome) clearDraft(null);
  state.attachments = [];
  renderAttachments();
  updateSendEnabled();
  state.usageSinceTurn = false;

  const requestId = 'prompt-' + Date.now() + '-' + Math.random().toString(36).slice(2, 8);

  const applyQueuedResult = (res) => {
    if (res && Array.isArray(res.items)) {
      state.queueItems = res.items;
      state.queuePaused = !!res.paused;
    }
    if (state.queueEditingId && !state.queueItems.some((it) => it && it.id === state.queueEditingId)) {
      state.queueEditingId = null;
    }
    renderQueueTray();
    updateSendEnabled();
  };

  try {
    if (!state.sessionId) await ensureSession();
    if (!state.sessionId) throw new Error('无法创建会话');

    // While a turn is running, go straight to the deterministic HTTP queue
    // path: the server returns 202 + { queued, items, paused } immediately,
    // even if the WS is reconnecting. If the turn finished just before the
    // request landed, the server simply starts the message instead.
    if (state.busy) {
      const res = await api('/api/sessions/' + encodeURIComponent(state.sessionId) + '/prompt', {
        method: 'POST',
        body: { text: prevText, attachments: attachments }
      });
      if (res && res.queued) {
        state.queueCollapsed = false;
        applyQueuedResult(res);
        toast('已加入等待区');
      } else {
        state.pendingPrompt = null;
        applyQueuedResult(res);
        applyStatus('running');
      }
      return;
    }

    applyStatus('running');
    state.pendingPrompt = { requestId: requestId, text: prevText, attachments: prevAttachments, sessionId: state.sessionId, at: Date.now() };
    const payload = { text: prevText, attachments: attachments };
    if (!sendWS({ type: 'prompt', prompt: payload, requestId: requestId })) {
      state.pendingPrompt = null;
      const res = await api('/api/sessions/' + encodeURIComponent(state.sessionId) + '/prompt', {
        method: 'POST',
        body: payload
      });
      if (res && res.queued) {
        state.queueCollapsed = false;
        applyQueuedResult(res);
        toast('已加入等待区');
      } else {
        applyQueuedResult(res);
      }
    }
  } catch (e) {
    state.pendingPrompt = null;
    applyStatus(state.authoritativeStatus || (state.session && state.session.status) || 'idle');
    toast('发送失败：' + e.message, 'error');
    restorePendingPrompt({ text: prevText, attachments: prevAttachments });
  }
}

async function stopTurn() {
  if (!state.sessionId) return;
  buzz(24);
  try {
    if (!sendWS({ type: 'cancel', requestId: 'cancel-' + Date.now() })) {
      await api('/api/sessions/' + encodeURIComponent(state.sessionId) + '/cancel', { method: 'POST', body: {} });
    }
    toast('正在停止当前回合…');
  } catch (e) {
    toast('停止失败：' + e.message, 'error');
  }
}

/* ------------------------------------------------------------------ */
/* waiting queue tray (等待区)                                         */
/* ------------------------------------------------------------------ */

function queueItemAttachments(item) {
  if (!item) return [];
  let list = item.attachments;
  if (typeof list === 'string') {
    try { list = JSON.parse(list); } catch (e) { list = []; }
  }
  return Array.isArray(list) ? list : [];
}

function renderQueueTray() {
  if (!dom.queueTray) return;
  const items = Array.isArray(state.queueItems) ? state.queueItems : [];
  if (!items.length) {
    dom.queueTray.hidden = true;
    dom.queueTray.classList.remove('paused');
    if (dom.queueList) dom.queueList.innerHTML = '';
    state.queueEditingId = null;
    return;
  }
  dom.queueTray.hidden = false;
  dom.queueTray.classList.toggle('paused', !!state.queuePaused);
  if (dom.queueTitle) {
    dom.queueTitle.textContent = (state.queuePaused ? '等待区已暂停 · ' : '等待区 · ') + items.length + ' 条';
  }
  if (dom.queueResumeBtn) dom.queueResumeBtn.hidden = !(state.queuePaused && !state.busy);
  if (dom.queueToggleBtn) {
    dom.queueToggleBtn.hidden = items.length <= 1;
    dom.queueToggleBtn.textContent = state.queueCollapsed ? '展开' : '收起';
  }
  if (!dom.queueList) return;

  // Capture the live inline editor before rebuilding, so background WS
  // updates never wipe what the user is typing (or their caret position).
  let draft = null;
  const current = dom.queueList.querySelector('.queue-edit-input');
  if (current && state.queueEditingId) {
    draft = {
      id: state.queueEditingId,
      value: current.value,
      start: current.selectionStart,
      end: current.selectionEnd,
      focused: document.activeElement === current
    };
  }

  dom.queueList.hidden = !!state.queueCollapsed;
  dom.queueList.innerHTML = '';

  items.forEach((item, idx) => {
    if (!item || !item.id) return;
    const row = mk('div', 'queue-item');

    if (state.queueEditingId === item.id) {
      row.classList.add('editing');
      const ta = document.createElement('textarea');
      ta.className = 'queue-edit-input';
      ta.rows = 2;
      ta.value = draft && draft.id === item.id ? draft.value : (item.text || '');
      row.appendChild(ta);

      const actionRow = mk('div', 'queue-item-actions');
      const saveBtn = mk('button', 'queue-save-btn', '保存');
      saveBtn.type = 'button';
      const cancelBtn = mk('button', 'queue-cancel-btn', '取消');
      cancelBtn.type = 'button';

      const cancelEdit = () => { state.queueEditingId = null; renderQueueTray(); };
      const commit = () => saveQueueEdit(item.id, ta.value);

      saveBtn.addEventListener('click', commit);
      cancelBtn.addEventListener('click', cancelEdit);
      ta.addEventListener('keydown', (e) => {
        if (e.key === 'Escape') {
          e.preventDefault();
          cancelEdit();
        } else if (e.key === 'Enter' && !e.shiftKey && !isMobileComposer()) {
          e.preventDefault();
          commit();
        }
      });
      actionRow.appendChild(saveBtn);
      actionRow.appendChild(cancelBtn);
      row.appendChild(actionRow);
      dom.queueList.appendChild(row);

      requestAnimationFrame(() => {
        try {
          if (draft && draft.id === item.id) {
            ta.setSelectionRange(draft.start, draft.end);
            if (!draft.focused) return;
          } else {
            const n = ta.value.length;
            ta.setSelectionRange(n, n);
          }
          ta.focus();
        } catch (e) { /* ignore */ }
      });
      return;
    }

    row.appendChild(mk('span', 'queue-idx', String(idx + 1)));
    const textWrap = mk('div', 'queue-text-wrap');
    textWrap.appendChild(mk('div', 'queue-text', item.text || '(仅附件)'));
    const atts = queueItemAttachments(item);
    if (atts.length) textWrap.appendChild(mk('span', 'queue-att-badge', '📎 ' + atts.length));
    row.appendChild(textWrap);

    const actions = mk('div', 'queue-actions');

    const steerBtn = mk('button', 'queue-act steer', state.busy ? '插话' : '发送');
    steerBtn.type = 'button';
    steerBtn.title = '立即插话发送';
    steerBtn.setAttribute('aria-label', '立即插话发送');
    steerBtn.addEventListener('click', () => steerQueuedItem(item.id, steerBtn));

    const editBtn = mk('button', 'queue-act edit');
    editBtn.type = 'button';
    editBtn.title = '编辑';
    editBtn.setAttribute('aria-label', '编辑等待区消息');
    editBtn.appendChild(svg(ICONS.edit));
    editBtn.addEventListener('click', () => {
      state.queueEditingId = item.id;
      renderQueueTray();
    });

    const delBtn = mk('button', 'queue-act del');
    delBtn.type = 'button';
    delBtn.title = '删除';
    delBtn.setAttribute('aria-label', '删除等待区消息');
    delBtn.appendChild(svg(ICONS.x));
    delBtn.addEventListener('click', () => deleteQueuedItem(item.id, delBtn));

    actions.appendChild(steerBtn);
    actions.appendChild(editBtn);
    actions.appendChild(delBtn);
    row.appendChild(actions);
    dom.queueList.appendChild(row);
  });
}

async function saveQueueEdit(itemId, newText) {
  if (!state.sessionId || !itemId) return;
  const text = String(newText == null ? '' : newText).trim();
  const existing = state.queueItems.find((it) => it && it.id === itemId);
  if (!text && !(existing && queueItemAttachments(existing).length)) {
    toast('消息内容不能为空', 'error');
    return;
  }
  try {
    const res = await api('/api/sessions/' + encodeURIComponent(state.sessionId) + '/queue/' + encodeURIComponent(itemId), {
      method: 'PATCH',
      body: { text: text }
    });
    if (res && Array.isArray(res.items)) state.queueItems = res.items;
    if (res && typeof res.paused === 'boolean') state.queuePaused = res.paused;
    state.queueEditingId = null;
    renderQueueTray();
    toast('已更新等待区消息');
  } catch (e) {
    toast('更新失败：' + e.message, 'error');
  }
}

async function steerQueuedItem(itemId, btn) {
  if (!state.sessionId || !itemId) return;
  if (btn) btn.disabled = true;
  try {
    const res = await api('/api/sessions/' + encodeURIComponent(state.sessionId) + '/queue/' + encodeURIComponent(itemId) + '/steer', {
      method: 'POST',
      body: {}
    });
    const mode = res && res.mode;
    if (mode === 'steered') toast('已插话注入当前回合');
    else if (mode === 'interrupt_and_run') toast('已打断当前回合，立即执行插话');
    else toast('已立即发送');
    if (res && Array.isArray(res.items)) {
      state.queueItems = res.items;
      if (typeof res.paused === 'boolean') state.queuePaused = res.paused;
    } else {
      state.queueItems = state.queueItems.filter((it) => it && it.id !== itemId);
    }
    if (state.queueEditingId === itemId) state.queueEditingId = null;
    renderQueueTray();
  } catch (e) {
    if (btn && btn.isConnected) btn.disabled = false;
    toast('插话失败：' + e.message, 'error');
  }
}

async function deleteQueuedItem(itemId, btn) {
  if (!state.sessionId || !itemId) return;
  if (btn) btn.disabled = true;
  try {
    const res = await api('/api/sessions/' + encodeURIComponent(state.sessionId) + '/queue/' + encodeURIComponent(itemId), {
      method: 'DELETE'
    });
    if (res && Array.isArray(res.items)) state.queueItems = res.items;
    else state.queueItems = state.queueItems.filter((it) => it && it.id !== itemId);
    if (res && typeof res.paused === 'boolean') state.queuePaused = res.paused;
    if (state.queueEditingId === itemId) state.queueEditingId = null;
    renderQueueTray();
    toast('已删除等待区消息');
  } catch (e) {
    if (btn && btn.isConnected) btn.disabled = false;
    toast('删除失败：' + e.message, 'error');
  }
}

async function resumeQueue() {
  if (!state.sessionId) return;
  try {
    const res = await api('/api/sessions/' + encodeURIComponent(state.sessionId) + '/queue/resume', {
      method: 'POST',
      body: {}
    });
    if (res && Array.isArray(res.items)) state.queueItems = res.items;
    state.queuePaused = !!(res && res.paused);
    renderQueueTray();
    toast('已继续发送等待区');
  } catch (e) {
    toast('继续发送失败：' + e.message, 'error');
  }
}

function renderAttachments() {
  const wrap = dom.attachments;
  if (!wrap) return;
  wrap.innerHTML = '';
  if (!state.attachments.length) {
    wrap.hidden = true;
    updateSendEnabled();
    return;
  }
  wrap.hidden = false;
  state.attachments.forEach((a, index) => {
    const chip = mk('div', 'attachment');
    const mime = String(a.mimeType || '');
    if (mime.startsWith('image/') && a.previewUrl) {
      const img = mk('img');
      img.src = a.previewUrl;
      img.alt = '';
      chip.appendChild(img);
    } else {
      const ext = (String(a.name || '').split('.').pop() || 'file').slice(0, 4).toUpperCase();
      chip.appendChild(mk('span', 'file-glyph', ext));
    }
    chip.appendChild(mk('span', 'attachment-name', a.name || '附件'));
    const del = mk('button', 'attachment-del', '×');
    del.type = 'button';
    del.setAttribute('aria-label', '移除附件');
    del.addEventListener('click', () => {
      if (a.previewUrl) { try { URL.revokeObjectURL(a.previewUrl); } catch (e) { /* ignore */ } }
      state.attachments.splice(index, 1);
      renderAttachments();
    });
    chip.appendChild(del);
    wrap.appendChild(chip);
  });
  updateSendEnabled();
}

async function uploadFiles(files) {
  if (!files || !files.length) return;
  try {
    if (!state.sessionId) await ensureSession();
  } catch (e) {
    toast('创建会话失败：' + e.message, 'error');
    return;
  }
  for (const file of files) {
    const previewUrl = /^image\//i.test(file.type || '') ? URL.createObjectURL(file) : '';
    try {
      const fd = new FormData();
      fd.append('file', file, file.name);
      const res = await api('/api/sessions/' + encodeURIComponent(state.sessionId) + '/uploads', {
        method: 'POST',
        body: fd
      });
      res.previewUrl = previewUrl;
      state.attachments.push(res);
      renderAttachments();
    } catch (e) {
      if (previewUrl) { try { URL.revokeObjectURL(previewUrl); } catch (e2) { /* ignore */ } }
      toast('上传失败 ' + file.name + '：' + e.message, 'error');
    }
  }
}

/* voice */
let activeRecognition = null;

function startVoiceInput() {
  if (window.GrockNative && typeof window.GrockNative.startVoiceInput === 'function') {
    try { window.GrockNative.startVoiceInput(); return; } catch (e) { /* fall through */ }
  }
  const SpeechRecognition = window.SpeechRecognition || window.webkitSpeechRecognition;
  if (!SpeechRecognition) {
    toast('当前浏览器不支持语音识别', 'error');
    return;
  }
  try {
    if (activeRecognition) {
      activeRecognition.stop();
      activeRecognition = null;
      dom.voiceBtn.classList.remove('listening');
      return;
    }
    const rec = new SpeechRecognition();
    activeRecognition = rec;
    rec.lang = navigator.language || 'zh-CN';
    rec.interimResults = false;
    rec.maxAlternatives = 1;
    rec.continuous = false;
    rec.onresult = (ev) => {
      let text = '';
      for (let i = ev.resultIndex; i < ev.results.length; i++) text += ev.results[i][0].transcript;
      window.__grockOnVoiceResult(text);
    };
    rec.onend = () => {
      activeRecognition = null;
      dom.voiceBtn.classList.remove('listening');
    };
    rec.onerror = () => {
      activeRecognition = null;
      dom.voiceBtn.classList.remove('listening');
      toast('语音识别失败', 'error');
    };
    dom.voiceBtn.classList.add('listening');
    rec.start();
  } catch (e) {
    activeRecognition = null;
    toast('无法启动语音输入', 'error');
  }
}

/* ------------------------------------------------------------------ */
/* token unlock                                                        */
/* ------------------------------------------------------------------ */

function showUnlock(message) {
  if (!dom.unlockModal) return;
  if (!dom.unlockModal.hidden) {
    if (message) { dom.unlockError.textContent = message; dom.unlockError.hidden = false; }
    return;
  }
  dom.unlockModal.hidden = false;
  pushOverlayHistory(dom.unlockModal.id);
  dom.unlockInput.value = '';
  dom.unlockError.hidden = !message;
  dom.unlockError.textContent = message || '';
  setTimeout(() => { try { dom.unlockInput.focus(); } catch (e) { /* ignore */ } }, 80);
}

async function submitUnlock() {
  const value = dom.unlockInput.value.trim();
  if (!value) {
    dom.unlockError.textContent = '请输入 Token';
    dom.unlockError.hidden = false;
    return;
  }
  dom.unlockBtn.disabled = true;
  try {
    let ok = false;
    try {
      const check = await fetch('/api/auth/verify?token=' + encodeURIComponent(value), { cache: 'no-store' });
      if (check.ok) {
        const body = await check.json();
        ok = !!body.ok;
      } else {
        ok = check.status !== 401;
      }
    } catch (e) {
      ok = false;
    }
    if (!ok) {
      dom.unlockError.textContent = 'Token 不正确，请重试';
      dom.unlockError.hidden = false;
      return;
    }
    setToken(value);
    closeModalOverlay(dom.unlockModal);
    closeWS();
    state.sessionId = null;
    state.session = null;
    state.sessions = [];
    state.lastSeq = 0;
    hideBanner();
    await loadAll();
  } catch (e) {
    dom.unlockError.textContent = '无法连接服务器';
    dom.unlockError.hidden = false;
  } finally {
    dom.unlockBtn.disabled = false;
  }
}

async function authGate() {
  try {
    const res = await fetch('/api/auth/verify', { cache: 'no-store', headers: state.token ? { Authorization: 'Bearer ' + state.token } : {} });
    if (!res.ok) return true;
    const body = await res.json();
    if (body && body.required && !body.ok) {
      showUnlock('');
      return false;
    }
    return true;
  } catch (e) {
    return true;
  }
}

async function loadAll() {
  const ok = await loadHealth();
  if (!ok) return;
  await ensureDrivers();
  await ensureDriverConfig(state.newDriver, { silent: true });
  renderHeader();
  renderChips();
  for (const d of driverList()) {
    if (String(d.id || '').toLowerCase() !== String(state.newDriver || '').toLowerCase()) {
      ensureDriverConfig(d.id, { silent: true });
    }
  }
  await loadSessions();
  loadCompanion().catch(() => {});
  const deep = parseHashSession();
  if (isMobileNav()) {
    // Seed a base list entry so the browser back gesture has a home to return to.
    try { history.replaceState({ grockView: 'list' }, '', location.pathname + location.search); } catch (e) { /* ignore */ }
  }
  if (deep) {
    if (isCompanionSession(deep)) { await openCompanion(); return; }
    await openSession(deep);
    return;
  }
  if (isMobileNav()) {
    // WeChat-style: land on the full-screen session list home, not the empty
    // welcome screen. Sessions + companion were already loaded above.
    setWelcome(false);
    setMobileView('list');
    restoreDraft(null);
    return;
  }
  setWelcome(true);
  restoreDraft(null);
}

/* ------------------------------------------------------------------ */
/* global bridge callbacks                                             */
/* ------------------------------------------------------------------ */

window.__grockOnVoiceResult = function (text) {
  if (typeof text !== 'string') return;
  const clean = text.trim();
  if (!clean) return;
  const current = dom.promptInput.value;
  dom.promptInput.value = current ? current.replace(/\s*$/, ' ') + clean : clean;
  dom.promptInput.focus();
  const end = dom.promptInput.value.length;
  try { dom.promptInput.setSelectionRange(end, end); } catch (e) { /* ignore */ }
  resizeInput();
  updateSendEnabled();
  saveCurrentDraft();
  buzz(18);
};

window.__grockOpenSession = function (sessionId) {
  const id = String(sessionId || '').trim();
  if (!id) return;
  if (isCompanionSession(id)) { openCompanion(); return; }
  if (state.sessions.some((s) => s.id === id)) {
    openSession(id);
    return;
  }
  loadSessions().then(() => openSession(id)).catch(() => openSession(id));
};

window.__grockHandleBack = function () {
  if (closeTopOverlay()) return true;
  if (window.__grockStudio && window.__grockStudio.handleOverlayBack()) return true;
  if (isMobileNav()) {
    if (state.mobileView === 'detail') { showMobileList(); return true; }
    // Already on the WeChat-style home list: let Android show its
    // double-back-to-exit toast instead of swallowing the gesture.
    return false;
  }
  if (window.__grockStudio && window.__grockStudio.close()) return true;
  if (dom.drawer && dom.drawer.classList.contains('open')) { closeDrawer(); return true; }
  return false;
};

window.__grockCloseDrawer = function () {
  if (isMobileNav()) {
    // Legacy shells that only know closeDrawer must not tear down the
    // full-screen home; treat it like the WeChat back affordance.
    if (state.mobileView === 'detail') { showMobileList({ fromHistory: true }); return true; }
    return false;
  }
  if (dom.drawer && dom.drawer.classList.contains('open')) { closeDrawer(); return true; }
  return false;
};

/* ------------------------------------------------------------------ */
/* image lightbox / file preview / workspace browser                   */
/* ------------------------------------------------------------------ */

function mediaPathIsRemote(path) {
  return /^https?:\/\//i.test(String(path || ''));
}

function normalizeMediaItem(raw) {
  if (!raw) return null;
  const obj = typeof raw === 'string' ? { path: raw } : raw;
  const path = String(obj.path || '');
  if (!path) return null;
  const clean = path.split('?')[0].split('#')[0];
  const isVideo = obj.isVideo !== undefined ? !!obj.isVideo : VIDEO_EXT_RE.test(clean);
  return {
    path: path,
    name: String(obj.name || baseName(clean) || (isVideo ? '视频' : '图片')),
    isVideo: isVideo,
    remote: mediaPathIsRemote(path),
    size: Number(obj.size) || 0
  };
}

let lbScale = 1;
let lbTx = 0;
let lbTy = 0;
let lbPointers = new Map();
let lbGesture = null;
let lbTapTimer = null;
let lbLastTap = { at: 0, x: 0, y: 0 };
const LB_MAX_SCALE = 4;
const LB_DOUBLE_SCALE = 2.5;
const MEDIA_RATES = [0.75, 1, 1.25, 1.5, 2];

function currentMediaItem() {
  const mv = state.mediaViewer;
  return mv && mv.items[mv.index] ? mv.items[mv.index] : null;
}

function trimScale(value) {
  return String(Math.round(Number(value) * 100) / 100).replace(/0+$/, '').replace(/\.$/, '');
}

function formatDuration(seconds) {
  const total = Math.max(0, Math.round(Number(seconds) || 0));
  const m = Math.floor(total / 60);
  const s = total % 60;
  return String(m).padStart(2, '0') + ':' + String(s).padStart(2, '0');
}

function openMediaViewer(items, startIndex) {
  if (!dom.lightbox) return;
  const list = (Array.isArray(items) ? items : []).map(normalizeMediaItem).filter(Boolean);
  if (!list.length) return;
  const start = Math.max(0, Math.min(Number(startIndex) || 0, list.length - 1));
  state.mediaViewer = { items: list, index: start, token: 'mv-' + Date.now() };
  clearTimeout(lbTapTimer);
  lbTapTimer = null;
  lbLastTap = { at: 0, x: 0, y: 0 };
  lbPointers = new Map();
  lbGesture = null;
  resetLightboxSurface();
  const wasHidden = dom.lightbox.hidden;
  dom.lightbox.hidden = false;
  if (wasHidden) pushOverlayHistory('lightbox');
  dom.lightbox.classList.remove('chrome-hidden');
  setLightboxBackdropAlpha(1);
  renderMediaViewerItem();
}

// Backward-compatible single-image entry point used by older call sites.
function openLightbox(path, name) {
  openMediaViewer([{ path: path, name: name }], 0);
}

function closeLightbox(opts) {
  if (!dom.lightbox || dom.lightbox.hidden) return;
  clearTimeout(lbTapTimer);
  lbTapTimer = null;
  lbPointers = new Map();
  lbGesture = null;
  state.mediaViewer = null;
  resetLightboxSurface();
  if (dom.lightboxStrip) {
    dom.lightboxStrip.hidden = true;
    dom.lightboxStrip.innerHTML = '';
  }
  dom.lightbox.classList.remove('chrome-hidden', 'is-zoomed', 'is-image');
  dom.lightbox.style.removeProperty('--lb-alpha');
  dom.lightbox.hidden = true;
  popOverlayHistoryIfMatching('lightbox', opts);
}

function resetLightboxSurface() {
  const v = dom.lightboxVideo;
  if (v) {
    try { v.pause(); } catch (e) { /* ignore */ }
    try { v.currentTime = 0; } catch (e) { /* ignore */ }
    v.removeAttribute('src');
    try { v.load(); } catch (e) { /* ignore */ }
    v.playbackRate = 1;
    v.hidden = true;
    v.onloadedmetadata = null;
    v.onerror = null;
  }
  if (dom.lightboxVideoError) dom.lightboxVideoError.hidden = true;
  if (dom.lightboxRateBtn) {
    dom.lightboxRateBtn.hidden = true;
    dom.lightboxRateBtn.textContent = '1x';
  }
  if (dom.lightboxImg) {
    dom.lightboxImg.hidden = false;
    dom.lightboxImg.style.transform = '';
    dom.lightboxImg.onload = null;
    dom.lightboxImg.onerror = null;
    dom.lightboxImg.removeAttribute('src');
  }
  if (dom.lightboxSlide) {
    dom.lightboxSlide.style.transition = 'none';
    dom.lightboxSlide.style.transform = '';
  }
  lbScale = 1;
  lbTx = 0;
  lbTy = 0;
  updateZoomUi();
}

function renderMediaViewerItem() {
  const mv = state.mediaViewer;
  if (!mv || !dom.lightbox) return;
  const item = mv.items[mv.index];
  if (!item) return;
  const token = mv.token + ':' + mv.index;
  const active = () => !!(state.mediaViewer && state.mediaViewer.token === mv.token && state.mediaViewer.index === mv.index);

  dom.lightboxName.textContent = item.name;
  dom.lightboxPath.textContent = item.path;
  dom.lightboxPath.title = item.path;
  dom.lightboxMeta.textContent = item.isVideo ? '视频' : '图片';
  dom.lightboxCounter.textContent = (mv.index + 1) + ' / ' + mv.items.length;
  dom.lightboxCounter.hidden = mv.items.length <= 1;
  dom.lightbox.classList.toggle('is-image', !item.isVideo);
  dom.lightboxDownload.href = item.remote ? item.path : fileRawURL(item.path, true);
  dom.lightboxDownload.setAttribute('download', item.name);
  if (dom.lightboxPrev) dom.lightboxPrev.hidden = mv.items.length <= 1;
  if (dom.lightboxNext) dom.lightboxNext.hidden = mv.items.length <= 1;

  if (item.isVideo) {
    dom.lightboxImg.hidden = true;
    dom.lightboxImg.removeAttribute('src');
    if (dom.lightboxRateBtn) {
      dom.lightboxRateBtn.hidden = false;
      dom.lightboxRateBtn.textContent = '1x';
    }
    if (dom.lightboxVideoError) dom.lightboxVideoError.hidden = true;
    const v = dom.lightboxVideo;
    if (v) {
      v.hidden = false;
      v.playbackRate = 1;
      v.onloadedmetadata = () => {
        if (!active()) return;
        if (dom.lightboxMeta) {
          const bits = [v.videoWidth + '×' + v.videoHeight, formatDuration(v.duration)];
          if (item.size) bits.push(humanSize(item.size));
          dom.lightboxMeta.textContent = bits.join(' · ');
        }
      };
      v.onerror = () => {
        if (!active()) return;
        v.hidden = true;
        if (dom.lightboxVideoError) dom.lightboxVideoError.hidden = false;
        if (dom.lightboxMeta) dom.lightboxMeta.textContent = '编码不支持' + (item.size ? ' · ' + humanSize(item.size) : '');
      };
      v.src = item.remote ? item.path : fileRawURL(item.path);
      try { v.load(); } catch (e) { /* ignore */ }
    }
  } else {
    if (dom.lightboxVideo) dom.lightboxVideo.hidden = true;
    if (dom.lightboxVideoError) dom.lightboxVideoError.hidden = true;
    if (dom.lightboxRateBtn) dom.lightboxRateBtn.hidden = true;
    const img = dom.lightboxImg;
    img.hidden = false;
    img.onload = () => {
      if (!active()) return;
      if (dom.lightboxMeta) {
        const bits = [img.naturalWidth + '×' + img.naturalHeight];
        if (item.size) bits.push(humanSize(item.size));
        dom.lightboxMeta.textContent = bits.join(' · ');
      }
    };
    img.onerror = () => {
      if (!active()) return;
      if (dom.lightboxMeta) dom.lightboxMeta.textContent = '无法加载图片' + (item.size ? ' · ' + humanSize(item.size) : '');
    };
    img.src = item.remote ? item.path : fileRawURL(item.path);
  }
  lbScale = 1;
  lbTx = 0;
  lbTy = 0;
  updateZoomUi();
  preloadAdjacentMedia();
  renderLightboxStrip();
  void token;
}

function preloadAdjacentMedia() {
  const mv = state.mediaViewer;
  if (!mv) return;
  [mv.index - 1, mv.index + 1].forEach((idx) => {
    const item = mv.items[idx];
    if (!item || item.isVideo) return;
    try {
      const im = new Image();
      im.decoding = 'async';
      im.src = item.remote ? item.path : fileRawURL(item.path);
    } catch (e) { /* ignore */ }
  });
}

function renderLightboxStrip() {
  const strip = dom.lightboxStrip;
  if (!strip) return;
  const mv = state.mediaViewer;
  strip.innerHTML = '';
  if (!mv || mv.items.length <= 1) {
    strip.hidden = true;
    return;
  }
  strip.hidden = false;
  mv.items.forEach((item, idx) => {
    const b = mk('button', 'lightbox-thumb' + (idx === mv.index ? ' active' : ''));
    b.type = 'button';
    b.dataset.mediaIndex = String(idx);
    b.setAttribute('aria-label', item.name);
    if (item.isVideo) {
      if (!item.remote) {
        const img = mk('img');
        img.loading = 'lazy';
        img.decoding = 'async';
        img.alt = '';
        img.src = fileThumbURL(item.path, 120);
        img.addEventListener('error', () => { img.remove(); b.classList.add('no-thumb'); }, { once: true });
        b.appendChild(img);
      }
      b.appendChild(mk('span', 'lightbox-thumb-play', '▶'));
    } else {
      const img = mk('img');
      img.loading = 'lazy';
      img.decoding = 'async';
      img.alt = '';
      img.src = item.remote ? item.path : fileThumbURL(item.path, 120);
      let retried = false;
      img.addEventListener('error', () => {
        if (!retried && !item.remote) {
          retried = true;
          img.src = fileRawURL(item.path);
          return;
        }
        img.remove();
        b.classList.add('no-thumb');
      });
      b.appendChild(img);
    }
    b.addEventListener('click', (ev) => {
      ev.preventDefault();
      ev.stopPropagation();
      goToMediaIndex(idx);
    });
    strip.appendChild(b);
  });
  requestAnimationFrame(() => updateLightboxStripActive(true));
}

function updateLightboxStripActive(scroll) {
  const strip = dom.lightboxStrip;
  if (!strip) return;
  const active = strip.querySelector('.lightbox-thumb.active');
  if (!active) return;
  if (scroll) {
    const left = active.offsetLeft - (strip.clientWidth - active.offsetWidth) / 2;
    try { strip.scrollTo({ left: Math.max(0, left), behavior: 'smooth' }); } catch (e) { strip.scrollLeft = Math.max(0, left); }
  }
}

function goToMediaIndex(next) {
  const mv = state.mediaViewer;
  if (!mv) return;
  const idx = Math.max(0, Math.min(Number(next) || 0, mv.items.length - 1));
  if (idx === mv.index) return;
  resetLightboxSurface();
  mv.index = idx;
  renderMediaViewerItem();
}

function stepMedia(delta) {
  const mv = state.mediaViewer;
  if (!mv) return;
  goToMediaIndex(mv.index + delta);
}

function updateZoomUi() {
  if (dom.lightboxZoomBtn) {
    dom.lightboxZoomBtn.hidden = lbScale <= 1.001;
    dom.lightboxZoomBtn.textContent = trimScale(lbScale) + 'x';
  }
  if (dom.lightbox) dom.lightbox.classList.toggle('is-zoomed', lbScale > 1.001);
}

function clampMediaPan() {
  const img = dom.lightboxImg;
  if (!img) return;
  const maxX = Math.max(0, (img.offsetWidth * (lbScale - 1)) / 2);
  const maxY = Math.max(0, (img.offsetHeight * (lbScale - 1)) / 2);
  lbTx = Math.max(-maxX, Math.min(maxX, lbTx));
  lbTy = Math.max(-maxY, Math.min(maxY, lbTy));
}

function applyMediaTransform() {
  const img = dom.lightboxImg;
  if (!img) return;
  const has = lbScale !== 1 || lbTx !== 0 || lbTy !== 0;
  img.style.transform = has ? 'translate3d(' + lbTx.toFixed(2) + 'px, ' + lbTy.toFixed(2) + 'px, 0) scale(' + lbScale.toFixed(3) + ')' : '';
  updateZoomUi();
}

function setSlideTransform(x, y, scale, animate) {
  const el = dom.lightboxSlide;
  if (!el) return;
  el.style.transition = animate ? 'transform 190ms cubic-bezier(0.22, 0.61, 0.36, 1)' : 'none';
  el.style.transform = 'translate3d(' + x.toFixed(2) + 'px, ' + y.toFixed(2) + 'px, 0) scale(' + scale.toFixed(3) + ')';
}

function setLightboxBackdropAlpha(alpha) {
  if (!dom.lightbox) return;
  dom.lightbox.style.setProperty('--lb-alpha', String(Math.max(0, Math.min(1, alpha))));
}

function resetMediaTransform() {
  lbScale = 1;
  lbTx = 0;
  lbTy = 0;
  applyMediaTransform();
}

function toggleDoubleTapZoom(x, y) {
  const item = currentMediaItem();
  if (!item || item.isVideo) return;
  if (lbScale > 1.05) {
    resetMediaTransform();
    return;
  }
  const img = dom.lightboxImg;
  if (!img) return;
  const rect = img.getBoundingClientRect();
  const cx = x - (rect.left + rect.width / 2);
  const cy = y - (rect.top + rect.height / 2);
  lbScale = LB_DOUBLE_SCALE;
  lbTx = cx * (1 - lbScale);
  lbTy = cy * (1 - lbScale);
  clampMediaPan();
  applyMediaTransform();
}

function toggleLightboxChrome() {
  if (!dom.lightbox) return;
  dom.lightbox.classList.toggle('chrome-hidden');
}

function cycleLightboxRate() {
  if (!dom.lightboxVideo || dom.lightboxVideo.hidden) return;
  let idx = MEDIA_RATES.indexOf(dom.lightboxVideo.playbackRate);
  if (idx < 0) idx = MEDIA_RATES.indexOf(1);
  idx = (idx + 1) % MEDIA_RATES.length;
  const rate = MEDIA_RATES[idx];
  dom.lightboxVideo.playbackRate = rate;
  if (dom.lightboxRateBtn) dom.lightboxRateBtn.textContent = trimScale(rate) + 'x';
}

function lightboxGestureAllowed(target) {
  if (!state.mediaViewer || !target || !target.closest) return false;
  if (target.closest('button, a')) return false;
  // Never hijack the native <video> controls surface; swipe around the video
  // or on the backdrop instead.
  if (target.closest('video')) return false;
  return true;
}

function startLightboxPinch() {
  const pts = Array.from(lbPointers.values());
  if (pts.length < 2) return;
  const a = pts[0];
  const b = pts[1];
  lbGesture = {
    kind: 'pinch',
    startDist: Math.max(1, Math.hypot(a.x - b.x, a.y - b.y)),
    startScale: lbScale,
    startTx: lbTx,
    startTy: lbTy,
    startMid: { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 },
    moved: true
  };
  if (dom.lightboxSlide) dom.lightboxSlide.style.transform = '';
}

function onLightboxPointerDown(ev) {
  if (!lightboxGestureAllowed(ev.target)) return;
  if (ev.pointerType === 'mouse' && ev.button !== 0) return;
  lbPointers.set(ev.pointerId, { x: ev.clientX, y: ev.clientY });
  try { dom.lightboxStage.setPointerCapture(ev.pointerId); } catch (e) { /* ignore */ }
  if (!dom.lightbox) return;
  dom.lightbox.classList.add('dragging');
  if (lbPointers.size === 2) {
    startLightboxPinch();
    return;
  }
  if (lbPointers.size === 1) {
    lbGesture = {
      kind: 'single',
      startX: ev.clientX,
      startY: ev.clientY,
      startTime: Date.now(),
      startTx: lbTx,
      startTy: lbTy,
      startScale: lbScale,
      mode: '',
      moved: false
    };
  }
}

function onLightboxPointerMove(ev) {
  if (!lbPointers.has(ev.pointerId) || !lbGesture) return;
  lbPointers.set(ev.pointerId, { x: ev.clientX, y: ev.clientY });
  if (lbGesture.kind === 'pinch') {
    if (lbPointers.size < 2) return;
    const item = currentMediaItem();
    if (!item || item.isVideo) return;
    const pts = Array.from(lbPointers.values());
    const a = pts[0];
    const b = pts[1];
    const dist = Math.max(1, Math.hypot(a.x - b.x, a.y - b.y));
    const mid = { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 };
    const scale = Math.max(1, Math.min(LB_MAX_SCALE, lbGesture.startScale * (dist / lbGesture.startDist)));
    if (dom.lightboxSlide) {
      const rect = dom.lightboxSlide.getBoundingClientRect();
      const cx = rect.left + rect.width / 2;
      const cy = rect.top + rect.height / 2;
      const ratio = scale / lbGesture.startScale;
      lbTx = (mid.x - cx) - ratio * (lbGesture.startMid.x - cx - lbGesture.startTx);
      lbTy = (mid.y - cy) - ratio * (lbGesture.startMid.y - cy - lbGesture.startTy);
    }
    lbScale = scale;
    if (lbScale <= 1.001) { lbTx = 0; lbTy = 0; }
    else clampMediaPan();
    applyMediaTransform();
    if (ev.cancelable) ev.preventDefault();
    return;
  }
  if (lbGesture.kind !== 'single' || lbPointers.size !== 1) return;
  const dx = ev.clientX - lbGesture.startX;
  const dy = ev.clientY - lbGesture.startY;
  if (!lbGesture.mode) {
    if (lbScale > 1.001) {
      lbGesture.mode = 'pan';
    } else if (Math.abs(dx) > 8 && Math.abs(dx) >= Math.abs(dy)) {
      lbGesture.mode = 'swipe';
    } else if (dy > 8 && Math.abs(dy) > Math.abs(dx)) {
      lbGesture.mode = 'dismiss';
    } else if (dy < -8 && Math.abs(dy) > Math.abs(dx)) {
      lbGesture.mode = 'pullup';
    }
    if (lbGesture.mode) lbGesture.moved = true;
  }
  if (lbGesture.mode === 'pan') {
    lbTx = lbGesture.startTx + dx;
    lbTy = lbGesture.startTy + dy;
    clampMediaPan();
    applyMediaTransform();
    if (ev.cancelable) ev.preventDefault();
    return;
  }
  if (lbGesture.mode === 'swipe') {
    setSlideTransform(dx, 0, 1, false);
    if (ev.cancelable) ev.preventDefault();
    return;
  }
  if (lbGesture.mode === 'dismiss') {
    const progress = Math.min(1, Math.max(0, dy) / 520);
    setSlideTransform(dx * 0.25, Math.max(0, dy), 1 - progress * 0.22, false);
    setLightboxBackdropAlpha(1 - progress * 0.8);
    if (ev.cancelable) ev.preventDefault();
    return;
  }
  if (lbGesture.mode === 'pullup') {
    setSlideTransform(0, Math.max(0, dy) * 0.3, 1, false);
    if (ev.cancelable) ev.preventDefault();
  }
}

function handleLightboxTap(x, y) {
  const now = Date.now();
  if (now - lbLastTap.at < 300 && Math.hypot(x - lbLastTap.x, y - lbLastTap.y) < 34) {
    clearTimeout(lbTapTimer);
    lbTapTimer = null;
    lbLastTap = { at: 0, x: 0, y: 0 };
    toggleDoubleTapZoom(x, y);
    return;
  }
  lbLastTap = { at: now, x: x, y: y };
  clearTimeout(lbTapTimer);
  lbTapTimer = window.setTimeout(() => {
    lbTapTimer = null;
    toggleLightboxChrome();
  }, 300);
}

function onLightboxPointerUp(ev) {
  if (!lbPointers.has(ev.pointerId)) return;
  lbPointers.delete(ev.pointerId);
  if (dom.lightbox) dom.lightbox.classList.remove('dragging');
  if (!lbGesture) return;
  if (lbGesture.kind === 'pinch') {
    if (lbPointers.size >= 2) return;
    if (lbPointers.size === 1) {
      const p = Array.from(lbPointers.values())[0];
      lbGesture = {
        kind: 'single',
        startX: p.x,
        startY: p.y,
        startTime: Date.now(),
        startTx: lbTx,
        startTy: lbTy,
        startScale: lbScale,
        mode: '',
        moved: true
      };
    } else {
      lbGesture = null;
    }
    return;
  }
  if (lbGesture.kind !== 'single') return;
  const g = lbGesture;
  lbGesture = null;
  if (!g.moved) {
    handleLightboxTap(ev.clientX, ev.clientY);
    return;
  }
  if (g.mode === 'pan') {
    clampMediaPan();
    applyMediaTransform();
    return;
  }
  if (g.mode === 'swipe') {
    const dx = ev.clientX - g.startX;
    const dt = Math.max(1, Date.now() - g.startTime);
    const velocity = Math.abs(dx) / dt;
    const mv = state.mediaViewer;
    if (mv && mv.items.length > 1 && (Math.abs(dx) > 60 || velocity > 0.55)) {
      const target = mv.index + (dx < 0 ? 1 : -1);
      if (target >= 0 && target < mv.items.length) {
        setSlideTransform(dx < 0 ? -window.innerWidth * 0.5 : window.innerWidth * 0.5, 0, 0.98, true);
        window.setTimeout(() => {
          if (!state.mediaViewer) return;
          goToMediaIndex(target);
          setSlideTransform(0, 0, 1, false);
        }, 110);
        return;
      }
    }
    setSlideTransform(0, 0, 1, true);
    return;
  }
  if (g.mode === 'dismiss') {
    const dy = ev.clientY - g.startY;
    if (dy > 95) {
      closeLightbox();
      return;
    }
    setSlideTransform(0, 0, 1, true);
    setLightboxBackdropAlpha(1);
    return;
  }
  setSlideTransform(0, 0, 1, true);
  setLightboxBackdropAlpha(1);
}

function fileExtLabel(ext) {
  const value = String(ext || '').replace(/^\./, '').toUpperCase();
  return value ? value.slice(0, 4) : 'FILE';
}

function buildCodeViewer(content, start, end, ext) {
  const wrap = mk('div', 'code-viewer');
  const lines = String(content === undefined || content === null ? '' : content).split('\n');
  let firstHl = null;
  lines.forEach((line, idx) => {
    const no = idx + 1;
    const row = mk('div', 'code-row');
    if (start && no >= start && no <= end) {
      row.classList.add('hl');
      if (!firstHl) firstHl = row;
    }
    const ln = mk('span', 'code-ln', String(no));
    const lc = mk('span', 'code-lc');
    lc.textContent = line.length ? line : ' ';
    row.appendChild(ln);
    row.appendChild(lc);
    wrap.appendChild(row);
  });
  if (!lines.length) {
    const row = mk('div', 'code-row');
    row.appendChild(mk('span', 'code-ln', '1'));
    row.appendChild(mk('span', 'code-lc', ' '));
    wrap.appendChild(row);
  }
  if (firstHl) {
    requestAnimationFrame(() => {
      try {
        const body = dom.filePreviewBody;
        if (body) body.scrollTop = Math.max(0, firstHl.offsetTop - 64);
      } catch (e) { /* ignore */ }
    });
  }
  return wrap;
}

function renderFilePreview() {
  const cur = state.filePreview;
  if (!cur || !cur.data || !dom.filePreviewBody) return;
  const d = cur.data;
  const range = cur.start ? ':L' + cur.start + (cur.end && cur.end !== cur.start ? '-L' + cur.end : '') : '';
  dom.filePreviewName.textContent = d.name || baseName(cur.path || '');
  dom.filePreviewPath.textContent = (d.path || cur.path || '') + range + ' · ' + humanSize(d.size) + (d.truncated ? ' · 已截断' : '');
  dom.filePreviewModeBtn.hidden = !(d.isMarkdown && d.isText);
  dom.filePreviewModeBtn.textContent = cur.mode === 'source' ? '预览' : '源码';
  dom.filePreviewCopyBtn.hidden = !(d.isText || d.isImage || d.isVideo || d.isAudio);
  dom.filePreviewDownloadBtn.href = fileRawURL(cur.path, true);
  dom.filePreviewDownloadBtn.setAttribute('download', d.name || baseName(cur.path));
  dom.filePreviewBody.innerHTML = '';

  if (d.isImage) {
    const card = mk('div', 'preview-image');
    const img = mk('img');
    img.dataset.lightboxPath = d.path || cur.path;
    img.dataset.fileName = d.name || baseName(cur.path);
    img.alt = d.name || '';
    img.src = fileRawURL(d.path || cur.path);
    card.appendChild(img);
    card.appendChild(mk('div', 'preview-hint', '点击图片查看大图 · ' + humanSize(d.size)));
    const full = mk('button', 'preview-full-btn', '全屏查看');
    full.type = 'button';
    full.dataset.lightboxPath = d.path || cur.path;
    full.dataset.fileName = d.name || baseName(cur.path);
    card.appendChild(full);
    dom.filePreviewBody.appendChild(card);
    return;
  }

  if (d.isVideo) {
    const card = mk('div', 'preview-video');
    const video = mk('video');
    video.controls = true;
    video.playsInline = true;
    video.preload = 'metadata';
    video.src = fileRawURL(d.path || cur.path);
    const fallback = mk('div', 'file-note', '当前浏览器可能不支持该视频编码，可点击右上角下载');
    fallback.hidden = true;
    video.addEventListener('error', () => {
      video.hidden = true;
      fallback.hidden = false;
    });
    card.appendChild(video);
    card.appendChild(mk('div', 'preview-hint',
      humanSize(d.size) + ' · ' + String(d.ext || '').replace(/^\./, '').toUpperCase() + ' 视频'));
    const full = mk('button', 'preview-full-btn', '全屏查看');
    full.type = 'button';
    full.dataset.mediaPath = d.path || cur.path;
    full.dataset.fileName = d.name || baseName(cur.path);
    full.addEventListener('click', () => {
      try { video.pause(); } catch (e) { /* ignore */ }
    });
    card.appendChild(full);
    card.appendChild(fallback);
    dom.filePreviewBody.appendChild(card);
    return;
  }

  if (d.isAudio) {
    const card = mk('div', 'preview-audio');
    const audio = mk('audio');
    audio.controls = true;
    audio.preload = 'metadata';
    audio.src = fileRawURL(d.path || cur.path);
    card.appendChild(audio);
    card.appendChild(mk('div', 'preview-hint',
      (d.name || baseName(cur.path)) + ' · ' + humanSize(d.size)));
    dom.filePreviewBody.appendChild(card);
    return;
  }

  if (d.isText && d.isMarkdown && cur.mode !== 'source') {
    const wrap = mk('div', 'file-markdown md');
    wrap.innerHTML = renderMarkdown(d.content || '');
    decorateRendered(wrap);
    dom.filePreviewBody.appendChild(wrap);
    if (d.truncated) dom.filePreviewBody.appendChild(mk('div', 'file-note', '文件较大，仅显示前 512 KiB。'));
    return;
  }

  if (d.isText) {
    if (d.truncated) dom.filePreviewBody.appendChild(mk('div', 'file-note', '文件较大，仅显示前 512 KiB。'));
    dom.filePreviewBody.appendChild(buildCodeViewer(d.content || '', cur.start, cur.end, d.ext));
    return;
  }

  const box = mk('div', 'file-binary');
  box.appendChild(mk('div', 'file-binary-icon', fileExtLabel(d.ext)));
  box.appendChild(mk('div', 'file-binary-name', d.name || baseName(cur.path)));
  box.appendChild(mk('div', 'file-binary-meta', humanSize(d.size) + ' · 二进制文件，无法内联预览'));
  const dl = mk('a', 'btn primary sm', '下载文件');
  dl.href = fileRawURL(cur.path, true);
  dl.setAttribute('download', d.name || baseName(cur.path));
  box.appendChild(dl);
  dom.filePreviewBody.appendChild(box);
}

async function openFilePreview(path, opts) {
  const p = String(path || '');
  if (!p) return;
  const o = opts || {};
  const start = Number(o.lineStart || 0) || 0;
  const end = Number(o.lineEnd || start) || start;
  state.filePreview = { kind: 'file', path: p, start: start, end: end, mode: 'preview', data: null };
  const wasHidden = dom.filePreviewModal.hidden;
  dom.filePreviewModal.hidden = false;
  if (wasHidden) pushOverlayHistory('filePreview');
  dom.filePreviewName.textContent = o.name || baseName(p);
  dom.filePreviewPath.textContent = p;
  dom.filePreviewModeBtn.hidden = true;
  dom.filePreviewCopyBtn.hidden = true;
  dom.filePreviewDownloadBtn.href = fileRawURL(p, true);
  dom.filePreviewDownloadBtn.setAttribute('download', o.name || baseName(p));
  dom.filePreviewBody.innerHTML = '<div class="file-loading">加载预览…</div>';
  let data;
  try {
    data = await api('/api/files/preview?path=' + encodeURIComponent(p));
  } catch (e) {
    if (!state.filePreview || state.filePreview.path !== p) return;
    dom.filePreviewBody.innerHTML = '';
    dom.filePreviewBody.appendChild(mk('div', 'file-error', (e && e.status === 403) ? '无权访问该文件' : '无法预览：' + (e && e.message ? e.message : '未知错误')));
    const dl = mk('a', 'btn primary sm', '下载文件');
    dl.href = fileRawURL(p, true);
    dl.setAttribute('download', baseName(p));
    dom.filePreviewBody.appendChild(dl);
    return;
  }
  if (!state.filePreview || state.filePreview.path !== p) return;
  state.filePreview.data = data;
  renderFilePreview();
}

function closeFilePreview(opts) {
  if (!dom.filePreviewModal || dom.filePreviewModal.hidden) return;
  if (dom.filePreviewBody) {
    dom.filePreviewBody.querySelectorAll('video,audio').forEach((media) => {
      try { media.pause(); } catch (e) { /* ignore */ }
      media.removeAttribute('src');
      try { media.load(); } catch (e) { /* ignore */ }
    });
  }
  dom.filePreviewModal.hidden = true;
  dom.filePreviewBody.innerHTML = '';
  state.filePreview = null;
  popOverlayHistoryIfMatching('filePreview', opts);
}

function toggleFilePreviewMode() {
  const cur = state.filePreview;
  if (!cur || !cur.data || !cur.data.isMarkdown) return;
  cur.mode = cur.mode === 'source' ? 'preview' : 'source';
  renderFilePreview();
  dom.filePreviewBody.scrollTop = 0;
}

function copyFilePreview() {
  const cur = state.filePreview;
  if (!cur) return;
  if (cur.kind === 'diff') {
    copyText((cur.data && cur.data.diff) || '');
    return;
  }
  if (cur.data && cur.data.isText) copyText(cur.data.content || '');
  else copyText(cur.path || '');
}

function filesStartDir() {
  return (state.session && state.session.cwd) || state.newCwd || state.filesRoot || '';
}

function applyFilesTabUi(tab) {
  const git = tab === 'git';
  if (dom.filesTabFiles) {
    dom.filesTabFiles.classList.toggle('active', !git);
    dom.filesTabFiles.setAttribute('aria-selected', git ? 'false' : 'true');
  }
  if (dom.filesTabGit) {
    dom.filesTabGit.classList.toggle('active', git);
    dom.filesTabGit.setAttribute('aria-selected', git ? 'true' : 'false');
  }
  if (dom.filesNav) dom.filesNav.hidden = git;
  if (dom.filesToolbar) dom.filesToolbar.hidden = git;
  if (dom.filesList) dom.filesList.hidden = git;
  if (dom.gitView) dom.gitView.hidden = !git;
}

function setFilesTab(tab) {
  const wanted = tab === 'git' ? 'git' : 'files';
  const changed = state.filesTab !== wanted;
  state.filesTab = wanted;
  applyFilesTabUi(wanted);
  if (wanted === 'git') {
    loadGitStatus(state.filesDir || filesStartDir() || state.filesRoot).catch(() => {});
  } else if (changed || !state.filesDir) {
    loadFilesDir(state.filesDir || filesStartDir() || state.filesRoot).catch(() => {});
  }
}

async function openFilesSheet(dir, tab) {
  if (!dom.filesSheet) return;
  const wanted = tab === 'git' ? 'git' : 'files';
  state.filesTab = wanted;
  const wasHidden = dom.filesSheet.hidden;
  dom.filesSheet.hidden = false;
  if (wasHidden) pushOverlayHistory('filesSheet');
  applyFilesTabUi(wanted);
  if (wanted === 'git') {
    dom.gitSummary.innerHTML = '';
    dom.gitList.innerHTML = '<div class="file-loading">加载 Git 改动…</div>';
  } else {
    dom.filesList.innerHTML = '<div class="file-loading">加载工作区…</div>';
  }
  try {
    if (!state.filesRoot) {
      const rootData = await api('/api/files/tree');
      state.filesRoot = ((rootData && rootData.dir) || '').replace(/\/+$/, '') || '/';
    }
    if (dir) state.filesDir = dir;
    if (wanted === 'git') {
      await loadGitStatus(dir || state.filesDir || filesStartDir() || state.filesRoot);
    } else {
      await loadFilesDir(dir || state.filesDir || filesStartDir() || state.filesRoot);
    }
  } catch (e) {
    if (wanted === 'git') {
      dom.gitList.innerHTML = '';
      dom.gitList.appendChild(mk('div', 'git-error', '无法打开 Git 视图：' + (e && e.message ? e.message : '未知错误')));
    } else {
      dom.filesList.innerHTML = '';
      dom.filesList.appendChild(mk('div', 'file-error', '无法打开工作区：' + (e && e.message ? e.message : '未知错误')));
    }
  }
}

function closeFilesSheet(opts) {
  if (!dom.filesSheet || dom.filesSheet.hidden) return;
  dom.filesSheet.hidden = true;
  state.filesEntries = [];
  dom.filesList.innerHTML = '';
  dom.gitSummary.innerHTML = '';
  dom.gitList.innerHTML = '';
  popOverlayHistoryIfMatching('filesSheet', opts);
}

function gitStatusClass(status, untracked) {
  const st = String(status || '').toUpperCase();
  if (untracked || st === '?') return 'a';
  if (st === 'D') return 'd';
  if (st === 'M') return 'm';
  if (st === 'A') return 'a';
  if (st === 'R' || st === 'C') return 'r';
  return '';
}

function renderGitStatus(data) {
  if (!dom.gitSummary || !dom.gitList) return;
  dom.gitSummary.innerHTML = '';
  dom.gitList.innerHTML = '';
  if (!data || !data.isRepo) {
    dom.gitList.appendChild(mk('div', 'git-empty', '该目录不是 Git 仓库，或暂时无法读取版本信息。'));
    return;
  }
  const branch = String(data.branch || 'detached');
  const files = Array.isArray(data.files) ? data.files : [];
  const branchEl = mk('span', 'git-branch');
  branchEl.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="6" cy="6" r="2.4"/><circle cx="6" cy="18" r="2.4"/><circle cx="18" cy="8" r="2.4"/><path d="M6 8.4v7.2M8.4 6h4a3 3 0 0 1 3 3v6.4"/></svg>';
  branchEl.appendChild(mk('span', null, branch));
  dom.gitSummary.appendChild(branchEl);
  dom.gitSummary.appendChild(mk('span', 'git-count', files.length ? files.length + ' 个变更文件' : '工作区干净'));
  if (!files.length) {
    dom.gitList.appendChild(mk('div', 'git-empty', '工作区干净，无未提交改动。'));
    return;
  }
  files.forEach((file) => {
    const path = String(file.path || '');
    const status = String(file.status || (file.untracked ? '?' : 'M'));
    const cls = gitStatusClass(status, !!file.untracked);
    const row = mk('button', 'git-row');
    row.type = 'button';
    row.appendChild(mk('span', 'git-badge' + (cls ? ' ' + cls : ''), status));
    const main = mk('span', 'git-main');
    main.appendChild(mk('span', 'git-path', path));
    const stats = mk('span', 'git-stats');
    stats.appendChild(mk('span', 'git-add', '+' + String(Number(file.added) || 0)));
    stats.appendChild(mk('span', 'git-del', '-' + String(Number(file.deleted) || 0)));
    main.appendChild(stats);
    row.appendChild(main);
    row.appendChild(mk('span', 'file-chevron', '›'));
    row.addEventListener('click', () => { openGitDiff(file, state.gitDir); });
    dom.gitList.appendChild(row);
  });
}

async function loadGitStatus(dir) {
  const target = dir || state.filesDir || filesStartDir() || state.filesRoot || '';
  state.gitDir = target;
  if (dom.gitList) dom.gitList.innerHTML = '<div class="file-loading">加载 Git 改动…</div>';
  if (dom.gitSummary) dom.gitSummary.innerHTML = '';
  try {
    const data = await api('/api/files/git?dir=' + encodeURIComponent(target));
    if (state.filesTab !== 'git' || !dom.filesSheet || dom.filesSheet.hidden) return;
    state.gitData = data;
    renderGitStatus(data);
  } catch (e) {
    if (state.filesTab !== 'git') return;
    dom.gitList.innerHTML = '';
    dom.gitList.appendChild(mk('div', 'git-error', '读取 Git 状态失败：' + (e && e.message ? e.message : '未知错误')));
  }
}

async function openGitDiff(file, dir) {
  const rel = String((file && file.path) || '');
  if (!rel) return;
  const targetDir = dir || state.gitDir || state.filesDir || filesStartDir() || '';
  const full = String((file && file.fullPath) || '');
  state.filePreview = { kind: 'diff', path: full || rel, rel: rel, dir: targetDir, data: null };
  const wasHidden = dom.filePreviewModal.hidden;
  dom.filePreviewModal.hidden = false;
  if (wasHidden) pushOverlayHistory('filePreview');
  dom.filePreviewName.textContent = baseName(rel);
  dom.filePreviewPath.textContent = rel + ' · Diff';
  dom.filePreviewModeBtn.hidden = true;
  dom.filePreviewCopyBtn.hidden = false;
  dom.filePreviewDownloadBtn.href = fileRawURL(full || joinFsPath(targetDir, rel), true);
  dom.filePreviewDownloadBtn.setAttribute('download', baseName(rel));
  dom.filePreviewBody.innerHTML = '<div class="file-loading">加载 Diff…</div>';
  try {
    const q = new URLSearchParams();
    q.set('dir', targetDir || '');
    q.set('path', rel);
    const data = await api('/api/files/git?' + q.toString());
    if (!state.filePreview || state.filePreview.kind !== 'diff' || state.filePreview.rel !== rel) return;
    state.filePreview.data = data;
    renderDiffPreview(data);
  } catch (e) {
    if (!state.filePreview || state.filePreview.kind !== 'diff') return;
    dom.filePreviewBody.innerHTML = '';
    dom.filePreviewBody.appendChild(mk('div', 'file-error', (e && e.status === 403) ? '无权查看该文件改动' : '无法读取 Diff：' + (e && e.message ? e.message : '未知错误')));
  }
}

function renderDiffPreview(data) {
  const d = data || {};
  const cur = state.filePreview || {};
  const rel = String(d.path || cur.rel || '');
  dom.filePreviewName.textContent = baseName(rel);
  dom.filePreviewPath.textContent = rel + ' · ' + String(d.status || 'Diff') + (d.truncated ? ' · 已截断' : '');
  dom.filePreviewModeBtn.hidden = true;
  dom.filePreviewCopyBtn.hidden = false;
  dom.filePreviewDownloadBtn.href = fileRawURL(d.fullPath || cur.path || rel, true);
  dom.filePreviewDownloadBtn.setAttribute('download', baseName(rel));
  dom.filePreviewBody.innerHTML = '';
  const diff = String(d.diff || '');
  if (!diff.trim()) {
    dom.filePreviewBody.appendChild(mk('div', 'diff-empty', '该文件没有可显示的差异内容。'));
    return;
  }
  const wrap = mk('div', 'diff-view');
  for (const rawLine of diff.split('\n')) {
    const line = rawLine.replace(/\r$/, '');
    let cls = '';
    let sign = ' ';
    let text = line;
    if (/^(diff --git|index |\+\+\+|^--- |new file|deleted file|similarity|rename |old mode|new mode)/.test(line)) {
      cls = 'file';
    } else if (/^@@/.test(line)) {
      cls = 'hunk';
    } else if (/^\+/.test(line)) {
      cls = 'add';
      sign = '+';
      text = line.slice(1);
    } else if (/^-/.test(line)) {
      cls = 'del';
      sign = '-';
      text = line.slice(1);
    }
    const row = mk('div', 'diff-line' + (cls ? ' ' + cls : ''));
    row.appendChild(mk('span', 'diff-sign', sign));
    row.appendChild(mk('span', 'diff-text', text));
    wrap.appendChild(row);
  }
  dom.filePreviewBody.appendChild(wrap);
  if (d.truncated) dom.filePreviewBody.appendChild(mk('div', 'file-note', 'Diff 较大，仅显示前 256 KiB。'));
}

async function loadFilesDir(dir) {
  let data;
  try {
    const q = new URLSearchParams();
    if (dir) q.set('dir', dir);
    data = await api('/api/files/tree?' + q.toString());
  } catch (e) {
    toast('读取目录失败：' + (e && e.message ? e.message : '未知错误'), 'error');
    return;
  }
  if (!dom.filesSheet || dom.filesSheet.hidden) return;
  state.filesDir = (data && data.dir) || dir || '';
  state.filesParent = (data && data.parent) || '';
  if (dom.filesDirLabel) dom.filesDirLabel.textContent = state.filesDir;
  renderFilesCrumbs();
  renderFilesList((data && data.entries) || []);
}

// renderFilesCrumbs always builds from the true filesystem root so users can
// tap '/' and reach the host root even when the API default is /root.
function renderFilesCrumbs() {
  if (!dom.filesCrumbs) return;
  const current = String(state.filesDir || '/');
  dom.filesCrumbs.innerHTML = '';
  const rootBtn = mk('button', 'crumb', '/');
  rootBtn.type = 'button';
  rootBtn.addEventListener('click', () => { loadFilesDir('/').catch(() => {}); });
  dom.filesCrumbs.appendChild(rootBtn);
  let acc = '';
  current.split('/').filter(Boolean).forEach((seg) => {
    acc = acc + '/' + seg;
    const b = mk('button', 'crumb', seg);
    b.type = 'button';
    const target = acc;
    b.addEventListener('click', () => { loadFilesDir(target).catch(() => {}); });
    dom.filesCrumbs.appendChild(b);
  });
  try { dom.filesCrumbs.scrollLeft = dom.filesCrumbs.scrollWidth; } catch (e) { /* ignore */ }
}

function entryIsMedia(ent) {
  return !!(ent && (ent.isImage || ent.isVideo));
}

function compareNames(a, b) {
  return String(a.name || '').localeCompare(String(b.name || ''), undefined, { numeric: true, sensitivity: 'base' });
}

function sortDirEntries(dirs) {
  return dirs.slice().sort(compareNames);
}

function sortFileEntries(files, sort) {
  const list = files.slice();
  if (sort === 'time') {
    list.sort((a, b) => (Date.parse(b.modifiedAt) || 0) - (Date.parse(a.modifiedAt) || 0) || compareNames(a, b));
  } else if (sort === 'size') {
    list.sort((a, b) => (Number(b.size) || 0) - (Number(a.size) || 0) || compareNames(a, b));
  } else {
    list.sort(compareNames);
  }
  return list;
}

function filteredSortedFiles() {
  const entries = Array.isArray(state.filesEntries) ? state.filesEntries : [];
  const filter = state.filesFilter || 'all';
  let dirs = sortDirEntries(entries.filter((e) => e && e.isDir));
  let files = entries.filter((e) => e && !e.isDir);
  if (filter === 'media') files = files.filter(entryIsMedia);
  else if (filter === 'dirs') files = [];
  else files = files.filter(Boolean);
  if (filter === 'media') dirs = [];
  return { dirs: dirs, files: sortFileEntries(files, state.filesSort || 'name') };
}

function entryMediaItem(ent) {
  return { path: ent.path, name: ent.name, isVideo: !!ent.isVideo, size: Number(ent.size) || 0 };
}

function currentMediaItems() {
  if (state.filesFilter === 'dirs') return [];
  const list = filteredSortedFiles().files.filter(entryIsMedia);
  return list.map(entryMediaItem);
}

function openEntryMedia(ent) {
  const items = currentMediaItems();
  let idx = items.findIndex((item) => item.path === ent.path);
  if (idx < 0) {
    items.push(entryMediaItem(ent));
    idx = items.length - 1;
  }
  openMediaViewer(items, idx);
}

function updateFilesToolbar() {
  if (dom.filesToolbar) {
    dom.filesToolbar.querySelectorAll('[data-files-filter]').forEach((btn) => {
      btn.classList.toggle('active', btn.dataset.filesFilter === (state.filesFilter || 'all'));
    });
  }
  if (dom.filesSortBtn) {
    dom.filesSortBtn.textContent = state.filesSort === 'time' ? '最新' : (state.filesSort === 'size' ? '大小' : '名称');
  }
  if (dom.filesViewLabel) dom.filesViewLabel.textContent = state.filesView === 'grid' ? '列表' : '网格';
  if (dom.filesViewBtn) {
    const icon = dom.filesViewBtn.querySelector('.files-view-icon');
    if (icon) {
      icon.innerHTML = state.filesView === 'grid'
        ? '<svg viewBox="0 0 24 24"><path d="M8 6h12M8 12h12M8 18h12"/><circle cx="4.5" cy="6" r="1.1" fill="currentColor" stroke="none"/><circle cx="4.5" cy="12" r="1.1" fill="currentColor" stroke="none"/><circle cx="4.5" cy="18" r="1.1" fill="currentColor" stroke="none"/></svg>'
        : '<svg viewBox="0 0 24 24"><rect x="4" y="4" width="6.5" height="6.5" rx="1.4"/><rect x="13.5" y="4" width="6.5" height="6.5" rx="1.4"/><rect x="4" y="13.5" width="6.5" height="6.5" rx="1.4"/><rect x="13.5" y="13.5" width="6.5" height="6.5" rx="1.4"/></svg>';
    }
  }
}

function renderFilesList(entries) {
  state.filesEntries = Array.isArray(entries) ? entries.slice() : [];
  renderFiles();
}

function renderFiles() {
  if (!dom.filesList) return;
  const view = state.filesView === 'grid' ? 'grid' : 'list';
  dom.filesList.classList.toggle('grid-mode', view === 'grid');
  dom.filesList.innerHTML = '';
  if (dom.filesUpBtn) dom.filesUpBtn.disabled = !state.filesParent;
  updateFilesToolbar();
  const groups = filteredSortedFiles();
  if (state.filesFilter === 'media' && !groups.files.length) {
    dom.filesList.appendChild(mk('div', 'sheet-note', '当前目录没有图片或视频'));
    return;
  }
  if (state.filesFilter === 'dirs' && !groups.dirs.length) {
    dom.filesList.appendChild(mk('div', 'sheet-note', '当前目录没有子目录。'));
    return;
  }
  if (!groups.dirs.length && !groups.files.length) {
    dom.filesList.appendChild(mk('div', 'sheet-note', '这个目录是空的。'));
    return;
  }
  if (view === 'grid') renderFilesGrid(groups.dirs, groups.files);
  else renderFilesRows(groups.dirs, groups.files);
}

function thumbFallback(wrap, kind, label) {
  if (!wrap) return;
  wrap.innerHTML = '';
  wrap.classList.add('is-fallback');
  wrap.appendChild(kind === 'video'
    ? svg(ICONS.video, 'file-thumb-icon')
    : mk('span', 'file-thumb-icon', '🖼'));
  if (label) wrap.setAttribute('title', label);
}

function attachListThumb(img, ent, wrap) {
  img.loading = 'lazy';
  img.decoding = 'async';
  img.alt = '';
  img.src = fileThumbURL(ent.path, 120);
  let retried = false;
  img.addEventListener('error', () => {
    if (ent.isVideo) {
      thumbFallback(wrap, 'video', ent.name);
      return;
    }
    if (!retried) {
      retried = true;
      img.src = fileRawURL(ent.path);
      return;
    }
    thumbFallback(wrap, 'image', ent.name);
  });
}

function renderFilesRows(dirs, files) {
  const all = dirs.concat(files);
  if (!all.length) {
    dom.filesList.appendChild(mk('div', 'sheet-note', '这个目录是空的。'));
    return;
  }
  all.forEach((ent) => {
    const row = mk('button', 'file-row' + (ent.isDir ? ' dir' : ''));
    row.type = 'button';
    if (entryIsMedia(ent)) {
      const wrap = mk('span', 'file-thumb-wrap');
      const img = mk('img', 'file-thumb');
      attachListThumb(img, ent, wrap);
      wrap.appendChild(img);
      if (ent.isVideo) wrap.appendChild(mk('span', 'file-thumb-badge', '▶'));
      row.appendChild(wrap);
    } else {
      if (ent.isDir) row.appendChild(svg(ICONS.folder, 'file-icon'));
      else if (ent.isAudio) row.appendChild(svg(ICONS.audio, 'file-icon'));
      else row.appendChild(mk('span', 'file-icon', fileExtLabel(ent.ext)));
    }
    const main = mk('span', 'file-main');
    main.appendChild(mk('span', 'file-name', ent.name || ''));
    const bits = [];
    if (ent.isDir) bits.push('文件夹');
    else {
      bits.push(humanSize(ent.size));
      if (ent.isImage) bits.push('图片');
      else if (ent.isVideo) bits.push('视频');
      else if (ent.isAudio) bits.push('音频');
    }
    if (ent.modifiedAt) bits.push(formatWhen(ent.modifiedAt));
    main.appendChild(mk('span', 'file-meta', bits.filter(Boolean).join(' · ')));
    row.appendChild(main);
    if (ent.isDir) row.appendChild(mk('span', 'file-chevron', '›'));
    row.addEventListener('click', () => {
      if (ent.isDir) { loadFilesDir(ent.path).catch(() => {}); return; }
      if (entryIsMedia(ent)) { openEntryMedia(ent); return; }
      openFilePreview(ent.path, { name: ent.name });
    });
    dom.filesList.appendChild(row);
  });
}

function mediaTileBadge(ent) {
  const ext = String(ent.ext || ('.' + String(ent.name || '').split('.').pop())).replace(/^\./, '').toUpperCase();
  return mk('span', 'media-tile-badge', '▶' + (ext ? ' ' + ext.slice(0, 4) : ''));
}

function renderFilesGrid(dirs, files) {
  if (state.filesFilter !== 'media' && dirs.length) {
    const strip = mk('div', 'grid-dirs');
    dirs.forEach((ent) => {
      const chip = mk('button', 'grid-dir-chip');
      chip.type = 'button';
      chip.appendChild(svg(ICONS.folder, 'grid-dir-icon'));
      chip.appendChild(mk('span', 'grid-dir-name', ent.name || ''));
      chip.addEventListener('click', () => { loadFilesDir(ent.path).catch(() => {}); });
      strip.appendChild(chip);
    });
    dom.filesList.appendChild(strip);
  }
  if (!files.length) return;
  const grid = mk('div', 'grid-media');
  files.forEach((ent) => {
    if (entryIsMedia(ent)) grid.appendChild(buildMediaTile(ent));
    else grid.appendChild(buildFileTile(ent));
  });
  dom.filesList.appendChild(grid);
}

function buildMediaTile(ent) {
  const tile = mk('button', 'media-tile ' + (ent.isVideo ? 'is-video' : 'is-image'));
  tile.type = 'button';
  tile.setAttribute('aria-label', ent.name || '');
  const img = mk('img');
  img.loading = 'lazy';
  img.decoding = 'async';
  img.alt = '';
  img.src = fileThumbURL(ent.path, 360);
  let retried = false;
  img.addEventListener('error', () => {
    if (ent.isVideo) {
      img.remove();
      tile.classList.add('is-fallback');
      const ph = mk('div', 'media-tile-fallback');
      ph.appendChild(svg(ICONS.video, 'media-tile-fallback-icon'));
      ph.appendChild(mk('span', 'media-tile-fallback-name', ent.name || '视频'));
      tile.appendChild(ph);
      return;
    }
    if (!retried) {
      retried = true;
      img.src = fileRawURL(ent.path);
      return;
    }
    img.remove();
    tile.classList.add('is-fallback');
    const ph = mk('div', 'media-tile-fallback');
    ph.appendChild(mk('span', 'media-tile-fallback-icon', '🖼'));
    ph.appendChild(mk('span', 'media-tile-fallback-name', ent.name || '图片'));
    tile.appendChild(ph);
  });
  tile.appendChild(img);
  if (ent.isVideo) tile.appendChild(mediaTileBadge(ent));
  tile.addEventListener('click', () => openEntryMedia(ent));
  return tile;
}

function buildFileTile(ent) {
  const tile = mk('button', 'media-tile media-tile-file');
  tile.type = 'button';
  tile.setAttribute('aria-label', ent.name || '');
  const ext = String(ent.ext || ('.' + String(ent.name || '').split('.').pop())).replace(/^\./, '').toUpperCase();
  tile.appendChild(mk('span', 'media-tile-ext', ext ? ext.slice(0, 4) : 'FILE'));
  tile.appendChild(mk('span', 'media-tile-name', ent.name || ''));
  tile.appendChild(mk('span', 'media-tile-size', humanSize(ent.size)));
  tile.addEventListener('click', () => openFilePreview(ent.path, { name: ent.name }));
  return tile;
}

function openMediaFromElement(el, fallbackVideo) {
  const path = String(el.getAttribute('data-media-path') || el.getAttribute('data-lightbox-path') || el.getAttribute('data-file-path') || '');
  if (!path) return;
  const name = el.getAttribute('data-file-name') || baseName(path);
  const scope = el.closest('.msg, .msg-assistant, .msg-user');
  if (scope) {
    const items = collectMessageMedia(scope);
    let idx = items.findIndex((item) => item.path === path);
    if (idx < 0) {
      items.push(normalizeMediaItem({ path: path, name: name, isVideo: fallbackVideo }));
      idx = items.length - 1;
    }
    openMediaViewer(items, idx);
    return;
  }
  openMediaViewer([{ path: path, name: name, isVideo: fallbackVideo }], 0);
}

function bindMediaEvents() {
  document.addEventListener('click', (e) => {
    const target = e.target;
    if (!target || !target.closest) return;
    // Native video controls must never trigger a viewer on plain taps.
    if (target.closest('video') && !target.closest('button')) return;
    const lb = target.closest('[data-lightbox-path]');
    if (lb) {
      e.preventDefault();
      const path = lb.getAttribute('data-lightbox-path') || '';
      openMediaFromElement(lb, VIDEO_EXT_RE.test(path.split('?')[0]));
      return;
    }
    const mp = target.closest('[data-media-path]');
    if (mp) {
      // Let real download links inside inline video cards keep their behavior.
      if (target.closest('a') && mp.tagName !== 'A') return;
      e.preventDefault();
      const inline = mp.querySelector ? mp.querySelector('video') : null;
      if (inline) { try { inline.pause(); } catch (err) { /* ignore */ } }
      openMediaFromElement(mp, true);
      return;
    }
    const fp = target.closest('[data-file-path]');
    if (fp) {
      e.preventDefault();
      const path = fp.getAttribute('data-file-path') || '';
      if (IMAGE_EXT_RE.test(path) || VIDEO_EXT_RE.test(path)) {
        openMediaFromElement(fp, VIDEO_EXT_RE.test(path));
        return;
      }
      const start = Number(fp.dataset.lineStart || 0) || 0;
      const end = Number(fp.dataset.lineEnd || start) || start;
      openFilePreview(path, {
        lineStart: start,
        lineEnd: end,
        name: fp.getAttribute('data-file-name') || ''
      });
    }
  });
  document.addEventListener('error', (e) => {
    const t = e.target;
    if (!t || t.tagName !== 'IMG') return;
    if (t.classList.contains('md-img') || t.classList.contains('gallery-img')) t.remove();
  }, true);
}

/* ------------------------------------------------------------------ */
/* overlays / plumbing                                                 */
/* ------------------------------------------------------------------ */

function startNewChat() {
  if (window.__grockStudio) window.__grockStudio.close();
  if (isMobileNav()) enterMobileDetail();
  state.companionMode = false;
  applyCompanionModeUI();
  saveCurrentDraft();
  closeWS();
  state.sessionId = null;
  state.session = null;
  state.lastSeq = 0;
  state.busy = false;
  state.attachments = [];
  state.streamBubbles = { text: null, thought: null };
  state.toolCards.clear();
  state.permCards.clear();
  state.pendingPerms.clear();
  state.authoritativeStatus = '';
  state.pendingPrompt = null;
  state.queueItems = [];
  state.queuePaused = false;
  state.queueEditingId = null;
  renderQueueTray();
  state.contextUsage = null;
  state.historySessionId = '';
  state.historyOldestSeq = 0;
  state.historyHasMore = false;
  state.historyLoading = false;
  state.filesDir = '';
  state.gitDir = '';
  state.gitData = null;
  renderContextUsage();
  renderAttachments();
  dom.messages.innerHTML = '';
  clearHash();
  setWelcome(true);
  applyStatus('idle');
  renderSessions();
  renderHeader();
  renderChips();
  restoreDraft(null);
  try { dom.promptInput.focus(); } catch (e) { /* ignore */ }
}

function openDrawer() {
  dom.drawer.classList.add('open');
  dom.scrim.hidden = false;
  renderSessions();
}

function closeDrawer() {
  dom.drawer.classList.remove('open');
  dom.scrim.hidden = true;
}

function confirmAction(title, text, okText) {
  return new Promise((resolve) => {
    dom.confirmTitle.textContent = title || '确认';
    dom.confirmText.textContent = text || '';
    dom.confirmOk.textContent = okText || '确认';
    const wasHidden = dom.confirmModal.hidden;
    dom.confirmModal.hidden = false;
    if (wasHidden) pushOverlayHistory(dom.confirmModal.id);
    state.confirmResolve = resolve;
  });
}

function resolveConfirm(value, opts) {
  if (typeof state.confirmResolve === 'function') {
    const resolve = state.confirmResolve;
    state.confirmResolve = null;
    resolve(value);
  }
  const wasVisible = dom.confirmModal && !dom.confirmModal.hidden;
  dom.confirmModal.hidden = true;
  if (wasVisible) popOverlayHistoryIfMatching(dom.confirmModal.id, opts);
}

function updateApkLink() {
  const href = '/download/grock.apk' + (state.token ? '?token=' + encodeURIComponent(state.token) : '');
  if (dom.drawerApkBtn) dom.drawerApkBtn.href = href;
}

/* ------------------------------------------------------------------ */
/* bootstrap                                                           */
/* ------------------------------------------------------------------ */

function bindEvents() {
  dom.menuBtn.addEventListener('click', () => {
    if (isMobileNav()) {
      // On mobile the same button is a WeChat-style back chevron in detail view.
      if (state.mobileView === 'detail') showMobileList();
      else setMobileView('detail');
      return;
    }
    openDrawer();
  });
  dom.scrim.addEventListener('click', closeDrawer);
  // On mobile the drawer is the full-screen home; keep it visible behind the
  // sheets/modals it opens instead of sliding it away.
  dom.drawerNewBtn.addEventListener('click', () => { if (!isMobileNav()) closeDrawer(); startNewChat(); });
  dom.drawerImportBtn.addEventListener('click', () => { if (!isMobileNav()) closeDrawer(); openImportSessions(); });
  if (dom.mobileNewBtn) dom.mobileNewBtn.addEventListener('click', () => { startNewChat(); });
  dom.sessionSearch.addEventListener('input', () => {
    state.sessionSearch = dom.sessionSearch.value || '';
    renderSessions();
  });
  dom.newChatBtn.addEventListener('click', startNewChat);
  dom.moreBtn.addEventListener('click', openMoreMenu);
  dom.filesBtn.addEventListener('click', () => { openFilesSheet(); });
  dom.titleBtn.addEventListener('click', () => {
    if (state.companionMode) { openCompanionSheet(); return; }
    if (state.sessionId) openAllConfig(); else openChipSheet('model');
  });
  if (dom.drawerCompanionBtn) dom.drawerCompanionBtn.addEventListener('click', () => { openCompanion(); });
  if (dom.companionTopBtn) dom.companionTopBtn.addEventListener('click', () => { openCompanion(); });
  if (dom.drawerStudioBtn) dom.drawerStudioBtn.addEventListener('click', () => { if (window.__grockStudio) window.__grockStudio.open(); });
  if (dom.studioTopBtn) dom.studioTopBtn.addEventListener('click', () => { if (window.__grockStudio) window.__grockStudio.open(); });
  if (dom.companionProfileBtn) dom.companionProfileBtn.addEventListener('click', () => { openCompanionSheet(); });
  if (dom.companionSheetCloseBtn) dom.companionSheetCloseBtn.addEventListener('click', closeCompanionSheet);
  if (dom.companionSheet) dom.companionSheet.addEventListener('click', (ev) => {
    if (ev.target.closest('[data-close-companion]')) closeCompanionSheet();
  });
  if (dom.companionTabProfile) dom.companionTabProfile.addEventListener('click', () => setCompanionTab('profile'));
  if (dom.companionTabBrain) dom.companionTabBrain.addEventListener('click', () => setCompanionTab('brain'));

  if (dom.providerChip) dom.providerChip.addEventListener('click', () => openChipSheet('provider'));
  dom.modelChip.addEventListener('click', () => openChipSheet('model'));
  dom.thoughtChip.addEventListener('click', () => openChipSheet('thought_level'));
  dom.contextMeter.addEventListener('click', () => {
    const detail = contextUsageDetail();
    if (detail) toast(detail);
  });

  dom.welcomeDirBtn.addEventListener('click', openDirPicker);
  dom.slashBtn.addEventListener('click', openSlashSheet);
  dom.attachBtn.addEventListener('click', () => dom.fileInput.click());
  dom.fileInput.addEventListener('change', () => {
    const files = Array.from(dom.fileInput.files || []);
    dom.fileInput.value = '';
    if (files.length) uploadFiles(files);
  });
  dom.voiceBtn.addEventListener('click', startVoiceInput);
  dom.sendBtn.addEventListener('click', sendPrompt);
  dom.stopBtn.addEventListener('click', stopTurn);
  if (dom.queueResumeBtn) dom.queueResumeBtn.addEventListener('click', () => { resumeQueue(); });
  if (dom.queueToggleBtn) dom.queueToggleBtn.addEventListener('click', () => {
    state.queueCollapsed = !state.queueCollapsed;
    renderQueueTray();
  });
  dom.promptInput.addEventListener('input', () => {
    resizeInput();
    updateSendEnabled();
    saveCurrentDraft();
    if (dom.promptInput.value === '/') openSlashSheet();
  });
  // Tap anywhere on the blank card surface to focus the textarea.
  dom.composer.addEventListener('click', (ev) => {
    if (ev.target.closest('button, a, textarea, input, .attachment')) return;
    try { dom.promptInput.focus({ preventScroll: true }); } catch (e) { dom.promptInput.focus(); }
  });

  syncComposerInputMode();
  // Mobile/native: Enter inserts a newline; desktop: Enter sends, Shift+Enter breaks.
  dom.promptInput.addEventListener('keydown', (ev) => {
    if (ev.key !== 'Enter' || ev.shiftKey || ev.isComposing || ev.keyCode === 229) return;
    if (isMobileComposer()) return;
    ev.preventDefault();
    sendPrompt();
  });

  dom.sheet.addEventListener('click', (ev) => {
    if (ev.target.closest('[data-close-sheet]')) closeSheet();
  });

  document.addEventListener('click', (ev) => {
    const closer = ev.target.closest('[data-close]');
    if (!closer) return;
    const modal = closer.closest('.modal');
    if (modal) {
      if (modal === dom.confirmModal) resolveConfirm(false);
      else closeModalOverlay(modal);
    }
  });
  for (const modal of [dom.renameModal, dom.pushModal, dom.dirModal, dom.confirmModal]) {
    modal.addEventListener('click', (ev) => {
      if (ev.target !== modal) return;
      if (modal === dom.confirmModal) resolveConfirm(false);
      else closeModalOverlay(modal);
    });
  }

  dom.renameSaveBtn.addEventListener('click', saveRename);
  dom.renameInput.addEventListener('keydown', (ev) => { if (ev.key === 'Enter') { ev.preventDefault(); saveRename(); } });
  dom.confirmCancel.addEventListener('click', () => resolveConfirm(false));
  dom.confirmOk.addEventListener('click', () => resolveConfirm(true));

  dom.pushSaveBtn.addEventListener('click', async () => {
    try { await savePushSettings(false); } catch (e) { toast('保存失败：' + e.message, 'error'); }
  });
  dom.pushTestBtn.addEventListener('click', async () => {
    const btn = dom.pushTestBtn;
    btn.disabled = true;
    try {
      try { await savePushSettings(true); } catch (e) { /* keep testing current */ }
      const res = await api('/api/settings/push/test', { method: 'POST', body: {} });
      const sent = res && Array.isArray(res.sent) ? res.sent.join(', ') : 'ok';
      toast('测试推送已发送：' + sent);
    } catch (e) {
      toast('测试失败：' + e.message, 'error');
    } finally {
      btn.disabled = false;
    }
  });

  dom.dirGo.addEventListener('click', () => browseDir(dom.dirInput.value.trim()));
  dom.dirUp.addEventListener('click', () => { if (state.dirParent) browseDir(state.dirParent); });
  dom.dirInput.addEventListener('keydown', (ev) => { if (ev.key === 'Enter') { ev.preventDefault(); browseDir(dom.dirInput.value.trim()); } });
  dom.dirChooseBtn.addEventListener('click', chooseDir);
  dom.dirNewBtn.addEventListener('click', openDirCreate);
  dom.dirCreateCancel.addEventListener('click', closeDirCreate);
  dom.dirCreateConfirm.addEventListener('click', submitDirCreate);
  dom.dirCreateInput.addEventListener('keydown', (ev) => {
    if (ev.key === 'Enter') { ev.preventDefault(); submitDirCreate(); }
    else if (ev.key === 'Escape') { ev.preventDefault(); closeDirCreate(); }
  });

  dom.unlockBtn.addEventListener('click', submitUnlock);
  dom.unlockInput.addEventListener('keydown', (ev) => { if (ev.key === 'Enter') { ev.preventDefault(); submitUnlock(); } });

  dom.drawerUsageBtn.addEventListener('click', () => { if (!isMobileNav()) closeDrawer(); openUsageSheet(); });
  dom.drawerPushBtn.addEventListener('click', () => { if (!isMobileNav()) closeDrawer(); openPushSettings(); });
  dom.drawerNativeBtn.addEventListener('click', () => {
    try { window.GrockNative.openSettings(); } catch (e) { toast('无法打开原生设置', 'error'); }
  });

  dom.lightboxCloseBtn.addEventListener('click', (ev) => { ev.preventDefault(); closeLightbox(); });
  if (dom.lightboxPrev) dom.lightboxPrev.addEventListener('click', (ev) => { ev.preventDefault(); stepMedia(-1); });
  if (dom.lightboxNext) dom.lightboxNext.addEventListener('click', (ev) => { ev.preventDefault(); stepMedia(1); });
  if (dom.lightboxRateBtn) dom.lightboxRateBtn.addEventListener('click', (ev) => { ev.preventDefault(); cycleLightboxRate(); });
  if (dom.lightboxZoomBtn) dom.lightboxZoomBtn.addEventListener('click', (ev) => { ev.preventDefault(); resetMediaTransform(); });
  if (dom.lightboxCopyBtn) dom.lightboxCopyBtn.addEventListener('click', (ev) => {
    ev.preventDefault();
    const item = currentMediaItem();
    if (item) copyText(item.path);
  });
  if (dom.lightboxVideoDownloadBtn) dom.lightboxVideoDownloadBtn.addEventListener('click', (ev) => {
    ev.preventDefault();
    if (dom.lightboxDownload) dom.lightboxDownload.click();
  });
  if (dom.lightboxStage) {
    dom.lightboxStage.addEventListener('pointerdown', onLightboxPointerDown);
    dom.lightboxStage.addEventListener('pointermove', onLightboxPointerMove);
    dom.lightboxStage.addEventListener('pointerup', onLightboxPointerUp);
    dom.lightboxStage.addEventListener('pointercancel', onLightboxPointerUp);
  }
  dom.filePreviewCloseBtn.addEventListener('click', closeFilePreview);
  dom.filePreviewModeBtn.addEventListener('click', toggleFilePreviewMode);
  dom.filePreviewCopyBtn.addEventListener('click', copyFilePreview);
  dom.filePreviewModal.addEventListener('click', (ev) => { if (ev.target === dom.filePreviewModal) closeFilePreview(); });
  dom.filesCloseBtn.addEventListener('click', closeFilesSheet);
  dom.filesSheet.addEventListener('click', (ev) => {
    if (ev.target.closest('[data-close-files]')) closeFilesSheet();
  });
  dom.filesUpBtn.addEventListener('click', () => {
    if (state.filesParent) loadFilesDir(state.filesParent).catch(() => {});
  });
  dom.filesTabFiles.addEventListener('click', () => setFilesTab('files'));
  dom.filesTabGit.addEventListener('click', () => setFilesTab('git'));
  if (dom.filesToolbar) {
    dom.filesToolbar.addEventListener('click', (ev) => {
      const pill = ev.target.closest('[data-files-filter]');
      if (!pill) return;
      const next = pill.dataset.filesFilter;
      if (next !== 'all' && next !== 'media' && next !== 'dirs') return;
      state.filesFilter = next;
      renderFiles();
    });
  }
  if (dom.filesSortBtn) dom.filesSortBtn.addEventListener('click', () => {
    state.filesSort = state.filesSort === 'name' ? 'time' : (state.filesSort === 'time' ? 'size' : 'name');
    saveFilesPrefs();
    renderFiles();
  });
  if (dom.filesViewBtn) dom.filesViewBtn.addEventListener('click', () => {
    state.filesView = state.filesView === 'grid' ? 'list' : 'grid';
    saveFilesPrefs();
    renderFiles();
  });
  bindMediaEvents();

  document.addEventListener('keydown', (ev) => {
    if (dom.lightbox && !dom.lightbox.hidden) {
      if (ev.key === 'Escape') {
        ev.preventDefault();
        closeLightbox();
        return;
      }
      if (ev.key === 'ArrowLeft') {
        ev.preventDefault();
        stepMedia(-1);
        return;
      }
      if (ev.key === 'ArrowRight') {
        ev.preventDefault();
        stepMedia(1);
        return;
      }
      if (ev.key === ' ' || ev.code === 'Space') {
        const item = currentMediaItem();
        if (item && item.isVideo && dom.lightboxVideo) {
          ev.preventDefault();
          if (dom.lightboxVideo.paused) dom.lightboxVideo.play().catch(() => {});
          else dom.lightboxVideo.pause();
        }
      }
      return;
    }
    if (ev.key === 'Escape') {
      if (window.__grockHandleBack()) ev.preventDefault();
    }
  });

  dom.messages.addEventListener('click', (ev) => {
    const copyBtn = ev.target.closest('.copy-code');
    if (copyBtn) {
      const key = copyBtn.dataset.codeKey;
      const code = state.codeStore.get(key);
      if (code !== undefined) copyText(code);
    }
  });

  window.addEventListener('hashchange', () => {
    const id = parseHashSession();
    if (id && id !== state.sessionId) window.__grockOpenSession(id);
  });
  window.addEventListener('popstate', (ev) => {
    // Our own history.back() from popHistorySilently: consume one event and
    // never let it close anything the user did not ask to close.
    if (state.ignorePopstate > 0) {
      state.ignorePopstate--;
      if (state.ignorePopstate <= 0 && state.ignorePopstateTimer) {
        clearTimeout(state.ignorePopstateTimer);
        state.ignorePopstateTimer = null;
      }
      return;
    }
    // Hardware back / swipe-back with any overlay open closes the top overlay
    // first — on mobile and on desktop.
    if (hasOpenOverlay()) {
      closeTopOverlay({ fromHistory: true });
      const st = ev.state;
      if (isMobileNav() && state.mobileView === 'detail' && (!st || st.grockView !== 'detail')) {
        try { history.pushState({ grockView: 'detail' }, '', location.href); } catch (e) { /* ignore */ }
      }
      return;
    }
    if (!isMobileNav()) return;
    const st = ev.state;
    if (!st || st.grockView !== 'detail') {
      if (state.mobileView === 'detail') showMobileList({ fromHistory: true });
    }
  });
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState !== 'visible') { saveCurrentDraft(); return; }
    loadCompanion().catch(() => {});
    if (!state.sessionId) { refreshSessionsSoon(); return; }
    checkConnectionNow();
    refreshSessionsSoon();
  });
  window.addEventListener('focus', () => { loadCompanion().catch(() => {}); });
  window.addEventListener('pagehide', saveCurrentDraft);
  window.addEventListener('beforeunload', saveCurrentDraft);
  window.addEventListener('online', () => { hideBanner(); checkConnectionNow(); refreshSessionsSoon(); });
  window.addEventListener('offline', () => showBanner('网络已断开，等待恢复…'));
  if (window.matchMedia) {
    try {
      const mq = window.matchMedia('(max-width: 759px)');
      if (mq.addEventListener) mq.addEventListener('change', syncMobileNavChrome);
      else if (mq.addListener) mq.addListener(syncMobileNavChrome);
    } catch (e) { /* ignore */ }
  }
}

function initDom() {
  dom = {
    app: $('app'),
    main: $('main'),
    drawer: $('drawer'), scrim: $('scrim'), menuBtn: $('menuBtn'), menuDot: $('menuDot'),
    sessionList: $('sessionList'), sessionSearch: $('sessionSearch'),
    drawerNewBtn: $('drawerNewBtn'), drawerImportBtn: $('drawerImportBtn'), drawerUsageBtn: $('drawerUsageBtn'), drawerPushBtn: $('drawerPushBtn'),
    mobileNewBtn: $('mobileNewBtn'),
    drawerNativeBtn: $('drawerNativeBtn'), drawerApkBtn: $('drawerApkBtn'), drawerNote: $('drawerNote'),
    sessionTitle: $('sessionTitle'), agentBadge: $('agentBadge'), modelSummary: $('modelSummary'),
    connDot: $('connDot'), titleBtn: $('titleBtn'), newChatBtn: $('newChatBtn'), moreBtn: $('moreBtn'),
    filesBtn: $('filesBtn'),
    companionTopBtn: $('companionTopBtn'), companionProfileBtn: $('companionProfileBtn'),
    headerCompanionAvatar: $('headerCompanionAvatar'),
    drawerCompanionBtn: $('drawerCompanionBtn'), drawerCompanionAvatar: $('drawerCompanionAvatar'),
    drawerCompanionName: $('drawerCompanionName'), drawerCompanionPreview: $('drawerCompanionPreview'),
    drawerCompanionUnread: $('drawerCompanionUnread'),
    drawerStudioBtn: $('drawerStudioBtn'), studioTopBtn: $('studioTopBtn'),
    topCompanionAvatar: $('topCompanionAvatar'), topCompanionDot: $('topCompanionDot'),
    companionSheet: $('companionSheet'), companionSheetCloseBtn: $('companionSheetCloseBtn'),
    companionSheetBody: $('companionSheetBody'),
    companionTabProfile: $('companionTabProfile'), companionTabBrain: $('companionTabBrain'),
    sheetCompanionAvatar: $('sheetCompanionAvatar'), sheetCompanionName: $('sheetCompanionName'),
    sheetCompanionMood: $('sheetCompanionMood'),
    banner: $('banner'), messages: $('messages'), welcome: $('welcome'), welcomeDrivers: $('welcomeDrivers'),
    welcomeDirBtn: $('welcomeDirBtn'), welcomeDir: $('welcomeDir'), welcomePrompts: $('welcomePrompts'),
    promptInput: $('promptInput'), attachments: $('attachments'), composer: $('composer'), chips: $('chips'),
    queueTray: $('queueTray'), queueTitle: $('queueTitle'), queueResumeBtn: $('queueResumeBtn'),
    queueToggleBtn: $('queueToggleBtn'), queueList: $('queueList'),
    contextMeter: $('contextMeter'), contextFill: $('contextFill'),
    providerChip: $('providerChip'), providerChipValue: $('providerChipValue'),
    modelChip: $('modelChip'), modelChipValue: $('modelChipValue'),
    thoughtChip: $('thoughtChip'), thoughtChipValue: $('thoughtChipValue'),
    slashBtn: $('slashBtn'), attachBtn: $('attachBtn'), voiceBtn: $('voiceBtn'),
    sendBtn: $('sendBtn'), stopBtn: $('stopBtn'), fileInput: $('fileInput'),
    sheet: $('sheet'), sheetTitle: $('sheetTitle'), sheetBody: $('sheetBody'),
    renameModal: $('renameModal'), renameInput: $('renameInput'), renameSaveBtn: $('renameSaveBtn'),
    pushModal: $('pushModal'), pushEnabled: $('pushEnabled'), pushBark: $('pushBark'), pushNtfy: $('pushNtfy'),
    pushWebhook: $('pushWebhook'), pushOnPermission: $('pushOnPermission'), pushOnTurnDone: $('pushOnTurnDone'),
    pushDelay: $('pushDelay'), pushSaveBtn: $('pushSaveBtn'), pushTestBtn: $('pushTestBtn'),
    dirModal: $('dirModal'), dirUp: $('dirUp'), dirInput: $('dirInput'), dirGo: $('dirGo'),
    dirList: $('dirList'), dirChooseBtn: $('dirChooseBtn'),
    dirNewBtn: $('dirNewBtn'), dirCreateRow: $('dirCreateRow'), dirCreateInput: $('dirCreateInput'),
    dirCreateConfirm: $('dirCreateConfirm'), dirCreateCancel: $('dirCreateCancel'),
    unlockModal: $('unlockModal'), unlockInput: $('unlockInput'), unlockBtn: $('unlockBtn'), unlockError: $('unlockError'),
    confirmModal: $('confirmModal'), confirmTitle: $('confirmTitle'), confirmText: $('confirmText'),
    confirmOk: $('confirmOk'), confirmCancel: $('confirmCancel'),
    toast: $('toast'), versionLine: $('versionLine'),
    lightbox: $('lightbox'), lightboxStage: $('lightboxStage'), lightboxSlide: $('lightboxSlide'),
    lightboxImg: $('lightboxImg'), lightboxVideo: $('lightboxVideo'), lightboxVideoError: $('lightboxVideoError'),
    lightboxVideoDownloadBtn: $('lightboxVideoDownloadBtn'),
    lightboxName: $('lightboxName'), lightboxPath: $('lightboxPath'), lightboxMeta: $('lightboxMeta'),
    lightboxCounter: $('lightboxCounter'), lightboxPrev: $('lightboxPrev'), lightboxNext: $('lightboxNext'),
    lightboxStrip: $('lightboxStrip'), lightboxRateBtn: $('lightboxRateBtn'), lightboxZoomBtn: $('lightboxZoomBtn'),
    lightboxCopyBtn: $('lightboxCopyBtn'),
    lightboxDownload: $('lightboxDownload'), lightboxCloseBtn: $('lightboxCloseBtn'),
    filePreviewModal: $('filePreviewModal'), filePreviewName: $('filePreviewName'),
    filePreviewPath: $('filePreviewPath'), filePreviewModeBtn: $('filePreviewModeBtn'),
    filePreviewCopyBtn: $('filePreviewCopyBtn'), filePreviewDownloadBtn: $('filePreviewDownloadBtn'),
    filePreviewCloseBtn: $('filePreviewCloseBtn'), filePreviewBody: $('filePreviewBody'),
    filesSheet: $('filesSheet'), filesCloseBtn: $('filesCloseBtn'), filesUpBtn: $('filesUpBtn'),
    filesCrumbs: $('filesCrumbs'), filesList: $('filesList'), filesDirLabel: $('filesDirLabel'),
    filesTabFiles: $('filesTabFiles'), filesTabGit: $('filesTabGit'), filesNav: $('filesNav'),
    filesToolbar: $('filesToolbar'), filesSortBtn: $('filesSortBtn'), filesViewBtn: $('filesViewBtn'),
    filesViewLabel: $('filesViewLabel'),
    gitView: $('gitView'), gitSummary: $('gitSummary'), gitList: $('gitList')
  };
}

async function bootstrap() {
  initDom();
  window.__grockStudioHost = {
    api,
    getToken: () => state.token,
    toast,
    confirm: confirmAction,
    enterMobileDetail,
    showMobileList,
    isMobileNav,
    closeDrawer,
    onEnterStudio: () => {
      state.companionMode = false;
      applyCompanionModeUI();
    }
  };
  // Mobile opens on the WeChat-style session-list home; desktop keeps its
  // closed drawer + welcome screen behaviour.
  syncMobileNavChrome();
  loadFilesPrefs();
  resolveToken();
  bindEvents();
  updateApkLink();
  if (state.native) {
    dom.drawerNativeBtn.hidden = false;
    dom.drawerApkBtn.hidden = true;
  }
  renderHeader();
  renderChips();
  renderContextUsage();
  setWelcome(true);
  updateSendEnabled();
  resizeInput();

  if (await authGate()) {
    await loadAll();
  }
  loadCompanion().catch(() => {});

  state.refreshTimer = setInterval(() => {
    if (document.visibilityState === 'visible') loadSessions().catch(() => {});
  }, 30000);
  state.companionTimer = setInterval(() => {
    if (document.visibilityState === 'visible') loadCompanion().catch(() => {});
  }, 45000);
}

if (document.readyState === 'loading') {
  document.addEventListener('DOMContentLoaded', bootstrap);
} else {
  bootstrap();
}
