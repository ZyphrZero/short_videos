package toutiao

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

func TestToutiaoShortLinkDigitFixBase64AndSingleStream(t *testing.T) {
	var mux http.ServeMux
	srv := httptest.NewServer(&mux)
	defer srv.Close()

	// Short link containing digits (`i8x2abc`) BEFORE `/video/`:
	// Legacy toutiao.php regex `/[0-9]+|(?<=video\/)[0-9]+/` erroneously extracted "8" or "127"!
	mux.HandleFunc("/is/i8x2abc/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/video/7421234567890123456/", http.StatusFound)
	})

	b64URL1080 := base64.StdEncoding.EncodeToString([]byte("https://v3-web.toutiaovod.com/video_1080p.mp4"))

	mux.HandleFunc("/video/7421234567890123456", func(w http.ResponseWriter, r *http.Request) {
		// Verify no non-ASCII placeholder cookie ("自行更新") is ever sent!
		if c := r.Header.Get("Cookie"); c != "" {
			t.Errorf("expected no hardcoded dirty Cookie header, got %q", c)
		}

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
	})

	// Single-stream video (only index 0; legacy toutiao.php hardcoded video_list[2] ?? video_list[1] and returned null)
	mux.HandleFunc("/video/7420000000000000001", func(w http.ResponseWriter, r *http.Request) {
		renderJSON := `{"data":{"itemId":"7420000000000000001","initialVideo":{"title":"单清晰度视频","videoPlayInfo":{"video_duration":12,"video_list":[{"definition":"480p","vwidth":854,"vheight":480,"main_url":"https://v3-web.toutiaovod.com/only_one.mp4"}]}}}}`
		_, _ = w.Write([]byte(`<script id="RENDER_DATA" type="application/json">` + url.QueryEscape(renderJSON) + `</script>`))
	})

	// Expired / empty itemId (legacy toutiao.php had `empty($data) && empty($data['itemId'])` false-200 bug)
	mux.HandleFunc("/video/7420000000000000404", func(w http.ResponseWriter, r *http.Request) {
		renderJSON := `{"data":{"videoType":"deleted"}}`
		_, _ = w.Write([]byte(`<script id="RENDER_DATA" type="application/json">` + url.QueryEscape(renderJSON) + `</script>`))
	})

	parser := New(httpx.NewTestClient(srv.Client()))
	parser.baseURL = srv.URL

	// 1. Short link with digits + Base64 1080p stream selection
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "今日头条精彩视频 " + srv.URL + "/is/i8x2abc/ 快来看",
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

	// 2. Single-stream video at index 0 succeeds
	resSingle, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: srv.URL + "/video/7420000000000000001",
	})
	if err != nil || resSingle.Media.URL != "https://v3-web.toutiaovod.com/only_one.mp4" {
		t.Fatalf("single-stream video failed: err=%v media=%+v", err, resSingle)
	}

	// 3. Deleted/empty itemId returns 404 AppError instead of false 200
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: srv.URL + "/video/7420000000000000404",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError for expired link, got %v", err)
	}
}
