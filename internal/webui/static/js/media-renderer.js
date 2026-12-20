// Polymorphic 3.0 MediaData renderer: Video multi-bitrate, NetEase LRC bilingual player,
// High-res image gallery + Lightbox, interactive Live Photo cards, and Comment/Comment-Media tree.

import { buildProxyUrl, isSafeHttpUrl } from "./api.js";
import {
  copyTextToClipboard,
  downloadBlobFile,
  formatCount,
  formatDuration,
  getPlatformLabel,
  showToast,
} from "./platforms.js";
import { createJsonViewerElement } from "./json-viewer.js";

// --- Global Lightbox Controller ---
// Items are `{ image, video }`; a non-empty `video` marks a Live Photo that auto-plays inside the lightbox.
let lightboxState = { items: [], index: 0, platform: "auto", liveOn: true };
let lightboxBound = false;

function normalizeLightboxItem(it) {
  if (typeof it === "string") {
    return isSafeHttpUrl(it) ? { image: it, video: "" } : null;
  }
  if (it && typeof it === "object") {
    const image = isSafeHttpUrl(it.image) ? it.image : "";
    const video = isSafeHttpUrl(it.video) ? it.video : "";
    return image || video ? { image, video } : null;
  }
  return null;
}

function ensureLightboxBindings() {
  if (lightboxBound) return;
  lightboxBound = true;

  const modal = document.getElementById("lightboxModal");
  const closeBtn = document.getElementById("lightboxCloseBtn");
  const prevBtn = document.getElementById("lightboxPrevBtn");
  const nextBtn = document.getElementById("lightboxNextBtn");
  const liveToggle = document.getElementById("lightboxLiveToggle");

  if (!modal) return;

  closeBtn?.addEventListener("click", closeLightbox);
  prevBtn?.addEventListener("click", () => stepLightbox(-1));
  nextBtn?.addEventListener("click", () => stepLightbox(1));
  liveToggle?.addEventListener("click", () => {
    lightboxState.liveOn = !lightboxState.liveOn;
    updateLightboxView();
  });

  modal.addEventListener("click", (e) => {
    if (e.target === modal || e.target.classList.contains("lightbox-stage")) {
      closeLightbox();
    }
  });

  document.addEventListener("keydown", (e) => {
    if (modal.hidden) return;
    if (e.key === "Escape") closeLightbox();
    if (e.key === "ArrowLeft") stepLightbox(-1);
    if (e.key === "ArrowRight") stepLightbox(1);
  });
}

/**
 * Opens the fullscreen viewer.
 * @param {Array<string|{image?: string, video?: string}>} items - image URLs, or Live Photo pairs
 */
export function openLightbox(items, startIndex = 0, platform = "auto") {
  ensureLightboxBindings();
  const valid = (items || []).map(normalizeLightboxItem).filter(Boolean);
  if (!valid.length) return;
  lightboxState = {
    items: valid,
    index: Math.max(0, Math.min(startIndex, valid.length - 1)),
    platform,
    liveOn: true,
  };
  const modal = document.getElementById("lightboxModal");
  if (modal) modal.hidden = false;
  updateLightboxView();
}

function stopLightboxVideo() {
  const video = document.getElementById("lightboxVideo");
  if (!video) return;
  video.pause();
  if (video.dataset.src) {
    video.removeAttribute("src");
    video.dataset.src = "";
    video.load();
  }
}

function closeLightbox() {
  stopLightboxVideo();
  const modal = document.getElementById("lightboxModal");
  if (modal) modal.hidden = true;
}

function stepLightbox(delta) {
  const len = lightboxState.items.length;
  if (len <= 1) return;
  lightboxState.index = (lightboxState.index + delta + len) % len;
  updateLightboxView();
}

function updateLightboxView() {
  const img = document.getElementById("lightboxImg");
  const video = document.getElementById("lightboxVideo");
  const counter = document.getElementById("lightboxCounter");
  const dlBtn = document.getElementById("lightboxDownloadBtn");
  const dlLabel = document.getElementById("lightboxDownloadLabel");
  const videoDlBtn = document.getElementById("lightboxVideoDownloadBtn");
  const liveToggle = document.getElementById("lightboxLiveToggle");
  const liveLabel = document.getElementById("lightboxLiveLabel");
  const prevBtn = document.getElementById("lightboxPrevBtn");
  const nextBtn = document.getElementById("lightboxNextBtn");

  const { platform } = lightboxState;
  const item = lightboxState.items[lightboxState.index];
  if (!item) return;
  const isLive = Boolean(item.video);
  // Video-only pairs always play; pairs with a still image follow the LIVE toggle
  const playLive = isLive && (lightboxState.liveOn || !item.image);

  if (img) {
    if (item.image) {
      img.src = buildProxyUrl(item.image, { platform, mediaType: "image" });
    } else {
      img.removeAttribute("src");
    }
    img.hidden = playLive || !item.image;
  }

  if (video) {
    if (playLive) {
      if (video.dataset.src !== item.video) {
        video.dataset.src = item.video;
        video.src = buildProxyUrl(item.video, { platform, mediaType: "video" });
      }
      if (item.image) {
        video.poster = buildProxyUrl(item.image, { platform, mediaType: "image" });
      } else {
        video.removeAttribute("poster");
      }
      video.hidden = false;
      video.muted = false;
      // Opened by a user click, so audible autoplay is usually allowed; fall back to muted if blocked
      video.play().catch(() => {
        video.muted = true;
        video.play().catch(() => {});
      });
    } else {
      video.hidden = true;
      stopLightboxVideo();
    }
  }

  if (counter) {
    counter.textContent = `${lightboxState.index + 1} / ${lightboxState.items.length}`;
  }
  if (dlBtn) {
    dlBtn.hidden = !item.image;
    if (item.image) {
      dlBtn.href = buildProxyUrl(item.image, { platform, mediaType: "image", download: true });
    }
    // For Live Photos the video download is the primary action
    dlBtn.classList.toggle("btn-primary", !isLive);
    dlBtn.classList.toggle("btn-ghost-light", isLive);
  }
  if (dlLabel) {
    dlLabel.textContent = isLive ? "下载静态图" : "下载无水印原图";
  }
  if (dlBtn) {
    // Keeps an accessible name when the text label is hidden on narrow screens
    dlBtn.title = isLive ? "下载静态图" : "下载无水印原图";
    dlBtn.setAttribute("aria-label", dlBtn.title);
  }
  if (videoDlBtn) {
    videoDlBtn.hidden = !isLive;
    if (isLive) {
      videoDlBtn.href = buildProxyUrl(item.video, { platform, mediaType: "video", download: true });
    }
  }
  if (liveToggle) {
    liveToggle.hidden = !(isLive && item.image);
    liveToggle.classList.toggle("is-on", playLive);
    liveToggle.setAttribute("aria-pressed", String(playLive));
  }
  if (liveLabel) {
    liveLabel.textContent = playLive ? "LIVE 播放中" : "静态图 · 点击播放 LIVE";
  }
  const multi = lightboxState.items.length > 1;
  if (prevBtn) prevBtn.hidden = !multi;
  if (nextBtn) nextBtn.hidden = !multi;
}

// --- LRC Bilingual Parser ---
function parseBilingualLyrics(lrcText, tlyricText) {
  const timeRegex = /\[(\d{1,3}):(\d{2})(?:\.(\d{1,3}))?\]/g;

  const parseLines = (raw) => {
    const map = new Map();
    if (typeof raw !== "string" || !raw.trim()) return map;
    for (const row of raw.split(/\r?\n/)) {
      const times = [];
      let m;
      timeRegex.lastIndex = 0;
      while ((m = timeRegex.exec(row)) !== null) {
        const mins = Number(m[1]);
        const secs = Number(m[2]);
        const frac = m[3] ? Number(m[3].padEnd(3, "0")) / 1000 : 0;
        times.push(Math.round((mins * 60 + secs + frac) * 100) / 100);
      }
      const content = row.replace(timeRegex, "").trim();
      if (!times.length || !content) continue;
      for (const t of times) {
        const key = t.toFixed(2);
        map.set(key, { time: t, text: content });
      }
    }
    return map;
  };

  const mainMap = parseLines(lrcText);
  const transMap = parseLines(tlyricText);

  const merged = [];
  for (const [key, item] of mainMap.entries()) {
    const trans = transMap.get(key)?.text || "";
    merged.push({ time: item.time, text: item.text, trans });
  }
  merged.sort((a, b) => a.time - b.time);
  return merged;
}

/** Triggers browser downloads for same-origin proxy hrefs one by one to avoid being collapsed by the browser. */
export function triggerStaggeredDownloads(urls, intervalMs = 280) {
  urls.forEach((href, idx) => {
    setTimeout(() => {
      const a = document.createElement("a");
      a.href = href;
      a.download = "";
      a.rel = "noopener";
      document.body.appendChild(a);
      a.click();
      a.remove();
    }, idx * intervalMs);
  });
}

function isNeteaseMusicPayload(media, platform) {
  if (platform === "netease") return true;
  const ex = media?.extra;
  if (!ex || typeof ex !== "object") return false;
  return typeof ex.level === "string" && (typeof ex.lyric === "string" || typeof ex.album === "string");
}

/**
 * Renders a complete 3.0 MediaData card element.
 * @param {object} media - Normalized 3.0 MediaData object (`resp.data`)
 * @param {object} options - `{ rawResponse, platform, onReparseWithParams, onNavigateTab }`
 */
export function renderMediaResultCard(media, options = {}) {
  const platform = options.platform || "auto";
  const extra = media?.extra && typeof media.extra === "object" ? media.extra : {};
  const isMusicWork = isNeteaseMusicPayload(media, platform);

  const card = document.createElement("article");
  card.className = "card media-result-card";

  // 1. Header: Author + Metadata + JSON toggle
  const header = document.createElement("div");
  header.className = "media-header";

  const authorRow = document.createElement("div");
  authorRow.className = "author-row";

  const authorName = media?.author?.name || (isMusicWork ? media?.music?.author : "") || "未知作者";
  const avatarUrl = media?.author?.avatar || "";

  if (isSafeHttpUrl(avatarUrl)) {
    const avatarImg = document.createElement("img");
    avatarImg.className = "author-avatar";
    avatarImg.alt = authorName;
    avatarImg.loading = "lazy";
    avatarImg.src = buildProxyUrl(avatarUrl, { platform, mediaType: "image" });
    avatarImg.addEventListener("error", () => {
      const fb = document.createElement("div");
      fb.className = "author-fallback";
      fb.textContent = authorName.slice(0, 1).toUpperCase();
      avatarImg.replaceWith(fb);
    });
    authorRow.appendChild(avatarImg);
  } else {
    const fb = document.createElement("div");
    fb.className = "author-fallback";
    fb.textContent = authorName.slice(0, 1).toUpperCase();
    authorRow.appendChild(fb);
  }

  const authorMeta = document.createElement("div");
  authorMeta.className = "author-meta";
  const h2 = document.createElement("h2");
  h2.textContent = authorName;

  const subRow = document.createElement("div");
  subRow.className = "author-sub";

  const typeBadge = document.createElement("span");
  typeBadge.className = "badge badge-accent";
  if (isMusicWork) {
    typeBadge.textContent = `音乐 · ${extra.level_label || extra.level || "高音质"}`;
  } else if (media.type === "live") {
    typeBadge.textContent = `实况 Live Photo (${(media.live_photo || []).length})`;
  } else if (media.type === "image") {
    typeBadge.textContent = `无水印图集 (${(media.images || []).length})`;
  } else {
    typeBadge.textContent = `无水印视频${media.quality ? ` · ${media.quality}` : ""}`;
  }
  subRow.appendChild(typeBadge);

  if (platform && platform !== "auto") {
    const platSpan = document.createElement("span");
    platSpan.textContent = getPlatformLabel(platform);
    subRow.appendChild(platSpan);
  }

  if (media.publish_time) {
    const timeSpan = document.createElement("span");
    timeSpan.textContent = `发布于 ${media.publish_time}`;
    subRow.appendChild(timeSpan);
  }

  if (media?.author?.id) {
    const idSpan = document.createElement("span");
    idSpan.textContent = `ID: ${media.author.id}`;
    subRow.appendChild(idSpan);
  }

  authorMeta.append(h2, subRow);
  authorRow.appendChild(authorMeta);

  const headerActions = document.createElement("div");
  headerActions.className = "media-header-actions";

  let jsonPanelEl = null;
  if (options.rawResponse) {
    const btnToggleJson = document.createElement("button");
    btnToggleJson.type = "button";
    btnToggleJson.className = "btn btn-subtle btn-sm";
    btnToggleJson.textContent = "查看 3.0 原始 JSON";
    btnToggleJson.addEventListener("click", () => {
      if (!jsonPanelEl) {
        jsonPanelEl = createJsonViewerElement(options.rawResponse);
        card.appendChild(jsonPanelEl);
        btnToggleJson.textContent = "收起 3.0 原始 JSON";
      } else {
        jsonPanelEl.hidden = !jsonPanelEl.hidden;
        btnToggleJson.textContent = jsonPanelEl.hidden ? "查看 3.0 原始 JSON" : "收起 3.0 原始 JSON";
      }
    });
    headerActions.appendChild(btnToggleJson);
  }

  header.append(authorRow, headerActions);
  card.appendChild(header);

  // 2. Title, Description & Copywriting Tags
  if (media.title || media.desc) {
    const copyBox = document.createElement("div");
    copyBox.className = "work-copy-box";

    if (media.title) {
      const titleEl = document.createElement("h3");
      titleEl.className = "work-title";
      titleEl.textContent = media.title;
      copyBox.appendChild(titleEl);
    }

    if (media.desc && media.desc !== media.title) {
      const descEl = document.createElement("p");
      descEl.className = "work-desc";
      descEl.textContent = media.desc;
      copyBox.appendChild(descEl);
    }

    const tags = Array.isArray(extra?.copywriting?.tags) ? extra.copywriting.tags : [];
    if (tags.length > 0) {
      const tagWrap = document.createElement("div");
      tagWrap.className = "tag-list";
      for (const tag of tags.slice(0, 18)) {
        const span = document.createElement("span");
        span.className = "hashtag";
        span.textContent = String(tag).startsWith("#") ? String(tag) : `#${tag}`;
        tagWrap.appendChild(span);
      }
      copyBox.appendChild(tagWrap);
    }

    const copyBtnRow = document.createElement("div");
    copyBtnRow.style.marginTop = "10px";
    const copyTextBtn = document.createElement("button");
    copyTextBtn.type = "button";
    copyTextBtn.className = "btn btn-ghost btn-xs";
    copyTextBtn.textContent = "复制标题与文案";
    copyTextBtn.addEventListener("click", async () => {
      const combined = [media.title, media.desc !== media.title ? media.desc : ""]
        .filter(Boolean)
        .join("\n\n");
      const ok = await copyTextToClipboard(combined);
      showToast(ok ? "已复制作品文案" : "复制失败", ok ? "success" : "error");
    });
    copyBtnRow.appendChild(copyTextBtn);
    copyBox.appendChild(copyBtnRow);

    card.appendChild(copyBox);
  }

  // 3. Statistics Strip (`extra.statistics`)
  if (extra.statistics && typeof extra.statistics === "object") {
    const statDefs = [
      ["play_count", "播放"],
      ["digg_count", "点赞"],
      ["comment_count", "评论"],
      ["collect_count", "收藏"],
      ["share_count", "分享"],
    ];
    const strip = document.createElement("div");
    strip.className = "stats-strip";
    for (const [key, label] of statDefs) {
      const formatted = formatCount(extra.statistics[key]);
      if (formatted !== null) {
        const item = document.createElement("div");
        item.className = "stat-item";
        const l = document.createElement("span");
        l.className = "stat-label";
        l.textContent = label;
        const v = document.createElement("span");
        v.className = "stat-val";
        v.textContent = formatted;
        item.append(l, v);
        strip.appendChild(item);
      }
    }
    if (strip.childElementCount > 0) {
      card.appendChild(strip);
    }
  }

  // 4A. NetEase Music Studio Renderer
  if (isMusicWork && isSafeHttpUrl(media.url)) {
    card.appendChild(buildMusicStudioSection(media, extra, options));
  }

  // 4B. Video Multi-Quality Player Section
  if (!isMusicWork && isSafeHttpUrl(media.url)) {
    card.appendChild(buildVideoSection(media, extra, platform, options));
  }

  // 4C. Live Photo Gallery Section
  if (Array.isArray(media.live_photo) && media.live_photo.length > 0) {
    card.appendChild(buildLivePhotoSection(media.live_photo, platform));
  }

  // 4D. High-Res Image Gallery Section
  if (Array.isArray(media.images) && media.images.length > 0) {
    card.appendChild(buildImageGallerySection(media.images, platform));
  }

  // 5. Background Music Strip (for video / image / live works carrying BGM)
  if (!isMusicWork && media.music && isSafeHttpUrl(media.music.url)) {
    card.appendChild(buildBgmStrip(media.music, platform));
  }

  // 6. Comments & Comment Media Section (`extra.comments`, `extra.comment_status`, `extra.media_items`)
  if (extra.comment_status || (Array.isArray(extra.comments) && extra.comments.length > 0)) {
    card.appendChild(buildCommentsSection(extra, platform, options));
  }

  return card;
}

function buildVideoSection(media, extra, platform, options) {
  const grid = document.createElement("div");
  grid.className = "video-stage-grid";

  const playerBox = document.createElement("div");
  playerBox.className = "video-player-box";

  const videoEl = document.createElement("video");
  videoEl.controls = true;
  videoEl.playsInline = true;
  videoEl.preload = "metadata";
  if (isSafeHttpUrl(media.cover)) {
    videoEl.poster = buildProxyUrl(media.cover, { platform, mediaType: "image" });
  }
  videoEl.src = buildProxyUrl(media.url, { platform, mediaType: "video" });
  playerBox.appendChild(videoEl);

  const sidePanel = document.createElement("div");
  sidePanel.className = "stream-side-panel";

  // Build deduplicated stream candidates list
  const streams = [];
  const seenUrls = new Set();

  const pushStream = (item, isPrimary = false) => {
    if (!item || !isSafeHttpUrl(item.url) || seenUrls.has(item.url)) return;
    seenUrls.add(item.url);
    streams.push({
      url: item.url,
      label: item.label || item.quality || (isPrimary ? media.quality || "默认最高画质" : "备选流"),
      width: item.width || 0,
      height: item.height || 0,
      codec: item.codec || "",
      format: item.format || "mp4",
      bitRate: item.bit_rate || 0,
      sizeLabel: item.size_label || (isPrimary ? media.size_label : ""),
      isPrimary,
    });
  };

  pushStream({ url: media.url, label: media.quality || "主视频直链 (推荐)" }, true);
  if (Array.isArray(media.video_backup)) {
    for (const bk of media.video_backup) {
      pushStream(bk, false);
    }
  }

  let activeUrl = media.url;

  // Download & Direct Link Box
  const dlBox = document.createElement("div");
  dlBox.className = "side-box";

  const dlTitle = document.createElement("h4");
  dlTitle.className = "side-box-title";
  const durStr = formatDuration(media.duration);
  dlTitle.textContent = `无水印下载${durStr ? ` · 时长 ${durStr}` : ""}`;

  const dlActions = document.createElement("div");
  dlActions.className = "download-actions-col";

  const btnProxyDl = document.createElement("a");
  btnProxyDl.className = "btn btn-primary";
  btnProxyDl.download = "";
  btnProxyDl.textContent = "下载当前画质无水印视频";

  const rowSecondary = document.createElement("div");
  rowSecondary.className = "download-actions-row";

  const btnCopyDirect = document.createElement("button");
  btnCopyDirect.type = "button";
  btnCopyDirect.className = "btn btn-secondary btn-sm";
  btnCopyDirect.style.flex = "1";
  btnCopyDirect.textContent = "复制原始视频直链";
  btnCopyDirect.addEventListener("click", async () => {
    const ok = await copyTextToClipboard(activeUrl);
    showToast(ok ? "已复制当前画质视频直链" : "复制失败", ok ? "success" : "error");
  });

  rowSecondary.appendChild(btnCopyDirect);

  if (isSafeHttpUrl(media.cover)) {
    const btnCoverDl = document.createElement("a");
    btnCoverDl.className = "btn btn-subtle btn-sm";
    btnCoverDl.href = buildProxyUrl(media.cover, { platform, mediaType: "image", download: true });
    btnCoverDl.download = "";
    btnCoverDl.textContent = "下载高清封面";
    rowSecondary.appendChild(btnCoverDl);
  }

  const syncDownloadHref = () => {
    btnProxyDl.href = buildProxyUrl(activeUrl, {
      platform,
      mediaType: "video",
      download: true,
    });
  };
  syncDownloadHref();

  dlActions.append(btnProxyDl, rowSecondary);
  dlBox.append(dlTitle, dlActions);
  sidePanel.appendChild(dlBox);

  // Quality / Stream Switcher Box
  if (streams.length > 0) {
    const qBox = document.createElement("div");
    qBox.className = "side-box";
    const qHead = document.createElement("h4");
    qHead.className = "side-box-title";
    qHead.textContent = `画质与编码流切换 (${streams.length})`;

    const qList = document.createElement("div");
    qList.className = "quality-list";

    streams.forEach((st, idx) => {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = `quality-option${idx === 0 ? " is-active" : ""}`;

      const left = document.createElement("div");
      const main = document.createElement("div");
      main.className = "quality-main";
      main.textContent = st.label;

      const subParts = [];
      if (st.width > 0 && st.height > 0) subParts.push(`${st.width}×${st.height}`);
      if (st.codec) subParts.push(st.codec.toUpperCase());
      if (st.bitRate > 0) subParts.push(`${Math.round(st.bitRate / 1000)} kbps`);
      if (st.sizeLabel) subParts.push(st.sizeLabel);

      const sub = document.createElement("div");
      sub.className = "quality-sub";
      sub.textContent = subParts.join(" · ") || st.format.toUpperCase();
      left.append(main, sub);

      const tag = document.createElement("span");
      tag.className = "badge badge-neutral";
      tag.textContent = st.isPrimary ? "主直链" : `#${idx}`;

      btn.append(left, tag);
      btn.addEventListener("click", () => {
        if (activeUrl === st.url) return;
        activeUrl = st.url;
        qList.querySelectorAll(".quality-option").forEach((el) => el.classList.remove("is-active"));
        btn.classList.add("is-active");
        const prevTime = videoEl.currentTime || 0;
        const wasPaused = videoEl.paused;
        videoEl.src = buildProxyUrl(st.url, { platform, mediaType: "video" });
        videoEl.addEventListener(
          "loadedmetadata",
          () => {
            if (prevTime > 0 && prevTime < videoEl.duration) {
              videoEl.currentTime = prevTime;
            }
            if (!wasPaused) {
              videoEl.play().catch(() => {});
            }
          },
          { once: true }
        );
        syncDownloadHref();
      });

      qList.appendChild(btn);
    });

    qBox.append(qHead, qList);
    sidePanel.appendChild(qBox);
  }

  // Bilibili Multi-Page Episodes (`extra.pages`)
  if (Array.isArray(extra.pages) && extra.pages.length > 1 && typeof options.onReparseWithParams === "function") {
    const epBox = document.createElement("div");
    epBox.className = "side-box";
    const epTitle = document.createElement("h4");
    epTitle.className = "side-box-title";
    epTitle.textContent = `视频分集选集 (共 ${extra.pages.length} P)`;

    const epStrip = document.createElement("div");
    epStrip.className = "episodes-strip";
    const currentPage = Number(extra.page || 1);

    for (const pg of extra.pages) {
      const pNum = Number(pg.page || 1);
      const epBtn = document.createElement("button");
      epBtn.type = "button";
      epBtn.className = `ep-btn${pNum === currentPage ? " is-active" : ""}`;
      epBtn.textContent = `P${pNum} ${pg.part || ""}`.trim();
      epBtn.title = epBtn.textContent;
      epBtn.addEventListener("click", () => {
        options.onReparseWithParams({ p: String(pNum) });
      });
      epStrip.appendChild(epBtn);
    }

    epBox.append(epTitle, epStrip);
    sidePanel.appendChild(epBox);
  }

  grid.append(playerBox, sidePanel);
  return grid;
}

function buildMusicStudioSection(media, extra, options) {
  const studio = document.createElement("div");
  studio.className = "music-studio";

  const leftCol = document.createElement("div");
  leftCol.className = "music-cover-col";

  const coverUrl = media.cover || media?.music?.cover || "";
  if (isSafeHttpUrl(coverUrl)) {
    const vinyl = document.createElement("div");
    vinyl.className = "vinyl-wrap";
    const img = document.createElement("img");
    img.alt = media.title || "专辑封面";
    img.src = buildProxyUrl(coverUrl, { platform: "netease", mediaType: "image" });
    vinyl.appendChild(img);
    leftCol.appendChild(vinyl);
  }

  const metaLine = document.createElement("div");
  metaLine.className = "quality-sub";
  const metaParts = [];
  if (extra.album) metaParts.push(`专辑《${extra.album}》`);
  if (extra.br) metaParts.push(`${Math.round(Number(extra.br) / 1000)} kbps`);
  if (extra.encode_type) metaParts.push(String(extra.encode_type).toUpperCase());
  if (media.size_label) metaParts.push(media.size_label);
  metaLine.textContent = metaParts.join(" · ");
  leftCol.appendChild(metaLine);

  if (extra.is_trial) {
    const trialBadge = document.createElement("span");
    trialBadge.className = "badge badge-warn";
    trialBadge.textContent = "VIP 试听片段（配置网易云 Cookie 可解锁完整无损）";
    leftCol.appendChild(trialBadge);
  }

  const audioEl = document.createElement("audio");
  audioEl.controls = true;
  audioEl.className = "music-audio-el";
  audioEl.src = buildProxyUrl(media.url, { platform: "netease", mediaType: "audio" });
  leftCol.appendChild(audioEl);

  const actionRow = document.createElement("div");
  actionRow.className = "download-actions-row";
  actionRow.style.width = "100%";

  const dlAudioBtn = document.createElement("a");
  dlAudioBtn.className = "btn btn-primary btn-sm";
  dlAudioBtn.style.flex = "1";
  dlAudioBtn.href = buildProxyUrl(media.url, { platform: "netease", mediaType: "audio", download: true });
  dlAudioBtn.download = "";
  dlAudioBtn.textContent = "下载音频文件";

  const copyAudioBtn = document.createElement("button");
  copyAudioBtn.type = "button";
  copyAudioBtn.className = "btn btn-secondary btn-sm";
  copyAudioBtn.textContent = "复制直链";
  copyAudioBtn.addEventListener("click", async () => {
    const ok = await copyTextToClipboard(media.url);
    showToast(ok ? "已复制音频直链" : "复制失败", ok ? "success" : "error");
  });

  actionRow.append(dlAudioBtn, copyAudioBtn);
  leftCol.appendChild(actionRow);

  // Quick level switcher
  if (typeof options.onReparseWithParams === "function") {
    const levelSelect = document.createElement("select");
    levelSelect.className = "select-input select-sm";
    const levels = [
      ["standard", "切换音质: 标准 (standard)"],
      ["exhigh", "切换音质: 极高 (exhigh)"],
      ["lossless", "切换音质: 无损 (lossless)"],
      ["hires", "切换音质: Hi-Res (hires)"],
      ["sky", "切换音质: 沉浸环绕声 (sky)"],
      ["jyeffect", "切换音质: 高清环绕声 (jyeffect)"],
      ["jymaster", "切换音质: 超清母带 (jymaster)"],
    ];
    for (const [val, text] of levels) {
      const opt = document.createElement("option");
      opt.value = val;
      opt.textContent = text;
      if (val === extra.level) opt.selected = true;
      levelSelect.appendChild(opt);
    }
    levelSelect.addEventListener("change", () => {
      options.onReparseWithParams({ level: levelSelect.value });
    });
    leftCol.appendChild(levelSelect);
  }

  // Right Column: Synchronized Bilingual Lyrics
  const lyricsBox = document.createElement("div");
  lyricsBox.className = "lyrics-box";

  const lrcToolbar = document.createElement("div");
  lrcToolbar.className = "lyrics-toolbar";
  const lrcTitle = document.createElement("span");
  lrcTitle.textContent = extra.tlyric ? "双语同步歌词（点击任意歌词跳转播放）" : "同步滚动歌词";

  const lrcBtns = document.createElement("div");
  lrcBtns.className = "download-actions-row";
  if (extra.lyric) {
    const dlLrcBtn = document.createElement("button");
    dlLrcBtn.type = "button";
    dlLrcBtn.className = "btn btn-ghost btn-xs";
    dlLrcBtn.textContent = "下载 .lrc 歌词";
    dlLrcBtn.addEventListener("click", () => {
      const safeTitle = (media.title || "lyrics").replace(/[\\/:*?"<>|]/g, "_");
      downloadBlobFile(extra.lyric, `${safeTitle}.lrc`, "text/plain;charset=utf-8");
    });
    lrcBtns.appendChild(dlLrcBtn);
  }
  lrcToolbar.append(lrcTitle, lrcBtns);

  const lrcScroll = document.createElement("div");
  lrcScroll.className = "lyrics-scroll";

  const parsedLines = parseBilingualLyrics(extra.lyric, extra.tlyric);
  if (parsedLines.length === 0) {
    const emptyLrc = document.createElement("p");
    emptyLrc.style.color = "var(--text-muted)";
    emptyLrc.style.textAlign = "center";
    emptyLrc.style.marginTop = "90px";
    emptyLrc.textContent = extra.lyric ? extra.lyric : "纯音乐或暂无滚动歌词";
    lrcScroll.appendChild(emptyLrc);
  } else {
    const lineEls = parsedLines.map((item) => {
      const row = document.createElement("div");
      row.className = "lyric-line";
      row.textContent = item.text;
      if (item.trans) {
        const transSpan = document.createElement("span");
        transSpan.className = "lyric-trans";
        transSpan.textContent = item.trans;
        row.appendChild(transSpan);
      }
      row.addEventListener("click", () => {
        audioEl.currentTime = item.time;
        audioEl.play().catch(() => {});
      });
      lrcScroll.appendChild(row);
      return row;
    });

    let activeIdx = -1;
    audioEl.addEventListener("timeupdate", () => {
      const t = audioEl.currentTime;
      let idx = -1;
      for (let i = 0; i < parsedLines.length; i++) {
        if (t + 0.15 >= parsedLines[i].time) {
          idx = i;
        } else {
          break;
        }
      }
      if (idx !== activeIdx) {
        if (activeIdx >= 0 && lineEls[activeIdx]) {
          lineEls[activeIdx].classList.remove("is-current");
        }
        activeIdx = idx;
        if (activeIdx >= 0 && lineEls[activeIdx]) {
          const el = lineEls[activeIdx];
          el.classList.add("is-current");
          const targetTop = el.offsetTop - lrcScroll.clientHeight / 2 + el.clientHeight / 2;
          lrcScroll.scrollTo({ top: Math.max(0, targetTop), behavior: "smooth" });
        }
      }
    });
  }

  lyricsBox.append(lrcToolbar, lrcScroll);
  studio.append(leftCol, lyricsBox);
  return studio;
}

function buildImageGallerySection(images, platform) {
  const validImages = images.filter(isSafeHttpUrl);
  const wrap = document.createElement("div");

  const toolbar = document.createElement("div");
  toolbar.className = "gallery-toolbar";

  const title = document.createElement("strong");
  title.textContent = `无水印原图图集（共 ${validImages.length} 张，点击图片可全屏放大）`;

  const actions = document.createElement("div");
  actions.className = "download-actions-row";

  const btnDlAll = document.createElement("button");
  btnDlAll.type = "button";
  btnDlAll.className = "btn btn-primary btn-sm";
  btnDlAll.textContent = `批量下载全部 (${validImages.length})`;
  btnDlAll.addEventListener("click", () => {
    const dlHrefs = validImages.map((u) => buildProxyUrl(u, { platform, mediaType: "image", download: true }));
    triggerStaggeredDownloads(dlHrefs);
    showToast(`已触发 ${dlHrefs.length} 张无水印原图下载`, "info");
  });

  const btnCopyAll = document.createElement("button");
  btnCopyAll.type = "button";
  btnCopyAll.className = "btn btn-secondary btn-sm";
  btnCopyAll.textContent = "复制全部原图直链";
  btnCopyAll.addEventListener("click", async () => {
    const ok = await copyTextToClipboard(validImages.join("\n"));
    showToast(ok ? `已复制 ${validImages.length} 条原图直链` : "复制失败", ok ? "success" : "error");
  });

  actions.append(btnCopyAll, btnDlAll);
  toolbar.append(title, actions);

  const grid = document.createElement("div");
  grid.className = "gallery-grid";

  validImages.forEach((imgUrl, idx) => {
    const item = document.createElement("div");
    item.className = "gallery-item";

    const thumbWrap = document.createElement("div");
    thumbWrap.className = "gallery-thumb-wrap";
    thumbWrap.addEventListener("click", () => openLightbox(validImages, idx, platform));

    const badge = document.createElement("span");
    badge.className = "index-badge";
    badge.textContent = `#${idx + 1}`;

    const img = document.createElement("img");
    img.loading = "lazy";
    img.alt = `图集第 ${idx + 1} 张`;
    img.src = buildProxyUrl(imgUrl, { platform, mediaType: "image" });

    thumbWrap.append(badge, img);

    const foot = document.createElement("div");
    foot.className = "gallery-item-actions";

    const dlBtn = document.createElement("a");
    dlBtn.className = "btn btn-subtle btn-xs";
    dlBtn.style.flex = "1";
    dlBtn.href = buildProxyUrl(imgUrl, { platform, mediaType: "image", download: true });
    dlBtn.download = "";
    dlBtn.textContent = "下载原图";

    const copyBtn = document.createElement("button");
    copyBtn.type = "button";
    copyBtn.className = "btn btn-ghost btn-xs";
    copyBtn.textContent = "直链";
    copyBtn.addEventListener("click", async () => {
      const ok = await copyTextToClipboard(imgUrl);
      showToast(ok ? `已复制第 ${idx + 1} 张原图直链` : "复制失败", ok ? "success" : "error");
    });

    foot.append(dlBtn, copyBtn);
    item.append(thumbWrap, foot);
    grid.appendChild(item);
  });

  wrap.append(toolbar, grid);
  return wrap;
}

function buildLivePhotoSection(liveList, platform) {
  const validItems = liveList.filter((it) => it && (isSafeHttpUrl(it.image) || isSafeHttpUrl(it.video)));
  const wrap = document.createElement("div");

  const toolbar = document.createElement("div");
  toolbar.className = "gallery-toolbar";

  const title = document.createElement("strong");
  title.textContent = `实况 Live Photo（共 ${validItems.length} 组 · 悬停预览动态实况，点击放大播放）`;

  const actions = document.createElement("div");
  actions.className = "download-actions-row";

  const btnDlAllLive = document.createElement("button");
  btnDlAllLive.type = "button";
  btnDlAllLive.className = "btn btn-primary btn-sm";
  btnDlAllLive.textContent = "批量下载全部实况视频+原图";
  btnDlAllLive.addEventListener("click", () => {
    const hrefs = [];
    for (const pair of validItems) {
      if (isSafeHttpUrl(pair.image)) {
        hrefs.push(buildProxyUrl(pair.image, { platform, mediaType: "image", download: true }));
      }
      if (isSafeHttpUrl(pair.video)) {
        hrefs.push(buildProxyUrl(pair.video, { platform, mediaType: "video", download: true }));
      }
    }
    triggerStaggeredDownloads(hrefs);
    showToast(`已触发 ${hrefs.length} 个实况媒体文件下载`, "info");
  });

  actions.appendChild(btnDlAllLive);
  toolbar.append(title, actions);

  const grid = document.createElement("div");
  grid.className = "gallery-grid";

  // Lightbox receives full image+video pairs so the enlarged view plays the Live Photo
  const lightboxItems = validItems.map((it) => ({ image: it.image, video: it.video }));

  validItems.forEach((pair, idx) => {
    const cardEl = document.createElement("div");
    cardEl.className = "gallery-item";

    const thumbWrap = document.createElement("div");
    thumbWrap.className = "gallery-thumb-wrap";
    thumbWrap.title = "点击放大播放实况";

    const liveBadge = document.createElement("button");
    liveBadge.type = "button";
    liveBadge.className = "live-badge";
    liveBadge.textContent = "◉ LIVE";

    const idxBadge = document.createElement("span");
    idxBadge.className = "index-badge";
    idxBadge.textContent = `#${idx + 1}`;

    if (isSafeHttpUrl(pair.image)) {
      const img = document.createElement("img");
      img.loading = "lazy";
      img.alt = `实况封面 #${idx + 1}`;
      img.src = buildProxyUrl(pair.image, { platform, mediaType: "image" });
      thumbWrap.appendChild(img);
    }

    let stopLive = () => {};
    let vidEl = null;
    if (isSafeHttpUrl(pair.video)) {
      vidEl = document.createElement("video");
      vidEl.muted = false;
      vidEl.loop = true;
      vidEl.playsInline = true;
      vidEl.preload = "none";
      thumbWrap.appendChild(vidEl);

      const startLive = () => {
        if (!vidEl.src) {
          vidEl.src = buildProxyUrl(pair.video, { platform, mediaType: "video" });
        }
        cardEl.classList.add("is-playing-live");
        vidEl.currentTime = 0;
        vidEl.play().catch(() => {
          vidEl.muted = true;
          vidEl.play().catch(() => {});
        });
      };

      stopLive = () => {
        cardEl.classList.remove("is-playing-live");
        vidEl.pause();
      };

      cardEl.addEventListener("mouseenter", startLive);
      cardEl.addEventListener("mouseleave", stopLive);
      liveBadge.addEventListener("click", (e) => {
        e.stopPropagation();
        if (cardEl.classList.contains("is-playing-live")) {
          stopLive();
        } else {
          startLive();
        }
      });
    }

    thumbWrap.append(liveBadge, idxBadge);
    thumbWrap.addEventListener("click", () => {
      // Stop the hover preview so its audio does not overlap the lightbox playback
      stopLive();
      openLightbox(lightboxItems, idx, platform);
    });

    const foot = document.createElement("div");
    foot.className = "gallery-item-actions";

    if (isSafeHttpUrl(pair.image)) {
      const dlImg = document.createElement("a");
      dlImg.className = "btn btn-subtle btn-xs";
      dlImg.style.flex = "1";
      dlImg.href = buildProxyUrl(pair.image, { platform, mediaType: "image", download: true });
      dlImg.download = "";
      dlImg.textContent = "静态图";
      foot.appendChild(dlImg);
    }

    if (isSafeHttpUrl(pair.video)) {
      const dlVid = document.createElement("a");
      dlVid.className = "btn btn-primary btn-xs";
      dlVid.style.flex = "1";
      dlVid.href = buildProxyUrl(pair.video, { platform, mediaType: "video", download: true });
      dlVid.download = "";
      dlVid.textContent = "实况视频";
      foot.appendChild(dlVid);
    }

    cardEl.append(thumbWrap, foot);
    grid.appendChild(cardEl);
  });

  wrap.append(toolbar, grid);
  return wrap;
}

function buildBgmStrip(music, platform) {
  const bar = document.createElement("div");
  bar.className = "bgm-bar";

  const info = document.createElement("div");
  info.className = "bgm-info";
  const label = document.createElement("span");
  label.className = "badge badge-neutral";
  label.textContent = "原声配乐";

  const name = document.createElement("span");
  name.textContent = [music.title, music.author].filter(Boolean).join(" - ") || "作品背景音频";
  info.append(label, name);

  const controls = document.createElement("div");
  controls.className = "download-actions-row";
  controls.style.alignItems = "center";

  const audio = document.createElement("audio");
  audio.controls = true;
  audio.preload = "none";
  audio.src = buildProxyUrl(music.url, { platform, mediaType: "audio" });

  const dl = document.createElement("a");
  dl.className = "btn btn-subtle btn-xs";
  dl.href = buildProxyUrl(music.url, { platform, mediaType: "audio", download: true });
  dl.download = "";
  dl.textContent = "下载配乐";

  controls.append(audio, dl);
  bar.append(info, controls);
  return bar;
}

function buildCommentsSection(extra, platform, options) {
  const section = document.createElement("section");
  section.className = "comments-section";

  const status = extra.comment_status || {};
  const comments = Array.isArray(extra.comments) ? extra.comments : [];
  const mediaItems = Array.isArray(extra.media_items) ? extra.media_items : [];

  const mediaById = new Map();
  for (const mi of mediaItems) {
    if (mi && mi.id) {
      mediaById.set(mi.id, mi);
    }
  }

  const head = document.createElement("div");
  head.className = "comments-head";

  const titleWrap = document.createElement("div");
  const title = document.createElement("strong");
  title.textContent = `评论与评论区媒体 (${comments.length} 条一级评论`;
  const mediaSummary = [];
  if (status.picture_count) mediaSummary.push(`${status.picture_count} 张评论图`);
  if (status.live_photo_count) mediaSummary.push(`${status.live_photo_count} 组评论实况`);
  title.textContent += mediaSummary.length ? ` · ${mediaSummary.join(" / ")})` : ")";
  titleWrap.appendChild(title);

  if (status.source) {
    const srcTag = document.createElement("span");
    srcTag.className = "badge badge-neutral";
    srcTag.style.marginLeft = "8px";
    srcTag.textContent = `来源: ${status.source}`;
    titleWrap.appendChild(srcTag);
  }

  const filterLabel = document.createElement("label");
  filterLabel.className = "checkbox-pill";
  filterLabel.style.height = "32px";
  const filterCheckbox = document.createElement("input");
  filterCheckbox.type = "checkbox";
  const filterSpan = document.createElement("span");
  filterSpan.textContent = "仅看带图 / 实况评论";
  filterLabel.append(filterCheckbox, filterSpan);

  head.append(titleWrap, filterLabel);
  section.appendChild(head);

  if (status.error_reason) {
    const warn = document.createElement("div");
    warn.className = "alert-banner alert-warn";
    const text = document.createElement("span");
    text.textContent = `评论提取提示：${status.error_reason}`;
    warn.appendChild(text);

    if (typeof options.onNavigateTab === "function") {
      const btnAuth = document.createElement("button");
      btnAuth.type = "button";
      btnAuth.className = "btn btn-primary btn-xs";
      btnAuth.textContent = "前往扫码登录";
      btnAuth.addEventListener("click", () => options.onNavigateTab("auth"));
      warn.appendChild(btnAuth);
    }
    section.appendChild(warn);
  }

  const listEl = document.createElement("div");
  listEl.className = "comment-list";

  const commentHasMedia = (c) => {
    if (Array.isArray(c.media_ids) && c.media_ids.some((id) => mediaById.has(id))) return true;
    if (Array.isArray(c.sub_comments)) {
      return c.sub_comments.some((sub) => Array.isArray(sub.media_ids) && sub.media_ids.some((id) => mediaById.has(id)));
    }
    return false;
  };

  const renderSingleComment = (cmt, isSub = false) => {
    const card = document.createElement("div");
    card.className = "comment-card";
    if (isSub) {
      card.style.padding = "9px 12px";
    }

    const top = document.createElement("div");
    top.className = "comment-top";

    const userBox = document.createElement("div");
    userBox.className = "comment-user";
    if (isSafeHttpUrl(cmt.avatar)) {
      const av = document.createElement("img");
      av.className = "comment-avatar";
      av.loading = "lazy";
      av.alt = "";
      av.src = buildProxyUrl(cmt.avatar, { platform, mediaType: "image" });
      userBox.appendChild(av);
    }
    const uName = document.createElement("span");
    uName.textContent = cmt.user_name || "匿名用户";
    userBox.appendChild(uName);

    const meta = document.createElement("span");
    meta.className = "comment-meta";
    const metaParts = [];
    if (cmt.ip_location) metaParts.push(cmt.ip_location);
    if (cmt.publish_time) metaParts.push(cmt.publish_time);
    if (cmt.like_count) metaParts.push(`👍 ${formatCount(cmt.like_count)}`);
    meta.textContent = metaParts.join(" · ");

    top.append(userBox, meta);

    const body = document.createElement("p");
    body.className = "comment-body";
    body.textContent = cmt.content || "";

    card.append(top, body);

    if (Array.isArray(cmt.media_ids) && cmt.media_ids.length > 0) {
      const mediaRow = document.createElement("div");
      mediaRow.className = "comment-media-row";

      for (const mid of cmt.media_ids) {
        const mi = mediaById.get(mid);
        if (!mi) continue;
        const imgUrl = mi.original_url || mi.preview_url || mi.image_candidates?.[0]?.url || "";
        const vidUrl = mi.video_candidates?.[0]?.url || "";

        const box = document.createElement("div");
        box.className = "comment-media-thumb";

        if (isSafeHttpUrl(imgUrl)) {
          const img = document.createElement("img");
          img.loading = "lazy";
          img.alt = "评论配图";
          img.src = buildProxyUrl(imgUrl, { platform, mediaType: "image" });
          img.style.cursor = "zoom-in";
          img.addEventListener("click", () =>
            openLightbox([{ image: imgUrl, video: isSafeHttpUrl(vidUrl) ? vidUrl : "" }], 0, platform)
          );
          box.appendChild(img);
        }

        if (isSafeHttpUrl(vidUrl)) {
          const badge = document.createElement("a");
          badge.className = "live-badge";
          badge.href = buildProxyUrl(vidUrl, { platform, mediaType: "video", download: true });
          badge.download = "";
          badge.title = "点击下载评论实况动态视频";
          badge.textContent = "LIVE ↓";
          box.appendChild(badge);
        }

        mediaRow.appendChild(box);
      }

      if (mediaRow.childElementCount > 0) {
        card.appendChild(mediaRow);
      }
    }

    if (!isSub && Array.isArray(cmt.sub_comments) && cmt.sub_comments.length > 0) {
      const subWrap = document.createElement("div");
      subWrap.className = "sub-comments";
      for (const sub of cmt.sub_comments) {
        subWrap.appendChild(renderSingleComment(sub, true));
      }
      card.appendChild(subWrap);
    }

    return card;
  };

  const renderFiltered = () => {
    listEl.replaceChildren();
    const onlyMedia = filterCheckbox.checked;
    const filtered = onlyMedia ? comments.filter(commentHasMedia) : comments;
    if (filtered.length === 0) {
      const empty = document.createElement("p");
      empty.style.color = "var(--text-muted)";
      empty.textContent = onlyMedia ? "当前评论列表中暂无带图片或实况的评论" : "暂无评论数据";
      listEl.appendChild(empty);
      return;
    }
    for (const c of filtered) {
      listEl.appendChild(renderSingleComment(c, false));
    }
  };

  filterCheckbox.addEventListener("change", renderFiltered);
  renderFiltered();
  section.appendChild(listEl);
  return section;
}
