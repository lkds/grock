/* Grock Studio — Config-Driven Mobile-First AI Creation UI (ES Module) */
'use strict';

(function () {
  const $ = (id) => document.getElementById(id);

  const FALLBACK_COLAB_GPUS = [
    { id: 'L4', label: 'L4', desc: '均衡推荐 · 性价比高，多数 Turbo/生图配方稳跑', vramGb: 24, paid: false, telaSupported: true, enabled: true },
    { id: 'G4', label: 'G4', desc: '中速备选 · Colab 新型 GPU，L4 紧张时可选', vramGb: 48, paid: false, telaSupported: true, enabled: true },
    { id: 'A100', label: 'A100', desc: '高速大显存 · 出图明显更快，CU 消耗较高 (需确认)', vramGb: 40, paid: true, telaSupported: false, enabled: true },
    { id: 'H100', label: 'H100', desc: '旗舰最快 · 极高 CU 消耗 (需确认)', vramGb: 80, paid: true, telaSupported: false, enabled: true },
    { id: 'T4', label: 'T4', desc: '轻量入门 · 低 CU 消耗，显存偏小', vramGb: 16, paid: false, telaSupported: false, enabled: true }
  ];

  const FALLBACK_COPILOT_REVERSE_STYLES = [
    { id: 'zh_natural', label: '中文自然语言', desc: '适配千问 2.1 / MOSS / ZIT / Krea2 / 百炼' },
    { id: 'en_natural', label: '英文自然语言', desc: '适配英文写实 / Flux / ZIT' },
    { id: 'en_tags', label: '英文 Tag', desc: '逗号分隔短标签（动漫 / SDXL）' }
  ];

  const FALLBACK_COPILOT_ENHANCE_STYLES = [
    { id: 'zh_rich', label: '中文精绘', desc: '扩写为光影与质感详尽的中文生图提示词（千问 / MOSS / 百炼）' },
    { id: 'en_natural', label: '英文自然语言', desc: '翻译并润色为高质量英文自然语言提示词（Flux / ZIT / Krea2）' },
    { id: 'detail_light', label: '光影质感强化', desc: '保留原意与原语言，重点补充光影、材质与镜头细节' },
    { id: 'concise', label: '精炼去冗余', desc: '去除废话与冲突词，提炼清晰高效的提示词' },
    { id: 'h3_video', label: 'H3 音视频导演', desc: 'MiniMax H3 官方三段式协议（T2VA / I2VA / FL2VA / L2VA：画面时间线 + 环境音 + 配乐）', matchRecipeIds: ['colab_minimax_h3_video'], keepBaseDefault: true },
    { id: 'h3_ref2va', label: 'H3 多参考 (Ref2VA)', desc: 'MiniMax H3 官方六段式参考协议（<Picture N>/<Subject N> 角色与场景保留度分析）', matchRecipeIds: ['colab_minimax_h3_r2v'], keepBaseDefault: true }
  ];

  const st = {
    open: false,
    bootstrapped: false,
    loading: false,
    activeTab: 'create', // 'create' | 'assets' | 'gallery'
    desktopRight: 'gallery', // 'gallery' | 'assets'
    engineFilter: 'all', // 'all' | 'bailian_bl' | 'colab_comfy'
    recipes: [],
    copilotStyles: { enhance: [], reverse: [] },
    runtimeConfig: null,
    families: {},
    assetsByFamily: {},
    catalogSummary: {},
    channels: { available: false, channels: [], defaultChannel: '' },
    selectedChannelId: '',
    gpu: { activeLease: null, activeLeases: [], externalSessions: [], usage: null },
    selectedGpuType: '',
    settings: {
      defaultGpu: 'L4',
      leaseTtlSec: 600,
      autoArchiveQuark: false,
      quarkParentFid: '',
      localCacheMaxMb: 2048,
      defaultBailianChannel: '',
      copilotProvider: '',
      copilotEnhanceProvider: '',
      copilotVisionModel: '',
      copilotTextModel: '',
      copilotReverseStyle: 'zh_natural',
      copilotEnhanceStyle: 'zh_rich',
      aiApiEnabled: true,
      aiAllowPaidGpu: 'ask',
      aiAllowPaygBailian: 'ask',
      aiAllowColdStartGpu: 'allow',
      aiMaxBatchPerJob: 2,
      aiAllowedGpus: ['L4', 'G4', 'T4', 'A100', 'H100']
    },
    cacheStats: { totalHuman: '0 B', prunableCount: 0, archivableCount: 0 },
    jobs: [],
    assetJobs: [],
    assetRoleFilter: 'lora',
    assetFamilyFilter: 'all',
    assetTierFilter: 'tier3_quark',
    assetSearch: '',
    assetSelected: {},
    outputs: [],
    outputsTotal: 0,
    galleryFilter: 'all', // 'all' | 'bailian_bl' | 'colab_comfy' | 'contact_sheet'
    galleryLoadingMore: false,
    gallerySelectMode: false,
    gallerySelected: new Set(),
    selectedRecipeId: '',
    formByRecipe: {},
    activePresetByRecipe: {},
    unseenOutputs: 0,
    ws: null,
    wsTimer: null,
    wsReconnectTimer: null,
    countdownTimer: null,
    lightboxIdx: -1,
    lightboxMetaOpen: false,
    sheetOpen: false,
    sheetMode: '',
    sheetToken: 0,
    colabVlmModels: [],
    colabEnhanceModels: [],
    activeReverseProgress: {},
    activeReverseTask: null,
    activeReverseCallbacks: {},
    activeEnhanceProgress: {},
    activeEnhanceTask: null,
    activeEnhanceCallbacks: {},
    deployments: [],
    deployPresets: [],
    deployGpus: [],
    deployPresetId: '',
    deployGpuType: '',
    deployMetaLoaded: false,
    deploySubmitting: false,
    deployLogs: {},
    extProviders: [],
    extEditingId: '',
    extSaving: false,
    mcpServers: []
  };

  let lbScale = 1;
  let lbTx = 0;
  let lbTy = 0;
  let lbPointers = new Map();
  let lbGesture = null;
  let lbLastTap = { at: 0, x: 0, y: 0 };
  const LB_MAX_SCALE = 5;
  const LB_DOUBLE_SCALE = 2.5;

  function host() {
    return window.__grockStudioHost || {};
  }

  function api(path, opts) {
    if (host().api) return host().api(path, opts);
    return fetch(path, opts).then((r) => r.json());
  }

  function toast(msg, kind) {
    if (host().toast) host().toast(msg, kind);
  }

  function mk(tag, cls, text) {
    const el = document.createElement(tag);
    if (cls) el.className = cls;
    if (text !== undefined && text !== null) el.textContent = String(text);
    return el;
  }

  function thumbUrl(absPath, w) {
    const tok = host().getToken ? host().getToken() : '';
    let u = '/api/files/thumb?path=' + encodeURIComponent(absPath) + '&w=' + (w || 480);
    if (tok) u += '&token=' + encodeURIComponent(tok);
    return u;
  }

  function rawUrl(absPath, download) {
    const tok = host().getToken ? host().getToken() : '';
    let u = '/api/files/raw?path=' + encodeURIComponent(absPath);
    if (download) u += '&download=1';
    if (tok) u += '&token=' + encodeURIComponent(tok);
    return u;
  }

  function formatDurationShort(sec) {
    const s = Math.max(0, Math.round(Number(sec || 0)));
    if (!s) return '';
    const m = Math.floor(s / 60);
    const r = s % 60;
    return `${m}:${r < 10 ? '0' : ''}${r}`;
  }

  function isLightboxVideoActive() {
    const vid = $('studioLbVideo');
    const aud = $('studioLbAudioWrap');
    return Boolean((vid && !vid.hidden) || (aud && !aud.hidden));
  }

  function colabGpus() {
    const list = st.runtimeConfig && Array.isArray(st.runtimeConfig.colabGpus)
      ? st.runtimeConfig.colabGpus.filter((g) => g && g.enabled !== false)
      : null;
    return list && list.length ? list : FALLBACK_COLAB_GPUS;
  }

  function colabGpuInfo(gpuId) {
    const key = String(gpuId || '').trim().toUpperCase();
    return colabGpus().find((g) => String(g.id || '').toUpperCase() === key) || null;
  }

  function copilotReverseStyles() {
    const list = st.copilotStyles && Array.isArray(st.copilotStyles.reverse) ? st.copilotStyles.reverse : null;
    return list && list.length ? list : FALLBACK_COPILOT_REVERSE_STYLES;
  }

  function copilotEnhanceStyles() {
    const list = st.copilotStyles && Array.isArray(st.copilotStyles.enhance) ? st.copilotStyles.enhance : null;
    return list && list.length ? list : FALLBACK_COPILOT_ENHANCE_STYLES;
  }

  function currentRecipe() {
    return st.recipes.find((r) => r.id === st.selectedRecipeId) || st.recipes[0] || null;
  }

  function currentChannel() {
    const list = (st.channels && st.channels.channels) || [];
    if (!list.length) return null;
    if (st.selectedChannelId) {
      const hit = list.find((c) => c.id === st.selectedChannelId);
      if (hit) return hit;
    }
    if (st.channels.defaultChannel) {
      const def = list.find((c) => c.id === st.channels.defaultChannel);
      if (def) return def;
    }
    return list[0];
  }

  function copilotChannel(preferredId) {
    const list = (st.channels && st.channels.channels) || [];
    if (!list.length) return null;
    const candidates = [
      preferredId,
      st.settings && st.settings.copilotProvider,
      st.selectedChannelId,
      st.channels && st.channels.defaultChannel
    ].filter(Boolean);
    for (const cid of candidates) {
      const hit = list.find((c) => c.id === cid);
      if (hit) return hit;
    }
    return list.find((c) => c.online) || list[0];
  }

  async function saveStudioSettings(patch) {
    const next = Object.assign({
      defaultGpu: 'L4',
      leaseTtlSec: 600,
      autoArchiveQuark: false,
      quarkParentFid: '',
      localCacheMaxMb: 2048,
      defaultBailianChannel: '',
      copilotProvider: '',
      copilotEnhanceProvider: '',
      copilotVisionModel: '',
      copilotTextModel: '',
      copilotReverseStyle: 'zh_natural',
      copilotEnhanceStyle: 'zh_rich',
      aiApiEnabled: true,
      aiAllowPaidGpu: 'ask',
      aiAllowPaygBailian: 'ask',
      aiAllowColdStartGpu: 'allow',
      aiMaxBatchPerJob: 2,
      aiAllowedGpus: colabGpus().map((g) => g.id)
    }, st.settings || {}, patch || {});
    const res = await api('/api/studio/settings', { method: 'PUT', body: next });
    if (res && res.settings) st.settings = res.settings;
    if (res && res.cacheStats) st.cacheStats = res.cacheStats;
    return res;
  }

  function checkRecipeCapability(recipe, channel) {
    if (!recipe || recipe.engine !== 'bailian_bl' || !recipe.capability) return { ok: true, msg: '' };
    if (!channel) return { ok: false, msg: '未检测到百炼配置，请先检查 ~/.bailian/config.json' };
    if (!channel.online) return { ok: false, msg: `通道「${channel.label}」离线：${channel.healthDetail || '不可用'}` };
    if (channel.capabilitiesRestricted) {
      const caps = channel.capabilities || [];
      if (!caps.includes(recipe.capability)) {
        return {
          ok: false,
          requiresSwitch: true,
          msg: `通道「${channel.label}」未授权 ${recipe.capability}，防止静默回退扣默认账户按量费用`
        };
      }
    }
    return { ok: true, msg: '' };
  }

  function ensureFormState(recipe) {
    if (!recipe) return {};
    if (!st.formByRecipe[recipe.id]) {
      const vals = Object.assign({}, recipe.defaults || {});
      (recipe.inputs || []).forEach((inp) => {
        if (inp.default !== undefined && inp.default !== null) {
          vals[inp.key] = JSON.parse(JSON.stringify(inp.default));
        }
      });
      st.formByRecipe[recipe.id] = vals;
    }
    return st.formByRecipe[recipe.id];
  }

  function buildSkeleton() {
    const root = $('studioView');
    if (!root || root.dataset.built === '1') return;
    root.dataset.built = '1';
    root.dataset.activeTab = st.activeTab;
    root.dataset.desktopRight = st.desktopRight;

    root.innerHTML = `
      <header class="studio-topbar">
        <button class="icon-btn menu-btn" id="studioBackBtn" type="button" aria-label="返回">
          <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M15 6l-6 6 6 6" /></svg>
        </button>
        <div class="studio-title-wrap">
          <strong>AI 创作</strong>
          <small id="studioSubtitle">百炼生图 · Colab ComfyUI · 模型部署</small>
        </div>
        <div class="studio-desktop-switch" id="studioDesktopSwitch">
          <button class="studio-pill active" id="studioDeskGalleryBtn" type="button">画廊</button>
          <button class="studio-pill" id="studioDeskAssetsBtn" type="button">资产 <span class="studio-tab-badge" id="studioDeskAssetBadge" hidden>0</span></button>
          <button class="studio-pill" id="studioDeskDeployBtn" type="button">模型</button>
        </div>
        <button class="studio-capsule" id="studioCapsuleBtn" type="button" data-tone="online">
          <span class="studio-capsule-dot" aria-hidden="true"></span>
          <span class="studio-capsule-lines">
            <span class="studio-capsule-main" id="studioCapsuleMain">加载中…</span>
            <span class="studio-capsule-sub" id="studioCapsuleSub" hidden></span>
          </span>
        </button>
      </header>

      <div class="studio-body">
        <section class="studio-pane" data-pane="create">
          <div class="studio-scroll">
            <div class="studio-filter-row" id="studioEngineFilter"></div>
            <div class="studio-recipes" id="studioRecipeStrip"></div>
            <div class="studio-presets" id="studioPresetStrip" hidden></div>
            <div id="studioGuardWrap"></div>
            <div class="studio-form" id="studioForm"></div>
            <div class="studio-cta-bar">
              <button class="studio-generate-btn" id="studioGenerateBtn" type="button">生成</button>
            </div>
          </div>
        </section>

        <section class="studio-pane" data-pane="assets">
          <div class="studio-scroll">
            <div class="studio-jobs-wrap" id="studioAssetJobs"></div>
            <div class="studio-asset-toolbar">
              <div class="studio-filter-row" id="studioAssetRoleRow"></div>
              <div class="studio-filter-row" id="studioAssetFamRow"></div>
              <div class="studio-filter-row" id="studioAssetTierRow"></div>
              <input class="text-input" id="studioAssetSearchInp" placeholder="搜索 LoRA / 模型文件名或备注…" />
            </div>
            <div class="studio-asset-batch" id="studioAssetBatch" hidden></div>
            <div class="studio-sheet-list" id="studioAssetList"></div>
          </div>
        </section>

        <section class="studio-pane" data-pane="gallery">
          <div class="studio-scroll">
            <div class="studio-jobs-wrap" id="studioActiveJobs"></div>
            <div class="studio-filter-row" id="studioGalleryFilter"></div>
            <div class="studio-gallery-batch-bar" id="studioGalleryBatchBar" hidden></div>
            <div class="studio-gallery-grid" id="studioGalleryGrid"></div>
            <div class="studio-gallery-footer" id="studioGalleryFooter" hidden></div>
          </div>
        </section>

        <section class="studio-pane" data-pane="deploy">
          <div class="studio-scroll">
            <div class="deploy-intro">
              <strong>本机模型部署</strong>
              <small>Colab GPU 上跑 vLLM，经 SSH 端口转发只暴露在本机 127.0.0.1，并自动接入 Codex Provider。</small>
            </div>
            <div class="deploy-form">
              <label class="deploy-field">
                <span>模型预设</span>
                <select class="text-input" id="deployPresetSel"></select>
              </label>
              <label class="deploy-field">
                <span>Colab GPU</span>
                <select class="text-input" id="deployGpuSel"></select>
              </label>
              <label class="deploy-field">
                <span>显示名称</span>
                <input class="text-input" id="deployNameInp" placeholder="可选，默认使用模型名" autocomplete="off" />
              </label>
              <div class="deploy-preset-desc" id="deployPresetDesc"></div>
              <button class="studio-generate-btn" id="deploySubmitBtn" type="button">部署到 Colab GPU</button>
            </div>
            <div class="deploy-list" id="deployList"></div>

            <div class="deploy-divider"></div>
            <div class="deploy-intro deploy-intro-sub">
              <strong>第三方 API（OpenAI 兼容）</strong>
              <small>接入外部 OpenAI 兼容服务（DeepSeek / OpenRouter / 自建网关等）。保存后可直接在 CHAT 模式的模型列表里选到；勾选后也会出现在 Codex 的 Provider 列表。</small>
            </div>
            <div class="deploy-form" id="extForm">
              <label class="deploy-field"><span>名称</span><input class="text-input" id="extNameInp" placeholder="如 DeepSeek API" autocomplete="off" /></label>
              <label class="deploy-field"><span>Base URL</span><input class="text-input" id="extBaseUrlInp" placeholder="https://api.deepseek.com/v1" autocomplete="off" /></label>
              <label class="deploy-field"><span>API Key</span><input class="text-input" id="extApiKeyInp" type="password" placeholder="sk-..." autocomplete="off" /></label>
              <label class="deploy-field"><span>模型 ID</span><input class="text-input" id="extModelIdInp" placeholder="deepseek-chat / gpt-4o-mini" autocomplete="off" /></label>
              <label class="deploy-field">
                <span>图片细节（控上下文占用）</span>
                <select class="text-input" id="extImageDetailSel">
                  <option value="">自动（服务端默认 auto）</option>
                  <option value="low">low · 省 token / 缩小图片</option>
                  <option value="high">high · 细节优先</option>
                  <option value="original">original · 原始分辨率（模型支持时）</option>
                </select>
              </label>
              <label class="ext-check"><input type="checkbox" id="extForCodexChk" /> 同时作为 Codex Provider（服务需支持 Responses API）</label>
              <div class="deploy-actions">
                <button class="studio-generate-btn ext-save-btn" id="extSaveBtn" type="button">保存第三方 API</button>
                <button class="btn ghost sm" id="extCancelBtn" type="button" hidden>取消编辑</button>
              </div>
            </div>
            <div class="deploy-list" id="extList"></div>

            <div class="deploy-divider"></div>
            <div class="deploy-intro deploy-intro-sub">
              <strong>MCP 工具服务器 (供 Chat / AGY 调用)</strong>
              <small>保存至 ~/.gemini/config/mcp_config.json。Chat 模式下大模型可直接通过 OpenAI Tools 调用已开启的 MCP（含 grock-studio 生图与画廊）。</small>
            </div>
            <div class="deploy-form" id="mcpForm">
              <label class="deploy-field"><span>名称</span><input class="text-input" id="mcpNameInp" placeholder="如 sqlite-helper / my-mcp" autocomplete="off" /></label>
              <label class="deploy-field">
                <span>传输类型</span>
                <select class="text-input" id="mcpTransportSel">
                  <option value="stdio">stdio（本机命令）</option>
                  <option value="http">http（Streamable HTTP URL）</option>
                </select>
              </label>
              <label class="deploy-field"><span id="mcpCmdOrUrlLbl">启动命令</span><input class="text-input" id="mcpCmdOrUrlInp" placeholder="如 python3 或 npx" autocomplete="off" /></label>
              <label class="deploy-field" id="mcpArgsField"><span>命令参数（空格分隔）</span><input class="text-input" id="mcpArgsInp" placeholder="如 /path/to/server.py" autocomplete="off" /></label>
              <div class="deploy-actions">
                <button class="studio-generate-btn ext-save-btn" id="mcpSaveBtn" type="button" style="flex:1">保存 MCP 服务器</button>
                <button class="btn ghost sm" id="mcpProbeAllBtn" type="button">检测全部工具</button>
              </div>
            </div>
            <div class="deploy-list" id="mcpList"></div>
          </div>
        </section>
      </div>

      <nav class="studio-bottom-tabs" role="tablist" aria-label="AI 创作视图">
        <button class="studio-tab-btn active" id="studioTabCreate" type="button" data-studio-tab="create">创作</button>
        <button class="studio-tab-btn" id="studioTabAssets" type="button" data-studio-tab="assets">
          资产 <span class="studio-tab-badge" id="studioAssetBadge" hidden>0</span>
        </button>
        <button class="studio-tab-btn" id="studioTabGallery" type="button" data-studio-tab="gallery">
          画廊 <span class="studio-tab-badge" id="studioGalleryBadge" hidden>0</span>
        </button>
        <button class="studio-tab-btn" id="studioTabDeploy" type="button" data-studio-tab="deploy">模型</button>
      </nav>

      <div class="sheet" id="studioSheet" hidden>
        <div class="sheet-backdrop" data-close-studio-sheet></div>
        <div class="sheet-card" role="dialog" aria-modal="true">
          <div class="sheet-handle"></div>
          <div class="sheet-head">
            <h2 id="studioSheetTitle">配置</h2>
            <button class="icon-btn small" type="button" id="studioSheetCloseBtn" aria-label="关闭">
              <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 6l12 12M18 6 6 18" /></svg>
            </button>
          </div>
          <div class="sheet-body" id="studioSheetBody"></div>
        </div>
      </div>

      <div class="studio-lb" id="studioLightbox" hidden>
        <div class="studio-lb-top">
          <button class="icon-btn small" id="studioLbCloseBtn" type="button" aria-label="关闭">
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 6l12 12M18 6 6 18" /></svg>
          </button>
          <span id="studioLbCounter" style="font-size:12.5px;color:var(--text-2)">1 / 1</span>
          <div style="display:flex;gap:6px;align-items:center">
            <button class="btn ghost sm" id="studioLbZoomBtn" type="button" hidden>1x</button>
            <button class="btn ghost sm" id="studioLbMetaToggleBtn" type="button">参数</button>
            <a class="icon-btn small" id="studioLbDownload" href="#" download aria-label="下载">
              <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 3v12m0 0 4-4m-4 4-4-4M4 19h16" /></svg>
            </a>
            <button class="icon-btn small" id="studioLbDeleteBtn" type="button" aria-label="删除">
              <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M4 7h16M9 7V4h6v3m-7 3v8m4-8v8m4-8v8M6 7l1 13h10l1-13" /></svg>
            </button>
          </div>
        </div>
        <div class="studio-lb-stage" id="studioLbStage">
          <button class="studio-lb-nav prev" id="studioLbPrev" type="button" aria-label="上一张">‹</button>
          <div class="studio-lb-slide" id="studioLbSlide">
            <img id="studioLbImg" alt="" draggable="false" />
            <video id="studioLbVideo" controls playsinline preload="metadata" hidden></video>
            <div class="studio-lb-audio-wrap" id="studioLbAudioWrap" hidden>
              <div class="studio-lb-audio-icon">🎵</div>
              <div class="studio-lb-audio-title" id="studioLbAudioTitle">AI 音乐生成</div>
              <div class="studio-lb-audio-sub" id="studioLbAudioSub"></div>
              <audio id="studioLbAudio" controls preload="metadata"></audio>
            </div>
          </div>
          <button class="studio-lb-nav next" id="studioLbNext" type="button" aria-label="下一张">›</button>
        </div>
        <div class="studio-lb-meta" id="studioLbMeta" hidden></div>
        <div class="studio-lb-actions">
          <button class="btn ghost" id="studioLbRegenBtn" type="button">再抽一批</button>
          <button class="btn ghost" id="studioLbSeedEditBtn" type="button">锁Seed</button>
          <button class="btn ghost" id="studioLbReverseBtn" type="button">反推词</button>
          <button class="btn ghost" id="studioLbPostBtn" type="button">✨ 后处理</button>
          <button class="btn primary" id="studioLbUseRefBtn" type="button">作参考图</button>
        </div>
      </div>

      <input type="file" id="studioRefFileInput" accept="image/png,image/jpeg,image/webp" multiple hidden />
      <input type="file" id="studioReverseFileInput" accept="image/png,image/jpeg,image/webp" hidden />
      <input type="file" id="studioVideoFileInput" accept="video/mp4,video/quicktime,video/webm,video/x-matroska,.mp4,.mov,.webm,.mkv" hidden />
      <input type="file" id="studioAudioFileInput" accept="audio/*,.mp3,.wav,.flac,.ogg,.m4a,.aac,.opus" hidden />
    `;

    $('studioBackBtn').addEventListener('click', () => {
      if (host().isMobileNav && host().isMobileNav()) {
        host().showMobileList();
      } else {
        closeStudio();
      }
    });
    $('studioCapsuleBtn').addEventListener('click', () => {
      const r = currentRecipe();
      if (r && r.engine === 'bailian_bl') openChannelsSheet();
      else if (r && r.engine === 'local_ffmpeg') toast('本地 FFmpeg 工具在本机实时运行，零算力秒出，无需 Colab 显卡');
      else openGPUSettingsSheet();
    });
    $('studioTabCreate').addEventListener('click', () => setActiveTab('create'));
    $('studioTabAssets').addEventListener('click', () => setActiveTab('assets'));
    $('studioTabGallery').addEventListener('click', () => setActiveTab('gallery'));
    $('studioDeskGalleryBtn').addEventListener('click', () => setActiveTab('gallery'));
    $('studioDeskAssetsBtn').addEventListener('click', () => setActiveTab('assets'));
    $('studioTabDeploy').addEventListener('click', () => setActiveTab('deploy'));
    $('studioDeskDeployBtn').addEventListener('click', () => setActiveTab('deploy'));
    $('deployPresetSel').addEventListener('change', (ev) => {
      st.deployPresetId = ev.target.value;
      ensureDeployGpuSelection();
      renderDeployPane();
    });
    $('deployGpuSel').addEventListener('change', (ev) => {
      st.deployGpuType = ev.target.value;
      renderDeployPane();
    });
    $('deployNameInp').addEventListener('input', (ev) => { st.deployName = ev.target.value; });
    $('deploySubmitBtn').addEventListener('click', () => submitDeploy());
    $('deployList').addEventListener('click', (ev) => {
      const btn = ev.target.closest('[data-deploy-action]');
      if (!btn) return;
      const id = btn.dataset.deployId;
      const act = btn.dataset.deployAction;
      if (act === 'stop') stopDeployment(id, btn);
      else if (act === 'logs') toggleDeployLogs(id);
      else if (act === 'copy') copyDeployUrl(id);
    });
    $('extSaveBtn').addEventListener('click', () => saveExtProvider());
    $('extCancelBtn').addEventListener('click', () => resetExtForm());
    $('extList').addEventListener('click', (ev) => {
      const btn = ev.target.closest('[data-ext-action]');
      if (!btn) return;
      const id = btn.dataset.extId;
      const act = btn.dataset.extAction;
      if (act === 'edit') editExtProvider(id);
      else if (act === 'delete') deleteExtProvider(id, btn);
      else if (act === 'models') fetchExtModels(id, btn);
    });
    $('extList').addEventListener('change', (ev) => {
      const sel = ev.target.closest('[data-ext-model]');
      if (!sel) return;
      updateExtModel(sel.dataset.extModel, sel.value);
    });
    $('mcpTransportSel').addEventListener('change', () => syncMcpFormType());
    $('mcpSaveBtn').addEventListener('click', () => saveMcpServer());
    $('mcpProbeAllBtn').addEventListener('click', () => refreshMcpServers(true, $('mcpProbeAllBtn')));
    $('mcpList').addEventListener('click', (ev) => {
      const btn = ev.target.closest('[data-mcp-action]');
      if (!btn) return;
      const name = btn.dataset.mcpName;
      const act = btn.dataset.mcpAction;
      if (act === 'probe') refreshMcpServers(true, btn);
      else if (act === 'toggle') toggleMcpDisabled(name, btn);
      else if (act === 'delete') deleteMcpServer(name, btn);
    });
    $('studioAssetSearchInp').addEventListener('input', (ev) => {
      st.assetSearch = ev.target.value || '';
      renderAssetsPane();
    });
    $('studioGenerateBtn').addEventListener('click', () => submitCurrentJob());
    $('studioSheetCloseBtn').addEventListener('click', closeSheet);
    $('studioSheet').addEventListener('click', (ev) => {
      if (ev.target.closest('[data-close-studio-sheet]')) closeSheet();
    });

    $('studioLbCloseBtn').addEventListener('click', closeLightbox);
    $('studioLbPrev').addEventListener('click', () => stepLightbox(-1));
    $('studioLbNext').addEventListener('click', () => stepLightbox(1));
    $('studioLbZoomBtn').addEventListener('click', () => resetLbZoom(true));
    $('studioLbMetaToggleBtn').addEventListener('click', () => {
      st.lightboxMetaOpen = !st.lightboxMetaOpen;
      $('studioLbMeta').hidden = !st.lightboxMetaOpen;
    });
    $('studioLbDeleteBtn').addEventListener('click', deleteCurrentLightboxOutput);
    $('studioLbRegenBtn').addEventListener('click', () => lightboxAction('regen'));
    $('studioLbSeedEditBtn').addEventListener('click', () => lightboxAction('seed_edit'));
    $('studioLbReverseBtn').addEventListener('click', () => lightboxAction('reverse'));
    $('studioLbPostBtn').addEventListener('click', () => lightboxAction('post'));
    $('studioLbUseRefBtn').addEventListener('click', () => lightboxAction('use_ref'));
    bindLightboxGestures();
  }

  function setActiveTab(tab) {
    if (tab === 'gallery' || tab === 'assets') {
      st.activeTab = tab;
      st.desktopRight = tab;
    } else if (tab === 'deploy') {
      st.activeTab = 'deploy';
    } else {
      st.activeTab = 'create';
    }
    const root = $('studioView');
    if (root) {
      root.dataset.activeTab = st.activeTab;
      root.dataset.desktopRight = st.desktopRight;
    }
    $('studioTabCreate')?.classList.toggle('active', st.activeTab === 'create');
    $('studioTabAssets')?.classList.toggle('active', st.activeTab === 'assets');
    $('studioTabGallery')?.classList.toggle('active', st.activeTab === 'gallery');
    $('studioTabDeploy')?.classList.toggle('active', st.activeTab === 'deploy');
    $('studioDeskGalleryBtn')?.classList.toggle('active', st.activeTab !== 'deploy' && st.desktopRight === 'gallery');
    $('studioDeskAssetsBtn')?.classList.toggle('active', st.activeTab !== 'deploy' && st.desktopRight === 'assets');
    $('studioDeskDeployBtn')?.classList.toggle('active', st.activeTab === 'deploy');
    if (st.activeTab === 'gallery') {
      st.unseenOutputs = 0;
      renderGalleryBadge();
    }
    if (st.activeTab === 'deploy') {
      refreshDeployments();
    }
  }

  function formatCountdown(iso) {
    if (!iso) return '';
    const diff = Math.max(0, Math.floor((Date.parse(iso) - Date.now()) / 1000));
    const m = Math.floor(diff / 60);
    const s = diff % 60;
    return String(m).padStart(2, '0') + ':' + String(s).padStart(2, '0');
  }

  function tokenPlanMinLeftPct(ch) {
    const buckets = ch && ch.quota && ch.quota.buckets ? ch.quota.buckets : [];
    const b5h = buckets.find((b) => b.id === '5h') || buckets[0];
    if (!b5h || b5h.remainingFraction === undefined || b5h.remainingFraction === null) return null;
    return Math.max(0, Math.min(100, Math.round(b5h.remainingFraction * 100)));
  }

  function shortFamilyLabel(fam) {
    const map = {
      z_image: 'ZIT',
      'qwen_image_2.1': '千问2.1',
      krea2: 'Krea2',
      moss_image: 'MOSS',
      flux2_klein: 'F2K',
      minimax_h3: 'H3生图',
      minimax_h3_video: 'H3视频',
      viggle_remake: 'Viggle',
      minimax_music3: 'Music3',
      local_tools: '本地FFmpeg',
      vlm_reverse: 'VLM反推'
    };
    return map[fam] || fam || '';
  }

  function activeGpuLeases() {
    const arr = st.gpu && Array.isArray(st.gpu.activeLeases) ? st.gpu.activeLeases : [];
    const list = arr.length ? arr : (st.gpu && st.gpu.activeLease ? [st.gpu.activeLease] : []);
    return list.filter((l) => l && l.status && l.status !== 'stopped' && l.status !== 'error');
  }

  function leaseForGpu(gpuId) {
    const target = String(gpuId || '').toUpperCase();
    return activeGpuLeases().find((l) => String(l.gpuType || '').toUpperCase() === target) || null;
  }

  function formatColabProviderBtnLabel() {
    const leases = activeGpuLeases();
    const readyLease = leases.find((l) => l.status === 'ready');
    if (leases.length > 1) return `⚡ Colab (${leases.length}卡运行)`;
    if (readyLease) return `⚡ Colab ${readyLease.gpuType || 'L4'} 热卡`;
    if (leases.length === 1) return `⚡ Colab ${leases[0].gpuType || 'L4'} 运行中`;
    return '⚡ Colab GPU 本地';
  }

  function renderColabGpuStatusBox(wrap, state, modeLabel, onSelect) {
    wrap.innerHTML = '';
    wrap.appendChild(mk('strong', '', '⚡ 选择 Colab 显卡（支持多规格并行）'));
    const gpuRow = mk('div', 'studio-mini-pills');
    colabGpus().forEach((g) => {
      const gl = leaseForGpu(g.id);
      let pillText = g.id;
      if (gl && gl.status === 'ready' && gl.loadedFamily === 'vlm_reverse') pillText += ' · VLM热';
      else if (gl && gl.status === 'ready') pillText += ' · 热卡';
      else if (gl && (gl.status === 'busy' || gl.status === 'starting')) pillText += ' · 运行中';
      const gb = mk('button', 'studio-mini-pill' + (state.gpuType === g.id ? ' active' : ''), pillText);
      gb.type = 'button';
      gb.title = g.desc;
      gb.addEventListener('click', () => {
        state.gpuType = g.id;
        if (onSelect) onSelect(g.id);
      });
      gpuRow.appendChild(gb);
    });
    wrap.appendChild(gpuRow);

    const selLease = leaseForGpu(state.gpuType);
    if (selLease && (selLease.status === 'busy' || selLease.status === 'starting')) {
      wrap.appendChild(mk('small', '', `⚠ ${selLease.gpuType} (${selLease.sessionName}) 正在执行任务，可点选上方其他空闲显卡并行${modeLabel}，或切百炼通道秒出。`));
    } else if (selLease) {
      const isHotVlm = selLease.loadedFamily === 'vlm_reverse';
      const loadedList = Array.isArray(selLease.loadedModels) && selLease.loadedModels.length
        ? ('（' + selLease.loadedModels[0] + '）')
        : '';
      wrap.appendChild(mk('small', '', isHotVlm
        ? `⚡ 复用热卡 ${selLease.sessionName} (${selLease.gpuType})：常驻 llama-server (8189) 热驻留在线${loadedList}，${modeLabel}秒级直出！`
        : `⚡ 复用热卡 ${selLease.sessionName} (${selLease.gpuType})：首次腾出 ComfyUI 显存并常驻 llama-server 3 分钟（不影响其他运行中的显卡）。`));
    } else {
      wrap.appendChild(mk('small', '', `将按需拉起 Colab ${state.gpuType} 显卡并常驻 3 分钟（不同规格显卡并行互不抢占）。`));
    }
  }

  function renderCapsule() {
    const btn = $('studioCapsuleBtn');
    const mainEl = $('studioCapsuleMain');
    const subEl = $('studioCapsuleSub');
    if (!btn || !mainEl || !subEl) return;

    function setCapsule(tone, mainText, subText) {
      btn.dataset.tone = tone;
      mainEl.textContent = mainText;
      if (subText) {
        subEl.hidden = false;
        subEl.textContent = subText;
        btn.title = `${mainText} · ${subText}`;
      } else {
        subEl.hidden = true;
        subEl.textContent = '';
        btn.title = mainText;
      }
    }

    const r = currentRecipe();
    if (r && r.engine === 'local_ffmpeg') {
      setCapsule('hot', '⚡ 本地 FFmpeg', '零算力秒出');
      return;
    }
    if (r && r.engine === 'bailian_bl') {
      const ch = currentChannel();
      if (!ch) {
        setCapsule('offline', '☁️ 百炼未配置', '点击检查配置');
        return;
      }
      if (!ch.online) {
        setCapsule('offline', `⚠ ${ch.label}`, '离线');
      } else if (ch.kind === 'token_plan') {
        const pct = tokenPlanMinLeftPct(ch);
        setCapsule('online', '☁️ Token Plan', pct !== null ? `5h 余 ${pct}%` : '在线');
      } else if (ch.payAsYouGo) {
        setCapsule('payg', '💰 API 直连', '按量计费');
      } else {
        setCapsule('online', `☁️ ${ch.label}`, '在线');
      }
      return;
    }

    const leases = activeGpuLeases();
    if (!leases.length) {
      const gpu = st.selectedGpuType || st.settings.defaultGpu || 'L4';
      setCapsule('offline', `⚡ ${gpu} 未开机`, '点击选卡/设置');
      return;
    }
    if (leases.length === 1) {
      const lease = leases[0];
      if (lease.status === 'busy' || lease.status === 'starting') {
        setCapsule('busy', `⚡ ${lease.gpuType || 'L4'} 运行中`, shortFamilyLabel(lease.loadedFamily) || '正在执行…');
        return;
      }
      const rem = lease.expiresAt ? formatCountdown(lease.expiresAt) : '';
      const sub = [shortFamilyLabel(lease.loadedFamily), rem].filter(Boolean).join(' · ') || '待命中';
      setCapsule('hot', `⚡ ${lease.gpuType || 'L4'} 热卡`, sub);
      return;
    }
    const busyCount = leases.filter((l) => l.status === 'busy' || l.status === 'starting').length;
    const summary = leases.map((l) => {
      const gt = String(l.gpuType || 'GPU').toUpperCase();
      return (l.status === 'busy' || l.status === 'starting') ? `${gt}运行` : `${gt}热`;
    }).join(' · ');
    setCapsule(busyCount > 0 ? 'busy' : 'hot', busyCount > 0 ? `⚡ ${leases.length}卡 (${busyCount}忙)` : `⚡ ${leases.length}张热卡`, summary);
  }

  function renderEngineFilter() {
    const row = $('studioEngineFilter');
    if (!row) return;
    row.innerHTML = '';
    const opts = [
      { id: 'all', label: '全部配方' },
      { id: 'bailian_bl', label: '☁️ 百炼' },
      { id: 'generate', label: '⚡ 文生图' },
      { id: 'edit', label: '✂️ 编辑/重绘' },
      { id: 'video', label: '🎬 视频' },
      { id: 'audio', label: '🎵 音乐' },
      { id: 'tools', label: '✨ 工具/放大' }
    ];
    opts.forEach((o) => {
      const b = mk('button', 'studio-pill' + (st.engineFilter === o.id ? ' active' : ''), o.label);
      b.type = 'button';
      b.addEventListener('click', () => {
        st.engineFilter = o.id;
        renderAll();
      });
      row.appendChild(b);
    });
    const impBtn = mk('button', 'studio-pill studio-import-pill', '+ 导入流');
    impBtn.type = 'button';
    impBtn.title = '导入 ComfyUI API JSON 或读取 PNG 原图工作流';
    impBtn.addEventListener('click', () => openWorkflowImportSheet());
    row.appendChild(impBtn);
  }

  function renderRecipeStrip() {
    const strip = $('studioRecipeStrip');
    if (!strip) return;
    strip.innerHTML = '';
    const hotFamilies = new Set(
      activeGpuLeases()
        .filter((l) => l.status === 'ready' && l.loadedFamily)
        .map((l) => l.loadedFamily)
    );
    const list = st.recipes.filter((r) => {
      if (st.engineFilter === 'all') return true;
      if (st.engineFilter === 'bailian_bl') return r.engine === 'bailian_bl';
      if (st.engineFilter === 'generate') return r.engine === 'colab_comfy' && (!r.category || r.category === 'generate');
      if (st.engineFilter === 'edit') return r.category === 'edit';
      if (st.engineFilter === 'video') return r.mediaType === 'video' || r.category === 'video';
      if (st.engineFilter === 'audio') return r.mediaType === 'audio' || r.category === 'audio';
      if (st.engineFilter === 'tools') return r.category === 'tools';
      return r.engine === st.engineFilter;
    });
    list.sort((a, b) => {
      const ah = hotFamilies.has(a.family) ? 0 : 1;
      const bh = hotFamilies.has(b.family) ? 0 : 1;
      if (ah !== bh) return ah - bh;
      return (a.order || 0) - (b.order || 0);
    });
    if (!list.length) {
      strip.appendChild(mk('div', 'studio-empty', '暂无匹配配方'));
      return;
    }
    if (!list.some((r) => r.id === st.selectedRecipeId)) {
      st.selectedRecipeId = list[0].id;
    }
    list.forEach((r) => {
      const card = mk('button', 'studio-recipe-card' + (r.id === st.selectedRecipeId ? ' active' : ''));
      card.type = 'button';
      const top = mk('div', 'studio-recipe-top');
      const isHot = r.engine === 'local_ffmpeg' || hotFamilies.has(r.family);
      const badgeCls = isHot ? 'studio-recipe-badge hot' : r.engine === 'bailian_bl' ? 'studio-recipe-badge cloud' : 'studio-recipe-badge';
      const baseBadge = r.engine === 'local_ffmpeg'
        ? '🎞️ 本地零算力'
        : (isHot ? '⚡ 热卡' : r.engine === 'bailian_bl' ? '☁️ 百炼' : `⚡ ${shortFamilyLabel(r.family) || 'Colab'}`);
      const badgeTxt = r.mediaType === 'video' ? `🎬 ${baseBadge}` : (r.mediaType === 'audio' ? `🎵 ${baseBadge}` : baseBadge);
      top.appendChild(mk('span', badgeCls, badgeTxt));
      if (!r.builtin) top.appendChild(mk('span', 'studio-recipe-badge', '自定义'));
      card.appendChild(top);
      card.appendChild(mk('div', 'studio-recipe-title', r.name));
      card.appendChild(mk('div', 'studio-recipe-sub', r.subtitle || ''));
      card.addEventListener('click', () => {
        st.selectedRecipeId = r.id;
        renderAll();
      });
      strip.appendChild(card);
    });
  }

  function openSavePresetSheet(recipe) {
    if (!recipe) return;
    const MEDIA_TYPES = new Set(['image_single', 'image_list', 'video_single', 'video_list', 'audio_single', 'mask_canvas']);
    const formVals = ensureFormState(recipe);
    const snapshot = {};
    (recipe.inputs || []).forEach((inp) => {
      if (!inp || !inp.key || MEDIA_TYPES.has(inp.type)) return;
      const val = formVals[inp.key];
      if (val === undefined) return;
      if (inp.key === 'seed' && Number(val) === -1) return;
      if (inp.key === 'prompt' && !String(val || '').trim()) return;
      snapshot[inp.key] = JSON.parse(JSON.stringify(val));
    });

    openSheet('保存当前参数为预设 · ' + recipe.name, (body) => {
      const nameLbl = mk('label', 'field-label', '预设名称');
      const nameInp = document.createElement('input');
      nameInp.className = 'text-input';
      nameInp.placeholder = '例如：我的夜景四步调色';

      const idLbl = mk('label', 'field-label', '预设 ID（可选，留空自动生成）');
      const idInp = document.createElement('input');
      idInp.className = 'text-input';
      idInp.placeholder = '仅支持小写字母、数字、下划线或连字符';

      const valLbl = mk('label', 'field-label', '捕获的参数快照 JSON（可微调）');
      const valTa = document.createElement('textarea');
      valTa.className = 'studio-textarea';
      valTa.style.minHeight = '140px';
      valTa.style.fontFamily = 'var(--font-mono)';
      valTa.value = JSON.stringify(snapshot, null, 2);

      const saveBtn = mk('button', 'btn primary wide', '💾 保存预设（立即热生效）');
      saveBtn.type = 'button';
      saveBtn.style.marginTop = '10px';
      saveBtn.addEventListener('click', async () => {
        const label = nameInp.value.trim();
        if (!label) {
          toast('请先填写预设名称');
          return;
        }
        let parsedVals = {};
        try {
          parsedVals = JSON.parse(valTa.value || '{}');
        } catch (err) {
          toast('参数快照 JSON 格式有误: ' + err.message, 'error');
          return;
        }
        saveBtn.disabled = true;
        try {
          const res = await api('/api/studio/recipes/' + encodeURIComponent(recipe.id) + '/presets', {
            method: 'POST',
            body: { id: idInp.value.trim(), label, values: parsedVals }
          });
          if (res && res.recipe) {
            const idx = st.recipes.findIndex((x) => x.id === res.recipe.id);
            if (idx >= 0) st.recipes[idx] = res.recipe;
            renderCreateForm();
          }
          toast('预设已保存，即时生效');
          closeSheet();
        } catch (err) {
          toast((err && err.message) || '保存预设失败', 'error');
        } finally {
          saveBtn.disabled = false;
        }
      });

      body.append(nameLbl, nameInp, idLbl, idInp, valLbl, valTa, saveBtn);
    });
  }

  function renderPresetStrip(recipe) {
    const strip = $('studioPresetStrip');
    if (!strip) return;
    strip.innerHTML = '';
    const presets = (recipe && recipe.presets) || [];
    const hasInputs = Boolean(recipe && Array.isArray(recipe.inputs) && recipe.inputs.length > 0);
    if (!presets.length && !hasInputs) {
      strip.hidden = true;
      return;
    }
    strip.hidden = false;
    const activeId = st.activePresetByRecipe[recipe.id] || '';
    presets.forEach((p) => {
      const chip = mk('button', 'studio-preset-chip' + (activeId === p.id ? ' active' : ''), p.label);
      chip.type = 'button';
      chip.addEventListener('click', () => {
        const form = ensureFormState(recipe);
        Object.assign(form, JSON.parse(JSON.stringify(p.values || {})));
        st.activePresetByRecipe[recipe.id] = p.id;
        renderCreateForm();
      });
      strip.appendChild(chip);
    });
    if (hasInputs) {
      const addChip = mk('button', 'studio-preset-chip', '+ 存预设');
      addChip.type = 'button';
      addChip.title = '把当前参数存为一键预设（热生效）';
      addChip.addEventListener('click', () => openSavePresetSheet(recipe));
      strip.appendChild(addChip);
    }
  }

  function renderGuardAndCTA(recipe) {
    const wrap = $('studioGuardWrap');
    const btn = $('studioGenerateBtn');
    if (!wrap || !btn) return;
    wrap.innerHTML = '';
    if (!recipe) {
      btn.disabled = true;
      return;
    }
    btn.disabled = false;
    const form = ensureFormState(recipe);
    if (recipe.engine === 'local_ffmpeg') {
      wrap.appendChild(mk('div', 'studio-warning-pill', '⚡ 本机 FFmpeg 零算力秒出，不消耗 Colab CU / 百炼额度'));
      const opNames = { trim: '精确裁切', split_even: '均匀分段', split_scene: '镜头拆段', merge: '多段拼接' };
      btn.dataset.tone = 'hot';
      btn.textContent = `🎞️ 立即本地${opNames[form.op || 'trim'] || '处理'}`;
      return;
    }
    const isVideo = recipe.mediaType === 'video';
    const isAudio = recipe.mediaType === 'audio';
    const unit = isAudio ? '首音乐' : (isVideo ? '段视频' : '张');
    const count = (isVideo || isAudio)
      ? (recipe.engine === 'bailian_bl' ? 1 : Number(form.batch || 1))
      : (recipe.engine === 'bailian_bl' ? Number(form.n || 1) : Number(form.batch || 1));

    if (recipe.engine === 'bailian_bl') {
      const ch = currentChannel();
      const cap = checkRecipeCapability(recipe, ch);
      if (!cap.ok) {
        const banner = mk('div', 'studio-guard-banner');
        banner.appendChild(mk('div', '', cap.msg));
        if (cap.requiresSwitch) {
          const sw = mk('button', 'btn primary sm', '切至 API 直连 (按量)');
          sw.type = 'button';
          sw.addEventListener('click', () => {
            st.selectedChannelId = 'default';
            renderAll();
          });
          banner.appendChild(sw);
        }
        wrap.appendChild(banner);
        btn.disabled = true;
        btn.dataset.tone = '';
        btn.textContent = '当前通道不可用';
        return;
      }
      if (ch.payAsYouGo) {
        btn.dataset.tone = 'payg';
        btn.textContent = `💰 用 API 直连(按量) 生成 · ${count} ${unit}`;
      } else {
        btn.dataset.tone = '';
        btn.textContent = `☁️ 用 ${ch.label} 生成 · ${count} ${unit}`;
      }
      return;
    }

    const vals = ensureFormState(recipe);
    const targetGpu = String(st.selectedGpuType || st.settings.defaultGpu || 'L4').toUpperCase();
    const targetLease = leaseForGpu(targetGpu);
    const otherActiveCount = activeGpuLeases().filter((l) => String(l.gpuType || '').toUpperCase() !== targetGpu).length;
    const gpuMeta = colabGpuInfo(targetGpu);
    const telaGpus = colabGpus().filter((g) => Boolean(g.telaSupported)).map((g) => g.id);
    const telaGpuSet = telaGpus.length ? telaGpus : ['L4', 'G4'];
    const isTelaRecipe = isTelaSupportedRecipe(recipe);
    const backendSel = String(vals.runtime_backend || 'auto').toLowerCase();
    const hasTelaField = isFieldVisible(recipe, { key: 'runtime_backend' }, vals) || !((recipe.inputs || []).some((i) => i.key === 'runtime_backend'));
    const wantsTela = isTelaRecipe && backendSel !== 'comfyui' && hasTelaField;
    if (isTelaRecipe && backendSel === 'tela' && !telaGpuSet.includes(targetGpu)) {
      wrap.appendChild(mk('div', 'studio-warning-pill', `⚠️ Tela 预编译引擎仅支持 ${telaGpuSet.join(' / ')}，当前所选 ${targetGpu} 无法运行，请切换显卡或将推理引擎设为「自动」`));
    } else if (wantsTela && telaGpuSet.includes(targetGpu)) {
      wrap.appendChild(mk('div', 'studio-warning-pill', `⚡ 将使用 Tela 裸金属 C++ 引擎在 ${targetGpu} 运行（低显存流式加速）`));
    } else if (Number(recipe.minVramGb || 0) >= 40 && (gpuMeta && Number(gpuMeta.vramGb || 0) > 0 ? Number(gpuMeta.vramGb) < Number(recipe.minVramGb) : !['G4', 'A100', 'H100'].includes(targetGpu))) {
      wrap.appendChild(mk('div', 'studio-warning-pill', `💡 此配方显存需求 ≥${recipe.minVramGb}GB，当前所选 ${targetGpu} 易爆显存，建议切至 G4 / A100 / H100，或在 L4 开启 Tela 引擎`));
    }
    if (targetLease && targetLease.status === 'ready') {
      btn.dataset.tone = 'hot';
      btn.textContent = `⚡ 热卡 ${targetGpu} 生成 · ${count} ${unit}`;
    } else if (targetLease && (targetLease.status === 'busy' || targetLease.status === 'starting')) {
      btn.dataset.tone = gpuMeta && gpuMeta.paid ? 'payg' : '';
      btn.textContent = `⚡ 排队 ${targetGpu} 生成 · ${count} ${unit}`;
    } else if (otherActiveCount > 0) {
      btn.dataset.tone = gpuMeta && gpuMeta.paid ? 'payg' : '';
      btn.textContent = `⚡ 并行启动 ${targetGpu} 生成 · ${count} ${unit}`;
    } else {
      btn.dataset.tone = gpuMeta && gpuMeta.paid ? 'payg' : '';
      btn.textContent = `⚡ 启动 ${targetGpu} 生成 · ${count} ${unit}`;
    }
  }

  function isTelaSupportedRecipe(recipe) {
    if (!recipe) return false;
    if (recipe.telaSupported) return true;
    return Array.isArray(recipe.inputs) && recipe.inputs.some((i) => i && i.key === 'runtime_backend');
  }

  function formatRecipeRefTag(recipe, idx) {
    const fmt = recipe && typeof recipe.refTagFormat === 'string' && recipe.refTagFormat.trim()
      ? recipe.refTagFormat.trim()
      : '<image{n}>';
    return fmt.replace(/\{n\}/g, String(idx + 1));
  }

  function evaluateShowWhen(conds, vals) {
    if (!Array.isArray(conds) || !conds.length) return true;
    const v = vals || {};
    return conds.every((c) => {
      if (!c || !c.field) return true;
      const cur = v[c.field];
      const str = cur === undefined || cur === null ? '' : String(cur).trim();
      const nonEmpty = Array.isArray(cur)
        ? cur.some((x) => !!String(x || '').trim())
        : (typeof cur === 'boolean' ? cur : str !== '');
      if (c.notEmpty && !nonEmpty) return false;
      if (c.empty && nonEmpty) return false;
      if (c.equals !== undefined && cur !== c.equals && String(cur) !== String(c.equals)) return false;
      if (c.notEquals !== undefined && (cur === c.notEquals || String(cur) === String(c.notEquals))) return false;
      if (Array.isArray(c.in) && c.in.length && !c.in.map(String).includes(String(cur))) return false;
      if (c.gt !== undefined && c.gt !== null) {
        const n = Number(cur);
        if (!Number.isFinite(n) || !(n > Number(c.gt))) return false;
      }
      if (c.lte !== undefined && c.lte !== null) {
        const n = Number(cur);
        if (!Number.isFinite(n) || !(n <= Number(c.lte))) return false;
      }
      return true;
    });
  }

  function isFieldVisible(recipe, inp, vals) {
    if (!recipe || !inp) return false;
    const v = vals || {};
    if (Array.isArray(inp.showWhen) && inp.showWhen.length) {
      return evaluateShowWhen(inp.showWhen, v);
    }
    if (inp.key === 'denoise' && !inp.advanced) {
      return Array.isArray(v.images) && v.images.length > 0;
    }
    return true;
  }

  function renderCreateForm() {
    const formEl = $('studioForm');
    if (!formEl) return;
    formEl.innerHTML = '';
    const recipe = currentRecipe();
    renderPresetStrip(recipe);
    renderGuardAndCTA(recipe);
    if (!recipe) return;

    const vals = ensureFormState(recipe);
    const inputs = recipe.inputs || [];

    // 1. Primary visible fields: image_list, image_single, video_single, mask_canvas, text & textarea
    inputs.forEach((inp) => {
      if (inp.advanced || !isFieldVisible(recipe, inp, vals)) return;
      if (inp.type === 'image_list') {
        const block = mk('div', 'studio-block');
        const head = mk('div', 'studio-block-head');
        head.appendChild(mk('label', '', inp.label + (inp.required ? ' *' : '')));
        block.appendChild(head);

        const strip = mk('div', 'studio-ref-strip');
        const list = Array.isArray(vals[inp.key]) ? vals[inp.key] : [];
        list.forEach((p, idx) => {
          const item = mk('div', 'studio-ref-thumb');
          const img = document.createElement('img');
          img.src = thumbUrl(p, 240);
          img.alt = '';
          item.appendChild(img);
          item.appendChild(mk('span', 'studio-ref-idx', formatRecipeRefTag(recipe, idx)));
          const rm = mk('button', 'studio-ref-rm', '×');
          rm.type = 'button';
          rm.addEventListener('click', () => {
            vals[inp.key] = list.filter((_, i) => i !== idx);
            renderCreateForm();
          });
          item.appendChild(rm);
          strip.appendChild(item);
        });

        const maxImgs = Number(inp.max || 4);
        if (list.length < maxImgs) {
          const addAlbum = mk('button', 'studio-ref-add', '+ 相册');
          addAlbum.type = 'button';
          addAlbum.addEventListener('click', () => pickAlbumRefs(recipe.id, inp.key, maxImgs));
          strip.appendChild(addAlbum);

          const addGallery = mk('button', 'studio-ref-add', '+ 画廊');
          addGallery.type = 'button';
          addGallery.addEventListener('click', () => openGalleryRefPicker(recipe.id, inp.key, maxImgs));
          strip.appendChild(addGallery);
        }
        block.appendChild(strip);
        formEl.appendChild(block);
      } else if (inp.type === 'image_single') {
        const block = mk('div', 'studio-block');
        const head = mk('div', 'studio-block-head');
        head.appendChild(mk('label', '', inp.label + (inp.required ? ' *' : '')));
        block.appendChild(head);

        const strip = mk('div', 'studio-ref-strip');
        const curPath = typeof vals[inp.key] === 'string' ? vals[inp.key] : '';
        if (curPath) {
          const item = mk('div', 'studio-ref-thumb');
          const img = document.createElement('img');
          img.src = thumbUrl(curPath, 240);
          img.alt = '';
          item.appendChild(img);
          const singleTag = recipe.mediaType === 'video' ? (inp.key === 'end_image' ? '尾帧' : inp.key === 'source_image' ? '首帧/参考' : '原图') : '原图';
          item.appendChild(mk('span', 'studio-ref-idx', singleTag));
          const rm = mk('button', 'studio-ref-rm', '×');
          rm.type = 'button';
          rm.title = '清除图片';
          rm.addEventListener('click', () => {
            vals[inp.key] = '';
            if (recipe.id === 'colab_inpaint_outpaint' && inp.key === 'source_image') vals.mask_image = '';
            renderCreateForm();
          });
          item.appendChild(rm);
          strip.appendChild(item);
        }
        const addAlbum = mk('button', 'studio-ref-add', curPath ? '换相册' : '+ 相册');
        addAlbum.type = 'button';
        addAlbum.addEventListener('click', () => pickSingleImage(recipe.id, inp.key));
        strip.appendChild(addAlbum);

        const addGallery = mk('button', 'studio-ref-add', curPath ? '换画廊' : '+ 画廊');
        addGallery.type = 'button';
        addGallery.addEventListener('click', () => openGallerySinglePicker(recipe.id, inp.key));
        strip.appendChild(addGallery);

        block.appendChild(strip);
        formEl.appendChild(block);
      } else if (inp.type === 'video_single') {
        const block = mk('div', 'studio-block');
        const head = mk('div', 'studio-block-head');
        head.appendChild(mk('label', '', inp.label + (inp.required ? ' *' : '')));
        block.appendChild(head);

        const strip = mk('div', 'studio-ref-strip');
        const curPath = typeof vals[inp.key] === 'string' ? vals[inp.key] : '';
        if (curPath) {
          const item = mk('div', 'studio-ref-thumb is-video');
          const img = document.createElement('img');
          img.src = thumbUrl(curPath, 240);
          img.alt = '';
          item.appendChild(img);
          item.appendChild(mk('span', 'studio-ref-play', '▶'));
          item.appendChild(mk('span', 'studio-ref-idx', '视频'));
          const rm = mk('button', 'studio-ref-rm', '×');
          rm.type = 'button';
          rm.title = '清除视频';
          rm.addEventListener('click', () => {
            vals[inp.key] = '';
            renderCreateForm();
          });
          item.appendChild(rm);
          strip.appendChild(item);
        }
        const addVid = mk('button', 'studio-ref-add', curPath ? '换视频' : '+ 传视频');
        addVid.type = 'button';
        addVid.addEventListener('click', () => pickSingleVideo(recipe.id, inp.key));
        strip.appendChild(addVid);

        const addGalleryVid = mk('button', 'studio-ref-add', curPath ? '换画廊视频' : '+ 画廊视频');
        addGalleryVid.type = 'button';
        addGalleryVid.addEventListener('click', () => openGalleryVideoPicker(recipe.id, inp.key));
        strip.appendChild(addGalleryVid);

        block.appendChild(strip);
        formEl.appendChild(block);
      } else if (inp.type === 'audio_single') {
        const block = mk('div', 'studio-block');
        const head = mk('div', 'studio-block-head');
        head.appendChild(mk('label', '', inp.label + (inp.required ? ' *' : '')));
        block.appendChild(head);

        const curAud = typeof vals[inp.key] === 'string' ? vals[inp.key] : '';
        if (curAud) {
          const chip = mk('div', 'studio-audio-chip');
          const cHead = mk('div', 'studio-audio-chip-head');
          cHead.appendChild(mk('strong', '', '🎵 ' + curAud.split('/').pop()));
          const rm = mk('button', 'btn ghost sm', '× 清除');
          rm.type = 'button';
          rm.addEventListener('click', () => {
            vals[inp.key] = '';
            renderCreateForm();
          });
          cHead.appendChild(rm);
          chip.appendChild(cHead);
          const audEl = document.createElement('audio');
          audEl.controls = true;
          audEl.preload = 'metadata';
          audEl.src = rawUrl(curAud, false);
          chip.appendChild(audEl);
          block.appendChild(chip);
        }

        const btnRow = mk('div', 'studio-ref-strip');
        const upAudBtn = mk('button', 'studio-ref-add', curAud ? '换音频' : '+ 传音频');
        upAudBtn.type = 'button';
        upAudBtn.addEventListener('click', () => pickSingleAudio(recipe.id, inp.key));
        btnRow.appendChild(upAudBtn);

        const galAudBtn = mk('button', 'studio-ref-add', curAud ? '换画廊音频' : '+ 画廊音频');
        galAudBtn.type = 'button';
        galAudBtn.addEventListener('click', () => openGalleryAudioPicker(recipe.id, inp.key));
        btnRow.appendChild(galAudBtn);

        block.appendChild(btnRow);
        formEl.appendChild(block);
      } else if (inp.type === 'video_list') {
        const block = mk('div', 'studio-block');
        const head = mk('div', 'studio-block-head');
        const list = Array.isArray(vals[inp.key]) ? vals[inp.key] : [];
        head.appendChild(mk('label', '', inp.label + (list.length ? ` (${list.length}段)` : '')));
        block.appendChild(head);

        if (list.length) {
          const listWrap = mk('div', 'studio-video-list');
          list.forEach((vp, idx) => {
            const item = mk('div', 'studio-video-list-item');
            const th = document.createElement('img');
            th.src = thumbUrl(vp, 160);
            th.alt = '';
            item.appendChild(th);
            item.appendChild(mk('span', 'studio-mini-tag', `#${idx + 1}`));
            item.appendChild(mk('span', 'studio-video-list-info', String(vp).split('/').pop()));
            const ops = mk('div', 'studio-video-list-ops');
            if (idx > 0) {
              const upB = mk('button', 'btn ghost sm', '↑');
              upB.type = 'button';
              upB.addEventListener('click', () => {
                const copy = list.slice();
                [copy[idx - 1], copy[idx]] = [copy[idx], copy[idx - 1]];
                vals[inp.key] = copy;
                renderCreateForm();
              });
              ops.appendChild(upB);
            }
            if (idx < list.length - 1) {
              const dnB = mk('button', 'btn ghost sm', '↓');
              dnB.type = 'button';
              dnB.addEventListener('click', () => {
                const copy = list.slice();
                [copy[idx + 1], copy[idx]] = [copy[idx], copy[idx + 1]];
                vals[inp.key] = copy;
                renderCreateForm();
              });
              ops.appendChild(dnB);
            }
            const rmB = mk('button', 'btn ghost sm', '×');
            rmB.type = 'button';
            rmB.addEventListener('click', () => {
              vals[inp.key] = list.filter((_, i2) => i2 !== idx);
              renderCreateForm();
            });
            ops.appendChild(rmB);
            item.appendChild(ops);
            listWrap.appendChild(item);
          });
          block.appendChild(listWrap);
        }

        const btnRow = mk('div', 'studio-ref-strip');
        const addVidB = mk('button', 'studio-ref-add', '+ 传视频');
        addVidB.type = 'button';
        addVidB.addEventListener('click', () => pickAppendVideo(recipe.id, inp.key));
        btnRow.appendChild(addVidB);

        const galVidB = mk('button', 'studio-ref-add', '+ 画廊选视频');
        galVidB.type = 'button';
        galVidB.addEventListener('click', () => openGalleryVideoListPicker(recipe.id, inp.key));
        btnRow.appendChild(galVidB);

        block.appendChild(btnRow);
        formEl.appendChild(block);
      } else if (inp.type === 'mask_canvas') {
        const block = mk('div', 'studio-block');
        const head = mk('div', 'studio-block-head');
        head.appendChild(mk('label', '', inp.label + ' *'));
        block.appendChild(head);

        const card = mk('div', 'studio-mask-card');
        const curMask = typeof vals[inp.key] === 'string' ? vals[inp.key] : '';
        if (curMask) {
          const prev = mk('div', 'studio-mask-preview');
          const im = document.createElement('img');
          im.src = thumbUrl(curMask, 200);
          im.alt = 'mask';
          prev.appendChild(im);
          card.appendChild(prev);
        }
        const paintBtn = mk('button', 'btn primary sm', curMask ? '🎨 重绘遮罩' : '🎨 手绘涂抹遮罩');
        paintBtn.type = 'button';
        paintBtn.style.flex = '1';
        paintBtn.addEventListener('click', () => openMaskEditorSheet(recipe, inp, vals));
        card.appendChild(paintBtn);
        if (curMask) {
          const clrBtn = mk('button', 'btn ghost sm', '清除');
          clrBtn.type = 'button';
          clrBtn.addEventListener('click', () => {
            vals[inp.key] = '';
            renderCreateForm();
          });
          card.appendChild(clrBtn);
        }
        block.appendChild(card);
        formEl.appendChild(block);
      } else if (inp.type === 'text') {
        const block = mk('div', 'studio-block');
        const head = mk('div', 'studio-block-head');
        head.appendChild(mk('label', '', inp.label + (inp.required ? ' *' : '')));
        block.appendChild(head);

        const ti = document.createElement('input');
        ti.className = 'text-input';
        ti.type = 'text';
        ti.placeholder = inp.placeholder || '';
        ti.value = vals[inp.key] || '';
        ti.addEventListener('input', () => { vals[inp.key] = ti.value; });
        block.appendChild(ti);
        if (inp.key === 'mask_prompt') {
          const qRow = mk('div', 'studio-quick-chips');
          ['人物', '衣服', '头发', '背景', '手中的物体', '路人'].forEach((kw) => {
            const qb = mk('button', 'studio-mini-pill' + (vals[inp.key] === kw ? ' active' : ''), kw);
            qb.type = 'button';
            qb.addEventListener('click', () => {
              vals[inp.key] = kw;
              ti.value = kw;
              renderCreateForm();
            });
            qRow.appendChild(qb);
          });
          block.appendChild(qRow);
        }
        formEl.appendChild(block);
      } else if (inp.type === 'textarea') {
        const block = mk('div', 'studio-block');
        const head = mk('div', 'studio-block-head');
        head.appendChild(mk('label', '', inp.label + (inp.required ? ' *' : '')));
        if (inp.key === 'prompt') {
          const actions = mk('div', 'studio-head-actions');
          const revBtn = mk('button', 'studio-reverse-btn', '🔍 反推');
          revBtn.type = 'button';
          revBtn.addEventListener('click', () => {
            const firstRef = vals.source_image || (Array.isArray(vals.images) && vals.images.length ? vals.images[0] : '');
            openReversePromptSheet({ recipe, key: inp.key, initialImagePath: firstRef });
          });
          const enhBtn = mk('button', 'studio-enhance-btn', '✨ 润色');
          enhBtn.type = 'button';
          enhBtn.addEventListener('click', () => openEnhancePromptSheet({ recipe, key: inp.key }));
          const readPngBtn = mk('button', 'studio-reverse-btn', '📷 读图');
          readPngBtn.type = 'button';
          readPngBtn.title = '读取 PNG 原图里的 ComfyUI 提示词与参数';
          readPngBtn.addEventListener('click', () => openWorkflowImportSheet({ defaultTab: 'png', targetRecipe: recipe }));
          actions.append(revBtn, enhBtn, readPngBtn);
          head.appendChild(actions);
        }
        block.appendChild(head);

        const ta = document.createElement('textarea');
        ta.className = 'studio-textarea';
        ta.placeholder = inp.placeholder || '';
        ta.value = vals[inp.key] || '';
        ta.addEventListener('input', () => {
          vals[inp.key] = ta.value;
        });
        block.appendChild(ta);
        formEl.appendChild(block);
      }
    });

    // 2. Single-hand Param Chips Bar for compact selection + More Params
    const chipsWrap = mk('div', 'studio-param-chips');
    if (recipe.engine === 'colab_comfy') {
      const curGpu = String(st.selectedGpuType || st.settings.defaultGpu || 'L4').toUpperCase();
      const targetLease = leaseForGpu(curGpu);
      const otherCount = activeGpuLeases().filter((l) => String(l.gpuType || '').toUpperCase() !== curGpu).length;
      const gpuChip = mk('button', 'studio-param-chip');
      gpuChip.type = 'button';
      gpuChip.appendChild(mk('strong', '', '显卡'));
      let gpuValText = curGpu;
      if (targetLease && targetLease.status === 'ready') {
        gpuValText = `${curGpu} · 热卡`;
      } else if (targetLease && (targetLease.status === 'busy' || targetLease.status === 'starting')) {
        gpuValText = `${curGpu} · 运行中`;
      } else if (otherCount > 0) {
        gpuValText = `${curGpu} (+${otherCount}卡运行)`;
      }
      gpuChip.appendChild(mk('span', '', gpuValText));
      gpuChip.addEventListener('click', () => openGpuPickerSheet());
      chipsWrap.appendChild(gpuChip);
    }
    inputs.forEach((inp) => {
      if (inp.advanced || !isFieldVisible(recipe, inp, vals)) return;
      if (['textarea', 'image_list', 'image_single', 'video_single', 'audio_single', 'video_list', 'mask_canvas', 'text'].includes(inp.type)) return;
      const chip = mk('button', 'studio-param-chip');
      chip.type = 'button';
      chip.appendChild(mk('strong', '', inp.label));
      chip.appendChild(mk('span', '', formatParamChipValue(recipe, inp, vals[inp.key], vals)));
      chip.addEventListener('click', () => openParamSheet(recipe, inp));
      chipsWrap.appendChild(chip);
    });

    const moreChip = mk('button', 'studio-param-chip');
    moreChip.type = 'button';
    moreChip.appendChild(mk('strong', '', '更多参数'));
    const seedVal = Number(vals.seed !== undefined ? vals.seed : -1);
    moreChip.appendChild(mk('span', '', seedVal >= 0 ? `Seed ${seedVal}` : 'Seed 随机'));
    moreChip.addEventListener('click', () => openAdvancedSheet(recipe));
    chipsWrap.appendChild(moreChip);

    formEl.appendChild(chipsWrap);
  }

  function formatParamChipValue(recipe, inp, val, vals) {
    const formVals = vals || (recipe ? ensureFormState(recipe) : {});
    if (inp.type === 'lora_stack') {
      const arr = Array.isArray(val) ? val : [];
      if (!arr.length) return '未选';
      if (arr.length === 1) return arr[0].name.replace(/\.safetensors$/i, '').slice(0, 14);
      return `${arr.length} 个`;
    }
    if (inp.type === 'asset_picker') {
      const s = String(val || '默认');
      return s.replace(/\.(safetensors|gguf|pth|pt|ckpt)$/i, '').slice(0, 18);
    }
    if (inp.type === 'channel_model_select') {
      if (!val || val === 'auto_default') {
        if (recipe && recipe.mediaType === 'video') return '默认(智能视频)';
        const ch = currentChannel();
        return ch && ch.defaultImageModel ? `默认(${ch.defaultImageModel})` : '默认';
      }
      return String(val);
    }
    if (inp.type === 'toggle') return val ? '开启' : '关闭';
    if (inp.type === 'ratio_chips') {
      if (val === 'custom') {
        return `${formVals.custom_width || 1024}×${formVals.custom_height || 1024}`;
      }
      const opt = (inp.options || []).find((o) => o.value === val);
      return opt ? opt.label : (val || '自动');
    }
    if (inp.type === 'select') {
      const opt = (inp.options || []).find((o) => o.value === val);
      return opt ? opt.label.slice(0, 14) : String(val || '-');
    }
    return String(val !== undefined && val !== '' ? val : '-');
  }

  function pickAlbumRefs(recipeId, key, maxImgs) {
    const fi = $('studioRefFileInput');
    if (!fi) return;
    fi.multiple = true;
    fi.onchange = async () => {
      const files = Array.from(fi.files || []);
      fi.value = '';
      if (!files.length) return;
      const recipe = st.recipes.find((r) => r.id === recipeId);
      if (!recipe) return;
      const vals = ensureFormState(recipe);
      const cur = Array.isArray(vals[key]) ? vals[key].slice() : [];
      for (const f of files) {
        if (cur.length >= maxImgs) break;
        const fd = new FormData();
        fd.append('file', f);
        try {
          const res = await api('/api/studio/uploads', { method: 'POST', body: fd });
          if (res && res.path) cur.push(res.path);
        } catch (err) {
          toast('上传参考图失败: ' + err.message, 'error');
        }
      }
      vals[key] = cur;
      renderCreateForm();
    };
    fi.click();
  }

  function pickSingleImage(recipeId, key) {
    const fi = $('studioRefFileInput');
    if (!fi) return;
    fi.multiple = false;
    fi.onchange = async () => {
      const f = (fi.files && fi.files[0]) || null;
      fi.value = '';
      fi.multiple = true;
      if (!f) return;
      const recipe = st.recipes.find((r) => r.id === recipeId);
      if (!recipe) return;
      const vals = ensureFormState(recipe);
      const fd = new FormData();
      fd.append('file', f);
      try {
        const res = await api('/api/studio/uploads', { method: 'POST', body: fd });
        if (res && res.path) {
          vals[key] = res.path;
          if (recipe.id === 'colab_inpaint_outpaint' && key === 'source_image') vals.mask_image = '';
          renderCreateForm();
        }
      } catch (err) {
        toast('上传图片失败: ' + err.message, 'error');
      }
    };
    fi.click();
  }

  function pickSingleVideo(recipeId, key) {
    const fi = $('studioVideoFileInput');
    if (!fi) return;
    fi.onchange = async () => {
      const f = (fi.files && fi.files[0]) || null;
      fi.value = '';
      if (!f) return;
      const recipe = st.recipes.find((r) => r.id === recipeId);
      if (!recipe) return;
      const vals = ensureFormState(recipe);
      const fd = new FormData();
      fd.append('file', f);
      toast('视频上传中…');
      try {
        const res = await api('/api/studio/uploads', { method: 'POST', body: fd });
        if (res && res.path) {
          vals[key] = res.path;
          renderCreateForm();
          const durTxt = res.durationSec ? ` (${formatDurationShort(res.durationSec)})` : '';
          toast('视频已上传' + durTxt);
        }
      } catch (err) {
        toast('上传视频失败: ' + err.message, 'error');
      }
    };
    fi.click();
  }

  function openGalleryVideoPicker(recipeId, key) {
    openSheet('从画廊选择视频', (body) => {
      const vids = st.outputs.filter((o) => !o.localPruned && o.localPath && o.kind === 'video');
      if (!vids.length) {
        body.appendChild(mk('div', 'studio-empty', '画廊暂无可用视频'));
        return;
      }
      const grid = mk('div', 'studio-gallery-grid');
      vids.slice(0, 48).forEach((o) => {
        const card = mk('div', 'studio-card');
        const im = document.createElement('img');
        im.src = thumbUrl(o.localPath, 360);
        im.loading = 'lazy';
        card.appendChild(im);
        card.appendChild(mk('div', 'studio-card-play', '▶'));
        let meta = {};
        try { meta = typeof o.meta === 'string' ? JSON.parse(o.meta) : (o.meta || {}); } catch (e) {}
        if (meta.durationSec > 0) {
          const badges = mk('div', 'studio-card-badges');
          badges.appendChild(mk('span', 'studio-mini-tag', formatDurationShort(meta.durationSec)));
          card.appendChild(badges);
        }
        card.addEventListener('click', () => {
          const recipe = st.recipes.find((r) => r.id === recipeId);
          if (!recipe) return;
          const vals = ensureFormState(recipe);
          vals[key] = o.localPath;
          closeSheet();
          renderCreateForm();
        });
        grid.appendChild(card);
      });
      body.appendChild(grid);
    });
  }

  function pickSingleAudio(recipeId, key) {
    const fi = $('studioAudioFileInput');
    if (!fi) return;
    fi.onchange = async () => {
      const f = (fi.files && fi.files[0]) || null;
      fi.value = '';
      if (!f) return;
      const recipe = st.recipes.find((r) => r.id === recipeId);
      if (!recipe) return;
      const vals = ensureFormState(recipe);
      const fd = new FormData();
      fd.append('file', f);
      toast('音频上传中…');
      try {
        const res = await api('/api/studio/uploads', { method: 'POST', body: fd });
        if (res && res.path) {
          vals[key] = res.path;
          renderCreateForm();
          const durTxt = res.durationSec ? ` (${formatDurationShort(res.durationSec)})` : '';
          toast('音频已上传' + durTxt);
        }
      } catch (err) {
        toast('上传音频失败: ' + err.message, 'error');
      }
    };
    fi.click();
  }

  function openGalleryAudioPicker(recipeId, key) {
    openSheet('从画廊选择音频', (body) => {
      const auds = st.outputs.filter((o) => !o.localPruned && o.localPath && o.kind === 'audio');
      if (!auds.length) {
        body.appendChild(mk('div', 'studio-empty', '画廊暂无可用音频（可先用 Music 3 创作或本地上传）'));
        return;
      }
      const list = mk('div', 'studio-sheet-list');
      auds.slice(0, 48).forEach((o) => {
        const item = mk('button', 'studio-sheet-item');
        item.type = 'button';
        const main = mk('div', 'studio-sheet-item-main');
        let meta = {};
        try { meta = typeof o.meta === 'string' ? JSON.parse(o.meta) : (o.meta || {}); } catch (e) {}
        main.appendChild(mk('strong', '', '🎵 ' + (o.filename || 'studio.mp3')));
        main.appendChild(mk('small', '', `${meta.durationSec ? formatDurationShort(meta.durationSec) + ' · ' : ''}${meta.prompt ? String(meta.prompt).slice(0, 50) : (meta.recipeName || '')}`));
        item.appendChild(main);
        item.addEventListener('click', () => {
          const recipe = st.recipes.find((r) => r.id === recipeId);
          if (!recipe) return;
          const vals = ensureFormState(recipe);
          vals[key] = o.localPath;
          closeSheet();
          renderCreateForm();
        });
        list.appendChild(item);
      });
      body.appendChild(list);
    });
  }

  function pickAppendVideo(recipeId, key) {
    const fi = $('studioVideoFileInput');
    if (!fi) return;
    fi.onchange = async () => {
      const f = (fi.files && fi.files[0]) || null;
      fi.value = '';
      if (!f) return;
      const recipe = st.recipes.find((r) => r.id === recipeId);
      if (!recipe) return;
      const vals = ensureFormState(recipe);
      const fd = new FormData();
      fd.append('file', f);
      toast('视频上传中…');
      try {
        const res = await api('/api/studio/uploads', { method: 'POST', body: fd });
        if (res && res.path) {
          const arr = Array.isArray(vals[key]) ? vals[key].slice() : [];
          arr.push(res.path);
          vals[key] = arr;
          renderCreateForm();
          toast('已加入拼接列表');
        }
      } catch (err) {
        toast('上传视频失败: ' + err.message, 'error');
      }
    };
    fi.click();
  }

  function openGalleryVideoListPicker(recipeId, key) {
    openSheet('追加画廊视频到拼接列表', (body) => {
      const vids = st.outputs.filter((o) => !o.localPruned && o.localPath && o.kind === 'video');
      if (!vids.length) {
        body.appendChild(mk('div', 'studio-empty', '画廊暂无可用视频'));
        return;
      }
      const grid = mk('div', 'studio-gallery-grid');
      vids.slice(0, 48).forEach((o) => {
        const card = mk('div', 'studio-card');
        const im = document.createElement('img');
        im.src = thumbUrl(o.localPath, 360);
        im.loading = 'lazy';
        card.appendChild(im);
        card.appendChild(mk('div', 'studio-card-play', '＋'));
        let meta = {};
        try { meta = typeof o.meta === 'string' ? JSON.parse(o.meta) : (o.meta || {}); } catch (e) {}
        if (meta.durationSec > 0) {
          const badges = mk('div', 'studio-card-badges');
          badges.appendChild(mk('span', 'studio-mini-tag', formatDurationShort(meta.durationSec)));
          card.appendChild(badges);
        }
        card.addEventListener('click', () => {
          const recipe = st.recipes.find((r) => r.id === recipeId);
          if (!recipe) return;
          const vals = ensureFormState(recipe);
          const arr = Array.isArray(vals[key]) ? vals[key].slice() : [];
          arr.push(o.localPath);
          vals[key] = arr;
          closeSheet();
          renderCreateForm();
        });
        grid.appendChild(card);
      });
      body.appendChild(grid);
    });
  }

  function openGallerySinglePicker(recipeId, key) {
    openSheet('从画廊选择原图', (body) => {
      const imgs = st.outputs.filter((o) => !o.localPruned && o.localPath && o.kind !== 'video' && o.kind !== 'audio');
      if (!imgs.length) {
        body.appendChild(mk('div', 'studio-empty', '画廊暂无可用图片'));
        return;
      }
      const grid = mk('div', 'studio-gallery-grid');
      imgs.slice(0, 48).forEach((o) => {
        const card = mk('div', 'studio-card');
        const im = document.createElement('img');
        im.src = thumbUrl(o.localPath, 360);
        im.loading = 'lazy';
        card.appendChild(im);
        card.addEventListener('click', () => {
          const recipe = st.recipes.find((r) => r.id === recipeId);
          if (!recipe) return;
          const vals = ensureFormState(recipe);
          vals[key] = o.localPath;
          if (recipe.id === 'colab_inpaint_outpaint' && key === 'source_image') vals.mask_image = '';
          closeSheet();
          renderCreateForm();
        });
        grid.appendChild(card);
      });
      body.appendChild(grid);
    });
  }

  function openGalleryRefPicker(recipeId, key, maxImgs) {
    openSheet('从画廊选参考图', (body) => {
      const imgs = st.outputs.filter((o) => !o.localPruned && o.localPath && o.kind !== 'video');
      if (!imgs.length) {
        body.appendChild(mk('div', 'studio-empty', '画廊暂无可用图片'));
        return;
      }
      const grid = mk('div', 'studio-gallery-grid');
      imgs.slice(0, 30).forEach((o) => {
        const card = mk('div', 'studio-card');
        const im = document.createElement('img');
        im.src = thumbUrl(o.localPath, 360);
        im.loading = 'lazy';
        card.appendChild(im);
        card.addEventListener('click', () => {
          const recipe = st.recipes.find((r) => r.id === recipeId);
          if (!recipe) return;
          const vals = ensureFormState(recipe);
          const cur = Array.isArray(vals[key]) ? vals[key].slice() : [];
          if (cur.length < maxImgs) cur.push(o.localPath);
          vals[key] = cur;
          closeSheet();
          renderCreateForm();
        });
        grid.appendChild(card);
      });
      body.appendChild(grid);
    });
  }

  function channelHasCap(ch, capName) {
    if (!ch || !ch.capabilitiesRestricted) return true;
    return Array.isArray(ch.capabilities) && ch.capabilities.includes(capName);
  }

  function createCopilotResultBlock(cfg) {
    const resWrap = mk('div', 'studio-lora-row');
    resWrap.style.marginTop = '12px';
    resWrap.hidden = true;
    const resMeta = mk('small', '', '');
    const resTa = document.createElement('textarea');
    resTa.className = 'studio-textarea';
    resTa.style.minHeight = '110px';
    resTa.addEventListener('input', () => { cfg.state.resultText = resTa.value; });

    const resActions = mk('div', '');
    resActions.style.display = 'flex';
    resActions.style.gap = '8px';
    resActions.style.marginTop = '8px';

    const applyBtn = mk('button', 'btn primary sm', cfg.applyLabel || '填入提示词');
    applyBtn.type = 'button';
    applyBtn.style.flex = '1';
    applyBtn.addEventListener('click', () => {
      const txt = resTa.value.trim();
      if (!txt) return;
      const r = cfg.targetRecipe || currentRecipe();
      if (r) {
        const vals = ensureFormState(r);
        vals[cfg.promptKey] = txt;
        setActiveTab('create');
        closeSheet();
        renderCreateForm();
        toast('已填入提示词');
      }
    });

    const appendBtn = mk('button', 'btn ghost sm', '追加到末尾');
    appendBtn.type = 'button';
    appendBtn.addEventListener('click', () => {
      const txt = resTa.value.trim();
      if (!txt) return;
      const r = cfg.targetRecipe || currentRecipe();
      if (r) {
        const vals = ensureFormState(r);
        const prev = String(vals[cfg.promptKey] || '').trim();
        vals[cfg.promptKey] = prev ? `${prev}\n${txt}` : txt;
        setActiveTab('create');
        closeSheet();
        renderCreateForm();
        toast('已追加到提示词末尾');
      }
    });

    const copyBtn = mk('button', 'btn ghost sm', '复制');
    copyBtn.type = 'button';
    copyBtn.addEventListener('click', async () => {
      const txt = resTa.value.trim();
      if (!txt) return;
      try {
        if (navigator.clipboard && navigator.clipboard.writeText) {
          await navigator.clipboard.writeText(txt);
        } else {
          resTa.select();
          document.execCommand('copy');
        }
        toast('已复制提示词');
      } catch (err) {
        toast('复制失败，请长按文本框复制', 'error');
      }
    });

    resActions.append(applyBtn, appendBtn, copyBtn);
    resWrap.append(resMeta, resTa, resActions);

    function renderResult() {
      if (!cfg.state.resultText) {
        resWrap.hidden = true;
        return;
      }
      resWrap.hidden = false;
      resMeta.textContent = cfg.state.resultMeta;
      resTa.value = cfg.state.resultText;
    }

    return { resWrap, renderResult };
  }

  function createColabAsyncController(cfg) {
    const progWrap = mk('div', 'studio-lora-row');
    progWrap.style.marginTop = '8px';
    progWrap.hidden = true;
    const progHead = mk('div', '');
    progHead.style.display = 'flex';
    progHead.style.alignItems = 'center';
    progHead.style.justifyContent = 'space-between';
    progHead.style.gap = '8px';
    const progLbl = mk('small', '', '');
    const cancelBtn = mk('button', 'btn ghost sm', '取消');
    cancelBtn.type = 'button';
    cancelBtn.hidden = true;
    progHead.append(progLbl, cancelBtn);
    const progTrack = mk('div', 'studio-progress-track');
    const progFill = mk('div', 'studio-progress-fill');
    progFill.style.width = '8%';
    progTrack.appendChild(progFill);
    progWrap.append(progHead, progTrack);

    let currentAttachedTaskId = '';
    let activeFinishFn = null;
    const origRunText = cfg.runBtn.textContent;

    cancelBtn.addEventListener('click', async () => {
      if (!currentAttachedTaskId) return;
      cancelBtn.disabled = true;
      progLbl.textContent = cfg.cancellingLabel || '正在取消 Colab 任务…';
      try {
        const res = await api(cfg.endpoint + '/' + encodeURIComponent(currentAttachedTaskId) + '/cancel', { method: 'POST' });
        if (res && res.task && activeFinishFn) activeFinishFn(res.task);
      } catch (err) {
        cancelBtn.disabled = false;
        toast('取消失败: ' + ((err && err.message) || '未知错误'), 'error');
      }
    });

    function setPending(reqId, runLabel, progLabel) {
      progWrap.hidden = false;
      cancelBtn.hidden = true;
      cfg.runBtn.textContent = runLabel;
      progLbl.textContent = progLabel || '排队连接 Colab GPU…';
      progFill.style.width = '8%';
      st[cfg.progMapKey][reqId] = (lbl, pct) => {
        if (lbl) {
          cfg.runBtn.textContent = lbl;
          progLbl.textContent = lbl;
        }
        if (pct > 0) progFill.style.width = Math.max(8, Math.min(100, Number(pct))) + '%';
      };
    }

    function clearPending(reqId) {
      if (reqId) delete st[cfg.progMapKey][reqId];
      cancelBtn.hidden = true;
      progWrap.hidden = true;
      cfg.runBtn.disabled = false;
      cfg.runBtn.textContent = origRunText;
    }

    function attachAsyncTask(task) {
      if (!task || !task.id) return;
      st[cfg.taskKey] = task;
      currentAttachedTaskId = task.id;
      let settled = false;
      let pollTimer = null;

      progWrap.hidden = false;
      cancelBtn.hidden = false;
      cancelBtn.disabled = false;
      cfg.runBtn.disabled = true;
      const initLbl = task.stageLabel || '排队连接 Colab GPU…';
      const initPct = task.progressPct > 0 ? Math.max(8, Math.min(100, Number(task.progressPct))) : 8;
      progLbl.textContent = initLbl;
      cfg.runBtn.textContent = initLbl;
      progFill.style.width = initPct + '%';

      function cleanupWatchers() {
        clearTimeout(pollTimer);
        pollTimer = null;
        delete st[cfg.progMapKey][task.id];
        if (task.requestId) delete st[cfg.progMapKey][task.requestId];
        delete st[cfg.cbMapKey][task.id];
      }

      function finishTask(finTask) {
        if (settled) return;
        settled = true;
        cleanupWatchers();
        if (currentAttachedTaskId === task.id) {
          currentAttachedTaskId = '';
          activeFinishFn = null;
        }
        if (st[cfg.taskKey] && st[cfg.taskKey].id === task.id) {
          st[cfg.taskKey] = null;
        }
        cancelBtn.hidden = true;
        progWrap.hidden = true;
        cfg.runBtn.disabled = false;
        cfg.runBtn.textContent = origRunText;

        if (!finTask) return;
        if (finTask.status === 'done' && finTask.result && finTask.result.prompt) {
          cfg.onDoneResult(finTask.result);
        } else if (finTask.status === 'cancelled') {
          toast(cfg.toastCancel || '已取消');
        } else {
          const msg = finTask.error || cfg.defaultFail || 'Colab 本地任务失败';
          toast(msg, 'error');
          if (msg.includes('503') || msg.includes('繁忙') || msg.includes('无卡')) {
            cfg.onBusyOr503(msg);
          }
        }
      }

      activeFinishFn = finishTask;
      const onProg = (lbl, pct) => {
        if (settled) return;
        if (lbl) {
          cfg.runBtn.textContent = lbl;
          progLbl.textContent = lbl;
        }
        if (pct > 0) progFill.style.width = Math.max(8, Math.min(100, Number(pct))) + '%';
      };
      st[cfg.progMapKey][task.id] = onProg;
      if (task.requestId) st[cfg.progMapKey][task.requestId] = onProg;
      st[cfg.cbMapKey][task.id] = finishTask;

      function schedulePoll() {
        if (settled) return;
        pollTimer = setTimeout(async () => {
          if (settled) return;
          if (!progWrap.isConnected) {
            settled = true;
            cleanupWatchers();
            return;
          }
          try {
            const res = await api(cfg.endpoint + '/' + encodeURIComponent(task.id));
            const t = res && res.task;
            if (t) {
              if (t.status !== 'running') {
                finishTask(t);
                return;
              }
              st[cfg.taskKey] = t;
              onProg(t.stageLabel || '', t.progressPct || 0);
            }
          } catch (err) {
            if (err && err.status === 404) {
              finishTask({ status: 'failed', error: cfg.restartMsg || '任务已中断（服务可能刚重启），请重新发起' });
              return;
            }
          }
          if (!settled) schedulePoll();
        }, 2500);
      }
      schedulePoll();
    }

    return { progWrap, setPending, clearPending, attachAsyncTask };
  }

  function openReversePromptSheet(opts) {
    const targetRecipe = (opts && opts.recipe) || currentRecipe();
    const promptKey = (opts && opts.key) || 'prompt';
    const channels = (st.channels && st.channels.channels) || [];
    const colabModels = Array.isArray(st.colabVlmModels) ? st.colabVlmModels : [];
    const defaultColabModel = (colabModels[0] && colabModels[0].filename) || 'Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf';
    const initCh = copilotChannel();
    const savedProv = (st.settings && st.settings.copilotProvider) || '';
    const initProvId = savedProv === 'colab_gpu' ? 'colab_gpu' : (initCh ? initCh.id : (colabModels.length ? 'colab_gpu' : ''));
    let initModel = (st.settings && st.settings.copilotVisionModel) || '';
    if (initProvId === 'colab_gpu') {
      if (!initModel || !initModel.toLowerCase().endsWith('.gguf')) initModel = defaultColabModel;
    } else {
      if (!initModel || initModel.toLowerCase().endsWith('.gguf')) initModel = (initCh && initCh.defaultVisionModel) || '';
    }
    const activeLeasesRev = activeGpuLeases();
    const prefLeaseRev = activeLeasesRev.find((l) => l.status === 'ready' && l.loadedFamily === 'vlm_reverse')
      || activeLeasesRev.find((l) => l.status === 'ready');
    const initGpu = (prefLeaseRev && prefLeaseRev.gpuType)
      || st.selectedGpuType
      || (st.settings && st.settings.defaultGpu)
      || 'L4';

    const state = {
      imagePath: (opts && opts.initialImagePath) || '',
      providerId: initProvId,
      model: initModel,
      gpuType: String(initGpu).toUpperCase(),
      style: (st.settings && st.settings.copilotReverseStyle) || 'zh_natural',
      extra: '',
      resultText: '',
      resultMeta: '',
      switchError: ''
    };

    const isColab = () => state.providerId === 'colab_gpu';
    const getProvider = (pid) => {
      const targetId = pid !== undefined ? pid : state.providerId;
      if (targetId === 'colab_gpu') return null;
      return channels.find((c) => c.id === targetId) || null;
    };
    const styleLabel = (sid) => {
      const s = copilotReverseStyles().find((x) => x.id === sid);
      return s ? s.label : sid;
    };

    openSheet('🔍 提示词反推 (百炼 / Colab GPU 本地)', (body) => {
      // 1. Image source & quick thumbnails
      const imgLbl = mk('label', 'field-label', '1. 选择参考图片');
      const previewBox = mk('div', 'studio-reverse-preview');
      const thumbStrip = mk('div', 'studio-reverse-thumbs');

      const uploadBtn = mk('button', 'studio-ref-add', '📷 相册选图');
      uploadBtn.type = 'button';
      uploadBtn.addEventListener('click', () => {
        const fi = $('studioReverseFileInput');
        if (!fi) return;
        fi.onchange = async () => {
          const f = fi.files && fi.files[0];
          fi.value = '';
          if (!f) return;
          const orig = uploadBtn.textContent;
          uploadBtn.textContent = '上传中…';
          uploadBtn.disabled = true;
          try {
            const fd = new FormData();
            fd.append('file', f);
            const res = await api('/api/studio/uploads', { method: 'POST', body: fd });
            if (res && res.path) {
              state.imagePath = res.path;
              renderImageArea();
              toast('已上传参考图');
            }
          } catch (err) {
            toast('上传失败: ' + ((err && err.message) || ''), 'error');
          } finally {
            uploadBtn.disabled = false;
            uploadBtn.textContent = orig;
          }
        };
        fi.click();
      });

      function renderImageArea() {
        previewBox.innerHTML = '';
        if (state.imagePath) {
          const im = document.createElement('img');
          im.src = thumbUrl(state.imagePath, 480);
          im.alt = '待反推图片';
          previewBox.appendChild(im);
          previewBox.hidden = false;
        } else {
          previewBox.hidden = true;
        }

        thumbStrip.innerHTML = '';
        thumbStrip.appendChild(uploadBtn);

        const seen = new Set();
        const candidates = [];
        if (targetRecipe) {
          const vals = ensureFormState(targetRecipe);
          (Array.isArray(vals.images) ? vals.images : []).forEach((p) => {
            if (p && !seen.has(p)) {
              seen.add(p);
              candidates.push({ path: p, badge: '参考图' });
            }
          });
        }
        st.outputs.filter((o) => !o.localPruned && o.localPath).slice(0, 16).forEach((o) => {
          if (!seen.has(o.localPath)) {
            seen.add(o.localPath);
            candidates.push({ path: o.localPath, badge: '画廊' });
          }
        });
        if (state.imagePath && !seen.has(state.imagePath)) {
          candidates.unshift({ path: state.imagePath, badge: '当前' });
        }

        candidates.forEach((cand) => {
          const card = mk('button', 'studio-ref-thumb' + (state.imagePath === cand.path ? ' selected' : ''));
          card.type = 'button';
          card.style.padding = '0';
          card.style.cursor = 'pointer';
          const im = document.createElement('img');
          im.src = thumbUrl(cand.path, 200);
          im.loading = 'lazy';
          card.appendChild(im);
          card.appendChild(mk('span', 'studio-ref-idx', cand.badge));
          card.addEventListener('click', () => {
            state.imagePath = cand.path;
            renderImageArea();
          });
          thumbStrip.appendChild(card);
        });
      }

      // 2. Provider selector (Bailian + Colab GPU resident llama-server)
      const provLbl = mk('label', 'field-label', '2. 选择反推引擎 / Provider 通道');
      const provRow = mk('div', 'studio-mini-pills');
      const colabInfoWrap = mk('div', 'studio-lora-row');
      colabInfoWrap.style.marginTop = '8px';
      colabInfoWrap.hidden = true;
      const switchBanner = mk('div', 'studio-guard-banner');
      switchBanner.hidden = true;

      // 3. Vision model selector + custom input
      const modLbl = mk('label', 'field-label', '3. 视觉模型（点选预设或手填自定义模型）');
      const modPills = mk('div', 'studio-mini-pills');
      const modInp = document.createElement('input');
      modInp.className = 'text-input';
      modInp.placeholder = '输入模型 ID，如 qwen3.8-max / qwen4-max / qwen3-vl-plus';
      modInp.value = state.model;
      modInp.addEventListener('input', () => {
        state.model = modInp.value;
        renderModelPills();
      });

      function renderColabInfo() {
        if (!isColab()) {
          colabInfoWrap.innerHTML = '';
          colabInfoWrap.hidden = true;
          return;
        }
        colabInfoWrap.hidden = false;
        renderColabGpuStatusBox(colabInfoWrap, state, '反推', renderColabInfo);
      }

      function renderModelPills() {
        modPills.innerHTML = '';
        if (isColab()) {
          modLbl.textContent = '3. 本地 VLM 模型（自动配对 mmproj · 常驻 3 分钟）';
          modInp.placeholder = '选择上方本地 VLM 或输入资产库 .gguf 文件名';
          colabModels.forEach((m) => {
            const label = m.sizeHuman ? `${m.label} · ${m.sizeHuman}` : m.label;
            const b = mk('button', 'studio-mini-pill' + (state.model.trim() === m.filename ? ' active' : ''), label);
            b.type = 'button';
            b.title = m.filename + (m.mmprojFilename ? ` (+ ${m.mmprojFilename})` : '');
            b.addEventListener('click', () => {
              state.model = m.filename;
              modInp.value = m.filename;
              renderModelPills();
            });
            modPills.appendChild(b);
          });
          return;
        }
        modLbl.textContent = '3. 视觉模型（点选预设或手填自定义模型 ID）';
        modInp.placeholder = '输入模型 ID，如 qwen3.8-max / qwen4-max / qwen3-vl-plus';
        const ch = getProvider();
        const presets = (ch && ch.visionModels) || [];
        presets.forEach((mid) => {
          const b = mk('button', 'studio-mini-pill' + (state.model.trim() === mid ? ' active' : ''), mid);
          b.type = 'button';
          b.addEventListener('click', () => {
            state.model = mid;
            modInp.value = mid;
            renderModelPills();
          });
          modPills.appendChild(b);
        });
      }

      function renderProviders() {
        provRow.innerHTML = '';
        channels.forEach((ch) => {
          const hasVision = channelHasCap(ch, 'vision.describe');
          let text = ch.label;
          if (!ch.online) text += ' · 离线';
          else if (!hasVision) text += ' · 无视觉权限';
          else if (ch.payAsYouGo) text += ' · 按量';
          const b = mk('button', 'studio-mini-pill' + (state.providerId === ch.id ? ' active' : ''), text);
          b.type = 'button';
          b.addEventListener('click', () => {
            const prevCh = getProvider();
            const prevPresets = (prevCh && prevCh.visionModels) || [];
            const prevDef = (prevCh && prevCh.defaultVisionModel) || '';
            const wasColab = state.providerId === 'colab_gpu';
            const wasPreset = wasColab || !state.model.trim() || state.model.trim() === prevDef || prevPresets.includes(state.model.trim()) || state.model.trim().toLowerCase().endsWith('.gguf');
            state.providerId = ch.id;
            state.switchError = '';
            if (wasPreset && ch.defaultVisionModel) {
              state.model = ch.defaultVisionModel;
              modInp.value = state.model;
            }
            renderProviders();
            renderColabInfo();
            renderModelPills();
            renderSwitchBanner();
          });
          provRow.appendChild(b);
        });

        const colabBtn = mk('button', 'studio-mini-pill' + (state.providerId === 'colab_gpu' ? ' active' : ''), formatColabProviderBtnLabel());
        colabBtn.type = 'button';
        colabBtn.title = '使用 Colab GPU 本地常驻 llama-server (127.0.0.1:8189) 反推（无审查 · 自动腾退生图显存）';
        colabBtn.addEventListener('click', () => {
          state.providerId = 'colab_gpu';
          state.switchError = '';
          if (!state.model.trim() || !state.model.trim().toLowerCase().endsWith('.gguf')) {
            state.model = defaultColabModel;
            modInp.value = state.model;
          }
          renderProviders();
          renderColabInfo();
          renderModelPills();
          renderSwitchBanner();
        });
        provRow.appendChild(colabBtn);
      }

      function renderSwitchBanner() {
        switchBanner.innerHTML = '';
        if (state.switchError) {
          switchBanner.hidden = false;
          switchBanner.appendChild(mk('span', '', state.switchError));
          if (isColab()) {
            const blCand = channels.find((c) => c.online && channelHasCap(c, 'vision.describe')) || channels.find((c) => c.online);
            if (blCand) {
              const sw = mk('button', 'btn primary sm', `切换至 ${blCand.label} 秒出`);
              sw.type = 'button';
              sw.addEventListener('click', () => {
                state.providerId = blCand.id;
                state.model = blCand.defaultVisionModel || 'qwen3.8-max';
                modInp.value = state.model;
                state.switchError = '';
                renderProviders();
                renderColabInfo();
                renderModelPills();
                renderSwitchBanner();
              });
              switchBanner.appendChild(sw);
            }
            return;
          }
          const defCh = channels.find((c) => c.id === 'default');
          if (defCh && state.providerId !== 'default') {
            const sw = mk('button', 'btn primary sm', '切换至 API 直连 (default)');
            sw.type = 'button';
            sw.addEventListener('click', () => {
              state.providerId = 'default';
              state.model = defCh.defaultVisionModel || 'qwen3-vl-plus';
              modInp.value = state.model;
              state.switchError = '';
              renderProviders();
              renderColabInfo();
              renderModelPills();
              renderSwitchBanner();
            });
            switchBanner.appendChild(sw);
          }
          return;
        }
        const ch = getProvider();
        if (ch && ch.capabilitiesRestricted && !channelHasCap(ch, 'vision.describe')) {
          switchBanner.hidden = false;
          switchBanner.appendChild(mk('span', '', `通道「${ch.label}」未在本地配置授权 vision.describe，提交可能触发切换提示`));
          return;
        }
        switchBanner.hidden = true;
      }

      // 4. Reverse style & optional guidance
      const styHead = mk('div', 'studio-block-head');
      styHead.appendChild(mk('label', 'field-label', '4. 输出风格（适配目标生图模型）'));
      const manageRevBtn = mk('button', 'studio-mini-pill', '⚙ 管理模板');
      manageRevBtn.type = 'button';
      manageRevBtn.addEventListener('click', () => {
        openCopilotStylesSheet('reverse', () => {
          const avail = copilotReverseStyles();
          if (!avail.some((x) => x.id === state.style) && avail[0]) state.style = avail[0].id;
        }, () => openReversePromptSheet(Object.assign({}, opts || {}, { initialImagePath: state.imagePath })));
      });
      styHead.appendChild(manageRevBtn);
      const styRow = mk('div', 'studio-mini-pills');
      function renderStyles() {
        styRow.innerHTML = '';
        copilotReverseStyles().forEach((s) => {
          const b = mk('button', 'studio-mini-pill' + (state.style === s.id ? ' active' : ''), s.label);
          b.type = 'button';
          b.title = s.desc || '';
          b.addEventListener('click', () => {
            state.style = s.id;
            renderStyles();
          });
          styRow.appendChild(b);
        });
      }

      const extInp = document.createElement('input');
      extInp.className = 'text-input';
      extInp.style.marginTop = '6px';
      extInp.placeholder = '补充要求（可选，例如：重点描写光线与服装材质）';
      extInp.addEventListener('input', () => { state.extra = extInp.value; });

      const runBtn = mk('button', 'btn primary wide', '🔍 开始反推提示词');
      runBtn.type = 'button';
      runBtn.style.marginTop = '12px';

      const applyResult = (res) => {
        state.resultText = res.prompt;
        const bits = [
          res.channelLabel || res.channelId || 'Colab 本地',
          res.model || state.model || '默认',
          styleLabel(res.style || state.style)
        ];
        if (res.hotHit) bits.push('热驻留秒出');
        state.resultMeta = bits.filter(Boolean).join(' · ');
        resBlock.renderResult();
        saveStudioSettings({
          copilotProvider: state.providerId,
          copilotVisionModel: state.model.trim(),
          copilotReverseStyle: state.style
        }).catch(() => {});
        toast('反推完成');
      };

      const resBlock = createCopilotResultBlock({
        state,
        targetRecipe,
        promptKey,
        applyLabel: '填入提示词'
      });

      const asyncCtrl = createColabAsyncController({
        taskKey: 'activeReverseTask',
        progMapKey: 'activeReverseProgress',
        cbMapKey: 'activeReverseCallbacks',
        endpoint: '/api/studio/copilot/reverse-prompt',
        runBtn,
        cancellingLabel: '正在取消 Colab 反推…',
        toastCancel: '已取消反推',
        defaultFail: 'Colab 本地反推失败',
        restartMsg: '反推任务已中断（服务可能刚重启），请重新发起',
        onDoneResult: applyResult,
        onBusyOr503: (msg) => {
          state.switchError = msg;
          renderSwitchBanner();
        }
      });
      asyncCtrl.progWrap.id = 'studioRevProgWrap';

      runBtn.addEventListener('click', async () => {
        if (!state.imagePath) {
          toast('请先选择或上传一张参考图');
          return;
        }
        if (!state.providerId) {
          toast('请先选择反推通道（百炼或 Colab GPU 本地）');
          return;
        }
        runBtn.disabled = true;
        const reqId = 'rev_' + Date.now() + '_' + Math.random().toString(36).slice(2, 6);
        const colabMode = isColab();
        let handedOff = false;
        state.switchError = '';
        renderSwitchBanner();
        if (colabMode) {
          asyncCtrl.setPending(reqId, '正在启动 Colab 本地反推…', '排队连接 Colab GPU…');
        } else {
          runBtn.textContent = '视觉分析中…';
        }
        try {
          const payload = {
            imagePath: state.imagePath,
            channelId: state.providerId,
            model: state.model.trim(),
            style: state.style,
            extra: state.extra.trim(),
            recipeHint: autoRecipeHint,
            requestId: reqId
          };
          if (colabMode) {
            payload.gpuType = state.gpuType;
            payload.async = true;
          }
          const res = await api('/api/studio/copilot/reverse-prompt', {
            method: 'POST',
            body: payload
          });
          if (res && res.task) {
            handedOff = true;
            delete st.activeReverseProgress[reqId];
            asyncCtrl.attachAsyncTask(res.task);
            return;
          }
          if (res && res.prompt) {
            applyResult(res);
          }
        } catch (err) {
          if (err && err.status === 409) {
            if (colabMode && err.message && err.message.includes('已有一个 Colab 本地反推')) {
              let runningTask = st.activeReverseTask && st.activeReverseTask.status === 'running' ? st.activeReverseTask : null;
              if (!runningTask) {
                const bs = await api('/api/studio/bootstrap').catch(() => null);
                if (bs && bs.activeReverseTask && bs.activeReverseTask.status === 'running') {
                  runningTask = bs.activeReverseTask;
                }
              }
              if (runningTask) {
                handedOff = true;
                delete st.activeReverseProgress[reqId];
                asyncCtrl.attachAsyncTask(runningTask);
                toast('已接入正在运行的 Colab 反推任务');
                return;
              }
            }
            state.switchError = err.message || (colabMode ? 'Colab 显卡当前繁忙' : '当前通道未授权 vision.describe');
            renderSwitchBanner();
          } else {
            toast((err && err.message) || '反推失败', 'error');
          }
        } finally {
          if (!handedOff) {
            asyncCtrl.clearPending(reqId);
          }
        }
      });

      renderImageArea();
      renderProviders();
      renderColabInfo();
      renderModelPills();
      renderSwitchBanner();
      renderStyles();
      resBlock.renderResult();

      if (st.activeReverseTask && st.activeReverseTask.status === 'running') {
        state.providerId = 'colab_gpu';
        if (st.activeReverseTask.model) {
          state.model = st.activeReverseTask.model;
          modInp.value = state.model;
        }
        renderProviders();
        renderColabInfo();
        renderModelPills();
        renderSwitchBanner();
        asyncCtrl.attachAsyncTask(st.activeReverseTask);
      }

      body.append(imgLbl, previewBox, thumbStrip, provLbl, provRow, colabInfoWrap, switchBanner, modLbl, modPills, modInp, styHead, styRow, extInp, runBtn, asyncCtrl.progWrap, resBlock.resWrap);
    });
  }

  function findEnhanceStyleObj(id) {
    return copilotEnhanceStyles().find((x) => x.id === id) || null;
  }

  function styleKeepBaseDefault(id) {
    const s = findEnhanceStyleObj(id);
    return Boolean(s && s.keepBaseDefault);
  }

  function formatH3DurationSec(raw) {
    const num = Number(raw);
    const sec = Number.isFinite(num) && num > 0 ? num : 5;
    return sec.toFixed(2) + 's';
  }

  function buildEnhanceRecipeHint(recipe, vals) {
    if (!recipe) return '';
    const v = vals && typeof vals === 'object' ? vals : {};
    const ctxMode = String(recipe.copilotContextMode || '').trim();
    if (ctxMode === 'h3_video') {
      const hasStart = !!String(v.source_image || '').trim();
      const hasEnd = !!String(v.end_image || '').trim();
      let modeStr = 'T2VA (纯文生音视频)';
      if (hasStart && hasEnd) {
        modeStr = 'FL2VA (首尾帧，Picture 1=0.00s首帧，Picture 2=尾帧)';
      } else if (hasStart) {
        modeStr = 'I2VA (图生视频，Picture 1=0.00s首帧)';
      } else if (hasEnd) {
        modeStr = 'L2VA (尾帧收敛，Picture 1=尾帧)';
      }
      const parts = [recipe.name || recipe.id, '模式: ' + modeStr, '时长: ' + formatH3DurationSec(v.duration_sec)];
      if (String(v.extend_video || '').trim()) {
        parts.push('续写前段视频: 已上传');
      }
      const audioMode = String(v.audio_mode || 'generate').trim();
      parts.push('音频模式: ' + audioMode);
      if (String(v.reference_audio || '').trim()) {
        parts.push('参考音频: 已上传 (<Audio 1>)');
      }
      return parts.join(' | ');
    }
    if (ctxMode === 'h3_ref2va') {
      const imgs = Array.isArray(v.images) ? v.images.filter((x) => !!String(x || '').trim()) : [];
      const refLabel = imgs.length > 0
        ? imgs.map((_, i) => `<Picture ${i + 1}>`).join(', ') + ` (共${imgs.length}张参考图)`
        : '无参考图';
      const parts = [recipe.name || recipe.id, '参考图: ' + refLabel, '时长: ' + formatH3DurationSec(v.duration_sec)];
      if (String(v.extend_video || '').trim()) {
        parts.push('续写视频: 已上传 (<Video 1>)');
      }
      const audioMode = String(v.audio_mode || 'generate').trim();
      parts.push('音频模式: ' + audioMode);
      if (String(v.reference_audio || '').trim()) {
        parts.push('参考音频: 已上传 (<Audio 1>)');
      }
      return parts.join(' | ');
    }
    return recipe.name || '';
  }

  function defaultEnhanceStyleForRecipe(recipe, savedStyle) {
    const styles = copilotEnhanceStyles();
    if (recipe) {
      if (recipe.copilotEnhanceStyle && styles.some((s) => s.id === recipe.copilotEnhanceStyle)) {
        return recipe.copilotEnhanceStyle;
      }
      const byRecipe = styles.find((s) => Array.isArray(s.matchRecipeIds) && s.matchRecipeIds.includes(recipe.id));
      if (byRecipe) return byRecipe.id;
      if (recipe.family) {
        const byFamily = styles.find((s) => Array.isArray(s.matchFamilies) && s.matchFamilies.includes(recipe.family));
        if (byFamily) return byFamily.id;
      }
    }
    const saved = String(savedStyle || '').trim();
    if (!saved || styleKeepBaseDefault(saved) || !styles.some((s) => s.id === saved)) {
      return (styles[0] && styles[0].id) || 'zh_rich';
    }
    return saved;
  }

  function openEnhancePromptSheet(opts) {
    const targetRecipe = (opts && opts.recipe) || currentRecipe();
    const promptKey = (opts && opts.key) || 'prompt';
    const channels = (st.channels && st.channels.channels) || [];
    const colabModels = (Array.isArray(st.colabEnhanceModels) && st.colabEnhanceModels.length)
      ? st.colabEnhanceModels
      : (Array.isArray(st.colabVlmModels) ? st.colabVlmModels : []);
    const defaultColabModel = (colabModels[0] && colabModels[0].filename) || 'Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf';

    const activeLeasesEnh = activeGpuLeases();
    const initLease = activeLeasesEnh.find((l) => l.status === 'ready' && l.loadedFamily === 'vlm_reverse')
      || activeLeasesEnh.find((l) => l.status === 'ready')
      || activeLeasesEnh[0]
      || null;
    const hasHotLease = !!initLease;
    const isHotVlmLease = hasHotLease && initLease.loadedFamily === 'vlm_reverse' && initLease.status === 'ready';
    const hotLoadedList = Array.isArray(initLease && initLease.loadedModels) ? initLease.loadedModels : [];
    const hotModelOpt = colabModels.find((m) => hotLoadedList.some((hm) => String(hm).toLowerCase() === m.filename.toLowerCase()));

    const savedEnhProv = (st.settings && st.settings.copilotEnhanceProvider) || '';
    const initCh = copilotChannel(savedEnhProv && savedEnhProv !== 'colab_gpu' ? savedEnhProv : '');
    let initProvId = '';
    if (savedEnhProv === 'colab_gpu') {
      initProvId = 'colab_gpu';
    } else if (savedEnhProv && channels.some((c) => c.id === savedEnhProv)) {
      initProvId = savedEnhProv;
    } else if (isHotVlmLease) {
      initProvId = 'colab_gpu';
    } else if (initCh) {
      initProvId = initCh.id;
    } else if (colabModels.length) {
      initProvId = 'colab_gpu';
    }

    let initModel = (st.settings && st.settings.copilotTextModel) || '';
    if (initProvId === 'colab_gpu') {
      if (hotModelOpt) {
        initModel = hotModelOpt.filename;
      } else if (!initModel || !initModel.toLowerCase().endsWith('.gguf')) {
        initModel = defaultColabModel;
      }
    } else if (!initModel || initModel.toLowerCase().endsWith('.gguf')) {
      initModel = (initCh && initCh.defaultTextModel) || '';
    }

    const prefEnhGpuLease = activeLeasesEnh.find((l) => l.status === 'ready' && l.loadedFamily === 'vlm_reverse')
      || activeLeasesEnh.find((l) => l.status === 'ready');
    const initGpu = (prefEnhGpuLease && prefEnhGpuLease.gpuType)
      || st.selectedGpuType
      || (st.settings && st.settings.defaultGpu)
      || 'L4';

    const initVals = targetRecipe ? ensureFormState(targetRecipe) : {};
    const autoRecipeHint = buildEnhanceRecipeHint(targetRecipe, initVals);
    const state = {
      sourcePrompt: (opts && typeof opts.initialPrompt === 'string') ? opts.initialPrompt : String(initVals[promptKey] || ''),
      providerId: initProvId,
      model: initModel,
      gpuType: String(initGpu).toUpperCase(),
      style: defaultEnhanceStyleForRecipe(targetRecipe, st.settings && st.settings.copilotEnhanceStyle),
      extra: '',
      resultText: '',
      resultMeta: '',
      switchError: ''
    };

    const isColab = () => state.providerId === 'colab_gpu';
    const getProvider = (pid) => {
      const targetId = pid !== undefined ? pid : state.providerId;
      if (targetId === 'colab_gpu') return null;
      return channels.find((c) => c.id === targetId) || null;
    };
    const styleLabel = (sid) => {
      const s = copilotEnhanceStyles().find((x) => x.id === sid);
      return s ? s.label : sid;
    };

    openSheet('✨ 提示词润色 (百炼 / Colab GPU 本地)', (body) => {
      // 1. Source prompt input
      const srcLbl = mk('label', 'field-label', '1. 待润色基础描述');
      const srcTa = document.createElement('textarea');
      srcTa.className = 'studio-textarea';
      srcTa.style.minHeight = '84px';
      srcTa.placeholder = '输入简单的画面想法或反推初稿，支持在 Colab 本地无审查润色扩写…';
      srcTa.value = state.sourcePrompt;
      srcTa.addEventListener('input', () => { state.sourcePrompt = srcTa.value; });

      // 2. Provider selector
      const provLbl = mk('label', 'field-label', '2. 选择润色引擎 / Provider 通道');
      const provRow = mk('div', 'studio-mini-pills');
      const colabInfoWrap = mk('div', 'studio-lora-row');
      colabInfoWrap.style.marginTop = '8px';
      colabInfoWrap.hidden = true;
      const switchBanner = mk('div', 'studio-guard-banner');
      switchBanner.hidden = true;

      // 3. Text model selector + custom input
      const modLbl = mk('label', 'field-label', '3. 文本 / 扩写模型');
      const modPills = mk('div', 'studio-mini-pills');
      const modInp = document.createElement('input');
      modInp.className = 'text-input';
      modInp.value = state.model;
      modInp.addEventListener('input', () => {
        state.model = modInp.value;
        renderModelPills();
      });

      function renderColabInfo() {
        if (!isColab()) {
          colabInfoWrap.innerHTML = '';
          colabInfoWrap.hidden = true;
          return;
        }
        colabInfoWrap.hidden = false;
        renderColabGpuStatusBox(colabInfoWrap, state, '润色', () => {
          renderColabInfo();
          renderModelPills();
        });
      }

      function renderModelPills() {
        modPills.innerHTML = '';
        if (isColab()) {
          modLbl.textContent = '3. 本地文本 / 扩写模型（与反推共享热驻留）';
          modInp.placeholder = '选择上方模型或输入资产库 .gguf 文件名';
          const lease = leaseForGpu(state.gpuType);
          const loadedList = (lease && Array.isArray(lease.loadedModels))
            ? lease.loadedModels.map((x) => String(x).toLowerCase())
            : [];
          colabModels.forEach((m) => {
            const isHot = loadedList.includes(m.filename.toLowerCase());
            let label = m.sizeHuman ? `${m.label} · ${m.sizeHuman}` : m.label;
            if (isHot) label += ' · 热驻留';
            const b = mk('button', 'studio-mini-pill' + (state.model.trim() === m.filename ? ' active' : ''), label);
            b.type = 'button';
            b.title = m.filename;
            b.addEventListener('click', () => {
              state.model = m.filename;
              modInp.value = m.filename;
              renderModelPills();
            });
            modPills.appendChild(b);
          });
          return;
        }
        modLbl.textContent = '3. 润色文本模型（点选预设或手填自定义模型 ID）';
        modInp.placeholder = '输入模型 ID，如 qwen3.8-max / qwen3.8-flash / deepseek-v4.1-flash';
        const ch = getProvider();
        const presets = (ch && ch.textModels) || [];
        presets.forEach((mid) => {
          const b = mk('button', 'studio-mini-pill' + (state.model.trim() === mid ? ' active' : ''), mid);
          b.type = 'button';
          b.addEventListener('click', () => {
            state.model = mid;
            modInp.value = mid;
            renderModelPills();
          });
          modPills.appendChild(b);
        });
      }

      function renderProviders() {
        provRow.innerHTML = '';
        channels.forEach((ch) => {
          const hasText = channelHasCap(ch, 'text.chat');
          let text = ch.label;
          if (!ch.online) text += ' · 离线';
          else if (!hasText) text += ' · 无文本权限';
          else if (ch.payAsYouGo) text += ' · 按量';
          const b = mk('button', 'studio-mini-pill' + (state.providerId === ch.id ? ' active' : ''), text);
          b.type = 'button';
          b.addEventListener('click', () => {
            const prevCh = getProvider();
            const prevPresets = (prevCh && prevCh.textModels) || [];
            const prevDef = (prevCh && prevCh.defaultTextModel) || '';
            const wasColab = state.providerId === 'colab_gpu';
            const wasPreset = wasColab || !state.model.trim() || state.model.trim() === prevDef || prevPresets.includes(state.model.trim()) || state.model.trim().toLowerCase().endsWith('.gguf');
            state.providerId = ch.id;
            state.switchError = '';
            if (wasPreset && ch.defaultTextModel) {
              state.model = ch.defaultTextModel;
              modInp.value = state.model;
            }
            renderProviders();
            renderColabInfo();
            renderModelPills();
            renderSwitchBanner();
          });
          provRow.appendChild(b);
        });

        const colabBtn = mk('button', 'studio-mini-pill' + (state.providerId === 'colab_gpu' ? ' active' : ''), formatColabProviderBtnLabel());
        colabBtn.type = 'button';
        colabBtn.title = '复用 Colab GPU 本地常驻 llama-server (127.0.0.1:8189) 润色（无审查 · 支持热驻留）';
        colabBtn.addEventListener('click', () => {
          state.providerId = 'colab_gpu';
          state.switchError = '';
          if (!state.model.trim() || !state.model.trim().toLowerCase().endsWith('.gguf')) {
            state.model = hotModelOpt ? hotModelOpt.filename : defaultColabModel;
            modInp.value = state.model;
          }
          renderProviders();
          renderColabInfo();
          renderModelPills();
          renderSwitchBanner();
        });
        provRow.appendChild(colabBtn);
      }

      function renderSwitchBanner() {
        switchBanner.innerHTML = '';
        if (state.switchError) {
          switchBanner.hidden = false;
          switchBanner.appendChild(mk('span', '', state.switchError));
          if (isColab()) {
            const blCand = channels.find((c) => c.online && channelHasCap(c, 'text.chat')) || channels.find((c) => c.online);
            if (blCand) {
              const sw = mk('button', 'btn primary sm', `切换至 ${blCand.label} 秒出`);
              sw.type = 'button';
              sw.addEventListener('click', () => {
                state.providerId = blCand.id;
                state.model = blCand.defaultTextModel || 'qwen3.8-max';
                modInp.value = state.model;
                state.switchError = '';
                renderProviders();
                renderColabInfo();
                renderModelPills();
                renderSwitchBanner();
              });
              switchBanner.appendChild(sw);
            }
            return;
          }
          const defCh = channels.find((c) => c.id === 'default');
          if (defCh && state.providerId !== 'default') {
            const sw = mk('button', 'btn primary sm', '切换至 API 直连 (default)');
            sw.type = 'button';
            sw.addEventListener('click', () => {
              state.providerId = 'default';
              state.model = defCh.defaultTextModel || 'qwen3.8-max';
              modInp.value = state.model;
              state.switchError = '';
              renderProviders();
              renderColabInfo();
              renderModelPills();
              renderSwitchBanner();
            });
            switchBanner.appendChild(sw);
          }
          return;
        }
        const ch = getProvider();
        if (ch && ch.capabilitiesRestricted && !channelHasCap(ch, 'text.chat')) {
          switchBanner.hidden = false;
          switchBanner.appendChild(mk('span', '', `通道「${ch.label}」未在本地配置授权 text.chat，提交可能触发切换提示`));
          return;
        }
        switchBanner.hidden = true;
      }

      // 4. Enhance style & custom guidance
      const styHead = mk('div', 'studio-block-head');
      styHead.appendChild(mk('label', 'field-label', '4. 润色目标与风格'));
      const manageEnhBtn = mk('button', 'studio-mini-pill', '⚙ 管理模板');
      manageEnhBtn.type = 'button';
      manageEnhBtn.addEventListener('click', () => {
        openCopilotStylesSheet('enhance', () => {
          const avail = copilotEnhanceStyles();
          if (!avail.some((x) => x.id === state.style) && avail[0]) state.style = avail[0].id;
        }, () => openEnhancePromptSheet(Object.assign({}, opts || {}, { initialPrompt: state.sourcePrompt })));
      });
      styHead.appendChild(manageEnhBtn);
      const styRow = mk('div', 'studio-mini-pills');
      const styHint = mk('div', 'deploy-hint', '');
      styHint.style.marginTop = '4px';
      styHint.style.whiteSpace = 'pre-line';
      function renderStyles() {
        styRow.innerHTML = '';
        copilotEnhanceStyles().forEach((s) => {
          const b = mk('button', 'studio-mini-pill' + (state.style === s.id ? ' active' : ''), s.label);
          b.type = 'button';
          b.title = s.desc || '';
          b.addEventListener('click', () => {
            state.style = s.id;
            renderStyles();
          });
          styRow.appendChild(b);
        });
        const curStyle = findEnhanceStyleObj(state.style);
        const lines = [];
        if (curStyle && curStyle.desc) lines.push(curStyle.desc);
        if (
          styleKeepBaseDefault(state.style) &&
          targetRecipe &&
          targetRecipe.copilotContextMode &&
          autoRecipeHint
        ) {
          lines.push('自动上下文：' + autoRecipeHint);
        }
        styHint.textContent = lines.join('\n');
        styHint.hidden = lines.length === 0;
      }

      const extInp = document.createElement('input');
      extInp.className = 'text-input';
      extInp.style.marginTop = '6px';
      extInp.placeholder = '补充要求（可选，例如：保留人物服装，重点加强胶片光影）';
      extInp.addEventListener('input', () => { state.extra = extInp.value; });

      const runBtn = mk('button', 'btn primary wide', '✨ 开始润色');
      runBtn.type = 'button';
      runBtn.style.marginTop = '12px';

      const applyResult = (res) => {
        state.resultText = res.prompt;
        const bits = [
          res.channelLabel || res.channelId || 'Colab 本地',
          res.model || state.model || '默认',
          styleLabel(res.style || state.style)
        ];
        if (res.hotHit) bits.push('热驻留秒出');
        state.resultMeta = bits.filter(Boolean).join(' · ');
        resBlock.renderResult();
        const patch = {
          copilotEnhanceProvider: state.providerId,
          copilotTextModel: state.model.trim()
        };
        if (!styleKeepBaseDefault(state.style)) {
          patch.copilotEnhanceStyle = state.style;
        }
        saveStudioSettings(patch).catch(() => {});
        toast('润色完成');
      };

      const resBlock = createCopilotResultBlock({
        state,
        targetRecipe,
        promptKey,
        applyLabel: '覆盖填入'
      });

      const asyncCtrl = createColabAsyncController({
        taskKey: 'activeEnhanceTask',
        progMapKey: 'activeEnhanceProgress',
        cbMapKey: 'activeEnhanceCallbacks',
        endpoint: '/api/studio/copilot/enhance-prompt',
        runBtn,
        cancellingLabel: '正在取消 Colab 润色…',
        toastCancel: '已取消润色',
        defaultFail: 'Colab 本地润色失败',
        restartMsg: '润色任务已中断（服务可能刚重启），请重新发起',
        onDoneResult: applyResult,
        onBusyOr503: (msg) => {
          state.switchError = msg;
          renderSwitchBanner();
        }
      });

      runBtn.addEventListener('click', async () => {
        if (!state.sourcePrompt.trim()) {
          toast('请先输入基础描述再润色');
          return;
        }
        if (!state.providerId) {
          toast('请先选择润色通道（百炼或 Colab GPU 本地）');
          return;
        }
        runBtn.disabled = true;
        const reqId = 'enh_' + Date.now() + '_' + Math.random().toString(36).slice(2, 6);
        const colabMode = isColab();
        let handedOff = false;
        state.switchError = '';
        renderSwitchBanner();
        if (colabMode) {
          asyncCtrl.setPending(reqId, '正在启动 Colab 本地润色…', '排队连接 Colab GPU…');
        } else {
          runBtn.textContent = '润色扩写中…';
        }
        try {
          const payload = {
            prompt: state.sourcePrompt.trim(),
            channelId: state.providerId,
            model: state.model.trim(),
            style: state.style,
            extra: state.extra.trim(),
            recipeHint: autoRecipeHint,
            requestId: reqId
          };
          if (colabMode) {
            payload.gpuType = state.gpuType;
            payload.async = true;
          }
          const res = await api('/api/studio/copilot/enhance-prompt', {
            method: 'POST',
            body: payload
          });
          if (res && res.task) {
            handedOff = true;
            delete st.activeEnhanceProgress[reqId];
            asyncCtrl.attachAsyncTask(res.task);
            return;
          }
          if (res && res.prompt) {
            applyResult(res);
          }
        } catch (err) {
          if (err && err.status === 409) {
            if (colabMode && err.message && err.message.includes('已有一个 Colab 本地润色')) {
              let runningTask = st.activeEnhanceTask && st.activeEnhanceTask.status === 'running' ? st.activeEnhanceTask : null;
              if (!runningTask) {
                const bs = await api('/api/studio/bootstrap').catch(() => null);
                if (bs && bs.activeEnhanceTask && bs.activeEnhanceTask.status === 'running') {
                  runningTask = bs.activeEnhanceTask;
                }
              }
              if (runningTask) {
                handedOff = true;
                delete st.activeEnhanceProgress[reqId];
                asyncCtrl.attachAsyncTask(runningTask);
                toast('已接入正在运行的 Colab 润色任务');
                return;
              }
            }
            state.switchError = err.message || (colabMode ? 'Colab 显卡当前繁忙' : '当前通道未授权 text.chat');
            renderSwitchBanner();
          } else {
            toast((err && err.message) || '润色失败', 'error');
          }
        } finally {
          if (!handedOff) {
            asyncCtrl.clearPending(reqId);
          }
        }
      });

      renderProviders();
      renderColabInfo();
      renderModelPills();
      renderSwitchBanner();
      renderStyles();
      resBlock.renderResult();

      if (st.activeEnhanceTask && st.activeEnhanceTask.status === 'running') {
        state.providerId = 'colab_gpu';
        if (st.activeEnhanceTask.model) {
          state.model = st.activeEnhanceTask.model;
          modInp.value = state.model;
        }
        renderProviders();
        renderColabInfo();
        renderModelPills();
        renderSwitchBanner();
        asyncCtrl.attachAsyncTask(st.activeEnhanceTask);
      }

      body.append(srcLbl, srcTa, provLbl, provRow, colabInfoWrap, switchBanner, modLbl, modPills, modInp, styHead, styRow, styHint, extInp, runBtn, asyncCtrl.progWrap, resBlock.resWrap);
    });
  }

  function openSheet(title, buildFn) {
    const sheet = $('studioSheet');
    const titleEl = $('studioSheetTitle');
    const body = $('studioSheetBody');
    if (!sheet || !titleEl || !body) return 0;
    st.sheetToken = (st.sheetToken || 0) + 1;
    titleEl.textContent = title;
    body.innerHTML = '';
    buildFn(body);
    sheet.hidden = false;
    st.sheetOpen = true;
    return st.sheetToken;
  }

  function closeSheet() {
    st.sheetToken = (st.sheetToken || 0) + 1;
    const sheet = $('studioSheet');
    if (!sheet || sheet.hidden) {
      st.sheetOpen = false;
      return;
    }
    sheet.hidden = true;
    st.sheetOpen = false;
  }

  function renderCopilotStylesManager(container, opts) {
    const o = opts || {};
    const state = {
      kind: o.initialKind === 'reverse' ? 'reverse' : 'enhance',
      editing: null,
      pathHint: ''
    };

    function splitCsv(raw) {
      return String(raw || '').split(/[,，]/).map((s) => s.trim()).filter(Boolean);
    }

    function applyServerLists(res) {
      if (!res) return;
      st.copilotStyles = {
        enhance: Array.isArray(res.enhance) ? res.enhance : (st.copilotStyles.enhance || []),
        reverse: Array.isArray(res.reverse) ? res.reverse : (st.copilotStyles.reverse || [])
      };
      if (res.path) state.pathHint = res.path;
      if (typeof o.onChanged === 'function') o.onChanged();
    }

    function render() {
      container.innerHTML = '';
      const bar = mk('div', 'studio-block-head');
      const kindRow = mk('div', 'studio-mini-pills');
      [['enhance', '润色模板'], ['reverse', '反推模板']].forEach(([k, lbl]) => {
        const pill = mk('button', 'studio-mini-pill' + (state.kind === k ? ' active' : ''), lbl);
        pill.type = 'button';
        pill.addEventListener('click', () => {
          state.kind = k;
          state.editing = null;
          render();
        });
        kindRow.appendChild(pill);
      });
      const addBtn = mk('button', 'studio-mini-pill', '+ 新建模板');
      addBtn.type = 'button';
      addBtn.addEventListener('click', () => {
        state.editing = {
          _isNew: true,
          id: '',
          kind: state.kind,
          label: '',
          desc: '',
          systemPrompt: '',
          matchRecipeIds: [],
          matchFamilies: [],
          keepBaseDefault: false,
          maxTokens: 0
        };
        render();
      });
      bar.append(kindRow, addBtn);
      container.appendChild(bar);

      if (state.pathHint) {
        const pHint = mk('div', 'deploy-hint', '配置文件（修改即热生效）：' + state.pathHint);
        pHint.style.marginBottom = '8px';
        container.appendChild(pHint);
      }

      if (state.editing) {
        const ed = state.editing;
        const box = mk('div', 'studio-lora-row');
        const idLbl = mk('label', 'field-label', '模板 ID（小写字母/数字/下划线/连字符）');
        const idInp = document.createElement('input');
        idInp.className = 'text-input';
        idInp.value = ed.id || '';
        idInp.disabled = !ed._isNew;
        idInp.placeholder = '如 my_anime_enhance';

        const lblLbl = mk('label', 'field-label', '显示名称');
        const lblInp = document.createElement('input');
        lblInp.className = 'text-input';
        lblInp.value = ed.label || '';
        lblInp.placeholder = '如 动漫精修';

        const descLbl = mk('label', 'field-label', '说明（可选）');
        const descInp = document.createElement('input');
        descInp.className = 'text-input';
        descInp.value = ed.desc || '';

        const sysLbl = mk('label', 'field-label', 'System Prompt *');
        const sysTa = document.createElement('textarea');
        sysTa.className = 'studio-textarea';
        sysTa.style.minHeight = '140px';
        sysTa.value = ed.systemPrompt || '';

        const recLbl = mk('label', 'field-label', '自动匹配配方 ID（逗号分隔，可选）');
        const recInp = document.createElement('input');
        recInp.className = 'text-input';
        recInp.value = Array.isArray(ed.matchRecipeIds) ? ed.matchRecipeIds.join(', ') : '';
        recInp.placeholder = '如 colab_minimax_h3_video';

        const famLbl = mk('label', 'field-label', '自动匹配家族（逗号分隔，可选）');
        const famInp = document.createElement('input');
        famInp.className = 'text-input';
        famInp.value = Array.isArray(ed.matchFamilies) ? ed.matchFamilies.join(', ') : '';
        famInp.placeholder = '如 minimax_h3_video, krea2';

        const tokLbl = mk('label', 'field-label', 'Colab MaxTokens（0=默认，支持 128–4096）');
        const tokInp = document.createElement('input');
        tokInp.className = 'text-input';
        tokInp.type = 'number';
        tokInp.value = String(ed.maxTokens || 0);

        const keepRow = mk('label', 'switch-row');
        keepRow.style.marginTop = '8px';
        keepRow.appendChild(mk('span', '', '专用模板：不覆盖用户通用默认风格'));
        const keepCb = document.createElement('input');
        keepCb.type = 'checkbox';
        keepCb.checked = Boolean(ed.keepBaseDefault);
        keepRow.appendChild(keepCb);

        const actRow = mk('div', '');
        actRow.style.display = 'flex';
        actRow.style.gap = '8px';
        actRow.style.marginTop = '10px';
        const saveBtn = mk('button', 'btn primary sm', '💾 保存模板');
        saveBtn.type = 'button';
        saveBtn.addEventListener('click', async () => {
          saveBtn.disabled = true;
          try {
            const payload = {
              id: idInp.value.trim(),
              kind: state.kind,
              label: lblInp.value.trim(),
              desc: descInp.value.trim(),
              systemPrompt: sysTa.value.trim(),
              matchRecipeIds: splitCsv(recInp.value),
              matchFamilies: splitCsv(famInp.value),
              keepBaseDefault: keepCb.checked,
              maxTokens: Number(tokInp.value) || 0,
              order: ed.order || 0
            };
            const res = await api('/api/studio/copilot/styles', { method: 'POST', body: payload });
            applyServerLists(res);
            state.editing = null;
            toast('模板已保存，立即生效');
            render();
          } catch (err) {
            toast((err && err.message) || '保存模板失败', 'error');
          } finally {
            saveBtn.disabled = false;
          }
        });
        const cancelBtn = mk('button', 'btn ghost sm', '取消');
        cancelBtn.type = 'button';
        cancelBtn.addEventListener('click', () => {
          state.editing = null;
          render();
        });
        actRow.append(saveBtn, cancelBtn);
        box.append(idLbl, idInp, lblLbl, lblInp, descLbl, descInp, sysLbl, sysTa, recLbl, recInp, famLbl, famInp, tokLbl, tokInp, keepRow, actRow);
        container.appendChild(box);
        return;
      }

      const items = state.kind === 'reverse' ? copilotReverseStyles() : copilotEnhanceStyles();
      const list = mk('div', 'studio-sheet-list');
      items.forEach((s) => {
        const card = mk('div', 'studio-lora-row');
        const head = mk('div', 'studio-block-head');
        const tag = s.builtin ? (s.userModified ? '内置(已改)' : '内置') : '自定义';
        head.appendChild(mk('strong', '', `${s.label} (${s.id}) · ${tag}`));
        const btns = mk('div', 'studio-mini-pills');
        const editBtn = mk('button', 'studio-mini-pill', '编辑');
        editBtn.type = 'button';
        editBtn.addEventListener('click', () => {
          state.editing = Object.assign({ _isNew: false }, JSON.parse(JSON.stringify(s)));
          render();
        });
        btns.appendChild(editBtn);
        if (s.builtin) {
          const rstBtn = mk('button', 'studio-mini-pill', '重置默认');
          rstBtn.type = 'button';
          rstBtn.addEventListener('click', async () => {
            try {
              const res = await api(`/api/studio/copilot/styles/${encodeURIComponent(s.id)}/reset?kind=${encodeURIComponent(state.kind)}`, { method: 'POST' });
              applyServerLists(res);
              toast('已恢复默认模板');
              render();
            } catch (err) {
              toast((err && err.message) || '重置失败', 'error');
            }
          });
          btns.appendChild(rstBtn);
        } else {
          const delBtn = mk('button', 'studio-mini-pill', '删除');
          delBtn.type = 'button';
          delBtn.addEventListener('click', async () => {
            try {
              const res = await api(`/api/studio/copilot/styles/${encodeURIComponent(s.id)}?kind=${encodeURIComponent(state.kind)}`, { method: 'DELETE' });
              applyServerLists(res);
              toast('模板已删除');
              render();
            } catch (err) {
              toast((err && err.message) || '删除失败', 'error');
            }
          });
          btns.appendChild(delBtn);
        }
        head.appendChild(btns);
        card.appendChild(head);
        if (s.desc) card.appendChild(mk('small', '', s.desc));
        const metaParts = [];
        if (Array.isArray(s.matchRecipeIds) && s.matchRecipeIds.length) metaParts.push('配方: ' + s.matchRecipeIds.join(', '));
        if (Array.isArray(s.matchFamilies) && s.matchFamilies.length) metaParts.push('家族: ' + s.matchFamilies.join(', '));
        if (s.maxTokens) metaParts.push('maxTokens: ' + s.maxTokens);
        if (metaParts.length) card.appendChild(mk('div', 'deploy-hint', metaParts.join(' · ')));
        list.appendChild(card);
      });
      container.appendChild(list);
    }

    render();
    api('/api/studio/copilot/styles').then((res) => {
      applyServerLists(res);
      render();
    }).catch(() => {});
  }

  function openCopilotStylesSheet(initialKind, onChanged, onBack) {
    openSheet('⚙ 提示词模板管理 (热生效)', (body) => {
      if (typeof onBack === 'function') {
        const backBtn = mk('button', 'btn ghost sm', '← 返回');
        backBtn.type = 'button';
        backBtn.style.marginBottom = '8px';
        backBtn.addEventListener('click', onBack);
        body.appendChild(backBtn);
      }
      const mgrWrap = mk('div', '');
      body.appendChild(mgrWrap);
      renderCopilotStylesManager(mgrWrap, { initialKind, onChanged });
    });
  }

  function openStudioConfigSheet(defaultTab, onBack) {
    const state = {
      tab: defaultTab || 'runtime', // 'styles' | 'runtime' | 'recipes'
      runtimePath: '',
      runtimeText: JSON.stringify(st.runtimeConfig || {}, null, 2),
      selectedRecipeId: (currentRecipe() && currentRecipe().id) || (st.recipes[0] && st.recipes[0].id) || '',
      recipeText: ''
    };

    openSheet('⚙️ 高级配置管理 (全热生效)', (body) => {
      const topRow = mk('div', 'studio-block-head');
      if (typeof onBack === 'function') {
        const backBtn = mk('button', 'btn ghost sm', '← 返回');
        backBtn.type = 'button';
        backBtn.addEventListener('click', onBack);
        topRow.appendChild(backBtn);
      } else {
        topRow.appendChild(mk('span', 'deploy-hint', '改写 JSON 立即热生效，无需重启'));
      }
      const refBtn = mk('button', 'studio-mini-pill', '🔄 刷新全部配置与资产');
      refBtn.type = 'button';
      refBtn.addEventListener('click', async () => {
        refBtn.disabled = true;
        refBtn.textContent = '刷新中…';
        try {
          await api('/api/studio/catalog?refresh=1');
          await refreshBootstrap();
          const rtRes = await api('/api/studio/config').catch(() => null);
          if (rtRes && rtRes.config) {
            st.runtimeConfig = rtRes.config;
            state.runtimeText = JSON.stringify(rtRes.config, null, 2);
            state.runtimePath = rtRes.path || '';
          }
          toast('全部配置与资产库已热刷新');
          renderTab();
        } catch (err) {
          toast((err && err.message) || '刷新失败', 'error');
        } finally {
          refBtn.disabled = false;
          refBtn.textContent = '🔄 刷新全部配置与资产';
        }
      });
      topRow.appendChild(refBtn);

      const tabRow = mk('div', 'studio-mini-pills');
      tabRow.style.margin = '8px 0';
      const contentWrap = mk('div', '');

      function renderTabs() {
        tabRow.innerHTML = '';
        [['styles', '提示词模板'], ['runtime', 'GPU 与模型'], ['recipes', '配方与预设']].forEach(([tid, tlbl]) => {
          const b = mk('button', 'studio-mini-pill' + (state.tab === tid ? ' active' : ''), tlbl);
          b.type = 'button';
          b.addEventListener('click', () => {
            state.tab = tid;
            renderTabs();
            renderTab();
          });
          tabRow.appendChild(b);
        });
      }

      function renderRuntimeTab() {
        contentWrap.innerHTML = '';
        if (state.runtimePath) {
          contentWrap.appendChild(mk('div', 'deploy-hint', '运行配置文件：' + state.runtimePath));
        }
        const gpuPills = mk('div', 'studio-mini-pills');
        gpuPills.style.margin = '6px 0';
        colabGpus().forEach((g) => {
          const tag = g.id + (g.telaSupported ? '·Tela' : '') + (g.paid ? '·高CU' : '');
          gpuPills.appendChild(mk('span', 'studio-mini-pill active', tag));
        });
        contentWrap.appendChild(gpuPills);

        const ta = document.createElement('textarea');
        ta.className = 'studio-textarea';
        ta.style.minHeight = '240px';
        ta.style.fontFamily = 'var(--font-mono)';
        ta.value = state.runtimeText;
        ta.addEventListener('input', () => { state.runtimeText = ta.value; });

        const btnRow = mk('div', '');
        btnRow.style.display = 'flex';
        btnRow.style.gap = '8px';
        btnRow.style.marginTop = '10px';
        const saveBtn = mk('button', 'btn primary sm', '💾 保存运行配置 (热生效)');
        saveBtn.type = 'button';
        saveBtn.addEventListener('click', async () => {
          let parsed;
          try {
            parsed = JSON.parse(state.runtimeText);
          } catch (err) {
            toast('JSON 语法错误: ' + err.message, 'error');
            return;
          }
          saveBtn.disabled = true;
          try {
            const res = await api('/api/studio/config', { method: 'PUT', body: parsed });
            if (res && res.config) {
              st.runtimeConfig = res.config;
              state.runtimeText = JSON.stringify(res.config, null, 2);
              if (res.path) state.runtimePath = res.path;
            }
            if (res && res.settings) st.settings = res.settings;
            const chRes = await api('/api/studio/channels').catch(() => null);
            if (chRes) st.channels = chRes;
            await refreshBootstrap();
            toast('运行配置已保存并热生效');
            renderRuntimeTab();
          } catch (err) {
            toast((err && err.message) || '保存失败', 'error');
          } finally {
            saveBtn.disabled = false;
          }
        });
        const rstBtn = mk('button', 'btn ghost sm', '恢复默认配置');
        rstBtn.type = 'button';
        rstBtn.addEventListener('click', async () => {
          rstBtn.disabled = true;
          try {
            const res = await api('/api/studio/config/reset', { method: 'POST' });
            if (res && res.config) {
              st.runtimeConfig = res.config;
              state.runtimeText = JSON.stringify(res.config, null, 2);
            }
            if (res && res.settings) st.settings = res.settings;
            await refreshBootstrap();
            toast('已恢复默认运行配置');
            renderRuntimeTab();
          } catch (err) {
            toast((err && err.message) || '重置失败', 'error');
          } finally {
            rstBtn.disabled = false;
          }
        });
        btnRow.append(saveBtn, rstBtn);
        contentWrap.append(ta, btnRow);
      }

      function renderRecipesTab() {
        contentWrap.innerHTML = '';
        const list = st.recipes || [];
        if (!list.length) {
          contentWrap.appendChild(mk('div', 'deploy-hint', '暂无可用配方'));
          return;
        }
        if (!list.some((x) => x.id === state.selectedRecipeId)) {
          state.selectedRecipeId = list[0].id;
        }
        const selRec = list.find((x) => x.id === state.selectedRecipeId) || list[0];
        state.recipeText = JSON.stringify(selRec, null, 2);

        const sel = document.createElement('select');
        sel.className = 'text-input';
        list.forEach((r) => {
          const op = document.createElement('option');
          op.value = r.id;
          op.textContent = `${r.name} (${r.id})${r.userModified ? ' · 已改' : ''}`;
          if (r.id === selRec.id) op.selected = true;
          sel.appendChild(op);
        });
        sel.addEventListener('change', () => {
          state.selectedRecipeId = sel.value;
          renderRecipesTab();
        });
        contentWrap.appendChild(sel);

        const presets = Array.isArray(selRec.presets) ? selRec.presets : [];
        if (presets.length) {
          const preBox = mk('div', 'studio-lora-row');
          preBox.style.marginTop = '8px';
          preBox.appendChild(mk('strong', '', `预设列表 (${presets.length})`));
          presets.forEach((p) => {
            const pr = mk('div', 'studio-block-head');
            pr.style.marginTop = '4px';
            pr.appendChild(mk('span', 'deploy-hint', `${p.label} (${p.id})`));
            const delP = mk('button', 'studio-mini-pill', '删除');
            delP.type = 'button';
            delP.addEventListener('click', async () => {
              try {
                const res = await api(`/api/studio/recipes/${encodeURIComponent(selRec.id)}/presets/${encodeURIComponent(p.id)}`, { method: 'DELETE' });
                if (res && res.recipe) {
                  const idx = st.recipes.findIndex((x) => x.id === res.recipe.id);
                  if (idx >= 0) st.recipes[idx] = res.recipe;
                }
                renderAll();
                toast('预设已删除');
                renderRecipesTab();
              } catch (err) {
                toast((err && err.message) || '删除预设失败', 'error');
              }
            });
            pr.appendChild(delP);
            preBox.appendChild(pr);
          });
          contentWrap.appendChild(preBox);
        }

        const ta = document.createElement('textarea');
        ta.className = 'studio-textarea';
        ta.style.minHeight = '220px';
        ta.style.marginTop = '8px';
        ta.style.fontFamily = 'var(--font-mono)';
        ta.value = state.recipeText;
        ta.addEventListener('input', () => { state.recipeText = ta.value; });

        const btnRow = mk('div', '');
        btnRow.style.display = 'flex';
        btnRow.style.gap = '8px';
        btnRow.style.marginTop = '10px';
        const saveBtn = mk('button', 'btn primary sm', '💾 保存配方配置 (热生效)');
        saveBtn.type = 'button';
        saveBtn.addEventListener('click', async () => {
          let parsed;
          try {
            parsed = JSON.parse(state.recipeText);
          } catch (err) {
            toast('JSON 语法错误: ' + err.message, 'error');
            return;
          }
          saveBtn.disabled = true;
          try {
            const res = await api('/api/studio/recipes/' + encodeURIComponent(selRec.id), { method: 'PUT', body: parsed });
            if (res && res.recipe) {
              const idx = st.recipes.findIndex((x) => x.id === res.recipe.id);
              if (idx >= 0) st.recipes[idx] = res.recipe;
            }
            renderAll();
            toast('配方已保存并热生效');
            renderRecipesTab();
          } catch (err) {
            toast((err && err.message) || '保存配方失败', 'error');
          } finally {
            saveBtn.disabled = false;
          }
        });
        btnRow.appendChild(saveBtn);
        if (selRec.builtin) {
          const rstBtn = mk('button', 'btn ghost sm', '恢复官方默认');
          rstBtn.type = 'button';
          rstBtn.addEventListener('click', async () => {
            rstBtn.disabled = true;
            try {
              const res = await api(`/api/studio/recipes/${encodeURIComponent(selRec.id)}/reset`, { method: 'POST' });
              if (res && res.recipe) {
                const idx = st.recipes.findIndex((x) => x.id === res.recipe.id);
                if (idx >= 0) st.recipes[idx] = res.recipe;
              }
              renderAll();
              toast('已恢复官方默认配方');
              renderRecipesTab();
            } catch (err) {
              toast((err && err.message) || '重置配方失败', 'error');
            } finally {
              rstBtn.disabled = false;
            }
          });
          btnRow.appendChild(rstBtn);
        }
        contentWrap.append(ta, btnRow);
      }

      function renderTab() {
        contentWrap.innerHTML = '';
        if (state.tab === 'styles') {
          renderCopilotStylesManager(contentWrap, { initialKind: 'enhance' });
        } else if (state.tab === 'recipes') {
          renderRecipesTab();
        } else {
          renderRuntimeTab();
        }
      }

      renderTabs();
      renderTab();
      body.append(topRow, tabRow, contentWrap);

      api('/api/studio/config').then((res) => {
        if (res && res.config) {
          st.runtimeConfig = res.config;
          state.runtimeText = JSON.stringify(res.config, null, 2);
          state.runtimePath = res.path || '';
          if (state.tab === 'runtime') renderRuntimeTab();
        }
      }).catch(() => {});
    });
  }

  function tierLabel(pref) {
    if (pref === 'tier1_url') return 'T1 秒拉';
    if (pref === 'tier2_gdrive') return 'T2 Drive';
    if (pref === 'tier3_quark') return 'T3 夸克';
    return pref || '';
  }

  function openGpuPickerSheet() {
    const curGpu = String(st.selectedGpuType || st.settings.defaultGpu || 'L4').toUpperCase();
    const leases = activeGpuLeases();

    openSheet('选择 Colab GPU 显卡', (body) => {
      if (leases.length) {
        const desc = leases.map((l) => `${String(l.gpuType || 'GPU').toUpperCase()} (${l.sessionName || 'studio-*'})`).join(' · ');
        const info = mk(
          'div',
          'studio-warning-pill',
          `当前活跃卡：${desc}；不同规格显卡独立运行互不抢占`
        );
        info.style.marginBottom = '10px';
        body.appendChild(info);
      }

      const list = mk('div', 'studio-sheet-list');
      colabGpus().forEach((g) => {
        const item = mk('button', 'studio-sheet-item' + (curGpu === g.id ? ' active' : ''));
        item.type = 'button';
        const main = mk('div', 'studio-sheet-item-main');
        main.appendChild(mk('strong', '', g.label));
        main.appendChild(mk('small', '', g.desc));
        item.appendChild(main);

        const gl = leaseForGpu(g.id);
        if (gl) {
          const badge = mk('span', 'studio-tier-badge', gl.status === 'ready' ? '当前热卡' : '运行中');
          badge.dataset.tier = 'tier1_url';
          item.appendChild(badge);
        } else if (g.paid) {
          item.appendChild(mk('span', 'studio-tier-badge', '高CU'));
        } else if (String(st.settings.defaultGpu || 'L4').toUpperCase() === g.id) {
          item.appendChild(mk('span', 'studio-tier-badge', '默认'));
        }

        item.addEventListener('click', () => {
          st.selectedGpuType = g.id;
          closeSheet();
          renderAll();
          if (!gl && leases.length > 0) {
            toast(`已选 ${g.id}，下次生成将并行启动（不中断其他运行卡）`);
          }
        });
        list.appendChild(item);
      });
      body.appendChild(list);

      const actions = mk('div', '');
      actions.style.display = 'flex';
      actions.style.gap = '8px';
      actions.style.marginTop = '12px';

      const setDefBtn = mk('button', 'btn ghost sm', `设为默认 (${curGpu})`);
      setDefBtn.type = 'button';
      setDefBtn.style.flex = '1';
      setDefBtn.addEventListener('click', async () => {
        try {
          const chosen = String(st.selectedGpuType || st.settings.defaultGpu || 'L4').toUpperCase();
          await saveStudioSettings({
            defaultGpu: chosen,
            defaultBailianChannel: st.selectedChannelId || st.settings.defaultBailianChannel || ''
          });
          toast(`已将默认显卡设为 ${chosen}`);
          closeSheet();
          renderAll();
        } catch (err) {
          toast((err && err.message) || '保存失败', 'error');
        }
      });

      const moreBtn = mk('button', 'btn ghost sm', '租约与网盘设置…');
      moreBtn.type = 'button';
      moreBtn.style.flex = '1';
      moreBtn.addEventListener('click', () => openGPUSettingsSheet());

      actions.append(setDefBtn, moreBtn);
      body.appendChild(actions);
    });
  }

  function collectStudioAssetsByRole(family, role) {
    const famAssets = (st.assetsByFamily && st.assetsByFamily[family]) || {};
    if (role === 'diffusion_model') return famAssets.diffusion_models || [];
    if (role === 'vae') {
      const out = [];
      const seen = new Set();
      const pushList = (arr) => {
        (arr || []).forEach((m) => {
          if (!m || !m.canonical_filename || seen.has(m.canonical_filename)) return;
          seen.add(m.canonical_filename);
          out.push(m);
        });
      };
      pushList(famAssets.vaes);
      if (family === 'viggle_remake') {
        pushList((st.assetsByFamily && st.assetsByFamily.minimax_h3_video && st.assetsByFamily.minimax_h3_video.vaes) || []);
      }
      return out;
    }
    if (role === 'latent_upscaler') return famAssets.upscalers || [];
    if (role === 'text_encoder') {
      const out = [];
      const seen = new Set();
      const pushList = (arr) => {
        (arr || []).forEach((m) => {
          if (!m || !m.canonical_filename || seen.has(m.canonical_filename)) return;
          seen.add(m.canonical_filename);
          out.push(m);
        });
      };
      pushList(famAssets.text_encoders);
      if (family === 'minimax_h3_video' || family === 'viggle_remake') {
        if (family === 'viggle_remake') {
          pushList((st.assetsByFamily && st.assetsByFamily.minimax_h3_video && st.assetsByFamily.minimax_h3_video.text_encoders) || []);
        }
        pushList((st.assetsByFamily && st.assetsByFamily.minimax_h3 && st.assetsByFamily.minimax_h3.text_encoders) || []);
      }
      return out;
    }
    const fieldMap = {
      upscaler: 'upscalers',
      controlnet: 'controlnets',
      aux: 'aux_models'
    };
    const field = fieldMap[role];
    if (!field) return [];
    const out = [];
    const seen = new Set();
    const pushList = (arr) => {
      (arr || []).forEach((m) => {
        if (!m || !m.canonical_filename || seen.has(m.canonical_filename)) return;
        seen.add(m.canonical_filename);
        out.push(m);
      });
    };
    pushList(famAssets[field]);
    Object.keys(st.assetsByFamily || {}).forEach((k) => {
      if (k !== family) pushList(st.assetsByFamily[k][field]);
    });
    return out;
  }

  function openParamSheet(recipe, inp) {
    const vals = ensureFormState(recipe);
    if (inp.type === 'ratio_chips' || inp.type === 'channel_model_select' || inp.type === 'select') {
      openSheet(inp.label, (body) => {
        const list = mk('div', 'studio-sheet-list');
        let customBox = null;
        function syncCustomBoxVisibility() {
          if (!customBox) return;
          customBox.hidden = vals[inp.key] !== 'custom';
        }
        (inp.options || []).forEach((opt) => {
          const item = mk('button', 'studio-sheet-item' + (vals[inp.key] === opt.value ? ' active' : ''));
          item.type = 'button';
          const main = mk('div', 'studio-sheet-item-main');
          main.appendChild(mk('strong', '', opt.label || opt.value));
          if (opt.width && opt.height) main.appendChild(mk('small', '', `${opt.width} × ${opt.height}`));
          item.appendChild(main);
          item.addEventListener('click', () => {
            vals[inp.key] = opt.value;
            if (inp.type === 'ratio_chips' && opt.value === 'custom') {
              list.querySelectorAll('.studio-sheet-item').forEach((el) => el.classList.remove('active'));
              item.classList.add('active');
              if (vals.custom_width === undefined) vals.custom_width = 1024;
              if (vals.custom_height === undefined) vals.custom_height = 1024;
              syncCustomBoxVisibility();
              renderCreateForm();
              return;
            }
            closeSheet();
            renderCreateForm();
          });
          list.appendChild(item);
        });
        body.appendChild(list);

        if (inp.type === 'ratio_chips' && inp.key === 'ratio') {
          customBox = mk('div', 'studio-lora-row');
          customBox.style.marginTop = '12px';
          customBox.appendChild(mk('strong', '', '自定义宽高 (自动按 32px 对齐)'));
          const grid = mk('div', '');
          grid.style.cssText = 'display:grid;grid-template-columns:1fr 1fr;gap:8px;margin:8px 0';

          const snap32 = (n, fallback) => {
            const num = parseInt(n, 10);
            if (!Number.isFinite(num)) return fallback;
            return Math.max(512, Math.min(2048, Math.round(num / 32) * 32));
          };
          const wInp = document.createElement('input');
          wInp.className = 'text-input';
          wInp.type = 'number';
          wInp.min = '512';
          wInp.max = '2048';
          wInp.step = '32';
          wInp.placeholder = '宽度 (px)';
          wInp.value = String(vals.custom_width || 1024);
          wInp.addEventListener('change', () => {
            vals.custom_width = snap32(wInp.value, 1024);
            wInp.value = String(vals.custom_width);
            renderCreateForm();
          });

          const hInp = document.createElement('input');
          hInp.className = 'text-input';
          hInp.type = 'number';
          hInp.min = '512';
          hInp.max = '2048';
          hInp.step = '32';
          hInp.placeholder = '高度 (px)';
          hInp.value = String(vals.custom_height || 1024);
          hInp.addEventListener('change', () => {
            vals.custom_height = snap32(hInp.value, 1024);
            hInp.value = String(vals.custom_height);
            renderCreateForm();
          });
          grid.append(wInp, hInp);
          customBox.appendChild(grid);

          const quickRow = mk('div', 'studio-mini-pills');
          [[1024, 1024], [768, 1280], [1280, 768], [1536, 1024], [1024, 1536]].forEach(([qw, qh]) => {
            const qb = mk('button', 'studio-mini-pill', `${qw}×${qh}`);
            qb.type = 'button';
            qb.addEventListener('click', () => {
              vals.custom_width = qw;
              vals.custom_height = qh;
              wInp.value = String(qw);
              hInp.value = String(qh);
              renderCreateForm();
            });
            quickRow.appendChild(qb);
          });
          customBox.appendChild(quickRow);

          const doneBtn = mk('button', 'btn primary wide sm', '确认自定义尺寸');
          doneBtn.type = 'button';
          doneBtn.style.marginTop = '8px';
          doneBtn.addEventListener('click', () => {
            vals[inp.key] = 'custom';
            vals.custom_width = snap32(wInp.value, 1024);
            vals.custom_height = snap32(hInp.value, 1024);
            closeSheet();
            renderCreateForm();
          });
          customBox.appendChild(doneBtn);
          body.appendChild(customBox);
          syncCustomBoxVisibility();
        }
      });
      return;
    }

    if (inp.type === 'stepper') {
      openSheet(inp.label, (body) => {
        const row = mk('div', 'studio-row-control');
        row.appendChild(mk('span', '', inp.label));
        const stp = mk('div', 'studio-stepper');
        const minV = Number(inp.min ?? 1);
        const maxV = Number(inp.max ?? 4);
        const valSpan = mk('strong', '', String(vals[inp.key] ?? minV));
        const minus = mk('button', '', '−');
        minus.type = 'button';
        const plus = mk('button', '', '+');
        plus.type = 'button';
        minus.addEventListener('click', () => {
          const n = Math.max(minV, Number(vals[inp.key] ?? minV) - 1);
          vals[inp.key] = n;
          valSpan.textContent = String(n);
          renderCreateForm();
        });
        plus.addEventListener('click', () => {
          const n = Math.min(maxV, Number(vals[inp.key] ?? minV) + 1);
          vals[inp.key] = n;
          valSpan.textContent = String(n);
          renderCreateForm();
        });
        stp.append(minus, valSpan, plus);
        row.appendChild(stp);
        body.appendChild(row);
      });
      return;
    }

    if (inp.type === 'number') {
      openSheet(inp.label, (body) => {
        const minV = Number(inp.min ?? 0);
        const maxV = Number(inp.max ?? 100);
        const stepV = Number(inp.step ?? 1);
        const curV = vals[inp.key] !== undefined ? Number(vals[inp.key]) : Number(inp.default ?? minV);
        const row = mk('div', 'studio-row-control');
        const valLbl = mk('strong', '', String(curV));
        row.append(mk('span', '', inp.label), valLbl);
        const range = document.createElement('input');
        range.type = 'range';
        range.className = 'studio-lora-slider';
        range.min = String(minV);
        range.max = String(maxV);
        range.step = String(stepV);
        range.value = String(curV);
        const numInp = document.createElement('input');
        numInp.type = 'number';
        numInp.className = 'text-input';
        numInp.style.marginTop = '10px';
        numInp.min = String(minV);
        numInp.max = String(maxV);
        numInp.step = String(stepV);
        numInp.value = String(curV);
        const sync = (raw) => {
          const parsed = Number(raw);
          if (!Number.isFinite(parsed)) return;
          vals[inp.key] = parsed;
          valLbl.textContent = String(parsed);
          range.value = String(parsed);
          numInp.value = String(parsed);
          renderCreateForm();
        };
        range.addEventListener('input', () => sync(range.value));
        numInp.addEventListener('input', () => sync(numInp.value));
        const okBtn = mk('button', 'btn primary wide', '完成');
        okBtn.type = 'button';
        okBtn.style.marginTop = '12px';
        okBtn.addEventListener('click', closeSheet);
        body.append(row, range, numInp, okBtn);
      });
      return;
    }

    if (inp.type === 'text') {
      openSheet(inp.label, (body) => {
        const ti = document.createElement('input');
        ti.className = 'text-input';
        ti.type = 'text';
        ti.placeholder = inp.placeholder || '';
        ti.value = vals[inp.key] || '';
        ti.addEventListener('input', () => {
          vals[inp.key] = ti.value;
          renderCreateForm();
        });
        const okBtn = mk('button', 'btn primary wide', '确认');
        okBtn.type = 'button';
        okBtn.style.marginTop = '12px';
        okBtn.addEventListener('click', closeSheet);
        body.append(ti, okBtn);
      });
      return;
    }

    if (inp.type === 'toggle') {
      vals[inp.key] = !vals[inp.key];
      renderCreateForm();
      return;
    }

    if (inp.type === 'asset_picker') {
      const items = collectStudioAssetsByRole(recipe.family, inp.role);
      const famInfo = (st.families && st.families[recipe.family]) || {};
      const titleSuffix = inp.role === 'upscaler' ? '超分模型' : (recipe.family || '通用');
      openSheet(`${inp.label} (${titleSuffix})`, (body) => {
        if (famInfo.caveats && famInfo.caveats.length) {
          const tip = mk('div', 'studio-warning-pill', '注意：' + famInfo.caveats[0]);
          tip.style.marginBottom = '10px';
          body.appendChild(tip);
        }
        const list = mk('div', 'studio-sheet-list');
        if (!items.length) {
          list.appendChild(mk('div', 'studio-empty', '资产库暂无匹配模型，将使用配方默认权重'));
        }
        items.forEach((m) => {
          const item = mk('button', 'studio-sheet-item' + (vals[inp.key] === m.canonical_filename ? ' active' : ''));
          item.type = 'button';
          const main = mk('div', 'studio-sheet-item-main');
          main.appendChild(mk('strong', '', m.canonical_filename));
          main.appendChild(mk('small', '', `${m.size_human || ''} · ${m.precision || 'unknown'}${m.notes ? ' · ' + m.notes : ''}`));
          item.appendChild(main);
          const badge = mk('span', 'studio-tier-badge', tierLabel(m.preferred_source));
          badge.dataset.tier = m.preferred_source || '';
          item.appendChild(badge);
          item.addEventListener('click', () => {
            vals[inp.key] = m.canonical_filename;
            closeSheet();
            renderCreateForm();
          });
          list.appendChild(item);
        });
        body.appendChild(list);
      });
      return;
    }

    if (inp.type === 'lora_stack') {
      const famAssets = (st.assetsByFamily && st.assetsByFamily[recipe.family]) || {};
      const allLoras = famAssets.loras || [];
      const maxLoras = Number(inp.max || 4);
      openSheet(`选择 ${recipe.family || ''} LoRA (防跨架构混用)`, (body) => {
        const search = document.createElement('input');
        search.className = 'text-input';
        search.placeholder = '搜索 LoRA 文件名、触发词或备注…';
        search.style.marginBottom = '10px';
        body.appendChild(search);

        const list = mk('div', 'studio-sheet-list');
        body.appendChild(list);

        function draw() {
          list.innerHTML = '';
          const q = (search.value || '').trim().toLowerCase();
          const cur = Array.isArray(vals[inp.key]) ? vals[inp.key] : [];
          const filtered = allLoras.filter((m) => {
            if (!q) return true;
            const tw = Array.isArray(m.trigger_words) ? m.trigger_words.join(' ').toLowerCase() : '';
            return m.canonical_filename.toLowerCase().includes(q) || (m.notes || '').toLowerCase().includes(q) || tw.includes(q);
          });
          if (!filtered.length) {
            list.appendChild(mk('div', 'studio-empty', '未找到匹配的同家族 LoRA'));
            return;
          }
          filtered.slice(0, 60).forEach((m) => {
            const idx = cur.findIndex((x) => x.name === m.canonical_filename);
            const active = idx >= 0;
            const row = mk('div', 'studio-lora-row' + (active ? ' active' : ''));
            const top = mk('div', 'studio-lora-top');
            const left = mk('div', 'studio-sheet-item-main');
            left.appendChild(mk('strong', '', m.canonical_filename));
            left.appendChild(mk('small', '', `${m.size_human || ''}${m.notes ? ' · ' + m.notes : ''}`));
            top.appendChild(left);

            const badge = mk('span', 'studio-tier-badge', tierLabel(m.preferred_source));
            badge.dataset.tier = m.preferred_source || '';
            top.appendChild(badge);

            const migJob = activeAssetJobFor(m);
            const hasQuark = m.sources && Array.isArray(m.sources.quark) && m.sources.quark.length > 0;
            const hasGDrive = m.sources && Array.isArray(m.sources.gdrive) && m.sources.gdrive.length > 0;
            if (migJob) {
              top.appendChild(mk('span', 'studio-mini-tag', migJob.status === 'queued' ? '迁移排队' : `迁移${migJob.progressPct || 0}%`));
            } else if (m.preferred_source === 'tier3_quark' && hasQuark && !hasGDrive) {
              const migBtn = mk('button', 'btn ghost sm', '→Drive');
              migBtn.type = 'button';
              migBtn.title = '后台免占本机磁盘迁移至 Google Drive';
              migBtn.addEventListener('click', async () => {
                await submitAssetMigration([m]);
                draw();
              });
              top.appendChild(migBtn);
            }

            const isSlider = /slider|滑块/i.test(m.canonical_filename || '');
            const toggleBtn = mk('button', active ? 'btn primary sm' : 'btn ghost sm', active ? '已选' : '添加');
            toggleBtn.type = 'button';
            toggleBtn.addEventListener('click', () => {
              const next = Array.isArray(vals[inp.key]) ? vals[inp.key].slice() : [];
              const existingIdx = next.findIndex((x) => x.name === m.canonical_filename);
              if (existingIdx >= 0) {
                next.splice(existingIdx, 1);
              } else {
                if (next.length >= maxLoras) {
                  toast(`最多叠加 ${maxLoras} 个 LoRA`);
                  return;
                }
                const initW = isSlider ? 0.5 : 0.7;
                const itemObj = { name: m.canonical_filename, strength: initW };
                if (inp.dualWeight) itemObj.strength_clip = initW;
                next.push(itemObj);
              }
              vals[inp.key] = next;
              renderCreateForm();
              draw();
            });
            top.appendChild(toggleBtn);
            row.appendChild(top);

            if (Array.isArray(m.trigger_words) && m.trigger_words.length) {
              const twWrap = mk('div', 'studio-trigger-chips');
              twWrap.appendChild(mk('span', 'studio-trigger-lbl', '触发词:'));
              m.trigger_words.slice(0, 8).forEach((tw) => {
                const chip = mk('button', 'studio-trigger-chip', `+ ${tw}`);
                chip.type = 'button';
                chip.title = '点击一键插入到提示词';
                chip.addEventListener('click', () => {
                  const curP = String(vals.prompt || '').trim();
                  if (curP.toLowerCase().includes(String(tw).toLowerCase())) {
                    toast('提示词中已包含该触发词');
                    return;
                  }
                  vals.prompt = curP ? `${curP}, ${tw}` : String(tw);
                  renderCreateForm();
                  toast(`已插入触发词: ${tw}`);
                });
                twWrap.appendChild(chip);
              });
              row.appendChild(twWrap);
            }

            if (active) {
              const sw = mk('div', 'studio-row-control');
              const lbl = mk('span', '', `${inp.dualWeight ? 'Model ' : ''}权重 ${Number(cur[idx].strength).toFixed(2)}`);
              const slider = document.createElement('input');
              slider.type = 'range';
              slider.className = 'studio-lora-slider';
              slider.min = '-2.0';
              slider.max = '2.0';
              slider.step = '0.05';
              slider.value = String(cur[idx].strength);
              slider.addEventListener('input', () => {
                cur[idx].strength = parseFloat(slider.value);
                lbl.textContent = `${inp.dualWeight ? 'Model ' : ''}权重 ${cur[idx].strength.toFixed(2)}`;
                renderCreateForm();
              });
              sw.append(lbl, slider);
              row.appendChild(sw);

              if (inp.dualWeight) {
                const initClip = cur[idx].strength_clip !== undefined ? Number(cur[idx].strength_clip) : Number(cur[idx].strength);
                const csw = mk('div', 'studio-row-control');
                csw.style.marginTop = '4px';
                const clbl = mk('span', '', `CLIP 权重 ${initClip.toFixed(2)}`);
                const cslider = document.createElement('input');
                cslider.type = 'range';
                cslider.className = 'studio-lora-slider';
                cslider.min = '-2.0';
                cslider.max = '2.0';
                cslider.step = '0.05';
                cslider.value = String(initClip);
                cslider.addEventListener('input', () => {
                  cur[idx].strength_clip = parseFloat(cslider.value);
                  clbl.textContent = `CLIP 权重 ${cur[idx].strength_clip.toFixed(2)}`;
                  renderCreateForm();
                });
                csw.append(clbl, cslider);
                row.appendChild(csw);
              }
            }
            list.appendChild(row);
          });
        }
        search.addEventListener('input', draw);
        draw();
      });
    }
  }

  function openAdvancedSheet(recipe) {
    const vals = ensureFormState(recipe);
    openSheet('高级参数与配方保存', (body) => {
      (recipe.inputs || []).filter((i) => i.advanced && isFieldVisible(recipe, i, vals)).forEach((inp) => {
        if (inp.type === 'toggle') {
          const row = mk('label', 'switch-row');
          row.appendChild(mk('span', '', inp.label));
          const cb = document.createElement('input');
          cb.type = 'checkbox';
          cb.checked = !!vals[inp.key];
          cb.addEventListener('change', () => {
            vals[inp.key] = cb.checked;
            renderCreateForm();
          });
          row.appendChild(cb);
          body.appendChild(row);
        } else if (inp.type === 'textarea') {
          const lbl = mk('label', 'field-label', inp.label);
          const ta = document.createElement('textarea');
          ta.className = 'studio-textarea';
          ta.style.minHeight = '64px';
          ta.placeholder = inp.placeholder || '';
          ta.value = vals[inp.key] || '';
          ta.addEventListener('input', () => { vals[inp.key] = ta.value; });
          body.append(lbl, ta);
        } else if (inp.type === 'lora_stack') {
          const btnRow = mk('div', 'studio-row-control');
          btnRow.appendChild(mk('span', '', inp.label));
          const arr = Array.isArray(vals[inp.key]) ? vals[inp.key] : [];
          const pickBtn = mk('button', 'btn ghost sm', arr.length ? `已选 ${arr.length} 个 · 编辑` : '选择 LoRA');
          pickBtn.type = 'button';
          pickBtn.addEventListener('click', () => openParamSheet(recipe, inp));
          btnRow.appendChild(pickBtn);
          body.appendChild(btnRow);
        } else if (inp.type === 'asset_picker') {
          const btnRow = mk('div', 'studio-row-control');
          btnRow.appendChild(mk('span', '', inp.label));
          const curTxt = formatParamChipValue(recipe, inp, vals[inp.key], vals);
          const pickBtn = mk('button', 'btn ghost sm', `${curTxt} · 更换`);
          pickBtn.type = 'button';
          pickBtn.addEventListener('click', () => openParamSheet(recipe, inp));
          btnRow.appendChild(pickBtn);
          body.appendChild(btnRow);
        } else if (inp.type === 'select') {
          const lbl = mk('label', 'field-label', inp.label);
          const sel = document.createElement('select');
          sel.className = 'text-input';
          (inp.options || []).forEach((o) => {
            const op = document.createElement('option');
            op.value = o.value;
            op.textContent = o.label;
            if (vals[inp.key] === o.value) op.selected = true;
            sel.appendChild(op);
          });
          sel.addEventListener('change', () => { vals[inp.key] = sel.value; });
          body.append(lbl, sel);
        } else {
          const lbl = mk('label', 'field-label', inp.label);
          const inpEl = document.createElement('input');
          inpEl.className = 'text-input';
          inpEl.type = 'number';
          if (inp.min !== undefined) inpEl.min = String(inp.min);
          if (inp.max !== undefined) inpEl.max = String(inp.max);
          if (inp.step !== undefined) inpEl.step = String(inp.step);
          const defVal = inp.default !== undefined ? inp.default : -1;
          inpEl.value = vals[inp.key] !== undefined ? String(vals[inp.key]) : String(defVal);
          inpEl.addEventListener('input', () => {
            const num = Number(inpEl.value);
            vals[inp.key] = (inpEl.value !== '' && Number.isFinite(num)) ? num : defVal;
            renderCreateForm();
          });
          body.append(lbl, inpEl);
        }
      });

      if (recipe.engine === 'colab_comfy') {
        const toolRow = mk('div', 'studio-adv-tools');
        const sweepBtn = mk('button', 'btn ghost sm', '🧪 扫参对比 (XYZ)');
        sweepBtn.type = 'button';
        sweepBtn.addEventListener('click', () => openSweepSheet(recipe, vals));
        const impBtn = mk('button', 'btn ghost sm', '📦 导入 JSON / PNG');
        impBtn.type = 'button';
        impBtn.addEventListener('click', () => openWorkflowImportSheet({ defaultTab: 'json', targetRecipe: recipe }));
        toolRow.append(sweepBtn, impBtn);
        body.appendChild(toolRow);
      }

      // Save as custom recipe button
      const actions = mk('div', '', '');
      actions.style.display = 'flex';
      actions.style.gap = '8px';
      actions.style.marginTop = '14px';
      const saveBtn = mk('button', 'btn primary', '💾 存为我的配方');
      saveBtn.type = 'button';
      saveBtn.style.flex = '1';
      saveBtn.addEventListener('click', () => openSaveCustomRecipeSheet(recipe, vals));
      actions.appendChild(saveBtn);

      if (!recipe.builtin) {
        const delBtn = mk('button', 'btn danger', '删除配方');
        delBtn.type = 'button';
        delBtn.addEventListener('click', async () => {
          try {
            await api('/api/studio/recipes/' + encodeURIComponent(recipe.id), { method: 'DELETE' });
            toast('已删除自定义配方');
            closeSheet();
            await refreshBootstrap();
          } catch (err) {
            toast(err.message, 'error');
          }
        });
        actions.appendChild(delBtn);
      }
      body.appendChild(actions);
    });
  }

  function openSaveCustomRecipeSheet(baseRecipe, vals) {
    openSheet('保存为自定义配方', (body) => {
      const nameLbl = mk('label', 'field-label', '配方名称');
      const nameInp = document.createElement('input');
      nameInp.className = 'text-input';
      nameInp.placeholder = '例如：我的古风柔光特调';
      nameInp.value = baseRecipe.name + ' · 自用';

      const saveBtn = mk('button', 'btn primary wide', '保存配方');
      saveBtn.type = 'button';
      saveBtn.style.marginTop = '14px';
      saveBtn.addEventListener('click', async () => {
        const nm = nameInp.value.trim();
        if (!nm) { toast('请输入名称'); return; }
        const clone = JSON.parse(JSON.stringify(baseRecipe));
        clone.id = 'custom_' + Date.now();
        clone.name = nm;
        clone.builtin = false;
        clone.order = 500;
        clone.inputs = (clone.inputs || []).map((inp) => {
          if (vals[inp.key] !== undefined && inp.key !== 'prompt' && inp.key !== 'images') {
            inp.default = JSON.parse(JSON.stringify(vals[inp.key]));
          }
          return inp;
        });
        try {
          const res = await api('/api/studio/recipes', { method: 'POST', body: clone });
          if (res && res.recipe) {
            toast('已保存配方');
            closeSheet();
            await refreshBootstrap();
            st.selectedRecipeId = res.recipe.id;
            renderAll();
          }
        } catch (err) {
          toast(err.message, 'error');
        }
      });
      body.append(nameLbl, nameInp, saveBtn);
    });
  }

  function openMaskEditorSheet(recipe, inp, vals) {
    const srcPath = String(vals.source_image || '');
    if (!srcPath) {
      toast('请先选择待编辑原图');
      return;
    }
    openSheet('手绘涂抹重绘遮罩 (红色区将被重绘)', (body) => {
      const hint = mk('div', 'studio-warning-pill', '单指/鼠标涂抹需要重绘或移除的区域；底部保存为 ComfyUI 识别的纯黑白遮罩');
      hint.style.marginBottom = '10px';
      body.appendChild(hint);

      const tools = mk('div', 'studio-mask-toolbar');
      let mode = 'paint'; // 'paint' | 'erase'
      let brushSize = 36;
      const paintBtn = mk('button', 'studio-mini-pill active', '✏️ 画笔');
      paintBtn.type = 'button';
      const eraseBtn = mk('button', 'studio-mini-pill', '🧹 橡皮');
      eraseBtn.type = 'button';
      const undoBtn = mk('button', 'studio-mini-pill', '↩ 撤销');
      undoBtn.type = 'button';
      const invertBtn = mk('button', 'studio-mini-pill', '⇄ 反选');
      invertBtn.type = 'button';
      const clearBtn = mk('button', 'studio-mini-pill', '🗑 清空');
      clearBtn.type = 'button';
      tools.append(paintBtn, eraseBtn, undoBtn, invertBtn, clearBtn);

      const brushRow = mk('div', 'studio-row-control');
      const brushLbl = mk('span', '', `画笔大小 ${brushSize}px`);
      const brushRange = document.createElement('input');
      brushRange.type = 'range';
      brushRange.className = 'studio-lora-slider';
      brushRange.min = '8';
      brushRange.max = '120';
      brushRange.step = '2';
      brushRange.value = String(brushSize);
      brushRange.addEventListener('input', () => {
        brushSize = parseInt(brushRange.value, 10) || 36;
        brushLbl.textContent = `画笔大小 ${brushSize}px`;
      });
      brushRow.append(brushLbl, brushRange);

      const stageWrap = mk('div', 'studio-mask-stage');
      const bgCanvas = document.createElement('canvas');
      const drawCanvas = document.createElement('canvas');
      drawCanvas.className = 'studio-mask-overlay';
      stageWrap.append(bgCanvas, drawCanvas);

      const maskCanvas = document.createElement('canvas');
      let mctx = null;
      let dctx = null;
      const historyStack = [];
      let natW = 1024;
      let natH = 1024;
      let loaded = false;

      function redrawOverlayFromMask() {
        if (!mctx || !dctx) return;
        const mData = mctx.getImageData(0, 0, natW, natH);
        const oData = dctx.createImageData(natW, natH);
        const src = mData.data;
        const dst = oData.data;
        for (let i = 0; i < src.length; i += 4) {
          if (src[i] > 127) {
            dst[i] = 236;
            dst[i + 1] = 72;
            dst[i + 2] = 153;
            dst[i + 3] = 150;
          }
        }
        dctx.putImageData(oData, 0, 0);
      }

      function pushHistory() {
        if (!mctx) return;
        try {
          historyStack.push(mctx.getImageData(0, 0, natW, natH));
          if (historyStack.length > 20) historyStack.shift();
        } catch (e) {}
      }

      paintBtn.addEventListener('click', () => {
        mode = 'paint';
        paintBtn.classList.add('active');
        eraseBtn.classList.remove('active');
      });
      eraseBtn.addEventListener('click', () => {
        mode = 'erase';
        eraseBtn.classList.add('active');
        paintBtn.classList.remove('active');
      });
      undoBtn.addEventListener('click', () => {
        if (!historyStack.length || !mctx) return;
        const snap = historyStack.pop();
        mctx.putImageData(snap, 0, 0);
        redrawOverlayFromMask();
      });
      clearBtn.addEventListener('click', () => {
        if (!mctx) return;
        pushHistory();
        mctx.fillStyle = '#000000';
        mctx.fillRect(0, 0, natW, natH);
        dctx.clearRect(0, 0, natW, natH);
      });
      invertBtn.addEventListener('click', () => {
        if (!mctx) return;
        pushHistory();
        const imgData = mctx.getImageData(0, 0, natW, natH);
        const d = imgData.data;
        for (let i = 0; i < d.length; i += 4) {
          const val = d[i] > 127 ? 0 : 255;
          d[i] = val;
          d[i + 1] = val;
          d[i + 2] = val;
          d[i + 3] = 255;
        }
        mctx.putImageData(imgData, 0, 0);
        redrawOverlayFromMask();
      });

      const img = new Image();
      img.onload = () => {
        natW = Math.max(1, img.naturalWidth || 1024);
        natH = Math.max(1, img.naturalHeight || 1024);
        bgCanvas.width = natW;
        bgCanvas.height = natH;
        drawCanvas.width = natW;
        drawCanvas.height = natH;
        maskCanvas.width = natW;
        maskCanvas.height = natH;
        const bctx = bgCanvas.getContext('2d');
        dctx = drawCanvas.getContext('2d');
        mctx = maskCanvas.getContext('2d');
        bctx.drawImage(img, 0, 0, natW, natH);
        mctx.fillStyle = '#000000';
        mctx.fillRect(0, 0, natW, natH);
        loaded = true;

        const existingMask = typeof vals[inp.key] === 'string' ? vals[inp.key] : '';
        if (existingMask) {
          const mImg = new Image();
          mImg.onload = () => {
            mctx.drawImage(mImg, 0, 0, natW, natH);
            redrawOverlayFromMask();
          };
          mImg.src = rawUrl(existingMask);
        }
      };
      img.onerror = () => toast('原图加载失败', 'error');
      img.src = rawUrl(srcPath);

      let drawing = false;
      let lastPt = null;
      function canvasPos(ev) {
        const rect = drawCanvas.getBoundingClientRect();
        const scaleX = natW / Math.max(1, rect.width);
        const scaleY = natH / Math.max(1, rect.height);
        return {
          x: (ev.clientX - rect.left) * scaleX,
          y: (ev.clientY - rect.top) * scaleY,
          r: brushSize * Math.max(scaleX, scaleY)
        };
      }
      function strokeSegment(a, b) {
        if (!mctx || !dctx) return;
        const radius = a.r;
        mctx.lineCap = 'round';
        mctx.lineJoin = 'round';
        mctx.lineWidth = radius;
        mctx.strokeStyle = mode === 'erase' ? '#000000' : '#FFFFFF';
        mctx.beginPath();
        mctx.moveTo(a.x, a.y);
        mctx.lineTo(b.x, b.y);
        mctx.stroke();

        dctx.save();
        dctx.lineCap = 'round';
        dctx.lineJoin = 'round';
        dctx.lineWidth = radius;
        if (mode === 'erase') {
          dctx.globalCompositeOperation = 'destination-out';
          dctx.strokeStyle = 'rgba(0,0,0,1)';
        } else {
          dctx.globalCompositeOperation = 'source-over';
          dctx.strokeStyle = 'rgba(236, 72, 153, 0.55)';
        }
        dctx.beginPath();
        dctx.moveTo(a.x, a.y);
        dctx.lineTo(b.x, b.y);
        dctx.stroke();
        dctx.restore();
      }
      drawCanvas.addEventListener('pointerdown', (ev) => {
        if (!loaded) return;
        ev.preventDefault();
        drawCanvas.setPointerCapture(ev.pointerId);
        pushHistory();
        drawing = true;
        const pt = canvasPos(ev);
        lastPt = pt;
        strokeSegment(pt, { x: pt.x + 0.1, y: pt.y + 0.1, r: pt.r });
      });
      drawCanvas.addEventListener('pointermove', (ev) => {
        if (!drawing || !loaded) return;
        ev.preventDefault();
        const pt = canvasPos(ev);
        strokeSegment(lastPt, pt);
        lastPt = pt;
      });
      const endStroke = () => { drawing = false; lastPt = null; };
      drawCanvas.addEventListener('pointerup', endStroke);
      drawCanvas.addEventListener('pointercancel', endStroke);

      const saveBtn = mk('button', 'btn primary wide', '✅ 确认保存遮罩');
      saveBtn.type = 'button';
      saveBtn.style.marginTop = '12px';
      saveBtn.addEventListener('click', () => {
        if (!loaded) return;
        saveBtn.disabled = true;
        maskCanvas.toBlob(async (blob) => {
          try {
            if (!blob) throw new Error('遮罩生成失败');
            const fd = new FormData();
            fd.append('file', blob, 'mask.png');
            const res = await api('/api/studio/uploads', { method: 'POST', body: fd });
            if (res && res.path) {
              vals[inp.key] = res.path;
              closeSheet();
              renderCreateForm();
              toast('遮罩已保存');
            }
          } catch (err) {
            toast('保存遮罩失败: ' + err.message, 'error');
            saveBtn.disabled = false;
          }
        }, 'image/png');
      });
      body.append(tools, brushRow, stageWrap, saveBtn);
    });
  }

  function openWorkflowImportSheet(opts) {
    const cfg = opts || {};
    const targetRecipe = cfg.targetRecipe || currentRecipe();
    let activeTab = cfg.defaultTab === 'json' ? 'json' : 'png';
    let lastInspect = null;

    openSheet('导入 ComfyUI 工作流 / 读 PNG 参数', (body) => {
      const tabRow = mk('div', 'studio-mini-pills');
      const pngTabBtn = mk('button', 'studio-mini-pill' + (activeTab === 'png' ? ' active' : ''), '📷 读 PNG 原图');
      pngTabBtn.type = 'button';
      const jsonTabBtn = mk('button', 'studio-mini-pill' + (activeTab === 'json' ? ' active' : ''), '📦 导入 JSON 流');
      jsonTabBtn.type = 'button';
      tabRow.append(pngTabBtn, jsonTabBtn);
      body.appendChild(tabRow);

      const pngPane = mk('div', 'studio-import-pane');
      const jsonPane = mk('div', 'studio-import-pane');
      const resBox = mk('div', 'studio-import-result');
      resBox.hidden = true;

      const nameInp = document.createElement('input');
      nameInp.className = 'text-input';
      nameInp.placeholder = '自定义配方名称（存为配方时可选填）';

      const famSel = document.createElement('select');
      famSel.className = 'text-input';
      const famAuto = document.createElement('option');
      famAuto.value = '';
      famAuto.textContent = '架构家族：自动识别';
      famSel.appendChild(famAuto);
      Object.keys(st.families || {}).forEach((fk) => {
        const op = document.createElement('option');
        op.value = fk;
        op.textContent = fk;
        famSel.appendChild(op);
      });

      function renderInspectResult(res) {
        lastInspect = res;
        resBox.innerHTML = '';
        resBox.hidden = false;
        const head = mk('div', 'studio-lora-row');
        const fmtLabel = res.format === 'png_prompt' ? 'PNG 内嵌工作流' : res.format === 'api_json' ? 'ComfyUI API JSON' : 'UI 画布 JSON';
        head.appendChild(mk('strong', '', `${fmtLabel} · 节点 ${res.nodeCount || 0} 个`));
        if (res.message) head.appendChild(mk('small', '', res.message));

        if (Array.isArray(res.customNodes) && res.customNodes.length) {
          head.appendChild(mk('small', '', '自定义插件: ' + res.customNodes.map((u) => u.replace(/^https?:\/\/github\.com\//, '')).join('、')));
        }
        if (Array.isArray(res.assets) && res.assets.length) {
          const alist = mk('div', 'studio-import-assets');
          res.assets.forEach((a) => {
            const row = mk('div', 'studio-import-asset-row');
            row.appendChild(mk('span', '', `${a.subdir}/${a.filename}`));
            const b = mk('span', 'studio-tier-badge', a.found ? (tierLabel(a.preferredSource) || '已入库') : '未匹配');
            if (a.found && a.preferredSource) b.dataset.tier = a.preferredSource;
            row.appendChild(b);
            alist.appendChild(row);
          });
          head.appendChild(alist);
        }
        if (Array.isArray(res.missingAssets) && res.missingAssets.length) {
          head.appendChild(mk('div', 'studio-warning-pill', '⚠ 未在本地资产库匹配到: ' + res.missingAssets.join('、')));
        }
        const ep = res.extractedParams || {};
        if (ep.prompt) {
          const pPre = mk('small', '', `提取提示词: ${String(ep.prompt).slice(0, 120)}${String(ep.prompt).length > 120 ? '…' : ''}`);
          pPre.style.display = 'block';
          pPre.style.marginTop = '6px';
          head.appendChild(pPre);
        }
        resBox.appendChild(head);

        const acts = mk('div', 'studio-adv-tools');
        acts.style.marginTop = '10px';
        if (targetRecipe && Object.keys(ep).length) {
          const applyBtn = mk('button', 'btn ghost sm', '填入当前配方参数');
          applyBtn.type = 'button';
          applyBtn.addEventListener('click', () => {
            const form = ensureFormState(targetRecipe);
            ['prompt', 'negative_prompt', 'seed', 'steps', 'cfg', 'sampler_name', 'scheduler', 'denoise', 'diffusion_model', 'loras'].forEach((k) => {
              if (ep[k] !== undefined && ep[k] !== null && ep[k] !== '') form[k] = JSON.parse(JSON.stringify(ep[k]));
            });
            if (ep.width && ep.height) {
              const hasCustom = (targetRecipe.inputs || []).some((i) => i.key === 'ratio' && (i.options || []).some((o) => o.value === 'custom'));
              if (hasCustom) {
                form.ratio = 'custom';
                form.custom_width = ep.width;
                form.custom_height = ep.height;
              }
            }
            closeSheet();
            setActiveTab('create');
            renderCreateForm();
            toast('已填入提取的参数与提示词');
          });
          acts.appendChild(applyBtn);
        }
        if (res.draftRecipe) {
          const saveBtn = mk('button', 'btn primary sm', '💾 存为自定义配方');
          saveBtn.type = 'button';
          saveBtn.addEventListener('click', async () => {
            const clone = JSON.parse(JSON.stringify(res.draftRecipe));
            const nm = nameInp.value.trim();
            if (nm) clone.name = nm;
            if (famSel.value) clone.family = famSel.value;
            try {
              const saved = await api('/api/studio/recipes', { method: 'POST', body: clone });
              if (saved && saved.recipe) {
                toast('已保存自定义工作流配方');
                closeSheet();
                st.engineFilter = 'all';
                await refreshBootstrap();
                st.selectedRecipeId = saved.recipe.id;
                setActiveTab('create');
                renderAll();
              }
            } catch (err) {
              toast('保存失败: ' + err.message, 'error');
            }
          });
          acts.appendChild(saveBtn);
        }
        resBox.appendChild(acts);
      }

      async function runInspect(payload) {
        try {
          const res = await api('/api/studio/workflows/inspect', { method: 'POST', body: payload });
          if (res) renderInspectResult(res);
        } catch (err) {
          toast('解析失败: ' + err.message, 'error');
        }
      }

      // PNG Tab
      const upPngBtn = mk('button', 'btn primary wide sm', '📤 上传 PNG 原图并解析参数');
      upPngBtn.type = 'button';
      upPngBtn.addEventListener('click', () => {
        const fi = document.createElement('input');
        fi.type = 'file';
        fi.accept = 'image/png';
        fi.onchange = async () => {
          const f = fi.files && fi.files[0];
          if (!f) return;
          const fd = new FormData();
          fd.append('file', f);
          try {
            const up = await api('/api/studio/uploads', { method: 'POST', body: fd });
            if (up && up.path) await runInspect({ imagePath: up.path, name: nameInp.value.trim(), family: famSel.value });
          } catch (err) {
            toast('上传 PNG 失败: ' + err.message, 'error');
          }
        };
        fi.click();
      });
      pngPane.appendChild(upPngBtn);
      const galPngs = st.outputs.filter((o) => !o.localPruned && o.localPath && /\.png$/i.test(o.localPath)).slice(0, 12);
      if (galPngs.length) {
        pngPane.appendChild(mk('label', 'field-label', '或点选画廊 PNG 图片直接提取:'));
        const strip = mk('div', 'studio-ref-strip');
        galPngs.forEach((o) => {
          const th = mk('div', 'studio-ref-thumb');
          const im = document.createElement('img');
          im.src = thumbUrl(o.localPath, 180);
          im.alt = '';
          th.appendChild(im);
          th.style.cursor = 'pointer';
          th.addEventListener('click', () => runInspect({ imagePath: o.localPath, name: nameInp.value.trim(), family: famSel.value }));
          strip.appendChild(th);
        });
        pngPane.appendChild(strip);
      }

      // JSON Tab
      const jsonTa = document.createElement('textarea');
      jsonTa.className = 'studio-textarea';
      jsonTa.style.minHeight = '140px';
      jsonTa.placeholder = '粘贴 ComfyUI 「Export (API Format)」JSON，或点击下方选文件…';
      const jsonFileBtn = mk('button', 'btn ghost sm', '选择 .json 文件');
      jsonFileBtn.type = 'button';
      jsonFileBtn.addEventListener('click', () => {
        const fi = document.createElement('input');
        fi.type = 'file';
        fi.accept = '.json,application/json';
        fi.onchange = () => {
          const f = fi.files && fi.files[0];
          if (!f) return;
          const reader = new FileReader();
          reader.onload = () => {
            jsonTa.value = String(reader.result || '');
            if (!nameInp.value.trim()) nameInp.value = f.name.replace(/\.json$/i, '');
          };
          reader.readAsText(f);
        };
        fi.click();
      });
      const parseJsonBtn = mk('button', 'btn primary sm', '解析工作流');
      parseJsonBtn.type = 'button';
      parseJsonBtn.style.flex = '1';
      parseJsonBtn.addEventListener('click', () => {
        if (!jsonTa.value.trim()) {
          toast('请先粘贴或选择工作流 JSON');
          return;
        }
        runInspect({ workflowJson: jsonTa.value, name: nameInp.value.trim(), family: famSel.value });
      });
      const jsonBtns = mk('div', 'studio-adv-tools');
      jsonBtns.append(jsonFileBtn, parseJsonBtn);
      const metaInputs = mk('div', '');
      metaInputs.style.cssText = 'display:grid;grid-template-columns:1fr 1fr;gap:8px;margin-bottom:8px';
      metaInputs.append(nameInp, famSel);
      jsonPane.append(metaInputs, jsonTa, jsonBtns);

      function syncTabs() {
        pngTabBtn.classList.toggle('active', activeTab === 'png');
        jsonTabBtn.classList.toggle('active', activeTab === 'json');
        pngPane.hidden = activeTab !== 'png';
        jsonPane.hidden = activeTab !== 'json';
      }
      pngTabBtn.addEventListener('click', () => { activeTab = 'png'; syncTabs(); });
      jsonTabBtn.addEventListener('click', () => { activeTab = 'json'; syncTabs(); });
      syncTabs();

      body.append(pngPane, jsonPane, resBox);
    });
  }

  function openSweepSheet(recipe, vals) {
    openSheet('XYZ 扫参对比队列 (固定同 Seed)', (body) => {
      const fixedSeed = (vals.seed !== undefined && Number(vals.seed) >= 0)
        ? Number(vals.seed)
        : Math.floor(Math.random() * 2147483640) + 1;
      const info = mk('div', 'studio-warning-pill', `所有对比任务共享固定 Seed: ${fixedSeed}（单张出图，便于直观对比）`);
      info.style.marginBottom = '10px';
      body.appendChild(info);

      const activeLoras = Array.isArray(vals.loras) ? vals.loras : [];
      const numInputs = (recipe.inputs || []).filter((i) => i.type === 'number' && !['custom_width', 'custom_height'].includes(i.key));
      const famAssets = (st.assetsByFamily && st.assetsByFamily[recipe.family]) || {};
      const diffModels = recipe.engine === 'colab_comfy' ? (famAssets.diffusion_models || []) : [];

      const modes = [];
      if (activeLoras.length) modes.push({ id: 'lora_strength', label: 'LoRA 权重' });
      if (numInputs.length) modes.push({ id: 'numeric', label: '数值参数' });
      if (diffModels.length > 1) modes.push({ id: 'diffusion_model', label: '底模版本' });
      if (!modes.length) {
        body.appendChild(mk('div', 'studio-empty', '当前配方暂无可扫描参数（可先选 1 个 LoRA 或有数值参数的配方）'));
        return;
      }

      let curMode = modes[0].id;
      const modeRow = mk('div', 'studio-mini-pills');
      const cfgBox = mk('div', 'studio-lora-row');
      const previewTxt = mk('small', '', '');
      previewTxt.style.display = 'block';
      previewTxt.style.marginTop = '8px';

      let startVal = 0.2;
      let endVal = 1.0;
      let stepVal = 0.2;
      let loraIdx = 0;
      let numKey = numInputs[0] ? numInputs[0].key : 'cfg';
      const selectedModels = new Set(diffModels.slice(0, 3).map((m) => m.canonical_filename));

      function buildRunList() {
        if (curMode === 'diffusion_model') {
          return Array.from(selectedModels).slice(0, 6).map((m) => ({
            label: m,
            patch: { diffusion_model: m }
          }));
        }
        const s = Number(startVal);
        const e = Number(endVal);
        const stp = Math.max(0.01, Math.abs(Number(stepVal) || 0.2));
        if (!Number.isFinite(s) || !Number.isFinite(e) || s > e) return [];
        const list = [];
        for (let x = s; x <= e + 1e-6 && list.length < 8; x += stp) {
          const rounded = Math.round(x * 1000) / 1000;
          if (curMode === 'lora_strength' && activeLoras[loraIdx]) {
            const nextLoras = JSON.parse(JSON.stringify(activeLoras));
            nextLoras[loraIdx].strength = rounded;
            list.push({ label: `${rounded}`, patch: { loras: nextLoras } });
          } else if (curMode === 'numeric') {
            const inp = numInputs.find((i) => i.key === numKey);
            const v = (inp && Number(inp.step || 1) >= 1) ? Math.round(rounded) : rounded;
            list.push({ label: `${numKey}=${v}`, patch: { [numKey]: v } });
          }
        }
        return list;
      }

      function refreshPreview() {
        const runs = buildRunList();
        previewTxt.textContent = runs.length
          ? `共 ${runs.length} 组对比: ${runs.map((r) => r.label).join(' → ')}`
          : '请检查起止值与步长设置';
      }

      function drawConfig() {
        cfgBox.innerHTML = '';
        if (curMode === 'diffusion_model') {
          cfgBox.appendChild(mk('strong', '', '勾选要对比的底模 (最多 6 个)'));
          diffModels.slice(0, 10).forEach((m) => {
            const lbl = mk('label', 'switch-row');
            lbl.appendChild(mk('span', '', m.canonical_filename));
            const cb = document.createElement('input');
            cb.type = 'checkbox';
            cb.checked = selectedModels.has(m.canonical_filename);
            cb.addEventListener('change', () => {
              if (cb.checked) selectedModels.add(m.canonical_filename);
              else selectedModels.delete(m.canonical_filename);
              refreshPreview();
            });
            lbl.appendChild(cb);
            cfgBox.appendChild(lbl);
          });
        } else {
          if (curMode === 'lora_strength') {
            const sel = document.createElement('select');
            sel.className = 'text-input';
            activeLoras.forEach((l, i) => {
              const op = document.createElement('option');
              op.value = String(i);
              op.textContent = l.name;
              if (i === loraIdx) op.selected = true;
              sel.appendChild(op);
            });
            sel.addEventListener('change', () => { loraIdx = parseInt(sel.value, 10) || 0; refreshPreview(); });
            cfgBox.appendChild(sel);
            startVal = 0.2; endVal = 1.0; stepVal = 0.2;
          } else {
            const sel = document.createElement('select');
            sel.className = 'text-input';
            numInputs.forEach((ni) => {
              const op = document.createElement('option');
              op.value = ni.key;
              op.textContent = ni.label;
              if (ni.key === numKey) op.selected = true;
              sel.appendChild(op);
            });
            const applyDefaults = () => {
              const ni = numInputs.find((x) => x.key === numKey);
              if (ni) {
                startVal = Number(ni.min ?? 1);
                endVal = Number(ni.max ?? 10);
                stepVal = Math.max(Number(ni.step ?? 1), (endVal - startVal) / 4);
              }
            };
            applyDefaults();
            sel.addEventListener('change', () => {
              numKey = sel.value;
              applyDefaults();
              drawConfig();
            });
            cfgBox.appendChild(sel);
          }

          const g = mk('div', '');
          g.style.cssText = 'display:grid;grid-template-columns:1fr 1fr 1fr;gap:6px;margin-top:8px';
          const mkNum = (ph, v, onCh) => {
            const el = document.createElement('input');
            el.className = 'text-input';
            el.type = 'number';
            el.step = 'any';
            el.placeholder = ph;
            el.value = String(Math.round(v * 100) / 100);
            el.addEventListener('input', () => { onCh(el.value); refreshPreview(); });
            return el;
          };
          g.append(
            mkNum('起始', startVal, (v) => { startVal = v; }),
            mkNum('结束', endVal, (v) => { endVal = v; }),
            mkNum('步长', stepVal, (v) => { stepVal = v; })
          );
          cfgBox.appendChild(g);
        }
        refreshPreview();
      }

      modes.forEach((m) => {
        const b = mk('button', 'studio-mini-pill' + (curMode === m.id ? ' active' : ''), m.label);
        b.type = 'button';
        b.addEventListener('click', () => {
          curMode = m.id;
          modeRow.querySelectorAll('.studio-mini-pill').forEach((x) => x.classList.remove('active'));
          b.classList.add('active');
          drawConfig();
        });
        modeRow.appendChild(b);
      });
      drawConfig();

      const submitBtn = mk('button', 'btn primary wide', '🚀 开始提交对比队列');
      submitBtn.type = 'button';
      submitBtn.style.marginTop = '12px';
      submitBtn.addEventListener('click', async () => {
        const runs = buildRunList();
        if (!runs.length) { toast('没有有效的扫参组合'); return; }
        let confirmPaid = false;
        const targetGpu = String(st.selectedGpuType || st.settings.defaultGpu || 'L4').toUpperCase();
        if (recipe.engine === 'colab_comfy' && (targetGpu === 'A100' || targetGpu === 'H100')) {
          const ok = host().confirm
            ? await host().confirm('高算力 GPU 确认', `将为 ${targetGpu} 排队提交 ${runs.length} 组扫参任务，确认继续？`, '确认提交')
            : window.confirm(`将为 ${targetGpu} 排队提交 ${runs.length} 组扫参任务？`);
          if (!ok) return;
          confirmPaid = true;
        }
        submitBtn.disabled = true;
        let okCount = 0;
        for (const run of runs) {
          const params = Object.assign(JSON.parse(JSON.stringify(vals)), run.patch, { seed: fixedSeed });
          if (recipe.engine === 'bailian_bl') params.n = 1;
          else params.batch = 1;
          const body = { recipeId: recipe.id, params };
          if (recipe.engine === 'bailian_bl') {
            const ch = currentChannel();
            if (ch) body.channelId = ch.id;
          } else {
            body.gpuType = targetGpu;
            if (confirmPaid) body.confirmPaidGpu = true;
          }
          try {
            const res = await api('/api/studio/jobs', { method: 'POST', body });
            if (res && res.job) {
              upsertJob(res.job);
              okCount++;
            }
          } catch (err) {
            toast(`扫参提交中断 (${run.label}): ${err.message}`, 'error');
            break;
          }
        }
        submitBtn.disabled = false;
        if (okCount > 0) {
          closeSheet();
          renderGallery();
          toast(`已加入 ${okCount} 组扫参对比任务 (Seed ${fixedSeed})`);
          if (window.innerWidth < 960) setActiveTab('gallery');
        }
      });

      body.append(modeRow, cfgBox, previewTxt, submitBtn);
    });
  }

  function openLightboxPostSheet(o) {
    if (!o || o.localPruned || !o.localPath) {
      toast('本地原图已清理，无法执行后处理');
      return;
    }
    const job = st.jobs.find((j) => j.id === o.jobId);
    let meta = {};
    try { meta = typeof o.meta === 'string' ? JSON.parse(o.meta) : (o.meta || {}); } catch (e) {}
    const origPrompt = meta.prompt || '';
    const origRecipeId = (job && job.recipeId) || meta.recipeId || '';

    function jumpTo(targetId, patchFn) {
      const target = st.recipes.find((r) => r.id === targetId);
      if (!target) {
        toast('未找到配方: ' + targetId);
        return;
      }
      closeLightbox();
      closeSheet();
      st.engineFilter = 'all';
      st.selectedRecipeId = target.id;
      const form = ensureFormState(target);
      if (patchFn) patchFn(form, target);
      setActiveTab('create');
      renderAll();
    }

    const isVideo = o.kind === 'video';
    const isAudio = o.kind === 'audio';
    const actions = isAudio
      ? [
          {
            title: '🎤 设为 H3 声音克隆参考',
            desc: '让 MiniMax H3 Ref2VA 克隆这段参考人声音色来说新台词',
            run: () => jumpTo('colab_minimax_h3_r2v', (f) => { f.reference_audio = o.localPath; f.audio_mode = 'clone'; })
          },
          {
            title: '🔊 设为 H3 无损视频配音参考声',
            desc: '用这段音色为无声/现有视频进行无损画面重新配音',
            run: () => jumpTo('colab_minimax_h3_dub', (f) => { f.reference_audio = o.localPath; })
          },
          {
            title: '🎵 锁定原声对口型 (H3 Forced)',
            desc: '严格锁定此段音频并驱动画面对口型与节奏',
            run: () => jumpTo('colab_minimax_h3_video', (f) => { f.reference_audio = o.localPath; f.audio_mode = 'forced'; })
          }
        ]
      : isVideo
      ? [
          {
            title: '⏩ MiniMax H3 续写延长',
            desc: '锚定尾帧与音轨无缝续写新镜头 (Tela --extend)',
            run: () => jumpTo('colab_minimax_h3_video', (f) => { f.extend_video = o.localPath; f.extend_overlap_frames = '22'; })
          },
          {
            title: '🎭 Viggle Remake 换人 / 道具编辑',
            desc: '保持原运镜、节奏与原声，替换主角或增删物体',
            run: () => jumpTo('colab_viggle_remake', (f) => { f.source_video = o.localPath; })
          },
          {
            title: '🔊 MiniMax H3 无损配音 / 拟音',
            desc: '无损保留原视频画面 (-c:v copy)，重生成对白或环境声效',
            run: () => jumpTo('colab_minimax_h3_dub', (f) => { f.source_video = o.localPath; })
          },
          {
            title: '✂️ 本地裁切 / 分镜拆段',
            desc: '本机 FFmpeg 零算力精确剪辑或自动按镜头切分',
            run: () => jumpTo('local_video_tool', (f) => { f.source_video = o.localPath; f.op = 'trim'; })
          },
          {
            title: '🔍 RelayVSR 2× 高清放大',
            desc: '一步扩散 + Flash VAE 极速 2× 视频超分',
            run: () => jumpTo('colab_relayvsr_upscale', (f) => { f.source_video = o.localPath; f.upscale_factor = 'x2'; })
          },
          {
            title: '✨ RelayVSR 4× 超清放大',
            desc: '关键帧扩散重绘级 4× 视频超清放大',
            run: () => jumpTo('colab_relayvsr_upscale', (f) => { f.source_video = o.localPath; f.upscale_factor = 'x4'; })
          },
          {
            title: '💃 SCAIL-2 动作驱动视频',
            desc: '用这段视频作驱动动作，让参考角色来演绎',
            run: () => jumpTo('colab_scail2_video', (f) => { f.driving_video = o.localPath; f.scail_mode = 'animate'; })
          },
          {
            title: '🖼️ SCAIL-2 视频换人 (重打光)',
            desc: '保留原视频动作与背景，主角替换为参考图并重打光',
            run: () => jumpTo('colab_scail2_video', (f) => { f.driving_video = o.localPath; f.scail_mode = 'replace'; })
          }
        ]
      : [
          {
            title: '🔍 SeedVR2 极清放大',
            desc: '1.5x–2x 扩散重绘级高清放大',
            run: () => jumpTo('colab_seedvr2_upscale', (f) => { f.source_image = o.localPath; f.upscale_engine = 'seedvr2'; f.scale = 1.5; })
          },
          {
            title: '⚡ ESRGAN 4x 超分',
            desc: '经典像素级极速无改动放大',
            run: () => jumpTo('colab_seedvr2_upscale', (f) => { f.source_image = o.localPath; f.upscale_engine = 'esrgan'; })
          },
          {
            title: '✨ MiniMax H3 图像超清修复 (4K/8K)',
            desc: '32B 语义理解 + 分块羽化重绘（与 SeedVR2 互补，支持提示词修细节）',
            run: () => jumpTo('colab_minimax_h3_upscale', (f) => { f.source_image = o.localPath; })
          },
          {
            title: '🎨 手绘遮罩重绘',
            desc: '涂抹局部区域替换或重绘 (F2K 9B)',
            run: () => jumpTo('colab_inpaint_outpaint', (f) => { f.source_image = o.localPath; f.edit_mode = 'hand_mask'; f.mask_image = ''; })
          },
          {
            title: '🤖 AI 一句话选区重绘',
            desc: 'WeVisOne 自动识别衣服/头发/背景重绘',
            run: () => jumpTo('colab_inpaint_outpaint', (f) => { f.source_image = o.localPath; f.edit_mode = 'auto_mask'; f.mask_prompt = f.mask_prompt || '衣服'; })
          },
          {
            title: '↔️ 四向扩图 Outpaint',
            desc: '向四周无缝延伸构图画面',
            run: () => jumpTo('colab_inpaint_outpaint', (f) => { f.source_image = o.localPath; f.edit_mode = 'outpaint'; f.pad_left = 256; f.pad_right = 256; f.pad_top = 0; f.pad_bottom = 0; })
          },
          {
            title: '✂️ WeVisOne 智能抠图',
            desc: '一句话抠出透明背景或剔除主体 PNG',
            run: () => jumpTo('colab_segment_cutout', (f) => { f.source_image = o.localPath; f.mask_prompt = '人物'; f.cutout_mode = 'keep'; })
          },
          {
            title: '🧬 Krea2 身份编辑 V2',
            desc: '强一致性换装/换背景/双人参考',
            run: () => jumpTo('colab_krea2_edit', (f) => { f.images = [o.localPath]; if (origPrompt) f.prompt = origPrompt; })
          },
          {
            title: '🔁 图生图精修 (Img2Img)',
            desc: '带图重绘调整细节（denoise 0.55）',
            run: () => {
              const origR = st.recipes.find((r) => r.id === origRecipeId);
              const supportsImg2Img = origR && (origR.inputs || []).some((i) => i.key === 'images') && (origR.inputs || []).some((i) => i.key === 'denoise');
              const tid = supportsImg2Img ? origR.id : 'colab_krea2_t2i';
              jumpTo(tid, (f) => {
                f.images = [o.localPath];
                f.denoise = 0.55;
                if (origPrompt) f.prompt = origPrompt;
              });
            }
          },
          {
            title: '💃 SCAIL-2 人物驱动跳舞',
            desc: '作为参考人物搭配驱动视频生成长舞蹈/换人',
            run: () => jumpTo('colab_scail2_video', (f) => { f.source_image = o.localPath; })
          },
          {
            title: '🎬 MiniMax H3 图生音视频',
            desc: '以此图为首帧生成 24fps 立体声音视频',
            run: () => jumpTo('colab_minimax_h3_video', (f) => { f.source_image = o.localPath; if (origPrompt) f.prompt = origPrompt; })
          },
          {
            title: '🎥 MiniMax H3 多图参考视频',
            desc: '作为 <Picture 1> 主体参考生成一致音视频',
            run: () => jumpTo('colab_minimax_h3_r2v', (f) => { f.images = [o.localPath]; if (origPrompt) f.prompt = origPrompt; })
          },
          {
            title: '☁️ 百炼云端图生视频',
            desc: '以此图为首帧调用百炼云端视频模型（免等开机）',
            run: () => jumpTo('bl_video_gen', (f) => { f.source_image = o.localPath; if (origPrompt) f.prompt = origPrompt; })
          }
        ];

    openSheet('✨ 一键后处理与衍生创作', (body) => {
      const grid = mk('div', 'studio-post-grid');
      actions.forEach((a) => {
        const card = mk('button', 'studio-post-card');
        card.type = 'button';
        card.appendChild(mk('strong', '', a.title));
        card.appendChild(mk('small', '', a.desc));
        card.addEventListener('click', a.run);
        grid.appendChild(card);
      });
      body.appendChild(grid);
    });
  }

  function openChannelsSheet() {
    let liveWrap = null;

    function renderChannelsList(refreshing) {
      if (!liveWrap) return;
      liveWrap.innerHTML = '';
      if (refreshing) {
        const hint = mk('div', '', '正在同步百炼通道与额度…');
        hint.style.fontSize = '11.5px';
        hint.style.color = 'var(--text-3)';
        liveWrap.appendChild(hint);
      }
      const list = (st.channels && st.channels.channels) || [];
      if (!list.length) {
        liveWrap.appendChild(mk('div', 'studio-empty', (st.channels && st.channels.error) || '未读取到百炼配置'));
        return;
      }
      const cur = currentChannel();
      list.forEach((ch) => {
        const item = mk('div', 'studio-lora-row' + (cur && cur.id === ch.id ? ' active' : ''));
        const top = mk('div', 'studio-lora-top');
        const main = mk('div', 'studio-sheet-item-main');
        main.appendChild(mk('strong', '', `${ch.label} (${ch.id})`));
        main.appendChild(mk('small', '', `${ch.billingLabel} · ${ch.online ? '在线' : '离线'} · ${ch.healthDetail || ''}`));
        top.appendChild(main);

        const selBtn = mk('button', cur && cur.id === ch.id ? 'btn primary sm' : 'btn ghost sm', cur && cur.id === ch.id ? '当前' : '切换');
        selBtn.type = 'button';
        selBtn.addEventListener('click', () => {
          st.selectedChannelId = ch.id;
          closeSheet();
          renderAll();
        });
        top.appendChild(selBtn);
        item.appendChild(top);

        if (ch.capabilitiesRestricted) {
          item.appendChild(mk('div', '', `授权范围：${(ch.capabilities || []).join(', ')}`)).style.fontSize = '11px';
        }
        if (ch.quota && ch.quota.buckets && ch.quota.buckets.length) {
          ch.quota.buckets.forEach((b) => {
            if (b.remainingFraction === undefined || b.remainingFraction === null) return;
            const pct = Math.round(b.remainingFraction * 100);
            const row = mk('div', '', `${b.label}：剩余 ${pct}% (${b.detail || ''})`);
            row.style.fontSize = '11.5px';
            const bar = mk('div', 'studio-quota-bar');
            const fill = mk('div', '');
            fill.style.width = pct + '%';
            bar.appendChild(fill);
            item.append(row, bar);
          });
        }
        liveWrap.appendChild(item);
      });
    }

    const tok = openSheet('百炼通道与额度', (body) => {
      liveWrap = mk('div', 'studio-sheet-list');
      liveWrap.id = 'studioChannelsLiveWrap';
      renderChannelsList(true);
      body.appendChild(liveWrap);

      const list = (st.channels && st.channels.channels) || [];

      // Copilot preferences (Reverse / Enhance Provider + Custom Models)
      const copBox = mk('div', 'studio-lora-row');
      copBox.style.marginTop = '12px';
      copBox.appendChild(mk('strong', '', '提示词助手设置（反推 / 润色）'));

      const copProvLbl = mk('label', 'field-label', '默认助手通道 (Provider)');
      const copProvSel = document.createElement('select');
      copProvSel.className = 'text-input';
      const autoOpt = document.createElement('option');
      autoOpt.value = '';
      autoOpt.textContent = '自动（跟随在线优先通道）';
      if (!(st.settings && st.settings.copilotProvider)) autoOpt.selected = true;
      copProvSel.appendChild(autoOpt);
      list.forEach((ch) => {
        const op = document.createElement('option');
        op.value = ch.id;
        op.textContent = `${ch.label} (${ch.id})`;
        if (st.settings && st.settings.copilotProvider === ch.id) op.selected = true;
        copProvSel.appendChild(op);
      });

      const visLbl = mk('label', 'field-label', '反推视觉模型（留空使用通道默认）');
      const visPills = mk('div', 'studio-mini-pills');
      const visInp = document.createElement('input');
      visInp.className = 'text-input';
      visInp.placeholder = '例如 qwen3.8-max / qwen4-max / qwen3-vl-plus';
      visInp.value = (st.settings && st.settings.copilotVisionModel) || '';

      const txtLbl = mk('label', 'field-label', '润色文本模型（留空使用通道默认）');
      const txtPills = mk('div', 'studio-mini-pills');
      const txtInp = document.createElement('input');
      txtInp.className = 'text-input';
      txtInp.placeholder = '例如 qwen3.8-max / qwen3.8-flash / deepseek-v4.1-flash';
      txtInp.value = (st.settings && st.settings.copilotTextModel) || '';

      function renderCopilotModelPills() {
        const chosen = copilotChannel(copProvSel.value);
        visPills.innerHTML = '';
        ((chosen && chosen.visionModels) || []).forEach((mid) => {
          const b = mk('button', 'studio-mini-pill' + (visInp.value.trim() === mid ? ' active' : ''), mid);
          b.type = 'button';
          b.addEventListener('click', () => { visInp.value = mid; renderCopilotModelPills(); });
          visPills.appendChild(b);
        });
        txtPills.innerHTML = '';
        ((chosen && chosen.textModels) || []).forEach((mid) => {
          const b = mk('button', 'studio-mini-pill' + (txtInp.value.trim() === mid ? ' active' : ''), mid);
          b.type = 'button';
          b.addEventListener('click', () => { txtInp.value = mid; renderCopilotModelPills(); });
          txtPills.appendChild(b);
        });
      }
      copProvSel.addEventListener('change', renderCopilotModelPills);
      visInp.addEventListener('input', renderCopilotModelPills);
      txtInp.addEventListener('input', renderCopilotModelPills);
      renderCopilotModelPills();

      const saveCopBtn = mk('button', 'btn primary sm', '保存助手设置');
      saveCopBtn.type = 'button';
      saveCopBtn.style.marginTop = '10px';
      saveCopBtn.addEventListener('click', async () => {
        try {
          await saveStudioSettings({
            copilotProvider: copProvSel.value,
            copilotVisionModel: visInp.value.trim(),
            copilotTextModel: txtInp.value.trim()
          });
          toast('助手设置已保存');
          closeSheet();
        } catch (err) { toast((err && err.message) || '保存失败', 'error'); }
      });

      copBox.append(copProvLbl, copProvSel, visLbl, visPills, visInp, txtLbl, txtPills, txtInp, saveCopBtn);
      body.appendChild(copBox);

      const aiEntryBtn = mk('button', 'btn ghost wide sm', '🤖 配置 AI 调用与拦截规则 (Skill / MCP)');
      aiEntryBtn.type = 'button';
      aiEntryBtn.style.marginTop = '10px';
      aiEntryBtn.addEventListener('click', () => openAIGuardrailsSheet());
      const advCfgBtn = mk('button', 'btn ghost wide sm', '⚙️ 模板 / 模型 / 配方配置 (热生效)');
      advCfgBtn.type = 'button';
      advCfgBtn.style.marginTop = '8px';
      advCfgBtn.addEventListener('click', () => openStudioConfigSheet('runtime', () => openChannelsSheet()));
      body.append(aiEntryBtn, advCfgBtn);
    });

    api('/api/studio/channels').then((chResp) => {
      if (chResp) st.channels = chResp;
      renderCapsule();
      renderCreateForm();
      if (!st.open || !st.sheetOpen || st.sheetToken !== tok) return;
      renderChannelsList(false);
    }).catch(() => {
      if (st.open && st.sheetOpen && st.sheetToken === tok) {
        renderChannelsList(false);
      }
    });
  }

  function renderAIGuardrailsCard(container, onSaved) {
    if (!container) return;
    container.innerHTML = '';
    const card = mk('div', 'studio-lora-row');
    card.style.marginTop = '12px';
    card.appendChild(mk('strong', '', '🤖 AI 调用与费用拦截规则 (Skill / MCP)'));
    card.appendChild(mk('small', '', 'grock-studio Skill + MCP 已内置对接，AI 出图将遵守此处规则并实时同步到画廊'));

    const cur = st.settings || {};
    const enRow = mk('label', 'switch-row');
    enRow.style.marginTop = '8px';
    enRow.appendChild(mk('span', '', '允许 AI 调用 Studio 生图/修图'));
    const enCb = document.createElement('input');
    enCb.type = 'checkbox';
    enCb.checked = cur.aiApiEnabled !== false;
    enRow.appendChild(enCb);
    card.appendChild(enRow);

    function makePolicySelect(labelText, key, curVal, opts) {
      const lbl = mk('label', 'field-label', labelText);
      const sel = document.createElement('select');
      sel.className = 'text-input';
      opts.forEach(([val, text]) => {
        const op = document.createElement('option');
        op.value = val;
        op.textContent = text;
        if (curVal === val) op.selected = true;
        sel.appendChild(op);
      });
      card.append(lbl, sel);
      return sel;
    }

    const paidSel = makePolicySelect('高算力显卡策略 (A100 / H100)', 'aiAllowPaidGpu', cur.aiAllowPaidGpu || 'ask', [
      ['ask', '先询问我确认（推荐）'],
      ['allow', '直接允许 AI 使用'],
      ['deny', '禁止 AI 使用 A100/H100']
    ]);
    const paygSel = makePolicySelect('百炼按量计费直连策略 (API PAYG)', 'aiAllowPaygBailian', cur.aiAllowPaygBailian || 'ask', [
      ['ask', '先询问我确认（推荐）'],
      ['allow', '直接允许按量生图'],
      ['deny', '禁止 AI 使用按量通道']
    ]);
    const coldSel = makePolicySelect('无热卡时冷启动 Colab GPU', 'aiAllowColdStartGpu', cur.aiAllowColdStartGpu || 'allow', [
      ['allow', '允许 AI 按需冷启动开机（推荐）'],
      ['ask', '无热卡时先询问我确认'],
      ['deny', '仅允许 AI 复用已有热卡']
    ]);
    const batchSel = makePolicySelect('AI 单次最多出图张数', 'aiMaxBatchPerJob', String(cur.aiMaxBatchPerJob || 2), [
      ['1', '1 张'],
      ['2', '2 张（推荐）'],
      ['3', '3 张'],
      ['4', '4 张']
    ]);

    const wlLbl = mk('label', 'field-label', '允许 AI 使用的显卡白名单');
    const wlRow = mk('div', 'studio-mini-pills');
    const selectedGpus = new Set(
      Array.isArray(cur.aiAllowedGpus) && cur.aiAllowedGpus.length
        ? cur.aiAllowedGpus.map((x) => String(x).toUpperCase())
        : colabGpus().map((g) => g.id)
    );
    colabGpus().forEach((g) => {
      const btn = mk('button', 'studio-mini-pill' + (selectedGpus.has(g.id) ? ' active' : ''), g.id);
      btn.type = 'button';
      btn.addEventListener('click', () => {
        if (selectedGpus.has(g.id)) {
          if (selectedGpus.size <= 1) {
            toast('白名单至少保留 1 种显卡');
            return;
          }
          selectedGpus.delete(g.id);
          btn.classList.remove('active');
        } else {
          selectedGpus.add(g.id);
          btn.classList.add('active');
        }
      });
      wlRow.appendChild(btn);
    });
    card.append(wlLbl, wlRow);

    const saveAiBtn = mk('button', 'btn primary sm wide', '保存 AI 拦截规则');
    saveAiBtn.type = 'button';
    saveAiBtn.style.marginTop = '10px';
    saveAiBtn.addEventListener('click', async () => {
      saveAiBtn.disabled = true;
      try {
        await saveStudioSettings({
          aiApiEnabled: enCb.checked,
          aiAllowPaidGpu: paidSel.value,
          aiAllowPaygBailian: paygSel.value,
          aiAllowColdStartGpu: coldSel.value,
          aiMaxBatchPerJob: Number(batchSel.value) || 2,
          aiAllowedGpus: Array.from(selectedGpus)
        });
        toast('AI 拦截规则已保存');
        if (onSaved) onSaved();
      } catch (err) {
        toast((err && err.message) || '保存 AI 规则失败', 'error');
      } finally {
        saveAiBtn.disabled = false;
      }
    });
    card.appendChild(saveAiBtn);
    container.appendChild(card);
  }

  function openAIGuardrailsSheet() {
    let wrap = null;
    const tok = openSheet('AI 调用与费用拦截规则', (body) => {
      wrap = mk('div', '');
      renderAIGuardrailsCard(wrap, () => closeSheet());
      body.appendChild(wrap);
    });
    api('/api/studio/settings').then((res) => {
      if (res && res.settings) st.settings = res.settings;
      if (!st.open || !st.sheetOpen || st.sheetToken !== tok) return;
      renderAIGuardrailsCard(wrap, () => closeSheet());
    }).catch(() => {});
  }

  function openGPUSettingsSheet() {
    let liveWrap = null;
    let cacheBox = null;
    let aiBox = null;

    function renderGPULiveStatus(refreshing) {
      if (!liveWrap) return;
      liveWrap.innerHTML = '';
      const leases = activeGpuLeases();
      const usage = st.gpu && st.gpu.usage;

      if (refreshing || (usage && usage.balance !== undefined)) {
        const headCard = mk('div', 'studio-lora-row');
        if (refreshing) {
          const syncHint = mk('small', '', '正在同步 Colab 实时状态…');
          syncHint.style.color = '#BAE6FD';
          headCard.appendChild(syncHint);
        }
        if (usage && usage.balance !== undefined) {
          headCard.appendChild(mk('small', '', `Colab 余额：${usage.balance} CU · 消耗速率 ${usage.ratePerHour || 0}/hr`));
        }
        liveWrap.appendChild(headCard);
      }

      if (leases.length) {
        leases.forEach((lease) => {
          const gpuCard = mk('div', 'studio-lora-row');
          gpuCard.style.marginTop = '8px';
          gpuCard.appendChild(mk('strong', '', `Studio 托管卡：${lease.sessionName} (${lease.gpuType || 'GPU'})`));
          gpuCard.appendChild(mk('small', '', `状态：${lease.status} · 已热载家族：${lease.loadedFamily || '空'} · 剩余 ${formatCountdown(lease.expiresAt) || '-'}`));
          const btns = mk('div', '', '');
          btns.style.display = 'flex';
          btns.style.gap = '8px';
          btns.style.flexWrap = 'wrap';

          const extBtn = mk('button', 'btn ghost sm', '+10m 续期');
          extBtn.type = 'button';
          extBtn.addEventListener('click', async () => {
            try {
              st.gpu = await api('/api/studio/gpu/extend', { method: 'POST', body: { sessionName: lease.sessionName } });
              renderCapsule();
              renderGPULiveStatus(false);
              toast(`已为 ${lease.gpuType || 'GPU'} 续期 10 分钟`);
            } catch (err) { toast(err.message, 'error'); }
          });

          const freeBtn = mk('button', 'btn ghost sm', '清显存 /free');
          freeBtn.type = 'button';
          freeBtn.addEventListener('click', async () => {
            try {
              await api('/api/studio/gpu/free', { method: 'POST', body: { sessionName: lease.sessionName } });
              toast(`已清理 ${lease.gpuType || 'GPU'} 显存`);
              const fresh = await api('/api/studio/gpu?refresh=1');
              if (fresh) st.gpu = fresh;
              renderCapsule();
              renderGPULiveStatus(false);
            } catch (err) { toast(err.message, 'error'); }
          });

          const stopBtn = mk('button', 'btn danger sm', `释放 ${lease.gpuType || '此卡'}`);
          stopBtn.type = 'button';
          stopBtn.addEventListener('click', async () => {
            try {
              await api('/api/studio/gpu/stop', { method: 'POST', body: { sessionName: lease.sessionName } });
              toast(`已释放 ${lease.sessionName}`);
              const fresh = await api('/api/studio/gpu?refresh=1');
              if (fresh) st.gpu = fresh;
              renderAll();
              renderGPULiveStatus(false);
            } catch (err) { toast(err.message, 'error'); }
          });
          btns.append(extBtn, freeBtn, stopBtn);
          gpuCard.appendChild(btns);
          liveWrap.appendChild(gpuCard);
        });

        if (leases.length >= 2) {
          const allRow = mk('div', '', '');
          allRow.style.marginTop = '8px';
          const stopAllBtn = mk('button', 'btn danger sm wide', `一键释放全部显卡 (${leases.length} 张)`);
          stopAllBtn.type = 'button';
          stopAllBtn.addEventListener('click', async () => {
            stopAllBtn.disabled = true;
            try {
              for (const l of leases) {
                await api('/api/studio/gpu/stop', { method: 'POST', body: { sessionName: l.sessionName } });
              }
              toast('已释放全部 Studio GPU');
              closeSheet();
              await refreshBootstrap();
            } catch (err) {
              stopAllBtn.disabled = false;
              toast(err.message, 'error');
            }
          });
          allRow.appendChild(stopAllBtn);
          liveWrap.appendChild(allRow);
        }
      } else {
        const gpuCard = mk('div', 'studio-lora-row');
        gpuCard.style.marginTop = '8px';
        gpuCard.appendChild(mk('strong', '', '当前无活跃 Studio 显卡'));
        gpuCard.appendChild(mk('small', '', '发起 Colab 创作时将按需自动拉起并在完成后留卡 10 分钟；不同规格支持并行'));
        liveWrap.appendChild(gpuCard);
      }

      const exts = (st.gpu && st.gpu.externalSessions) || [];
      if (exts.length) {
        const extBox = mk('div', 'studio-lora-row');
        extBox.style.marginTop = '8px';
        extBox.appendChild(mk('strong', '', `外部 Colab 会话（只读展示，绝不误停 · ${exts.length}）`));
        exts.forEach((s) => {
          extBox.appendChild(mk('small', '', `• ${s.name} (${s.hardware} / ${s.shape})`));
        });
        liveWrap.appendChild(extBox);
      }
    }

    function renderCacheLiveBox() {
      if (!cacheBox) return;
      cacheBox.innerHTML = '';
      cacheBox.appendChild(mk('strong', '', `30GB 本机盘保护：已占 ${(st.cacheStats && st.cacheStats.totalHuman) || '0 B'}`));
      cacheBox.appendChild(mk('small', '', `可清理已归档原图：${(st.cacheStats && st.cacheStats.prunableCount) || 0} 张（保留元数据）`));
      const pruneBtn = mk('button', 'btn ghost sm', '清理已归档本地原图');
      pruneBtn.type = 'button';
      pruneBtn.disabled = !(st.cacheStats && st.cacheStats.prunableCount > 0);
      pruneBtn.addEventListener('click', async () => {
        try {
          const res = await api('/api/studio/cache/prune', { method: 'POST', body: {} });
          st.cacheStats = res.cacheStats || st.cacheStats;
          toast(`已释放 ${res.reclaimedHuman || '0 B'}`);
          closeSheet();
          renderGallery();
        } catch (err) { toast(err.message, 'error'); }
      });
      cacheBox.appendChild(pruneBtn);
    }

    const tok = openSheet('Colab 算力卡与 Studio 设置', (body) => {
      liveWrap = mk('div', '');
      liveWrap.id = 'studioGpuLiveWrap';
      renderGPULiveStatus(true);
      body.appendChild(liveWrap);

      // Settings controls
      const gpuLbl = mk('label', 'field-label', '默认 Colab 显卡型号');
      const gpuSel = document.createElement('select');
      gpuSel.className = 'text-input';
      colabGpus().forEach((g) => {
        const op = document.createElement('option');
        op.value = g.id;
        op.textContent = g.id + (g.paid ? ' (高消耗需确认)' : g.id === 'L4' ? ' (推荐)' : '');
        if ((st.selectedGpuType || st.settings.defaultGpu || 'L4').toUpperCase() === g.id) op.selected = true;
        gpuSel.appendChild(op);
      });

      const ttlLbl = mk('label', 'field-label', '完成后自动留卡时长');
      const ttlSel = document.createElement('select');
      ttlSel.className = 'text-input';
      [[600, '10 分钟 (默认)'], [1200, '20 分钟'], [1800, '30 分钟']].forEach(([sec, lbl]) => {
        const op = document.createElement('option');
        op.value = String(sec);
        op.textContent = lbl;
        if (Number(st.settings.leaseTtlSec) === sec) op.selected = true;
        ttlSel.appendChild(op);
      });

      const archRow = mk('label', 'switch-row');
      archRow.appendChild(mk('span', '', '出图后自动异步归档到夸克网盘'));
      const archCb = document.createElement('input');
      archCb.type = 'checkbox';
      archCb.checked = !!st.settings.autoArchiveQuark;
      archRow.appendChild(archCb);

      const fidLbl = mk('label', 'field-label', '夸克归档目录 FID（留空使用网盘默认目录）');
      const fidInp = document.createElement('input');
      fidInp.className = 'text-input';
      fidInp.placeholder = '留空即省略 --parent-fid';
      fidInp.value = st.settings.quarkParentFid || '';

      const saveSettingsBtn = mk('button', 'btn primary wide', '保存算力与归档设置');
      saveSettingsBtn.type = 'button';
      saveSettingsBtn.style.marginTop = '10px';
      saveSettingsBtn.addEventListener('click', async () => {
        try {
          st.selectedGpuType = gpuSel.value;
          await saveStudioSettings({
            defaultGpu: gpuSel.value,
            leaseTtlSec: Number(ttlSel.value),
            autoArchiveQuark: archCb.checked,
            quarkParentFid: fidInp.value.trim(),
            localCacheMaxMb: st.settings.localCacheMaxMb || 2048,
            defaultBailianChannel: st.selectedChannelId || st.settings.defaultBailianChannel || ''
          });
          renderCapsule();
          renderCreateForm();
          toast('设置已保存');
          closeSheet();
        } catch (err) { toast(err.message, 'error'); }
      });

      cacheBox = mk('div', 'studio-lora-row');
      cacheBox.id = 'studioCacheLiveWrap';
      cacheBox.style.marginTop = '10px';
      renderCacheLiveBox();

      aiBox = mk('div', '');
      aiBox.id = 'studioAiGuardrailsWrap';
      renderAIGuardrailsCard(aiBox);

      const cfgBtn = mk('button', 'btn ghost wide sm', '⚙️ 高级配置管理 (模板 / 模型 / 配方热生效)');
      cfgBtn.type = 'button';
      cfgBtn.style.marginTop = '10px';
      cfgBtn.addEventListener('click', () => openStudioConfigSheet('runtime', () => openGPUSettingsSheet()));

      body.append(gpuLbl, gpuSel, ttlLbl, ttlSel, archRow, fidLbl, fidInp, saveSettingsBtn, cfgBtn, aiBox, cacheBox);
    });

    Promise.all([
      api('/api/studio/gpu?refresh=1'),
      api('/api/studio/settings')
    ]).then(([gpuRes, setRes]) => {
      if (gpuRes) st.gpu = gpuRes;
      if (setRes && setRes.settings) st.settings = setRes.settings;
      if (setRes && setRes.cacheStats) st.cacheStats = setRes.cacheStats;
      renderCapsule();
      renderRecipeStrip();
      renderGuardAndCTA(currentRecipe());
      if (!st.open || !st.sheetOpen || st.sheetToken !== tok) return;
      renderGPULiveStatus(false);
      renderCacheLiveBox();
      renderAIGuardrailsCard(aiBox);
    }).catch(() => {
      if (st.open && st.sheetOpen && st.sheetToken === tok) {
        renderGPULiveStatus(false);
      }
    });
  }

  async function submitCurrentJob(overrideConfirmPaid) {
    const recipe = currentRecipe();
    if (!recipe) return;
    const vals = ensureFormState(recipe);
    const body = {
      recipeId: recipe.id,
      params: vals
    };
    if (recipe.engine === 'bailian_bl') {
      const ch = currentChannel();
      if (ch) body.channelId = ch.id;
    } else if (recipe.engine === 'colab_comfy') {
      body.gpuType = st.selectedGpuType || st.settings.defaultGpu || 'L4';
      if (overrideConfirmPaid) body.confirmPaidGpu = true;
    }

    const genBtn = $('studioGenerateBtn');
    if (genBtn) genBtn.disabled = true;
    try {
      const res = await api('/api/studio/jobs', { method: 'POST', body });
      if (res && res.job) {
        upsertJob(res.job);
        renderGallery();
        toast('任务已提交');
        if (window.innerWidth < 960) setActiveTab('gallery');
      }
    } catch (err) {
      // Handle 409 confirm prompts cleanly via raw fetch check if needed
      if (err && err.status === 409) {
        if (recipe.engine === 'colab_comfy' && !overrideConfirmPaid) {
          const ok = host().confirm
            ? await host().confirm('高算力 GPU 确认', err.message || '使用 A100/H100 消耗较高 CU，确认继续？', '确认启动')
            : window.confirm(err.message);
          if (ok) return submitCurrentJob(true);
        } else if (err.message) {
          toast(err.message, 'error');
        }
      } else {
        toast((err && err.message) || '提交失败', 'error');
      }
    } finally {
      if (genBtn) genBtn.disabled = false;
      renderGuardAndCTA(recipe);
    }
  }

  function upsertJob(job) {
    if (!job || !job.id) return;
    const idx = st.jobs.findIndex((j) => j.id === job.id);
    if (idx >= 0) st.jobs[idx] = job;
    else st.jobs.unshift(job);
    if (st.jobs.length > 50) st.jobs.length = 50;
  }

  function upsertOutput(out) {
    if (!out || !out.id) return;
    const idx = st.outputs.findIndex((o) => o.id === out.id);
    if (idx >= 0) {
      st.outputs[idx] = out;
    } else {
      st.outputs.unshift(out);
      st.outputsTotal = Math.max((st.outputsTotal || 0) + 1, st.outputs.length);
      if (st.activeTab !== 'gallery' && window.innerWidth < 960) {
        st.unseenOutputs++;
        renderGalleryBadge();
      }
    }
  }

  function mergeOutputsList(freshItems, totalCount) {
    const fresh = Array.isArray(freshItems) ? freshItems : [];
    if (typeof totalCount === 'number' && totalCount >= 0) {
      st.outputsTotal = totalCount;
    }
    if (!st.outputs.length) {
      st.outputs = fresh.slice();
      if (typeof totalCount !== 'number') st.outputsTotal = st.outputs.length;
      return;
    }
    const freshIds = new Set(fresh.map((o) => o && o.id).filter(Boolean));
    const canHaveOlder = typeof totalCount === 'number' ? fresh.length < totalCount : true;
    const oldestFreshTime = fresh.length ? String(fresh[fresh.length - 1].createdAt || '') : '';
    const tail = canHaveOlder
      ? st.outputs.filter((o) => {
          if (!o || !o.id || freshIds.has(o.id)) return false;
          if (oldestFreshTime && o.createdAt && String(o.createdAt) > oldestFreshTime) return false;
          return true;
        })
      : [];
    st.outputs = fresh.concat(tail);
    if (typeof totalCount !== 'number' || st.outputsTotal < st.outputs.length) {
      st.outputsTotal = Math.max(st.outputsTotal || 0, st.outputs.length);
    }
  }

  async function loadMoreOutputs(loadAll) {
    if (st.galleryLoadingMore) return;
    st.galleryLoadingMore = true;
    renderGallery();
    try {
      const existingIds = new Set(st.outputs.map((o) => o && o.id).filter(Boolean));
      let keepGoing = true;
      let loops = 0;
      while (keepGoing && loops < 10) {
        loops++;
        const limit = loadAll ? 500 : 60;
        const data = await api('/api/studio/outputs?limit=' + limit + '&offset=' + st.outputs.length);
        const items = Array.isArray(data && data.outputs) ? data.outputs : [];
        if (typeof (data && data.total) === 'number') st.outputsTotal = data.total;
        items.forEach((item) => {
          if (item && item.id && !existingIds.has(item.id)) {
            existingIds.add(item.id);
            st.outputs.push(item);
          }
        });
        if (!loadAll || !(data && data.hasMore) || !items.length) {
          keepGoing = false;
        }
      }
    } catch (err) {
      toast('加载更多作品失败: ' + err.message, 'error');
    } finally {
      st.galleryLoadingMore = false;
      renderGallery();
    }
  }

  function triggerBatchDownload(selectedOutputs) {
    const downloadable = (selectedOutputs || []).filter((o) => o && !o.localPruned && o.localPath);
    if (!downloadable.length) {
      toast('所选作品暂无可用的本地图片', 'error');
      return;
    }
    const tok = host().getToken ? host().getToken() : '';
    if (downloadable.length === 1) {
      const one = downloadable[0];
      const href = typeof rawUrl === 'function'
        ? rawUrl(one.localPath)
        : ('/api/files/raw?path=' + encodeURIComponent(one.localPath) + (tok ? ('&token=' + encodeURIComponent(tok)) : ''));
      const a = document.createElement('a');
      a.href = href;
      a.download = one.filename || 'output.png';
      a.style.display = 'none';
      document.body.appendChild(a);
      a.click();
      a.remove();
      toast('正在下载原图...');
      return;
    }
    const form = document.createElement('form');
    form.method = 'POST';
    form.action = '/api/studio/outputs/batch-download' + (tok ? ('?token=' + encodeURIComponent(tok)) : '');
    form.style.display = 'none';
    const input = document.createElement('input');
    input.type = 'hidden';
    input.name = 'ids';
    input.value = downloadable.map((o) => o.id).join(',');
    form.appendChild(input);
    document.body.appendChild(form);
    form.submit();
    setTimeout(() => form.remove(), 2000);
    toast('正在打包下载 ' + downloadable.length + ' 张图片...');
  }

  async function batchDeleteSelected(selectedOutputs) {
    const list = (selectedOutputs || []).filter((o) => o && o.id);
    if (!list.length) return;
    if (list.length > 500) {
      toast('单次最多批量删除 500 张，请分批操作', 'error');
      return;
    }
    if (!window.confirm('确认永久删除选中的 ' + list.length + ' 张作品（含本地原图与数据库记录）？\n此操作不可恢复。')) {
      return;
    }
    try {
      const res = await api('/api/studio/outputs/batch-delete', {
        method: 'POST',
        body: { ids: list.map((o) => o.id) }
      });
      const delIds = Array.isArray(res && res.deleted) ? res.deleted : list.map((o) => o.id);
      const delSet = new Set(delIds);
      st.outputs = st.outputs.filter((o) => !delSet.has(o.id));
      delSet.forEach((id) => st.gallerySelected.delete(id));
      if (typeof (res && res.total) === 'number') {
        st.outputsTotal = res.total;
      } else {
        st.outputsTotal = Math.max(st.outputs.length, (st.outputsTotal || 0) - delSet.size);
      }
      if (res && res.cacheStats) st.cacheStats = res.cacheStats;
      if (!st.outputs.length) st.gallerySelectMode = false;
      toast('已清理 ' + delIds.length + ' 张作品（释放 ' + ((res && res.freedHuman) || '0 B') + '）');
      renderGallery();
      renderAssetsPane();
    } catch (err) {
      toast('批量删除失败: ' + err.message, 'error');
    }
  }

  function upsertAssetJob(job) {
    if (!job || !job.id) return;
    const idx = st.assetJobs.findIndex((j) => j.id === job.id);
    if (idx >= 0) st.assetJobs[idx] = job;
    else st.assetJobs.unshift(job);
    if (st.assetJobs.length > 60) st.assetJobs.length = 60;
  }

  function activeAssetJobFor(asset) {
    if (!asset) return null;
    const aid = asset.id || '';
    const fn = String(asset.canonical_filename || '').toLowerCase();
    return st.assetJobs.find((j) => {
      if (j.status !== 'queued' && j.status !== 'running') return false;
      return (aid && j.assetId === aid) || (fn && String(j.filename || '').toLowerCase() === fn);
    }) || null;
  }

  function isMigratableQuarkAsset(m) {
    if (!m) return false;
    const hasQuark = m.sources && Array.isArray(m.sources.quark) && m.sources.quark.length > 0;
    const hasGDrive = m.sources && Array.isArray(m.sources.gdrive) && m.sources.gdrive.length > 0;
    return m.preferred_source === 'tier3_quark' && hasQuark && !hasGDrive;
  }

  async function submitAssetMigration(items) {
    const assetIds = [];
    const filenames = [];
    (items || []).forEach((m) => {
      if (m && m.id) assetIds.push(m.id);
      else if (m && m.canonical_filename) filenames.push(m.canonical_filename);
    });
    if (!assetIds.length && !filenames.length) {
      toast('请先选择可迁移的夸克资产');
      return;
    }
    try {
      const res = await api('/api/studio/asset-jobs/migrate', {
        method: 'POST',
        body: { assetIds, filenames }
      });
      const created = (res && res.created) || [];
      const skipped = (res && res.skipped) || [];
      created.forEach((j) => {
        upsertAssetJob(j);
        if (j.assetId) delete st.assetSelected[j.assetId];
        if (j.filename) delete st.assetSelected[j.filename];
      });
      renderAssetsPane();
      if (created.length && skipped.length) {
        toast(`已后台启动 ${created.length} 项迁移（跳过 ${skipped.length} 项）`);
      } else if (created.length) {
        toast(`已提交 ${created.length} 项后台迁移至 Google Drive`);
      } else if (skipped.length) {
        toast(`跳过 ${skipped.length} 项：${skipped[0]}`);
      }
    } catch (err) {
      toast((err && err.message) || '提交迁移失败', 'error');
    }
  }

  function renderAssetBadge() {
    const activeCount = st.assetJobs.filter((j) => j.status === 'queued' || j.status === 'running').length;
    [$('studioAssetBadge'), $('studioDeskAssetBadge')].forEach((el) => {
      if (!el) return;
      el.hidden = activeCount <= 0;
      el.textContent = `${activeCount}迁移`;
    });
  }

  function collectCatalogAssets() {
    const out = [];
    const seen = new Set();
    const byFam = st.assetsByFamily || {};
    Object.keys(byFam).forEach((fam) => {
      const grp = byFam[fam] || {};
      ['loras', 'diffusion_models', 'text_encoders', 'vaes'].forEach((bucket) => {
        (grp[bucket] || []).forEach((m) => {
          const key = m.id || `${m.family}:${m.canonical_filename}`;
          if (seen.has(key)) return;
          seen.add(key);
          out.push(m);
        });
      });
    });
    return out;
  }

  function renderAssetsPane() {
    renderAssetBadge();
    const jobsWrap = $('studioAssetJobs');
    const roleRow = $('studioAssetRoleRow');
    const famRow = $('studioAssetFamRow');
    const tierRow = $('studioAssetTierRow');
    const batchEl = $('studioAssetBatch');
    const listEl = $('studioAssetList');
    if (!jobsWrap || !roleRow || !famRow || !tierRow || !batchEl || !listEl) return;

    // 1. Active & recent failed background migration jobs
    jobsWrap.innerHTML = '';
    const activeMig = st.assetJobs.filter((j) => j.status === 'queued' || j.status === 'running');
    const recentFailed = st.assetJobs.filter((j) => j.status === 'failed').slice(0, 2);
    activeMig.concat(recentFailed).forEach((j) => {
      const card = mk('div', 'studio-job-card');
      const top = mk('div', 'studio-job-top');
      top.appendChild(mk('strong', '', `${j.filename}${j.sizeHuman ? ' (' + j.sizeHuman + ')' : ''}`));
      const tags = mk('div', 'studio-job-tags');
      tags.appendChild(mk('span', 'studio-recipe-badge', j.status === 'queued' ? '排队中' : j.status === 'failed' ? '失败' : `${j.progressPct || 0}%`));
      if (j.status === 'queued' || j.status === 'running') {
        const cancelBtn = mk('button', 'btn ghost sm', '取消');
        cancelBtn.type = 'button';
        cancelBtn.addEventListener('click', () => api('/api/studio/asset-jobs/' + encodeURIComponent(j.id) + '/cancel', { method: 'POST', body: {} }).catch(() => {}));
        tags.appendChild(cancelBtn);
      }
      top.appendChild(tags);
      card.appendChild(top);
      card.appendChild(mk('div', 'studio-job-stage', `→ ${j.targetGdrivePath} · ${j.status === 'failed' ? (j.error || '迁移失败') : (j.stageLabel || j.status)}`));
      if (j.status === 'queued' || j.status === 'running') {
        const track = mk('div', 'studio-progress-track');
        const fill = mk('div', 'studio-progress-fill');
        fill.style.width = Math.max(4, Math.min(100, Number(j.progressPct || 4))) + '%';
        track.appendChild(fill);
        card.appendChild(track);
      }
      jobsWrap.appendChild(card);
    });

    // 2. Role, Family & Tier filter pills
    roleRow.innerHTML = '';
    [
      { id: 'lora', label: 'LoRA' },
      { id: 'diffusion_model', label: '底模 / Checkpoint' },
      { id: 'all', label: '全部类型' }
    ].forEach((r) => {
      const b = mk('button', 'studio-pill' + (st.assetRoleFilter === r.id ? ' active' : ''), r.label);
      b.type = 'button';
      b.addEventListener('click', () => { st.assetRoleFilter = r.id; renderAssetsPane(); });
      roleRow.appendChild(b);
    });

    famRow.innerHTML = '';
    [
      { id: 'all', label: '全家族' },
      { id: 'z_image', label: 'Z-Image' },
      { id: 'krea2', label: 'Krea2' },
      { id: 'moss_image', label: 'MOSS' },
      { id: 'qwen_image_2.1', label: '千问 2.1' },
      { id: 'flux2_klein', label: 'F2K' },
      { id: 'minimax_h3_video', label: 'H3视频' },
      { id: 'viggle_remake', label: 'Viggle Remake' },
      { id: 'minimax_music3', label: 'Music 3' },
      { id: 'sdxl', label: 'SDXL' }
    ].forEach((f) => {
      const b = mk('button', 'studio-pill' + (st.assetFamilyFilter === f.id ? ' active' : ''), f.label);
      b.type = 'button';
      b.addEventListener('click', () => { st.assetFamilyFilter = f.id; renderAssetsPane(); });
      famRow.appendChild(b);
    });

    tierRow.innerHTML = '';
    [
      { id: 'tier3_quark', label: '仅在夸克 (可迁 Drive)' },
      { id: 'all', label: '全部源' },
      { id: 'tier2_gdrive', label: '已在 Drive' },
      { id: 'tier1_url', label: '公网直链' }
    ].forEach((t) => {
      const b = mk('button', 'studio-pill' + (st.assetTierFilter === t.id ? ' active' : ''), t.label);
      b.type = 'button';
      b.addEventListener('click', () => { st.assetTierFilter = t.id; renderAssetsPane(); });
      tierRow.appendChild(b);
    });

    // 3. Filter items + render batch bar
    const q = (st.assetSearch || '').trim().toLowerCase();
    const filtered = collectCatalogAssets().filter((m) => {
      if (st.assetRoleFilter === 'lora' && m.role !== 'lora') return false;
      if (st.assetRoleFilter === 'diffusion_model' && m.role !== 'diffusion_model' && m.role !== 'checkpoint' && m.role !== 'model_other') return false;
      if (st.assetFamilyFilter !== 'all' && m.family !== st.assetFamilyFilter) return false;
      if (st.assetTierFilter !== 'all') {
        if (st.assetTierFilter === 'tier3_quark') {
          if (!isMigratableQuarkAsset(m)) return false;
        } else if (m.preferred_source !== st.assetTierFilter) {
          return false;
        }
      }
      if (q) {
        const hay = `${m.canonical_filename} ${m.family} ${m.notes || ''}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });

    const migratableVisible = filtered.filter((m) => isMigratableQuarkAsset(m) && !activeAssetJobFor(m));
    const selectedVisible = migratableVisible.filter((m) => !!st.assetSelected[m.id || m.canonical_filename]);
    if (migratableVisible.length > 0 || selectedVisible.length > 0) {
      batchEl.hidden = false;
      batchEl.innerHTML = '';
      const allSel = migratableVisible.length > 0 && selectedVisible.length === migratableVisible.length;
      const selAllBtn = mk('button', 'btn ghost sm', allSel ? '取消全选' : `全选可迁移 (${migratableVisible.length})`);
      selAllBtn.type = 'button';
      selAllBtn.addEventListener('click', () => {
        migratableVisible.forEach((m) => {
          const k = m.id || m.canonical_filename;
          if (allSel) delete st.assetSelected[k];
          else st.assetSelected[k] = true;
        });
        renderAssetsPane();
      });
      batchEl.appendChild(selAllBtn);

      const batchBtn = mk(
        'button',
        selectedVisible.length > 0 ? 'btn primary sm' : 'btn ghost sm',
        selectedVisible.length > 0 ? `🚀 迁移选中到 Drive (${selectedVisible.length})` : '勾选条目批量迁至 Drive'
      );
      batchBtn.type = 'button';
      batchBtn.disabled = selectedVisible.length === 0;
      batchBtn.addEventListener('click', () => submitAssetMigration(selectedVisible));
      batchEl.appendChild(batchBtn);
    } else {
      batchEl.hidden = true;
    }

    listEl.innerHTML = '';
    if (!filtered.length) {
      listEl.appendChild(mk('div', 'studio-empty', '当前筛选下没有匹配的资产'));
      return;
    }

    filtered.slice(0, 100).forEach((m) => {
      const k = m.id || m.canonical_filename;
      const migJob = activeAssetJobFor(m);
      const canMig = isMigratableQuarkAsset(m);
      const row = mk('div', 'studio-lora-row');
      const top = mk('div', 'studio-lora-top');

      if (canMig && !migJob) {
        const cb = document.createElement('input');
        cb.type = 'checkbox';
        cb.className = 'studio-asset-check';
        cb.checked = !!st.assetSelected[k];
        cb.addEventListener('change', () => {
          if (cb.checked) st.assetSelected[k] = true;
          else delete st.assetSelected[k];
          renderAssetsPane();
        });
        top.appendChild(cb);
      }

      const main = mk('div', 'studio-sheet-item-main');
      main.appendChild(mk('strong', '', m.canonical_filename));
      main.appendChild(mk('small', '', `${m.family || '-'} · ${m.role || '-'} · ${m.size_human || ''}${m.notes ? ' · ' + m.notes : ''}`));
      top.appendChild(main);

      const badge = mk('span', 'studio-tier-badge', tierLabel(m.preferred_source));
      badge.dataset.tier = m.preferred_source || '';
      top.appendChild(badge);

      if (migJob) {
        top.appendChild(mk('span', 'studio-recipe-badge', migJob.status === 'queued' ? '排队中' : `迁移 ${migJob.progressPct || 0}%`));
      } else if (canMig) {
        const oneBtn = mk('button', 'btn ghost sm', '迁至 Drive');
        oneBtn.type = 'button';
        oneBtn.addEventListener('click', () => submitAssetMigration([m]));
        top.appendChild(oneBtn);
      } else if (m.sources && m.sources.gdrive && m.sources.gdrive.length) {
        top.appendChild(mk('span', 'studio-mini-tag', '✓ 已在 Drive'));
      }

      row.appendChild(top);
      listEl.appendChild(row);
    });
    if (filtered.length > 100) {
      listEl.appendChild(mk('div', 'studio-empty', `共 ${filtered.length} 项，已显示前 100 项，可输入关键词或筛选缩小范围`));
    }
  }

  function renderGalleryBadge() {
    const badge = $('studioGalleryBadge');
    if (!badge) return;
    const activeCount = st.jobs.filter((j) => !['done', 'failed', 'cancelled'].includes(j.status)).length;
    const total = st.unseenOutputs || activeCount;
    badge.hidden = total <= 0;
    badge.textContent = activeCount > 0 ? `${activeCount}进行中` : String(total);
  }

  function filteredOutputs() {
    return st.outputs.filter((o) => {
      if (st.galleryFilter === 'all') return true;
      if (st.galleryFilter === 'video') return o.kind === 'video';
      if (st.galleryFilter === 'audio') return o.kind === 'audio';
      if (st.galleryFilter === 'contact_sheet') return o.kind === 'contact_sheet';
      let meta = {};
      try { meta = typeof o.meta === 'string' ? JSON.parse(o.meta) : (o.meta || {}); } catch (e) {}
      return meta.engine === st.galleryFilter;
    });
  }

  function renderGallery() {
    renderGalleryBadge();
    const jobsWrap = $('studioActiveJobs');
    const filterRow = $('studioGalleryFilter');
    const grid = $('studioGalleryGrid');
    if (!jobsWrap || !filterRow || !grid) return;

    jobsWrap.innerHTML = '';
    const active = st.jobs.filter((j) => !['done', 'failed', 'cancelled'].includes(j.status));
    const recentErr = st.jobs.filter((j) => j.status === 'failed').slice(0, 1);
    active.concat(recentErr).forEach((j) => {
      const card = mk('div', 'studio-job-card');
      const top = mk('div', 'studio-job-top');
      top.appendChild(mk('strong', '', j.recipeName || j.recipeId));
      const tags = mk('div', 'studio-job-tags');
      tags.appendChild(mk('span', 'studio-mini-tag', j.engine === 'bailian_bl' ? '☁️ 百炼' : (j.engine === 'local_ffmpeg' ? '🎞️ 本地' : '⚡ Colab')));
      if (!['done', 'failed', 'cancelled'].includes(j.status)) {
        tags.appendChild(mk('span', 'studio-recipe-badge', j.status === 'queued' ? '排队中' : '运行中'));
        const cancelBtn = mk('button', 'btn ghost sm', '取消');
        cancelBtn.type = 'button';
        cancelBtn.addEventListener('click', () => api('/api/studio/jobs/' + encodeURIComponent(j.id) + '/cancel', { method: 'POST', body: {} }).catch(() => {}));
        tags.appendChild(cancelBtn);
      } else {
        tags.appendChild(mk('span', 'studio-recipe-badge', '失败'));
      }
      top.appendChild(tags);
      card.appendChild(top);
      card.appendChild(mk('div', 'studio-job-stage', j.status === 'failed' ? (j.error || '执行失败') : (j.stageLabel || j.status)));
      if (!['done', 'failed', 'cancelled'].includes(j.status)) {
        const track = mk('div', 'studio-progress-track');
        const fill = mk('div', 'studio-progress-fill');
        fill.style.width = Math.max(8, Math.min(100, Number(j.progressPct || 10))) + '%';
        track.appendChild(fill);
        card.appendChild(track);
      }
      (j.warnings || []).forEach((w) => {
        card.appendChild(mk('div', 'studio-warning-pill', w));
      });
      jobsWrap.appendChild(card);
    });

    filterRow.innerHTML = '';
    [
      { id: 'all', label: '全部作品' },
      { id: 'video', label: '🎬 视频' },
      { id: 'audio', label: '🎵 音乐' },
      { id: 'bailian_bl', label: '☁️ 百炼' },
      { id: 'colab_comfy', label: '⚡ Colab' },
      { id: 'contact_sheet', label: '总览对比图' }
    ].forEach((f) => {
      const b = mk('button', 'studio-pill' + (st.galleryFilter === f.id ? ' active' : ''), f.label);
      b.type = 'button';
      b.addEventListener('click', () => {
        st.galleryFilter = f.id;
        renderGallery();
      });
      filterRow.appendChild(b);
    });
    if (st.outputs.length || st.gallerySelectMode) {
      const manageBtn = mk(
        'button',
        'studio-pill studio-manage-toggle' + (st.gallerySelectMode ? ' active' : ''),
        st.gallerySelectMode ? '退出管理' : '批量管理'
      );
      manageBtn.type = 'button';
      manageBtn.addEventListener('click', () => {
        st.gallerySelectMode = !st.gallerySelectMode;
        if (!st.gallerySelectMode) st.gallerySelected.clear();
        renderGallery();
      });
      filterRow.appendChild(manageBtn);
    }

    const outs = filteredOutputs();
    const batchBar = $('studioGalleryBatchBar');
    if (batchBar) {
      if (!st.gallerySelectMode) {
        batchBar.hidden = true;
        batchBar.innerHTML = '';
      } else {
        batchBar.hidden = false;
        batchBar.innerHTML = '';
        const selectedOutputs = st.outputs.filter((o) => o && st.gallerySelected.has(o.id));
        const downloadableOutputs = selectedOutputs.filter((o) => !o.localPruned && o.localPath);
        const allVisibleSelected = outs.length > 0 && outs.every((o) => st.gallerySelected.has(o.id));

        const info = mk('div', 'studio-gallery-batch-info');
        let infoTxt = '已选 ' + selectedOutputs.length + ' 张';
        if (selectedOutputs.length > downloadableOutputs.length) {
          infoTxt += '（' + downloadableOutputs.length + ' 张有本地原图）';
        }
        info.textContent = infoTxt;

        const actions = mk('div', 'studio-gallery-batch-actions');
        const selAllBtn = mk(
          'button',
          'studio-batch-btn',
          allVisibleSelected ? '取消全选' : '全选当前 (' + outs.length + ')'
        );
        selAllBtn.type = 'button';
        selAllBtn.disabled = !outs.length;
        selAllBtn.addEventListener('click', () => {
          if (allVisibleSelected) {
            outs.forEach((o) => st.gallerySelected.delete(o.id));
          } else {
            outs.forEach((o) => st.gallerySelected.add(o.id));
          }
          renderGallery();
        });

        const dlBtn = mk(
          'button',
          'studio-batch-btn primary',
          downloadableOutputs.length === 1 ? '下载原图 (1)' : '打包下载 (' + downloadableOutputs.length + ')'
        );
        dlBtn.type = 'button';
        dlBtn.disabled = !downloadableOutputs.length;
        dlBtn.addEventListener('click', () => triggerBatchDownload(downloadableOutputs));

        const delBtn = mk(
          'button',
          'studio-batch-btn danger',
          '批量删除 (' + selectedOutputs.length + ')'
        );
        delBtn.type = 'button';
        delBtn.disabled = !selectedOutputs.length;
        delBtn.addEventListener('click', () => batchDeleteSelected(selectedOutputs));

        const doneBtn = mk('button', 'studio-batch-btn', '完成');
        doneBtn.type = 'button';
        doneBtn.addEventListener('click', () => {
          st.gallerySelectMode = false;
          st.gallerySelected.clear();
          renderGallery();
        });

        actions.append(selAllBtn, dlBtn);
        const selectedVideos = downloadableOutputs.filter((o) => o.kind === 'video');
        if (selectedVideos.length >= 2) {
          const mergeBtn = mk(
            'button',
            'studio-batch-btn primary',
            '🎬 拼接视频 (' + selectedVideos.length + ')'
          );
          mergeBtn.type = 'button';
          mergeBtn.addEventListener('click', () => {
            const target = st.recipes.find((r) => r.id === 'local_video_tool');
            if (!target) {
              toast('未找到本地拼接工具配方', 'error');
              return;
            }
            const form = ensureFormState(target);
            form.op = 'merge';
            form.videos = selectedVideos.map((v) => v.localPath);
            st.gallerySelectMode = false;
            st.gallerySelected.clear();
            st.engineFilter = 'all';
            st.selectedRecipeId = target.id;
            setActiveTab('create');
            renderAll();
            toast(`已载入 ${selectedVideos.length} 段视频，点击按钮立即本地拼接`);
          });
          actions.appendChild(mergeBtn);
        }
        actions.append(delBtn, doneBtn);
        batchBar.append(info, actions);
      }
    }

    grid.innerHTML = '';
    const totalCount = Math.max(st.outputsTotal || 0, st.outputs.length);
    if (!outs.length) {
      const emptyMsg = totalCount > st.outputs.length
        ? ('当前已载入的 ' + st.outputs.length + ' 张作品中暂无匹配项，可点击下方「加载更多」查找更早作品')
        : '还没有生成作品，在「创作」选个配方试试吧';
      grid.appendChild(mk('div', 'studio-empty', emptyMsg));
    } else {
      outs.forEach((o, idx) => {
        const isSelected = st.gallerySelectMode && st.gallerySelected.has(o.id);
        let cardMeta = {};
        try { cardMeta = typeof o.meta === 'string' ? JSON.parse(o.meta) : (o.meta || {}); } catch (e) {}
        const card = mk(
          'div',
          'studio-card' + (o.kind === 'audio' ? ' is-audio' : '') + (st.gallerySelectMode ? ' select-mode' : '') + (isSelected ? ' selected' : '')
        );
        if (o.localPruned || !o.localPath) {
          card.appendChild(mk('div', 'studio-card-pruned', '本地原图已清理\n(已归档夸克)'));
        } else if (o.kind === 'audio') {
          const ab = mk('div', 'studio-card-audio-body');
          ab.appendChild(mk('div', 'studio-card-audio-icon', '🎵'));
          ab.appendChild(mk('div', 'studio-card-audio-title', cardMeta.prompt ? String(cardMeta.prompt).slice(0, 60) : (o.filename || 'Audio')));
          card.appendChild(ab);
        } else {
          const img = document.createElement('img');
          img.src = thumbUrl(o.localPath, 480);
          img.loading = 'lazy';
          img.alt = o.filename || '';
          card.appendChild(img);
          if (o.kind === 'video') card.appendChild(mk('div', 'studio-card-play', '▶'));
        }
        if (st.gallerySelectMode) {
          const chk = mk('div', 'studio-card-check' + (isSelected ? ' checked' : ''), isSelected ? '✓' : '');
          card.appendChild(chk);
          const previewBtn = mk('button', 'studio-card-preview-btn', '⤢');
          previewBtn.type = 'button';
          previewBtn.title = '放大查看';
          previewBtn.addEventListener('click', (ev) => {
            ev.stopPropagation();
            openLightbox(idx);
          });
          card.appendChild(previewBtn);
        }
        const badges = mk('div', 'studio-card-badges');
        const leftTxt = o.kind === 'contact_sheet' ? '总览图' : (cardMeta.recipeName || o.filename || '').slice(0, 12);
        badges.appendChild(mk('span', 'studio-mini-tag', leftTxt));
        if ((o.kind === 'video' || o.kind === 'audio') && cardMeta.durationSec > 0) {
          badges.appendChild(mk('span', 'studio-mini-tag', formatDurationShort(cardMeta.durationSec)));
        }
        if (o.quarkStatus === 'archived') badges.appendChild(mk('span', 'studio-mini-tag', '☁️'));
        card.appendChild(badges);
        card.addEventListener('click', () => {
          if (st.gallerySelectMode) {
            if (st.gallerySelected.has(o.id)) {
              st.gallerySelected.delete(o.id);
            } else {
              st.gallerySelected.add(o.id);
            }
            renderGallery();
            return;
          }
          openLightbox(idx);
        });
        grid.appendChild(card);
      });
    }

    const footer = $('studioGalleryFooter');
    if (footer) {
      if (!st.outputs.length && !totalCount) {
        footer.hidden = true;
        footer.innerHTML = '';
      } else {
        footer.hidden = false;
        footer.innerHTML = '';
        const remaining = Math.max(0, totalCount - st.outputs.length);
        const summary = st.galleryFilter === 'all'
          ? ('已显示 ' + st.outputs.length + ' / ' + totalCount + ' 张')
          : ('当前筛选 ' + outs.length + ' 张（已载入 ' + st.outputs.length + ' / ' + totalCount + ' 张）');
        footer.appendChild(mk('div', 'studio-gallery-footer-meta', summary));
        if (remaining > 0) {
          const btns = mk('div', 'studio-gallery-footer-btns');
          const nextBatch = Math.min(60, remaining);
          const moreBtn = mk(
            'button',
            'studio-batch-btn',
            st.galleryLoadingMore ? '加载中...' : ('加载更多 (+' + nextBatch + ')')
          );
          moreBtn.type = 'button';
          moreBtn.disabled = st.galleryLoadingMore;
          moreBtn.addEventListener('click', () => loadMoreOutputs(false));

          const allBtn = mk(
            'button',
            'studio-batch-btn primary',
            st.galleryLoadingMore ? '加载中...' : ('加载全部 (' + totalCount + ' 张)')
          );
          allBtn.type = 'button';
          allBtn.disabled = st.galleryLoadingMore;
          allBtn.addEventListener('click', () => loadMoreOutputs(true));

          btns.append(moreBtn, allBtn);
          footer.appendChild(btns);
        }
      }
    }
  }

  function clampLbPan() {
    const img = $('studioLbImg');
    const stage = $('studioLbStage');
    if (!img) return;
    const sw = stage ? stage.clientWidth : 0;
    const sh = stage ? stage.clientHeight : 0;
    const rw = img.offsetWidth * lbScale;
    const rh = img.offsetHeight * lbScale;
    const maxX = sw > 0 ? Math.max(0, (rw - sw) / 2) : Math.max(0, (img.offsetWidth * (lbScale - 1)) / 2);
    const maxY = sh > 0 ? Math.max(0, (rh - sh) / 2) : Math.max(0, (img.offsetHeight * (lbScale - 1)) / 2);
    lbTx = Math.max(-maxX, Math.min(maxX, lbTx));
    lbTy = Math.max(-maxY, Math.min(maxY, lbTy));
  }

  function applyLbTransform(animate) {
    const img = $('studioLbImg');
    const lb = $('studioLightbox');
    const zbtn = $('studioLbZoomBtn');
    if (!img) return;
    const zoomed = lbScale > 1.01;
    img.style.transition = animate ? 'transform 160ms cubic-bezier(0.22, 0.61, 0.36, 1)' : 'none';
    const has = zoomed || lbTx !== 0 || lbTy !== 0;
    img.style.transform = has
      ? `translate3d(${lbTx.toFixed(2)}px, ${lbTy.toFixed(2)}px, 0) scale(${lbScale.toFixed(3)})`
      : '';
    if (lb) lb.classList.toggle('is-zoomed', zoomed);
    if (zbtn) {
      zbtn.hidden = !zoomed;
      zbtn.textContent = `${Number(lbScale.toFixed(1))}x`;
    }
  }

  function setLbSlideOffset(dx, animate) {
    const slide = $('studioLbSlide');
    if (!slide) return;
    slide.style.transition = animate ? 'transform 160ms cubic-bezier(0.22, 0.61, 0.36, 1)' : 'none';
    slide.style.transform = dx ? `translate3d(${dx.toFixed(1)}px, 0, 0)` : '';
  }

  function resetLbZoom(animate) {
    lbScale = 1;
    lbTx = 0;
    lbTy = 0;
    lbPointers.clear();
    lbGesture = null;
    setLbSlideOffset(0, false);
    applyLbTransform(!!animate);
  }

  function toggleLbDoubleTapZoom(x, y) {
    if (lbScale > 1.05) {
      resetLbZoom(true);
      return;
    }
    const img = $('studioLbImg');
    if (!img) return;
    const rect = img.getBoundingClientRect();
    const cx = x - (rect.left + rect.width / 2);
    const cy = y - (rect.top + rect.height / 2);
    lbScale = LB_DOUBLE_SCALE;
    lbTx = cx * (1 - lbScale);
    lbTy = cy * (1 - lbScale);
    clampLbPan();
    applyLbTransform(true);
  }

  function startLbPinch() {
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
    setLbSlideOffset(0, false);
  }

  function bindLightboxGestures() {
    const lb = $('studioLightbox');
    const stage = $('studioLbStage');
    if (!lb || !stage) return;

    stage.addEventListener('pointerdown', (ev) => {
      if (ev.target && ev.target.closest && ev.target.closest('button, a, video, audio')) return;
      if (isLightboxVideoActive()) return;
      if (ev.pointerType === 'mouse' && ev.button !== 0) return;
      lbPointers.set(ev.pointerId, { x: ev.clientX, y: ev.clientY });
      try { stage.setPointerCapture(ev.pointerId); } catch (e) {}
      if (lbPointers.size >= 2) {
        startLbPinch();
        return;
      }
      lbGesture = {
        kind: 'single',
        startX: ev.clientX,
        startY: ev.clientY,
        startTime: Date.now(),
        startTx: lbTx,
        startTy: lbTy,
        mode: '',
        moved: false
      };
    });

    stage.addEventListener('pointermove', (ev) => {
      if (!lbPointers.has(ev.pointerId) || !lbGesture) return;
      lbPointers.set(ev.pointerId, { x: ev.clientX, y: ev.clientY });

      if (lbGesture.kind === 'pinch') {
        if (lbPointers.size < 2) return;
        const pts = Array.from(lbPointers.values());
        const a = pts[0];
        const b = pts[1];
        const dist = Math.max(1, Math.hypot(a.x - b.x, a.y - b.y));
        const mid = { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 };
        const scale = Math.max(1, Math.min(LB_MAX_SCALE, lbGesture.startScale * (dist / lbGesture.startDist)));
        const slide = $('studioLbSlide');
        if (slide) {
          const rect = slide.getBoundingClientRect();
          const cx = rect.left + rect.width / 2;
          const cy = rect.top + rect.height / 2;
          const ratio = scale / lbGesture.startScale;
          lbTx = (mid.x - cx) - ratio * (lbGesture.startMid.x - cx - lbGesture.startTx);
          lbTy = (mid.y - cy) - ratio * (lbGesture.startMid.y - cy - lbGesture.startTy);
        }
        lbScale = scale;
        if (lbScale <= 1.01) {
          lbTx = 0;
          lbTy = 0;
        } else {
          clampLbPan();
        }
        applyLbTransform(false);
        if (ev.cancelable) ev.preventDefault();
        return;
      }

      if (lbGesture.kind !== 'single' || lbPointers.size !== 1) return;
      const dx = ev.clientX - lbGesture.startX;
      const dy = ev.clientY - lbGesture.startY;
      if (!lbGesture.mode) {
        if (Math.hypot(dx, dy) > 6) {
          if (lbScale > 1.01) lbGesture.mode = 'pan';
          else if (Math.abs(dx) > 10 && Math.abs(dx) >= Math.abs(dy)) lbGesture.mode = 'swipe';
          if (lbGesture.mode) lbGesture.moved = true;
        }
      }
      if (lbGesture.mode === 'pan') {
        lbTx = lbGesture.startTx + dx;
        lbTy = lbGesture.startTy + dy;
        clampLbPan();
        applyLbTransform(false);
        if (ev.cancelable) ev.preventDefault();
      } else if (lbGesture.mode === 'swipe') {
        setLbSlideOffset(dx, false);
        if (ev.cancelable) ev.preventDefault();
      }
    });

    function finishPointer(ev) {
      if (!lbPointers.has(ev.pointerId)) return;
      lbPointers.delete(ev.pointerId);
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
            mode: lbScale > 1.01 ? 'pan' : '',
            moved: true
          };
        } else {
          lbGesture = null;
        }
        return;
      }

      const g = lbGesture;
      lbGesture = null;
      if (!g.moved) {
        if (ev.type === 'pointerup') {
          const now = Date.now();
          if (now - lbLastTap.at < 300 && Math.hypot(ev.clientX - lbLastTap.x, ev.clientY - lbLastTap.y) < 36) {
            lbLastTap = { at: 0, x: 0, y: 0 };
            toggleLbDoubleTapZoom(ev.clientX, ev.clientY);
          } else {
            lbLastTap = { at: now, x: ev.clientX, y: ev.clientY };
          }
        }
        return;
      }

      if (g.mode === 'pan') {
        clampLbPan();
        applyLbTransform(false);
        return;
      }

      if (g.mode === 'swipe') {
        const dx = ev.clientX - g.startX;
        const dt = Math.max(1, Date.now() - g.startTime);
        const velocity = Math.abs(dx) / dt;
        const outs = filteredOutputs();
        if (outs.length > 1 && (Math.abs(dx) > 56 || velocity > 0.55)) {
          setLbSlideOffset(0, false);
          stepLightbox(dx < 0 ? 1 : -1);
          return;
        }
        setLbSlideOffset(0, true);
      }
    }

    stage.addEventListener('pointerup', finishPointer);
    stage.addEventListener('pointercancel', finishPointer);

    stage.addEventListener('wheel', (ev) => {
      if (lb.hidden || isLightboxVideoActive()) return;
      ev.preventDefault();
      const factor = ev.deltaY < 0 ? 1.15 : 1 / 1.15;
      const next = Math.max(1, Math.min(LB_MAX_SCALE, lbScale * factor));
      if (next === lbScale) return;
      const slide = $('studioLbSlide');
      if (slide) {
        const rect = slide.getBoundingClientRect();
        const cx = rect.left + rect.width / 2;
        const cy = rect.top + rect.height / 2;
        const ratio = next / lbScale;
        lbTx = (ev.clientX - cx) - ratio * ((ev.clientX - cx) - lbTx);
        lbTy = (ev.clientY - cy) - ratio * ((ev.clientY - cy) - lbTy);
      }
      lbScale = next;
      if (lbScale <= 1.01) {
        lbTx = 0;
        lbTy = 0;
      } else {
        clampLbPan();
      }
      applyLbTransform(false);
    }, { passive: false });

    // Prevent browser page-level pinch zoom on iOS Safari / Android Chrome inside Studio lightbox
    stage.addEventListener('touchmove', (ev) => {
      if (isLightboxVideoActive()) return;
      if ((ev.touches && ev.touches.length >= 2) || lbScale > 1.01) {
        if (ev.cancelable) ev.preventDefault();
      }
    }, { passive: false });

    ['gesturestart', 'gesturechange', 'gestureend'].forEach((evtName) => {
      lb.addEventListener(evtName, (ev) => {
        if (isLightboxVideoActive()) return;
        if (ev.cancelable) ev.preventDefault();
      }, { passive: false });
    });
  }

  function openLightbox(idx) {
    const outs = filteredOutputs();
    if (!outs.length) return;
    st.lightboxIdx = Math.max(0, Math.min(idx, outs.length - 1));
    $('studioLightbox').hidden = false;
    resetLbZoom(false);
    renderLightboxItem();
  }

  function closeLightbox() {
    resetLbZoom(false);
    const vid = $('studioLbVideo');
    if (vid) {
      try { vid.pause(); } catch (e) {}
      vid.removeAttribute('src');
      vid.removeAttribute('poster');
      vid.load();
      vid.hidden = true;
    }
    const audWrap = $('studioLbAudioWrap');
    const aud = $('studioLbAudio');
    if (aud) {
      try { aud.pause(); } catch (e) {}
      aud.removeAttribute('src');
      aud.load();
    }
    if (audWrap) audWrap.hidden = true;
    const lb = $('studioLightbox');
    if (lb) lb.hidden = true;
    st.lightboxIdx = -1;
  }

  function stepLightbox(delta) {
    const outs = filteredOutputs();
    if (!outs.length) return;
    st.lightboxIdx = (st.lightboxIdx + delta + outs.length) % outs.length;
    resetLbZoom(false);
    renderLightboxItem();
  }

  function renderLightboxItem() {
    resetLbZoom(false);
    const outs = filteredOutputs();
    const o = outs[st.lightboxIdx];
    if (!o) { closeLightbox(); return; }
    $('studioLbCounter').textContent = `${st.lightboxIdx + 1} / ${outs.length}`;
    const isVideo = o.kind === 'video';
    const isAudio = o.kind === 'audio';
    const img = $('studioLbImg');
    const vid = $('studioLbVideo');
    const audWrap = $('studioLbAudioWrap');
    const aud = $('studioLbAudio');
    const zoomBtn = $('studioLbZoomBtn');
    let meta = {};
    try { meta = typeof o.meta === 'string' ? JSON.parse(o.meta) : (o.meta || {}); } catch (e) {}
    if (isAudio && audWrap && aud) {
      if (img) {
        img.hidden = true;
        img.removeAttribute('src');
      }
      if (vid) {
        try { vid.pause(); } catch (e) {}
        vid.removeAttribute('src');
        vid.removeAttribute('poster');
        vid.load();
        vid.hidden = true;
      }
      audWrap.hidden = false;
      $('studioLbAudioTitle').textContent = o.filename || meta.recipeName || 'AI 音频';
      const audMetaParts = [
        meta.durationSec ? formatDurationShort(meta.durationSec) : '',
        meta.sampleRate ? `${meta.sampleRate}Hz` : '',
        meta.codec ? String(meta.codec).toUpperCase() : ''
      ].filter(Boolean);
      $('studioLbAudioSub').textContent = audMetaParts.join(' · ') || '点击下方播放器试听';
      aud.src = o.localPruned ? '' : rawUrl(o.localPath, false);
      if (zoomBtn) zoomBtn.hidden = true;
    } else if (isVideo && vid) {
      if (audWrap && aud) {
        try { aud.pause(); } catch (e) {}
        aud.removeAttribute('src');
        aud.load();
        audWrap.hidden = true;
      }
      if (img) {
        img.hidden = true;
        img.removeAttribute('src');
      }
      vid.hidden = false;
      vid.poster = o.localPruned ? '' : thumbUrl(o.localPath, 720);
      vid.src = o.localPruned ? '' : rawUrl(o.localPath, false);
      if (zoomBtn) zoomBtn.hidden = true;
    } else {
      if (audWrap && aud) {
        try { aud.pause(); } catch (e) {}
        aud.removeAttribute('src');
        aud.load();
        audWrap.hidden = true;
      }
      if (vid) {
        try { vid.pause(); } catch (e) {}
        vid.removeAttribute('src');
        vid.removeAttribute('poster');
        vid.load();
        vid.hidden = true;
      }
      if (img) {
        img.hidden = false;
        img.src = o.localPruned ? '' : rawUrl(o.localPath, false);
      }
    }
    const dl = $('studioLbDownload');
    dl.href = o.localPruned ? '#' : rawUrl(o.localPath, true);
    dl.download = o.filename || (isAudio ? 'studio.mp3' : (isVideo ? 'studio.mp4' : 'studio.png'));

    const revBtn = $('studioLbReverseBtn');
    if (revBtn) revBtn.hidden = isVideo || isAudio;
    const useRefBtn = $('studioLbUseRefBtn');
    if (useRefBtn) useRefBtn.textContent = isAudio ? '🎤 作参考音频' : (isVideo ? '🎬 作驱动视频' : '作参考图');

    const metaBox = $('studioLbMeta');
    metaBox.innerHTML = '';
    const baseCh = meta.channelLabel || (meta.gpuType ? `Colab ${meta.gpuType}` : meta.engine === 'local_ffmpeg' ? '本地 FFmpeg' : meta.engine || '-');
    const chVal = !meta.channelLabel && meta.runtimeBackend
      ? `${baseCh} · ${meta.runtimeBackend === 'tela' ? '⚡ Tela' : 'ComfyUI'}`
      : baseCh;
    const rows = [
      ['配方', meta.recipeName || meta.recipeId || '-'],
      ['通道 / 显卡', chVal],
      ['底模', meta.diffusionModel || meta.model || '-'],
      ['LoRA', Array.isArray(meta.loras) && meta.loras.length ? meta.loras.map((l) => `${l.name} (${l.strength})`).join('、') : '无'],
      ['分辨率', o.width && o.height ? `${o.width} × ${o.height}` : (meta.size || '-')],
      ['Seed', o.seed !== undefined && o.seed >= 0 ? String(o.seed) : '随机'],
      [isAudio || isVideo ? '生成耗时' : '单张耗时', o.elapsedSec ? `${o.elapsedSec}s` : '-'],
      ['夸克归档', o.quarkStatus === 'archived' ? `已归档 (${o.quarkPath || ''})` : o.quarkStatus === 'pending' ? '归档中…' : o.quarkStatus === 'failed' ? `失败: ${o.quarkError || ''}` : '未归档'],
      ['提示词', meta.prompt || '-']
    ];
    if (isAudio) {
      const durStr = meta.durationSec ? `${formatDurationShort(meta.durationSec)} (${Number(meta.durationSec).toFixed(1)}s)` : '-';
      const srStr = meta.sampleRate ? `${meta.sampleRate} Hz · ${meta.channels || 2}ch` : '';
      rows.splice(4, 1,
        ['音频时长', durStr],
        ['音频规格', srStr || (meta.codec ? String(meta.codec).toUpperCase() : '-')]
      );
    } else if (isVideo) {
      const durStr = meta.durationSec ? `${formatDurationShort(meta.durationSec)} (${Number(meta.durationSec).toFixed(1)}s)` : '-';
      const fpsStr = meta.fps ? `${Number(meta.fps).toFixed(0)} fps` : '';
      rows.splice(5, 0,
        ['时长 / 帧率', fpsStr ? `${durStr} · ${fpsStr}` : durStr],
        ['音轨', meta.hasAudio ? '含立体声音频' : '无音轨']
      );
    }
    rows.forEach(([k, v]) => {
      const kv = mk('div', 'studio-kv');
      kv.appendChild(mk('span', '', k));
      kv.appendChild(mk('span', '', v));
      metaBox.appendChild(kv);
    });

    if (!o.localPruned && o.quarkStatus !== 'archived' && o.quarkStatus !== 'pending') {
      const archBtn = mk('button', 'btn ghost sm', o.quarkStatus === 'failed' ? '重试归档夸克' : '归档到夸克网盘');
      archBtn.type = 'button';
      archBtn.style.marginTop = '6px';
      archBtn.addEventListener('click', async () => {
        try {
          await api('/api/studio/outputs/' + encodeURIComponent(o.id) + '/archive', { method: 'POST', body: {} });
          toast('已归档到夸克网盘');
          const refreshed = await api('/api/studio/outputs');
          if (refreshed && refreshed.outputs) st.outputs = refreshed.outputs;
          renderLightboxItem();
          renderGallery();
        } catch (err) { toast(err.message, 'error'); }
      });
      metaBox.appendChild(archBtn);
    }
  }

  async function deleteCurrentLightboxOutput() {
    const outs = filteredOutputs();
    const o = outs[st.lightboxIdx];
    if (!o) return;
    const itemLabel = o.kind === 'audio' ? '这段音频' : (o.kind === 'video' ? '这段视频' : '这张图片');
    const ok = host().confirm
      ? await host().confirm('删除作品', `确认从本机和作品墙移除${itemLabel}吗？`, '删除')
      : window.confirm(`确认删除${itemLabel}吗？`);
    if (!ok) return;
    try {
      await api('/api/studio/outputs/' + encodeURIComponent(o.id), { method: 'DELETE' });
      st.outputs = st.outputs.filter((x) => x.id !== o.id);
      st.gallerySelected.delete(o.id);
      st.outputsTotal = Math.max(st.outputs.length, (st.outputsTotal || 0) - 1);
      const nextList = filteredOutputs();
      if (!nextList.length) closeLightbox();
      else {
        st.lightboxIdx = Math.min(st.lightboxIdx, nextList.length - 1);
        renderLightboxItem();
      }
      renderGallery();
    } catch (err) { toast(err.message, 'error'); }
  }

  async function lightboxAction(kind) {
    const outs = filteredOutputs();
    const o = outs[st.lightboxIdx];
    if (!o) return;
    const job = st.jobs.find((j) => j.id === o.jobId);
    let params = {};
    if (job && job.params) {
      try { params = typeof job.params === 'string' ? JSON.parse(job.params) : JSON.parse(JSON.stringify(job.params)); } catch (e) {}
    } else {
      let meta = {};
      try { meta = typeof o.meta === 'string' ? JSON.parse(o.meta) : (o.meta || {}); } catch (e) {}
      params = { prompt: meta.prompt || '' };
    }
    const recipeId = (job && job.recipeId) || (o.meta && o.meta.recipeId) || st.selectedRecipeId;

    if (kind === 'regen') {
      params.seed = -1;
      closeLightbox();
      st.engineFilter = 'all';
      st.selectedRecipeId = recipeId;
      const r = currentRecipe();
      if (r) st.formByRecipe[r.id] = Object.assign(ensureFormState(r), params);
      renderAll();
      await submitCurrentJob();
      return;
    }

    if (kind === 'seed_edit') {
      if (o.seed !== undefined && o.seed >= 0) params.seed = o.seed;
      closeLightbox();
      st.engineFilter = 'all';
      st.selectedRecipeId = recipeId;
      const r = currentRecipe();
      if (r) st.formByRecipe[r.id] = Object.assign(ensureFormState(r), params);
      setActiveTab('create');
      renderAll();
      toast('已锁定原 Seed 与参数，可直接改词');
      return;
    }

    if (kind === 'reverse') {
      if (o.localPruned || !o.localPath) {
        toast('本地原图已清理，无法反推');
        return;
      }
      closeLightbox();
      openReversePromptSheet({ recipe: currentRecipe(), key: 'prompt', initialImagePath: o.localPath });
      return;
    }

    if (kind === 'post') {
      openLightboxPostSheet(o);
      return;
    }

    if (kind === 'use_ref') {
      if (o.localPruned || !o.localPath) {
        toast('本地原图已清理，无法设为参考素材');
        return;
      }
      if (o.kind === 'audio') {
        const h3Recipe = st.recipes.find((r) => r.id === 'colab_minimax_h3_r2v') || st.recipes.find((r) => r.id === 'colab_minimax_h3_video');
        if (!h3Recipe) return;
        closeLightbox();
        st.engineFilter = 'all';
        st.selectedRecipeId = h3Recipe.id;
        const form = ensureFormState(h3Recipe);
        form.reference_audio = o.localPath;
        form.audio_mode = 'clone';
        setActiveTab('create');
        renderAll();
        toast('已设为 H3 声音克隆参考音频');
        return;
      }
      if (o.kind === 'video') {
        const scailRecipe = st.recipes.find((r) => r.id === 'colab_scail2_video') || st.recipes.find((r) => r.id === 'colab_relayvsr_upscale');
        if (!scailRecipe) return;
        closeLightbox();
        st.engineFilter = 'all';
        st.selectedRecipeId = scailRecipe.id;
        const form = ensureFormState(scailRecipe);
        if (scailRecipe.id === 'colab_scail2_video') form.driving_video = o.localPath;
        else form.source_video = o.localPath;
        setActiveTab('create');
        renderAll();
        toast('已设为驱动视频');
        return;
      }
      const isBailian = job ? job.engine === 'bailian_bl' : false;
      const targetEditId = isBailian ? 'bl_img_edit' : 'colab_qwen21_edit';
      const editRecipe = st.recipes.find((r) => r.id === targetEditId) || st.recipes.find((r) => r.id === 'bl_img_edit');
      if (!editRecipe) return;
      closeLightbox();
      st.engineFilter = 'all';
      st.selectedRecipeId = editRecipe.id;
      const form = ensureFormState(editRecipe);
      const curImgs = Array.isArray(form.images) ? form.images.slice() : [];
      if (!curImgs.includes(o.localPath)) curImgs.push(o.localPath);
      form.images = curImgs;
      setActiveTab('create');
      renderAll();
      toast('已添加到参考图');
    }
  }

  function upsertDeployment(dep) {
    if (!dep || !dep.id) return;
    const idx = st.deployments.findIndex((d) => d.id === dep.id);
    if (idx >= 0) st.deployments[idx] = dep;
    else st.deployments.unshift(dep);
  }

  function deployStatusText(dep) {
    const map = {
      queued: '排队中',
      starting_gpu: '分配 GPU 中',
      installing: '安装依赖中',
      starting_server: '加载模型 / 下载权重',
      connecting: '建立本机转发',
      ready: '就绪',
      degraded: '等待恢复',
      stopping: '停止中',
      stopped: '已停止',
      failed: '部署失败'
    };
    return map[dep.status] || dep.status || '未知';
  }

  function deployStatusTone(dep) {
    if (dep.status === 'ready') return 'ok';
    if (dep.status === 'failed') return 'err';
    if (dep.status === 'stopped' || dep.status === 'stopping') return 'muted';
    if (dep.status === 'degraded') return 'warn';
    return 'busy';
  }

  function deployIsActive(dep) {
    return !['stopped', 'failed'].includes(dep.status || '');
  }

  function selectedDeployPreset() {
    return st.deployPresets.find((p) => p.id === st.deployPresetId) || st.deployPresets[0] || null;
  }

  function ensureDeployGpuSelection() {
    const preset = selectedDeployPreset();
    if (!preset) return;
    const allowed = preset.gpus || [];
    if (!allowed.length) return;
    if (!allowed.includes(st.deployGpuType)) {
      st.deployGpuType = allowed.includes('L4') ? 'L4' : allowed[0];
    }
  }

  function deployBaseUrl(dep) {
    return 'http://127.0.0.1:' + (dep.localPort || 0) + '/v1';
  }

  async function refreshDeployments() {
    try {
      const data = await api('/api/deployments');
      if (!data) return;
      if (Array.isArray(data.presets)) st.deployPresets = data.presets;
      if (Array.isArray(data.gpus)) st.deployGpus = data.gpus;
      if (Array.isArray(data.deployments)) st.deployments = data.deployments;
      st.deployMetaLoaded = true;
      if (st.deployPresets.length && !st.deployPresets.some((p) => p.id === st.deployPresetId)) {
        st.deployPresetId = st.deployPresets[0].id;
      }
      ensureDeployGpuSelection();
      renderDeployPane();
    } catch (err) {
      // keep last known state; WS updates will refresh when available
    }
    refreshExtProviders();
    refreshMcpServers(false);
  }

  function renderDeployPane() {
    const presetSel = $('deployPresetSel');
    const gpuSel = $('deployGpuSel');
    const desc = $('deployPresetDesc');
    const list = $('deployList');
    if (!presetSel || !gpuSel || !list) return;

    const preset = selectedDeployPreset();
    const presetsKey = st.deployPresets.map((p) => p.id).join(',');
    if (presetSel.dataset.optsKey !== presetsKey) {
      presetSel.innerHTML = '';
      st.deployPresets.forEach((p) => {
        const op = document.createElement('option');
        op.value = p.id;
        op.textContent = p.name + (p.sizeLabel ? ' · ' + p.sizeLabel : '');
        presetSel.appendChild(op);
      });
      presetSel.dataset.optsKey = presetsKey;
    }
    if (preset) presetSel.value = preset.id;

    const allowedGpus = preset ? (preset.gpus || []) : [];
    const gpuOpts = st.deployGpus.filter((g) => !allowedGpus.length || allowedGpus.includes(g.id));
    const gpuKey = gpuOpts.map((g) => g.id).join(',');
    if (gpuSel.dataset.optsKey !== gpuKey) {
      gpuSel.innerHTML = '';
      gpuOpts.forEach((g) => {
        const op = document.createElement('option');
        op.value = g.id;
        op.textContent = g.label + (g.vramGb ? ' · ' + g.vramGb + 'GB' : '') + (g.paid ? ' · 需确认' : '');
        gpuSel.appendChild(op);
      });
      gpuSel.dataset.optsKey = gpuKey;
    }
    ensureDeployGpuSelection();
    if (st.deployGpuType) gpuSel.value = st.deployGpuType;

    if (desc) {
      if (!preset) {
        desc.textContent = '';
      } else {
        const g = st.deployGpus.find((x) => x.id === st.deployGpuType);
        desc.textContent = (preset.description || '') + (g && g.desc ? ' · ' + g.desc : '');
      }
    }
    const nameInp = $('deployNameInp');
    if (nameInp && document.activeElement !== nameInp && nameInp.value !== (st.deployName || '')) {
      nameInp.value = st.deployName || '';
    }
    const submitBtn = $('deploySubmitBtn');
    if (submitBtn) {
      submitBtn.disabled = st.deploySubmitting || !preset;
      submitBtn.textContent = st.deploySubmitting ? '提交中…' : '部署到 Colab GPU';
    }

    list.innerHTML = '';
    const deps = st.deployments || [];
    if (!deps.length) {
      list.appendChild(mk('div', 'deploy-empty', '还没有部署。选择模型和 GPU 后点上方按钮；首次需安装 vLLM 并下载模型权重。'));
      return;
    }
    deps.forEach((dep) => {
      const card = mk('div', 'deploy-card');
      card.dataset.status = dep.status || '';

      const head = mk('div', 'deploy-card-head');
      const title = mk('div', 'deploy-card-title');
      title.appendChild(mk('strong', '', dep.name || dep.modelId || ''));
      title.appendChild(mk('small', '', (dep.modelId || '') + ' · ' + (dep.gpuType || '') + ' · 127.0.0.1:' + (dep.localPort || '')));
      head.appendChild(title);
      head.appendChild(mk('span', 'deploy-status ' + deployStatusTone(dep), deployStatusText(dep)));
      card.appendChild(head);

      if (deployIsActive(dep) && dep.status !== 'ready') {
        const wrap = mk('div', 'deploy-progress');
        const bar = mk('div', 'deploy-progress-bar');
        const fill = mk('div', 'deploy-progress-fill');
        fill.style.width = Math.max(4, Math.min(100, Number(dep.progressPct) || 0)) + '%';
        bar.appendChild(fill);
        wrap.appendChild(bar);
        wrap.appendChild(mk('small', 'deploy-stage', dep.stageLabel || '处理中…'));
        card.appendChild(wrap);
      } else if (dep.stageLabel) {
        card.appendChild(mk('div', 'deploy-stage-line', dep.stageLabel));
      }
      if (dep.error) card.appendChild(mk('div', 'deploy-error', dep.error));

      const actions = mk('div', 'deploy-actions');
      if (dep.status === 'ready' || dep.status === 'degraded') {
        const urlBox = mk('div', 'deploy-url');
        urlBox.appendChild(mk('code', '', deployBaseUrl(dep)));
        actions.appendChild(urlBox);
        const copyBtn = mk('button', 'btn ghost sm', '复制地址');
        copyBtn.type = 'button';
        copyBtn.dataset.deployAction = 'copy';
        copyBtn.dataset.deployId = dep.id;
        actions.appendChild(copyBtn);
      }
      const logBtn = mk('button', 'btn ghost sm', st.deployLogs[dep.id] && st.deployLogs[dep.id].open ? '收起日志' : '日志');
      logBtn.type = 'button';
      logBtn.dataset.deployAction = 'logs';
      logBtn.dataset.deployId = dep.id;
      actions.appendChild(logBtn);
      if (deployIsActive(dep) && dep.status !== 'stopping') {
        const stopBtn = mk('button', 'btn ghost sm danger', '停止');
        stopBtn.type = 'button';
        stopBtn.dataset.deployAction = 'stop';
        stopBtn.dataset.deployId = dep.id;
        actions.appendChild(stopBtn);
      }
      card.appendChild(actions);

      if (dep.status === 'ready') {
        card.appendChild(mk('div', 'deploy-hint', '已接入会话 Provider：' + (dep.providerId || ('colab_' + dep.id)) + '（在模型选择里选「Colab · ' + (dep.name || dep.modelId) + '」）'));
      }
      if (st.deployLogs[dep.id] && st.deployLogs[dep.id].open) {
        const logText = st.deployLogs[dep.id].loading ? '加载日志中…' : (st.deployLogs[dep.id].text || '（暂无日志）');
        card.appendChild(mk('pre', 'deploy-log-pre', logText));
      }
      list.appendChild(card);
    });
  }

  async function refreshExtProviders() {
    try {
      const data = await api('/api/llm-providers');
      if (data && Array.isArray(data.providers)) {
        st.extProviders = data.providers;
        renderExtProviders();
      }
    } catch (err) {
      // ignore transient errors
    }
  }

  function renderExtProviders() {
    const list = $('extList');
    if (!list) return;
    list.innerHTML = '';
    const provs = st.extProviders || [];
    if (!provs.length) {
      list.appendChild(mk('div', 'deploy-empty', '还没有第三方 API。填写上面的名称、Base URL、API Key 和模型 ID 即可接入。'));
      return;
    }
    provs.forEach((p) => {
      const card = mk('div', 'deploy-card');
      const head = mk('div', 'deploy-card-head');
      const title = mk('div', 'deploy-card-title');
      title.appendChild(mk('strong', '', p.name || '第三方 API'));
      title.appendChild(mk('small', '', (p.baseUrl || '') + ' · ' + (p.modelId || '未选模型')));
      head.appendChild(title);
      head.appendChild(mk('span', 'deploy-status ok', p.forCodex ? 'API · Codex' : 'API'));
      card.appendChild(head);

      const detailLabels = { low: 'low（省 token）', high: 'high', original: 'original' };
      const hint = (p.hasApiKey ? ('API Key: ' + (p.apiKeyHint || '已保存')) : '未设置 API Key（部分本地网关可匿名访问）')
        + (p.imageDetail ? (' · 图片细节 ' + (detailLabels[p.imageDetail] || p.imageDetail)) : '')
        + (p.contextLen ? (' · 上下文 ' + p.contextLen) : '');
      card.appendChild(mk('div', 'deploy-hint', hint));

      if (Array.isArray(p.models) && p.models.length) {
        const sel = document.createElement('select');
        sel.className = 'text-input ext-model-sel';
        sel.dataset.extModel = p.id;
        const cur = document.createElement('option');
        cur.value = p.modelId || '';
        cur.textContent = '当前模型：' + (p.modelId || '未选择');
        if (!p.modelId) sel.appendChild(cur);
        p.models.forEach((m) => {
          const op = document.createElement('option');
          op.value = m;
          op.textContent = m;
          if (m === p.modelId) op.selected = true;
          sel.appendChild(op);
        });
        card.appendChild(sel);
      }

      const actions = mk('div', 'deploy-actions');
      const mBtn = mk('button', 'btn ghost sm', '拉取模型');
      mBtn.type = 'button';
      mBtn.dataset.extAction = 'models';
      mBtn.dataset.extId = p.id;
      actions.appendChild(mBtn);
      const eBtn = mk('button', 'btn ghost sm', '编辑');
      eBtn.type = 'button';
      eBtn.dataset.extAction = 'edit';
      eBtn.dataset.extId = p.id;
      actions.appendChild(eBtn);
      const dBtn = mk('button', 'btn ghost sm danger', '删除');
      dBtn.type = 'button';
      dBtn.dataset.extAction = 'delete';
      dBtn.dataset.extId = p.id;
      actions.appendChild(dBtn);
      card.appendChild(actions);
      list.appendChild(card);
    });
  }

  function resetExtForm() {
    st.extEditingId = '';
    ['extNameInp', 'extBaseUrlInp', 'extApiKeyInp', 'extModelIdInp'].forEach((id) => {
      const el = $(id);
      if (el) el.value = '';
    });
    const detailSel = $('extImageDetailSel');
    if (detailSel) detailSel.value = '';
    const chk = $('extForCodexChk');
    if (chk) chk.checked = false;
    const cancel = $('extCancelBtn');
    if (cancel) cancel.hidden = true;
    const save = $('extSaveBtn');
    if (save) save.textContent = '保存第三方 API';
  }

  function editExtProvider(id) {
    const p = (st.extProviders || []).find((x) => x.id === id);
    if (!p) return;
    st.extEditingId = id;
    const set = (elId, val) => { const el = $(elId); if (el) el.value = val || ''; };
    set('extNameInp', p.name);
    set('extBaseUrlInp', p.baseUrl);
    set('extModelIdInp', p.modelId);
    const keyInp = $('extApiKeyInp');
    if (keyInp) {
      keyInp.value = '';
      keyInp.placeholder = p.hasApiKey ? '留空保持不变（' + (p.apiKeyHint || '已保存') + '）' : 'sk-...';
    }
    const detailSel = $('extImageDetailSel');
    if (detailSel) detailSel.value = p.imageDetail || '';
    const chk = $('extForCodexChk');
    if (chk) chk.checked = !!p.forCodex;
    const cancel = $('extCancelBtn');
    if (cancel) cancel.hidden = false;
    const save = $('extSaveBtn');
    if (save) save.textContent = '保存修改';
    const form = $('extForm');
    if (form && form.scrollIntoView) form.scrollIntoView({ block: 'nearest', behavior: 'smooth' });
  }

  async function saveExtProvider() {
    if (st.extSaving) return;
    const name = ($('extNameInp')?.value || '').trim();
    const baseUrl = ($('extBaseUrlInp')?.value || '').trim();
    const apiKey = ($('extApiKeyInp')?.value || '').trim();
    const modelId = ($('extModelIdInp')?.value || '').trim();
    const forCodex = !!($('extForCodexChk')?.checked);
    const imageDetail = ($('extImageDetailSel')?.value || '').trim();
    if (!name || !baseUrl || !modelId) {
      toast('请填写名称、Base URL 和模型 ID', 'error');
      return;
    }
    st.extSaving = true;
    const btn = $('extSaveBtn');
    if (btn) btn.disabled = true;
    try {
      if (st.extEditingId) {
        const body = { name, baseUrl, modelId, forCodex, imageDetail };
        if (apiKey) body.apiKey = apiKey;
        await api('/api/llm-providers/' + encodeURIComponent(st.extEditingId), { method: 'PUT', body });
        toast('第三方 API 已更新');
      } else {
        await api('/api/llm-providers', { method: 'POST', body: { name, baseUrl, apiKey, modelId, forCodex, imageDetail } });
        toast('第三方 API 已保存');
      }
      resetExtForm();
      await refreshExtProviders();
    } catch (err) {
      toast('保存失败: ' + (err && err.message ? err.message : err), 'error');
    } finally {
      st.extSaving = false;
      if (btn) btn.disabled = false;
    }
  }

  async function deleteExtProvider(id, btn) {
    const p = (st.extProviders || []).find((x) => x.id === id);
    const ok = host().confirm
      ? await host().confirm('删除第三方 API', `确认删除「${p ? p.name : id}」？`, '删除')
      : window.confirm('确认删除？');
    if (!ok) return;
    if (btn) btn.disabled = true;
    try {
      await api('/api/llm-providers/' + encodeURIComponent(id), { method: 'DELETE' });
      toast('已删除第三方 API');
      if (st.extEditingId === id) resetExtForm();
      await refreshExtProviders();
    } catch (err) {
      toast('删除失败: ' + (err && err.message ? err.message : err), 'error');
      if (btn) btn.disabled = false;
    }
  }

  function syncMcpFormType() {
    const sel = $('mcpTransportSel');
    const lbl = $('mcpCmdOrUrlLbl');
    const inp = $('mcpCmdOrUrlInp');
    const argsField = $('mcpArgsField');
    if (!sel || !inp) return;
    const isHttp = sel.value === 'http';
    if (lbl) lbl.textContent = isHttp ? 'Server URL' : '启动命令';
    inp.placeholder = isHttp ? 'https://example.com/mcp' : '如 python3 或 npx';
    if (argsField) argsField.hidden = isHttp;
  }

  async function refreshMcpServers(probe, btn) {
    if (btn) btn.disabled = true;
    try {
      const q = probe ? '?probe=1' : '';
      const res = await api('/api/mcp/servers' + q);
      if (res && Array.isArray(res.servers)) {
        st.mcpServers = res.servers;
        renderMcpServers();
        if (probe) toast('MCP 工具状态已更新');
      }
    } catch (err) {
      if (probe) toast('检测 MCP 失败: ' + (err && err.message ? err.message : err), 'error');
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  function renderMcpServers() {
    const list = $('mcpList');
    if (!list) return;
    list.innerHTML = '';
    const servers = st.mcpServers || [];
    if (!servers.length) {
      list.appendChild(mk('div', 'deploy-empty', '还没有配置 MCP 服务器。'));
      return;
    }
    servers.forEach((s) => {
      const card = mk('div', 'deploy-card');
      const head = mk('div', 'deploy-card-head');
      const title = mk('div', 'deploy-card-title');
      title.appendChild(mk('strong', '', s.name || 'mcp'));
      const targetStr = s.transport === 'http'
        ? (s.url || '')
        : [s.command || '', ...(Array.isArray(s.args) ? s.args : [])].filter(Boolean).join(' ');
      title.appendChild(mk('small', '', targetStr));
      head.appendChild(title);

      let badgeCls = 'deploy-status muted';
      let badgeTxt = s.enabled ? (s.transport || 'stdio') : '已禁用';
      if (!s.enabled) {
        badgeCls = 'deploy-status muted';
      } else if (s.error) {
        badgeCls = 'deploy-status err';
        badgeTxt = '连接异常';
      } else if (s.connected) {
        badgeCls = 'deploy-status ok';
        badgeTxt = `在线 · ${s.toolCount || 0} 工具`;
      } else {
        badgeCls = 'deploy-status busy';
        badgeTxt = `就绪 (${s.transport || 'stdio'})`;
      }
      head.appendChild(mk('span', badgeCls, badgeTxt));
      card.appendChild(head);

      if (s.error) {
        card.appendChild(mk('div', 'deploy-error', s.error));
      } else if (Array.isArray(s.tools) && s.tools.length) {
        card.appendChild(mk('div', 'deploy-hint', '可用工具：' + s.tools.map((t) => t.name).join('、')));
      }

      const actions = mk('div', 'deploy-actions');
      if (s.enabled) {
        const pBtn = mk('button', 'btn ghost sm', '检测工具');
        pBtn.type = 'button';
        pBtn.dataset.mcpAction = 'probe';
        pBtn.dataset.mcpName = s.name;
        actions.appendChild(pBtn);
      }
      const tBtn = mk('button', 'btn ghost sm', s.enabled ? '禁用' : '启用');
      tBtn.type = 'button';
      tBtn.dataset.mcpAction = 'toggle';
      tBtn.dataset.mcpName = s.name;
      actions.appendChild(tBtn);

      const dBtn = mk('button', 'btn ghost sm danger', '删除');
      dBtn.type = 'button';
      dBtn.dataset.mcpAction = 'delete';
      dBtn.dataset.mcpName = s.name;
      actions.appendChild(dBtn);

      card.appendChild(actions);
      list.appendChild(card);
    });
  }

  async function saveMcpServer() {
    const name = ($('mcpNameInp')?.value || '').trim();
    const transport = ($('mcpTransportSel')?.value || 'stdio').trim();
    const target = ($('mcpCmdOrUrlInp')?.value || '').trim();
    const argsText = ($('mcpArgsInp')?.value || '').trim();
    if (!name || !target) {
      toast('请填写名称及启动命令或 URL', 'error');
      return;
    }
    const body = { name, transport };
    if (transport === 'http') body.url = target;
    else {
      body.command = target;
      if (argsText) body.argsText = argsText;
    }
    const btn = $('mcpSaveBtn');
    if (btn) btn.disabled = true;
    try {
      const res = await api('/api/mcp/servers', { method: 'POST', body });
      toast('MCP 服务器已保存');
      if (res && Array.isArray(res.servers)) {
        st.mcpServers = res.servers;
        renderMcpServers();
      } else {
        await refreshMcpServers(false);
      }
      ['mcpNameInp', 'mcpCmdOrUrlInp', 'mcpArgsInp'].forEach((id) => {
        const el = $(id);
        if (el) el.value = '';
      });
    } catch (err) {
      toast('保存 MCP 失败: ' + (err && err.message ? err.message : err), 'error');
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  async function toggleMcpDisabled(name, btn) {
    const s = (st.mcpServers || []).find((x) => x.name === name);
    if (!s) return;
    if (btn) btn.disabled = true;
    try {
      const body = {
        name: s.name,
        disabled: !!s.enabled,
        toggleOnly: true
      };
      const res = await api('/api/mcp/servers', { method: 'POST', body });
      toast(s.enabled ? '已禁用 MCP 服务' : '已启用 MCP 服务');
      if (res && Array.isArray(res.servers)) {
        st.mcpServers = res.servers;
        renderMcpServers();
      }
    } catch (err) {
      toast('更新 MCP 状态失败: ' + (err && err.message ? err.message : err), 'error');
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  async function deleteMcpServer(name, btn) {
    const ok = host().confirm
      ? await host().confirm('删除 MCP 服务器', `确认从 mcp_config.json 移除「${name}」？`, '删除')
      : window.confirm(`确认删除 MCP 「${name}」？`);
    if (!ok) return;
    if (btn) btn.disabled = true;
    try {
      const res = await api('/api/mcp/servers/' + encodeURIComponent(name), { method: 'DELETE' });
      toast('已移除 MCP 服务器');
      if (res && Array.isArray(res.servers)) {
        st.mcpServers = res.servers;
        renderMcpServers();
      }
    } catch (err) {
      toast('删除 MCP 失败: ' + (err && err.message ? err.message : err), 'error');
      if (btn) btn.disabled = false;
    }
  }

  async function fetchExtModels(id, btn) {
    if (btn) {
      btn.disabled = true;
      btn.textContent = '拉取中…';
    }
    try {
      const res = await api('/api/llm-providers/' + encodeURIComponent(id) + '/models', { method: 'POST' });
      const models = (res && res.models) || [];
      toast('已拉取 ' + models.length + ' 个模型');
      await refreshExtProviders();
    } catch (err) {
      toast('拉取模型失败: ' + (err && err.message ? err.message : err), 'error');
    } finally {
      if (btn) {
        btn.disabled = false;
        btn.textContent = '拉取模型';
      }
    }
  }

  async function updateExtModel(id, modelId) {
    if (!modelId) return;
    try {
      await api('/api/llm-providers/' + encodeURIComponent(id), { method: 'PUT', body: { modelId } });
      toast('已切换模型：' + modelId);
      await refreshExtProviders();
    } catch (err) {
      toast('切换模型失败: ' + (err && err.message ? err.message : err), 'error');
    }
  }

  async function submitDeploy() {
    if (st.deploySubmitting) return;
    const preset = selectedDeployPreset();
    if (!preset) return;
    const gpu = st.deployGpuType;
    if (!gpu) {
      toast('请选择 GPU', 'error');
      return;
    }
    const gpuMeta = (st.deployGpus || []).find((g) => g.id === gpu);
    if (gpuMeta && gpuMeta.paid) {
      const ok = host().confirm
        ? await host().confirm('高算力 GPU 确认', `部署将使用 ${gpu}，会消耗较多 Colab CU，确认继续？`, '确认部署')
        : window.confirm(`部署将使用 ${gpu}，会消耗较多 Colab CU，确认继续？`);
      if (!ok) return;
    }
    st.deploySubmitting = true;
    renderDeployPane();
    try {
      const res = await api('/api/deployments', {
        method: 'POST',
        body: { presetId: preset.id, gpuType: gpu, name: st.deployName || '' }
      });
      if (res && res.deployment) {
        upsertDeployment(res.deployment);
        st.deployName = '';
        renderDeployPane();
        toast('部署已开始，正在分配 Colab GPU…');
      }
    } catch (err) {
      toast('部署失败: ' + (err && err.message ? err.message : err), 'error');
    } finally {
      st.deploySubmitting = false;
      renderDeployPane();
    }
  }

  async function stopDeployment(id, btn) {
    const dep = st.deployments.find((d) => d.id === id);
    const ok = host().confirm
      ? await host().confirm('停止部署', `确认停止「${dep ? dep.name : id}」并释放 Colab GPU？`, '停止')
      : window.confirm('确认停止并释放 Colab GPU？');
    if (!ok) return;
    if (btn) btn.disabled = true;
    try {
      const res = await api('/api/deployments/' + encodeURIComponent(id), { method: 'DELETE' });
      if (res && res.deployment) {
        upsertDeployment(res.deployment);
        toast('已停止并释放 GPU');
      }
    } catch (err) {
      toast('停止失败: ' + (err && err.message ? err.message : err), 'error');
    } finally {
      renderDeployPane();
    }
  }

  async function loadDeployLogs(id) {
    st.deployLogs[id] = Object.assign({}, st.deployLogs[id] || {}, { open: true, loading: true });
    renderDeployPane();
    try {
      const res = await api('/api/deployments/' + encodeURIComponent(id) + '/logs');
      st.deployLogs[id] = { open: true, loading: false, text: (res && res.logs) || '' };
    } catch (err) {
      st.deployLogs[id] = { open: true, loading: false, text: '加载日志失败: ' + (err && err.message ? err.message : err) };
    }
    renderDeployPane();
  }

  function toggleDeployLogs(id) {
    const cur = st.deployLogs[id];
    if (cur && cur.open) {
      st.deployLogs[id] = Object.assign({}, cur, { open: false });
      renderDeployPane();
      return;
    }
    loadDeployLogs(id);
  }

  async function copyDeployUrl(id) {
    const dep = st.deployments.find((d) => d.id === id);
    if (!dep) return;
    const url = deployBaseUrl(dep);
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        await navigator.clipboard.writeText(url);
      } else {
        const tmp = document.createElement('textarea');
        tmp.value = url;
        document.body.appendChild(tmp);
        tmp.select();
        document.execCommand('copy');
        document.body.removeChild(tmp);
      }
      toast('已复制：' + url);
    } catch (err) {
      toast('复制失败', 'error');
    }
  }

  function renderAll() {
    renderCapsule();
    renderEngineFilter();
    renderRecipeStrip();
    renderCreateForm();
    renderAssetsPane();
    renderGallery();
    renderDeployPane();
    renderExtProviders();
  }

  async function refreshBootstrap() {
    if (st.loading) return;
    st.loading = true;
    try {
      const data = await api('/api/studio/bootstrap');
      if (data) {
        st.recipes = data.recipes || [];
        if (data.copilotStyles) st.copilotStyles = data.copilotStyles;
        if (data.runtimeConfig) st.runtimeConfig = data.runtimeConfig;
        st.families = data.families || {};
        st.assetsByFamily = data.assetsByFamily || {};
        st.colabVlmModels = data.colabVlmModels || [];
        st.colabEnhanceModels = data.colabEnhanceModels || [];
        st.catalogSummary = data.catalogSummary || {};
        st.channels = data.channels || st.channels;
        st.gpu = data.gpu || st.gpu;
        st.settings = data.settings || st.settings;
        st.cacheStats = data.cacheStats || st.cacheStats;
        st.jobs = data.recentJobs || data.activeJobs || [];
        st.assetJobs = data.assetJobs || [];
        st.activeReverseTask = data.activeReverseTask || null;
        st.activeEnhanceTask = data.activeEnhanceTask || null;
        if (Array.isArray(data.deployments)) st.deployments = data.deployments;
        mergeOutputsList(data.recentOutputs || [], data.outputsTotal);
        if (!st.selectedGpuType && st.settings.defaultGpu) st.selectedGpuType = st.settings.defaultGpu;
        st.bootstrapped = true;
        renderAll();
        refreshDeployments();
      }
    } catch (err) {
      toast('加载 AI 创作数据失败: ' + err.message, 'error');
    } finally {
      st.loading = false;
    }
  }

  function connectWS() {
    if (st.ws && st.ws.readyState <= 1) return;
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    const tok = host().getToken ? host().getToken() : '';
    let url = proto + '//' + location.host + '/api/studio/ws';
    if (tok) url += '?token=' + encodeURIComponent(tok);

    const ws = new WebSocket(url);
    st.ws = ws;
    ws.onopen = () => {
      clearInterval(st.wsTimer);
      st.wsTimer = setInterval(() => {
        if (ws.readyState === 1) ws.send(JSON.stringify({ type: 'ping' }));
      }, 25000);
    };
    ws.onmessage = (ev) => {
      let frame;
      try { frame = JSON.parse(ev.data); } catch (e) { return; }
      if (!frame) return;
      if (frame.type === 'studio_snapshot' && frame.payload) {
        if (frame.payload.jobs) st.jobs = frame.payload.jobs;
        if (frame.payload.assetJobs) st.assetJobs = frame.payload.assetJobs;
        if (frame.payload.outputs) mergeOutputsList(frame.payload.outputs, frame.payload.outputsTotal);
        if ('activeReverseTask' in frame.payload) st.activeReverseTask = frame.payload.activeReverseTask || null;
        if ('activeEnhanceTask' in frame.payload) st.activeEnhanceTask = frame.payload.activeEnhanceTask || null;
        if (frame.payload.gpu) st.gpu = frame.payload.gpu;
        if (frame.payload.channels) st.channels = frame.payload.channels;
        if (frame.payload.settings) st.settings = frame.payload.settings;
        if (frame.payload.cacheStats) st.cacheStats = frame.payload.cacheStats;
        renderAll();
      } else if (frame.type === 'job_update' && frame.payload) {
        upsertJob(frame.payload);
        renderGallery();
      } else if (frame.type === 'asset_job_update' && frame.payload) {
        upsertAssetJob(frame.payload);
        renderAssetsPane();
      } else if (frame.type === 'catalog_updated' && frame.payload) {
        if (frame.payload.summary) st.catalogSummary = frame.payload.summary;
        if (frame.payload.families) st.families = frame.payload.families;
        if (frame.payload.assetsByFamily) st.assetsByFamily = frame.payload.assetsByFamily;
        renderAssetsPane();
        renderCreateForm();
      } else if (frame.type === 'output_ready' && frame.payload) {
        upsertOutput(frame.payload);
        renderGallery();
        if (!$('studioLightbox')?.hidden) renderLightboxItem();
      } else if (frame.type === 'outputs_deleted' && frame.payload) {
        const delSet = new Set(Array.isArray(frame.payload.ids) ? frame.payload.ids : []);
        if (delSet.size) {
          st.outputs = st.outputs.filter((o) => !delSet.has(o.id));
          delSet.forEach((id) => st.gallerySelected.delete(id));
        }
        if (typeof frame.payload.total === 'number') {
          st.outputsTotal = frame.payload.total;
        } else if (delSet.size) {
          st.outputsTotal = Math.max(st.outputs.length, (st.outputsTotal || 0) - delSet.size);
        }
        if (frame.payload.cacheStats) st.cacheStats = frame.payload.cacheStats;
        if (!st.outputs.length) st.gallerySelectMode = false;
        renderGallery();
        renderAssetsPane();
      } else if (frame.type === 'deployment_update' && frame.payload) {
        upsertDeployment(frame.payload);
        renderDeployPane();
      } else if (frame.type === 'gpu_state' && frame.payload) {
        st.gpu = Object.assign({}, st.gpu, frame.payload);
        renderCapsule();
        renderRecipeStrip();
        renderGuardAndCTA(currentRecipe());
      } else if (frame.type === 'reverse_progress' && frame.payload) {
        const p = frame.payload;
        if (st.activeReverseTask && p.taskId && st.activeReverseTask.id === p.taskId) {
          if (p.label) st.activeReverseTask.stageLabel = p.label;
          if (p.pct > 0) st.activeReverseTask.progressPct = p.pct;
        }
        const cb = (p.requestId && st.activeReverseProgress && st.activeReverseProgress[p.requestId]) ||
          (p.taskId && st.activeReverseProgress && st.activeReverseProgress[p.taskId]);
        if (cb) cb(p.label || '', p.pct || 0);
      } else if (frame.type === 'enhance_progress' && frame.payload) {
        const p = frame.payload;
        if (st.activeEnhanceTask && p.taskId && st.activeEnhanceTask.id === p.taskId) {
          if (p.label) st.activeEnhanceTask.stageLabel = p.label;
          if (p.pct > 0) st.activeEnhanceTask.progressPct = p.pct;
        }
        const cb = (p.requestId && st.activeEnhanceProgress && st.activeEnhanceProgress[p.requestId]) ||
          (p.taskId && st.activeEnhanceProgress && st.activeEnhanceProgress[p.taskId]);
        if (cb) cb(p.label || '', p.pct || 0);
      } else if ((frame.type === 'reverse_done' || frame.type === 'reverse_failed') && frame.payload) {
        const task = frame.payload;
        if (st.activeReverseTask && st.activeReverseTask.id === task.id) {
          st.activeReverseTask = null;
        }
        const cb = st.activeReverseCallbacks && st.activeReverseCallbacks[task.id];
        if (cb) cb(task);
        renderCapsule();
      } else if ((frame.type === 'enhance_done' || frame.type === 'enhance_failed') && frame.payload) {
        const task = frame.payload;
        if (st.activeEnhanceTask && st.activeEnhanceTask.id === task.id) {
          st.activeEnhanceTask = null;
        }
        const cb = st.activeEnhanceCallbacks && st.activeEnhanceCallbacks[task.id];
        if (cb) cb(task);
        renderCapsule();
      }
    };
    ws.onclose = () => {
      clearInterval(st.wsTimer);
      if (st.ws === ws) st.ws = null;
      if (st.open) {
        clearTimeout(st.wsReconnectTimer);
        st.wsReconnectTimer = setTimeout(connectWS, 2500);
      }
    };
  }

  function closeWS() {
    clearInterval(st.wsTimer);
    clearTimeout(st.wsReconnectTimer);
    if (st.ws) {
      try { st.ws.close(); } catch (e) {}
      st.ws = null;
    }
  }

  function startCountdownLoop() {
    clearInterval(st.countdownTimer);
    st.countdownTimer = setInterval(() => {
      if (st.open) renderCapsule();
    }, 1000);
  }

  async function openStudio() {
    buildSkeleton();
    const main = $('main');
    const view = $('studioView');
    if (host().isMobileNav && host().isMobileNav()) host().enterMobileDetail('#studio');
    if (host().closeDrawer) host().closeDrawer();
    if (host().onEnterStudio) host().onEnterStudio();
    if (main) main.dataset.studio = 'true';
    if (view) view.hidden = false;
    st.open = true;
    startCountdownLoop();
    connectWS();
    await refreshBootstrap();
  }

  function closeStudio() {
    if (!st.open) return false;
    closeLightbox();
    closeSheet();
    st.open = false;
    clearInterval(st.countdownTimer);
    closeWS();
    const main = $('main');
    const view = $('studioView');
    if (main) main.dataset.studio = 'false';
    if (view) view.hidden = true;
    return true;
  }

  function handleOverlayBack() {
    if (!st.open) return false;
    if ($('studioLightbox') && !$('studioLightbox').hidden) {
      closeLightbox();
      return true;
    }
    if ($('studioSheet') && !$('studioSheet').hidden) {
      closeSheet();
      return true;
    }
    return false;
  }

  window.__grockStudio = {
    open: openStudio,
    close: closeStudio,
    handleOverlayBack: handleOverlayBack,
    isOpen: () => st.open
  };
})();
