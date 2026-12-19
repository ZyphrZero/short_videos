// Package pipixia implements the Pipixia (皮皮虾) watermark-free video and image album parser
// conforming to Unified Video Parsing JSON Format 3.0.
package pipixia

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const defaultAPIBaseURL = "https://h5.pipix.com"

var (
	reNumericID  = regexp.MustCompile(`^\d{8,24}$`)
	reItemPathID = regexp.MustCompile(`^/(?:ppx/)?(?:item|cell)/(\d{8,24})/?$`)
)

// Parser implements registry.Parser for Pipixia (皮皮虾).
type Parser struct {
	client     *httpx.Client
	apiBaseURL string
}

// New constructs a Pipixia Parser. When client is nil, httpx.NewDefaultClient() is used.
func New(client *httpx.Client) *Parser {
	if client == nil {
		client = httpx.NewDefaultClient()
	}
	return &Parser{
		client:     client,
		apiBaseURL: defaultAPIBaseURL,
	}
}

// Info returns platform registration metadata for Pipixia.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "pipixia",
		Label:          "皮皮虾",
		Domains:        shareurl.PlatformHosts("pipixia"),
		LegacyPaths:    []string{"/api/ppxia.php"},
		RequiresCookie: false,
		SupportedTypes: []string{contract.MediaTypeVideo, contract.MediaTypeImage},
	}
}

// Parse resolves a Pipixia short link, clean `/item/{id}` URL (with or without query string),
// or explicit cell_id into 3.0 MediaData (`video` or `image`).
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请求参数不能为空")
	}

	cellID, err := p.resolveCellID(ctx, req)
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/bds/cell/cell_h5_comment/?count=5&aid=1319&app_name=super&cell_id=%s",
		strings.TrimRight(p.apiBaseURL, "/"),
		url.QueryEscape(cellID),
	)
	headers := map[string]string{
		"User-Agent": httpx.MobileUA,
		"Referer":    strings.TrimRight(p.apiBaseURL, "/") + "/item/" + cellID,
	}
	if c := strings.TrimSpace(req.Cookie); c != "" {
		headers["Cookie"] = c
	}

	body, status, _, err := p.client.GetBytes(ctx, endpoint, headers, 0)
	if err != nil {
		return nil, classifyError("皮皮虾接口请求失败", err)
	}
	if status == http.StatusNotFound {
		return nil, contract.ErrNotFound("皮皮虾作品不存在或已删除")
	}
	if status >= 400 {
		return nil, contract.ErrInternal(fmt.Sprintf("皮皮虾上游接口响应异常 (%d)", status))
	}

	var resp ppxResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "皮皮虾响应 JSON 解析失败", err)
	}

	item := findTargetItem(&resp, cellID)
	if item == nil {
		return nil, contract.ErrNotFound("解析失败，未找到对应的皮皮虾作品数据")
	}

	media, err := buildMediaData(item, cellID)
	if err != nil {
		return nil, err
	}
	return registry.NewMediaResult(media), nil
}

func (p *Parser) resolveCellID(ctx context.Context, req *registry.ParseRequest) (string, error) {
	if rawURL := strings.TrimSpace(req.URL); rawURL != "" {
		if reNumericID.MatchString(rawURL) {
			return rawURL, nil
		}
		return p.resolveCellIDFromURL(ctx, extractCandidateURL(rawURL))
	}

	if trimmed := strings.TrimSpace(req.RawText); trimmed != "" {
		if extracted, ok := httpx.ExtractURL(trimmed); ok {
			return p.resolveCellIDFromURL(ctx, extracted)
		}
	}

	for _, c := range []string{
		strings.TrimSpace(req.ID),
		req.Param("cell_id", ""),
		req.Param("item_id", ""),
		strings.TrimSpace(req.RawText),
	} {
		if reNumericID.MatchString(c) {
			return c, nil
		}
	}
	return "", contract.ErrBadRequest("链接不能为空")
}

func (p *Parser) resolveCellIDFromURL(ctx context.Context, rawURL string) (string, error) {
	resolved, err := shareurl.Resolve(ctx, p.client, rawURL, "pipixia", shareurl.ResolveOptions{
		UserAgent: httpx.MobileUA,
	})
	if err != nil {
		return "", classifyShareURLError("皮皮虾短链解析失败", err)
	}
	if resolved != nil && resolved.Parsed != nil {
		if id := extractCellIDFromParsedURL(resolved.Parsed.Parsed); id != "" {
			return id, nil
		}
	}
	return "", contract.ErrBadRequest("无法从 URL 中提取皮皮虾作品 ID")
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

func extractCellIDFromParsedURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	q := u.Query()
	for _, key := range []string{"cell_id", "item_id"} {
		if v := strings.TrimSpace(q.Get(key)); reNumericID.MatchString(v) {
			return v
		}
	}
	if u.Path != u.EscapedPath() {
		return ""
	}
	if m := reItemPathID.FindStringSubmatch(u.Path); len(m) == 2 {
		return m[1]
	}
	return ""
}

type ppxResponse struct {
	StatusCode int `json:"status_code"`
	Data       struct {
		Item *ppxItem `json:"item"`
		Data *struct {
			Item *ppxItem `json:"item"`
		} `json:"data"`
		CellComments []struct {
			CommentInfo *struct {
				Item *ppxItem `json:"item"`
			} `json:"comment_info"`
		} `json:"cell_comments"`
	} `json:"data"`
}

type ppxURLNode struct {
	URL string `json:"url"`
}

type ppxImageNode struct {
	Width        int          `json:"width"`
	Height       int          `json:"height"`
	URLList      []ppxURLNode `json:"url_list"`
	DownloadList []ppxURLNode `json:"download_list"`
}

type ppxVideoNode struct {
	Width    int          `json:"width"`
	Height   int          `json:"height"`
	Duration float64      `json:"duration"`
	Size     int64        `json:"size"`
	Codec    string       `json:"codec_type"`
	URLList  []ppxURLNode `json:"url_list"`
}

type ppxItem struct {
	ItemID              json.RawMessage `json:"item_id"`
	ItemIDStr           string          `json:"item_id_str"`
	Content             string          `json:"content"`
	CreateTime          int64           `json:"create_time"`
	Cover               *ppxImageNode   `json:"cover"`
	OriginVideoDownload *ppxVideoNode   `json:"origin_video_download"`
	Author              *struct {
		ID     json.RawMessage `json:"id"`
		IDStr  string          `json:"id_str"`
		Name   string          `json:"name"`
		Avatar *ppxImageNode   `json:"avatar"`
	} `json:"author"`
	Video *struct {
		Text          string        `json:"text"`
		Duration      float64       `json:"duration"`
		CoverImage    *ppxImageNode `json:"cover_image"`
		VideoHigh     *ppxVideoNode `json:"video_high"`
		VideoDownload *ppxVideoNode `json:"video_download"`
		VideoFallback *ppxVideoNode `json:"video_fallback"`
	} `json:"video"`
	Note *struct {
		Text       string         `json:"text"`
		MultiImage []ppxImageNode `json:"multi_image"`
	} `json:"note"`
	Share *struct {
		Title string `json:"title"`
	} `json:"share"`
	Stats *struct {
		PlayCount    *int64 `json:"play_count"`
		LikeCount    *int64 `json:"like_count"`
		CommentCount *int64 `json:"comment_count"`
		ShareCount   *int64 `json:"share_count"`
		DubbingCount *int64 `json:"dubbing_count"`
	} `json:"stats"`
}

// findTargetItem scans detail fields and all cell_comments entries dynamically instead of hardcoding index [1].
func findTargetItem(resp *ppxResponse, cellID string) *ppxItem {
	if resp == nil {
		return nil
	}
	if resp.Data.Item != nil {
		return resp.Data.Item
	}
	if resp.Data.Data != nil && resp.Data.Data.Item != nil {
		return resp.Data.Data.Item
	}

	var firstNonNil *ppxItem
	for _, cc := range resp.Data.CellComments {
		if cc.CommentInfo == nil || cc.CommentInfo.Item == nil {
			continue
		}
		it := cc.CommentInfo.Item
		if firstNonNil == nil {
			firstNonNil = it
		}
		id := strings.TrimSpace(it.ItemIDStr)
		if id == "" {
			id = rawString(it.ItemID)
		}
		if id != "" && id == cellID {
			return it
		}
	}
	return firstNonNil
}

func buildMediaData(item *ppxItem, cellID string) (*contract.MediaData, error) {
	media := contract.NewMediaData()

	title := strings.TrimSpace(item.Content)
	if title == "" && item.Note != nil {
		title = strings.TrimSpace(item.Note.Text)
	}
	if title == "" && item.Video != nil {
		title = strings.TrimSpace(item.Video.Text)
	}
	if title == "" && item.Share != nil {
		title = strings.TrimSpace(item.Share.Title)
	}
	media.Title = title
	media.Desc = title
	media.CreateTime = item.CreateTime

	if item.Author != nil {
		aid := strings.TrimSpace(item.Author.IDStr)
		if aid == "" {
			aid = rawString(item.Author.ID)
		}
		media.Author = contract.Author{
			Name:   strings.TrimSpace(item.Author.Name),
			ID:     aid,
			Avatar: firstImageURL(item.Author.Avatar, true),
		}
	}

	cover := firstImageURL(item.Cover, false)
	if cover == "" && item.Video != nil {
		cover = firstImageURL(item.Video.CoverImage, false)
	}
	media.Cover = cover

	itemID := strings.TrimSpace(item.ItemIDStr)
	if itemID == "" {
		itemID = rawString(item.ItemID)
	}
	if itemID == "" {
		itemID = cellID
	}

	extra := map[string]any{
		"cell_id": itemID,
	}
	if st := item.Stats; st != nil {
		var stats contract.Statistics
		var hasStats bool
		if st.PlayCount != nil {
			stats.PlayCount = contract.Int64(*st.PlayCount)
			hasStats = true
		}
		if st.LikeCount != nil {
			stats.DiggCount = contract.Int64(*st.LikeCount)
			hasStats = true
		}
		if st.CommentCount != nil {
			stats.CommentCount = contract.Int64(*st.CommentCount)
			hasStats = true
		}
		if st.ShareCount != nil {
			stats.ShareCount = contract.Int64(*st.ShareCount)
			hasStats = true
		}
		if hasStats {
			extra["statistics"] = stats
		}
	}
	media.Extra = extra

	// Collect video candidates prioritizing watermark-free origin_video_download first.
	type videoCandidate struct {
		label string
		gear  string
		node  *ppxVideoNode
	}
	candidates := []videoCandidate{
		{label: "original", gear: "origin_video_download", node: item.OriginVideoDownload},
	}
	if item.Video != nil {
		candidates = append(candidates,
			videoCandidate{label: "high", gear: "video_high", node: item.Video.VideoHigh},
			videoCandidate{label: "download", gear: "video_download", node: item.Video.VideoDownload},
			videoCandidate{label: "fallback", gear: "video_fallback", node: item.Video.VideoFallback},
		)
	}

	seenVideo := map[string]bool{}
	backups := make([]contract.VideoBackupItem, 0, len(candidates))
	var primaryNode *ppxVideoNode
	var primaryQuality string

	for _, cand := range candidates {
		u := firstVideoURL(cand.node)
		if u == "" || seenVideo[u] {
			continue
		}
		seenVideo[u] = true
		q := cand.label
		if cand.node.Height >= 1080 && q != "original" {
			q = "1080p"
		} else if cand.node.Height >= 720 && q != "original" {
			q = "720p"
		}
		b := contract.VideoBackupItem{
			Label:    q,
			Quality:  q,
			URL:      u,
			Width:    cand.node.Width,
			Height:   cand.node.Height,
			Format:   "mp4",
			Codec:    strings.ToLower(strings.TrimSpace(cand.node.Codec)),
			GearName: cand.gear,
			Size:     cand.node.Size,
		}
		b.Normalize()
		backups = append(backups, b)
		if primaryNode == nil {
			primaryNode = cand.node
			primaryQuality = q
		}
	}

	if len(backups) > 0 && primaryNode != nil {
		media.Type = contract.MediaTypeVideo
		media.URL = backups[0].URL
		media.Quality = primaryQuality
		dur := primaryNode.Duration
		if dur <= 0 && item.Video != nil {
			dur = item.Video.Duration
		}
		media.Duration = contract.DurationSeconds(dur)
		media.Size = primaryNode.Size
		if len(backups) > 1 {
			media.VideoBackup = backups
		}
		return media, nil
	}

	// Collect multi-image note (3.0 `type: "image"`, `url: null`, `images: [...]`)
	if item.Note != nil && len(item.Note.MultiImage) > 0 {
		images := make([]string, 0, len(item.Note.MultiImage))
		for i := range item.Note.MultiImage {
			if u := firstImageURL(&item.Note.MultiImage[i], true); u != "" {
				images = append(images, u)
			}
		}
		if len(images) > 0 {
			media.Type = contract.MediaTypeImage
			media.Images = images
			if media.Cover == "" {
				media.Cover = images[0]
			}
			return media, nil
		}
	}

	return nil, contract.ErrNotFound("皮皮虾作品不包含有效的视频或图集直链")
}

func firstVideoURL(node *ppxVideoNode) string {
	if node == nil {
		return ""
	}
	for _, u := range node.URLList {
		if norm := normalizeHTTPS(u.URL); norm != "" {
			return norm
		}
	}
	return ""
}

func firstImageURL(node *ppxImageNode, preferDownload bool) string {
	if node == nil {
		return ""
	}
	lists := [][]ppxURLNode{node.URLList, node.DownloadList}
	if preferDownload {
		lists = [][]ppxURLNode{node.DownloadList, node.URLList}
	}
	for _, list := range lists {
		for _, u := range list {
			if norm := normalizeHTTPS(u.URL); norm != "" {
				return norm
			}
		}
	}
	return ""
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
		return contract.WrapError(contract.CodeBadRequest, "无效或不受支持的皮皮虾链接", err)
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
