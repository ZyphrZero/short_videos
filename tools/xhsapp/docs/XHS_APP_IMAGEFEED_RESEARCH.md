# 小红书 App 私有接口（imagefeed）服务端模拟研究汇总

- 日期：2026-12-20
- 状态：**已终止**（不再推进 App 私有接口路线）
- 决策：保留现有 **PC Web Live 图路线（无音频流）**；`tools/xhsapp` 与研究产物归档保留，不接入生产解析链路。

---

## 1. 结论摘要

目标：脱离真机，由服务端直接模拟小红书 App 请求 `GET /api/sns/v1/note/imagefeed`，拿到响应中带音轨的 Live Photo 视频流（Web 端转码阶段已物理剥离音轨）。

结论：**在"无真机 / 无已登录设备"的前提下不可行**。四层阻塞中：

| # | 阻塞 | 结论 | 说明 |
|---|---|---|---|
| 1 | `libxyass.so` 生成 `shield` + `xy-platform-info`，消费 `Xy-Ter-Str` 更新 `main_hmac` 重试 | **已解决（可脱离真机）** | unidbg 0.9.9 + 8.84.5.5 arm64 `libxyass.so` 跑通真实服务器：首次 406 → native 写 `main_hmac` 重试 → 200 |
| 2 | 有效 App 登录态会话（Web Cookie 无效，无会话返回 `code:-100`） | **受阻** | App 只有短信登录；`vfc_code` / `check_code` 正常，`login/code` 被第 4 层风控拦下，不下发 `sessionid` |
| 3 | X25519 密钥协商与 32 字节 `_sid_ssk_v3` 状态注入 | **未还原** | 仅有 X25519 基础实现（`ssk.go`），`AccountSskClient` 的解封装与 `_sid_ssk_v3` 注入格式未逆向 |
| 4 | Tiny + FingerPrintJni 真机指纹与设备激活（461 / `code:300014`） | **不可纯软件绕过** | `login/code` 返回 HTTP 461 / `300014`，带 `Verifytype: 290` + `Verifyuuid`，App 弹 RN 身份验证页（`xhsdiscover://rn/kuri/identity-verify`），人工通过后原请求带 `x-re-post: <VerifyUuid>` 重放 |

一句话：**层 1 是算法题，已解；层 2 依赖层 4，而层 4 是服务端下发的、需要 App 内人工完成的风控挑战，纯服务端无解。**

---

## 2. 研究材料

| 材料 | 路径 / 值 |
|---|---|
| Android APK | `C:\Users\Administrator\Downloads\xiaohongshu-6.apk`，8.84.5.5 / 8845112，SHA-256 `84c5f17874e0434802fa1d4003901090390eb9298ea3a41f2f7bd230d1a93b92` |
| `libxyass.so` | APK `lib/arm64-v8a/libxyass.so`，715,664 字节，SHA-256 `1931448b2df3aab744f2b09b4bce89e158bbf020f4f74ad53da2b08e05398d6f` |
| 签名证书 | `Arrays.hashCode` = `-1083242518` |
| iOS IPA | `C:\Users\Administrator\Downloads\小红书+-+你的生活兴趣社区_9.60.ipa`，9.60 / 9600872，bundle `com.xingin.discover`，arm64，`LC_ENCRYPTION_INFO_64 cryptid=0`（已砸壳） |
| 工具链 | JDK 8 `E:\xhs_tools\jdk8\jdk8u514-b01`、JDK 17 `jdk17`、Maven 3.9.16、jadx 1.5.6、unidbg 0.9.9（`E:\xhs_tools\unidbg-fetch\lib`）、Python 3.13 + pymobiledevice3 |
| 反编译产物 | 曾位于 `E:\xhs_workspace\jadx_out\sources`（89,899 个 Java，classes 全量）、`E:\xhs_workspace\jadx_d3\sources`（classes3 单独，7,733 个），已删除 |
| RN 包 | 曾位于 `E:\xhs_workspace\rn\`（`hammer-app.7z`、`lancer-slim.7z`、`poi.7z`，Hermes `.hbc`），已删除 |
| 研究代码 | `tools/xhsapp/research/signer/`（`XhsProbe.java`、`XhsBridge.java`）+ `tools/xhsapp/`（Go 包） |
| iOS 辅助 | `tools/xhsapp/research/ios/backup_cookies.py`（binarycookies 解析 + 备份提取，合成数据测试通过） |
| 设备 | iPhone `ChangQiu’s iPhone`（iPhone19,7，iOS 27.3，UDID `00008160-001930160200000A`），已配对未备份 |

---

## 3. 层 1：`libxyass.so` 签名（已解决）

### 3.1 机制

- 拦截器：`com.xingin.shield.http.XhsHttpInterceptor`（实例 native）：
  - 静态 `initializeNative()`
  - 实例 `initialize(String token) -> long cPtr`（token = `"main"`）
  - `intercept(Chain, long cPtr) -> Response`
  - `destroy(long)`
- 依赖：`ContextHolder.sContext / sDeviceId / sAppId / sJavaLogEnabled / sLogger`、`Base64Helper.decode/encodeToString`、`SharedPreferences`（持久化 `main_hmac`）。
- `appId = -319115519`。
- `xy-platform-info` 由 native 自己从 `PackageInfo.versionCode`（8845112）+ `ContextHolder.sDeviceId` 生成，Go 侧不要预置。
- `Xy-Ter-Str` → `main_hmac` → 重新签名重试的状态机完全在 native 拦截器内部完成；Go 侧只在整次 round trip 仍是 406 时再发起一次往返。

### 3.2 unidbg 关键修复

| 问题 | 根因 | 修复 |
|---|---|---|
| `Illegal JNI version: 0xffffffff`（`callJNI_OnLoad` 返回 -1） | `getStaticObjectField` 未处理 `ContextHolder->sLogger`，抛 `UnsupportedOperationException` 导致 `JNI_OnLoad` 异常退出 | `sLogger` 返回 `null`；`callStaticVoidMethodV` / `callVoidMethodV` 空实现 `ShieldLogger->*` |
| `okio/Buffer->close()`、`java/util/List->isEmpty()` 未处理 | JNI 未覆盖 | 补齐空实现 / 返回 `list.isEmpty()` |
| `Request.newBuilder()` 后签名头丢失 | 复用上一次的 `builtRequestHeaders` | `newBuilder()` 时重置为原始请求头 |
| POST body 未发送 | `HttpURLConnection` 未写 body | `doProceed()` 里 `setDoOutput(true)` 写入 `requestBodyBytes` |

### 3.3 踩坑：请求头大小写（重要）

Go 的 `http.Header` 会把头名规范化成 MIME 形式：

| App 原始头名 | Go 规范化后 |
|---|---|
| `xy-common-params` | `Xy-Common-Params` |
| `X-B3-TraceId` | `X-B3-Traceid` |
| `x-xray-traceid` | `X-Xray-Traceid` |

native shield 签名按**原始头名**取值，规范化后签名少算这些头，服务端永远回 406，且响应 `Xy-Ter-Str` 恰好等于传入的 `main_hmac`，重试死循环。对照实验（同一请求只改头名大小写）：

- `Xy-Common-Params` / `X-B3-Traceid` / `X-Xray-Traceid` → `406 attempts=2`，`Xy-Ter-Str == main_hmac`；
- `xy-common-params` / `X-B3-TraceId` / `x-xray-traceid` → `461 / 300014`（签名通过，进入风控）。

修复：`tools/xhsapp/deviceinfo.go` 的 `ApplyAppHeaders` 改用 `setRawHeader` / `getHeaderFold` 保留原始大小写。**该问题同样影响 `imagefeed` 请求。**

### 3.4 实测结果（真实服务器）

- 无 Cookie 首次 `GET /api/sns/v1/note/imagefeed`：`proceed#1` → HTTP 406 + 真实 `Xy-Ter-Str`；native 写入 `main_hmac` 重试 `proceed#2` → 200 `{"code":-100,"success":false,"msg":"登录已过期"}`。
- 同进程第二次请求：`proceed#1` 直接 200（`main_hmac` 链复用生效）。
- `GET /api/sns/v2/user/phone/zones` → 200（41KB 正常数据）。
- `xhsapp-cli` → `BridgeSigner` → `XhsBridge` → 真实服务器：正确归类 `ErrSessionExpired`。
- `check_code` 无效验证码 → `code=-14005 msg="手机验证码错误"`。

---

## 4. 层 2：App 登录态

### 4.1 接口（8.84.5.5）

```text
GET  /api/sns/v1/system_service/vfc_code?phone&zone&type=login          # 发短信
GET  /api/sns/v1/system_service/check_code?phone&zone&code&type=login   # 换 mobile_token (data.token)
POST /api/sns/v4/user/login/code                                        # 表单登录
     form: mobile_token, zone, phone, type=phone, android_id, android_version,
           gaid, oaid, pasteboard, category, mac, attribution_id, imei_encrypted,
           imei, idfa, idfv, channel, ruleId=1, after_register=false, source, acct_group_id
```

- 登录页默认：`kq5.a.f139951e="login"`、`f139947a="86"`。
- App 的 okhttp 拦截器链（`XhsNetworkModule`）：`h79.d`（`xy-direction` / `destination-zone`）、`h79.g`（`xy-scene`）、`z78.q`、`g99.l`、`b88.a`、`z78.n`（Referer `https://app.xhs.cn/`）、`z78.b0`（`xy-common-params`）、`h79.a`（common params 提供者）、`h79.b`（`X-B3-TraceId` / `x-xray-traceid`）、`h79.c`、`z78.j`、`f93.b`、`z78.y`、`z78.z`（User-Agent：`Dalvik/2.1.0 ... Resolution/1080*2400 Version/8.84.5.5 Build/8845112 Device/(Xiaomi;22081212C) discover/8.84.5.5`）。
- `xy-common-params` 28 键顺序（`h79.a.b()`）：`platform, versionName, channel, lang, deviceId, fid, project_id, app_id, build, sid, t, uis, identifier_flag, x_trace_page_current, tz, launch_id, teenager, cpu_name, device_model, gid, overseas_channel, folder_type, dlang, did, holder_ctry, active_ctry, auto_trans, mlanguage`。
- 无 App 端扫码登录接口；`/api/sns/web/v1/login/qrcode/*` 是 Web 的，产出 Web Cookie，被 `imagefeed` 判 `-100`。

### 4.2 实测记录（2026-12-20，手机号 `131****3069`）

| 步骤 | 结果 |
|---|---|
| `vfc_code` | 200，`user_exists=true`（短信真实下发） |
| `check_code`（真实验证码） | 200，`exists=true need_passwd=false`，`data.token="mobile_token:xxx"`（23 字节） |
| `login/code`（旧 token / 新验证码新 token / 随机 UUID device_id + 随机 android_id） | 全部 **HTTP 461 / `code:300014`**，`msg="设备异常，请尝试关闭/卸载风险插件或重启试试"`，响应头 `Verifytype: 290`、`Verifyuuid: <uuid>$<base64>`，无 `Set-Cookie`（仅 `acw_tc`） |

- 同一 `mobile_token` 可重复使用（461 不消费 token），因此排除了 token 过期/被标记。
- 换随机 UUID `device_id`、随机 `android_id` 结果相同 → 不是设备标识格式问题。

---

## 5. 层 4：461 风控验证（当前阻塞点）

### 5.1 App 的处理链（jadx 反编译）

- `et8.b`（okhttp 拦截器）：`code == 461 || 471` → 调 `et8.d.a(true, SUB_TYPE_COMMON, url, activity, a(b0,d0), C0902b(y))`；
  - 验证成功回调后：`request.newBuilder().header("x-re-post", VerifyUuid).build()`，重放原请求，直到不再是 461/471。
- `et8.d.a`：读 `VerifyType` / `VerifyUuid` / `VerifyMsg`；`verifyType` 200–299 走 `ReactNativeCaptchaLayout`（RN 页面 `xhsdiscover://rn/kuri/identity-verify?verifyType=..&verifyBiz=461&sourceSite=..&verifyUuid=..`），102–199 走 `WebCaptchaLayout`，101 归到默认类型。
- `verifyType 290` 属 RN 身份验证；挑战是服务端下发的（`VerifyUuid` 绑定本次请求），需要 App 内人工完成，**纯服务端无解**。
- RN 包为 Hermes 字节码（`assets/rn/*.7z` → `.hbc`），字符串已被压缩，未进一步逆向。

### 5.2 `fid`（设备指纹）

- `xy-common-params` 的 `fid` 来自 `h79.a.x` → `SecurityHelper.a()` → `f71511b ? bk.a.f11073a.getFingerPrint() : ""`，即 `com.xingin.a.a.f.FingerPrintJni`（`libtiny.so`，6.7MB，未运行）。
- 当前重放里 `fid` 为空；它可能是风控加分项，但即使补上，仍要过 `Verifytype 290` 的挑战。

### 5.3 其他风控相关接口（未使用）

`/api/sns/v1/user/login/risk/status`、`/api/sns/v1/user/verify_identity`、`/api/sns/v1/user/verify/verify_info`、`/api/sns/v1/user/login/devices`、`/api/sns/v1/user/login/devices/remove`、`/api/sns/v1/user/login/devices/history`、`/api/sns/v1/user/login/sid_reason`。

---

## 6. 层 3：X25519 与 `_sid_ssk_v3`（未还原）

- `tools/xhsapp/ssk.go` 只有 X25519 密钥对与共享密钥计算。
- `AccountSskClient` 的 SSK 解封装、32 字节 `_sid_ssk_v3` 状态注入格式未逆向；因为拿不到 App 会话，也没有真实样本可对齐。

---

## 7. 错误码 / 状态码速查

| 现象 | 含义 |
|---|---|
| HTTP 406（响应带 `Xy-Ter-Str`） | 签名被拒，需把 `Xy-Ter-Str` 作为 `main_hmac` 重试；重试后仍 406 且 `Xy-Ter-Str == main_hmac` → 头名/签名不匹配 |
| HTTP 461 / `code:300014` | 设备风控（`设备异常，请尝试关闭/卸载风险插件或重启试试`），响应头 `Verifytype` / `Verifyuuid` |
| `code:300015` | 浏览器运行环境异常（未补 App 头时出现） |
| `code:-14005` | 手机验证码错误 |
| `code:-100` | 登录已过期（无 App 会话） |

---

## 8. 交付物清单

### 8.1 Go 包 `tools/xhsapp`（独立包，未接入生产）

| 文件 | 作用 |
|---|---|
| `profile.go` / `profile.example.json` | 导出画像校验/脱敏 |
| `signer.go` | `Signer` 接口、`SignedRequest` / `SignedResponse` |
| `bridge.go` | `BridgeSigner`：signer 子进程 JSONL 协议（`ping` / `roundtrip` / `state` / `shutdown`），解析响应 `state.prefs`，暴露 `HMAC()` / `State()` |
| `deviceinfo.go` | App 版本常量、`DeviceInfo`、`UserAgent()`、`CommonParams()`（28 键顺序）、`ApplyAppHeaders()`（原始头名大小写） |
| `client.go` | `Client.Do` / `ImageFeed`：406 再往返一次，错误分类 `ErrSessionExpired` / `ErrDeviceRisk` / `ErrSignatureRejected` / `ErrUpstream` |
| `imagefeed.go` | `ImageFeedParams`、响应模型（snake_case + camelCase 兼容）、`ExtractLivePhotoStreams`、`FilterAudioStreams`（`audio_channels=0` 判静音） |
| `login.go` | App 短信登录三步 + cookie jar + `DebugHook` |
| `ssk.go` | X25519 基础 |
| `cmd/xhsapp-cli` | 命令行调 `imagefeed` |
| `cmd/xhsapp-login` | 短信登录三步（`send` / `check` / `login` / `status`），`-debug` 打印请求/响应，导出 `profile.json` |
| `*_test.go` | 21 个测试，`go test ./tools/xhsapp/... -count=1` 全通过 |
| `README.md` | 设计、协议、实测记录（3.3）、登录（3.4）、461 风控（3.5） |

### 8.2 研究源码（归档在 `tools/xhsapp/research/`）

- `research/signer/XhsBridge.java`：unidbg 0.9.9 + 8.84.5.5 arm64 `libxyass.so` 的 JSONL signer，支持 `--so --apk --device-id --token --hmac --app-id --verbose --pref`。
- `research/signer/XhsProbe.java`：早期探针（曾验证 406→重试→200）。
- `research/ios/backup_cookies.py`：iOS 本地备份提取 + `Cookies.binarycookies` 解析（只读 `Manifest.db`，筛 `domain LIKE %xingin%`，支持 `--out --domain-substr --json`）。

`E:\xhs_workspace` 已于 2026-12-20 清理并删除（永久删除，不进回收站）：`apk\`（111MB）、`jadx_out\`（480MB）、`jadx_d3\`（37MB）、`rn\`（20MB）、`ref\`（282KB）、`ios\Payload\`、`ios\strings.txt`（31MB）、`ios\apps.json`、各 `.class` / `.exe` / `.log` / `.jsonl` / `login_state*.json`。

---

## 9. 为什么放弃

1. **层 4 无解**：461 是服务端下发的挑战（`VerifyUuid` 绑定请求），必须在 App 内人工完成验证；合成设备画像（unidbg、`fid` 为空、假 `device_id`）必然触发。
2. **时间/维护成本高**：要拿到会话只能依赖已登录真机（iOS 本地备份取 `Cookies.binarycookies`，或真机抓包/云手机 Bootstrap），再叠加 `libxyass` unidbg、`_sid_ssk_v3` 逆向、设备指纹 `libtiny.so`，每一步都是持续对抗。
3. **收益有限**：即使跑通，也只多出"带音轨的实况流"这一项能力，而 Web 端 Live 图（无音轨）已能满足现有解析链路。

---

## 10. 保留路线：PC Web Live 图（无音频流）

- 生产代码：`internal/platforms/xiaohongshu/media.go`（`collectLivePhotoStreams`、`extractStreamCandidatesFromMaps`、`sortStreamCandidates`）、`model.go`（`xhsImageItem.livePhoto` / `stream` / `audioChannels` / `audioBitrate`）、`url_cookie.go`、`jsstate.go`。
- Web 端响应里 `stream` 的 `h264/h265/h266/av1` 候选可以解析出视频地址，但转码阶段已剥离音轨（`audio_channels=0`，无 `audioBitrate`），因此输出为无声 Live 图视频。
- `tools/xhsapp` 的 `ExtractLivePhotoStreams` / `FilterAudioStreams` 仅作能力保留，不接入生产；如未来 Web 响应出现带音轨的 `stream_type`（例如 `LIVE_CLEAN`），现有代码可直接识别。
- 边界：不调用任何 App 私有接口、不需要登录态、不涉及风控。

---

## 11. 如未来重启该路线的最小路径（仅备忘）

1. 一台**已登录小红书 App 的真机**（iOS 或 Android）作为一次性 Bootstrap：
   - iOS：本地备份 → `backup_cookies.py` → `Cookies.binarycookies` → `sessionid / sessionid_ss / sid_tt / uid_tt / uid_tt_ss / a1`；
   - Android（root/模拟器）：导出 `/data/data/com.xingin.xhs/` 下的 cookie 存储与设备标识。
2. 用 `XhsBridge`（unidbg + `libxyass.so`）+ `profile.json` 调 `imagefeed`，先确认 `code=0`，再对齐真实响应字段与 `ImageFeedParams`。
3. 再决定是否补 `_sid_ssk_v3`（层 3）与 `fid`（`libtiny.so`）。
4. 设备会话会过期，需要定期重新 Bootstrap；这也是本路线不适合作为长期生产方案的原因。

---

## 12. 现场状态

- 未改动 iPhone 的任何设置；**未生成备份**；仅做过只读查询（`lockdown info`、`apps list`）。
- 生产解析链路（`internal/platforms/xiaohongshu`）**未做任何改动**，保持 PC Web Live 图（无音频流）路线。
- 归档：代码、文档、研究源码全部集中在 `tools/xhsapp/` 一个目录下（`docs/` 汇总文档、`research/` 研究源码、Go 包与 `cmd/`），未接入 `internal/`；`go build ./...` / `go test ./tools/xhsapp/...` 通过。
- `E:\xhs_workspace` 已清空并删除；大体积反编译/解包产物已永久删除，不再保留。
