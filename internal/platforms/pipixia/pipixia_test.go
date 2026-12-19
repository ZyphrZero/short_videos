package pipixia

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

func TestPipixiaInfoDomains(t *testing.T) {
	p := New(nil)
	info := p.Info()
	want := shareurl.PlatformHosts("pipixia")
	if !slices.Equal(info.Domains, want) {
		t.Fatalf("Info().Domains = %v, want %v", info.Domains, want)
	}
}

func TestPipixiaSingleRedirectIndex0AndOriginVideo(t *testing.T) {
	var redirectHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		// Short link redirects to clean `/item/{id}` WITHOUT trailing `?`
		// (Legacy ppxia.php made 2 redundant redirect requests AND failed regex `/item\/(.*)\?/` when no `?` existed!)
		case origHost == "h5.pipix.com" && r.URL.Path == "/s/ppxShort/":
			redirectHits.Add(1)
			if c := r.Header.Get("Cookie"); c != "" {
				t.Errorf("short link must not send Cookie header, got %q", c)
			}
			http.Redirect(w, r, "https://h5.pipix.com/item/7339876543210123456", http.StatusFound)

		case origHost == "h5.pipix.com" && r.URL.Path == "/bds/cell/cell_h5_comment/":
			cellID := r.URL.Query().Get("cell_id")
			w.Header().Set("Content-Type", "application/json")

			switch cellID {
			case "7339876543210123456":
				// Only 1 element at cell_comments[0] (legacy ppxia.php hardcoded cell_comments[1] and returned 404!)
				_, _ = w.Write([]byte(`{
					"status_code": 0,
					"data": {
						"cell_comments": [
							{
								"comment_info": {
									"item": {
										"item_id_str": "7339876543210123456",
										"content": "皮皮虾搞笑无水印原片",
										"create_time": 1735660800,
										"author": {
											"id": 66778899,
											"name": "皮友一号",
											"avatar": {"download_list": [{"url": "http://p3-ppx.byteimg.com/avatar.jpg"}]}
										},
										"cover": {"url_list": [{"url": "https://p3-ppx.byteimg.com/cover.jpg"}]},
										"origin_video_download": {
											"width": 1080,
											"height": 1920,
											"duration": 23.6,
											"size": 8388608,
											"url_list": [{"url": "http://v26-cdn-tos.ppxvod.com/origin_nowm.mp4"}]
										},
										"video": {
											"video_high": {
												"width": 720,
												"height": 1280,
												"duration": 23.6,
												"url_list": [{"url": "https://v26-cdn-tos.ppxvod.com/high_720.mp4"}]
											}
										},
										"stats": {
											"play_count": 18000,
											"like_count": 950,
											"comment_count": 62,
											"share_count": 31
										}
									}
								}
							}
						]
					}
				}`))
			case "7330000000000000002":
				// Multi-image note post
				_, _ = w.Write([]byte(`{
					"status_code": 0,
					"data": {
						"cell_comments": [
							{"comment_info": {}},
							{
								"comment_info": {
									"item": {
										"item_id_str": "7330000000000000002",
										"content": "皮皮虾神评图集",
										"create_time": 1735660800,
										"author": {"id_str": "1024", "name": "图集作者"},
										"note": {
											"multi_image": [
												{"url_list": [{"url": "https://p3-ppx.byteimg.com/img1.webp"}]},
												{"url_list": [{"url": "https://p3-ppx.byteimg.com/img2.webp"}]}
											]
										}
									}
								}
							}
						]
					}
				}`))
			default:
				_, _ = w.Write([]byte(`{"status_code":0,"data":{"cell_comments":[]}}`))
			}

		default:
			t.Errorf("unexpected upstream request: host=%q path=%q", origHost, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parser := New(httpxtest.NewHostRewriteClient(srv))

	// 1. Video post via `/s/` short link -> single redirect, prefers origin_video_download
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "皮皮虾这视频绝了 https://h5.pipix.com/s/ppxShort/",
	})
	if err != nil {
		t.Fatalf("Video parse failed: %v", err)
	}
	if redirectHits.Load() != 1 {
		t.Fatalf("expected exactly 1 redirect request, got %d", redirectHits.Load())
	}
	m := res.Media
	if m.Type != contract.MediaTypeVideo || m.URL != "https://v26-cdn-tos.ppxvod.com/origin_nowm.mp4" {
		t.Fatalf("unexpected video media: %+v", m)
	}
	if m.Quality != "original" || m.Size != 8388608 || len(m.VideoBackup) != 2 {
		t.Fatalf("unexpected quality/size/backup: %q / %d / %+v", m.Quality, m.Size, m.VideoBackup)
	}
	if m.Author.Name != "皮友一号" || m.Author.ID != "66778899" {
		t.Fatalf("unexpected author: %+v", m.Author)
	}

	// 2. Image album post via clean `/item/{id}` URL (zero redirect requests!) -> 3.0 `type: "image"`, `url: null`
	imgRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.pipix.com/item/7330000000000000002",
	})
	if err != nil {
		t.Fatalf("Image parse failed: %v", err)
	}
	if redirectHits.Load() != 1 {
		t.Fatalf("clean /item/ URL should not trigger redirect request, hits=%d", redirectHits.Load())
	}
	if imgRes.Media.Type != contract.MediaTypeImage || len(imgRes.Media.Images) != 2 {
		t.Fatalf("expected 2-image post, got %+v", imgRes.Media)
	}
	rawJSON, _ := json.Marshal(imgRes.ToResponse())
	var wire map[string]any
	_ = json.Unmarshal(rawJSON, &wire)
	dataMap := wire["data"].(map[string]any)
	if dataMap["url"] != nil {
		t.Fatalf("3.0 image post must serialize url as null, got %v", dataMap["url"])
	}

	// 3. Anchored `/ppx/cell/{id}/` and pure explicit/bare ID modes
	for i, req := range []*registry.ParseRequest{
		{URL: "https://www.pipixia.com/ppx/cell/7330000000000000002/"},
		{ID: "7330000000000000002"},
		{RawText: "7330000000000000002"},
	} {
		r, err := parser.Parse(context.Background(), req)
		if err != nil || r.Media.Type != contract.MediaTypeImage {
			t.Fatalf("case %d (%+v) failed: err=%v res=%+v", i, req, err, r)
		}
	}
	if redirectHits.Load() != 1 {
		t.Fatalf("anchored/explicit inputs must not trigger redirect requests, hits=%d", redirectHits.Load())
	}

	// 4. Non-existent cell_id returns 404 AppError
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://h5.pipix.com/item/7330000000000009999",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError, got %v", err)
	}
}

func TestPipixiaSecurityValidationZeroRequestsAndRedirectGuard(t *testing.T) {
	var totalHits atomic.Int32
	var evilHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "h5.pipix.com" && r.URL.Path == "/s/evil/":
			http.Redirect(w, r, "https://evil.com/item/7339876543210123456", http.StatusFound)
		case origHost == "www.pipix.com" && r.URL.Path == "/s/other/":
			http.Redirect(w, r, "https://www.toutiao.com/video/7339876543210123456", http.StatusFound)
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
		{name: "unknown domain", req: &registry.ParseRequest{URL: "https://evil.com/item/7339876543210123456"}},
		{name: "other platform host", req: &registry.ParseRequest{URL: "https://www.douyin.com/video/7339876543210123456"}},
		{name: "evil URL with explicit ID bypass", req: &registry.ParseRequest{URL: "https://evil.com/x", ID: "7339876543210123456"}},
		{name: "non-short unknown path", req: &registry.ParseRequest{URL: "https://h5.pipix.com/user/7339876543210123456"}},
		{name: "unanchored leading path", req: &registry.ParseRequest{URL: "https://h5.pipix.com/foo/item/7339876543210123456"}},
		{name: "trailing path segment", req: &registry.ParseRequest{URL: "https://h5.pipix.com/item/7339876543210123456/extra"}},
		{name: "percent-encoded path", req: &registry.ParseRequest{URL: "https://h5.pipix.com/item/%37339876543210123456"}},
		{name: "non-short root without ID", req: &registry.ParseRequest{URL: "https://h5.pipix.com/"}},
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
		{name: "short redirect to evil host", url: "https://h5.pipix.com/s/evil/"},
		{name: "short redirect to other platform", url: "https://www.pipix.com/s/other/"},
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
