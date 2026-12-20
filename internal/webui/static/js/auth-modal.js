// Douyin & Xiaohongshu/RedNote Web QR-Code login and persisted session manager (/api/v1/auth/{platform}/*).

import { apiRequest, buildAuthImageUrl } from "./api.js";
import { showToast } from "./platforms.js";

const POLL_INTERVAL_MS = 2200;

export function initAuthController() {
  const platforms = {
    douyin: {
      name: "抖音",
      badgeEl: document.getElementById("dySessionBadge"),
      bodyEl: document.getElementById("dySessionBody"),
      qrStageEl: document.getElementById("dyQRStage"),
      qrImgEl: document.getElementById("dyQRImg"),
      qrOverlayEl: document.getElementById("dyQROverlay"),
      qrStatusEl: document.getElementById("dyQRStatusText"),
      createBtn: document.getElementById("btnDyCreateQR"),
      logoutBtn: document.getElementById("btnDyLogout"),
      siteSelect: null,
      pollTimer: null,
      activeSessionId: "",
      loggedIn: false,
    },
    xiaohongshu: {
      name: "小红书 / RedNote",
      badgeEl: document.getElementById("xhsSessionBadge"),
      bodyEl: document.getElementById("xhsSessionBody"),
      qrStageEl: document.getElementById("xhsQRStage"),
      qrImgEl: document.getElementById("xhsQRImg"),
      qrOverlayEl: document.getElementById("xhsQROverlay"),
      qrStatusEl: document.getElementById("xhsQRStatusText"),
      createBtn: document.getElementById("btnXhsCreateQR"),
      logoutBtn: document.getElementById("btnXhsLogout"),
      siteSelect: document.getElementById("xhsAuthSite"),
      pollTimer: null,
      activeSessionId: "",
      loggedIn: false,
    },
  };

  const navAuthDot = document.getElementById("navAuthDot");
  const dyHomeAuthHint = document.getElementById("dyHomeAuthHint");
  const btnRefreshAll = document.getElementById("btnRefreshAllSessions");

  function stopPolling(key) {
    const st = platforms[key];
    if (st && st.pollTimer) {
      clearInterval(st.pollTimer);
      st.pollTimer = null;
    }
  }

  function stopAllPolling() {
    stopPolling("douyin");
    stopPolling("xiaohongshu");
  }

  function syncGlobalIndicators() {
    const anyLoggedIn = platforms.douyin.loggedIn || platforms.xiaohongshu.loggedIn;
    if (navAuthDot) {
      navAuthDot.hidden = !anyLoggedIn;
    }
    if (dyHomeAuthHint) {
      dyHomeAuthHint.replaceChildren();
      const badge = document.createElement("span");
      if (platforms.douyin.loggedIn) {
        badge.className = "badge badge-success";
        badge.textContent = "✓ 抖音扫码会话已就绪";
      } else {
        badge.className = "badge badge-warn";
        badge.textContent = "未检测到抖音扫码会话（需扫码或传入 Cookie）";
      }
      dyHomeAuthHint.appendChild(badge);
    }
  }

  function renderSessionInfo(key, info, errMsg = "") {
    const st = platforms[key];
    if (!st || !st.bodyEl || !st.badgeEl) return;

    st.bodyEl.replaceChildren();

    if (errMsg) {
      st.loggedIn = false;
      st.badgeEl.className = "badge badge-neutral";
      st.badgeEl.textContent = "不可用";
      const p = document.createElement("p");
      p.style.margin = "0";
      p.style.color = "var(--text-muted)";
      p.textContent = errMsg;
      st.bodyEl.appendChild(p);
      if (st.logoutBtn) st.logoutBtn.hidden = true;
      syncGlobalIndicators();
      return;
    }

    const loggedIn = Boolean(info?.logged_in);
    st.loggedIn = loggedIn;

    if (loggedIn) {
      st.badgeEl.className = "badge badge-success";
      st.badgeEl.textContent = "已登录";
    } else if (info?.browser_available === false) {
      st.badgeEl.className = "badge badge-warn";
      st.badgeEl.textContent = "未检测到本地浏览器";
    } else {
      st.badgeEl.className = "badge badge-neutral";
      st.badgeEl.textContent = "未登录";
    }

    if (st.logoutBtn) {
      st.logoutBtn.hidden = !loggedIn;
    }

    const lines = [];
    if (loggedIn && info.user) {
      const nick = info.user.nickname || info.user.user_id || "已认证账号";
      lines.push(`当前账号：${nick}${info.user.user_id ? ` (ID: ${info.user.user_id})` : ""}`);
    }
    if (Array.isArray(info?.scopes) && info.scopes.length > 0) {
      lines.push(`隔离生效域：${info.scopes.join(", ")}`);
    }
    if (Array.isArray(info?.cookie_names) && info.cookie_names.length > 0) {
      lines.push(`已托管凭证项 (${info.cookie_names.length})：${info.cookie_names.slice(0, 8).join(", ")}`);
    }
    if (info?.updated_at) {
      lines.push(`更新时间：${info.updated_at}${info.persisted ? " · 本地加密权限持久化" : ""}`);
    }
    if (!loggedIn) {
      lines.push(
        info?.browser_available === false
          ? "提示：未在服务端本机检测到 Chrome / Edge / Chromium 可执行文件，无法发起本地 CDP 扫码，请使用环境变量或请求 Cookie。"
          : "当前暂无生效扫码会话，点击下方按钮即可呼出登录二维码。"
      );
    }

    for (const text of lines) {
      const row = document.createElement("div");
      row.style.marginBottom = "4px";
      row.textContent = text;
      st.bodyEl.appendChild(row);
    }

    syncGlobalIndicators();
  }

  async function refreshSession(key) {
    try {
      const res = await apiRequest(`/api/v1/auth/${key}/session`, {
        includePlatformCreds: false,
      });
      if (!res.ok) {
        renderSessionInfo(key, null, res.msg || "会话查询失败");
        return;
      }
      renderSessionInfo(key, res.data);
    } catch (err) {
      renderSessionInfo(key, null, err.message || "网络请求失败");
    }
  }

  async function refreshAllSessions() {
    await Promise.all([refreshSession("douyin"), refreshSession("xiaohongshu")]);
  }

  async function startQRFlow(key) {
    const st = platforms[key];
    if (!st) return;

    stopPolling(key);
    st.createBtn.disabled = true;
    st.qrOverlayEl.hidden = true;
    st.qrStageEl.hidden = false;
    st.qrStatusEl.textContent = `正在启动本地无头浏览器获取${st.name}二维码，请稍候...`;
    st.qrImgEl.removeAttribute("src");

    const body = {};
    if (st.siteSelect && st.siteSelect.value) {
      body.site = st.siteSelect.value;
    }

    try {
      const res = await apiRequest(`/api/v1/auth/${key}/qrcode/create`, {
        method: "POST",
        body,
        includePlatformCreds: false,
      });

      if (!res.ok || !res.data?.session_id) {
        st.qrStageEl.hidden = true;
        showToast(res.msg || `${st.name}二维码创建失败`, "error");
        return;
      }

      const d = res.data;
      st.activeSessionId = d.session_id;
      if (d.qr_image && String(d.qr_image).startsWith("data:image/")) {
        st.qrImgEl.src = d.qr_image;
      } else {
        st.qrImgEl.src = buildAuthImageUrl(key, d.session_id);
      }

      st.qrStatusEl.textContent = `请使用${st.name}手机 App 扫码（有效期 ${d.expires_in || 60} 秒）`;

      st.pollTimer = setInterval(() => pollQRStatus(key), POLL_INTERVAL_MS);
    } catch (err) {
      st.qrStageEl.hidden = true;
      showToast(err.message || "创建二维码请求异常", "error");
    } finally {
      st.createBtn.disabled = false;
    }
  }

  async function pollQRStatus(key) {
    const st = platforms[key];
    if (!st || !st.activeSessionId) return;

    try {
      const res = await apiRequest(`/api/v1/auth/${key}/qrcode/status`, {
        method: "GET",
        query: { session_id: st.activeSessionId },
        includePlatformCreds: false,
      });

      if (!res.ok) {
        stopPolling(key);
        st.qrOverlayEl.hidden = false;
        st.qrOverlayEl.textContent = res.msg || "二维码会话已失效";
        return;
      }

      const d = res.data || {};
      const status = d.status || "";

      if (status === "waiting") {
        st.qrOverlayEl.hidden = true;
        st.qrStatusEl.textContent = `${d.message || "等待手机扫码..."}（剩余 ${d.expires_in ?? "--"}s）`;
      } else if (status === "scanned") {
        st.qrOverlayEl.hidden = false;
        st.qrOverlayEl.textContent = "✓ 已扫码，请在手机端点击确认登录";
        st.qrStatusEl.textContent = d.message || "已扫描，等待手机确认...";
      } else if (status === "confirmed" || d.logged_in) {
        stopPolling(key);
        st.qrStageEl.hidden = true;
        showToast(`${st.name}扫码登录成功，持久化会话已激活`, "success");
        if (d.session) {
          renderSessionInfo(key, d.session);
        } else {
          await refreshSession(key);
        }
      } else if (
        status === "expired" ||
        status === "verification_required" ||
        status === "network_restricted"
      ) {
        stopPolling(key);
        st.qrOverlayEl.hidden = false;
        st.qrOverlayEl.textContent = d.message || "二维码已过期或需重新获取";
        st.qrStatusEl.textContent = d.message || "请点击下方按钮重新获取二维码";
      }
    } catch {
      // transient network blip; let next tick retry
    }
  }

  async function logoutPlatform(key) {
    const st = platforms[key];
    if (!st) return;
    stopPolling(key);
    st.logoutBtn.disabled = true;
    try {
      const res = await apiRequest(`/api/v1/auth/${key}/logout`, {
        method: "POST",
        includePlatformCreds: false,
      });
      if (!res.ok) {
        showToast(res.msg || "退出登录失败", "error");
        return;
      }
      st.qrStageEl.hidden = true;
      renderSessionInfo(key, res.data);
      showToast(`已清除${st.name}登录会话`, "info");
    } catch (err) {
      showToast(err.message || "退出请求失败", "error");
    } finally {
      st.logoutBtn.disabled = false;
    }
  }

  platforms.douyin.createBtn?.addEventListener("click", () => startQRFlow("douyin"));
  platforms.douyin.logoutBtn?.addEventListener("click", () => logoutPlatform("douyin"));
  platforms.xiaohongshu.createBtn?.addEventListener("click", () => startQRFlow("xiaohongshu"));
  platforms.xiaohongshu.logoutBtn?.addEventListener("click", () => logoutPlatform("xiaohongshu"));
  btnRefreshAll?.addEventListener("click", refreshAllSessions);

  document.addEventListener("visibilitychange", () => {
    if (document.hidden) {
      // Do not kill active QR immediately on short tab switch, keep clean on unload
    }
  });
  window.addEventListener("beforeunload", stopAllPolling);

  return {
    refreshAllSessions,
    stopAllPolling,
  };
}
