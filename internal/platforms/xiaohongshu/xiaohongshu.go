// Package xiaohongshu implements the Xiaohongshu (小红书) video, original image-atlas,
// and Live Photo parser conforming to Unified Video Parsing JSON Format 3.0.
package xiaohongshu

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

var (
	reNoteIDPatterns = []*regexp.Regexp{
		regexp.MustCompile(`/discovery/item/([a-zA-Z0-9]{16,36})`),
		regexp.MustCompile(`/explore/([a-zA-Z0-9]{16,36})`),
		regexp.MustCompile(`/user/profile/[a-zA-Z0-9]+/([a-zA-Z0-9]{16,36})`),
		regexp.MustCompile(`/item/([a-zA-Z0-9]{16,36})`),
		regexp.MustCompile(`/note/([a-zA-Z0-9]{16,36})`),
	}
	reBareNoteID = regexp.MustCompile(`^[a-zA-Z0-9]{16,36}$`)

	reXsecTokenJSON  = regexp.MustCompile(`"xsec_token"\s*:\s*"([^"]+)"`)
	reXsecTokenQuery = regexp.MustCompile(`(?:xsec_token|token)=([^&"'\s<>]+)`)

	reImgOssSG       = regexp.MustCompile(`/oss-sg/([a-zA-Z0-9_]+)/([a-zA-Z0-9_-]+)!`)
	reImgDirBang     = regexp.MustCompile(`/([a-zA-Z0-9_]+)/([a-zA-Z0-9_-]+)!`)
	reImgKnownDir    = regexp.MustCompile(`(notes_pre_post|spectrum|notes_uhdr)/([a-zA-Z0-9_-]+)`)
	reImgSimpleBang  = regexp.MustCompile(`/([a-zA-Z0-9_-]+)!`)
	reHex32          = regexp.MustCompile(`^[a-fA-F0-9]{32}$`)
	reDigitsOnly     = regexp.MustCompile(`^\d+$`)
)

// Parser parses Xiaohongshu video, image-atlas, and Live Photo notes.
type Parser struct {
	client *httpx.Client
}

// New constructs a Xiaohongshu Parser backed by client (or httpx.NewDefaultClient() if nil).
func New(client *httpx.Client) *Parser {
	if client == nil {
		client = httpx.NewDefaultClient()
	}
	return &Parser{client: client}
}

// Info returns Xiaohongshu platform metadata and routing rules.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "xiaohongshu",
		Label:          "小红书",
		Domains:        []string{"xiaohongshu.com", "xhslink.com", "xhs.com", "xiaohongshu", "xhs"},
		LegacyPaths:    []string{"/api/xiaohongshu/xhsjx.php"},
		RequiresCookie: false,
		SupportedTypes: []string{contract.MediaTypeVideo, contract.MediaTypeImage, contract.MediaTypeLive},
	}
}

// Parse resolves Xiaohongshu share text / short links and returns standardized 3.0 MediaData.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请输入有效的小红书链接")
	}

	rawURL, err := resolveInputURL(req)
	if err != nil {
		return nil, err
	}
	normalizedURL := normalizeXHSHost(rawURL)

	cookie := strings.TrimSpace(req.Cookie)
	if cookie == "" {
		cookie = strings.TrimSpace(os.Getenv("XIAOHONGSHU_COOKIE"))
	}

	targetURL, noteID, capturedToken, sessionCookie, err := p.resolveTargetNote(ctx, normalizedURL, cookie)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, contract.WrapError(contract.CodeGatewayTimeout, "小红书链接解析超时", err)
		}
		return nil, contract.WrapError(contract.CodeInternalError, "小红书短链解析失败", err)
	}
	if noteID == "" {
		return nil, contract.ErrBadRequest("链接格式错误，无法提取小红书笔记ID")
	}

	// Strategy 1: Fetch note page with Desktop UA (carrying any redirect session cookies).
	htmlBytes, status, fetchErr := p.fetchHTML(ctx, targetURL, httpx.DesktopUA, sessionCookie)
	if fetchErr != nil {
		if errors.Is(fetchErr, context.DeadlineExceeded) {
			return nil, contract.WrapError(contract.CodeGatewayTimeout, "小红书请求超时", fetchErr)
		}
		return nil, contract.WrapError(contract.CodeInternalError, "小红书页面请求失败", fetchErr)
	}
	firstHTML := string(htmlBytes)
	media := extractMediaFromHTML(firstHTML, noteID)

	// Strategy 2: Stateless fallback retry with Android Mobile UA.
	if media == nil {
		retryBytes, _, retryErr := p.fetchHTML(ctx, targetURL, httpx.AndroidUA, sessionCookie)
		if retryErr == nil && len(retryBytes) > 0 {
			media = extractMediaFromHTML(string(retryBytes), noteID)
		}
	}

	// Strategy 3: Discovery item fallback carrying xsec_token when present.
	if media == nil {
		token := firstNonEmpty(
			extractTokenFromURL(targetURL),
			capturedToken,
			extractTokenFromHTML(firstHTML),
		)
		if token != "" {
			discoveryURL := buildDiscoveryURL(targetURL, noteID, token)
			apiBytes, _, apiErr := p.fetchHTML(ctx, discoveryURL, httpx.AndroidUA, sessionCookie)
			if apiErr == nil && len(apiBytes) > 0 {
				media = extractMediaFromHTML(string(apiBytes), noteID)
			}
		}
	}

	if media != nil {
		media.Normalize()
		return registry.NewMediaResult(media), nil
	}

	if status == http.StatusTooManyRequests {
		return nil, contract.ErrTooManyRequests("小红书请求受限，请稍后重试")
	}
	if status >= 500 {
		return nil, contract.ErrInternal("小红书上游服务响应异常")
	}
	return nil, contract.ErrNotFound("解析失败，未找到有效的小红书笔记内容")
}

func resolveInputURL(req *registry.ParseRequest) (string, error) {
	for _, candidate := range []string{req.URL, req.RawText} {
		if u, ok := httpx.ExtractURL(candidate); ok {
			parsed, err := url.Parse(u)
			if err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Hostname() != "" {
				return u, nil
			}
		}
	}

	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = req.Param("note_id", req.Param("item_id", ""))
	}
	if id != "" && reBareNoteID.MatchString(id) {
		return "https://www.xiaohongshu.com/explore/" + id, nil
	}
	return "", contract.ErrBadRequest("请输入有效的小红书链接")
}

// normalizeXHSHost safely normalizes the short-domain `xhs.com` (and its subdomains)
// to `xhslink.com` at the parsed URL hostname level without corrupting paths or query strings.
func normalizeXHSHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	host := strings.ToLower(u.Hostname())
	var newHost string
	switch {
	case host == "xhs.com":
		newHost = "xhslink.com"
	case strings.HasSuffix(host, ".xhs.com"):
		newHost = strings.TrimSuffix(host, ".xhs.com") + ".xhslink.com"
	default:
		return rawURL
	}
	if port := u.Port(); port != "" {
		u.Host = net.JoinHostPort(newHost, port)
	} else {
		u.Host = newHost
	}
	return u.String()
}

// resolveTargetNote extracts noteID directly if present, otherwise steps through redirects
// one hop at a time and stops immediately once a hop contains a valid note ID (avoiding subsequent login redirects).
func (p *Parser) resolveTargetNote(ctx context.Context, startURL, cookie string) (targetURL, noteID, xsecToken, mergedCookie string, err error) {
	xsecToken = extractTokenFromURL(startURL)
	if id := extractNoteID(startURL); id != "" {
		return startURL, id, xsecToken, cookie, nil
	}

	jar := parseSimpleCookies(cookie)
	current := startURL
	for hop := 0; hop < 8; hop++ {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if reqErr != nil {
			return current, "", xsecToken, jar.format(), reqErr
		}
		req.Header.Set("User-Agent", httpx.DesktopUA)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
		if cStr := jar.format(); cStr != "" {
			req.Header.Set("Cookie", cStr)
		}

		resp, doErr := p.client.DoNoRedirect(req)
		if doErr != nil {
			return current, "", xsecToken, jar.format(), doErr
		}
		for _, c := range resp.Cookies() {
			if c.Name != "" && c.Value != "" {
				jar.set(c.Name, c.Value)
			}
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		if resp.StatusCode < 300 || resp.StatusCode >= 400 {
			return current, extractNoteID(current), xsecToken, jar.format(), nil
		}

		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if loc == "" {
			return current, extractNoteID(current), xsecToken, jar.format(), nil
		}
		next, parseErr := req.URL.Parse(loc)
		if parseErr != nil {
			return current, extractNoteID(current), xsecToken, jar.format(), nil
		}
		nextStr := next.String()
		if tok := extractTokenFromURL(nextStr); tok != "" {
			xsecToken = tok
		}

		// Check if Location bounced to a login gate wrapping redirectPath.
		if wrapped := extractWrappedRedirectURL(next); wrapped != "" {
			if tok := extractTokenFromURL(wrapped); tok != "" {
				xsecToken = tok
			}
			if id := extractNoteID(wrapped); id != "" {
				return ensureTokenParam(wrapped, xsecToken), id, xsecToken, jar.format(), nil
			}
		}

		if id := extractNoteID(nextStr); id != "" {
			return ensureTokenParam(nextStr, xsecToken), id, xsecToken, jar.format(), nil
		}
		current = nextStr
	}

	return current, extractNoteID(current), xsecToken, jar.format(), nil
}

type simpleCookieJar struct {
	order  []string
	values map[string]string
}

func parseSimpleCookies(raw string) *simpleCookieJar {
	j := &simpleCookieJar{values: make(map[string]string)}
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if eq := strings.IndexByte(part, '='); eq > 0 {
			k := strings.TrimSpace(part[:eq])
			v := strings.TrimSpace(part[eq+1:])
			if k != "" && v != "" {
				j.set(k, v)
			}
		}
	}
	return j
}

func (j *simpleCookieJar) set(k, v string) {
	if _, ok := j.values[k]; !ok {
		j.order = append(j.order, k)
	}
	j.values[k] = v
}

func (j *simpleCookieJar) format() string {
	if j == nil || len(j.order) == 0 {
		return ""
	}
	out := make([]string, 0, len(j.order))
	for _, k := range j.order {
		if v := j.values[k]; v != "" {
			out = append(out, k+"="+v)
		}
	}
	return strings.Join(out, "; ")
}

func extractWrappedRedirectURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	q := u.Query()
	for _, key := range []string{"redirectPath", "redirect_url", "redirect"} {
		if v := strings.TrimSpace(q.Get(key)); strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
			return v
		}
	}
	return ""
}

func ensureTokenParam(rawURL, xsecToken string) string {
	if xsecToken == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	if q.Get("xsec_token") == "" {
		q.Set("xsec_token", xsecToken)
		u.RawQuery = q.Encode()
		return u.String()
	}
	return rawURL
}

func extractNoteID(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	pathStr := rawURL
	if err == nil {
		pathStr = u.Path
	}
	for _, re := range reNoteIDPatterns {
		if m := re.FindStringSubmatch(pathStr); len(m) == 2 {
			return m[1]
		}
	}
	if err == nil {
		q := u.Query()
		for _, key := range []string{"note_id", "item_id", "id"} {
			if val := strings.TrimSpace(q.Get(key)); reBareNoteID.MatchString(val) {
				return val
			}
		}
	}
	return ""
}

func extractTokenFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	q := u.Query()
	if tok := strings.TrimSpace(q.Get("xsec_token")); tok != "" {
		return tok
	}
	return strings.TrimSpace(q.Get("token"))
}

func extractTokenFromHTML(html string) string {
	if m := reXsecTokenJSON.FindStringSubmatch(html); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	if m := reXsecTokenQuery.FindStringSubmatch(html); len(m) == 2 {
		if decoded, err := url.QueryUnescape(m[1]); err == nil && decoded != "" {
			return strings.TrimSpace(decoded)
		}
		return strings.TrimSpace(m[1])
	}
	return ""
}

func buildDiscoveryURL(targetURL, noteID, token string) string {
	base := "https://www.xiaohongshu.com"
	if u, err := url.Parse(targetURL); err == nil {
		host := strings.ToLower(u.Hostname())
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			base = u.Scheme + "://" + u.Host
		}
	}
	q := url.Values{}
	q.Set("app_platform", "android")
	q.Set("ignoreEngage", "true")
	q.Set("app_version", "8.69.5")
	q.Set("share_from_user_hidden", "true")
	q.Set("xsec_source", "app_share")
	q.Set("type", "video")
	q.Set("xsec_token", token)
	return base + "/discovery/item/" + url.PathEscape(noteID) + "?" + q.Encode()
}

func (p *Parser) fetchHTML(ctx context.Context, targetURL, userAgent, cookie string) ([]byte, int, error) {
	headers := map[string]string{
		"User-Agent":      userAgent,
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,image/webp,image/apng,*/*;q=0.8",
		"Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
	}
	if cookie != "" {
		headers["Cookie"] = cookie
	}
	body, status, _, err := p.client.GetBytes(ctx, targetURL, headers, p.client.MaxBodyBytes())
	return body, status, err
}

type xhsInitialState struct {
	Note *struct {
		NoteDetailMap map[string]struct {
			Note *xhsNote `json:"note"`
		} `json:"noteDetailMap"`
		Note *xhsNote `json:"note"`
	} `json:"note"`
	NoteData *struct {
		Data *struct {
			NoteData *xhsNote `json:"noteData"`
		} `json:"data"`
	} `json:"noteData"`
}

type xhsNote struct {
	NoteID         string           `json:"noteId"`
	Type           string           `json:"type"`
	Title          string           `json:"title"`
	Desc           string           `json:"desc"`
	Time           int64            `json:"time"`
	LastUpdateTime int64            `json:"lastUpdateTime"`
	IPLocation     string           `json:"ipLocation"`
	User           xhsUser          `json:"user"`
	InteractInfo   *xhsInteractInfo `json:"interactInfo"`
	Cover          *xhsCover        `json:"cover"`
	ImageList      []xhsImageItem   `json:"imageList"`
	Video          *xhsVideo        `json:"video"`
}

type xhsUser struct {
	UserID   string `json:"userId"`
	UserID2  string `json:"user_id"`
	Nickname string `json:"nickname"`
	NickName string `json:"nickName"`
	Avatar   string `json:"avatar"`
}

type xhsInteractInfo struct {
	LikedCount     any `json:"likedCount"`
	CollectedCount any `json:"collectedCount"`
	CommentCount   any `json:"commentCount"`
	ShareCount     any `json:"shareCount"`
}

type xhsCover struct {
	URL        string `json:"url"`
	URLDefault string `json:"urlDefault"`
	URLPre     string `json:"urlPre"`
	FileID     string `json:"fileId"`
	TraceID    string `json:"traceId"`
}

type xhsImageItem struct {
	URL        string         `json:"url"`
	URLDefault string         `json:"urlDefault"`
	URLPre     string         `json:"urlPre"`
	TraceID    string         `json:"traceId"`
	FileID     string         `json:"fileId"`
	LivePhoto  bool           `json:"livePhoto"`
	InfoList   []xhsImageInfo `json:"infoList"`
	Stream     *xhsStreamMap  `json:"stream"`
}

type xhsImageInfo struct {
	ImageScene string `json:"imageScene"`
	URL        string `json:"url"`
}

type xhsVideo struct {
	Image *struct {
		ThumbnailFileID string `json:"thumbnailFileid"`
	} `json:"image"`
	Consumer *struct {
		OriginVideoKey string `json:"originVideoKey"`
	} `json:"consumer"`
	Media *struct {
		Video *struct {
			Duration float64 `json:"duration"`
		} `json:"video"`
		Stream *xhsStreamMap `json:"stream"`
	} `json:"media"`
}

type xhsStreamMap struct {
	H265 []xhsStreamItem `json:"h265"`
	H264 []xhsStreamItem `json:"h264"`
	AV1  []xhsStreamItem `json:"av1"`
	H266 []xhsStreamItem `json:"h266"`
}

type xhsStreamItem struct {
	MasterURL    string   `json:"masterUrl"`
	BackupURLs   []string `json:"backupUrls"`
	QualityType  string   `json:"qualityType"`
	GearName     string   `json:"streamDesc"`
	AvgBitrate   int64    `json:"avgBitrate"`
	VideoBitrate int64    `json:"videoBitrate"`
	Size         int64    `json:"size"`
	Duration     int64    `json:"duration"`
	Width        int      `json:"width"`
	Height       int      `json:"height"`
	Format       string   `json:"format"`
	Codec        string   `json:"-"`
}

func extractMediaFromHTML(html, noteID string) *contract.MediaData {
	rawObj, ok := extractAssignedObject(html, "window.__INITIAL_STATE__")
	if !ok {
		return nil
	}
	sanitized := sanitizeJSUndefinedOutsideStrings(rawObj)

	var state xhsInitialState
	if err := json.Unmarshal([]byte(sanitized), &state); err != nil {
		return nil
	}

	note := locateNote(&state, noteID)
	if note == nil {
		return nil
	}
	return formatNoteData(note, noteID)
}

func locateNote(state *xhsInitialState, noteID string) *xhsNote {
	if state == nil {
		return nil
	}
	if state.Note != nil {
		if len(state.Note.NoteDetailMap) > 0 {
			if entry, ok := state.Note.NoteDetailMap[noteID]; ok && entry.Note != nil && hasNoteContent(entry.Note) {
				return entry.Note
			}
			for k, entry := range state.Note.NoteDetailMap {
				if entry.Note != nil && hasNoteContent(entry.Note) && (strings.EqualFold(k, noteID) || len(state.Note.NoteDetailMap) == 1) {
					return entry.Note
				}
			}
		}
		if state.Note.Note != nil && hasNoteContent(state.Note.Note) {
			return state.Note.Note
		}
	}
	if state.NoteData != nil && state.NoteData.Data != nil && state.NoteData.Data.NoteData != nil {
		if hasNoteContent(state.NoteData.Data.NoteData) {
			return state.NoteData.Data.NoteData
		}
	}
	return nil
}

func hasNoteContent(n *xhsNote) bool {
	if n == nil {
		return false
	}
	if len(n.ImageList) > 0 {
		return true
	}
	if n.Video != nil {
		if n.Video.Consumer != nil && n.Video.Consumer.OriginVideoKey != "" {
			return true
		}
		if n.Video.Media != nil && n.Video.Media.Stream != nil {
			s := n.Video.Media.Stream
			if len(s.H265) > 0 || len(s.H264) > 0 || len(s.AV1) > 0 || len(s.H266) > 0 {
				return true
			}
		}
	}
	return false
}

func formatNoteData(note *xhsNote, fallbackID string) *contract.MediaData {
	media := contract.NewMediaData()

	noteType := strings.ToLower(strings.TrimSpace(note.Type))
	if noteType == "normal" || noteType == "" {
		noteType = contract.MediaTypeImage
	}

	media.Title = strings.TrimSpace(note.Title)
	media.Desc = strings.TrimSpace(note.Desc)
	media.Author = contract.Author{
		Name:   strings.TrimSpace(firstNonEmpty(note.User.Nickname, note.User.NickName)),
		ID:     strings.TrimSpace(firstNonEmpty(note.User.UserID, note.User.UserID2)),
		Avatar: toHTTPS(note.User.Avatar),
	}
	media.Cover = extractCoverURL(note)
	media.CreateTime = note.Time
	if media.CreateTime <= 0 {
		media.CreateTime = note.LastUpdateTime
	}

	nid := firstNonEmpty(note.NoteID, fallbackID)
	if nid != "" {
		media.Extra["note_id"] = nid
	}
	if loc := strings.TrimSpace(note.IPLocation); loc != "" {
		media.Extra["ip_location"] = loc
	}
	if stats, ok := buildXHSStats(note.InteractInfo); ok {
		media.Extra["statistics"] = stats
	}

	// Check for Live Photo items first across imageList.
	var images []string
	var livePhotos []contract.LivePhotoItem
	for _, img := range note.ImageList {
		rawImg := pickImageItemURL(img)
		cleanImg := processXHSImageURL(rawImg)
		if cleanImg != "" {
			images = append(images, cleanImg)
		}
		if liveVid := pickLiveVideoURL(img.Stream); liveVid != "" {
			livePhotos = append(livePhotos, contract.LivePhotoItem{
				Image: cleanImg,
				Video: toHTTPS(liveVid),
			})
		}
	}

	// Video note (when not a Live Photo note)
	if noteType == contract.MediaTypeVideo && len(livePhotos) == 0 {
		primary, backups := collectSortedVideoStreams(note.Video)
		videoURL := primary.URL
		if videoURL == "" && note.Video != nil && note.Video.Consumer != nil && strings.TrimSpace(note.Video.Consumer.OriginVideoKey) != "" {
			key := strings.TrimLeft(strings.TrimSpace(note.Video.Consumer.OriginVideoKey), "/")
			videoURL = "https://sns-video-bd.xhscdn.com/" + key
		}
		if videoURL == "" {
			return nil
		}

		media.Type = contract.MediaTypeVideo
		media.URL = videoURL
		media.Quality = primary.Quality
		media.Size = primary.Size
		if primary.DurationMS > 0 {
			media.Duration = contract.DurationMillis(primary.DurationMS)
		} else if note.Video != nil && note.Video.Media != nil && note.Video.Media.Video != nil && note.Video.Media.Video.Duration > 0 {
			media.Duration = contract.DurationSeconds(note.Video.Media.Video.Duration)
		}
		if len(backups) > 0 {
			media.VideoBackup = backups
		}
		// Per 3.0 section 1: for video type, images and live_photo must remain `[]`.
		media.Images = []string{}
		media.LivePhoto = []contract.LivePhotoItem{}
		return media
	}

	// Live Photo note
	if len(livePhotos) > 0 {
		media.Type = contract.MediaTypeLive
		media.Images = images
		media.LivePhoto = livePhotos
		if media.Cover == "" && len(images) > 0 {
			media.Cover = images[0]
		}
		return media
	}

	// Image-atlas note
	if len(images) == 0 {
		return nil
	}
	media.Type = contract.MediaTypeImage
	media.Images = images
	if media.Cover == "" {
		media.Cover = images[0]
	}
	return media
}

type resolvedPrimaryStream struct {
	URL        string
	Quality    string
	Size       int64
	DurationMS int64
}

func collectSortedVideoStreams(v *xhsVideo) (resolvedPrimaryStream, []contract.VideoBackupItem) {
	if v == nil || v.Media == nil || v.Media.Stream == nil {
		return resolvedPrimaryStream{}, nil
	}
	sm := v.Media.Stream
	var streams []xhsStreamItem

	appendWithCodec := func(items []xhsStreamItem, codec string) {
		for _, it := range items {
			it.Codec = codec
			streams = append(streams, it)
		}
	}
	appendWithCodec(sm.H265, "h265")
	appendWithCodec(sm.H266, "h266")
	appendWithCodec(sm.AV1, "av1")
	appendWithCodec(sm.H264, "h264")

	if len(streams) == 0 {
		return resolvedPrimaryStream{}, nil
	}

	codecPriority := func(c string) int {
		switch c {
		case "h265":
			return 0
		case "h266", "av1":
			return 1
		default:
			return 2
		}
	}
	streamBitrate := func(s xhsStreamItem) int64 {
		if s.AvgBitrate > 0 {
			return s.AvgBitrate
		}
		return s.VideoBitrate
	}

	slices.SortStableFunc(streams, func(a, b xhsStreamItem) int {
		if c := cmp.Compare(codecPriority(a.Codec), codecPriority(b.Codec)); c != 0 {
			return c
		}
		if c := cmp.Compare(streamBitrate(b), streamBitrate(a)); c != 0 {
			return c
		}
		return cmp.Compare(b.Height, a.Height)
	})

	var primary resolvedPrimaryStream
	var backups []contract.VideoBackupItem
	seen := make(map[string]bool)

	for _, st := range streams {
		u := toHTTPS(st.MasterURL)
		if u == "" && len(st.BackupURLs) > 0 {
			u = toHTTPS(st.BackupURLs[0])
		}
		if u == "" {
			continue
		}
		qLabel := normalizeXHSQuality(st.QualityType, st.Width, st.Height)
		br := streamBitrate(st)
		fmtName := strings.ToLower(strings.TrimSpace(st.Format))
		if fmtName == "" {
			fmtName = "mp4"
		}

		if primary.URL == "" {
			primary = resolvedPrimaryStream{
				URL:        u,
				Quality:    qLabel,
				Size:       st.Size,
				DurationMS: st.Duration,
			}
		}

		if !seen[u] {
			seen[u] = true
			item := contract.VideoBackupItem{
				Label:    firstNonEmpty(qLabel, st.Codec),
				Quality:  qLabel,
				URL:      u,
				BitRate:  br,
				Width:    st.Width,
				Height:   st.Height,
				Format:   fmtName,
				Codec:    st.Codec,
				GearName: strings.TrimSpace(st.GearName),
				Size:     st.Size,
			}
			item.Normalize()
			backups = append(backups, item)
		}

		for _, bu := range st.BackupURLs {
			buHTTPS := toHTTPS(bu)
			if buHTTPS == "" || seen[buHTTPS] {
				continue
			}
			seen[buHTTPS] = true
			item := contract.VideoBackupItem{
				Label:    firstNonEmpty(qLabel, st.Codec),
				Quality:  qLabel,
				URL:      buHTTPS,
				BitRate:  br,
				Width:    st.Width,
				Height:   st.Height,
				Format:   fmtName,
				Codec:    st.Codec,
				GearName: strings.TrimSpace(st.GearName),
				Size:     st.Size,
			}
			item.Normalize()
			backups = append(backups, item)
		}
	}

	if len(backups) <= 1 {
		backups = nil
	}
	return primary, backups
}

func normalizeXHSQuality(raw string, width, height int) string {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	switch {
	case strings.Contains(upper, "4K") || strings.Contains(upper, "2160"):
		return "4K"
	case strings.Contains(upper, "2K") || strings.Contains(upper, "1440"):
		return "2K"
	case strings.Contains(upper, "1080") || upper == "HD":
		return "1080p"
	case strings.Contains(upper, "720"):
		return "720p"
	case strings.Contains(upper, "540") || strings.Contains(upper, "480"):
		return "480p"
	case strings.Contains(upper, "360"):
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
	case shortSide >= 480:
		return "480p"
	case shortSide > 0:
		return "360p"
	default:
		return strings.TrimSpace(raw)
	}
}

func extractCoverURL(note *xhsNote) string {
	if len(note.ImageList) > 0 {
		if raw := pickImageItemURL(note.ImageList[0]); raw != "" {
			return processXHSImageURL(raw)
		}
	}
	if note.Video != nil && note.Video.Image != nil && strings.TrimSpace(note.Video.Image.ThumbnailFileID) != "" {
		fid := strings.TrimLeft(strings.TrimSpace(note.Video.Image.ThumbnailFileID), "/")
		return processXHSImageURL("https://sns-img-hw.xhscdn.com/" + fid)
	}
	if note.Cover != nil {
		if raw := firstNonEmpty(note.Cover.URLDefault, note.Cover.URLPre, note.Cover.URL); raw != "" {
			return processXHSImageURL(raw)
		}
		if fid := strings.TrimLeft(strings.TrimSpace(note.Cover.FileID), "/"); fid != "" {
			return "https://sns-img-hw.xhscdn.com/" + fid + "?imageView2/2/w/0/format/jpg"
		}
	}
	return ""
}

func pickImageItemURL(img xhsImageItem) string {
	if u := firstNonEmpty(img.URLDefault, img.URL, img.URLPre); u != "" {
		return u
	}
	for _, info := range img.InfoList {
		if strings.EqualFold(info.ImageScene, "WB_DFT") && strings.TrimSpace(info.URL) != "" {
			return info.URL
		}
	}
	for _, info := range img.InfoList {
		if strings.TrimSpace(info.URL) != "" {
			return info.URL
		}
	}
	if tid := strings.TrimLeft(strings.TrimSpace(firstNonEmpty(img.TraceID, img.FileID)), "/"); tid != "" {
		return "https://sns-img-hw.xhscdn.com/" + tid + "?imageView2/2/w/0/format/jpg"
	}
	return ""
}

func pickLiveVideoURL(sm *xhsStreamMap) string {
	if sm == nil {
		return ""
	}
	for _, list := range [][]xhsStreamItem{sm.H265, sm.H264, sm.AV1, sm.H266} {
		for _, item := range list {
			if u := strings.TrimSpace(item.MasterURL); u != "" {
				return u
			}
			for _, bu := range item.BackupURLs {
				if u := strings.TrimSpace(bu); u != "" {
					return u
				}
			}
		}
	}
	return ""
}

// processXHSImageURL constructs a watermark-free HTTPS CDN direct link from Xiaohongshu image URLs.
func processXHSImageURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	// Safely extract the first valid URL if upstream glued multiple URLs with `3http` prefix.
	if strings.Contains(raw, "3http") && !strings.HasPrefix(raw, "http") {
		idx := strings.Index(raw, "3http")
		rest := "http" + raw[idx+5:]
		if nextIdx := strings.Index(rest, "3http"); nextIdx > 0 {
			rest = rest[:nextIdx]
		}
		raw = rest
	}

	if m := reImgOssSG.FindStringSubmatch(raw); len(m) == 3 {
		dir := m[1]
		if !reHex32.MatchString(dir) && !reDigitsOnly.MatchString(dir) {
			return "https://sns-img-hw.xhscdn.com/oss-sg/" + dir + "/" + m[2] + "?imageView2/2/w/0/format/jpg"
		}
	}

	if m := reImgDirBang.FindStringSubmatch(raw); len(m) == 3 {
		dir := m[1]
		if !reHex32.MatchString(dir) && !reDigitsOnly.MatchString(dir) {
			return "https://sns-img-hw.xhscdn.com/" + dir + "/" + m[2] + "?imageView2/2/w/0/format/jpg"
		}
	}

	if m := reImgKnownDir.FindStringSubmatch(raw); len(m) == 3 {
		return "https://sns-img-hw.xhscdn.com/" + m[1] + "/" + m[2] + "?imageView2/2/w/0/format/jpg"
	}

	if m := reImgSimpleBang.FindStringSubmatch(raw); len(m) == 2 {
		return "https://ci.xiaohongshu.com/" + m[1] + "?imageView2/2/w/0/format/jpg"
	}

	return toHTTPS(raw)
}

func buildXHSStats(info *xhsInteractInfo) (contract.Statistics, bool) {
	if info == nil {
		return contract.Statistics{}, false
	}
	var s contract.Statistics
	has := false
	if v := parseXHSCount(info.LikedCount); v != nil {
		s.DiggCount = v
		has = true
	}
	if v := parseXHSCount(info.CollectedCount); v != nil {
		s.CollectCount = v
		has = true
	}
	if v := parseXHSCount(info.CommentCount); v != nil {
		s.CommentCount = v
		has = true
	}
	if v := parseXHSCount(info.ShareCount); v != nil {
		s.ShareCount = v
		has = true
	}
	return s, has
}

func parseXHSCount(v any) *int64 {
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
		s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(val), "+"))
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

// sanitizeJSUndefinedOutsideStrings lexically replaces JS `undefined` identifiers and trailing commas
// outside string literals so user titles/descriptions containing the word "undefined" are never corrupted.
func sanitizeJSUndefinedOutsideStrings(src string) string {
	var out strings.Builder
	out.Grow(len(src))

	inString := false
	escaped := false
	n := len(src)

	for i := 0; i < n; i++ {
		ch := src[i]
		if inString {
			out.WriteByte(ch)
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

		if ch == '"' {
			inString = true
			out.WriteByte(ch)
			continue
		}

		if ch == 'u' && i+9 <= n && src[i:i+9] == "undefined" &&
			!isIdentChar(byteAt(src, i-1)) && !isIdentChar(byteAt(src, i+9)) {
			out.WriteString("null")
			i += 8
			continue
		}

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

func byteAt(s string, idx int) byte {
	if idx < 0 || idx >= len(s) {
		return 0
	}
	return s[idx]
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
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
		if strings.HasPrefix(raw, "http://127.0.0.1") || strings.HasPrefix(raw, "http://localhost") || strings.HasPrefix(raw, "http://[::1]") {
			return raw
		}
		return "https://" + strings.TrimPrefix(raw, "http://")
	}
	return raw
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
