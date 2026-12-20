// Package proxy implements a streaming, zero-buffering anti-403 media proxy
// with SSRF IP-pinned dialing, manual cross-hop Referer preservation, Range/206 support,
// HEAD probing, and automatic platform Referer matching.
package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/ssrf"
)

const (
	defaultMaxRedirects  = 10
	defaultStreamTimeout = 5 * time.Minute
	defaultIdleTimeout   = 30 * time.Second
	magicSniffMaxBytes   = 64
	magicSniffMinBytes   = 12
)

var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 32*1024)
		return &buf
	},
}

type platformPreset struct {
	Label   string
	Referer string
}

var presets = map[string]platformPreset{
	"douyin":      {Label: "douyin", Referer: "https://www.douyin.com/"},
	"weibo":       {Label: "weibo", Referer: "https://weibo.com/"},
	"bilibili":    {Label: "bilibili", Referer: "https://www.bilibili.com/"},
	"xiaohongshu": {Label: "xiaohongshu", Referer: "https://www.xiaohongshu.com/"},
	"rednote":     {Label: "xiaohongshu", Referer: "https://www.rednote.com/"},
	"kuaishou":    {Label: "kuaishou", Referer: "https://www.kuaishou.com/"},
	"toutiao":     {Label: "toutiao", Referer: "https://www.toutiao.com/"},
	"pipixia":     {Label: "pipixia", Referer: "https://h5.pipix.com/"},
	"zuiyou":      {Label: "zuiyou", Referer: "https://h5.izuiyou.com/"},
	"netease":     {Label: "netease", Referer: "https://music.163.com/"},
	"doubao":      {Label: "doubao", Referer: "https://www.doubao.com/"},
	"jimeng":      {Label: "jimeng", Referer: "https://jimeng.jianying.com/"},
}

// Config configures the streaming media proxy Handler.
type Config struct {
	// Guard enforces SSRF checks and IP-pinned connections. Defaults to ssrf.DefaultGuard().
	Guard *ssrf.Guard
	// Transport optionally overrides the upstream http.RoundTripper (used in unit tests).
	Transport http.RoundTripper
	// MaxRedirects sets the maximum 3xx redirect hops followed manually (default 10).
	MaxRedirects int
	// StreamTimeout sets the fallback transfer timeout budget (default 5m). When set to a duration
	// shorter than IdleTimeout without an explicit IdleTimeout, IdleTimeout clamps to StreamTimeout.
	StreamTimeout time.Duration
	// IdleTimeout bounds maximum inactivity between upstream data reads (default 30s).
	// Each received header or body chunk resets the idle timer so multi-GB streams are never
	// truncated mid-flight while stalled connections abort promptly.
	IdleTimeout time.Duration
	// UserAgent sets the upstream User-Agent header (default httpx.DesktopUA).
	UserAgent string
}

// Handler is an http.Handler serving streaming media proxy requests.
type Handler struct {
	guard         *ssrf.Guard
	client        *http.Client
	maxRedirects  int
	streamTimeout time.Duration
	idleTimeout   time.Duration
	userAgent     string
}

// NewHandler creates a streaming anti-hotlink proxy Handler.
func NewHandler(cfg Config) *Handler {
	guard := cfg.Guard
	if guard == nil {
		guard = ssrf.DefaultGuard()
	}
	maxRedir := cfg.MaxRedirects
	if maxRedir <= 0 {
		maxRedir = defaultMaxRedirects
	}
	timeout := cfg.StreamTimeout
	if timeout <= 0 {
		timeout = defaultStreamTimeout
	}
	idleTimeout := cfg.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultIdleTimeout
		if cfg.StreamTimeout > 0 && cfg.StreamTimeout < idleTimeout {
			idleTimeout = cfg.StreamTimeout
		}
	}
	ua := cfg.UserAgent
	if ua == "" {
		ua = httpx.DesktopUA
	}

	rt := cfg.Transport
	if rt == nil {
		rt = &http.Transport{
			Proxy:                  nil, // Never allow HTTP_PROXY env vars to bypass SSRF Guard DialContext
			DialContext:            guard.DialContext,
			ForceAttemptHTTP2:      true,
			MaxIdleConns:           200,
			MaxIdleConnsPerHost:    32,
			IdleConnTimeout:        90 * time.Second,
			TLSHandshakeTimeout:    10 * time.Second,
			ResponseHeaderTimeout:  20 * time.Second,
			ExpectContinueTimeout:  1 * time.Second,
			MaxResponseHeaderBytes: 32 << 10,
			DisableCompression:     true, // Stream raw media bytes and preserve Content-Length/Range
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		}
	}

	client := &http.Client{
		Transport: rt,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return &Handler{
		guard:         guard,
		client:        client,
		maxRedirects:  maxRedir,
		streamTimeout: timeout,
		idleTimeout:   idleTimeout,
		userAgent:     ua,
	}
}

// ServeHTTP handles GET, HEAD, POST, and OPTIONS requests for media proxying.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setCORSHeaders(w)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		writeProxyError(w, http.StatusMethodNotAllowed, contract.CodeBadRequest, "仅支持 GET、HEAD 或 POST 请求")
		return
	}

	params, err := extractProxyParams(r)
	if err != nil {
		writeProxyError(w, http.StatusBadRequest, contract.CodeBadRequest, "请求参数解析失败")
		return
	}

	rawInput := strings.TrimSpace(params["url"])
	isBase64Param := false
	if rawInput == "" {
		rawInput = strings.TrimSpace(params["proxyurl"])
		isBase64Param = true
	}
	if rawInput == "" {
		writeProxyError(w, http.StatusBadRequest, contract.CodeBadRequest, "参数 url 或 proxyurl 不能为空")
		return
	}

	targetURL, ok := DecodeTargetURL(rawInput, isBase64Param)
	if !ok {
		writeProxyError(w, http.StatusBadRequest, contract.CodeBadRequest, "URL 解码失败或格式无效")
		return
	}

	parsedTarget, err := h.guard.ValidateURL(targetURL)
	if err != nil {
		status := http.StatusBadRequest
		code := contract.CodeBadRequest
		msg := "URL 不允许代理：仅支持公网 80/443 端口的 http/https 地址"
		if errors.Is(err, ssrf.ErrDisallowedHost) {
			msg = "目标域名不在允许代理的白名单内"
		}
		writeProxyError(w, status, code, msg)
		return
	}

	preset := ResolvePreset(params["type"], parsedTarget.Hostname())
	mediaHint := strings.ToLower(strings.TrimSpace(params["mediatype"]))
	wantDownload := parseDownloadFlag(params["dl"], params["download"])

	ctx, wd := startIdleWatchdog(r.Context(), h.idleTimeout)
	defer wd.Stop()

	upstreamMethod := http.MethodGet
	if r.Method == http.MethodHead {
		upstreamMethod = http.MethodHead
	}

	resp, finalURL, err := h.fetchWithManualRedirects(ctx, wd, upstreamMethod, parsedTarget.String(), preset, mediaHint, r.Header)
	if err != nil {
		if errors.Is(err, ssrf.ErrBlockedIP) || errors.Is(err, ssrf.ErrDisallowedPort) || errors.Is(err, ssrf.ErrDisallowedScheme) || errors.Is(err, ssrf.ErrInvalidURL) {
			writeProxyError(w, http.StatusBadRequest, contract.CodeBadRequest, "重定向目标不允许代理：仅支持公网 80/443 http/https 地址")
			return
		}
		if errors.Is(err, ssrf.ErrDisallowedHost) {
			writeProxyError(w, http.StatusBadRequest, contract.CodeBadRequest, "重定向目标域名不在白名单内")
			return
		}
		if isUpstreamTimeout(ctx, r.Context(), err) {
			writeProxyError(w, http.StatusGatewayTimeout, contract.CodeGatewayTimeout, "上游媒体响应超时")
			return
		}
		writeProxyError(w, http.StatusBadGateway, contract.CodeInternalError, "上游媒体请求失败")
		return
	}
	defer resp.Body.Close()

	// Fallback if upstream CDN rejects HEAD with 405 Method Not Allowed
	if r.Method == http.MethodHead && resp.StatusCode == http.StatusMethodNotAllowed {
		_ = resp.Body.Close()
		probeHdr := r.Header.Clone()
		if probeHdr.Get("Range") == "" {
			probeHdr.Set("Range", "bytes=0-0")
		}
		resp, finalURL, err = h.fetchWithManualRedirects(ctx, wd, http.MethodGet, parsedTarget.String(), preset, mediaHint, probeHdr)
		if err != nil {
			if isUpstreamTimeout(ctx, r.Context(), err) {
				writeProxyError(w, http.StatusGatewayTimeout, contract.CodeGatewayTimeout, "上游媒体响应超时")
				return
			}
			writeProxyError(w, http.StatusBadGateway, contract.CodeInternalError, "上游媒体探测失败")
			return
		}
		defer resp.Body.Close()
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusNotModified {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			for _, hdr := range []string{"Content-Range", "ETag", "Last-Modified", "Accept-Ranges"} {
				if v := resp.Header.Get(hdr); v != "" {
					w.Header().Set(hdr, v)
				}
			}
		}
		msg := fmt.Sprintf("请求失败，HTTP状态码: %d", resp.StatusCode)
		if resp.StatusCode == http.StatusForbidden {
			msg += "（上游防盗链拒绝或直链签名已过期）"
		}
		errCode := contract.CodeInternalError
		switch resp.StatusCode {
		case http.StatusBadRequest, http.StatusRequestedRangeNotSatisfiable:
			errCode = contract.CodeBadRequest
		case http.StatusNotFound, http.StatusGone:
			errCode = contract.CodeNotFound
		case http.StatusTooManyRequests:
			errCode = contract.CodeTooManyRequests
		}
		writeProxyError(w, resp.StatusCode, errCode, msg)
		return
	}

	if resp.StatusCode == http.StatusNotModified {
		for _, hdr := range []string{"ETag", "Last-Modified", "Cache-Control", "Accept-Ranges"} {
			if v := resp.Header.Get(hdr); v != "" {
				w.Header().Set(hdr, v)
			}
		}
		w.WriteHeader(http.StatusNotModified)
		return
	}

	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	baseCT := baseMediaType(contentType)
	if isNonMediaContentType(baseCT) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		writeProxyError(w, http.StatusBadGateway, contract.CodeInternalError, "上游返回非媒体内容（可能触发防盗链或风控拦截）")
		return
	}

	var streamReader io.Reader = &activityReader{r: resp.Body, wd: wd}

	// Zero-copy 64-byte magic sniffing on offset-0 streams (strictly skipped for HEAD and mid-stream 206 ranges).
	if r.Method != http.MethodHead && shouldSniffLeadingBytes(resp.StatusCode, resp.Header.Get("Content-Range"), r.Header.Get("Range")) {
		var peekBuf [magicSniffMaxBytes]byte
		n, peekErr := readLeadingBytes(streamReader, peekBuf[:])
		if peekErr != nil {
			if isUpstreamTimeout(ctx, r.Context(), peekErr) {
				writeProxyError(w, http.StatusGatewayTimeout, contract.CodeGatewayTimeout, "上游媒体响应超时")
				return
			}
			writeProxyError(w, http.StatusBadGateway, contract.CodeInternalError, "上游媒体读取失败")
			return
		}
		peeked := peekBuf[:n]
		if looksLikeNonMediaPayload(peeked, baseCT) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			writeProxyError(w, http.StatusBadGateway, contract.CodeInternalError, "上游返回伪媒体错误页（可能触发防盗链或风控拦截）")
			return
		}
		if len(peeked) >= magicSniffMinBytes && isGenericBinaryContentType(baseCT) {
			if sniffedMIME, ok := sniffMediaMagic(peeked); ok {
				contentType = sniffedMIME
				baseCT = sniffedMIME
			}
		}
		if len(peeked) > 0 {
			streamReader = io.MultiReader(bytes.NewReader(peeked), streamReader)
		}
	}

	resolvedMedia := detectMediaKind(contentType, mediaHint, finalURL)
	if contentType == "" {
		if resolvedMedia == "image" {
			contentType = "image/jpeg"
		} else if resolvedMedia == "audio" {
			contentType = "audio/mpeg"
		} else {
			contentType = "video/mp4"
		}
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Proxy", fmt.Sprintf("%s-%s-proxy", preset.Label, resolvedMedia))

	// Preserve streaming / byte-range negotiation headers
	for _, hdr := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if v := resp.Header.Get(hdr); v != "" {
			w.Header().Set(hdr, v)
		}
	}
	if w.Header().Get("Accept-Ranges") == "" {
		w.Header().Set("Accept-Ranges", "bytes")
	}

	if resolvedMedia == "image" && !wantDownload {
		w.Header().Set("Cache-Control", "public, max-age=86400")
	}

	if wantDownload {
		ext := inferFileExtension(contentType, resolvedMedia, finalURL)
		filename := fmt.Sprintf("%s_%s_%s.%s", preset.Label, resolvedMedia, shortSHA256(targetURL), ext)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	}

	statusOut := resp.StatusCode
	if r.Method == http.MethodHead && statusOut == http.StatusPartialContent && r.Header.Get("Range") == "" {
		statusOut = http.StatusOK
		w.Header().Del("Content-Range")
	}
	w.WriteHeader(statusOut)

	if r.Method == http.MethodHead {
		return
	}

	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	_, _ = io.CopyBuffer(w, streamReader, *bufPtr)
}

func (h *Handler) fetchWithManualRedirects(
	ctx context.Context,
	wd *idleWatchdog,
	method string,
	initialURL string,
	preset platformPreset,
	mediaHint string,
	clientHeaders http.Header,
) (*http.Response, string, error) {
	current := initialURL
	for hop := 0; hop <= h.maxRedirects; hop++ {
		if hop > 0 {
			if _, err := h.guard.ValidateURL(current); err != nil {
				return nil, current, err
			}
		}

		req, err := http.NewRequestWithContext(ctx, method, current, nil)
		if err != nil {
			return nil, current, err
		}
		req.Header.Set("User-Agent", h.userAgent)
		req.Header.Set("Accept", acceptHeaderFor(mediaHint))
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
		if preset.Referer != "" {
			req.Header.Set("Referer", preset.Referer)
		}
		if rng := clientHeaders.Get("Range"); rng != "" {
			req.Header.Set("Range", rng)
		}
		if ifRng := clientHeaders.Get("If-Range"); ifRng != "" {
			req.Header.Set("If-Range", ifRng)
		}

		wd.Touch()
		resp, err := h.client.Do(req)
		if err != nil {
			return nil, current, err
		}
		wd.Touch()

		if httpx.IsRedirectStatus(resp.StatusCode) {
			locs := resp.Header.Values("Location")
			if len(locs) > 1 {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				return nil, current, httpx.ErrMultipleLocations
			}
			loc := ""
			if len(locs) == 1 {
				loc = strings.TrimSpace(locs[0])
			}
			if loc == "" {
				return resp, current, nil
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if hop == h.maxRedirects {
				return nil, current, httpx.ErrTooManyRedirects
			}
			for i := 0; i < len(loc); i++ {
				if loc[i] <= 0x20 || loc[i] == 0x7f || loc[i] == '\\' {
					return nil, current, ssrf.ErrInvalidURL
				}
			}
			nextURL, err := req.URL.Parse(loc)
			if err != nil {
				return nil, current, ssrf.ErrInvalidURL
			}
			current = nextURL.String()
			continue
		}

		return resp, current, nil
	}
	return nil, current, httpx.ErrTooManyRedirects
}

// DecodeTargetURL accepts either a plain HTTP(S) URL or a Base64-encoded URL
// (supporting standard, URL-safe, raw unpadded Base64, and `+` converted to space in query strings).
func DecodeTargetURL(raw string, preferBase64 bool) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return stripControlChars(raw), true
	}
	// Reject explicit non-http schemes immediately (e.g. file:///etc/passwd) so they aren't misread as base64.
	if strings.Contains(lower, "://") {
		return raw, true
	}

	normalized := strings.ReplaceAll(raw, " ", "+")
	normalized = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == '\t' {
			return -1
		}
		return r
	}, normalized)

	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if decoded, err := enc.DecodeString(normalized); err == nil && len(decoded) > 0 {
			candidate := stripControlChars(strings.TrimSpace(string(decoded)))
			if candidate != "" {
				return candidate, true
			}
		}
	}
	if !preferBase64 {
		return "", false
	}
	return "", false
}

// ResolvePreset selects the anti-hotlink Referer preset based on explicit `type` or target hostname (`auto`).
func ResolvePreset(typeParam, hostname string) platformPreset {
	key := strings.ToLower(strings.TrimSpace(typeParam))
	switch key {
	case "xhs":
		key = "xiaohongshu"
	case "rednote":
		key = "rednote"
	case "bili":
		key = "bilibili"
	case "ks":
		key = "kuaishou"
	case "wyy":
		key = "netease"
	}
	if key != "" && key != "auto" {
		if p, ok := presets[key]; ok {
			return p
		}
	}

	h := strings.ToLower(strings.TrimSpace(hostname))
	switch {
	case containsAny(h, "weibo", "weibocdn", "sinaimg"):
		return presets["weibo"]
	case containsAny(h, "bilivideo", "bilibili", "hdslb", "b23"):
		return presets["bilibili"]
	case containsAny(h, "rednotecdn", "rednote"):
		return presets["rednote"]
	case containsAny(h, "xhscdn", "xiaohongshu"):
		return presets["xiaohongshu"]
	case containsAny(h, "kwimgs", "kwaicdn", "yximgs", "kuaishou", "kwai", "wsukwai", "oskwai"):
		return presets["kuaishou"]
	case containsAny(h, "toutiao", "365yg", "ixigua"):
		return presets["toutiao"]
	case containsAny(h, "ppxvod", "pipix"):
		return presets["pipixia"]
	case containsAny(h, "izuiyou", "xiaochuankeji"):
		return presets["zuiyou"]
	case containsAny(h, "126.net", "163.com"):
		return presets["netease"]
	case containsAny(h, "doubaocdn", "doubao"):
		return presets["doubao"]
	case containsAny(h, "jimeng", "dreamina"):
		return presets["jimeng"]
	default:
		return presets["douyin"]
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func acceptHeaderFor(mediaHint string) string {
	switch mediaHint {
	case "image":
		return "image/heic,image/heif,image/avif,image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8"
	case "audio":
		return "audio/*,*/*;q=0.8"
	case "video":
		return "video/mp4,video/quicktime,video/x-m4v,video/*;q=0.9,*/*;q=0.8"
	default:
		return "*/*"
	}
}

func detectMediaKind(contentType, mediaHint, finalURL string) string {
	ct := baseMediaType(contentType)
	switch {
	case strings.HasPrefix(ct, "image/"):
		return "image"
	case strings.HasPrefix(ct, "audio/"):
		return "audio"
	case strings.HasPrefix(ct, "video/"):
		return "video"
	}
	if mediaHint == "image" || mediaHint == "video" || mediaHint == "audio" {
		return mediaHint
	}

	if u, err := url.Parse(finalURL); err == nil {
		if ciExt := extractCIFormatExt(u.RawQuery); ciExt != "" {
			return "image"
		}
		p := strings.ToLower(u.Path)
		for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif", ".heic", ".heif", ".image"} {
			if strings.HasSuffix(p, ext) {
				return "image"
			}
		}
		for _, ext := range []string{".mp3", ".flac", ".m4a", ".ogg", ".wav", ".aac"} {
			if strings.HasSuffix(p, ext) {
				return "audio"
			}
		}
		for _, ext := range []string{".mp4", ".mov", ".webm", ".m4v"} {
			if strings.HasSuffix(p, ext) {
				return "video"
			}
		}
		if isImageCDNHost(strings.ToLower(u.Hostname())) {
			return "image"
		}
	}

	uLower := strings.ToLower(finalURL)
	for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif", ".heic", ".heif"} {
		if strings.Contains(uLower, ext) {
			return "image"
		}
	}
	for _, ext := range []string{".mp3", ".flac", ".m4a", ".ogg", ".wav", ".aac"} {
		if strings.Contains(uLower, ext) {
			return "audio"
		}
	}
	return "video"
}

func inferFileExtension(contentType, mediaKind, finalURL string) string {
	ct := baseMediaType(contentType)
	switch ct {
	case "image/jpeg", "image/jpg":
		return "jpg"
	case "image/png":
		return "png"
	case "image/webp":
		return "webp"
	case "image/gif":
		return "gif"
	case "image/avif":
		return "avif"
	case "image/heic", "image/heif", "image/heic-sequence", "image/heif-sequence":
		return "heic"
	case "audio/flac", "audio/x-flac":
		return "flac"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/mp4", "audio/x-m4a", "audio/m4a":
		return "m4a"
	case "audio/ogg":
		return "ogg"
	case "audio/wav", "audio/x-wav":
		return "wav"
	case "audio/aac":
		return "aac"
	case "video/quicktime":
		return "mov"
	case "video/webm":
		return "webm"
	case "video/x-m4v":
		return "m4v"
	case "video/mp4":
		return "mp4"
	}
	if u, err := url.Parse(finalURL); err == nil {
		if ciExt := extractCIFormatExt(u.RawQuery); ciExt != "" {
			return ciExt
		}
		p := strings.ToLower(u.Path)
		switch {
		case strings.HasSuffix(p, ".jpeg"):
			return "jpg"
		case strings.HasSuffix(p, ".heif"):
			return "heic"
		}
		for _, ext := range []string{"mp4", "mov", "webm", "m4v", "flac", "mp3", "m4a", "ogg", "wav", "aac", "heic", "avif", "webp", "png", "jpg", "gif"} {
			if strings.HasSuffix(p, "."+ext) {
				return ext
			}
		}
	}
	switch mediaKind {
	case "image":
		return "jpg"
	case "audio":
		return "mp3"
	default:
		return "mp4"
	}
}

func baseMediaType(contentType string) string {
	ct := contentType
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = ct[:semi]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func isNonMediaContentType(baseCT string) bool {
	if baseCT == "" {
		return false
	}
	if strings.HasPrefix(baseCT, "text/") {
		return true
	}
	switch baseCT {
	case "application/json", "application/xml", "application/xhtml+xml":
		return true
	}
	return strings.HasSuffix(baseCT, "+json") || strings.HasSuffix(baseCT, "+xml")
}

func isGenericBinaryContentType(baseCT string) bool {
	switch baseCT {
	case "", "application/octet-stream", "binary/octet-stream":
		return true
	default:
		return false
	}
}

func isImageCDNHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.HasPrefix(host, "sns-img-") ||
		strings.HasPrefix(host, "sns-webpic-") ||
		strings.HasPrefix(host, "sns-avatar-") ||
		strings.HasPrefix(host, "sns-na-i") ||
		strings.HasPrefix(host, "sns-web-i") {
		return true
	}
	if host == "douyinpic.com" ||
		strings.HasSuffix(host, ".douyinpic.com") ||
		host == "byteimg.com" ||
		strings.HasSuffix(host, ".byteimg.com") ||
		host == "ibytedtos.com" ||
		strings.HasSuffix(host, ".ibytedtos.com") {
		return true
	}
	switch host {
	case "ci.xiaohongshu.com", "ci.rednote.com", "qimg.xiaohongshu.com", "picasso-static.xiaohongshu.com":
		return true
	default:
		return false
	}
}

// extractCIFormatExt extracts normalized image extensions from Data Infinite / ImageView2 query parameters
// such as `?imageView2/2/w/0/format/png` or `?imageView2/format/heic`.
func extractCIFormatExt(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	q := strings.ToLower(rawQuery)
	if !strings.Contains(q, "imageview2") && !strings.Contains(q, "image_process") {
		return ""
	}
	const marker = "/format/"
	idx := strings.LastIndex(q, marker)
	if idx < 0 {
		return ""
	}
	rest := q[idx+len(marker):]
	end := len(rest)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			end = i
			break
		}
	}
	switch rest[:end] {
	case "jpg", "jpeg":
		return "jpg"
	case "png":
		return "png"
	case "webp":
		return "webp"
	case "gif":
		return "gif"
	case "avif":
		return "avif"
	case "heic", "heif":
		return "heic"
	default:
		return ""
	}
}

func shouldSniffLeadingBytes(statusCode int, contentRange, reqRange string) bool {
	if statusCode == http.StatusOK {
		return true
	}
	if statusCode != http.StatusPartialContent {
		return false
	}
	cr := strings.ToLower(strings.TrimSpace(contentRange))
	if cr != "" {
		return strings.HasPrefix(cr, "bytes 0-") || strings.HasPrefix(cr, "bytes=0-")
	}
	rr := strings.ToLower(strings.TrimSpace(reqRange))
	return rr == "" || strings.HasPrefix(rr, "bytes=0-")
}

func readLeadingBytes(r io.Reader, buf []byte) (int, error) {
	n, err := io.ReadFull(r, buf)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return n, nil
	}
	return n, err
}

func looksLikeNonMediaPayload(peeked []byte, baseCT string) bool {
	trimmed := trimLeadingSpaceAndBOM(peeked)
	if len(trimmed) < 5 {
		return false
	}
	for _, prefix := range []string{"<!doctype", "<html", "<?xml", "<error"} {
		if hasASCIIFoldPrefix(trimmed, prefix) {
			return true
		}
	}
	if !strings.HasPrefix(baseCT, "image/") && !strings.HasPrefix(baseCT, "video/") && !strings.HasPrefix(baseCT, "audio/") {
		if bytes.HasPrefix(trimmed, []byte(`{"`)) {
			lower := strings.ToLower(string(trimmed))
			for _, key := range []string{`"code"`, `"error"`, `"msg"`, `"message"`, `"status"`} {
				if strings.Contains(lower, key) {
					return true
				}
			}
		}
	}
	return false
}

func trimLeadingSpaceAndBOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		b = b[3:]
	}
	for len(b) > 0 {
		switch b[0] {
		case ' ', '\t', '\r', '\n':
			b = b[1:]
		default:
			return b
		}
	}
	return b
}

func hasASCIIFoldPrefix(b []byte, lowerPrefix string) bool {
	if len(b) < len(lowerPrefix) {
		return false
	}
	for i := 0; i < len(lowerPrefix); i++ {
		c := b[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerPrefix[i] {
			return false
		}
	}
	return true
}

// sniffMediaMagic inspects up to 64 leading bytes (aligned with Android MediaFileType)
// to determine the exact MIME type for extensionless / application/octet-stream CDN objects.
func sniffMediaMagic(peeked []byte) (string, bool) {
	if len(peeked) < magicSniffMinBytes {
		return "", false
	}
	switch {
	case peeked[0] == 0xFF && peeked[1] == 0xD8 && peeked[2] == 0xFF:
		return "image/jpeg", true
	case bytes.HasPrefix(peeked, []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}):
		return "image/png", true
	case bytes.HasPrefix(peeked, []byte("GIF87a")) || bytes.HasPrefix(peeked, []byte("GIF89a")):
		return "image/gif", true
	case bytes.Equal(peeked[0:4], []byte("RIFF")) && bytes.Equal(peeked[8:12], []byte("WEBP")):
		return "image/webp", true
	case bytes.Equal(peeked[4:8], []byte("ftyp")):
		major := string(peeked[8:12])
		ftypEnd := len(peeked)
		if boxSize := binary.BigEndian.Uint32(peeked[0:4]); boxSize >= 12 && int(boxSize) < ftypEnd {
			ftypEnd = int(boxSize)
		}
		if major == "avif" || major == "avis" || bytes.Contains(peeked[8:ftypEnd], []byte("avif")) {
			return "image/avif", true
		}
		switch major {
		case "heic", "heix", "hevc", "hevx", "mif1", "msf1":
			return "image/heic", true
		case "qt  ":
			return "video/quicktime", true
		case "M4A ":
			return "audio/mp4", true
		default:
			return "video/mp4", true
		}
	case bytes.HasPrefix(peeked, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		return "video/webm", true
	default:
		return "", false
	}
}

type idleWatchdog struct {
	mu      sync.Mutex
	timer   *time.Timer
	timeout time.Duration
	cancel  context.CancelCauseFunc
	stopped bool
}

func startIdleWatchdog(parent context.Context, idleTimeout time.Duration) (context.Context, *idleWatchdog) {
	ctx, cancel := context.WithCancelCause(parent)
	wd := &idleWatchdog{
		timeout: idleTimeout,
		cancel:  cancel,
	}
	wd.mu.Lock()
	wd.timer = time.AfterFunc(idleTimeout, func() {
		cancel(context.DeadlineExceeded)
	})
	wd.mu.Unlock()
	return ctx, wd
}

func (wd *idleWatchdog) Touch() {
	if wd == nil {
		return
	}
	wd.mu.Lock()
	if !wd.stopped && wd.timer != nil {
		wd.timer.Reset(wd.timeout)
	}
	wd.mu.Unlock()
}

func (wd *idleWatchdog) Stop() {
	if wd == nil {
		return
	}
	wd.mu.Lock()
	wd.stopped = true
	if wd.timer != nil {
		wd.timer.Stop()
	}
	cancel := wd.cancel
	wd.mu.Unlock()
	if cancel != nil {
		cancel(nil)
	}
}

func isUpstreamTimeout(ctx context.Context, parentCtx context.Context, err error) bool {
	if parentCtx != nil && parentCtx.Err() != nil {
		return errors.Is(parentCtx.Err(), context.DeadlineExceeded)
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(context.Cause(ctx), context.DeadlineExceeded)
}

type activityReader struct {
	r  io.Reader
	wd *idleWatchdog
}

func (ar *activityReader) Read(p []byte) (int, error) {
	ar.wd.Touch()
	n, err := ar.r.Read(p)
	if n > 0 {
		ar.wd.Touch()
	}
	return n, err
}

func parseDownloadFlag(dlParam, downloadParam string) bool {
	for _, v := range []string{dlParam, downloadParam} {
		s := strings.ToLower(strings.TrimSpace(v))
		switch s {
		case "1", "true", "yes", "attachment":
			return true
		case "0", "false", "no", "inline":
			return false
		}
	}
	return false
}

func extractProxyParams(r *http.Request) (map[string]string, error) {
	out := make(map[string]string)
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			out[strings.ToLower(k)] = vals[0]
		}
	}
	// Preserve raw unencoded query tail if caller passed `?url=https://example.com/a.mp4?x=1&y=2`
	// without percent-encoding `&`, and preserve literal `+` in signed CDN URLs so guard.ValidateURL
	// never rejects `+` decoded as space (0x20).
	if rawQ := r.URL.RawQuery; rawQ != "" {
		if u := extractUnencodedURLQuery(rawQ, "url="); u != "" {
			if parsedInner, err := url.Parse(out["url"]); err == nil && parsedInner.Scheme != "" {
				// Standard query worked; check if unknown query keys look like inner CDN params rather than proxy params
				// or if standard query decoding turned a literal '+' in the URL into a space.
				knownProxyKeys := map[string]bool{
					"url": true, "proxyurl": true, "type": true, "mediatype": true,
					"dl": true, "download": true, "key": true,
				}
				hasForeignKey := false
				if strings.Contains(rawQ, "&") {
					for k := range out {
						if !knownProxyKeys[k] {
							hasForeignKey = true
							break
						}
					}
				}
				plusDecodedToSpace := strings.Contains(out["url"], " ") && !strings.Contains(u, " ") && strings.Contains(u, "+")
				if hasForeignKey || plusDecodedToSpace {
					out["url"] = u
				}
			}
		}
	}

	if r.Method == http.MethodPost && r.Body != nil {
		ct := strings.ToLower(r.Header.Get("Content-Type"))
		body, err := httpx.ReadBodyLimit(r.Body, 64*1024)
		if err != nil {
			return nil, err
		}
		if len(body) > 0 {
			if strings.Contains(ct, "application/json") {
				var m map[string]any
				if err := json.Unmarshal(body, &m); err != nil {
					return nil, err
				}
				for k, v := range m {
					if s, ok := v.(string); ok && out[strings.ToLower(k)] == "" {
						out[strings.ToLower(k)] = s
					}
				}
			} else {
				vals, err := url.ParseQuery(string(body))
				if err == nil {
					for k, list := range vals {
						if len(list) > 0 && out[strings.ToLower(k)] == "" {
							out[strings.ToLower(k)] = list[0]
						}
					}
				}
			}
		}
	}
	return out, nil
}

var knownTrailingProxyKeys = map[string]bool{
	"type": true, "mediatype": true, "dl": true, "download": true, "key": true, "proxyurl": true,
}

func findProxyQueryParamValueStart(rawQuery, keyPrefix string) int {
	lower := strings.ToLower(rawQuery)
	needle := strings.ToLower(strings.TrimSuffix(keyPrefix, "=")) + "="
	if needle == "=" {
		return -1
	}
	offset := 0
	for offset <= len(lower) {
		idx := strings.Index(lower[offset:], needle)
		if idx < 0 {
			return -1
		}
		abs := offset + idx
		if abs == 0 || lower[abs-1] == '&' {
			return abs + len(needle)
		}
		offset = abs + 1
	}
	return -1
}

func extractUnencodedURLQuery(rawQuery, keyPrefix string) string {
	valStart := findProxyQueryParamValueStart(rawQuery, keyPrefix)
	if valStart < 0 {
		return ""
	}
	tail := rawQuery[valStart:]

	// Stop case-insensitively before trailing explicit proxy parameters (`&<key>=`).
	search := 0
	for search < len(tail) {
		amp := strings.IndexByte(tail[search:], '&')
		if amp < 0 {
			break
		}
		ampIdx := search + amp
		segStart := ampIdx + 1
		nextAmp := strings.IndexByte(tail[segStart:], '&')
		var seg string
		if nextAmp < 0 {
			seg = tail[segStart:]
		} else {
			seg = tail[segStart : segStart+nextAmp]
		}
		if eq := strings.IndexByte(seg, '='); eq > 0 {
			key := strings.ToLower(strings.TrimSpace(seg[:eq]))
			if knownTrailingProxyKeys[key] {
				tail = tail[:ampIdx]
				break
			}
		}
		search = segStart
	}

	// If the URL value itself is percent-encoded (`https%3A%2F%2F`), do not swallow unrelated `&foo=bar` params.
	if amp := strings.IndexByte(tail, '&'); amp >= 0 {
		lowerTail := strings.ToLower(tail)
		if !strings.HasPrefix(lowerTail, "http://") && !strings.HasPrefix(lowerTail, "https://") {
			tail = tail[:amp]
		}
	}

	return strings.TrimSpace(unescapePercentOnly(tail))
}

func unescapePercentOnly(s string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	buf := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi := fromHexChar(s[i+1])
			lo := fromHexChar(s[i+2])
			if hi >= 0 && lo >= 0 {
				buf = append(buf, byte((hi<<4)|lo))
				i += 2
				continue
			}
		}
		buf = append(buf, s[i])
	}
	return string(buf)
}

func fromHexChar(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	default:
		return -1
	}
}

func shortSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func stripControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

func setCORSHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key, Range, If-Range")
	w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges, ETag, Last-Modified, Content-Disposition, X-Proxy")
}

func writeProxyError(w http.ResponseWriter, httpStatus int, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(httpStatus)
	raw, _ := contract.Marshal(contract.Fail(code, msg))
	_, _ = w.Write(raw)
}
