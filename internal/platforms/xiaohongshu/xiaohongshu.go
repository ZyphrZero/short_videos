// Package xiaohongshu implements the Xiaohongshu (小红书) and RedNote video, lossless original
// image-atlas, Live Photo, and comment-picture parser conforming to Unified Video Parsing JSON Format 3.0.
package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	probeVideoSizeTimeout = 3 * time.Second
	mobileH5HydrateTimeout = 5 * time.Second
)

// Options configures optional size probing, author redId caching, QR-code Web login,
// restricted session persistence, and logged-in full comment pagination for the Xiaohongshu Parser.
type Options struct {
	Client            *httpx.Client
	ProbeVideoSize    bool
	RedIDCacheTTL     time.Duration
	RedIDCacheMax     int
	EnableBrowserAuth bool
	SessionDir        string
	BrowserBin        string
	BrowserProxy      string // "" / "direct" (default: --no-proxy-server), "system", or explicit proxy URL
	browserLauncher   browserLauncherFunc
}

// Parser parses Xiaohongshu & RedNote video, image-atlas, and Live Photo notes,
// and optionally manages Web QR-code login sessions and logged-in comment pagination.
type Parser struct {
	client   *httpx.Client
	opts     Options
	redCache *redIDCache
	sessions *SessionStore
	qrAuth   *qrAuthCoordinator
}

// New constructs a Xiaohongshu Parser backed by client (or httpx.NewDefaultClient() if nil).
func New(client *httpx.Client) *Parser {
	return NewWithOptions(Options{Client: client})
}

// NewWithOptions constructs a Xiaohongshu Parser with custom runtime options.
func NewWithOptions(opts Options) *Parser {
	c := opts.Client
	if c == nil {
		c = httpx.NewDefaultClient()
	}
	opts.Client = c

	var sessions *SessionStore
	if opts.EnableBrowserAuth || strings.TrimSpace(opts.SessionDir) != "" {
		sessions = newSessionStore(opts.SessionDir)
	}
	var qrAuth *qrAuthCoordinator
	if opts.EnableBrowserAuth {
		qrAuth = newQRAuthCoordinator(opts.BrowserBin, opts.BrowserProxy, sessions, opts.browserLauncher)
	}

	return &Parser{
		client:   c,
		opts:     opts,
		redCache: newRedIDCache(opts.RedIDCacheTTL, opts.RedIDCacheMax),
		sessions: sessions,
		qrAuth:   qrAuth,
	}
}

func (p *Parser) browserLauncher() browserLauncherFunc {
	if p != nil && p.opts.browserLauncher != nil {
		return p.opts.browserLauncher
	}
	if p != nil {
		return newDefaultBrowserLauncher(p.opts.BrowserProxy)
	}
	return newDefaultBrowserLauncher("")
}

func (p *Parser) canRunBrowserCommentPagination() bool {
	if p == nil {
		return false
	}
	if p.opts.browserLauncher != nil {
		return true
	}
	if !p.opts.EnableBrowserAuth && strings.TrimSpace(p.opts.SessionDir) == "" {
		return false
	}
	_, err := DiscoverBrowserBinary(p.opts.BrowserBin)
	return err == nil
}

// Close releases any active QR-login headless browser subprocesses.
func (p *Parser) Close() error {
	if p != nil && p.qrAuth != nil {
		p.qrAuth.Close()
	}
	return nil
}

// CreateLoginQRCode starts a Web QR-code login session via local headless Chrome/Edge CDP.
func (p *Parser) CreateLoginQRCode(ctx context.Context, site string) (*QRCodeCreateResult, error) {
	if p == nil || p.qrAuth == nil {
		return nil, contract.ErrInternal("当前实例未启用小红书扫码登录能力")
	}
	return p.qrAuth.CreateQRCode(ctx, QRCodeCreateOptions{Site: site})
}

// GetLoginQRCodeStatus polls the active QR-code login session and persists credentials upon confirmation.
func (p *Parser) GetLoginQRCodeStatus(ctx context.Context, sessionID string) (*QRCodeStatusResult, error) {
	if p == nil || p.qrAuth == nil {
		return nil, contract.ErrInternal("当前实例未启用小红书扫码登录能力")
	}
	return p.qrAuth.GetQRCodeStatus(ctx, sessionID)
}

// GetLoginQRCodeImage returns raw PNG bytes for an active QR-code login session.
func (p *Parser) GetLoginQRCodeImage(sessionID string) ([]byte, error) {
	if p == nil || p.qrAuth == nil {
		return nil, contract.ErrInternal("当前实例未启用小红书扫码登录能力")
	}
	return p.qrAuth.GetQRCodeImage(sessionID)
}

// GetAuthSessionInfo returns non-sensitive metadata for the current authenticated Web session.
func (p *Parser) GetAuthSessionInfo() AuthSessionInfo {
	if p == nil || p.sessions == nil {
		bin := ""
		if p != nil {
			bin = p.opts.BrowserBin
		}
		_, binErr := DiscoverBrowserBinary(bin)
		return AuthSessionInfo{
			Scopes:           []string{},
			CookieNames:      []string{},
			BrowserAvailable: binErr == nil,
		}
	}
	return p.sessions.Info(p.opts.BrowserBin)
}

// Logout clears both the in-memory Web session and the persisted session file on disk.
func (p *Parser) Logout() error {
	if p == nil {
		return nil
	}
	if p.qrAuth != nil {
		return p.qrAuth.Logout()
	}
	if p.sessions != nil {
		return p.sessions.Clear()
	}
	return nil
}

func (p *Parser) defaultProfileUA() string {
	return httpx.DesktopUA
}

// Info returns Xiaohongshu platform metadata and authoritative shareurl domains.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "xiaohongshu",
		Label:          "小红书",
		Domains:        shareurl.PlatformHosts("xiaohongshu"),
		LegacyPaths:    []string{"/api/xiaohongshu/xhsjx.php"},
		RequiresCookie: false,
		SupportedTypes: []string{contract.MediaTypeVideo, contract.MediaTypeImage, contract.MediaTypeLive},
	}
}

// Parse resolves Xiaohongshu / RedNote share text, short links, bare links, or pre-extracted WebView state
// and returns standardized 3.0 MediaData with zero-guessing iOS/Android `data.extra` metadata.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请输入有效的小红书链接")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	opts := p.parseRequestOptions(req)
	if rawComments := strings.TrimSpace(req.Param("comments_data", "")); rawComments != "" {
		sanitizedComments := sanitizeJSValueToJSON(rawComments)
		if !json.Valid([]byte(sanitizedComments)) {
			return nil, contract.ErrBadRequest("comments_data 格式不正确，请输入有效的评论 JSON 数据")
		}
		opts.includeComments = true
		opts.extraCommentsJSON = json.RawMessage(sanitizedComments)
		opts.commentSourceLabel = "comments_data"
	}

	// Mode A: Client WebView pre-extracted `initial_state` offline parsing (zero note-page network requests,
	// strict URL domain validation + anti-cross-note `expectedNoteID` verification).
	if rawState := strings.TrimSpace(req.Param("initial_state", "")); rawState != "" {
		if opts.commentSourceLabel == "" {
			opts.commentSourceLabel = "client_initial_state"
		}
		return p.parseFromClientInitialState(ctx, req, rawState, opts)
	}

	// Mode B: Online resolution & multi-strategy SSR extraction.
	inp, err := resolveInput(req)
	if err != nil {
		return nil, err
	}

	// Stage 1: Validate domain and expand short links via shareurl.Resolve without ever sending business cookies.
	targetURL, noteID, capturedXsec, anonCookies, err := p.resolveTargetNote(ctx, inp.rawURL)
	if err != nil {
		if isBadShareURLError(err) {
			return nil, contract.WrapError(contract.CodeBadRequest, "请输入有效的小红书链接", err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, contract.WrapError(contract.CodeGatewayTimeout, "小红书链接解析超时", err)
		}
		return nil, contract.WrapError(contract.CodeInternalError, "小红书短链解析失败", err)
	}
	if noteID == "" {
		return nil, contract.ErrBadRequest("链接格式错误，无法提取小红书笔记ID")
	}

	cookieStore := newScopedCookieStore(req, inp.rawURL, targetURL, anonCookies, p.sessions)
	targetScope := shareurl.CredentialScope("xiaohongshu", targetURL)
	hasBizCookie := cookieStore.hasBusinessCookie(targetScope)

	var (
		media               *contract.MediaData
		firstHTML           string
		lastStatus          int
		lastGate            gateKind
		usedBizCookie       bool
		fetchedViaDesktopPC bool
	)

	// Pre-Strategy (Logged-in Web PC Comment Promotion):
	// Short links (`xhslink.com`) often resolve to mobile H5 `/discovery/item/<id>`, which hard-slices SSR
	// comments to 5 items. When the caller has configured a logged-in Web Cookie and requested comments,
	// probe same-TLD PC Web `/explore/<id>` first to obtain PC Web's fuller `noteDetailMap` comment list.
	if hasBizCookie && opts.includeComments && isMobileDiscoveryURL(targetURL) {
		exploreURL := buildExploreURL(targetURL, noteID, capturedXsec)
		expOut, expErr := p.fetchHTML(ctx, exploreURL, httpx.DesktopUA, cookieStore)
		if isBadShareURLError(expErr) {
			return nil, contract.WrapError(contract.CodeBadRequest, "小红书目标链接校验失败", expErr)
		}
		if expErr == nil {
			lastStatus = expOut.status
			lastGate = expOut.gate
			usedBizCookie = expOut.usedBusinessCok
			firstHTML = string(expOut.body)
			if len(expOut.body) > 0 {
				media = extractMediaFromHTMLWithOpts(firstHTML, noteID, targetURL, capturedXsec, inp.detectedURLCount, opts)
				if media != nil {
					fetchedViaDesktopPC = true
				}
			}
			if media == nil && lastGate == gateCaptcha {
				return nil, contract.ErrTooManyRequests("触发小红书风控验证限制，请稍后重试或使用客户端 WebView 验证提取")
			}
			if media == nil && lastGate == gateLogin && usedBizCookie {
				return nil, contract.ErrUnauthorized("小红书登录 Cookie 已失效或受限，请更新 Cookie")
			}
		}
	}

	// Stage 2 (Strategy 1): Fetch targetURL (strictly TLD-scoped credentials).
	// Anonymous `/discovery/item/` routes are mobile-only H5 pages that always bounce Desktop UA to `/login`,
	// so select Android Mobile UA directly on anonymous `/discovery/item/` targets to avoid a wasted redirect.
	primaryUA := httpx.DesktopUA
	if !hasBizCookie && isMobileDiscoveryURL(targetURL) {
		primaryUA = httpx.AndroidUA
	}
	if media == nil {
		firstOut, fetchErr := p.fetchHTML(ctx, targetURL, primaryUA, cookieStore)
		if fetchErr != nil {
			return nil, mapNoteFetchError(fetchErr)
		}
		firstHTML = string(firstOut.body)
		media = extractMediaFromHTMLWithOpts(firstHTML, noteID, targetURL, capturedXsec, inp.detectedURLCount, opts)
		if media != nil && primaryUA == httpx.DesktopUA {
			fetchedViaDesktopPC = true
		}

		lastStatus = firstOut.status
		lastGate = firstOut.gate
		if firstOut.usedBusinessCok {
			usedBizCookie = true
		}
	}

	// Short-circuit immediately on captcha risk-control or expired explicit business cookie!
	if media == nil && lastGate == gateCaptcha {
		return nil, contract.ErrTooManyRequests("触发小红书风控验证限制，请稍后重试或使用客户端 WebView 验证提取")
	}
	if media == nil && lastGate == gateLogin && usedBizCookie {
		return nil, contract.ErrUnauthorized("小红书登录 Cookie 已失效或受限，请更新 Cookie")
	}

	// Strategy 2: Retry with Android Mobile UA (preserving accumulated TLD WAF session cookies and all original
	// targetURL query parameters), including when Desktop UA hit an anonymous `/login` gate without business cookies.
	if media == nil && primaryUA != httpx.AndroidUA && (lastGate == gateNone || (lastGate == gateLogin && !usedBizCookie)) {
		retryOut, retryErr := p.fetchHTML(ctx, targetURL, httpx.AndroidUA, cookieStore)
		if isBadShareURLError(retryErr) {
			return nil, contract.WrapError(contract.CodeBadRequest, "小红书目标链接校验失败", retryErr)
		}
		if retryErr == nil {
			if retryOut.status > 0 {
				lastStatus = retryOut.status
			}
			lastGate = retryOut.gate
			if retryOut.usedBusinessCok {
				usedBizCookie = true
			}
			if len(retryOut.body) > 0 {
				media = extractMediaFromHTMLWithOpts(string(retryOut.body), noteID, targetURL, capturedXsec, inp.detectedURLCount, opts)
			}
		}
	}

	if media == nil && lastGate == gateCaptcha {
		return nil, contract.ErrTooManyRequests("触发小红书风控验证限制，请稍后重试或使用客户端 WebView 验证提取")
	}
	if media == nil && lastGate == gateLogin && usedBizCookie {
		return nil, contract.ErrUnauthorized("小红书登录 Cookie 已失效或受限，请更新 Cookie")
	}

	// Strategy 3: Same-TLD Discovery item fallback carrying paired `xsec_token` + `xsec_source`.
	if media == nil {
		xsec := capturedXsec
		xsec.merge(extractXsecFromURL(targetURL, true))
		xsec.merge(extractXsecFromHTML(firstHTML))
		if xsec.Token != "" {
			discoveryURL := buildDiscoveryURL(targetURL, noteID, xsec)
			apiOut, apiErr := p.fetchHTML(ctx, discoveryURL, httpx.AndroidUA, cookieStore)
			if isBadShareURLError(apiErr) {
				return nil, contract.WrapError(contract.CodeBadRequest, "小红书目标链接校验失败", apiErr)
			}
			if apiErr == nil {
				if apiOut.status > 0 {
					lastStatus = apiOut.status
				}
				if apiOut.gate != gateNone {
					lastGate = apiOut.gate
				}
				if len(apiOut.body) > 0 {
					media = extractMediaFromHTMLWithOpts(string(apiOut.body), noteID, targetURL, xsec, inp.detectedURLCount, opts)
				}
			}
		}
	}

	if media != nil {
		p.enrichPaginatedCommentsIfAuthenticated(ctx, req, media, noteID, targetURL, capturedXsec, cookieStore, opts)
		if fetchedViaDesktopPC {
			p.hydrateFromMobileH5IfNeeded(ctx, media, noteID, targetURL, capturedXsec, firstHTML, cookieStore, opts)
		}
		p.enrichOptionalPostFields(ctx, media, targetURL, capturedXsec, cookieStore, opts)
		media.Normalize()
		return registry.NewMediaResult(media), nil
	}

	// Fallback when direct HTTP hit an overseas/login gate while an authenticated browser session exists (e.g. QR login on rednote.com).
	if p.canRunBrowserCommentPagination() && len(p.resolveAuthenticatedScopesForComments(targetScope, cookieStore)) > 0 {
		maxPages := 0
		maxSubPages := 0
		if opts.includeComments {
			if shouldPaginateComments(req) {
				maxPages = parseCommentMaxPages(req)
				maxSubPages = defaultSubCommentMaxPages
			} else {
				maxPages = 1
				maxSubPages = 0
			}
		}
		if pagCtx, cancel, ok := withCommentPaginationTimeout(ctx); ok {
			pagRes, pagErr := p.fetchPaginatedCommentsViaBrowser(pagCtx, noteID, targetURL, capturedXsec, cookieStore, maxPages, maxSubPages)
			cancel()
			if pagErr == nil && pagRes != nil && len(pagRes.Note) > 0 {
				var parsedNote xhsNote
				if json.Unmarshal(pagRes.Note, &parsedNote) == nil && hasNoteContent(&parsedNote) {
					bOpts := opts
					if bOpts.includeComments && len(bOpts.extraCommentsJSON) == 0 {
						bOpts.commentSourceLabel = "web_session_paginated"
					}
					var cmtRaw json.RawMessage
					if bOpts.includeComments {
						cmtRaw = pagRes.Comments
					}
					if recovered := formatNoteMedia(&parsedNote, cmtRaw, noteID, targetURL, capturedXsec, inp.detectedURLCount, bOpts); recovered != nil {
						if bOpts.includeComments && len(bOpts.extraCommentsJSON) == 0 {
							if reason := resolvePaginatedResultErrorReason(pagRes); reason != "" {
								if st, ok := recovered.Extra["comment_status"].(CommentStatus); ok {
									st.ErrorReason = reason
									st.HasMore = true
									recovered.Extra["comment_status"] = st
								}
							}
						}
						if bOpts.resolveRedID && recovered.Extra["author_red_id"] == nil {
							recovered.Extra["_note_ref"] = &parsedNote
						}
						p.enrichOptionalPostFields(ctx, recovered, targetURL, capturedXsec, cookieStore, bOpts)
						recovered.Normalize()
						return registry.NewMediaResult(recovered), nil
					}
				}
			}
		}
	}

	if lastGate == gateCaptcha || lastStatus == http.StatusTooManyRequests || lastStatus == 461 || lastStatus == 471 {
		return nil, contract.ErrTooManyRequests("小红书请求受限或触发验证拦截，请稍后重试或使用 WebView 提取")
	}
	if lastGate == gateLogin {
		if usedBizCookie {
			return nil, contract.ErrUnauthorized("小红书登录 Cookie 已失效或受限，请更新 Cookie")
		}
		return nil, contract.ErrTooManyRequests("小红书当前笔记需要登录态或触发风控拦截，请配置 Cookie 或使用 WebView 提取")
	}
	if lastStatus >= 500 {
		return nil, contract.ErrInternal("小红书上游服务响应异常")
	}
	return nil, contract.ErrNotFound("解析失败，未找到有效的小红书笔记内容")
}

func (p *Parser) parseFromClientInitialState(
	ctx context.Context,
	req *registry.ParseRequest,
	rawState string,
	opts parseOptions,
) (*registry.ParseResult, error) {
	// Require a verifiable target note ID / URL so callers cannot submit mismatched or cross-platform payloads.
	var expectedNoteID string
	var canonicalURL string
	var xsec xsecPair

	inp, err := resolveInput(req)
	if err != nil {
		return nil, err
	}
	if inp.rawURL != "" {
		parsed, pErr := shareurl.ParseForPlatform(inp.rawURL, "xiaohongshu")
		if pErr != nil {
			return nil, contract.WrapError(contract.CodeBadRequest, "不支持的小红书链接或域名", pErr)
		}
		if !parsed.IsShort {
			canonicalURL = parsed.URL
			expectedNoteID = extractNoteID(parsed.URL)
			xsec.merge(extractXsecFromURL(parsed.URL, true))
		}
	}
	if expectedNoteID == "" && inp.explicitNoteID != "" {
		expectedNoteID = inp.explicitNoteID
	}

	sanitized := rawState
	if extracted, ok := extractStateJSONFromHTML(rawState); ok {
		sanitized = extracted
	} else {
		sanitized = sanitizeJSValueToJSON(rawState)
	}

	note, commentsRaw, embeddedURL := locateNoteAndComments(sanitized, expectedNoteID)
	if note == nil {
		return nil, contract.ErrBadRequest("initial_state 中未找到与目标笔记 ID 匹配的有效数据")
	}

	if embeddedURL != "" {
		parsedEmb, embErr := shareurl.ParseForPlatform(embeddedURL, "xiaohongshu")
		if embErr != nil || parsedEmb.IsShort {
			return nil, contract.ErrBadRequest("initial_state 内嵌链接域名不合法")
		}
		embID := extractNoteID(parsedEmb.URL)
		if embID == "" {
			return nil, contract.ErrBadRequest("initial_state 内嵌链接缺少有效笔记 ID")
		}
		if expectedNoteID != "" && !strings.EqualFold(embID, expectedNoteID) {
			return nil, contract.ErrBadRequest("initial_state 内嵌链接笔记 ID 与请求目标不一致")
		}
		if note.resolvedID() != "" && !strings.EqualFold(note.resolvedID(), embID) {
			return nil, contract.ErrBadRequest("initial_state 笔记 ID 与内嵌链接不一致")
		}
		expectedNoteID = embID
		canonicalURL = parsedEmb.URL
		xsec.merge(extractXsecFromURL(parsedEmb.URL, true))
	}

	if expectedNoteID == "" {
		expectedNoteID = note.resolvedID()
	}
	if expectedNoteID == "" || !reBareNoteID.MatchString(expectedNoteID) {
		return nil, contract.ErrBadRequest("无法确认有效的目标小红书笔记 ID")
	}
	if note.resolvedID() != "" && !strings.EqualFold(note.resolvedID(), expectedNoteID) {
		return nil, contract.ErrBadRequest("initial_state 笔记 ID 与请求目标不一致")
	}
	if canonicalURL == "" {
		canonicalURL = "https://www.xiaohongshu.com/explore/" + expectedNoteID
	}
	canonicalURL = ensureXsecParams(canonicalURL, xsec)

	media := formatNoteMedia(note, commentsRaw, expectedNoteID, canonicalURL, xsec, inp.detectedURLCount, opts)
	if media == nil {
		return nil, contract.ErrNotFound("解析失败，initial_state 中未包含有效媒体资源")
	}

	cookieStore := newScopedCookieStore(req, canonicalURL, canonicalURL, nil, p.sessions)
	if opts.resolveRedID && media.Extra["author_red_id"] == nil {
		if redID, st := p.resolveAuthorRedID(ctx, note, canonicalURL, xsec, cookieStore); redID != "" {
			media.Extra["author_red_id"] = redID
			media.Extra["author_red_id_status"] = st
		} else {
			media.Extra["author_red_id_status"] = st
		}
	}
	if opts.probeSize && media.Type == contract.MediaTypeVideo && media.URL != "" && media.Size <= 0 {
		p.probeAndFillPrimaryVideoSize(ctx, media, canonicalURL)
	}

	media.Normalize()
	return registry.NewMediaResult(media), nil
}

func extractMediaFromHTMLWithOpts(
	html, expectedNoteID, canonicalURL string,
	xsec xsecPair,
	detectedURLCount int,
	opts parseOptions,
) *contract.MediaData {
	sanitized, ok := extractStateJSONFromHTML(html)
	if !ok {
		return nil
	}
	note, commentsRaw, _ := locateNoteAndComments(sanitized, expectedNoteID)
	if note == nil {
		return nil
	}
	media := formatNoteMedia(note, commentsRaw, expectedNoteID, canonicalURL, xsec, detectedURLCount, opts)
	if media != nil && opts.resolveRedID && media.Extra["author_red_id"] == nil {
		// Stash note pointer temporarily for post-stage author redId resolution, stripped before return.
		media.Extra["_note_ref"] = note
	}
	return media
}

func (p *Parser) enrichOptionalPostFields(
	ctx context.Context,
	media *contract.MediaData,
	canonicalURL string,
	xsec xsecPair,
	cookieStore *scopedCookieStore,
	opts parseOptions,
) {
	if media == nil {
		return
	}
	var noteRef *xhsNote
	if rawRef, exists := media.Extra["_note_ref"]; exists {
		noteRef, _ = rawRef.(*xhsNote)
		delete(media.Extra, "_note_ref")
	}

	if opts.resolveRedID && media.Extra["author_red_id"] == nil && noteRef != nil {
		if redID, st := p.resolveAuthorRedID(ctx, noteRef, canonicalURL, xsec, cookieStore); redID != "" {
			media.Extra["author_red_id"] = redID
			media.Extra["author_red_id_status"] = st
		} else {
			media.Extra["author_red_id_status"] = st
		}
	}

	if opts.probeSize && media.Type == contract.MediaTypeVideo && media.URL != "" && media.Size <= 0 {
		p.probeAndFillPrimaryVideoSize(ctx, media, canonicalURL)
	}
}

func shouldPaginateComments(req *registry.ParseRequest) bool {
	if req == nil {
		return true
	}
	if rawAll := strings.TrimSpace(req.Param("comment_all", req.Param("paginate_comments", ""))); rawAll != "" {
		return parseBoolFlag(rawAll)
	}
	return true
}

func withCommentPaginationTimeout(ctx context.Context) (context.Context, context.CancelFunc, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	pagTimeout := commentBrowserTimeout
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl) - 2*time.Second
		if rem <= 2*time.Second {
			return nil, nil, false
		}
		if rem < pagTimeout {
			pagTimeout = rem
		}
	}
	pagCtx, cancel := context.WithTimeout(ctx, pagTimeout)
	return pagCtx, cancel, true
}

func resolvePaginatedResultErrorReason(res *paginatedBrowserCommentsResult) string {
	if res == nil {
		return ""
	}
	switch strings.TrimSpace(res.ErrorReason) {
	case "timeout", "captcha_required", "network_restricted", "login_required", "browser_error", "invalid_response":
		return strings.TrimSpace(res.ErrorReason)
	}
	if res.NetRisk {
		return "network_restricted"
	}
	if res.RiskBlocked {
		return "captcha_required"
	}
	if res.LoginRequired || !res.LoggedIn {
		return "login_required"
	}
	if res.TruncatedByBudget {
		return "timeout"
	}
	if strings.TrimSpace(res.FetchError) != "" {
		return "browser_error"
	}
	return ""
}

func classifyPaginationGoError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	var synErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &synErr) || errors.As(err, &typeErr) {
		return "invalid_response"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "300012") {
		return "network_restricted"
	}
	if strings.Contains(msg, "empty pagination") || strings.Contains(msg, "empty comments") {
		return "invalid_response"
	}
	return "browser_error"
}

func (p *Parser) enrichPaginatedCommentsIfAuthenticated(
	ctx context.Context,
	req *registry.ParseRequest,
	media *contract.MediaData,
	noteID string,
	targetURL string,
	xsec xsecPair,
	cookieStore *scopedCookieStore,
	opts parseOptions,
) {
	if media == nil || !opts.includeComments || len(opts.extraCommentsJSON) > 0 {
		return
	}
	if !shouldPaginateComments(req) {
		return
	}
	curStatus, hasStatus := media.Extra["comment_status"].(CommentStatus)
	curRecords, _ := media.Extra["comments"].([]CommentItem)
	if hasStatus && curStatus.Loaded && !curStatus.HasMore {
		return
	}
	if !p.canRunBrowserCommentPagination() {
		return
	}
	targetScope := shareurl.CredentialScope("xiaohongshu", targetURL)
	if len(p.resolveAuthenticatedScopesForComments(targetScope, cookieStore)) == 0 {
		return
	}

	applyPaginationErrorStatus := func(reason string) {
		if reason == "" {
			return
		}
		if hasStatus && curStatus.Loaded {
			st := curStatus
			st.HasMore = true
			st.ErrorReason = reason
			media.Extra["comment_status"] = st
			return
		}
		media.Extra["comment_status"] = CommentStatus{
			Requested:   true,
			Loaded:      false,
			HasMore:     true,
			Source:      "web_session_paginated",
			ErrorReason: reason,
		}
	}

	// Bound browser pagination time so we always return parsed media cleanly before outer request timeout.
	pagCtx, cancel, ok := withCommentPaginationTimeout(ctx)
	if !ok {
		applyPaginationErrorStatus("timeout")
		return
	}
	defer cancel()

	maxPages := parseCommentMaxPages(req)
	pagRes, err := p.fetchPaginatedCommentsViaBrowser(pagCtx, noteID, targetURL, xsec, cookieStore, maxPages, defaultSubCommentMaxPages)
	if err != nil || pagRes == nil {
		applyPaginationErrorStatus(classifyPaginationGoError(err))
		return
	}

	pagReason := resolvePaginatedResultErrorReason(pagRes)

	// Decode `pagRes.Comments` BEFORE mutating existing `media_items` / `comments` so `null`, `{}`,
	// `firstRequestFinish:false`, or failed browser states NEVER wipe out valid SSR comments!
	baseCount := 0
	if existing, ok := media.Extra["media_items"].([]UnifiedMediaItem); ok {
		for _, it := range existing {
			if !strings.HasPrefix(it.Kind, "comment_") {
				baseCount++
			}
		}
	}

	pagOpts := opts
	pagOpts.commentSourceLabel = "web_session_paginated"
	cmtItems, cmtRecords, cmtStatus := extractCommentMediaAndRecords(pagRes.Comments, noteID, baseCount, pagOpts)

	if !pagRes.LoggedIn && (!cmtStatus.Loaded || len(cmtRecords) == 0) {
		applyPaginationErrorStatus(firstNonEmpty(pagReason, "login_required"))
		return
	}
	if !cmtStatus.Loaded {
		applyPaginationErrorStatus(firstNonEmpty(pagReason, cmtStatus.ErrorReason, "invalid_response"))
		return
	}
	if len(cmtRecords) == 0 && len(curRecords) > 0 && pagReason != "" {
		applyPaginationErrorStatus(pagReason)
		return
	}

	// Retain main note items and replace partial SSR comment media items with full paginated comment media items.
	var baseItems []UnifiedMediaItem
	if existing, ok := media.Extra["media_items"].([]UnifiedMediaItem); ok {
		for _, it := range existing {
			if strings.HasPrefix(it.Kind, "comment_") {
				continue
			}
			it.Index = len(baseItems)
			baseItems = append(baseItems, it)
		}
	}

	if pagReason != "" {
		cmtStatus.ErrorReason = pagReason
		cmtStatus.HasMore = true
	} else if cmtStatus.ErrorReason != "" {
		cmtStatus.HasMore = true
	}
	baseItems = append(baseItems, cmtItems...)
	media.Extra["comment_status"] = cmtStatus
	if len(cmtRecords) > 0 {
		media.Extra["comments"] = cmtRecords
	} else {
		delete(media.Extra, "comments")
	}
	if len(baseItems) > 0 {
		media.Extra["media_items"] = baseItems
	}
}

func hasZeroedLivePhotoMetadata(media *contract.MediaData) bool {
	if media == nil || media.Extra == nil {
		return false
	}
	items, ok := media.Extra["media_items"].([]UnifiedMediaItem)
	if !ok {
		return false
	}
	for _, it := range items {
		if it.Kind != "live_photo" {
			continue
		}
		for _, vc := range it.VideoCandidates {
			if vc.Width == 0 && vc.Height == 0 && vc.BitRate == 0 && vc.DurationMS == 0 {
				return true
			}
		}
	}
	return false
}

// hydrateFromMobileH5IfNeeded performs a safe, best-effort Mobile H5 `/discovery/item/<noteID>` SSR fetch
// when a Desktop/PC `/explore/` parse returned either (a) zeroed Live Photo stream technical metadata
// or (b) empty/unloaded SSR comments while `include_comments` was requested (e.g. `comment_all=0` or CDP unavailable/failed).
// Any 404, gate, timeout, or network error is gracefully ignored so offline unit tests and fast paths never break.
func (p *Parser) hydrateFromMobileH5IfNeeded(
	ctx context.Context,
	media *contract.MediaData,
	noteID string,
	targetURL string,
	capturedXsec xsecPair,
	firstHTML string,
	cookieStore *scopedCookieStore,
	opts parseOptions,
) {
	if p == nil || media == nil || noteID == "" {
		return
	}

	needsLiveMeta := hasZeroedLivePhotoMetadata(media)
	needsH5Comments := false
	if opts.includeComments && len(opts.extraCommentsJSON) == 0 {
		curStatus, hasStatus := media.Extra["comment_status"].(CommentStatus)
		curRecords, _ := media.Extra["comments"].([]CommentItem)
		if !hasStatus || !curStatus.Loaded ||
			(len(curRecords) == 0 && curStatus.Source == "ssr_initial_state" && curStatus.HasMore) ||
			(len(curRecords) == 0 && curStatus.ErrorReason != "") {
			needsH5Comments = true
		}
	}
	if !needsLiveMeta && !needsH5Comments {
		return
	}

	effXsec := capturedXsec
	effXsec.merge(extractXsecFromURL(targetURL, true))
	effXsec.merge(extractXsecFromHTML(firstHTML))
	if tok, ok := media.Extra["xsec_token"].(string); ok && strings.TrimSpace(tok) != "" && effXsec.Token == "" {
		effXsec.Token = strings.TrimSpace(tok)
	}
	if src, ok := media.Extra["xsec_source"].(string); ok && strings.TrimSpace(src) != "" && effXsec.Source == "" {
		effXsec.Source = strings.TrimSpace(src)
	}

	h5URL := buildDiscoveryURL(targetURL, noteID, effXsec)
	if isMobileDiscoveryURL(targetURL) {
		h5URL = ensureXsecParams(targetURL, effXsec)
	}

	dur := mobileH5HydrateTimeout
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl) - 500*time.Millisecond
		if rem <= 500*time.Millisecond {
			return
		}
		if rem < dur {
			dur = rem
		}
	}
	h5Ctx, cancel := context.WithTimeout(ctx, dur)
	defer cancel()

	tryHydrateOnce := func(cs *scopedCookieStore) (gotStatus int, gotGate gateKind, gotErr error, hydratedComments bool) {
		h5Out, err := p.fetchHTML(h5Ctx, h5URL, httpx.AndroidUA, cs)
		if err != nil {
			return 0, gateNone, err, false
		}
		if h5Out.gate != gateNone || h5Out.status < 200 || h5Out.status >= 300 || len(h5Out.body) == 0 {
			return h5Out.status, h5Out.gate, nil, false
		}
		sanitized, ok := extractStateJSONFromHTML(string(h5Out.body))
		if !ok {
			return h5Out.status, h5Out.gate, nil, false
		}
		h5Note, h5CommentsRaw, _ := locateNoteAndComments(sanitized, noteID)

		if needsLiveMeta && h5Note != nil {
			hydrateLivePhotoMetadataFromH5Note(media, h5Note, opts)
		}

		if needsH5Comments && len(h5CommentsRaw) > 0 {
			var baseItems []UnifiedMediaItem
			if existing, ok := media.Extra["media_items"].([]UnifiedMediaItem); ok {
				for _, it := range existing {
					if strings.HasPrefix(it.Kind, "comment_") {
						continue
					}
					it.Index = len(baseItems)
					baseItems = append(baseItems, it)
				}
			}
			h5Opts := opts
			h5Opts.commentSourceLabel = "ssr_initial_state"
			h5Items, h5Records, h5Status := extractCommentMediaAndRecords(h5CommentsRaw, noteID, len(baseItems), h5Opts)
			if h5Status.Loaded && (len(h5Records) > 0 || !h5Status.HasMore) {
				if prevStatus, ok := media.Extra["comment_status"].(CommentStatus); ok && prevStatus.ErrorReason != "" {
					h5Status.ErrorReason = prevStatus.ErrorReason
					h5Status.HasMore = true
				}
				baseItems = append(baseItems, h5Items...)
				media.Extra["comment_status"] = h5Status
				if len(h5Records) > 0 {
					media.Extra["comments"] = h5Records
				}
				if len(baseItems) > 0 {
					media.Extra["media_items"] = baseItems
				}
				hydratedComments = true
			}
		}
		return h5Out.status, h5Out.gate, nil, hydratedComments
	}

	st, gate, err, hydratedComments := tryHydrateOnce(cookieStore)
	if err != nil || gate == gateCaptcha || st == http.StatusNotFound || st >= 500 {
		return
	}

	// If upstream still returned PC desktop template or login-bounced when business cookies were sent on
	// `/discovery/item/`, retry once anonymously with Mobile UA (zero business cookies) to obtain H5 SSR.
	stillNeedsLive := needsLiveMeta && hasZeroedLivePhotoMetadata(media)
	stillNeedsComments := needsH5Comments && !hydratedComments
	if (stillNeedsLive || stillNeedsComments) && cookieStore.hasBusinessCookie(shareurl.CredentialScope("xiaohongshu", h5URL)) {
		anonStore := &scopedCookieStore{buckets: map[string]*scopeCookieBucket{}}
		_, _, _, _ = tryHydrateOnce(anonStore)
	}
}

func normalizedStreamURLPath(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(u.Path))
}

func hydrateLivePhotoMetadataFromH5Note(media *contract.MediaData, h5Note *xhsNote, opts parseOptions) {
	if media == nil || h5Note == nil || media.Extra == nil {
		return
	}
	items, ok := media.Extra["media_items"].([]UnifiedMediaItem)
	if !ok || len(items) == 0 {
		return
	}

	rawH5Images := h5Note.resolvedImages()
	if len(rawH5Images) == 0 {
		return
	}

	type h5LiveEntry struct {
		token   string
		streams []StreamCandidate
	}
	var h5LiveList []h5LiveEntry
	byToken := make(map[string][]StreamCandidate)
	byStreamURL := make(map[string][]StreamCandidate)
	byStreamPath := make(map[string][]StreamCandidate)

	for _, img := range rawH5Images {
		streams := collectLivePhotoStreams(img, opts)
		if len(streams) == 0 {
			continue
		}
		ri := buildResolvedImage(img, opts.imageFormat)
		h5LiveList = append(h5LiveList, h5LiveEntry{token: ri.token, streams: streams})
		if ri.token != "" {
			byToken[ri.token] = streams
		}
		for _, s := range streams {
			if s.URL != "" {
				byStreamURL[s.URL] = streams
				if p := normalizedStreamURLPath(s.URL); p != "" {
					byStreamPath[p] = streams
				}
			}
		}
	}
	if len(h5LiveList) == 0 {
		return
	}

	totalPCLive := 0
	for _, it := range items {
		if it.Kind == "live_photo" {
			totalPCLive++
		}
	}

	mergeCandidateMetadata := func(dst *StreamCandidate, src StreamCandidate) {
		if dst.Width == 0 && src.Width > 0 {
			dst.Width = src.Width
		}
		if dst.Height == 0 && src.Height > 0 {
			dst.Height = src.Height
		}
		if dst.BitRate == 0 && src.BitRate > 0 {
			dst.BitRate = src.BitRate
		}
		if dst.AudioBitRate == 0 && src.AudioBitRate > 0 {
			dst.AudioBitRate = src.AudioBitRate
		}
		if dst.Size == 0 && src.Size > 0 {
			dst.Size = src.Size
			dst.SizeLabel = firstNonEmpty(src.SizeLabel, contract.FormatSize(src.Size))
		}
		if dst.DurationMS == 0 && src.DurationMS > 0 {
			dst.DurationMS = src.DurationMS
		}
		if dst.FPS == 0 && src.FPS > 0 {
			dst.FPS = src.FPS
		}
		if dst.EstimatedFrames == 0 && src.EstimatedFrames > 0 {
			dst.EstimatedFrames = src.EstimatedFrames
		}
		if dst.Rotate == nil && src.Rotate != nil {
			v := *src.Rotate
			dst.Rotate = &v
		}
		if dst.AudioChannels == nil && src.AudioChannels != nil {
			v := *src.AudioChannels
			dst.AudioChannels = &v
		}
		if dst.HDRType == nil && src.HDRType != nil {
			v := *src.HDRType
			dst.HDRType = &v
		}
		if dst.StreamType == 0 && src.StreamType != 0 {
			dst.StreamType = src.StreamType
		}
		if dst.StreamDesc == "" && src.StreamDesc != "" {
			dst.StreamDesc = src.StreamDesc
		}
		if dst.Codec == "" && src.Codec != "" {
			dst.Codec = src.Codec
		}
		if dst.Format == "" && src.Format != "" {
			dst.Format = src.Format
		}
		if dst.Quality == "" && src.Quality != "" {
			dst.Quality = src.Quality
		}
		if dst.QualityType == 0 && src.QualityType != 0 {
			dst.QualityType = src.QualityType
		}
		for _, bu := range src.BackupURLs {
			if bu != "" && bu != dst.URL && !slices.Contains(dst.BackupURLs, bu) {
				dst.BackupURLs = append(dst.BackupURLs, bu)
			}
		}
		dst.Watermarked = isWatermarkedStream(dst.StreamType, dst.StreamDesc, dst.URL) || src.Watermarked
	}

	liveIdx := 0
	allLiveWatermarked := true
	updatedAny := false
	for i := range items {
		if items[i].Kind != "live_photo" {
			continue
		}
		var h5Streams []StreamCandidate
		if items[i].FileID != "" {
			h5Streams = byToken[items[i].FileID]
		}
		if len(h5Streams) == 0 {
			for _, vc := range items[i].VideoCandidates {
				if m, ok := byStreamURL[vc.URL]; ok {
					h5Streams = m
					break
				}
				if p := normalizedStreamURLPath(vc.URL); p != "" {
					if m, ok := byStreamPath[p]; ok {
						h5Streams = m
						break
					}
				}
			}
		}
		if len(h5Streams) == 0 && totalPCLive == len(h5LiveList) && liveIdx < len(h5LiveList) {
			h5Streams = h5LiveList[liveIdx].streams
		}

		if len(h5Streams) > 0 {
			matchedH5 := make([]bool, len(h5Streams))
			for j := range items[i].VideoCandidates {
				pc := &items[i].VideoCandidates[j]
				pcPath := normalizedStreamURLPath(pc.URL)
				bestK := -1
				for k, h5c := range h5Streams {
					if h5c.URL == pc.URL {
						bestK = k
						break
					}
					if bestK < 0 && pcPath != "" && normalizedStreamURLPath(h5c.URL) == pcPath {
						bestK = k
					}
				}
				if bestK < 0 && len(items[i].VideoCandidates) == 1 && len(h5Streams) == 1 {
					bestK = 0
				}
				if bestK >= 0 {
					matchedH5[bestK] = true
					mergeCandidateMetadata(pc, h5Streams[bestK])
					updatedAny = true
				}
			}
			for k, h5c := range h5Streams {
				if matchedH5[k] {
					continue
				}
				dup := false
				h5Path := normalizedStreamURLPath(h5c.URL)
				for _, existing := range items[i].VideoCandidates {
					if existing.URL == h5c.URL || (h5Path != "" && normalizedStreamURLPath(existing.URL) == h5Path) {
						dup = true
						break
					}
				}
				if !dup {
					items[i].VideoCandidates = append(items[i].VideoCandidates, h5c)
					updatedAny = true
				}
			}
			sortStreamCandidates(items[i].VideoCandidates, opts, true)
			if liveIdx < len(media.LivePhoto) && len(items[i].VideoCandidates) > 0 {
				media.LivePhoto[liveIdx].Video = items[i].VideoCandidates[0].URL
			}
		}

		if len(items[i].VideoCandidates) > 0 && !items[i].VideoCandidates[0].Watermarked {
			allLiveWatermarked = false
		}
		liveIdx++
	}

	if updatedAny {
		media.Extra["media_items"] = items
		if media.Type == contract.MediaTypeLive && liveIdx > 0 {
			if allLiveWatermarked {
				media.Extra["has_watermarked_fallback_only"] = true
			} else {
				delete(media.Extra, "has_watermarked_fallback_only")
			}
		}
	}
}

func parseCommentMaxPages(req *registry.ParseRequest) int {
	if req == nil {
		return defaultCommentMaxPages
	}
	if raw := strings.TrimSpace(req.Param("comment_max_pages", "")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > maxAllowedCommentMaxPages {
				return maxAllowedCommentMaxPages
			}
			return n
		}
	}
	return defaultCommentMaxPages
}

func (p *Parser) probeAndFillPrimaryVideoSize(ctx context.Context, media *contract.MediaData, canonicalURL string) {
	probeCtx, cancel := context.WithTimeout(ctx, probeVideoSizeTimeout)
	defer cancel()

	referer := "https://" + canonicalWebHostForURL(canonicalURL) + "/"
	sz, err := p.client.ProbeContentLength(probeCtx, media.URL, map[string]string{
		"User-Agent": httpx.DesktopUA,
		"Referer":    referer,
	})
	if err != nil || sz <= 0 {
		return
	}
	media.Size = sz
	media.SizeLabel = contract.FormatSize(sz)

	if items, ok := media.Extra["media_items"].([]UnifiedMediaItem); ok {
		for i := range items {
			for j := range items[i].VideoCandidates {
				if items[i].VideoCandidates[j].URL == media.URL && items[i].VideoCandidates[j].Size <= 0 {
					items[i].VideoCandidates[j].Size = sz
					items[i].VideoCandidates[j].SizeLabel = media.SizeLabel
				}
			}
		}
	}
	for i := range media.VideoBackup {
		if media.VideoBackup[i].URL == media.URL && media.VideoBackup[i].Size <= 0 {
			media.VideoBackup[i].Size = sz
			media.VideoBackup[i].Normalize()
		}
	}
}

func (p *Parser) parseRequestOptions(req *registry.ParseRequest) parseOptions {
	if req == nil {
		return parseOptions{
			quality:     "original",
			codec:       "auto",
			imageFormat: "jpg",
			probeSize:   p.opts.ProbeVideoSize,
		}
	}
	qual := firstNonEmpty(req.Quality, req.Param("quality", ""), "original")
	codec := firstNonEmpty(req.Param("codec", ""), req.Param("codec_pref", ""), "auto")
	imgFmt := normalizeImageFormat(firstNonEmpty(req.Param("image_format", ""), req.Param("format", "")))
	incCmt := parseBoolFlag(req.Param("include_comments", ""))
	resRed := parseBoolFlag(req.Param("resolve_red_id", ""))
	probe := p.opts.ProbeVideoSize
	if rawProbe := req.Param("probe_size", ""); rawProbe != "" {
		probe = parseBoolFlag(rawProbe)
	}
	return parseOptions{
		quality:         qual,
		codec:           codec,
		imageFormat:     imgFmt,
		includeComments: incCmt,
		resolveRedID:    resRed,
		probeSize:       probe,
	}
}

func parseBoolFlag(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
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

func mapNoteFetchError(err error) error {
	if isBadShareURLError(err) || errors.Is(err, httpx.ErrMultipleLocations) || errors.Is(err, httpx.ErrTooManyRedirects) {
		return contract.WrapError(contract.CodeBadRequest, "小红书目标链接校验失败", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return contract.WrapError(contract.CodeGatewayTimeout, "小红书请求超时", err)
	}
	return contract.WrapError(contract.CodeInternalError, "小红书页面请求失败", err)
}
