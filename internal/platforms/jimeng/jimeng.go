// Package jimeng implements the Jimeng AI (Dreamina / Jianying) watermark-free video and image parser.
package jimeng

import (
	"bytes"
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

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const defaultItemInfoAPI = "https://jimeng.jianying.com/mweb/v1/get_item_info"

var itemIDPattern = regexp.MustCompile(`^[1-9][0-9]{14,23}$`)

// Options configures the Jimeng AI parser.
type Options struct {
	Client      *httpx.Client
	ItemInfoAPI string
}

// Parser implements registry.Parser for Jimeng AI works.
type Parser struct {
	client      *httpx.Client
	itemInfoAPI string
}

// New constructs a Jimeng Parser using client (or httpx.NewDefaultClient when nil).
func New(client *httpx.Client) *Parser {
	return NewWithOptions(Options{Client: client})
}

// NewWithOptions constructs a Jimeng Parser with custom endpoint options.
func NewWithOptions(opts Options) *Parser {
	c := opts.Client
	if c == nil {
		c = httpx.NewDefaultClient()
	}
	ep := strings.TrimSpace(opts.ItemInfoAPI)
	if ep == "" {
		ep = defaultItemInfoAPI
	}
	return &Parser{
		client:      c,
		itemInfoAPI: ep,
	}
}

// Info returns platform registration metadata for Jimeng AI.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "jimeng",
		Label:          "即梦 AI",
		Domains:        shareurl.PlatformHosts("jimeng"),
		LegacyPaths:    []string{"/api/jimengai/index.php"},
		RequiresCookie: false,
		SupportedTypes: []string{
			contract.MediaTypeVideo,
			contract.MediaTypeImage,
		},
	}
}

// Parse resolves a Jimeng share text, short link, web URL, or numeric item_id into a 3.0 MediaData result.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请输入即梦链接或作品 ID")
	}

	itemID, err := p.resolveItemID(ctx, req)
	if err != nil {
		return nil, err
	}

	cookie := resolveCookie(req)
	detail, err := p.fetchItemInfo(ctx, itemID, cookie)
	if err != nil {
		return nil, err
	}

	media := buildMediaData(detail, itemID)
	if !isValidMedia(media) {
		return nil, contract.ErrNotFound("未找到有效的即梦无水印媒体内容")
	}

	return registry.NewMediaResult(media), nil
}

func isValidMedia(m *contract.MediaData) bool {
	if m == nil {
		return false
	}
	switch m.Type {
	case contract.MediaTypeVideo:
		return strings.TrimSpace(m.URL) != ""
	case contract.MediaTypeImage:
		return len(m.Images) > 0
	default:
		return false
	}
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
		c = strings.TrimSpace(os.Getenv("JIMENG_COOKIE"))
	}
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, c)
}

func (p *Parser) resolveItemID(ctx context.Context, req *registry.ParseRequest) (string, error) {
	// 1. If an HTTP(S) URL is present in URL or RawText, always validate and
	//    expand registered short links via shareurl.Resolve first (zero requests for unknown/non-short hosts).
	var shareURL string
	for _, raw := range []string{req.URL, req.RawText} {
		if u, ok := httpx.ExtractURL(raw); ok {
			shareURL = strings.Trim(strings.TrimSpace(u), "'\"，。；,.;")
			break
		}
	}
	if shareURL != "" {
		resolved, err := shareurl.Resolve(ctx, p.client, shareURL, "jimeng", shareurl.ResolveOptions{
			UserAgent:      httpx.DesktopUA,
			Accept:         "text/html,application/xhtml+xml;q=0.9,*/*;q=0.8",
			AcceptLanguage: "zh-CN,zh;q=0.9",
			MaxHops:        4,
			StopWhen: func(u *url.URL) bool {
				return u != nil && ExtractItemIDFromURL(u.String()) != ""
			},
		})
		if err != nil {
			return "", mapShareURLError("即梦短链解析失败", err)
		}
		if id := ExtractItemIDFromURL(resolved.FinalURL); id != "" {
			return id, nil
		}
		if explicitID, hasExplicit, expErr := extractExplicitItemID(req); hasExplicit {
			return explicitID, expErr
		}
		return "", contract.ErrBadRequest("链接格式错误，无法提取即梦作品 ID")
	}

	// 2. Explicit ID parameters when no URL is supplied.
	if explicitID, hasExplicit, expErr := extractExplicitItemID(req); hasExplicit {
		return explicitID, expErr
	}

	// 3. Check if URL or RawText is a bare numeric item_id.
	for _, raw := range []string{strings.TrimSpace(req.URL), strings.TrimSpace(req.RawText)} {
		if raw != "" && itemIDPattern.MatchString(raw) {
			return raw, nil
		}
	}

	return "", contract.ErrBadRequest("请提供有效的即梦链接(url)或作品ID(id)")
}

func extractExplicitItemID(req *registry.ParseRequest) (string, bool, error) {
	for _, candidate := range []string{
		strings.TrimSpace(req.ID),
		req.Param("item_id", ""),
		req.Param("published_item_id", ""),
		req.Param("id", ""),
	} {
		if candidate == "" {
			continue
		}
		if itemIDPattern.MatchString(candidate) {
			return candidate, true, nil
		}
		return "", true, contract.ErrBadRequest("即梦作品 ID 格式不正确")
	}
	return "", false, nil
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
		return contract.WrapError(contract.CodeBadRequest, "无效或不受支持的即梦链接", err)
	}
	return contract.WrapError(contract.CodeInternalError, prefix, err)
}

// ExtractItemIDFromURL extracts a numeric Jimeng item_id from query parameters or path segments.
func ExtractItemIDFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}

	q := u.Query()
	for _, key := range []string{"item_id", "published_item_id", "id", "work_id"} {
		val := strings.TrimSpace(q.Get(key))
		if itemIDPattern.MatchString(val) {
			return val
		}
	}

	segments := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := len(segments) - 1; i >= 0; i-- {
		seg := strings.TrimSuffix(strings.TrimSpace(segments[i]), ".html")
		if itemIDPattern.MatchString(seg) {
			return seg
		}
	}
	return ""
}

func (p *Parser) fetchItemInfo(ctx context.Context, itemID, cookie string) (map[string]any, error) {
	payload, err := json.Marshal(map[string]string{
		"published_item_id": itemID,
	})
	if err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "构造请求失败", err)
	}

	headers := map[string]string{
		"User-Agent": httpx.DesktopUA,
		"Accept":     "application/json, text/plain, */*",
		"Origin":     "https://jimeng.jianying.com",
		"Referer":    "https://jimeng.jianying.com/",
	}
	if cookie != "" {
		headers["Cookie"] = cookie
	}

	body, status, _, err := p.client.PostBytes(ctx, p.itemInfoAPI, "application/json", payload, headers, 8<<20)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, contract.WrapError(contract.CodeGatewayTimeout, "即梦接口请求超时", err)
		}
		return nil, contract.WrapError(contract.CodeInternalError, "即梦接口请求失败", err)
	}
	if status == http.StatusNotFound {
		return nil, contract.ErrNotFound("未找到该即梦作品")
	}
	if status >= 400 {
		return nil, contract.ErrInternal(fmt.Sprintf("即梦接口 HTTP %d", status))
	}

	root, err := decodeJSONMap(body)
	if err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "即梦接口响应 JSON 解析失败", err)
	}

	retStr := strings.TrimSpace(asString(root["ret"]))
	if retStr != "" && retStr != "0" {
		errMsg := firstNonEmpty(asString(root["errmsg"]), "API错误")
		lowerMsg := strings.ToLower(errMsg)
		if retStr == "404" || strings.Contains(lowerMsg, "not found") || strings.Contains(errMsg, "不存在") || strings.Contains(errMsg, "删除") {
			return nil, contract.ErrNotFound("未找到该即梦作品: " + errMsg)
		}
		return nil, contract.ErrInternal("请求失败（" + errMsg + "）")
	}

	dataNode := asMap(root["data"])
	if len(dataNode) == 0 {
		return nil, contract.ErrNotFound("即梦接口未返回有效作品数据")
	}
	return dataNode, nil
}

func buildMediaData(data map[string]any, fallbackItemID string) *contract.MediaData {
	media := contract.NewMediaData()

	common := asMap(data["common_attr"])
	author := asMap(data["author"])
	video := asMap(data["video"])
	statistic := asMap(data["statistic"])

	itemID := firstNonEmpty(asString(common["published_item_id"]), fallbackItemID)
	title := firstNonEmpty(asString(common["description"]), asString(common["title"]), asString(common["prompt"]))
	media.Title = title
	media.Desc = title

	// Standard 3.0 Author {name, id, avatar}
	media.Author = contract.Author{
		Name:   firstNonEmpty(asString(author["name"]), asString(author["nickname"])),
		ID:     firstNonEmpty(asString(author["uid"]), asString(author["id"]), asString(author["sec_uid"])),
		Avatar: toHTTPS(firstNonEmpty(asString(author["avatar_url"]), asString(author["avatar"]))),
	}

	// Cover priority: cover_url_map[1080] -> [720] -> [original] -> deterministic first -> common.cover_url
	coverURL := pickCoverURL(common)
	media.Cover = toHTTPS(coverURL)

	// Top-level CreateTime -> automatic Asia/Shanghai PublishTime in Normalize()
	if createTS, ok := asInt64(common["create_time"]); ok && createTS > 0 {
		media.CreateTime = contract.NormalizeUnixSeconds(createTS)
	}

	// Extract video streams if present
	originVideo := asMap(video["origin_video"])
	transcoded := asMap(video["transcoded_video"])

	var mainURL string
	var mainQuality string
	var mainSize int64

	if origTrans := asMap(transcoded["origin"]); len(origTrans) > 0 && asString(origTrans["video_url"]) != "" {
		mainURL = toHTTPS(asString(origTrans["video_url"]))
		mainQuality = "origin"
		mainSize, _ = asInt64(origTrans["size"])
	} else if len(originVideo) > 0 && asString(originVideo["video_url"]) != "" {
		mainURL = toHTTPS(asString(originVideo["video_url"]))
		mainQuality = "origin"
		mainSize, _ = asInt64(originVideo["size"])
	}

	if mainSize <= 0 && len(originVideo) > 0 {
		mainSize, _ = asInt64(originVideo["size"])
	}

	// Collect all video tiers (origin_video + sorted transcoded_video keys)
	var allBackups []contract.VideoBackupItem
	if len(originVideo) > 0 {
		if origURL := toHTTPS(asString(originVideo["video_url"])); origURL != "" {
			allBackups = append(allBackups, buildBackupItem("origin_video", "origin", origURL, originVideo))
		}
	}
	if len(transcoded) > 0 {
		keys := make([]string, 0, len(transcoded))
		for k := range transcoded {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, qualityKey := range keys {
			tier := asMap(transcoded[qualityKey])
			if len(tier) == 0 {
				continue
			}
			u := toHTTPS(asString(tier["video_url"]))
			if u == "" {
				continue
			}
			allBackups = append(allBackups, buildBackupItem(qualityKey, qualityKey, u, tier))
		}
	}

	sort.SliceStable(allBackups, func(i, j int) bool {
		return allBackups[i].BitRate > allBackups[j].BitRate
	})

	// Fallback main video selection when neither transcoded.origin nor origin_video had a URL.
	if mainURL == "" && len(allBackups) > 0 {
		mainURL = allBackups[0].URL
		mainQuality = allBackups[0].Quality
		mainSize = allBackups[0].Size
	}

	if mainURL != "" {
		media.Type = contract.MediaTypeVideo
		media.URL = mainURL
		media.Quality = mainQuality
		media.Size = mainSize

		// Preserve fractional seconds instead of truncating to int; nil when unknown.
		if durMS, ok := asFloat64(video["duration_ms"]); ok && durMS > 0 {
			media.Duration = contract.DurationSeconds(durMS / 1000.0)
		} else if durSec, ok := asFloat64(video["duration"]); ok && durSec > 0 {
			if durSec >= 1000 {
				media.Duration = contract.DurationSeconds(durSec / 1000.0)
			} else {
				media.Duration = contract.DurationSeconds(durSec)
			}
		}

		seen := map[string]bool{mainURL: true}
		var filteredBackups []contract.VideoBackupItem
		for _, b := range allBackups {
			if b.URL == "" || seen[b.URL] {
				continue
			}
			seen[b.URL] = true
			cp := b
			cp.Normalize()
			filteredBackups = append(filteredBackups, cp)
		}
		if len(filteredBackups) > 0 {
			media.VideoBackup = filteredBackups
		}
	} else if imgs := extractImageURLs(data, common); len(imgs) > 0 {
		// Support Jimeng AI image / gallery works per section "平台与媒体类型参考: 即梦 video / image" of 3.0 spec.
		media.Type = contract.MediaTypeImage
		media.Images = imgs
		if media.Cover == "" {
			media.Cover = imgs[0]
		}
	}

	// Extra metadata (keeping rich upstream attributes without polluting the 16 fixed top-level fields)
	if itemID != "" {
		media.Extra["item_id"] = itemID
	}
	if media.CreateTime > 0 {
		media.Extra["create_time"] = media.CreateTime
	}
	if updateTS, ok := asInt64(common["update_time"]); ok && updateTS > 0 {
		media.Extra["update_time"] = contract.NormalizeUnixSeconds(updateTS)
	}
	if shareURL := toHTTPS(asString(common["share_url"])); shareURL != "" {
		media.Extra["share_url"] = shareURL
	}
	if secUID := asString(author["sec_uid"]); secUID != "" {
		media.Extra["author_sec_uid"] = secUID
	}
	if authorDesc := asString(author["description"]); authorDesc != "" {
		media.Extra["author_description"] = authorDesc
	}
	if ar, ok := asFloat64(common["aspect_ratio"]); ok && ar > 0 {
		media.Extra["aspect_ratio"] = ar
	}
	if pubSrc := asString(common["publish_source"]); pubSrc != "" {
		media.Extra["publish_source"] = pubSrc
	}

	if len(video) > 0 && media.Type == contract.MediaTypeVideo {
		w, _ := asInt(originVideo["width"])
		h, _ := asInt(originVideo["height"])
		fps, _ := asInt(originVideo["fps"])
		sz, _ := asInt64(originVideo["size"])
		br, _ := asInt64(firstNonNil(originVideo["br"], originVideo["bitrate"]))
		durMS, _ := asInt64(video["duration_ms"])
		media.Extra["video"] = map[string]any{
			"video_id":    asString(video["video_id"]),
			"duration_ms": durMS,
			"width":       w,
			"height":      h,
			"fps":         fps,
			"format":      firstNonEmpty(asString(originVideo["format"]), "mp4"),
			"definition":  asString(originVideo["definition"]),
			"size":        sz,
			"bitrate":     br,
		}
	}

	if len(statistic) > 0 {
		stats := map[string]any{}
		if playNum, ok := asInt64(statistic["play_num"]); ok && playNum >= 0 {
			stats["play_count"] = playNum
			stats["play_num"] = playNum
		}
		if favNum, ok := asInt64(statistic["favorite_num"]); ok && favNum >= 0 {
			stats["collect_count"] = favNum
			stats["favorite_num"] = favNum
		}
		if usageNum, ok := asInt64(statistic["usage_num"]); ok && usageNum >= 0 {
			stats["usage_num"] = usageNum
		}
		if len(stats) > 0 {
			media.Extra["statistics"] = stats
		}
	}

	media.Normalize()
	return media
}

func buildBackupItem(label, quality, videoURL string, node map[string]any) contract.VideoBackupItem {
	w, _ := asInt(node["width"])
	h, _ := asInt(node["height"])
	br, _ := asInt64(firstNonNil(node["br"], node["bitrate"], node["bit_rate"]))
	sz, _ := asInt64(node["size"])
	def := firstNonEmpty(asString(node["definition"]), quality)
	format := firstNonEmpty(asString(node["format"]), "mp4")
	codecRaw := strings.ToLower(firstNonEmpty(asString(node["codec"]), asString(node["vcodec"]), asString(node["codec_type"])))
	codec := "h264"
	if strings.Contains(codecRaw, "265") || strings.Contains(codecRaw, "hevc") || strings.Contains(codecRaw, "bytevc1") {
		codec = "h265"
	}

	qType := contract.QualityTypeOriginal
	if !strings.EqualFold(quality, "origin") && !strings.EqualFold(quality, "original") {
		qType = contract.InferQualityType(firstNonEmpty(def, quality), w, h)
	}

	item := contract.VideoBackupItem{
		Label:       label,
		Quality:     quality,
		URL:         videoURL,
		BitRate:     br,
		Width:       w,
		Height:      h,
		Format:      format,
		Codec:       codec,
		QualityType: qType,
		GearName:    def,
		Size:        sz,
		SizeLabel:   contract.FormatSize(sz),
	}
	item.Normalize()
	return item
}

func pickCoverURL(common map[string]any) string {
	coverMap := asMap(common["cover_url_map"])
	if len(coverMap) > 0 {
		for _, preferred := range []string{"1080", "720", "original", "origin"} {
			if u := asString(coverMap[preferred]); u != "" {
				return u
			}
		}
		keys := make([]string, 0, len(coverMap))
		for k := range coverMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if u := asString(coverMap[k]); u != "" {
				return u
			}
		}
	}
	return asString(common["cover_url"])
}

func extractImageURLs(data, common map[string]any) []string {
	var urls []string
	seen := map[string]bool{}
	add := func(raw string) {
		u := toHTTPS(raw)
		if u != "" && !seen[u] {
			seen[u] = true
			urls = append(urls, u)
		}
	}

	// Single or nested image object: data.image
	if imgObj := asMap(data["image"]); len(imgObj) > 0 {
		for _, key := range []string{"origin_image_url", "large_image_url", "image_url", "url"} {
			add(asString(imgObj[key]))
		}
		for _, item := range asSlice(imgObj["large_images"]) {
			if m := asMap(item); len(m) > 0 {
				add(firstNonEmpty(asString(m["image_url"]), asString(m["url"])))
			} else {
				add(asString(item))
			}
		}
	}

	// Array fields: data.images / data.image_list / common.image_list
	for _, listNode := range []any{data["images"], data["image_list"], common["image_list"]} {
		for _, item := range asSlice(listNode) {
			if m := asMap(item); len(m) > 0 {
				add(firstNonEmpty(
					asString(m["origin_image_url"]),
					asString(m["large_image_url"]),
					asString(m["image_url"]),
					asString(m["url"]),
				))
			} else {
				add(asString(item))
			}
		}
	}

	return urls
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
