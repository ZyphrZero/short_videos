// Package weibo implements the unified Sina Weibo (微博) video, image album, and Live Photo parser.
// It merges the legacy multi-quality Component API (`api/weibo.php`) with an automatic dynamic
// Sina Visitor cookie fallback (`api/weibo_v.php`, minus hardcoded credentials) and mobile H5 status support.
package weibo

import (
	"context"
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
	defaultComponentURL  = "https://weibo.com/tv/api/component"
	defaultVisitorOrigin = "https://passport.weibo.com"
	defaultMobileOrigin  = "https://m.weibo.cn"
	visitorCacheTTL      = 30 * time.Minute
)

var (
	reExactOID   = regexp.MustCompile(`^(\d{4,10}:[0-9a-zA-Z]{16,64}|\d{4,10}:\d{8,32})$`)
	reStatusPath = regexp.MustCompile(`^/(?:detail|status)/([0-9a-zA-Z]{6,32})/?$`)
	reTVShowPath = regexp.MustCompile(`^/tv/(?:show|v)/([^/?#&]+)/?$`)
	reShowPath   = regexp.MustCompile(`^/(?:show|v)/([^/?#&]+)/?$`)
	reUserBid    = regexp.MustCompile(`^/(?:\d{4,15}|u/\d{4,15})/([0-9a-zA-Z]{6,32})/?$`)
	reHTMLTag    = regexp.MustCompile(`<[^>]+>`)
	reJSONP      = regexp.MustCompile(`^[a-zA-Z0-9_.]+\s*\(\s*(\{[\s\S]*\})\s*\)\s*;?\s*$`)
)

// Parser implements registry.Parser for Sina Weibo (微博).
type Parser struct {
	client        *httpx.Client
	componentURL  string
	visitorOrigin string
	mobileOrigin  string

	mu            sync.Mutex
	visitorCookie string
	visitorExpiry time.Time
}

// New constructs a unified Weibo Parser. When client is nil, httpx.NewDefaultClient() is used.
func New(client *httpx.Client) *Parser {
	if client == nil {
		client = httpx.NewDefaultClient()
	}
	return &Parser{
		client:        client,
		componentURL:  defaultComponentURL,
		visitorOrigin: defaultVisitorOrigin,
		mobileOrigin:  defaultMobileOrigin,
	}
}

// Info returns platform registration metadata for Weibo.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "weibo",
		Label:          "微博",
		Domains:        shareurl.PlatformHosts("weibo"),
		LegacyPaths:    []string{"/api/weibo.php", "/api/weibo_v.php"},
		RequiresCookie: false,
		SupportedTypes: []string{contract.MediaTypeVideo, contract.MediaTypeImage, contract.MediaTypeLive},
	}
}

type targetRef struct {
	oid      string
	statusID string
}

// Parse resolves a Weibo video/post link, t.cn short link, or explicit oid/mid into 3.0 MediaData.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请求参数不能为空")
	}

	ref, err := p.extractTarget(ctx, req)
	if err != nil {
		return nil, err
	}

	explicitCookie := resolveExplicitCookie(req)

	// Route 1: Direct video OID -> multi-quality Component API with Visitor fallback.
	if ref.oid != "" {
		media, compErr := p.parseByOIDWithVisitorFallback(ctx, ref.oid, explicitCookie, req.Quality)
		if compErr == nil && media != nil {
			return registry.NewMediaResult(media), nil
		}
		// If we also know a status ID, try mobile H5 status fallback before failing.
		if ref.statusID != "" {
			if fallbackMedia, mErr := p.parseByMobileStatus(ctx, ref.statusID, explicitCookie, req.Quality, false); mErr == nil && fallbackMedia != nil {
				return registry.NewMediaResult(fallbackMedia), nil
			}
		}
		if compErr != nil {
			return nil, compErr
		}
		return nil, contract.ErrNotFound("未找到有效的微博视频内容")
	}

	// Route 2: Status mid/bid -> mobile status API (auto-upgrading to Component API if video object_id is present).
	if ref.statusID != "" {
		media, mErr := p.parseByMobileStatus(ctx, ref.statusID, explicitCookie, req.Quality, true)
		if mErr != nil {
			return nil, mErr
		}
		return registry.NewMediaResult(media), nil
	}

	return nil, contract.ErrBadRequest("无法从输入链接中提取微博视频或作品 ID")
}

func resolveExplicitCookie(req *registry.ParseRequest) string {
	if c := strings.TrimSpace(req.Cookie); c != "" {
		return c
	}
	if c := req.Param("cookie", ""); c != "" {
		return c
	}
	return strings.TrimSpace(os.Getenv("WEIBO_COOKIE"))
}

func (p *Parser) extractTarget(ctx context.Context, req *registry.ParseRequest) (targetRef, error) {
	rawURL, invalidScheme := extractWeiboInputURL(req)
	if invalidScheme {
		return targetRef{}, contract.ErrBadRequest("微博链接格式不正确")
	}

	// Check explicit oid / fid / id params first (still validating any supplied URL).
	for _, candidate := range []string{
		req.Param("fid", ""),
		req.Param("oid", ""),
		strings.TrimSpace(req.ID),
	} {
		if candidate == "" {
			continue
		}
		if rawURL != "" {
			if _, err := shareurl.ParseForPlatform(rawURL, "weibo"); err != nil {
				return targetRef{}, contract.ErrBadRequest("不支持的微博链接或域名")
			}
		}
		if reExactOID.MatchString(candidate) {
			return targetRef{oid: candidate}, nil
		}
		if isAlphaNumID(candidate) {
			return targetRef{statusID: candidate}, nil
		}
	}

	if rawURL == "" {
		for _, text := range []string{strings.TrimSpace(req.URL), strings.TrimSpace(req.RawText)} {
			if reExactOID.MatchString(text) {
				return targetRef{oid: text}, nil
			}
		}
		return targetRef{}, contract.ErrBadRequest("参数 url 不能为空")
	}

	// Validate host and expand registered `t.cn` short links via shareurl.Resolve (zero network calls for non-short URLs).
	res, err := shareurl.Resolve(ctx, p.client, rawURL, "weibo", shareurl.ResolveOptions{
		UserAgent: httpx.MobileUA,
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return targetRef{}, contract.WrapError(contract.CodeGatewayTimeout, "微博短链跳转超时", err)
		}
		if isBadShareURLError(err) {
			return targetRef{}, contract.ErrBadRequest("不支持的微博链接或域名")
		}
		return targetRef{}, classifyError("微博短链跳转失败", err)
	}

	ref := parseTargetFromParsed(res.Parsed)
	if ref.oid != "" || ref.statusID != "" {
		return ref, nil
	}
	return targetRef{}, contract.ErrBadRequest("无法从链接中提取有效的微博作品 ID")
}

func extractWeiboInputURL(req *registry.ParseRequest) (rawURL string, invalidScheme bool) {
	if req == nil {
		return "", false
	}
	if raw := strings.TrimSpace(req.URL); raw != "" {
		lower := strings.ToLower(raw)
		if (strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")) && !strings.ContainsAny(raw, " \t\r\n") {
			return raw, false
		}
		if u, ok := httpx.ExtractURL(raw); ok {
			return u, false
		}
		if strings.Contains(raw, "://") {
			return "", true
		}
	}
	if u, ok := httpx.ExtractURL(req.RawText); ok {
		return u, false
	}
	return "", false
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

func parseTargetFromURL(rawURL string) targetRef {
	parsed, err := shareurl.ParseForPlatform(rawURL, "weibo")
	if err != nil {
		return targetRef{}
	}
	return parseTargetFromParsed(parsed)
}

func parseTargetFromParsed(parsed *shareurl.ParsedURL) targetRef {
	if parsed == nil || parsed.IsShort || parsed.Parsed == nil {
		return targetRef{}
	}
	u := parsed.Parsed
	q := u.Query()
	for _, key := range []string{"fid", "oid", "object_id"} {
		if val := strings.TrimSpace(q.Get(key)); reExactOID.MatchString(val) {
			return targetRef{oid: val}
		}
	}

	pathStr := u.Path
	// Permit percent-encoded ':' (%3A) in OID segments while rejecting encoded path separators or smuggling.
	if strings.ReplaceAll(strings.ToLower(u.EscapedPath()), "%3a", ":") != strings.ToLower(pathStr) {
		return targetRef{}
	}

	if strings.TrimSuffix(pathStr, "/") == "/statuses/show" {
		if id := strings.TrimSpace(q.Get("id")); isAlphaNumID(id) {
			return targetRef{statusID: id}
		}
	}
	if m := reStatusPath.FindStringSubmatch(pathStr); len(m) == 2 && isAlphaNumID(m[1]) {
		return targetRef{statusID: m[1]}
	}
	if m := reTVShowPath.FindStringSubmatch(pathStr); len(m) == 2 {
		seg := strings.TrimSpace(m[1])
		if reExactOID.MatchString(seg) {
			return targetRef{oid: seg}
		}
		if isAlphaNumID(seg) {
			return targetRef{statusID: seg}
		}
	}
	if parsed.Host == "video.weibo.com" {
		if m := reShowPath.FindStringSubmatch(pathStr); len(m) == 2 {
			seg := strings.TrimSpace(m[1])
			if reExactOID.MatchString(seg) {
				return targetRef{oid: seg}
			}
			if isAlphaNumID(seg) {
				return targetRef{statusID: seg}
			}
		}
	}
	if m := reUserBid.FindStringSubmatch(pathStr); len(m) == 2 && isAlphaNumID(m[1]) {
		return targetRef{statusID: m[1]}
	}
	return targetRef{}
}

func isAlphaNumID(s string) bool {
	if len(s) < 6 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return true
}

func (p *Parser) parseByOIDWithVisitorFallback(ctx context.Context, oid, explicitCookie, requestedQuality string) (*contract.MediaData, error) {
	// Step 1: Try with explicit Cookie or cached Visitor Cookie (or cookieless first attempt).
	initialCookie := explicitCookie
	usedCachedVisitor := false
	if initialCookie == "" {
		if cached := p.getCachedVisitorCookie(); cached != "" {
			initialCookie = cached
			usedCachedVisitor = true
		}
	}

	media, found, err := p.fetchComponentPlayInfo(ctx, oid, initialCookie, requestedQuality)
	if err == nil && found && media != nil {
		return media, nil
	}

	// Step 2: Smooth fallback to dynamic Sina Visitor cookie generation when cookieless or cached visitor expired.
	if explicitCookie == "" {
		if usedCachedVisitor {
			p.clearCachedVisitorCookie()
		}
		visitorCookie, vErr := p.refreshVisitorCookie(ctx)
		if vErr == nil && visitorCookie != "" {
			media2, found2, err2 := p.fetchComponentPlayInfo(ctx, oid, visitorCookie, requestedQuality)
			if err2 == nil && found2 && media2 != nil {
				return media2, nil
			}
			if err2 != nil {
				err = err2
			}
		}
	}

	if err != nil {
		return nil, classifyError("微博组件接口请求失败", err)
	}
	return nil, contract.ErrNotFound("解析失败，未找到对应的微博视频或视频已删除")
}

type componentEnvelope struct {
	Code json.RawMessage `json:"code"`
	Msg  string          `json:"msg"`
	Data struct {
		PlayInfo *componentPlayInfo `json:"Component_Play_Playinfo"`
	} `json:"data"`
}

type componentPlayInfo struct {
	OID            string                     `json:"oid"`
	Mid            json.RawMessage            `json:"mid"`
	Title          string                     `json:"title"`
	Text           string                     `json:"text"`
	Author         string                     `json:"author"`
	Nickname       string                     `json:"nick"`
	AuthorID       json.RawMessage            `json:"author_id"`
	UserID         json.RawMessage            `json:"user_id"`
	Avatar         string                     `json:"avatar"`
	CoverImage     string                     `json:"cover_image"`
	DurationTime   json.RawMessage            `json:"duration_time"`
	Size           json.RawMessage            `json:"size"`
	GraduationTime json.RawMessage            `json:"graduation_time"`
	RealDate       json.RawMessage            `json:"real_date"`
	Date           string                     `json:"date"`
	IPInfoStr      string                     `json:"ip_info_str"`
	PlayCount      json.RawMessage            `json:"play_count"`
	RepostsCount   json.RawMessage            `json:"reposts_count"`
	CommentsCount  json.RawMessage            `json:"comments_count"`
	AttitudesCount json.RawMessage            `json:"attitudes_count"`
	StreamURL      string                     `json:"stream_url"`
	StreamURLHD    string                     `json:"stream_url_hd"`
	URLs           map[string]json.RawMessage `json:"urls"`
}

func (p *Parser) fetchComponentPlayInfo(ctx context.Context, oid, cookie, requestedQuality string) (*contract.MediaData, bool, error) {
	pagePath := "/tv/show/" + oid
	endpoint := p.componentURL + "?page=" + url.QueryEscape(pagePath)

	reqData, err := json.Marshal(map[string]any{
		"Component_Play_Playinfo": map[string]string{"oid": oid},
	})
	if err != nil {
		return nil, false, err
	}

	form := url.Values{"data": {string(reqData)}}
	headers := map[string]string{
		"User-Agent":       httpx.DesktopUA,
		"Referer":          "https://weibo.com" + pagePath,
		"Origin":           "https://weibo.com",
		"X-Requested-With": "XMLHttpRequest",
	}
	if strings.TrimSpace(cookie) != "" {
		headers["Cookie"] = strings.TrimSpace(cookie)
	}

	body, status, _, err := p.client.PostForm(ctx, endpoint, form, headers, 0)
	if err != nil {
		return nil, false, err
	}
	if status == http.StatusForbidden || status == http.StatusUnauthorized {
		return nil, false, nil
	}
	if status >= 400 {
		return nil, false, fmt.Errorf("weibo component http %d", status)
	}

	var env componentEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		// When blocked by Sina Visitor gate, Weibo returns an HTML redirect page instead of JSON.
		return nil, false, nil
	}

	if rawString(env.Code) != "100000" || env.Data.PlayInfo == nil {
		return nil, false, nil
	}

	info := env.Data.PlayInfo
	streams := buildQualityStreams(info.URLs, info.StreamURLHD, info.StreamURL)
	if len(streams) == 0 {
		return nil, false, nil
	}

	chosen := selectPreferredStream(streams, requestedQuality)
	backups := make([]contract.VideoBackupItem, 0, len(streams))
	for _, s := range streams {
		backups = append(backups, s.item)
	}

	title := strings.TrimSpace(info.Title)
	desc := strings.TrimSpace(stripHTML(info.Text))
	if title == "" {
		title = desc
	}
	if desc == "" {
		desc = title
	}

	authorName := strings.TrimSpace(info.Author)
	if authorName == "" {
		authorName = strings.TrimSpace(info.Nickname)
	}
	authorID := rawString(info.AuthorID)
	if authorID == "" {
		authorID = rawString(info.UserID)
	}

	createTime := parseTimestampOrDate(info.GraduationTime, info.RealDate, info.Date)

	media := contract.NewMediaData()
	media.Type = contract.MediaTypeVideo
	media.Title = title
	media.Desc = desc
	media.Author = contract.Author{
		Name:   authorName,
		ID:     authorID,
		Avatar: normalizeHTTPS(info.Avatar),
	}
	media.Cover = normalizeHTTPS(info.CoverImage)
	media.URL = chosen.item.URL
	media.Quality = chosen.item.Quality
	media.Duration = contract.DurationSeconds(rawFloat(info.DurationTime))
	media.Size = rawInt64(info.Size)
	media.CreateTime = createTime
	media.VideoBackup = backups

	extra := map[string]any{
		"oid": oid,
	}
	if mid := rawString(info.Mid); mid != "" {
		extra["mid"] = mid
	}
	if ip := strings.TrimSpace(info.IPInfoStr); ip != "" {
		extra["ip_info"] = ip
	}
	if dt := strings.TrimSpace(info.Date); dt != "" {
		extra["date"] = dt
	}
	if stats, hasStats := buildWeiboStats(info.PlayCount, info.AttitudesCount, info.CommentsCount, info.RepostsCount); hasStats {
		extra["statistics"] = stats
	}
	media.Extra = extra

	return media, true, nil
}

type rankedStream struct {
	priority int
	item     contract.VideoBackupItem
}

func buildQualityStreams(urlsMap map[string]json.RawMessage, streamHD, streamSD string) []rankedStream {
	var list []rankedStream
	seenURL := map[string]bool{}

	for label, rawVal := range urlsMap {
		u := normalizeHTTPS(rawString(rawVal))
		if u == "" || seenURL[u] {
			continue
		}
		seenURL[u] = true
		prio, qCode, qType, width, height := classifyWeiboQuality(label)
		list = append(list, rankedStream{
			priority: prio,
			item: contract.VideoBackupItem{
				Label:       strings.TrimSpace(label),
				Quality:     qCode,
				URL:         u,
				Width:       width,
				Height:      height,
				Format:      "mp4",
				QualityType: qType,
				GearName:    strings.TrimSpace(label),
			},
		})
	}

	// Sort deterministically: highest priority first, then lexicographically by label.
	sort.Slice(list, func(i, j int) bool {
		if list[i].priority != list[j].priority {
			return list[i].priority > list[j].priority
		}
		return list[i].item.Label > list[j].item.Label
	})

	if len(list) == 0 {
		if hd := normalizeHTTPS(streamHD); hd != "" && !seenURL[hd] {
			seenURL[hd] = true
			list = append(list, rankedStream{
				priority: 3,
				item: contract.VideoBackupItem{
					Label:       "高清 720P",
					Quality:     "720p",
					URL:         hd,
					Format:      "mp4",
					QualityType: contract.QualityType720P,
					GearName:    "hd",
				},
			})
		}
		if sd := normalizeHTTPS(streamSD); sd != "" && !seenURL[sd] {
			seenURL[sd] = true
			list = append(list, rankedStream{
				priority: 2,
				item: contract.VideoBackupItem{
					Label:       "标清 480P",
					Quality:     "480p",
					URL:         sd,
					Format:      "mp4",
					QualityType: contract.QualityType480P,
					GearName:    "sd",
				},
			})
		}
	}
	return list
}

func classifyWeiboQuality(label string) (priority int, quality string, qType int, width int, height int) {
	upper := strings.ToUpper(label)
	switch {
	case strings.Contains(upper, "4K") || strings.Contains(upper, "2160"):
		return 60, "4k", contract.QualityType4K, 3840, 2160
	case strings.Contains(upper, "2K") || strings.Contains(upper, "1440"):
		return 50, "2k", contract.QualityType2K, 2560, 1440
	case strings.Contains(upper, "1080"):
		return 40, "1080p", contract.QualityType1080P, 1920, 1080
	case strings.Contains(upper, "720"):
		return 30, "720p", contract.QualityType720P, 1280, 720
	case strings.Contains(upper, "480") || strings.Contains(upper, "HD"):
		return 20, "480p", contract.QualityType480P, 852, 480
	case strings.Contains(upper, "360") || strings.Contains(upper, "LD"):
		return 10, "360p", contract.QualityType360P, 640, 360
	default:
		return 5, strings.ToLower(strings.TrimSpace(label)), 0, 0, 0
	}
}

func selectPreferredStream(streams []rankedStream, requested string) rankedStream {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req != "" {
		for _, s := range streams {
			if strings.EqualFold(s.item.Quality, req) || strings.Contains(strings.ToLower(s.item.Label), req) {
				return s
			}
		}
	}
	return streams[0]
}

// --- Sina Visitor System Dynamic Fallback ---

func (p *Parser) getCachedVisitorCookie() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.visitorCookie != "" && time.Now().Before(p.visitorExpiry) {
		return p.visitorCookie
	}
	return ""
}

func (p *Parser) clearCachedVisitorCookie() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.visitorCookie = ""
	p.visitorExpiry = time.Time{}
}

func (p *Parser) refreshVisitorCookie(ctx context.Context) (string, error) {
	genURL := strings.TrimRight(p.visitorOrigin, "/") + "/visitor/genvisitor"
	form := url.Values{
		"cb": {"gen_callback"},
		"fp": {`{"os":"1","browser":"Chrome124,0,0,0","fonts":"undefined","screenInfo":"1920*1080*24","plugins":""}`},
	}
	headers := map[string]string{
		"User-Agent": httpx.DesktopUA,
		"Referer":    strings.TrimRight(p.visitorOrigin, "/") + "/visitor/visitor?entry=miniblog&a=enter",
	}

	genBody, status, _, err := p.client.PostForm(ctx, genURL, form, headers, 0)
	if err != nil {
		return "", err
	}
	if status >= 400 {
		return "", fmt.Errorf("genvisitor status %d", status)
	}

	genJSON, ok := unwrapJSONP(string(genBody))
	if !ok {
		return "", errors.New("genvisitor invalid jsonp response")
	}

	var genResp struct {
		RetCode int `json:"retcode"`
		Data    struct {
			TID        string `json:"tid"`
			NewTID     bool   `json:"new_tid"`
			Confidence int    `json:"confidence"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(genJSON), &genResp); err != nil || strings.TrimSpace(genResp.Data.TID) == "" {
		return "", errors.New("genvisitor missing tid")
	}

	wVal := "2"
	if genResp.Data.NewTID {
		wVal = "3"
	}
	cVal := "095"
	if genResp.Data.Confidence > 0 {
		cVal = fmt.Sprintf("%03d", genResp.Data.Confidence)
	}

	incURL := fmt.Sprintf("%s/visitor/visitor?a=incarnate&t=%s&w=%s&c=%s&gc=&cb=cross_domain&from=weibo",
		strings.TrimRight(p.visitorOrigin, "/"),
		url.QueryEscape(genResp.Data.TID),
		wVal,
		cVal,
	)

	incBody, incStatus, respHeaders, err := p.client.GetBytes(ctx, incURL, headers, 0)
	if err != nil {
		return "", err
	}
	if incStatus >= 400 {
		return "", fmt.Errorf("incarnate status %d", incStatus)
	}

	var sub, subp string
	// Extract from Set-Cookie headers if present.
	for _, rawSetCookie := range respHeaders.Values("Set-Cookie") {
		first := strings.SplitN(rawSetCookie, ";", 2)[0]
		kv := strings.SplitN(strings.TrimSpace(first), "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch strings.ToUpper(kv[0]) {
		case "SUB":
			if kv[1] != "" && kv[1] != "deleted" {
				sub = kv[1]
			}
		case "SUBP":
			if kv[1] != "" && kv[1] != "deleted" {
				subp = kv[1]
			}
		}
	}

	// Fallback / supplement from JSONP payload `cross_domain({"retcode":20000000,"data":{"sub":"...","subp":"..."}})`.
	if incJSON, ok := unwrapJSONP(string(incBody)); ok {
		var incResp struct {
			Data struct {
				Sub  string `json:"sub"`
				Subp string `json:"subp"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(incJSON), &incResp) == nil {
			if sub == "" && incResp.Data.Sub != "" {
				sub = incResp.Data.Sub
			}
			if subp == "" && incResp.Data.Subp != "" {
				subp = incResp.Data.Subp
			}
		}
	}

	if sub == "" {
		return "", errors.New("visitor incarnate did not yield SUB cookie")
	}

	cookieParts := []string{"SUB=" + sub}
	if subp != "" {
		cookieParts = append(cookieParts, "SUBP="+subp)
	}
	visitorCookie := strings.Join(cookieParts, "; ")

	p.mu.Lock()
	p.visitorCookie = visitorCookie
	p.visitorExpiry = time.Now().Add(visitorCacheTTL)
	p.mu.Unlock()

	return visitorCookie, nil
}

func unwrapJSONP(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		return trimmed, true
	}
	if m := reJSONP.FindStringSubmatch(trimmed); len(m) == 2 {
		return m[1], true
	}
	start := strings.IndexByte(trimmed, '(')
	end := strings.LastIndexByte(trimmed, ')')
	if start >= 0 && end > start {
		inner := strings.TrimSpace(trimmed[start+1 : end])
		if strings.HasPrefix(inner, "{") && strings.HasSuffix(inner, "}") {
			return inner, true
		}
	}
	return "", false
}

// --- Mobile H5 Status API (`m.weibo.cn/statuses/show`) for Video / Image Album / Live Photo ---

type mobileStatusEnvelope struct {
	OK   int               `json:"ok"`
	Msg  string            `json:"msg"`
	Data *mobileStatusData `json:"data"`
}

type mobileStatusData struct {
	ID             string          `json:"id"`
	Mid            string          `json:"mid"`
	Bid            string          `json:"bid"`
	Text           string          `json:"text"`
	RawText        string          `json:"raw_text"`
	StatusTitle    string          `json:"status_title"`
	CreatedAt      string          `json:"created_at"`
	RegionName     string          `json:"region_name"`
	RepostsCount   json.RawMessage `json:"reposts_count"`
	CommentsCount  json.RawMessage `json:"comments_count"`
	AttitudesCount json.RawMessage `json:"attitudes_count"`
	User           struct {
		ID              json.RawMessage `json:"id"`
		ScreenName      string          `json:"screen_name"`
		AvatarHD        string          `json:"avatar_hd"`
		ProfileImageURL string          `json:"profile_image_url"`
	} `json:"user"`
	Pics []struct {
		PID      string `json:"pid"`
		URL      string `json:"url"`
		VideoSrc string `json:"videoSrc"`
		Large    struct {
			URL string `json:"url"`
		} `json:"large"`
	} `json:"pics"`
	PageInfo *struct {
		Type      string                     `json:"type"`
		ObjectID  string                     `json:"object_id"`
		Title     string                     `json:"title"`
		Content1  string                     `json:"content1"`
		Content2  string                     `json:"content2"`
		PagePic   any                        `json:"page_pic"`
		URLs      map[string]json.RawMessage `json:"urls"`
		MediaInfo *struct {
			StreamURL   string          `json:"stream_url"`
			StreamURLHD string          `json:"stream_url_hd"`
			Duration    json.RawMessage `json:"duration"`
			OnlineUsers json.RawMessage `json:"online_users_number"`
		} `json:"media_info"`
	} `json:"page_info"`
}

func (p *Parser) parseByMobileStatus(ctx context.Context, statusID, explicitCookie, requestedQuality string, allowComponentUpgrade bool) (*contract.MediaData, error) {
	endpoint := strings.TrimRight(p.mobileOrigin, "/") + "/statuses/show?id=" + url.QueryEscape(statusID)
	headers := map[string]string{
		"User-Agent":       httpx.MobileUA,
		"Referer":          strings.TrimRight(p.mobileOrigin, "/") + "/detail/" + statusID,
		"X-Requested-With": "XMLHttpRequest",
		"Accept":           "application/json, text/plain, */*",
	}
	if explicitCookie != "" {
		headers["Cookie"] = explicitCookie
	}

	body, status, _, err := p.client.GetBytes(ctx, endpoint, headers, 0)
	if err != nil {
		return nil, classifyError("微博移动端详情请求失败", err)
	}
	if status == http.StatusNotFound {
		return nil, contract.ErrNotFound("微博内容不存在或已删除")
	}
	if status >= 400 {
		return nil, contract.ErrInternal(fmt.Sprintf("微博移动端接口响应异常 (%d)", status))
	}

	var env mobileStatusEnvelope
	if err := json.Unmarshal(body, &env); err != nil || env.OK != 1 || env.Data == nil {
		return nil, contract.ErrNotFound("未找到有效的微博作品内容")
	}

	st := env.Data
	// If post embeds a Weibo TV video with object_id (1034:xxx), attempt Component API upgrade first for 1080P/2K streams.
	if allowComponentUpgrade && st.PageInfo != nil && reExactOID.MatchString(strings.TrimSpace(st.PageInfo.ObjectID)) {
		if upgraded, uErr := p.parseByOIDWithVisitorFallback(ctx, strings.TrimSpace(st.PageInfo.ObjectID), explicitCookie, requestedQuality); uErr == nil && upgraded != nil {
			if upgraded.CreateTime == 0 {
				upgraded.CreateTime = contract.ParsePublishTime(st.CreatedAt)
			}
			return upgraded, nil
		}
	}

	cleanText := strings.TrimSpace(st.RawText)
	if cleanText == "" {
		cleanText = strings.TrimSpace(stripHTML(st.Text))
	}
	title := strings.TrimSpace(st.StatusTitle)
	if title == "" && st.PageInfo != nil {
		title = strings.TrimSpace(st.PageInfo.Title)
	}
	if title == "" {
		title = cleanText
	}

	avatar := normalizeHTTPS(st.User.AvatarHD)
	if avatar == "" {
		avatar = normalizeHTTPS(st.User.ProfileImageURL)
	}

	media := contract.NewMediaData()
	media.Title = title
	media.Desc = cleanText
	if media.Desc == "" {
		media.Desc = title
	}
	media.Author = contract.Author{
		Name:   strings.TrimSpace(st.User.ScreenName),
		ID:     rawString(st.User.ID),
		Avatar: avatar,
	}
	media.CreateTime = contract.ParsePublishTime(st.CreatedAt)

	extra := map[string]any{}
	if st.Mid != "" {
		extra["mid"] = st.Mid
	} else if st.ID != "" {
		extra["mid"] = st.ID
	}
	if st.Bid != "" {
		extra["bid"] = st.Bid
	}
	if st.RegionName != "" {
		extra["ip_info"] = st.RegionName
	}

	var playCountRaw json.RawMessage
	if st.PageInfo != nil && st.PageInfo.MediaInfo != nil {
		playCountRaw = st.PageInfo.MediaInfo.OnlineUsers
	}
	if stats, hasStats := buildWeiboStats(playCountRaw, st.AttitudesCount, st.CommentsCount, st.RepostsCount); hasStats {
		extra["statistics"] = stats
	}
	media.Extra = extra

	// Case A: Video in page_info
	if st.PageInfo != nil {
		var streamHD, streamSD string
		var dur float64
		if st.PageInfo.MediaInfo != nil {
			streamHD = st.PageInfo.MediaInfo.StreamURLHD
			streamSD = st.PageInfo.MediaInfo.StreamURL
			dur = rawFloat(st.PageInfo.MediaInfo.Duration)
		}
		streams := buildQualityStreams(st.PageInfo.URLs, streamHD, streamSD)
		if len(streams) > 0 {
			chosen := selectPreferredStream(streams, requestedQuality)
			backups := make([]contract.VideoBackupItem, 0, len(streams))
			for _, s := range streams {
				backups = append(backups, s.item)
			}
			media.Type = contract.MediaTypeVideo
			media.URL = chosen.item.URL
			media.Quality = chosen.item.Quality
			media.Duration = contract.DurationSeconds(dur)
			media.Cover = extractPagePicURL(st.PageInfo.PagePic)
			media.VideoBackup = backups
			if st.PageInfo.ObjectID != "" {
				media.Extra["oid"] = st.PageInfo.ObjectID
			}
			return media, nil
		}
	}

	// Case B: Images / Live Photos in pics
	if len(st.Pics) > 0 {
		images := make([]string, 0, len(st.Pics))
		liveItems := make([]contract.LivePhotoItem, 0)
		for _, pic := range st.Pics {
			imgURL := normalizeHTTPS(pic.Large.URL)
			if imgURL == "" {
				imgURL = normalizeHTTPS(pic.URL)
			}
			if imgURL == "" {
				continue
			}
			images = append(images, imgURL)
			if vidURL := normalizeHTTPS(pic.VideoSrc); vidURL != "" {
				liveItems = append(liveItems, contract.LivePhotoItem{
					Image: imgURL,
					Video: vidURL,
				})
			}
		}
		if len(images) > 0 {
			media.Images = images
			media.Cover = images[0]
			if len(liveItems) > 0 {
				media.Type = contract.MediaTypeLive
				media.LivePhoto = liveItems
			} else {
				media.Type = contract.MediaTypeImage
			}
			return media, nil
		}
	}

	return nil, contract.ErrNotFound("该微博不包含可解析的视频或图集资源")
}

func extractPagePicURL(v any) string {
	switch val := v.(type) {
	case string:
		return normalizeHTTPS(val)
	case map[string]any:
		if u, ok := val["url"].(string); ok {
			return normalizeHTTPS(u)
		}
	}
	return ""
}

func buildWeiboStats(playRaw, diggRaw, commentRaw, shareRaw json.RawMessage) (contract.Statistics, bool) {
	var stats contract.Statistics
	var has bool
	if v, ok := parseCount(playRaw); ok {
		stats.PlayCount = contract.Int64(v)
		has = true
	}
	if v, ok := parseCount(diggRaw); ok {
		stats.DiggCount = contract.Int64(v)
		has = true
	}
	if v, ok := parseCount(commentRaw); ok {
		stats.CommentCount = contract.Int64(v)
		has = true
	}
	if v, ok := parseCount(shareRaw); ok {
		stats.ShareCount = contract.Int64(v)
		has = true
	}
	return stats, has
}

func parseCount(raw json.RawMessage) (int64, bool) {
	s := strings.TrimSpace(rawString(raw))
	if s == "" {
		return 0, false
	}
	s = strings.ReplaceAll(s, ",", "")
	s = strings.TrimSuffix(s, "+")
	multiplier := 1.0
	switch {
	case strings.HasSuffix(s, "亿"):
		multiplier = 1e8
		s = strings.TrimSuffix(s, "亿")
	case strings.HasSuffix(s, "万"):
		multiplier = 1e4
		s = strings.TrimSuffix(s, "万")
	}
	if multiplier > 1 {
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || f < 0 {
			return 0, false
		}
		return int64(f * multiplier), true
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func parseTimestampOrDate(candidates ...any) int64 {
	for _, c := range candidates {
		var s string
		switch v := c.(type) {
		case json.RawMessage:
			s = rawString(v)
		case string:
			s = strings.TrimSpace(v)
		}
		if s == "" {
			continue
		}
		if ts, err := strconv.ParseInt(s, 10, 64); err == nil && ts > 0 {
			return contract.NormalizeUnixSeconds(ts)
		}
		if ts := contract.ParsePublishTime(s); ts > 0 {
			return ts
		}
	}
	return 0
}

func rawString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var num json.Number
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&num); err == nil {
		return num.String()
	}
	return ""
}

func rawFloat(raw json.RawMessage) float64 {
	s := rawString(raw)
	if s == "" {
		return 0
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func rawInt64(raw json.RawMessage) int64 {
	s := rawString(raw)
	if s == "" {
		return 0
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

func stripHTML(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "<br />", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "<br>", "\n")
	return reHTMLTag.ReplaceAllString(s, "")
}

func normalizeHTTPS(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "//") {
		return "https:" + raw
	}
	if strings.HasPrefix(raw, "http://") {
		return "https://" + strings.TrimPrefix(raw, "http://")
	}
	return raw
}

func classifyError(msg string, err error) error {
	var appErr *contract.AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return contract.WrapError(contract.CodeGatewayTimeout, msg+"（请求超时）", err)
	}
	return contract.WrapError(contract.CodeInternalError, msg, err)
}
