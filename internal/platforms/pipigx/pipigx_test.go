package pipigx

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

func TestPipigxInfoDomains(t *testing.T) {
	p := New(nil)
	info := p.Info()
	want := shareurl.PlatformHosts("pipigx")
	if !slices.Equal(info.Domains, want) {
		t.Fatalf("Info().Domains = %v, want %v", info.Domains, want)
	}
}

func TestPipigxEncodedURLMapVideosAndImageAlbum(t *testing.T) {
	var shortHits atomic.Int32
	var lastPID atomic.Int64
	var lastMID atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "h5.pipigx.com" && r.URL.Path == "/s/ppgx1":
			shortHits.Add(1)
			if c := r.Header.Get("Cookie"); c != "" {
				t.Errorf("short link must not send Cookie header, got %q", c)
			}
			http.Redirect(w, r, "https://h5.pipigx.com/pp/post/12345678?pid=12345678&mid=87654321", http.StatusFound)

		case origHost == "h5.pipigx.com" && r.URL.Path == "/ppapi/share/fetch_content":
			var req fetchPayload
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			lastPID.Store(req.PID)
			lastMID.Store(req.Mid)
			w.Header().Set("Content-Type", "application/json")

			switch req.PID {
			case 12345678:
				if req.Mid != 87654321 {
					http.Error(w, "expected mid 87654321", http.StatusBadRequest)
					return
				}
				// Real Pipigx format where `videos` is a JSON object keyed by image ID!
				_, _ = w.Write([]byte(`{
					"ret": 1,
					"data": {
						"post": {
							"pid": 12345678,
							"mid": 87654321,
							"content": "皮皮搞笑爆笑视频",
							"ct": 1735660800,
							"likes": 660,
							"reviews": 45,
							"shares": 12,
							"user": {"id": 87654321, "name": "搞笑达人", "avatar": 55566677},
							"imgs": [{"id": 990011, "w": 720, "h": 1280}],
							"videos": {
								"990011": {
									"url": "http://file.ippzone.com/zyvd/99/00/11.mp4",
									"thumb": 990011,
									"dur": 19.8,
									"size": 4194304
								}
							}
						}
					}
				}`))
			case 22223333:
				// Image-only post (legacy pipigx.php accessed $videoData[0] out-of-bounds and returned broken empty frame URL!)
				_, _ = w.Write([]byte(`{
					"ret": 1,
					"data": {
						"post": {
							"pid": 22223333,
							"content": "皮皮搞笑纯图文帖",
							"ct": 1735660800,
							"imgs": [{"id": 88001}, {"id": 88002}],
							"videos": {}
						}
					}
				}`))
			default:
				_, _ = w.Write([]byte(`{"ret": -1, "data": {}}`))
			}

		default:
			t.Errorf("unexpected upstream request: host=%q path=%q", origHost, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parser := New(httpxtest.NewHostRewriteClient(srv))

	// 1. Video post from `/s/` short link redirecting to real domain with pid & mid
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "分享皮皮搞笑 https://h5.pipigx.com/s/ppgx1 哈哈哈",
	})
	if err != nil {
		t.Fatalf("Video parse failed: %v", err)
	}
	if shortHits.Load() != 1 {
		t.Fatalf("expected 1 short-link request, got %d", shortHits.Load())
	}
	m := res.Media
	if m.Type != contract.MediaTypeVideo || m.URL != "https://file.ippzone.com/zyvd/99/00/11.mp4" {
		t.Fatalf("unexpected video media: %+v", m)
	}
	if m.Cover != "https://file.ippzone.com/img/frame/id/990011" {
		t.Fatalf("unexpected cover: %q", m.Cover)
	}
	if m.Quality != "720p" || m.Duration == nil || *m.Duration != 19.8 {
		t.Fatalf("unexpected quality/duration: %q / %v", m.Quality, m.Duration)
	}
	if m.Author.Name != "搞笑达人" || m.Author.ID != "87654321" {
		t.Fatalf("unexpected author: %+v", m.Author)
	}

	// 2. URL-internal pid/mid take precedence over conflicting outer params!
	resPriority, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.pipigx.com/pp/post/12345678?pid=12345678&mid=87654321",
		ID:  "99999999",
		Params: map[string]string{
			"pid": "99999999",
			"mid": "11111111",
		},
	})
	if err != nil || resPriority.Media.URL != "https://file.ippzone.com/zyvd/99/00/11.mp4" {
		t.Fatalf("inner URL pid/mid must take priority over outer params: err=%v res=%+v", err, resPriority)
	}
	if lastPID.Load() != 12345678 || lastMID.Load() != 87654321 {
		t.Fatalf("unexpected payload sent: pid=%d mid=%d", lastPID.Load(), lastMID.Load())
	}

	// 3. Anchored path pid takes precedence over outer pid, while missing mid falls back to outer mid
	resPathPriority, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.ippzone.com/pp/post/12345678",
		Params: map[string]string{
			"pid": "99999999",
			"mid": "87654321",
		},
	})
	if err != nil || resPathPriority.Media.URL != "https://file.ippzone.com/zyvd/99/00/11.mp4" {
		t.Fatalf("path pid + outer mid fallback failed: err=%v res=%+v", err, resPathPriority)
	}
	if lastPID.Load() != 12345678 || lastMID.Load() != 87654321 {
		t.Fatalf("unexpected payload sent: pid=%d mid=%d", lastPID.Load(), lastMID.Load())
	}

	// 4. Unencoded `&pid=&mid=` fallback works when valid pipigx/ippzone URL lacks pid/mid inside URL
	resUnencoded, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.ippzone.com/pp/post/share?foo=1",
		Params: map[string]string{
			"pid": "12345678",
			"mid": "87654321",
		},
	})
	if err != nil || resUnencoded.Media.URL != "https://file.ippzone.com/zyvd/99/00/11.mp4" {
		t.Fatalf("unencoded outer pid/mid fallback failed: err=%v res=%+v", err, resUnencoded)
	}

	// 5. Image-only post via clean `/pp/post/{pid}` URL without mid
	imgRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.pipigx.com/pp/post/22223333",
	})
	if err != nil {
		t.Fatalf("Image post parse failed: %v", err)
	}
	if imgRes.Media.Type != contract.MediaTypeImage || len(imgRes.Media.Images) != 2 {
		t.Fatalf("expected 2-image post, got %+v", imgRes.Media)
	}
	if imgRes.Media.Images[0] != "https://file.ippzone.com/img/view/id/88001" {
		t.Fatalf("unexpected image URL: %q", imgRes.Media.Images[0])
	}

	// 6. Pure explicit `pid` / `req.ID` / bare numeric mode (no URL) still works
	for i, req := range []*registry.ParseRequest{
		{ID: "22223333"},
		{Params: map[string]string{"pid": "12345678", "mid": "87654321"}},
		{RawText: "22223333"},
	} {
		r, err := parser.Parse(context.Background(), req)
		if err != nil || r == nil || r.Media == nil {
			t.Fatalf("explicit case %d (%+v) failed: err=%v res=%+v", i, req, err, r)
		}
	}

	// 7. Missing post returns 404 AppError
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.pipigx.com/pp/post/99999999",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError, got %v", err)
	}
}

func TestPipigxSecurityDomainBypassAndRedirectGuard(t *testing.T) {
	var totalHits atomic.Int32
	var evilHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "h5.pipigx.com" && r.URL.Path == "/s/evil":
			http.Redirect(w, r, "https://evil.com/pp/post/12345678?pid=12345678", http.StatusFound)
		case origHost == "h5.ippzone.com" && r.URL.Path == "/s/other":
			http.Redirect(w, r, "https://www.toutiao.com/video/12345678", http.StatusFound)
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
		{
			name: "evil URL with outer pid and mid (split query)",
			req: &registry.ParseRequest{
				URL: "https://evil.com/?foo=1",
				ID:  "123456",
				Params: map[string]string{
					"pid": "123456",
					"mid": "789012",
				},
			},
		},
		{
			name: "evil URL with embedded & outer pid/mid",
			req: &registry.ParseRequest{
				URL: "https://evil.com/?foo=1&pid=123456&mid=789012",
				ID:  "123456",
				Params: map[string]string{
					"pid": "123456",
					"mid": "789012",
				},
			},
		},
		{
			name: "evil URL in RawText with outer pid/mid",
			req: &registry.ParseRequest{
				RawText: "看这个 https://evil.com/?foo=1&pid=123456&mid=789012",
				ID:      "123456",
				Params: map[string]string{
					"pid": "123456",
					"mid": "789012",
				},
			},
		},
		{
			name: "other platform URL with outer pid",
			req: &registry.ParseRequest{
				URL: "https://www.douyin.com/video/12345678",
				Params: map[string]string{
					"pid": "12345678",
				},
			},
		},
		{
			name: "non-short unanchored leading path without outer pid",
			req:  &registry.ParseRequest{URL: "https://h5.pipigx.com/foo/pp/post/12345678"},
		},
		{
			name: "non-short trailing segment without outer pid",
			req:  &registry.ParseRequest{URL: "https://h5.pipigx.com/pp/post/12345678/extra"},
		},
		{
			name: "percent-encoded path without outer pid",
			req:  &registry.ParseRequest{URL: "https://h5.pipigx.com/pp/post/%312345678"},
		},
		{
			name: "non-numeric inner pid rejects even with outer pid",
			req: &registry.ParseRequest{
				URL:    "https://h5.pipigx.com/pp/post/share?pid=123abc",
				Params: map[string]string{"pid": "12345678"},
			},
		},
		{
			name: "non-numeric outer pid rejected",
			req: &registry.ParseRequest{
				URL:    "https://h5.pipigx.com/pp/post/share?foo=1",
				Params: map[string]string{"pid": "123abc"},
			},
		},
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
		{name: "short link redirect to evil host", url: "https://h5.pipigx.com/s/evil"},
		{name: "short link redirect to other platform", url: "https://h5.ippzone.com/s/other"},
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
