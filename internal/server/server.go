package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/proxy"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/ssrf"
)

const maxParseBodyBytes int64 = 64 * 1024

// LegacyRoute maps a legacy PHP/Python endpoint path to a registered canonical platform name and optional sub-mode.
type LegacyRoute struct {
	Path     string
	Platform string
	Mode     string
}

// DefaultLegacyRoutes lists all legacy single-platform endpoints from the original PHP/Python repository.
var DefaultLegacyRoutes = []LegacyRoute{
	{Path: "/api/douyin/douyin.php", Platform: "douyin"},
	{Path: "/api/douyin-home/home.php", Platform: "douyinhome"},
	{Path: "/api/kuaishou/ksjx.php", Platform: "kuaishou"},
	{Path: "/api/xiaohongshu/xhsjx.php", Platform: "xiaohongshu"},
	{Path: "/api/bilibili/bilibili.php", Platform: "bilibili"},
	{Path: "/api/bilibili/index.php", Platform: "bilibili"},
	{Path: "/api/weibo.php", Platform: "weibo"},
	{Path: "/api/weibo_v.php", Platform: "weibo"},
	{Path: "/api/toutiao.php", Platform: "toutiao"},
	{Path: "/api/ppxia.php", Platform: "pipixia"},
	{Path: "/api/pipigx.php", Platform: "pipigx"},
	{Path: "/api/zuiyou.php", Platform: "zuiyou"},
	{Path: "/api/doubao/api.php", Platform: "doubao"},
	{Path: "/api/doubao/video/api.php", Platform: "doubao", Mode: "video"},
	{Path: "/api/doubao/duihua/duihua.php", Platform: "doubao", Mode: "duihua"},
	{Path: "/api/jimengai/index.php", Platform: "jimeng"},
	{Path: "/api/wyy.py", Platform: "netease"},
	{Path: "/api/wyy", Platform: "netease"},
	{Path: "/api/Song_V1", Platform: "netease"},
	{Path: "/Song_V1", Platform: "netease"},
}

// Dependencies bundles components injected into Server.
type Dependencies struct {
	Config       Config
	Registry     *registry.Registry
	ProxyHandler *proxy.Handler
	Logger       *slog.Logger
}

// Server wraps the HTTP mux and middleware chain.
type Server struct {
	cfg     Config
	reg     *registry.Registry
	proxy   *proxy.Handler
	logger  *slog.Logger
	limiter *RateLimiter
	handler http.Handler
}

// New constructs an HTTP Server mounting both modern `/api/v1/*` routes and 100% compatible legacy aliases.
func New(deps Dependencies) (*Server, error) {
	cfg := deps.Config
	if cfg.ParseTimeout <= 0 {
		cfg.ParseTimeout = 25 * time.Second
	}
	if cfg.ProxyTimeout <= 0 {
		cfg.ProxyTimeout = 300 * time.Second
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

	s := &Server{
		cfg:     cfg,
		reg:     reg,
		proxy:   proxyHandler,
		logger:  logger,
		limiter: NewRateLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst),
	}
	s.handler = s.withMiddlewares(s.buildMux())
	return s, nil
}

// Handler returns the root http.Handler with all middlewares applied.
func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) buildMux() *http.ServeMux {
	mux := http.NewServeMux()

	// Health check & platform discovery
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/api/v1/platforms", s.handlePlatforms)

	// Modern REST parsing endpoints
	mux.HandleFunc("/api/v1/parse", s.handleAutoParse)
	mux.HandleFunc("/api/v1/parse/{platform}", s.handlePlatformParse)

	// Modern & legacy streaming anti-hotlink proxy endpoints
	mux.Handle("/api/v1/proxy", s.proxy)
	mux.Handle("/api/svproxyurl.php", s.proxy)
	mux.Handle("/proxy", s.proxy)

	// Legacy aggregate auto-dispatch endpoint
	mux.HandleFunc("/api/sv.php", s.handleAutoParse)

	// All legacy single-platform PHP/Python routes
	for _, lr := range DefaultLegacyRoutes {
		route := lr
		mux.HandleFunc(route.Path, func(w http.ResponseWriter, r *http.Request) {
			s.servePlatform(w, r, route.Platform, route.Mode)
		})
	}

	// Default catch-all returning 3.0-formatted 404 JSON instead of plain text
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			writeJSON(w, http.StatusOK, contract.OK(map[string]any{
				"service":   "short_videos",
				"version":   "3.0-go",
				"endpoints": []string{"/api/v1/parse", "/api/v1/parse/{platform}", "/api/v1/proxy", "/api/v1/platforms", "/healthz"},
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

func (s *Server) handleAutoParse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 POST 请求"))
		return
	}
	parseReq, err := decodeParseRequest(r)
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.ParseTimeout)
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
	s.servePlatform(w, r, platform, "")
}

func (s *Server) servePlatform(w http.ResponseWriter, r *http.Request, platform, defaultMode string) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 POST 请求"))
		return
	}
	parseReq, err := decodeParseRequest(r)
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	if parseReq.Mode == "" && defaultMode != "" {
		parseReq.Mode = defaultMode
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.ParseTimeout)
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

		// 2. Universal CORS headers & OPTIONS -> 204 No Content preflight
		rec.Header().Set("Access-Control-Allow-Origin", "*")
		rec.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, OPTIONS")
		rec.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key, X-Platform-Cookie, X-Tt-Token-Supplement, Range, If-Range")
		if r.Method == http.MethodOptions {
			rec.WriteHeader(http.StatusNoContent)
			return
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

		// 4. Optional X-API-Key authentication (constant-time comparison)
		if s.cfg.APIKey != "" && !verifyAPIKey(r, s.cfg.APIKey) {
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
	params := make(map[string]string)

	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			params[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(vals[0])
		}
	}

	// Preserve unencoded `&` inside GET `?url=https://...` while stopping before known outer API params.
	if rawQ := r.URL.RawQuery; rawQ != "" && strings.Contains(rawQ, "url=") && strings.Contains(rawQ, "&") {
		if unencoded := recoverUnencodedQueryURL(rawQ); unencoded != "" {
			if cur := params["url"]; cur != "" && len(unencoded) > len(cur) {
				params["url"] = unencoded
			}
		}
	}

	var rawTextBody string
	if r.Method == http.MethodPost && r.Body != nil {
		body, err := httpx.ReadBodyLimit(r.Body, maxParseBodyBytes)
		if err != nil {
			return nil, contract.ErrBadRequest("请求体过大或读取失败")
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 {
			ct := strings.ToLower(r.Header.Get("Content-Type"))
			switch {
			case strings.Contains(ct, "application/json") || (ct == "" && trimmed[0] == '{'):
				dec := json.NewDecoder(bytes.NewReader(trimmed))
				dec.UseNumber()
				var m map[string]any
				if err := dec.Decode(&m); err != nil {
					return nil, contract.ErrBadRequest("JSON 请求体格式不正确")
				}
				for k, v := range m {
					key := strings.ToLower(strings.TrimSpace(k))
					if s := stringifyJSONScalar(v); s != "" {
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

var knownOuterParamKeys = map[string]bool{
	"url": true, "text": true, "id": true, "ids": true, "share_id": true, "aweme_id": true, "item_id": true,
	"bvid": true, "aid": true, "sec_uid": true, "quality": true, "level": true, "qn": true,
	"page": true, "p": true, "count": true, "cookie": true, "token_supplement": true, "x-tt-token-supplement": true,
	"mode": true, "type": true, "key": true,
}

func recoverUnencodedQueryURL(rawQuery string) string {
	idx := strings.Index(rawQuery, "url=")
	if idx < 0 {
		return ""
	}
	tail := rawQuery[idx+4:]
	// If the value is percent-encoded (`https%3A%2F%2F`), standard query parsing already isolated it accurately.
	lowerTail := strings.ToLower(tail)
	if !strings.HasPrefix(lowerTail, "http://") && !strings.HasPrefix(lowerTail, "https://") {
		return ""
	}

	// Only recover if the unencoded `&` created unknown query keys belonging to the inner URL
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
			return ""
		}
	}

	for _, marker := range []string{"&key=", "&quality=", "&level=", "&qn=", "&page=", "&count=", "&cookie=", "&mode="} {
		if mIdx := strings.Index(tail, marker); mIdx >= 0 {
			tail = tail[:mIdx]
		}
	}
	if unescaped, err := url.QueryUnescape(tail); err == nil {
		return strings.TrimSpace(unescaped)
	}
	return strings.TrimSpace(tail)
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
