// Platform metadata, client-side share text URL hint detector, and formatting helpers.

export const PLATFORM_META = {
  douyin: { label: "抖音", badge: "抖音", proxyType: "douyin" },
  douyinhome: { label: "抖音主页", badge: "抖音主页", proxyType: "douyin" },
  xiaohongshu: { label: "小红书 / RedNote", badge: "小红书", proxyType: "xiaohongshu" },
  bilibili: { label: "哔哩哔哩", badge: "B站", proxyType: "bilibili" },
  kuaishou: { label: "快手", badge: "快手", proxyType: "kuaishou" },
  weibo: { label: "微博", badge: "微博", proxyType: "weibo" },
  doubao: { label: "豆包 AI", badge: "豆包 AI", proxyType: "auto" },
  jimeng: { label: "即梦 AI", badge: "即梦 AI", proxyType: "auto" },
  netease: { label: "网易云音乐", badge: "网易云音乐", proxyType: "netease" },
  toutiao: { label: "今日头条", badge: "今日头条", proxyType: "toutiao" },
  pipixia: { label: "皮皮虾", badge: "皮皮虾", proxyType: "pipixia" },
  pipigx: { label: "皮皮搞笑", badge: "皮皮搞笑", proxyType: "auto" },
  zuiyou: { label: "最右", badge: "最右", proxyType: "auto" },
};

const HOST_HINTS = [
  { pattern: /douyin\.com\/user\//i, platform: "douyinhome" },
  { pattern: /(?:v\.douyin\.com|www\.douyin\.com|iesdouyin\.com)/i, platform: "douyin" },
  { pattern: /(?:xiaohongshu\.com|xhslink\.com|xhslink\.cn|rednote\.com)/i, platform: "xiaohongshu" },
  { pattern: /(?:bilibili\.com|b23\.tv|^BV[0-9A-Za-z]{10}$)/i, platform: "bilibili" },
  { pattern: /(?:kuaishou\.com|kwai\.com)/i, platform: "kuaishou" },
  { pattern: /(?:weibo\.com|weibo\.cn|t\.cn)/i, platform: "weibo" },
  { pattern: /doubao\.com/i, platform: "doubao" },
  { pattern: /(?:jimeng\.jianying\.com|dreamina\.capcut\.com)/i, platform: "jimeng" },
  { pattern: /(?:music\.163\.com|163cn\.tv)/i, platform: "netease" },
  { pattern: /toutiao\.com/i, platform: "toutiao" },
  { pattern: /pipix\.com/i, platform: "pipixia" },
  { pattern: /(?:ippzone\.com|pipigx\.com)/i, platform: "pipigx" },
  { pattern: /(?:izuiyou\.com|xiaochuankeji\.cn)/i, platform: "zuiyou" },
];

export function detectPlatformHint(text) {
  const s = (text || "").trim();
  if (!s) return null;
  for (const rule of HOST_HINTS) {
    if (rule.pattern.test(s)) {
      return rule.platform;
    }
  }
  return null;
}

export function getPlatformLabel(name) {
  if (!name) return "自动识别";
  const key = String(name).toLowerCase();
  return PLATFORM_META[key]?.label || name;
}

export function formatCount(val) {
  if (val === null || val === undefined || Number.isNaN(Number(val))) return null;
  const n = Number(val);
  if (n >= 100000000) return `${(n / 100000000).toFixed(2)} 亿`;
  if (n >= 10000) return `${(n / 10000).toFixed(1)} 万`;
  return n.toLocaleString("zh-CN");
}

export function formatDuration(seconds) {
  if (seconds === null || seconds === undefined || Number(seconds) <= 0) return "";
  const total = Math.round(Number(seconds));
  const hrs = Math.floor(total / 3600);
  const mins = Math.floor((total % 3600) / 60);
  const secs = total % 60;
  if (hrs > 0) {
    return `${hrs}:${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
  }
  return `${String(mins).padStart(2, "0")}:${String(secs).padStart(2, "0")}`;
}

export async function copyTextToClipboard(text) {
  if (!text) return false;
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // fallback below
    }
  }
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.style.position = "fixed";
  ta.style.opacity = "0";
  document.body.appendChild(ta);
  ta.focus();
  ta.select();
  let ok = false;
  try {
    ok = document.execCommand("copy");
  } catch {
    ok = false;
  }
  document.body.removeChild(ta);
  return ok;
}

export function showToast(message, type = "info") {
  const container = document.getElementById("toastContainer");
  if (!container) return;
  const el = document.createElement("div");
  el.className = `toast toast-${type}`;
  el.textContent = message;
  container.appendChild(el);
  setTimeout(() => {
    el.style.opacity = "0";
    el.style.transition = "opacity 0.2s ease";
    setTimeout(() => el.remove(), 220);
  }, 3200);
}

export function downloadBlobFile(content, filename, mimeType = "text/plain;charset=utf-8") {
  const blob = new Blob([content], { type: mimeType });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1500);
}
