package pipigx

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

func TestPipigxEncodedURLMapVideosAndImageAlbum(t *testing.T) {
	var mux http.ServeMux
	srv := httptest.NewServer(&mux)
	defer srv.Close()

	mux.HandleFunc("/s/ppgx1", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/pp/post/12345678?pid=12345678&mid=87654321", http.StatusFound)
	})

	mux.HandleFunc("/ppapi/share/fetch_content", func(w http.ResponseWriter, r *http.Request) {
		var req fetchPayload
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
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
	})

	parser := New(httpx.NewTestClient(srv.Client()))
	parser.apiBaseURL = srv.URL

	// 1. Video post from short link / decoded URL with pid & mid
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "分享皮皮搞笑 " + srv.URL + "/s/ppgx1 哈哈哈",
	})
	if err != nil {
		t.Fatalf("Video parse failed: %v", err)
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

	// 2. Image-only post via clean `/pp/post/{pid}` URL without mid
	imgRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: srv.URL + "/pp/post/22223333",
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

	// 3. Missing post returns 404 AppError
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: srv.URL + "/pp/post/99999999",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError, got %v", err)
	}
}
