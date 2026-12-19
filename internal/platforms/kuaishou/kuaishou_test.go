package kuaishou

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

func TestInfoAndRegistryDetect(t *testing.T) {
	p := New(nil)
	info := p.Info()
	if info.Name != "kuaishou" {
		t.Fatalf("expected Name=kuaishou, got %q", info.Name)
	}
	if len(info.LegacyPaths) == 0 || info.LegacyPaths[0] != "/api/kuaishou/ksjx.php" {
		t.Fatalf("unexpected LegacyPaths: %+v", info.LegacyPaths)
	}

	reg := registry.New()
	reg.MustRegister(p)

	cases := []string{
		"https://v.kuaishou.com/abcDEF ",
		"快手分享文案 https://www.kuaishou.com/short-video/3x9876543210987 复制此消息打开快手",
		"https://m.chenzhongtech.com/fw/photo/3x9876543210987?fid=123",
	}
	for _, input := range cases {
		matched, extracted, ok := reg.Detect(input)
		if !ok || matched == nil || matched.Info().Name != "kuaishou" {
			t.Fatalf("Detect(%q) failed: ok=%v extracted=%q", input, ok, extracted)
		}
	}
}

func TestParseVideoInitStateAndSessionCookieCarryover(t *testing.T) {
	var sawCookies atomic.Bool
	var sawMethodHEAD atomic.Bool

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			sawMethodHEAD.Store(true)
		}
		switch r.URL.Path {
		case "/s/short123":
			http.SetCookie(w, &http.Cookie{Name: "did", Value: "web_session_abc", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "didv", Value: "1735660800000", Path: "/"})
			http.Redirect(w, r, srv.URL+"/fw/photo/3xvideo1080p", http.StatusFound)
		case "/fw/photo/3xvideo1080p":
			cookieHdr := r.Header.Get("Cookie")
			if strings.Contains(cookieHdr, "did=web_session_abc") &&
				strings.Contains(cookieHdr, "didv=1735660800000") &&
				strings.Contains(cookieHdr, "custom_k=v1") {
				sawCookies.Store(true)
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
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpx.NewTestClient(srv.Client()))
	res, err := p.Parse(context.Background(), &registry.ParseRequest{
		RawText: "精彩短视频 " + srv.URL + "/s/short123 快来看看！",
		Cookie:  "custom_k=v1",
	})
	if err != nil {
		t.Fatalf("Parse returned unexpected error: %v", err)
	}
	if sawMethodHEAD.Load() {
		t.Fatalf("expected GET redirects instead of HEAD")
	}
	if !sawCookies.Load() {
		t.Fatalf("expected redirect Set-Cookie (did/didv) + initial cookie to be carried onto destination GET")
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	defer srv.Close()

	p := New(httpx.NewTestClient(srv.Client()))

	t.Run("multi-image atlas", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: srv.URL + "/photo/3xatlas001"})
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
		res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: srv.URL + "/photo/3xsingle002"})
		if err != nil {
			t.Fatalf("single picture parse failed: %v", err)
		}
		if res.Media.Type != contract.MediaTypeImage || res.Media.URL != "" || len(res.Media.Images) != 1 {
			t.Fatalf("unexpected single picture media: %+v", res.Media)
		}
	})
}

func TestParseApolloStateWithNestedFunctions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/long-video/3xapollo777":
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
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpx.NewTestClient(srv.Client()))
	res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: srv.URL + "/long-video/3xapollo777"})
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/unknown-route":
			_, _ = w.Write([]byte(`<html><body>kuaishou landing page</body></html>`))
		case "/short-video/3xdeleted404":
			_, _ = w.Write([]byte(`<html><body>work deleted</body></html>`))
		case "/short-video/3xratelimit":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/short-video/3xservererr":
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()

	p := New(httpx.NewTestClient(srv.Client()))

	cases := []struct {
		name     string
		req      *registry.ParseRequest
		wantCode int
	}{
		{"empty request", &registry.ParseRequest{}, contract.CodeBadRequest},
		{"unrecognized path", &registry.ParseRequest{URL: srv.URL + "/unknown-route"}, contract.CodeBadRequest},
		{"deleted video 404", &registry.ParseRequest{URL: srv.URL + "/short-video/3xdeleted404"}, contract.CodeNotFound},
		{"upstream 429", &registry.ParseRequest{URL: srv.URL + "/short-video/3xratelimit"}, contract.CodeTooManyRequests},
		{"upstream 502", &registry.ParseRequest{URL: srv.URL + "/short-video/3xservererr"}, contract.CodeInternalError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.Parse(context.Background(), tc.req)
			if err == nil {
				t.Fatalf("expected error with code %d, got nil", tc.wantCode)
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
