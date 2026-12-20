// Main application bootstrapper for ShortVideos v3.0 Studio.

import {
  apiRequest,
  clearCredentials,
  hasConfiguredCredentials,
  loadCredentials,
  onUnauthorized,
  saveCredentials,
} from "./api.js";
import { detectPlatformHint, getPlatformLabel, showToast } from "./platforms.js";
import { renderMediaResultCard } from "./media-renderer.js";
import { initBatchAndHomeControllers, openDetailModalWithMedia } from "./batch-home.js";
import { initAuthController } from "./auth-modal.js";

const THEME_STORAGE_KEY = "sv_studio_theme";

function initTheme() {
  const saved = localStorage.getItem(THEME_STORAGE_KEY);
  const prefersLight = window.matchMedia && window.matchMedia("(prefers-color-scheme: light)").matches;
  const initial = saved === "light" || saved === "dark" ? saved : prefersLight ? "light" : "dark";
  applyTheme(initial);

  document.getElementById("btnToggleTheme")?.addEventListener("click", () => {
    const current = document.documentElement.getAttribute("data-theme") || "dark";
    const next = current === "dark" ? "light" : "dark";
    applyTheme(next);
    try {
      localStorage.setItem(THEME_STORAGE_KEY, next);
    } catch {
      // ignore
    }
  });
}

function applyTheme(theme) {
  document.documentElement.setAttribute("data-theme", theme);
  const useEl = document.querySelector("#themeIcon use");
  if (useEl) {
    useEl.setAttribute("href", theme === "dark" ? "#i-sun" : "#i-moon");
  }
}

document.addEventListener("DOMContentLoaded", () => {
  initTheme();

  // --- Tab Navigation ---
  const tabButtons = Array.from(document.querySelectorAll(".nav-tab[data-tab]"));
  const panels = {
    single: document.getElementById("panel-single"),
    batch: document.getElementById("panel-batch"),
    douyinhome: document.getElementById("panel-douyinhome"),
    auth: document.getElementById("panel-auth"),
  };

  let authCtrl = null;

  let currentTab = "single";

  function switchTab(tabName, { updateUrl = true } = {}) {
    if (!panels[tabName]) return;
    const changed = tabName !== currentTab;
    currentTab = tabName;
    for (const btn of tabButtons) {
      const active = btn.dataset.tab === tabName;
      btn.classList.toggle("is-active", active);
      btn.setAttribute("aria-selected", String(active));
      // Keep the active item visible in the horizontally scrolling mobile nav
      if (active && changed) btn.scrollIntoView({ block: "nearest", inline: "nearest" });
    }
    for (const [key, panel] of Object.entries(panels)) {
      if (panel) panel.hidden = key !== tabName;
      if (panel) panel.classList.toggle("is-active", key === tabName);
    }
    if (changed) window.scrollTo({ top: 0 });
    // Reflect the active module in `?tab=` so reloads / shared links reopen the same view
    if (updateUrl) {
      try {
        const url = new URL(window.location.href);
        if (tabName === "single") url.searchParams.delete("tab");
        else url.searchParams.set("tab", tabName);
        window.history.replaceState(null, "", url.pathname + url.search + url.hash);
      } catch {
        // ignore
      }
    }
    if (tabName === "auth" && authCtrl) {
      authCtrl.refreshAllSessions();
    }
  }

  for (const btn of tabButtons) {
    btn.addEventListener("click", () => switchTab(btn.dataset.tab));
  }

  // --- Modal Helpers ---
  const credentialsModal = document.getElementById("credentialsModal");
  const detailModal = document.getElementById("detailModal");
  const authAlertBanner = document.getElementById("authAlertBanner");

  document.querySelectorAll("[data-close-modal]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const id = btn.getAttribute("data-close-modal");
      const target = document.getElementById(id);
      if (target) target.hidden = true;
    });
  });

  [credentialsModal, detailModal].forEach((backdrop) => {
    backdrop?.addEventListener("click", (e) => {
      if (e.target === backdrop) backdrop.hidden = true;
    });
  });

  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      // The lightbox sits above the detail modal and handles its own Escape; close only the top layer
      const lightbox = document.getElementById("lightboxModal");
      if (lightbox && !lightbox.hidden) return;
      if (detailModal && !detailModal.hidden) detailModal.hidden = true;
      if (credentialsModal && !credentialsModal.hidden) credentialsModal.hidden = true;
    }
  });

  // --- Credentials & API Key Modal ---
  const inputApiKey = document.getElementById("inputApiKey");
  const inputPlatformCookie = document.getElementById("inputPlatformCookie");
  const inputRednoteCookie = document.getElementById("inputRednoteCookie");
  const inputTokenSupplement = document.getElementById("inputTokenSupplement");
  const credStatusBadge = document.getElementById("credStatusBadge");

  function syncCredButtonBadge() {
    if (credStatusBadge) credStatusBadge.hidden = !hasConfiguredCredentials();
  }

  function openCredentialsModal() {
    const c = loadCredentials();
    if (inputApiKey) inputApiKey.value = c.apiKey;
    if (inputPlatformCookie) inputPlatformCookie.value = c.platformCookie;
    if (inputRednoteCookie) inputRednoteCookie.value = c.rednoteCookie;
    if (inputTokenSupplement) inputTokenSupplement.value = c.tokenSupplement;
    if (credentialsModal) credentialsModal.hidden = false;
    setTimeout(() => inputApiKey?.focus(), 40);
  }

  document.getElementById("btnOpenCredentials")?.addEventListener("click", openCredentialsModal);
  document.getElementById("btnBannerEnterKey")?.addEventListener("click", openCredentialsModal);

  document.getElementById("btnSaveCredentials")?.addEventListener("click", async () => {
    saveCredentials({
      apiKey: inputApiKey?.value || "",
      platformCookie: inputPlatformCookie?.value || "",
      rednoteCookie: inputRednoteCookie?.value || "",
      tokenSupplement: inputTokenSupplement?.value || "",
    });
    syncCredButtonBadge();
    if (credentialsModal) credentialsModal.hidden = true;
    if (authAlertBanner) authAlertBanner.hidden = true;
    showToast("访问密钥与请求凭证已在当前会话生效", "success");
    await bootstrapServerMetadata();
    authCtrl?.refreshAllSessions();
  });

  document.getElementById("btnClearCredentials")?.addEventListener("click", () => {
    clearCredentials();
    if (inputApiKey) inputApiKey.value = "";
    if (inputPlatformCookie) inputPlatformCookie.value = "";
    if (inputRednoteCookie) inputRednoteCookie.value = "";
    if (inputTokenSupplement) inputTokenSupplement.value = "";
    syncCredButtonBadge();
    showToast("已清除当前标签页暂存的所有密钥与凭证", "info");
  });

  onUnauthorized(() => {
    if (authAlertBanner) authAlertBanner.hidden = false;
    const healthPill = document.getElementById("healthPill");
    const healthText = document.getElementById("healthText");
    if (healthPill) healthPill.className = "health-pill is-warn";
    if (healthText) healthText.textContent = "需输入 API Key";
  });

  syncCredButtonBadge();

  // --- Sub-Controllers ---
  authCtrl = initAuthController();

  initBatchAndHomeControllers({
    openWorkDetailModal: (media, opts) =>
      openDetailModalWithMedia(media, {
        ...opts,
        onNavigateTab: switchTab,
      }),
    onNavigateTab: switchTab,
  });

  // --- Single Work Parse Controller ---
  const singlePlatformSelect = document.getElementById("singlePlatformSelect");
  const singleInput = document.getElementById("singleInput");
  const btnPasteSingle = document.getElementById("btnPasteSingle");
  const btnClearSingle = document.getElementById("btnClearSingle");
  const btnToggleAdvanced = document.getElementById("btnToggleAdvanced");
  const advancedOptionsPanel = document.getElementById("advancedOptionsPanel");
  const advActiveBadge = document.getElementById("advActiveBadge");
  const detectedPlatformHint = document.getElementById("detectedPlatformHint");
  const btnSubmitSingle = document.getElementById("btnSubmitSingle");
  const singleResultArea = document.getElementById("singleResultArea");
  const platformChipsBar = document.getElementById("platformChipsBar");

  // Advanced option elements
  const optIncludeComments = document.getElementById("optIncludeComments");
  const optCommentPages = document.getElementById("optCommentPages");
  const optNeteaseLevel = document.getElementById("optNeteaseLevel");
  const optBiliPage = document.getElementById("optBiliPage");
  const optQuality = document.getElementById("optQuality");
  const optCodec = document.getElementById("optCodec");
  const optImageFormat = document.getElementById("optImageFormat");
  const optDoubaoMode = document.getElementById("optDoubaoMode");
  const optProbeSize = document.getElementById("optProbeSize");
  const optInitialState = document.getElementById("optInitialState");
  const optCommentsData = document.getElementById("optCommentsData");

  const sessionHistory = [];
  const historyBar = document.getElementById("historyBar");
  const historyList = document.getElementById("historyList");
  const btnClearHistory = document.getElementById("btnClearHistory");

  function syncAdvActiveBadge() {
    const active = Boolean(
      optIncludeComments?.checked ||
        optCommentPages?.value ||
        optNeteaseLevel?.value ||
        optBiliPage?.value ||
        optQuality?.value ||
        optCodec?.value ||
        optImageFormat?.value ||
        optDoubaoMode?.value ||
        optProbeSize?.checked ||
        optInitialState?.value.trim() ||
        optCommentsData?.value.trim()
    );
    if (advActiveBadge) advActiveBadge.hidden = !active;
  }

  [
    optIncludeComments,
    optCommentPages,
    optNeteaseLevel,
    optBiliPage,
    optQuality,
    optCodec,
    optImageFormat,
    optDoubaoMode,
    optProbeSize,
    optInitialState,
    optCommentsData,
  ].forEach((el) => {
    el?.addEventListener("change", syncAdvActiveBadge);
    el?.addEventListener("input", syncAdvActiveBadge);
  });

  btnToggleAdvanced?.addEventListener("click", () => {
    const nextHidden = !advancedOptionsPanel.hidden;
    advancedOptionsPanel.hidden = nextHidden;
    btnToggleAdvanced.setAttribute("aria-expanded", String(!nextHidden));
  });

  function updateDetectedHint() {
    const text = singleInput?.value || "";
    const detected = detectPlatformHint(text);
    if (!detectedPlatformHint) return;
    if (!detected) {
      detectedPlatformHint.hidden = true;
      return;
    }
    detectedPlatformHint.hidden = false;
    if (detected === "douyinhome") {
      detectedPlatformHint.textContent = "检测到抖音用户主页链接 → 建议切换至「抖音主页」批量提取";
    } else {
      detectedPlatformHint.textContent = `识别到: ${getPlatformLabel(detected)}`;
    }
  }

  singleInput?.addEventListener("input", updateDetectedHint);

  singleInput?.addEventListener("keydown", (e) => {
    if ((e.ctrlKey || e.metaKey) && e.key === "Enter") {
      e.preventDefault();
      executeSingleParse();
    }
  });

  btnPasteSingle?.addEventListener("click", async () => {
    try {
      const clip = await navigator.clipboard.readText();
      if (clip) {
        singleInput.value = clip.trim();
        updateDetectedHint();
      } else {
        showToast("剪贴板为空", "info");
      }
    } catch {
      showToast("浏览器未授权读取剪贴板，请使用 Ctrl+V 手动粘贴", "error");
    }
  });

  btnClearSingle?.addEventListener("click", () => {
    singleInput.value = "";
    updateDetectedHint();
    singleResultArea.replaceChildren();
  });

  function collectSingleRequestPayload(overrideParams = {}) {
    const rawInput = (singleInput?.value || "").trim();
    const selectedPlat = singlePlatformSelect?.value || "auto";
    const body = {};

    if (rawInput) {
      // Pass `url` so both share text extraction and bare ID platforms (e.g. Bilibili BV / NetEase numeric ID) work seamlessly
      body.url = rawInput;
      if (selectedPlat !== "auto" && !/https?:\/\//i.test(rawInput)) {
        body.id = rawInput;
      }
    }

    if (optIncludeComments?.checked) body.include_comments = "1";
    if (optCommentPages?.value) body.comment_max_pages = String(optCommentPages.value).trim();
    if (optNeteaseLevel?.value) body.level = optNeteaseLevel.value;
    if (optBiliPage?.value) body.p = String(optBiliPage.value).trim();
    if (optQuality?.value) body.quality = optQuality.value;
    if (optCodec?.value) body.codec = optCodec.value;
    if (optImageFormat?.value) body.image_format = optImageFormat.value;
    if (optDoubaoMode?.value) body.mode = optDoubaoMode.value;
    if (optProbeSize?.checked) body.probe_size = "1";
    if (optInitialState?.value.trim()) body.initial_state = optInitialState.value.trim();
    if (optCommentsData?.value.trim()) body.comments_data = optCommentsData.value.trim();

    Object.assign(body, overrideParams);
    return { selectedPlat, rawInput, body };
  }

  async function executeSingleParse(overrideParams = {}) {
    const { selectedPlat, rawInput, body } = collectSingleRequestPayload(overrideParams);

    if (!rawInput && !body.initial_state) {
      showToast("请先粘贴分享口令、作品链接或作品 ID", "error");
      singleInput?.focus();
      return;
    }

    // If user pasted a Douyin user profile homepage URL in auto mode, route smoothly or inform
    const hinted = detectPlatformHint(rawInput);
    if (selectedPlat === "auto" && hinted === "douyinhome") {
      const dyHomeInput = document.getElementById("dyHomeInput");
      if (dyHomeInput) dyHomeInput.value = rawInput;
      switchTab("douyinhome");
      document.getElementById("btnSubmitDyHome")?.click();
      return;
    }

    const endpoint =
      selectedPlat === "auto"
        ? "/api/v1/parse"
        : `/api/v1/parse/${encodeURIComponent(selectedPlat)}`;

    btnSubmitSingle.disabled = true;
    renderLoadingState(
      body.include_comments === "1"
        ? "正在解析无水印媒体并提取评论区数据（评论提取最长约需 15~55 秒）..."
        : "正在提取无水印原画直链与元数据..."
    );

    try {
      const res = await apiRequest(endpoint, {
        method: "POST",
        body,
      });

      if (!res.ok) {
        renderErrorState(res.code, res.msg);
        return;
      }

      const resolvedPlatform = selectedPlat !== "auto" ? selectedPlat : hinted || "auto";

      // If user parsed douyinhome explicitly or got array data
      if (Array.isArray(res.data)) {
        singleResultArea.replaceChildren();
        const card = document.createElement("div");
        card.className = "card composer-card";
        const p = document.createElement("p");
        p.textContent = `解析成功，共返回 ${res.data.length} 条集合记录。`;
        card.appendChild(p);
        singleResultArea.appendChild(card);
        return;
      }

      displaySingleMediaResult(res.data, res.raw, resolvedPlatform, rawInput);
      pushSessionHistory({
        title: res.data?.title || res.data?.desc || getPlatformLabel(resolvedPlatform),
        media: res.data,
        raw: res.raw,
        platform: resolvedPlatform,
        input: rawInput,
      });
    } catch (err) {
      renderErrorState(500, err.message || "网络请求异常，请检查后端服务是否运行");
    } finally {
      btnSubmitSingle.disabled = false;
    }
  }

  function displaySingleMediaResult(media, rawResponse, platform, rawInput) {
    singleResultArea.replaceChildren(
      renderMediaResultCard(media, {
        rawResponse,
        platform,
        onNavigateTab: switchTab,
        onReparseWithParams: (extraParams) => {
          if (rawInput && singleInput) singleInput.value = rawInput;
          if (extraParams.level && optNeteaseLevel) optNeteaseLevel.value = extraParams.level;
          if (extraParams.p && optBiliPage) optBiliPage.value = extraParams.p;
          syncAdvActiveBadge();
          executeSingleParse(extraParams);
        },
      })
    );
  }

  function renderLoadingState(message) {
    singleResultArea.replaceChildren();
    const box = document.createElement("div");
    box.className = "loading-card";
    const sp = document.createElement("div");
    sp.className = "spinner";
    const txt = document.createElement("p");
    txt.style.margin = "0";
    txt.style.color = "var(--text-secondary)";
    txt.textContent = message;
    box.append(sp, txt);
    singleResultArea.appendChild(box);
  }

  function renderErrorState(code, msg) {
    singleResultArea.replaceChildren();
    const box = document.createElement("div");
    box.className = "error-card";
    const title = document.createElement("h3");
    title.style.margin = "0 0 6px";
    title.textContent = `解析未成功 (状态码 ${code})`;
    const desc = document.createElement("p");
    desc.style.margin = "0 0 14px";
    desc.style.color = "var(--text-secondary)";
    desc.textContent = msg || "请核对分享链接是否有效或稍后重试";
    box.append(title, desc);

    if (code === 401) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "btn btn-primary btn-sm";
      btn.textContent = "配置 API Key 或平台登录凭证";
      btn.addEventListener("click", openCredentialsModal);
      box.appendChild(btn);
    }

    singleResultArea.appendChild(box);
  }

  function pushSessionHistory(entry) {
    const existingIdx = sessionHistory.findIndex((h) => h.input && h.input === entry.input && h.title === entry.title);
    if (existingIdx >= 0) {
      sessionHistory.splice(existingIdx, 1);
    }
    sessionHistory.unshift(entry);
    if (sessionHistory.length > 12) sessionHistory.pop();
    renderHistoryBar();
  }

  function renderHistoryBar() {
    if (!historyBar || !historyList) return;
    if (sessionHistory.length === 0) {
      historyBar.hidden = true;
      return;
    }
    historyBar.hidden = false;
    historyList.replaceChildren();

    for (const item of sessionHistory) {
      const chip = document.createElement("button");
      chip.type = "button";
      chip.className = "history-chip";
      chip.textContent = `[${getPlatformLabel(item.platform)}] ${item.title}`;
      chip.title = item.title;
      chip.addEventListener("click", () => {
        if (singleInput && item.input) {
          singleInput.value = item.input;
          updateDetectedHint();
        }
        displaySingleMediaResult(item.media, item.raw, item.platform, item.input);
      });
      historyList.appendChild(chip);
    }
  }

  btnClearHistory?.addEventListener("click", () => {
    sessionHistory.length = 0;
    renderHistoryBar();
  });

  btnSubmitSingle?.addEventListener("click", () => executeSingleParse());

  // --- Server Health & Platform Discovery Bootstrap ---
  async function bootstrapServerMetadata() {
    const healthPill = document.getElementById("healthPill");
    const healthText = document.getElementById("healthText");

    try {
      const healthRes = await apiRequest("/healthz", { includePlatformCreds: false });
      if (healthRes.ok) {
        if (healthPill) healthPill.className = "health-pill is-ok";
        if (healthText) {
          healthText.textContent = `服务在线 · ${healthRes.data?.platforms ?? 13} 平台`;
        }
      }
    } catch {
      if (healthPill) healthPill.className = "health-pill is-err";
      if (healthText) healthText.textContent = "服务离线";
      return;
    }

    try {
      const platRes = await apiRequest("/api/v1/platforms", { includePlatformCreds: false });
      if (platRes.ok && Array.isArray(platRes.data?.platforms)) {
        if (authAlertBanner) authAlertBanner.hidden = true;
        renderPlatformChips(platRes.data.platforms);
      }
    } catch {
      // handled by unauthorized listener if 401
    }
  }

  function renderPlatformChips(platforms) {
    if (!platformChipsBar) return;
    platformChipsBar.replaceChildren();

    const allChip = document.createElement("button");
    allChip.type = "button";
    allChip.className = "plat-chip is-selected";
    allChip.dataset.plat = "auto";
    allChip.textContent = "✨ 自动识别 (全部 13 平台)";
    platformChipsBar.appendChild(allChip);

    for (const p of platforms) {
      if (p.name === "douyinhome") {
        const homeChip = document.createElement("button");
        homeChip.type = "button";
        homeChip.className = "plat-chip";
        homeChip.textContent = `${p.label || "抖音主页"} ↗`;
        homeChip.title = "点击切换到抖音主页批量提取工作台";
        homeChip.addEventListener("click", () => switchTab("douyinhome"));
        platformChipsBar.appendChild(homeChip);
        continue;
      }

      const chip = document.createElement("button");
      chip.type = "button";
      chip.className = "plat-chip";
      chip.dataset.plat = p.name;
      chip.textContent = p.label || getPlatformLabel(p.name);
      if (Array.isArray(p.domains) && p.domains.length) {
        chip.title = `支持域名: ${p.domains.join(", ")}`;
      }
      platformChipsBar.appendChild(chip);
    }

    platformChipsBar.querySelectorAll(".plat-chip[data-plat]").forEach((btn) => {
      btn.addEventListener("click", () => {
        const val = btn.dataset.plat;
        if (singlePlatformSelect) singlePlatformSelect.value = val;
        platformChipsBar.querySelectorAll(".plat-chip[data-plat]").forEach((el) => {
          el.classList.toggle("is-selected", el.dataset.plat === val);
        });
      });
    });

    singlePlatformSelect?.addEventListener("change", () => {
      const val = singlePlatformSelect.value;
      platformChipsBar.querySelectorAll(".plat-chip[data-plat]").forEach((el) => {
        el.classList.toggle("is-selected", el.dataset.plat === val);
      });
    });
  }

  // Deep link: `/ui?tab=batch|douyinhome|auth` opens the matching module directly
  const initialTab = new URLSearchParams(window.location.search).get("tab");
  if (initialTab && initialTab !== "single" && panels[initialTab]) {
    switchTab(initialTab, { updateUrl: false });
  }

  // Initial probe
  bootstrapServerMetadata();
  if (initialTab !== "auth") authCtrl.refreshAllSessions();
});
