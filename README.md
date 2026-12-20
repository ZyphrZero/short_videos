<div align="center">
  <h1>短视频与多媒体去水印解析服务（Go 重构版）</h1>
  <p><em>纯 Go 1.27 标准库 · 零外部依赖单二进制 · 13 大平台进程内聚合 · 统一 JSON 格式 3.0</em></p>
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
    <a href="./docs/视频解析统一JSON格式3.0.md">
      <img src="https://img.shields.io/badge/JSON%20Contract-v3.0-blue" alt="JSON Format 3.0" />
    </a>
  </p>
  <p>
    <a href="#-项目简介与核心特性">核心特性</a> •
    <a href="#-重要声明">重要声明</a> •
    <a href="#-支持平台总览">支持平台</a> •
    <a href="#-项目结构">项目结构</a> •
    <a href="#-编译部署与配置说明">编译与配置</a> •
    <a href="#-快速调用与-30-响应示例">接口示例</a> •
    <a href="#-生态联动">生态联动</a> •
    <a href="#-许可证">许可证</a>
  </p>
</div>

---

## 🎯 项目简介与核心特性

本项目基于上游开源项目 [jiuhunwl/short_videos](https://github.com/jiuhunwl/short_videos) 使用 **纯 Go 1.27 标准库** 全量重构与深度安全加固，将原仓库分散的 PHP 脚本、Cloudflare Workers 脚本及 Python/Flask 异构服务统一收敛为**零第三方依赖的原生单二进制服务**，一键获取各大平台无水印视频、原图图集、实况（Live Photo）、AI 生成原画及高音质音乐直链与元数据。

### ✨ 核心架构优势

- **零外部依赖单二进制**：`go.mod` 零第三方库，支持 `CGO_ENABLED=0` 静态编译，单个可执行文件即可跨 Linux / Windows / macOS 或 `scratch` 容器开箱运行，彻底淘汰 PHP-FPM + Python/Flask（`cryptography` C 扩展）异构运行时。
- **13 大平台进程内统一聚合与单一域名规则源**：`internal/shareurl` 维护全部 13 个平台的精确主机白名单（无裸关键词子串匹配、排除 `weibocdn.com`/`toutiaocdn.com` 等媒体 CDN），`internal/registry` 在进程内完成分享口令清洗、聚合精确分发与单平台入口前置校验（未知或跨平台域名零出站请求直接返回 `400`），彻底消除跨进程自回环 HTTP 转发损耗与 `Host` 头 SSRF 面；原生内置 **网易云音乐 `eapi`（MD5 + AES-128-ECB）** 与 **豆包 AI `fplay` + `qAAB`（SHA-512 + AES-128-CBC）** 标准库加解密链路。
- **抖音原画、双 `aid` 播放量、Web 扫码登录与评论媒体提取**：单作品默认 100% 免 Cookie / 免浏览器解析视频/图集/实况，按内容类型自适应 `aid`（视频优先 `aid=392139` 获取真实 `play_count`，图集/实况自动回退 `aid=6383` 并择优合并统计），通过 `vid` 302 探测无水印 `original` 原画并补齐 `mime_type=video_mp4`；支持 `/api/v1/auth/douyin/*` 纯标准库本地 CDP Web 扫码登录（持久化会话同时供单作品评论与 `douyinhome` 主页解析复用），以及 `include_comments=1` / 离线 `comments_data` 提取评论、二级回复（含 `reply_to_id`）、无水印评论原图（`comment_image`）与评论实况（`comment_live_photo`），统一收敛至 `extra.media_items`、`extra.comments` 与 `extra.comment_status`（含异常态 `error_reason`）。
- **小红书 / RedNote 增强解析**：原生支持 `xiaohongshu.com`、`rednote.com`（别名 `rednote`）、`xhslink.com`/`xhslink.cn` 及裸域分享文案，`XIAOHONGSHU_COOKIE` 与 `REDNOTE_COOKIE` 按域严格隔离；支持客户端预提取 `initial_state` 离线直解、`/api/v1/auth/xiaohongshu/*` Web 扫码登录，以及 `include_comments=1` / `comments_data` 评论与评论区图片/实况提取。
- **豆包 AI 原图与无水印原画统一链路**：支持对话分享链接、`share_id` 及直接视频分享链接，自动按前缀路由 `alice` / `snapshot` / `im` / `collection` / `bookmark` 接口，原图按模板评分择优去重，视频严格仅走 `fplay（force_fids=original）+ qAAB 解密 + 二次水印标记硬拦截`，带水印地址绝不下发。
- **纵深网络、短链与凭据隔离安全**：
  - 全链路强制 **TLS 1.2+ 严格证书校验**（`InsecureSkipVerify: false`）、**32 KiB 响应头上限** 与 `io.LimitReader` 响应体上限防御大包 OOM 与 Gzip 解压炸弹；启用 `ssrf.Guard` 的默认 `httpx` 客户端与 `proxy` 均显式设置 `Proxy: nil`（禁用隐式 `HTTP_PROXY` 环境变量，防止绕过 SSRF Guard）；
  - `internal/ssrf` 校验 URL 长度（`<= 8192`）、空格/控制字符/反斜杠、默认严格 `http:80`/`https:443` scheme-port 绑定及 `net/netip` 公网单播地址（拦截回环、私网、链路本地、CGNAT、阿里云/AWS 云元数据及十进制/八进制/十六进制混淆 IP），并在 **`DialContext` 建连阶段逐跳锁定已验证公网 IP**，配合严格 `301/302/303/307/308` + 单 `Location` 头校验，彻底根除 DNS Rebinding 与 302 重定向 SSRF；
  - `internal/shareurl.Resolve` 统一执行受控同平台短链展开（默认 3～4 跳上限、独立 5 秒预算、环路检测、逐跳同平台与拆包二次校验、仅采纳单 `Location`、短链阶段零业务 Cookie 发送）；业务 Cookie（如 `KUAISHOU_COOKIE`、`XIAOHONGSHU_COOKIE` 等）经 `shareurl.AllowsCredentials` 严格隔离于 HTTPS 主域，绝不向短链域或非主域（如 `v.m.chenzhongtech.com`、`xhslink.*`、`xhs.com`）泄漏。
- **零缓冲 `Range/206` 流式防盗链代理**：`internal/proxy` 支持明文 `url` 与 Base64 `proxyurl`、`type=auto` 多平台自动匹配并跨 302 跳保持防盗链 `Referer`、完整支持 `Range` / `206 Partial Content` 视频进度条拖动、`HEAD` 探测与 `dl=1` 下载触发。
- **严格 3.0 数据契约与现代 REST API**：所有解析响应由 `internal/contract` 强类型保障 [视频解析统一 JSON 格式 3.0](./docs/视频解析统一JSON格式3.0.md)（固定 16 个基础字段、结构化对象数组 `video_backup`、失败时 `data` 严格输出 `[]`、`Asia/Shanghai` 东八区时间）；统一提供现代 `/api/v1/*` REST 路由、健康探针 `/healthz` 与在线 OpenAPI 3.0.3 规范端点（`/openapi.yaml`、`/api/v1/openapi.yaml`）。

> 📘 **延伸文档**：
> - 对外数据契约规范：[docs/视频解析统一JSON格式3.0.md](./docs/视频解析统一JSON格式3.0.md)（[English](./docs/Unified-Video-Parsing-JSON-Format-3.0.md)）
> - OpenAPI 3.0.3 接口规范：[docs/openapi.yaml](./docs/openapi.yaml)（服务运行后亦可通过 `GET /openapi.yaml` 或 `GET /api/v1/openapi.yaml` 在线获取，支持直接导入 Swagger UI / Apifox / Postman）
> - 完整运维与调用手册：[docs/GO_USAGE.md](./docs/GO_USAGE.md)
> - 遗留痛点审计与 Go 重构技术报告：[docs/GO_REFACTOR_ANALYSIS.md](./docs/GO_REFACTOR_ANALYSIS.md)

---

## 📢 重要声明

本项目基于上游开源项目 [jiuhunwl/short_videos](https://github.com/jiuhunwl/short_videos) 使用 Go 语言重构优化，遵循 [MIT 许可证](./LICENSE)。任何个人或组织均可在遵守许可证及当地法律法规的前提下使用、修改和分发本项目源代码。

本项目仅提供技术研究、架构重构示范与接口示例，**代码仅用于学习交流与技术测试，不得用于任何非法用途**。

通过本项目解析出的短视频、图集、实况、音乐及 AI 生成素材，其著作权、邻接权及其他合法权益均归原平台及作品权利人（包括但不限于原作者）所有。使用者应自行确保已获得必要授权，并在合法、合规、合理范围内使用相关内容；由使用本项目产生的任何直接或间接后果，均由使用者自行承担。如权利人认为相关内容存在侵权或不当使用，请及时联系处理。

---

## 🌐 支持平台总览

> 除 **抖音主页批量解析（`douyinhome`）** 需登录态（支持复用抖音 Web 扫码持久化会话或 `DOUYIN_COOKIE`）及 **豆包直接视频分享**（无内嵌 `fallback_api` 时需二选一提供 `DOUBAO_COOKIE` / `DOUBAO_TOKEN_SUPPLEMENT`，对话分享免凭证）外，其余平台默认均免登录开箱即用；所有可选凭证一律通过环境变量、请求头或 Web 扫码持久化会话按需注入，源码零硬编码。

| 平台 | REST 路由（含常用别名） | 媒体类型与核心能力 | 凭证要求 |
| --- | --- | --- | :---: |
| **抖音** | `/api/v1/parse/douyin`（别名 `dy` / `iesdouyin`） | `video` / `image` / `live`：`original` 原画 302 直链、图集原图、实况配对、结构化多码率 `video_backup`、双 `aid` 播放量 `extra.statistics`、SSR 容灾；支持 `/api/v1/auth/douyin/*` Web 扫码登录及 `include_comments`/`comments_data` 评论、二级回复与 `extra.media_items` 评论图/评论实况 | 单作品免登录（评论可选扫码会话或 `DOUYIN_COOKIE`） |
| **抖音主页** | `/api/v1/parse/douyinhome`（别名 `douyin-home` / `dyzy`） | 主页作品批量分页拉取（去水印最高画质 + 实况识别 + 3.0 标准项 + `pagination`） | 需 `DOUYIN_COOKIE` 或抖音 Web 扫码登录会话 |
| **豆包 AI** | `/api/v1/parse/doubao`（别名 `doubao-video` / `doubao-duihua`） | `video` / `image`：对话原图模板评分择优、`fplay` + `qAAB` 解密无水印 `original` 原画、二次水印硬拦截、有界流 `vid` 恢复（支持 `mode=video`/`duihua`） | 对话免凭证 / 直接视频分享二选一填 `DOUBAO_COOKIE` 或 `DOUBAO_TOKEN_SUPPLEMENT` |
| **即梦 AI** | `/api/v1/parse/jimeng`（别名 `jimengai` / `dreamina`） | `video` / `image`：AI 生成无水印视频直链、多档备选流与 AI 图集原图 | 免登录（可选 `JIMENG_COOKIE`） |
| **快手** | `/api/v1/parse/kuaishou`（别名 `ks` / `ksjx`） | `video` / `image`：重定向链会话自动衔接、词法级状态提取、无水印视频与原图图集 | 免登录（可选 `KUAISHOU_COOKIE`） |
| **小红书 / RedNote** | `/api/v1/parse/xiaohongshu`（别名 `xhs` / `xhsjx` / `rednote`） | `video` / `image` / `live`：兼容 `xiaohongshu.com` 与 `rednote.com`、`xsec_token` 保持、无水印 CDN 原图、Live Photo 实况、多编码 `video_backup`、客户端 `initial_state` 离线直解；支持 `/api/v1/auth/xiaohongshu/*` Web 扫码登录与 `include_comments`/`comments_data` 评论及评论图/实况（`extra.media_items`） | 免登录（可选扫码会话、`XIAOHONGSHU_COOKIE` 或 `REDNOTE_COOKIE`） |
| **哔哩哔哩** | `/api/v1/parse/bilibili`（别名 `bili` / `b23` / `bili2233`） | `video`：`b23.tv`/`BV`/`av` 全兼容、免登录 `buvid3` + `finger/spi` 自愈、按需单分 P 取流（支持 `?p=N`）、分集与合集元数据 | 免登录（可选 `BILIBILI_COOKIE` 解锁高码率） |
| **微博** | `/api/v1/parse/weibo`（别名 `wb` / `weibo_v`） | `video` / `image` / `live`：组件接口 4K～360P 多画质 `video_backup` + 自动新浪 Visitor 访客握手降级 + 移动端图文/实况 | 免登录（可选 `WEIBO_COOKIE`） |
| **今日头条** | `/api/v1/parse/toutiao` | `video` / `image`：`RENDER_DATA` Base64 多画质无水印直链与微头条多图 | 免登录（可选 `TOUTIAO_COOKIE`） |
| **皮皮虾** | `/api/v1/parse/pipixia`（别名 `ppxia` / `ppx`） | `video` / `image`：优先提取 `origin_video_download` 无水印原片与图集图片 | 免登录 |
| **皮皮搞笑** | `/api/v1/parse/pipigx`（别名 `ippzone`） | `video` / `image`：无水印视频直链与纯图文帖原图提取 | 免登录 |
| **最右** | `/api/v1/parse/zuiyou`（别名 `izuiyou`） | `video` / `image`：兼容 `izuiyou.com` 与 `xiaochuankeji.cn`，支持多视频、图文与语音元数据 | 免登录 |
| **网易云音乐** | `/api/v1/parse/netease`（别名 `wyy` / `music163`） | 音乐解析（3.0 封装）：纯标准库 `eapi` 加密，支持 `163cn.tv`/`music.163.com`/纯 ID、7 档音质 `level`、3 路并发获取直链/详情/双语歌词 | 免登录（可选 `NETEASE_COOKIE` 解锁无损/母带） |

---

## 📦 项目结构

```text
short_videos/
├── cmd/
│   └── shortvideos/
│       └── main.go                # 单二进制服务入口（装配日志、13 平台注册表、HTTP 服务与优雅停机）
├── internal/
│   ├── contract/                  # 统一 JSON 格式 3.0 强类型契约、状态码归一化、东八区时间与大小格式化
│   ├── ssrf/                      # net/netip 公网地址判定、scheme-port 绑定、非法字符/混淆 IP 拦截与防重绑定 DialContext
│   ├── httpx/                     # Keep-Alive 连接池、TLS 1.2+、32KiB 响应头上限、默认禁隐式 Proxy、单 Location 重定向与 URL 提取
│   │   └── httpxtest/             #   离线单测域名透明重写辅助包（不进入生产二进制）
│   ├── shareurl/                  # 13 平台精确主机白名单、凭据主域边界（AllowsCredentials）与受控同平台短链展开单一规则源
│   ├── registry/                  # 统一 Parser / Matcher 接口、无裸词聚合分发与单平台前置域名闸门
│   ├── proxy/                     # 零缓冲 403 防盗链流式代理（Range/206、HEAD 探测、多平台 auto Referer）
│   ├── server/                    # 中间件链（Panic 恢复/slog/CORS/IP 限流/API Key）及现代 REST 路由挂载
│   └── platforms/                 # 13 个独立平台解析实现与离线 httptest 回归单测
│       ├── bilibili/
│       ├── doubao/                #   含 qaab.go（纯标准库 SHA-512 + AES-128-CBC qAAB 原画解密）
│       ├── douyin/
│       ├── douyinhome/
│       ├── jimeng/
│       ├── kuaishou/
│       ├── netease/               #   含 crypto.go（纯标准库 MD5 + AES-128-ECB eapi 协议加密）
│       ├── pipigx/
│       ├── pipixia/
│       ├── toutiao/
│       ├── weibo/
│       ├── xiaohongshu/
│       └── zuiyou/
├── docs/
│   ├── openapi.yaml               # OpenAPI 3.0.3 完整接口规范（已通过 embed.go 挂载至 /openapi.yaml 与 /api/v1/openapi.yaml）
│   ├── embed.go                   # 标准库 go:embed 嵌入 openapi.yaml（单一事实源）
│   ├── 视频解析统一JSON格式3.0.md    # 对外 API 数据契约规范（中文）
│   ├── Unified-Video-Parsing-JSON-Format-3.0.md
│   ├── GO_USAGE.md                # Go 版完整部署、环境变量与接口文档
│   └── GO_REFACTOR_ANALYSIS.md    # 遗留痛点深度审计与 Go 重构技术报告
├── download_whitelist.txt         # 可选代理 CDN 域名白名单数据文件
├── go.mod                         # Go 1.27 模块定义（零第三方依赖）
├── README.md / README_EN.md
└── LICENSE                        # MIT 许可证
```

---

## 🚀 编译部署与配置说明

### 1. 环境要求与构建运行

仅需 **Go 1.27+**，无需安装任何外部库或 C 编译器：

```bash
# 1) 运行静态检查与全量离线单元测试
go vet ./...
go test -count=1 ./...

# 2) 开发环境直接启动（默认监听 :8080）
go run ./cmd/shortvideos

# 3) 编译生产环境静态单二进制（Linux amd64 示例）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/shortvideos ./cmd/shortvideos

# Windows amd64 编译示例
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/shortvideos.exe ./cmd/shortvideos
```

服务支持 `SIGINT` / `SIGTERM` 优雅停机（自动排空进行中的请求后退出）。

### 2. 核心服务环境变量

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `LISTEN_ADDR`（或 `ADDR`） | `:8080` | 完整 TCP 监听地址（例如 `127.0.0.1:8080` 或 `0.0.0.0:9000`），优先级高于 `PORT` |
| `PORT` | `8080` | 监听端口号（当 `LISTEN_ADDR` / `ADDR` 未设置时生效） |
| `API_KEY` | 空（不鉴权） | 设置后开启常量时间访问鉴权；客户端通过 `X-API-Key` 请求头、`Authorization: Bearer <KEY>` 或 `?key=` 传入，失败返回 `code: 401` 与 `data: []` |
| `PARSE_TIMEOUT_SEC` | `25` | 单次解析请求超时秒数（在线开启 `include_comments=1` 且配置值位于 `[15, 60)` 时自动扩容至 `60s`） |
| `AUTH_TIMEOUT_SEC` | `30` | 单次 Web 扫码创建二维码或状态轮询超时秒数 |
| `PROXY_TIMEOUT_SEC` | `300` | 单次流式媒体代理最大传输秒数 |
| `MAX_PARSE_BODY_BYTES` | `4194304`（4 MiB） | 解析端点 `POST` 请求体字节上限（容纳客户端 `initial_state` 与多页离线 `comments_data` JSON） |
| `RATE_LIMIT_RPS` | `30` | 单客户端 IP 每秒令牌补充速率（设为 `0` 关闭限流；开启时 `/api/v1/auth/*/qrcode/create` 额外施加更严格的 `0.2 RPS / Burst 3` 防滥用限流） |
| `RATE_LIMIT_BURST` | `60` | 单客户端 IP 突发令牌桶上限（超限返回 `code: 429` 与 `data: []`） |
| `TRUST_PROXY_HEADERS` | `false` | 部署在受信任反向代理后时设为 `true`，才读取 `X-Forwarded-For` / `X-Real-IP` |
| `PROXY_WHITELIST_FILE` | 空（允许所有公网 80/443 域名） | 可选代理目标白名单文件路径（例如 `./download_whitelist.txt`） |
| `PROXY_ALLOWED_SUFFIXES` | 空 | 可选逗号分隔的代理允许域名后缀（例如 `douyinvod.com,douyinpic.com,byteimg.com,ibytedtos.com,zjcdn.com,weibocdn.com,sinaimg.cn,bilivideo.com,xhscdn.com,rednotecdn.com`） |
| `LOG_LEVEL` | `info` | 日志级别：`debug` / `info` / `warn` / `error` |
| `LOG_FORMAT` | `json` | 结构化日志格式：`json` 或 `text` |

### 3. 平台凭证环境变量（按需选配）

单次请求也可通过请求头 `X-Platform-Cookie`（或小红书国际版 `X-Rednote-Cookie`、豆包专属 `X-Tt-Token-Supplement`）及参数 `cookie` 临时覆盖；所有业务 Cookie 均受 `internal/shareurl.AllowsCredentials` 严格约束，**短链展开阶段绝不发送业务 Cookie**，仅向经校验的 HTTPS 平台主域附带：

| 环境变量 | 对应平台 | 说明 |
| --- | --- | --- |
| `DOUYIN_COOKIE` | `douyinhome` / `douyin` | 抖音主页批量解析与单作品 `include_comments=1` 评论抓取的备用登录 Cookie（单作品不含评论 100% 免填；优先级：`请求 Cookie > 抖音 Web 扫码持久化会话 > DOUYIN_COOKIE`） |
| `DOUBAO_COOKIE` | `doubao` | 豆包直接视频分享（无内嵌 `fallback_api` 需调 `get_video_model` 时）登录 Cookie |
| `DOUBAO_TOKEN_SUPPLEMENT` | `doubao` | 豆包 `x-tt-token-supplement` 凭证（与 `DOUBAO_COOKIE` 二选一；对话分享自带 `fallback_api` 时均无需配置） |
| `BILIBILI_COOKIE` | `bilibili` | 可选，含 `SESSDATA` 时解锁 B 站 1080P+ 高码率流 |
| `NETEASE_COOKIE` | `netease` | 可选，含 `MUSIC_U` 时解锁网易云 `lossless` / `hires` / `jymaster` 高音质 |
| `WEIBO_COOKIE` | `weibo` | 可选，自定义微博 Cookie（不填自动走新浪 Visitor 访客握手获取临时凭证） |
| `KUAISHOU_COOKIE` | `kuaishou` | 可选，快手备用 Cookie |
| `XIAOHONGSHU_COOKIE` | `xiaohongshu` | 可选，小红书主域（`xiaohongshu.com`）备用 Cookie |
| `REDNOTE_COOKIE` | `xiaohongshu`（`rednote`） | 可选，RedNote 国际域（`rednote.com`）独立 Cookie（与 `XIAOHONGSHU_COOKIE` 严格隔离，亦可通过 `X-Rednote-Cookie` 请求头传入） |
| `TOUTIAO_COOKIE` | `toutiao` | 可选，今日头条备用 Cookie |
| `JIMENG_COOKIE` | `jimeng` | 可选，即梦 AI 备用 Cookie |

### 4. Web 扫码登录与无头浏览器环境变量（抖音 / 小红书）

通过纯 Go 标准库本地回环 CDP 客户端驱动本机已安装的 Chrome / Chromium / Edge，无需 Node.js 或 Playwright；单作品默认解析不启动浏览器：

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `DOUYIN_SESSION_DIR` | `<UserConfigDir>/short_videos/douyin` | 抖音 Web 扫码登录会话持久化目录（`0700` 目录 + `0600` 原子写入，供抖音评论与 `douyinhome` 共享复用） |
| `DOUYIN_BROWSER_BIN` | 自动探测本机 Chrome / Chromium / Edge | 显式指定抖音扫码登录与评论抓取使用的浏览器可执行文件路径 |
| `DOUYIN_BROWSER_PROXY` | 空 / `direct`（默认 `--no-proxy-server`） | 抖音无头浏览器代理模式：`""`/`direct`、`system` 或显式代理 URL |
| `XHS_SESSION_DIR` | `<UserConfigDir>/short_videos/xiaohongshu` | 小红书 Web 扫码登录会话持久化目录 |
| `XHS_BROWSER_BIN` | 自动探测本机 Chrome / Chromium / Edge | 显式指定小红书扫码登录与登录态评论抓取使用的浏览器可执行文件路径 |
| `XHS_BROWSER_PROXY` | 空 / `direct`（默认 `--no-proxy-server`） | 小红书无头浏览器代理模式：`""`/`direct`、`system` 或显式代理 URL |

---

## 📡 快速调用与 3.0 响应示例

### 1. 现代聚合、批量与认证路由（支持整段分享口令，GET / POST JSON / Form / 纯文本）

- 单条聚合与指定平台解析：`GET|POST /api/v1/parse`、`GET|POST /api/v1/parse/{platform}`
- 批量并发解析与链接提取：`POST /api/v1/parse/batch`（单次解析最多 10 条、`extract_only: true` 最多提取 50 条）
- OpenAPI 3.0.3 在线接口规范：`GET|HEAD /openapi.yaml`、`GET|HEAD /api/v1/openapi.yaml`（源文件 [docs/openapi.yaml](./docs/openapi.yaml)，免 `API_KEY` 读取，可直接导入 Swagger UI / Apifox / Postman）
- 平台 Web 扫码登录与会话管理（支持 `douyin`/`dy`、`xiaohongshu`/`xhs`/`rednote`；未设 `API_KEY` 时自动禁用通配 `CORS: *` 并拦截跨站 `Sec-Fetch-Site: cross-site` 请求）：
  - `GET|POST /api/v1/auth/{platform}/qrcode/create`（创建扫码会话与二维码，额外受独立防滥用 IP 限流保护）
  - `GET|HEAD /api/v1/auth/{platform}/qrcode/image`（获取 PNG 二维码图片流）
  - `GET|POST /api/v1/auth/{platform}/qrcode/status`（轮询扫码状态并完成会话持久化）
  - `GET|HEAD /api/v1/auth/{platform}/session`（查询脱敏登录态摘要，绝不返回 Cookie 明文）
  - `POST|DELETE /api/v1/auth/{platform}/logout`（退出登录并清理内存与磁盘会话）

```bash
# POST JSON（推荐，天然避免嵌套链接转义；开启 include_comments=true 可一并提取评论与评论图/实况）
curl -X POST "http://127.0.0.1:8080/api/v1/parse" \
  -H "Content-Type: application/json" \
  -d '{"url": "7.79 复制打开抖音，看看【作品】https://v.douyin.com/xxxx/ 快来看！"}'

# 批量解析（或设置 "extract_only": true 仅提取识别链接）
curl -X POST "http://127.0.0.1:8080/api/v1/parse/batch" \
  -H "Content-Type: application/json" \
  -d '{"urls": ["https://v.douyin.com/xxxx/", "https://b23.tv/BV1xx411c7mD"]}'

# 抖音 Web 扫码登录（登录后单作品评论与 douyinhome 主页解析自动复用持久化会话）
curl -X POST "http://127.0.0.1:8080/api/v1/auth/douyin/qrcode/create"
curl "http://127.0.0.1:8080/api/v1/auth/douyin/qrcode/status?session_id=dy_qr_xxxx"
curl "http://127.0.0.1:8080/api/v1/auth/douyin/session"
```

### 2. 单平台与进阶参数示例

```bash
# 哔哩哔哩指定分 P（?p=2）
curl "http://127.0.0.1:8080/api/v1/parse/bilibili?url=https://www.bilibili.com/video/BV1xx411c7mD&p=2"

# 网易云音乐指定音质（standard / exhigh / lossless / hires / sky / jyeffect / jymaster）
curl "http://127.0.0.1:8080/api/v1/parse/netease?url=https://music.163.com/song?id=186016&level=exhigh"

# 豆包 AI：对话分享直接传 share_id（免凭证提取原图或 qAAB 原画视频）
curl -X POST "http://127.0.0.1:8080/api/v1/parse/doubao" \
  -H "Content-Type: application/json" \
  -d '{"share_id": "a27174e7c9908"}'

# 豆包 AI：直接视频分享链接（通过请求头传入 x-tt-token-supplement，可选 mode=video/duihua）
curl "http://127.0.0.1:8080/api/v1/parse/doubao?url=https%3A%2F%2Fwww.doubao.com%2Fvideo-sharing%3Fshare_id%3D57216634472798210%26video_id%3Dv0269cg10004..." \
  -H "X-Tt-Token-Supplement: <YOUR_TOKEN_SUPPLEMENT>"
```

### 3. 403 防盗链流式代理（支持 `Range/206`、自动 `Referer` 与 `mediatype` 提示）

```bash
# 明文 url（或 Base64 proxyurl）+ 自动匹配平台 Referer + Range 分段流式拉取（支持 type=auto/rednote/douyin/... 及 mediatype=image/video/audio）
curl -H "Range: bytes=0-1048575" -o chunk.mp4 \
  "http://127.0.0.1:8080/api/v1/proxy?url=https%3A%2F%2Fv26-web.douyinvod.com%2Fxxx%2Fvideo.mp4&type=auto"

# 附加 dl=1 触发浏览器附件下载头
curl -OJ "http://127.0.0.1:8080/api/v1/proxy?url=https%3A%2F%2Ff.video.weibocdn.com%2Fxxx.mp4&type=weibo&dl=1"
```

### 4. 标准响应示例（统一 JSON 格式 3.0）

> 完整字段定义、图集（`type: "image"`）/ 实况（`type: "live"`）空值约定与错误码表详见 **[视频解析统一 JSON 格式 3.0](./docs/视频解析统一JSON格式3.0.md)**。业务失败时 `data` 严格固定为空数组 `[]`（例如 `{"code":400,"msg":"请输入有效的链接","data":[]}`）。

```json
{
  "code": 200,
  "msg": "解析成功",
  "data": {
    "type": "video",
    "title": "示例视频标题",
    "desc": "示例视频描述",
    "author": {
      "name": "示例作者",
      "id": "author_001",
      "avatar": "https://example.com/avatar.jpg"
    },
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
    "video_backup": [
      {
        "label": "1080p",
        "quality": "1080p",
        "url": "https://example.com/video_1080p.mp4?mime_type=video_mp4",
        "bit_rate": 2500000,
        "width": 1920,
        "height": 1080,
        "format": "mp4",
        "codec": "h265",
        "quality_type": 8,
        "gear_name": "normal_1080_0",
        "size": 8388608,
        "size_label": "8.00MB"
      }
    ],
    "music": {
      "title": "示例背景音乐",
      "author": "示例音乐作者",
      "url": "https://example.com/music.mp3",
      "cover": "https://example.com/music_cover.jpg"
    },
    "extra": {
      "aweme_id": "7345678901234567891",
      "video_id": "v0200fg10000xxxx",
      "statistics": {
        "play_count": 125800,
        "digg_count": 3200,
        "comment_count": 185,
        "share_count": 410,
        "collect_count": 620
      }
    }
  }
}
```

---

## 🔗 生态联动：API 计费网关兼容

本服务输入输出严格遵循 [视频解析统一 JSON 格式 3.0](./docs/视频解析统一JSON格式3.0.md)，提供规范的 `/api/v1/*` REST 接口与 [OpenAPI 3.0.3 规范](./docs/openapi.yaml)，可直接作为开源 API 计费网关系统 **bugpkapi**（[bugpkapi-new-go](https://github.com/jiuhunwl/bugpkapi-new-go) / [bugpkapi-new-vue](https://github.com/jiuhunwl/bugpkapi-new-vue) / [bugpkapi-new-docs](https://github.com/jiuhunwl/bugpkapi-new-docs)）的高性能解析上游，无缝对接 API Key 签发、套餐计费、限额与用量统计。

---

## 📄 许可证

本项目采用 **MIT 许可证** — 详见 [LICENSE](./LICENSE) 文件。
