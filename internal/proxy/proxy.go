// Package proxy implements a streaming, zero-buffering anti-403 media proxy
// with SSRF IP-pinned dialing, manual cross-hop Referer preservation, Range/206 support,
// HEAD probing, and automatic platform Referer matching.
package proxy

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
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
	// StreamTimeout caps total upstream transfer duration (default 5m).
	StreamTimeout time.Duration
	// UserAgent sets the upstream User-Agent header (default httpx.DesktopUA).
	UserAgent string
}

// Handler is an http.Handler serving streaming media proxy requests.
type Handler struct {
	guard         *ssrf.Guard
	client        *http.Client
	maxRedirects  int
	streamTimeout time.Duration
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

	ctx, cancel := context.WithTimeout(r.Context(), h.streamTimeout)
	defer cancel()

	upstreamMethod := http.MethodGet
	if r.Method == http.MethodHead {
		upstreamMethod = http.MethodHead
	}

	resp, finalURL, err := h.fetchWithManualRedirects(ctx, upstreamMethod, parsedTarget.String(), preset, mediaHint, r.Header)
	if err != nil {
		if errors.Is(err, ssrf.ErrBlockedIP) || errors.Is(err, ssrf.ErrDisallowedPort) || errors.Is(err, ssrf.ErrDisallowedScheme) || errors.Is(err, ssrf.ErrInvalidURL) {
			writeProxyError(w, http.StatusBadRequest, contract.CodeBadRequest, "重定向目标不允许代理：仅支持公网 80/443 http/https 地址")
			return
		}
		if errors.Is(err, ssrf.ErrDisallowedHost) {
			writeProxyError(w, http.StatusBadRequest, contract.CodeBadRequest, "重定向目标域名不在白名单内")
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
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
		resp, finalURL, err = h.fetchWithManualRedirects(ctx, http.MethodGet, parsedTarget.String(), preset, mediaHint, probeHdr)
		if err != nil {
			writeProxyError(w, http.StatusBadGateway, contract.CodeInternalError, "上游媒体探测失败")
			return
		}
		defer resp.Body.Close()
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusNotModified {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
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

	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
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
	_, _ = io.CopyBuffer(w, resp.Body, *bufPtr)
}

func (h *Handler) fetchWithManualRedirects(
	ctx context.Context,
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

		resp, err := h.client.Do(req)
		if err != nil {
			return nil, current, err
		}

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
		return "image/avif,image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8"
	case "audio":
		return "audio/*,*/*;q=0.8"
	case "video":
		return "video/mp4,video/x-m4v,video/*;q=0.9,*/*;q=0.8"
	default:
		return "*/*"
	}
}

func detectMediaKind(contentType, mediaHint, finalURL string) string {
	ct := strings.ToLower(contentType)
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
	uLower := strings.ToLower(finalURL)
	for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif"} {
		if strings.Contains(uLower, ext) {
			return "image"
		}
	}
	for _, ext := range []string{".mp3", ".flac", ".m4a", ".ogg", ".wav"} {
		if strings.Contains(uLower, ext) {
			return "audio"
		}
	}
	return "video"
}

func inferFileExtension(contentType, mediaKind, finalURL string) string {
	ct := strings.ToLower(strings.Split(contentType, ";")[0])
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
	case "audio/flac":
		return "flac"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/mp4", "audio/x-m4a":
		return "m4a"
	case "video/webm":
		return "webm"
	case "video/mp4":
		return "mp4"
	}
	if u, err := url.Parse(finalURL); err == nil {
		p := strings.ToLower(u.Path)
		for _, ext := range []string{"mp4", "webm", "flac", "mp3", "m4a", "webp", "png", "jpg", "gif"} {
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
	// Preserve raw unencoded query tail if caller passed `?url=https://example.com/a.mp4?x=1&y=2` without percent-encoding `&`
	if rawQ := r.URL.RawQuery; rawQ != "" {
		if u := extractUnencodedURLQuery(rawQ, "url="); u != "" && strings.Contains(rawQ, "&") {
			// Only override if standard query split truncated parameters belonging to the inner URL
			if parsedInner, err := url.Parse(out["url"]); err == nil && parsedInner.Scheme != "" {
				// Standard query worked; check if unknown query keys look like inner CDN params rather than proxy params
				knownProxyKeys := map[string]bool{
					"url": true, "proxyurl": true, "type": true, "mediatype": true,
					"dl": true, "download": true, "key": true,
				}
				hasForeignKey := false
				for k := range out {
					if !knownProxyKeys[k] {
						hasForeignKey = true
						break
					}
				}
				if hasForeignKey {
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

func extractUnencodedURLQuery(rawQuery, keyPrefix string) string {
	idx := strings.Index(rawQuery, keyPrefix)
	if idx < 0 {
		return ""
	}
	tail := rawQuery[idx+len(keyPrefix):]
	// Stop before trailing explicit proxy parameters if appended at the end
	for _, marker := range []string{"&type=", "&mediatype=", "&dl=", "&download=", "&key="} {
		if mIdx := strings.Index(tail, marker); mIdx >= 0 {
			tail = tail[:mIdx]
		}
	}
	if decoded, err := url.QueryUnescape(tail); err == nil {
		return strings.TrimSpace(decoded)
	}
	return strings.TrimSpace(tail)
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
	w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges, Content-Disposition, X-Proxy")
}

func writeProxyError(w http.ResponseWriter, httpStatus int, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(httpStatus)
	raw, _ := contract.Marshal(contract.Fail(code, msg))
	_, _ = w.Write(raw)
}
