package zuiyou

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

func TestZuiyouVideoImageVoiceAndErrorFix(t *testing.T) {
	var redirectHits atomic.Int32

	var mux http.ServeMux
	srv := httptest.NewServer(&mux)
	defer srv.Close()

	// Short link -> redirects to share.xiaochuankeji.cn style URL with pid & vid
	// Legacy zuiyou.php hit redirect TWICE (once for pid, once for vid) and then overwrote vid!
	mux.HandleFunc("/zy/short1", func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		http.Redirect(w, r, srv.URL+"/hybrid/share/post?pid=35791357&vid=2002", http.StatusFound)
	})

	mux.HandleFunc("/planck/share/post/detail_h5", func(w http.ResponseWriter, r *http.Request) {
		var req detailRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		switch req.PID {
		case 35791357:
			// Multi-video post where vid=2002 should be prioritized as primary URL
			_, _ = w.Write([]byte(`{
				"ret": 1,
				"data": {
					"post": {
						"pid": 35791357,
						"content": "最右多视频神帖",
						"ct": 1735660800,
						"likes": 1520,
						"reviews": 98,
						"shares": 44,
						"topic": {"topic": "搞笑日常"},
						"member": {
							"id": 900123,
							"name": "右友小王",
							"avatar_urls": {"origin": {"urls": ["http://tbfile.izuiyou.com/avatar/origin.jpg"]}}
						},
						"imgs": [
							{"id": 2001, "w": 720, "h": 1280, "urls": {"540_webp": {"urls": ["https://tbfile.izuiyou.com/img/2001_540.webp"]}, "origin": {"urls": ["https://tbfile.izuiyou.com/img/2001_orig.jpg"]}}},
							{"id": 2002, "w": 1080, "h": 1920, "urls": {"origin": {"urls": ["https://tbfile.izuiyou.com/img/2002_orig.jpg"]}}}
						],
						"videos": {
							"2001": {"url": "https://txzuiyou.izuiyou.com/v2001.mp4", "dur": 12.0},
							"2002": {"url": "http://txzuiyou.izuiyou.com/v2002_hd.mp4", "dur": 25.5, "size": 6291456}
						}
					}
				}
			}`))
		case 44445555:
			// Image-only post (legacy zuiyou.php returned code 200 with url: null and lost all images!)
			_, _ = w.Write([]byte(`{
				"ret": 1,
				"data": {
					"post": {
						"pid": 44445555,
						"content": "最右高清图集",
						"ct": 1735660800,
						"member": {"id": 900124, "name": "图集右友"},
						"imgs": [
							{"id": 3001, "urls": {"origin": {"urls": ["https://tbfile.izuiyou.com/img/3001.jpg"]}}},
							{"id": 3002, "urls": {"540_webp": {"urls": ["https://tbfile.izuiyou.com/img/3002.webp"]}}}
						],
						"videos": {}
					}
				}
			}`))
		case 66667777:
			// Voice post
			_, _ = w.Write([]byte(`{
				"ret": 1,
				"data": {
					"post": {
						"pid": 66667777,
						"content": "最右语音帖",
						"ct": 1735660800,
						"member": {"id": 900125, "name": "声控达人", "avatar": "https://tbfile.izuiyou.com/avt.jpg"},
						"voice": {"url": "http://tbfile.izuiyou.com/voice/666.mp3", "dur": 33.2}
					}
				}
			}`))
		default:
			// Empty post (legacy zuiyou.php set error 201 and then overwrote it with code 200!)
			_, _ = w.Write([]byte(`{"ret": 1, "data": {"post": {}}}`))
		}
	})

	parser := New(httpx.NewTestClient(srv.Client()))
	parser.apiBaseURL = srv.URL

	// Verify registry auto-detects both izuiyou.com and share.xiaochuankeji.cn!
	reg := registry.New()
	reg.MustRegister(parser)
	if _, _, ok := reg.Detect("https://share.xiaochuankeji.cn/hybrid/share/post?pid=35791357"); !ok {
		t.Fatal("expected registry.Detect to match share.xiaochuankeji.cn")
	}
	if _, _, ok := reg.Detect("https://h5.izuiyou.com/hybrid/share/post?pid=35791357"); !ok {
		t.Fatal("expected registry.Detect to match izuiyou.com")
	}

	// 1. Short link multi-video post -> single redirect, respects vid=2002
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "最右神评 " + srv.URL + "/zy/short1",
	})
	if err != nil {
		t.Fatalf("Video parse failed: %v", err)
	}
	if redirectHits.Load() != 1 {
		t.Fatalf("expected single redirect request, got %d", redirectHits.Load())
	}
	m := res.Media
	if m.Type != contract.MediaTypeVideo || m.URL != "https://txzuiyou.izuiyou.com/v2002_hd.mp4" {
		t.Fatalf("unexpected primary video: %+v", m)
	}
	if m.Cover != "https://tbfile.izuiyou.com/img/2002_orig.jpg" || m.Quality != "1080p" {
		t.Fatalf("unexpected cover/quality: %q / %q", m.Cover, m.Quality)
	}
	if len(m.VideoBackup) != 2 {
		t.Fatalf("expected 2 video_backup items, got %d", len(m.VideoBackup))
	}

	// 2. Image album post -> 3.0 `type: "image"`, `images: [...]`
	imgRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://share.xiaochuankeji.cn/hybrid/share/post?pid=44445555",
	})
	if err != nil {
		t.Fatalf("Image parse failed: %v", err)
	}
	if imgRes.Media.Type != contract.MediaTypeImage || len(imgRes.Media.Images) != 2 {
		t.Fatalf("expected 2-image post, got %+v", imgRes.Media)
	}

	// 3. Voice post -> playable audio URL + Music populated
	voiceRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.izuiyou.com/post/66667777",
	})
	if err != nil {
		t.Fatalf("Voice parse failed: %v", err)
	}
	if voiceRes.Media.URL != "https://tbfile.izuiyou.com/voice/666.mp3" || voiceRes.Media.Music.URL != voiceRes.Media.URL {
		t.Fatalf("unexpected voice media: %+v", voiceRes.Media)
	}

	// 4. Empty/deleted post returns 404 AppError (never overwritten by 200!)
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.izuiyou.com/post/99990000",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError for empty post, got %v", err)
	}
}
