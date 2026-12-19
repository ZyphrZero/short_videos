// Package xiaohongshu implements the Xiaohongshu (小红书) and RedNote video, lossless original
// image-atlas, Live Photo, and comment-picture parser conforming to Unified Video Parsing JSON Format 3.0.
package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const probeVideoSizeTimeout = 3 * time.Second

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
	var qrAuth *qrAuthCoordinator
	if opts.EnableBrowserAuth || strings.TrimSpace(opts.SessionDir) != "" || opts.browserLauncher != nil {
		sessions = newSessionStore(opts.SessionDir)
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
		_, binErr := DiscoverBrowserBinary("")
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
	if p == nil || p.qrAuth == nil {
		return nil
	}
	return p.qrAuth.Logout()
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
		media         *contract.MediaData
		firstHTML     string
		lastStatus    int
		lastGate      gateKind
		usedBizCookie bool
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
		p.enrichOptionalPostFields(ctx, media, targetURL, capturedXsec, cookieStore, opts)
		media.Normalize()
		return registry.NewMediaResult(media), nil
	}

	// Fallback when direct HTTP hit an overseas/login gate while an authenticated browser session exists (e.g. QR login on rednote.com).
	if p.canRunBrowserCommentPagination() && len(p.resolveAuthenticatedScopesForComments(targetScope, cookieStore)) > 0 {
		maxPages := parseCommentMaxPages(req)
		if !opts.includeComments {
			maxPages = 1
		}
		if pagRes, pagErr := p.fetchPaginatedCommentsViaBrowser(ctx, noteID, targetURL, capturedXsec, cookieStore, maxPages); pagErr == nil && pagRes != nil && len(pagRes.Note) > 0 {
			var parsedNote xhsNote
			if json.Unmarshal(pagRes.Note, &parsedNote) == nil && hasNoteContent(&parsedNote) {
				bOpts := opts
				if bOpts.includeComments && len(bOpts.extraCommentsJSON) == 0 {
					bOpts.commentSourceLabel = "web_session_paginated"
				}
				if recovered := formatNoteMedia(&parsedNote, pagRes.Comments, noteID, targetURL, capturedXsec, inp.detectedURLCount, bOpts); recovered != nil {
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
	if rawAll := strings.TrimSpace(req.Param("comment_all", req.Param("paginate_comments", ""))); rawAll != "" && !parseBoolFlag(rawAll) {
		return
	}
	curStatus, hasStatus := media.Extra["comment_status"].(CommentStatus)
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

	// Bound browser pagination time so we always return parsed media cleanly before outer request timeout.
	pagTimeout := 55 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl) - 2*time.Second
		if rem <= 2*time.Second {
			return
		}
		if rem < pagTimeout {
			pagTimeout = rem
		}
	}
	pagCtx, cancel := context.WithTimeout(ctx, pagTimeout)
	defer cancel()

	maxPages := parseCommentMaxPages(req)
	pagRes, err := p.fetchPaginatedCommentsViaBrowser(pagCtx, noteID, targetURL, xsec, cookieStore, maxPages)
	if err != nil || pagRes == nil || len(pagRes.Comments) == 0 || !pagRes.LoggedIn {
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

	pagOpts := opts
	pagOpts.commentSourceLabel = "web_session_paginated"
	cmtItems, cmtRecords, cmtStatus := extractCommentMediaAndRecords(pagRes.Comments, noteID, len(baseItems), pagOpts)
	if pagRes.RiskBlocked {
		cmtStatus.HasMore = true
	}
	baseItems = append(baseItems, cmtItems...)
	media.Extra["comment_status"] = cmtStatus
	if len(cmtRecords) > 0 {
		media.Extra["comments"] = cmtRecords
	}
	if len(baseItems) > 0 {
		media.Extra["media_items"] = baseItems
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
