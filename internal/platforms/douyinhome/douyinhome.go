// Package douyinhome implements the Douyin user homepage batch works parser.
package douyinhome

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/platforms/douyin"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	defaultPostEndpoint        = "https://www.douyin.com/aweme/v1/web/aweme/post/"
	defaultSelfProfileEndpoint = "https://www.douyin.com/aweme/v1/web/user/profile/self/?device_platform=webapp&aid=6383&channel=channel_pc_web"
	defaultDetailEndpoint      = "https://api.amemv.com/aweme/v1/aweme/detail/"
	defaultCount               = 18
	maxAllowedCount            = 100
	pageSizeLimit              = 18
	maxAllowedPages            = 10
	defaultPageDelay           = 150 * time.Millisecond
	homeBrowserTimeout         = 24 * time.Second
	playCountEnrichConcurrency = 6
	playCountEnrichTimeout     = 5 * time.Second
)

var (
	userPathPattern      = regexp.MustCompile(`/user/(self|[A-Za-z0-9_-]{6,256})(?:[/?#]|$)`)
	safeSecUIDRegex      = regexp.MustCompile(`^[A-Za-z0-9_-]{6,256}$`)
	douyinAccountIDRegex = regexp.MustCompile(`^[A-Za-z0-9_.-]{3,64}$`)
)

// BrowserEvalFunc executes an async JavaScript expression inside an authenticated same-origin Douyin page via headless CDP.
type BrowserEvalFunc func(ctx context.Context, targetURL string, cookieHeader string, cdpCookies []douyin.CDPCookie, asyncJSExpr string) (string, error)

// Options configures the Douyin homepage parser.
type Options struct {
	Client              *httpx.Client
	PostEndpoint        string
	SelfProfileEndpoint string
	DetailEndpoint      string
	EnrichPlayCount     *bool
	PageDelay           *time.Duration
	SessionStore        *douyin.SessionStore
	EnableBrowserAuth   bool
	BrowserBin          string
	BrowserProxy        string
	BrowserEval         BrowserEvalFunc
}

// Parser implements registry.Parser and registry.Matcher for Douyin user homepage batch parsing.
type Parser struct {
	client              *httpx.Client
	postEndpoint        string
	selfProfileEndpoint string
	detailEndpoint      string
	enrichPlayCount     bool
	pageDelay           time.Duration
	sessionStore        *douyin.SessionStore
	enableBrowserAuth   bool
	browserBin          string
	browserProxy        string
	browserEval         BrowserEvalFunc
}

// New constructs a DouyinHome Parser using client (or httpx.NewDefaultClient when nil).
func New(client *httpx.Client) *Parser {
	return NewWithOptions(Options{Client: client})
}

// NewWithOptions constructs a DouyinHome Parser with custom endpoint/delay/session/browser options.
func NewWithOptions(opts Options) *Parser {
	c := opts.Client
	if c == nil {
		c = httpx.NewDefaultClient()
	}
	ep := strings.TrimSpace(opts.PostEndpoint)
	if ep == "" {
		ep = defaultPostEndpoint
	}
	selfEP := strings.TrimSpace(opts.SelfProfileEndpoint)
	if selfEP == "" {
		selfEP = defaultSelfProfileEndpoint
	}
	detailEP := strings.TrimSpace(opts.DetailEndpoint)
	if detailEP == "" {
		detailEP = defaultDetailEndpoint
	}
	enrichPlay := true
	if opts.EnrichPlayCount != nil {
		enrichPlay = *opts.EnrichPlayCount
	}
	delay := defaultPageDelay
	if opts.PageDelay != nil {
		delay = *opts.PageDelay
	}
	return &Parser{
		client:              c,
		postEndpoint:        ep,
		selfProfileEndpoint: selfEP,
		detailEndpoint:      detailEP,
		enrichPlayCount:     enrichPlay,
		pageDelay:           delay,
		sessionStore:        opts.SessionStore,
		enableBrowserAuth:   opts.EnableBrowserAuth,
		browserBin:          strings.TrimSpace(opts.BrowserBin),
		browserProxy:        strings.TrimSpace(opts.BrowserProxy),
		browserEval:         opts.BrowserEval,
	}
}

// Info returns platform registration metadata for Douyin homepage batch parsing.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "douyinhome",
		Label:          "抖音主页",
		Domains:        []string{"douyin.com/user/", "iesdouyin.com/share/user/"},
		RequiresCookie: true,
		SupportedTypes: []string{
			"batch",
			contract.MediaTypeVideo,
			contract.MediaTypeImage,
			contract.MediaTypeLive,
		},
	}
}

// Match implements registry.Matcher so URLs pointing purely to a Douyin user profile
// (without single-work modal_id/aweme_id parameters) route to douyinhome before generic douyin.
func (p *Parser) Match(extractedURL string) bool {
	parsed, err := shareurl.ParseForPlatform(strings.TrimSpace(extractedURL), "douyinhome")
	if err != nil || parsed.IsShort || parsed.Parsed == nil {
		return false
	}
	u := parsed.Parsed
	q := u.Query()
	// If a single-work modal_id/aweme_id/vid is present on a profile URL, let single-work douyin handle it.
	if q.Get("modal_id") != "" || q.Get("aweme_id") != "" || q.Get("vid") != "" {
		return false
	}
	if userPathPattern.MatchString(u.Path) {
		return true
	}
	return safeSecUIDRegex.MatchString(strings.TrimSpace(q.Get("sec_uid"))) ||
		safeSecUIDRegex.MatchString(strings.TrimSpace(q.Get("sec_user_id")))
}

// Pagination holds batch cursor metadata returned alongside the parsed works list.
type Pagination struct {
	Total     int    `json:"total"`
	HasMore   bool   `json:"has_more"`
	MaxCursor int64  `json:"max_cursor"`
	SecUID    string `json:"sec_uid,omitempty"`
}

// Parse resolves a Douyin user homepage URL or sec_uid and fetches normalized 3.0 MediaData items.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请提供有效的抖音主页链接(url)或用户ID(id)")
	}

	if !shareurl.AllowsCredentials("douyinhome", p.postEndpoint) {
		return nil, contract.ErrUnauthorized("目标接口域名不允许发送抖音登录凭据")
	}

	cookie := p.resolveCookie(p.postEndpoint, req)
	if cookie == "" {
		return nil, contract.ErrUnauthorized("抖音主页解析需要登录 Cookie，请通过请求头/参数传入、配置 DOUYIN_COOKIE 环境变量或完成抖音 Web 扫码登录")
	}

	target, err := p.resolveHomeTarget(ctx, req)
	if err != nil {
		return nil, err
	}

	count := resolveCount(req)
	startCursor := resolveMaxCursor(req)

	var (
		items       []*contract.MediaData
		hasMore     bool
		nextCursor  int64
		resolvedSec string
	)
	if target.accountID != "" {
		maxPages := (count + pageSizeLimit - 1) / pageSizeLimit
		if maxPages > maxAllowedPages {
			maxPages = maxAllowedPages
		}
		if maxPages < 1 {
			maxPages = 1
		}
		items, hasMore, nextCursor, resolvedSec, err = p.fetchUserWorksViaCDP(ctx, "", target.accountID, req, count, startCursor, maxPages)
	} else {
		resolvedSec = target.secUID
		items, hasMore, nextCursor, err = p.fetchUserWorks(ctx, target.secUID, req, count, startCursor)
	}
	if err != nil {
		return nil, err
	}

	p.enrichVideoPlayCounts(ctx, items)

	res := registry.NewCustomResult(items, "解析成功")
	res.ExtraFields = map[string]any{
		"pagination": Pagination{
			Total:     len(items),
			HasMore:   hasMore,
			MaxCursor: nextCursor,
			SecUID:    resolvedSec,
		},
	}
	return res, nil
}

func (p *Parser) resolveCookie(apiURL string, req *registry.ParseRequest) string {
	if !shareurl.AllowsCredentials("douyinhome", apiURL) {
		return ""
	}
	var reqCookie string
	if req != nil {
		if c := strings.TrimSpace(req.Cookie); c != "" {
			reqCookie = c
		} else if c := strings.TrimSpace(req.Param("cookie", "")); c != "" {
			reqCookie = c
		}
	}
	if reqCookie != "" && containsHeaderControlChar(reqCookie) {
		return ""
	}
	envCookie := strings.TrimSpace(os.Getenv("DOUYIN_COOKIE"))
	if containsHeaderControlChar(envCookie) {
		envCookie = ""
	}
	resolved := douyin.ResolveDouyinCookieHeader(apiURL, reqCookie, p.sessionStore, envCookie)
	return sanitizeHeaderValue(strings.TrimSpace(resolved))
}

func containsHeaderControlChar(v string) bool {
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func sanitizeHeaderValue(v string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
}

func resolveCount(req *registry.ParseRequest) int {
	count := req.Count
	if count <= 0 {
		if raw := req.Param("count", ""); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil {
				count = parsed
			}
		}
	}
	if count <= 0 {
		count = defaultCount
	}
	if count > maxAllowedCount {
		count = maxAllowedCount
	}
	return count
}

func resolveMaxCursor(req *registry.ParseRequest) int64 {
	for _, key := range []string{"max_cursor", "cursor"} {
		if raw := req.Param(key, ""); raw != "" {
			if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 {
				return v
			}
		}
	}
	return 0
}

type resolvedHomeTarget struct {
	secUID    string
	accountID string
}

func isCanonicalBareSecUID(s string) bool {
	return strings.HasPrefix(s, "MS4wLjAB") && safeSecUIDRegex.MatchString(s)
}

func normalizeCandidateAccountID(raw string) (string, bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if trimmed == "" || !douyinAccountIDRegex.MatchString(trimmed) {
		return "", false
	}
	return trimmed, true
}

func (p *Parser) classifyBareIdentifier(ctx context.Context, candidate string, req *registry.ParseRequest) (resolvedHomeTarget, error) {
	if strings.EqualFold(candidate, "self") {
		sec, err := p.resolveSelfSecUID(ctx, req)
		if err != nil {
			return resolvedHomeTarget{}, err
		}
		return resolvedHomeTarget{secUID: sec}, nil
	}
	if isCanonicalBareSecUID(candidate) {
		return resolvedHomeTarget{secUID: candidate}, nil
	}
	if acct, ok := normalizeCandidateAccountID(candidate); ok {
		if !p.canUseBrowserEval() {
			return resolvedHomeTarget{}, contract.ErrBadRequest("通过抖音号查询主页需要启用本地无头浏览器同源签名（当前实例未启用），请粘贴抖音主页分享链接或 MS4wLjAB 开头的 sec_uid")
		}
		return resolvedHomeTarget{accountID: acct}, nil
	}
	return resolvedHomeTarget{}, contract.ErrBadRequest("用户标识格式不正确，请粘贴抖音主页分享链接/口令、抖音号或 MS4wLjAB 开头的 sec_uid")
}

func (p *Parser) resolveHomeTarget(ctx context.Context, req *registry.ParseRequest) (resolvedHomeTarget, error) {
	rawShareURL := extractHomeShareURL(req)

	// 1. Check explicit sec_uid / id parameters.
	for _, candidate := range []string{
		strings.TrimSpace(req.ID),
		req.Param("sec_uid", ""),
		req.Param("sec_user_id", ""),
		req.Param("id", ""),
	} {
		if candidate == "" {
			continue
		}
		if rawShareURL != "" {
			if _, err := shareurl.ParseForPlatform(rawShareURL, "douyinhome"); err != nil {
				return resolvedHomeTarget{}, contract.ErrBadRequest("不支持的抖音主页链接")
			}
		}
		return p.classifyBareIdentifier(ctx, candidate, req)
	}

	// 2. Check if URL or RawText is a bare sec_uid, `self`, or Douyin account ID (unique_id).
	for _, raw := range []string{strings.TrimSpace(req.URL), strings.TrimSpace(req.RawText)} {
		if raw == "" || strings.Contains(raw, "://") || strings.ContainsAny(raw, " \t\r\n/") {
			continue
		}
		if strings.EqualFold(raw, "self") || isCanonicalBareSecUID(raw) {
			return p.classifyBareIdentifier(ctx, raw, req)
		}
		if acct, ok := normalizeCandidateAccountID(raw); ok && !strings.Contains(acct, ".") {
			return p.classifyBareIdentifier(ctx, raw, req)
		}
	}

	// 3. Validate domain and expand registered short links via shareurl.Resolve (zero network calls for non-short URLs).
	shareURL := rawShareURL
	if shareURL == "" {
		return resolvedHomeTarget{}, contract.ErrBadRequest("请提供有效的抖音主页分享链接/口令、抖音号或 sec_uid")
	}

	hasSecUID := func(u *url.URL) bool {
		if u == nil {
			return false
		}
		return ExtractSecUIDFromURL(u.String()) != ""
	}

	res, err := shareurl.Resolve(ctx, p.client, shareURL, "douyinhome", shareurl.ResolveOptions{
		UserAgent: httpx.DesktopUA,
		MaxHops:   4,
		StopWhen:  hasSecUID,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return resolvedHomeTarget{}, contract.WrapError(contract.CodeGatewayTimeout, "抖音主页短链解析超时", err)
		}
		if isBadShareURLError(err) {
			return resolvedHomeTarget{}, contract.ErrBadRequest("不支持的抖音主页链接")
		}
		return resolvedHomeTarget{}, contract.WrapError(contract.CodeInternalError, "抖音主页短链解析失败", err)
	}

	if uid := ExtractSecUIDFromURL(res.FinalURL); uid != "" {
		if strings.EqualFold(uid, "self") {
			sec, selfErr := p.resolveSelfSecUID(ctx, req)
			if selfErr != nil {
				return resolvedHomeTarget{}, selfErr
			}
			return resolvedHomeTarget{secUID: sec}, nil
		}
		return resolvedHomeTarget{secUID: uid}, nil
	}
	return resolvedHomeTarget{}, contract.ErrBadRequest("无法从链接中提取有效的用户 sec_uid")
}

func (p *Parser) resolveSelfSecUID(ctx context.Context, req *registry.ParseRequest) (string, error) {
	if !shareurl.AllowsCredentials("douyinhome", p.selfProfileEndpoint) {
		return "", contract.ErrUnauthorized("目标接口域名不允许发送抖音登录凭据")
	}
	cookie := p.resolveCookie(p.selfProfileEndpoint, req)
	if cookie == "" {
		return "", contract.ErrUnauthorized("查询当前登录账号主页需要有效抖音登录态")
	}
	hdrs := map[string]string{
		"Accept":     "application/json, text/plain, */*",
		"Cookie":     cookie,
		"Referer":    "https://www.douyin.com/",
		"User-Agent": httpx.DesktopUA,
	}
	body, status, _, err := p.client.GetBytes(ctx, p.selfProfileEndpoint, hdrs, 1<<20)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", contract.WrapError(contract.CodeGatewayTimeout, "获取当前登录账号信息超时", err)
		}
		return "", contract.WrapError(contract.CodeInternalError, "获取当前登录账号信息失败", err)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return "", contract.ErrUnauthorized("抖音登录态已失效，请重新扫码登录或更新 Cookie")
	}
	if status != http.StatusOK || len(bytes.TrimSpace(body)) == 0 {
		return "", contract.ErrUnauthorized("无法获取当前登录账号信息，请检查抖音登录会话")
	}
	data, err := decodeJSONMap(body)
	if err != nil {
		return "", contract.WrapError(contract.CodeInternalError, "解析当前登录账号信息失败", err)
	}
	if sc, ok := asInt64(data["status_code"]); ok && sc != 0 {
		return "", contract.ErrUnauthorized("抖音登录态未就绪或已过期，请重新扫码登录")
	}
	userMap, _ := data["user"].(map[string]any)
	secUID := strings.TrimSpace(asString(userMap["sec_uid"]))
	if secUID == "" || !safeSecUIDRegex.MatchString(secUID) {
		return "", contract.ErrUnauthorized("当前抖音会话未返回有效用户 sec_uid，请重新扫码登录")
	}
	return secUID, nil
}

func extractHomeShareURL(req *registry.ParseRequest) string {
	if req == nil {
		return ""
	}
	raw := strings.TrimSpace(req.URL)
	if raw != "" {
		lower := strings.ToLower(raw)
		if (strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")) && !strings.ContainsAny(raw, " \t\r\n") {
			return strings.Trim(raw, "'\"，。；,.;")
		}
		if extracted, ok := httpx.ExtractURL(raw); ok {
			return strings.Trim(strings.TrimSpace(extracted), "'\"，。；,.;")
		}
		if strings.Contains(raw, "://") {
			return raw
		}
	}
	return strings.Trim(strings.TrimSpace(httpx.ExtractFirstURL(req.RawText)), "'\"，。；,.;")
}

func isBadShareURLError(err error) bool {
	return errors.Is(err, shareurl.ErrInvalidURL) ||
		errors.Is(err, shareurl.ErrUnsupportedHost) ||
		errors.Is(err, shareurl.ErrPlatformMismatch) ||
		errors.Is(err, shareurl.ErrInvalidShortPath) ||
		errors.Is(err, shareurl.ErrRedirectLoop) ||
		errors.Is(err, shareurl.ErrTooManyHops) ||
		errors.Is(err, shareurl.ErrMultipleLocations) ||
		errors.Is(err, shareurl.ErrNotRedirect)
}

// ExtractSecUIDFromURL extracts a user sec_uid from `/user/{sec_uid}` paths or `sec_uid`/`sec_user_id` query parameters.
func ExtractSecUIDFromURL(rawURL string) string {
	parsed, err := shareurl.ParseForPlatform(strings.TrimSpace(rawURL), "douyinhome")
	if err != nil || parsed.Parsed == nil {
		return ""
	}
	u := parsed.Parsed
	if m := userPathPattern.FindStringSubmatch(u.Path); len(m) == 2 && (strings.EqualFold(m[1], "self") || safeSecUIDRegex.MatchString(m[1])) {
		return m[1]
	}
	q := u.Query()
	for _, key := range []string{"sec_uid", "sec_user_id"} {
		if val := strings.TrimSpace(q.Get(key)); safeSecUIDRegex.MatchString(val) {
			return val
		}
	}
	return ""
}

func (p *Parser) fetchUserWorks(ctx context.Context, secUID string, req *registry.ParseRequest, targetCount int, startCursor int64) ([]*contract.MediaData, bool, int64, error) {
	headers := map[string]string{
		"Accept":             "application/json, text/plain, */*",
		"Accept-Language":    "zh-CN,zh;q=0.9,en;q=0.8",
		"Cache-Control":      "no-cache",
		"Pragma":             "no-cache",
		"Referer":            "https://www.douyin.com/user/" + secUID,
		"Sec-Ch-Ua":          `"Not_A Brand";v="8", "Chromium";v="124", "Google Chrome";v="124"`,
		"Sec-Ch-Ua-Mobile":   "?0",
		"Sec-Ch-Ua-Platform": `"Windows"`,
		"Sec-Fetch-Dest":     "empty",
		"Sec-Fetch-Mode":     "cors",
		"Sec-Fetch-Site":     "same-origin",
		"User-Agent":         httpx.DesktopUA,
	}

	var allRawItems []map[string]any
	maxCursor := startCursor
	hasMore := true

	maxPages := (targetCount + pageSizeLimit - 1) / pageSizeLimit
	if maxPages > maxAllowedPages {
		maxPages = maxAllowedPages
	}
	if maxPages < 1 {
		maxPages = 1
	}

	webID := generateWebID()

	for page := 0; hasMore && len(allRawItems) < targetCount && page < maxPages; page++ {
		if page > 0 && p.pageDelay > 0 {
			select {
			case <-ctx.Done():
				if len(allRawItems) > 0 {
					break
				}
				return nil, false, maxCursor, contract.WrapError(contract.CodeGatewayTimeout, "主页解析请求超时", ctx.Err())
			case <-time.After(p.pageDelay):
			}
		}

		pageCount := targetCount - len(allRawItems)
		if pageCount > pageSizeLimit {
			pageCount = pageSizeLimit
		}
		apiURL := p.buildPostAPIURL(secUID, maxCursor, pageCount, webID)
		cookie := p.resolveCookie(apiURL, req)
		if cookie == "" {
			if len(allRawItems) == 0 {
				return nil, false, maxCursor, contract.ErrUnauthorized("目标接口域名不允许发送抖音登录凭据或缺少有效 Cookie")
			}
			break
		}
		headers["Cookie"] = cookie

		body, status, _, err := p.client.GetBytes(ctx, apiURL, headers, 8<<20)
		if err != nil {
			if len(allRawItems) > 0 {
				break
			}
			if ctx.Err() == context.DeadlineExceeded {
				return nil, false, maxCursor, contract.WrapError(contract.CodeGatewayTimeout, "主页接口请求超时", err)
			}
			return nil, false, maxCursor, contract.WrapError(contract.CodeInternalError, "主页接口请求失败", err)
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			if len(allRawItems) == 0 {
				if status == http.StatusForbidden && p.canUseBrowserEval() {
					items, hm, cur, _, cdpErr := p.fetchUserWorksViaCDP(ctx, secUID, "", req, targetCount, startCursor, maxPages)
					return items, hm, cur, cdpErr
				}
				if status == http.StatusForbidden && strings.Contains(string(body), "ArgusSecurityPlugin") {
					return nil, false, maxCursor, contract.ErrInternal("抖音主页接口需要浏览器同源签名（ArgusSecurityPlugin 拦截），请确认服务端本机已安装 Chrome / Edge / Chromium")
				}
				return nil, false, maxCursor, contract.ErrUnauthorized("抖音 Cookie 已失效或受风控拦截，请更新 Cookie")
			}
			break
		}
		if status == http.StatusTooManyRequests {
			if len(allRawItems) == 0 {
				return nil, false, maxCursor, contract.ErrTooManyRequests("请求过于频繁，请稍后重试")
			}
			break
		}
		if status != http.StatusOK {
			if len(allRawItems) == 0 {
				return nil, false, maxCursor, contract.ErrInternal(fmt.Sprintf("主页接口 HTTP %d", status))
			}
			break
		}

		if len(bytes.TrimSpace(body)) == 0 {
			if len(allRawItems) == 0 {
				if p.canUseBrowserEval() {
					items, hm, cur, _, cdpErr := p.fetchUserWorksViaCDP(ctx, secUID, "", req, targetCount, startCursor, maxPages)
					return items, hm, cur, cdpErr
				}
				return nil, false, maxCursor, contract.ErrUnauthorized("主页接口返回空响应，可能是 Cookie 无效或触发风控校验")
			}
			break
		}

		data, err := decodeJSONMap(body)
		if err != nil {
			if len(allRawItems) == 0 {
				return nil, false, maxCursor, contract.WrapError(contract.CodeInternalError, "主页接口数据解析失败", err)
			}
			break
		}

		if sc, ok := asInt64(data["status_code"]); ok && sc != 0 {
			if len(allRawItems) == 0 {
				statusMsg := strings.TrimSpace(asString(data["status_msg"]))
				if sc == 8 || strings.Contains(statusMsg, "登录") {
					return nil, false, maxCursor, contract.ErrUnauthorized("抖音登录态无效: " + firstNonEmpty(statusMsg, fmt.Sprintf("status_code=%d", sc)))
				}
				return nil, false, maxCursor, contract.ErrInternal("主页 API 错误: " + firstNonEmpty(statusMsg, fmt.Sprintf("status_code=%d", sc)))
			}
			break
		}

		rawList, hasList := data["aweme_list"]
		if !hasList || rawList == nil {
			if len(allRawItems) == 0 {
				return nil, false, maxCursor, contract.ErrNotFound("未找到该用户的主页作品列表")
			}
			hasMore = false
			break
		}
		awemeSlice, ok := rawList.([]any)
		if !ok {
			if len(allRawItems) == 0 {
				return nil, false, maxCursor, contract.ErrInternal("主页作品列表格式异常")
			}
			break
		}

		for _, item := range awemeSlice {
			if m, ok := item.(map[string]any); ok && len(m) > 0 {
				allRawItems = append(allRawItems, m)
			}
		}

		hmVal, _ := asInt64(data["has_more"])
		hmBool, _ := data["has_more"].(bool)
		hasMore = (hmVal == 1 || hmBool) && len(awemeSlice) > 0

		if nextCur, ok := asInt64(data["max_cursor"]); ok && nextCur > 0 {
			maxCursor = nextCur
		} else if hasMore {
			hasMore = false
		}
	}

	if len(allRawItems) > targetCount {
		allRawItems = allRawItems[:targetCount]
	}

	parsed := make([]*contract.MediaData, 0, len(allRawItems))
	for idx, aweme := range allRawItems {
		parsed = append(parsed, formatHomeAwemeItem(ctx, aweme, idx))
	}

	return parsed, hasMore, maxCursor, nil
}

func (p *Parser) canUseBrowserEval() bool {
	if p == nil {
		return false
	}
	return p.browserEval != nil || p.enableBrowserAuth || p.browserBin != ""
}

func (p *Parser) hasExplicitRequestCookie(req *registry.ParseRequest) bool {
	if req == nil {
		return false
	}
	return strings.TrimSpace(req.Cookie) != "" || strings.TrimSpace(req.Param("cookie", "")) != ""
}

func (p *Parser) fetchUserWorksViaCDP(
	ctx context.Context,
	secUID string,
	accountID string,
	req *registry.ParseRequest,
	targetCount int,
	startCursor int64,
	maxPages int,
) ([]*contract.MediaData, bool, int64, string, error) {
	anchorSecUID := secUID
	if anchorSecUID == "" {
		// Use the authenticated user's own `/user/<sec_uid>` page as a fast-loading same-origin bdms anchor
		// (avoids homepage video-stream load delays when searching by Douyin account ID).
		if selfSec, err := p.resolveSelfSecUID(ctx, req); err == nil && selfSec != "" {
			anchorSecUID = selfSec
		}
	}

	targetPageURL := "https://www.douyin.com/about"
	if anchorSecUID != "" {
		targetPageURL = "https://www.douyin.com/user/" + url.PathEscape(anchorSecUID)
	}
	if !shareurl.AllowsCredentials("douyinhome", targetPageURL) {
		return nil, false, startCursor, secUID, contract.ErrUnauthorized("目标接口域名不允许发送抖音登录凭据")
	}

	cookieHeader := p.resolveCookie(targetPageURL, req)
	if cookieHeader == "" {
		return nil, false, startCursor, secUID, contract.ErrUnauthorized("目标接口域名不允许发送抖音登录凭据或缺少有效 Cookie")
	}

	var cdpCookies []douyin.CDPCookie
	if !p.hasExplicitRequestCookie(req) && p.sessionStore != nil {
		cdpCookies = p.sessionStore.CDPCookiesForURL(targetPageURL)
	}

	evalTimeout := homeBrowserTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < evalTimeout {
			evalTimeout = rem
		}
	}
	evalCtx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()

	softDeadlineMS := int64((evalTimeout - 2500*time.Millisecond) / time.Millisecond)
	if softDeadlineMS < 3500 {
		softDeadlineMS = 3500
	}

	jsExpr := buildDouyinHomeFetchJS(secUID, accountID, startCursor, targetCount, maxPages, softDeadlineMS)

	evalFn := p.browserEval
	if evalFn == nil {
		evalFn = func(c context.Context, targetURL, cookieHdr string, cookies []douyin.CDPCookie, expr string) (string, error) {
			return douyin.EvalInDouyinPage(c, douyin.CDPEvalConfig{
				BrowserBin:   p.browserBin,
				BrowserProxy: p.browserProxy,
				TargetURL:    targetURL,
				CookieHeader: cookieHdr,
				Cookies:      cookies,
				EvalJS:       expr,
			})
		}
	}

	rawOut, err := evalFn(evalCtx, targetPageURL, cookieHeader, cdpCookies, jsExpr)
	if err != nil {
		if errors.Is(err, douyin.ErrCaptchaRequired) {
			return nil, false, startCursor, secUID, contract.WrapError(contract.CodeTooManyRequests, "触发抖音安全验证拦截，请稍后重试", err)
		}
		if errors.Is(err, douyin.ErrBrowserNotFound) {
			return nil, false, startCursor, secUID, contract.WrapError(contract.CodeInternalError, "服务端未找到可用 Chrome / Edge / Chromium 浏览器，无法完成抖音主页同源签名请求", err)
		}
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
			return nil, false, startCursor, secUID, contract.WrapError(contract.CodeGatewayTimeout, "抖音主页浏览器签名拉取超时，请稍后重试", err)
		}
		var appErr *contract.AppError
		if errors.As(err, &appErr) && appErr != nil {
			return nil, false, startCursor, secUID, appErr
		}
		return nil, false, startCursor, secUID, contract.WrapError(contract.CodeInternalError, "抖音主页同源请求执行失败", err)
	}

	trimmed := strings.TrimSpace(rawOut)
	if trimmed == "" {
		return nil, false, startCursor, secUID, contract.ErrUnauthorized("主页接口返回空响应，可能是 Cookie 无效或触发风控校验")
	}

	payload, decErr := decodeJSONMap([]byte(trimmed))
	if decErr != nil {
		return nil, false, startCursor, secUID, contract.WrapError(contract.CodeInternalError, "主页浏览器返回数据解析失败", decErr)
	}

	resolvedSecUID := strings.TrimSpace(asString(payload["resolved_sec_uid"]))
	if resolvedSecUID == "" {
		resolvedSecUID = secUID
	}

	if notFound, _ := payload["user_not_found"].(bool); notFound {
		return nil, false, startCursor, resolvedSecUID, contract.ErrNotFound(fmt.Sprintf("未找到抖音号为 %q 的用户，请核对抖音号是否准确或改用主页分享链接", accountID))
	}

	var allRawItems []map[string]any
	if rawList, ok := payload["aweme_list"].([]any); ok {
		for _, item := range rawList {
			if m, isMap := item.(map[string]any); isMap && len(m) > 0 {
				allRawItems = append(allRawItems, m)
			}
		}
	}

	if len(allRawItems) == 0 {
		if rb, _ := payload["risk_blocked"].(bool); rb {
			return nil, false, startCursor, resolvedSecUID, contract.ErrTooManyRequests("触发抖音风控或安全验证拦截，请稍后重试")
		}
		if sc, ok := asInt64(payload["status_code"]); ok && sc != 0 {
			statusMsg := strings.TrimSpace(asString(payload["status_msg"]))
			if sc == 8 || strings.Contains(statusMsg, "登录") {
				return nil, false, startCursor, resolvedSecUID, contract.ErrUnauthorized("抖音登录态无效: " + firstNonEmpty(statusMsg, fmt.Sprintf("status_code=%d", sc)))
			}
			return nil, false, startCursor, resolvedSecUID, contract.ErrInternal("主页 API 错误: " + firstNonEmpty(statusMsg, fmt.Sprintf("status_code=%d", sc)))
		}
		if httpSt, ok := asInt64(payload["http_status"]); ok && (httpSt == 401 || httpSt == 403) {
			return nil, false, startCursor, resolvedSecUID, contract.ErrUnauthorized("抖音登录态已失效或无权访问该主页，请重新扫码登录")
		}
		if hasListKey := payload["has_aweme_list"] == true; hasListKey {
			return []*contract.MediaData{}, false, startCursor, resolvedSecUID, nil
		}
		return nil, false, startCursor, resolvedSecUID, contract.ErrNotFound("未找到该用户的主页作品列表")
	}

	if len(allRawItems) > targetCount {
		allRawItems = allRawItems[:targetCount]
	}

	hmBool, _ := payload["has_more"].(bool)
	hmInt, _ := asInt64(payload["has_more"])
	hasMore := hmBool || hmInt == 1
	nextCursor := startCursor
	if cur, ok := asInt64(payload["max_cursor"]); ok && cur > 0 {
		nextCursor = cur
	} else if hasMore {
		hasMore = false
	}

	parsed := make([]*contract.MediaData, 0, len(allRawItems))
	for idx, aweme := range allRawItems {
		parsed = append(parsed, formatHomeAwemeItem(ctx, aweme, idx))
	}
	return parsed, hasMore, nextCursor, resolvedSecUID, nil
}

func buildDouyinHomeFetchJS(secUID string, accountID string, startCursor int64, targetCount int, maxPages int, softDeadlineMS int64) string {
	secUIDJSON, _ := json.Marshal(secUID)
	accountIDJSON, _ := json.Marshal(accountID)
	return fmt.Sprintf(`(async () => {
	let secUid = %s;
	const accountId = %s;
	let cursor = %d;
	const targetCount = %d;
	const maxPages = %d;
	const pageSizeLimit = %d;
	const deadlineAt = Date.now() + %d;
	const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

	const isCaptchaVisible = () => {
		if (typeof document === 'undefined' || !document.querySelectorAll) return false;
		const nodes = document.querySelectorAll('.captcha_verify_container, #captcha_container');
		for (const el of nodes) {
			if (!el || el.id === 'nocaptcha-container') continue;
			if ((el.offsetWidth || 0) > 10 && (el.offsetHeight || 0) > 10) return true;
		}
		return false;
	};

	const items = [];
	let hasMore = true;
	let riskBlocked = false;
	let userNotFound = false;
	let lastHttpStatus = 0;
	let lastStatusCode = 0;
	let lastStatusMsg = '';
	let hasAwemeList = false;

	// Step 1: When queried by Douyin account ID (unique_id / short_id), resolve exact matching sec_uid first.
	if (!secUid && accountId) {
		if (isCaptchaVisible()) {
			return JSON.stringify({ risk_blocked: true, aweme_list: [] });
		}
		const remSearch = deadlineAt - Date.now();
		const sCtrl = new AbortController();
		const sTimer = setTimeout(() => sCtrl.abort(), Math.min(8000, Math.max(1500, remSearch)));
		try {
			const sUrl = '/aweme/v1/web/discover/search/?device_platform=webapp&aid=6383&channel=channel_pc_web'
				+ '&search_channel=aweme_user_web&keyword=' + encodeURIComponent(accountId)
				+ '&search_source=normal_search&query_correct_type=1&is_filter_search=0&offset=0&count=10'
				+ '&need_filter_settings=1&list_type=single';
			const sResp = await window.fetch(sUrl, {
				method: 'GET',
				credentials: 'include',
				signal: sCtrl.signal,
				headers: { 'Accept': 'application/json, text/plain, */*' }
			});
			lastHttpStatus = sResp ? sResp.status : 0;
			if (sResp && sResp.headers && typeof sResp.headers.get === 'function') {
				const vHdr = sResp.headers.get('bdturing-verify') || sResp.headers.get('x-vc-bdturing-parameters') || '';
				if (String(vHdr).trim() !== '') {
					return JSON.stringify({ risk_blocked: true, http_status: lastHttpStatus, aweme_list: [] });
				}
			}
			if (!sResp || sResp.status !== 200) {
				return JSON.stringify({
					http_status: lastHttpStatus,
					risk_blocked: Boolean(sResp && sResp.status === 429),
					aweme_list: []
				});
			}
			const sText = await sResp.text();
			const sData = JSON.parse(String(sText || '{}'));
			if (typeof sData.status_code === 'number' && sData.status_code !== 0) {
				return JSON.stringify({
					http_status: 200,
					status_code: sData.status_code,
					status_msg: String(sData.status_msg || ''),
					aweme_list: []
				});
			}
			if (sData.search_nil_info && String(sData.search_nil_info.search_nil_type || '').toLowerCase().includes('verify')) {
				return JSON.stringify({ risk_blocked: true, http_status: 200, aweme_list: [] });
			}
			const targetLower = String(accountId).trim().toLowerCase();
			const userList = Array.isArray(sData.user_list) ? sData.user_list : [];
			for (const entry of userList) {
				const info = (entry && entry.user_info) || {};
				const uniq = String(info.unique_id || '').trim().toLowerCase();
				if (uniq && uniq === targetLower && info.sec_uid) {
					secUid = String(info.sec_uid).trim();
					break;
				}
			}
			if (!secUid) {
				for (const entry of userList) {
					const info = (entry && entry.user_info) || {};
					const uniq = String(info.unique_id || '').trim();
					const shortId = String(info.short_id || '').trim().toLowerCase();
					if (!uniq && shortId && shortId === targetLower && info.sec_uid) {
						secUid = String(info.sec_uid).trim();
						break;
					}
				}
			}
			if (!secUid) {
				userNotFound = true;
				return JSON.stringify({ user_not_found: true, http_status: 200, aweme_list: [] });
			}
		} catch (_) {
			return JSON.stringify({ http_status: lastHttpStatus, aweme_list: [] });
		} finally {
			clearTimeout(sTimer);
		}
	}

	for (let page = 0; secUid && hasMore && items.length < targetCount && page < maxPages; page++) {
		if (isCaptchaVisible()) {
			riskBlocked = true;
			break;
		}
		const rem = deadlineAt - Date.now();
		if (rem <= 500) break;
		if (page > 0) await sleep(120);

		const count = Math.min(pageSizeLimit, targetCount - items.length);
		const url = '/aweme/v1/web/aweme/post/?device_platform=webapp&aid=6383&channel=channel_pc_web'
			+ '&sec_user_id=' + encodeURIComponent(secUid)
			+ '&max_cursor=' + encodeURIComponent(String(cursor))
			+ '&count=' + encodeURIComponent(String(count))
			+ '&publish_video_strategy_type=2&pc_client_type=1&version_code=170400&version_name=17.4.0'
			+ '&cookie_enabled=true&platform=PC';

		const ctrl = new AbortController();
		const timer = setTimeout(() => ctrl.abort(), Math.min(8000, Math.max(1000, rem)));
		let text = '';
		try {
			const resp = await window.fetch(url, {
				method: 'GET',
				credentials: 'include',
				signal: ctrl.signal,
				headers: { 'Accept': 'application/json, text/plain, */*' }
			});
			lastHttpStatus = resp ? resp.status : 0;
			if (resp && resp.headers && typeof resp.headers.get === 'function') {
				const verifyHdr = resp.headers.get('bdturing-verify') || resp.headers.get('x-vc-bdturing-parameters') || '';
				if (String(verifyHdr).trim() !== '') {
					riskBlocked = true;
					break;
				}
			}
			if (!resp || resp.status !== 200) {
				if (resp && resp.status === 429) riskBlocked = true;
				break;
			}
			text = await resp.text();
		} catch (_) {
			break;
		} finally {
			clearTimeout(timer);
		}

		const trimmed = String(text || '').trim();
		if (!trimmed) break;
		let data = null;
		try { data = JSON.parse(trimmed); } catch (_) { break; }
		if (!data || typeof data !== 'object') break;

		if (typeof data.status_code === 'number' && data.status_code !== 0) {
			lastStatusCode = data.status_code;
			lastStatusMsg = String(data.status_msg || '');
			break;
		}

		if (Array.isArray(data.aweme_list)) {
			hasAwemeList = true;
			for (const aw of data.aweme_list) {
				if (aw && typeof aw === 'object') items.push(aw);
			}
			const hm = data.has_more === 1 || data.has_more === true;
			hasMore = hm && data.aweme_list.length > 0;
			if (typeof data.max_cursor === 'number' && data.max_cursor > 0) {
				cursor = data.max_cursor;
			} else if (typeof data.max_cursor === 'string' && Number(data.max_cursor) > 0) {
				cursor = Number(data.max_cursor);
			} else if (hasMore) {
				hasMore = false;
			}
		} else {
			hasMore = false;
			break;
		}
	}

	return JSON.stringify({
		resolved_sec_uid: secUid,
		user_not_found: userNotFound,
		http_status: lastHttpStatus,
		status_code: lastStatusCode,
		status_msg: lastStatusMsg,
		has_more: hasMore,
		max_cursor: cursor,
		risk_blocked: riskBlocked,
		has_aweme_list: hasAwemeList,
		aweme_list: items
	});
})()`, secUIDJSON, accountIDJSON, startCursor, targetCount, maxPages, pageSizeLimit, softDeadlineMS)
}

func formatHomeAwemeItem(ctx context.Context, aweme map[string]any, idx int) *contract.MediaData {
	// Format into a full 3.0 MediaData object without triggering N+1 remote 302/HEAD probes per item.
	media := douyin.FormatAwemeDetailWithResolver(ctx, aweme, "", "", nil)

	awemeID := asString(aweme["aweme_id"])
	media.Extra["index"] = idx + 1
	if awemeID != "" {
		media.Extra["aweme_id"] = awemeID
		media.Extra["share_url"] = "https://www.douyin.com/video/" + awemeID
	}
	if authorMap, ok := aweme["author"].(map[string]any); ok {
		if sec := asString(authorMap["sec_uid"]); sec != "" {
			media.Extra["author_sec_uid"] = sec
		}
	}
	if textExtra, ok := aweme["text_extra"].([]any); ok && len(textExtra) > 0 {
		var hashtags []string
		for _, rawTag := range textExtra {
			if tagMap, ok := rawTag.(map[string]any); ok {
				if name := strings.TrimSpace(asString(tagMap["hashtag_name"])); name != "" {
					hashtags = append(hashtags, name)
				}
			}
		}
		if len(hashtags) > 0 {
			media.Extra["hashtags"] = hashtags
		}
	}
	media.Normalize()
	return media
}

// enrichVideoPlayCounts resolves real play_count values for homepage video works whose PC Web
// `aid=6383` feed response omitted or masked play_count as 0, using cookie-free `aid=392139` detail queries.
func (p *Parser) enrichVideoPlayCounts(ctx context.Context, items []*contract.MediaData) {
	if p == nil || len(items) == 0 {
		return
	}

	type targetItem struct {
		media   *contract.MediaData
		awemeID string
	}
	var targets []targetItem

	for _, item := range items {
		if item == nil {
			continue
		}
		stats, _ := item.Extra["statistics"].(*contract.Statistics)

		// Image galleries and Live Photos are filtered by aid=392139 and always carry masked 0 in aid=6383;
		// clear masked zero play_count without wasting outbound requests.
		if item.Type != contract.MediaTypeVideo {
			if stats != nil && stats.PlayCount != nil && *stats.PlayCount == 0 {
				stats.PlayCount = nil
			}
			continue
		}

		if stats != nil && stats.PlayCount != nil && *stats.PlayCount > 0 {
			continue
		}
		awemeID := strings.TrimSpace(asString(item.Extra["aweme_id"]))
		if awemeID != "" {
			targets = append(targets, targetItem{media: item, awemeID: awemeID})
		}
	}

	if len(targets) == 0 || !p.enrichPlayCount || p.detailEndpoint == "" || p.client == nil {
		for _, t := range targets {
			if stats, _ := t.media.Extra["statistics"].(*contract.Statistics); stats != nil && stats.PlayCount != nil && *stats.PlayCount == 0 {
				stats.PlayCount = nil
			}
		}
		return
	}

	budget := playCountEnrichTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl) - 500*time.Millisecond; rem > 0 && rem < budget {
			budget = rem
		}
	}
	if budget < 500*time.Millisecond {
		return
	}
	enrichCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	sem := make(chan struct{}, playCountEnrichConcurrency)
	var wg sync.WaitGroup
	for _, tgt := range targets {
		tgt := tgt
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-enrichCtx.Done():
				return
			}

			playCount, ok := p.fetchSingleVideoPlayCount(enrichCtx, tgt.awemeID)
			stats, _ := tgt.media.Extra["statistics"].(*contract.Statistics)
			if ok && playCount > 0 {
				if stats == nil {
					stats = &contract.Statistics{}
					if tgt.media.Extra == nil {
						tgt.media.Extra = map[string]any{}
					}
					tgt.media.Extra["statistics"] = stats
				}
				stats.PlayCount = contract.Int64(playCount)
			} else if stats != nil && stats.PlayCount != nil && *stats.PlayCount == 0 {
				stats.PlayCount = nil
			}
		}()
	}
	wg.Wait()
}

func (p *Parser) fetchSingleVideoPlayCount(ctx context.Context, awemeID string) (int64, bool) {
	params := url.Values{}
	params.Set("aweme_id", awemeID)
	params.Set("aid", "392139")
	params.Set("device_platform", "web")
	params.Set("version_code", "190500")
	params.Set("version_name", "19.5.0")

	sep := "?"
	if strings.Contains(p.detailEndpoint, "?") {
		sep = "&"
	}
	endpoint := p.detailEndpoint + sep + params.Encode()

	// Strictly cookie-free request: never transmit Douyin Web session cookies to api.amemv.com.
	body, status, _, err := p.client.GetBytes(ctx, endpoint, map[string]string{
		"User-Agent": douyin.DetailMobileUA,
		"Accept":     "application/json, text/plain, */*",
	}, 4<<20)
	if err != nil || status < 200 || status >= 300 || len(bytes.TrimSpace(body)) == 0 {
		return 0, false
	}

	root, err := decodeJSONMap(body)
	if err != nil {
		return 0, false
	}
	if sc, ok := asInt64(root["status_code"]); !ok || sc != 0 {
		return 0, false
	}
	detail, _ := root["aweme_detail"].(map[string]any)
	if len(detail) == 0 {
		return 0, false
	}
	statsMap, _ := detail["statistics"].(map[string]any)
	if len(statsMap) == 0 {
		return 0, false
	}
	if v, ok := asInt64(statsMap["play_count"]); ok && v > 0 {
		return v, true
	}
	return 0, false
}

func (p *Parser) buildPostAPIURL(secUID string, maxCursor int64, count int, webID string) string {
	params := url.Values{}
	params.Set("device_platform", "webapp")
	params.Set("aid", "6383")
	params.Set("channel", "channel_pc_web")
	params.Set("sec_user_id", secUID)
	params.Set("max_cursor", strconv.FormatInt(maxCursor, 10))
	params.Set("count", strconv.Itoa(count))
	params.Set("publish_video_strategy_type", "2")
	params.Set("pc_client_type", "1")
	params.Set("version_code", "170400")
	params.Set("version_name", "17.4.0")
	params.Set("cookie_enabled", "true")
	params.Set("screen_width", "1920")
	params.Set("screen_height", "1080")
	params.Set("browser_language", "zh-CN")
	params.Set("browser_platform", "Win32")
	params.Set("browser_name", "Chrome")
	params.Set("browser_version", "124.0.0.0")
	params.Set("browser_online", "true")
	params.Set("engine_name", "Blink")
	params.Set("engine_version", "124.0.0.0")
	params.Set("os_name", "Windows")
	params.Set("os_version", "10")
	params.Set("cpu_core_num", "16")
	params.Set("device_memory", "8")
	params.Set("platform", "PC")
	params.Set("downlink", "10")
	params.Set("effective_type", "4g")
	params.Set("round_trip_time", "50")
	params.Set("webid", webID)

	sep := "?"
	if strings.Contains(p.postEndpoint, "?") {
		sep = "&"
	}
	return p.postEndpoint + sep + params.Encode()
}

func generateWebID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "verify_0123456789abcdef"
	}
	return "verify_" + hex.EncodeToString(b[:])
}

func decodeJSONMap(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

func asString(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case json.Number:
		return val.String()
	case float64:
		return strconv.FormatInt(int64(val), 10)
	case int64:
		return strconv.FormatInt(val, 10)
	case int:
		return strconv.Itoa(val)
	default:
		return fmt.Sprint(val)
	}
}

func asInt64(v any) (int64, bool) {
	switch val := v.(type) {
	case json.Number:
		if i, err := val.Int64(); err == nil {
			return i, true
		}
		if f, err := val.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(val), true
	case int64:
		return val, true
	case int:
		return int64(val), true
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64); err == nil {
			return i, true
		}
	}
	return 0, false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
