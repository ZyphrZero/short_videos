package pipixia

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

func TestPipixiaSingleRedirectIndex0AndOriginVideo(t *testing.T) {
	var redirectHits atomic.Int32

	var mux http.ServeMux
	srv := httptest.NewServer(&mux)
	defer srv.Close()

	// Short link redirects to clean `/item/{id}` WITHOUT trailing `?`
	// (Legacy ppxia.php made 2 redundant redirect requests AND failed regex `/item\/(.*)\?/` when no `?` existed!)
	mux.HandleFunc("/s/ppxShort/", func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		http.Redirect(w, r, srv.URL+"/item/7339876543210123456", http.StatusFound)
	})

	mux.HandleFunc("/bds/cell/cell_h5_comment/", func(w http.ResponseWriter, r *http.Request) {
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
	})

	parser := New(httpx.NewTestClient(srv.Client()))
	parser.apiBaseURL = srv.URL

	// 1. Video post via short link -> single redirect, prefers origin_video_download
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "皮皮虾这视频绝了 " + srv.URL + "/s/ppxShort/",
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
		URL: srv.URL + "/item/7330000000000000002",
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

	// 3. Non-existent cell_id returns 404 AppError
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: srv.URL + "/item/7330000000000009999",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError, got %v", err)
	}
}
