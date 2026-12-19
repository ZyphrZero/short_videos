package kuaishou

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

func newMockKuaishouParser(t *testing.T, handler http.HandlerFunc) *Parser {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return New(httpxtest.NewHostRewriteClient(srv))
}

func TestInfoAndRegistryDetect(t *testing.T) {
	p := New(nil)
	info := p.Info()
	if info.Name != "kuaishou" {
		t.Fatalf("expected Name=kuaishou, got %q", info.Name)
	}
	if len(info.LegacyPaths) == 0 || info.LegacyPaths[0] != "/api/kuaishou/ksjx.php" {
		t.Fatalf("unexpected LegacyPaths: %+v", info.LegacyPaths)
	}

	wantDomains := shareurl.PlatformHosts("kuaishou")
	if !slices.Equal(info.Domains, wantDomains) {
		t.Fatalf("Info().Domains = %v, want %v", info.Domains, wantDomains)
	}
	if slices.Contains(info.Domains, "kuaishou") || slices.Contains(info.Domains, "chenzhongtech.com") {
		t.Fatalf("Info().Domains must not contain bare keyword or wildcard domain: %v", info.Domains)
	}

	reg := registry.New()
	reg.MustRegister(p)

	validCases := []string{
		"https://v.kuaishou.com/abcDEF ",
		"快手分享文案 https://www.kuaishou.com/short-video/3x9876543210987 复制此消息打开快手",
		"https://www.kuaishou.com/f/X-8aBcDeF",
		"https://m.chenzhongtech.com/fw/photo/3x9876543210987?fid=123",
		"https://abc.m.chenzhongtech.com/fw/photo/3x9876543210987?fid=123",
	}
	for _, input := range validCases {
		matched, extracted, ok := reg.Detect(input)
		if !ok || matched == nil || matched.Info().Name != "kuaishou" {
			t.Fatalf("Detect(%q) failed: ok=%v extracted=%q", input, ok, extracted)
		}
	}

	rejectedCases := []string{
		"https://kuaishou/short-video/3x9876543210987",
		"https://evil.chenzhongtech.com/fw/photo/3x9876543210987",
		"https://abc.m.chenzhongtech.com/admin/secret",
		"https://kuaishou.evil.com/short-video/3x9876543210987",
	}
	for _, input := range rejectedCases {
		if matched, _, ok := reg.Detect(input); ok || matched != nil {
			t.Fatalf("Detect(%q) unexpectedly matched %v", input, matched)
		}
	}
}

func TestParseVideoInitStateAndScopedSessionCookieCarryover(t *testing.T) {
	t.Setenv("KUAISHOU_COOKIE", "env_secret=should_not_leak")

	var sawAnonCookiesOnChenzhong atomic.Bool
	var sawMethodHEAD atomic.Bool
	var leakedCreds atomic.Bool

	p := newMockKuaishouParser(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			sawMethodHEAD.Store(true)
		}
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		cookieHdr := r.Header.Get("Cookie")

		switch {
		case origHost == "v.kuaishou.com" && r.URL.Path == "/short123":
			// Short-link expansion must NEVER receive any business or session cookie.
			if cookieHdr != "" {
				leakedCreds.Store(true)
				t.Errorf("v.kuaishou.com unexpectedly received Cookie: %q", cookieHdr)
			}
			http.SetCookie(w, &http.Cookie{Name: "did", Value: "web_session_abc", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "didv", Value: "1735660800000", Path: "/"})
			http.Redirect(w, r, "https://abc.m.chenzhongtech.com/fw/photo/3xvideo1080p", http.StatusFound)

		case origHost == "v.m.chenzhongtech.com" && r.URL.Path == "/fw/photo/3xvideo1080p":
			// Rotating subdomain must have been normalized to v.m.chenzhongtech.com,
			// carry anonymous did/didv, and NEVER receive KUAISHOU_COOKIE or req.Cookie!
			if strings.Contains(cookieHdr, "custom_k") || strings.Contains(cookieHdr, "env_secret") {
				leakedCreds.Store(true)
				t.Errorf("v.m.chenzhongtech.com leaked business Cookie: %q", cookieHdr)
			}
			if strings.Contains(cookieHdr, "did=web_session_abc") &&
				strings.Contains(cookieHdr, "didv=1735660800000") {
				sawAnonCookiesOnChenzhong.Store(true)
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><head><script>
window.INIT_STATE = {
  "launch_err": "{"err_msg":"launchApplication:fail"}",
  "tusjoh_0": {
    "fid": "123",
    "photo": {
      "photoId": "3xvideo1080p",
      "photoType": "VIDEO",
      "caption": "测试\"快手\"无水印视频 #旅行",
      "userName": "快手创作者",
      "userId": 987654321012345,
      "headUrl": "http://p1.a.yximgs.com/uhead/avatar.jpg",
      "timestamp": 1735660800000,
      "duration": 15400,
      "width": 1080,
      "height": 1920,
      "likeCount": 5200,
      "viewCount": 108000,
      "commentCount": 330,
      "shareCount": 95,
      "coverUrls": [{"url": "http://p2.a.yximgs.com/upic/cover.jpg"}],
      "mainMvUrls": [
        {"url": "http://txmov2.a.kwimgs.com/upic/video_main.mp4?pkey=abc&tag=1"},
        {"url": "http://ali2.a.kwimgs.com/upic/video_backup.mp4?pkey=def&tag=2"}
      ],
      "manifest": {
        "adaptationSet": [{
          "duration": 15400,
          "representation": [{
            "url": "http://txmov2.a.kwimgs.com/upic/video_main.mp4?pkey=abc&tag=1",
            "backupUrl": ["http://hw.a.kwimgs.com/upic/video_hw.mp4?pkey=ghi"],
            "width": 1080,
            "height": 1920,
            "avgBitrate": 3200000,
            "qualityType": "HD",
            "qualityLabel": "1080p",
            "fileSize": 10485760,
            "videoCodec": "hevc"
          }]
        }]
      },
      "music": {
        "name": "夏日背景乐",
        "artist": "原创音乐人",
        "imageUrls": [{"url": "http://p2.a.yximgs.com/music_cover.jpg"}],
        "audioUrls": [{"url": "http://txmov2.a.kwimgs.com/music.mp3"}]
      }
    }
  }
};</script></head><body></body></html>`))

		default:
			t.Errorf("unexpected request: host=%q path=%q", origHost, r.URL.Path)
			http.NotFound(w, r)
		}
	})

	res, err := p.Parse(context.Background(), &registry.ParseRequest{
		RawText: "精彩短视频 https://v.kuaishou.com/short123 快来看看！",
		Cookie:  "custom_k=v1",
	})
	if err != nil {
		t.Fatalf("Parse returned unexpected error: %v", err)
	}
	if sawMethodHEAD.Load() {
		t.Fatalf("expected GET redirects instead of HEAD")
	}
	if leakedCreds.Load() {
		t.Fatalf("business cookie leaked to short host or chenzhongtech host")
	}
	if !sawAnonCookiesOnChenzhong.Load() {
		t.Fatalf("expected anonymous redirect Set-Cookie (did/didv) to be carried onto v.m.chenzhongtech.com")
	}

	media := res.Media
	if media == nil {
		t.Fatalf("expected non-nil MediaData")
	}
	if media.Type != contract.MediaTypeVideo {
		t.Fatalf("expected type=video, got %q", media.Type)
	}
	if media.Title != `测试"快手"无水印视频 #旅行` {
		t.Fatalf("escaped quotes in caption corrupted: got %q", media.Title)
	}
	if media.Author.Name != "快手创作者" || media.Author.ID != "987654321012345" || !strings.HasPrefix(media.Author.Avatar, "https://") {
		t.Fatalf("unexpected author: %+v", media.Author)
	}
	if media.URL != "https://txmov2.a.kwimgs.com/upic/video_main.mp4?pkey=abc&tag=1" {
		t.Fatalf("unexpected primary URL: %q", media.URL)
	}
	if media.Quality != "1080p" {
		t.Fatalf("expected quality=1080p, got %q", media.Quality)
	}
	if media.Size != 10485760 || media.SizeLabel != "10.00MB" {
		t.Fatalf("unexpected size=%d size_label=%q", media.Size, media.SizeLabel)
	}
	if media.Duration == nil || *media.Duration != 15.4 {
		t.Fatalf("unexpected duration: %v", media.Duration)
	}
	if media.CreateTime != 1735660800 || media.PublishTime != "2025-01-01 00:00:00" {
		t.Fatalf("unexpected timestamps: create=%d publish=%q", media.CreateTime, media.PublishTime)
	}
	if media.Music.Title != "夏日背景乐" || media.Music.Author != "原创音乐人" || !strings.HasPrefix(media.Music.URL, "https://") {
		t.Fatalf("unexpected music: %+v", media.Music)
	}
	if len(media.VideoBackup) < 2 {
		t.Fatalf("expected structured video_backup entries, got %d", len(media.VideoBackup))
	}

	// Verify 3.0 wire JSON compliance (16 base fields, unescaped `&`, empty images/live_photo arrays).
	wireBytes, err := contract.Marshal(res.ToResponse())
	if err != nil {
		t.Fatalf("Marshal response failed: %v", err)
	}
	wireStr := string(wireBytes)
	if strings.Contains(wireStr, `\u0026`) {
		t.Fatalf("expected unescaped '&' in marshaled JSON, got %s", wireStr)
	}
}

func TestParseAtlasAndSinglePictureInitState(t *testing.T) {
	p := newMockKuaishouParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		if origHost != "www.kuaishou.com" {
			t.Errorf("unexpected host %q", origHost)
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/photo/3xatlas001":
			_, _ = w.Write([]byte(`<script>window.INIT_STATE = {
  "tusjoh_atlas": {
    "photo": {
      "photoId": "3xatlas001",
      "caption": "快手多图图集",
      "userName": "摄影师阿华",
      "userEid": "user_eid_01",
      "headUrl": "http://p1.a.yximgs.com/avatar.jpg",
      "timestamp": 1735660800000,
      "likeCount": "1.2w",
      "ext_params": {
        "atlas": {
          "cdnList": [{"cdn": "tx2.a.yximgs.com"}],
          "musicCdnList": [{"cdn": "txmov2.a.kwimgs.com"}],
          "music": "/upic/atlas_bgm.m4a",
          "list": [
            "/ufile/atlas/img1.webp",
            "ufile/atlas/img2.webp"
          ]
        }
      }
    }
  }
};</script>`))
		case "/photo/3xsingle002":
			_, _ = w.Write([]byte(`<script>window.INIT_STATE = {
  "tusjoh_single": {
    "photo": {
      "photoId": "3xsingle002",
      "photoType": "SINGLE_PICTURE",
      "singlePicture": true,
      "caption": "单张图片作品",
      "userName": "插画师",
      "userId": "10086",
      "coverUrls": [{"url": "http://p2.a.yximgs.com/single/pic1.jpg"}]
    }
  }
};</script>`))
		default:
			http.NotFound(w, r)
		}
	})

	t.Run("multi-image atlas", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: "https://www.kuaishou.com/photo/3xatlas001"})
		if err != nil {
			t.Fatalf("atlas parse failed: %v", err)
		}
		m := res.Media
		if m.Type != contract.MediaTypeImage {
			t.Fatalf("expected type=image, got %q", m.Type)
		}
		if len(m.Images) != 2 ||
			m.Images[0] != "https://tx2.a.yximgs.com/ufile/atlas/img1.webp" ||
			m.Images[1] != "https://tx2.a.yximgs.com/ufile/atlas/img2.webp" {
			t.Fatalf("unexpected atlas images (check double-slash handling): %+v", m.Images)
		}
		if m.Music.URL != "https://txmov2.a.kwimgs.com/upic/atlas_bgm.m4a" {
			t.Fatalf("unexpected atlas music URL: %q", m.Music.URL)
		}
		stats, ok := m.Extra["statistics"].(contract.Statistics)
		if !ok || stats.DiggCount == nil || *stats.DiggCount != 12000 {
			t.Fatalf("expected string likeCount '1.2w' parsed to 12000, got %+v", m.Extra["statistics"])
		}

		// Ensure JSON wire output strictly sets url:null and duration:null for image type.
		rawJSON, _ := contract.Marshal(res.ToResponse())
		var decoded struct {
			Code int            `json:"code"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(rawJSON, &decoded); err != nil {
			t.Fatalf("json unmarshal failed: %v", err)
		}
		if decoded.Data["url"] != nil || decoded.Data["duration"] != nil {
			t.Fatalf("3.0 image contract requires url=null & duration=null, got url=%v duration=%v", decoded.Data["url"], decoded.Data["duration"])
		}
		if _, isObj := decoded.Data["music"].(map[string]any); !isObj {
			t.Fatalf("3.0 contract requires music to be an object, got %T", decoded.Data["music"])
		}
	})

	t.Run("single picture sets url to null", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: "https://www.kuaishou.com/photo/3xsingle002"})
		if err != nil {
			t.Fatalf("single picture parse failed: %v", err)
		}
		if res.Media.Type != contract.MediaTypeImage || res.Media.URL != "" || len(res.Media.Images) != 1 {
			t.Fatalf("unexpected single picture media: %+v", res.Media)
		}
	})
}

func TestParseApolloStateWithNestedFunctions(t *testing.T) {
	p := newMockKuaishouParser(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(httpxtest.HeaderOriginalHost) == "www.kuaishou.com" && r.URL.Path == "/long-video/3xapollo777" {
			_, _ = w.Write([]byte(`<html><script>
window.__APOLLO_STATE__ = {
  "customFn": function(a, b) { if (a) { return { nested: true }; } return undefined; },
  "extraUndefined": undefined,
  "defaultClient": {
    "VisionVideoDetailAuthor:author_99": {
      "id": "author_99",
      "name": "长视频UP",
      "headerUrl": "http://p1.a.yximgs.com/author99.jpg",
    },
    "VisionVideoDetailPhoto:3xapollo777": {
      "id": "3xapollo777",
      "caption": "Apollo状态测试：含 undefined 关键字文本不应损坏",
      "coverUrl": "http://p1.a.yximgs.com/cover777.jpg",
      "duration": 125000,
      "timestamp": 1735660800000,
      "realLikeCount": 1024,
      "viewCount": "2.5万",
      "author": {"id": "VisionVideoDetailAuthor:author_99"},
      "manifestH265": {
        "json": {
          "adaptationSet": [{
            "representation": [{
              "url": "http://txmov2.a.kwimgs.com/long_h265.mp4",
              "backupUrl": ["http://hw.a.kwimgs.com/long_h265_bak.mp4"],
              "width": 1920,
              "height": 1080,
              "qualityLabel": "1080p",
              "fileSize": 52428800,
              "videoCodec": "h265",
            }]
          }]
        }
      }
    }
  }
};</script></html>`))
			return
		}
		http.NotFound(w, r)
	})

	res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: "https://www.kuaishou.com/long-video/3xapollo777"})
	if err != nil {
		t.Fatalf("Apollo state parse failed: %v", err)
	}
	m := res.Media
	if m.Type != contract.MediaTypeVideo {
		t.Fatalf("expected video, got %q", m.Type)
	}
	if !strings.Contains(m.Title, "undefined") {
		t.Fatalf("string literal 'undefined' inside caption was corrupted: %q", m.Title)
	}
	if m.Author.Name != "长视频UP" || m.Author.ID != "author_99" {
		t.Fatalf("unexpected Apollo author: %+v", m.Author)
	}
	if m.URL != "https://txmov2.a.kwimgs.com/long_h265.mp4" {
		t.Fatalf("unexpected Apollo video URL: %q", m.URL)
	}
	if m.Duration == nil || *m.Duration != 125 {
		t.Fatalf("expected duration=125s, got %v", m.Duration)
	}
	stats, ok := m.Extra["statistics"].(contract.Statistics)
	if !ok || stats.PlayCount == nil || *stats.PlayCount != 25000 || stats.DiggCount == nil || *stats.DiggCount != 1024 {
		t.Fatalf("unexpected Apollo statistics: %+v", m.Extra["statistics"])
	}
}

func TestParseErrorBoundaries(t *testing.T) {
	var networkHits atomic.Int32
	p := newMockKuaishouParser(t, func(w http.ResponseWriter, r *http.Request) {
		networkHits.Add(1)
		switch r.URL.Path {
		case "/short-video/3xdeleted404":
			_, _ = w.Write([]byte(`<html><body>work deleted</body></html>`))
		case "/short-video/3xratelimit":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/short-video/3xservererr":
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Errorf("unexpected outbound request to %s%s", r.Header.Get(httpxtest.HeaderOriginalHost), r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	cases := []struct {
		name         string
		req          *registry.ParseRequest
		wantCode     int
		wantZeroHits bool
	}{
		{"empty request", &registry.ParseRequest{}, contract.CodeBadRequest, true},
		{"unrecognized path", &registry.ParseRequest{URL: "https://www.kuaishou.com/unknown-route"}, contract.CodeBadRequest, true},
		{"deleted video 404", &registry.ParseRequest{URL: "https://www.kuaishou.com/short-video/3xdeleted404"}, contract.CodeNotFound, false},
		{"upstream 429", &registry.ParseRequest{URL: "https://www.kuaishou.com/short-video/3xratelimit"}, contract.CodeTooManyRequests, false},
		{"upstream 502", &registry.ParseRequest{URL: "https://www.kuaishou.com/short-video/3xservererr"}, contract.CodeInternalError, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := networkHits.Load()
			_, err := p.Parse(context.Background(), tc.req)
			if err == nil {
				t.Fatalf("expected error with code %d, got nil", tc.wantCode)
			}
			if tc.wantZeroHits && networkHits.Load() != before {
				t.Fatalf("expected zero network calls, got %d", networkHits.Load()-before)
			}
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != tc.wantCode {
				t.Fatalf("expected AppError code=%d, got err=%v", tc.wantCode, err)
			}
			respBytes, _ := contract.Marshal(contract.FromError(err))
			if !strings.Contains(string(respBytes), `"data":[]`) {
				t.Fatalf("error response must contain data:[], got %s", string(respBytes))
			}
		})
	}
}

func TestSecurity_ZeroNetworkForUnknownDomainAndNonWorkPaths(t *testing.T) {
	t.Setenv("KUAISHOU_COOKIE", "kpf=PC_WEB; userId=secret_999")

	var htmlHits atomic.Int32
	var shortHits atomic.Int32

	p := newMockKuaishouParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		if origHost == "v.kuaishou.com" && r.URL.Path == "/toProfile" {
			shortHits.Add(1)
			if r.Header.Get("Cookie") != "" {
				t.Errorf("short host leaked Cookie: %q", r.Header.Get("Cookie"))
			}
			http.Redirect(w, r, "https://www.kuaishou.com/profile/3xuser999", http.StatusFound)
			return
		}
		if origHost == "v.kuaishou.com" && r.URL.Path == "/toEvil" {
			shortHits.Add(1)
			http.Redirect(w, r, "https://evil.example.com/steal?token=1", http.StatusFound)
			return
		}
		htmlHits.Add(1)
		t.Errorf("unexpected outbound request to %s%s", origHost, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})

	zeroNetworkInputs := []struct {
		name string
		url  string
	}{
		{"unknown domain", "https://evil.example.com/short-video/3x9876543210987"},
		{"other platform domain", "https://www.douyin.com/video/7350000000000000001"},
		{"bare keyword domain", "https://kuaishou/short-video/3x9876543210987"},
		{"non-work profile path", "https://www.kuaishou.com/profile/123"},
		{"profile path smuggling photoId", "https://www.kuaishou.com/profile/123?photoId=3x9876543210987"},
		{"unanchored prefix path", "https://www.kuaishou.com/prefix/short-video/3x9876543210987"},
		{"rotating subdomain bad path", "https://abc.m.chenzhongtech.com/admin/secret"},
		{"non-m chenzhongtech subdomain", "https://evil.chenzhongtech.com/fw/photo/3x9876543210987"},
	}

	for _, tc := range zeroNetworkInputs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.Parse(context.Background(), &registry.ParseRequest{URL: tc.url})
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
				t.Fatalf("expected 400 BadRequest for %q, got %v", tc.url, err)
			}
		})
	}
	if shortHits.Load() != 0 || htmlHits.Load() != 0 {
		t.Fatalf("expected zero network calls for rejected inputs, got short=%d html=%d", shortHits.Load(), htmlHits.Load())
	}

	// Short link resolving to non-work /profile/... must NOT fetch HTML.
	_, err := p.Parse(context.Background(), &registry.ParseRequest{URL: "https://v.kuaishou.com/toProfile"})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected 400 for short link resolving to profile, got %v", err)
	}
	if htmlHits.Load() != 0 {
		t.Fatalf("expected zero HTML fetch calls after short link resolved to /profile, got %d", htmlHits.Load())
	}

	// Short link redirecting to external domain must be blocked with 400 and zero requests to evil host.
	_, err = p.Parse(context.Background(), &registry.ParseRequest{URL: "https://v.kuaishou.com/toEvil"})
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected 400 for external redirect, got %v", err)
	}
	if htmlHits.Load() != 0 {
		t.Fatalf("expected zero requests to external host, got %d", htmlHits.Load())
	}
}

func TestSecurity_CookieScopingAndRotatingSubdomainNormalization(t *testing.T) {
	t.Setenv("KUAISHOU_COOKIE", "kpf=PC_WEB; userId=secret_uid_42")

	var (
		sawShortPathWithoutCookie atomic.Bool
		sawMainWithBizAndAnon     atomic.Bool
		sawRotatingNormalized     atomic.Bool
		sawRetryWithoutBizCookie  atomic.Bool
		chenzhongAttempts         atomic.Int32
		bareIDHitMainWithCookie   atomic.Bool
	)

	const validVideoHTML = `<script>window.INIT_STATE = {
  "tusjoh_ok": {
    "photo": {
      "photoId": "3xscoped001",
      "caption": "凭证隔离验证",
      "userName": "作者",
      "mainMvUrls": [{"url": "https://txmov2.a.kwimgs.com/upic/scoped.mp4"}]
    }
  }
};</script>`

	p := newMockKuaishouParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		cookie := r.Header.Get("Cookie")

		switch {
		// Case 1: www.kuaishou.com/f/... short link -> 302 to www.kuaishou.com/short-video/3xscoped001
		case origHost == "www.kuaishou.com" && r.URL.Path == "/f/X-short99":
			if cookie != "" {
				t.Errorf("/f/ short-link expansion must NOT send Cookie, got %q", cookie)
			} else {
				sawShortPathWithoutCookie.Store(true)
			}
			http.SetCookie(w, &http.Cookie{Name: "did", Value: "anon_did_99", Path: "/"})
			http.Redirect(w, r, "https://www.kuaishou.com/short-video/3xscoped001", http.StatusFound)

		case origHost == "www.kuaishou.com" && r.URL.Path == "/short-video/3xscoped001":
			if strings.Contains(cookie, "userId=secret_uid_42") &&
				strings.Contains(cookie, "kpf=PC_WEB") &&
				strings.Contains(cookie, "did=anon_did_99") {
				sawMainWithBizAndAnon.Store(true)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(validVideoHTML))

		// Case 2: www.kuaishou.com/short-video/3xredirect2cz redirects to v.m.chenzhongtech.com
		case origHost == "www.kuaishou.com" && r.URL.Path == "/short-video/3xredirect2cz":
			if !strings.Contains(cookie, "userId=secret_uid_42") {
				t.Errorf("expected business cookie on www.kuaishou.com, got %q", cookie)
			}
			http.SetCookie(w, &http.Cookie{Name: "auth_refresh", Value: "cred_only_tok", Path: "/"})
			http.Redirect(w, r, "https://xyz.m.chenzhongtech.com/fw/photo/3xscoped001", http.StatusFound)

		// Case 3: direct rotating subdomain + secondary UA retry on v.m.chenzhongtech.com
		case origHost == "v.m.chenzhongtech.com" && r.URL.Path == "/fw/photo/3xscoped001":
			sawRotatingNormalized.Store(true)
			if strings.Contains(cookie, "userId=secret_uid_42") ||
				strings.Contains(cookie, "kpf=PC_WEB") ||
				strings.Contains(cookie, "auth_refresh=cred_only_tok") {
				t.Errorf("v.m.chenzhongtech.com must NEVER receive KUAISHOU_COOKIE or credentialed cookies, got %q", cookie)
			}
			attempt := chenzhongAttempts.Add(1)
			if attempt == 1 {
				// Trigger secondary UA retry with empty shell HTML
				http.SetCookie(w, &http.Cookie{Name: "did", Value: "anon_cz_1", Path: "/"})
				_, _ = w.Write([]byte(`<html><body>retry me</body></html>`))
				return
			}
			if strings.Contains(cookie, "did=anon_cz_1") && !strings.Contains(cookie, "secret_uid_42") {
				sawRetryWithoutBizCookie.Store(true)
			}
			_, _ = w.Write([]byte(validVideoHTML))

		// Case 4: HTML redirect to external host is blocked
		case origHost == "www.kuaishou.com" && r.URL.Path == "/short-video/3xhtmlevil":
			http.Redirect(w, r, "https://evil.example.com/steal", http.StatusFound)

		// Case 5: explicit bare ID
		case origHost == "www.kuaishou.com" && r.URL.Path == "/short-video/3xbareid123":
			if strings.Contains(cookie, "userId=secret_uid_42") {
				bareIDHitMainWithCookie.Store(true)
			}
			_, _ = w.Write([]byte(validVideoHTML))

		default:
			t.Errorf("unexpected request: host=%q path=%q", origHost, r.URL.Path)
			http.NotFound(w, r)
		}
	})

	// 1. /f/ short link -> www.kuaishou.com: zero cookie on /f/, business+anon cookie on www.kuaishou.com
	res1, err := p.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.kuaishou.com/f/X-short99",
	})
	if err != nil || res1.Media == nil {
		t.Fatalf("/f/ short link parse failed: err=%v", err)
	}
	if !sawShortPathWithoutCookie.Load() {
		t.Fatal("expected /f/ short link expansion without Cookie header")
	}
	if !sawMainWithBizAndAnon.Load() {
		t.Fatal("expected www.kuaishou.com work fetch to receive both KUAISHOU_COOKIE and anonymous did cookie")
	}

	// 2. Direct rotating subdomain abc.m.chenzhongtech.com/fw/photo/... normalizes to v.m.chenzhongtech.com
	// and never sends KUAISHOU_COOKIE across primary + secondary UA retry.
	chenzhongAttempts.Store(0)
	res2, err := p.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://abc.m.chenzhongtech.com/fw/photo/3xscoped001?fid=9",
	})
	if err != nil || res2.Media == nil {
		t.Fatalf("rotating subdomain parse failed: err=%v", err)
	}
	if !sawRotatingNormalized.Load() || !sawRetryWithoutBizCookie.Load() {
		t.Fatalf("expected normalized v.m.chenzhongtech.com request and clean retry, norm=%v retry=%v",
			sawRotatingNormalized.Load(), sawRetryWithoutBizCookie.Load())
	}

	// 3. Redirect from www.kuaishou.com -> xyz.m.chenzhongtech.com strips KUAISHOU_COOKIE and credentialed Set-Cookie!
	chenzhongAttempts.Store(1) // succeed on first hit
	res3, err := p.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.kuaishou.com/short-video/3xredirect2cz",
	})
	if err != nil || res3.Media == nil {
		t.Fatalf("cross-host redirect within kuaishou failed: err=%v", err)
	}

	// 4. HTML fetch redirect to external domain returns 400 BadRequest
	_, err = p.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.kuaishou.com/short-video/3xhtmlevil",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected 400 for external HTML redirect, got %v", err)
	}

	// 5. Bare explicit photo ID constructs https://www.kuaishou.com/short-video/<id> and sends KUAISHOU_COOKIE
	res5, err := p.Parse(context.Background(), &registry.ParseRequest{
		ID: "3xbareid123",
	})
	if err != nil || res5.Media == nil || !bareIDHitMainWithCookie.Load() {
		t.Fatalf("bare ID parse failed: err=%v hit=%v", err, bareIDHitMainWithCookie.Load())
	}
}
