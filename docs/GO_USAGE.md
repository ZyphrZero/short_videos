# `short_videos` Go 重构版架构与使用手册

> **运行时要求**：Go `1.27+`（**零第三方外部依赖**，仅依赖 Go 标准库，单二进制跨平台开箱即用）  
> **数据契约**：严格遵循 [视频解析统一 JSON 格式 3.0](./视频解析统一JSON格式3.0.md)  
> **重构分析报告**：详见 [GO_REFACTOR_ANALYSIS.md](./GO_REFACTOR_ANALYSIS.md)

---

## 一、核心特性与架构概览

1. **零依赖单二进制部署**：将原仓库分散的 PHP 脚本、Cloudflare Workers 脚本及异构 Python/Flask 服务（网易云音乐 `wyy.py`）统一收敛为单个 Go 原生可执行文件，无需 PHP-FPM、Nginx Rewrite、Composer 或 Python C 扩展。
2. **进程内聚合路由与单一域名规则源**：`internal/shareurl` 统一维护 13 平台精确主机白名单（无裸关键词子串匹配、拒绝媒体 CDN 误路由）与凭据主域边界；`internal/registry` 直接在内存完成分享口令 URL 提取、聚合精确识别及单平台入口前置校验（未知域或跨平台域零出站请求直接返回 `400`），彻底消除原 `api/sv.php` 的本地 HTTP 自回环请求开销与 `Host` 头 SSRF 风险。
3. **100% 新旧双轨路由兼容**：同时提供现代 RESTful `/api/v1/*` 接口与全部原有 `/api/*.php`、`/api/wyy.py`、`/Song_V1` 路径别名，下游计费网关（如 `bugpkapi`）与存量客户端**零改代码平滑切换**。
4. **纵深安全防护与凭据隔离**：
   - 上游请求全面启用 **TLS 1.2+ 严格证书校验**、**32 KiB 响应头上限** 与 `io.LimitReader` 响应体上限（防 OOM 与 Gzip 解压炸弹）；带 `ssrf.Guard` 的默认 `httpx` 客户端与 `proxy` 均显式设置 `Proxy: nil`，禁用隐式 `HTTP_PROXY` 环境变量以防绕过 SSRF Guard；
   - `internal/ssrf` 校验 URL 长度（`<= 8192`）、空白/控制字符/反斜杠、默认 `http:80`/`https:443` scheme-port 一致性及 `net/netip` IPv4/IPv6/IPv4-mapped IPv6 公网单播地址（拦截回环、私网、链路本地、CGNAT、阿里云/AWS 云元数据及八进制/十六进制/十进制混淆地址），并在 `DialContext` 层**逐跳锁定已验证公网 IP** 彻底防御 DNS Rebinding 与 302 跳转 SSRF；
   - `internal/shareurl.Resolve` 统一受控展开已登记短链（3～4 跳上限、独立 5 秒预算、环路检测、逐跳同平台与拆包二次校验、仅认 `301/302/303/307/308` 且拒绝多 `Location` 头、短链阶段零业务 Cookie 发送）；非短链无合法作品路径零网络请求拒绝；业务 Cookie 仅在命中 `shareurl.AllowsCredentials` 的 HTTPS 平台主域时发送（绝不发往 `v.kuaishou.com`、`v.m.chenzhongtech.com`、`xhslink.*`、`xhs.com` 等非主域）；
   - 内置可选常量时间 `X-API-Key` 鉴权、按 IP 令牌桶限流（自动清理过期桶防内存泄漏）、CORS `OPTIONS -> 204` 预检、Panic 自动恢复与 `log/slog` 结构化日志。
5. **融合增强版 403 流式代理**：融合 `api/svproxyurl.php` 与 `cf_sv_proxy/worker.js`，支持明文 `url` 与 Base64 `proxyurl`、`type=auto` 多平台自动匹配 `Referer`、跨 302 跳保持 `Referer`、`Range` / `206 Partial Content` 拖动播放、`HEAD` 探测与 `dl=1` 下载触发。

### 项目包结构

```text
short_videos/
├── cmd/shortvideos/           # 单二进制主程序入口（装配 13 平台、代理与优雅停机服务）
├── internal/
│   ├── contract/              # 3.0 JSON 契约（16 固定基础字段、失败 data:[]、东八区时间、文件大小格式化）
│   ├── ssrf/                  # net/netip 公网地址校验、scheme-port 绑定、非法字符/混淆 IP 拦截、IP 锁定 DialContext
│   ├── httpx/                 # Keep-Alive 连接池、严格 TLS、32KiB 响应头上限、默认禁隐式 Proxy、单 Location 重定向与 URL 提取
│   │   └── httpxtest/         #   离线测试域名透明重写辅助包（不引入生产二进制）
│   ├── shareurl/              # 13 平台精确主机白名单、凭据主域边界（AllowsCredentials）与受控短链展开单一规则源
│   ├── registry/              # 统一 Parser / Matcher 接口、无裸词聚合分发与单平台前置域名校验闸门
│   ├── proxy/                 # 零缓冲流式 403 防盗链代理（支持 Range/206、HEAD、auto Referer）
│   ├── server/                # HTTP 中间件链、现代 /api/v1/* 路由与传统 PHP/Python 兼容路由
│   └── platforms/             # 13 大平台独立解析包（均配备离线 httptest 单元测试）
│       ├── douyin/            #   抖音（免 Cookie 视频/图集/实况 + 原画 302 + 多码率备份）
│       ├── douyinhome/        #   抖音主页批量作品解析
│       ├── doubao/            #   豆包 AI（单视频 + 对话无水印图文/视频提取）
│       ├── jimeng/            #   即梦 AI（无水印视频 + 图集）
│       ├── kuaishou/          #   快手（视频 + 图集）
│       ├── xiaohongshu/       #   小红书（视频 + 原图图集 + Live Photo 实况）
│       ├── bilibili/          #   哔哩哔哩（免登录开箱即用 + 可选 Cookie 高码率 + 分 P/合集元数据）
│       ├── weibo/             #   微博（多画质组件接口 + 自动访客 Visitor 降级 + 图文/实况）
│       ├── toutiao/           #   今日头条（多画质视频 + 微头条图集）
│       ├── pipixia/           #   皮皮虾（无水印原视频 + 图集）
│       ├── pipigx/            #   皮皮搞笑（视频 + 图文）
│       ├── zuiyou/            #   最右（视频 + 图文 + 语音元数据）
│       └── netease/           #   网易云音乐（纯标准库 AES-ECB/MD5 eapi + 3 路并发详情/歌词/音质）
└── docs/
    ├── GO_REFACTOR_ANALYSIS.md
    ├── GO_USAGE.md
    └── 视频解析统一JSON格式3.0.md
```

---

## 二、编译、测试与运行

### 1. 运行静态检查与离线单元测试

```bash
go vet ./...
go test -v ./...
```

### 2. 本地直接运行

```bash
go run ./cmd/shortvideos
```

服务默认监听 `:8080`（可通过 `PORT` 或 `LISTEN_ADDR` 修改），收到 `SIGINT`（Ctrl+C）或 `SIGTERM` 时自动执行优雅停机，等待进行中的请求完成后退出。

### 3. 编译生产单二进制

```bash
# Linux amd64（推荐静态无 CGO 编译，可直接放入 scratch / distroless / alpine 镜像）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/shortvideos ./cmd/shortvideos

# Windows amd64
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/shortvideos.exe ./cmd/shortvideos

# macOS Apple Silicon (arm64)
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/shortvideos ./cmd/shortvideos
```

---

## 三、环境变量配置清单

> **安全准则**：严禁在代码或配置文件中硬编码真实 Cookie 或密钥，所有凭证均通过环境变量或请求头动态注入。

### 1. 服务与中间件配置

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `PORT` | `8080` | 监听端口（当 `LISTEN_ADDR` / `ADDR` 未设置时生效） |
| `LISTEN_ADDR` / `ADDR` | `:8080` | 完整监听地址，例如 `127.0.0.1:8080` 或 `0.0.0.0:9000` |
| `API_KEY` | 空（不启用鉴权） | 设置后开启访问鉴权；客户端需在 `X-API-Key` 请求头（推荐）、`Authorization: Bearer <KEY>` 或 `?key=` 中携带密钥，校验失败返回 `{"code":401,"msg":"...","data":[]}` |
| `PARSE_TIMEOUT_SEC` | `25` | 单次解析请求上下文超时时间（秒） |
| `PROXY_TIMEOUT_SEC` | `300` | 单次媒体流式代理最大传输时间（秒） |
| `RATE_LIMIT_RPS` | `30` | 单客户端 IP 每秒令牌补充速率（设为 `0` 关闭限流） |
| `RATE_LIMIT_BURST` | `60` | 单客户端 IP 突发令牌桶容量；超限返回 `{"code":429,"msg":"...","data":[]}` |
| `TRUST_PROXY_HEADERS` | `false` | 部署在受信任反向代理（Nginx/Cloudflare）后时设为 `true`，才信任 `X-Forwarded-For` / `X-Real-IP` 提取真实客户端 IP |
| `PROXY_WHITELIST_FILE` | 空（允许所有公网 80/443 域名） | 可选代理目标白名单文件路径（可直接指向仓库自带的 `download_whitelist.txt`） |
| `PROXY_ALLOWED_SUFFIXES` | 空 | 可选逗号分隔的代理允许域名后缀，例如 `douyinvod.com,douyinpic.com,weibocdn.com,sinaimg.cn,bilivideo.com,xhscdn.com` |
| `LOG_LEVEL` | `info` | 结构化日志级别：`debug` / `info` / `warn` / `error` |
| `LOG_FORMAT` | `json` | 日志输出格式：`json`（默认）或 `text` |

### 2. 平台可选 / 增强 Cookie 环境变量

除 **`douyinhome`（抖音主页批量接口）** 因上游风控必须提供登录 Cookie 外，其余 **12 个平台均免 Cookie 开箱即用**；提供可选 Cookie 仅用于解锁更高画质或会员无损音质。此外，单次请求也可通过请求头 `X-Platform-Cookie` 或参数 `cookie` 临时覆盖。所有业务 Cookie 均由 `internal/shareurl.AllowsCredentials` 严格隔离，短链展开阶段绝不发送业务 Cookie，仅向经校验的 HTTPS 平台主域附带（例如快手仅限 `kuaishou.com`/`www.kuaishou.com`/`m.kuaishou.com`，绝不发往 `v.kuaishou.com` 或 `v.m.chenzhongtech.com`；小红书仅限 `xiaohongshu.com`/`www.xiaohongshu.com`/`m.xiaohongshu.com`，绝不发往 `xhslink.*` 或 `xhs.com`）。

| 环境变量 | 适用平台 | 是否必填 | 用途说明 |
| --- | --- | :---: | --- |
| `DOUYIN_COOKIE` | `douyinhome` | 主页必填 | 抖音主页作品 feed 批量拉取所需的登录 Cookie（抖音单作品解析免 Cookie） |
| `BILIBILI_COOKIE` | `bilibili` | 可选 | 填入含 `SESSDATA` 的 Cookie 可解锁 1080P+/高码率视频流（不填自动走免登录 `buvid3` 流程） |
| `NETEASE_COOKIE` | `netease` | 可选 | 填入含 `MUSIC_U` 的 Cookie 可解锁无损 `lossless` / `hires` / `jymaster` 高音质 |
| `WEIBO_COOKIE` | `weibo` | 可选 | 微博自定义 Cookie（不填自动执行新浪 Visitor 访客握手获取临时凭证） |
| `KUAISHOU_COOKIE` | `kuaishou` | 可选 | 快手高风控场景备用 Cookie |
| `XIAOHONGSHU_COOKIE` | `xiaohongshu` | 可选 | 小红书备用 Cookie |
| `TOUTIAO_COOKIE` | `toutiao` | 可选 | 今日头条备用 Cookie |
| `DOUBAO_COOKIE` | `doubao` | 对话免填 / 视频分享二选一 | 豆包直接视频分享（无 `fallback_api` 需调 `get_video_model` 时）登录 Cookie，与 `DOUBAO_TOKEN_SUPPLEMENT` 二选一 |
| `DOUBAO_TOKEN_SUPPLEMENT` | `doubao` | 对话免填 / 视频分享二选一 | 豆包 `x-tt-token-supplement` 凭证值（等价于 `DOUBAO_COOKIE`，单次请求也可通过请求头 `X-Tt-Token-Supplement` 传入） |
| `JIMENG_COOKIE` | `jimeng` | 可选 | 即梦 AI 备用 Cookie |

---

## 四、新旧路由完整对照表

### 1. 系统、聚合与代理路由

| 功能说明 | 现代 REST 路由（推荐） | 100% 兼容传统路由 | 支持方法 |
| --- | --- | --- | --- |
| 健康探针（免鉴权/免限流） | `/healthz` | — | `GET`, `HEAD` |
| 已注册平台能力发现 | `/api/v1/platforms` | — | `GET`, `HEAD` |
| **聚合自动识别平台解析** | `/api/v1/parse` | `/api/sv.php` | `GET`, `POST`, `OPTIONS` |
| **指定平台解析** | `/api/v1/parse/{platform}` | 见下方单平台表 | `GET`, `POST`, `OPTIONS` |
| **403 防盗链流式媒体代理** | `/api/v1/proxy` | `/api/svproxyurl.php`、`/proxy` | `GET`, `HEAD`, `POST`, `OPTIONS` |

### 2. 13 大平台单平台路由对照表

| 序号 | 平台名称 | Canonical `{platform}`（支持别名） | 现代 REST 路由 | 100% 兼容原 PHP / Python 路由 |
| :---: | --- | --- | --- | --- |
| 1 | 抖音（视频/图集/实况） | `douyin`（`dy`） | `/api/v1/parse/douyin` | `/api/douyin/douyin.php` |
| 2 | 抖音主页批量解析 | `douyinhome`（`douyin-home`） | `/api/v1/parse/douyinhome` | `/api/douyin-home/home.php` |
| 3 | 快手 | `kuaishou`（`ks`） | `/api/v1/parse/kuaishou` | `/api/kuaishou/ksjx.php` |
| 4 | 小红书 | `xiaohongshu`（`xhs`） | `/api/v1/parse/xiaohongshu` | `/api/xiaohongshu/xhsjx.php` |
| 5 | 哔哩哔哩 | `bilibili`（`bili`, `b23`） | `/api/v1/parse/bilibili` | `/api/bilibili/bilibili.php`、`/api/bilibili/index.php` |
| 6 | 微博 | `weibo`（`wb`） | `/api/v1/parse/weibo` | `/api/weibo.php`、`/api/weibo_v.php` |
| 7 | 今日头条 | `toutiao` | `/api/v1/parse/toutiao` | `/api/toutiao.php` |
| 8 | 皮皮虾 | `pipixia`（`ppxia`, `ppx`） | `/api/v1/parse/pipixia` | `/api/ppxia.php` |
| 9 | 皮皮搞笑 | `pipigx` | `/api/v1/parse/pipigx` | `/api/pipigx.php` |
| 10 | 最右 | `zuiyou`（`izuiyou`） | `/api/v1/parse/zuiyou` | `/api/zuiyou.php` |
| 11 | 网易云音乐 | `netease`（`wyy`, `music163`） | `/api/v1/parse/netease` | `/api/wyy.py`、`/api/wyy`、`/api/Song_V1`、`/Song_V1` |
| 12 | 豆包 AI（对话原图 + 无水印原画视频） | `doubao` | `/api/v1/parse/doubao` | `/api/doubao/api.php`（兼容旧路径 `/api/doubao/video/api.php`、`/api/doubao/duihua/duihua.php`） |
| 13 | 即梦 AI | `jimeng`（`jimengai`） | `/api/v1/parse/jimeng` | `/api/jimengai/index.php` |

---

## 五、API 调用示例

### 1. 聚合解析（自动识别整段分享文案）

**GET 请求**：
```bash
curl "http://127.0.0.1:8080/api/v1/parse?url=https%3A%2F%2Fv.douyin.com%2Fxxxx%2F"
```

**POST JSON 请求（推荐，天然避免嵌套 URL 转义问题，并支持 19 位长数字字符串 ID）**：
```bash
curl -X POST "http://127.0.0.1:8080/api/v1/parse" \
  -H "Content-Type: application/json" \
  -H "X-API-Key: your-optional-api-key" \
  -d '{"url": "7.79 复制打开抖音，看看【作品】https://v.douyin.com/xxxx/ 快来看！"}'
```

**POST 纯文本分享口令**：
```bash
curl -X POST "http://127.0.0.1:8080/api/v1/parse" \
  -H "Content-Type: text/plain; charset=utf-8" \
  -d "小红书分享 https://www.xiaohongshu.com/explore/65a1b2c3?xsec_token=abc，复制打开App"
```

### 2. 平台专属可选参数示例

- **哔哩哔哩指定分 P（`p` 或 `page`）**：
  ```bash
  curl "http://127.0.0.1:8080/api/v1/parse/bilibili?url=https://www.bilibili.com/video/BV1xx411c7mD&p=2"
  ```
- **网易云音乐指定音质（`level` 或 `quality`：`standard` / `exhigh` / `lossless` / `hires` / `sky` / `jyeffect` / `jymaster`）**：
  ```bash
  curl "http://127.0.0.1:8080/api/v1/parse/netease?url=https://music.163.com/song?id=186016&level=exhigh"
  ```
- **抖音主页批量解析（指定数量 `count` 并通过请求头传入 Cookie）**：
  ```bash
  curl "http://127.0.0.1:8080/api/v1/parse/douyinhome?url=https://www.douyin.com/user/MS4wLjABAAAA...&count=18" \
    -H "X-Platform-Cookie: <YOUR_DOUYIN_COOKIE>"
  ```
- **豆包 AI 对话原图与无水印原画视频（支持分享链接或直接传 `share_id`，直接视频分享支持 `X-Tt-Token-Supplement` 或 Cookie 二选一）**：
  ```bash
  # 对话分享（自带 fallback_api，免任何凭证提取原图或解密 qAAB 原画视频）
  curl -X POST "http://127.0.0.1:8080/api/v1/parse/doubao" \
    -H "Content-Type: application/json" \
    -d '{"share_id": "a27174e7c9908"}'

  # 直接视频分享链接（需配置 DOUBAO_COOKIE / DOUBAO_TOKEN_SUPPLEMENT 或通过请求头传入）
  curl "http://127.0.0.1:8080/api/doubao/api.php?url=https%3A%2F%2Fwww.doubao.com%2Fvideo-sharing%3Fshare_id%3D57216634472798210%26video_id%3Dv0269cg10004..." \
    -H "X-Tt-Token-Supplement: <YOUR_TOKEN_SUPPLEMENT>"
  ```

### 3. 403 防盗链流式代理（`/api/v1/proxy` & `/api/svproxyurl.php`）

支持参数：
- `url`：明文 `http(s)` 媒体直链（或 Base64）；
- `proxyurl`：Base64 编码直链（兼容 URL 标准 Base64 及 `+` 转空格，亦兼容明文直链）；
- `type`：`auto`（默认，按目标 CDN 域名自动匹配平台 `Referer`）或显式指定 `douyin` / `weibo` / `bilibili` / `xiaohongshu` / `kuaishou` / `toutiao` / `pipixia` / `zuiyou` / `netease` / `doubao` / `jimeng`；
- `dl`（或 `download`）：传 `1` / `true` 时添加 `Content-Disposition: attachment` 触发浏览器下载；默认不传或 `0` / `false` 时支持浏览器内联播放与 `Range` 进度条拖动。

```bash
# 1. 自动识别平台 Referer 并支持 Range 分段流式播放
curl -H "Range: bytes=0-1048575" -o part.mp4 \
  "http://127.0.0.1:8080/api/v1/proxy?url=https%3A%2F%2Fv26-web.douyinvod.com%2Fxxx%2Fvideo.mp4&type=auto"

# 2. 兼容原 svproxyurl.php Base64 参数并触发文件下载
curl -OJ "http://127.0.0.1:8080/api/svproxyurl.php?proxyurl=aHR0cHM6Ly9mLnZpZGVvLndlaWJvY2RuLmNvbS94eHgu...&type=weibo&dl=1"
```

### 4. 标准响应结构（3.0 规范）

- **业务成功**：HTTP `200`，`{"code": 200, "msg": "解析成功", "data": { ...16 个标准基础字段 + 可选 video_backup... }}`
- **业务失败**：HTTP `200`（代理非法请求返回 HTTP `400`），`data` **严格固定为空数组 `[]`**：
  ```json
  {"code": 400, "msg": "请输入有效的链接", "data": []}
  ```
- **CORS 预检**：`OPTIONS` 请求固定返回无正文 HTTP `204 No Content`。
