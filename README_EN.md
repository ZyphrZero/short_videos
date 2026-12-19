<div align="center">
  <h1>Short Video & Multimedia Watermark Removal Parsing Service (Go Edition)</h1>
  <p><em>Pure Go 1.27 Stdlib · Zero External Dependencies · 13-Platform In-Process Aggregation · Unified JSON Format 3.0</em></p>
  <p>
    <a href="./LICENSE">
      <img src="https://img.shields.io/badge/License-MIT-green.svg" alt="MIT License" />
    </a>
    <a href="https://go.dev/">
      <img src="https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.27+" />
    </a>
    <a href="./go.mod">
      <img src="https://img.shields.io/badge/Dependencies-Zero%20(Stdlib%20Only)-brightgreen" alt="Zero Dependencies" />
    </a>
    <a href="./docs/Unified-Video-Parsing-JSON-Format-3.0.md">
      <img src="https://img.shields.io/badge/JSON%20Contract-v3.0-blue" alt="JSON Format 3.0" />
    </a>
  </p>
  <p>
    <a href="#-about--key-features">Features</a> •
    <a href="#-important-notice">Notice</a> •
    <a href="#-supported-platforms">Platforms</a> •
    <a href="#-project-structure">Structure</a> •
    <a href="#-build-deployment--configuration">Build &amp; Config</a> •
    <a href="#-quick-usage--v30-response-example">Usage</a> •
    <a href="#-ecosystem">Ecosystem</a> •
    <a href="#-license">License</a>
  </p>
</div>

---

## 🎯 About & Key Features

Rebuilt and security-hardened in **pure Go 1.27 standard library** based on [jiuhunwl/short_videos](https://github.com/jiuhunwl/short_videos), this service consolidates all 13 multimedia parsing platforms and the anti-hotlink streaming proxy into a **zero-dependency single native binary** returning watermark-free videos, original image galleries, Live Photos, AI-generated originals, and high-quality audio metadata.

### ✨ Architectural & Security Highlights

- **Zero-Dependency Single Binary**: Zero third-party modules in `go.mod`, statically buildable with `CGO_ENABLED=0` for Linux / Windows / macOS / `scratch` containers; includes stdlib-only **NetEase Cloud Music `eapi` (MD5 + AES-128-ECB)** and **Doubao AI `fplay` + `qAAB` (SHA-512 + AES-128-CBC)** cryptography.
- **13-Platform In-Process Aggregation & Single Authoritative Allowlist**: `internal/shareurl` defines exact host and short-link allowlists for all 13 platforms (no bare-keyword substring matching, media CDNs such as `weibocdn.com`/`toutiaocdn.com` excluded). `internal/registry` extracts URLs from mixed share copywriting, dispatches in-process with zero self-loopback HTTP overhead, and enforces pre-flight host validation on both aggregate and single-platform routes (unknown or cross-platform hosts fail fast with `400` and zero outbound requests).
- **Controlled Short-Link Expansion & Primary-Domain Credential Isolation**: All 13 platforms expand registered short links exclusively through `internal/shareurl.Resolve` (3–4 hop cap, independent 5s timeout budget, redirect-loop detection, per-hop same-platform & unwrapped-redirect re-validation, strict `301/302/303/307/308` with single `Location` enforcement, and zero business cookies on short hops). Business cookies (e.g. `KUAISHOU_COOKIE`, `XIAOHONGSHU_COOKIE`) are gated by `shareurl.AllowsCredentials` and sent only to verified HTTPS primary platform domains—never to short hosts or non-primary hosts (`v.m.chenzhongtech.com`, `xhslink.*`, `xhs.com`).
- **Defense-in-Depth Network & SSRF Protection**:
  - Strict **TLS 1.2+ verification** (`InsecureSkipVerify: false`), **32 KiB response header limit**, and `io.LimitReader` response body caps (including post-gzip decompression) prevent OOM and gzip bombs.
  - Default `httpx` (with `ssrf.Guard`) and `proxy` transports explicitly set `Proxy: nil`, preventing implicit `HTTP_PROXY`/`HTTPS_PROXY` environment variables from bypassing `ssrf.Guard.DialContext`.
  - `internal/ssrf` enforces URL length (`<= 8192`), rejects spaces/control bytes/backslashes, locks default scheme-port bindings (`http:80`/`https:443`), blocks private/loopback/link-local/CGNAT/IMDS/obfuscated IPs across IPv4, IPv6, and IPv4-mapped IPv6, and pins verified public IPs at `DialContext` time to eliminate DNS rebinding and redirect SSRF.
- **Zero-Buffering `Range/206` Anti-Hotlink Media Proxy**: `internal/proxy` supports plain `url` and Base64 `proxyurl`, `type=auto` per-platform `Referer` matching preserved across manual redirects, `Range`/`206 Partial Content` seeking, `HEAD` probing, and `dl=1` attachment downloads.
- **Strict JSON 3.0 Contract & Dual-Track Routes**: `internal/contract` guarantees [Unified Video Parsing JSON Format 3.0](./docs/Unified-Video-Parsing-JSON-Format-3.0.md) (16 fixed fields, structured `video_backup` objects, `data: []` on errors, `Asia/Shanghai` timestamps) while serving both modern `/api/v1/*` endpoints and 100%-compatible legacy `/api/*.php`, `/api/wyy.py`, and `/Song_V1` aliases.

> 📘 **Additional Documentation**:
> - API Data Contract: [docs/Unified-Video-Parsing-JSON-Format-3.0.md](./docs/Unified-Video-Parsing-JSON-Format-3.0.md) ([中文](./docs/视频解析统一JSON格式3.0.md))
> - Deployment & Operations Guide (Chinese): [docs/GO_USAGE.md](./docs/GO_USAGE.md)
> - Audit & Go Refactoring Report (Chinese): [docs/GO_REFACTOR_ANALYSIS.md](./docs/GO_REFACTOR_ANALYSIS.md)

---

## 📢 Important Notice

This project is open-source software under the [MIT License](./LICENSE). It is provided for technical research, architecture demonstration, and testing purposes only, and **must not be used for any illegal activity**.

All copyrights and neighboring rights to parsed videos, images, Live Photos, music, and AI-generated media belong to their original platforms and rights holders. Users are solely responsible for ensuring lawful and authorized usage.

---

## 🌐 Supported Platforms

> Except for **Douyin Home Feed (`douyinhome`)**, all **12 other platforms work cookie-free out of the box**. Optional credentials are injected strictly via environment variables or request headers—zero hardcoded secrets in source code.

| Platform | Modern REST Route | Legacy Compatible Paths | Media Types & Highlights | Credential |
| --- | --- | --- | --- | :---: |
| **Douyin** | `/api/v1/parse/douyin` | `/api/douyin/douyin.php` | `video` / `image` / `live`: original-quality 302 probe, dual-`aid` play-count `extra.statistics`, SSR fallback | Cookie-free |
| **Douyin Home** | `/api/v1/parse/douyinhome` | `/api/douyin-home/home.php` | Paginated creator feed batch parsing with 3.0 items + `pagination` | `DOUYIN_COOKIE` required |
| **Doubao AI** | `/api/v1/parse/doubao` | `/api/doubao/api.php`<br>`/api/doubao/video/api.php`<br>`/api/doubao/duihua/duihua.php` | `video` / `image`: chat original images, `fplay` + `qAAB` watermark-free `original` video decryption | Cookie-free for chat / optional `DOUBAO_COOKIE` or `DOUBAO_TOKEN_SUPPLEMENT` for direct video shares |
| **Jimeng AI** | `/api/v1/parse/jimeng` | `/api/jimengai/index.php` | `video` / `image`: watermark-free AI videos & original image galleries | Cookie-free (optional `JIMENG_COOKIE`) |
| **Kuaishou** | `/api/v1/parse/kuaishou` | `/api/kuaishou/ksjx.php` | `video` / `image`: primary-domain credential isolation, anonymous short-link session handoff | Cookie-free (optional `KUAISHOU_COOKIE`) |
| **Xiaohongshu** | `/api/v1/parse/xiaohongshu` | `/api/xiaohongshu/xhsjx.php` | `video` / `image` / `live`: `xsec_token` preservation, watermark-free CDN images, Live Photo, credential isolation | Cookie-free (optional `XIAOHONGSHU_COOKIE`) |
| **Bilibili** | `/api/v1/parse/bilibili` | `/api/bilibili/bilibili.php`<br>`/api/bilibili/index.php` | `video`: `b23.tv`/`bili2233.cn`/`bili.im`/`BV`/`av`, auto `buvid3` + `finger/spi` recovery, single-part `?p=N` fetch | Cookie-free (optional `BILIBILI_COOKIE`) |
| **Weibo** | `/api/v1/parse/weibo` | `/api/weibo.php`<br>`/api/weibo_v.php` | `video` / `image` / `live`: multi-quality Component API + dynamic Sina Visitor fallback + mobile galleries/Live Photos | Cookie-free (optional `WEIBO_COOKIE`) |
| **Toutiao** | `/api/v1/parse/toutiao` | `/api/toutiao.php` | `video` / `image`: Base64 `RENDER_DATA` multi-gear videos & image posts | Cookie-free (optional `TOUTIAO_COOKIE`) |
| **Pipixia** | `/api/v1/parse/pipixia` | `/api/ppxia.php` | `video` / `image`: prefers `origin_video_download` watermark-free source | Cookie-free |
| **Pipigx** | `/api/v1/parse/pipigx` | `/api/pipigx.php` | `video` / `image`: watermark-free videos & image posts | Cookie-free |
| **Zuiyou** | `/api/v1/parse/zuiyou` | `/api/zuiyou.php` | `video` / `image`: supports `izuiyou.com` & `xiaochuankeji.cn` | Cookie-free |
| **NetEase Cloud Music** | `/api/v1/parse/netease` | `/api/wyy.py`<br>`/api/wyy`<br>`/api/Song_V1`, `/Song_V1` | Audio parsing (3.0 envelope): stdlib `eapi` crypto, `#/song?id=` fragment preservation, 7 quality levels, 3-way concurrent fetch | Cookie-free (optional `NETEASE_COOKIE`) |

---

## 📦 Project Structure

```text
short_videos/
├── cmd/shortvideos/main.go        # Single-binary entrypoint (config, 13 parsers, HTTP server, graceful shutdown)
├── internal/
│   ├── contract/                  # Unified JSON 3.0 contract, status normalization, Asia/Shanghai time, size formatting
│   ├── ssrf/                      # net/netip public IP check, scheme-port lock, URL char/length guard, IP-pinned DialContext
│   ├── httpx/                     # Pooled strict-TLS client, 32KiB header cap, Proxy=nil with Guard, redirect & URL helpers
│   │   └── httpxtest/             #   Offline host-rewriting test helper (excluded from production builds)
│   ├── shareurl/                  # Single source of truth: 13-platform exact host allowlists, AllowsCredentials, controlled Resolve
│   ├── registry/                  # Parser/Matcher interfaces, exact dispatch without bare keywords, single-platform pre-gate
│   ├── proxy/                     # Zero-buffering 403 anti-hotlink proxy (Range/206, HEAD, auto Referer, Proxy=nil)
│   ├── server/                    # Middleware chain (recovery/slog/CORS/IP rate limit/API key) & dual-track HTTP routes
│   └── platforms/                 # 13 isolated platform parser packages + offline httptest regression tests
├── docs/                          # JSON 3.0 specs (ZH/EN), GO_USAGE.md, GO_REFACTOR_ANALYSIS.md
├── download_whitelist.txt         # Optional CDN domain allowlist for media proxy
├── go.mod                         # Go 1.27 module (zero third-party dependencies)
└── LICENSE                        # MIT License
```

---

## 🚀 Build, Deployment & Configuration

### 1. Build & Test

Requires **Go 1.27+** only:

```bash
# Run static checks and offline unit/security tests
go vet ./...
go test -count=1 -race ./...

# Run locally (listens on :8080 by default)
go run ./cmd/shortvideos

# Build a static production binary (Linux amd64 example)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/shortvideos ./cmd/shortvideos
```

### 2. Key Environment Variables

| Variable | Default | Description |
| --- | --- | --- |
| `LISTEN_ADDR` / `ADDR` | `:8080` | Full TCP bind address (takes precedence over `PORT`) |
| `PORT` | `8080` | Listen port when `LISTEN_ADDR`/`ADDR` is unset |
| `API_KEY` | empty (disabled) | Enables constant-time auth via `X-API-Key`, `Authorization: Bearer <KEY>`, or `?key=` |
| `PARSE_TIMEOUT_SEC` | `25` | Per-request parse context timeout in seconds |
| `PROXY_TIMEOUT_SEC` | `300` | Maximum streaming proxy transfer timeout in seconds |
| `RATE_LIMIT_RPS` / `RATE_LIMIT_BURST` | `30` / `60` | Per-IP token-bucket rate limit (`0` disables rate limiting) |
| `TRUST_PROXY_HEADERS` | `false` | Set `true` only behind a trusted reverse proxy to read `X-Forwarded-For` / `X-Real-IP` |
| `PROXY_WHITELIST_FILE` / `PROXY_ALLOWED_SUFFIXES` | empty | Optional proxy host allowlist file (e.g. `./download_whitelist.txt`) or comma-separated domain suffixes |
| `LOG_LEVEL` / `LOG_FORMAT` | `info` / `json` | Structured `slog` level (`debug`/`info`/`warn`/`error`) and format (`json`/`text`) |
| `DOUYIN_COOKIE`, `DOUBAO_COOKIE`, `DOUBAO_TOKEN_SUPPLEMENT`, `BILIBILI_COOKIE`, `NETEASE_COOKIE`, `WEIBO_COOKIE`, `KUAISHOU_COOKIE`, `XIAOHONGSHU_COOKIE`, `TOUTIAO_COOKIE`, `JIMENG_COOKIE` | empty | Optional platform credentials (can also be overridden per request via `X-Platform-Cookie` / `X-Tt-Token-Supplement`); strictly gated by `shareurl.AllowsCredentials` |

---

## 📡 Quick Usage & v3.0 Response Example

```bash
# Aggregate auto-dispatch (GET / POST JSON / Form / plain text; legacy /api/sv.php also supported)
curl -X POST "http://127.0.0.1:8080/api/v1/parse" \
  -H "Content-Type: application/json" \
  -d '{"url": "https://v.douyin.com/xxxx/"}'

# Single-platform endpoint (e.g. Bilibili episode 2)
curl "http://127.0.0.1:8080/api/v1/parse/bilibili?url=https://www.bilibili.com/video/BV1xx411c7mD&p=2"

# Streaming anti-hotlink proxy with Range/206 support (legacy /api/svproxyurl.php also supported)
curl -H "Range: bytes=0-1048575" -o chunk.mp4 \
  "http://127.0.0.1:8080/api/v1/proxy?url=https%3A%2F%2Fv26-web.douyinvod.com%2Fxxx%2Fvideo.mp4&type=auto"
```

```json
{
  "code": 200,
  "msg": "解析成功",
  "data": {
    "type": "video",
    "title": "Sample Video Title",
    "desc": "Sample Video Description",
    "author": { "name": "Author", "id": "author_001", "avatar": "https://example.com/avatar.jpg" },
    "cover": "https://example.com/cover.jpg",
    "url": "https://example.com/original_video.mp4?mime_type=video_mp4",
    "quality": "original",
    "duration": 15.25,
    "size": 10485760,
    "size_label": "10.00MB",
    "create_time": 1735660800,
    "publish_time": "2025-01-01 00:00:00",
    "images": [],
    "live_photo": [],
    "video_backup": [],
    "music": { "title": "", "author": "", "url": "", "cover": "" },
    "extra": { "aweme_id": "7345678901234567891" }
  }
}
```

Failures strictly return `"data": []` (e.g. `{"code":400,"msg":"不支持您输入的链接平台","data":[]}`).

---

## 🔗 Ecosystem

This service integrates directly as a high-performance parsing upstream for the open-source **bugpkapi** API billing gateway ([bugpkapi-new-go](https://github.com/jiuhunwl/bugpkapi-new-go) / [bugpkapi-new-vue](https://github.com/jiuhunwl/bugpkapi-new-vue) / [bugpkapi-new-docs](https://github.com/jiuhunwl/bugpkapi-new-docs)) with full [JSON Format 3.0](./docs/Unified-Video-Parsing-JSON-Format-3.0.md) and legacy route compatibility.

---

## 📄 License

Licensed under the **MIT License** — see [LICENSE](./LICENSE).

*[中文](./README.md)*
