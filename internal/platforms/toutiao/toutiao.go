// Package toutiao implements the Toutiao (今日头条) watermark-free video and image post parser
// conforming to Unified Video Parsing JSON Format 3.0.
package toutiao

import (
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

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const defaultBaseURL = "https://www.toutiao.com"

var (
	reNumericWorkID = regexp.MustCompile(`^\d{10,22}$`)
	reWorkPathID    = regexp.MustCompile(`^/(?:video/|article/|w/|item/|group/|i|a)?(\d{10,22})/?$`)
	reRenderData    = regexp.MustCompile(`(?is)<script[^>]*\bid=["']RENDER_DATA["'][^>]*>([\s\S]*?)</script>`)
)

// Parser implements registry.Parser for Toutiao (今日头条).
type Parser struct {
	client  *httpx.Client
	baseURL string
}

// New constructs a Toutiao Parser. When client is nil, httpx.NewDefaultClient() is used.
func New(client *httpx.Client) *Parser {
	if client == nil {
		client = httpx.NewDefaultClient()
	}
	return &Parser{
		client:  client,
		baseURL: defaultBaseURL,
	}
}

// Info returns platform registration metadata for Toutiao.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "toutiao",
		Label:          "今日头条",
		Domains:        shareurl.PlatformHosts("toutiao"),
		LegacyPaths:    []string{"/api/toutiao.php"},
		RequiresCookie: false,
		SupportedTypes: []string{contract.MediaTypeVideo, contract.MediaTypeImage},
	}
}

// Parse resolves a Toutiao share link, short link, or item ID into 3.0 MediaData.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请求参数不能为空")
	}

	itemID, err := p.resolveItemID(ctx, req)
	if err != nil {
		return nil, err
	}

	pageURL := strings.TrimRight(p.baseURL, "/") + "/video/" + itemID
	headers := map[string]string{
		"User-Agent":      httpx.DesktopUA,
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Accept-Language": "zh-CN,zh;q=0.9",
		"Referer":         strings.TrimRight(p.baseURL, "/") + "/",
	}
	if cookie := resolveCookie(req); cookie != "" {
		headers["Cookie"] = cookie
	}

	body, status, _, err := p.client.GetBytes(ctx, pageURL, headers, 0)
	if err != nil {
		return nil, classifyError("今日头条页面请求失败", err)
	}
	if status == http.StatusNotFound {
		return nil, contract.ErrNotFound("今日头条作品不存在或已删除")
	}
	if status >= 400 {
		return nil, contract.ErrInternal(fmt.Sprintf("今日头条上游响应异常 (%d)", status))
	}

	renderJSON, err := extractRenderDataJSON(string(body))
	if err != nil {
		return nil, err
	}

	media, err := parseRenderData(renderJSON, itemID, req.Quality)
	if err != nil {
		return nil, err
	}
	return registry.NewMediaResult(media), nil
}

func resolveCookie(req *registry.ParseRequest) string {
	if c := strings.TrimSpace(req.Cookie); c != "" {
		return c
	}
	if c := req.Param("cookie", ""); c != "" {
		return c
	}
	return strings.TrimSpace(os.Getenv("TOUTIAO_COOKIE"))
}

func (p *Parser) resolveItemID(ctx context.Context, req *registry.ParseRequest) (string, error) {
	if rawURL := strings.TrimSpace(req.URL); rawURL != "" {
		if reNumericWorkID.MatchString(rawURL) {
			return rawURL, nil
		}
		return p.resolveItemIDFromURL(ctx, extractCandidateURL(rawURL))
	}

	if trimmed := strings.TrimSpace(req.RawText); trimmed != "" {
		if extracted, ok := httpx.ExtractURL(trimmed); ok {
			return p.resolveItemIDFromURL(ctx, extracted)
		}
	}

	for _, c := range []string{
		strings.TrimSpace(req.ID),
		req.Param("item_id", ""),
		req.Param("group_id", ""),
		req.Param("id", ""),
		strings.TrimSpace(req.RawText),
	} {
		if reNumericWorkID.MatchString(c) {
			return c, nil
		}
	}
	return "", contract.ErrBadRequest("参数 url 不能为空")
}

func (p *Parser) resolveItemIDFromURL(ctx context.Context, rawURL string) (string, error) {
	resolved, err := shareurl.Resolve(ctx, p.client, rawURL, "toutiao", shareurl.ResolveOptions{
		UserAgent: httpx.MobileUA,
	})
	if err != nil {
		return "", classifyShareURLError("今日头条短链解析失败", err)
	}
	if resolved != nil && resolved.Parsed != nil {
		if id := extractIDFromParsedURL(resolved.Parsed.Parsed); id != "" {
			return id, nil
		}
	}
	return "", contract.ErrBadRequest("无法从链接中解析今日头条作品 ID")
}

func extractCandidateURL(raw string) string {
	lower := strings.ToLower(raw)
	if (strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")) && !strings.ContainsAny(raw, " \t") {
		return raw
	}
	if extracted, ok := httpx.ExtractURL(raw); ok {
		return extracted
	}
	return raw
}

func extractIDFromParsedURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	q := u.Query()
	for _, key := range []string{"item_id", "group_id", "id"} {
		if val := strings.TrimSpace(q.Get(key)); reNumericWorkID.MatchString(val) {
			return val
		}
	}
	if u.Path != u.EscapedPath() {
		return ""
	}
	if m := reWorkPathID.FindStringSubmatch(u.Path); len(m) == 2 {
		return m[1]
	}
	return ""
}

func extractRenderDataJSON(htmlText string) ([]byte, error) {
	m := reRenderData.FindStringSubmatch(htmlText)
	if len(m) < 2 || strings.TrimSpace(m[1]) == "" {
		return nil, contract.ErrNotFound("页面中未找到 RENDER_DATA 数据")
	}
	raw := strings.TrimSpace(m[1])
	if strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") {
		return []byte(raw), nil
	}
	decoded, err := url.QueryUnescape(raw)
	if err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "解码 RENDER_DATA 失败", err)
	}
	return []byte(strings.TrimSpace(decoded)), nil
}

type renderDataRoot struct {
	Data *renderDataPayload `json:"data"`
}

type renderDataPayload struct {
	ItemID       json.RawMessage `json:"itemId"`
	VideoType    string          `json:"videoType"`
	InitialVideo *struct {
		Title         string          `json:"title"`
		Desc          string          `json:"desc"`
		CoverURL      string          `json:"coverUrl"`
		PublishTime   json.RawMessage `json:"publishTime"`
		Duration      json.RawMessage `json:"duration"`
		VideoPlayInfo *struct {
			VideoDuration json.RawMessage `json:"video_duration"`
			VideoList     json.RawMessage `json:"video_list"`
		} `json:"videoPlayInfo"`
		ItemCell *struct {
			PublishTime json.RawMessage `json:"publishTime"`
			UserInfo    *struct {
				Name        string          `json:"name"`
				UserID      json.RawMessage `json:"userID"`
				AvatarURL   string          `json:"avatarURL"`
				Description string          `json:"description"`
			} `json:"userInfo"`
			VideoAbility *struct {
				Music json.RawMessage `json:"music"`
			} `json:"videoAbility"`
			ItemCounter *struct {
				VideoPlayCount json.RawMessage `json:"videoPlayCount"`
				ShowCount      json.RawMessage `json:"showCount"`
				DiggCount      json.RawMessage `json:"diggCount"`
				CommentCount   json.RawMessage `json:"commentCount"`
				RepinCount     json.RawMessage `json:"repinCount"`
				ShareCount     json.RawMessage `json:"shareCount"`
			} `json:"itemCounter"`
		} `json:"itemCell"`
	} `json:"initialVideo"`
	Images []json.RawMessage `json:"images"`
}

type toutiaoVideoStream struct {
	MainURL    string          `json:"main_url"`
	BackupURL1 string          `json:"backup_url_1"`
	BackupURL  string          `json:"backup_url"`
	Definition string          `json:"definition"`
	Quality    string          `json:"quality"`
	VType      string          `json:"vtype"`
	CodecType  string          `json:"codec_type"`
	VWidth     int             `json:"vwidth"`
	VHeight    int             `json:"vheight"`
	Bitrate    int64           `json:"bitrate"`
	Size       int64           `json:"size"`
	FPS        json.RawMessage `json:"fps"`
}

func parseRenderData(jsonBytes []byte, fallbackID, requestedQuality string) (*contract.MediaData, error) {
	var root renderDataRoot
	if err := json.Unmarshal(jsonBytes, &root); err != nil {
		return nil, contract.WrapError(contract.CodeNotFound, "RENDER_DATA JSON 解析失败", err)
	}
	if root.Data == nil {
		return nil, contract.ErrNotFound("当前分享链接已失效或无有效数据")
	}

	d := root.Data
	itemID := rawStr(d.ItemID)
	if itemID == "" && d.InitialVideo == nil && len(d.Images) == 0 {
		return nil, contract.ErrNotFound("当前分享链接已失效！")
	}
	if itemID == "" {
		itemID = fallbackID
	}

	media := contract.NewMediaData()
	extra := map[string]any{
		"item_id": itemID,
	}
	if d.VideoType != "" {
		extra["video_type"] = d.VideoType
	}

	if iv := d.InitialVideo; iv != nil {
		media.Title = strings.TrimSpace(iv.Title)
		media.Desc = strings.TrimSpace(iv.Desc)
		if media.Desc == "" {
			media.Desc = media.Title
		}
		media.Cover = normalizeURL(iv.CoverURL)
		media.CreateTime = parseToutiaoTime(iv.PublishTime)

		var durSec float64
		if iv.VideoPlayInfo != nil {
			durSec = rawFloat(iv.VideoPlayInfo.VideoDuration)
		}
		if durSec <= 0 {
			durSec = rawFloat(iv.Duration)
		}
		media.Duration = contract.DurationSeconds(durSec)

		if cell := iv.ItemCell; cell != nil {
			if media.CreateTime == 0 {
				media.CreateTime = parseToutiaoTime(cell.PublishTime)
			}
			if u := cell.UserInfo; u != nil {
				media.Author = contract.Author{
					Name:   strings.TrimSpace(u.Name),
					ID:     rawStr(u.UserID),
					Avatar: normalizeURL(u.AvatarURL),
				}
				if u.Description != "" {
					extra["author_description"] = strings.TrimSpace(u.Description)
				}
			}
			if cell.VideoAbility != nil && len(cell.VideoAbility.Music) > 0 {
				media.Music = parseToutiaoMusic(cell.VideoAbility.Music)
			}
			if cnt := cell.ItemCounter; cnt != nil {
				var stats contract.Statistics
				var hasStats bool
				if v, ok := rawOptionalInt(cnt.VideoPlayCount); ok {
					stats.PlayCount = contract.Int64(v)
					hasStats = true
				} else if v, ok := rawOptionalInt(cnt.ShowCount); ok {
					stats.PlayCount = contract.Int64(v)
					hasStats = true
				}
				if v, ok := rawOptionalInt(cnt.DiggCount); ok {
					stats.DiggCount = contract.Int64(v)
					hasStats = true
				}
				if v, ok := rawOptionalInt(cnt.CommentCount); ok {
					stats.CommentCount = contract.Int64(v)
					hasStats = true
				}
				if v, ok := rawOptionalInt(cnt.RepinCount); ok {
					stats.CollectCount = contract.Int64(v)
					hasStats = true
				}
				if v, ok := rawOptionalInt(cnt.ShareCount); ok {
					stats.ShareCount = contract.Int64(v)
					hasStats = true
				}
				if hasStats {
					extra["statistics"] = stats
				}
			}
		}

		if iv.VideoPlayInfo != nil {
			streams := extractVideoStreams(iv.VideoPlayInfo.VideoList)
			if len(streams) > 0 {
				chosen := chooseStream(streams, requestedQuality)
				media.Type = contract.MediaTypeVideo
				media.URL = chosen.URL
				media.Quality = chosen.Quality
				media.Size = chosen.Size
				media.VideoBackup = streams
				media.Extra = extra
				return media, nil
			}
		}
	}

	// Fallback: image post if images exist
	if len(d.Images) > 0 {
		imgs := make([]string, 0, len(d.Images))
		for _, rawImg := range d.Images {
			if s := normalizeURL(extractImageURL(rawImg)); s != "" {
				imgs = append(imgs, s)
			}
		}
		if len(imgs) > 0 {
			media.Type = contract.MediaTypeImage
			media.Images = imgs
			if media.Cover == "" {
				media.Cover = imgs[0]
			}
			media.Extra = extra
			return media, nil
		}
	}

	return nil, contract.ErrNotFound("未找到有效的今日头条视频或图集直链")
}

func extractVideoStreams(rawList json.RawMessage) []contract.VideoBackupItem {
	if len(rawList) == 0 || string(rawList) == "null" {
		return nil
	}

	var rawItems []toutiaoVideoStream
	// Support both JSON array `[...]` and JSON map `{"video_1": {...}, ...}`.
	if err := json.Unmarshal(rawList, &rawItems); err != nil {
		var asMap map[string]toutiaoVideoStream
		if err2 := json.Unmarshal(rawList, &asMap); err2 == nil {
			rawItems = make([]toutiaoVideoStream, 0, len(asMap))
			for _, v := range asMap {
				rawItems = append(rawItems, v)
			}
		}
	}

	seen := map[string]bool{}
	items := make([]contract.VideoBackupItem, 0, len(rawItems))
	for _, s := range rawItems {
		u := decodeStreamURL(s.MainURL)
		if u == "" {
			u = decodeStreamURL(s.BackupURL1)
		}
		if u == "" {
			u = decodeStreamURL(s.BackupURL)
		}
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true

		def := strings.TrimSpace(s.Definition)
		if def == "" {
			def = strings.TrimSpace(s.Quality)
		}
		format := strings.ToLower(strings.TrimSpace(s.VType))
		if format == "" {
			format = "mp4"
		}
		codec := strings.ToLower(strings.TrimSpace(s.CodecType))
		qType := contract.InferQualityType(def, s.VWidth, s.VHeight)
		if def == "" && s.VHeight > 0 {
			def = fmt.Sprintf("%dp", s.VHeight)
		}

		item := contract.VideoBackupItem{
			Label:       def,
			Quality:     def,
			URL:         u,
			BitRate:     s.Bitrate,
			Width:       s.VWidth,
			Height:      s.VHeight,
			Format:      format,
			Codec:       codec,
			QualityType: qType,
			GearName:    strings.TrimSpace(s.Quality),
			Size:        s.Size,
		}
		item.Normalize()
		items = append(items, item)
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].QualityType != items[j].QualityType {
			return items[i].QualityType > items[j].QualityType
		}
		if items[i].BitRate != items[j].BitRate {
			return items[i].BitRate > items[j].BitRate
		}
		if items[i].Height != items[j].Height {
			return items[i].Height > items[j].Height
		}
		return items[i].URL < items[j].URL
	})
	return items
}

func chooseStream(streams []contract.VideoBackupItem, requested string) contract.VideoBackupItem {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req != "" {
		for _, s := range streams {
			if strings.EqualFold(s.Quality, req) || strings.Contains(strings.ToLower(s.Label), req) {
				return s
			}
		}
	}
	return streams[0]
}

// decodeStreamURL supports direct HTTP(S) URLs, protocol-relative `//` URLs, and Base64-encoded URLs.
func decodeStreamURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "//") {
		return normalizeURL(raw)
	}

	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if dec, err := enc.DecodeString(raw); err == nil {
			s := strings.TrimSpace(string(dec))
			if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "//") {
				return normalizeURL(s)
			}
		}
	}
	return ""
}

func parseToutiaoMusic(raw json.RawMessage) contract.Music {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || len(m) == 0 {
		return contract.Music{}
	}
	pickStr := func(keys ...string) string {
		for _, k := range keys {
			switch v := m[k].(type) {
			case string:
				if strings.TrimSpace(v) != "" {
					return strings.TrimSpace(v)
				}
			case map[string]any:
				if u, ok := v["url"].(string); ok && strings.TrimSpace(u) != "" {
					return strings.TrimSpace(u)
				}
				if list, ok := v["url_list"].([]any); ok && len(list) > 0 {
					if s, ok := list[0].(string); ok && strings.TrimSpace(s) != "" {
						return strings.TrimSpace(s)
					}
				}
			}
		}
		return ""
	}

	return contract.Music{
		Title:  pickStr("title", "name", "album"),
		Author: pickStr("author", "artist", "owner_nickname"),
		URL:    normalizeURL(pickStr("url", "play_url", "playUrl")),
		Cover:  normalizeURL(pickStr("cover", "cover_url", "cover_hd", "pic_url")),
	}
}

func extractImageURL(raw json.RawMessage) string {
	if s := rawStr(raw); s != "" {
		return s
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		for _, k := range []string{"url", "origin_url", "large_url"} {
			if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

func parseToutiaoTime(raw json.RawMessage) int64 {
	s := rawStr(raw)
	if s == "" {
		return 0
	}
	if ts, err := strconv.ParseInt(s, 10, 64); err == nil && ts > 0 {
		return contract.NormalizeUnixSeconds(ts)
	}
	return contract.ParsePublishTime(s)
}

func rawStr(raw json.RawMessage) string {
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

func rawFloat(raw json.RawMessage) float64 {
	s := rawStr(raw)
	if s == "" {
		return 0
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func rawOptionalInt(raw json.RawMessage) (int64, bool) {
	s := rawStr(raw)
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func normalizeURL(raw string) string {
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
		return contract.WrapError(contract.CodeBadRequest, "无效或不受支持的今日头条链接", err)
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
