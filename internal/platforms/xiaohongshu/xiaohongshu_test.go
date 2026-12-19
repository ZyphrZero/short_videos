package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

func TestInfoAndHostNormalization(t *testing.T) {
	p := New(nil)
	info := p.Info()
	if info.Name != "xiaohongshu" {
		t.Fatalf("expected Name=xiaohongshu, got %q", info.Name)
	}

	wantDomains := shareurl.PlatformHosts("xiaohongshu")
	if !slices.Equal(info.Domains, wantDomains) {
		t.Fatalf("Info().Domains = %v, want %v", info.Domains, wantDomains)
	}
	for _, forbidden := range []string{"xiaohongshu", "xhs"} {
		if slices.Contains(info.Domains, forbidden) {
			t.Fatalf("Info().Domains must not contain bare keyword %q: %v", forbidden, info.Domains)
		}
	}
	if !slices.Contains(info.Domains, "xhslink.cn") {
		t.Fatalf("Info().Domains must include xhslink.cn: %v", info.Domains)
	}

	reg := registry.New()
	reg.MustRegister(p)
	for _, sample := range []string{
		"79 小红书分享 https://xhslink.com/a/AbCdEf123 复制本条信息打开小红书",
		"https://xhslink.cn/a/CnShort99",
		"https://www.xiaohongshu.com/explore/66112233445566778899aabb?xsec_token=abc",
		"https://xhs.com/o/short99",
	} {
		matched, _, ok := reg.Detect(sample)
		if !ok || matched == nil || matched.Info().Name != "xiaohongshu" {
			t.Fatalf("Detect(%q) failed", sample)
		}
	}
	for _, badSample := range []string{
		"https://fake-xhs-phishing.example.com/a/123",
		"https://xiaohongshu.evil.com/explore/66112233445566778899aabb",
	} {
		if matched, _, ok := reg.Detect(badSample); ok && matched != nil {
			t.Fatalf("Detect(%q) unexpectedly matched %q", badSample, matched.Info().Name)
		}
	}

	parsed, err := shareurl.ParseForPlatform("https://xhs.com/a/123?from=xhs.com", "xiaohongshu")
	if err != nil {
		t.Fatalf("ParseForPlatform(xhs.com) failed: %v", err)
	}
	if parsed.URL != "https://xhslink.com/a/123?from=xhs.com" {
		t.Fatalf("unexpected xhs.com normalization: %q", parsed.URL)
	}
}

func TestParseVideoNoteAndLiteralUndefinedPreservation(t *testing.T) {
	const noteID = "66112233445566778899aabb"
	var loginGateHit atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "xhslink.com" && r.URL.Path == "/a/shortvid":
			// First hop carries noteID and xsec_token; client must stop on note URL instead of chasing /login.
			http.Redirect(w, r, "https://www.xiaohongshu.com/explore/"+noteID+"?xsec_token=tok_secure_1&xsec_source=pc_share", http.StatusFound)
		case r.URL.Path == "/login":
			loginGateHit.Store(true)
			w.WriteHeader(http.StatusForbidden)
		case origHost == "www.xiaohongshu.com" && r.URL.Path == "/explore/"+noteID:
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

	p := New(httpxtest.NewHostRewriteClient(srv))
	res, err := p.Parse(context.Background(), &registry.ParseRequest{
		RawText: "小红书好文推荐 https://xhslink.com/a/shortvid 快来看！",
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
	// Per 3.0 section 1: video_backup must be a slice of structured VideoBackupItem objects.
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

func TestParseImageAtlasLivePhotoProfilePathAndExplicitID(t *testing.T) {
	const atlasID = "66223344556677889900ccdd"
	const liveID = "66334455667788990011eeff"

	atlasHTML := `<script>window.__INITIAL_STATE__ = {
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
};</script>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(httpxtest.HeaderOriginalHost) != "www.xiaohongshu.com" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/explore/" + atlasID, "/user/profile/5f0011223344556677889900/" + atlasID:
			_, _ = w.Write([]byte(atlasHTML))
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

	p := New(httpxtest.NewHostRewriteClient(srv))

	t.Run("image atlas de-watermarking", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/" + atlasID})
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

	t.Run("user profile note path supported", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{
			URL: "https://www.xiaohongshu.com/user/profile/5f0011223344556677889900/" + atlasID,
		})
		if err != nil || res.Media == nil || res.Media.Type != contract.MediaTypeImage {
			t.Fatalf("profile note path parse failed: res=%+v err=%v", res, err)
		}
	})

	t.Run("explicit bare note ID without URL", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{ID: atlasID})
		if err != nil || res.Media == nil || len(res.Media.Images) != 3 {
			t.Fatalf("explicit ID parse failed: res=%+v err=%v", res, err)
		}
	})

	t.Run("live photo pairing and 3.0 type=live", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/" + liveID})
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

	// Verify buildDiscoveryURL always targets production https://www.xiaohongshu.com (no localhost backdoor).
	const noteID = "66445566778899001122aabb"
	if got := buildDiscoveryURL(noteID, "tok1"); !strings.HasPrefix(got, "https://www.xiaohongshu.com/discovery/item/"+noteID+"?") {
		t.Fatalf("unexpected buildDiscoveryURL: %q", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(httpxtest.HeaderOriginalHost) != "www.xiaohongshu.com" ||
			r.Header.Get(httpxtest.HeaderOriginalScheme) != "https" {
			http.NotFound(w, r)
			return
		}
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

	p := New(httpxtest.NewHostRewriteClient(srv))
	res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: "https://www.xiaohongshu.com/item/" + noteID})
	if err != nil {
		t.Fatalf("discovery fallback failed: %v", err)
	}
	if res.Media.URL != "https://sns-video-bd.xhscdn.com/consumer/fallback_origin.mp4" {
		t.Fatalf("unexpected fallback origin URL: %q", res.Media.URL)
	}
}

func TestErrorBoundaries(t *testing.T) {
	var aboutHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/explore/665555555555555555555555":
			_, _ = w.Write([]byte(`<html><body>note deleted</body></html>`))
		case "/explore/669999999999999999999999":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/about":
			aboutHits.Add(1)
			_, _ = w.Write([]byte(`<html>no note id</html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpxtest.NewHostRewriteClient(srv))

	cases := []struct {
		name     string
		req      *registry.ParseRequest
		wantCode int
	}{
		{"empty input", &registry.ParseRequest{}, contract.CodeBadRequest},
		{"url without note id", &registry.ParseRequest{URL: "https://www.xiaohongshu.com/about"}, contract.CodeBadRequest},
		{"missing note 404", &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/665555555555555555555555"}, contract.CodeNotFound},
		{"rate limited 429", &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/669999999999999999999999"}, contract.CodeTooManyRequests},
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
	if aboutHits.Load() != 0 {
		t.Errorf("non-note /about path must trigger 0 outbound requests, got %d", aboutHits.Load())
	}
}

func TestSecurityHardeningAndCookieIsolation(t *testing.T) {
	const noteID = "667788990011223344556677"
	const envSecret = "web_session=topsecret_env_cookie; a1=env_a1"

	t.Setenv("XIAOHONGSHU_COOKIE", envSecret)

	var totalHits atomic.Int32
	var evilHits atomic.Int32
	var loginHits atomic.Int32
	var shortCookieLeaks atomic.Int32
	var mainCookieMatched atomic.Int32

	noteHTML := `<script>window.__INITIAL_STATE__ = {
  "noteData": {"data": {"noteData": {
    "noteId": "` + noteID + `",
    "type": "video",
    "title": "安全隔离验证",
    "video": {"consumer": {"originVideoKey": "consumer/safe.mp4"}}
  }}}
}</script>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		cookieHdr := r.Header.Get("Cookie")

		if origHost == "evil.com" {
			evilHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/login" {
			loginHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}

		// Short hosts must NEVER receive XIAOHONGSHU_COOKIE or req.Cookie.
		if origHost == "xhslink.com" || origHost == "xhslink.cn" || origHost == "xhs.com" {
			if cookieHdr != "" {
				shortCookieLeaks.Add(1)
				t.Errorf("cookie leaked to short host %s%s: Cookie=%q", origHost, r.URL.Path, cookieHdr)
			}
			http.SetCookie(w, &http.Cookie{Name: "acw_tc", Value: "anon_sess_1"})
			switch r.URL.Path {
			case "/a/short-ok", "/o/short-xhs", "/a/short-cn":
				http.Redirect(w, r, "https://www.xiaohongshu.com/explore/"+noteID+"?xsec_token=tok_ok", http.StatusFound)
			case "/a/to-evil":
				http.Redirect(w, r, "https://evil.com/explore/"+noteID, http.StatusFound)
			case "/a/login-evil":
				redir := "https://www.xiaohongshu.com/login?redirectPath=" + url.QueryEscape("https://evil.com/explore/"+noteID)
				http.Redirect(w, r, redir, http.StatusFound)
			case "/a/login-ok":
				redir := "https://www.xiaohongshu.com/login?redirectPath=" + url.QueryEscape("https://www.xiaohongshu.com/explore/"+noteID+"?xsec_token=tok_wrapped")
				http.Redirect(w, r, redir, http.StatusFound)
			default:
				http.NotFound(w, r)
			}
			return
		}

		if origHost == "www.xiaohongshu.com" {
			switch r.URL.Path {
			case "/explore/" + noteID:
				if strings.Contains(cookieHdr, "web_session=topsecret_env_cookie") && strings.Contains(cookieHdr, "a1=env_a1") {
					mainCookieMatched.Add(1)
				}
				_, _ = w.Write([]byte(noteHTML))
			case "/explore/668888888888888888888888":
				// HTML fetch redirects out to external domain -> must be blocked.
				http.Redirect(w, r, "https://evil.com/steal", http.StatusFound)
			case "/explore/667777777777777777777777":
				// HTML fetch redirects to /login -> must stop without hitting /login.
				http.Redirect(w, r, "/login?redirectPath=/explore/667777777777777777777777", http.StatusFound)
			default:
				http.NotFound(w, r)
			}
			return
		}

		http.NotFound(w, r)
	}))
	defer srv.Close()

	p := New(httpxtest.NewHostRewriteClient(srv))
	ctx := context.Background()

	// 1. Unknown domain & non-XHS platform URLs: 0 outbound requests, HTTP 400.
	t.Run("unknown domain zero outbound requests", func(t *testing.T) {
		before := totalHits.Load()
		for _, bad := range []string{
			"https://evil.com/explore/" + noteID,
			"https://www.douyin.com/video/7123456789012345678",
			"https://xhslink.com.evil.com/a/short-ok",
			"https://www.xiaohongshu.com:80/explore/" + noteID,
			"https://user:pass@www.xiaohongshu.com/explore/" + noteID,
		} {
			_, err := p.Parse(ctx, &registry.ParseRequest{URL: bad})
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
				t.Errorf("Parse(%q): expected CodeBadRequest, got %v", bad, err)
			}
		}
		if delta := totalHits.Load() - before; delta != 0 {
			t.Errorf("expected 0 outbound requests for unknown/invalid domains, got %d", delta)
		}
	})

	// 2. Unanchored dirty paths: 0 outbound requests, HTTP 400.
	t.Run("unanchored dirty paths rejected with zero requests", func(t *testing.T) {
		before := totalHits.Load()
		for _, dirty := range []string{
			"https://www.xiaohongshu.com/prefix/explore/" + noteID,
			"https://www.xiaohongshu.com/explore/" + noteID + "/extra",
			"https://www.xiaohongshu.com/user/profile/5f001122/" + noteID + "/extra",
			"https://www.xiaohongshu.com/evil/path?note_id=" + noteID,
			"https://www.xiaohongshu.com/login?redirectPath=" + url.QueryEscape("https://evil.com/explore/"+noteID),
		} {
			_, err := p.Parse(ctx, &registry.ParseRequest{URL: dirty})
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
				t.Errorf("Parse(%q): expected CodeBadRequest, got %v", dirty, err)
			}
		}
		if delta := totalHits.Load() - before; delta != 0 {
			t.Errorf("expected 0 outbound requests for dirty paths, got %d", delta)
		}
	})

	// 3. Short link redirecting to external domain must be rejected.
	t.Run("short link redirect to external domain rejected", func(t *testing.T) {
		_, err := p.Parse(ctx, &registry.ParseRequest{URL: "https://xhslink.com/a/to-evil"})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Fatalf("expected CodeBadRequest on external redirect, got %v", err)
		}
	})

	// 4. Short link redirecting to /login?redirectPath=https://evil.com/... must be rejected.
	t.Run("evil redirectPath rejected", func(t *testing.T) {
		_, err := p.Parse(ctx, &registry.ParseRequest{URL: "https://xhslink.com/a/login-evil"})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Fatalf("expected CodeBadRequest on evil redirectPath, got %v", err)
		}
	})

	// 5. Valid same-platform /login?redirectPath=https://www.xiaohongshu.com/explore/... succeeds without hitting /login.
	t.Run("valid same-platform redirectPath unwrapped safely", func(t *testing.T) {
		res, err := p.Parse(ctx, &registry.ParseRequest{URL: "https://xhslink.com/a/login-ok"})
		if err != nil || res.Media == nil || res.Media.URL != "https://sns-video-bd.xhscdn.com/consumer/safe.mp4" {
			t.Fatalf("expected wrapped same-platform URL to succeed, got res=%+v err=%v", res, err)
		}
	})

	// 6. XIAOHONGSHU_COOKIE never sent to xhslink.com / xhslink.cn / xhs.com, but sent to www.xiaohongshu.com.
	t.Run("cookie isolated from short hosts and sent to main host", func(t *testing.T) {
		beforeMatched := mainCookieMatched.Load()
		for _, shortURL := range []string{
			"https://xhslink.com/a/short-ok",
			"https://xhslink.cn/a/short-cn",
			"https://xhs.com/o/short-xhs",
		} {
			res, err := p.Parse(ctx, &registry.ParseRequest{URL: shortURL})
			if err != nil || res.Media == nil {
				t.Fatalf("Parse(%q) failed: %v", shortURL, err)
			}
		}
		if mainCookieMatched.Load()-beforeMatched != 3 {
			t.Errorf("expected XIAOHONGSHU_COOKIE on all 3 www.xiaohongshu.com fetches, got %d", mainCookieMatched.Load()-beforeMatched)
		}
	})

	// 7. HTML fetch redirecting to external host or login gate is blocked/stopped safely.
	t.Run("html fetch external redirect blocked and login redirect stopped", func(t *testing.T) {
		_, err := p.Parse(ctx, &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/668888888888888888888888"})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Fatalf("expected CodeBadRequest when HTML fetch redirects to evil.com, got %v", err)
		}

		_, err = p.Parse(ctx, &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/667777777777777777777777"})
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
			t.Fatalf("expected CodeNotFound when HTML fetch bounces to /login, got %v", err)
		}
	})

	if shortCookieLeaks.Load() != 0 {
		t.Errorf("expected 0 cookie leaks to short hosts, got %d", shortCookieLeaks.Load())
	}
	if evilHits.Load() != 0 {
		t.Errorf("expected 0 requests to evil.com, got %d", evilHits.Load())
	}
	if loginHits.Load() != 0 {
		t.Errorf("expected 0 requests to /login, got %d", loginHits.Load())
	}
}
