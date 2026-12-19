package xiaohongshu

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

func TestInfoAndHostNormalization(t *testing.T) {
	p := New(nil)
	info := p.Info()
	if info.Name != "xiaohongshu" {
		t.Fatalf("expected Name=xiaohongshu, got %q", info.Name)
	}

	reg := registry.New()
	reg.MustRegister(p)
	for _, sample := range []string{
		"79 小红书分享 https://xhslink.com/a/AbCdEf123 复制本条信息打开小红书",
		"https://www.xiaohongshu.com/explore/66112233445566778899aabb?xsec_token=abc",
		"https://xhs.com/o/short99",
	} {
		matched, _, ok := reg.Detect(sample)
		if !ok || matched == nil || matched.Info().Name != "xiaohongshu" {
			t.Fatalf("Detect(%q) failed", sample)
		}
	}

	if got := normalizeXHSHost("https://xhs.com/a/123?from=xhs.com"); got != "https://xhslink.com/a/123?from=xhs.com" {
		t.Fatalf("unexpected xhs.com normalization: %q", got)
	}
	untouched := "https://www.xiaohongshu.com/explore/66112233445566778899aabb?ref=myxhs.com"
	if got := normalizeXHSHost(untouched); got != untouched {
		t.Fatalf("normalizeXHSHost should not touch non-xhs.com hosts, got %q", got)
	}
}

func TestParseVideoNoteAndLiteralUndefinedPreservation(t *testing.T) {
	const noteID = "66112233445566778899aabb"
	var loginGateHit atomic.Bool

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a/shortvid":
			// First hop carries noteID and xsec_token; if client blindly followed a subsequent redirect to /login, it would fail.
			http.Redirect(w, r, srv.URL+"/explore/"+noteID+"?xsec_token=tok_secure_1&xsec_source=pc_share", http.StatusFound)
		case "/login":
			loginGateHit.Store(true)
			w.WriteHeader(http.StatusForbidden)
		case "/explore/" + noteID:
			if r.URL.Query().Get("xsec_token") != "tok_secure_1" {
				t.Errorf("expected xsec_token=tok_secure_1 to be preserved, got query=%q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`<!doctype html><html><body><script>
window.__INITIAL_STATE__ = {
  "ssr": undefined,
  "note": {
    "noteDetailMap": {
      "66112233445566778899aabb": {
        "comments": undefined,
        "note": {
          "noteId": "66112233445566778899aabb",
          "type": "video",
          "title": "为什么 JS 会出现 undefined 报错？",
          "desc": "深入解析 undefined 与 null 的区别 #前端",
          "time": 1735660800000,
          "ipLocation": "上海",
          "user": {
            "userId": "5f0011223344556677889900",
            "nickname": "小红书技术博主",
            "avatar": "http://sns-avatar-qc.xhscdn.com/avatar/user1.jpg"
          },
          "interactInfo": {
            "likedCount": "1.2万",
            "collectedCount": "3500",
            "commentCount": "128",
            "shareCount": "64"
          },
          "imageList": [
            {"urlPre": "http://sns-webpic-qc.xhscdn.com/20250101/hash/notes_pre_post/1040g00831coverkey!nd_dft_wlteh_webp_3"}
          ],
          "video": {
            "media": {
              "video": {"duration": 25},
              "stream": {
                "h264": [{
                  "masterUrl": "http://sns-video-bd.xhscdn.com/stream/video_720p_h264.mp4?sign=1&t=2",
                  "qualityType": "720P",
                  "avgBitrate": 1500000,
                  "size": 4194304,
                  "duration": 25500,
                  "width": 720,
                  "height": 1280
                }],
                "h265": [{
                  "masterUrl": "http://sns-video-hw.xhscdn.com/stream/video_1080p_h265.mp4?sign=3&t=4",
                  "backupUrls": ["http://sns-video-al.xhscdn.com/stream/video_1080p_h265_bak.mp4?sign=5"],
                  "qualityType": "1080P",
                  "streamDesc": "HD-H265",
                  "avgBitrate": 2800000,
                  "size": 8388608,
                  "duration": 25500,
                  "width": 1080,
                  "height": 1920
                }]
              }
            }
          }
        }
      }
    }
  }
}</script></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpx.NewTestClient(srv.Client()))
	res, err := p.Parse(context.Background(), &registry.ParseRequest{
		RawText: "小红书好文推荐 " + srv.URL + "/a/shortvid 快来看！",
	})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if loginGateHit.Load() {
		t.Fatalf("should stop redirect following as soon as note URL is identified")
	}

	m := res.Media
	if m.Type != contract.MediaTypeVideo {
		t.Fatalf("expected type=video, got %q", m.Type)
	}
	// Verify literal "undefined" in user text was NOT corrupted into "null".
	if m.Title != "为什么 JS 会出现 undefined 报错？" || !strings.Contains(m.Desc, "undefined") {
		t.Fatalf("literal 'undefined' in title/desc was corrupted: title=%q desc=%q", m.Title, m.Desc)
	}
	// Verify H.265 high-bitrate stream was prioritized over H.264.
	if m.URL != "https://sns-video-hw.xhscdn.com/stream/video_1080p_h265.mp4?sign=3&t=4" {
		t.Fatalf("expected H.265 primary URL, got %q", m.URL)
	}
	if m.Quality != "1080p" || m.Size != 8388608 || m.SizeLabel != "8.00MB" {
		t.Fatalf("unexpected quality/size: quality=%q size=%d label=%q", m.Quality, m.Size, m.SizeLabel)
	}
	if m.Duration == nil || *m.Duration != 25.5 {
		t.Fatalf("expected duration=25.5, got %v", m.Duration)
	}
	if m.Cover != "https://sns-img-hw.xhscdn.com/notes_pre_post/1040g00831coverkey?imageView2/2/w/0/format/jpg" {
		t.Fatalf("unexpected de-watermarked cover: %q", m.Cover)
	}
	if m.CreateTime != 1735660800 || m.PublishTime != "2025-01-01 00:00:00" {
		t.Fatalf("unexpected timestamps: %d / %q", m.CreateTime, m.PublishTime)
	}
	// Per 3.0 section 1: video type must keep images=[] and live_photo=[].
	if len(m.Images) != 0 || len(m.LivePhoto) != 0 {
		t.Fatalf("video type must have empty images & live_photo, got images=%v live=%v", m.Images, m.LivePhoto)
	}
	// Per 3.0 section 1: video_backup must be a slice of structured VideoBackupItem objects!
	if len(m.VideoBackup) != 3 {
		t.Fatalf("expected 3 structured video_backup items (h265 + h265 backup + h264), got %d", len(m.VideoBackup))
	}
	if m.VideoBackup[0].Codec != "h265" || m.VideoBackup[0].QualityType != contract.QualityType1080P {
		t.Fatalf("unexpected first video_backup item: %+v", m.VideoBackup[0])
	}
	stats, ok := m.Extra["statistics"].(contract.Statistics)
	if !ok || stats.DiggCount == nil || *stats.DiggCount != 12000 || stats.CollectCount == nil || *stats.CollectCount != 3500 {
		t.Fatalf("unexpected statistics: %+v", m.Extra["statistics"])
	}

	// Verify wire JSON format of video_backup is array of objects, never string or null.
	wireBytes, err := contract.Marshal(res.ToResponse())
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var wire struct {
		Code int `json:"code"`
		Data struct {
			VideoBackup []map[string]any `json:"video_backup"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wireBytes, &wire); err != nil {
		t.Fatalf("wire video_backup failed strict []object unmarshaling: %v\nJSON: %s", err, string(wireBytes))
	}
	if len(wire.Data.VideoBackup) != 3 {
		t.Fatalf("expected 3 wire video_backup objects, got %d", len(wire.Data.VideoBackup))
	}
}

func TestParseImageAtlasAndLivePhoto(t *testing.T) {
	const atlasID = "66223344556677889900ccdd"
	const liveID = "66334455667788990011eeff"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/explore/" + atlasID:
			_, _ = w.Write([]byte(`<script>window.__INITIAL_STATE__ = {
  "noteData": {
    "data": {
      "noteData": {
        "noteId": "66223344556677889900ccdd",
        "type": "normal",
        "title": "小红书无水印原图图集",
        "desc": "三张不同CDN格式的原图",
        "time": 1735660800000,
        "user": {"userId": "u100", "nickName": "摄影日记", "avatar": "https://sns-avatar-qc.xhscdn.com/a.jpg"},
        "imageList": [
          {"urlDefault": "http://sns-webpic-qc.xhscdn.com/20250101/abcdef/oss-sg/notes_pre_post/key_oss_1!nd_dft_wgth_webp_3"},
          {"urlDefault": "http://sns-img-bd.xhscdn.com/notes_uhdr/key_uhdr_2"},
          {"urlDefault": "http://ci.xiaohongshu.com/simplekey3!imageView2"}
        ]
      }
    }
  }
};</script>`))
		case "/explore/" + liveID:
			_, _ = w.Write([]byte(`<script>window.__INITIAL_STATE__ = {
  "note": {
    "noteDetailMap": {
      "66334455667788990011eeff": {
        "note": {
          "noteId": "66334455667788990011eeff",
          "type": "normal",
          "title": "Live Photo 实况照片",
          "desc": "实况配对测试",
          "time": 1735660800000,
          "user": {"userId": "u200", "nickname": "实况玩家"},
          "imageList": [
            {
              "urlDefault": "http://sns-webpic-qc.xhscdn.com/2025/h/spectrum/liveimg1!nd_dft",
              "livePhoto": true,
              "stream": {
                "h265": [{"masterUrl": "http://sns-video-hw.xhscdn.com/live/live_vid_1.mp4"}]
              }
            },
            {
              "urlDefault": "http://sns-webpic-qc.xhscdn.com/2025/h/spectrum/staticimg2!nd_dft",
              "livePhoto": false
            }
          ]
        }
      }
    }
  }
};</script>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpx.NewTestClient(srv.Client()))

	t.Run("image atlas de-watermarking", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: srv.URL + "/explore/" + atlasID})
		if err != nil {
			t.Fatalf("atlas parse failed: %v", err)
		}
		m := res.Media
		if m.Type != contract.MediaTypeImage {
			t.Fatalf("expected type=image, got %q", m.Type)
		}
		want := []string{
			"https://sns-img-hw.xhscdn.com/oss-sg/notes_pre_post/key_oss_1?imageView2/2/w/0/format/jpg",
			"https://sns-img-hw.xhscdn.com/notes_uhdr/key_uhdr_2?imageView2/2/w/0/format/jpg",
			"https://ci.xiaohongshu.com/simplekey3?imageView2/2/w/0/format/jpg",
		}
		if len(m.Images) != len(want) {
			t.Fatalf("expected %d images, got %+v", len(want), m.Images)
		}
		for i := range want {
			if m.Images[i] != want[i] {
				t.Fatalf("image[%d] = %q, want %q", i, m.Images[i], want[i])
			}
		}
	})

	t.Run("live photo pairing and 3.0 type=live", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: srv.URL + "/explore/" + liveID})
		if err != nil {
			t.Fatalf("live photo parse failed: %v", err)
		}
		m := res.Media
		if m.Type != contract.MediaTypeLive {
			t.Fatalf("expected type=live, got %q", m.Type)
		}
		if len(m.Images) != 2 || len(m.LivePhoto) != 1 {
			t.Fatalf("expected 2 images and 1 live_photo item, got images=%d live=%d", len(m.Images), len(m.LivePhoto))
		}
		if m.LivePhoto[0].Image != "https://sns-img-hw.xhscdn.com/spectrum/liveimg1?imageView2/2/w/0/format/jpg" ||
			m.LivePhoto[0].Video != "https://sns-video-hw.xhscdn.com/live/live_vid_1.mp4" {
			t.Fatalf("unexpected live_photo[0]: %+v", m.LivePhoto[0])
		}
		rawJSON, _ := contract.Marshal(res.ToResponse())
		if !strings.Contains(string(rawJSON), `"url":null`) || !strings.Contains(string(rawJSON), `"duration":null`) {
			t.Fatalf("live photo must serialize url:null and duration:null, got %s", string(rawJSON))
		}
	})
}

func TestFallbackDiscoveryTokenRetryAndGluedURL(t *testing.T) {
	// Verify glued 3http sanitization does not concatenate multiple URLs into a broken single URL.
	glued := "3http://ci.xiaohongshu.com/imgA!nd3http://ci.xiaohongshu.com/imgB!nd"
	if cleaned := processXHSImageURL(glued); cleaned != "https://ci.xiaohongshu.com/imgA?imageView2/2/w/0/format/jpg" {
		t.Fatalf("unexpected glued URL cleaning result: %q", cleaned)
	}

	const noteID = "66445566778899001122aabb"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/item/" + noteID:
			// Return shell page without __INITIAL_STATE__ but containing xsec_token at end of URL (no trailing '&').
			_, _ = w.Write([]byte(`<html><body><a href="/login?xsec_token=tok_end_of_attr">login</a></body></html>`))
		case "/discovery/item/" + noteID:
			if r.URL.Query().Get("xsec_token") != "tok_end_of_attr" {
				http.Error(w, "missing token", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`<script>window.__INITIAL_STATE__ = {
  "noteData": {"data": {"noteData": {
    "noteId": "66445566778899001122aabb",
    "type": "video",
    "title": "回退接口解析成功",
    "video": {"consumer": {"originVideoKey": " consumer/fallback_origin.mp4"}}
  }}}
}</script>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpx.NewTestClient(srv.Client()))
	res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: srv.URL + "/item/" + noteID})
	if err != nil {
		t.Fatalf("discovery fallback failed: %v", err)
	}
	if res.Media.URL != "https://sns-video-bd.xhscdn.com/consumer/fallback_origin.mp4" {
		t.Fatalf("unexpected fallback origin URL: %q", res.Media.URL)
	}
}

func TestErrorBoundaries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/explore/665555555555555555555555":
			_, _ = w.Write([]byte(`<html><body>note deleted</body></html>`))
		case "/explore/669999999999999999999999":
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_, _ = w.Write([]byte(`<html>no note id</html>`))
		}
	}))
	defer srv.Close()

	p := New(httpx.NewTestClient(srv.Client()))

	cases := []struct {
		name     string
		req      *registry.ParseRequest
		wantCode int
	}{
		{"empty input", &registry.ParseRequest{}, contract.CodeBadRequest},
		{"url without note id", &registry.ParseRequest{URL: srv.URL + "/about"}, contract.CodeBadRequest},
		{"missing note 404", &registry.ParseRequest{URL: srv.URL + "/explore/665555555555555555555555"}, contract.CodeNotFound},
		{"rate limited 429", &registry.ParseRequest{URL: srv.URL + "/explore/669999999999999999999999"}, contract.CodeTooManyRequests},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.Parse(context.Background(), tc.req)
			if err == nil {
				t.Fatalf("expected error code %d, got nil", tc.wantCode)
			}
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != tc.wantCode {
				t.Fatalf("expected code=%d, got %v", tc.wantCode, err)
			}
			wire, _ := contract.Marshal(contract.FromError(err))
			if !strings.Contains(string(wire), `"data":[]`) {
				t.Fatalf("expected data:[] on error, got %s", string(wire))
			}
		})
	}
}
