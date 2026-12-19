// Package doubao implements the unified Doubao AI conversation and video share parser
// using the watermark-free fplay + qAAB decryption pipeline and original-artwork scoring.
package doubao

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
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
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	defaultBaseURL       = "https://www.doubao.com"
	defaultVideoModelURL = "https://api-normal.doubao.com/alice/resource/get_video_model"

	maxScanDepth         = 24
	streamProbeMaxBytes  = 512 << 10 // Strict 512 KiB bound when scanning MP4 metadata for vid:v...
	defaultTtwidCacheTTL = 30 * time.Minute
)

var (
	bareShareIDRe     = regexp.MustCompile(`^[A-Za-z0-9_-]{6,128}$`)
	validShareIDRe    = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	threadPathRe      = regexp.MustCompile(`(?i)^/(?:thread|share)/([^/?#]+)/?$`)
	vidTokenRe        = regexp.MustCompile(`(?i)^v[0-9a-z]{10,}$`)
	jsonVidScanRe     = regexp.MustCompile(`(?i)"(?:vid|video_id)"\s*:\s*"(v[0-9a-z]{10,})"`)
	akaDeliveryURLRe  = regexp.MustCompile(`(?i)https://aka\.doubaocdn\.com/s/[A-Za-z0-9_-]+`)
	streamVidPrimary  = regexp.MustCompile(`(?i)vid:(v[0-9a-z]+)`)
	streamVidFallback = regexp.MustCompile(`vid:([A-Za-z0-9]{16,})`)
	fileBlockMP4Re    = regexp.MustCompile(`(?s)"file_block"\s*:\s*\{.{0,600}?\}`)
	fileBlockTypeMP4  = regexp.MustCompile(`"type"\s*:\s*"mp4"`)
	fileBlockURIRe    = regexp.MustCompile(`"uri"\s*:\s*"([^"]+)"`)
	tosVideoURIRe     = regexp.MustCompile(`tos-cn-v-[A-Za-z0-9_./-]+`)
	ttwidHTMLRe       = regexp.MustCompile(`"ttwid"\s*:\s*"([^"]+)"`)
	keySeedQueryRe    = regexp.MustCompile(`(?i)(?:^|[?&])key_seed=([^&"'<>\s]+)`)
	keySeedJSONRe     = regexp.MustCompile(`(?i)["']key_seed["']\s*:\s*["']([^"']+)`)
	httpURLScanRe     = regexp.MustCompile(`(?i)https?://[^\s"'<>\]]+`)
	expiredMsgRe      = regexp.MustCompile(`(?:分享|链接).*(?:失效|过期|不存在|已删除)|(?:失效|过期).*(?:分享|链接)`)
)

// Options configures endpoints and cache TTL for the Doubao parser.
type Options struct {
	Client        *httpx.Client
	BaseURL       string
	VideoModelURL string
	TtwidTTL      time.Duration
}

// Parser implements registry.Parser for Doubao AI conversation and video shares.
type Parser struct {
	client        *httpx.Client
	baseURL       string
	videoModelURL string
	ttwidTTL      time.Duration

	ttwidMu      sync.Mutex
	cachedTtwid  string
	ttwidExpires time.Time
}

// New constructs a Doubao Parser using client (or httpx.NewDefaultClient when nil).
func New(client *httpx.Client) *Parser {
	return NewWithOptions(Options{Client: client})
}

// NewWithOptions constructs a Doubao Parser with custom options.
func NewWithOptions(opts Options) *Parser {
	c := opts.Client
	if c == nil {
		c = httpx.NewDefaultClient()
	}
	base := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if base == "" {
		base = defaultBaseURL
	}
	vmURL := strings.TrimSpace(opts.VideoModelURL)
	if vmURL == "" {
		vmURL = defaultVideoModelURL
	}
	ttl := opts.TtwidTTL
	if ttl <= 0 {
		ttl = defaultTtwidCacheTTL
	}
	return &Parser{
		client:        c,
		baseURL:       base,
		videoModelURL: vmURL,
		ttwidTTL:      ttl,
	}
}

// Info returns platform registration metadata for Doubao AI.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "doubao",
		Label:          "豆包 AI",
		Domains:        shareurl.PlatformHosts("doubao"),
		LegacyPaths:    []string{"/api/doubao/api.php", "/api/doubao/video/api.php", "/api/doubao/duihua/duihua.php"},
		RequiresCookie: false,
		SupportedTypes: []string{
			contract.MediaTypeVideo,
			contract.MediaTypeImage,
		},
	}
}

type fallbackCandidate struct {
	fallbackAPI string
	keySeed     string
}

type shareContext struct {
	shareInfo     map[string]any
	creations     []map[string]any
	images        []string
	videoIDs      []string
	fallbackAPIs  []fallbackCandidate
	videoModels   []map[string]any
	deliveryURLs  []string
	fileBlockURIs []string

	title      string
	author     contract.Author
	createTime int64
	shareID    string
	cover      string
	duration   *float64
	size       int64
}

func (sc *shareContext) addUniqueVideoID(v string) {
	v = strings.TrimSpace(v)
	if v == "" || !vidTokenRe.MatchString(v) {
		return
	}
	for _, existing := range sc.videoIDs {
		if existing == v {
			return
		}
	}
	sc.videoIDs = append(sc.videoIDs, v)
}

func (sc *shareContext) addUniqueDeliveryURL(u string) {
	u = strings.TrimSpace(u)
	if u == "" {
		return
	}
	for _, existing := range sc.deliveryURLs {
		if existing == u {
			return
		}
	}
	sc.deliveryURLs = append(sc.deliveryURLs, u)
}

func (sc *shareContext) addUniqueFileBlockURI(u string) {
	u = strings.TrimSpace(u)
	if u == "" {
		return
	}
	for _, existing := range sc.fileBlockURIs {
		if existing == u {
			return
		}
	}
	sc.fileBlockURIs = append(sc.fileBlockURIs, u)
}

func (sc *shareContext) addFallbackAPI(apiURL, keySeed string) {
	apiURL = strings.TrimSpace(apiURL)
	if !hasHTTPPrefix(apiURL) {
		return
	}
	for i := range sc.fallbackAPIs {
		if sc.fallbackAPIs[i].fallbackAPI == apiURL {
			if sc.fallbackAPIs[i].keySeed == "" && keySeed != "" {
				sc.fallbackAPIs[i].keySeed = keySeed
			}
			return
		}
	}
	sc.fallbackAPIs = append(sc.fallbackAPIs, fallbackCandidate{
		fallbackAPI: apiURL,
		keySeed:     strings.TrimSpace(keySeed),
	})
}

// Parse resolves a Doubao conversation share, direct video share, or bare share_id into a 3.0 MediaData response.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请提供url参数")
	}

	cookie := resolveCookie(req)
	tokenSupplement := resolveTokenSupplement(req)
	mode := strings.ToLower(strings.TrimSpace(firstNonEmpty(req.Mode, req.Param("mode", ""))))

	targetURL, isUserURL, err := p.resolveInputToURL(ctx, req)
	if err != nil {
		return nil, err
	}

	resolvedURL := targetURL
	if isUserURL {
		resolvedURL, err = p.resolveShortURL(ctx, targetURL)
		if err != nil {
			return nil, err
		}
	}

	shareID, videoID, threadToken := parseShareURL(resolvedURL)
	if shareID == "" {
		shareID = firstNonEmpty(req.Param("share_id", ""), strings.TrimSpace(req.ID))
	}
	if videoID == "" {
		videoID = firstNonEmpty(req.Param("video_id", ""), req.Param("vid", ""))
	}
	if threadToken != "" {
		shareID = threadToken
	}

	sc := &shareContext{
		shareID: shareID,
	}

	var shareData map[string]any
	shouldFetchShare := shareID != "" && !(videoID != "" && isAllDigits(shareID))
	if shouldFetchShare {
		data, expired, ok := p.fetchConversationShare(ctx, shareID, resolvedURL)
		if ok {
			shareData = data
		} else if expired {
			return nil, contract.ErrNotFound("豆包分享链接已失效")
		}
	}

	if shareData == nil && (threadToken != "" || (videoID == "" && isDoubaoURL(resolvedURL))) {
		shareData = p.fetchThreadPageData(ctx, resolvedURL, cookie)
	}

	if len(shareData) > 0 {
		p.extractFromShareData(ctx, shareData, resolvedURL, cookie, sc)
	}

	if videoID == "" && len(sc.videoIDs) > 0 {
		videoID = sc.videoIDs[0]
	}

	if videoID == "" && len(shareData) > 0 {
		videoID = p.recoverVideoIDFromContext(ctx, sc, resolvedURL, cookie)
	}
	if videoID == "" && len(shareData) > 0 {
		videoID = p.recoverGenVideoFromShareData(ctx, shareData, resolvedURL, cookie)
	}
	if videoID == "" && len(shareData) > 0 {
		videoID = p.recoverShareDataVideoID(ctx, shareData, resolvedURL)
	}
	if videoID == "" && threadToken != "" && (len(shareData) == 0 || len(sc.images) == 0 || hasPotentialVideoHint(shareData, sc)) {
		videoID = p.recoverThreadVideoID(ctx, resolvedURL)
	}

	// Direct video-sharing links fetch title/author/cover/duration metadata only (never watermarked playback URLs).
	if videoID != "" && shareData == nil && shareID != "" {
		if infoData := p.getVideoShareInfo(ctx, shareID, videoID, resolvedURL); len(infoData) > 0 {
			applyVideoShareInfo(infoData, sc)
		}
	}

	attachDuihuaFields := mode == "duihua"

	if videoID != "" {
		resolvedVid := p.resolveVideo(ctx, videoID, sc, cookie, tokenSupplement)
		if resolvedVid != nil && resolvedVid.url != "" {
			media := buildVideoMedia(resolvedVid, sc, shareID, videoID)
			return wrapResult(media, sc.images, []string{media.URL}, attachDuihuaFields), nil
		}
		if len(sc.images) > 0 {
			media := buildImageMedia(sc.images, sc, shareID)
			return wrapResult(media, sc.images, []string{}, attachDuihuaFields), nil
		}
		return nil, contract.ErrNotFound("获取视频url失败")
	}

	if len(sc.images) > 0 {
		media := buildImageMedia(sc.images, sc, shareID)
		return wrapResult(media, sc.images, []string{}, attachDuihuaFields), nil
	}

	return nil, contract.ErrNotFound("未找到可解析的豆包媒体")
}

func wrapResult(media *contract.MediaData, images, videos []string, attachDuihuaFields bool) *registry.ParseResult {
	if images == nil {
		images = []string{}
	}
	if videos == nil {
		videos = []string{}
	}
	if attachDuihuaFields {
		media.Extra["images"] = images
		media.Extra["videos"] = videos
	}
	media.Normalize()
	res := registry.NewMediaResult(media)
	if attachDuihuaFields {
		res.ExtraFields = map[string]any{
			"images": images,
			"videos": videos,
		}
	}
	return res
}

// ==================== Input & URL Resolution ====================

func (p *Parser) resolveInputToURL(_ context.Context, req *registry.ParseRequest) (string, bool, error) {
	// 1. Check HTTP(S) URL in req.URL or req.RawText.
	for _, raw := range []string{req.URL, req.RawText} {
		if u, ok := httpx.ExtractURL(raw); ok {
			cleaned := strings.Trim(strings.TrimSpace(u), "'\"，。；,.;")
			if cleaned != "" {
				return cleaned, true, nil
			}
		}
	}

	// 2. Check explicit share_id / video_id or bare share_id in ID / URL / RawText.
	shareID := firstNonEmpty(req.Param("share_id", ""), strings.TrimSpace(req.ID))
	videoID := firstNonEmpty(req.Param("video_id", ""), req.Param("vid", ""))
	if shareID == "" {
		for _, raw := range []string{strings.TrimSpace(req.URL), strings.TrimSpace(req.RawText)} {
			if raw != "" && bareShareIDRe.MatchString(raw) {
				shareID = raw
				break
			}
		}
	}

	if shareID != "" && validShareIDRe.MatchString(shareID) {
		if videoID != "" {
			return p.baseURL + "/video-sharing?share_id=" + url.QueryEscape(shareID) + "&video_id=" + url.QueryEscape(videoID), false, nil
		}
		return p.baseURL + "/thread/" + url.PathEscape(shareID), false, nil
	}

	if strings.TrimSpace(req.URL) == "" && strings.TrimSpace(req.RawText) == "" && strings.TrimSpace(req.ID) == "" {
		return "", false, contract.ErrBadRequest("请提供url参数")
	}
	return "", false, contract.ErrBadRequest("未在文本中识别到有效豆包链接或 share_id")
}

func hasDoubaoTarget(u *url.URL) bool {
	if u == nil {
		return false
	}
	q := u.Query()
	return threadPathRe.MatchString(u.Path) ||
		strings.TrimSpace(q.Get("share_id")) != "" ||
		strings.TrimSpace(q.Get("video_id")) != "" ||
		strings.TrimSpace(q.Get("vid")) != ""
}

func (p *Parser) resolveShortURL(ctx context.Context, rawURL string) (string, error) {
	res, err := shareurl.Resolve(ctx, p.client, rawURL, "doubao", shareurl.ResolveOptions{
		UserAgent: httpx.DesktopUA,
		Accept:    "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		MaxHops:   4,
		StopWhen:  hasDoubaoTarget,
	})
	if err != nil {
		return "", mapShareURLError("解析豆包短链失败", err)
	}
	return res.FinalURL, nil
}

func isShareURLPolicyError(err error) bool {
	return errors.Is(err, shareurl.ErrInvalidURL) ||
		errors.Is(err, shareurl.ErrUnsupportedHost) ||
		errors.Is(err, shareurl.ErrPlatformMismatch) ||
		errors.Is(err, shareurl.ErrInvalidShortPath) ||
		errors.Is(err, shareurl.ErrRedirectLoop) ||
		errors.Is(err, shareurl.ErrTooManyHops) ||
		errors.Is(err, shareurl.ErrMultipleLocations) ||
		errors.Is(err, shareurl.ErrNotRedirect)
}

func mapShareURLError(prefix string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return contract.WrapError(contract.CodeGatewayTimeout, prefix+"（请求超时）", err)
	}
	if isShareURLPolicyError(err) {
		return contract.WrapError(contract.CodeBadRequest, "该链接不是有效的豆包链接", err)
	}
	return contract.WrapError(contract.CodeInternalError, prefix, err)
}

func parseShareURL(rawURL string) (shareID, videoID, threadToken string) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "", ""
	}
	q := u.Query()
	shareID = strings.TrimSpace(q.Get("share_id"))
	videoID = strings.TrimSpace(firstNonEmpty(q.Get("video_id"), q.Get("vid")))
	if m := threadPathRe.FindStringSubmatch(u.Path); len(m) == 2 {
		threadToken = strings.TrimSpace(m[1])
	}
	return shareID, videoID, threadToken
}

func isDoubaoURL(rawURL string) bool {
	_, err := shareurl.ParseForPlatform(rawURL, "doubao")
	return err == nil
}

func hasPotentialVideoHint(shareData map[string]any, sc *shareContext) bool {
	if len(sc.deliveryURLs) > 0 || len(sc.fileBlockURIs) > 0 || len(sc.fallbackAPIs) > 0 || len(sc.videoModels) > 0 {
		return true
	}
	for _, c := range sc.creations {
		if len(asMap(c["video"])) > 0 {
			return true
		}
	}
	raw, err := contract.Marshal(shareData)
	if err != nil || len(raw) == 0 {
		return false
	}
	s := string(raw)
	for _, kw := range []string{"gen_video", "video_model", "file_block", "aka.doubaocdn.com", "tos-cn-v-"} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

// ==================== Conversation Share Multi-Endpoint Fetch ====================

type shareEndpointSpec struct {
	url    string
	method string
	body   []byte
}

func (p *Parser) buildConversationShareSpecs(shareID string) []shareEndpointSpec {
	esc := url.QueryEscape(shareID)
	aliceBody, _ := json.Marshal(map[string]any{"share_id": shareID})
	imBody, _ := json.Marshal(map[string]any{"share_id": shareID, "need_bot_info": true})
	emptyObj := []byte("{}")

	alice := shareEndpointSpec{
		url:    p.baseURL + "/alice/message/share/get",
		method: http.MethodPost,
		body:   aliceBody,
	}
	snapshot := shareEndpointSpec{
		url:    p.baseURL + "/samantha/thread/share/snapshot/get?share_id=" + esc + "&need_bot=false",
		method: http.MethodPost,
		body:   emptyObj,
	}
	im := shareEndpointSpec{
		url:    p.baseURL + "/im/message/share/get?samantha_web=1",
		method: http.MethodPost,
		body:   imBody,
	}
	collection := shareEndpointSpec{
		url:    p.baseURL + "/samantha/collection/thread/share?share_id=" + esc + "&need_bot=false",
		method: http.MethodGet,
	}
	bookmark := shareEndpointSpec{
		url:    p.baseURL + "/samantha/bookmark/dir/share/conversation/get?share_id=" + esc + "&need_bot=false",
		method: http.MethodPost,
		body:   emptyObj,
	}

	first := ""
	if len(shareID) > 0 {
		first = strings.ToLower(shareID[:1])
	}

	primary := alice
	switch first {
	case "x":
		primary = im
	case "w":
		primary = snapshot
	case "c":
		primary = collection
	case "d":
		primary = bookmark
	}

	list := []shareEndpointSpec{primary, alice, snapshot, im}
	if first == "c" {
		list = append(list, collection)
	}
	if first == "d" {
		list = append(list, bookmark)
	}

	seen := make(map[string]bool, len(list))
	out := make([]shareEndpointSpec, 0, len(list))
	for _, spec := range list {
		if seen[spec.url] {
			continue
		}
		seen[spec.url] = true
		out = append(out, spec)
	}
	return out
}

func (p *Parser) fetchConversationShare(ctx context.Context, shareID, referer string) (data map[string]any, expired bool, ok bool) {
	if !validShareIDRe.MatchString(shareID) {
		return nil, false, false
	}
	ref := referer
	if ref == "" {
		ref = p.baseURL + "/thread/" + shareID
	}

	headers := map[string]string{
		"Accept":     "application/json",
		"Origin":     p.baseURL,
		"Referer":    ref,
		"User-Agent": httpx.DesktopUA,
	}

	for _, spec := range p.buildConversationShareSpecs(shareID) {
		var (
			body   []byte
			status int
			err    error
		)
		if spec.method == http.MethodGet {
			body, status, _, err = p.client.GetBytes(ctx, spec.url, headers, 8<<20)
		} else {
			body, status, _, err = p.client.PostBytes(ctx, spec.url, "application/json", spec.body, headers, 8<<20)
		}
		if err != nil || status < 200 || status >= 400 || len(bytes.TrimSpace(body)) == 0 {
			continue
		}
		root, decErr := decodeJSONMap(body)
		if decErr != nil {
			continue
		}
		code := int64(-1)
		if c, hasC := asInt64(root["code"]); hasC {
			code = c
		} else if sc, hasSC := asInt64(root["status_code"]); hasSC {
			code = sc
		}
		if code == 0 {
			if d := asMap(root["data"]); len(d) > 0 {
				return d, false, true
			}
		}
		if isExpiredShareResponse(root) {
			expired = true
		}
	}
	return nil, expired, false
}

func isExpiredShareResponse(root map[string]any) bool {
	if len(root) == 0 {
		return false
	}
	code, hasCode := asInt64(root["code"])
	if !hasCode {
		code, _ = asInt64(root["status_code"])
	}
	switch code {
	case 621000008, 621000009, 621000010:
		return true
	}
	msg := firstNonEmpty(asString(root["msg"]), asString(root["message"]), asString(root["error"]))
	return msg != "" && expiredMsgRe.MatchString(msg)
}

func (p *Parser) fetchThreadPageData(ctx context.Context, pageURL, cookie string) map[string]any {
	headers := map[string]string{
		"User-Agent":      httpx.DesktopUA,
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Accept-Language": "zh-CN,zh;q=0.9",
	}
	if cookie != "" && shareurl.AllowsCredentials("doubao", pageURL) {
		headers["Cookie"] = cookie
	}
	body, status, _, err := p.client.GetBytes(ctx, pageURL, headers, 8<<20)
	if err != nil || status < 200 || status >= 400 || len(body) == 0 {
		return nil
	}

	rawFnArgs := extractScriptDataFnArgs(string(body))
	if rawFnArgs == "" {
		return nil
	}
	decoded := html.UnescapeString(rawFnArgs)
	parsed := decodeAnyJSON(decoded)
	if parsed == nil {
		return nil
	}
	return extractDataFromFnArgs(parsed)
}

func extractDataFromFnArgs(parsedFnArgs any) map[string]any {
	var data any
	if arr, ok := parsedFnArgs.([]any); ok {
		if len(arr) > 1 {
			for _, rawItem := range asSlice(arr[1]) {
				item := asMap(rawItem)
				if fnArgs := asSlice(item["routerDataFnArgs"]); len(fnArgs) > 0 {
					if innerStr, isStr := fnArgs[0].(string); isStr {
						if inner := decodeAnyJSON(innerStr); inner != nil {
							data = inner
							break
						}
					} else if innerMap := asMap(fnArgs[0]); len(innerMap) > 0 {
						data = innerMap
						break
					}
				}
			}
		}
		if data == nil && len(arr) > 2 {
			data = arr[2]
		}
	} else if m := asMap(parsedFnArgs); len(m) > 0 {
		if m["data"] != nil {
			data = m["data"]
		} else {
			data = m
		}
	}

	m := asMap(data)
	if inner := asMap(m["data"]); len(inner) > 0 {
		return inner
	}
	return m
}

// ==================== Share Tree Scanning & Artwork Extraction ====================

func (p *Parser) extractFromShareData(ctx context.Context, data map[string]any, referer, cookie string, sc *shareContext) {
	extractShareMeta(data, sc)

	msgList := asSlice(asMap(data["message_snapshot"])["message_list"])
	if len(msgList) == 0 {
		msgList = asSlice(data["message_list"])
	}

	var creations []map[string]any
	for _, m := range msgList {
		collectCreationsFromMessage(asMap(m), &creations, 0)
	}
	if len(creations) == 0 {
		collectCreations(data, &creations, 0)
	}
	sc.creations = creations

	scanShareNode(data, sc, 0)

	sc.images = p.extractImages(ctx, creations, data, referer, cookie)
}

func extractShareMeta(data map[string]any, sc *shareContext) {
	shareInfo := asMap(data["share_info"])
	sc.shareInfo = shareInfo

	sc.title = firstNonEmpty(
		asString(shareInfo["share_name"]),
		asString(shareInfo["title"]),
		asString(data["title"]),
	)

	user := firstNonEmptyMap(asMap(shareInfo["user"]), asMap(shareInfo["user_info"]), asMap(data["user_info"]))
	avatar := ""
	if img := asMap(user["image"]); len(img) > 0 {
		for _, k := range []string{"origin_url", "url", "large_url", "medium_url", "tiny_url"} {
			if u := asString(img[k]); u != "" {
				avatar = u
				break
			}
		}
	}
	if avatar == "" {
		avatar = firstNonEmpty(asString(user["avatar_url"]), asString(user["avatar"]))
	}

	name := firstNonEmpty(
		asString(user["nick_name"]),
		asString(user["nickname"]),
		asString(user["user_name"]),
		asString(user["name"]),
	)
	uid := firstNonEmpty(
		asString(user["user_id"]),
		asString(user["uid"]),
		asString(user["id"]),
		asString(user["sec_uid"]),
	)
	sc.author = contract.Author{
		Name:   name,
		ID:     uid,
		Avatar: toHTTPS(avatar),
	}

	createTime := normalizeDoubaoUnixTime(shareInfo["share_time"])
	if createTime == 0 {
		for _, rawMsg := range asSlice(asMap(data["message_snapshot"])["message_list"]) {
			msg := asMap(rawMsg)
			if len(msg) == 0 {
				continue
			}
			for _, k := range []string{"create_time", "createTime", "publish_time", "publishTime", "created_at"} {
				if ts := normalizeDoubaoUnixTime(msg[k]); ts > 0 {
					createTime = ts
					break
				}
			}
			if createTime > 0 {
				break
			}
			if ext := asMap(msg["ext"]); len(ext) > 0 {
				if ts := normalizeDoubaoUnixTime(ext["create_time_ms"]); ts > 0 {
					createTime = ts
					break
				}
			}
		}
	}
	sc.createTime = createTime
	if sID := asString(shareInfo["share_id"]); sID != "" {
		sc.shareID = sID
	}
}

func collectCreationsFromMessage(message map[string]any, out *[]map[string]any, depth int) {
	if len(message) == 0 || depth > maxScanDepth {
		return
	}
	collectCreations(message, out, depth)

	for _, field := range []string{"content", "gen_content", "gen_content_str"} {
		if s, ok := message[field].(string); ok && s != "" {
			if decoded := decodeAnyJSON(s); decoded != nil {
				collectCreations(decoded, out, depth+1)
			}
		}
	}

	if ext := asMap(message["ext"]); len(ext) > 0 {
		for _, field := range []string{"creation_full_content", "creation_material_info", "content_v2"} {
			if s, ok := ext[field].(string); ok && s != "" {
				if decoded := decodeAnyJSON(s); decoded != nil {
					collectCreations(decoded, out, depth+1)
				}
			}
		}
	}

	for _, rawBlock := range asSlice(message["content_block"]) {
		block := asMap(rawBlock)
		if len(block) == 0 {
			continue
		}
		collectCreations(block, out, depth+1)
		for _, field := range []string{"content", "content_v2"} {
			if s, ok := block[field].(string); ok && s != "" {
				if decoded := decodeAnyJSON(s); decoded != nil {
					collectCreations(decoded, out, depth+1)
				}
			}
		}
	}
}

func collectCreations(node any, out *[]map[string]any, depth int) {
	if node == nil || depth > maxScanDepth {
		return
	}
	switch v := node.(type) {
	case map[string]any:
		skipKeys := map[string]bool{}
		if cb := asMap(v["creation_block"]); len(cb) > 0 {
			for _, c := range asSlice(cb["creations"]) {
				if cm := asMap(c); len(cm) > 0 {
					*out = append(*out, cm)
				}
			}
			skipKeys["creation_block"] = true
		}
		if rmb := asMap(v["rich_media_layout_block"]); len(rmb) > 0 {
			for _, item := range asSlice(rmb["media"]) {
				if c := asMap(asMap(item)["creation"]); len(c) > 0 {
					*out = append(*out, c)
				}
			}
			skipKeys["rich_media_layout_block"] = true
		}
		if gib := asMap(v["gen_image_block"]); len(gib) > 0 {
			for _, item := range asSlice(gib["images"]) {
				if im := asMap(item); len(im) > 0 {
					*out = append(*out, map[string]any{"image": im})
				}
			}
			skipKeys["gen_image_block"] = true
		}
		if infos := asSlice(v["image_infos"]); len(infos) > 0 {
			for _, item := range infos {
				if im := asMap(item); len(im) > 0 {
					*out = append(*out, map[string]any{"image": im})
				}
			}
			skipKeys["image_infos"] = true
		}
		if crs := asSlice(v["creations"]); len(crs) > 0 {
			for _, c := range crs {
				if cm := asMap(c); len(cm) > 0 {
					*out = append(*out, cm)
				}
			}
			skipKeys["creations"] = true
		}
		if imgList := asSlice(v["image_list"]); len(imgList) > 0 {
			for _, item := range imgList {
				if im := asMap(item); len(im) > 0 {
					*out = append(*out, map[string]any{"image": im})
				}
			}
			skipKeys["image_list"] = true
		}
		if vidList := asSlice(v["video_list"]); len(vidList) > 0 {
			for _, item := range vidList {
				if vm := asMap(item); len(vm) > 0 {
					*out = append(*out, map[string]any{"video": vm})
				}
			}
			skipKeys["video_list"] = true
		}

		for k, child := range v {
			if skipKeys[k] {
				continue
			}
			collectCreations(child, out, depth+1)
		}
	case []any:
		for _, item := range v {
			collectCreations(item, out, depth+1)
		}
	}
}

func scanShareNode(node any, sc *shareContext, depth int) {
	if node == nil || depth > maxScanDepth {
		return
	}
	switch v := node.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return
		}
		if len(trimmed) > 1 && (trimmed[0] == '{' || trimmed[0] == '[') {
			if decoded := decodeAnyJSON(trimmed); decoded != nil {
				scanShareNode(decoded, sc, depth+1)
				return
			}
		}
		for _, u := range akaDeliveryURLRe.FindAllString(v, -1) {
			sc.addUniqueDeliveryURL(u)
		}
		for _, m := range jsonVidScanRe.FindAllStringSubmatch(v, -1) {
			if len(m) == 2 {
				sc.addUniqueVideoID(m[1])
			}
		}

	case map[string]any:
		skipKeys := map[string]bool{}
		if vmStr, ok := v["video_model"].(string); ok && vmStr != "" {
			if vm := parseVideoModelJSON(vmStr); len(vm) > 0 {
				extractVideoModelInfo(vm, sc)
			}
			skipKeys["video_model"] = true
		} else if vmMap := asMap(v["video_model"]); len(vmMap) > 0 {
			extractVideoModelInfo(vmMap, sc)
			skipKeys["video_model"] = true
		}

		if videoMap := asMap(v["video"]); len(videoMap) > 0 {
			extractVideoInfoFromVideo(videoMap, sc)
			skipKeys["video"] = true
		}
		if fb := asMap(v["file_block"]); len(fb) > 0 {
			if strings.EqualFold(asString(fb["type"]), "mp4") {
				if uri := asString(fb["uri"]); uri != "" {
					sc.addUniqueFileBlockURI(uri)
				}
				if u := asString(fb["url"]); u != "" {
					sc.addUniqueDeliveryURL(u)
				}
			}
			skipKeys["file_block"] = true
		}

		if vid := asString(v["vid"]); vid != "" {
			sc.addUniqueVideoID(vid)
		}
		if vid := asString(v["video_id"]); vid != "" {
			sc.addUniqueVideoID(vid)
		}
		if fbAPI := asString(v["fallback_api"]); fbAPI != "" {
			sc.addFallbackAPI(fbAPI, asString(v["key_seed"]))
		}
		if poster := asString(v["poster_url"]); poster != "" && sc.cover == "" {
			sc.cover = cleanMediaURL(poster)
		}
		if dur, ok := asFloat64(v["video_duration"]); ok && dur > 0 && sc.duration == nil {
			sc.duration = contract.DurationSeconds(dur)
		}

		for key, child := range v {
			if skipKeys[key] {
				continue
			}
			scanShareNode(child, sc, depth+1)
		}

	case []any:
		for _, child := range v {
			scanShareNode(child, sc, depth+1)
		}
	}
}

func extractVideoModelInfo(vm map[string]any, sc *shareContext) {
	if len(vm) == 0 {
		return
	}
	if vid := asString(vm["video_id"]); vid != "" {
		sc.addUniqueVideoID(vid)
	}
	if fbAPI := asString(vm["fallback_api"]); fbAPI != "" {
		sc.addFallbackAPI(fbAPI, asString(vm["key_seed"]))
	}
	if poster := asString(vm["poster_url"]); poster != "" && sc.cover == "" {
		sc.cover = cleanMediaURL(poster)
	}
	if dur, ok := asFloat64(vm["video_duration"]); ok && dur > 0 && sc.duration == nil {
		sc.duration = contract.DurationSeconds(dur)
	}
	for _, entry := range normalizeVideoListEntries(vm["video_list"]) {
		if sz, ok := asInt64(entry["size"]); ok && sz > sc.size {
			sc.size = sz
		}
		if sc.duration == nil {
			if dur, ok := asFloat64(entry["duration"]); ok && dur > 0 {
				sc.duration = contract.DurationSeconds(dur)
			}
		}
	}
	sc.videoModels = append(sc.videoModels, vm)
}

func extractVideoInfoFromVideo(video map[string]any, sc *shareContext) {
	if len(video) == 0 {
		return
	}
	if vid := asString(video["vid"]); vid != "" {
		sc.addUniqueVideoID(vid)
	}
	if vid := asString(video["video_id"]); vid != "" {
		sc.addUniqueVideoID(vid)
	}
	if vmStr, ok := video["video_model"].(string); ok && vmStr != "" {
		if vm := parseVideoModelJSON(vmStr); len(vm) > 0 {
			extractVideoModelInfo(vm, sc)
		}
	} else if vmMap := asMap(video["video_model"]); len(vmMap) > 0 {
		extractVideoModelInfo(vmMap, sc)
	}
	if dur, ok := asFloat64(video["duration"]); ok && dur > 0 && sc.duration == nil {
		sc.duration = contract.DurationSeconds(dur)
	}
	if sc.cover == "" {
		if coverMap := asMap(video["cover"]); len(coverMap) > 0 {
			sc.cover = extractCoverURL(coverMap)
		} else if coverStr := asString(video["cover"]); coverStr != "" {
			sc.cover = cleanMediaURL(coverStr)
		}
	}
}

func extractCoverURL(cover map[string]any) string {
	for _, k := range []string{"image_thumb", "image_preview", "image_ori", "image_ori_raw"} {
		if sub := asMap(cover[k]); len(sub) > 0 {
			if u := cleanMediaURL(asString(sub["url"])); u != "" {
				return u
			}
		}
	}
	return cleanMediaURL(asString(cover["url"]))
}

// ==================== Artwork Image Scoring & Signed URL Resolution ====================

func (p *Parser) extractImages(ctx context.Context, creations []map[string]any, data map[string]any, referer, cookie string) []string {
	var directURLs []string
	var uris []string

	for _, item := range creations {
		img := asMap(item["image"])
		if len(img) == 0 {
			continue
		}
		// Collect all candidate URLs across tiers on the image object so scoring picks the highest-grade template!
		for _, direct := range extractAllImageDirectURLs(img) {
			directURLs = append(directURLs, direct)
		}
		if uri := extractImageURI(img); uri != "" {
			uris = appendUniqueString(uris, uri)
		}
	}

	if len(directURLs) == 0 {
		candState := make(map[string]imageSlot)
		collectImageCandidates(data, &directURLs, &uris, candState, 0)
	}

	signed := p.requestSignedImageURLs(ctx, uris, referer, cookie)

	var images []string
	state := make(map[string]imageSlot)
	for _, u := range directURLs {
		addPreferredImageURL(u, &images, state)
	}
	for _, uri := range uris {
		if signedURL, ok := signed[uri]; ok && signedURL != "" {
			addPreferredImageURL(signedURL, &images, state)
		}
	}
	return images
}

func extractAllImageDirectURLs(img map[string]any) []string {
	var out []string
	for _, key := range []string{"image_ori_raw", "image_raw", "image_ori", "image_preview", "image_thumb", "preview_img"} {
		if sub := asMap(img[key]); len(sub) > 0 {
			if u := cleanMediaURL(asString(sub["url"])); hasHTTPPrefix(u) {
				out = append(out, u)
			}
		}
	}
	for _, field := range []string{"full_size_url", "main_site_url", "thumb_url", "uri", "url"} {
		val := img[field]
		if val == nil {
			continue
		}
		if slice := asSlice(val); len(slice) > 0 {
			if first := cleanMediaURL(asString(slice[0])); hasHTTPPrefix(first) {
				out = append(out, first)
			}
		} else if s, ok := val.(string); ok {
			if direct := cleanMediaURL(s); hasHTTPPrefix(direct) {
				out = append(out, direct)
			}
		}
	}
	return out
}

func extractImageURI(img map[string]any) string {
	for _, k := range []string{"image_uri", "uri"} {
		if s := asString(img[k]); s != "" {
			if uri := extractRCGenImageURI(s); uri != "" {
				return uri
			}
		}
	}
	for _, k := range []string{"image_ori_raw", "image_raw", "image_ori", "image_preview", "image_thumb", "preview_img"} {
		if sub := asMap(img[k]); len(sub) > 0 {
			u := firstNonEmpty(asString(sub["url"]), asString(sub["url_v2"]))
			if uri := extractRCGenImageURI(u); uri != "" {
				return uri
			}
		}
	}
	return ""
}

func collectImageCandidates(node any, directURLs *[]string, uris *[]string, state map[string]imageSlot, depth int) {
	if node == nil || depth > maxScanDepth {
		return
	}
	switch v := node.(type) {
	case string:
		text := cleanMediaURL(v)
		if text == "" {
			return
		}
		for _, match := range httpURLScanRe.FindAllString(v, -1) {
			u := cleanMediaURL(match)
			if isArtworkImageURL(u) && (strings.Contains(u, "rc_gen_image") || strings.Contains(u, "flow-imagex-sign")) {
				addPreferredImageURL(u, directURLs, state)
			}
			if uri := extractRCGenImageURI(u); uri != "" {
				*uris = appendUniqueString(*uris, uri)
			}
		}
		if ownURI := extractRCGenImageURI(v); ownURI != "" {
			*uris = appendUniqueString(*uris, ownURI)
		}

	case map[string]any:
		for k, val := range v {
			switch child := val.(type) {
			case string:
				lk := strings.ToLower(k)
				if strings.Contains(lk, "url") || strings.Contains(lk, "uri") || strings.Contains(child, "rc_gen_image") {
					collectImageCandidates(child, directURLs, uris, state, depth+1)
				}
			case map[string]any, []any:
				collectImageCandidates(child, directURLs, uris, state, depth+1)
			}
		}

	case []any:
		for _, item := range v {
			collectImageCandidates(item, directURLs, uris, state, depth+1)
		}
	}
}

func (p *Parser) requestSignedImageURLs(ctx context.Context, uris []string, referer, userCookie string) map[string]string {
	if len(uris) == 0 {
		return nil
	}
	cookies := p.buildCookieCandidates(ctx, userCookie)
	if len(cookies) == 0 {
		return nil
	}

	endpoint := p.baseURL + "/alice/message/get_file_url?version_code=20800&language=zh&device_platform=web&aid=497858&real_aid=497858&samantha_web=1&web_platform=browser&use-olympus-account=1"
	payload, _ := json.Marshal(map[string]any{
		"uris":          uris,
		"type":          "image",
		"format":        "png",
		"expire_second": 604800,
	})

	ref := referer
	if ref == "" {
		ref = p.baseURL + "/"
	}

	var respJSON map[string]any
	for _, ck := range cookies {
		body, status, _, err := p.client.PostBytes(ctx, endpoint, "application/json; charset=utf-8", payload, map[string]string{
			"Accept":     "application/json, text/plain, */*",
			"Origin":     p.baseURL,
			"Referer":    ref,
			"Cookie":     ck,
			"User-Agent": httpx.DesktopUA,
		}, 4<<20)
		if err != nil || status < 200 || status >= 400 || len(body) == 0 {
			continue
		}
		decoded, decErr := decodeJSONMap(body)
		if decErr != nil {
			continue
		}
		respJSON = decoded
		if code, ok := asInt64(decoded["code"]); ok && code == 0 {
			break
		}
	}

	code, ok := asInt64(respJSON["code"])
	if !ok || code != 0 {
		return nil
	}

	out := make(map[string]string)
	for _, rawItem := range asSlice(asMap(respJSON["data"])["file_urls"]) {
		item := asMap(rawItem)
		if len(item) == 0 {
			continue
		}
		uri := asString(item["uri"])
		var imgURL string
		for _, k := range []string{"main_url", "url", "back_url", "backup_url"} {
			if cand := cleanMediaURL(asString(item[k])); cand != "" {
				imgURL = cand
				break
			}
		}
		if uri != "" && imgURL != "" {
			out[uri] = imgURL
		}
	}
	return out
}

// getGuestTtwid fetches and caches a guest `ttwid` cookie from `/chat/` with a concurrency-safe TTL cache.
func (p *Parser) getGuestTtwid(ctx context.Context) string {
	now := time.Now()
	p.ttwidMu.Lock()
	if p.cachedTtwid != "" && now.Before(p.ttwidExpires) {
		val := p.cachedTtwid
		p.ttwidMu.Unlock()
		return val
	}
	p.ttwidMu.Unlock()

	body, status, hdr, err := p.client.GetBytes(ctx, p.baseURL+"/chat/", map[string]string{
		"User-Agent":      httpx.DesktopUA,
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Accept-Language": "zh-CN,zh;q=0.9",
	}, 2<<20)

	var ttwid string
	if err == nil && status >= 200 && status < 400 {
		// Check Set-Cookie headers first, then HTML payload.
		for _, sc := range hdr.Values("Set-Cookie") {
			for _, part := range strings.Split(sc, ";") {
				kv := strings.TrimSpace(part)
				if strings.HasPrefix(kv, "ttwid=") {
					ttwid = strings.TrimPrefix(kv, "ttwid=")
					break
				}
			}
			if ttwid != "" {
				break
			}
		}
		if ttwid == "" && len(body) > 0 {
			if m := ttwidHTMLRe.FindSubmatch(body); len(m) == 2 {
				ttwid = string(m[1])
			}
		}
	}

	if ttwid != "" {
		p.ttwidMu.Lock()
		p.cachedTtwid = ttwid
		p.ttwidExpires = time.Now().Add(p.ttwidTTL)
		p.ttwidMu.Unlock()
	}
	return ttwid
}

func (p *Parser) buildCookieCandidates(ctx context.Context, userCookie string) []string {
	var cookies []string
	if userCookie != "" {
		cookies = append(cookies, userCookie)
	}
	if ttwid := p.getGuestTtwid(ctx); ttwid != "" {
		cookies = append(cookies, "ttwid="+ttwid)
	}
	return cookies
}

// ==================== Bounded-Memory Video `vid` Recovery ====================

// recoverVideoIDFromStream probes the head/tail 256 KiB of an MP4 delivery stream for embedded `vid:v...` metadata.
// It uses a strict 512 KiB io.LimitReader so even an upstream server ignoring `Range` and returning a 200 full video
// stream can never exhaust server memory.
func (p *Parser) recoverVideoIDFromStream(ctx context.Context, streamURL, referer string) string {
	streamURL = strings.TrimSpace(streamURL)
	if !hasHTTPPrefix(streamURL) {
		return ""
	}

	for _, byteRange := range []string{"bytes=0-262143", "bytes=-262144"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
		if err != nil {
			return ""
		}
		req.Header.Set("User-Agent", httpx.DesktopUA)
		req.Header.Set("Accept", "video/mp4,*/*")
		req.Header.Set("Range", byteRange)
		if referer != "" {
			req.Header.Set("Referer", referer)
		}

		resp, err := p.client.Do(req)
		if err != nil || resp == nil {
			continue
		}

		chunk := readBoundedPrefix(resp, streamProbeMaxBytes)
		if (resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent) || len(chunk) == 0 {
			continue
		}

		if m := streamVidPrimary.FindSubmatch(chunk); len(m) == 2 {
			return string(m[1])
		}
		if m := streamVidFallback.FindSubmatch(chunk); len(m) == 2 {
			return string(m[1])
		}
	}
	return ""
}

func readBoundedPrefix(resp *http.Response, limit int64) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	defer resp.Body.Close()

	var r io.Reader = resp.Body
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(io.LimitReader(resp.Body, limit))
		if err != nil {
			return nil
		}
		defer gz.Close()
		r = gz
	}
	data, _ := io.ReadAll(io.LimitReader(r, limit))
	return data
}

func (p *Parser) recoverVideoIDFromContext(ctx context.Context, sc *shareContext, referer, userCookie string) string {
	ref := referer
	if ref == "" {
		ref = p.baseURL + "/"
	}
	for _, deliveryURL := range sc.deliveryURLs {
		if vid := p.recoverVideoIDFromStream(ctx, deliveryURL, ref); vid != "" {
			return vid
		}
	}
	for _, uri := range sc.fileBlockURIs {
		fileURL := p.getDoubaoFileURLForVideo(ctx, []string{uri}, referer, userCookie)
		if fileURL == "" {
			continue
		}
		if vid := p.recoverVideoIDFromStream(ctx, fileURL, p.baseURL+"/"); vid != "" {
			return vid
		}
	}
	return ""
}

func (p *Parser) recoverGenVideoFromShareData(ctx context.Context, data map[string]any, referer, userCookie string) string {
	rawBytes, err := contract.Marshal(data)
	if err != nil || len(rawBytes) == 0 {
		return ""
	}
	jsonText := string(rawBytes)
	if !strings.Contains(jsonText, "gen_video") && !strings.Contains(jsonText, "tos-cn-v-") && !strings.Contains(jsonText, `"file_block"`) {
		return ""
	}

	var uri string
	for _, block := range fileBlockMP4Re.FindAllString(jsonText, -1) {
		if fileBlockTypeMP4.MatchString(block) {
			if m := fileBlockURIRe.FindStringSubmatch(block); len(m) == 2 {
				u := strings.SplitN(m[1], "?", 2)[0]
				u = strings.TrimRight(u, "/")
				if u != "" {
					uri = u
					break
				}
			}
		}
	}
	if uri == "" {
		if m := tosVideoURIRe.FindString(jsonText); m != "" {
			uri = strings.TrimRight(strings.SplitN(m, "?", 2)[0], "/")
		}
	}
	if uri == "" {
		return ""
	}

	mainURL := p.getDoubaoFileURLForVideo(ctx, []string{uri}, referer, userCookie)
	if mainURL == "" {
		return ""
	}
	return p.recoverVideoIDFromStream(ctx, mainURL, p.baseURL+"/")
}

func (p *Parser) recoverShareDataVideoID(ctx context.Context, data map[string]any, referer string) string {
	rawBytes, err := contract.Marshal(data)
	if err != nil || len(rawBytes) == 0 {
		return ""
	}
	ref := referer
	if ref == "" {
		ref = p.baseURL + "/"
	}
	for _, u := range extractThreadDeliveryURLs(string(rawBytes)) {
		if vid := p.recoverVideoIDFromStream(ctx, u, ref); vid != "" {
			return vid
		}
	}
	return ""
}

func extractThreadDeliveryURLs(text string) []string {
	normalized := html.UnescapeString(text)
	normalized = strings.NewReplacer(`\u002f`, "/", `\u002F`, "/", `\u0026`, "&", `\/`, "/").Replace(normalized)
	var out []string
	for _, m := range akaDeliveryURLRe.FindAllString(normalized, -1) {
		out = appendUniqueString(out, m)
	}
	return out
}

func (p *Parser) recoverThreadVideoID(ctx context.Context, threadURL string) string {
	sep := "?"
	if strings.Contains(threadURL, "?") {
		sep = "&"
	}
	loaderURL := threadURL + sep + "__loader=" + url.QueryEscape("thread_(token)/page")

	var deliveryURLs []string
	body, status, _, err := p.client.GetBytes(ctx, loaderURL, map[string]string{
		"User-Agent": httpx.DesktopUA,
		"Accept":     "application/json, text/plain, */*",
		"Referer":    threadURL,
	}, 4<<20)
	if err == nil && status >= 200 && status < 400 && len(body) > 0 {
		text := string(body)
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "data:") {
				if payload := asMap(decodeAnyJSON(strings.TrimSpace(line[5:]))); len(payload) > 0 {
					if shareInfo := asMap(payload["shareInfo"]); len(shareInfo) > 0 {
						if b, mErr := contract.Marshal(shareInfo); mErr == nil {
							deliveryURLs = extractThreadDeliveryURLs(string(b))
							if len(deliveryURLs) > 0 {
								break
							}
						}
					}
				}
			}
		}
		if len(deliveryURLs) == 0 {
			if whole := asMap(decodeAnyJSON(text)); len(whole) > 0 {
				if shareInfo := asMap(whole["shareInfo"]); len(shareInfo) > 0 {
					if b, mErr := contract.Marshal(shareInfo); mErr == nil {
						deliveryURLs = extractThreadDeliveryURLs(string(b))
					}
				}
			}
		}
	}

	if len(deliveryURLs) == 0 {
		pageBody, pStatus, _, pErr := p.client.GetBytes(ctx, threadURL, map[string]string{
			"User-Agent": httpx.DesktopUA,
			"Accept":     "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
			"Referer":    threadURL,
		}, 4<<20)
		if pErr == nil && pStatus >= 200 && pStatus < 400 && len(pageBody) > 0 {
			deliveryURLs = extractThreadDeliveryURLs(string(pageBody))
		}
	}

	for _, u := range deliveryURLs {
		if vid := p.recoverVideoIDFromStream(ctx, u, threadURL); vid != "" {
			return vid
		}
	}
	return ""
}

func (p *Parser) getDoubaoFileURLForVideo(ctx context.Context, uris []string, referer, userCookie string) string {
	cookies := p.buildCookieCandidates(ctx, userCookie)
	if len(cookies) == 0 {
		return ""
	}
	endpoint := p.baseURL + "/alice/message/get_file_url?version_code=20800&language=zh&device_platform=web&aid=497858&real_aid=497858&samantha_web=1&web_platform=browser&use-olympus-account=1"
	payload, _ := json.Marshal(map[string]any{
		"uris": uris,
		"type": "file",
	})
	ref := referer
	if ref == "" {
		ref = p.baseURL + "/"
	}

	for _, ck := range cookies {
		body, status, _, err := p.client.PostBytes(ctx, endpoint, "application/json", payload, map[string]string{
			"Accept":     "application/json, text/plain, */*",
			"Origin":     p.baseURL,
			"Referer":    ref,
			"Cookie":     ck,
			"User-Agent": httpx.DesktopUA,
		}, 4<<20)
		if err != nil || status < 200 || status >= 400 || len(body) == 0 {
			continue
		}
		root, decErr := decodeJSONMap(body)
		if decErr != nil {
			continue
		}
		if code, ok := asInt64(root["code"]); ok && code == 0 {
			fileURLs := asSlice(asMap(root["data"])["file_urls"])
			if len(fileURLs) > 0 {
				if mainURL := cleanMediaURL(asString(asMap(fileURLs[0])["main_url"])); mainURL != "" {
					return mainURL
				}
			}
		}
	}
	return ""
}

// ==================== Exclusive Watermark-Free Original Video Pipeline (fplay + qAAB) ====================

type resolvedOriginalVideo struct {
	url      string
	quality  string
	width    int
	height   int
	duration *float64
	cover    string
	size     int64
}

type fplayVideoCandidate struct {
	token       string
	quality     string
	definition  string
	width       int
	height      int
	bitrate     float64
	qualityType int
	size        int64
}

func (p *Parser) resolveVideo(ctx context.Context, videoID string, sc *shareContext, cookie, tokenSupplement string) *resolvedOriginalVideo {
	cover := sc.cover
	duration := sc.duration
	size := sc.size

	candidates := append([]fallbackCandidate(nil), sc.fallbackAPIs...)

	// Only call get_video_model when the conversation share JSON did not carry fallback_api.
	if len(candidates) == 0 {
		vm := p.getVideoModel(ctx, videoID, cookie, tokenSupplement)
		if len(vm) > 0 {
			if fbAPI := strings.TrimSpace(asString(vm["fallback_api"])); fbAPI != "" {
				candidates = append(candidates, fallbackCandidate{
					fallbackAPI: fbAPI,
					keySeed:     strings.TrimSpace(asString(vm["key_seed"])),
				})
			}
			if cover == "" {
				cover = cleanMediaURL(asString(vm["poster_url"]))
			}
			if duration == nil {
				if dur, ok := asFloat64(vm["video_duration"]); ok && dur > 0 {
					duration = contract.DurationSeconds(dur)
				}
			}
			if size == 0 {
				for _, entry := range normalizeVideoListEntries(vm["video_list"]) {
					if sz, ok := asInt64(entry["size"]); ok && sz > size {
						size = sz
					}
				}
			}
		}
	}

	for _, cand := range candidates {
		if cand.fallbackAPI == "" {
			continue
		}
		modifiedURL := ModifyFallbackAPIParams(cand.fallbackAPI)
		fplay := p.fetchFplay(ctx, modifiedURL)
		if len(fplay) == 0 {
			continue
		}
		seed := findKeySeedDeep(fplay, 0)
		if seed == "" {
			seed = cand.keySeed
		}

		data := firstNonEmptyMap(
			asMap(asMap(fplay["video_info"])["data"]),
			asMap(fplay["data"]),
			asMap(fplay["video_info"]),
			fplay,
		)

		best := pickBestVideoEntry(data)
		if best == nil {
			continue
		}

		quality := best.quality
		if quality == "" {
			quality = normalizeDoubaoQuality(best.definition)
		}
		// Strictly accept original tier only; reject any non-original fallback tier.
		if quality != "original" {
			continue
		}

		decodedURL := DecodeMainURL(best.token, seed)
		// Hard secondary watermark verification: never return a watermarked stream URL.
		if decodedURL == "" || IsWatermarkedVideoURL(decodedURL) {
			continue
		}

		if cover == "" {
			cover = cleanMediaURL(asString(data["poster_url"]))
		}
		if duration == nil {
			if dur, ok := asFloat64(data["video_duration"]); ok && dur > 0 {
				duration = contract.DurationSeconds(dur)
			}
		}
		if best.size > 0 {
			size = best.size
		}

		return &resolvedOriginalVideo{
			url:      decodedURL,
			quality:  quality,
			width:    best.width,
			height:   best.height,
			duration: duration,
			cover:    cover,
			size:     size,
		}
	}

	return nil
}

func (p *Parser) getVideoModel(ctx context.Context, videoID, cookie, tokenSupplement string) map[string]any {
	// Require either user Cookie or x-tt-token-supplement; never issue blind unauthenticated calls.
	if cookie == "" && tokenSupplement == "" {
		return nil
	}

	sep := "?"
	if strings.Contains(p.videoModelURL, "?") {
		sep = "&"
	}
	endpoint := p.videoModelURL + sep + "logo_type=unwatermarked"
	payload, _ := json.Marshal(map[string]any{
		"params": []map[string]any{
			{
				"uri":         videoID,
				"resource_id": nil,
				"logo_type":   "unwatermarked",
			},
		},
	})

	headers := map[string]string{
		"User-Agent": "Apifox/1.0.0 (https://apifox.com)",
		"Accept":     "*/*",
	}
	if tokenSupplement != "" {
		headers["x-tt-token-supplement"] = tokenSupplement
	}
	if cookie != "" {
		headers["Cookie"] = cookie
	}

	body, status, _, err := p.client.PostBytes(ctx, endpoint, "application/json", payload, headers, 4<<20)
	if err != nil || status < 200 || status >= 400 || len(body) == 0 {
		return nil
	}

	root, err := decodeJSONMap(body)
	if err != nil {
		return nil
	}
	if code, ok := asInt64(root["code"]); !ok || code != 0 {
		return nil
	}

	results := asSlice(asMap(root["data"])["results"])
	if len(results) == 0 {
		return nil
	}
	vmResult := asMap(asMap(results[0])["video_model_result"])
	if vmStr, ok := vmResult["video_model"].(string); ok && vmStr != "" {
		return parseVideoModelJSON(vmStr)
	}
	return asMap(vmResult["video_model"])
}

func (p *Parser) fetchFplay(ctx context.Context, fplayURL string) map[string]any {
	body, status, _, err := p.client.GetBytes(ctx, fplayURL, map[string]string{
		"User-Agent": httpx.DesktopUA,
		"Accept":     "application/json,text/plain,*/*",
		"Referer":    p.baseURL + "/",
	}, 4<<20)
	if err != nil || status < 200 || status >= 400 || len(body) == 0 {
		return nil
	}
	m, err := decodeJSONMap(body)
	if err != nil {
		return nil
	}
	return m
}

func findKeySeedDeep(value any, depth int) string {
	if value == nil || depth > 12 {
		return ""
	}
	switch v := value.(type) {
	case string:
		if m := keySeedQueryRe.FindStringSubmatch(v); len(m) == 2 {
			if unescaped, err := url.QueryUnescape(m[1]); err == nil {
				return unescaped
			}
			return m[1]
		}
		if m := keySeedJSONRe.FindStringSubmatch(v); len(m) == 2 {
			return m[1]
		}
	case map[string]any:
		if seed := strings.TrimSpace(asString(v["key_seed"])); seed != "" {
			return seed
		}
		for _, child := range v {
			if hit := findKeySeedDeep(child, depth+1); hit != "" {
				return hit
			}
		}
	case []any:
		for _, child := range v {
			if hit := findKeySeedDeep(child, depth+1); hit != "" {
				return hit
			}
		}
	}
	return ""
}

func pickBestVideoEntry(data map[string]any) *fplayVideoCandidate {
	if len(data) == 0 {
		return nil
	}
	var entries []map[string]any
	if data["video_list"] != nil {
		entries = normalizeVideoListEntries(data["video_list"])
	} else {
		entries = []map[string]any{data}
	}

	var best *fplayVideoCandidate
	for _, entry := range entries {
		if len(entry) == 0 {
			continue
		}
		token := firstNonEmpty(asString(entry["main_url"]), asString(entry["play_url"]))
		if token == "" {
			continue
		}
		w, _ := asInt(firstNonNil(entry["vwidth"], entry["width"]))
		h, _ := asInt(firstNonNil(entry["vheight"], entry["height"]))
		br, _ := asFloat64(firstNonNil(entry["bitrate"], entry["real_bitrate"]))
		qt := 99
		if qVal, ok := asInt(entry["quality_type"]); ok {
			qt = qVal
		}
		sz, _ := asInt64(entry["size"])

		cand := &fplayVideoCandidate{
			token:       token,
			quality:     normalizeDoubaoQuality(asString(entry["quality"])),
			definition:  asString(entry["definition"]),
			width:       w,
			height:      h,
			bitrate:     br,
			qualityType: qt,
			size:        sz,
		}
		if best == nil || isBetterVideoEntry(cand, best) {
			best = cand
		}
	}
	return best
}

func isBetterVideoEntry(a, b *fplayVideoCandidate) bool {
	aOrig := a.quality == "original"
	bOrig := b.quality == "original"
	if aOrig != bOrig {
		return aOrig
	}
	if a.qualityType != b.qualityType {
		return a.qualityType < b.qualityType
	}
	return a.bitrate > b.bitrate
}

func normalizeVideoListEntries(videoList any) []map[string]any {
	switch vl := videoList.(type) {
	case map[string]any:
		if vl["main_url"] != nil || vl["play_url"] != nil {
			return []map[string]any{vl}
		}
		out := make([]map[string]any, 0, len(vl))
		for _, v := range vl {
			if m := asMap(v); len(m) > 0 {
				out = append(out, m)
			}
		}
		return out
	case []any:
		out := make([]map[string]any, 0, len(vl))
		for _, v := range vl {
			if m := asMap(v); len(m) > 0 {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func normalizeDoubaoQuality(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	lower := strings.ToLower(raw)
	if lower == "original" || lower == "origin" || lower == "source" || strings.Contains(raw, "原画") {
		return "original"
	}
	return raw
}

func parseVideoModelJSON(raw string) map[string]any {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), "`", "")
	if raw == "" {
		return nil
	}
	if m, err := decodeJSONMap([]byte(raw)); err == nil {
		return m
	}
	start := strings.IndexByte(raw, '{')
	end := strings.LastIndexByte(raw, '}')
	if start >= 0 && end > start {
		if m, err := decodeJSONMap([]byte(raw[start : end+1])); err == nil {
			return m
		}
	}
	return nil
}

// getVideoShareInfo fetches title, author, cover, and duration metadata ONLY for direct `/video-sharing` links.
func (p *Parser) getVideoShareInfo(ctx context.Context, shareID, videoID, referer string) map[string]any {
	endpoint := p.baseURL + "/creativity/share/get_video_share_info?version_code=20800&language=zh-CN&device_platform=web&aid=497858&real_aid=497858&pkg_type=release_version&samantha_web=1&use-olympus-account=1"
	payload, _ := json.Marshal(map[string]string{
		"share_id":    shareID,
		"vid":         videoID,
		"creation_id": "",
	})
	ref := referer
	if ref == "" {
		ref = p.baseURL + "/"
	}
	body, status, _, err := p.client.PostBytes(ctx, endpoint, "application/json; charset=utf-8", payload, map[string]string{
		"Accept":     "application/json, text/plain, */*",
		"Origin":     p.baseURL,
		"Referer":    ref,
		"User-Agent": httpx.DesktopUA,
	}, 4<<20)
	if err != nil || status < 200 || status >= 400 || len(body) == 0 {
		return nil
	}
	root, err := decodeJSONMap(body)
	if err != nil {
		return nil
	}
	if code, ok := asInt64(root["code"]); !ok || code != 0 {
		return nil
	}
	return asMap(root["data"])
}

func applyVideoShareInfo(data map[string]any, sc *shareContext) {
	if len(data) == 0 {
		return
	}
	playInfo := asMap(data["play_info"])
	userInfo := asMap(data["user_info"])
	if sc.title == "" {
		sc.title = firstNonEmpty(asString(data["prompt"]), asString(playInfo["title"]), asString(data["title"]))
	}
	if sc.author.Name == "" {
		sc.author.Name = asString(userInfo["nickname"])
	}
	if sc.author.ID == "" {
		sc.author.ID = asString(userInfo["user_id"])
	}
	if sc.author.Avatar == "" {
		sc.author.Avatar = toHTTPS(asString(userInfo["avatar_url"]))
	}
	if sc.cover == "" {
		sc.cover = cleanMediaURL(firstNonEmpty(asString(playInfo["poster_url"]), asString(data["cover_url"])))
	}
	if sc.duration == nil {
		if dur, ok := asFloat64(playInfo["duration"]); ok && dur > 0 {
			sc.duration = contract.DurationSeconds(dur)
		}
	}
}

// ==================== 3.0 MediaData Builders & HTML Attribute Scanner ====================

func buildVideoMedia(v *resolvedOriginalVideo, sc *shareContext, shareID, videoID string) *contract.MediaData {
	media := contract.NewMediaData()
	media.Type = contract.MediaTypeVideo
	media.Title = sc.title
	media.Desc = sc.title
	media.Author = sc.author
	media.Cover = firstNonEmpty(v.cover, sc.cover)
	media.URL = v.url
	media.Quality = v.quality
	media.Duration = v.duration
	media.Size = v.size
	media.CreateTime = sc.createTime

	extraShareID := firstNonEmpty(sc.shareID, shareID)
	if extraShareID != "" {
		media.Extra["share_id"] = extraShareID
	}
	if videoID != "" {
		media.Extra["video_id"] = videoID
	}
	media.Normalize()
	return media
}

func buildImageMedia(images []string, sc *shareContext, shareID string) *contract.MediaData {
	media := contract.NewMediaData()
	media.Type = contract.MediaTypeImage
	media.Title = sc.title
	media.Desc = sc.title
	media.Author = sc.author
	if len(images) > 0 {
		media.Cover = images[0]
	}
	media.Images = append([]string(nil), images...)
	media.CreateTime = sc.createTime

	extraShareID := firstNonEmpty(sc.shareID, shareID)
	if extraShareID != "" {
		media.Extra["share_id"] = extraShareID
	}
	media.Normalize()
	return media
}

func resolveCookie(req *registry.ParseRequest) string {
	var c string
	if req != nil {
		c = strings.TrimSpace(req.Cookie)
		if c == "" {
			c = strings.TrimSpace(req.Param("cookie", ""))
		}
	}
	if c == "" {
		c = strings.TrimSpace(os.Getenv("DOUBAO_COOKIE"))
	}
	return sanitizeHeader(c)
}

func resolveTokenSupplement(req *registry.ParseRequest) string {
	var tok string
	if req != nil {
		tok = firstNonEmpty(
			req.Param("token_supplement", ""),
			req.Param("x-tt-token-supplement", ""),
		)
	}
	if tok == "" {
		tok = strings.TrimSpace(os.Getenv("DOUBAO_TOKEN_SUPPLEMENT"))
	}
	return sanitizeHeader(tok)
}

func sanitizeHeader(v string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, strings.TrimSpace(v))
}

func extractScriptDataFnArgs(htmlContent string) string {
	lower := strings.ToLower(htmlContent)
	fallback := ""
	pos := 0

	for pos < len(htmlContent) {
		rel := strings.Index(lower[pos:], "<script")
		if rel < 0 {
			break
		}
		tagStart := pos + rel
		afterIdx := tagStart + len("<script")
		if afterIdx >= len(htmlContent) {
			break
		}
		nextCh := htmlContent[afterIdx]
		if nextCh != '>' && nextCh != ' ' && nextCh != '\t' && nextCh != '\r' && nextCh != '\n' && nextCh != '/' {
			pos = afterIdx
			continue
		}

		attrs, tagEnd := parseHTMLTagAttributes(htmlContent, afterIdx)
		if tagEnd <= tagStart {
			break
		}
		pos = tagEnd

		candidate := attrs["data-fn-args"]
		if candidate == "" {
			continue
		}
		if attrs["data-fn-name"] == "r" && attrs["data-script-src"] == "modern-run-router-data-fn" {
			return candidate
		}
		if fallback == "" {
			fallback = candidate
		}
	}
	return fallback
}

func parseHTMLTagAttributes(s string, start int) (map[string]string, int) {
	attrs := make(map[string]string)
	i := start
	n := len(s)

	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n' || s[i] == '/') {
			if s[i] == '/' && i+1 < n && s[i+1] == '>' {
				return attrs, i + 2
			}
			i++
		}
		if i >= n {
			return attrs, n
		}
		if s[i] == '>' {
			return attrs, i + 1
		}

		nameStart := i
		for i < n && s[i] != '=' && s[i] != '>' && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
			i++
		}
		attrName := strings.ToLower(strings.TrimSpace(s[nameStart:i]))

		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		if i >= n || s[i] != '=' {
			if attrName != "" {
				attrs[attrName] = ""
			}
			continue
		}
		i++
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
			i++
		}
		if i >= n {
			return attrs, n
		}

		var val string
		if s[i] == '"' || s[i] == '\'' {
			quote := s[i]
			i++
			valStart := i
			for i < n && s[i] != quote {
				i++
			}
			val = s[valStart:i]
			if i < n && s[i] == quote {
				i++
			}
		} else {
			valStart := i
			for i < n && s[i] != '>' && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' {
				i++
			}
			val = s[valStart:i]
		}
		if attrName != "" {
			attrs[attrName] = val
		}
	}
	return attrs, n
}

func normalizeDoubaoUnixTime(val any) int64 {
	f, ok := asFloat64(val)
	if !ok || f <= 0 {
		return 0
	}
	if f > 1_000_000_000_000 {
		f /= 1000.0
	}
	if f > 1_000_000_000 {
		return int64(f)
	}
	return 0
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func appendUniqueString(list []string, val string) []string {
	val = strings.TrimSpace(val)
	if val == "" {
		return list
	}
	for _, existing := range list {
		if existing == val {
			return list
		}
	}
	return append(list, val)
}

func toHTTPS(rawURL string) string {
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

func decodeAnyJSON(raw string) any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	return v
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

func firstNonEmptyMap(maps ...map[string]any) map[string]any {
	for _, m := range maps {
		if len(m) > 0 {
			return m
		}
	}
	return nil
}

func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v != nil {
			return v
		}
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
