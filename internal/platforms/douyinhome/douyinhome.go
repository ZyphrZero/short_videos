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
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/platforms/douyin"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	defaultPostEndpoint = "https://www.douyin.com/aweme/v1/web/aweme/post/"
	defaultCount        = 18
	maxAllowedCount     = 100
	pageSizeLimit       = 18
	maxAllowedPages     = 10
	defaultPageDelay    = 150 * time.Millisecond
)

var (
	userPathPattern = regexp.MustCompile(`/user/([A-Za-z0-9_-]{6,256})`)
	safeSecUIDRegex = regexp.MustCompile(`^[A-Za-z0-9_-]{6,256}$`)
)

// Options configures the Douyin homepage parser.
type Options struct {
	Client       *httpx.Client
	PostEndpoint string
	PageDelay    *time.Duration
	SessionStore *douyin.SessionStore
}

// Parser implements registry.Parser and registry.Matcher for Douyin user homepage batch parsing.
type Parser struct {
	client       *httpx.Client
	postEndpoint string
	pageDelay    time.Duration
	sessionStore *douyin.SessionStore
}

// New constructs a DouyinHome Parser using client (or httpx.NewDefaultClient when nil).
func New(client *httpx.Client) *Parser {
	return NewWithOptions(Options{Client: client})
}

// NewWithOptions constructs a DouyinHome Parser with custom endpoint/delay/session options.
func NewWithOptions(opts Options) *Parser {
	c := opts.Client
	if c == nil {
		c = httpx.NewDefaultClient()
	}
	ep := strings.TrimSpace(opts.PostEndpoint)
	if ep == "" {
		ep = defaultPostEndpoint
	}
	delay := defaultPageDelay
	if opts.PageDelay != nil {
		delay = *opts.PageDelay
	}
	return &Parser{
		client:       c,
		postEndpoint: ep,
		pageDelay:    delay,
		sessionStore: opts.SessionStore,
	}
}

// Info returns platform registration metadata for Douyin homepage batch parsing.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "douyinhome",
		Label:          "抖音主页",
		Domains:        []string{"douyin.com/user/", "iesdouyin.com/share/user/"},
		LegacyPaths:    []string{"/api/douyin-home/home.php"},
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

	secUID, err := p.resolveSecUID(ctx, req)
	if err != nil {
		return nil, err
	}

	count := resolveCount(req)
	startCursor := resolveMaxCursor(req)

	items, hasMore, nextCursor, err := p.fetchUserWorks(ctx, secUID, req, count, startCursor)
	if err != nil {
		return nil, err
	}

	res := registry.NewCustomResult(items, "解析成功")
	res.ExtraFields = map[string]any{
		"pagination": Pagination{
			Total:     len(items),
			HasMore:   hasMore,
			MaxCursor: nextCursor,
			SecUID:    secUID,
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

func (p *Parser) resolveSecUID(ctx context.Context, req *registry.ParseRequest) (string, error) {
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
				return "", contract.ErrBadRequest("不支持的抖音主页链接")
			}
		}
		if safeSecUIDRegex.MatchString(candidate) {
			return candidate, nil
		}
		return "", contract.ErrBadRequest("用户 sec_uid 格式不正确")
	}

	// 2. Check if URL or RawText is a bare sec_uid (e.g. MS4wLjABAAAA...).
	for _, raw := range []string{strings.TrimSpace(req.URL), strings.TrimSpace(req.RawText)} {
		if raw != "" && !strings.Contains(raw, "://") && !strings.ContainsAny(raw, " \t\r\n/") && safeSecUIDRegex.MatchString(raw) {
			return raw, nil
		}
	}

	// 3. Validate domain and expand registered short links via shareurl.Resolve (zero network calls for non-short URLs).
	shareURL := rawShareURL
	if shareURL == "" {
		return "", contract.ErrBadRequest("请提供有效的链接(url)或ID(id)")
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
			return "", contract.WrapError(contract.CodeGatewayTimeout, "抖音主页短链解析超时", err)
		}
		if isBadShareURLError(err) {
			return "", contract.ErrBadRequest("不支持的抖音主页链接")
		}
		return "", contract.WrapError(contract.CodeInternalError, "抖音主页短链解析失败", err)
	}

	if uid := ExtractSecUIDFromURL(res.FinalURL); uid != "" {
		return uid, nil
	}
	return "", contract.ErrBadRequest("无法从链接中提取有效的用户 sec_uid")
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
	if m := userPathPattern.FindStringSubmatch(u.Path); len(m) == 2 && safeSecUIDRegex.MatchString(m[1]) {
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
