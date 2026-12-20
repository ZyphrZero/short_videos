package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jiuhunwl/short_videos/docs"
	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/proxy"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
	"github.com/jiuhunwl/short_videos/internal/ssrf"
	"github.com/jiuhunwl/short_videos/internal/webui"
)

const (
	maxBatchParseItems         = 10
	maxBatchExtractItems       = 50
	batchParseConcurrency      = 3
	minCommentParseTimeout     = 60 * time.Second
	minExpandableTimeout       = 15 * time.Second
	authQRCreateRateLimitRPS   = 0.2
	authQRCreateRateLimitBurst = 3
)

// Dependencies bundles components injected into Server.
type Dependencies struct {
	Config       Config
	Registry     *registry.Registry
	ProxyHandler *proxy.Handler
	Logger       *slog.Logger
}

// Server wraps the HTTP mux and middleware chain.
type Server struct {
	cfg             Config
	reg             *registry.Registry
	proxy           *proxy.Handler
	logger          *slog.Logger
	limiter         *RateLimiter
	qrCreateLimiter *RateLimiter
	handler         http.Handler
}

// New constructs an HTTP Server mounting the modern Go REST endpoints.
func New(deps Dependencies) (*Server, error) {
	cfg := deps.Config
	if cfg.ParseTimeout <= 0 {
		cfg.ParseTimeout = 25 * time.Second
	}
	if cfg.AuthTimeout <= 0 {
		cfg.AuthTimeout = 30 * time.Second
	}
	if cfg.ProxyTimeout <= 0 {
		cfg.ProxyTimeout = 300 * time.Second
	}
	if cfg.MaxParseBodyBytes <= 0 {
		cfg.MaxParseBodyBytes = DefaultMaxParseBodyBytes
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	reg := deps.Registry
	if reg == nil {
		reg = registry.New()
	}

	proxyHandler := deps.ProxyHandler
	if proxyHandler == nil {
		var allowlist *ssrf.Allowlist
		if cfg.ProxyWhitelistFile != "" {
			al, err := ssrf.LoadWhitelistFile(cfg.ProxyWhitelistFile)
			if err != nil {
				return nil, fmt.Errorf("load proxy whitelist %q: %w", cfg.ProxyWhitelistFile, err)
			}
			allowlist = al
		} else if len(cfg.ProxyAllowedSuffixes) > 0 {
			allowlist = ssrf.NewAllowlist(cfg.ProxyAllowedSuffixes...)
		}
		guard := ssrf.NewGuard(ssrf.Config{
			Allowlist: allowlist,
		})
		proxyHandler = proxy.NewHandler(proxy.Config{
			Guard:         guard,
			StreamTimeout: cfg.ProxyTimeout,
		})
	}

	var qrCreateLimiter *RateLimiter
	if cfg.RateLimitRPS > 0 {
		qrCreateLimiter = NewRateLimiter(authQRCreateRateLimitRPS, authQRCreateRateLimitBurst)
	}

	s := &Server{
		cfg:             cfg,
		reg:             reg,
		proxy:           proxyHandler,
		logger:          logger,
		limiter:         NewRateLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst),
		qrCreateLimiter: qrCreateLimiter,
	}
	s.handler = s.withMiddlewares(s.buildMux())
	return s, nil
}

// Handler returns the root http.Handler with all middlewares applied.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Close releases background resources held by registered platform parsers (such as active QR login browsers).
func (s *Server) Close() error {
	if s == nil || s.reg == nil {
		return nil
	}
	return s.reg.Close()
}

func (s *Server) buildMux() *http.ServeMux {
	mux := http.NewServeMux()

	// Health check, OpenAPI specification & platform discovery
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/openapi.yaml", s.handleOpenAPISpec)
	mux.HandleFunc("/api/v1/openapi.yaml", s.handleOpenAPISpec)
	mux.HandleFunc("/api/v1/platforms", s.handlePlatforms)

	// Modern REST parsing endpoints
	mux.HandleFunc("/api/v1/parse", s.handleAutoParse)
	mux.HandleFunc("/api/v1/parse/batch", s.handleBatchParse)
	mux.HandleFunc("/api/v1/parse/{platform}", s.handlePlatformParse)

	// Platform Web QR-code authentication & session management endpoints
	mux.HandleFunc("/api/v1/auth/{platform}/qrcode/create", s.handleAuthQRCodeCreate)
	mux.HandleFunc("/api/v1/auth/{platform}/qrcode/status", s.handleAuthQRCodeStatus)
	mux.HandleFunc("/api/v1/auth/{platform}/qrcode/image", s.handleAuthQRCodeImage)
	mux.HandleFunc("/api/v1/auth/{platform}/session", s.handleAuthSession)
	mux.HandleFunc("/api/v1/auth/{platform}/logout", s.handleAuthLogout)

	// Streaming anti-hotlink proxy endpoint
	mux.Handle("/api/v1/proxy", s.proxy)

	// Embedded Web Studio frontend mounted strictly at canonical `/ui` (+ `/ui/*` static assets)
	mux.HandleFunc("/ui", s.handleWebUIIndex)
	mux.HandleFunc("/ui/", s.handleWebUIAsset)

	// Default catch-all returning 3.0-formatted 404 JSON instead of plain text
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			writeJSON(w, http.StatusOK, contract.OK(map[string]any{
				"service": "short_videos",
				"version": "3.0-go",
				"endpoints": []string{
					"/api/v1/parse",
					"/api/v1/parse/batch",
					"/api/v1/parse/{platform}",
					"/api/v1/auth/{platform}/qrcode/create",
					"/api/v1/auth/{platform}/qrcode/status",
					"/api/v1/auth/{platform}/qrcode/image",
					"/api/v1/auth/{platform}/session",
					"/api/v1/auth/{platform}/logout",
					"/api/v1/proxy",
					"/api/v1/platforms",
					"/openapi.yaml",
					"/api/v1/openapi.yaml",
					"/healthz",
				},
			}, "short_videos Go 服务运行中"))
			return
		}
		writeJSON(w, http.StatusNotFound, contract.Fail(contract.CodeNotFound, "接口路径不存在: "+r.URL.Path))
	})

	return mux
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 GET/HEAD 请求"))
		return
	}
	writeJSON(w, http.StatusOK, contract.OK(map[string]any{
		"status":    "ok",
		"platforms": len(s.reg.List()),
		"timestamp": time.Now().In(contract.ShanghaiZone).Format(contract.PublishTimeLayout),
	}, "ok"))
}

func (s *Server) handleOpenAPISpec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 HEAD 请求"))
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(docs.OpenAPIYAML)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(docs.OpenAPIYAML)
	}
}

func (s *Server) handleWebUIIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 HEAD 请求"))
		return
	}
	webui.ServeIndex(w, r)
}

func (s *Server) handleWebUIAsset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 HEAD 请求"))
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/ui/")
	if rel == "" || strings.EqualFold(rel, "index.html") {
		target := "/ui"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusPermanentRedirect)
		return
	}
	if !webui.ServeStaticAsset(w, r, rel) {
		writeJSON(w, http.StatusNotFound, contract.Fail(contract.CodeNotFound, "前端静态资源不存在: "+r.URL.Path))
	}
}

func (s *Server) handlePlatforms(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 GET/HEAD 请求"))
		return
	}
	platforms := s.reg.List()
	writeJSON(w, http.StatusOK, contract.OK(map[string]any{
		"count":     len(platforms),
		"platforms": platforms,
	}, "获取成功"))
}

func (s *Server) maxBodyBytes() int64 {
	if s != nil && s.cfg.MaxParseBodyBytes > 0 {
		return s.cfg.MaxParseBodyBytes
	}
	return DefaultMaxParseBodyBytes
}

func (s *Server) effectiveParseTimeout(req *registry.ParseRequest) time.Duration {
	timeout := 25 * time.Second
	if s != nil && s.cfg.ParseTimeout > 0 {
		timeout = s.cfg.ParseTimeout
	}
	if req != nil && parseBoolFlag(req.Param("include_comments", "")) && strings.TrimSpace(req.Param("comments_data", "")) == "" {
		if timeout >= minExpandableTimeout && timeout < minCommentParseTimeout {
			return minCommentParseTimeout
		}
	}
	return timeout
}

func (s *Server) handleAutoParse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 POST 请求"))
		return
	}
	parseReq, err := decodeParseRequestWithLimit(r, s.maxBodyBytes())
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.effectiveParseTimeout(parseReq))
	defer cancel()

	res, err := s.reg.ParseAuto(ctx, parseReq)
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	writeJSON(w, http.StatusOK, res.ToResponse())
}

func (s *Server) handlePlatformParse(w http.ResponseWriter, r *http.Request) {
	platform := strings.TrimSpace(r.PathValue("platform"))
	if platform == "" {
		s.handleAutoParse(w, r)
		return
	}
	s.servePlatform(w, r, platform)
}

func (s *Server) servePlatform(w http.ResponseWriter, r *http.Request, platform string) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 POST 请求"))
		return
	}
	parseReq, err := decodeParseRequestWithLimit(r, s.maxBodyBytes())
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.effectiveParseTimeout(parseReq))
	defer cancel()

	res, err := s.reg.ParsePlatform(ctx, platform, parseReq)
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	writeJSON(w, http.StatusOK, res.ToResponse())
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(p []byte) (int, error) {
	if sr.status == 0 {
		sr.status = http.StatusOK
	}
	n, err := sr.ResponseWriter.Write(p)
	sr.bytes += n
	return n, err
}

func (sr *statusRecorder) Flush() {
	if fl, ok := sr.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (s *Server) withMiddlewares(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}

		// 1. Panic recovery
		defer func() {
			if recovered := recover(); recovered != nil {
				s.logger.Error("http handler panic recovered",
					slog.Any("panic", recovered),
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.String("stack", string(debug.Stack())),
				)
				if rec.status == 0 {
					writeJSON(rec, http.StatusOK, contract.Fail(contract.CodeInternalError, "服务内部异常，请稍后重试"))
				}
			}

			s.logger.Info("http request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", rec.status),
				slog.Int("bytes", rec.bytes),
				slog.Duration("latency", time.Since(start)),
				slog.String("client_ip", extractClientIP(r, s.cfg.TrustProxyHeaders)),
			)
		}()

		// 2. CORS headers & Auth cross-site guard
		if isAuthPath(r.URL.Path) && s.cfg.APIKey == "" {
			// Without API_KEY, do not emit wildcard CORS on /api/v1/auth/* and reject cross-site
			// browser requests (e.g. malicious webpage <img src=".../qrcode/create"> GET DoS or XHR reads).
			setNoStoreHeaders(rec)
			if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
				writeJSON(rec, http.StatusForbidden, contract.Fail(contract.CodeUnauthorized, "禁止跨站访问认证接口，请同源调用或配置 API_KEY"))
				return
			}
			if r.Method == http.MethodOptions {
				rec.WriteHeader(http.StatusNoContent)
				return
			}
		} else {
			rec.Header().Set("Access-Control-Allow-Origin", "*")
			rec.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, DELETE, OPTIONS")
			rec.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key, X-Platform-Cookie, X-Rednote-Cookie, X-Tt-Token-Supplement, Range, If-Range")
			if r.Method == http.MethodOptions {
				rec.WriteHeader(http.StatusNoContent)
				return
			}
		}

		// Health probe bypasses rate limiting and API key authentication
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(rec, r)
			return
		}

		// 3. Per-IP Token Bucket rate limiting
		clientIP := extractClientIP(r, s.cfg.TrustProxyHeaders)
		if !s.limiter.Allow(clientIP, start) {
			rec.Header().Set("Retry-After", "1")
			writeJSON(rec, http.StatusOK, contract.Fail(contract.CodeTooManyRequests, "请求受限，请稍后重试"))
			return
		}

		// 4. Optional X-API-Key authentication (constant-time comparison; OpenAPI spec and `/ui` static shell remain publicly readable)
		if s.cfg.APIKey != "" && !isPublicOpenAPIPath(r.URL.Path) && !isPublicWebUIPath(r.URL.Path) && !verifyAPIKey(r, s.cfg.APIKey) {
			writeJSON(rec, http.StatusOK, contract.Fail(contract.CodeUnauthorized, "访问密钥缺失或无效"))
			return
		}

		next.ServeHTTP(rec, r)
	})
}

func verifyAPIKey(r *http.Request, expected string) bool {
	candidate := strings.TrimSpace(r.Header.Get("X-API-Key"))
	if candidate == "" {
		if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
			candidate = strings.TrimSpace(auth[7:])
		}
	}
	if candidate == "" {
		candidate = strings.TrimSpace(r.URL.Query().Get("key"))
	}
	if len(candidate) == 0 || len(candidate) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(expected)) == 1
}

func decodeParseRequest(r *http.Request) (*registry.ParseRequest, error) {
	return decodeParseRequestWithLimit(r, DefaultMaxParseBodyBytes)
}

func decodeParseRequestWithLimit(r *http.Request, maxBodyLimit int64) (*registry.ParseRequest, error) {
	if maxBodyLimit <= 0 {
		maxBodyLimit = DefaultMaxParseBodyBytes
	}
	params := make(map[string]string)

	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			params[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(vals[0])
		}
	}

	// Preserve unencoded `&` inside GET `?url=...` (including raw share text containing `&`)
	// while stopping before known outer API params. Rebuild `params` from only the outer query
	// segments outside the recovered `url=` slice so inner URL params (such as Xiaohongshu's
	// `&share_id=` or `&type=`) never pollute `params` or `req.ID`.
	if rawQ := r.URL.RawQuery; rawQ != "" && strings.Contains(rawQ, "&") && strings.Contains(strings.ToLower(rawQ), "url=") {
		if unencoded, outerQuery, ok := recoverUnencodedQueryURLWithOuter(rawQ); ok && len(unencoded) > len(params["url"]) {
			rebuilt := make(map[string]string)
			if outerQuery != "" {
				vals, _ := url.ParseQuery(outerQuery)
				for k, list := range vals {
					if len(list) > 0 {
						rebuilt[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(list[0])
					}
				}
			}
			rebuilt["url"] = unencoded
			params = rebuilt
		}
	}

	var rawTextBody string
	if r.Method == http.MethodPost && r.Body != nil {
		body, err := httpx.ReadBodyLimit(r.Body, maxBodyLimit)
		if err != nil {
			if errors.Is(err, httpx.ErrBodyTooLarge) {
				return nil, contract.ErrBadRequest(fmt.Sprintf("请求体超过大小限制（当前上限 %s，可通过环境变量 MAX_PARSE_BODY_BYTES 调整）", contract.FormatSize(maxBodyLimit)))
			}
			return nil, contract.ErrBadRequest("请求体读取失败")
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 {
			ct := strings.ToLower(r.Header.Get("Content-Type"))
			switch {
			case strings.Contains(ct, "application/json") || (ct == "" && trimmed[0] == '{'):
				var rawMap map[string]json.RawMessage
				if err := json.Unmarshal(trimmed, &rawMap); err != nil {
					return nil, contract.ErrBadRequest("JSON 请求体格式不正确")
				}
				for k, rawVal := range rawMap {
					key := strings.ToLower(strings.TrimSpace(k))
					if key == "" {
						continue
					}
					if s := decodeJSONParamValue(key, rawVal); s != "" {
						params[key] = s
					}
				}
			case strings.Contains(ct, "application/x-www-form-urlencoded"):
				vals, err := url.ParseQuery(string(trimmed))
				if err != nil {
					return nil, contract.ErrBadRequest("表单请求体格式不正确")
				}
				for k, list := range vals {
					if len(list) > 0 {
						params[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(list[0])
					}
				}
			default:
				// Plain text share copywriting or fallback form body
				if vals, err := url.ParseQuery(string(trimmed)); err == nil && (vals.Get("url") != "" || vals.Get("id") != "" || vals.Get("ids") != "" || vals.Get("share_id") != "") {
					for k, list := range vals {
						if len(list) > 0 {
							params[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(list[0])
						}
					}
				} else {
					rawTextBody = string(trimmed)
				}
			}
		}
	}

	rawInput := firstNonEmpty(params["url"], params["text"], rawTextBody)
	extractedURL := httpx.ExtractFirstURL(rawInput)

	id := firstNonEmpty(
		params["id"], params["ids"], params["share_id"], params["aweme_id"], params["item_id"], params["modal_id"],
		params["bvid"], params["aid"], params["sec_uid"], params["sec_user_id"],
		params["photoid"], params["photo_id"], params["note_id"], params["fid"], params["oid"],
		params["group_id"], params["cell_id"], params["pid"], params["published_item_id"],
	)
	quality := firstNonEmpty(params["quality"], params["level"], params["qn"])
	page := parsePositiveInt(firstNonEmpty(params["page"], params["p"]))
	count := parsePositiveInt(params["count"])

	if tokenSupp := firstNonEmpty(
		r.Header.Get("X-Tt-Token-Supplement"),
		r.Header.Get("X-Doubao-Token-Supplement"),
		params["token_supplement"],
		params["x-tt-token-supplement"],
	); tokenSupp != "" {
		params["token_supplement"] = tokenSupp
	}

	if rednoteCookie := firstNonEmpty(
		r.Header.Get("X-Rednote-Cookie"),
		params["rednote_cookie"],
		params["x-rednote-cookie"],
	); rednoteCookie != "" {
		params["rednote_cookie"] = rednoteCookie
	}
	delete(params, "x-rednote-cookie")

	cookie := strings.TrimSpace(r.Header.Get("X-Platform-Cookie"))
	if cookie == "" {
		cookie = strings.TrimSpace(r.Header.Get("X-Cookie"))
	}
	if cookie == "" {
		cookie = params["cookie"]
	}
	delete(params, "cookie")
	delete(params, "key")

	return &registry.ParseRequest{
		URL:     extractedURL,
		RawText: rawInput,
		Quality: quality,
		Page:    page,
		Count:   count,
		ID:      id,
		Cookie:  cookie,
		Mode:    params["mode"],
		Params:  params,
	}, nil
}

func decodeJSONParamValue(key string, rawVal json.RawMessage) string {
	trimmed := bytes.TrimSpace(rawVal)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if (key == "initial_state" || key == "comments_data") && (trimmed[0] == '{' || trimmed[0] == '[') {
		var compactBuf bytes.Buffer
		if err := json.Compact(&compactBuf, trimmed); err == nil {
			return compactBuf.String()
		}
		return string(trimmed)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return ""
	}
	return stringifyJSONScalar(val)
}

type batchParseRequest struct {
	URLs        []string
	Text        string
	URL         string
	ExtractOnly bool
	Quality     string
	Cookie      string
	Mode        string
	Params      map[string]string
}

type batchExtractItem struct {
	Index    int    `json:"index"`
	Raw      string `json:"raw"`
	URL      string `json:"url"`
	Platform string `json:"platform"`
	IsShort  bool   `json:"is_short"`
}

type batchParseItemResult struct {
	Index    int    `json:"index"`
	InputURL string `json:"input_url"`
	Platform string `json:"platform"`
	Code     int    `json:"code"`
	Msg      string `json:"msg"`
	Data     any    `json:"data"`
}

type batchTask struct {
	inputURL string
	parseURL string
	platform string
	valid    bool
	errMsg   string
}

func (s *Server) handleBatchParse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 POST 请求"))
		return
	}

	batchReq, err := s.decodeBatchRequest(r)
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}

	if batchReq.ExtractOnly {
		s.serveBatchExtractOnly(w, batchReq)
		return
	}

	var tasks []batchTask
	seenCanonical := make(map[string]struct{})
	anyUnsupportedHTTP := false

	for _, rawElem := range batchReq.URLs {
		elem := strings.TrimSpace(rawElem)
		if elem == "" {
			continue
		}
		if isSingleURLWithBackslash(elem) {
			tasks = append(tasks, batchTask{
				inputURL: elem,
				valid:    false,
				errMsg:   "不支持您输入的链接平台",
			})
			continue
		}
		segLinks, hasBadHTTP := s.extractOrderedSegmentLinks(elem)
		if len(segLinks) == 0 {
			errMsg := "请输入有效的链接"
			if hasBadHTTP || strings.Contains(elem, "://") {
				errMsg = "不支持您输入的链接平台"
			}
			badInput := elem
			if firstHTTP := httpx.ExtractFirstURL(elem); firstHTTP != "" {
				badInput = firstHTTP
			}
			tasks = append(tasks, batchTask{
				inputURL: badInput,
				valid:    false,
				errMsg:   errMsg,
			})
			continue
		}
		for _, link := range segLinks {
			if _, dup := seenCanonical[link.URL]; dup {
				continue
			}
			seenCanonical[link.URL] = struct{}{}
			tasks = append(tasks, batchTask{
				inputURL: link.Raw,
				parseURL: link.URL,
				platform: link.Platform,
				valid:    true,
			})
		}
	}

	for _, seg := range uniqueNonEmptySegments(batchReq.Text, batchReq.URL) {
		if isSingleURLWithBackslash(seg) {
			anyUnsupportedHTTP = true
			continue
		}
		segLinks, hasBadHTTP := s.extractOrderedSegmentLinks(seg)
		if hasBadHTTP || strings.Contains(seg, "://") {
			if len(segLinks) == 0 {
				anyUnsupportedHTTP = true
			}
		}
		for _, link := range segLinks {
			if _, dup := seenCanonical[link.URL]; dup {
				continue
			}
			seenCanonical[link.URL] = struct{}{}
			tasks = append(tasks, batchTask{
				inputURL: link.Raw,
				parseURL: link.URL,
				platform: link.Platform,
				valid:    true,
			})
		}
	}

	if len(tasks) == 0 {
		if anyUnsupportedHTTP {
			writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "不支持您输入的链接平台"))
			return
		}
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "未在输入中识别到受支持的平台链接"))
		return
	}

	if len(tasks) > maxBatchParseItems {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "单次批量解析最多支持 10 条链接"))
		return
	}

	results := make([]batchParseItemResult, len(tasks))
	sem := make(chan struct{}, batchParseConcurrency)
	var wg sync.WaitGroup

	for idx, task := range tasks {
		if !task.valid {
			results[idx] = batchParseItemResult{
				Index:    idx,
				InputURL: task.inputURL,
				Platform: "",
				Code:     contract.CodeBadRequest,
				Msg:      task.errMsg,
				Data:     []any{},
			}
			continue
		}

		wg.Add(1)
		go func(i int, t batchTask) {
			defer wg.Done()

			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-r.Context().Done():
				failResp := contract.FromError(r.Context().Err())
				results[i] = batchParseItemResult{
					Index:    i,
					InputURL: t.inputURL,
					Platform: t.platform,
					Code:     failResp.Code,
					Msg:      failResp.Msg,
					Data:     []any{},
				}
				return
			}

			itemParams := make(map[string]string, len(batchReq.Params)+1)
			for k, v := range batchReq.Params {
				itemParams[k] = v
			}

			itemReq := &registry.ParseRequest{
				URL:     t.parseURL,
				RawText: t.parseURL,
				Quality: batchReq.Quality,
				Cookie:  batchReq.Cookie,
				Mode:    batchReq.Mode,
				Params:  itemParams,
			}

			itemCtx, cancel := context.WithTimeout(r.Context(), s.effectiveParseTimeout(itemReq))
			defer cancel()

			parseRes, parseErr := s.reg.ParseAuto(itemCtx, itemReq)
			var resp contract.Response
			if parseErr != nil {
				resp = contract.FromError(parseErr)
			} else {
				resp = parseRes.ToResponse()
			}

			itemData := resp.Data
			if resp.Code != contract.CodeOK || itemData == nil {
				itemData = []any{}
			} else if md, ok := itemData.(*contract.MediaData); ok && md != nil {
				cp := *md
				cp.Normalize()
				itemData = &cp
			} else if mdVal, ok := itemData.(contract.MediaData); ok {
				mdVal.Normalize()
				itemData = mdVal
			}

			results[i] = batchParseItemResult{
				Index:    i,
				InputURL: t.inputURL,
				Platform: t.platform,
				Code:     resp.Code,
				Msg:      resp.Msg,
				Data:     itemData,
			}
		}(idx, task)
	}

	wg.Wait()

	succeeded := 0
	for _, item := range results {
		if item.Code == contract.CodeOK {
			succeeded++
		}
	}
	failed := len(results) - succeeded

	writeJSON(w, http.StatusOK, contract.OK(map[string]any{
		"total":     len(results),
		"succeeded": succeeded,
		"failed":    failed,
		"items":     results,
	}, "批量解析完成"))
}

func (s *Server) serveBatchExtractOnly(w http.ResponseWriter, batchReq *batchParseRequest) {
	var extracted []batchExtractItem
	seenCanonical := make(map[string]struct{})

	appendFromSegment := func(seg string) {
		if isSingleURLWithBackslash(seg) {
			return
		}
		segLinks, _ := s.extractOrderedSegmentLinks(seg)
		for _, link := range segLinks {
			if _, dup := seenCanonical[link.URL]; dup {
				continue
			}
			seenCanonical[link.URL] = struct{}{}
			extracted = append(extracted, batchExtractItem{
				Index:    len(extracted),
				Raw:      link.Raw,
				URL:      link.URL,
				Platform: link.Platform,
				IsShort:  link.IsShort,
			})
		}
	}

	for _, rawElem := range batchReq.URLs {
		if elem := strings.TrimSpace(rawElem); elem != "" {
			appendFromSegment(elem)
		}
	}
	for _, seg := range uniqueNonEmptySegments(batchReq.Text, batchReq.URL) {
		appendFromSegment(seg)
	}

	if len(extracted) == 0 {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "未在输入中识别到受支持的平台链接"))
		return
	}
	if len(extracted) > maxBatchExtractItems {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "单次批量提取最多支持 50 条链接"))
		return
	}

	writeJSON(w, http.StatusOK, contract.OK(map[string]any{
		"count": len(extracted),
		"items": extracted,
	}, "链接提取成功"))
}

func (s *Server) decodeBatchRequest(r *http.Request) (*batchParseRequest, error) {
	params := make(map[string]string)
	var urlList []string

	for k, vals := range r.URL.Query() {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "urls" || key == "urls[]" {
			for _, v := range vals {
				if sv := strings.TrimSpace(v); sv != "" {
					urlList = append(urlList, sv)
				}
			}
			continue
		}
		if len(vals) > 0 {
			params[key] = strings.TrimSpace(vals[0])
		}
	}

	var rawTextBody string
	if r.Body != nil {
		maxLimit := s.maxBodyBytes()
		body, err := httpx.ReadBodyLimit(r.Body, maxLimit)
		if err != nil {
			if errors.Is(err, httpx.ErrBodyTooLarge) {
				return nil, contract.ErrBadRequest(fmt.Sprintf("请求体超过大小限制（当前上限 %s，可通过环境变量 MAX_PARSE_BODY_BYTES 调整）", contract.FormatSize(maxLimit)))
			}
			return nil, contract.ErrBadRequest("请求体读取失败")
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 {
			ct := strings.ToLower(r.Header.Get("Content-Type"))
			switch {
			case strings.Contains(ct, "application/json") || (ct == "" && trimmed[0] == '{'):
				var rawMap map[string]json.RawMessage
				if err := json.Unmarshal(trimmed, &rawMap); err != nil {
					return nil, contract.ErrBadRequest("JSON 请求体格式不正确")
				}
				for k, rawVal := range rawMap {
					key := strings.ToLower(strings.TrimSpace(k))
					if key == "" {
						continue
					}
					if key == "urls" {
						tv := bytes.TrimSpace(rawVal)
						if len(tv) == 0 || bytes.Equal(tv, []byte("null")) {
							continue
						}
						var arr []string
						if err := json.Unmarshal(tv, &arr); err != nil {
							return nil, contract.ErrBadRequest("urls 字段必须为字符串数组")
						}
						urlList = append(urlList, arr...)
						continue
					}
					if val := decodeJSONParamValue(key, rawVal); val != "" {
						params[key] = val
					}
				}
			case strings.Contains(ct, "application/x-www-form-urlencoded"):
				vals, err := url.ParseQuery(string(trimmed))
				if err != nil {
					return nil, contract.ErrBadRequest("表单请求体格式不正确")
				}
				for k, list := range vals {
					key := strings.ToLower(strings.TrimSpace(k))
					if key == "urls" || key == "urls[]" {
						urlList = append(urlList, list...)
						continue
					}
					if len(list) > 0 {
						params[key] = strings.TrimSpace(list[0])
					}
				}
			default:
				if vals, err := url.ParseQuery(string(trimmed)); err == nil && (vals.Get("url") != "" || vals.Get("text") != "" || len(vals["urls"]) > 0 || len(vals["urls[]"]) > 0) {
					for k, list := range vals {
						key := strings.ToLower(strings.TrimSpace(k))
						if key == "urls" || key == "urls[]" {
							urlList = append(urlList, list...)
							continue
						}
						if len(list) > 0 {
							params[key] = strings.TrimSpace(list[0])
						}
					}
				} else {
					rawTextBody = string(trimmed)
				}
			}
		}
	}

	if tokenSupp := firstNonEmpty(
		r.Header.Get("X-Tt-Token-Supplement"),
		r.Header.Get("X-Doubao-Token-Supplement"),
		params["token_supplement"],
		params["x-tt-token-supplement"],
	); tokenSupp != "" {
		params["token_supplement"] = tokenSupp
	}

	if rednoteCookie := firstNonEmpty(
		r.Header.Get("X-Rednote-Cookie"),
		params["rednote_cookie"],
		params["x-rednote-cookie"],
	); rednoteCookie != "" {
		params["rednote_cookie"] = rednoteCookie
	}

	cookie := firstNonEmpty(
		r.Header.Get("X-Platform-Cookie"),
		r.Header.Get("X-Cookie"),
		params["cookie"],
	)
	extractOnly := parseBoolFlag(params["extract_only"])
	quality := firstNonEmpty(params["quality"], params["level"], params["qn"])
	mode := params["mode"]
	textVal := firstNonEmpty(params["text"], rawTextBody)
	urlVal := params["url"]

	// Clean control/meta keys before forwarding shared params to sub-requests
	forwarded := make(map[string]string)
	for _, allowedKey := range []string{
		"codec", "image_format", "include_comments", "comment_max_pages", "comment_all", "paginate_comments",
		"resolve_red_id", "probe_size", "rednote_cookie", "token_supplement", "level", "qn",
	} {
		if v := strings.TrimSpace(params[allowedKey]); v != "" {
			forwarded[allowedKey] = v
		}
	}

	return &batchParseRequest{
		URLs:        urlList,
		Text:        textVal,
		URL:         urlVal,
		ExtractOnly: extractOnly,
		Quality:     quality,
		Cookie:      cookie,
		Mode:        mode,
		Params:      forwarded,
	}, nil
}

type positionedParsedURL struct {
	pos    int
	seq    int
	parsed *shareurl.ParsedURL
}

func (s *Server) extractOrderedSegmentLinks(segment string) ([]*shareurl.ParsedURL, bool) {
	if strings.TrimSpace(segment) == "" {
		return nil, false
	}

	httpURLs := httpx.ExtractAllURLs(segment)
	bareURLs := shareurl.ExtractAllBareURLs(segment, "")

	var items []positionedParsedURL
	hasUnsupportedHTTP := false
	seq := 0

	cursor := 0
	for _, u := range httpURLs {
		pos := len(segment)
		if idx := strings.Index(segment[cursor:], u); idx >= 0 {
			pos = cursor + idx
			cursor = pos + len(u)
		} else if idx := strings.Index(segment, u); idx >= 0 {
			pos = idx
		}

		if parsed, err := shareurl.Parse(u); err == nil && parsed != nil {
			if _, registered := s.reg.Get(parsed.Platform); registered {
				cp := *parsed
				cp.Raw = u
				items = append(items, positionedParsedURL{pos: pos, seq: seq, parsed: &cp})
				seq++
				continue
			}
		}

		if p, _, ok := s.reg.Detect(u); ok && p != nil {
			items = append(items, positionedParsedURL{
				pos: pos,
				seq: seq,
				parsed: &shareurl.ParsedURL{
					Platform: p.Info().Name,
					Raw:      u,
					URL:      u,
					IsShort:  false,
				},
			})
			seq++
			continue
		}

		hasUnsupportedHTTP = true
	}

	bCursor := 0
	for _, b := range bareURLs {
		if b == nil {
			continue
		}
		if _, registered := s.reg.Get(b.Platform); !registered {
			continue
		}
		pos := len(segment)
		if idx := strings.Index(segment[bCursor:], b.Raw); idx >= 0 {
			pos = bCursor + idx
			bCursor = pos + len(b.Raw)
		} else if idx := strings.Index(segment, b.Raw); idx >= 0 {
			pos = idx
		}
		cp := *b
		items = append(items, positionedParsedURL{pos: pos, seq: seq, parsed: &cp})
		seq++
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].pos != items[j].pos {
			return items[i].pos < items[j].pos
		}
		return items[i].seq < items[j].seq
	})

	out := make([]*shareurl.ParsedURL, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, it := range items {
		if _, dup := seen[it.parsed.URL]; dup {
			continue
		}
		seen[it.parsed.URL] = struct{}{}
		out = append(out, it.parsed)
	}
	return out, hasUnsupportedHTTP
}

func uniqueNonEmptySegments(a, b string) []string {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	switch {
	case ta != "" && tb != "" && ta != tb:
		return []string{ta, tb}
	case ta != "":
		return []string{ta}
	case tb != "":
		return []string{tb}
	default:
		return nil
	}
}

func isSingleURLWithBackslash(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\r\n") || !strings.Contains(s, "\\") {
		return false
	}
	lower := strings.ToLower(s)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func parseBoolFlag(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

var knownOuterParamKeys = map[string]bool{
	"url": true, "text": true, "id": true, "ids": true, "aweme_id": true, "item_id": true,
	"bvid": true, "aid": true, "sec_uid": true, "quality": true, "level": true, "qn": true,
	"page": true, "p": true, "count": true, "cookie": true, "rednote_cookie": true, "x-rednote-cookie": true,
	"token_supplement": true, "x-tt-token-supplement": true, "initial_state": true, "comments_data": true,
	"codec": true, "image_format": true, "include_comments": true, "comment_max_pages": true,
	"comment_all": true, "paginate_comments": true, "resolve_red_id": true, "probe_size": true,
	"mode": true, "key": true,
}

func isAuthPath(p string) bool {
	cleaned := path.Clean(p)
	return cleaned == "/api/v1/auth" || strings.HasPrefix(cleaned, "/api/v1/auth/")
}

func isPublicOpenAPIPath(p string) bool {
	cleaned := path.Clean(p)
	return cleaned == "/openapi.yaml" || cleaned == "/api/v1/openapi.yaml"
}

func isPublicWebUIPath(p string) bool {
	cleaned := path.Clean(p)
	return cleaned == "/ui" || strings.HasPrefix(cleaned, "/ui/")
}

func findQueryParamBounds(rawQuery, key string) (keyStart, valStart int) {
	lower := strings.ToLower(rawQuery)
	needle := strings.ToLower(key) + "="
	offset := 0
	for offset <= len(lower) {
		idx := strings.Index(lower[offset:], needle)
		if idx < 0 {
			return -1, -1
		}
		abs := offset + idx
		if abs == 0 || lower[abs-1] == '&' {
			return abs, abs + len(needle)
		}
		offset = abs + 1
	}
	return -1, -1
}

func recoverUnencodedQueryURL(rawQuery string) string {
	recovered, _, _ := recoverUnencodedQueryURLWithOuter(rawQuery)
	return recovered
}

func recoverUnencodedQueryURLWithOuter(rawQuery string) (recovered, outerQuery string, ok bool) {
	keyStart, valStart := findQueryParamBounds(rawQuery, "url")
	if valStart < 0 {
		return "", "", false
	}
	tail := rawQuery[valStart:]

	// Truncate case-insensitively at the earliest known outer API parameter boundary (`&<knownKey>=`),
	// keeping truncation 100% synced with knownOuterParamKeys.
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
			if knownOuterParamKeys[key] {
				tail = tail[:ampIdx]
				break
			}
		}
		search = segStart
	}

	if !strings.Contains(tail, "&") {
		return "", "", false
	}
	// If the value is percent-encoded (`https%3A%2F%2F`), standard query parsing already isolated it accurately.
	lowerTail := strings.ToLower(tail)
	if !strings.Contains(lowerTail, "http://") && !strings.Contains(lowerTail, "https://") {
		return "", "", false
	}

	// Only recover if the unencoded `&` created unknown query keys belonging to the inner URL or share text.
	parsedVals, err := url.ParseQuery(rawQuery)
	if err == nil {
		hasUnknown := false
		for k := range parsedVals {
			if !knownOuterParamKeys[strings.ToLower(k)] {
				hasUnknown = true
				break
			}
		}
		if !hasUnknown {
			return "", "", false
		}
	}

	valEnd := valStart + len(tail)
	prefix := strings.TrimRight(rawQuery[:keyStart], "&")
	suffix := strings.TrimLeft(rawQuery[valEnd:], "&")
	switch {
	case prefix != "" && suffix != "":
		outerQuery = prefix + "&" + suffix
	case prefix != "":
		outerQuery = prefix
	default:
		outerQuery = suffix
	}

	recovered = strings.TrimSpace(unescapePercentOnly(tail))
	if recovered == "" {
		return "", "", false
	}
	return recovered, outerQuery, true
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

func stringifyJSONScalar(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(val)
	case json.Number:
		return val.String()
	case bool:
		if val {
			return "true"
		}
		return "false"
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	default:
		return ""
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func parsePositiveInt(s string) int {
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	raw, err := contract.Marshal(payload)
	if err != nil {
		_, _ = w.Write([]byte(`{"code":500,"msg":"响应序列化失败","data":[]}`))
		return
	}
	_, _ = w.Write(raw)
}
