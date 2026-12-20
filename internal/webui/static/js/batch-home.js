// Batch multi-link extraction/parsing (/api/v1/parse/batch) & Douyin Homepage cursor pagination (/api/v1/parse/douyinhome).

import { apiRequest, buildProxyUrl, isSafeHttpUrl } from "./api.js";
import {
  copyTextToClipboard,
  downloadBlobFile,
  formatCount,
  getPlatformLabel,
  showToast,
} from "./platforms.js";
import { renderMediaResultCard, triggerStaggeredDownloads } from "./media-renderer.js";

const BATCH_CHUNK_SIZE = 10;
const DOWNLOAD_STAGGER_MS = 280;
const DOWNLOAD_CONFIRM_THRESHOLD = 40;

function collectDirectUrlsFromMedia(media) {
  if (!media || typeof media !== "object") return [];
  const urls = [];
  if (isSafeHttpUrl(media.url)) urls.push(media.url);
  if (Array.isArray(media.images)) {
    for (const img of media.images) {
      if (isSafeHttpUrl(img)) urls.push(img);
    }
  }
  if (Array.isArray(media.live_photo)) {
    for (const lp of media.live_photo) {
      if (lp && isSafeHttpUrl(lp.image)) urls.push(lp.image);
      if (lp && isSafeHttpUrl(lp.video)) urls.push(lp.video);
    }
  }
  return urls;
}

export function initBatchAndHomeControllers({ openWorkDetailModal, onNavigateTab }) {
  // ==================== BATCH CONTROLLER ====================
  const batchInput = document.getElementById("batchInput");
  const btnPasteBatch = document.getElementById("btnPasteBatch");
  const btnClearBatch = document.getElementById("btnClearBatch");
  const btnExtractOnly = document.getElementById("btnExtractOnly");
  const btnSubmitBatch = document.getElementById("btnSubmitBatch");
  const btnExportBatchJSON = document.getElementById("btnExportBatchJSON");
  const btnCopyBatchLinks = document.getElementById("btnCopyBatchLinks");
  const batchHeaderSummary = document.getElementById("batchHeaderSummary");
  const batchProgressWrap = document.getElementById("batchProgressWrap");
  const batchProgressLabel = document.getElementById("batchProgressLabel");
  const batchProgressPercent = document.getElementById("batchProgressPercent");
  const batchProgressFill = document.getElementById("batchProgressFill");
  const batchExtractArea = document.getElementById("batchExtractArea");
  const batchResultArea = document.getElementById("batchResultArea");

  let latestBatchResults = [];
  let extractedSelectionUrls = null; // null = not pre-extracted; array = selected URLs from extract preview

  btnPasteBatch?.addEventListener("click", async () => {
    try {
      const clip = await navigator.clipboard.readText();
      if (clip) {
        batchInput.value = batchInput.value ? `${batchInput.value.trim()}\n${clip.trim()}` : clip.trim();
        extractedSelectionUrls = null;
      } else {
        showToast("剪贴板为空", "info");
      }
    } catch {
      showToast("浏览器未授权读取剪贴板，请使用 Ctrl+V 手动粘贴", "error");
    }
  });

  btnClearBatch?.addEventListener("click", () => {
    batchInput.value = "";
    extractedSelectionUrls = null;
    latestBatchResults = [];
    batchExtractArea.hidden = true;
    batchExtractArea.replaceChildren();
    batchResultArea.replaceChildren();
    if (batchHeaderSummary) batchHeaderSummary.hidden = true;
    if (btnExportBatchJSON) btnExportBatchJSON.hidden = true;
    if (btnCopyBatchLinks) btnCopyBatchLinks.hidden = true;
    if (batchProgressWrap) batchProgressWrap.hidden = true;
  });

  batchInput?.addEventListener("input", () => {
    extractedSelectionUrls = null;
  });

  btnExtractOnly?.addEventListener("click", async () => {
    const text = (batchInput?.value || "").trim();
    if (!text) {
      showToast("请先粘贴包含分享链接的文本", "error");
      return;
    }

    btnExtractOnly.disabled = true;
    try {
      const res = await apiRequest("/api/v1/parse/batch", {
        method: "POST",
        body: { text, extract_only: "1" },
      });

      if (!res.ok) {
        showToast(res.msg || "未识别到有效链接", "error");
        return;
      }

      const items = Array.isArray(res.data?.items) ? res.data.items : [];
      renderExtractedPreview(items);
      showToast(`成功提取并去重 ${items.length} 条受支持平台链接`, "success");
    } catch (err) {
      showToast(err.message || "链接提取请求失败", "error");
    } finally {
      btnExtractOnly.disabled = false;
    }
  });

  function renderExtractedPreview(items) {
    batchExtractArea.replaceChildren();
    if (!items.length) {
      batchExtractArea.hidden = true;
      return;
    }
    batchExtractArea.hidden = false;

    const card = document.createElement("div");
    card.className = "card composer-card";

    const head = document.createElement("div");
    head.className = "gallery-toolbar";
    const title = document.createElement("strong");
    title.textContent = `预提取链接清单（共 ${items.length} 条，可勾选需要解析的条目）`;
    head.appendChild(title);
    card.appendChild(head);

    const list = document.createElement("div");
    list.className = "batch-list";

    const checkboxes = [];

    const syncSelection = () => {
      extractedSelectionUrls = checkboxes.filter((cb) => cb.checked).map((cb) => cb.dataset.url);
    };

    for (const it of items) {
      const row = document.createElement("label");
      row.className = "batch-row-card";
      row.style.cursor = "pointer";

      const left = document.createElement("div");
      left.className = "batch-row-left";

      const cb = document.createElement("input");
      cb.type = "checkbox";
      cb.checked = true;
      cb.dataset.url = it.url;
      cb.addEventListener("change", syncSelection);
      checkboxes.push(cb);

      const platBadge = document.createElement("span");
      platBadge.className = "badge badge-accent";
      platBadge.textContent = getPlatformLabel(it.platform);

      const urlSpan = document.createElement("span");
      urlSpan.className = "batch-url";
      urlSpan.textContent = it.url;

      left.append(cb, platBadge, urlSpan);
      row.appendChild(left);

      if (it.is_short) {
        const shortTag = document.createElement("span");
        shortTag.className = "badge badge-neutral";
        shortTag.textContent = "短链";
        row.appendChild(shortTag);
      }

      list.appendChild(row);
    }

    syncSelection();
    card.appendChild(list);
    batchExtractArea.appendChild(card);
  }

  btnSubmitBatch?.addEventListener("click", async () => {
    const rawText = (batchInput?.value || "").trim();
    if (!rawText && (!extractedSelectionUrls || extractedSelectionUrls.length === 0)) {
      showToast("请先输入或粘贴需要批量解析的分享链接文本", "error");
      return;
    }

    btnSubmitBatch.disabled = true;
    batchResultArea.replaceChildren();
    latestBatchResults = [];

    try {
      let targetUrls = extractedSelectionUrls;

      // Step 1: Extract links first so >10 links can be chunked smoothly without hitting single-call 10-item cap
      if (!targetUrls) {
        const extRes = await apiRequest("/api/v1/parse/batch", {
          method: "POST",
          body: { text: rawText, extract_only: "1" },
        });
        if (!extRes.ok) {
          showToast(extRes.msg || "未识别到受支持的平台链接", "error");
          return;
        }
        targetUrls = (extRes.data?.items || []).map((it) => it.url).filter(Boolean);
      }

      if (!targetUrls.length) {
        showToast("没有勾选任何待解析链接", "error");
        return;
      }

      const chunks = [];
      for (let i = 0; i < targetUrls.length; i += BATCH_CHUNK_SIZE) {
        chunks.push(targetUrls.slice(i, i + BATCH_CHUNK_SIZE));
      }

      batchProgressWrap.hidden = false;
      const updateProgress = (doneCount) => {
        const pct = Math.round((doneCount / targetUrls.length) * 100);
        batchProgressLabel.textContent = `正在并发解析 (${doneCount} / ${targetUrls.length})...`;
        batchProgressPercent.textContent = `${pct}%`;
        batchProgressFill.style.width = `${pct}%`;
      };
      updateProgress(0);

      let completed = 0;
      for (const chunk of chunks) {
        const res = await apiRequest("/api/v1/parse/batch", {
          method: "POST",
          body: { urls: chunk },
        });
        if (!res.ok) {
          showToast(res.msg || "批次解析失败", "error");
          break;
        }
        const items = Array.isArray(res.data?.items) ? res.data.items : [];
        for (const item of items) {
          latestBatchResults.push(item);
          batchResultArea.appendChild(renderBatchResultRow(item));
        }
        completed += chunk.length;
        updateProgress(completed);
      }

      const okCount = latestBatchResults.filter((r) => r.code === 200).length;
      const failCount = latestBatchResults.length - okCount;
      batchProgressLabel.textContent = `批量解析完成：成功 ${okCount} 条，失败 ${failCount} 条`;

      if (batchHeaderSummary) {
        batchHeaderSummary.hidden = false;
        batchHeaderSummary.className = `badge ${failCount === 0 ? "badge-success" : "badge-warn"}`;
        batchHeaderSummary.textContent = `总计 ${latestBatchResults.length} · 成功 ${okCount} · 失败 ${failCount}`;
      }

      if (latestBatchResults.length > 0) {
        btnExportBatchJSON.hidden = false;
        btnCopyBatchLinks.hidden = okCount === 0;
      }
    } catch (err) {
      showToast(err.message || "批量解析异常", "error");
    } finally {
      btnSubmitBatch.disabled = false;
    }
  });

  function renderBatchResultRow(item) {
    const row = document.createElement("div");
    row.className = "batch-row-card";
    row.style.marginBottom = "10px";

    const left = document.createElement("div");
    left.className = "batch-row-left";

    const isOk = item.code === 200 && item.data && !Array.isArray(item.data);
    const media = isOk ? item.data : null;

    if (media && isSafeHttpUrl(media.cover || media.images?.[0])) {
      const thumb = document.createElement("img");
      thumb.className = "batch-thumb";
      thumb.loading = "lazy";
      thumb.alt = "";
      thumb.src = buildProxyUrl(media.cover || media.images[0], {
        platform: item.platform,
        mediaType: "image",
      });
      left.appendChild(thumb);
    }

    const info = document.createElement("div");
    info.className = "batch-info";

    const title = document.createElement("p");
    title.className = "batch-title";
    title.textContent = isOk
      ? media.title || media.desc || `${getPlatformLabel(item.platform)} 无标题作品`
      : `解析失败 (${item.code})：${item.msg || "未知错误"}`;

    const sub = document.createElement("div");
    sub.className = "batch-url";
    sub.textContent = `[${getPlatformLabel(item.platform)}] ${item.input_url || ""}`;

    info.append(title, sub);
    left.appendChild(info);

    const right = document.createElement("div");
    right.className = "download-actions-row";

    const statusBadge = document.createElement("span");
    statusBadge.className = `badge ${isOk ? "badge-success" : "badge-danger"}`;
    statusBadge.textContent = isOk ? `${media.type?.toUpperCase() || "OK"}` : `错误 ${item.code}`;
    right.appendChild(statusBadge);

    if (isOk) {
      if (isSafeHttpUrl(media.url)) {
        const dlBtn = document.createElement("a");
        dlBtn.className = "btn btn-subtle btn-xs";
        dlBtn.href = buildProxyUrl(media.url, {
          platform: item.platform,
          mediaType: item.platform === "netease" ? "audio" : "video",
          download: true,
        });
        dlBtn.download = "";
        dlBtn.textContent = "直接下载";
        right.appendChild(dlBtn);
      }

      const detailBtn = document.createElement("button");
      detailBtn.type = "button";
      detailBtn.className = "btn btn-primary btn-xs";
      detailBtn.textContent = "预览详情";
      detailBtn.addEventListener("click", () => {
        openWorkDetailModal(media, {
          platform: item.platform,
          rawResponse: { code: item.code, msg: item.msg, data: item.data },
        });
      });
      right.appendChild(detailBtn);
    }

    row.append(left, right);
    return row;
  }

  btnExportBatchJSON?.addEventListener("click", () => {
    if (!latestBatchResults.length) return;
    const payload = {
      code: 200,
      msg: "批量解析导出",
      data: {
        total: latestBatchResults.length,
        succeeded: latestBatchResults.filter((i) => i.code === 200).length,
        failed: latestBatchResults.filter((i) => i.code !== 200).length,
        items: latestBatchResults,
      },
    };
    downloadBlobFile(
      JSON.stringify(payload, null, 2),
      `batch_parse_${Date.now()}.json`,
      "application/json;charset=utf-8"
    );
  });

  btnCopyBatchLinks?.addEventListener("click", async () => {
    const allUrls = [];
    for (const item of latestBatchResults) {
      if (item.code === 200 && item.data) {
        allUrls.push(...collectDirectUrlsFromMedia(item.data));
      }
    }
    if (!allUrls.length) {
      showToast("没有可复制的成功媒体直链", "info");
      return;
    }
    const ok = await copyTextToClipboard(allUrls.join("\n"));
    showToast(ok ? `已复制 ${allUrls.length} 条无水印媒体直链` : "复制失败", ok ? "success" : "error");
  });

  // ==================== DOUYIN HOMEPAGE CONTROLLER ====================
  const dyHomeInput = document.getElementById("dyHomeInput");
  const dyHomeCount = document.getElementById("dyHomeCount");
  const btnDyHomeSelf = document.getElementById("btnDyHomeSelf");
  const btnSubmitDyHome = document.getElementById("btnSubmitDyHome");
  const dyHomeSummaryBar = document.getElementById("dyHomeSummaryBar");
  const dyHomeGrid = document.getElementById("dyHomeGrid");
  const dyHomePaginationBar = document.getElementById("dyHomePaginationBar");
  const btnDyHomeLoadMore = document.getElementById("btnDyHomeLoadMore");
  const dyHomeSelectBar = document.getElementById("dyHomeSelectBar");
  const dyHomeSelectAll = document.getElementById("dyHomeSelectAll");
  const dyHomeSelectCount = document.getElementById("dyHomeSelectCount");
  const btnDyHomeClearSelection = document.getElementById("btnDyHomeClearSelection");
  const btnDyHomeCopySelected = document.getElementById("btnDyHomeCopySelected");
  const btnDyHomeDownloadSelected = document.getElementById("btnDyHomeDownloadSelected");
  const dyHomeDownloadLabel = document.getElementById("dyHomeDownloadLabel");

  let homeState = {
    queryInput: "",
    secUid: "",
    nextCursor: 0,
    hasMore: false,
    loadedItems: [],
    selected: new Set(), // indices into loadedItems
    lastToggledIndex: -1,
  };

  async function fetchDouyinHomePage(isLoadMore = false) {
    const inputVal = (dyHomeInput?.value || "").trim();
    if (!isLoadMore && !inputVal) {
      showToast("请输入抖音用户主页分享文案、链接或 sec_uid", "error");
      return;
    }

    const btn = isLoadMore ? btnDyHomeLoadMore : btnSubmitDyHome;
    if (btn) btn.disabled = true;

    if (!isLoadMore) {
      homeState = {
        queryInput: inputVal,
        secUid: "",
        nextCursor: 0,
        hasMore: false,
        loadedItems: [],
        selected: new Set(),
        lastToggledIndex: -1,
      };
      dyHomeGrid.replaceChildren();
      dyHomeSummaryBar.hidden = true;
      dyHomePaginationBar.hidden = true;
      if (dyHomeSelectBar) dyHomeSelectBar.hidden = true;
    }

    const reqBody = {
      count: Number(dyHomeCount?.value || 18),
    };
    if (isLoadMore && homeState.secUid) {
      reqBody.sec_uid = homeState.secUid;
      reqBody.max_cursor = String(homeState.nextCursor);
    } else if (/^https?:\/\//i.test(homeState.queryInput) || homeState.queryInput.includes("douyin.com")) {
      reqBody.url = homeState.queryInput;
    } else {
      reqBody.id = homeState.queryInput;
    }

    try {
      if (!isLoadMore) {
        const loading = document.createElement("div");
        loading.className = "loading-card";
        loading.style.gridColumn = "1 / -1";
        const sp = document.createElement("div");
        sp.className = "spinner";
        const p = document.createElement("p");
        p.style.margin = "0";
        p.style.color = "var(--text-secondary)";
        p.textContent = "正在通过抖音登录会话拉取主页无水印作品列表...";
        loading.append(sp, p);
        dyHomeGrid.replaceChildren(loading);
      }

      const res = await apiRequest("/api/v1/parse/douyinhome", {
        method: "POST",
        body: reqBody,
      });

      if (!isLoadMore) {
        dyHomeGrid.replaceChildren();
      }

      if (!res.ok) {
        showToast(res.msg || "抖音主页解析失败", "error");
        if (!isLoadMore) {
          renderHomeErrorCard(res.code, res.msg, res.isServerApiKeyUnauthorized);
        }
        return;
      }

      const items = Array.isArray(res.data) ? res.data : [];
      const pagination = res.raw?.pagination || {};

      homeState.hasMore = Boolean(pagination.has_more);
      homeState.nextCursor = pagination.max_cursor ?? 0;
      if (pagination.sec_uid) {
        homeState.secUid = pagination.sec_uid;
      }

      for (const work of items) {
        const index = homeState.loadedItems.push(work) - 1;
        dyHomeGrid.appendChild(renderHomeWorkCard(work, index));
      }

      updateHomeSummaryBar();
      dyHomePaginationBar.hidden = !homeState.hasMore;
      if (dyHomeSelectBar) dyHomeSelectBar.hidden = homeState.loadedItems.length === 0;
      syncHomeSelectionUI();
    } catch (err) {
      showToast(err.message || "抖音主页请求失败", "error");
    } finally {
      if (btn) btn.disabled = false;
    }
  }

  function renderHomeErrorCard(code, msg, isServerApiKey) {
    dyHomeGrid.replaceChildren();
    const box = document.createElement("div");
    box.className = "error-card";
    box.style.gridColumn = "1 / -1";
    const h = document.createElement("h3");
    h.style.margin = "0 0 6px";
    h.textContent = code === 400 ? "输入格式提示" : `主页拉取未成功 (状态码 ${code})`;
    const p = document.createElement("p");
    p.style.margin = "0 0 14px";
    p.textContent = msg || "抖音主页解析失败";
    box.append(h, p);

    if (code === 401 && !isServerApiKey) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "btn btn-primary";
      btn.textContent = "前往抖音 Web 扫码登录（自动持久化复用）";
      btn.addEventListener("click", () => onNavigateTab("auth"));
      box.appendChild(btn);
    }
    dyHomeGrid.appendChild(box);
  }

  function updateHomeSummaryBar() {
    dyHomeSummaryBar.hidden = false;
    dyHomeSummaryBar.replaceChildren();

    const authorName = homeState.loadedItems[0]?.author?.name || homeState.secUid || "抖音作者";
    const left = document.createElement("span");
    left.textContent = `${authorName} · 已加载 ${homeState.loadedItems.length} 个无水印作品${
      homeState.hasMore ? "（还有更多可加载）" : "（已加载全部）"
    }`;

    const right = document.createElement("div");
    right.className = "download-actions-row";

    const copyBtn = document.createElement("button");
    copyBtn.type = "button";
    copyBtn.className = "btn btn-subtle btn-xs";
    copyBtn.textContent = "复制已加载作品全部直链";
    copyBtn.addEventListener("click", async () => {
      const urls = [];
      for (const w of homeState.loadedItems) {
        urls.push(...collectDirectUrlsFromMedia(w));
      }
      const ok = await copyTextToClipboard(urls.join("\n"));
      showToast(ok ? `已复制 ${urls.length} 条媒体直链` : "复制失败", ok ? "success" : "error");
    });

    const exportBtn = document.createElement("button");
    exportBtn.type = "button";
    exportBtn.className = "btn btn-ghost btn-xs";
    exportBtn.textContent = "导出 JSON";
    exportBtn.addEventListener("click", () => {
      downloadBlobFile(
        JSON.stringify(
          {
            code: 200,
            msg: "抖音主页作品导出",
            sec_uid: homeState.secUid,
            count: homeState.loadedItems.length,
            data: homeState.loadedItems,
          },
          null,
          2
        ),
        `douyinhome_${Date.now()}.json`,
        "application/json;charset=utf-8"
      );
    });

    right.append(copyBtn, exportBtn);
    dyHomeSummaryBar.append(left, right);
  }

  function renderHomeWorkCard(work, index) {
    const card = document.createElement("article");
    card.className = "work-card";
    card.dataset.index = String(index);

    const coverWrap = document.createElement("div");
    coverWrap.className = "work-card-cover";

    const coverSrc = work.cover || work.images?.[0] || work.live_photo?.[0]?.image || "";
    if (isSafeHttpUrl(coverSrc)) {
      const img = document.createElement("img");
      img.loading = "lazy";
      img.alt = work.title || "";
      img.src = buildProxyUrl(coverSrc, { platform: "douyin", mediaType: "image" });
      coverWrap.appendChild(img);
    }

    const typeTag = document.createElement("span");
    typeTag.className = "work-card-type";
    if (work.type === "live") {
      typeTag.textContent = `◉ 实况 (${work.live_photo?.length || 1})`;
    } else if (work.type === "image") {
      typeTag.textContent = `图集 (${work.images?.length || 1})`;
    } else {
      typeTag.textContent = `视频${work.quality ? ` · ${work.quality}` : ""}`;
    }
    coverWrap.appendChild(typeTag);

    // Multi-select checkbox (does not open the detail modal)
    const selectLabel = document.createElement("label");
    selectLabel.className = "work-select";
    selectLabel.title = "选择此作品（按住 Shift 可连选）";
    const selectCb = document.createElement("input");
    selectCb.type = "checkbox";
    selectCb.checked = homeState.selected.has(index);
    selectCb.setAttribute("aria-label", `选择作品：${work.title || work.desc || index + 1}`);
    selectLabel.appendChild(selectCb);
    selectLabel.addEventListener("click", (e) => e.stopPropagation());
    selectCb.addEventListener("click", (e) => {
      toggleHomeSelection(index, selectCb.checked, e.shiftKey);
    });
    coverWrap.appendChild(selectLabel);
    card.classList.toggle("is-selected", selectCb.checked);

    const body = document.createElement("div");
    body.className = "work-card-body";

    const title = document.createElement("h3");
    title.className = "work-card-title";
    title.textContent = work.title || work.desc || "无标题作品";

    const foot = document.createElement("div");
    foot.className = "work-card-foot";
    const dateSpan = document.createElement("span");
    dateSpan.textContent = (work.publish_time || "").slice(0, 10);
    const metricsSpan = document.createElement("span");
    const metricParts = [];
    const plays = formatCount(work?.extra?.statistics?.play_count);
    if (plays !== null) metricParts.push(`▶ ${plays}`);
    const digg = formatCount(work?.extra?.statistics?.digg_count);
    if (digg !== null) metricParts.push(`♥ ${digg}`);
    metricsSpan.textContent = metricParts.join(" · ");
    foot.append(dateSpan, metricsSpan);

    body.append(title, foot);
    card.append(coverWrap, body);

    card.addEventListener("click", () => {
      openWorkDetailModal(work, {
        platform: "douyin",
        rawResponse: { code: 200, msg: "解析成功", data: work },
      });
    });

    return card;
  }

  // ---------- Douyin home multi-select & bulk download ----------
  function toggleHomeSelection(index, checked, rangeMode = false) {
    const last = homeState.lastToggledIndex;
    if (rangeMode && last >= 0 && last !== index) {
      const [from, to] = last < index ? [last, index] : [index, last];
      for (let i = from; i <= to; i++) {
        if (checked) homeState.selected.add(i);
        else homeState.selected.delete(i);
      }
    } else if (checked) {
      homeState.selected.add(index);
    } else {
      homeState.selected.delete(index);
    }
    homeState.lastToggledIndex = index;
    syncHomeSelectionUI();
  }

  function getSelectedHomeWorks() {
    return [...homeState.selected]
      .sort((a, b) => a - b)
      .map((i) => homeState.loadedItems[i])
      .filter(Boolean);
  }

  // Same-origin proxy download hrefs for every media file of a work: video, gallery images, live photo pairs.
  function collectWorkDownloadHrefs(work) {
    const hrefs = [];
    const add = (url, mediaType) => {
      if (isSafeHttpUrl(url)) {
        hrefs.push(buildProxyUrl(url, { platform: "douyin", mediaType, download: true }));
      }
    };
    add(work?.url, "video");
    if (Array.isArray(work?.images)) {
      for (const img of work.images) add(img, "image");
    }
    if (Array.isArray(work?.live_photo)) {
      for (const lp of work.live_photo) {
        add(lp?.image, "image");
        add(lp?.video, "video");
      }
    }
    return hrefs;
  }

  function collectSelectedDownloadHrefs() {
    const works = getSelectedHomeWorks();
    return { works, hrefs: [...new Set(works.flatMap(collectWorkDownloadHrefs))] };
  }

  function syncHomeSelectionUI() {
    const total = homeState.loadedItems.length;
    const count = homeState.selected.size;

    dyHomeGrid.querySelectorAll(".work-card[data-index]").forEach((card) => {
      const on = homeState.selected.has(Number(card.dataset.index));
      card.classList.toggle("is-selected", on);
      const cb = card.querySelector(".work-select input");
      if (cb) cb.checked = on;
    });
    dyHomeGrid.classList.toggle("has-selection", count > 0);

    if (dyHomeSelectAll) {
      dyHomeSelectAll.checked = total > 0 && count === total;
      dyHomeSelectAll.indeterminate = count > 0 && count < total;
    }
    if (dyHomeSelectCount) {
      dyHomeSelectCount.textContent = `已选 ${count} / ${total} 个作品`;
    }
    const { hrefs } = collectSelectedDownloadHrefs();
    if (dyHomeDownloadLabel) {
      dyHomeDownloadLabel.textContent = count > 0 ? `下载所选（${hrefs.length} 个文件）` : "下载所选";
    }
    if (btnDyHomeDownloadSelected) btnDyHomeDownloadSelected.disabled = count === 0;
    if (btnDyHomeCopySelected) btnDyHomeCopySelected.disabled = count === 0;
    if (btnDyHomeClearSelection) btnDyHomeClearSelection.hidden = count === 0;
    dyHomeSelectBar?.classList.toggle("is-active", count > 0);
  }

  dyHomeSelectAll?.addEventListener("change", () => {
    homeState.selected = dyHomeSelectAll.checked
      ? new Set(homeState.loadedItems.map((_, i) => i))
      : new Set();
    homeState.lastToggledIndex = -1;
    syncHomeSelectionUI();
  });

  btnDyHomeClearSelection?.addEventListener("click", () => {
    homeState.selected = new Set();
    homeState.lastToggledIndex = -1;
    syncHomeSelectionUI();
  });

  btnDyHomeCopySelected?.addEventListener("click", async () => {
    const urls = [...new Set(getSelectedHomeWorks().flatMap(collectDirectUrlsFromMedia))];
    if (!urls.length) {
      showToast("所选作品没有可复制的媒体直链", "info");
      return;
    }
    const ok = await copyTextToClipboard(urls.join("\n"));
    showToast(ok ? `已复制所选作品 ${urls.length} 条媒体直链` : "复制失败", ok ? "success" : "error");
  });

  btnDyHomeDownloadSelected?.addEventListener("click", () => {
    const { works, hrefs } = collectSelectedDownloadHrefs();
    if (!works.length) {
      showToast("请先勾选需要下载的作品", "info");
      return;
    }
    if (!hrefs.length) {
      showToast("所选作品没有可下载的媒体文件", "info");
      return;
    }
    const etaSec = Math.ceil((hrefs.length * DOWNLOAD_STAGGER_MS) / 1000);
    if (
      hrefs.length > DOWNLOAD_CONFIRM_THRESHOLD &&
      !window.confirm(`即将依次下载 ${works.length} 个作品共 ${hrefs.length} 个文件（约 ${etaSec} 秒内触发完毕），确定继续？`)
    ) {
      return;
    }
    triggerStaggeredDownloads(hrefs, DOWNLOAD_STAGGER_MS);
    showToast(
      `已开始下载 ${works.length} 个作品共 ${hrefs.length} 个文件；如浏览器询问“下载多个文件”，请选择允许`,
      "success"
    );
    // Prevent re-triggering the same queue while it is still being dispatched
    btnDyHomeDownloadSelected.disabled = true;
    setTimeout(() => {
      btnDyHomeDownloadSelected.disabled = homeState.selected.size === 0;
    }, hrefs.length * DOWNLOAD_STAGGER_MS + 400);
  });

  btnDyHomeSelf?.addEventListener("click", () => {
    if (dyHomeInput) dyHomeInput.value = "self";
    fetchDouyinHomePage(false);
  });
  btnSubmitDyHome?.addEventListener("click", () => fetchDouyinHomePage(false));
  btnDyHomeLoadMore?.addEventListener("click", () => fetchDouyinHomePage(true));
  dyHomeInput?.addEventListener("keydown", (e) => {
    if (e.key === "Enter") {
      e.preventDefault();
      fetchDouyinHomePage(false);
    }
  });
}

export function openDetailModalWithMedia(media, options = {}) {
  const modal = document.getElementById("detailModal");
  const body = document.getElementById("detailModalBody");
  const titleEl = document.getElementById("detailModalTitle");
  if (!modal || !body) return;

  if (titleEl) {
    titleEl.textContent = media?.title ? media.title.slice(0, 48) : "作品详情与无水印下载";
  }
  body.replaceChildren(renderMediaResultCard(media, options));
  modal.hidden = false;
}
