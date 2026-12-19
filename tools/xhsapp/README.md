# xhsapp：小红书 App `imagefeed` 服务端重放原型

> **状态：已终止（2026-12-20）**。短信登录实测被第 4 层风控拦下（`login/code` → HTTP 461 / `code:300014`，
> `Verifytype: 290` 的 RN 身份验证页，纯服务端无解），决定不再推进 App 私有接口路线，保留 PC Web Live 图
> （无音频流）路线。本包代码与实测记录归档保留，未接入 `internal/` 生产解析链路。
> 完整研究汇总见 [`docs/XHS_APP_IMAGEFEED_RESEARCH.md`](docs/XHS_APP_IMAGEFEED_RESEARCH.md)。
> 研究源码归档在同一目录下：`research/signer/XhsBridge.java`、`research/signer/XhsProbe.java`、
> `research/ios/backup_cookies.py`。

目标：不依赖真机常驻，在服务端调用 App 私有详情接口 `GET /api/sns/v1/note/imagefeed`，
读取 `images_list[*].live_photo.media.stream` 里**带音轨**的实况视频流（Web 端 `WEB_LIVEPHOTO_19`
在转码阶段已剥离音轨）。

前置研究记录：[`E:\XHS_Downloader_Android\docs\XHS_APP_MEDIA_RESEARCH.md`](../../../../XHS_Downloader_Android/docs/XHS_APP_MEDIA_RESEARCH.md)。

---

## 1. 四层校验的结论

| 层 | 内容 | 能否脱离真机 | 说明 |
| --- | --- | --- | --- |
| 1 | `libxyass.so` 生成 `shield` + `xy-platform-info`，消费响应头 `Xy-Ter-Str` 更新 `main_hmac` 后重试 | **可以** | 纯 native 计算 + 响应头状态机，无硬件依赖。研究文档已用 unidbg 跑通 9.48/8.42 的 ARM64 `.so`：首次 406，native 拦截器写入 `main_hmac` 并重试后返回 200；公开项目 `xhs-unidbg-public` 用 9.33 ARM32 库生成的 shield 也能让匿名接口返回 200。 |
| 2 | 有效 App 登录态会话 | **不能凭空生成** | 必须有一次真实 App 登录（短信/扫码），拿到 `sessionid` / `sessionid_ss` / `sid_tt` / `uid_tt` / `a1` 等 App cookie。Web cookie 会被判为未登录（`code: -100`）。 |
| 3 | X25519 协商与 32 字节 `_sid_ssk_v3` 状态注入 | **算法可算，封装未还原** | X25519 是标准算法（本包 `ssk.go` 已实现密钥对与共享密钥）。但 `ssk` 字段的解封装 KDF/密文格式和 `_sid_ssk_v3` 状态布局在 `AccountSskClient` 里，需要 jadx 源码才能复刻；直接从已激活设备导出该状态可以完全绕过这一步。 |
| 4 | Tiny + FingerPrintJni 真机指纹与设备激活 | **不能** | 这是风控判定，不是算法题。合成设备标识的 8.42 原型在 `/api/sns/v1/user/activate` 得到 HTTP 461 / `code: 300014`。从 300014 的文案和 Tiny / FingerPrintJni 的初始化位置看，判定范围包括 Tiny 指纹、设备字段一致性以及模拟器/改机/注入特征；公开资料中未见跨过这一步的实现。 |

**结论：不存在"纯软件凭空合成一台已激活设备"的路径。** 可行的做法是
**一次性 Bootstrap（真机 / 云手机 / 带隐藏的模拟器）→ 导出设备画像与会话 → 服务端重放**。
真机只在会话过期或需要换设备时出现，日常 `imagefeed` 请求全部在服务端完成。

---

## 2. 架构：Bootstrap Once + Server-Side Replay

### 2.1 Bootstrap（一次性）

1. 环境：Root 过的 Android 真机，或云手机（真实 ARM 硬件 + root），或做过 Magisk/隐藏处理的模拟器；
   安装与研究样本一致的版本（推荐 9.48.0 / `9480809`，与 signer 使用的 `libxyass.so` 保持一致）。
2. 正常启动并登录（短信或扫码），打开任意一篇带实况的笔记，确认会话有效。
3. 从 `/data/data/com.xingin.xhs/` 导出：
   - `shared_prefs/*.xml`：`s.xml` 里的 `hmac` 种子、`device_id`、`install_id`、`_sid_ssk_v3` 缓存状态等；
   - App 的 cookie 存储：`sessionid`、`sessionid_ss`、`sid_tt`、`uid_tt`、`uid_tt_ss`、`a1` 等；
   - 设备构建信息与 Tiny / FingerPrintJni 缓存（`tiny` 字段，供 signer / 激活路径使用）。
4. 按 [`profile.example.json`](./profile.example.json) 填写 `profile.json`，与 `s.xml` 一起放到
   signer 主机。`profile.json` 是凭据，权限按密钥文件管理，日志里只用 `Profile.Redacted()`。

### 2.2 重放链路

```text
Go 服务 (xhsapp.Client)
  │  SignedRequest{GET, imagefeed URL, Cookie, User-Agent}
  ▼
BridgeSigner（子进程，JSONL over stdio）
  ▼
signer 进程（unidbg 0.9.9 + libxyass.so + 导出的 hmac/ssk/device 状态）
  └─ native intercept(chain, ptr)
       ├─ 生成 shield / xy-platform-info / xy-common-params / x-mini-* / trace 头
       ├─ Chain.proceed(signed request) ──► 真实 HTTPS
       ├─ 首次 406 + Xy-Ter-Str：消费响应头 → 更新 main_hmac → 再次 proceed
       └─ 返回最终响应（status / headers / body / attempts）
  ▼
Go 侧分类：success=0 / -100 会话过期 / 461·300014 设备风控 / 406 签名被拒
  ▼
ParseImageFeed → ExtractLivePhotoStreams → FilterAudioStreams（HasAudio）
```

`Xy-Ter-Str` 的消费、`main_hmac` 更新和 406 重试都发生在 native 拦截器内部（研究文档的
`RoundTripProbe` 已证明 `Chain.proceed` 发真实 HTTP 时这条链路成立），所以 Go 侧不重复实现 HMAC 链；
它只在整次 round trip 仍返回 406 时再发起一次（对应文档里"同一实例再请求一次"）。

### 2.3 生命周期与并发

| 现象 | 含义 | 处理 |
| --- | --- | --- |
| `success:true, code:0` | 成功 | 解析 `images_list` |
| `code:-100`（HTTP 200） | App 会话过期 | 重新 Bootstrap 刷新 cookie，替换 `profile.json` |
| HTTP 461 / `code:300014` | 设备被风控 | 该画像已不可用，换一台设备重新 Bootstrap |
| HTTP 406（重试后仍 406） | 签名/HMAC 状态失配 | 重启 signer 进程并从 `profile.json` 重新载入 `hmac` 种子 |
| signer 进程退出/超时 | bridge 不可用 | 重建 signer 进程；bridge 标记 broken 后拒绝后续调用 |

- **一个 signer 进程只服务一个 profile，调用串行**：`main_hmac` 是链式状态，并发会互相踩。
  需要并发时按 profile 建池（多设备画像），不要让多个 goroutine 共享同一个 `Signer`。
- **方案 B（备选）**：云手机/模拟器常驻，用 Frida RPC 或本地 HTTP 代理把"真 App 的签名+请求"当 oracle，
  服务端只做业务解析。省掉 unidbg，但需要常驻设备、延迟更高。本包的 `Signer` 接口同样可以对接它。

---

## 3. 本目录实现

| 文件 | 内容 |
| --- | --- |
| `profile.go` | `Profile` 结构、校验（必须有 App 会话 cookie）、确定性 `CookieHeader()`、`Redacted()` |
| `ssk.go` | `SSKState`（`_sid_ssk_v3`，强制 32 字节）、X25519 密钥对与共享密钥推导 |
| `signer.go` | `Signer` 接口与 `SignedRequest` / `SignedResponse` |
| `bridge.go` | `BridgeSigner`：启动 signer 子进程，JSONL 协议，超时/崩溃处理 |
| `client.go` | `Client.Do` / `ImageFeed`：406 重试、错误分类（`ErrSessionExpired` 等） |
| `imagefeed.go` | 参数构造、snake_case/camelCase 兼容的响应模型、`ExtractLivePhotoStreams`、`FilterAudioStreams` |
| `login.go` | App 短信验证码登录：`SendCode`（`vfc_code`）、`CheckCode`（`check_code` → `mobile_token`）、`LoginByCode`（`login/code`），带 cookie jar |
| `cmd/xhsapp-cli` | 命令行重放一篇笔记并列出实况流（标注 `audio=yes/no`） |
| `cmd/xhsapp-login` | 命令行执行短信登录三步（`send` / `check` / `login`），导出 `profile.json` |

### 3.1 Signer bridge JSONL 协议

每行一个 JSON 对象，UTF-8，`\n` 结尾；`body` 是 base64（Go `[]byte` 的默认编码）。

```jsonc
// 1) 启动握手
→ {"op":"ping"}
← {"ok":true,"version":"unidbg-9.48"}

// 2) 一次完整往返（native 拦截器内部完成签名、Xy-Ter-Str 更新、406 重试）
→ {"op":"roundtrip","method":"GET",
   "url":"https://edith.xiaohongshu.com/api/sns/v1/note/imagefeed?note_id=...&page=1&num=1",
   "headers":{"Cookie":["a1=...; sessionid=...; sid_tt=..."],"User-Agent":["..."]}}
← {"ok":true,"status":200,"attempts":1,
   "headers":{"content-type":["application/json;charset=UTF-8"]},
   "body":"<base64 响应体>"}

// 3) 失败
← {"ok":false,"error":"..."}
```

约定：

- `headers` 的值可以是字符串或字符串数组（Go 侧两种都接受）。
- `attempts` = native 拦截器调用 `Chain.proceed` 的次数；`2` 表示消费 `Xy-Ter-Str` 后重试过。
- bridge 必须把请求 `headers` 里的每一项设置到进入 native 拦截器的请求上（尤其是 `Cookie`、`User-Agent`），
  native 追加的 `shield` / `xy-*` 头不得被覆盖。
- signer 进程的 Java 侧可直接移植研究文档里的 `RoundTripProbe`：`Chain.proceed` 里发真实 HTTP，
  把真实响应对象交回 native 拦截器。

### 3.2 CLI 用法

```sh
go run ./tools/xhsapp/cmd/xhsapp-cli \
  -profile profile.json \
  -signer "java -jar xhs-signer.jar --profile profile.json" \
  -note-id 65a000000000000000000001
```

输出示例（合成数据）：

```text
imagefeed ok: note=65a000000000000000000001 http=200 attempts=1 images=3
live photo streams: 3 (with audio: 2)
  [0] h264 1080x1440 3.2s audio=no stream_type=19 desc=WEB_LIVEPHOTO_19
      https://sns-video-bd.xhscdn.com/live/h264_silent.mp4
  [1] h265 1080x1920 3.2s audio=yes(ch=2 bitrate=128000 codec=aac) stream_type=114 desc=LIVE_CLEAN
      https://sns-video-bd.xhscdn.com/live/h265_audio.mp4
```

### 3.3 已验证 / 未验证

已验证（本机执行，2026-12-20）：

- `go test ./tools/xhsapp/... -count=1`：全部通过（fake signer 覆盖 406→重试→成功、-100、461/300014、
  业务错误、signer 失败；helper 进程覆盖 bridge 协议、错误响应、进程崩溃、上下文取消；
  合成夹具覆盖 h264/h265 提取、`audio_channels=0` 静音判定、camelCase 兼容、URL 去重、参数编码；
  profile 校验/脱敏、X25519 共享密钥一致性）。
- `go vet ./tools/xhsapp/...`、`go build ./...`：通过。
- **真实 signer（`research/signer/XhsBridge.java`，unidbg 0.9.9 + 8.84.5.5 arm64 `libxyass.so`）**：
  - `initializeNative()` → `initialize("main")` 返回 `cPtr`，native 生成 `shield` + `xy-platform-info: platform=android&build=8845112&deviceId=...`；
  - 对真实 `GET /api/sns/v1/note/imagefeed`（无 Cookie）：`proceed#1` 返回 HTTP 406 + 真实 `Xy-Ter-Str`，
    native 消费响应头写入 `main_hmac`（base64 原样回写）并重新签名，`proceed#2` 返回 HTTP 200
    `{"code":-100,"success":false,"msg":"登录已过期"}` —— 签名已被服务端接受，只差 App 会话；
  - 同一进程内第二次请求直接 `proceed#1 → 200`（`main_hmac` 链复用生效）；
  - 真实 `GET /api/sns/v2/user/phone/zones` → 200（41KB 正常数据）；
  - `xhsapp-cli` → `BridgeSigner` → `XhsBridge` → 真实服务器：正确归类为 `ErrSessionExpired`；
  - `xhsapp-login -step check`（真实 `check_code`，无效号码）→ `code=-14005 msg="手机验证码错误"`，cookie jar 与 `main_hmac` 正常落盘；
  - **真实短信登录 `send` → `check` → `login`**（2026-12-20，手机号 `131****3069`）：
    - `vfc_code` → 200，`user_exists=true`（短信真实下发）；
    - `check_code`（真实验证码）→ 200，`exists=true need_passwd=false`，`data.token` = `mobile_token:xxx`（23 字节）；
    - `login/code`（带 `mobile_token`）→ **HTTP 461 / `code:300014`**，响应头
      `Verifytype: 290`、`Verifyuuid: <uuid>$<base64>`，body `msg="设备异常，请尝试关闭/卸载风险插件或重启试试"`，
      无 `Set-Cookie`（只有 `acw_tc`）。同一 `mobile_token` 可重复使用，换随机 UUID `device_id` / 随机 `android_id`
      结果相同 → 不是设备标识格式问题，而是层 4 风控（见 3.5）。

**踩坑（重要）**：`http.Header` 会把头名规范化成 MIME 形式（`xy-common-params` → `Xy-Common-Params`、
`X-B3-TraceId` → `X-B3-Traceid`、`x-xray-traceid` → `X-Xray-Traceid`）。native shield 签名按**原始头名**取值，
规范化后签名少算这些头，服务端永远回 406 + `Xy-Ter-Str`（且值与传入 `main_hmac` 相同，重试死循环）。
`deviceinfo.go` 的 `ApplyAppHeaders` 因此用 `setRawHeader` 按 App 原始大小写写入。对照实验：
同一请求只改头名大小写 → `Xy-Common-Params` 得 406，`xy-common-params` 得 461（签名通过，进入风控）。

仍未验证 / 待完成：

- 跨过 `login/code` 的 461 风控验证（`Verifytype: 290`）——App 的 `et8.b` 拦截器收到 461 后弹 RN 身份验证页
  （`xhsdiscover://rn/kuri/identity-verify?verifyType=..&verifyBiz=461&verifyUuid=..`），人工通过后原请求带
  `x-re-post: <VerifyUuid>` 重放。无头环境无法完成该验证，需改用已登录设备的会话（iOS 本地备份取 cookie）或真机抓包；
- 登录后 `imagefeed` 是否直接可用，或是否需要 `user/activate`；
- `imageFeedFixture` 是按研究文档的模型说明**合成**的，真实响应的字段名与 `ImageFeedParams` 取值尚未对齐；
- `_sid_ssk_v3` 的解封装与注入尚未实现（`ssk.go` 只有 X25519 基础）。

### 3.4 App 登录（短信验证码）

8.84.5.5 APK 里没有 App 端扫码登录接口（`/api/sns/web/v1/login/qrcode/*` 属 Web，产出的是 Web cookie，
会被 `imagefeed` 判为 `-100`）。App 自己的登录接口是短信验证码（`type=login`）：

```text
GET  /api/sns/v1/system_service/vfc_code?phone&zone&type=login     # 发短信
GET  /api/sns/v1/system_service/check_code?phone&zone&code&type=login  # 换 mobile_token (data.token)
POST /api/sns/v4/user/login/code   form: mobile_token, zone, phone, android_id, android_version,
                                   type=phone, ruleId=1, after_register=false, ...   # Set-Cookie: sessionid 等
```

`xhsapp-login` 把三步之间的 cookie 与 native `main_hmac` 存在 `-state` 文件里，最后一步直接导出 `profile.json`：

```sh
xhsapp-login -state login_state.json -step send  -phone 13800000000
xhsapp-login -state login_state.json -step check -phone 13800000000 -code 123456
xhsapp-login -state login_state.json -step login -phone 13800000000 -profile profile.json
```

`-debug` 会打印实际发出的请求头/体与登录响应头/体。

### 3.5 461 风控验证（当前阻塞点）

`login/code` 被判定 `code:300014 设备异常` 时，响应头带 `Verifytype` 与 `Verifyuuid`。App 的处理链：

- `et8.b`（okhttp 拦截器）：`code == 461 || 471` → 调 `et8.d.a(...)` 起验证页；验证成功回调后，把原请求加上
  `x-re-post: <VerifyUuid>` 重放，直到不再是 461/471。
- `et8.d.a` 读 `VerifyType`/`VerifyUuid`，`verifyType` 200–299 走 `ReactNativeCaptchaLayout`（RN 页面
  `xhsdiscover://rn/kuri/identity-verify`），102–199 走 Web 验证码。`verifyType 290` 属 RN 身份验证。
- 验证是服务端下发的挑战（`VerifyUuid` 绑定本次请求），需要 App 内人工完成；纯服务端无解。

因此获取 App 会话的现实路径是**复用已登录设备**：iOS 本地备份 → `Library/Cookies/Cookies.binarycookies`
（脚本 `research/ios/backup_cookies.py`）→ 写入 `profile.json` 的 `cookies`。

---

## 4. 归档说明

本路线已终止（见顶部状态说明），本目录作为**唯一归档目录**保存全部研究结果：

```text
tools/xhsapp/
├─ README.md                          # 本文件：包设计、协议、实测记录
├─ docs/XHS_APP_IMAGEFEED_RESEARCH.md # 研究汇总（四层结论、实测、交付物、决策）
├─ research/signer/XhsBridge.java     # unidbg + libxyass.so 的 JSONL signer
├─ research/signer/XhsProbe.java      # 早期探针
├─ research/ios/backup_cookies.py     # iOS 本地备份取 Cookies.binarycookies
├─ *.go / *_test.go                   # Go 包（21 个测试）
└─ cmd/xhsapp-cli, cmd/xhsapp-login   # 命令行
```

已永久删除的大体积材料（APK 解包、jadx 反编译 480MB、IPA 解包、RN 包、实测日志/状态文件等）不再保留；
如需重启该路线，按 `docs/XHS_APP_IMAGEFEED_RESEARCH.md` 第 11 节准备：

1. **APK**：8.84.5.5 / 8845112（SHA-256 `84c5f178...`）或 9.48.0 / 9480809（`3f7dcf5b...`），用于提取 `libxyass.so` 与 jadx 反编译。
2. **JDK 8/17 + Maven + unidbg 0.9.9**（`E:\xhs_tools` 已装，或按 README 3.1 重搭）。
3. **一次性 Bootstrap**：一台已登录小红书 App 的真机（iOS 本地备份 → `research/ios/backup_cookies.py`；Android root 导出 `/data/data/com.xingin.xhs/`）。
4. **SSK 解封装**：`AccountSskClient` 里 X25519 共享密钥到 32 字节 SSK 的 KDF/解密与 `_sid_ssk_v3` 序列化格式（层 3 未还原，但层 4 才是硬阻塞）。
5. **imagefeed 真实 query 与公共参数**：需要一份 App 抓包对齐 `page/num/source/...` 取值。

接入 `short_videos` 生产解析链路（把带音轨的 App 实况流并入 `video_candidates` / `live_photo`）
需要先跑通真实 signer + profile 并拿到脱敏真实响应，避免把未验证的路径带进线上；当前生产保持 PC Web 路线不变。

---

## 5. 参考

- [Rnote-dev/Xiaohongshu-Shield-Algorithm](https://github.com/Rnote-dev/Xiaohongshu-Shield-Algorithm)：9.19.2 shield 纯 Python 还原（Apache-2.0）；其 README 明确 HMAC 密钥需从真机 `shared_prefs/s.xml` 提取。
- [zero199901/xhs-unidbg-public](https://github.com/zero199901/xhs-unidbg-public)：9.33.0 ARM32 `libxyass.so` 的 unidbg 调用链（`initializeNative` → `initialize("main")` → `intercept(chain, ptr)`），匿名接口 `verify-pag` 实测 200。
