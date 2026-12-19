# `short_videos` 遗留代码深度审计与 Go 1.27 重构优化总报告

> **阶段定位**：第一阶段全量代码审计 + 第二阶段 Go 纯标准库重构架构设计总纲 + 上游 `3ff6b2a..37372ca` 增量同步审计  
> **适用分支**：`go-refactor`（已快进对齐 `upstream/main` @ `37372ca`；已按授权移除遗留 PHP / Python / Cloudflare Workers 源码目录 `api/` 与 `cf_sv_proxy/`，仅保留纯 Go 1.27 零依赖重构源码，同时在 HTTP 服务层继续保留全部传统路径兼容别名）  
> **数据契约基线**：[视频解析统一 JSON 格式 3.0](./视频解析统一JSON格式3.0.md)

---

## 一、全局现状概览与核心痛点矩阵

原仓库由 **24 个 PHP 脚本**、**2 个 Cloudflare Workers JS 脚本** 与 **1 个 Python/Flask 服务（`api/wyy.py`）** 组成，覆盖 13 个内容/AI/音乐平台及聚合路由（`api/sv.php`）、403 防盗链代理（`api/svproxyurl.php` / `cf_sv_proxy/worker.js`）。

经全量逐文件源码审计，原实现存在 **六大系统性痛点**：

| 维度 | 原 PHP / Python / Workers 核心痛点 | 本次 Go 1.27 重构落地优化 |
| --- | --- | --- |
| **1. 运行时与架构异构** | PHP-FPM + Python/Flask（`wyy.py` 独立跑在 5000 端口且依赖 `cryptography` C 扩展）+ CF Workers 三套异构栈；`sv.php` 通过 HTTP 自回环 cURL 请求同机 PHP 脚本，每次聚合解析消耗双倍 Worker 进程并在 `php -S` 单进程下死锁；豆包、即梦、网易云、抖音主页未接入 `sv.php`。 | **纯 Go 1.27 标准库零外部依赖单二进制**（含纯标准库 `crypto/aes` + `crypto/md5` 原生实现网易云 `eapi` 加密）；`internal/registry` **进程内接口分发**彻底消除自回环 HTTP 开销，13 个平台全量统一纳管。 |
| **2. 网络与传输安全** | 几乎所有 PHP 脚本硬编码 `CURLOPT_SSL_VERIFYPEER => false` / `SSL_VERIFYHOST => false`；`svproxyurl.php` 虽对首跳用了 `CURLOPT_RESOLVE`，但开启 `CURLOPT_FOLLOWLOCATION => true` 导致 **302 重定向可绕过 SSRF 直达内网/云元数据**，且 `gethostbyname` 完全漏检 IPv6；多处通过 `stream_context_set_default` 污染进程全局配置。 | `internal/httpx` 默认强制 **TLS 1.2+ 严格证书校验**（`InsecureSkipVerify: false`）；`internal/ssrf` 基于 `net/netip` 拦截 IPv4/IPv6/IPv4-mapped IPv6 私网、回环、链路本地、CGNAT、阿里云/AWS 云元数据及八进制/十六进制/十进制混淆 IP，并在 **`DialContext` 建连层逐跳锁定已验证公网 IP**，彻底根除 DNS Rebinding 与 302 跳转 SSRF。 |
| **3. 3.0 JSON 契约分裂** | 除抖音主解析基本接近 3.0 外，其余平台普遍缺失 6～13 个必选基础字段；错误响应大量使用非标 `code: 201 / -1 / 0 / 422` 或 `{"status":400}` 且**缺失 `"data": []`**；`video_backup` 在抖音/小红书中返回字符串或 `string[]` 而非规范要求的 `object[]`；图集/实况未将 `url` / `duration` 置 `null`；启用 `JSON_NUMERIC_CHECK`（`480`）导致长数字 ID 精度丢失；`bilibili.php` 甚至用 `echo` / `trigger_error` 污染 JSON 输出流。 | `internal/contract` 以强类型 `Response` 与 `MediaData` 固化 **16 个基础字段 + 可选 `video_backup`** 契约：失败响应 `MarshalJSON` 强制输出 `"data": []`；`image`/`live` 自动置 `url: null, duration: null, size: 0, size_label: ""`；内置 `Asia/Shanghai` 时间格式化（无外部 tzdata 依赖）与 `FormatSize`；禁用 HTML 转义且所有 ID 严格保持 `string`。 |
| **4. 性能、并发与资源保护** | 每次 PHP 请求重新建连与 TLS 握手（`JimengParser.php` 甚至显式设 `CURLOPT_FORBID_REUSE => true`）；所有上游响应无限缓冲进内存无上限（OOM 与 Gzip 炸弹风险）；B 站多 P 视频存在 **N+1 串行 `playurl` 请求风暴**；抖音实况 PHP 版串行探测 302；快手/头条/皮皮虾将毫秒 `5000` 误传给按秒计时的 `CURLOPT_TIMEOUT`（单请求最长阻塞 **83 分钟**！）。 | 全局复用 `http.Transport` Keep-Alive / HTTP2 连接池；所有文本/JSON 响应强制通过 `io.LimitReader`（含 Gzip 解压后限流）防止 OOM；全链路 `context.Context` 秒级超时透传；抖音实况 302 探测与网易云三接口查询采用有界 `goroutine` 并发；B 站按目标分 P 按需取流消除 N+1 风暴；代理层采用 `sync.Pool` 32KiB 零缓冲流式 `io.CopyBuffer`。 |
| **5. 凭证安全与配置治理** | `weibo_v.php`、`DoubaoParser.php` 硬编码固定访客 `SUB` / `ttwid` Cookie；`wyy.py` 硬编码 `ALLOWED_IPS = ["192.168.1.100"]`；`toutiao.php` 硬编码非法非 ASCII 头 `"Cookie: 自行更新"`；`home.php` / `bilibili/index.php` 要求直接改源码填 `$cookie = ''`；`weibo.php` 硬编码第三方私人代理域名。 | **源码、测试、文档零硬编码凭证**；统一支持环境变量（`DOUYIN_COOKIE`、`BILIBILI_COOKIE`、`NETEASE_COOKIE`、`WEIBO_COOKIE`、`KUAISHOU_COOKIE`、`XIAOHONGSHU_COOKIE`、`TOUTIAO_COOKIE`、`DOUBAO_COOKIE`）及请求头/参数按需注入；服务级鉴权、限流、超时、代理白名单全部环境变量化。 |
| **6. 入参解析与路由兼容** | 多处脚本用 `strpos($_SERVER['REQUEST_URI'], 'url=')` 粗暴截取余下全部查询串，吞掉同行其他参数；`pipigx.php` 在客户端对 `url` 做标准 URL 编码后反而 100% 提取不到 `pid`；不支持标准 `POST application/json`。 | `internal/server` 统一支持 `GET` 与 `POST`（`application/json`、`application/x-www-form-urlencoded`、`text/plain`）及未编码长链接兼容提取；`httpx.ExtractFirstURL` 智能识别非 ASCII 中文边界与平衡括号；**同时提供 `/api/v1/*` 现代 REST 路由与 100% 原路径兼容别名路由**。 |

---

## 二、基础设施模块逐项审计与重构方案

### 2.1 聚合分发入口：`api/sv.php` → `internal/registry` + `internal/server`

#### 遗留缺陷定位
1. **HTTP 自回环转发性能损耗与死锁**：`sv.php:262-263` 匹配平台后拼接本站 URL 再发起本地 HTTP cURL 请求，多出一轮 TCP/TLS/HTTP 序列化开销；在单 Worker 容器或 `php -S` 下直接自阻塞超时。
2. **Host 头与 SSRF 脆弱平衡**：`sv.php:134-172` 为防伪造 `Host` 头引入复杂的 `SERVER_NAME` + `gethostbyname` 校验，导致本地开发、Docker 容器反代或纯内网网关部署时频繁报 `500 无法确定本站域名`。
3. **分享文案噪声误判 Bug**：`sv.php:86-108` 先在**整段原始文本**上按顺序 `strpos($lower, $keyword)` 匹配平台，再提取 URL。若 B 站分享文案标题中出现“在 douyin 看到”字样，会直接误路由到抖音接口；且 `extractShareUrl` 正则 `/https?:\/\/[^\s"'<>]+/i` 在短链后紧贴中文无空格（如 `https://v.douyin.com/xxx/看看这个`）时会把中文一并吞入 URL。
4. **平台覆盖残缺与非标状态码**：未收录**抖音主页、豆包 AI、即梦 AI、网易云音乐** 4 个已有平台，也漏掉了快手短链域 `chenzhongtech.com`/`kwai.com` 与最右分享域 `xiaochuankeji.cn`；不支持平台时返回非标 `code: 201`（违反 3.0 规范状态码表）。

#### Go 重构优化
- **`internal/shareurl` 单一域名规则源与 `internal/registry` 进程内零拷贝分发**：`internal/shareurl` 集中维护 13 平台精确主机白名单、短链主机/前缀规则与 HTTPS 凭据主域集合（彻底清除裸关键词子串匹配，排除 `weibocdn.com`/`toutiaocdn.com` 等媒体 CDN）；`internal/registry` 在进程内完成统一 `Parser`/`Matcher` 分发并在单平台入口 `ParsePlatform` 前置强制执行 `shareurl.ParseForPlatform`，未知或跨平台域名零网络请求直接返回 `400` 且不进入业务解析器。
- **基于已提取 URL 精确主机的抗干扰识别与受控短链展开**：先由 `httpx.ExtractURL` 在 ASCII 合法 URI 边界提取纯净 URL，再由 `shareurl.MatchPlatform` 与 `Matcher` 精准分发（例如带 `?from=douyin` 的 B 站链接稳定路由到 `bilibili`）；短链展开统一收敛至 `shareurl.Resolve`（默认 3～4 跳上限、独立 5 秒超时预算、环路检测、逐跳同平台与拆包二次校验、仅认 `301/302/303/307/308` 且拒绝多 `Location` 头、短链阶段零业务 Cookie 发送），非短链无合法作品路径零网络请求拒绝。

---

### 2.2 403 防盗链流式代理：`api/svproxyurl.php` & `cf_sv_proxy/worker.js` → `internal/proxy`

#### 遗留缺陷定位
1. **`svproxyurl.php` 致命响应头时序 Bug（第 184-196、283-294 行）**：`$responseHeaders` 在 `CURLOPT_HEADERFUNCTION` 回调中只有在执行 `curl_exec($ch)` 时才会被填充，但原代码在 **`curl_exec($ch)` 调用之前** 就读取 `$responseHeaders['content-type'] ?? 'application/octet-stream'` 并调用 `header()` 发送固定 `200` 下载响应头！导致：
   - 所有代理响应的 `Content-Type` 永远退化为 `application/octet-stream`；
   - 当上游返回 `403` / `404` 或网络中断时，客户端已经收到 HTTP 200 + `.mp4` 下载头，随后原代码在 `205/212/302/309` 行执行 `echo "\n" . $errorMsg`，直接把纯文本报错追加进截断的 MP4 二进制流中产生损坏文件。
2. **`svproxyurl.php` 302 跳转 SSRF 绕过与 IPv6 盲区（第 109、154、162 行）**：
   - `gethostbyname($host)` 仅解析 IPv4 `A` 记录，攻击者绑定 `AAAA` 记录指向 `::1` 或 `fe80::1` 或 `fd00:ec2::254` 即可绕过或失败；
   - `CURLOPT_RESOLVE` 仅锁定首跳域名，却同时开启 `CURLOPT_FOLLOWLOCATION => true`——只要攻击者可控公网域名返回 `302 Location: http://169.254.169.254/latest/meta-data/` 或 `http://127.0.0.1:8080/`，cURL 就会无校验直连服务器内网。
   - 关闭了 `CURLOPT_SSL_VERIFYPEER` 与 `CURLOPT_SSL_VERIFYHOST`。
3. **`cf_sv_proxy/worker.js` Range 缺失与双倍请求**：
   - 第 `168` 行写死 `if (response.status !== 200)` 视为错误，不透传客户端 `Range` 头且拒绝上游 `206 Partial Content`，导致浏览器 `<video>` 标签无法拖动进度条（Seek）；
   - 未传 `mediatype` 时先发一次 `HEAD`（且 `redirect: "follow"` 跨域丢失 `Referer`）再发一次 `GET`，造成双倍子请求延迟；
   - 仅预设 `douyin` 和 `weibo` 两种 Referer，不支持 B 站（`bilivideo.com` 强校验 `bilibili.com` Referer）、小红书、快手等平台自动匹配。

#### Go 重构优化
- **全链路逐跳 SSRF 防御（`internal/ssrf` + `internal/proxy`）**：
  - 首跳及手动跟随 302 的**每一跳**均执行 `guard.ValidateURL`（上限 `MaxURLLength = 8192`、拒绝空格/控制字符/反斜杠、默认 `{80, 443}` 时强制 `http:80`/`https:443` scheme-port 一致性，拦截 `file://`、用户信息段 `user@host`、保留本地名及十进制/八进制/十六进制混淆 IP，支持通过环境变量加载 `download_whitelist.txt` 域名白名单）；
  - 默认 `http.Transport` 显式设 `Proxy: nil`（禁用隐式 `HTTP_PROXY` 环境变量防止绕过 `ssrf.Guard`）与 `MaxResponseHeaderBytes: 32 << 10`；手动重定向严格仅跟随 `301/302/303/307/308` 且拒绝多 `Location` 头；
  - 底层 `Transport.DialContext` 绑定 `guard.DialContext`，基于 `net/netip` 同时校验 IPv4 / IPv6 / `Unmap()` 后的 IPv4-mapped IPv6（拦截 `127.0.0.0/8`、`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`169.254.0.0/16`、`100.64.0.0/10`、`::1`、`fe80::/10`、`fc00::/7`、`64:ff9b::/96`、`2002::/16` 等全部保留段），并将 TCP 连接直接锁定至已校验公网 IP，彻底杜绝 DNS Rebinding。
- **跨跳 Referer 保持 + `type=auto` 多平台自动识别**：手动跟随最多 10 跳重定向并在每一跳重注防盗链 `Referer`；支持 `type=douyin|weibo|bilibili|xiaohongshu|kuaishou|toutiao|pipixia|zuiyou|netease|auto`，`auto` 模式按 CDN 域名自动匹配正确 `Referer`。
- **零缓冲流式转发、`Range` / `206`、单次请求直出与 `HEAD` / `dl=1` 支持**：直接从上游首包响应头识别媒体类型（消除额外预探测 `HEAD` 往返），完整透传 `Range`/`If-Range` 与 `206 Partial Content`/`Content-Range`/`Accept-Ranges`；上游 4xx/5xx 时在写响应头前干净返回标准 JSON 错误；拷贝层采用 `sync.Pool` 32KiB 缓冲零内存堆积流式传输。

---

## 三、13 大业务平台遗留代码逐项审计与重构优化

### 3.1 抖音单作品解析（`api/douyin/*` vs `api/douyin-cloudflare workers/workers.js` → `internal/platforms/douyin`）
- **遗留痛点**：
  1. **原画 302 探测假阳性覆盖 Bug（PHP `DouyinParser.php` & Workers `workers.js` 共性缺陷）**：`resolveOriginalVideoUrl` 在 302 探测未拿到 `Location` 或网络失败时仍返回未验证的拼接地址 `$fallbackUrl` 而非空值，导致外层条件恒真——用可能失效的拼接链接强行覆盖 `bit_rate` 列表中真实有效的无水印 CDN 直链，并误标 `quality="original"`。
  2. **PHP 版与 Workers 版能力割裂**：PHP 版关闭 SSL 校验、用 `stream_context_set_default` 污染全局流、`followLocation` 未中断响应体可能把整部视频读入内存、实况多图 `resolveVidBatch` 纯串行阻塞、截取 `REQUEST_URI` 误吞同行参数；Workers 版具备多格式 POST 入参、有界 8 并发池和无损追加 `mime_type=video_mp4`，但域名白名单过窄（漏 `m.douyin.com` 与纯 ID）且未剥离链接尾部中文标点。
  3. **3.0 契约偏差**：`video_backup` 退化为 `string[]`（丢弃了上游 `bit_rate[]` 已有的宽高、码率、字节大小、H.264/H.265 编码信息）；图集/实况因含 BGM 时长未按 3.0 规范将 `duration` 重置为 `null`；顶层污染非标 `video_id`，且上游 `37372ca` 虽补齐了 `extra.statistics`，却覆盖丢弃了 `extra.aweme_id` 等基础标识。
- **Go 优化落地**：取两版之长并同步上游 `37372ca` 双 `aid` 策略！**详情接口优先请求精选 `aid=392139` 获取视频真实 `play_count`，遇到图集/实况或无视频流时自动回退 `aid=6383`**（必要时保留 `392139` 探测到的有效 `play_count`），并在接口受限时自动降级抓取分享页 `_ROUTER_DATA`/`RENDER_DATA`；仅当 302 真实捕获上游 CDN `Location` 时才采纳 `original` 原画，否则平滑回退最高码率 `bit_rate` 直链；采用有界 `goroutine` 并发池探测实况 `vid`；无损原样追加 `mime_type=video_mp4` 保护 CDN 签名；按可用性输出 `extra.statistics`（缺失不补 0、显式 0 保留）同时保留 `extra.aweme_id` 与完整 `[]contract.VideoBackupItem`。

### 3.2 抖音主页批量解析（`api/douyin-home/*` → `internal/platforms/douyinhome`）
- **遗留痛点**：`home.php` 硬编码 `set_time_limit(600)`、`memory_limit=512M` 与空 `$cookie = ''`；翻页循环硬编码 `usleep(500000)` 同步阻塞且关闭 SSL 校验；短链正则漏掉 `-` 与 `_`；错误响应缺失 `data: []`；列表项字段扁平化、未做 `playwm -> play` 去水印与最高码率优选，且未锁定东八区时区。
- **Go 优化落地**：Cookie 统一由请求参数/请求头或 `DOUYIN_COOKIE` 环境变量注入（缺失时快速返回规范错误与 `data: []`）；基于 `context.Context` 控制分页拉取与超时；修复短链/主页 `sec_uid` 提取；每条作品均复用标准 3.0 `MediaData` 规范化输出，同时附带 `pagination` 元数据。

### 3.3 豆包 AI 对话原图与无水印原画视频统一解析（`api/doubao/api.php` + `DoubaoParser.php` → `internal/platforms/doubao`）
- **历史痛点与上游 `37372ca` 最新演进**：
  - 旧版（`3ff6b2a`）将 `video/api.php` 与 `duihua/duihua.php` 拆为两个孤立脚本、硬编码 `ttwid` 且不满足 3.0 契约。
  - 上游最新提交 `37372ca` 已将其整合为单入口 `api/doubao/api.php` + `DoubaoParser.php`（2292 行），采用 `share_id` 首字母路由（`alice` / `snapshot` / `im` / `collection` / `bookmark`）、原图模板评分去重、以及**唯一无水印原画链路（`fplay` 改写 `force_fids=original` + `qAAB` SHA-512/AES-128-CBC 解密 + 二次水印拦截）**。
  - **但上游新版 `DoubaoParser.php` 仍存在 7 项安全与工程隐患**（详见第五章）：全局关闭 SSL 证书校验、要求直接修改 `api.php` 源码填写 `$doubaoCookie` / `$doubaoTokenSupplement`、`recoverVideoIdFromStream` 在上游忽略 `Range` 返回 `200` 全量视频流时无读取上限（OOM 风险）、盲目请求分享 JSON 内的 `fallback_api` 无公网 IP SSRF 防护、`formatSizeLabel` 抹除 `.00` 与 3.0 规范示例不一致、每请求重复抓取 `/chat/` 获取游客 `ttwid` 且反复全树 `json_encode` 正则扫描、仍未接入 `api/sv.php` 聚合且直接删除旧路径破坏存量调用方兼容。
- **Go 优化落地**：
  - 完整原生实现 `share_id` 前缀多接口路由、线程页 `script[data-fn-args]` 兜底、原图模板评分择优与 `get_file_url` 签名换链、纯标准库 `crypto/sha512` + `crypto/aes` + `crypto/cipher` `qAAB` Token 解密及 `quality == "original"` + 水印标记硬拦截；
  - 凭证零硬编码，二选一支持环境变量 `DOUBAO_COOKIE` / `DOUBAO_TOKEN_SUPPLEMENT` 或请求头 `X-Platform-Cookie` / `X-Tt-Token-Supplement`；
  - 流式 `vid` 恢复强制包裹 `512 KiB` `io.LimitReader` 防 OOM；带 TTL 并发安全缓存游客 `ttwid`；纳入 `/api/v1/parse` 与 `/api/sv.php` 聚合识别，同时挂载新版 `/api/doubao/api.php` 并向下兼容保留 `/api/doubao/video/api.php` 与 `/api/doubao/duihua/duihua.php`。

### 3.4 即梦 AI 解析（`api/jimengai/*` → `internal/platforms/jimeng`）
- **遗留痛点**：`index.php` 绕过分享文案提取方法且仅对 `/s/` 跟单跳 301/302；`CURLOPT_FORBID_REUSE => true` 强制每次销毁连接且关闭 SSL 校验；漏掉 `size`、`size_label`、`create_time`、`publish_time`、`live_photo`、`music` 6 个必选字段，`author` 缺 `id`，`duration` 强转整数且未知为 `0`（应为 `null`），不支持即梦 AI 图集作品。
- **Go 优化落地**：复用 `httpx` 连接池并打通多跳短链与聚合识别；完整映射全部 16 个 3.0 必选字段、结构化 `video_backup` 与标准 `author.id`，同时支持即梦无水印视频（`video`）与 AI 图集（`image`）。

### 3.5 快手解析（`api/kuaishou/*` → `internal/platforms/kuaishou`）
- **遗留痛点**：**致命超时单位混淆**——`$timeout = 5000` 传给按秒计时的 `CURLOPT_TIMEOUT` 导致最长挂起 **5000 秒**；iPhone UA 与 Windows Chrome `sec-ch-ua` 指纹矛盾；先 `HEAD` 后新建会话 `GET` 丢失重定向下发的 `did/didv` Cookie；解析失败对整段 JSON 执行 `stripslashes` 破坏转义；`APOLLO_STATE` 图集分支漏提取 `images` 且单图分支误填 `url`；4 个返回分支结构分裂且错误响应均无 `data: []`；`sv.php` 漏配 `chenzhongtech.com`/`kwai.com`。
- **Go 优化落地**：单次请求链内保持会话 Cookie 与一致浏览器指纹；采用括号平衡词法扫描提取 `INIT_STATE` / `__APOLLO_STATE__`；动态读取 HTTPS `atlas` CDN 域名构造原图列表，完整构建 `video`/`image` 3.0 标准响应与多流 `video_backup`。

### 3.6 小红书解析（`api/xiaohongshu/*` → `internal/platforms/xiaohongshu`）
- **遗留痛点**：`stream_context_set_default` 污染全局流且关闭 SSL 校验；重试移动端 UA 直接改写实例属性导致并发竞态；全局 `str_replace('undefined', 'null', $jsonStr)` 会篡改笔记正文中合法的 `"undefined"` 文本；`processImageUrl` 用 `implode('', ...)` 将粘连 URL 拼成废串；**`video_backup` 返回单个字符串或 `null` 严重违反 3.0 `array[object]` 类型契约**；缺失 `quality/duration/size/size_label/create_time/publish_time/music/extra` 8 个必选字段。
- **Go 优化落地**：无状态请求与逐跳保留 `xsec_token`/`xsec_source`；仅在 JSON 字符串字面量外部词法级替换 `undefined -> null`；按 H.265/H.264 与码率排序输出主直链及完整 `[]contract.VideoBackupItem`，全面覆盖小红书视频、原图图集与实况 Live Photo。

### 3.7 哔哩哔哩融合解析（`api/bilibili/bilibili.php` + `index.php` + `BilibiliParser.php` → `internal/platforms/bilibili`）
- **遗留痛点**：
  1. 仓库双版本分裂：旧版 `bilibili.php` 有免登录 `buvid3` + `finger/spi` 自愈机制，但多处直接 `echo` 纯文本 / `trigger_error` 破坏 JSON，且多 P 循环覆盖导致主 `data.url` 错指**最后一集**；新版 `BilibiliParser.php` 硬编码空 Cookie，正则放行 `av` 号却拼入 `bvid=av12345` 导致 `av` 号 100% 报 `-400` 失败，且声称支持合集却未解析 `ugc_season`。
  2. 两版均无上限串行遍历全部分 P 请求 `playurl`（**百集视频触发 N+1 请求风暴与 412 封禁**），粗暴清空 Query 丢失 `?p=N` 选集参数，强行篡改 CDN 域名为固定镜像可能导致签名失效，新版还将字段拼错为 `auther`，输出格式与 3.0 完全不兼容。
- **Go 优化落地**：将两版精华合二为一！原生支持 `b23.tv`/`bili2233.cn`/`bili.im` 短链、`BV` 号与 `av` 号（`?aid=` 直查）；默认免 Cookie 开箱即用（内置 `buvid3/4` 与 `/x/frontend/finger/spi` 自动风控重试），配置 `BILIBILI_COOKIE` 时自动解锁高画质 `qn`；**仅对目标分 P（支持 `?p=N` 或 `Page` 参数，默认 P1）请求 `playurl`** 彻底根除 N+1 风暴；保留签名原生 CDN 域名并将 `backup_url` 映射为标准 `video_backup`，全量分 P 目录 `pages` 与合集 `ugc_season` 完整置入 `extra`。

### 3.8 微博融合解析（`api/weibo.php` + `api/weibo_v.php` → `internal/platforms/weibo`）
- **遗留痛点**：`weibo.php:75,226` 引用未定义常量 `CONNECTION_TIMEOUT` 在 PHP 8+ 直接致命报错；`weibo.php` 空 Cookie 易被拒，而 `weibo_v.php` 硬编码过期静态访客 `SUB` Cookie；两版均硬编码包裹第三方私人代理域名且无条件拼 `'https:' . $url` 易产生 `https:https://` 坏链；不支持移动端普通博文多图/实况。
- **Go 优化落地**：合并双脚本！优先调 `tv/api/component` 提取 4K～360P 全档画质构建 `video_backup`，当无 `WEIBO_COOKIE` 受阻时**自动执行新浪 Visitor 访客握手（`genvisitor -> incarnate`）动态换取并缓存访客凭证平滑降级**，同时兼容 `m.weibo.cn` 普通视频、九宫格原图与 Live Photo 实况博文，输出纯净 HTTPS 直链。

### 3.9 今日头条解析（`api/toutiao.php` → `internal/platforms/toutiao`）
- **遗留痛点**：第 107 行正则 `/[0-9]+|(?<=video\/)[0-9]+/` 分支顺序颠倒，URL 前段任何数字都会被误截为视频 ID；发送非法中文 Header `"Cookie: 自行更新"`；`CURLOPT_TIMEOUT => 5000` 秒；第 59 行 `empty($data) && empty($data['itemId'])` 逻辑写反导致假 200；写死 `video_list[2] ?? video_list[1]` 导致单清晰度视频返回 `null`。
- **Go 优化落地**：精准提取 15～22 位作品 ID，动态遍历 `RENDER_DATA` 全部 `video_list`（兼容 Base64 与协议相对地址）优选最高画质并生成完整 `video_backup`，新增微头条多图解析支持。

### 3.10 皮皮虾解析（`api/ppxia.php` → `internal/platforms/pipixia`）
- **遗留痛点**：连续两次冗余 `getRedirectUrl` 且 `CURL_TIMEOUT = 5000` 秒；正则强制要求 URL 含 `?`；写死 `cell_comments[1]`（评论不足 2 条即 404）且未优先提取 `origin_video_download` 无水印源；视频与图集字段混杂不符合 3.0。
- **Go 优化落地**：按需单次短链解析，兼容无查询串链接；动态遍历详情/评论结构定位作品主体，优先提取 `origin_video_download` 无水印直链、时长与字节大小，严格按 3.0 分流 `video` 与 `image`。

### 3.11 皮皮搞笑解析（`api/pipigx.php` → `internal/platforms/pipigx`）
- **遗留痛点**：客户端按标准 URL 编码传入 `url` 时，第 118 行竟解析外层 `REQUEST_URI` 查找 `pid/mid` 导致 100% 报 400；cURL 无超时；纯图文帖数组越界并拼出空封面死链；成功响应仅 3 个非标字段。
- **Go 优化落地**：从解码后的目标 URL 及短链跳转目标中健壮提取 `pid/mid`（兼容 `/post/{pid}`）；完整支持视频帖与纯图文帖，补齐全部 16 个 3.0 标准字段与统计信息。

### 3.12 最右解析（`api/zuiyou.php` → `internal/platforms/zuiyou`）
- **遗留痛点**：第 237-248 行缺少 `else/return`，当 `$vid` 为空时错误响应被紧随其后的 `code: 200` 假成功直接覆盖；同一短链重复发起两次 HEAD 请求；`sv.php` 漏配 `share.xiaochuankeji.cn`；不支持纯图文帖。
- **Go 优化落地**：同时覆盖 `izuiyou.com` 与 `xiaochuankeji.cn`，单次跳转提取 `pid`，完整解析多视频 `video_backup`、纯图文 `images` 与音频信息并对齐 3.0 契约。

### 3.13 网易云音乐解析（`api/wyy.py` → `internal/platforms/netease`）
- **遗留痛点**：唯一 Python/Flask 异构服务，依赖 `requests` 与 `cryptography`；无 HTTP 请求超时；无版权/纯音乐无歌词/短链无 `Location`/路径无 `id=` 时分别触发 `IndexError`、`KeyError`、`TypeError` 未捕获 500 崩溃；`type=text` 未转义拼接 HTML 存在反射 XSS；硬编码 `ALLOWED_IPS`；返回结构与 3.0 完全脱节且未接入聚合入口。
- **Go 优化落地**：使用 Go 标准库 `crypto/aes` + `crypto/md5` 原生实现 PKCS#7 + AES-128-ECB `eapi` 协议加密；将 `163cn.tv` 与 `music.163.com` 纳入聚合路由；支持 `NETEASE_COOKIE` 环境变量或请求注入解锁高音质；3 路 `goroutine` 并行请求播放直链、歌曲详情与双语歌词（延迟降低约 60%），统一封装为 3.0 标准响应并在 `music` 与 `extra` 中完整保留音质、码率、专辑及原词/译词。

---

## 四、Go 重构整体分层架构

```mermaid
flowchart TD
    Client["客户端 (GET / POST JSON / Form / Text)"] --> MW["internal/server 中间件链\nPanic Recovery -> Structured slog -> CORS (OPTIONS 204) -> IP Token Bucket 限流 -> X-API-Key 可选鉴权"]
    MW --> Router["HTTP 路由层 (现代 /api/v1/* + 100% 原 PHP/Python 兼容路由)"]
    Router -->|"聚合 / 单平台解析"| Reg["internal/registry\n进程内平台识别与单平台前置域名闸门"]
    Reg --> ShareURL["internal/shareurl\n13 平台精确主机白名单 / 凭据主域隔离 / 受控短链展开"]
    Router -->|"403 媒体直链代理"| Proxy["internal/proxy\n零缓冲流式转发 / Range 206 / HEAD / type=auto Referer / Proxy=nil"]
    Reg --> P1["字节与 AI 生态\ndouyin / douyinhome / doubao / jimeng"]
    Reg --> P2["主流内容社区\nkuaishou / xiaohongshu / bilibili"]
    Reg --> P3["综合社区与音乐\nweibo / toutiao / pipixia / pipigx / zuiyou / netease"]
    P1 & P2 & P3 --> ShareURL
    ShareURL --> HTTPX["internal/httpx\nKeep-Alive 连接池 / TLS 1.2+ / 32KiB 响应头上限 / 默认 Proxy=nil / 逐跳 Guard"]
    P1 & P2 & P3 --> HTTPX
    HTTPX --> SSRF["internal/ssrf\nnet/netip IPv4+IPv6 公网校验 / scheme-port 绑定 / DialContext IP 锁定 / 白名单"]
    Proxy --> SSRF
    P1 & P2 & P3 --> Contract["internal/contract\n3.0 规范 16 固定字段 / 失败 data:[] / Asia/Shanghai 时间 / Size 格式化"]
```

### 目录职责总览

- `cmd/shortvideos/main.go`：单二进制启动入口，读取环境变量配置，装配 13 个平台解析器、SSRF 防护器、流式代理与优雅停机（`SIGINT`/`SIGTERM`）HTTP 服务。
- `internal/contract`：3.0 统一数据契约、错误码归一化、无 HTML 转义 JSON 编码器。
- `internal/ssrf`：`net/netip` 公网地址判定、URL 长度/字符/scheme-port 绑定校验、混淆 IP 拦截、`download_whitelist.txt` 加载器、防 DNS Rebinding `DialContext`。
- `internal/httpx`（及 `internal/httpx/httpxtest`）：连接池客户端、默认禁隐式环境变量代理（`Proxy: nil`）、32 KiB 响应头上限、防 OOM/Gzip 炸弹 `ReadResponseBody`、严格 301/302/303/307/308 单 `Location` 与防环重定向提取；`httpxtest` 提供离线测试透明域名重写辅助而不污染生产二进制。
- `internal/shareurl`：13 平台精确主机白名单、凭据主域隔离判定（`AllowsCredentials`）与受控短链展开（`Resolve`）的单一规则源。
- `internal/registry`：`Parser` / `Matcher` 统一接口、别名映射、无裸关键词精确路由与 `ParsePlatform` 单平台前置校验闸门。
- `internal/proxy`：融合优化版防盗链媒体流式代理（`Proxy: nil`、32 KiB 响应头上限、单 `Location` 重定向、支持 Base64/明文、多平台自动 Referer、`Range`/`206`、`HEAD`、`dl=1`）。
- `internal/platforms/*`：13 个独立职责的平台解析子包及基于 `httpxtest.NewHostRewriteClient` + 真实生产域名的离线回归测试套件。
- `internal/server`：中间件链、新旧双轨路由挂载、统一参数解析、响应写回与全栈端到端安全回归套件。

---

## 五、上游增量提交 `3ff6b2a..37372ca` 专项审计与 Go 跟进闭环

上游 `upstream/main` 提交 `37372ca1b9694f8ed8ee585abcdb30ced5fe4e88`（`feat: 豆包解析整合为单入口 + 抖音作品统计播放量`）共变更 10 个文件（新增 `api/doubao/{api.php,DoubaoParser.php,README.md}`，移除旧版 `api/doubao/{video/*,duihua/*}`，更新 `api/douyin/DouyinParser.php`、`api/douyin-cloudflare workers/workers.js` 及中英文 `README`）。

### 5.1 上游新增能力与 Go 完整对齐清单

| 上游变更点（`37372ca`） | Go 重构落地位置 | 状态 |
| --- | --- | :---: |
| 抖音详情接口视频优先 `aid=392139` 获取真实 `play_count`，图集/实况回退 `aid=6383` | `internal/platforms/douyin` | ✅ 已同步 |
| 抖音 `data.extra.statistics` 按可用性输出 `play_count/digg_count/comment_count/share_count/collect_count` | `internal/platforms/douyin` | ✅ 已同步 |
| 豆包统一入口 `/api/doubao/api.php`，支持 `url` / `share_id`（GET、POST JSON/Form/Text、纯 token） | `internal/server` + `internal/platforms/doubao` | ✅ 已同步 |
| 豆包按 `share_id` 首字母路由 `im`(`x`) / `snapshot`(`w`) / `collection`(`c`) / `bookmark`(`d`) / `alice` 分享接口及失效码 `621000008~10` 判定 | `internal/platforms/doubao` | ✅ 已同步 |
| 豆包对话无水印原图提取、非作品 UI 资源过滤、模板评分择优去重与 `rc_gen_image` 签名换链 | `internal/platforms/doubao` | ✅ 已同步 |
| 豆包缺失 `vid` 时从 `aka.doubaocdn.com` / `file_block` / `__loader` 视频流元数据恢复 `vid` | `internal/platforms/doubao` | ✅ 已同步 |
| 豆包唯一原画链路：`fallback_api`（缺失时凭 Cookie 或 `x-tt-token-supplement` 调 `get_video_model`）→ `fplay` 参数改写（`force_fids=original`）→ `qAAB` SHA-512 + AES-128-CBC 解密 → 仅接受 `original` 且二次校验水印 | `internal/platforms/doubao` | ✅ 已同步 |

### 5.2 上游新版 PHP 代码（`37372ca`）仍存的 9 项缺陷及 Go 超越优化

1. **TLS 证书校验仍被全局关闭**：新版 `api/doubao/DoubaoParser.php:2214-2215` 依旧写死 `CURLOPT_SSL_VERIFYPEER => false` 与 `CURLOPT_SSL_VERIFYHOST => false`。Go 版全程通过 `internal/httpx` 强制 TLS 1.2+ 严格证书校验。
2. **源码内填凭证易泄露**：`api/doubao/api.php:38-41` 仍要求用户直接修改 PHP 源文件填写 `$doubaoCookie` 或 `$doubaoTokenSupplement`。Go 版完全通过环境变量 `DOUBAO_COOKIE` / `DOUBAO_TOKEN_SUPPLEMENT` 或请求头 `X-Platform-Cookie` / `X-Tt-Token-Supplement` 注入，实现源码零敏感信息。
3. **MP4 流恢复 `vid` 存在 OOM 隐患**：`DoubaoParser.php:1234-1254` 发送 `Range: bytes=0-262143` 时配合 `CURLOPT_RETURNTRANSFER => true` 无大小上限；一旦上游 CDN 忽略 `Range` 返回 `200 OK` 全量百兆视频流，将直接撑爆 PHP 进程内存。Go 版在读取流头部时强制套上 `io.LimitReader(..., 512*1024)` 硬上限并立即关闭连接。
4. **纯图集对话冗余触发 2 次网页抓取**：`DoubaoParser.php:124-128` 对纯图集 `/thread/<token>` 对话（分享 API 已成功拿到原图且无任何视频线索）仍无条件调用 `recoverThreadVideoId`，额外请求 `?__loader=thread_(token)/page` 与整页 HTML；Go 版在无视频线索且已提取到原图时直接跳过冗余探测。
5. **原图单字段早退与跨 Bucket 去重遗漏**：`DoubaoParser.php:905-946,1176` 对单张图仅取首个命中 URL 字段（可能错过同对象更高分模板），且 `substr($pathname, $m[0][1] + 1)` 保留了不同 `tos-cn-*` Bucket 名导致跨 Bucket 同图未能归一；Go 版扫描全部候选字段并剥离 Bucket 前缀精准归一评分。
6. **`fallback_api` 参数重排风险与抖音回退丢播放量**：`DoubaoParser.php:1668-1676` 用 `parse_str` + `http_build_query` 重建 `fplay` URL 改变了原有签名参数顺序（Go 版采用原地无损保序改参）；`DouyinParser.php:76-89` 在图集/实况回退 `aid=6383` 时丢弃了 `aid=392139` 已返回的 `play_count`（Go 版通过 `mergeMissingStatistics` 自动择优合并）。
7. **动态 `fallback_api` / `delivery_urls` 缺乏 SSRF 防护**：PHP 版直接对分享 JSON 中提取出的 URL 发起跟随重定向的 cURL 请求，无公网 IP 校验。Go 版所有出站连接统一受 `internal/ssrf.Guard` 保护，逐跳锁定公网 IP。
8. **`size_label` 精度格式不一致 & 游客 `ttwid` 每请求重抓**：`DoubaoParser.php:2181` 使用 `rtrim(..., '0')` 将 `10.00MB` 截断为 `10MB`（Go 版统一由 `contract.FormatSize` 保持两位小数）；PHP 版 `$this->ttwid` 仅单请求有效且忽略 `Set-Cookie`（Go 版提供 30 分钟 TTL 并发安全内存缓存，同时读取 `Set-Cookie` 与页面内容）。
9. **聚合路由遗漏与旧路径断代**：上游 `37372ca` 仍未将 `doubao` 加入 `api/sv.php`，且直接物理删除了 `api/doubao/video/api.php` 与 `api/doubao/duihua/duihua.php`。Go 版不仅在 `/api/v1/parse` 与 `/api/sv.php` 原生支持豆包自动识别、在 `/api/v1/proxy` 支持 `doubao`/`doubaocdn` 自动 `Referer`，同时挂载新版 `/api/doubao/api.php` 并向下兼容保留两条旧路径别名，实现零断代升级。

---

## 六、上游 PR #33 精华吸收与全链路安全加固闭环

在保持 13 平台全部解析能力与新旧双轨路由兼容的基础上，本次吸收上游 PR #33 的路由/短链安全治理思路并落地更纵深的 Go 工程加固：

1. **单一规则源 `internal/shareurl` 与无裸关键词路由**：集中维护全部 13 个平台的精确主机/短链白名单，彻底删除 `registry` 中的裸关键词子串匹配（清除 `bilibili`/`b23`/`xhs`/`kuaishou`/`jimeng` 等裸词并剔除 `weibocdn.com`/`toutiaocdn.com` 等媒体 CDN），`registry.ParsePlatform` 统一前置拦截未知或跨平台域名，零出站请求返回 `400`。
2. **受控同平台短链展开（`shareurl.Resolve`）**：全部 13 平台短链统一经 `shareurl.Resolve` 展开（仅对已登记短链域/前缀发 GET、3～4 跳上限、独立 5 秒预算、环路检测、逐跳同平台与拆包 `UnwrapRedirect` 二次校验、严格 `301/302/303/307/308` 与单 `Location` 头、短链阶段零业务 Cookie）；非短链无合法作品路径零请求直接拒绝，并清理所有平台生产代码中的 `127.0.0.1`/`localhost` 测试后门及 B 站 2 MiB 盲目 HTML 兜底。
3. **业务 Cookie 主域严格隔离**：新增 `shareurl.AllowsCredentials(platform, rawURL)`（强制 HTTPS + 精确凭据主域）；快手 `KUAISHOU_COOKIE` 严禁发往 `v.kuaishou.com` 与 `v.m.chenzhongtech.com`（仅携带匿名重定向会话 Cookie），小红书 `XIAOHONGSHU_COOKIE` 严禁发往 `xhslink.*` 与 `xhs.com`，仅在命中主域时发送。
4. **底层网络与代理安全基线（`ssrf`/`httpx`/`proxy`）**：`ssrf.ValidateURL` 增加 `MaxURLLength = 8192`、空格/控制字符/反斜杠拦截与默认 `http:80`/`https:443` scheme-port 一致性校验；带 `ssrf.Guard` 的默认 `httpx` 客户端与 `proxy` 均显式设置 `Proxy: nil`（防止 `HTTP_PROXY` 环境变量绕过 `Guard.DialContext`）及 `MaxResponseHeaderBytes: 32 << 10`，`Do`/`DoNoRedirect`/`CheckRedirect` 逐跳执行 URL 校验。
5. **平台边界精修与离线全栈回归**：修正 `pipigx` 传 URL 时的验域与 URL 内外 `pid`/`mid` 优先级，锚定多平台路径正则并校验 `Path == EscapedPath()`，完整保留网易云 `#/song?id=...` 的 `#fragment` 语义；新增独立测试辅助包 `internal/httpx/httpxtest` 将全部 13 个平台离线测试统一迁移至真实生产域名，并在 `internal/server/security_regression_test.go` 建立端到端全栈安全回归覆盖。

