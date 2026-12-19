package netease

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	defaultAPIBaseURL = "https://interface3.music.163.com"
	defaultLevel      = "exhigh"
	desktopClientUA   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36 NeteaseMusicDesktop/2.10.2.200154"
)

var (
	reNumericID  = regexp.MustCompile(`^\d{4,20}$`)
	reSongPathID = regexp.MustCompile(`/(?:m/)?song/(\d{4,20})(?:[/?#]|$)`)
	reSongQuery  = regexp.MustCompile(`(?:^|[?&])id=(\d{4,20})(?:&|$)`)
)

var levelLabels = map[string]string{
	"standard": "标准音质",
	"exhigh":   "极高音质",
	"lossless": "无损音质",
	"hires":    "Hi-Res音质",
	"sky":      "沉浸环绕声",
	"jyeffect": "高清环绕声",
	"jymaster": "超清母带",
}

// Parser implements registry.Parser for NetEase Cloud Music (网易云音乐).
type Parser struct {
	client     *httpx.Client
	apiBaseURL string
}

// New constructs a NetEase Cloud Music Parser. When client is nil, httpx.NewDefaultClient() is used.
func New(client *httpx.Client) *Parser {
	if client == nil {
		client = httpx.NewDefaultClient()
	}
	return &Parser{
		client:     client,
		apiBaseURL: defaultAPIBaseURL,
	}
}

// Info returns platform registration metadata for NetEase Cloud Music.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "netease",
		Label:          "网易云音乐",
		Domains:        shareurl.PlatformHosts("netease"),
		LegacyPaths:    []string{"/api/wyy.py", "/Song_V1"},
		RequiresCookie: false,
		SupportedTypes: []string{contract.MediaTypeVideo},
	}
}

// Parse resolves a NetEase Cloud Music share link, 163cn.tv short URL, or numeric song ID
// into a Unified 3.0 MediaData response while preserving full lyrics, album, and audio quality metadata.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请求参数不能为空")
	}

	level, err := resolveLevel(req)
	if err != nil {
		return nil, err
	}

	songID, err := p.resolveSongID(ctx, req)
	if err != nil {
		return nil, err
	}

	cookieHeader := resolveCookieHeader(req)

	var (
		wg        sync.WaitGroup
		playItem  *playerTrack
		playErr   error
		detail    *songDetailItem
		detailErr error
		lyrics    *lyricResponse
	)

	wg.Add(3)
	go func() {
		defer wg.Done()
		playItem, playErr = p.fetchPlayerURL(ctx, songID, level, cookieHeader)
	}()
	go func() {
		defer wg.Done()
		detail, detailErr = p.fetchSongDetail(ctx, songID, cookieHeader)
	}()
	go func() {
		defer wg.Done()
		lyrics, _ = p.fetchSongLyric(ctx, songID, cookieHeader)
	}()
	wg.Wait()

	if playErr != nil {
		return nil, classifyUpstreamError("网易云音乐音频接口请求失败", playErr)
	}
	if playItem == nil || strings.TrimSpace(playItem.URL) == "" {
		return nil, contract.ErrNotFound("未获取到有效的歌曲播放直链（可能受版权限制或需要 VIP Cookie）")
	}

	audioURL := upgradeHTTPS(strings.TrimSpace(playItem.URL))
	actualLevel := strings.ToLower(strings.TrimSpace(playItem.Level))
	if actualLevel == "" {
		actualLevel = level
	}

	var (
		songName    string
		artistNames string
		artistID    string
		albumName   string
		albumID     string
		coverURL    string
		durationMs  int64
		publishTime int64
	)

	if detailErr == nil && detail != nil {
		songName = strings.TrimSpace(detail.Name)
		albumName = strings.TrimSpace(detail.Album.Name)
		if detail.Album.ID > 0 {
			albumID = strconv.FormatInt(detail.Album.ID, 10)
		}
		coverURL = upgradeHTTPS(strings.TrimSpace(detail.Album.PicURL))
		durationMs = detail.DurationMs
		if detail.PublishTime > 0 {
			publishTime = contract.NormalizeUnixSeconds(detail.PublishTime)
		}
		if len(detail.Artists) > 0 {
			names := make([]string, 0, len(detail.Artists))
			for _, ar := range detail.Artists {
				if n := strings.TrimSpace(ar.Name); n != "" {
					names = append(names, n)
				}
			}
			artistNames = strings.Join(names, "/")
			if detail.Artists[0].ID > 0 {
				artistID = strconv.FormatInt(detail.Artists[0].ID, 10)
			}
		}
	}
	if durationMs <= 0 && playItem.Time > 0 {
		durationMs = playItem.Time
	}

	desc := songName
	switch {
	case artistNames != "" && albumName != "":
		desc = artistNames + " - " + albumName
	case artistNames != "":
		desc = artistNames
	case albumName != "":
		desc = albumName
	}

	media := contract.NewMediaData()
	media.Type = contract.MediaTypeVideo
	media.Title = songName
	media.Desc = desc
	media.Author = contract.Author{
		Name:   artistNames,
		ID:     artistID,
		Avatar: coverURL,
	}
	media.Cover = coverURL
	media.URL = audioURL
	media.Quality = actualLevel
	media.Duration = contract.DurationMillis(durationMs)
	media.Size = playItem.Size
	media.CreateTime = publishTime
	media.Music = contract.Music{
		Title:  songName,
		Author: artistNames,
		URL:    audioURL,
		Cover:  coverURL,
	}

	var lrcText, tlyricText, yrcText string
	if lyrics != nil {
		lrcText = lyrics.Lrc.Lyric
		tlyricText = lyrics.Tlyric.Lyric
		yrcText = lyrics.Yrc.Lyric
	}

	encodeType := strings.ToLower(strings.TrimSpace(playItem.EncodeType))
	if encodeType == "" {
		encodeType = strings.ToLower(strings.TrimSpace(playItem.Type))
	}

	media.Extra = map[string]any{
		"platform":    "netease",
		"media_kind":  "audio",
		"song_id":     songID,
		"album":       albumName,
		"level":       actualLevel,
		"level_label": LevelLabel(actualLevel),
		"br":          playItem.Br,
		"encode_type": encodeType,
		"is_trial":    playItem.FreeTrialInfo != nil,
		"lyric":       lrcText,
		"tlyric":      tlyricText,
	}
	if albumID != "" {
		media.Extra["album_id"] = albumID
	}
	if yrcText != "" {
		media.Extra["ylyric"] = yrcText
	}

	return registry.NewMediaResult(media), nil
}

// LevelLabel maps a NetEase quality level code to its Chinese display label.
func LevelLabel(level string) string {
	if label, ok := levelLabels[strings.ToLower(strings.TrimSpace(level))]; ok {
		return label
	}
	return "未知音质"
}

func resolveLevel(req *registry.ParseRequest) (string, error) {
	raw := req.Param("level", "")
	if raw == "" {
		raw = strings.TrimSpace(req.Quality)
	}
	if raw == "" {
		return defaultLevel, nil
	}
	norm := strings.ToLower(raw)
	if _, ok := levelLabels[norm]; !ok {
		return "", contract.ErrBadRequest("不支持的网易云音质参数 level: " + raw)
	}
	return norm, nil
}

func (p *Parser) resolveSongID(ctx context.Context, req *registry.ParseRequest) (string, error) {
	// 1. If URL or RawText contains an HTTP(S) URL, always validate and (if 163cn.tv short link)
	//    expand via shareurl.Resolve first so untrusted domains cannot be bypassed via explicit IDs.
	for _, raw := range []string{req.URL, req.RawText} {
		if extractedURL, ok := httpx.ExtractURL(raw); ok {
			songID, err := p.extractSongIDFromURL(ctx, extractedURL)
			if err == nil {
				return songID, nil
			}
			// If the URL passed platform validation but carried no song ID (e.g. unencoded &id=),
			// allow fallback to an explicit numeric ID parameter; never bypass domain/policy errors.
			if isNoSongIDError(err) {
				if id := extractExplicitNumericSongID(req); id != "" {
					return id, nil
				}
			}
			return "", err
		}
	}

	// 2. Check explicit ID parameters (`id` or legacy `ids` which may contain either a numeric ID or a URL).
	candidates := []string{
		strings.TrimSpace(req.ID),
		req.Param("ids", ""),
		req.Param("id", ""),
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if reNumericID.MatchString(c) {
			return c, nil
		}
		if extractedURL, ok := httpx.ExtractURL(c); ok {
			return p.extractSongIDFromURL(ctx, extractedURL)
		}
		return "", contract.ErrBadRequest("无效的网易云音乐歌曲 ID 或链接")
	}

	// 3. Check bare numeric song ID in URL or RawText.
	for _, raw := range []string{strings.TrimSpace(req.URL), strings.TrimSpace(req.RawText)} {
		if raw != "" && reNumericID.MatchString(raw) {
			return raw, nil
		}
	}

	return "", contract.ErrBadRequest("必须提供有效的网易云音乐链接或歌曲 ID")
}

func extractExplicitNumericSongID(req *registry.ParseRequest) string {
	for _, c := range []string{
		strings.TrimSpace(req.ID),
		req.Param("ids", ""),
		req.Param("id", ""),
	} {
		if reNumericID.MatchString(c) {
			return c
		}
	}
	return ""
}

func isNoSongIDError(err error) bool {
	var appErr *contract.AppError
	return errors.As(err, &appErr) && appErr.Code == contract.CodeBadRequest && appErr.Msg == "无法从链接中提取歌曲 ID"
}

func (p *Parser) extractSongIDFromURL(ctx context.Context, targetURL string) (string, error) {
	resolved, err := shareurl.Resolve(ctx, p.client, targetURL, "netease", shareurl.ResolveOptions{
		UserAgent: httpx.MobileUA,
	})
	if err != nil {
		return "", mapShareURLError("解析网易云短链失败", err)
	}
	if id := extractSongIDFromString(resolved.FinalURL); id != "" {
		return id, nil
	}
	return "", contract.ErrBadRequest("无法从链接中提取歌曲 ID")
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
	if isShareURLPolicyError(err) {
		return contract.WrapError(contract.CodeBadRequest, "无效或不受支持的网易云音乐链接", err)
	}
	return classifyUpstreamError(prefix, err)
}

func extractSongIDFromString(raw string) string {
	u, err := url.Parse(raw)
	if err == nil {
		if id := strings.TrimSpace(u.Query().Get("id")); reNumericID.MatchString(id) {
			return id
		}
		if m := reSongPathID.FindStringSubmatch(u.Path); len(m) == 2 {
			return m[1]
		}
		// NetEase web links commonly embed path+query in URL fragment: https://music.163.com/#/song?id=123456
		if frag := u.Fragment; frag != "" {
			if m := reSongQuery.FindStringSubmatch(frag); len(m) == 2 {
				return m[1]
			}
			if idx := strings.IndexByte(frag, '?'); idx >= 0 && idx+1 < len(frag) {
				if q, qErr := url.ParseQuery(frag[idx+1:]); qErr == nil {
					if id := strings.TrimSpace(q.Get("id")); reNumericID.MatchString(id) {
						return id
					}
				}
			}
			if m := reSongPathID.FindStringSubmatch(frag); len(m) == 2 {
				return m[1]
			}
		}
	}
	if m := reSongQuery.FindStringSubmatch(raw); len(m) == 2 {
		return m[1]
	}
	if m := reSongPathID.FindStringSubmatch(raw); len(m) == 2 {
		return m[1]
	}
	return ""
}

// resolveCookieHeader builds the Cookie header from request parameter/header or NETEASE_COOKIE env var.
// No real credentials are ever hardcoded in source code.
func resolveCookieHeader(req *registry.ParseRequest) string {
	raw := strings.TrimSpace(req.Cookie)
	if raw == "" {
		raw = req.Param("cookie", "")
	}
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("NETEASE_COOKIE"))
	}

	pairs := []string{"os=pc", "appver=8.9.75"}
	if raw == "" {
		return strings.Join(pairs, "; ")
	}

	// Support passing either a bare MUSIC_U token value or a semicolon-separated Cookie string.
	if !strings.Contains(raw, "=") {
		pairs = append(pairs, "MUSIC_U="+raw)
		return strings.Join(pairs, "; ")
	}

	seen := map[string]bool{}
	custom := make([]string, 0, 4)
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.TrimSpace(kv[0])
		v := strings.TrimSpace(kv[1])
		if k == "" || v == "" {
			continue
		}
		seen[strings.ToLower(k)] = true
		custom = append(custom, k+"="+v)
	}
	if !seen["os"] {
		custom = append(custom, "os=pc")
	}
	if !seen["appver"] {
		custom = append(custom, "appver=8.9.75")
	}
	return strings.Join(custom, "; ")
}

type eapiHeaderConfig struct {
	OS        string `json:"os"`
	AppVer    string `json:"appver"`
	OSVer     string `json:"osver"`
	DeviceID  string `json:"deviceId"`
	RequestID string `json:"requestId"`
}

type eapiURLPayload struct {
	IDs         []int64 `json:"ids"`
	Level       string  `json:"level"`
	EncodeType  string  `json:"encodeType"`
	Header      string  `json:"header"`
	ImmerseType string  `json:"immerseType,omitempty"`
}

type playerResponse struct {
	Code int           `json:"code"`
	Data []playerTrack `json:"data"`
}

type playerTrack struct {
	ID            int64  `json:"id"`
	URL           string `json:"url"`
	Br            int64  `json:"br"`
	Size          int64  `json:"size"`
	MD5           string `json:"md5"`
	Code          int    `json:"code"`
	Type          string `json:"type"`
	EncodeType    string `json:"encodeType"`
	Level         string `json:"level"`
	Time          int64  `json:"time"`
	FreeTrialInfo any    `json:"freeTrialInfo"`
}

func (p *Parser) fetchPlayerURL(ctx context.Context, songID, level, cookieHeader string) (*playerTrack, error) {
	idNum, err := strconv.ParseInt(songID, 10, 64)
	if err != nil {
		return nil, contract.ErrBadRequest("无效的歌曲 ID")
	}

	hdrCfg := eapiHeaderConfig{
		OS:        "pc",
		AppVer:    "8.9.75",
		OSVer:     "",
		DeviceID:  "shortvideos",
		RequestID: randomRequestID(),
	}
	hdrJSON, err := json.Marshal(hdrCfg)
	if err != nil {
		return nil, err
	}

	payload := eapiURLPayload{
		IDs:        []int64{idNum},
		Level:      level,
		EncodeType: "flac",
		Header:     string(hdrJSON),
	}
	if level == "sky" {
		payload.ImmerseType = "c51"
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	const eapiPath = "/eapi/song/enhance/player/url/v1"
	encParams, err := EncryptEAPI(eapiPath, payloadBytes)
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(p.apiBaseURL, "/") + eapiPath
	form := url.Values{"params": {encParams}}
	headers := map[string]string{
		"User-Agent": desktopClientUA,
		"Referer":    "https://music.163.com/",
		"Cookie":     cookieHeader,
	}

	body, status, _, err := p.client.PostForm(ctx, endpoint, form, headers, 0)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("upstream status %d", status)
	}

	var resp playerResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decode player response: %w", err)
	}
	if len(resp.Data) == 0 {
		return nil, nil
	}
	return &resp.Data[0], nil
}

type songDetailResponse struct {
	Code  int              `json:"code"`
	Songs []songDetailItem `json:"songs"`
}

type songDetailItem struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	DurationMs  int64  `json:"dt"`
	PublishTime int64  `json:"publishTime"`
	Artists     []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"ar"`
	Album struct {
		ID     int64  `json:"id"`
		Name   string `json:"name"`
		PicURL string `json:"picUrl"`
	} `json:"al"`
}

func (p *Parser) fetchSongDetail(ctx context.Context, songID, cookieHeader string) (*songDetailItem, error) {
	idNum, err := strconv.ParseInt(songID, 10, 64)
	if err != nil {
		return nil, err
	}
	cJSON, err := json.Marshal([]map[string]int64{{"id": idNum, "v": 0}})
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(p.apiBaseURL, "/") + "/api/v3/song/detail"
	form := url.Values{
		"c": {string(cJSON)},
	}
	headers := map[string]string{
		"User-Agent": desktopClientUA,
		"Referer":    "https://music.163.com/",
		"Cookie":     cookieHeader,
	}

	body, status, _, err := p.client.PostForm(ctx, endpoint, form, headers, 0)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("detail status %d", status)
	}

	var resp songDetailResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	if len(resp.Songs) == 0 {
		return nil, nil
	}
	return &resp.Songs[0], nil
}

type lyricResponse struct {
	Code int `json:"code"`
	Lrc  struct {
		Lyric string `json:"lyric"`
	} `json:"lrc"`
	Tlyric struct {
		Lyric string `json:"lyric"`
	} `json:"tlyric"`
	Yrc struct {
		Lyric string `json:"lyric"`
	} `json:"yrc"`
}

func (p *Parser) fetchSongLyric(ctx context.Context, songID, cookieHeader string) (*lyricResponse, error) {
	endpoint := strings.TrimRight(p.apiBaseURL, "/") + "/api/song/lyric"
	form := url.Values{
		"id":  {songID},
		"cp":  {"false"},
		"tv":  {"0"},
		"lv":  {"0"},
		"rv":  {"0"},
		"kv":  {"0"},
		"yv":  {"0"},
		"ytv": {"0"},
		"yrv": {"0"},
	}
	headers := map[string]string{
		"User-Agent": desktopClientUA,
		"Referer":    "https://music.163.com/",
		"Cookie":     cookieHeader,
	}

	body, status, _, err := p.client.PostForm(ctx, endpoint, form, headers, 0)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("lyric status %d", status)
	}

	var resp lyricResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func randomRequestID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err == nil {
		n := 20000000 + int(binary.BigEndian.Uint32(b[:])%10000000)
		return strconv.Itoa(n)
	}
	return "25000000"
}

func upgradeHTTPS(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "//") {
		return "https:" + raw
	}
	if strings.HasPrefix(strings.ToLower(raw), "http://") {
		return "https://" + raw[7:]
	}
	return raw
}

func classifyUpstreamError(msg string, err error) error {
	var appErr *contract.AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return contract.WrapError(contract.CodeGatewayTimeout, msg+"（请求超时）", err)
	}
	return contract.WrapError(contract.CodeInternalError, msg, err)
}
