// Package pipigx implements the Pipigx (皮皮搞笑) watermark-free video and image post parser
// conforming to Unified Video Parsing JSON Format 3.0.
package pipigx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
	defaultAPIBaseURL  = "https://h5.pipigx.com"
	defaultFileBaseURL = "https://file.ippzone.com"
)

var (
	reNumericID  = regexp.MustCompile(`^\d{5,22}$`)
	rePostPathID = regexp.MustCompile(`^/(?:pp/)?post/(\d{5,22})/?$`)
)

// Parser implements registry.Parser for Pipigx (皮皮搞笑).
type Parser struct {
	client      *httpx.Client
	apiBaseURL  string
	fileBaseURL string
}

// New constructs a Pipigx Parser. When client is nil, httpx.NewDefaultClient() is used.
func New(client *httpx.Client) *Parser {
	if client == nil {
		client = httpx.NewDefaultClient()
	}
	return &Parser{
		client:      client,
		apiBaseURL:  defaultAPIBaseURL,
		fileBaseURL: defaultFileBaseURL,
	}
}

// Info returns platform registration metadata for Pipigx.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "pipigx",
		Label:          "皮皮搞笑",
		Domains:        shareurl.PlatformHosts("pipigx"),
		LegacyPaths:    []string{"/api/pipigx.php"},
		RequiresCookie: false,
		SupportedTypes: []string{contract.MediaTypeVideo, contract.MediaTypeImage},
	}
}

// Parse resolves a Pipigx share link (including standard URL-encoded GET links and short links)
// into 3.0 MediaData (`video` or `image`).
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请求参数不能为空")
	}

	pid, mid, err := p.resolveParams(ctx, req)
	if err != nil {
		return nil, err
	}

	payload := fetchPayload{
		PID:  pid,
		Mid:  mid,
		Type: "post",
	}
	reqBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "构造请求失败", err)
	}

	endpoint := strings.TrimRight(p.apiBaseURL, "/") + "/ppapi/share/fetch_content"
	headers := map[string]string{
		"User-Agent": httpx.MobileUA,
		"Accept":     "application/json",
		"Referer":    strings.TrimRight(p.apiBaseURL, "/") + "/",
	}
	if c := strings.TrimSpace(req.Cookie); c != "" {
		headers["Cookie"] = c
	}

	body, status, _, err := p.client.PostBytes(ctx, endpoint, "application/json", reqBytes, headers, 0)
	if err != nil {
		return nil, classifyError("皮皮搞笑接口请求失败", err)
	}
	if status == http.StatusNotFound {
		return nil, contract.ErrNotFound("皮皮搞笑帖子不存在或已删除")
	}
	if status >= 400 {
		return nil, contract.ErrInternal(fmt.Sprintf("皮皮搞笑上游接口响应异常 (%d)", status))
	}

	var env apiEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "皮皮搞笑响应 JSON 解析失败", err)
	}
	if env.Data == nil || env.Data.Post == nil {
		return nil, contract.ErrNotFound("未找到对应的皮皮搞笑帖子数据")
	}

	media, err := p.buildMedia(env.Data.Post, pid, mid)
	if err != nil {
		return nil, err
	}
	return registry.NewMediaResult(media), nil
}

type fetchPayload struct {
	PID  int64  `json:"pid"`
	Mid  int64  `json:"mid,omitempty"`
	Type string `json:"type"`
}

func (p *Parser) resolveParams(ctx context.Context, req *registry.ParseRequest) (pid int64, mid int64, err error) {
	if rawURL := extractRawInputURL(req); rawURL != "" {
		resolved, rErr := shareurl.Resolve(ctx, p.client, rawURL, "pipigx", shareurl.ResolveOptions{
			UserAgent: httpx.MobileUA,
		})
		if rErr != nil {
			return 0, 0, classifyShareURLError("皮皮搞笑短链解析失败", rErr)
		}

		var u *url.URL
		if resolved != nil && resolved.Parsed != nil {
			u = resolved.Parsed.Parsed
		}
		pVal, mVal, hasInnerPID, hasInnerMID := extractPIDMidFromParsedURL(u)

		// Prefer URL-internal pid/mid; fall back to outer req.Param only when absent inside the URL
		// (preserving compatibility with unencoded `&pid=...&mid=...` direct calls).
		if pVal == 0 && !hasInnerPID {
			pVal = parsePositiveNumericID(req.Param("pid", ""))
		}
		if mVal == 0 && !hasInnerMID {
			mVal = parsePositiveNumericID(req.Param("mid", ""))
		}
		if pVal > 0 {
			return pVal, mVal, nil
		}
		return 0, 0, contract.ErrBadRequest("无法从链接中提取有效的 pid 参数")
	}

	// Pure explicit pid / req.ID / bare numeric mode (only when no URL was supplied).
	mid = parsePositiveNumericID(req.Param("mid", ""))
	for _, c := range []string{
		req.Param("pid", ""),
		strings.TrimSpace(req.ID),
		strings.TrimSpace(req.RawText),
	} {
		if pVal := parsePositiveNumericID(c); pVal > 0 {
			return pVal, mid, nil
		}
	}
	return 0, 0, contract.ErrBadRequest("未提供有效的皮皮搞笑链接或 pid 参数")
}

func extractRawInputURL(req *registry.ParseRequest) string {
	if raw := strings.TrimSpace(req.URL); raw != "" {
		lower := strings.ToLower(raw)
		if (strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")) && !strings.ContainsAny(raw, " \t") {
			return raw
		}
		if extracted, ok := httpx.ExtractURL(raw); ok {
			return extracted
		}
		return raw
	}
	if extracted, ok := httpx.ExtractURL(req.RawText); ok {
		return extracted
	}
	return ""
}

func parsePositiveNumericID(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if !reNumericID.MatchString(raw) {
		return 0
	}
	val, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || val <= 0 {
		return 0
	}
	return val
}

func extractPIDMidFromParsedURL(u *url.URL) (pid int64, mid int64, hasInnerPID bool, hasInnerMID bool) {
	if u == nil {
		return 0, 0, false, false
	}
	q := u.Query()
	if rawPID := strings.TrimSpace(q.Get("pid")); rawPID != "" {
		hasInnerPID = true
		pid = parsePositiveNumericID(rawPID)
	}
	if rawMID := strings.TrimSpace(q.Get("mid")); rawMID != "" {
		hasInnerMID = true
		mid = parsePositiveNumericID(rawMID)
	}
	if pid == 0 && !hasInnerPID && u.Path == u.EscapedPath() {
		if m := rePostPathID.FindStringSubmatch(u.Path); len(m) == 2 {
			if pVal := parsePositiveNumericID(m[1]); pVal > 0 {
				pid = pVal
				hasInnerPID = true
			}
		}
	}
	return pid, mid, hasInnerPID, hasInnerMID
}

type apiEnvelope struct {
	Ret  int `json:"ret"`
	Data *struct {
		Post *postPayload `json:"post"`
	} `json:"data"`
}

type postPayload struct {
	ID       json.RawMessage `json:"id"`
	PID      json.RawMessage `json:"pid"`
	Mid      json.RawMessage `json:"mid"`
	Content  string          `json:"content"`
	CreateAt int64           `json:"ct"`
	Likes    *int64          `json:"likes"`
	Up       *int64          `json:"up"`
	Reviews  *int64          `json:"reviews"`
	Comments *int64          `json:"comments"`
	Shares   *int64          `json:"shares"`
	User     *memberPayload  `json:"user"`
	Member   *memberPayload  `json:"member"`
	Imgs     []struct {
		ID   json.RawMessage `json:"id"`
		W    int             `json:"w"`
		H    int             `json:"h"`
		URLs json.RawMessage `json:"urls"`
	} `json:"imgs"`
	Videos json.RawMessage `json:"videos"`
}

type memberPayload struct {
	ID     json.RawMessage `json:"id"`
	Mid    json.RawMessage `json:"mid"`
	Name   string          `json:"name"`
	Nick   string          `json:"nick"`
	Avatar json.RawMessage `json:"avatar"`
}

type videoNode struct {
	URL    string          `json:"url"`
	URLWM  string          `json:"urlwm"`
	Thumb  json.RawMessage `json:"thumb"`
	Cover  string          `json:"cover"`
	Dur    float64         `json:"dur"`
	Width  int             `json:"w"`
	Height int             `json:"h"`
	Size   int64           `json:"size"`
}

func (p *Parser) buildMedia(post *postPayload, pid, mid int64) (*contract.MediaData, error) {
	media := contract.NewMediaData()
	title := strings.TrimSpace(post.Content)
	media.Title = title
	media.Desc = title
	media.CreateTime = post.CreateAt

	u := post.User
	if u == nil {
		u = post.Member
	}
	if u != nil {
		name := strings.TrimSpace(u.Name)
		if name == "" {
			name = strings.TrimSpace(u.Nick)
		}
		uid := rawString(u.ID)
		if uid == "" {
			uid = rawString(u.Mid)
		}
		avatar := p.resolveAvatarURL(u.Avatar)
		media.Author = contract.Author{
			Name:   name,
			ID:     uid,
			Avatar: avatar,
		}
	}

	extra := map[string]any{
		"pid": strconv.FormatInt(pid, 10),
	}
	if mid > 0 {
		extra["mid"] = strconv.FormatInt(mid, 10)
	} else if mStr := rawString(post.Mid); mStr != "" && mStr != "0" {
		extra["mid"] = mStr
	}

	var stats contract.Statistics
	var hasStats bool
	if post.Likes != nil {
		stats.DiggCount = contract.Int64(*post.Likes)
		hasStats = true
	} else if post.Up != nil {
		stats.DiggCount = contract.Int64(*post.Up)
		hasStats = true
	}
	if post.Reviews != nil {
		stats.CommentCount = contract.Int64(*post.Reviews)
		hasStats = true
	} else if post.Comments != nil {
		stats.CommentCount = contract.Int64(*post.Comments)
		hasStats = true
	}
	if post.Shares != nil {
		stats.ShareCount = contract.Int64(*post.Shares)
		hasStats = true
	}
	if hasStats {
		extra["statistics"] = stats
	}
	media.Extra = extra

	// Extract videos supporting both JSON map `{"img_id": {...}}` and JSON slice `[{...}]`.
	orderedVideos := parseVideosOrdered(post.Videos, post.Imgs)
	if len(orderedVideos) > 0 {
		primary := orderedVideos[0]
		vidURL := normalizeHTTPS(primary.URL)
		if vidURL == "" {
			vidURL = normalizeHTTPS(primary.URLWM)
		}
		if vidURL != "" {
			media.Type = contract.MediaTypeVideo
			media.URL = vidURL
			media.Duration = contract.DurationSeconds(primary.Dur)
			media.Size = primary.Size
			media.Cover = p.buildCoverURL(primary, post.Imgs)
			if primary.Height > 0 {
				if q := qualityFromDims(primary.Width, primary.Height); q != "" {
					media.Quality = q
				}
			}

			if len(orderedVideos) > 1 {
				backups := make([]contract.VideoBackupItem, 0, len(orderedVideos))
				for idx, v := range orderedVideos {
					u := normalizeHTTPS(v.URL)
					if u == "" {
						u = normalizeHTTPS(v.URLWM)
					}
					if u == "" {
						continue
					}
					q := qualityFromDims(v.Width, v.Height)
					if q == "" {
						q = fmt.Sprintf("video_%d", idx+1)
					}
					item := contract.VideoBackupItem{
						Label:   q,
						Quality: q,
						URL:     u,
						Width:   v.Width,
						Height:  v.Height,
						Format:  "mp4",
						Size:    v.Size,
					}
					item.Normalize()
					backups = append(backups, item)
				}
				media.VideoBackup = backups
			}
			return media, nil
		}
	}

	// Fallback: pure image album post (`post.imgs`)
	if len(post.Imgs) > 0 {
		images := make([]string, 0, len(post.Imgs))
		fileBase := strings.TrimRight(p.fileBaseURL, "/")
		for _, img := range post.Imgs {
			if direct := extractDirectImgURL(img.URLs); direct != "" {
				images = append(images, direct)
				continue
			}
			if idStr := rawString(img.ID); idStr != "" && idStr != "0" {
				images = append(images, fileBase+"/img/view/id/"+idStr)
			}
		}
		if len(images) > 0 {
			media.Type = contract.MediaTypeImage
			media.Images = images
			media.Cover = images[0]
			return media, nil
		}
	}

	return nil, contract.ErrNotFound("皮皮搞笑帖子中未找到有效的视频或图片资源")
}

func parseVideosOrdered(raw json.RawMessage, imgs []struct {
	ID   json.RawMessage `json:"id"`
	W    int             `json:"w"`
	H    int             `json:"h"`
	URLs json.RawMessage `json:"urls"`
}) []videoNode {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}

	var asSlice []videoNode
	if err := json.Unmarshal(raw, &asSlice); err == nil {
		out := make([]videoNode, 0, len(asSlice))
		for _, v := range asSlice {
			if strings.TrimSpace(v.URL) != "" || strings.TrimSpace(v.URLWM) != "" {
				out = append(out, v)
			}
		}
		return out
	}

	var asMap map[string]videoNode
	if err := json.Unmarshal(raw, &asMap); err != nil || len(asMap) == 0 {
		return nil
	}

	used := make(map[string]bool, len(asMap))
	out := make([]videoNode, 0, len(asMap))
	for _, img := range imgs {
		key := rawString(img.ID)
		if key == "" {
			continue
		}
		if v, ok := asMap[key]; ok && !used[key] {
			used[key] = true
			if v.Width == 0 {
				v.Width = img.W
			}
			if v.Height == 0 {
				v.Height = img.H
			}
			if strings.TrimSpace(v.URL) != "" || strings.TrimSpace(v.URLWM) != "" {
				out = append(out, v)
			}
		}
	}

	remKeys := make([]string, 0, len(asMap))
	for k := range asMap {
		if !used[k] {
			remKeys = append(remKeys, k)
		}
	}
	sort.Strings(remKeys)
	for _, k := range remKeys {
		v := asMap[k]
		if strings.TrimSpace(v.URL) != "" || strings.TrimSpace(v.URLWM) != "" {
			out = append(out, v)
		}
	}
	return out
}

func (p *Parser) buildCoverURL(v videoNode, imgs []struct {
	ID   json.RawMessage `json:"id"`
	W    int             `json:"w"`
	H    int             `json:"h"`
	URLs json.RawMessage `json:"urls"`
}) string {
	if c := normalizeHTTPS(v.Cover); c != "" {
		return c
	}
	fileBase := strings.TrimRight(p.fileBaseURL, "/")
	if thumb := rawString(v.Thumb); thumb != "" && thumb != "0" {
		if strings.HasPrefix(thumb, "http://") || strings.HasPrefix(thumb, "https://") || strings.HasPrefix(thumb, "//") {
			return normalizeHTTPS(thumb)
		}
		return fileBase + "/img/frame/id/" + thumb
	}
	if len(imgs) > 0 {
		if direct := extractDirectImgURL(imgs[0].URLs); direct != "" {
			return direct
		}
		if idStr := rawString(imgs[0].ID); idStr != "" && idStr != "0" {
			return fileBase + "/img/view/id/" + idStr
		}
	}
	return ""
}

func (p *Parser) resolveAvatarURL(raw json.RawMessage) string {
	s := rawString(raw)
	if s == "" || s == "0" {
		return ""
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "//") {
		return normalizeHTTPS(s)
	}
	if reNumericID.MatchString(s) {
		return strings.TrimRight(p.fileBaseURL, "/") + "/img/avt/id/" + s
	}
	return ""
}

func extractDirectImgURL(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var tiers map[string]struct {
		URLs []string `json:"urls"`
	}
	if json.Unmarshal(raw, &tiers) == nil {
		for _, k := range []string{"origin", "large", "540_webp"} {
			if t, ok := tiers[k]; ok && len(t.URLs) > 0 {
				if u := normalizeHTTPS(t.URLs[0]); u != "" {
					return u
				}
			}
		}
	}
	return ""
}

func qualityFromDims(w, h int) string {
	shortSide := w
	if h > 0 && (shortSide == 0 || h < shortSide) {
		shortSide = h
	}
	switch {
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

func rawString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var num json.Number
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if dec.Decode(&num) == nil {
		return num.String()
	}
	return ""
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

func classifyShareURLError(msg string, err error) error {
	var appErr *contract.AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return contract.WrapError(contract.CodeGatewayTimeout, msg+"（请求超时）", err)
	}
	if isShareURLPolicyError(err) {
		return contract.WrapError(contract.CodeBadRequest, "无效或不受支持的皮皮搞笑链接", err)
	}
	return contract.WrapError(contract.CodeInternalError, msg, err)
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
