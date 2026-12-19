// Package kuaishou implements the Kuaishou (快手) video and image-atlas parser
// conforming to Unified Video Parsing JSON Format 3.0.
package kuaishou

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	kuaishouPlatformName  = "kuaishou"
	kuaishouAcceptHeader  = "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8"
	kuaishouAcceptLang    = "zh-CN,zh;q=0.9,en;q=0.8"
	maxShortResolveHops   = 4
	maxHTMLRedirectHops   = 3
	maxRedirectDrainBytes = 4096
)

var (
	rePathContent   = regexp.MustCompile(`^/(?:fw/)?(short-video|long-video|photo)/([A-Za-z0-9_-]+)/?$`)
	reQueryWorkPath = regexp.MustCompile(`^/(?:(?:fw/)?(?:short-video|long-video|photo|video|story)(?:/[A-Za-z0-9_-]*)?/?)?$`)
	reBarePhotoID   = regexp.MustCompile(`^[A-Za-z0-9_-]{8,32}$`)
)

// Parser parses Kuaishou video, single-picture, and atlas links without requiring login cookies.
type Parser struct {
	client *httpx.Client
}

// New constructs a Kuaishou Parser backed by client (or httpx.NewDefaultClient() if nil).
func New(client *httpx.Client) *Parser {
	if client == nil {
		client = httpx.NewDefaultClient()
	}
	return &Parser{client: client}
}

// Info returns Kuaishou platform metadata and exact allowlist domains.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           kuaishouPlatformName,
		Label:          "快手",
		Domains:        shareurl.PlatformHosts(kuaishouPlatformName),
		LegacyPaths:    []string{"/api/kuaishou/ksjx.php"},
		RequiresCookie: false,
		SupportedTypes: []string{contract.MediaTypeVideo, contract.MediaTypeImage},
	}
}

// Match implements registry.Matcher using shareurl's exact host and rotating-subdomain rules.
func (p *Parser) Match(extractedURL string) bool {
	_, err := shareurl.ParseForPlatform(extractedURL, kuaishouPlatformName)
	return err == nil
}

// Parse resolves Kuaishou share links / copywriting and returns standardized 3.0 MediaData.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请输入有效的快手链接")
	}

	rawURL, bareID, err := resolveInput(req)
	if err != nil {
		return nil, err
	}

	var (
		workURL        string
		contentType    string
		contentID      string
		anonSessionJar = newCookieJar()
		credSessionJar = newCookieJar()
	)

	if rawURL != "" {
		// Stage 1: Validate domain, normalize rotating subdomains, and expand short links
		// without ever sending KUAISHOU_COOKIE or req.Cookie.
		resolveUA, _ := chooseUserAgents(rawURL)
		resolved, resErr := shareurl.Resolve(ctx, p.client, rawURL, kuaishouPlatformName, shareurl.ResolveOptions{
			UserAgent:             resolveUA,
			Accept:                kuaishouAcceptHeader,
			AcceptLanguage:        kuaishouAcceptLang,
			MaxHops:               maxShortResolveHops,
			CollectSessionCookies: true,
		})
		if resErr != nil {
			return nil, mapShareURLError("快手短链解析失败", resErr)
		}
		anonSessionJar.mergeMap(resolved.SessionCookies)

		// Stage 1.5: Verify the resolved URL points to a valid Kuaishou work page before fetching HTML.
		contentType, contentID = extractWorkContentIDAndType(resolved.Parsed.Parsed)
		if contentID == "" {
			return nil, contract.ErrBadRequest("无法识别的快手链接类型")
		}
		workURL = resolved.FinalURL
	} else {
		workURL = "https://www.kuaishou.com/short-video/" + bareID
		contentType = "short-video"
		contentID = bareID
	}

	baseCookie := resolveBusinessCookie(req)
	businessJar := parseCookiePairs(baseCookie)

	// Stage 2: Fetch work HTML with strict per-hop credential host scoping.
	primaryUA, secondaryUA := chooseUserAgents(workURL)
	finalURL, status, body, fetchErr := p.fetchWorkPage(ctx, workURL, primaryUA, businessJar, anonSessionJar, credSessionJar)
	if fetchErr != nil {
		return nil, mapFetchError(fetchErr)
	}

	if ft, fid := extractWorkContentIDAndTypeFromRaw(finalURL); fid != "" {
		contentType, contentID = ft, fid
	}

	var media *contract.MediaData
	if status >= 200 && status < 400 && len(body) > 0 {
		media = parseKuaishouHTML(string(body), contentID, contentType)
	}

	// Retry once on the resolved URL with alternate UA while maintaining strict credential scoping.
	if media == nil && finalURL != "" && status != http.StatusTooManyRequests && status < 500 {
		retryURL, retryStatus, retryBody, retryErr := p.fetchWorkPage(ctx, finalURL, secondaryUA, businessJar, anonSessionJar, credSessionJar)
		if retryErr != nil {
			if isShareURLPolicyError(retryErr) {
				return nil, mapShareURLError("快手页面跳转校验失败", retryErr)
			}
		} else if retryStatus >= 200 && retryStatus < 400 && len(retryBody) > 0 {
			if ft, fid := extractWorkContentIDAndTypeFromRaw(retryURL); fid != "" {
				contentType, contentID = ft, fid
			}
			media = parseKuaishouHTML(string(retryBody), contentID, contentType)
		}
	}

	if media != nil {
		media.Normalize()
		return registry.NewMediaResult(media), nil
	}

	if status == http.StatusTooManyRequests {
		return nil, contract.ErrTooManyRequests("快手请求受限，请稍后重试")
	}
	if status >= 500 {
		return nil, contract.ErrInternal("快手上游服务响应异常")
	}
	if contentID == "" {
		return nil, contract.ErrBadRequest("无法识别的快手链接类型")
	}
	return nil, contract.ErrNotFound("未找到有效媒体信息")
}

func resolveInput(req *registry.ParseRequest) (rawURL, bareID string, err error) {
	for _, candidate := range []string{req.URL, req.RawText} {
		if u, ok := httpx.ExtractURL(candidate); ok {
			return u, "", nil
		}
	}

	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = req.Param("photoId", req.Param("photo_id", ""))
	}
	if id != "" && reBarePhotoID.MatchString(id) {
		return "", id, nil
	}
	return "", "", contract.ErrBadRequest("请输入有效的快手链接")
}

func resolveBusinessCookie(req *registry.ParseRequest) string {
	var raw string
	if req != nil {
		raw = strings.TrimSpace(req.Cookie)
		if raw == "" {
			raw = strings.TrimSpace(req.Param("cookie", ""))
		}
	}
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("KUAISHOU_COOKIE"))
	}
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, raw)
}

func chooseUserAgents(rawURL string) (primary, secondary string) {
	if u, err := url.Parse(rawURL); err == nil {
		host := strings.ToLower(u.Hostname())
		if host == "www.kuaishou.com" {
			return httpx.DesktopUA, httpx.MobileUA
		}
	}
	return httpx.MobileUA, httpx.DesktopUA
}

// fetchWorkPage fetches a Kuaishou work HTML page using manual DoNoRedirect control (at most
// maxHTMLRedirectHops = 3). Every hop must remain within the "kuaishou" platform allowlist, and
// business cookies (KUAISHOU_COOKIE / req.Cookie) are attached ONLY when shareurl.AllowsCredentials
// returns true for the exact hop URL (strictly kuaishou.com / www.kuaishou.com / m.kuaishou.com).
func (p *Parser) fetchWorkPage(
	ctx context.Context,
	startURL string,
	userAgent string,
	businessJar *cookieJar,
	anonSessionJar *cookieJar,
	credSessionJar *cookieJar,
) (finalURL string, statusCode int, body []byte, err error) {
	current, err := shareurl.ParseForPlatform(startURL, kuaishouPlatformName)
	if err != nil {
		return startURL, 0, nil, err
	}

	seen := map[string]struct{}{
		current.RequestURL(): {},
	}

	for hop := 0; hop <= maxHTMLRedirectHops; hop++ {
		reqURL := current.RequestURL()
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if reqErr != nil {
			return current.URL, 0, nil, reqErr
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Accept", kuaishouAcceptHeader)
		req.Header.Set("Accept-Language", kuaishouAcceptLang)

		credAllowed := shareurl.AllowsCredentials(kuaishouPlatformName, reqURL)
		if cookieStr := formatScopedCookies(credAllowed, businessJar, anonSessionJar, credSessionJar); cookieStr != "" {
			req.Header.Set("Cookie", cookieStr)
		}

		resp, doErr := p.client.DoNoRedirect(req)
		if doErr != nil {
			return current.URL, 0, nil, doErr
		}

		for _, c := range resp.Cookies() {
			if credAllowed {
				credSessionJar.setSafe(c.Name, c.Value)
			} else {
				anonSessionJar.setSafe(c.Name, c.Value)
			}
		}

		if httpx.IsRedirectStatus(resp.StatusCode) {
			locs := resp.Header.Values("Location")
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRedirectDrainBytes))
			_ = resp.Body.Close()

			if len(locs) > 1 {
				return current.URL, resp.StatusCode, nil, shareurl.ErrMultipleLocations
			}
			if len(locs) == 0 {
				return current.URL, resp.StatusCode, nil, nil
			}
			loc := strings.Trim(locs[0], " \t")
			if loc == "" {
				return current.URL, resp.StatusCode, nil, nil
			}
			if hop == maxHTMLRedirectHops {
				return current.URL, resp.StatusCode, nil, shareurl.ErrTooManyHops
			}
			if len(loc) > shareurl.MaxURLLength || hasUnsafeLocationBytes(loc) {
				return current.URL, resp.StatusCode, nil, shareurl.ErrInvalidURL
			}

			nextRaw := loc
			lowerLoc := strings.ToLower(loc)
			if !strings.HasPrefix(lowerLoc, "http://") && !strings.HasPrefix(lowerLoc, "https://") {
				nextURL, parseErr := req.URL.Parse(loc)
				if parseErr != nil || nextURL == nil {
					return current.URL, resp.StatusCode, nil, shareurl.ErrInvalidURL
				}
				nextRaw = nextURL.String()
			}

			nextParsed, valErr := shareurl.ParseForPlatform(nextRaw, kuaishouPlatformName)
			if valErr != nil {
				return current.URL, resp.StatusCode, nil, valErr
			}

			nextReqURL := nextParsed.RequestURL()
			if _, visited := seen[nextReqURL]; visited {
				return current.URL, resp.StatusCode, nil, shareurl.ErrRedirectLoop
			}
			seen[nextReqURL] = struct{}{}
			current = nextParsed
			continue
		}

		data, readErr := httpx.ReadResponseBody(resp, p.client.MaxBodyBytes())
		return current.URL, resp.StatusCode, data, readErr
	}

	return current.URL, 0, nil, shareurl.ErrTooManyHops
}

func hasUnsafeLocationBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= 0x20 || b == 0x7f || b == '\\' {
			return true
		}
	}
	return false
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
		return contract.WrapError(contract.CodeGatewayTimeout, "快手短链解析超时", err)
	}
	if isShareURLPolicyError(err) {
		return contract.WrapError(contract.CodeBadRequest, "无效或不受支持的快手链接", err)
	}
	return contract.WrapError(contract.CodeInternalError, prefix, err)
}

func mapFetchError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return contract.WrapError(contract.CodeGatewayTimeout, "快手页面请求超时", err)
	}
	if isShareURLPolicyError(err) {
		return contract.WrapError(contract.CodeBadRequest, "快手页面跳转校验失败", err)
	}
	return contract.WrapError(contract.CodeInternalError, "快手页面内容获取失败", err)
}

type cookieJar struct {
	order  []string
	values map[string]string
}

func newCookieJar() *cookieJar {
	return &cookieJar{values: make(map[string]string)}
}

func parseCookiePairs(raw string) *cookieJar {
	j := newCookieJar()
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			continue
		}
		j.setSafe(part[:eq], part[eq+1:])
	}
	return j
}

func (j *cookieJar) setSafe(k, v string) {
	k = strings.TrimSpace(k)
	v = strings.TrimSpace(v)
	if k == "" || v == "" {
		return
	}
	for i := 0; i < len(k); i++ {
		if k[i] <= 0x20 || k[i] == 0x7f || k[i] == ';' || k[i] == '=' {
			return
		}
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] == 0x7f || v[i] == ';' {
			return
		}
	}
	if _, exists := j.values[k]; !exists {
		j.order = append(j.order, k)
	}
	j.values[k] = v
}

func (j *cookieJar) mergeMap(m map[string]string) {
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		j.setSafe(k, m[k])
	}
}

func formatScopedCookies(credAllowed bool, businessJar, anonSessionJar, credSessionJar *cookieJar) string {
	merged := newCookieJar()
	if credAllowed && businessJar != nil {
		for _, k := range businessJar.order {
			merged.setSafe(k, businessJar.values[k])
		}
	}
	if anonSessionJar != nil {
		for _, k := range anonSessionJar.order {
			merged.setSafe(k, anonSessionJar.values[k])
		}
	}
	if credAllowed && credSessionJar != nil {
		for _, k := range credSessionJar.order {
			merged.setSafe(k, credSessionJar.values[k])
		}
	}
	return formatCookiePairs(merged)
}

func formatCookiePairs(j *cookieJar) string {
	if j == nil || len(j.order) == 0 {
		return ""
	}
	parts := make([]string, 0, len(j.order))
	for _, k := range j.order {
		if v := j.values[k]; v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, "; ")
}

func extractWorkContentIDAndTypeFromRaw(rawURL string) (contentType, contentID string) {
	if rawURL == "" {
		return "", ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", ""
	}
	return extractWorkContentIDAndType(u)
}

// extractWorkContentIDAndType validates that u targets a Kuaishou work page
// (anchored ^/(?:fw/)?(short-video|long-video|photo)/([A-Za-z0-9_-]+)/?$ or a known
// Kuaishou work path carrying a valid photoId/photo_id query parameter).
func extractWorkContentIDAndType(u *url.URL) (contentType, contentID string) {
	if u == nil {
		return "", ""
	}
	if u.Path != u.EscapedPath() {
		return "", ""
	}
	if m := rePathContent.FindStringSubmatch(u.Path); len(m) == 3 {
		return m[1], m[2]
	}
	if reQueryWorkPath.MatchString(u.Path) {
		q := u.Query()
		for _, key := range []string{"photoId", "photo_id"} {
			if val := strings.TrimSpace(q.Get(key)); val != "" && reBarePhotoID.MatchString(val) {
				return "photo", val
			}
		}
	}
	return "", ""
}

func parseKuaishouHTML(html, contentID, contentType string) *contract.MediaData {
	if media := extractFromInitState(html, contentID); media != nil {
		return media
	}
	if media := extractFromApolloState(html, contentID, contentType); media != nil {
		return media
	}
	return nil
}

func extractFromInitState(html, contentID string) *contract.MediaData {
	rawObj, ok := extractAssignedObject(html, "window.INIT_STATE", "window.__INITIAL_STATE__")
	if !ok {
		return nil
	}

	var state map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawObj), &state); err != nil {
		cleaned := sanitizeInitStateJSON(rawObj)
		if err2 := json.Unmarshal([]byte(cleaned), &state); err2 != nil {
			return nil
		}
	}

	photo := selectInitStatePhoto(state, contentID)
	if photo == nil {
		return nil
	}
	return buildMediaFromInitPhoto(photo, contentID)
}

func sanitizeInitStateJSON(raw string) string {
	// Repair Kuaishou's known unescaped inner JSON errors without calling destructive stripslashes.
	replacer := strings.NewReplacer(
		`"{"err_msg":"launchApplication:fail"}"`, `"launchApplication:fail"`,
		`"{"err_msg":"system:access_denied"}"`, `"system:access_denied"`,
	)
	return sanitizeJSObjectToJSON(replacer.Replace(raw))
}

type initStateEntry struct {
	Fid   any             `json:"fid"`
	Photo *initStatePhoto `json:"photo"`
}

type initStatePhoto struct {
	ID            any            `json:"id"`
	PhotoID       any            `json:"photoId"`
	PhotoType     string         `json:"photoType"`
	SinglePicture bool           `json:"singlePicture"`
	Caption       string         `json:"caption"`
	UserName      string         `json:"userName"`
	UserID        any            `json:"userId"`
	UserEid       string         `json:"userEid"`
	KwaiID        string         `json:"kwaiId"`
	HeadURL       string         `json:"headUrl"`
	HeadURLs      []ksURLNode    `json:"headUrls"`
	CoverURLs     []ksURLNode    `json:"coverUrls"`
	WebpCoverURLs []ksURLNode    `json:"webpCoverUrls"`
	MainMvURLs    []ksURLNode    `json:"mainMvUrls"`
	Duration      int64          `json:"duration"`
	Width         int            `json:"width"`
	Height        int            `json:"height"`
	Timestamp     int64          `json:"timestamp"`
	LikeCount     any            `json:"likeCount"`
	ViewCount     any            `json:"viewCount"`
	CommentCount  any            `json:"commentCount"`
	ShareCount    any            `json:"shareCount"`
	Music         *ksMusicSource `json:"music"`
	SoundTrack    *ksMusicSource `json:"soundTrack"`
	ExtParams     *ksExtParams   `json:"ext_params"`
	Manifest      *ksManifest    `json:"manifest"`
}

type ksURLNode struct {
	Cdn string `json:"cdn"`
	URL string `json:"url"`
}

type ksMusicSource struct {
	Name       string      `json:"name"`
	Artist     string      `json:"artist"`
	UserName   string      `json:"userName"`
	ImageURLs  []ksURLNode `json:"imageUrls"`
	AvatarURLs []ksURLNode `json:"avatarUrls"`
	AudioURLs  []ksURLNode `json:"audioUrls"`
}

type ksExtParams struct {
	Atlas *ksAtlas `json:"atlas"`
}

type ksAtlas struct {
	List         []string    `json:"list"`
	Cdn          []string    `json:"cdn"`
	CdnList      []ksCdnNode `json:"cdnList"`
	Music        string      `json:"music"`
	MusicCdnList []ksCdnNode `json:"musicCdnList"`
}

type ksCdnNode struct {
	Cdn string `json:"cdn"`
}

type ksManifest struct {
	AdaptationSet []ksAdaptationSet `json:"adaptationSet"`
}

type ksAdaptationSet struct {
	Duration       int64              `json:"duration"`
	Representation []ksRepresentation `json:"representation"`
}

type ksRepresentation struct {
	URL          string   `json:"url"`
	BackupURL    []string `json:"backupUrl"`
	Width        int      `json:"width"`
	Height       int      `json:"height"`
	AvgBitrate   int64    `json:"avgBitrate"`
	MaxBitrate   int64    `json:"maxBitrate"`
	QualityType  string   `json:"qualityType"`
	QualityLabel string   `json:"qualityLabel"`
	FileSize     int64    `json:"fileSize"`
	VideoCodec   string   `json:"videoCodec"`
}

func selectInitStatePhoto(state map[string]json.RawMessage, contentID string) *initStatePhoto {
	var fallback *initStatePhoto
	for key, raw := range state {
		var entry initStateEntry
		if err := json.Unmarshal(raw, &entry); err != nil || entry.Photo == nil {
			continue
		}
		p := entry.Photo
		if !hasInitPhotoContent(p) {
			continue
		}
		pid := anyToString(p.PhotoID)
		if pid == "" {
			pid = anyToString(p.ID)
		}
		if contentID != "" && pid == contentID {
			return p
		}
		if strings.HasPrefix(key, "tusjoh") && fallback == nil {
			fallback = p
		} else if fallback == nil {
			fallback = p
		}
	}
	return fallback
}

func hasInitPhotoContent(p *initStatePhoto) bool {
	if p == nil {
		return false
	}
	if p.ExtParams != nil && p.ExtParams.Atlas != nil && len(p.ExtParams.Atlas.List) > 0 {
		return true
	}
	if len(p.MainMvURLs) > 0 || len(p.CoverURLs) > 0 {
		return true
	}
	if p.Manifest != nil && len(p.Manifest.AdaptationSet) > 0 {
		return true
	}
	return false
}

func buildMediaFromInitPhoto(p *initStatePhoto, contentID string) *contract.MediaData {
	media := contract.NewMediaData()
	caption := strings.TrimSpace(p.Caption)
	media.Title = caption
	media.Desc = caption

	authorID := anyToString(p.UserID)
	if authorID == "" {
		authorID = firstNonEmpty(p.UserEid, p.KwaiID)
	}
	avatar := toHTTPS(p.HeadURL)
	if avatar == "" && len(p.HeadURLs) > 0 {
		avatar = toHTTPS(p.HeadURLs[0].URL)
	}
	media.Author = contract.Author{
		Name:   strings.TrimSpace(p.UserName),
		ID:     authorID,
		Avatar: avatar,
	}

	cover := ""
	if len(p.CoverURLs) > 0 {
		cover = toHTTPS(p.CoverURLs[0].URL)
	} else if len(p.WebpCoverURLs) > 0 {
		cover = toHTTPS(p.WebpCoverURLs[0].URL)
	}
	media.Cover = cover
	media.CreateTime = p.Timestamp

	// Extract music metadata into standard 3.0 Music struct {title, author, url, cover}.
	musicSrc := p.Music
	if musicSrc == nil {
		musicSrc = p.SoundTrack
	}
	if musicSrc != nil {
		musicCover := ""
		if len(musicSrc.ImageURLs) > 0 {
			musicCover = toHTTPS(musicSrc.ImageURLs[0].URL)
		} else if len(musicSrc.AvatarURLs) > 0 {
			musicCover = toHTTPS(musicSrc.AvatarURLs[0].URL)
		}
		musicURL := ""
		if len(musicSrc.AudioURLs) > 0 {
			musicURL = toHTTPS(musicSrc.AudioURLs[0].URL)
		}
		media.Music = contract.Music{
			Title:  strings.TrimSpace(musicSrc.Name),
			Author: strings.TrimSpace(firstNonEmpty(musicSrc.Artist, musicSrc.UserName)),
			URL:    musicURL,
			Cover:  musicCover,
		}
	}

	// Build extra metadata & statistics.
	photoID := firstNonEmpty(anyToString(p.PhotoID), anyToString(p.ID), contentID)
	if photoID != "" {
		media.Extra["photo_id"] = photoID
	}
	if stats, ok := buildKSStats(
		parseFlexibleCount(p.ViewCount),
		parseFlexibleCount(p.LikeCount),
		parseFlexibleCount(p.CommentCount),
		parseFlexibleCount(p.ShareCount),
	); ok {
		media.Extra["statistics"] = stats
	}

	// 1. Multi-image atlas
	if p.ExtParams != nil && p.ExtParams.Atlas != nil && len(p.ExtParams.Atlas.List) > 0 {
		atlas := p.ExtParams.Atlas
		imgCDN := pickAtlasCDN(atlas.CdnList, atlas.Cdn, "tx2.a.yximgs.com")
		images := make([]string, 0, len(atlas.List))
		for _, itemPath := range atlas.List {
			u := buildCDNURL(imgCDN, itemPath)
			if u != "" {
				images = append(images, u)
			}
		}
		if len(images) == 0 {
			return nil
		}
		if media.Music.URL == "" && strings.TrimSpace(atlas.Music) != "" {
			musicCDN := pickAtlasCDN(atlas.MusicCdnList, atlas.Cdn, "txmov2.a.kwimgs.com")
			media.Music.URL = buildCDNURL(musicCDN, atlas.Music)
		}
		if media.Cover == "" {
			media.Cover = images[0]
		}
		media.Type = contract.MediaTypeImage
		media.Images = images
		return media
	}

	// 2. Single picture
	isSinglePic := strings.EqualFold(p.PhotoType, "SINGLE_PICTURE") || p.SinglePicture
	if isSinglePic && len(p.MainMvURLs) == 0 {
		if media.Cover == "" {
			return nil
		}
		media.Type = contract.MediaTypeImage
		media.Images = []string{media.Cover}
		return media
	}

	// 3. Video
	primaryURL, quality, size, durationMS, backups := extractInitVideoStreams(p)
	if primaryURL == "" {
		return nil
	}
	media.Type = contract.MediaTypeVideo
	media.URL = primaryURL
	media.Quality = quality
	media.Size = size
	if durationMS <= 0 {
		durationMS = p.Duration
	}
	media.Duration = contract.DurationMillis(durationMS)
	if len(backups) > 0 {
		media.VideoBackup = backups
	}
	return media
}

func extractInitVideoStreams(p *initStatePhoto) (primaryURL, quality string, size, durationMS int64, backups []contract.VideoBackupItem) {
	seen := make(map[string]bool)
	addBackup := func(item contract.VideoBackupItem) {
		if item.URL == "" || seen[item.URL] {
			return
		}
		seen[item.URL] = true
		item.Normalize()
		backups = append(backups, item)
	}

	for _, node := range p.MainMvURLs {
		u := toHTTPS(node.URL)
		if u == "" {
			continue
		}
		if primaryURL == "" {
			primaryURL = u
		}
		addBackup(contract.VideoBackupItem{
			URL:    u,
			Width:  p.Width,
			Height: p.Height,
			Format: "mp4",
		})
	}

	if p.Manifest != nil {
		for _, set := range p.Manifest.AdaptationSet {
			if durationMS <= 0 && set.Duration > 0 {
				durationMS = set.Duration
			}
			for _, rep := range set.Representation {
				u := toHTTPS(rep.URL)
				if u == "" && len(rep.BackupURL) > 0 {
					u = toHTTPS(rep.BackupURL[0])
				}
				if u == "" {
					continue
				}
				qLabel := firstNonEmpty(rep.QualityLabel, rep.QualityType)
				bitrate := rep.AvgBitrate
				if bitrate <= 0 {
					bitrate = rep.MaxBitrate
				}
				if primaryURL == "" {
					primaryURL = u
					quality = qLabel
					size = rep.FileSize
				} else if quality == "" && u == primaryURL {
					quality = qLabel
					if size <= 0 {
						size = rep.FileSize
					}
				}
				codec := normalizeCodec(rep.VideoCodec)
				addBackup(contract.VideoBackupItem{
					Label:    qLabel,
					Quality:  qLabel,
					URL:      u,
					BitRate:  bitrate,
					Width:    firstPositiveInt(rep.Width, p.Width),
					Height:   firstPositiveInt(rep.Height, p.Height),
					Format:   "mp4",
					Codec:    codec,
					GearName: rep.QualityType,
					Size:     rep.FileSize,
				})
				for _, bu := range rep.BackupURL {
					buHTTPS := toHTTPS(bu)
					if buHTTPS != "" {
						addBackup(contract.VideoBackupItem{
							Label:    qLabel,
							Quality:  qLabel,
							URL:      buHTTPS,
							BitRate:  bitrate,
							Width:    firstPositiveInt(rep.Width, p.Width),
							Height:   firstPositiveInt(rep.Height, p.Height),
							Format:   "mp4",
							Codec:    codec,
							GearName: rep.QualityType,
							Size:     rep.FileSize,
						})
					}
				}
			}
		}
	}

	if quality == "" && (p.Width > 0 || p.Height > 0) {
		quality = inferQualityLabel(p.Width, p.Height)
	}
	if len(backups) <= 1 {
		backups = nil
	}
	return primaryURL, quality, size, durationMS, backups
}

type apolloRef struct {
	ID  string `json:"id"`
	Ref string `json:"$ref"`
}

type apolloPhoto struct {
	ID            string          `json:"id"`
	Caption       string          `json:"caption"`
	CoverURL      string          `json:"coverUrl"`
	PhotoURL      string          `json:"photoUrl"`
	Duration      int64           `json:"duration"`
	Timestamp     int64           `json:"timestamp"`
	Width         int             `json:"width"`
	Height        int             `json:"height"`
	RealLikeCount any             `json:"realLikeCount"`
	LikeCount     any             `json:"likeCount"`
	ViewCount     any             `json:"viewCount"`
	ImgURLs       []string        `json:"imgUrls"`
	Author        json.RawMessage `json:"author"`
	ManifestH265  *apolloManifest `json:"manifestH265"`
	Manifest      *apolloManifest `json:"manifest"`
}

type apolloManifest struct {
	JSON *ksManifest `json:"json"`
	ksManifest
}

func (m *apolloManifest) unwrap() *ksManifest {
	if m == nil {
		return nil
	}
	if m.JSON != nil && len(m.JSON.AdaptationSet) > 0 {
		return m.JSON
	}
	if len(m.AdaptationSet) > 0 {
		return &m.ksManifest
	}
	return nil
}

type apolloAuthor struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	HeaderURL string `json:"headerUrl"`
}

func extractFromApolloState(html, contentID, contentType string) *contract.MediaData {
	rawObj, ok := extractAssignedObject(html, "window.__APOLLO_STATE__")
	if !ok {
		return nil
	}
	sanitized := sanitizeJSObjectToJSON(rawObj)

	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(sanitized), &root); err != nil {
		return nil
	}

	clientMap := root
	if rawDefault, hasDefault := root["defaultClient"]; hasDefault {
		var dc map[string]json.RawMessage
		if err := json.Unmarshal(rawDefault, &dc); err == nil && len(dc) > 0 {
			clientMap = dc
		}
	}

	photoRaw, foundKey := findApolloPhotoRaw(clientMap, contentID)
	if len(photoRaw) == 0 {
		return nil
	}

	var photo apolloPhoto
	if err := json.Unmarshal(photoRaw, &photo); err != nil {
		return nil
	}

	author := findApolloAuthor(clientMap, photo.Author)
	media := contract.NewMediaData()
	caption := strings.TrimSpace(photo.Caption)
	media.Title = caption
	media.Desc = caption
	media.Author = contract.Author{
		Name:   strings.TrimSpace(author.Name),
		ID:     strings.TrimSpace(author.ID),
		Avatar: toHTTPS(author.HeaderURL),
	}
	media.Cover = toHTTPS(photo.CoverURL)
	media.CreateTime = photo.Timestamp

	pid := firstNonEmpty(photo.ID, contentID, strings.TrimPrefix(foundKey, "VisionVideoDetailPhoto:"))
	if pid != "" {
		media.Extra["photo_id"] = pid
	}
	likePtr := parseFlexibleCount(photo.RealLikeCount)
	if likePtr == nil {
		likePtr = parseFlexibleCount(photo.LikeCount)
	}
	viewPtr := parseFlexibleCount(photo.ViewCount)
	if stats, ok := buildKSStats(viewPtr, likePtr, nil, nil); ok {
		media.Extra["statistics"] = stats
	}

	// Image / photo post in Apollo state
	if len(photo.ImgURLs) > 0 {
		imgs := make([]string, 0, len(photo.ImgURLs))
		for _, u := range photo.ImgURLs {
			if cu := toHTTPS(u); cu != "" {
				imgs = append(imgs, cu)
			}
		}
		if len(imgs) > 0 {
			media.Type = contract.MediaTypeImage
			media.Images = imgs
			if media.Cover == "" {
				media.Cover = imgs[0]
			}
			return media
		}
	}
	if contentType == "photo" && photo.PhotoURL != "" && photo.ManifestH265.unwrap() == nil && photo.Manifest.unwrap() == nil && photo.Duration <= 0 {
		// Legacy photo route when photoUrl holds a single picture URL.
		if !strings.Contains(strings.ToLower(photo.PhotoURL), ".mp4") && !strings.Contains(strings.ToLower(photo.PhotoURL), ".m3u8") {
			imgURL := toHTTPS(photo.PhotoURL)
			media.Type = contract.MediaTypeImage
			media.Images = []string{imgURL}
			if media.Cover == "" {
				media.Cover = imgURL
			}
			return media
		}
	}

	// Video post in Apollo state
	fakeInit := &initStatePhoto{
		Width:    photo.Width,
		Height:   photo.Height,
		Duration: photo.Duration,
	}
	if photo.PhotoURL != "" {
		fakeInit.MainMvURLs = []ksURLNode{{URL: photo.PhotoURL}}
	}
	if m265 := photo.ManifestH265.unwrap(); m265 != nil {
		fakeInit.Manifest = m265
		// For long-video or H265 manifest, prefer H265 representation URL when photoUrl is empty.
		if contentType == "long-video" && len(m265.AdaptationSet) > 0 && len(m265.AdaptationSet[0].Representation) > 0 {
			rep := m265.AdaptationSet[0].Representation[0]
			u := firstNonEmpty(rep.URL, firstSliceItem(rep.BackupURL))
			if u != "" {
				fakeInit.MainMvURLs = append([]ksURLNode{{URL: u}}, fakeInit.MainMvURLs...)
			}
		}
	} else if m264 := photo.Manifest.unwrap(); m264 != nil {
		fakeInit.Manifest = m264
	}

	primaryURL, quality, size, durationMS, backups := extractInitVideoStreams(fakeInit)
	if primaryURL == "" {
		return nil
	}
	media.Type = contract.MediaTypeVideo
	media.URL = primaryURL
	media.Quality = quality
	media.Size = size
	if durationMS <= 0 {
		durationMS = photo.Duration
	}
	media.Duration = contract.DurationMillis(durationMS)
	if len(backups) > 0 {
		media.VideoBackup = backups
	}
	return media
}

func findApolloPhotoRaw(clientMap map[string]json.RawMessage, contentID string) (json.RawMessage, string) {
	if contentID != "" {
		exactKey := "VisionVideoDetailPhoto:" + contentID
		if raw, ok := clientMap[exactKey]; ok {
			return raw, exactKey
		}
	}
	for k, raw := range clientMap {
		if strings.HasPrefix(k, "VisionVideoDetailPhoto:") {
			return raw, k
		}
	}
	return nil, ""
}

func findApolloAuthor(clientMap map[string]json.RawMessage, rawAuthorField json.RawMessage) apolloAuthor {
	if len(rawAuthorField) > 0 {
		var ref apolloRef
		if err := json.Unmarshal(rawAuthorField, &ref); err == nil {
			refKey := firstNonEmpty(ref.ID, ref.Ref)
			if refKey != "" {
				if raw, ok := clientMap[refKey]; ok {
					var a apolloAuthor
					if json.Unmarshal(raw, &a) == nil && (a.Name != "" || a.ID != "") {
						return a
					}
				}
			}
		}
		var inline apolloAuthor
		if json.Unmarshal(rawAuthorField, &inline) == nil && inline.Name != "" {
			return inline
		}
	}
	for k, raw := range clientMap {
		if strings.HasPrefix(k, "VisionVideoDetailAuthor:") {
			var a apolloAuthor
			if json.Unmarshal(raw, &a) == nil {
				if a.ID == "" {
					a.ID = strings.TrimPrefix(k, "VisionVideoDetailAuthor:")
				}
				return a
			}
		}
	}
	return apolloAuthor{}
}

// extractAssignedObject locates `marker = { ... }` in HTML/JS using balanced brace scanning.
func extractAssignedObject(html string, markers ...string) (string, bool) {
	for _, marker := range markers {
		searchFrom := 0
		for searchFrom < len(html) {
			idx := strings.Index(html[searchFrom:], marker)
			if idx < 0 {
				break
			}
			pos := searchFrom + idx + len(marker)
			searchFrom = pos

			for pos < len(html) && (html[pos] == ' ' || html[pos] == '\t' || html[pos] == '\r' || html[pos] == '\n') {
				pos++
			}
			if pos >= len(html) || html[pos] != '=' {
				continue
			}
			pos++
			for pos < len(html) && (html[pos] == ' ' || html[pos] == '\t' || html[pos] == '\r' || html[pos] == '\n') {
				pos++
			}
			if pos >= len(html) || html[pos] != '{' {
				continue
			}
			if obj, ok := scanBalancedBraces(html[pos:]); ok {
				return obj, true
			}
		}
	}
	return "", false
}

func scanBalancedBraces(s string) (string, bool) {
	if len(s) == 0 || s[0] != '{' {
		return "", false
	}
	depth := 0
	var quote byte
	escaped := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}

		switch ch {
		case '"', '\'':
			quote = ch
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[:i+1], true
			}
		}
	}
	return "", false
}

// sanitizeJSObjectToJSON converts non-JSON JS constructs (`undefined`, `function(...){...}`, trailing commas)
// into valid JSON while leaving string literals completely untouched.
func sanitizeJSObjectToJSON(src string) string {
	var out strings.Builder
	out.Grow(len(src))

	var quote byte
	escaped := false
	n := len(src)

	for i := 0; i < n; i++ {
		ch := src[i]
		if quote != 0 {
			out.WriteByte(ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}

		if ch == '"' {
			quote = ch
			out.WriteByte(ch)
			continue
		}

		// Replace `undefined` outside string literals with `null`.
		if ch == 'u' && i+9 <= n && src[i:i+9] == "undefined" &&
			!isIdentChar(byteAt(src, i-1)) && !isIdentChar(byteAt(src, i+9)) {
			out.WriteString("null")
			i += 8
			continue
		}

		// Replace `function(...) { ... }` (including nested braces) outside string literals with `null`.
		if ch == 'f' && i+8 <= n && src[i:i+8] == "function" &&
			!isIdentChar(byteAt(src, i-1)) && !isIdentChar(byteAt(src, i+8)) {
			if endIdx, ok := skipJSFunction(src, i); ok {
				out.WriteString("null")
				i = endIdx
				continue
			}
		}

		// Strip trailing comma before `}` or `]`.
		if ch == ',' {
			j := i + 1
			for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n') {
				j++
			}
			if j < n && (src[j] == '}' || src[j] == ']') {
				continue
			}
		}

		out.WriteByte(ch)
	}
	return out.String()
}

func skipJSFunction(src string, start int) (int, bool) {
	n := len(src)
	i := start + 8
	for i < n && src[i] != '(' {
		i++
	}
	if i >= n {
		return 0, false
	}
	// Skip parameter list (...)
	parenDepth := 0
	var quote byte
	escaped := false
	for ; i < n; i++ {
		ch := src[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == '(' {
			parenDepth++
		} else if ch == ')' {
			parenDepth--
			if parenDepth == 0 {
				i++
				break
			}
		}
	}
	for i < n && (src[i] == ' ' || src[i] == '\t' || src[i] == '\r' || src[i] == '\n') {
		i++
	}
	if i >= n || src[i] != '{' {
		return 0, false
	}
	body, ok := scanBalancedBraces(src[i:])
	if !ok {
		return 0, false
	}
	return i + len(body) - 1, true
}

func byteAt(s string, idx int) byte {
	if idx < 0 || idx >= len(s) {
		return 0
	}
	return s[idx]
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func pickAtlasCDN(nodes []ksCdnNode, plain []string, fallback string) string {
	for _, n := range nodes {
		if c := strings.TrimSpace(n.Cdn); c != "" {
			return c
		}
	}
	for _, c := range plain {
		if c = strings.TrimSpace(c); c != "" {
			return c
		}
	}
	return fallback
}

func buildCDNURL(cdn, itemPath string) string {
	itemPath = strings.TrimSpace(itemPath)
	if itemPath == "" {
		return ""
	}
	if strings.HasPrefix(itemPath, "http://") || strings.HasPrefix(itemPath, "https://") {
		return toHTTPS(itemPath)
	}
	cdn = strings.Trim(strings.TrimSpace(cdn), "/")
	if cdn == "" {
		return ""
	}
	if !strings.HasPrefix(cdn, "http://") && !strings.HasPrefix(cdn, "https://") {
		cdn = "https://" + cdn
	} else {
		cdn = toHTTPS(cdn)
	}
	return cdn + "/" + strings.TrimLeft(itemPath, "/")
}

func toHTTPS(raw string) string {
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

func buildKSStats(play, digg, comment, share *int64) (contract.Statistics, bool) {
	var s contract.Statistics
	has := false
	if play != nil && *play >= 0 {
		s.PlayCount = contract.Int64(*play)
		has = true
	}
	if digg != nil && *digg >= 0 {
		s.DiggCount = contract.Int64(*digg)
		has = true
	}
	if comment != nil && *comment >= 0 {
		s.CommentCount = contract.Int64(*comment)
		has = true
	}
	if share != nil && *share >= 0 {
		s.ShareCount = contract.Int64(*share)
		has = true
	}
	return s, has
}

func parseFlexibleCount(v any) *int64 {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case float64:
		if val >= 0 {
			n := int64(val)
			return &n
		}
	case int64:
		if val >= 0 {
			return &val
		}
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return nil
		}
		multiplier := 1.0
		switch {
		case strings.HasSuffix(s, "万") || strings.HasSuffix(strings.ToLower(s), "w"):
			multiplier = 10000
			s = strings.TrimRight(strings.TrimSuffix(s, "万"), "wW")
		case strings.HasSuffix(s, "亿"):
			multiplier = 100000000
			s = strings.TrimSuffix(s, "亿")
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && f >= 0 {
			n := int64(f * multiplier)
			return &n
		}
	}
	return nil
}

func anyToString(v any) string {
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case float64:
		return strconv.FormatInt(int64(val), 10)
	case int64:
		return strconv.FormatInt(val, 10)
	case int:
		return strconv.Itoa(val)
	case json.Number:
		return val.String()
	default:
		return fmt.Sprintf("%v", val)
	}
}

func normalizeCodec(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(lower, "265") || strings.Contains(lower, "hevc"):
		return "h265"
	case strings.Contains(lower, "264") || strings.Contains(lower, "avc"):
		return "h264"
	case strings.Contains(lower, "av1"):
		return "av1"
	default:
		return lower
	}
}

func inferQualityLabel(width, height int) string {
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
	case shortSide >= 480:
		return "480p"
	case shortSide > 0:
		return "360p"
	default:
		return ""
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstSliceItem(s []string) string {
	if len(s) > 0 {
		return s[0]
	}
	return ""
}

func firstPositiveInt(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}
