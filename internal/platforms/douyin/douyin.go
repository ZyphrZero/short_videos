// Package douyin implements the cookie-free Douyin video, image gallery, and Live Photo parser.
package douyin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	defaultDetailEndpoint       = "https://api.amemv.com/aweme/v1/aweme/detail/"
	defaultBackupDetailEndpoint = "https://aweme.snssdk.com/aweme/v1/aweme/detail/"
	defaultOriginalPlayEndpoint = "https://aweme.snssdk.com/aweme/v1/play/"
	defaultSharePageEndpoint    = "https://www.iesdouyin.com/share/video/"

	// DetailMobileUA is the Android Chrome User-Agent paired with api.amemv.com cookie-free detail API.
	DetailMobileUA = "Mozilla/5.0 (Linux; Android 13; 2210132C Build/TKQ1.220829.002) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/123.0.0.0 Mobile Safari/537.36"

	vidResolveConcurrency = 8
	vidResolveMaxCount    = 30
	probeSizeTimeout      = 5 * time.Second
)

var (
	awemeIDPattern          = regexp.MustCompile(`^[1-9][0-9]{14,21}$`)
	pathWorkIDPattern       = regexp.MustCompile(`/(?:video|note|slides)/([1-9][0-9]{14,21})`)
	renderDataPattern       = regexp.MustCompile(`<script[^>]*id=["']RENDER_DATA["'][^>]*>([\s\S]*?)</script>`)
	resolutionDigitsPattern = regexp.MustCompile(`\d{3,4}`)
	routerDataMarker        = "window._ROUTER_DATA"
)

// Options configures endpoints, concurrency, optional Web QR login, local session persistence,
// and headless browser comment enrichment for the Douyin parser.
type Options struct {
	Client               *httpx.Client
	DetailEndpoint       string
	BackupDetailEndpoint string
	OriginalPlayEndpoint string
	SharePageEndpoint    string
	SkipSizeProbe        bool
	EnableBrowserAuth    bool
	SessionDir           string
	BrowserBin           string
	BrowserProxy         string // "" / "direct" (default: --no-proxy-server), "system", or explicit proxy URL
	BrowserLauncher      browserLauncherFunc
}

// Parser implements registry.Parser, io.Closer, and server.QRAuthProvider for Douyin single-work parsing
// (video, image, live), optional Web QR login, and comment + comment-image / comment-Live-Photo enrichment.
type Parser struct {
	client               *httpx.Client
	detailEndpoint       string
	backupDetailEndpoint string
	originalPlayEndpoint string
	sharePageEndpoint    string
	skipSizeProbe        bool
	enableBrowserAuth    bool
	browserBin           string
	browserProxy         string
	browserLauncher      browserLauncherFunc
	sessionStore         *SessionStore
	qrAuth               *qrAuthCoordinator
}

// New constructs a Douyin Parser using the provided httpx.Client (or httpx.NewDefaultClient when nil).
func New(client *httpx.Client) *Parser {
	return NewWithOptions(Options{Client: client})
}

// NewWithOptions constructs a Douyin Parser with custom endpoints/options (useful for testing and server wiring).
func NewWithOptions(opts Options) *Parser {
	c := opts.Client
	if c == nil {
		c = httpx.NewDefaultClient()
	}
	detailEP := strings.TrimSpace(opts.DetailEndpoint)
	if detailEP == "" {
		detailEP = defaultDetailEndpoint
	}
	backupDetailEP := strings.TrimSpace(opts.BackupDetailEndpoint)
	if backupDetailEP == "" && strings.TrimSpace(opts.DetailEndpoint) == "" {
		backupDetailEP = defaultBackupDetailEndpoint
	}
	origEP := strings.TrimSpace(opts.OriginalPlayEndpoint)
	if origEP == "" {
		origEP = defaultOriginalPlayEndpoint
	}
	shareEP := strings.TrimSpace(opts.SharePageEndpoint)
	if shareEP == "" {
		shareEP = defaultSharePageEndpoint
	}

	var sessionStore *SessionStore
	if opts.EnableBrowserAuth || strings.TrimSpace(opts.SessionDir) != "" {
		sessionStore = newSessionStore(opts.SessionDir)
	}
	var qrAuth *qrAuthCoordinator
	if opts.EnableBrowserAuth {
		qrAuth = newQRAuthCoordinatorWithLauncher(sessionStore, opts.BrowserBin, opts.BrowserProxy, opts.BrowserLauncher)
	}

	return &Parser{
		client:               c,
		detailEndpoint:       detailEP,
		backupDetailEndpoint: backupDetailEP,
		originalPlayEndpoint: origEP,
		sharePageEndpoint:    shareEP,
		skipSizeProbe:        opts.SkipSizeProbe,
		enableBrowserAuth:    opts.EnableBrowserAuth,
		browserBin:           strings.TrimSpace(opts.BrowserBin),
		browserProxy:         strings.TrimSpace(opts.BrowserProxy),
		browserLauncher:      opts.BrowserLauncher,
		sessionStore:         sessionStore,
		qrAuth:               qrAuth,
	}
}

// Close releases any active QR-login headless browser subprocesses.
func (p *Parser) Close() error {
	if p != nil && p.qrAuth != nil {
		return p.qrAuth.Close()
	}
	return nil
}

// SessionStore exposes the shared Douyin Web SessionStore (nil when browser auth / session dir are not enabled)
// so sibling parsers such as douyinhome can reuse QR-authenticated sessions.
func (p *Parser) SessionStore() *SessionStore {
	if p == nil {
		return nil
	}
	return p.sessionStore
}

// CreateAuthQRCode starts a Douyin Web QR-code login session via local headless Chrome/Edge CDP.
func (p *Parser) CreateAuthQRCode(ctx context.Context, site string) (any, error) {
	if p == nil || !p.enableBrowserAuth || p.qrAuth == nil {
		return nil, contract.ErrInternal("当前实例未启用抖音扫码登录能力")
	}
	res, err := p.qrAuth.CreateQRCode(ctx, site)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// GetAuthQRCodeStatus polls the active Douyin QR-code login session and persists credentials upon confirmation.
func (p *Parser) GetAuthQRCodeStatus(ctx context.Context, sessionID string) (any, error) {
	if p == nil || !p.enableBrowserAuth || p.qrAuth == nil {
		return nil, contract.ErrInternal("当前实例未启用抖音扫码登录能力")
	}
	res, err := p.qrAuth.GetQRCodeStatus(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// GetAuthQRCodeImage returns raw quiet-zone padded PNG bytes for an active Douyin QR-code login session.
func (p *Parser) GetAuthQRCodeImage(sessionID string) ([]byte, error) {
	if p == nil || !p.enableBrowserAuth || p.qrAuth == nil {
		return nil, contract.ErrInternal("当前实例未启用抖音扫码登录能力")
	}
	return p.qrAuth.GetQRCodeImage(sessionID)
}

// GetAuthSession returns non-sensitive metadata for the current authenticated Douyin Web session.
func (p *Parser) GetAuthSession() any {
	if p == nil || p.sessionStore == nil {
		bin := ""
		if p != nil {
			bin = p.browserBin
		}
		_, binErr := findBrowserBinary(bin)
		return AuthSessionInfo{
			Scopes:           []string{},
			CookieNames:      []string{},
			BrowserAvailable: binErr == nil,
		}
	}
	return p.sessionStore.Info(p.browserBin)
}

// LogoutAuthSession clears active QR browser flows, in-memory Web credentials, and persisted disk session files.
func (p *Parser) LogoutAuthSession() error {
	if p == nil {
		return nil
	}
	if p.qrAuth != nil {
		return p.qrAuth.Logout()
	}
	if p.sessionStore != nil {
		return p.sessionStore.Clear()
	}
	return nil
}

func (p *Parser) resolveCookieForURL(targetURL string, req *registry.ParseRequest) string {
	var reqCookie string
	if req != nil {
		reqCookie = req.Cookie
	}
	var store *SessionStore
	if p != nil {
		store = p.sessionStore
	}
	return ResolveDouyinCookieHeader(targetURL, reqCookie, store, os.Getenv("DOUYIN_COOKIE"))
}

func (p *Parser) buildCommentBrowserEval(cdpCookies []CDPCookie) CommentBrowserEvalFunc {
	if p == nil {
		return nil
	}
	if !p.enableBrowserAuth && p.browserLauncher == nil && strings.TrimSpace(p.browserBin) == "" {
		return nil
	}
	return func(evalCtx context.Context, targetURL, cookieHeader, asyncJSExpr string) (string, error) {
		return EvalInDouyinPage(evalCtx, CDPEvalConfig{
			BrowserBin:   p.browserBin,
			BrowserProxy: p.browserProxy,
			TargetURL:    targetURL,
			CookieHeader: cookieHeader,
			Cookies:      cdpCookies,
			EvalJS:       asyncJSExpr,
			Launcher:     p.browserLauncher,
		})
	}
}

// Info returns platform registration metadata for Douyin.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "douyin",
		Label:          "抖音",
		Domains:        shareurl.PlatformHosts("douyin"),
		RequiresCookie: false,
		SupportedTypes: []string{
			contract.MediaTypeVideo,
			contract.MediaTypeImage,
			contract.MediaTypeLive,
		},
	}
}

// Parse resolves a Douyin share text, short link, web URL, or aweme_id into a 3.0 MediaData result.
// Default single-work parsing remains 100% cookie-free and browser-free; optional comment & comment-media
// extraction activates only when `include_comments` is truthy or `comments_data` is supplied.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请输入抖音链接")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	awemeID, err := p.resolveAwemeID(ctx, req)
	if err != nil {
		return nil, err
	}

	rawCommentsData := strings.TrimSpace(req.Param("comments_data", ""))
	if rawCommentsData != "" {
		cleaned := strings.TrimSpace(strings.TrimPrefix(rawCommentsData, "\ufeff"))
		if !json.Valid([]byte(cleaned)) {
			return nil, contract.ErrBadRequest("comments_data 格式不正确，请输入有效的评论 JSON 数据")
		}
	}

	detail, err := p.fetchDetailWithFallback(ctx, awemeID)
	if err != nil {
		return nil, err
	}

	media := p.formatMediaData(ctx, detail, awemeID, req.Quality)
	if !isValidMedia(media) {
		return nil, contract.ErrNotFound("解析失败，未找到有效内容")
	}

	var cookieHeader string
	var cdpCookies []CDPCookie
	var browserEval CommentBrowserEvalFunc
	if rawCommentsData == "" && cmtParseBoolFlag(req.Param("include_comments", "")) {
		commentTargetURL := douyinCommentPageURL(awemeID, media)
		cookieHeader = p.resolveCookieForURL(commentTargetURL, req)
		if shareurl.AllowsCredentials("douyin", commentTargetURL) &&
			parseDouyinSafeCookies(req.Cookie).format() == "" &&
			p.sessionStore != nil {
			cdpCookies = p.sessionStore.CDPCookiesForURL(commentTargetURL)
		}
		browserEval = p.buildCommentBrowserEval(cdpCookies)
	}

	if err := enrichDouyinComments(ctx, CommentEnrichInput{
		Client:       p.client,
		Params:       req.Params,
		AwemeID:      awemeID,
		Detail:       detail,
		Media:        media,
		CookieHeader: cookieHeader,
		BrowserEval:  browserEval,
		IsBrowserNotFound: func(err error) bool {
			return errors.Is(err, ErrBrowserNotFound)
		},
	}); err != nil {
		return nil, err
	}

	media.Normalize()
	return registry.NewMediaResult(media), nil
}

func isValidMedia(media *contract.MediaData) bool {
	if media == nil {
		return false
	}
	switch media.Type {
	case contract.MediaTypeVideo:
		return strings.TrimSpace(media.URL) != ""
	case contract.MediaTypeImage, contract.MediaTypeLive:
		return len(media.Images) > 0
	default:
		return false
	}
}

func (p *Parser) resolveAwemeID(ctx context.Context, req *registry.ParseRequest) (string, error) {
	// Extract any URL input first so invalid domains cannot bypass validation when explicit params are also sent.
	rawInputURL := extractDouyinShareURL(req)

	// 1. Explicit ID parameters take precedence when no conflicting invalid URL is present.
	for _, candidate := range []string{
		strings.TrimSpace(req.ID),
		req.Param("aweme_id", ""),
		req.Param("item_id", ""),
		req.Param("modal_id", ""),
	} {
		if candidate == "" {
			continue
		}
		if rawInputURL != "" {
			if _, err := shareurl.ParseForPlatform(rawInputURL, "douyin"); err != nil {
				return "", contract.ErrBadRequest("该链接不是有效的抖音作品链接")
			}
		}
		if awemeIDPattern.MatchString(candidate) {
			return candidate, nil
		}
		return "", contract.ErrBadRequest("作品 ID 格式不正确，请输入有效的抖音作品 aweme_id")
	}

	// 2. Check if URL or RawText is a bare numeric aweme_id.
	for _, raw := range []string{strings.TrimSpace(req.URL), strings.TrimSpace(req.RawText)} {
		if raw != "" && awemeIDPattern.MatchString(raw) {
			return raw, nil
		}
	}

	// 3. Validate domain and expand registered short links via shareurl.Resolve (zero network calls for non-short URLs).
	shareURL := rawInputURL
	if shareURL == "" {
		return "", contract.ErrBadRequest("未在文本中识别到有效链接")
	}

	hasAwemeID := func(u *url.URL) bool {
		if u == nil {
			return false
		}
		if strings.EqualFold(u.Hostname(), "v.douyin.com") {
			return false
		}
		raw := u.String()
		if isCollectionOnlyURL(raw) {
			return true
		}
		return awemeIDPattern.MatchString(ExtractAwemeIDFromURL(raw))
	}

	res, err := shareurl.Resolve(ctx, p.client, shareURL, "douyin", shareurl.ResolveOptions{
		UserAgent:      httpx.DesktopUA,
		Accept:         "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8",
		AcceptLanguage: "zh-CN,zh;q=0.9",
		MaxHops:        4,
		StopWhen:       hasAwemeID,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", contract.WrapError(contract.CodeGatewayTimeout, "抖音短链解析超时", err)
		}
		if isBadShareURLError(err) {
			return "", contract.ErrBadRequest("该链接不是有效的抖音作品链接")
		}
		return "", contract.WrapError(contract.CodeInternalError, "抖音短链解析失败", err)
	}

	resolvedURL := res.FinalURL
	if isCollectionOnlyURL(resolvedURL) {
		return "", contract.ErrBadRequest("请输入作品链接，暂不支持合集 mix_id")
	}
	if res.Parsed != nil && res.Parsed.Parsed != nil &&
		strings.Contains(strings.ToLower(res.Parsed.Parsed.Path), "/user/") &&
		ExtractAwemeIDFromURL(resolvedURL) == "" {
		return "", contract.ErrBadRequest("该链接为抖音用户主页链接，请使用抖音主页解析接口")
	}

	awemeID := ExtractAwemeIDFromURL(resolvedURL)
	if !awemeIDPattern.MatchString(awemeID) {
		return "", contract.ErrBadRequest("链接格式错误，无法提取有效的作品 ID")
	}
	return awemeID, nil
}

func extractDouyinShareURL(req *registry.ParseRequest) string {
	if req == nil {
		return ""
	}
	raw := strings.TrimSpace(req.URL)
	if raw != "" {
		if hasHTTPPrefix(raw) && !strings.ContainsAny(raw, " \t\r\n") {
			return trimExtraQuotesAndPunct(raw)
		}
		if extracted, ok := httpx.ExtractURL(raw); ok {
			return trimExtraQuotesAndPunct(extracted)
		}
		if strings.Contains(raw, "://") {
			return raw
		}
	}
	return trimExtraQuotesAndPunct(httpx.ExtractFirstURL(req.RawText))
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

// IsDouyinHost reports whether host is an allowlisted Douyin web or short-link domain.
func IsDouyinHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	for _, allowed := range shareurl.PlatformHosts("douyin") {
		if host == allowed {
			return true
		}
	}
	return false
}

func isCollectionOnlyURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if strings.Contains(strings.ToLower(u.Path), "/collection/") {
		q := u.Query()
		if q.Get("modal_id") == "" && q.Get("aweme_id") == "" && q.Get("vid") == "" {
			return true
		}
	}
	return false
}

// ExtractAwemeIDFromURL extracts a numeric aweme_id from common Douyin query params or URL path segments.
func ExtractAwemeIDFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}

	q := u.Query()
	for _, key := range []string{"modal_id", "aweme_id", "item_id", "vid", "id", "v", "s", "pid"} {
		val := strings.TrimSpace(q.Get(key))
		if awemeIDPattern.MatchString(val) {
			return val
		}
	}

	if m := pathWorkIDPattern.FindStringSubmatch(u.Path); len(m) == 2 {
		return m[1]
	}

	segments := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := len(segments) - 1; i >= 0; i-- {
		seg := strings.TrimSuffix(strings.TrimSpace(segments[i]), ".html")
		if i > 0 && strings.EqualFold(segments[i-1], "user") {
			continue
		}
		if i > 0 && strings.EqualFold(segments[i-1], "collection") {
			continue
		}
		if awemeIDPattern.MatchString(seg) {
			return seg
		}
	}
	return ""
}

func (p *Parser) fetchDetailWithFallback(ctx context.Context, awemeID string) (map[string]any, error) {
	detail, primaryErr := p.fetchMobileAPIDetail(ctx, awemeID)
	if primaryErr == nil && detailHasPlayableMedia(detail) {
		return detail, nil
	}

	// Fallback channel 1: parse SSR _ROUTER_DATA / RENDER_DATA from iesdouyin share page.
	// Note: commercial / e-commerce videos (e.g. v28033gi / tos-cn-ve-51-ce) often have bit_rate=null
	// in SSR and only expose a file_id-less playwm stub that returns HTTP 404; detailHasPlayableMedia
	// detects that incomplete stub so we can recover real streams from the backup detail mirror below.
	ssrDetail, ssrErr := p.fetchSharePageSSRDetail(ctx, awemeID)
	if ssrErr == nil && detailHasPlayableMedia(ssrDetail) {
		if len(detail) > 0 {
			mergeMissingStatistics(ssrDetail, detail)
		}
		stripMaskedZeroPlayCount(ssrDetail)
		return ssrDetail, nil
	}

	// Fallback channel 2: backup mobile detail mirror (aweme.snssdk.com) when primary failed or SSR
	// only contained an unplayable file_id-less commercial video stub.
	if p.backupDetailEndpoint != "" && p.backupDetailEndpoint != p.detailEndpoint {
		backupDetail, backupErr := p.fetchMobileAPIDetailFrom(ctx, p.backupDetailEndpoint, awemeID)
		if backupErr == nil && detailHasPlayableMedia(backupDetail) {
			if len(detail) > 0 {
				mergeMissingStatistics(backupDetail, detail)
			}
			return backupDetail, nil
		}
	}

	if primaryErr == nil && len(detail) > 0 {
		return detail, nil
	}
	if ssrErr == nil && len(ssrDetail) > 0 {
		return ssrDetail, nil
	}

	if primaryErr != nil && ssrErr != nil {
		var appSSR *contract.AppError
		if isNotFoundError(primaryErr) || (asAppError(ssrErr, &appSSR) && appSSR.Code == contract.CodeNotFound) {
			return nil, ssrErr
		}
	}
	if primaryErr != nil {
		return nil, primaryErr
	}
	return nil, ssrErr
}

func (p *Parser) fetchMobileAPIDetail(ctx context.Context, awemeID string) (map[string]any, error) {
	return p.fetchMobileAPIDetailFrom(ctx, p.detailEndpoint, awemeID)
}

func (p *Parser) fetchMobileAPIDetailFrom(ctx context.Context, endpointBase, awemeID string) (map[string]any, error) {
	// Video works prioritize aid=392139 (which exposes statistics.play_count);
	// Image galleries and Live Photos require aid=6383 for complete image_list / live streams.
	primaryDetail, primaryErr := p.requestMobileDetailByAID(ctx, endpointBase, awemeID, "392139")
	if primaryErr == nil && len(primaryDetail) > 0 {
		hasImages := len(asSlice(primaryDetail["images"])) > 0 || len(asSlice(primaryDetail["image_list"])) > 0
		if !hasImages && hasVideoInfo(primaryDetail) {
			return primaryDetail, nil
		}
	}

	fallbackDetail, fallbackErr := p.requestMobileDetailByAID(ctx, endpointBase, awemeID, "6383")
	if fallbackErr == nil && len(fallbackDetail) > 0 {
		// If 392139 returned play_count while 6383 omitted/masked it, preserve play_count from 392139;
		// otherwise strip 6383's masked placeholder `play_count: 0` so unavailable play counts are omitted.
		if len(primaryDetail) > 0 {
			mergeMissingStatistics(fallbackDetail, primaryDetail)
		}
		stripMaskedZeroPlayCount(fallbackDetail)
		return fallbackDetail, nil
	}

	if primaryErr == nil && len(primaryDetail) > 0 {
		return primaryDetail, nil
	}
	return nil, fallbackErr
}

func (p *Parser) requestMobileDetailByAID(ctx context.Context, endpointBase, awemeID, aid string) (map[string]any, error) {
	params := url.Values{}
	params.Set("aweme_id", awemeID)
	params.Set("aid", aid)
	params.Set("device_platform", "web")
	params.Set("version_code", "190500")
	params.Set("version_name", "19.5.0")

	sep := "?"
	if strings.Contains(endpointBase, "?") {
		sep = "&"
	}
	endpoint := endpointBase + sep + params.Encode()

	body, status, _, err := p.client.GetBytes(ctx, endpoint, map[string]string{
		"User-Agent": DetailMobileUA,
		"Accept":     "application/json, text/plain, */*",
	}, 8<<20)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, contract.WrapError(contract.CodeGatewayTimeout, "详情请求超时", err)
		}
		return nil, contract.WrapError(contract.CodeInternalError, "详情请求失败", err)
	}
	if status == http.StatusNotFound {
		return nil, contract.ErrNotFound("未找到有效作品内容")
	}
	if status < 200 || status >= 300 {
		return nil, contract.ErrInternal(fmt.Sprintf("详情接口 HTTP %d", status))
	}

	root, err := decodeJSONMap(body)
	if err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "详情接口响应不是有效 JSON", err)
	}

	statusCode, hasStatus := asInt64(root["status_code"])
	if !hasStatus {
		return nil, contract.ErrInternal("详情接口缺少有效 status_code")
	}
	if statusCode != 0 {
		return nil, contract.ErrInternal(fmt.Sprintf("详情接口 status_code=%d", statusCode))
	}

	detail := asMap(root["aweme_detail"])
	if len(detail) == 0 {
		if filter := asMap(root["filter_detail"]); len(filter) > 0 {
			if reason := asString(filter["filter_reason"]); reason != "" {
				return nil, contract.ErrNotFound("未找到有效作品内容（" + reason + "）")
			}
		}
		return nil, contract.ErrNotFound("详情接口未返回 aweme_detail")
	}

	gotID := asString(detail["aweme_id"])
	if gotID == "" {
		gotID = asString(detail["awemeId"])
	}
	if gotID != "" && gotID != awemeID {
		return nil, contract.ErrInternal("详情接口返回的作品 ID 不匹配")
	}
	return detail, nil
}

func hasVideoInfo(detail map[string]any) bool {
	video := asMap(detail["video"])
	if len(video) == 0 {
		return false
	}
	if len(extractVideoStreams(video)) > 0 {
		return true
	}
	vid := ExtractVidFromVideoInfo(video)
	return vid != "" && !requiresPlayFileID(vid)
}

func detailHasPlayableMedia(detail map[string]any) bool {
	if len(detail) == 0 {
		return false
	}
	images := asSlice(detail["images"])
	if len(images) == 0 {
		images = asSlice(detail["image_list"])
	}
	for _, rawImg := range images {
		if pickImageListItemURL(asMap(rawImg)) != "" {
			return true
		}
	}
	return hasVideoInfo(detail)
}

func mergeMissingStatistics(dstDetail, srcDetail map[string]any) {
	srcStats := asMap(srcDetail["statistics"])
	if len(srcStats) == 0 {
		return
	}
	dstStats := asMap(dstDetail["statistics"])
	if dstStats == nil {
		dstStats = make(map[string]any, len(srcStats))
	}
	for _, key := range []string{"play_count", "digg_count", "comment_count", "share_count", "collect_count"} {
		srcVal, srcOK := asInt64(srcStats[key])
		if !srcOK || srcVal < 0 {
			continue
		}
		dstVal, dstOK := asInt64(dstStats[key])
		if !dstOK || (dstVal == 0 && srcVal > 0) {
			dstStats[key] = srcVal
		}
	}
	if len(dstStats) > 0 {
		dstDetail["statistics"] = dstStats
	}
}

func stripMaskedZeroPlayCount(detail map[string]any) {
	if len(detail) == 0 {
		return
	}
	stats := asMap(detail["statistics"])
	if len(stats) == 0 {
		return
	}
	for _, key := range []string{"play_count", "playCount"} {
		if v, ok := asInt64(stats[key]); ok && v == 0 {
			delete(stats, key)
		}
	}
}

func (p *Parser) fetchSharePageSSRDetail(ctx context.Context, awemeID string) (map[string]any, error) {
	pageURL := strings.TrimRight(p.sharePageEndpoint, "/") + "/" + url.PathEscape(awemeID) + "/"
	body, status, _, err := p.client.GetBytes(ctx, pageURL, map[string]string{
		"User-Agent": DetailMobileUA,
		"Accept":     "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
	}, 8<<20)
	if err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "网页详情请求失败", err)
	}
	if status == 404 {
		return nil, contract.ErrNotFound("作品不存在或已删除")
	}
	if status < 200 || status >= 300 {
		return nil, contract.ErrInternal(fmt.Sprintf("网页详情 HTTP %d", status))
	}

	html := string(body)

	// 1. Try window._ROUTER_DATA = {...}
	if jsonBytes := extractAssignedJSONObject(html, routerDataMarker); len(jsonBytes) > 0 {
		if root, err := decodeJSONMap(jsonBytes); err == nil {
			if detail := findAwemeDetailInSSR(root, awemeID); len(detail) > 0 {
				return detail, nil
			}
		}
	}

	// 2. Try <script id="RENDER_DATA" type="application/json">...</script>
	if m := renderDataPattern.FindStringSubmatch(html); len(m) == 2 {
		rawText := strings.TrimSpace(m[1])
		if unescaped, uErr := url.QueryUnescape(rawText); uErr == nil {
			rawText = unescaped
		}
		if root, err := decodeJSONMap([]byte(rawText)); err == nil {
			if detail := findAwemeDetailInSSR(root, awemeID); len(detail) > 0 {
				return detail, nil
			}
		}
	}

	return nil, contract.ErrNotFound("未从分享页提取到作品详情")
}

func extractAssignedJSONObject(html, marker string) []byte {
	idx := strings.Index(html, marker)
	if idx < 0 {
		return nil
	}
	rest := html[idx+len(marker):]
	braceStart := strings.IndexByte(rest, '{')
	if braceStart < 0 {
		return nil
	}
	rest = rest[braceStart:]

	depth := 0
	inString := false
	escaped := false
	for i := 0; i < len(rest); i++ {
		ch := rest[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return []byte(rest[:i+1])
			}
		}
	}
	return nil
}

func findAwemeDetailInSSR(node any, awemeID string) map[string]any {
	switch v := node.(type) {
	case map[string]any:
		if itemList := asSlice(v["item_list"]); len(itemList) > 0 {
			if first := asMap(itemList[0]); len(first) > 0 {
				return first
			}
		}
		if detail := asMap(v["aweme_detail"]); len(detail) > 0 {
			return detail
		}
		if aweme := asMap(v["aweme"]); len(aweme) > 0 {
			if detail := asMap(aweme["detail"]); len(detail) > 0 {
				return detail
			}
		}
		id := asString(v["aweme_id"])
		if id == "" {
			id = asString(v["awemeId"])
		}
		if id != "" && (id == awemeID || awemeID == "") {
			if v["video"] != nil || v["images"] != nil || v["image_list"] != nil {
				return v
			}
		}
		for _, child := range v {
			if found := findAwemeDetailInSSR(child, awemeID); len(found) > 0 {
				return found
			}
		}
	case []any:
		for _, item := range v {
			if found := findAwemeDetailInSSR(item, awemeID); len(found) > 0 {
				return found
			}
		}
	}
	return nil
}

// FormatAwemeDetail converts an upstream Douyin aweme_detail map into a normalized 3.0 MediaData.
// Exported for reuse by internal/platforms/douyinhome when formatting feed items.
func (p *Parser) formatMediaData(ctx context.Context, detail map[string]any, fallbackAwemeID string, requestedQuality string) *contract.MediaData {
	return FormatAwemeDetailWithResolver(ctx, detail, fallbackAwemeID, requestedQuality, p)
}

// FormatAwemeDetailWithResolver converts an aweme_detail map into *contract.MediaData.
// When resolver is nil, it performs pure offline formatting without 302 original-URL or HEAD size probing.
func FormatAwemeDetailWithResolver(ctx context.Context, detail map[string]any, fallbackAwemeID string, requestedQuality string, resolver *Parser) *contract.MediaData {
	media := contract.NewMediaData()

	title := asString(detail["desc"])
	media.Title = title
	media.Desc = title

	// Author
	authorNode := asMap(detail["author"])
	avatarURL := firstURLFromNode(authorNode["avatar_thumb"])
	if avatarURL == "" {
		avatarURL = firstURLFromNode(authorNode["avatarThumb"])
	}
	if avatarURL == "" {
		avatarURL = firstURLFromNode(authorNode["avatar_larger"])
	}
	authorID := firstNonEmpty(
		asString(authorNode["uid"]),
		asString(authorNode["unique_id"]),
		asString(authorNode["uniqueId"]),
		asString(authorNode["short_id"]),
		asString(authorNode["shortId"]),
		asString(authorNode["sec_uid"]),
	)
	media.Author = contract.Author{
		Name:   asString(authorNode["nickname"]),
		ID:     authorID,
		Avatar: ToHTTPS(avatarURL),
	}

	// Music
	musicNode := asMap(detail["music"])
	musicPlayURL := firstURLFromNode(musicNode["play_url"])
	if musicPlayURL == "" {
		musicPlayURL = firstURLFromNode(musicNode["playUrl"])
	}
	musicCoverURL := firstURLFromNode(musicNode["cover_thumb"])
	if musicCoverURL == "" {
		musicCoverURL = firstURLFromNode(musicNode["cover_thumb_medium"])
	}
	if musicCoverURL == "" {
		musicCoverURL = firstURLFromNode(musicNode["coverThumb"])
	}
	if musicCoverURL == "" {
		musicCoverURL = firstURLFromNode(musicNode["cover_large"])
	}
	media.Music = contract.Music{
		Title:  firstNonEmpty(asString(musicNode["title"]), asString(musicNode["music_name"]), asString(musicNode["musicName"])),
		Author: firstNonEmpty(asString(musicNode["author"]), asString(musicNode["owner_nickname"]), asString(musicNode["ownerNickname"])),
		URL:    ToHTTPS(musicPlayURL),
		Cover:  ToHTTPS(musicCoverURL),
	}

	// Timestamp
	rawCreateTime, _ := asInt64(detail["create_time"])
	if rawCreateTime == 0 {
		rawCreateTime, _ = asInt64(detail["createTime"])
	}
	media.CreateTime = normalizeDouyinTimestamp(rawCreateTime)

	// Extra metadata (section 5 of 3.0 spec)
	awemeID := firstNonEmpty(asString(detail["aweme_id"]), asString(detail["awemeId"]), fallbackAwemeID)
	if awemeID != "" {
		media.Extra["aweme_id"] = awemeID
	}
	if media.CreateTime > 0 {
		media.Extra["create_time"] = media.CreateTime
	}
	if isTop, ok := asInt64(detail["is_top"]); ok {
		media.Extra["is_top"] = isTop
	} else if isTopBool, ok := detail["is_top"].(bool); ok {
		if isTopBool {
			media.Extra["is_top"] = 1
		} else {
			media.Extra["is_top"] = 0
		}
	}
	if stats := extractStatistics(asMap(detail["statistics"])); stats != nil {
		media.Extra["statistics"] = stats
	}

	// Images / Live Photo vs Video
	images := asSlice(detail["images"])
	if len(images) == 0 {
		images = asSlice(detail["image_list"])
	}

	if len(images) > 0 {
		media.Type = contract.MediaTypeImage
		type liveCandidate struct {
			image       string
			fallbackURL string
			vid         string
		}
		var liveCandidates []liveCandidate

		for _, rawImg := range images {
			imgMap := asMap(rawImg)
			if len(imgMap) == 0 {
				continue
			}
			imgURL := pickImageListItemURL(imgMap)
			if imgURL != "" {
				media.Images = append(media.Images, imgURL)
			}

			videoNode := asMap(imgMap["video"])
			if len(videoNode) > 0 {
				vid := ExtractVidFromVideoInfo(videoNode)
				liveVideoURL := extractLivePhotoVideoURL(videoNode, vid)
				if liveVideoURL != "" {
					liveVideoURL = ToHTTPS(replacePlayWM(liveVideoURL))
				}
				if imgURL != "" && (liveVideoURL != "" || (vid != "" && !requiresPlayFileID(vid))) {
					liveCandidates = append(liveCandidates, liveCandidate{
						image:       imgURL,
						fallbackURL: liveVideoURL,
						vid:         vid,
					})
				}
			}
		}

		if len(liveCandidates) > 0 {
			var vidMap map[string]string
			if resolver != nil {
				vids := make([]string, 0, len(liveCandidates))
				for _, item := range liveCandidates {
					if item.vid != "" && !requiresPlayFileID(item.vid) {
						vids = append(vids, item.vid)
					}
				}
				vidMap = resolver.resolveVidBatch(ctx, vids)
			}

			for _, item := range liveCandidates {
				chosenVideo := ""
				if item.vid != "" && vidMap != nil {
					chosenVideo = vidMap[item.vid]
				}
				if chosenVideo == "" {
					chosenVideo = item.fallbackURL
				}
				if chosenVideo == "" && item.vid != "" && !requiresPlayFileID(item.vid) && resolver == nil {
					chosenVideo = buildOriginalPlayURL(defaultOriginalPlayEndpoint, item.vid, "default")
				}
				if chosenVideo != "" {
					media.LivePhoto = append(media.LivePhoto, contract.LivePhotoItem{
						Image: item.image,
						Video: EnsureVideoMimeType(ToHTTPS(chosenVideo)),
					})
				}
			}
			if len(media.LivePhoto) > 0 {
				media.Type = contract.MediaTypeLive
			}
		}
	} else {
		media.Type = contract.MediaTypeVideo
		videoNode := asMap(detail["video"])

		// Duration: Douyin reports duration in milliseconds (e.g. 15230 -> 15.23s).
		if durVal, ok := asFloat64(videoNode["duration"]); ok && durVal > 0 {
			if durVal >= 1000 {
				media.Duration = contract.DurationSeconds(durVal / 1000.0)
			} else {
				media.Duration = contract.DurationSeconds(durVal)
			}
		}

		vid := ExtractVidFromVideoInfo(videoNode)
		if vid != "" {
			media.Extra["video_id"] = vid
		}

		streams := extractVideoStreams(videoNode)

		var mainURL string
		var mainQuality string
		var mainSize int64
		var rawSelectedURL string
		var deadURLs map[string]bool

		wantOriginal := requestedQuality == "" ||
			strings.EqualFold(requestedQuality, "original") ||
			requestedQuality == "原画"

		// Try 302 original resolution first when vid is available and resolver is active.
		// Commercial / e-commerce media pool vids (e.g. v28033gi*) strictly require file_id on
		// /aweme/v1/play/ and always return HTTP 404 when queried by video_id alone; skip the
		// guaranteed-404 round-trip for those assets.
		var resolvedOrig string
		var isRealOrig302 bool
		origProbed := false
		if resolver != nil && vid != "" && wantOriginal && !requiresPlayFileID(vid) {
			origProbed = true
			resolvedOrig, isRealOrig302 = resolver.tryResolveOriginalRedirect(ctx, vid, "default")
		}

		if isRealOrig302 && resolvedOrig != "" {
			mainURL = EnsureVideoMimeType(ToHTTPS(resolvedOrig))
			mainQuality = "original"
		} else if len(streams) > 0 {
			var ok bool
			var selected contract.VideoBackupItem
			selected, rawSelectedURL, deadURLs, ok = selectPlayableStream(ctx, streams, requestedQuality, resolver)
			if ok {
				mainURL = selected.URL
				mainQuality = selected.Quality
				if mainQuality == "" {
					mainQuality = selected.GearName
				}
				mainSize = selected.Size
			}
		} else if vid != "" && !requiresPlayFileID(vid) && !origProbed {
			origEP := defaultOriginalPlayEndpoint
			if resolver != nil {
				origEP = resolver.originalPlayEndpoint
			}
			mainURL = EnsureVideoMimeType(buildOriginalPlayURL(origEP, vid, "default"))
			mainQuality = "original"
		}

		media.URL = mainURL
		media.Quality = mainQuality
		media.Size = mainSize

		if mainURL != "" && media.Size <= 0 && resolver != nil && !resolver.skipSizeProbe {
			media.Size = resolver.probeVideoSize(ctx, mainURL)
		}

		// Build deduplicated 3.0 structured video_backup list, excluding dead dispatcher URLs.
		seenURLs := map[string]bool{}
		if mainURL != "" {
			seenURLs[mainURL] = true
		}
		if rawSelectedURL != "" {
			seenURLs[rawSelectedURL] = true
		}
		for u := range deadURLs {
			seenURLs[u] = true
		}
		var backups []contract.VideoBackupItem
		for _, item := range streams {
			if item.URL == "" || seenURLs[item.URL] || isUnplayablePlayURL(item.URL, vid) {
				continue
			}
			seenURLs[item.URL] = true
			cp := item
			cp.Normalize()
			backups = append(backups, cp)
		}
		if len(backups) > 0 {
			media.VideoBackup = backups
		}
	}

	cover := pickCover(detail)
	if cover == "" && len(media.Images) > 0 {
		cover = media.Images[0]
	}
	media.Cover = ToHTTPS(cover)

	media.Normalize()
	return media
}

func pickRequestedStreamIndex(streams []contract.VideoBackupItem, requested string) int {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req != "" && req != "original" && req != "原画" {
		for i, s := range streams {
			if strings.EqualFold(s.Quality, req) ||
				strings.EqualFold(s.Label, req) ||
				strings.EqualFold(s.GearName, req) ||
				strings.Contains(strings.ToLower(s.Quality), req) {
				return i
			}
		}
	}
	return 0
}

// selectPlayableStream chooses the requested stream tier and, when the selected URL is an
// `/aweme/v1/play` redirect dispatcher rather than a direct CDN stream, verifies/resolves its
// 302 Location so broken 404 dispatcher stubs never masquerade as playable media URLs.
func selectPlayableStream(
	ctx context.Context,
	streams []contract.VideoBackupItem,
	requested string,
	resolver *Parser,
) (contract.VideoBackupItem, string, map[string]bool, bool) {
	if len(streams) == 0 {
		return contract.VideoBackupItem{}, "", nil, false
	}

	prefIdx := pickRequestedStreamIndex(streams, requested)
	pref := streams[prefIdx]
	if resolver == nil || !isPlayDispatcherURL(pref.URL) {
		return pref, pref.URL, nil, true
	}

	deadURLs := make(map[string]bool)
	if resolved, ok := resolver.tryResolveRedirectURL(ctx, pref.URL); ok && resolved != "" {
		rawURL := pref.URL
		pref.URL = EnsureVideoMimeType(ToHTTPS(resolved))
		return pref, rawURL, deadURLs, true
	}
	deadURLs[pref.URL] = true

	// Prefer any direct non-dispatcher CDN stream among remaining candidates without extra network hops.
	for i, cand := range streams {
		if i == prefIdx || cand.URL == "" || deadURLs[cand.URL] {
			continue
		}
		if !isPlayDispatcherURL(cand.URL) {
			return cand, cand.URL, deadURLs, true
		}
	}

	// Otherwise probe at most 2 remaining unique dispatcher candidates.
	probes := 0
	for i, cand := range streams {
		if i == prefIdx || cand.URL == "" || deadURLs[cand.URL] {
			continue
		}
		if probes >= 2 {
			break
		}
		probes++
		if resolved, ok := resolver.tryResolveRedirectURL(ctx, cand.URL); ok && resolved != "" {
			rawURL := cand.URL
			cand.URL = EnsureVideoMimeType(ToHTTPS(resolved))
			return cand, rawURL, deadURLs, true
		}
		deadURLs[cand.URL] = true
	}

	return contract.VideoBackupItem{}, "", deadURLs, false
}

type rawVideoTier struct {
	item contract.VideoBackupItem
	urls []string
}

// extractVideoStreams extracts all quality tiers from detail.video into normalized 3.0 VideoBackupItem entries,
// sorted descending by bit_rate.
func extractVideoStreams(video map[string]any) []contract.VideoBackupItem {
	if len(video) == 0 {
		return nil
	}

	vid := ExtractVidFromVideoInfo(video)
	defaultWidth, _ := asInt(video["width"])
	defaultHeight, _ := asInt(video["height"])
	defaultFormat := firstNonEmpty(asString(video["format"]), "mp4")

	bitRateList := asSlice(video["bitRateList"])
	if len(bitRateList) == 0 {
		bitRateList = asSlice(video["bit_rate"])
	}

	var tiers []rawVideoTier

	for _, rawRate := range bitRateList {
		rateMap := asMap(rawRate)
		if len(rateMap) == 0 {
			continue
		}

		candidates := filterPlayableURLs(collectPlayURLCandidates(rateMap), vid)
		if len(candidates) == 0 {
			continue
		}

		bestURL, restURLs := selectBestCDNURL(candidates)
		if bestURL == "" {
			continue
		}

		bitRate, _ := asInt64(rateMap["bitRate"])
		if bitRate == 0 {
			bitRate, _ = asInt64(rateMap["bit_rate"])
		}

		gearName := firstNonEmpty(asString(rateMap["gearName"]), asString(rateMap["gear_name"]))
		playAddr := asMap(rateMap["play_addr"])
		width, _ := asInt(playAddr["width"])
		height, _ := asInt(playAddr["height"])
		dataSize, _ := asInt64(playAddr["data_size"])
		if dataSize == 0 {
			dataSize, _ = asInt64(rateMap["size"])
		}
		if playAddrSlice := asSlice(rateMap["playAddr"]); len(playAddrSlice) > 0 {
			firstAddr := asMap(playAddrSlice[0])
			if width == 0 {
				width, _ = asInt(firstAddr["width"])
			}
			if height == 0 {
				height, _ = asInt(firstAddr["height"])
			}
			if dataSize == 0 {
				dataSize, _ = asInt64(firstAddr["dataSize"])
			}
		}
		if width == 0 {
			width = defaultWidth
		}
		if height == 0 {
			height = defaultHeight
		}

		format := firstNonEmpty(asString(rateMap["format"]), defaultFormat)
		codec := detectVideoCodec(rateMap)
		qualityLabel := deriveQualityLabel(gearName, width, height, bitRate)
		qualityType := contract.InferQualityType(qualityLabel, width, height)
		if qualityLabel == "" && gearName != "" {
			qualityLabel = gearName
		}

		mainNormURL := EnsureVideoMimeType(ToHTTPS(replacePlayWM(bestURL)))
		normRest := make([]string, 0, len(restURLs))
		for _, u := range restURLs {
			nu := EnsureVideoMimeType(ToHTTPS(replacePlayWM(u)))
			if nu != "" && nu != mainNormURL {
				normRest = append(normRest, nu)
			}
		}

		tiers = append(tiers, rawVideoTier{
			item: contract.VideoBackupItem{
				Label:       qualityLabel,
				Quality:     qualityLabel,
				URL:         mainNormURL,
				BitRate:     bitRate,
				Width:       width,
				Height:      height,
				Format:      format,
				Codec:       codec,
				QualityType: qualityType,
				GearName:    gearName,
				Size:        dataSize,
				SizeLabel:   contract.FormatSize(dataSize),
			},
			urls: normRest,
		})
	}

	if len(tiers) == 0 {
		tiers = extractTiersFromVideoModel(asString(video["video_model"]), vid, defaultWidth, defaultHeight, defaultFormat)
	}

	sort.SliceStable(tiers, func(i, j int) bool {
		return tiers[i].item.BitRate > tiers[j].item.BitRate
	})

	var results []contract.VideoBackupItem
	for _, t := range tiers {
		results = append(results, t.item)
		for _, mirrorURL := range t.urls {
			mirror := t.item
			mirror.URL = mirrorURL
			results = append(results, mirror)
		}
	}

	// Fallback when bit_rate / video_model lists are absent: inspect playApi / play_addr / play_addr_h264 / play_addr_lowbr.
	if len(results) == 0 {
		var fallbackCandidates []string
		if playAPI := asString(video["playApi"]); playAPI != "" {
			fallbackCandidates = append(fallbackCandidates, playAPI)
		}
		playAddr := asMap(video["play_addr"])
		fallbackCandidates = append(fallbackCandidates, asStringSlice(playAddr["url_list"])...)
		playAddrH264 := asMap(video["play_addr_h264"])
		fallbackCandidates = append(fallbackCandidates, asStringSlice(playAddrH264["url_list"])...)
		playAddrLowBR := asMap(video["play_addr_lowbr"])
		fallbackCandidates = append(fallbackCandidates, asStringSlice(playAddrLowBR["url_list"])...)
		for _, addrItem := range asSlice(video["playAddr"]) {
			if src := asString(asMap(addrItem)["src"]); src != "" {
				fallbackCandidates = append(fallbackCandidates, src)
			}
		}

		fallbackCandidates = filterPlayableURLs(fallbackCandidates, vid)
		if len(fallbackCandidates) > 0 {
			width, _ := asInt(playAddr["width"])
			height, _ := asInt(playAddr["height"])
			dataSize, _ := asInt64(playAddr["data_size"])
			if width == 0 {
				width, _ = asInt(playAddrH264["width"])
			}
			if height == 0 {
				height, _ = asInt(playAddrH264["height"])
			}
			if width == 0 {
				width = defaultWidth
			}
			if height == 0 {
				height = defaultHeight
			}
			qLabel := deriveQualityLabel("", width, height, 0)
			qType := contract.InferQualityType(qLabel, width, height)

			best, rest := selectBestCDNURL(fallbackCandidates)
			all := append([]string{best}, rest...)
			seen := make(map[string]bool, len(all))
			for _, u := range all {
				nu := EnsureVideoMimeType(ToHTTPS(replacePlayWM(u)))
				if nu == "" || seen[nu] {
					continue
				}
				seen[nu] = true
				results = append(results, contract.VideoBackupItem{
					Label:       qLabel,
					Quality:     qLabel,
					URL:         nu,
					Width:       width,
					Height:      height,
					Format:      defaultFormat,
					Codec:       "h264",
					QualityType: qType,
					Size:        dataSize,
					SizeLabel:   contract.FormatSize(dataSize),
				})
			}
		}
	}

	return results
}

func extractTiersFromVideoModel(rawModel, fallbackVid string, defaultWidth, defaultHeight int, defaultFormat string) []rawVideoTier {
	rawModel = strings.TrimSpace(rawModel)
	if rawModel == "" {
		return nil
	}
	root, err := decodeJSONMap([]byte(rawModel))
	if err != nil {
		return nil
	}

	var entries []map[string]any
	collectEntries := func(node any) {
		switch v := node.(type) {
		case []any:
			for _, raw := range v {
				if m := asMap(raw); len(m) > 0 {
					entries = append(entries, m)
				}
			}
		case map[string]any:
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if m := asMap(v[k]); len(m) > 0 {
					entries = append(entries, m)
				}
			}
		}
	}
	collectEntries(root["video_list"])
	if len(entries) == 0 {
		if dataMap := asMap(root["data"]); len(dataMap) > 0 {
			collectEntries(dataMap["video_list"])
		}
	}
	if len(entries) == 0 {
		return nil
	}

	var tiers []rawVideoTier
	for _, entry := range entries {
		var rawCandidates []string
		for _, key := range []string{"main_url", "backup_url", "backup_url_1", "backup_url_2", "backup_url_3"} {
			if decoded := decodeVideoModelURL(asString(entry[key])); decoded != "" {
				rawCandidates = append(rawCandidates, decoded)
			}
		}
		candidates := filterPlayableURLs(rawCandidates, fallbackVid)
		if len(candidates) == 0 {
			continue
		}
		bestURL, restURLs := selectBestCDNURL(candidates)
		if bestURL == "" {
			continue
		}

		meta := asMap(entry["video_meta"])
		if len(meta) == 0 {
			meta = entry
		}
		width, _ := asInt(meta["vwidth"])
		if width == 0 {
			width, _ = asInt(meta["width"])
		}
		if width == 0 {
			width = defaultWidth
		}
		height, _ := asInt(meta["vheight"])
		if height == 0 {
			height, _ = asInt(meta["height"])
		}
		if height == 0 {
			height = defaultHeight
		}
		bitRate, _ := asInt64(meta["bitrate"])
		if bitRate == 0 {
			bitRate, _ = asInt64(meta["real_bitrate"])
		}
		if bitRate == 0 {
			bitRate, _ = asInt64(meta["bit_rate"])
		}
		dataSize, _ := asInt64(meta["size"])
		format := firstNonEmpty(asString(meta["vtype"]), asString(meta["format"]), defaultFormat)
		codec := detectVideoCodec(meta)
		defHint := firstNonEmpty(asString(meta["definition"]), asString(meta["quality"]))
		qualityLabel := deriveQualityLabel(defHint, width, height, bitRate)
		qualityType := contract.InferQualityType(qualityLabel, width, height)

		mainNormURL := EnsureVideoMimeType(ToHTTPS(replacePlayWM(bestURL)))
		normRest := make([]string, 0, len(restURLs))
		for _, u := range restURLs {
			nu := EnsureVideoMimeType(ToHTTPS(replacePlayWM(u)))
			if nu != "" && nu != mainNormURL {
				normRest = append(normRest, nu)
			}
		}

		tiers = append(tiers, rawVideoTier{
			item: contract.VideoBackupItem{
				Label:       qualityLabel,
				Quality:     qualityLabel,
				URL:         mainNormURL,
				BitRate:     bitRate,
				Width:       width,
				Height:      height,
				Format:      format,
				Codec:       codec,
				QualityType: qualityType,
				GearName:    asString(meta["quality"]),
				Size:        dataSize,
				SizeLabel:   contract.FormatSize(dataSize),
			},
			urls: normRest,
		})
	}
	return tiers
}

func decodeVideoModelURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if hasHTTPPrefix(raw) || strings.HasPrefix(raw, "//") {
		return ToHTTPS(raw)
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
		if decoded, err := enc.DecodeString(raw); err == nil && len(decoded) > 0 {
			s := strings.TrimSpace(string(decoded))
			if hasHTTPPrefix(s) || strings.HasPrefix(s, "//") {
				return ToHTTPS(s)
			}
		}
	}
	return ""
}

func detectVideoCodec(rateMap map[string]any) string {
	for _, key := range []string{"is_h265", "is_bytevc1", "isBytevc1", "isH265"} {
		if n, ok := asInt64(rateMap[key]); ok && n > 0 {
			return "h265"
		}
		if b, ok := rateMap[key].(bool); ok && b {
			return "h265"
		}
	}
	codecRaw := strings.ToLower(firstNonEmpty(asString(rateMap["codec_type"]), asString(rateMap["video_extra"])))
	if strings.Contains(codecRaw, "265") || strings.Contains(codecRaw, "bytevc1") || strings.Contains(codecRaw, "hevc") {
		return "h265"
	}
	return "h264"
}

func deriveQualityLabel(gearName string, width, height int, bitRate int64) string {
	g := strings.ToLower(strings.TrimSpace(gearName))
	switch {
	case strings.Contains(g, "2160") || strings.Contains(g, "4k"):
		return "4K"
	case strings.Contains(g, "1440") || strings.Contains(g, "2k"):
		return "2K"
	case strings.Contains(g, "1080"):
		return "1080p"
	case strings.Contains(g, "720"):
		return "720p"
	case strings.Contains(g, "540"):
		return "540p"
	case strings.Contains(g, "480"):
		return "480p"
	case strings.Contains(g, "360"):
		return "360p"
	}

	shortSide := width
	if height > 0 && (shortSide == 0 || height < shortSide) {
		shortSide = height
	}
	switch {
	case shortSide >= 2160:
		return "4K"
	case shortSide >= 1440:
		return "2K"
	case shortSide >= 1080:
		return "1080p"
	case shortSide >= 720:
		return "720p"
	case shortSide >= 540:
		return "540p"
	case shortSide >= 480:
		return "480p"
	case shortSide > 0:
		return "360p"
	}

	if width == 0 && height == 0 && bitRate > 0 && !containsResolutionDigits(g) {
		switch {
		case bitRate >= 3_000_000:
			return "1080p"
		case bitRate >= 1_500_000:
			return "720p"
		case bitRate >= 800_000:
			return "540p"
		default:
			return "360p"
		}
	}

	return gearName
}

func containsResolutionDigits(lowerGearName string) bool {
	if lowerGearName == "" {
		return false
	}
	return resolutionDigitsPattern.MatchString(lowerGearName) ||
		strings.Contains(lowerGearName, "2k") ||
		strings.Contains(lowerGearName, "4k") ||
		strings.Contains(lowerGearName, "8k")
}

func collectPlayURLCandidates(rateMap map[string]any) []string {
	var candidates []string
	for _, rawItem := range asSlice(rateMap["playAddr"]) {
		if src := asString(asMap(rawItem)["src"]); src != "" {
			candidates = append(candidates, src)
		}
	}
	if len(candidates) == 0 {
		playAddr := asMap(rateMap["play_addr"])
		candidates = append(candidates, asStringSlice(playAddr["url_list"])...)
	}
	return candidates
}

// selectBestCDNURL prioritizes v3-web CDN links, rewrites v26-web to v26-luna.douyinvod.com,
// prefers direct CDN media streams (e.g. v*-qingtao.douyinvod.com / v11-weba.douyinvod.com) over
// `/aweme/v1/play` redirect dispatchers, and returns (bestURL, remainingNormalizedCandidates).
func selectBestCDNURL(candidates []string) (string, []string) {
	var v3Link string
	var v26Link string
	var directLink string
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if v3Link == "" && strings.Contains(c, "v3-web") {
			v3Link = c
		}
		if v26Link == "" && strings.Contains(c, "v26-web") {
			v26Link = c
		}
		if directLink == "" && !isPlayDispatcherURL(c) && !strings.Contains(c, "v26-web") {
			directLink = c
		}
	}

	var best string
	switch {
	case v3Link != "":
		best = v3Link
	case v26Link != "":
		best = ReplacePlayHost(v26Link)
	case directLink != "":
		best = directLink
	default:
		for _, c := range candidates {
			if c != "" {
				best = c
				break
			}
		}
	}

	var rest []string
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if strings.Contains(c, "v26-web") {
			c = ReplacePlayHost(c)
		}
		if c != best {
			rest = append(rest, c)
		}
	}
	return best, rest
}

func pickImageListItemURL(img map[string]any) string {
	if list := asStringSlice(img["urlList"]); len(list) > 0 && list[0] != "" {
		return ToHTTPS(list[0])
	}
	if list := asStringSlice(img["url_list"]); len(list) > 0 {
		if list[0] != "" {
			return ToHTTPS(list[0])
		}
		if last := list[len(list)-1]; last != "" {
			return ToHTTPS(last)
		}
	}
	if list := asStringSlice(img["download_url_list"]); len(list) > 0 && list[0] != "" {
		return ToHTTPS(list[0])
	}
	return ""
}

func extractLivePhotoVideoURL(videoInfo map[string]any, fallbackVid string) string {
	if len(videoInfo) == 0 {
		return ""
	}

	if playAddrSlice := asSlice(videoInfo["playAddr"]); len(playAddrSlice) > 0 {
		var srcs []string
		for _, raw := range playAddrSlice {
			if src := asString(asMap(raw)["src"]); src != "" {
				srcs = append(srcs, src)
			}
		}
		if best := pickPreferredLiveCandidate(filterPlayableURLs(srcs, fallbackVid)); best != "" {
			return best
		}
	}

	if playAddr := asMap(videoInfo["play_addr"]); len(playAddr) > 0 {
		if srcs := asStringSlice(playAddr["url_list"]); len(srcs) > 0 {
			if best := pickPreferredLiveCandidate(filterPlayableURLs(srcs, fallbackVid)); best != "" {
				return best
			}
		}
	}

	if playAPI := asString(videoInfo["playApi"]); playAPI != "" && !isUnplayablePlayURL(playAPI, fallbackVid) {
		return playAPI
	}
	return ""
}

func pickPreferredLiveCandidate(srcs []string) string {
	var v26 string
	var direct string
	for _, s := range srcs {
		if strings.Contains(s, "v3-web") {
			return s
		}
		if v26 == "" && strings.Contains(s, "v26-web") {
			v26 = s
		}
		if direct == "" && !isPlayDispatcherURL(s) && !strings.Contains(s, "v26-web") {
			direct = s
		}
	}
	if v26 != "" {
		return ReplacePlayHost(v26)
	}
	if direct != "" {
		return direct
	}
	if len(srcs) > 1 && srcs[1] != "" {
		return srcs[1]
	}
	if len(srcs) > 0 {
		return srcs[0]
	}
	return ""
}

// ExtractVidFromVideoInfo extracts the video URI/vid from play_addr.uri, playAddr[0].uri, or video.uri.
func ExtractVidFromVideoInfo(videoInfo map[string]any) string {
	if len(videoInfo) == 0 {
		return ""
	}
	if playAddr := asMap(videoInfo["play_addr"]); len(playAddr) > 0 {
		if uri := asString(playAddr["uri"]); uri != "" {
			return uri
		}
	}
	if playAddrSlice := asSlice(videoInfo["playAddr"]); len(playAddrSlice) > 0 {
		if uri := asString(asMap(playAddrSlice[0])["uri"]); uri != "" {
			return uri
		}
	}
	return asString(videoInfo["uri"])
}

func buildOriginalPlayURL(endpoint, vid, ratio string) string {
	vid = strings.TrimSpace(vid)
	if vid == "" {
		return ""
	}
	if ratio == "" {
		ratio = "default"
	}
	sep := "?"
	if strings.Contains(endpoint, "?") {
		sep = "&"
	}
	return endpoint + sep + "video_id=" + url.QueryEscape(vid) + "&ratio=" + url.QueryEscape(ratio) + "&line=0"
}

// requiresPlayFileID reports whether a Douyin video_id belongs to the commercial / e-commerce
// media pool (`tos-cn-ve-51-ce`, `v28033gi*`) whose `/aweme/v1/play/` and `/aweme/v1/playwm/`
// gateways strictly require a non-empty `file_id` parameter and return HTTP 404 without one.
func requiresPlayFileID(vid string) bool {
	v := strings.ToLower(strings.TrimSpace(vid))
	return strings.HasPrefix(v, "v28033gi")
}

// isPlayDispatcherURL reports whether rawURL points to a Douyin `/aweme/v1/play` or `/aweme/v1/playwm`
// redirect gateway rather than a direct CDN media object.
func isPlayDispatcherURL(rawURL string) bool {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return false
	}
	u, err := url.Parse(ToHTTPS(rawURL))
	if err != nil {
		return strings.Contains(strings.ToLower(rawURL), "/aweme/v1/play")
	}
	return strings.Contains(strings.ToLower(u.Path), "/aweme/v1/play")
}

// isUnplayablePlayURL reports whether rawURL is a `/aweme/v1/play(wm)` dispatcher link that omits
// `file_id` for a commercial `vid` that is guaranteed to fail with HTTP 404.
func isUnplayablePlayURL(rawURL, fallbackVid string) bool {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return true
	}
	if !isPlayDispatcherURL(rawURL) {
		return false
	}
	u, err := url.Parse(ToHTTPS(rawURL))
	if err != nil {
		return requiresPlayFileID(fallbackVid)
	}
	q := u.Query()
	if strings.TrimSpace(q.Get("file_id")) != "" {
		return false
	}
	vid := strings.TrimSpace(q.Get("video_id"))
	if vid == "" {
		vid = fallbackVid
	}
	return requiresPlayFileID(vid)
}

func filterPlayableURLs(candidates []string, fallbackVid string) []string {
	if len(candidates) == 0 {
		return nil
	}
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" || isUnplayablePlayURL(c, fallbackVid) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// tryResolveOriginalRedirect requests the original play endpoint and follows up to 3 3xx hops without downloading
// video streams. Unlike the legacy PHP/Workers bug, it returns ("", false) when no 3xx redirect actually happened,
// preventing unverified fallback URLs from overwriting valid bit_rate CDN streams with a false "original" label.
func (p *Parser) tryResolveOriginalRedirect(ctx context.Context, vid, ratio string) (string, bool) {
	if requiresPlayFileID(vid) {
		return "", false
	}
	startURL := buildOriginalPlayURL(p.originalPlayEndpoint, vid, ratio)
	return p.tryResolveRedirectURL(ctx, startURL)
}

// tryResolveRedirectURL follows up to 3 3xx hops from a play dispatcher URL without downloading media bodies,
// returning ("", false) if no 3xx redirect to a media host occurred.
func (p *Parser) tryResolveRedirectURL(ctx context.Context, startURL string) (string, bool) {
	startURL = strings.TrimSpace(startURL)
	if startURL == "" {
		return "", false
	}

	current := startURL
	redirected := false
	headers := map[string]string{
		"User-Agent": httpx.DesktopUA,
	}

	for hop := 0; hop < 3; hop++ {
		next, err := p.client.GetRedirectLocation(ctx, current, headers)
		if err != nil || next == "" || next == current {
			break
		}
		current = next
		redirected = true
		// Stop immediately once redirected away from the play dispatcher onto a CDN media stream,
		// avoiding an unnecessary extra GET against the large MP4 video stream.
		if u, parseErr := url.Parse(current); parseErr == nil {
			h := strings.ToLower(u.Hostname())
			if !strings.HasSuffix(h, "snssdk.com") && !strings.Contains(strings.ToLower(u.Path), "/aweme/v1/play") {
				break
			}
		}
	}

	if !redirected {
		return "", false
	}
	return ToHTTPS(current), true
}

// resolveVidBatch resolves unique Live Photo vids concurrently (up to 8 workers, max 30 unique vids).
func (p *Parser) resolveVidBatch(ctx context.Context, vidList []string) map[string]string {
	var unique []string
	seen := make(map[string]struct{}, len(vidList))
	for _, v := range vidList {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, exists := seen[v]; exists {
			continue
		}
		seen[v] = struct{}{}
		unique = append(unique, v)
		if len(unique) >= vidResolveMaxCount {
			break
		}
	}

	result := make(map[string]string, len(unique))
	if len(unique) == 0 {
		return result
	}

	workers := vidResolveConcurrency
	if len(unique) < workers {
		workers = len(unique)
	}

	jobs := make(chan string, len(unique))
	for _, v := range unique {
		jobs <- v
	}
	close(jobs)

	var mu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for vid := range jobs {
				if ctx.Err() != nil {
					return
				}
				if resolved, ok := p.tryResolveOriginalRedirect(ctx, vid, "default"); ok && resolved != "" {
					mu.Lock()
					result[vid] = resolved
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return result
}

func (p *Parser) probeVideoSize(ctx context.Context, videoURL string) int64 {
	if videoURL == "" {
		return 0
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeSizeTimeout)
	defer cancel()

	size, err := p.client.ProbeContentLength(probeCtx, videoURL, map[string]string{
		"User-Agent": httpx.DesktopUA,
	})
	if err != nil || size <= 0 {
		return 0
	}
	return size
}

func pickCover(detail map[string]any) string {
	video := asMap(detail["video"])
	if len(video) > 0 {
		for _, pair := range [][2]string{
			{"originCover", "urlList"},
			{"origin_cover", "url_list"},
		} {
			if list := asStringSlice(asMap(video[pair[0]])[pair[1]]); len(list) > 0 && list[0] != "" {
				return list[0]
			}
		}
		if s := asString(video["originCover"]); s != "" {
			return s
		}
		if list := asStringSlice(video["originCoverUrlList"]); len(list) > 0 && list[0] != "" {
			return list[0]
		}
		if coverMap := asMap(video["cover"]); len(coverMap) > 0 {
			if list := asStringSlice(coverMap["urlList"]); len(list) > 0 && list[0] != "" {
				return list[0]
			}
			if list := asStringSlice(coverMap["url_list"]); len(list) > 0 && list[0] != "" {
				return list[0]
			}
		}
		if s := asString(video["cover"]); s != "" {
			return s
		}
	}

	if coverMap := asMap(detail["cover"]); len(coverMap) > 0 {
		if list := asStringSlice(coverMap["url_list"]); len(list) > 0 && list[0] != "" {
			return list[0]
		}
		if list := asStringSlice(coverMap["urlList"]); len(list) > 0 && list[0] != "" {
			return list[0]
		}
	}

	if len(video) > 0 {
		for _, pair := range [][2]string{
			{"dynamicCover", "urlList"},
			{"dynamic_cover", "url_list"},
		} {
			if list := asStringSlice(asMap(video[pair[0]])[pair[1]]); len(list) > 0 && list[0] != "" {
				return list[0]
			}
		}
	}

	images := asSlice(detail["images"])
	if len(images) == 0 {
		images = asSlice(detail["image_list"])
	}
	if len(images) > 0 {
		if firstImg := asMap(images[0]); len(firstImg) > 0 {
			return pickImageListItemURL(firstImg)
		}
	}
	return ""
}

func extractStatistics(statsMap map[string]any) *contract.Statistics {
	if len(statsMap) == 0 {
		return nil
	}
	out := &contract.Statistics{}

	setCount := func(key string, dst **int64) {
		if v, ok := asInt64(statsMap[key]); ok && v >= 0 {
			*dst = contract.Int64(v)
		}
	}
	setCount("play_count", &out.PlayCount)
	if out.PlayCount == nil {
		setCount("playCount", &out.PlayCount)
	}
	setCount("digg_count", &out.DiggCount)
	if out.DiggCount == nil {
		setCount("diggCount", &out.DiggCount)
	}
	setCount("comment_count", &out.CommentCount)
	if out.CommentCount == nil {
		setCount("commentCount", &out.CommentCount)
	}
	setCount("collect_count", &out.CollectCount)
	if out.CollectCount == nil {
		setCount("collectCount", &out.CollectCount)
	}
	setCount("share_count", &out.ShareCount)
	if out.ShareCount == nil {
		setCount("shareCount", &out.ShareCount)
	}

	// Douyin PC Web (aid=6383) and SSR pages return a masked placeholder `play_count: 0`
	// even when works have positive engagement; omit masked zeroes instead of reporting 0 plays.
	if out.PlayCount != nil && *out.PlayCount == 0 {
		hasPositiveEngagement := (out.DiggCount != nil && *out.DiggCount > 0) ||
			(out.CommentCount != nil && *out.CommentCount > 0) ||
			(out.CollectCount != nil && *out.CollectCount > 0) ||
			(out.ShareCount != nil && *out.ShareCount > 0)
		if hasPositiveEngagement {
			out.PlayCount = nil
		}
	}

	if out.PlayCount == nil && out.DiggCount == nil && out.CommentCount == nil && out.CollectCount == nil && out.ShareCount == nil {
		return nil
	}
	return out
}

func normalizeDouyinTimestamp(ts int64) int64 {
	norm := contract.NormalizeUnixSeconds(ts)
	if norm < 1_000_000_000 || norm > 4_102_444_800 {
		return 0
	}
	return norm
}

func replacePlayWM(rawURL string) string {
	return strings.ReplaceAll(rawURL, "playwm", "play")
}

// ReplacePlayHost rewrites v26-web CDN hosts to v26-luna.douyinvod.com for direct playback compatibility.
func ReplacePlayHost(rawURL string) string {
	idx := strings.Index(rawURL, "://")
	if idx < 0 {
		return rawURL
	}
	rest := rawURL[idx+3:]
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return rawURL[:idx+3] + "v26-luna.douyinvod.com"
	}
	return rawURL[:idx+3] + "v26-luna.douyinvod.com" + rest[slash:]
}

// ToHTTPS upgrades http:// URLs to https:// while preserving empty strings and already-https URLs.
func ToHTTPS(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(rawURL), "http://") {
		return "https://" + rawURL[7:]
	}
	if strings.HasPrefix(rawURL, "//") {
		return "https:" + rawURL
	}
	return rawURL
}

// EnsureVideoMimeType appends `mime_type=video_mp4` to Douyin video CDN URLs without parsing or reordering
// existing signed query parameters, and inserts it cleanly before any `#fragment`.
func EnsureVideoMimeType(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if !hasHTTPPrefix(rawURL) {
		return rawURL
	}

	base := rawURL
	fragment := ""
	if hashIdx := strings.IndexByte(rawURL, '#'); hashIdx >= 0 {
		base = rawURL[:hashIdx]
		fragment = rawURL[hashIdx:]
	}

	qIdx := strings.IndexByte(base, '?')
	if qIdx >= 0 {
		query := base[qIdx+1:]
		for _, pair := range strings.Split(query, "&") {
			if pair == "" {
				continue
			}
			key := pair
			if eq := strings.IndexByte(pair, '='); eq >= 0 {
				key = pair[:eq]
			}
			if decoded, err := url.QueryUnescape(key); err == nil {
				key = decoded
			}
			if key == "mime_type" {
				return rawURL
			}
		}
		if strings.HasSuffix(base, "?") || strings.HasSuffix(base, "&") {
			return base + "mime_type=video_mp4" + fragment
		}
		return base + "&mime_type=video_mp4" + fragment
	}

	return base + "?mime_type=video_mp4" + fragment
}

func hasHTTPPrefix(s string) bool {
	return len(s) >= 8 && (strings.EqualFold(s[:7], "http://") || strings.EqualFold(s[:8], "https://"))
}

func trimExtraQuotesAndPunct(s string) string {
	return strings.Trim(strings.TrimSpace(s), "'\"，。；,.;")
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

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func asSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}

func asStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str := asString(item); str != "" {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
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
	case bool:
		if val {
			return "true"
		}
		return "false"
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
		s := strings.TrimSpace(val)
		if s == "" {
			return 0, false
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i, true
		}
	}
	return 0, false
}

func asInt(v any) (int, bool) {
	n, ok := asInt64(v)
	return int(n), ok
}

func asFloat64(v any) (float64, bool) {
	switch val := v.(type) {
	case json.Number:
		if f, err := val.Float64(); err == nil {
			return f, true
		}
	case float64:
		return val, true
	case int64:
		return float64(val), true
	case int:
		return float64(val), true
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

func firstURLFromNode(v any) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	m := asMap(v)
	if len(m) == 0 {
		return ""
	}
	if list := asStringSlice(m["url_list"]); len(list) > 0 && list[0] != "" {
		return list[0]
	}
	if list := asStringSlice(m["urlList"]); len(list) > 0 && list[0] != "" {
		return list[0]
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func asAppError(err error, target **contract.AppError) bool {
	return errors.As(err, target) && *target != nil
}

func isNotFoundError(err error) bool {
	var appErr *contract.AppError
	return asAppError(err, &appErr) && appErr.Code == contract.CodeNotFound
}
