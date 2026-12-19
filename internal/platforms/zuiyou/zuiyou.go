// Package zuiyou implements the Zuiyou (最右) watermark-free video, image album, and voice post parser
// conforming to Unified Video Parsing JSON Format 3.0.
package zuiyou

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
)

const (
	defaultAPIBaseURL = "https://share.xiaochuankeji.cn"
	defaultAppVersion = "5.2.13.011"
)

var (
	reNumericID  = regexp.MustCompile(`^\d{5,22}$`)
	rePostPathID = regexp.MustCompile(`/(?:post|detail|p)/(\d{5,22})(?:[/?#]|$)`)
)

// Parser implements registry.Parser for Zuiyou (最右).
type Parser struct {
	client     *httpx.Client
	apiBaseURL string
}

// New constructs a Zuiyou Parser. When client is nil, httpx.NewDefaultClient() is used.
func New(client *httpx.Client) *Parser {
	if client == nil {
		client = httpx.NewDefaultClient()
	}
	return &Parser{
		client:     client,
		apiBaseURL: defaultAPIBaseURL,
	}
}

// Info returns platform registration metadata for Zuiyou (including both izuiyou.com and xiaochuankeji.cn).
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "zuiyou",
		Label:          "最右",
		Domains:        []string{"izuiyou.com", "xiaochuankeji.cn"},
		LegacyPaths:    []string{"/api/zuiyou.php"},
		RequiresCookie: false,
		SupportedTypes: []string{contract.MediaTypeVideo, contract.MediaTypeImage},
	}
}

// Parse resolves a Zuiyou share link, short link, or explicit pid into 3.0 MediaData.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请求参数不能为空")
	}

	pid, preferredVID, err := p.resolvePIDAndVID(ctx, req)
	if err != nil {
		return nil, err
	}

	reqBytes, err := json.Marshal(detailRequest{
		PID: pid,
		HAV: defaultAppVersion,
	})
	if err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "构造请求失败", err)
	}

	endpoint := strings.TrimRight(p.apiBaseURL, "/") + "/planck/share/post/detail_h5"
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
		return nil, classifyError("最右详情接口请求失败", err)
	}
	if status == http.StatusNotFound {
		return nil, contract.ErrNotFound("最右帖子不存在或已删除")
	}
	if status >= 400 {
		return nil, contract.ErrInternal(fmt.Sprintf("最右上游接口响应异常 (%d)", status))
	}

	var env detailEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "最右响应 JSON 解析失败", err)
	}
	if env.Data == nil || env.Data.Post == nil {
		return nil, contract.ErrNotFound("未找到有效的最右帖子数据")
	}

	media, err := buildZuiyouMedia(env.Data.Post, pid, preferredVID)
	if err != nil {
		return nil, err
	}
	return registry.NewMediaResult(media), nil
}

type detailRequest struct {
	PID int64  `json:"pid"`
	HAV string `json:"h_av"`
}

func (p *Parser) resolvePIDAndVID(ctx context.Context, req *registry.ParseRequest) (pid int64, vid string, err error) {
	vid = req.Param("vid", "")
	for _, c := range []string{req.Param("pid", ""), strings.TrimSpace(req.ID)} {
		if reNumericID.MatchString(c) {
			pid, _ = strconv.ParseInt(c, 10, 64)
			if pid > 0 {
				return pid, vid, nil
			}
		}
	}

	rawURL := strings.TrimSpace(req.URL)
	if rawURL == "" && strings.TrimSpace(req.RawText) != "" {
		trimmed := strings.TrimSpace(req.RawText)
		if reNumericID.MatchString(trimmed) {
			pid, _ = strconv.ParseInt(trimmed, 10, 64)
			return pid, vid, nil
		}
		rawURL = httpx.ExtractFirstURL(trimmed)
	}
	if rawURL == "" {
		return 0, "", contract.ErrBadRequest("请输入有效的最右链接")
	}

	if pVal, vVal := extractParamsFromURL(rawURL); pVal > 0 {
		if vid == "" {
			vid = vVal
		}
		return pVal, vid, nil
	}

	// Perform at most ONE redirect resolution for both pid and vid (eliminating legacy double HEAD requests).
	resolved, rErr := p.client.ResolveRedirect(ctx, rawURL, map[string]string{
		"User-Agent": httpx.MobileUA,
	}, 5)
	if rErr != nil {
		return 0, "", classifyError("最右短链解析失败", rErr)
	}
	if pVal, vVal := extractParamsFromURL(resolved); pVal > 0 {
		if vid == "" {
			vid = vVal
		}
		return pVal, vid, nil
	}
	return 0, "", contract.ErrBadRequest("找不到有效的最右 pid 参数")
}

func extractParamsFromURL(raw string) (pid int64, vid string) {
	u, err := url.Parse(raw)
	if err != nil {
		return 0, ""
	}
	q := u.Query()
	if pStr := strings.TrimSpace(q.Get("pid")); reNumericID.MatchString(pStr) {
		pid, _ = strconv.ParseInt(pStr, 10, 64)
	}
	vid = strings.TrimSpace(q.Get("vid"))
	if pid == 0 {
		if m := rePostPathID.FindStringSubmatch(u.Path); len(m) == 2 {
			pid, _ = strconv.ParseInt(m[1], 10, 64)
		}
	}
	return pid, vid
}

type detailEnvelope struct {
	Ret  int `json:"ret"`
	Data *struct {
		Post *zuiyouPost `json:"post"`
	} `json:"data"`
}

type zuiyouURLTier struct {
	URLs []string `json:"urls"`
}

type zuiyouImg struct {
	ID   json.RawMessage          `json:"id"`
	W    int                      `json:"w"`
	H    int                      `json:"h"`
	URLs map[string]zuiyouURLTier `json:"urls"`
}

type zuiyouVideo struct {
	URL     string          `json:"url"`
	PlayURL string          `json:"play_url"`
	URLWM   string          `json:"urlwm"`
	Cover   string          `json:"cover"`
	Dur     float64         `json:"dur"`
	Size    int64           `json:"size"`
	Width   int             `json:"w"`
	Height  int             `json:"h"`
	Thumb   json.RawMessage `json:"thumb"`
}

type zuiyouAudio struct {
	URL      string  `json:"url"`
	Src      string  `json:"src"`
	Duration float64 `json:"dur"`
	Title    string  `json:"title"`
}

type zuiyouPost struct {
	ID      json.RawMessage `json:"id"`
	PID     json.RawMessage `json:"pid"`
	Content string          `json:"content"`
	Title   string          `json:"title"`
	CT      int64           `json:"ct"`
	Likes   *int64          `json:"likes"`
	Up      *int64          `json:"up"`
	Reviews *int64          `json:"reviews"`
	Shares  *int64          `json:"shares"`
	Topic   *struct {
		Topic string `json:"topic"`
	} `json:"topic"`
	Member *struct {
		ID         json.RawMessage          `json:"id"`
		Name       string                   `json:"name"`
		Avatar     string                   `json:"avatar"`
		AvatarURLs map[string]zuiyouURLTier `json:"avatar_urls"`
	} `json:"member"`
	Imgs   []zuiyouImg     `json:"imgs"`
	Videos json.RawMessage `json:"videos"`
	Audio  *zuiyouAudio    `json:"audio"`
	Voice  *zuiyouAudio    `json:"voice"`
}

type pairedVideo struct {
	key   string
	video zuiyouVideo
	cover string
}

func buildZuiyouMedia(post *zuiyouPost, pid int64, preferredVID string) (*contract.MediaData, error) {
	media := contract.NewMediaData()
	content := strings.TrimSpace(post.Content)
	title := strings.TrimSpace(post.Title)
	if title == "" {
		title = content
	}
	if content == "" {
		content = title
	}
	media.Title = title
	media.Desc = content
	media.CreateTime = post.CT

	if m := post.Member; m != nil {
		avatar := pickBestTierURL(m.AvatarURLs)
		if avatar == "" {
			avatar = normalizeHTTPS(m.Avatar)
		}
		media.Author = contract.Author{
			Name:   strings.TrimSpace(m.Name),
			ID:     rawString(m.ID),
			Avatar: avatar,
		}
	}

	extra := map[string]any{
		"pid": strconv.FormatInt(pid, 10),
	}
	if post.Topic != nil && strings.TrimSpace(post.Topic.Topic) != "" {
		extra["topic"] = strings.TrimSpace(post.Topic.Topic)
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
	}
	if post.Shares != nil {
		stats.ShareCount = contract.Int64(*post.Shares)
		hasStats = true
	}
	if hasStats {
		extra["statistics"] = stats
	}

	// Optional voice / audio attachment
	audioNode := post.Audio
	if audioNode == nil {
		audioNode = post.Voice
	}
	var voiceURL string
	if audioNode != nil {
		voiceURL = normalizeHTTPS(audioNode.URL)
		if voiceURL == "" {
			voiceURL = normalizeHTTPS(audioNode.Src)
		}
		if voiceURL != "" {
			voiceTitle := strings.TrimSpace(audioNode.Title)
			if voiceTitle == "" {
				voiceTitle = title
			}
			media.Music = contract.Music{
				Title:  voiceTitle,
				Author: media.Author.Name,
				URL:    voiceURL,
				Cover:  media.Author.Avatar,
			}
			extra["voice_url"] = voiceURL
			if audioNode.Duration > 0 {
				extra["voice_duration"] = audioNode.Duration
			}
		}
	}
	media.Extra = extra

	// Build image map & ordered image URLs
	imgCoverByID := make(map[string]string, len(post.Imgs))
	imgDimsByID := make(map[string][2]int, len(post.Imgs))
	allImages := make([]string, 0, len(post.Imgs))
	for _, img := range post.Imgs {
		u := pickBestTierURL(img.URLs)
		idStr := rawString(img.ID)
		if idStr != "" {
			if u != "" {
				imgCoverByID[idStr] = u
			}
			imgDimsByID[idStr] = [2]int{img.W, img.H}
		}
		if u != "" {
			allImages = append(allImages, u)
		}
	}

	videos := extractVideos(post.Videos, post.Imgs, imgCoverByID, imgDimsByID, preferredVID)
	if len(videos) > 0 {
		primary := videos[0]
		vURL := pickVideoURL(primary.video)
		media.Type = contract.MediaTypeVideo
		media.URL = vURL
		media.Cover = primary.cover
		if media.Cover == "" && len(allImages) > 0 {
			media.Cover = allImages[0]
		}
		media.Duration = contract.DurationSeconds(primary.video.Dur)
		media.Size = primary.video.Size
		media.Quality = inferQualityLabel(primary.video.Width, primary.video.Height)
		if primary.key != "" {
			media.Extra["vid"] = primary.key
		}

		if len(videos) > 1 {
			backups := make([]contract.VideoBackupItem, 0, len(videos))
			for idx, pv := range videos {
				u := pickVideoURL(pv.video)
				if u == "" {
					continue
				}
				q := inferQualityLabel(pv.video.Width, pv.video.Height)
				if q == "" {
					q = fmt.Sprintf("video_%d", idx+1)
				}
				b := contract.VideoBackupItem{
					Label:   q,
					Quality: q,
					URL:     u,
					Width:   pv.video.Width,
					Height:  pv.video.Height,
					Format:  "mp4",
					Size:    pv.video.Size,
				}
				b.Normalize()
				backups = append(backups, b)
			}
			media.VideoBackup = backups
		}
		return media, nil
	}

	// Pure image album post (fixing legacy zuiyou.php bug where missing vid returned code 200 with url: null and no images!)
	if len(allImages) > 0 {
		media.Type = contract.MediaTypeImage
		media.Images = allImages
		media.Cover = allImages[0]
		return media, nil
	}

	// Pure voice post without video or images
	if voiceURL != "" {
		media.Type = contract.MediaTypeVideo
		media.URL = voiceURL
		media.Cover = media.Author.Avatar
		if audioNode != nil && audioNode.Duration > 0 {
			media.Duration = contract.DurationSeconds(audioNode.Duration)
		}
		media.Extra["media_kind"] = "audio"
		return media, nil
	}

	return nil, contract.ErrNotFound("最右帖子不包含可解析的视频、图集或语音内容")
}

func extractVideos(
	raw json.RawMessage,
	imgs []zuiyouImg,
	coverByID map[string]string,
	dimsByID map[string][2]int,
	preferredVID string,
) []pairedVideo {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}

	var asMap map[string]zuiyouVideo
	if err := json.Unmarshal(raw, &asMap); err == nil && len(asMap) > 0 {
		used := make(map[string]bool, len(asMap))
		out := make([]pairedVideo, 0, len(asMap))

		appendKey := func(k string) {
			v, ok := asMap[k]
			if !ok || used[k] || pickVideoURL(v) == "" {
				return
			}
			used[k] = true
			if dims, hasDims := dimsByID[k]; hasDims {
				if v.Width == 0 {
					v.Width = dims[0]
				}
				if v.Height == 0 {
					v.Height = dims[1]
				}
			}
			cov := normalizeHTTPS(v.Cover)
			if cov == "" {
				cov = coverByID[k]
			}
			out = append(out, pairedVideo{key: k, video: v, cover: cov})
		}

		if preferredVID != "" {
			appendKey(preferredVID)
		}
		for _, img := range imgs {
			if idStr := rawString(img.ID); idStr != "" {
				appendKey(idStr)
			}
		}
		rem := make([]string, 0, len(asMap))
		for k := range asMap {
			if !used[k] {
				rem = append(rem, k)
			}
		}
		sort.Strings(rem)
		for _, k := range rem {
			appendKey(k)
		}
		return out
	}

	var asSlice []zuiyouVideo
	if err := json.Unmarshal(raw, &asSlice); err == nil && len(asSlice) > 0 {
		out := make([]pairedVideo, 0, len(asSlice))
		for i, v := range asSlice {
			if pickVideoURL(v) == "" {
				continue
			}
			cov := normalizeHTTPS(v.Cover)
			if cov == "" && i < len(imgs) {
				cov = pickBestTierURL(imgs[i].URLs)
			}
			out = append(out, pairedVideo{video: v, cover: cov})
		}
		return out
	}
	return nil
}

func pickVideoURL(v zuiyouVideo) string {
	for _, cand := range []string{v.URL, v.PlayURL, v.URLWM} {
		if u := normalizeHTTPS(cand); u != "" {
			return u
		}
	}
	return ""
}

func pickBestTierURL(tiers map[string]zuiyouURLTier) string {
	if len(tiers) == 0 {
		return ""
	}
	for _, key := range []string{"origin", "large", "720", "540_webp", "webp"} {
		if t, ok := tiers[key]; ok {
			for _, u := range t.URLs {
				if norm := normalizeHTTPS(u); norm != "" {
					return norm
				}
			}
		}
	}
	keys := make([]string, 0, len(tiers))
	for k := range tiers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, u := range tiers[k].URLs {
			if norm := normalizeHTTPS(u); norm != "" {
				return norm
			}
		}
	}
	return ""
}

func inferQualityLabel(w, h int) string {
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
	if strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "http://127.0.0.1") && !strings.HasPrefix(raw, "http://localhost") {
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
