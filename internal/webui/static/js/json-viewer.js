// Safe, XSS-free 3.0 JSON viewer component with copy and file export.

import { copyTextToClipboard, downloadBlobFile, showToast } from "./platforms.js";

function escapeHtml(str) {
  return str
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

function highlightJsonSafe(jsonText) {
  const escaped = escapeHtml(jsonText);
  return escaped.replace(
    /(&quot;(?:\\u[a-zA-Z0-9]{4}|\\[^u]|[^\\&])*&quot;(\s*:)?|\b(true|false|null)\b|-?\d+(?:\.\d*)?(?:[eE][+\-]?\d+)?)/g,
    (match) => {
      let cls = "jn";
      if (match.startsWith("&quot;")) {
        cls = match.endsWith(":") ? "jk" : "js";
      } else if (match === "true" || match === "false") {
        cls = "jb";
      } else if (match === "null") {
        cls = "jl";
      }
      return `<span class="${cls}">${match}</span>`;
    }
  );
}

export function createJsonViewerElement(rawPayload, filenamePrefix = "shortvideos_3.0") {
  const formatted = JSON.stringify(rawPayload, null, 2);

  const wrap = document.createElement("div");
  wrap.className = "json-viewer-wrap";

  const toolbar = document.createElement("div");
  toolbar.className = "json-toolbar";

  const title = document.createElement("span");
  title.textContent = `统一 JSON 格式 3.0 原始响应 (${formatted.length.toLocaleString()} chars)`;

  const btnGroup = document.createElement("div");
  btnGroup.className = "download-actions-row";

  const copyBtn = document.createElement("button");
  copyBtn.type = "button";
  copyBtn.className = "btn btn-ghost-light btn-xs";
  copyBtn.textContent = "复制 JSON";
  copyBtn.addEventListener("click", async () => {
    const ok = await copyTextToClipboard(formatted);
    showToast(ok ? "已复制完整 3.0 JSON 响应" : "复制失败", ok ? "success" : "error");
  });

  const dlBtn = document.createElement("button");
  dlBtn.type = "button";
  dlBtn.className = "btn btn-ghost-light btn-xs";
  dlBtn.textContent = "下载 .json";
  dlBtn.addEventListener("click", () => {
    downloadBlobFile(formatted, `${filenamePrefix}_${Date.now()}.json`, "application/json;charset=utf-8");
  });

  btnGroup.append(copyBtn, dlBtn);
  toolbar.append(title, btnGroup);

  const pre = document.createElement("pre");
  pre.className = "json-pre";
  // Safe: highlightJsonSafe strictly escapes `&`, `<`, `>`, `"` before wrapping token spans
  pre.innerHTML = highlightJsonSafe(formatted);

  wrap.append(toolbar, pre);
  return wrap;
}
