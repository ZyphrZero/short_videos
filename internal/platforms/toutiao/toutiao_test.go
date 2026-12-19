package toutiao

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

func TestToutiaoInfoDomains(t *testing.T) {
	p := New(nil)
	info := p.Info()
	want := shareurl.PlatformHosts("toutiao")
	if !slices.Equal(info.Domains, want) {
		t.Fatalf("Info().Domains = %v, want %v", info.Domains, want)
	}
	if slices.Contains(info.Domains, "toutiaocdn.com") {
		t.Fatalf("Info().Domains must not contain media CDN toutiaocdn.com: %v", info.Domains)
	}
	for _, required := range []string{"www.toutiao.com", "adshare.toutiao.com", "ixigua.com", "365yg.com"} {
		if !slices.Contains(info.Domains, required) {
			t.Fatalf("Info().Domains missing %q: %v", required, info.Domains)
		}
	}
}

func TestToutiaoShortLinkDigitFixBase64AndSingleStream(t *testing.T) {
	var shortHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		// Short link containing digits (`i8x2abc`) BEFORE `/video/`:
		// Legacy toutiao.php regex `/[0-9]+|(?<=video\/)[0-9]+/` erroneously extracted "8" or "127"!
		case origHost == "www.toutiao.com" && r.URL.Path == "/is/i8x2abc/":
			shortHits.Add(1)
			if c := r.Header.Get("Cookie"); c != "" {
				t.Errorf("short link must not send Cookie header, got %q", c)
			}
			http.Redirect(w, r, "https://www.toutiao.com/video/7421234567890123456/", http.StatusFound)

		// Dedicated short-link host `adshare.toutiao.com` redirecting to `www.ixigua.com/{id}`
		case origHost == "adshare.toutiao.com" && r.URL.Path == "/share01":
			shortHits.Add(1)
			if c := r.Header.Get("Cookie"); c != "" {
				t.Errorf("adshare short link must not send Cookie header, got %q", c)
			}
			http.Redirect(w, r, "https://www.ixigua.com/7420000000000000001", http.StatusFound)

		case origHost == "www.toutiao.com" && r.URL.Path == "/video/7421234567890123456":
			// Verify no non-ASCII placeholder cookie ("自行更新") is ever sent!
			if c := r.Header.Get("Cookie"); c != "" {
				t.Errorf("expected no hardcoded dirty Cookie header, got %q", c)
			}

			b64URL1080 := base64.StdEncoding.EncodeToString([]byte("https://v3-web.toutiaovod.com/video_1080p.mp4"))
			renderJSON := `{
				"data": {
					"itemId": "7421234567890123456",
					"videoType": "video",
					"initialVideo": {
						"title": "头条4K+1080P解析测试",
						"coverUrl": "//p3-sign.toutiaoimg.com/cover.jpg",
						"publishTime": 1735660800,
						"videoPlayInfo": {
							"video_duration": 68.4,
							"video_list": [
								{
									"definition": "720p",
									"vtype": "mp4",
									"codec_type": "h264",
									"vwidth": 1280,
									"vheight": 720,
									"bitrate": 1200000,
									"size": 5242880,
									"main_url": "https://v3-web.toutiaovod.com/video_720p.mp4"
								},
								{
									"definition": "1080p",
									"vtype": "mp4",
									"codec_type": "h265",
									"vwidth": 1920,
									"vheight": 1080,
									"bitrate": 2800000,
									"size": 10485760,
									"main_url": "` + b64URL1080 + `"
								}
							]
						},
						"itemCell": {
							"userInfo": {
								"name": "头条创作者",
								"userID": "99887766",
								"avatarURL": "https://p3.toutiaoimg.com/avatar.jpg",
								"description": "优质科技领域创作者"
							},
							"videoAbility": {
								"music": {
									"title": "原声音乐",
									"author": "头条创作者",
									"url": "https://sf3-cdn-tos.douyinstatic.com/bgm.mp3",
									"cover": "https://p3.toutiaoimg.com/music.jpg"
								}
							},
							"itemCounter": {
								"videoPlayCount": 50000,
								"diggCount": 1200,
								"commentCount": 85,
								"shareCount": 40
							}
						}
					}
				}
			}`
			encoded := url.QueryEscape(renderJSON)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><body><script id="RENDER_DATA" type="application/json">` + encoded + `</script></body></html>`))

		// Single-stream video (only index 0; legacy toutiao.php hardcoded video_list[2] ?? video_list[1] and returned null)
		case origHost == "www.toutiao.com" && r.URL.Path == "/video/7420000000000000001":
			renderJSON := `{"data":{"itemId":"7420000000000000001","initialVideo":{"title":"单清晰度视频","videoPlayInfo":{"video_duration":12,"video_list":[{"definition":"480p","vwidth":854,"vheight":480,"main_url":"https://v3-web.toutiaovod.com/only_one.mp4"}]}}}}`
			_, _ = w.Write([]byte(`<script id="RENDER_DATA" type="application/json">` + url.QueryEscape(renderJSON) + `</script>`))

		// Expired / empty itemId (legacy toutiao.php had `empty($data) && empty($data['itemId'])` false-200 bug)
		case origHost == "www.toutiao.com" && r.URL.Path == "/video/7420000000000000404":
			renderJSON := `{"data":{"videoType":"deleted"}}`
			_, _ = w.Write([]byte(`<script id="RENDER_DATA" type="application/json">` + url.QueryEscape(renderJSON) + `</script>`))

		default:
			t.Errorf("unexpected upstream request: host=%q path=%q", origHost, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parser := New(httpxtest.NewHostRewriteClient(srv))

	// 1. `/is/` short link with digits + Base64 1080p stream selection
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "今日头条精彩视频 https://www.toutiao.com/is/i8x2abc/ 快来看",
	})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	m := res.Media
	if m.URL != "https://v3-web.toutiaovod.com/video_1080p.mp4" || m.Quality != "1080p" {
		t.Fatalf("expected 1080p decoded base64 stream, got url=%q quality=%q", m.URL, m.Quality)
	}
	if len(m.VideoBackup) != 2 || m.Size != 10485760 {
		t.Fatalf("unexpected backup/size: %+v / %d", m.VideoBackup, m.Size)
	}
	if m.Author.Name != "头条创作者" || m.Author.ID != "99887766" {
		t.Fatalf("unexpected author: %+v", m.Author)
	}
	if m.Music.Title != "原声音乐" || m.Music.URL == "" {
		t.Fatalf("unexpected music: %+v", m.Music)
	}

	// 2. `adshare.toutiao.com` short link -> `www.ixigua.com/{id}` single-stream video
	resAdshare, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://adshare.toutiao.com/share01",
	})
	if err != nil || resAdshare.Media.URL != "https://v3-web.toutiaovod.com/only_one.mp4" {
		t.Fatalf("adshare short link failed: err=%v media=%+v", err, resAdshare)
	}
	if shortHits.Load() != 2 {
		t.Fatalf("expected exactly 2 short-link requests, got %d", shortHits.Load())
	}

	// 3. Direct anchored paths (`/video/`, `/i{id}/`, `/a{id}`, `/365yg.com`) & explicit/bare IDs (zero short-link requests)
	directInputs := []*registry.ParseRequest{
		{URL: "https://www.toutiao.com/video/7420000000000000001"},
		{URL: "https://m.toutiao.com/i7420000000000000001/"},
		{URL: "https://www.toutiao.com/a7420000000000000001"},
		{URL: "https://www.365yg.com/group/7420000000000000001/"},
		{ID: "7420000000000000001"},
		{RawText: "7420000000000000001"},
	}
	for i, req := range directInputs {
		resSingle, err := parser.Parse(context.Background(), req)
		if err != nil || resSingle.Media.URL != "https://v3-web.toutiaovod.com/only_one.mp4" {
			t.Fatalf("direct case %d (%+v) failed: err=%v res=%+v", i, req, err, resSingle)
		}
	}
	if shortHits.Load() != 2 {
		t.Fatalf("direct/explicit inputs must not trigger short-link requests, hits=%d", shortHits.Load())
	}

	// 4. Deleted/empty itemId returns 404 AppError instead of false 200
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.toutiao.com/video/7420000000000000404",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError for expired link, got %v", err)
	}
}

func TestToutiaoSecurityValidationZeroRequestsAndRedirectGuard(t *testing.T) {
	var totalHits atomic.Int32
	var evilHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "adshare.toutiao.com" && r.URL.Path == "/evil-redirect":
			http.Redirect(w, r, "https://evil.com/video/7421234567890123456", http.StatusFound)
		case origHost == "www.toutiao.com" && r.URL.Path == "/is/cross-platform/":
			http.Redirect(w, r, "https://www.douyin.com/video/7421234567890123456", http.StatusFound)
		default:
			evilHits.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parser := New(httpxtest.NewHostRewriteClient(srv))

	// Zero-request rejections: unknown hosts, media CDN, cross-platform hosts, unanchored/bad paths, encoded paths, outer-ID bypass attempt.
	zeroReqCases := []struct {
		name string
		req  *registry.ParseRequest
	}{
		{name: "unknown domain", req: &registry.ParseRequest{URL: "https://evil.com/video/7421234567890123456"}},
		{name: "media CDN host", req: &registry.ParseRequest{URL: "https://toutiaocdn.com/video/7421234567890123456"}},
		{name: "other platform host", req: &registry.ParseRequest{URL: "https://www.douyin.com/video/7421234567890123456"}},
		{name: "evil URL with explicit ID bypass", req: &registry.ParseRequest{URL: "https://evil.com/video/7421234567890123456", ID: "7421234567890123456"}},
		{name: "non-short unknown path", req: &registry.ParseRequest{URL: "https://www.toutiao.com/user/7421234567890123456"}},
		{name: "unanchored leading path", req: &registry.ParseRequest{URL: "https://www.toutiao.com/foo/video/7421234567890123456"}},
		{name: "trailing path segments", req: &registry.ParseRequest{URL: "https://www.toutiao.com/video/7421234567890123456/extra"}},
		{name: "percent-encoded path", req: &registry.ParseRequest{URL: "https://www.toutiao.com/video/%37421234567890123456"}},
		{name: "non-short page without ID", req: &registry.ParseRequest{URL: "https://www.toutiao.com/about"}},
	}

	for _, tc := range zeroReqCases {
		t.Run(tc.name, func(t *testing.T) {
			before := totalHits.Load()
			_, err := parser.Parse(context.Background(), tc.req)
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
				t.Fatalf("expected 400 BadRequest, got %v", err)
			}
			if got := totalHits.Load() - before; got != 0 {
				t.Fatalf("expected 0 outbound HTTP requests, got %d", got)
			}
		})
	}

	// Short link redirecting outside toutiao allowlist must be blocked after 1 short-link hop with 0 hits to target.
	redirectBlockCases := []struct {
		name string
		url  string
	}{
		{name: "adshare redirect to evil host", url: "https://adshare.toutiao.com/evil-redirect"},
		{name: "is short link redirect to other platform", url: "https://www.toutiao.com/is/cross-platform/"},
	}
	for _, tc := range redirectBlockCases {
		t.Run(tc.name, func(t *testing.T) {
			before := totalHits.Load()
			_, err := parser.Parse(context.Background(), &registry.ParseRequest{URL: tc.url})
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
				t.Fatalf("expected 400 BadRequest on off-platform redirect, got %v", err)
			}
			if got := totalHits.Load() - before; got != 1 {
				t.Fatalf("expected exactly 1 short-link hop request, got %d", got)
			}
			if evilHits.Load() != 0 {
				t.Fatalf("off-platform redirect target must never be requested, evilHits=%d", evilHits.Load())
			}
		})
	}
}
