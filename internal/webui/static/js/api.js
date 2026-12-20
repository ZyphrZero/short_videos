// Unified API client & session-scoped credential store for ShortVideos v3.0 Go backend.

const SESSION_STORAGE_KEY = "sv_studio_session_creds_v1";

let unauthorizedListeners = [];

export function onUnauthorized(fn) {
  unauthorizedListeners.push(fn);
}

function notifyUnauthorized(msg) {
  for (const fn of unauthorizedListeners) {
    try {
      fn(msg);
    } catch {
      // ignore listener errors
    }
  }
}

export function loadCredentials() {
  try {
    const raw = sessionStorage.getItem(SESSION_STORAGE_KEY);
    if (!raw) {
      return { apiKey: "", platformCookie: "", rednoteCookie: "", tokenSupplement: "" };
    }
    const parsed = JSON.parse(raw);
    return {
      apiKey: typeof parsed.apiKey === "string" ? parsed.apiKey.trim() : "",
      platformCookie: typeof parsed.platformCookie === "string" ? parsed.platformCookie.trim() : "",
      rednoteCookie: typeof parsed.rednoteCookie === "string" ? parsed.rednoteCookie.trim() : "",
      tokenSupplement: typeof parsed.tokenSupplement === "string" ? parsed.tokenSupplement.trim() : "",
    };
  } catch {
    return { apiKey: "", platformCookie: "", rednoteCookie: "", tokenSupplement: "" };
  }
}

export function saveCredentials(creds) {
  const clean = {
    apiKey: (creds.apiKey || "").trim(),
    platformCookie: (creds.platformCookie || "").trim(),
    rednoteCookie: (creds.rednoteCookie || "").trim(),
    tokenSupplement: (creds.tokenSupplement || "").trim(),
  };
  try {
    sessionStorage.setItem(SESSION_STORAGE_KEY, JSON.stringify(clean));
  } catch {
    // ignore private mode quota issues
  }
  return clean;
}

export function clearCredentials() {
  try {
    sessionStorage.removeItem(SESSION_STORAGE_KEY);
  } catch {
    // ignore
  }
}

export function hasConfiguredCredentials() {
  const c = loadCredentials();
  return Boolean(c.apiKey || c.platformCookie || c.rednoteCookie || c.tokenSupplement);
}

export function isSafeHttpUrl(rawUrl) {
  if (typeof rawUrl !== "string" || !rawUrl.trim()) return false;
  try {
    const u = new URL(rawUrl.trim());
    return u.protocol === "http:" || u.protocol === "https:";
  } catch {
    return false;
  }
}

export function encodeBase64UrlUTF8(str) {
  const bytes = new TextEncoder().encode(str);
  let binary = "";
  for (let i = 0; i < bytes.length; i++) {
    binary += String.fromCharCode(bytes[i]);
  }
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

/**
 * Builds a same-origin `/api/v1/proxy` streaming URL for anti-403 playback, image preview, or attachment download.
 */
export function buildProxyUrl(targetUrl, options = {}) {
  if (!isSafeHttpUrl(targetUrl)) return "";
  const params = new URLSearchParams();
  params.set("proxyurl", encodeBase64UrlUTF8(targetUrl.trim()));
  if (options.platform && options.platform !== "auto") {
    params.set("type", options.platform);
  } else {
    params.set("type", "auto");
  }
  if (options.mediaType) {
    params.set("mediatype", options.mediaType);
  }
  if (options.download) {
    params.set("dl", "1");
  }
  // Native <img>/<video>/<audio> elements cannot attach custom X-API-Key headers;
  // append ?key= only for same-origin proxy requests when an API key is active in sessionStorage.
  const creds = loadCredentials();
  if (creds.apiKey) {
    params.set("key", creds.apiKey);
  }
  return `/api/v1/proxy?${params.toString()}`;
}

export function buildAuthImageUrl(platform, sessionId) {
  const params = new URLSearchParams();
  params.set("session_id", sessionId);
  params.set("_t", String(Date.now()));
  const creds = loadCredentials();
  if (creds.apiKey) {
    params.set("key", creds.apiKey);
  }
  return `/api/v1/auth/${encodeURIComponent(platform)}/qrcode/image?${params.toString()}`;
}

/**
 * Executes an HTTP request against the Go 3.0 REST API and validates both transport and business `code === 200`.
 */
export async function apiRequest(path, options = {}) {
  const method = (options.method || "GET").toUpperCase();
  const creds = loadCredentials();
  const headers = new Headers(options.headers || {});

  if (creds.apiKey) {
    headers.set("X-API-Key", creds.apiKey);
  }
  if (options.includePlatformCreds !== false) {
    if (creds.platformCookie) {
      headers.set("X-Platform-Cookie", creds.platformCookie);
    }
    if (creds.rednoteCookie) {
      headers.set("X-Rednote-Cookie", creds.rednoteCookie);
    }
    if (creds.tokenSupplement) {
      headers.set("X-Tt-Token-Supplement", creds.tokenSupplement);
    }
  }

  let url = path;
  if (options.query && typeof options.query === "object") {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(options.query)) {
      if (v !== undefined && v !== null && String(v) !== "") {
        qs.set(k, String(v));
      }
    }
    const qStr = qs.toString();
    if (qStr) {
      url += (url.includes("?") ? "&" : "?") + qStr;
    }
  }

  let fetchBody = undefined;
  if (options.body !== undefined && method !== "GET" && method !== "HEAD") {
    headers.set("Content-Type", "application/json");
    fetchBody = JSON.stringify(options.body);
  }

  headers.set("Accept", "application/json");

  const resp = await fetch(url, {
    method,
    headers,
    body: fetchBody,
    signal: options.signal,
  });

  let payload = null;
  const text = await resp.text();
  try {
    payload = text ? JSON.parse(text) : null;
  } catch {
    throw new Error(`服务端返回非 JSON 响应 (HTTP ${resp.status})`);
  }

  if (!payload || typeof payload !== "object") {
    throw new Error(`服务端响应为空 (HTTP ${resp.status})`);
  }

  const isServerApiKeyUnauthorized =
    resp.status === 401 ||
    (payload.code === 401 &&
      (path.startsWith("/api/v1/platforms") ||
        payload.msg === "访问密钥缺失或无效" ||
        String(payload.msg || "").startsWith("禁止跨站访问认证接口")));

  if (isServerApiKeyUnauthorized) {
    notifyUnauthorized(payload.msg || "访问密钥缺失或无效");
  }

  return {
    ok: payload.code === 200,
    httpStatus: resp.status,
    code: payload.code ?? resp.status,
    msg: payload.msg || "",
    data: payload.data,
    raw: payload,
    isServerApiKeyUnauthorized,
  };
}
