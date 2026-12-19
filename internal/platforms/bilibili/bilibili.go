// Package bilibili implements the unified Bilibili (哔哩哔哩) video and collection parser
// merging legacy cookie-free `bilibili.php` and `BilibiliParser.php` into Unified Video Parsing JSON Format 3.0.
package bilibili

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

const defaultAPIBaseURL = "https://api.bilibili.com"

var (
	reBVID        = regexp.MustCompile(`(?i)\b(BV[0-9A-Za-z]{10})\b`)
	reHTMLVideoBV = regexp.MustCompile(`(?:/video/|"bvid"\s*:\s*")(BV[0-9A-Za-z]{10})`)
	reStrictBV1   = regexp.MustCompile(`\b(BV1[0-9A-Za-z]{9})\b`)
	reAVID        = regexp.MustCompile(`(?i)(?:^|/|\b)av(\d+)\b`)
	reDigitsID    = regexp.MustCompile(`^\d+$`)
	reHasBuvid3   = regexp.MustCompile(`(?i)(?:^|;)\s*buvid3=`)
	reStripBuvid  = regexp.MustCompile(`(?i)(?:^|;)\s*buvid[34]=[^;]*`)
	reHasSessData = regexp.MustCompile(`(?i)(?:^|;)\s*SESSDATA=[^;\s]+`)
)

// Parser parses Bilibili short links (b23.tv / bili2233.cn / bili.im), BV/av identifiers,
// multi-part episodes (?p=N), and UGC season collections with cookie-free buvid3 fallback
// and optional BILIBILI_COOKIE high-bitrate enhancement.
type Parser struct {
	client     *httpx.Client
	apiBaseURL string
}

// New constructs a unified Bilibili Parser backed by client (or httpx.NewDefaultClient() if nil).
func New(client *httpx.Client) *Parser {
	return NewWithBaseURL(client, defaultAPIBaseURL)
}

// NewWithBaseURL constructs a Bilibili Parser targeting a custom API base URL (used in offline httptest suites).
func NewWithBaseURL(client *httpx.Client, apiBaseURL string) *Parser {
	if client == nil {
		client = httpx.NewDefaultClient()
	}
	base := strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	if base == "" {
		base = defaultAPIBaseURL
	}
	return &Parser{
		client:     client,
		apiBaseURL: base,
	}
}

// Info returns Bilibili platform metadata and routing rules.
func (p *Parser) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           "bilibili",
		Label:          "哔哩哔哩",
		Domains:        []string{"bilibili.com", "b23.tv", "bili2233.cn", "bili.im", "bilibili", "b23", "bili2233"},
		LegacyPaths:    []string{"/api/bilibili/bilibili.php", "/api/bilibili/index.php"},
		RequiresCookie: false,
		SupportedTypes: []string{contract.MediaTypeVideo},
	}
}

type videoTarget struct {
	bvid string
	aid  string
	page int
}

// Parse resolves Bilibili links / BV / av numbers and outputs strict 3.0 MediaData.
func (p *Parser) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("链接不能为空")
	}

	baseCookie := strings.TrimSpace(req.Cookie)
	if baseCookie == "" {
		baseCookie = strings.TrimSpace(os.Getenv("BILIBILI_COOKIE"))
	}
	hasAuthCookie := reHasSessData.MatchString(baseCookie) || (baseCookie != "" && !reHasBuvid3.MatchString(baseCookie))

	target, err := p.resolveTarget(ctx, req)
	if err != nil {
		return nil, err
	}
	if target.bvid == "" && target.aid == "" {
		return nil, contract.ErrBadRequest("无效的哔哩哔哩视频链接或BV/av号")
	}
	if target.page <= 0 {
		target.page = 1
	}

	// 1. Fetch video metadata & episode/season info via `/x/web-interface/view`.
	viewQ := url.Values{}
	if target.bvid != "" {
		viewQ.Set("bvid", target.bvid)
	} else {
		viewQ.Set("aid", target.aid)
	}
	viewEndpoint := p.apiBaseURL + "/x/web-interface/view?" + viewQ.Encode()

	var viewResp biliViewResponse
	activeCookie, status, err := p.biliGetJSON(ctx, viewEndpoint, baseCookie, &viewResp)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, contract.WrapError(contract.CodeGatewayTimeout, "哔哩哔哩接口请求超时", err)
		}
		return nil, contract.WrapError(contract.CodeInternalError, "哔哩哔哩详情接口请求失败", err)
	}
	if status == http.StatusPreconditionFailed || viewResp.Code == -412 || viewResp.Code == -352 {
		return nil, contract.ErrTooManyRequests("触发哔哩哔哩风控限制，请稍后重试或配置 BILIBILI_COOKIE")
	}
	if viewResp.Code != 0 || viewResp.Data == nil {
		return nil, mapBiliAPIError(viewResp.Code, viewResp.Message)
	}

	vd := viewResp.Data
	pages := vd.Pages
	var selectedPage biliPage
	if len(pages) > 0 {
		if target.page > len(pages) {
			return nil, contract.ErrBadRequest(fmt.Sprintf("请求的分P不存在（共 %d P，请求第 %d P）", len(pages), target.page))
		}
		selectedPage = pages[target.page-1]
	} else {
		selectedPage = biliPage{
			Cid:       vd.Cid,
			Page:      1,
			Part:      vd.Title,
			Duration:  vd.Duration,
			Dimension: vd.Dimension,
		}
	}
	if selectedPage.Cid <= 0 {
		return nil, contract.ErrNotFound("未获取到有效的视频分集 CID")
	}

	// 2. Fetch stream URL ONLY for the target episode CID (eliminating N+1 multi-P request storms).
	requestedQN := resolveTargetQN(req, hasAuthCookie)
	playQ := url.Values{}
	playQ.Set("otype", "json")
	playQ.Set("fnver", "0")
	playQ.Set("fnval", "1")
	playQ.Set("player", "3")
	playQ.Set("qn", strconv.Itoa(requestedQN))
	playQ.Set("cid", strconv.FormatInt(selectedPage.Cid, 10))
	if vd.Bvid != "" {
		playQ.Set("bvid", vd.Bvid)
	} else if vd.Aid > 0 {
		playQ.Set("aid", strconv.FormatInt(vd.Aid, 10))
	} else if target.bvid != "" {
		playQ.Set("bvid", target.bvid)
	} else {
		playQ.Set("aid", target.aid)
	}
	playQ.Set("platform", "html5")
	playQ.Set("high_quality", "1")

	playEndpoint := p.apiBaseURL + "/x/player/playurl?" + playQ.Encode()
	var playResp biliPlayResponse
	_, playStatus, err := p.biliGetJSON(ctx, playEndpoint, activeCookie, &playResp)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, contract.WrapError(contract.CodeGatewayTimeout, "哔哩哔哩播放地址请求超时", err)
		}
		return nil, contract.WrapError(contract.CodeInternalError, "哔哩哔哩播放地址获取失败", err)
	}
	if playStatus == http.StatusPreconditionFailed || playResp.Code == -412 || playResp.Code == -352 {
		return nil, contract.ErrTooManyRequests("触发哔哩哔哩风控限制，请稍后重试或配置 BILIBILI_COOKIE")
	}
	if playResp.Code != 0 || playResp.Data == nil {
		return nil, mapBiliAPIError(playResp.Code, playResp.Message)
	}

	media, ok := buildBilibiliMedia(vd, selectedPage, target.page, playResp.Data)
	if !ok || media == nil {
		return nil, contract.ErrNotFound("无法获取哔哩哔哩视频直链")
	}
	media.Normalize()
	return registry.NewMediaResult(media), nil
}

func (p *Parser) resolveTarget(ctx context.Context, req *registry.ParseRequest) (videoTarget, error) {
	var t videoTarget
	t.page = resolveExplicitPage(req)

	// 1. Check explicit ID parameters (`req.ID`, `bvid`, `aid`).
	if bvidParam := req.Param("bvid", ""); bvidParam != "" {
		if bv := matchBVID(bvidParam); bv != "" {
			t.bvid = bv
		}
	}
	if aidParam := req.Param("aid", ""); aidParam != "" && reDigitsID.MatchString(aidParam) {
		t.aid = aidParam
	}
	if t.bvid == "" && t.aid == "" && strings.TrimSpace(req.ID) != "" {
		t.bvid, t.aid = parseBareIdentifier(req.ID)
	}
	if t.bvid != "" || t.aid != "" {
		if t.page <= 0 {
			for _, candidate := range []string{req.URL, req.RawText} {
				if u, ok := httpx.ExtractURL(candidate); ok {
					t.page = extractPageFromURL(u)
					if t.page > 0 {
						break
					}
				}
			}
		}
		return t, nil
	}

	// 2. Check HTTP(S) URL in `req.URL` or `req.RawText` (including share copywriting).
	var rawURL string
	for _, candidate := range []string{req.URL, req.RawText} {
		if u, ok := httpx.ExtractURL(candidate); ok {
			rawURL = u
			break
		}
	}

	if rawURL == "" {
		// 3. Check bare BV / av identifier passed directly in `url` or `RawText`.
		for _, candidate := range []string{req.URL, req.RawText} {
			bv, av := parseBareIdentifier(candidate)
			if bv != "" || av != "" {
				t.bvid = bv
				t.aid = av
				return t, nil
			}
		}
		return t, contract.ErrBadRequest("请输入有效的哔哩哔哩视频链接或BV/av号")
	}

	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return t, contract.ErrBadRequest("视频链接格式不正确")
	}
	if !isSupportedBiliHost(parsed.Hostname()) {
		return t, contract.ErrBadRequest("不支持的哔哩哔哩域名")
	}

	if t.page <= 0 {
		t.page = extractPageFromURL(rawURL)
	}

	// Extract directly if URL already carries BV or av in path/query.
	if bv, av := extractIDFromParsedURL(parsed); bv != "" || av != "" {
		t.bvid = bv
		t.aid = av
		return t, nil
	}

	// Otherwise resolve short link (`b23.tv`, `bili2233.cn`, `bili.im`) or special redirect page using GET!
	// Note: `bili2233.cn` returns -404 on HEAD, so GET with manual hop inspection is mandatory.
	resolvedURL, htmlBody, resolveErr := p.resolveShortOrPageURL(ctx, rawURL)
	if resolveErr != nil {
		if errors.Is(resolveErr, context.DeadlineExceeded) {
			return t, contract.WrapError(contract.CodeGatewayTimeout, "哔哩哔哩短链解析超时", resolveErr)
		}
		return t, contract.WrapError(contract.CodeInternalError, "哔哩哔哩短链解析失败", resolveErr)
	}

	if resolvedURL != "" {
		if t.page <= 0 {
			t.page = extractPageFromURL(resolvedURL)
		}
		if rp, pErr := url.Parse(resolvedURL); pErr == nil {
			if !isSupportedBiliHost(rp.Hostname()) {
				return t, contract.ErrBadRequest("短链跳转目标非哔哩哔哩视频页面")
			}
			t.bvid, t.aid = extractIDFromParsedURL(rp)
		}
	}

	if t.bvid == "" && t.aid == "" && htmlBody != "" {
		if bv := extractBVIDFromHTML(htmlBody); bv != "" {
			t.bvid = bv
		}
	}

	if t.bvid == "" && t.aid == "" {
		return t, contract.ErrBadRequest("无法从链接中识别有效的哔哩哔哩视频ID")
	}
	return t, nil
}

func isSupportedBiliHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "127.0.0.1" || h == "localhost" || h == "::1" {
		return true
	}
	for _, allowed := range []string{"bilibili.com", "b23.tv", "bili2233.cn", "bili.im"} {
		if h == allowed || strings.HasSuffix(h, "."+allowed) {
			return true
		}
	}
	return false
}

func (p *Parser) resolveShortOrPageURL(ctx context.Context, startURL string) (finalURL, body string, err error) {
	current := startURL
	for hop := 0; hop < 6; hop++ {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if reqErr != nil {
			return current, "", reqErr
		}
		req.Header.Set("User-Agent", httpx.DesktopUA)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

		resp, doErr := p.client.DoNoRedirect(req)
		if doErr != nil {
			return current, "", doErr
		}

		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if loc == "" {
				return current, "", nil
			}
			next, parseErr := req.URL.Parse(loc)
			if parseErr != nil {
				return current, "", parseErr
			}
			current = next.String()
			// Stop immediately once redirect URL carries a BV or av identifier (no need to fetch heavy HTML).
			if bv, av := extractIDFromParsedURL(next); bv != "" || av != "" {
				return current, "", nil
			}
			continue
		}

		// Non-3xx destination reached: read bounded HTML (up to 2 MiB) for canonical BV fallback.
		maxHTML := int64(2 << 20)
		if p.client.MaxBodyBytes() < maxHTML {
			maxHTML = p.client.MaxBodyBytes()
		}
		data, readErr := httpx.ReadResponseBody(resp, maxHTML)
		if readErr != nil {
			return current, "", readErr
		}
		return current, string(data), nil
	}
	return current, "", httpx.ErrTooManyRedirects
}

func resolveExplicitPage(req *registry.ParseRequest) int {
	if req == nil {
		return 0
	}
	if req.Page > 0 {
		return req.Page
	}
	for _, key := range []string{"p", "page"} {
		if v := req.Param(key, ""); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func extractPageFromURL(rawURL string) int {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0
	}
	if pStr := strings.TrimSpace(u.Query().Get("p")); pStr != "" {
		if n, convErr := strconv.Atoi(pStr); convErr == nil && n > 0 {
			return n
		}
	}
	return 0
}

func extractIDFromParsedURL(u *url.URL) (bvid, aid string) {
	if u == nil {
		return "", ""
	}
	q := u.Query()
	if bv := matchBVID(q.Get("bvid")); bv != "" {
		return bv, ""
	}
	if av := strings.TrimSpace(q.Get("aid")); reDigitsID.MatchString(av) {
		return "", av
	}
	if bv := matchBVID(u.Path); bv != "" {
		return bv, ""
	}
	if m := reAVID.FindStringSubmatch(u.Path); len(m) == 2 {
		return "", m[1]
	}
	return "", ""
}

func parseBareIdentifier(text string) (bvid, aid string) {
	s := strings.TrimSpace(text)
	if s == "" {
		return "", ""
	}
	if bv := matchBVID(s); bv != "" {
		return bv, ""
	}
	if m := reAVID.FindStringSubmatch(s); len(m) == 2 {
		return "", m[1]
	}
	return "", ""
}

func extractBVIDFromHTML(html string) string {
	if m := reHTMLVideoBV.FindStringSubmatch(html); len(m) == 2 {
		return "BV" + m[1][2:]
	}
	if m := reStrictBV1.FindStringSubmatch(html); len(m) == 2 {
		return m[1]
	}
	return matchBVID(html)
}

func matchBVID(text string) string {
	m := reBVID.FindStringSubmatch(text)
	if len(m) != 2 {
		return ""
	}
	// Canonicalize prefix to uppercase "BV" while preserving exact case of the 10 Base58 characters.
	return "BV" + m[1][2:]
}

func resolveTargetQN(req *registry.ParseRequest, hasAuthCookie bool) int {
	raw := ""
	if req != nil {
		raw = strings.ToLower(strings.TrimSpace(firstNonEmpty(req.Quality, req.Param("qn", ""))))
	}
	switch raw {
	case "127", "8k":
		return 127
	case "125", "hdr":
		return 125
	case "120", "4k", "2160p":
		return 120
	case "116", "1080p60":
		return 116
	case "112", "1080p+", "high", "original":
		return 112
	case "80", "1080p":
		return 80
	case "64", "720p":
		return 64
	case "32", "480p":
		return 32
	case "16", "360p":
		return 16
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return n
	}
	if hasAuthCookie {
		return 112
	}
	return 80
}

// biliGetJSON performs a Bilibili API GET with ensured buvid3 cookie and automatically retries once
// using real buvid3/buvid4 from `/x/frontend/finger/spi` if datacenter risk-control (412 / -352 / -412) triggers.
func (p *Parser) biliGetJSON(ctx context.Context, endpoint, baseCookie string, dst any) (usedCookie string, status int, err error) {
	cookie := ensureBuvidCookie(baseCookie)
	body, status, err := p.doBiliGet(ctx, endpoint, cookie)
	if err != nil {
		return cookie, status, err
	}

	if status == http.StatusPreconditionFailed || isBiliRiskBody(body) {
		if realCookie := p.fetchRealBuvidCookie(ctx, cookie); realCookie != "" {
			cookie = realCookie
			body, status, err = p.doBiliGet(ctx, endpoint, cookie)
			if err != nil {
				return cookie, status, err
			}
		}
	}

	if err := json.Unmarshal(body, dst); err != nil {
		return cookie, status, err
	}
	return cookie, status, nil
}

func (p *Parser) doBiliGet(ctx context.Context, endpoint, cookie string) ([]byte, int, error) {
	headers := map[string]string{
		"User-Agent": httpx.DesktopUA,
		"Accept":     "application/json, text/plain, */*",
		"Referer":    "https://www.bilibili.com/",
		"Origin":     "https://www.bilibili.com",
	}
	if cookie != "" {
		headers["Cookie"] = cookie
	}
	body, status, _, err := p.client.GetBytes(ctx, endpoint, headers, p.client.MaxBodyBytes())
	return body, status, err
}

func isBiliRiskBody(body []byte) bool {
	var probe struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return false
	}
	return probe.Code == -352 || probe.Code == -412
}

func (p *Parser) fetchRealBuvidCookie(ctx context.Context, baseCookie string) string {
	spiURL := p.apiBaseURL + "/x/frontend/finger/spi"
	body, status, err := p.doBiliGet(ctx, spiURL, "")
	if err != nil || status < 200 || status >= 300 {
		return ""
	}
	var spi struct {
		Code int `json:"code"`
		Data struct {
			B3 string `json:"b_3"`
			B4 string `json:"b_4"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &spi); err != nil {
		return ""
	}
	b3 := strings.TrimSpace(spi.Data.B3)
	b4 := strings.TrimSpace(spi.Data.B4)
	if b3 == "" {
		return ""
	}
	cleaned := strings.Trim(reStripBuvid.ReplaceAllString(baseCookie, ""), " ;\t\r\n")
	var parts []string
	if cleaned != "" {
		parts = append(parts, cleaned)
	}
	parts = append(parts, "buvid3="+b3)
	if b4 != "" {
		parts = append(parts, "buvid4="+b4)
	}
	return strings.Join(parts, "; ")
}

func ensureBuvidCookie(cookie string) string {
	cookie = strings.Trim(cookie, " ;\t\r\n")
	if reHasBuvid3.MatchString(cookie) {
		return cookie
	}
	buvid := randomBuvid3()
	if cookie == "" {
		return "buvid3=" + buvid
	}
	return cookie + "; buvid3=" + buvid
}

func randomBuvid3() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012Xinfoc",
		uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]),
		uint16(b[4])<<8|uint16(b[5]),
		uint16(b[6])<<8|uint16(b[7]),
		uint16(b[8])<<8|uint16(b[9]),
		uint64(b[10])<<40|uint64(b[11])<<32|uint64(b[12])<<24|uint64(b[13])<<16|uint64(b[14])<<8|uint64(b[15]),
	)
}

func mapBiliAPIError(code int, message string) *contract.AppError {
	msg := strings.TrimSpace(message)
	switch code {
	case -400:
		if msg == "" {
			msg = "哔哩哔哩请求参数错误"
		}
		return contract.ErrBadRequest(msg)
	case -403, -404, 62002, 62004, 62012:
		if msg == "" {
			msg = "未找到该哔哩哔哩视频或稿件不可见"
		}
		return contract.ErrNotFound(msg)
	case -412, -352:
		return contract.ErrTooManyRequests("触发哔哩哔哩风控限制，请稍后重试")
	default:
		if msg == "" {
			msg = "哔哩哔哩解析失败"
		}
		return contract.ErrInternal(msg)
	}
}

type biliViewResponse struct {
	Code    int           `json:"code"`
	Message string        `json:"message"`
	Data    *biliViewData `json:"data"`
}

type biliViewData struct {
	Bvid      string         `json:"bvid"`
	Aid       int64          `json:"aid"`
	Videos    int            `json:"videos"`
	Pic       string         `json:"pic"`
	Title     string         `json:"title"`
	Pubdate   int64          `json:"pubdate"`
	Ctime     int64          `json:"ctime"`
	Desc      string         `json:"desc"`
	Duration  int64          `json:"duration"`
	Cid       int64          `json:"cid"`
	Dimension biliDimension  `json:"dimension"`
	Owner     biliOwner      `json:"owner"`
	Stat      *biliStat      `json:"stat"`
	Pages     []biliPage     `json:"pages"`
	SeasonID  int64          `json:"season_id"`
	UgcSeason *biliUgcSeason `json:"ugc_season"`
}

type biliDimension struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type biliOwner struct {
	Mid  int64  `json:"mid"`
	Name string `json:"name"`
	Face string `json:"face"`
}

type biliStat struct {
	View     *int64 `json:"view"`
	Danmaku  *int64 `json:"danmaku"`
	Reply    *int64 `json:"reply"`
	Favorite *int64 `json:"favorite"`
	Coin     *int64 `json:"coin"`
	Share    *int64 `json:"share"`
	Like     *int64 `json:"like"`
}

type biliPage struct {
	Cid       int64         `json:"cid"`
	Page      int           `json:"page"`
	Part      string        `json:"part"`
	Duration  int64         `json:"duration"`
	Dimension biliDimension `json:"dimension"`
}

type biliUgcSeason struct {
	ID       int64               `json:"id"`
	Title    string              `json:"title"`
	Cover    string              `json:"cover"`
	Intro    string              `json:"intro"`
	EpCount  int                 `json:"ep_count"`
	Sections []biliSeasonSection `json:"sections"`
}

type biliSeasonSection struct {
	ID       int64               `json:"id"`
	Title    string              `json:"title"`
	Episodes []biliSeasonEpisode `json:"episodes"`
}

type biliSeasonEpisode struct {
	ID    int64    `json:"id"`
	Aid   int64    `json:"aid"`
	Bvid  string   `json:"bvid"`
	Cid   int64    `json:"cid"`
	Title string   `json:"title"`
	Page  biliPage `json:"page"`
}

type biliPlayResponse struct {
	Code    int           `json:"code"`
	Message string        `json:"message"`
	Data    *biliPlayData `json:"data"`
}

type biliPlayData struct {
	Quality           int        `json:"quality"`
	Format            string     `json:"format"`
	Timelength        int64      `json:"timelength"`
	AcceptQuality     []int      `json:"accept_quality"`
	AcceptDescription []string   `json:"accept_description"`
	Durl              []biliDurl `json:"durl"`
	Dash              *biliDash  `json:"dash"`
}

type biliDurl struct {
	Order     int      `json:"order"`
	Length    int64    `json:"length"`
	Size      int64    `json:"size"`
	URL       string   `json:"url"`
	BackupURL []string `json:"backup_url"`
}

type biliDash struct {
	Duration int64            `json:"duration"`
	Video    []biliDashStream `json:"video"`
}

type biliDashStream struct {
	ID        int      `json:"id"`
	BaseURL   string   `json:"baseUrl"`
	BaseURL2  string   `json:"base_url"`
	BackupURL []string `json:"backupUrl"`
	Backup2   []string `json:"backup_url"`
	Bandwidth int64    `json:"bandwidth"`
	Codecs    string   `json:"codecs"`
	Width     int      `json:"width"`
	Height    int      `json:"height"`
}

// EpisodeMeta represents an episode in multi-P `extra.pages`.
type EpisodeMeta struct {
	Index          int    `json:"index"`
	Page           int    `json:"page"`
	Cid            string `json:"cid"`
	Title          string `json:"title"`
	Duration       int64  `json:"duration"`
	DurationFormat string `json:"duration_format"`
	Width          int    `json:"width,omitempty"`
	Height         int    `json:"height,omitempty"`
}

// SeasonMeta represents structured Bilibili UGC collection metadata under `extra.season`.
type SeasonMeta struct {
	ID       string              `json:"id"`
	Title    string              `json:"title"`
	Cover    string              `json:"cover,omitempty"`
	Intro    string              `json:"intro,omitempty"`
	EpCount  int                 `json:"ep_count"`
	Episodes []SeasonEpisodeMeta `json:"episodes,omitempty"`
}

// SeasonEpisodeMeta represents a single work inside a Bilibili UGC collection.
type SeasonEpisodeMeta struct {
	Section        string `json:"section,omitempty"`
	Bvid           string `json:"bvid"`
	Aid            string `json:"aid"`
	Cid            string `json:"cid"`
	Title          string `json:"title"`
	Duration       int64  `json:"duration"`
	DurationFormat string `json:"duration_format"`
}

func buildBilibiliMedia(vd *biliViewData, selectedPage biliPage, pageIndex int, pd *biliPlayData) (*contract.MediaData, bool) {
	primaryURL, qualityLabel, size, durationSec, backups := extractPlayStreams(pd, selectedPage)
	if primaryURL == "" {
		return nil, false
	}

	media := contract.NewMediaData()
	media.Type = contract.MediaTypeVideo
	media.Title = strings.TrimSpace(vd.Title)
	media.Desc = strings.TrimSpace(vd.Desc)

	authorID := ""
	if vd.Owner.Mid > 0 {
		authorID = strconv.FormatInt(vd.Owner.Mid, 10)
	}
	media.Author = contract.Author{
		Name:   strings.TrimSpace(vd.Owner.Name),
		ID:     authorID,
		Avatar: toHTTPS(vd.Owner.Face),
	}
	media.Cover = toHTTPS(vd.Pic)
	media.URL = primaryURL
	media.Quality = qualityLabel
	media.Size = size
	if durationSec > 0 {
		media.Duration = contract.DurationSeconds(durationSec)
	} else if selectedPage.Duration > 0 {
		media.Duration = contract.DurationSeconds(float64(selectedPage.Duration))
	} else if vd.Duration > 0 {
		media.Duration = contract.DurationSeconds(float64(vd.Duration))
	}
	media.CreateTime = vd.Pubdate
	if media.CreateTime <= 0 {
		media.CreateTime = vd.Ctime
	}
	if len(backups) > 0 {
		media.VideoBackup = backups
	}

	// Populate rich `extra` metadata (multi-P episodes, UGC collection, IDs as strings, statistics).
	if vd.Bvid != "" {
		media.Extra["bvid"] = vd.Bvid
	}
	if vd.Aid > 0 {
		media.Extra["aid"] = strconv.FormatInt(vd.Aid, 10)
	}
	if selectedPage.Cid > 0 {
		media.Extra["cid"] = strconv.FormatInt(selectedPage.Cid, 10)
	}
	media.Extra["page"] = pageIndex
	if strings.TrimSpace(selectedPage.Part) != "" {
		media.Extra["part"] = strings.TrimSpace(selectedPage.Part)
	}

	totalPages := len(vd.Pages)
	if totalPages == 0 {
		totalPages = 1
	}
	media.Extra["total_pages"] = totalPages

	if len(vd.Pages) > 0 {
		epList := make([]EpisodeMeta, 0, len(vd.Pages))
		for idx, pg := range vd.Pages {
			pNum := pg.Page
			if pNum <= 0 {
				pNum = idx + 1
			}
			epList = append(epList, EpisodeMeta{
				Index:          idx + 1,
				Page:           pNum,
				Cid:            strconv.FormatInt(pg.Cid, 10),
				Title:          strings.TrimSpace(pg.Part),
				Duration:       pg.Duration,
				DurationFormat: formatDurationHMS(pg.Duration),
				Width:          pg.Dimension.Width,
				Height:         pg.Dimension.Height,
			})
		}
		media.Extra["pages"] = epList
	}

	if len(pd.AcceptQuality) > 0 {
		media.Extra["accept_quality"] = pd.AcceptQuality
	}
	if len(pd.AcceptDescription) > 0 {
		media.Extra["accept_description"] = pd.AcceptDescription
	}

	if vd.UgcSeason != nil && vd.UgcSeason.ID > 0 {
		media.Extra["season"] = buildSeasonMeta(vd.UgcSeason)
	}

	if vd.Stat != nil {
		if stats, ok := buildBiliStats(vd.Stat); ok {
			media.Extra["statistics"] = stats
		}
		if vd.Stat.Coin != nil && *vd.Stat.Coin >= 0 {
			media.Extra["coin_count"] = *vd.Stat.Coin
		}
		if vd.Stat.Danmaku != nil && *vd.Stat.Danmaku >= 0 {
			media.Extra["danmaku_count"] = *vd.Stat.Danmaku
		}
	}

	return media, true
}

func extractPlayStreams(pd *biliPlayData, page biliPage) (primaryURL, quality string, size int64, durationSec float64, backups []contract.VideoBackupItem) {
	if pd == nil {
		return "", "", 0, 0, nil
	}
	quality = qnToLabel(pd.Quality)
	fmtName := normalizeBiliFormat(pd.Format)

	// Progressive MP4 / FLV (`durl`)
	if len(pd.Durl) > 0 && strings.TrimSpace(pd.Durl[0].URL) != "" {
		d0 := pd.Durl[0]
		primaryURL = toHTTPS(d0.URL)
		size = d0.Size
		if d0.Length > 0 {
			durationSec = float64(d0.Length) / 1000.0
		} else if pd.Timelength > 0 {
			durationSec = float64(pd.Timelength) / 1000.0
		}

		seen := map[string]bool{primaryURL: true}
		for _, bu := range d0.BackupURL {
			buHTTPS := toHTTPS(bu)
			if buHTTPS == "" || seen[buHTTPS] {
				continue
			}
			seen[buHTTPS] = true
			item := contract.VideoBackupItem{
				Label:   quality,
				Quality: quality,
				URL:     buHTTPS,
				Width:   page.Dimension.Width,
				Height:  page.Dimension.Height,
				Format:  fmtName,
				Codec:   "h264",
				Size:    d0.Size,
			}
			item.Normalize()
			backups = append(backups, item)
		}
		return primaryURL, quality, size, durationSec, backups
	}

	// Fallback: DASH video streams
	if pd.Dash != nil && len(pd.Dash.Video) > 0 {
		videos := slices.Clone(pd.Dash.Video)
		slices.SortStableFunc(videos, func(a, b biliDashStream) int {
			if c := cmp.Compare(b.ID, a.ID); c != 0 {
				return c
			}
			return cmp.Compare(b.Bandwidth, a.Bandwidth)
		})

		seen := make(map[string]bool)
		for _, v := range videos {
			u := toHTTPS(firstNonEmpty(v.BaseURL, v.BaseURL2))
			if u == "" {
				continue
			}
			qLabel := qnToLabel(v.ID)
			codec := normalizeDashCodec(v.Codecs)
			if primaryURL == "" {
				primaryURL = u
				if qLabel != "" {
					quality = qLabel
				}
				if pd.Dash.Duration > 0 {
					durationSec = float64(pd.Dash.Duration)
				}
			}
			if !seen[u] {
				seen[u] = true
				item := contract.VideoBackupItem{
					Label:   qLabel,
					Quality: qLabel,
					URL:     u,
					BitRate: v.Bandwidth,
					Width:   v.Width,
					Height:  v.Height,
					Format:  "m4s",
					Codec:   codec,
				}
				item.Normalize()
				backups = append(backups, item)
			}
		}
		if len(backups) <= 1 {
			backups = nil
		}
	}

	return primaryURL, quality, size, durationSec, backups
}

func buildSeasonMeta(us *biliUgcSeason) SeasonMeta {
	sm := SeasonMeta{
		ID:      strconv.FormatInt(us.ID, 10),
		Title:   strings.TrimSpace(us.Title),
		Cover:   toHTTPS(us.Cover),
		Intro:   strings.TrimSpace(us.Intro),
		EpCount: us.EpCount,
	}
	for _, sec := range us.Sections {
		secTitle := strings.TrimSpace(sec.Title)
		for _, ep := range sec.Episodes {
			aidStr := ""
			if ep.Aid > 0 {
				aidStr = strconv.FormatInt(ep.Aid, 10)
			}
			cidStr := ""
			if ep.Cid > 0 {
				cidStr = strconv.FormatInt(ep.Cid, 10)
			}
			dur := ep.Page.Duration
			sm.Episodes = append(sm.Episodes, SeasonEpisodeMeta{
				Section:        secTitle,
				Bvid:           ep.Bvid,
				Aid:            aidStr,
				Cid:            cidStr,
				Title:          strings.TrimSpace(ep.Title),
				Duration:       dur,
				DurationFormat: formatDurationHMS(dur),
			})
		}
	}
	if sm.EpCount <= 0 {
		sm.EpCount = len(sm.Episodes)
	}
	return sm
}

func buildBiliStats(st *biliStat) (contract.Statistics, bool) {
	if st == nil {
		return contract.Statistics{}, false
	}
	var s contract.Statistics
	has := false
	if st.View != nil && *st.View >= 0 {
		s.PlayCount = contract.Int64(*st.View)
		has = true
	}
	if st.Like != nil && *st.Like >= 0 {
		s.DiggCount = contract.Int64(*st.Like)
		has = true
	}
	if st.Reply != nil && *st.Reply >= 0 {
		s.CommentCount = contract.Int64(*st.Reply)
		has = true
	}
	if st.Favorite != nil && *st.Favorite >= 0 {
		s.CollectCount = contract.Int64(*st.Favorite)
		has = true
	}
	if st.Share != nil && *st.Share >= 0 {
		s.ShareCount = contract.Int64(*st.Share)
		has = true
	}
	return s, has
}

func qnToLabel(qn int) string {
	switch qn {
	case 127:
		return "8K"
	case 126:
		return "Dolby"
	case 125:
		return "HDR"
	case 120:
		return "4K"
	case 116:
		return "1080p60"
	case 112:
		return "1080p+"
	case 80:
		return "1080p"
	case 74:
		return "720p60"
	case 64:
		return "720p"
	case 32:
		return "480p"
	case 16:
		return "360p"
	case 6:
		return "240p"
	default:
		if qn > 0 {
			return strconv.Itoa(qn)
		}
		return ""
	}
}

func normalizeBiliFormat(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(lower, "mp4"):
		return "mp4"
	case strings.Contains(lower, "flv"):
		return "flv"
	default:
		if lower == "" {
			return "mp4"
		}
		return lower
	}
}

func normalizeDashCodec(codecs string) string {
	lower := strings.ToLower(strings.TrimSpace(codecs))
	switch {
	case strings.Contains(lower, "hev") || strings.Contains(lower, "hvc") || strings.Contains(lower, "265"):
		return "h265"
	case strings.Contains(lower, "av01") || strings.Contains(lower, "av1"):
		return "av1"
	case strings.Contains(lower, "avc") || strings.Contains(lower, "264"):
		return "h264"
	default:
		return lower
	}
}

// formatDurationHMS formats duration seconds into HH:MM:SS without the legacy `duration - 1` off-by-one bug
// or 24-hour `gmdate` wraparound on long courses.
func formatDurationHMS(sec int64) string {
	if sec <= 0 {
		return "00:00:00"
	}
	hours := sec / 3600
	minutes := (sec % 3600) / 60
	seconds := sec % 60
	return fmt.Sprintf("%02d:%02d:%02d", hours, minutes, seconds)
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
