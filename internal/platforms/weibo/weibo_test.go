package weibo

import (
	"context"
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

func TestWeiboVisitorFallbackAndMultiQuality(t *testing.T) {
	var (
		componentCalls atomic.Int32
		visitorCalls   atomic.Int32
	)

	var mux http.ServeMux
	srv := httptest.NewServer(&mux)
	defer srv.Close()

	// Short link t.cn style redirect -> video.weibo.com/show?fid=1034:5028912345678901
	mux.HandleFunc("/A6xyz123", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/show?fid=1034:5028912345678901", http.StatusFound)
	})

	// Sina Visitor System endpoints
	mux.HandleFunc("/visitor/genvisitor", func(w http.ResponseWriter, r *http.Request) {
		visitorCalls.Add(1)
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = w.Write([]byte(`window.gen_callback && gen_callback({"retcode":20000000,"msg":"succ","data":{"tid":"mock_tid_token_001","new_tid":true,"confidence":100}});`))
	})
	mux.HandleFunc("/visitor/visitor", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "SUB", Value: "visitor_sub_dynamic_123", Path: "/"})
		http.SetCookie(w, &http.Cookie{Name: "SUBP", Value: "visitor_subp_dynamic_456", Path: "/"})
		_, _ = w.Write([]byte(`window.cross_domain && cross_domain({"retcode":20000000,"msg":"succ","data":{"sub":"visitor_sub_dynamic_123","subp":"visitor_subp_dynamic_456"}});`))
	})

	// Weibo TV Component API: rejects cookieless request, succeeds once dynamic visitor cookie is attached.
	mux.HandleFunc("/tv/api/component", func(w http.ResponseWriter, r *http.Request) {
		componentCalls.Add(1)
		cookie := r.Header.Get("Cookie")
		if !strings.Contains(cookie, "SUB=visitor_sub_dynamic_123") {
			// Simulate Sina visitor gate blocking cookieless API access
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body>Sina Visitor System</body></html>`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"code": "100000",
			"msg": "succ",
			"data": {
				"Component_Play_Playinfo": {
					"oid": "1034:5028912345678901",
					"mid": "5028912999999999",
					"title": "微博超清测试视频",
					"author": "测试博主",
					"author_id": 1688888888,
					"avatar": "//tvax1.sinaimg.cn/crop.0.0.1080.1080.180/avatar.jpg",
					"cover_image": "https://wx1.sinaimg.cn/large/cover.jpg",
					"duration_time": 42.5,
					"real_date": 1735660800,
					"ip_info_str": "发布于 北京",
					"play_count": "12.5万",
					"reposts_count": 320,
					"comments_count": "88",
					"attitudes_count": "2,400",
					"urls": {
						"标清 480P": "//f.video.weibocdn.com/0001_480p.mp4?label=mp4_hd",
						"超清 2K": "https://f.video.weibocdn.com/0001_2k.mp4?label=mp4_2k",
						"高清 1080P": "//f.video.weibocdn.com/0001_1080p.mp4?label=mp4_1080p"
					}
				}
			}
		}`))
	})

	parser := New(httpx.NewTestClient(srv.Client()))
	parser.componentURL = srv.URL + "/tv/api/component"
	parser.visitorOrigin = srv.URL
	parser.mobileOrigin = srv.URL

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "看看这条微博视频 " + srv.URL + "/A6xyz123 太精彩了！",
	})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if visitorCalls.Load() != 1 {
		t.Fatalf("expected 1 visitor fallback call, got %d", visitorCalls.Load())
	}
	if componentCalls.Load() != 2 {
		t.Fatalf("expected 2 component calls (initial + visitor retry), got %d", componentCalls.Load())
	}

	m := res.Media
	if m.Type != contract.MediaTypeVideo {
		t.Fatalf("Type = %q, want video", m.Type)
	}
	// Verify no double https:https:// bug and no third-party proxy URL wrapping!
	if m.URL != "https://f.video.weibocdn.com/0001_2k.mp4?label=mp4_2k" {
		t.Fatalf("unexpected main URL: %q", m.URL)
	}
	if m.Quality != "2k" {
		t.Fatalf("Quality = %q, want 2k", m.Quality)
	}
	if m.Cover != "https://wx1.sinaimg.cn/large/cover.jpg" {
		t.Fatalf("unexpected cover URL: %q", m.Cover)
	}
	if m.Author.Name != "测试博主" || m.Author.ID != "1688888888" || m.Author.Avatar != "https://tvax1.sinaimg.cn/crop.0.0.1080.1080.180/avatar.jpg" {
		t.Fatalf("unexpected author: %+v", m.Author)
	}
	if len(m.VideoBackup) != 3 || m.VideoBackup[0].QualityType != contract.QualityType2K || m.VideoBackup[1].QualityType != contract.QualityType1080P {
		t.Fatalf("unexpected video_backup ordering: %+v", m.VideoBackup)
	}

	stats, ok := m.Extra["statistics"].(contract.Statistics)
	if !ok || stats.PlayCount == nil || *stats.PlayCount != 125000 || stats.DiggCount == nil || *stats.DiggCount != 2400 {
		t.Fatalf("unexpected statistics: %+v", m.Extra["statistics"])
	}

	// Second call must hit cached visitor cookie without calling /visitor/genvisitor again!
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: srv.URL + "/tv/show/1034:5028912345678901",
	})
	if err != nil {
		t.Fatalf("second Parse failed: %v", err)
	}
	if visitorCalls.Load() != 1 {
		t.Fatalf("expected cached visitor cookie reuse, visitorCalls = %d", visitorCalls.Load())
	}
}

func TestWeiboMobileImageAndLivePhotoAndErrors(t *testing.T) {
	var mux http.ServeMux
	srv := httptest.NewServer(&mux)
	defer srv.Close()

	mux.HandleFunc("/statuses/show", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		w.Header().Set("Content-Type", "application/json")
		switch id {
		case "O9abcImage":
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"data": {
					"id": "5011111111111111",
					"bid": "O9abcImage",
					"text": "九宫格美图<br />分享",
					"created_at": "Wed Jan 01 00:00:00 +0800 2025",
					"attitudes_count": 99,
					"user": {"id": 1001, "screen_name": "摄影师", "avatar_hd": "//wx2.sinaimg.cn/avatar.jpg"},
					"pics": [
						{"pid": "p1", "large": {"url": "//wx1.sinaimg.cn/large/p1.jpg"}},
						{"pid": "p2", "large": {"url": "//wx1.sinaimg.cn/large/p2.jpg"}}
					]
				}
			}`))
		case "O9abcLive":
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"data": {
					"id": "5022222222222222",
					"bid": "O9abcLive",
					"raw_text": "微博实况照片",
					"created_at": "Wed Jan 01 00:00:00 +0800 2025",
					"user": {"id": 1002, "screen_name": "实况达人"},
					"pics": [
						{"pid": "lp1", "large": {"url": "https://wx1.sinaimg.cn/large/lp1.jpg"}, "videoSrc": "//livephoto.us.sinaimg.cn/lp1.mov"}
					]
				}
			}`))
		default:
			_, _ = w.Write([]byte(`{"ok": 0, "msg": "not found"}`))
		}
	})

	parser := New(httpx.NewTestClient(srv.Client()))
	parser.mobileOrigin = srv.URL

	// 1. Image album post
	imgRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://weibo.com/1001/O9abcImage",
	})
	if err != nil {
		t.Fatalf("Image post parse failed: %v", err)
	}
	if imgRes.Media.Type != contract.MediaTypeImage || len(imgRes.Media.Images) != 2 {
		t.Fatalf("expected 2-image post, got %+v", imgRes.Media)
	}
	if imgRes.Media.CreateTime != 1735660800 {
		t.Fatalf("CreateTime = %d, want 1735660800", imgRes.Media.CreateTime)
	}

	// 2. Live photo post
	liveRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://m.weibo.cn/detail/O9abcLive",
	})
	if err != nil {
		t.Fatalf("Live photo parse failed: %v", err)
	}
	if liveRes.Media.Type != contract.MediaTypeLive || len(liveRes.Media.LivePhoto) != 1 {
		t.Fatalf("expected live photo post, got %+v", liveRes.Media)
	}
	if liveRes.Media.LivePhoto[0].Video != "https://livephoto.us.sinaimg.cn/lp1.mov" {
		t.Fatalf("unexpected live video URL: %q", liveRes.Media.LivePhoto[0].Video)
	}

	// 3. Not found returns 404 AppError
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://m.weibo.cn/status/NotExist999",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError, got %v", err)
	}
}
