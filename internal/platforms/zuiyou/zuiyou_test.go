package zuiyou

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

func TestZuiyouInfoDomains(t *testing.T) {
	p := New(nil)
	info := p.Info()
	want := shareurl.PlatformHosts("zuiyou")
	if !slices.Equal(info.Domains, want) {
		t.Fatalf("Info().Domains = %v, want %v", info.Domains, want)
	}
}

func TestZuiyouVideoImageVoiceAndErrorFix(t *testing.T) {
	var redirectHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		// Short link on `s.izuiyou.com` -> redirects to share.xiaochuankeji.cn URL with pid & vid
		// Legacy zuiyou.php hit redirect TWICE (once for pid, once for vid) and then overwrote vid!
		case origHost == "s.izuiyou.com" && r.URL.Path == "/zy/short1":
			redirectHits.Add(1)
			if c := r.Header.Get("Cookie"); c != "" {
				t.Errorf("short link must not send Cookie header, got %q", c)
			}
			http.Redirect(w, r, "https://share.xiaochuankeji.cn/hybrid/share/post?pid=35791357&vid=2002", http.StatusFound)

		// `/s/` short link on `share.izuiyou.com` -> redirects to `/detail/{pid}`
		case origHost == "share.izuiyou.com" && r.URL.Path == "/s/short2":
			redirectHits.Add(1)
			http.Redirect(w, r, "https://h5.izuiyou.com/detail/44445555", http.StatusFound)

		case origHost == "share.xiaochuankeji.cn" && r.URL.Path == "/planck/share/post/detail_h5":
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

		default:
			t.Errorf("unexpected upstream request: host=%q path=%q", origHost, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parser := New(httpxtest.NewHostRewriteClient(srv))

	// Verify registry auto-detects izuiyou.com, s.izuiyou.com, and share.xiaochuankeji.cn!
	reg := registry.New()
	reg.MustRegister(parser)
	for _, sample := range []string{
		"https://share.xiaochuankeji.cn/hybrid/share/post?pid=35791357",
		"https://h5.izuiyou.com/hybrid/share/post?pid=35791357",
		"https://s.izuiyou.com/zy/short1",
	} {
		if _, _, ok := reg.Detect(sample); !ok {
			t.Fatalf("expected registry.Detect to match %q", sample)
		}
	}

	// 1. Short link multi-video post -> single redirect, respects vid=2002
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "最右神评 https://s.izuiyou.com/zy/short1",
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

	// 2. `/s/` short link redirecting to `/detail/{pid}`
	short2Res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://share.izuiyou.com/s/short2",
	})
	if err != nil {
		t.Fatalf("/s/ short link parse failed: %v", err)
	}
	if redirectHits.Load() != 2 {
		t.Fatalf("expected 2 total redirect requests, got %d", redirectHits.Load())
	}
	if short2Res.Media.Type != contract.MediaTypeImage || len(short2Res.Media.Images) != 2 {
		t.Fatalf("expected 2-image post from /s/ short link, got %+v", short2Res.Media)
	}

	// 3. Direct `/detail/{pid}`, `/post/{pid}`, `/p/{pid}/`, query `?pid=`, and explicit/bare ID modes (zero redirect requests!)
	imgRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://share.xiaochuankeji.cn/hybrid/share/post?pid=44445555",
	})
	if err != nil || imgRes.Media.Type != contract.MediaTypeImage || len(imgRes.Media.Images) != 2 {
		t.Fatalf("Image query parse failed: err=%v res=%+v", err, imgRes)
	}

	detailRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.izuiyou.com/detail/44445555/",
	})
	if err != nil || detailRes.Media.Type != contract.MediaTypeImage || len(detailRes.Media.Images) != 2 {
		t.Fatalf("/detail/{pid} parse failed: err=%v res=%+v", err, detailRes)
	}

	// 4. Voice post via `/post/{pid}` and `/p/{pid}/` -> playable audio URL + Music populated
	for _, u := range []string{"https://h5.izuiyou.com/post/66667777", "https://www.izuiyou.com/p/66667777/"} {
		voiceRes, err := parser.Parse(context.Background(), &registry.ParseRequest{URL: u})
		if err != nil {
			t.Fatalf("Voice parse %q failed: %v", u, err)
		}
		if voiceRes.Media.URL != "https://tbfile.izuiyou.com/voice/666.mp3" || voiceRes.Media.Music.URL != voiceRes.Media.URL {
			t.Fatalf("unexpected voice media for %q: %+v", u, voiceRes.Media)
		}
	}

	// 5. Pure explicit `pid` / `req.ID` / bare numeric mode
	for i, req := range []*registry.ParseRequest{
		{ID: "44445555"},
		{Params: map[string]string{"pid": "44445555"}},
		{RawText: "44445555"},
	} {
		r, err := parser.Parse(context.Background(), req)
		if err != nil || r.Media.Type != contract.MediaTypeImage {
			t.Fatalf("explicit case %d (%+v) failed: err=%v res=%+v", i, req, err, r)
		}
	}
	if redirectHits.Load() != 2 {
		t.Fatalf("direct/explicit inputs must not trigger redirect requests, hits=%d", redirectHits.Load())
	}

	// 6. Empty/deleted post returns 404 AppError (never overwritten by 200!)
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.izuiyou.com/post/99990000",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError for empty post, got %v", err)
	}
}

func TestZuiyouSecurityValidationZeroRequestsAndRedirectGuard(t *testing.T) {
	var totalHits atomic.Int32
	var evilHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "s.izuiyou.com" && r.URL.Path == "/zy/evil":
			http.Redirect(w, r, "https://evil.com/post/35791357", http.StatusFound)
		case origHost == "share.izuiyou.com" && r.URL.Path == "/s/other":
			http.Redirect(w, r, "https://h5.pipigx.com/pp/post/35791357", http.StatusFound)
		default:
			evilHits.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parser := New(httpxtest.NewHostRewriteClient(srv))

	zeroReqCases := []struct {
		name string
		req  *registry.ParseRequest
	}{
		{name: "unknown domain", req: &registry.ParseRequest{URL: "https://evil.com/post/35791357"}},
		{name: "other platform host", req: &registry.ParseRequest{URL: "https://h5.pipigx.com/pp/post/35791357"}},
		{name: "evil URL with explicit ID bypass", req: &registry.ParseRequest{URL: "https://evil.com/x", ID: "35791357"}},
		{name: "non-short unknown path", req: &registry.ParseRequest{URL: "https://h5.izuiyou.com/user/35791357"}},
		{name: "unanchored leading path", req: &registry.ParseRequest{URL: "https://h5.izuiyou.com/foo/detail/35791357"}},
		{name: "trailing path segment", req: &registry.ParseRequest{URL: "https://h5.izuiyou.com/detail/35791357/extra"}},
		{name: "percent-encoded path", req: &registry.ParseRequest{URL: "https://h5.izuiyou.com/detail/%335791357"}},
		{name: "non-numeric query pid", req: &registry.ParseRequest{URL: "https://share.xiaochuankeji.cn/hybrid/share/post?pid=3579abc"}},
		{name: "non-numeric query pid overrides valid path", req: &registry.ParseRequest{URL: "https://h5.izuiyou.com/detail/35791357?pid=3579abc"}},
		{name: "non-short root without ID", req: &registry.ParseRequest{URL: "https://h5.izuiyou.com/"}},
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

	for _, tc := range []struct {
		name string
		url  string
	}{
		{name: "s.izuiyou.com redirect to evil host", url: "https://s.izuiyou.com/zy/evil"},
		{name: "share.izuiyou.com /s/ redirect to other platform", url: "https://share.izuiyou.com/s/other"},
	} {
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
