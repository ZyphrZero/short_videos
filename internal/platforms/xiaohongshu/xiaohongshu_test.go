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
	for _, required := range []string{"xhslink.cn", "www.xhslink.cn", "rednote.com", "www.rednote.com", "m.rednote.com"} {
		if !slices.Contains(info.Domains, required) {
			t.Fatalf("Info().Domains must include %q: %v", required, info.Domains)
		}
	}

	reg := registry.New()
	reg.MustRegister(p)
	for _, sample := range []string{
		"79 小红书分享 https://xhslink.com/a/AbCdEf123 复制本条信息打开小红书",
		"https://xhslink.cn/a/CnShort99",
		"https://www.xhslink.cn/o/WwwCnShort",
		"https://www.xiaohongshu.com/explore/66112233445566778899aabb?xsec_token=abc",
		"https://www.rednote.com/explore/66112233445566778899aabb?xsec_token=abc",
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
		"https://rednote.evil.com/explore/66112233445566778899aabb",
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
			http.Redirect(w, r, "https://www.xiaohongshu.com/explore/"+noteID+"?xsec_token=tok_secure_1&xsec_source=pc_share", http.StatusFound)
		case r.URL.Path == "/login":
			loginGateHit.Store(true)
			w.WriteHeader(http.StatusForbidden)
		case origHost == "www.xiaohongshu.com" && r.URL.Path == "/explore/"+noteID:
			if r.URL.Query().Get("xsec_token") != "tok_secure_1" || r.URL.Query().Get("xsec_source") != "pc_share" {
				t.Errorf("expected xsec_token=tok_secure_1 & xsec_source=pc_share preserved, got query=%q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`<!doctype html><html><body><script>
window.__INITIAL_STATE__ = {
  "ssr": undefined,
  "cache": new Map([["k", undefined]]),
  "note": {
    "noteDetailMap": {
      "66112233445566778899aabb": {
        "comments": undefined,
        "note": {
          "noteId": "66112233445566778899aabb",
          "type": "video",
          "title": "为什么 JS 会出现 undefined 和 new Map() 报错？",
          "desc": "深入解析 undefined 与 null 的区别 #前端",
          "time": 1735660800000,
          "ipLocation": "上海",
          "tagList": [{"name": "前端"}, {"name": "#JavaScript"}],
          "user": {
            "userId": "5f0011223344556677889900",
            "nickname": "小红书技术博主",
            "avatar": "HTTP://sns-avatar-qc.xhscdn.com/avatar/user1.jpg"
          },
          "interactInfo": {
            "likedCount": "1.2万",
            "collectedCount": "3500",
            "commentCount": "128",
            "shareCount": "分享"
          },
          "imageList": [
            {"urlPre": "http://sns-webpic-qc.xhscdn.com/20250101/hash/notes_pre_post/1040g00831coverkey!nd_dft_wlteh_webp_3", "width": 1080, "height": 1920}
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
	if m.Title != "为什么 JS 会出现 undefined 和 new Map() 报错？" || !strings.Contains(m.Desc, "undefined") {
		t.Fatalf("literal 'undefined' / 'new Map()' in title/desc was corrupted: title=%q desc=%q", m.Title, m.Desc)
	}
	if m.Author.Avatar != "https://sns-avatar-qc.xhscdn.com/avatar/user1.jpg" {
		t.Fatalf("expected case-insensitive HTTP:// upgraded to https://, got %q", m.Author.Avatar)
	}
	if m.URL != "https://sns-video-hw.xhscdn.com/stream/video_1080p_h265.mp4?sign=3&t=4" {
		t.Fatalf("expected H.265 primary URL, got %q", m.URL)
	}
	if m.Quality != "1080p" || m.Size != 8388608 || m.SizeLabel != "8.00MB" {
		t.Fatalf("unexpected quality/size: quality=%q size=%d label=%q", m.Quality, m.Size, m.SizeLabel)
	}
	if m.Duration == nil || *m.Duration != 25.5 {
		t.Fatalf("expected duration=25.5, got %v", m.Duration)
	}
	if m.Cover != "https://ci.xiaohongshu.com/notes_pre_post/1040g00831coverkey?imageView2/2/w/0/format/jpg" {
		t.Fatalf("unexpected browser-safe JPG cover: %q", m.Cover)
	}
	if m.CreateTime != 1735660800 || m.PublishTime != "2025-01-01 00:00:00" {
		t.Fatalf("unexpected timestamps: %d / %q", m.CreateTime, m.PublishTime)
	}
	if len(m.Images) != 0 || len(m.LivePhoto) != 0 {
		t.Fatalf("video type must have empty images & live_photo, got images=%v live=%v", m.Images, m.LivePhoto)
	}
	if len(m.VideoBackup) != 3 {
		t.Fatalf("expected 3 structured video_backup items (h265 + h265 backup + h264), got %d", len(m.VideoBackup))
	}
	stats, ok := m.Extra["statistics"].(contract.Statistics)
	if !ok || stats.DiggCount == nil || *stats.DiggCount != 12000 || stats.ShareCount == nil || *stats.ShareCount != 0 {
		t.Fatalf("unexpected statistics (expected shareCount '分享' -> 0): %+v", m.Extra["statistics"])
	}
	tags, _ := m.Extra["tags"].([]string)
	if !slices.Equal(tags, []string{"前端", "JavaScript"}) {
		t.Fatalf("unexpected tags: %v", tags)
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
        "desc": "多级目录与海外fileId原图",
        "time": 1735660800000,
        "user": {"userId": "u100", "nickName": "摄影日记", "avatar": "https://sns-avatar-qc.xhscdn.com/a.jpg"},
        "imageList": [
          {"urlDefault": "http://sns-webpic-qc.xhscdn.com/20250101/abcdef/oss-sg/notes_pre_post/key_oss_1!nd_dft_wgth_webp_3", "width": 1440, "height": 1920},
          {"urlDefault": "http://sns-webpic-qc.xhscdn.com/202601151200/0123456789abcdef0123456789abcdef/c/notes_pre_post/1040g2sg_multi!nd_dft_webp_3", "width": 1080, "height": 1440},
          {"fileId": "110/0/01e5_rednote_real_id", "urlDefault": "https://sns-web-i10.rednotecdn.com/oss-sg/notes_pre_post/preview_diff_hash!h5_1080jpg", "urlPre": "https://sns-web-i10.rednotecdn.com/oss-sg/notes_pre_post/preview_diff_hash!prv"}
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
		case "/explore/" + atlasID, "/user/profile/5f0011_user-1/" + atlasID, "/search_result/" + atlasID:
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
          "desc": "异构 livePhoto 嵌套对象与反水印选流测试",
          "time": "1735660800000",
          "user": {"userId": "u200", "nickname": "实况玩家"},
          "imageList": [
            {
              "urlDefault": "http://sns-webpic-qc.xhscdn.com/2025/h/spectrum/liveimg1!nd_dft",
              "livePhoto": {"active": true},
              "stream": {
                "h265": [
                  {"masterUrl": "http://sns-video-hw.xhscdn.com/live/live_wm.mp4", "streamDesc": "WEB_LIVEPHOTO_19", "streamType": 19, "avgBitrate": 5000000, "audioChannels": 0, "hdrType": 0, "rotate": 0}
                ],
                "h264": [
                  {"masterUrl": "http://sns-video-bd.xhscdn.com/live/live_clean_h264.mp4", "streamDesc": "LIVE_CLEAN", "streamType": 114, "avgBitrate": 2200000, "fps": 30, "duration": 2500.0, "audioChannels": 2, "hdrType": 0, "rotate": 0}
                ]
              }
            },
            {
              "urlDefault": "http://sns-webpic-qc.xhscdn.com/2025/h/spectrum/staticimg2!nd_dft",
              "livePhoto": 0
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

	t.Run("default image_format=jpg preserves multi-level dirs and fileId priority", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/" + atlasID})
		if err != nil {
			t.Fatalf("atlas parse failed: %v", err)
		}
		m := res.Media
		wantTop := []string{
			"https://ci.xiaohongshu.com/oss-sg/notes_pre_post/key_oss_1?imageView2/2/w/0/format/jpg",
			"https://ci.xiaohongshu.com/c/notes_pre_post/1040g2sg_multi?imageView2/2/w/0/format/jpg",
			"https://ci.xiaohongshu.com/110/0/01e5_rednote_real_id?imageView2/2/w/0/format/jpg",
		}
		if !slices.Equal(m.Images, wantTop) {
			t.Fatalf("m.Images = %v, want %v", m.Images, wantTop)
		}

		items, ok := m.Extra["media_items"].([]UnifiedMediaItem)
		if !ok || len(items) != 3 {
			t.Fatalf("expected 3 UnifiedMediaItems, got %+v", m.Extra["media_items"])
		}
		// Item 2: verify `sns-img-bd` lossless original is first candidate, and native SSR `urlPre` is `preview_url`.
		if items[2].ImageCandidates[0].URL != "https://sns-img-bd.xhscdn.com/110/0/01e5_rednote_real_id" || !items[2].ImageCandidates[0].Original {
			t.Fatalf("expected sns-img-bd original first in image_candidates, got %+v", items[2].ImageCandidates)
		}
		if items[2].ImageCandidates[2].URL != "https://sns-web-i10.rednotecdn.com/oss-sg/notes_pre_post/preview_diff_hash!h5_1080jpg" || !items[2].ImageCandidates[2].Signed {
			t.Fatalf("expected signed source URL as 3rd fallback candidate, got %+v", items[2].ImageCandidates)
		}
		if items[2].PreviewURL != "https://sns-web-i10.rednotecdn.com/oss-sg/notes_pre_post/preview_diff_hash!prv" {
			t.Fatalf("expected native SSR urlPre as preview_url, got %q", items[2].PreviewURL)
		}
	})

	t.Run("image_format=original switches top-level images to sns-img-bd while keeping cover browser-safe JPG", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{
			URL:    "https://www.xiaohongshu.com/search_result/" + atlasID,
			Params: map[string]string{"image_format": "original"},
		})
		if err != nil {
			t.Fatalf("image_format=original parse failed: %v", err)
		}
		m := res.Media
		if m.Cover != "https://ci.xiaohongshu.com/oss-sg/notes_pre_post/key_oss_1?imageView2/2/w/0/format/jpg" {
			t.Fatalf("top-level cover must stay browser-safe JPG, got %q", m.Cover)
		}
		if m.Images[1] != "https://sns-img-bd.xhscdn.com/c/notes_pre_post/1040g2sg_multi" {
			t.Fatalf("expected top-level image[1] to be lossless sns-img-bd URL, got %q", m.Images[1])
		}
	})

	t.Run("user profile path with hyphen/underscore and bare explicit ID", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{
			URL: "https://www.xiaohongshu.com/user/profile/5f0011_user-1/" + atlasID,
		})
		if err != nil || res.Media == nil || res.Media.Type != contract.MediaTypeImage {
			t.Fatalf("profile note path parse failed: res=%+v err=%v", res, err)
		}
		resBare, err := p.Parse(context.Background(), &registry.ParseRequest{ID: atlasID})
		if err != nil || resBare.Media == nil || len(resBare.Media.Images) != 3 {
			t.Fatalf("explicit ID parse failed: res=%+v err=%v", resBare, err)
		}
	})

	t.Run("live photo demotes WEB_LIVEPHOTO_19 watermarked stream below clean H.264 stream", func(t *testing.T) {
		res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/" + liveID})
		if err != nil {
			t.Fatalf("live photo parse failed: %v", err)
		}
		m := res.Media
		if m.Type != contract.MediaTypeLive || len(m.LivePhoto) != 1 {
			t.Fatalf("expected type=live with 1 live_photo, got type=%q live=%+v", m.Type, m.LivePhoto)
		}
		// Clean H.264 stream MUST outrank higher-bitrate WEB_LIVEPHOTO_19 watermarked H.265 stream!
		if m.LivePhoto[0].Video != "https://sns-video-bd.xhscdn.com/live/live_clean_h264.mp4" {
			t.Fatalf("expected clean H.264 stream to beat WEB_LIVEPHOTO_19, got %q", m.LivePhoto[0].Video)
		}
		items := m.Extra["media_items"].([]UnifiedMediaItem)
		vc := items[0].VideoCandidates
		if len(vc) != 2 || vc[0].Watermarked || !vc[1].Watermarked || vc[0].EstimatedFrames != 75 {
			t.Fatalf("unexpected live video_candidates ordering/frames: %+v", vc)
		}
		// Verify explicit `audio_channels: 0` is preserved on WEB_LIVEPHOTO_19 in wire JSON.
		rawJSON, _ := contract.Marshal(res.ToResponse())
		if !strings.Contains(string(rawJSON), `"audio_channels":0`) || !strings.Contains(string(rawJSON), `"url":null`) {
			t.Fatalf("expected explicit audio_channels:0 and top-level url:null in wire JSON: %s", string(rawJSON))
		}
	})
}

func TestLexicalJSSanitizerAndStrictNoteIDMatching(t *testing.T) {
	// Single-quoted strings containing double quotes, raw <0x20 control chars, \xHH, \', comments, new Map/Set, functions, Infinity.
	trickyJS := "{\n" +
		"  // single-line comment with unmatched { and \"quote\"\n" +
		"  'singleKey': 'value with \"double\" and \\'escaped\\' quote',\n" +
		"  \"rawCtrl\": \"line1\tline2\x07hex\\x3cok\",\n" +
		"  \"preserveText\": \"Keep undefined and new Map([]) and ,} intact\",\n" +
		"  \"undefVal\": undefined,\n" +
		"  \"voidVal\": void 0,\n" +
		"  \"nanVal\": NaN,\n" +
		"  \"infVal\": -Infinity,\n" +
		"  \"mapVal\": new Map([['a', undefined], ['b', 2],]),\n" +
		"  \"setVal\": new Set([10, 20]),\n" +
		"  \"dateVal\": new Date(1735660800000),\n" +
		"  \"fnVal\": function(x) { return {a: 'b}', c: undefined}; }, /* block comment } */\n" +
		"}"

	cleaned := sanitizeJSValueToJSON(trickyJS)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		t.Fatalf("sanitizeJSValueToJSON produced invalid JSON: %v\nCleaned:\n%s", err, cleaned)
	}
	if parsed["singleKey"] != `value with "double" and 'escaped' quote` {
		t.Errorf("unexpected singleKey: %q", parsed["singleKey"])
	}
	if parsed["rawCtrl"] != "line1\tline2\x07hex<ok" {
		t.Errorf("unexpected rawCtrl: %q", parsed["rawCtrl"])
	}
	if parsed["preserveText"] != "Keep undefined and new Map([]) and ,} intact" {
		t.Errorf("preserveText was corrupted: %q", parsed["preserveText"])
	}
	if parsed["undefVal"] != nil || parsed["voidVal"] != nil || parsed["nanVal"] != nil || parsed["infVal"] != nil || parsed["fnVal"] != nil {
		t.Errorf("expected JS non-JSON values converted to nil, got %+v", parsed)
	}

	// Single-element noteDetailMap with a DIFFERENT noteId MUST NOT return the wrong note!
	wrongNoteJSON := `{"note":{"noteDetailMap":{"669999999999999999999999":{"note":{"noteId":"669999999999999999999999","type":"normal","imageList":[{"fileId":"notes_pre_post/other"}]}}}}}`
	if note, _, _ := locateNoteAndComments(wrongNoteJSON, "661111111111111111111111"); note != nil {
		t.Fatalf("locateNoteAndComments must reject single-element noteDetailMap with mismatched noteId, got %+v", note)
	}
}

func TestOriginVideoKeyPriorityPointerDisambiguationHybridNoteAndProbeSize(t *testing.T) {
	const noteID = "66445566778899001122aabb"

	// Hybrid `type: "video"` note carrying:
	// - `originVideoKey` (extensionless, unprobed)
	// - watermarked `streamType=259` high-bitrate H.265 stream
	// - clean `streamType=114` SDR H.264 stream
	// - `imageList` containing BOTH a static cover AND a Live Photo pair!
	hybridHTML := `<script>window.__INITIAL_STATE__ = JSON.parse("{\"note\":{\"noteDetailMap\":{\"66445566778899001122aabb\":{\"note\":{\"noteId\":\"66445566778899001122aabb\",\"type\":\"video\",\"title\":\"混合原画视频与实况\",\"video\":{\"image\":{\"thumbnailFileid\":\"c/notes_pre_post/1040g_thumb_cover\"},\"consumer\":{\"originVideoKey\":\" spectrum/1040g_origin_master\"},\"media\":{\"video\":{\"duration\":18},\"stream\":{\"h265\":[{\"masterUrl\":\"https://sns-video-hw.xhscdn.com/wm_259.mp4\",\"streamType\":259,\"avgBitrate\":9000000,\"width\":1080,\"height\":1920,\"duration\":18000}],\"h264\":[{\"masterUrl\":\"https://sns-video-al.xhscdn.com/clean_h264.mp4\",\"streamType\":114,\"avgBitrate\":2500000,\"width\":1080,\"height\":1920,\"duration\":18000,\"fps\":30,\"rotate\":0,\"audioChannels\":2,\"hdrType\":0}]}}},\"imageList\":[{\"fileId\":\"c/notes_pre_post/1040g_thumb_cover\",\"width\":1080,\"height\":1920},{\"fileId\":\"spectrum/1040g_hybrid_live\",\"width\":1080,\"height\":1440,\"livePhoto\":true,\"stream\":{\"h264\":[{\"masterUrl\":\"https://sns-video-bd.xhscdn.com/hybrid_live.mp4\",\"duration\":2000}]}}]}}}}}")</script>`

	var probeHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "www.xiaohongshu.com" && r.URL.Path == "/item/"+noteID:
			_, _ = w.Write([]byte(`<html><body><a href="/login?xsec_token=tok_disc&xsec_source=pc_search">login</a></body></html>`))
		case origHost == "www.xiaohongshu.com" && r.URL.Path == "/discovery/item/"+noteID:
			if r.URL.Query().Get("xsec_token") != "tok_disc" {
				http.Error(w, "missing xsec_token", http.StatusBadRequest)
				return
			}
			// Verify buildDiscoveryURL preserved `xsec_source=pc_search` and did NOT hardcode `type=video`.
			if r.URL.Query().Get("xsec_source") != "pc_search" {
				t.Errorf("expected xsec_source=pc_search preserved, got %q", r.URL.Query().Get("xsec_source"))
			}
			if r.URL.Query().Get("type") != "" {
				t.Errorf("buildDiscoveryURL must not hardcode type=video, got %q", r.URL.Query().Get("type"))
			}
			_, _ = w.Write([]byte(hybridHTML))
		case origHost == "sns-video-bd.xhscdn.com" && r.URL.Path == "/spectrum/1040g_origin_master":
			probeHits.Add(1)
			w.Header().Set("Content-Length", "15728640")
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpxtest.NewHostRewriteClient(srv))

	// 1. Default parse (`quality=original`, `probe_size=0`):
	// - Main video preserved (`type: "video"`, NOT hijacked by Live Photo in `imageList`!)
	// - `originVideoKey` placed first (`https://sns-video-bd.xhscdn.com/spectrum/1040g_origin_master`)
	// - `originVideoKey` candidate has empty `backup_urls`, `format: ""`, `width: 0`, and omits `audio_channels`/`rotate`/`hdr_type`
	// - `streamType=259` watermarked stream demoted AFTER clean `h264` stream!
	res, err := p.Parse(context.Background(), &registry.ParseRequest{URL: "https://www.xiaohongshu.com/item/" + noteID})
	if err != nil {
		t.Fatalf("hybrid discovery parse failed: %v", err)
	}
	m := res.Media
	if m.Type != contract.MediaTypeVideo {
		t.Fatalf("hybrid video note must stay type=video, got %q", m.Type)
	}
	if m.URL != "https://sns-video-bd.xhscdn.com/spectrum/1040g_origin_master" || m.Quality != "original" {
		t.Fatalf("expected originVideoKey primary URL, got url=%q quality=%q", m.URL, m.Quality)
	}
	if m.Cover != "https://ci.xiaohongshu.com/c/notes_pre_post/1040g_thumb_cover?imageView2/2/w/0/format/jpg" {
		t.Fatalf("ThumbnailFileID multi-dir `c/` was truncated in cover: %q", m.Cover)
	}
	if probeHits.Load() != 0 {
		t.Fatalf("probe_size=0 default must trigger 0 size probes, got %d", probeHits.Load())
	}

	items := m.Extra["media_items"].([]UnifiedMediaItem)
	if len(items) != 3 || items[0].Kind != "video" || items[1].Kind != "cover" || items[2].Kind != "live_photo" {
		t.Fatalf("expected [video, cover, live_photo] in extra.media_items, got %+v", items)
	}
	vc := items[0].VideoCandidates
	if len(vc) != 3 || !vc[0].Original || vc[1].Codec != "h264" || vc[1].Watermarked || !vc[2].Watermarked || vc[2].StreamType != 259 {
		t.Fatalf("unexpected video_candidates anti-watermark order: %+v", vc)
	}
	if len(vc[0].BackupURLs) != 0 || vc[0].Format != "" || vc[0].Width != 0 || vc[0].AudioChannels != nil || vc[0].HDRType != nil || vc[0].Rotate != nil {
		t.Fatalf("unprobed originVideoKey must have empty BackupURLs/Format/Width and nil pointer fields, got %+v", vc[0])
	}
	origRawJSON, _ := contract.Marshal(vc[0])
	if strings.Contains(string(origRawJSON), "audio_channels") || strings.Contains(string(origRawJSON), "hdr_type") || strings.Contains(string(origRawJSON), "rotate") {
		t.Fatalf("originVideoKey JSON must omit unknown pointer fields: %s", string(origRawJSON))
	}

	// 2. Request with `codec=h264` & `probe_size=1` selects clean SDR H.264 MP4; request with `probe_size=1` on original probes size.
	resH264, err := p.Parse(context.Background(), &registry.ParseRequest{
		URL:    "https://www.xiaohongshu.com/item/" + noteID,
		Params: map[string]string{"codec": "h264"},
	})
	if err != nil || resH264.Media.URL != "https://sns-video-al.xhscdn.com/clean_h264.mp4" {
		t.Fatalf("codec=h264 selection failed: res=%+v err=%v", resH264, err)
	}

	resProbed, err := p.Parse(context.Background(), &registry.ParseRequest{
		URL:    "https://www.xiaohongshu.com/item/" + noteID,
		Params: map[string]string{"probe_size": "1"},
	})
	if err != nil || resProbed.Media.Size != 15728640 || resProbed.Media.SizeLabel != "15.00MB" {
		t.Fatalf("probe_size=1 failed: size=%d label=%q err=%v", resProbed.Media.Size, resProbed.Media.SizeLabel, err)
	}
}

func TestSecurityHardeningCrossTLDCookieIsolationAndRiskMapping(t *testing.T) {
	const noteID = "667788990011223344556677"
	const xhsEnvSecret = "web_session=topsecret_xhs_cookie; a1=env_xhs_a1\r\n; bad=1;2"
	const redEnvSecret = "web_session=topsecret_rednote_cookie; a1=env_red_a1"

	t.Setenv("XIAOHONGSHU_COOKIE", xhsEnvSecret)
	t.Setenv("REDNOTE_COOKIE", redEnvSecret)

	var (
		totalHits          atomic.Int32
		evilHits           atomic.Int32
		loginHits          atomic.Int32
		captchaPageHits    atomic.Int32
		captchaNoteTries   atomic.Int32
		shortCookieLeaks   atomic.Int32
		crossTLDLeaks      atomic.Int32
		xhsMainCookieMatch atomic.Int32
		redMainCookieMatch atomic.Int32
	)

	noteHTML := `<script>window.__INITIAL_STATE__ = {
  "noteData": {"data": {"noteData": {
    "noteId": "` + noteID + `",
    "type": "video",
    "title": "跨TLD安全隔离验证",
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
		if strings.HasPrefix(r.URL.Path, "/website-login/captcha") {
			captchaPageHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}

		// Short hosts (including www.xhslink.cn) must NEVER receive ANY business cookies.
		if origHost == "xhslink.com" || origHost == "xhslink.cn" || origHost == "www.xhslink.cn" || origHost == "xhs.com" {
			if cookieHdr != "" {
				shortCookieLeaks.Add(1)
				t.Errorf("cookie leaked to short host %s%s: Cookie=%q", origHost, r.URL.Path, cookieHdr)
			}
			// Also test that anonymous `a1=anon_override` does NOT overwrite paired business `a1=env_xhs_a1`!
			http.SetCookie(w, &http.Cookie{Name: "acw_tc", Value: "anon_sess_1"})
			http.SetCookie(w, &http.Cookie{Name: "a1", Value: "anon_should_not_override_biz"})
			switch r.URL.Path {
			case "/a/short-ok", "/o/short-xhs", "/a/short-cn":
				http.Redirect(w, r, "https://www.xiaohongshu.com/explore/"+noteID+"?xsec_token=tok_ok", http.StatusFound)
			case "/o/to-rednote":
				http.Redirect(w, r, "https://www.rednote.com/explore/"+noteID+"?xsec_token=tok_red", http.StatusFound)
			case "/a/double-encoded-login":
				inner := url.QueryEscape(url.QueryEscape("https://www.xiaohongshu.com/explore/" + noteID + "?xsec_token=tok_dbl"))
				http.Redirect(w, r, "https://www.xiaohongshu.com/login?token=csrf_noise&redirectPath="+inner, http.StatusFound)
			case "/a/to-evil":
				http.Redirect(w, r, "https://evil.com/explore/"+noteID, http.StatusFound)
			case "/a/login-evil":
				redir := "https://www.xiaohongshu.com/login?redirectPath=" + url.QueryEscape("https://evil.com/explore/"+noteID)
				http.Redirect(w, r, redir, http.StatusFound)
			default:
				http.NotFound(w, r)
			}
			return
		}

		if origHost == "www.rednote.com" || origHost == "rednote.com" || origHost == "m.rednote.com" {
			if strings.Contains(cookieHdr, "topsecret_xhs_cookie") || strings.Contains(cookieHdr, "env_xhs_a1") {
				crossTLDLeaks.Add(1)
				t.Errorf("XIAOHONGSHU_COOKIE leaked across TLD to %s: Cookie=%q", origHost, cookieHdr)
			}
			if strings.Contains(cookieHdr, "web_session=topsecret_rednote_cookie") && strings.Contains(cookieHdr, "a1=env_red_a1") {
				redMainCookieMatch.Add(1)
			}
			_, _ = w.Write([]byte(noteHTML))
			return
		}

		if origHost == "www.xiaohongshu.com" {
			if strings.Contains(cookieHdr, "topsecret_rednote_cookie") {
				crossTLDLeaks.Add(1)
				t.Errorf("REDNOTE_COOKIE leaked across TLD to %s: Cookie=%q", origHost, cookieHdr)
			}
			switch r.URL.Path {
			case "/explore/" + noteID:
				if strings.Contains(cookieHdr, "web_session=topsecret_xhs_cookie") &&
					strings.Contains(cookieHdr, "a1=env_xhs_a1") &&
					strings.Contains(cookieHdr, "acw_tc=anon_sess_1") {
					xhsMainCookieMatch.Add(1)
				}
				_, _ = w.Write([]byte(noteHTML))
			case "/explore/668888888888888888888888":
				http.Redirect(w, r, "https://evil.com/steal", http.StatusFound)
			case "/explore/667777777777777777777777":
				// Bounces to /login even with business cookie -> expired cookie (401)
				http.Redirect(w, r, "/login?redirectPath=/explore/667777777777777777777777", http.StatusFound)
			case "/explore/666666666666666666666666":
				// Bounces to /website-login/captcha -> risk control (429) with immediate short-circuit!
				captchaNoteTries.Add(1)
				http.Redirect(w, r, "/website-login/captcha?redirectPath=/explore/666666666666666666666666&verifyUuid=v1", http.StatusFound)
			case "/explore/665544332211009988776655":
				w.WriteHeader(461)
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

	// 1. Unknown/dirty domains trigger 0 outbound requests.
	before := totalHits.Load()
	for _, bad := range []string{
		"https://evil.com/explore/" + noteID,
		"https://www.douyin.com/video/7123456789012345678",
		"https://www.xiaohongshu.com:80/explore/" + noteID,
		"https://user:pass@www.xiaohongshu.com/explore/" + noteID,
		"https://www.xiaohongshu.com/prefix/explore/" + noteID,
		"https://www.xiaohongshu.com/login?redirectPath=" + url.QueryEscape("https://evil.com/explore/"+noteID),
	} {
		_, err := p.Parse(ctx, &registry.ParseRequest{URL: bad})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Errorf("Parse(%q): expected 400, got %v", bad, err)
		}
	}
	if totalHits.Load() != before {
		t.Fatalf("expected 0 outbound hits for invalid inputs, got %d", totalHits.Load()-before)
	}

	// 2. URL with glued Chinese copywriting (no ASCII space), double-encoded redirectPath, and scheme-less bare links.
	for _, validInput := range []registry.ParseRequest{
		{URL: "https://xhslink.com/a/short-ok，复制本条信息打开小红书"},
		{URL: "https://xhslink.com/a/double-encoded-login"},
		{RawText: "无协议裸链 xhslink.cn/a/short-cn，快看"},
	} {
		reqCopy := validInput
		res, err := p.Parse(ctx, &reqCopy)
		if err != nil || res.Media == nil {
			t.Fatalf("Parse(%+v) failed: %v", reqCopy, err)
		}
	}
	if xhsMainCookieMatch.Load() < 3 {
		t.Fatalf("expected XIAOHONGSHU_COOKIE + anon acw_tc (without overwriting business a1) on main fetches, got %d", xhsMainCookieMatch.Load())
	}

	// 3. `www.xhslink.cn` -> `www.rednote.com` cross-TLD isolation: zero cookie on short host, REDNOTE_COOKIE only on rednote.com!
	resRed, err := p.Parse(ctx, &registry.ParseRequest{RawText: "www.xhslink.cn/o/to-rednote"})
	if err != nil || resRed.Media == nil {
		t.Fatalf("www.xhslink.cn -> www.rednote.com failed: %v", err)
	}
	if redMainCookieMatch.Load() != 1 {
		t.Fatalf("expected REDNOTE_COOKIE on www.rednote.com, got %d", redMainCookieMatch.Load())
	}

	// 4. Risk-control `/website-login/captcha` and HTTP 461 map to 429 and short-circuit immediately;
	// expired business cookie bouncing to `/login` maps to 401 (never misreported as 404!).
	_, err = p.Parse(ctx, &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/666666666666666666666666"})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeTooManyRequests {
		t.Fatalf("expected 429 on /website-login/captcha redirect, got %v", err)
	}
	if captchaNoteTries.Load() != 1 || captchaPageHits.Load() != 0 {
		t.Fatalf("expected immediate short-circuit (1 try, 0 captcha page hits), got tries=%d captchaHits=%d",
			captchaNoteTries.Load(), captchaPageHits.Load())
	}

	_, err = p.Parse(ctx, &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/665544332211009988776655"})
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeTooManyRequests {
		t.Fatalf("expected 429 on HTTP 461 risk control, got %v", err)
	}

	_, err = p.Parse(ctx, &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/667777777777777777777777"})
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeUnauthorized {
		t.Fatalf("expected 401 when explicit business cookie bounces to /login, got %v", err)
	}

	// Anonymous (no cookie) bounce to `/login` maps to 429 (never 404).
	t.Setenv("XIAOHONGSHU_COOKIE", "")
	_, err = p.Parse(ctx, &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/667777777777777777777777"})
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeTooManyRequests {
		t.Fatalf("expected 429 when anonymous request bounces to /login, got %v", err)
	}

	if shortCookieLeaks.Load() != 0 || crossTLDLeaks.Load() != 0 || evilHits.Load() != 0 || loginHits.Load() != 0 {
		t.Fatalf("security invariant violated: shortLeaks=%d crossTLDLeaks=%d evilHits=%d loginHits=%d",
			shortCookieLeaks.Load(), crossTLDLeaks.Load(), evilHits.Load(), loginHits.Load())
	}
}

func TestResolveRedIDIsolationCommentsAndOfflineInitialState(t *testing.T) {
	const (
		note1ID  = "66aa11111111111111111111"
		note2ID  = "66aa22222222222222222222"
		authorID = "5f00author11223344556677"
	)

	var profileHits atomic.Int32
	var totalHits atomic.Int32

	makeNoteHTML := func(nid string) string {
		return `<script>window.__INITIAL_STATE__ = {
  "note": {
    "noteDetailMap": {
      "` + nid + `": {
        "note": {
          "noteId": "` + nid + `",
          "type": "normal",
          "title": "作者redId与评论配图测试",
          "user": {"userId": "` + authorID + `", "nickname": "测试作者", "xsecToken": "utok_1"},
          "imageList": [{"fileId": "notes_pre_post/main_img_1", "width": 1080, "height": 1440}]
        },
        "comments": {
          "hasMore": true,
          "list": [
            {
              "id": "cmt_101",
              "content": "主评论配图",
              "userInfo": {"userId": "cu1", "nickname": "评论者A"},
              "pictures": [
                {"fileId": "c/notes_pre_post/cmt_pic_1", "width": 800, "height": 600},
                {"fileId": "expression/sticker_emoji_ignored", "width": 100, "height": 100}
              ],
              "subComments": [
                {
                  "id": "cmt_102",
                  "content": "回复配图与去重",
                  "userInfo": {"userId": "cu2", "nickname": "评论者B"},
                  "pictures": [
                    {"fileId": "c/notes_pre_post/cmt_pic_1", "width": 800, "height": 600},
                    {"fileId": "notes_pre_post/cmt_pic_2", "width": 720, "height": 960}
                  ]
                }
              ]
            }
          ]
        }
      }
    }
  }
}</script>`
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		switch r.URL.Path {
		case "/explore/" + note1ID:
			_, _ = w.Write([]byte(makeNoteHTML(note1ID)))
		case "/explore/" + note2ID:
			_, _ = w.Write([]byte(makeNoteHTML(note2ID)))
		case "/user/profile/" + authorID:
			profileHits.Add(1)
			// Contains BOTH logged-in viewer's own `user.userInfo` (MUST NOT BE READ!)
			// AND Vue-Ref wrapped `user.userPageData._value.basicInfo` for the visited author.
			_, _ = w.Write([]byte(`<script>window.__INITIAL_STATE__ = {
  "user": {
    "userInfo": {"userId": "viewer_self_999999999999", "redId": "LEAKED_SELF_RED_ID"},
    "userPageData": {
      "_value": {
        "basicInfo": {"userId": "` + authorID + `", "redId": "author_public_8888"}
      }
    }
  }
}</script>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpxtest.NewHostRewriteClient(srv))
	ctx := context.Background()

	// 1. Online parse with `resolve_red_id=1` and `include_comments=1`
	res1, err := p.Parse(ctx, &registry.ParseRequest{
		URL: "https://www.xiaohongshu.com/explore/" + note1ID,
		Params: map[string]string{
			"resolve_red_id":   "1",
			"include_comments": "1",
		},
	})
	if err != nil {
		t.Fatalf("Parse note1 failed: %v", err)
	}
	if gotRed := res1.Media.Extra["author_red_id"]; gotRed != "author_public_8888" {
		t.Fatalf("expected author_red_id=author_public_8888 (isolated from user.userInfo), got %v", gotRed)
	}
	// Top-level `data.images` must NOT include comment pictures; `extra.media_items` must contain 1 main + 2 deduplicated non-sticker comment images.
	if len(res1.Media.Images) != 1 {
		t.Fatalf("comment images must never pollute top-level data.images, got %v", res1.Media.Images)
	}
	if _, hasDupField := res1.Media.Extra["comment_medias"]; hasDupField {
		t.Fatalf("extra.comment_medias must be eliminated in favor of unified extra.media_items")
	}
	items := res1.Media.Extra["media_items"].([]UnifiedMediaItem)
	if len(items) != 3 || items[0].Kind != "image" || items[1].Kind != "comment_image" || items[2].Kind != "comment_image" {
		t.Fatalf("expected 1 main image + 2 comment_image items, got %+v", items)
	}
	if items[1].CommentMeta == nil || items[1].CommentMeta.CommentID != "cmt_101" || items[2].CommentMeta.CommentID != "cmt_102" {
		t.Fatalf("unexpected comment_meta: %+v / %+v", items[1].CommentMeta, items[2].CommentMeta)
	}
	// Verify duplicate picture across cmt_101 & cmt_102 preserves MediaIDs linkage on cmt_102 (#52 #4.3).
	cmts1, ok := res1.Media.Extra["comments"].([]CommentItem)
	if !ok || len(cmts1) != 1 || len(cmts1[0].SubComments) != 1 {
		t.Fatalf("expected 1 L1 comment with 1 sub_comment, got %+v", res1.Media.Extra["comments"])
	}
	if !slices.Equal(cmts1[0].MediaIDs, []string{items[1].ID}) {
		t.Fatalf("expected cmt_101 MediaIDs=[%s], got %v", items[1].ID, cmts1[0].MediaIDs)
	}
	if !slices.Equal(cmts1[0].SubComments[0].MediaIDs, []string{items[1].ID, items[2].ID}) {
		t.Fatalf("expected cmt_102 MediaIDs=[%s, %s] (preserving dedup link), got %v", items[1].ID, items[2].ID, cmts1[0].SubComments[0].MediaIDs)
	}

	// 2. Second note by same author hits in-process TTL `redIDCache` with 0 additional profile requests!
	res2, err := p.Parse(ctx, &registry.ParseRequest{
		URL:    "https://www.xiaohongshu.com/explore/" + note2ID,
		Params: map[string]string{"resolve_red_id": "1"},
	})
	if err != nil || res2.Media.Extra["author_red_id"] != "author_public_8888" || res2.Media.Extra["author_red_id_status"] != "cached" {
		t.Fatalf("expected cached author_red_id on 2nd note, got extra=%+v err=%v", res2.Media.Extra, err)
	}
	if profileHits.Load() != 1 {
		t.Fatalf("expected exactly 1 author profile request thanks to cache, got %d", profileHits.Load())
	}

	// 3. Offline WebView `initial_state` parsing (`{note, comments, url}` extractor format) performs 0 network calls
	// and rejects cross-note ID spoofing!
	hitsBeforeOffline := totalHits.Load()
	extractorPayload := `{
		"url": "https://www.rednote.com/explore/66bb33333333333333333333?xsec_token=webview_tok",
		"note": {
			"noteId": "66bb33333333333333333333",
			"type": "normal",
			"title": "WebView离线解析成功",
			"user": {"userId": "u_wv", "nickname": "WebView用户", "redId": "wv_red_01"},
			"interactInfo": {"likedCount": "12.5K", "collectedCount": "1,234", "commentCount": "抢首评"},
			"imageList": [{"fileId": "c/notes_pre_post/wv_img_1", "width": 1080, "height": 1080}]
		}
	}`
	resOffline, err := p.Parse(ctx, &registry.ParseRequest{
		URL:    "https://www.rednote.com/explore/66bb33333333333333333333",
		Params: map[string]string{"initial_state": extractorPayload},
	})
	if err != nil {
		t.Fatalf("offline initial_state parse failed: %v", err)
	}
	if totalHits.Load() != hitsBeforeOffline {
		t.Fatalf("offline initial_state parse must perform 0 network requests, got %d", totalHits.Load()-hitsBeforeOffline)
	}
	stats := resOffline.Media.Extra["statistics"].(contract.Statistics)
	if *stats.DiggCount != 12500 || *stats.CollectCount != 1234 || *stats.CommentCount != 0 {
		t.Fatalf("unexpected K/comma/placeholder statistics: %+v", stats)
	}

	// Cross-note mismatch MUST be rejected with 400!
	_, spoofErr := p.Parse(ctx, &registry.ParseRequest{
		URL:    "https://www.rednote.com/explore/66cc44444444444444444444",
		Params: map[string]string{"initial_state": extractorPayload},
	})
	var appErr *contract.AppError
	if !errors.As(spoofErr, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected 400 BadRequest on cross-note initial_state spoofing, got %v", spoofErr)
	}
}

func TestErrorBoundariesAndGluedURL(t *testing.T) {
	glued := "3http://ci.xiaohongshu.com/imgA!nd3http://ci.xiaohongshu.com/imgB!nd"
	if cleaned := processXHSImageURL(glued); cleaned != "https://ci.xiaohongshu.com/imgA?imageView2/2/w/0/format/jpg" {
		t.Fatalf("unexpected glued URL cleaning result: %q", cleaned)
	}

	var aboutHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/explore/665555555555555555555555":
			_, _ = w.Write([]byte(`<html><body>note deleted</body></html>`))
		case "/explore/669999999999999999999999":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/explore/665005005005005005005005":
			w.WriteHeader(http.StatusBadGateway)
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
		{"upstream 502", &registry.ParseRequest{URL: "https://www.xiaohongshu.com/explore/665005005005005005005005"}, contract.CodeInternalError},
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

func TestCommentLivePhotoCommentVideoMultiPageAndDiscoveryRouting(t *testing.T) {
	const noteID = "6ac624ab000000001403bb20"

	var (
		anonDiscoveryHits atomic.Int32
		anonLoginBounces  atomic.Int32
		pcExploreHits     atomic.Int32
	)

	h5TruncatedHTML := `<script>window.__INITIAL_STATE__ = {
  "noteData": {
    "data": {
      "noteData": {
        "noteId": "` + noteID + `",
        "type": "normal",
        "title": "10张极品古风live实况图素材｜拿图留痕",
        "user": {"userId": "u_author", "nickName": "雨天原创素材"},
        "imageList": [{
          "fileId": "notes_pre_post/main_live_0",
          "width": 1920,
          "height": 2560,
          "livePhoto": true,
          "stream": {"h264": [{"masterUrl": "https://sns-video-v6.xhscdn.com/stream/main_live_0.mp4", "streamDesc": "WEB_LIVEPHOTO_19", "width": 1080, "height": 1440, "duration": 1767}]}
        }]
      },
      "commentData": {
        "hasMore": true,
        "comments": [{"id": "c_h5_text_only", "content": "礼拿！"}]
      }
    }
  }
}</script>`

	pcLoggedInHTML := `<script>window.__INITIAL_STATE__ = {
  "note": {
    "noteDetailMap": {
      "` + noteID + `": {
        "note": {
          "noteId": "` + noteID + `",
          "type": "normal",
          "title": "10张极品古风live实况图素材｜拿图留痕",
          "user": {"userId": "u_author", "nickname": "雨天原创素材"},
          "imageList": [{
            "fileId": "notes_pre_post/main_live_0",
            "width": 1920,
            "height": 2560,
            "livePhoto": true,
            "stream": {"h264": [{"masterUrl": "https://sns-video-v6.xhscdn.com/stream/main_live_0.mp4", "streamDesc": "WEB_LIVEPHOTO_19", "width": 1080, "height": 1440, "duration": 1767}]}
          }]
        },
        "comments": {
          "firstRequestFinish": true,
          "hasMore": false,
          "list": [
            {
              "id": "c_pinia_live",
              "noteId": "` + noteID + `",
              "content": "评论区交作业实况图",
              "userInfo": {"userId": "u_c1", "nickname": "评论实况用户"},
              "subCommentHasMore": true,
              "expended": true,
              "hasMore": false,
              "pictures": [
                {
                  "fileId": "notes_pre_post/cmt_live_pic_1",
                  "urlPre": "https://sns-webpic-qc.xhscdn.com/20261220/abcdef0123456789abcdef0123456789/notes_pre_post/cmt_live_pic_1!prv",
                  "width": 1440,
                  "height": 1920,
                  "livePhoto": true,
                  "stream": {
                    "EF4": [{
                      "masterUrl": "https://sns-video-v6.xhscdn.com/stream/cmt_live_1_ef4.mp4",
                      "backupUrls": ["https://sns-bak-v1.xhscdn.com/stream/cmt_live_1_ef4.mp4", "https://evil.example.com/untrusted.mp4"],
                      "streamDesc": "WEB_LIVEPHOTO_19",
                      "width": 1080,
                      "height": 1440,
                      "duration": 1820
                    }]
                  }
                }
              ],
              "subComments": [
                {
                  "id": "c_sub_video_live",
                  "content": "回复里的实况与视频",
                  "userInfo": {"userId": "u_c2", "nickname": "子评论用户"},
                  "videos": [
                    {
                      "width": 1080,
                      "height": 1440,
                      "duration": 1650,
                      "cover": {"originUrl": "https://ci.xiaohongshu.com/notes_pre_post/cmt_vid_live_cov", "fileId": "notes_pre_post/cmt_vid_live_cov", "width": 1080, "height": 1440},
                      "videoInfo": "{\"stream\":{\"EF5\":[{\"master_url\":\"https://sns-video-hw.xhscdn.com/stream/cmt_vid_live_h265.mp4\",\"stream_desc\":\"WEB_LIVEPHOTO_19\",\"width\":1080,\"height\":1440}]}}"
                    },
                    {
                      "width": 720,
                      "height": 1280,
                      "duration": 8500,
                      "cover": {"url": "https://ci.xiaohongshu.com/notes_pre_post/cmt_norm_vid_cov", "fileId": "notes_pre_post/cmt_norm_vid_cov"},
                      "videoInfo": "{\"stream\":{\"h264\":[{\"master_url\":\"https://sns-video-al.xhscdn.com/stream/cmt_norm_vid.mp4\",\"width\":720,\"height\":1280}]}}"
                    }
                  ]
                }
              ]
            },
            {
              "id": "c_invalid_skipped",
              "invalid": true,
              "pictures": [{"fileId": "notes_pre_post/should_skip_invalid", "width": 500, "height": 500}]
            },
            {
              "id": "c_other_note_skipped",
              "noteId": "660000000000000000000000",
              "pictures": [{"fileId": "notes_pre_post/should_skip_cross_note", "width": 500, "height": 500}]
            }
          ]
        }
      }
    }
  }
}</script>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		ua := r.Header.Get("User-Agent")
		ck := r.Header.Get("Cookie")

		switch {
		case origHost == "xhslink.com" && r.URL.Path == "/o/1yX7SICjLDw":
			http.Redirect(w, r, "https://www.xiaohongshu.com/discovery/item/"+noteID+"?app_platform=ios&xsec_source=app_share&xsec_token=tok_live_10&author_share=1", http.StatusFound)
		case origHost == "www.xiaohongshu.com" && r.URL.Path == "/discovery/item/"+noteID:
			// Simulate real Xiaohongshu behavior: Desktop UA without cookie bounces to /login, Android UA returns 200 H5 HTML.
			if !strings.Contains(strings.ToLower(ua), "android") && ck == "" {
				anonLoginBounces.Add(1)
				http.Redirect(w, r, "/login?redirectPath="+url.QueryEscape(r.URL.String()), http.StatusFound)
				return
			}
			anonDiscoveryHits.Add(1)
			if r.URL.Query().Get("author_share") != "1" || r.URL.Query().Get("xsec_token") != "tok_live_10" {
				t.Errorf("expected original discovery query params preserved, got %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(h5TruncatedHTML))
		case origHost == "www.xiaohongshu.com" && r.URL.Path == "/explore/"+noteID:
			if !strings.Contains(ck, "web_session=valid_web_login") {
				http.Redirect(w, r, "/login?redirectPath="+url.QueryEscape(r.URL.String()), http.StatusFound)
				return
			}
			pcExploreHits.Add(1)
			if r.URL.Query().Get("xsec_token") != "tok_live_10" || r.URL.Query().Get("xsec_source") != "app_share" {
				t.Errorf("expected xsec pair preserved on /explore/ promotion, got %q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(pcLoggedInHTML))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpxtest.NewHostRewriteClient(srv))
	ctx := context.Background()

	// 1. Anonymous short link -> `/discovery/item/` selects Android Mobile UA directly (0 `/login` bounces, query params preserved).
	resAnon, err := p.Parse(ctx, &registry.ParseRequest{
		RawText: "10张极品古风live实况图素材｜拿图留痕 https://xhslink.com/o/1yX7SICjLDw 先复制一下！",
		Params:  map[string]string{"include_comments": "1"},
	})
	if err != nil {
		t.Fatalf("anonymous discovery parse failed: %v", err)
	}
	if anonLoginBounces.Load() != 0 || anonDiscoveryHits.Load() != 1 {
		t.Fatalf("expected direct Android UA hit without Desktop /login bounce, got bounces=%d hits=%d",
			anonLoginBounces.Load(), anonDiscoveryHits.Load())
	}
	anonStatus := resAnon.Media.Extra["comment_status"].(CommentStatus)
	if !anonStatus.Loaded || !anonStatus.HasMore || anonStatus.PictureCount != 0 || anonStatus.Source != "ssr_initial_state" {
		t.Fatalf("unexpected anonymous H5 comment_status: %+v", anonStatus)
	}

	// 2. Logged-in Web Cookie + `include_comments=1` on `xhslink.com` promotes to PC Web `/explore/` and extracts
	// comment Live Photos (`EF4`/`EF5` streams) + comment videos without polluting top-level `data.images`/`data.live_photo`.
	resLoggedIn, err := p.Parse(ctx, &registry.ParseRequest{
		RawText: "10张极品古风live实况图素材｜拿图留痕 https://xhslink.com/o/1yX7SICjLDw",
		Cookie:  "web_session=valid_web_login; a1=web_a1",
		Params:  map[string]string{"include_comments": "1"},
	})
	if err != nil {
		t.Fatalf("logged-in parse failed: %v", err)
	}
	if pcExploreHits.Load() != 1 {
		t.Fatalf("expected logged-in comment request to promote to /explore/, got %d", pcExploreHits.Load())
	}
	if len(resLoggedIn.Media.Images) != 1 || len(resLoggedIn.Media.LivePhoto) != 1 {
		t.Fatalf("comment media must never pollute top-level main media, got images=%d live=%d",
			len(resLoggedIn.Media.Images), len(resLoggedIn.Media.LivePhoto))
	}
	pcStatus := resLoggedIn.Media.Extra["comment_status"].(CommentStatus)
	// Hydrated Pinia `expended: true, hasMore: false` must override stale `subCommentHasMore: true`.
	if !pcStatus.Loaded || pcStatus.HasMore || pcStatus.PictureCount != 2 || pcStatus.LivePhotoCount != 2 || pcStatus.VideoCount != 1 {
		t.Fatalf("unexpected logged-in comment_status: %+v", pcStatus)
	}
	items := resLoggedIn.Media.Extra["media_items"].([]UnifiedMediaItem)
	if len(items) != 4 {
		t.Fatalf("expected 4 unified media_items (1 main live_photo + 2 comment_live_photo + 1 comment_video), got %d: %+v", len(items), items)
	}
	if items[1].Kind != "comment_live_photo" || len(items[1].VideoCandidates) != 1 || items[1].VideoCandidates[0].Codec != "h264" {
		t.Fatalf("expected EF4 comment_live_photo with h264 video candidate, got %+v", items[1])
	}
	// Untrusted backup URL (`https://evil.example.com/untrusted.mp4`) must be stripped!
	if !slices.Equal(items[1].VideoCandidates[0].BackupURLs, []string{"https://sns-bak-v1.xhscdn.com/stream/cmt_live_1_ef4.mp4"}) {
		t.Fatalf("untrusted comment video backup URL was not stripped: %+v", items[1].VideoCandidates[0].BackupURLs)
	}
	if items[2].Kind != "comment_live_photo" || len(items[2].VideoCandidates) != 1 || items[2].VideoCandidates[0].Codec != "h265" {
		t.Fatalf("expected EF5 videoInfo comment_live_photo with h265 candidate, got %+v", items[2])
	}
	if items[3].Kind != "comment_video" || len(items[3].VideoCandidates) != 1 {
		t.Fatalf("expected standalone comment_video at items[3], got %+v", items[3])
	}

	// 3. Multi-page snake_case `/api/sns/web/v2/comment/page` + `/sub/page` envelopes via `comments_data` parameter.
	multiPageComments := `[
		{
			"code": 0,
			"success": true,
			"data": {
				"has_more": true,
				"comments": [
					{
						"comment_id": "api_c1",
						"content": "第1页静态图评论",
						"user_info": {"user_id": "u_api_1", "nickname": "分页用户1"},
						"sub_comment_has_more": true,
						"pictures": [
							{"file_id": "notes_pre_post/api_static_1", "url_pre": "https://ci.xiaohongshu.com/notes_pre_post/api_static_1?imageView2/2/w/540/format/jpg", "width": 1080, "height": 1080}
						]
					}
				]
			}
		},
		{
			"code": 0,
			"success": true,
			"data": {
				"has_more": false,
				"comments": [
					{
						"comment_id": "api_c2",
						"content": "第2页独立live_photo字段评论",
						"user_info": {"user_id": "u_api_2", "nickname": "分页用户2"},
						"live_photo": {
							"image": {"url_default": "https://ci.xiaohongshu.com/notes_pre_post/api_lp_img_2", "file_id": "notes_pre_post/api_lp_img_2", "width": 1080, "height": 1440},
							"video": {"master_url": "https://sns-video-bd.xhscdn.com/stream/api_lp_vid_2.mov"}
						}
					}
				]
			}
		},
		{
			"code": 0,
			"success": true,
			"root_comment_id": "api_c1",
			"data": {
				"has_more": false,
				"comments": [
					{
						"comment_id": "api_sub_1",
						"content": "展开后的子评论实况图",
						"user_info": {"user_id": "u_api_3", "nickname": "子评论实况"},
						"pictures": [
							{
								"file_id": "notes_pre_post/api_sub_lp_3",
								"width": 1080,
								"height": 1440,
								"live_photo": {"h264": [{"master_url": "https://sns-video-v6.xhscdn.com/stream/api_sub_lp_3.mp4", "duration": 1500}]}
							}
						]
					}
				]
			}
		}
	]`
	resMulti, err := p.Parse(ctx, &registry.ParseRequest{
		URL:    "https://www.xiaohongshu.com/discovery/item/" + noteID + "?xsec_token=tok_live_10&xsec_source=app_share&author_share=1",
		Params: map[string]string{"comments_data": multiPageComments},
	})
	if err != nil {
		t.Fatalf("multi-page comments_data parse failed: %v", err)
	}
	mpStatus := resMulti.Media.Extra["comment_status"].(CommentStatus)
	if mpStatus.Source != "comments_data" || !mpStatus.Loaded || mpStatus.HasMore || mpStatus.PictureCount != 3 || mpStatus.LivePhotoCount != 2 {
		t.Fatalf("unexpected multi-page comments_data status: %+v", mpStatus)
	}
	mpItems := resMulti.Media.Extra["media_items"].([]UnifiedMediaItem)
	if len(mpItems) != 4 || mpItems[1].Kind != "comment_image" || mpItems[2].Kind != "comment_live_photo" || mpItems[3].Kind != "comment_live_photo" {
		t.Fatalf("unexpected multi-page media_items: %+v", mpItems)
	}
	if mpItems[2].VideoCandidates[0].Format != "mov" {
		t.Fatalf("expected .mov format preserved on comment_live_photo, got %+v", mpItems[2].VideoCandidates[0])
	}
	// Verify standalone `/sub/page` envelope (`api_sub_1` with `root_comment_id: "api_c1"`) attached under
	// `api_c1.SubComments` instead of being flattened as an L1 comment (#52 #4.1).
	// Note: H5 SSR's `c_h5_text_only` is also retained at the end as a non-duplicate L1 comment.
	mpComments, ok := resMulti.Media.Extra["comments"].([]CommentItem)
	if !ok || len(mpComments) != 3 {
		t.Fatalf("expected 3 L1 comments (api_c1, api_c2, c_h5_text_only) with api_sub_1 nested under api_c1, got %+v", resMulti.Media.Extra["comments"])
	}
	if mpComments[0].CommentID != "api_c1" || len(mpComments[0].SubComments) != 1 ||
		mpComments[0].SubComments[0].CommentID != "api_sub_1" || mpComments[0].SubComments[0].ReplyToID != "api_c1" {
		t.Fatalf("expected api_sub_1 nested under api_c1.SubComments, got %+v", mpComments[0])
	}
	if mpComments[1].CommentID != "api_c2" || len(mpComments[1].SubComments) != 0 || mpComments[2].CommentID != "c_h5_text_only" {
		t.Fatalf("expected api_c2 and c_h5_text_only as remaining L1 comments, got %+v", mpComments)
	}
}

func TestCopywritingExtractionAndPureTextNote(t *testing.T) {
	const noteID = "6b24b905000000000f02abc1"
	initialState := `{
		"note": {
			"noteDetailMap": {
				"` + noteID + `": {
					"note": {
						"noteId": "` + noteID + `",
						"type": "normal",
						"title": "蹲一个江浙沪嫡长子boyfriend",
						"desc": "第一行正文\n第二行 @小洲大王[用户]# 测试\n#剑网3[话题]# #抽象[话题]#",
						"user": {"userId": "5c263b4900000000060042a5", "nickname": "小洲大王"},
						"tagList": [{"name": "剑网3"}],
						"imageList": []
					}
				}
			}
		}
	}`

	p := New(nil)
	res, err := p.Parse(context.Background(), &registry.ParseRequest{
		URL:    "https://www.xiaohongshu.com/explore/" + noteID,
		Params: map[string]string{"initial_state": initialState},
	})
	if err != nil {
		t.Fatalf("pure-text note parse failed: %v", err)
	}
	cw, ok := res.Media.Extra["copywriting"].(*CopywritingInfo)
	if !ok || cw == nil {
		t.Fatalf("missing copywriting in Extra: %+v", res.Media.Extra)
	}
	if cw.Desc != "第一行正文\n第二行 @小洲大王 测试\n#剑网3 #抽象" {
		t.Fatalf("unexpected cleaned desc: %q", cw.Desc)
	}
	if cw.PlainDesc != "第一行正文\n第二行 @小洲大王 测试" {
		t.Fatalf("unexpected plain_desc: %q", cw.PlainDesc)
	}
	if !strings.HasPrefix(cw.FullText, "蹲一个江浙沪嫡长子boyfriend\n\n第一行正文") || !strings.HasSuffix(cw.PlainText, "@小洲大王 测试") {
		t.Fatalf("unexpected full_text/plain_text: %+v", cw)
	}
	if cw.RawDesc == "" || !strings.Contains(cw.RawDesc, "[话题]#") {
		t.Fatalf("expected raw_desc preserved when markup was cleaned, got %q", cw.RawDesc)
	}
	if !slices.Equal(cw.Tags, []string{"剑网3", "抽象"}) {
		t.Fatalf("expected merged tags [剑网3 抽象], got %v", cw.Tags)
	}
	if cw.CharCount <= 0 {
		t.Fatalf("expected positive char_count, got %d", cw.CharCount)
	}
}

func TestCommentAvatarAndMobileH5SSRFields(t *testing.T) {
	const noteID = "6adec6ab000000000d03ab64"
	h5HTML := `<script>window.__INITIAL_STATE__ = {
  "noteData": {
    "data": {
      "noteData": {
        "noteId": "` + noteID + `",
        "type": "normal",
        "title": "Mobile H5 SSR 评论字段解析测试",
        "user": {"userId": "u_auth", "nickname": "作者", "image": "http://sns-avatar-qc.xhscdn.com/avatar/author_img.jpg"},
        "imageList": [{"fileId": "notes_pre_post/main_h5_1", "width": 1080, "height": 1440}]
      },
      "commentData": {
        "hasMore": true,
        "comments": [
          {
            "id": "h5_c1",
            "content": "H5 一级评论",
            "likeCount": 0,
            "likeViewCount": "52",
            "time": 1792986722000,
            "user": {"userId": "u1", "nickname": "小红薯A", "image": "http://sns-avatar-qc.xhscdn.com/avatar/u1.jpg"},
            "pictures": [
              {"originUrl": "https://sns-webpic-qc.xhscdn.com/20261026/0123456789abcdef0123456789abcdef/comment/h5_pic_1!nd_dft", "width": 1080, "height": 1440}
            ],
            "subComments": [
              {
                "id": "h5_sub1",
                "content": "H5 二级评论",
                "likeCount": 0,
                "likeViewCount": "1.2万",
                "time": "2026-10-26 11:52:02",
                "user": {"userId": "u2", "nickname": "小红薯B", "image": "https://sns-avatar-qc.xhscdn.com/avatar/u2.jpg"}
              },
              {
                "id": "h5_sub2",
                "content": "非法头像协议过滤",
                "likeCount": 0,
                "likeViewCount": "赞",
                "time": "昨天 12:30",
                "user": {"userId": "u3", "nickname": "小红薯C", "image": "javascript://sns-avatar-qc.xhscdn.com/xss"}
              }
            ]
          }
        ]
      }
    }
  }
};</script>`

	p := New(nil)
	res, err := p.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.xiaohongshu.com/discovery/item/" + noteID,
		Params: map[string]string{
			"initial_state":    h5HTML,
			"include_comments": "1",
		},
	})
	if err != nil {
		t.Fatalf("Parse H5 initial_state failed: %v", err)
	}
	if res.Media.Author.Avatar != "https://sns-avatar-qc.xhscdn.com/avatar/author_img.jpg" {
		t.Fatalf("expected author user.image resolved as HTTPS avatar, got %q", res.Media.Author.Avatar)
	}

	cmts, ok := res.Media.Extra["comments"].([]CommentItem)
	if !ok || len(cmts) != 1 || len(cmts[0].SubComments) != 2 {
		t.Fatalf("expected 1 L1 + 2 L2 comments, got %+v", res.Media.Extra["comments"])
	}
	c1 := cmts[0]
	if c1.Avatar != "https://sns-avatar-qc.xhscdn.com/avatar/u1.jpg" {
		t.Fatalf("expected L1 user.image upgraded to https://, got %q", c1.Avatar)
	}
	if c1.LikeCount != 52 {
		t.Fatalf("expected L1 likeViewCount fallback=52 when likeCount==0, got %d", c1.LikeCount)
	}
	if c1.CreateTime != 1792986722 || c1.PublishTime == "" {
		t.Fatalf("expected L1 time parsed from ms timestamp, got ts=%d pub=%q", c1.CreateTime, c1.PublishTime)
	}
	if len(c1.MediaIDs) != 1 {
		t.Fatalf("expected pictures[].originUrl extracted and linked on L1, got media_ids=%v", c1.MediaIDs)
	}

	sub1 := c1.SubComments[0]
	if sub1.Avatar != "https://sns-avatar-qc.xhscdn.com/avatar/u2.jpg" {
		t.Fatalf("expected L2 user.image avatar, got %q", sub1.Avatar)
	}
	if sub1.LikeCount != 12000 {
		t.Fatalf("expected L2 likeViewCount '1.2万' -> 12000, got %d", sub1.LikeCount)
	}
	if sub1.CreateTime != 1792986722 || sub1.PublishTime != "2026-10-26 11:52:02" {
		t.Fatalf("expected L2 datetime string parsed, got ts=%d pub=%q", sub1.CreateTime, sub1.PublishTime)
	}

	sub2 := c1.SubComments[1]
	if sub2.Avatar != "" {
		t.Fatalf("expected javascript:// avatar rejected, got %q", sub2.Avatar)
	}
	if sub2.LikeCount != 0 || sub2.PublishTime != "昨天 12:30" {
		t.Fatalf("expected placeholder like=0 & relative time preserved, got like=%d pub=%q", sub2.LikeCount, sub2.PublishTime)
	}

	items := res.Media.Extra["media_items"].([]UnifiedMediaItem)
	if len(items) != 2 || items[1].Kind != "comment_image" || items[1].OriginalURL != "https://sns-img-bd.xhscdn.com/comment/h5_pic_1" {
		t.Fatalf("expected pictures[].originUrl lossless token extracted, got %+v", items)
	}
}

func TestLoggedInMobileH5HydrationAndWEB_LIVEPHOTO_19Consistency(t *testing.T) {
	const noteID = "6adec6ab000000000d03ab64"

	// PC /explore/ strips Live Photo stream technical metadata & streamDesc and leaves comments empty shell.
	pcHTML := `<script>window.__INITIAL_STATE__ = {
  "note": {
    "noteDetailMap": {
      "` + noteID + `": {
        "note": {
          "noteId": "` + noteID + `",
          "type": "normal",
          "title": "海边餐厅实况",
          "user": {"userId": "u_auth", "nickname": "博主"},
          "imageList": [{
            "fileId": "notes_pre_post/live_slot_0",
            "width": 1080,
            "height": 1440,
            "livePhoto": true,
            "stream": {"h264": [{"masterUrl": "https://sns-video-v6.xhscdn.com/stream/1/10/19/01e9abc_19.mp4"}]}
          }]
        },
        "comments": {"list": [], "hasMore": true, "firstRequestFinish": false}
      }
    }
  }
};</script>`

	// Mobile H5 /discovery/item/ returns full Live Photo metadata AND first-page SSR comments.
	h5HTML := `<script>window.__INITIAL_STATE__ = {
  "noteData": {
    "data": {
      "noteData": {
        "noteId": "` + noteID + `",
        "type": "normal",
        "title": "海边餐厅实况",
        "user": {"userId": "u_auth", "nickname": "博主"},
        "imageList": [{
          "fileId": "notes_pre_post/live_slot_0",
          "width": 1080,
          "height": 1440,
          "livePhoto": true,
          "stream": {
            "h264": [{
              "masterUrl": "https://sns-video-v6.xhscdn.com/stream/1/10/19/01e9abc_19.mp4",
              "backupUrls": ["https://sns-bak-v1.xhscdn.com/stream/1/10/19/01e9abc_19.mp4"],
              "width": 1080,
              "height": 1440,
              "avgBitrate": 2165672,
              "size": 595560,
              "duration": 2200,
              "fps": 30,
              "rotate": 0,
              "audioChannels": 0,
              "streamType": 19,
              "streamDesc": "WEB_LIVEPHOTO_19"
            }]
          }
        }]
      },
      "commentData": {
        "hasMore": true,
        "comments": [{
          "id": "h5_ssr_c1",
          "content": "H5 兜底首屏评论",
          "likeCount": 0,
          "likeViewCount": "24",
          "time": 1792986722000,
          "user": {"userId": "u_c1", "nickname": "游客评论", "image": "https://sns-avatar-qc.xhscdn.com/avatar/c1.jpg"}
        }]
      }
    }
  }
};</script>`

	var h5Hits atomic.Int32
	var return404ForH5 atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/explore/" + noteID:
			_, _ = w.Write([]byte(pcHTML))
		case "/discovery/item/" + noteID:
			if return404ForH5.Load() {
				http.NotFound(w, r)
				return
			}
			// Verify Desktop UA gets PC HTML, Android UA gets Mobile H5 HTML
			if !strings.Contains(strings.ToLower(r.Header.Get("User-Agent")), "android") {
				_, _ = w.Write([]byte(pcHTML))
				return
			}
			h5Hits.Add(1)
			if r.URL.Query().Get("xsec_token") != "tok_h5_hyd" || r.URL.Query().Get("xsec_source") != "app_share" {
				t.Errorf("expected xsec pair preserved on H5 hydration, got query=%q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(h5HTML))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpxtest.NewHostRewriteClient(srv))
	ctx := context.Background()

	t.Run("logged-in comment_all=0 hydrates full Live Photo metadata and H5 first-page SSR comments", func(t *testing.T) {
		h5Hits.Store(0)
		return404ForH5.Store(false)
		res, err := p.Parse(ctx, &registry.ParseRequest{
			URL:    "https://www.xiaohongshu.com/discovery/item/" + noteID + "?xsec_token=tok_h5_hyd&xsec_source=app_share",
			Cookie: "web_session=040069auth_tok; a1=a1_val",
			Params: map[string]string{
				"include_comments": "1",
				"comment_all":      "0",
			},
		})
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if h5Hits.Load() != 1 {
			t.Fatalf("expected 1 H5 hydration fetch, got %d", h5Hits.Load())
		}
		if wmOnly, _ := res.Media.Extra["has_watermarked_fallback_only"].(bool); !wmOnly {
			t.Fatalf("expected has_watermarked_fallback_only=true")
		}
		items := res.Media.Extra["media_items"].([]UnifiedMediaItem)
		vc := items[0].VideoCandidates[0]
		if vc.Width != 1080 || vc.Height != 1440 || vc.BitRate != 2165672 || vc.Size != 595560 ||
			vc.DurationMS != 2200 || vc.FPS != 30 || vc.StreamType != 19 || vc.StreamDesc != "WEB_LIVEPHOTO_19" ||
			!vc.Watermarked || vc.AudioChannels == nil || *vc.AudioChannels != 0 {
			t.Fatalf("Live Photo metadata not hydrated cleanly from H5: %+v", vc)
		}
		st := res.Media.Extra["comment_status"].(CommentStatus)
		if !st.Loaded || st.Source != "ssr_initial_state" || st.CommentCount != 1 {
			t.Fatalf("expected H5 SSR comments preserved on comment_all=0, got %+v", st)
		}
		cmts := res.Media.Extra["comments"].([]CommentItem)
		if len(cmts) != 1 || cmts[0].CommentID != "h5_ssr_c1" || cmts[0].LikeCount != 24 || cmts[0].Avatar == "" {
			t.Fatalf("unexpected H5 hydrated comments: %+v", cmts)
		}
	})

	t.Run("offline /explore/-only mock returning 404 on /discovery/item/ still succeeds and classifies _19.mp4 watermark", func(t *testing.T) {
		return404ForH5.Store(true)
		res, err := p.Parse(ctx, &registry.ParseRequest{
			URL:    "https://www.xiaohongshu.com/explore/" + noteID + "?xsec_token=tok_h5_hyd&xsec_source=app_share",
			Cookie: "web_session=040069auth_tok; a1=a1_val",
		})
		if err != nil {
			t.Fatalf("Parse must gracefully ignore 404 on H5 hydration: %v", err)
		}
		items := res.Media.Extra["media_items"].([]UnifiedMediaItem)
		if !items[0].VideoCandidates[0].Watermarked {
			t.Fatalf("expected _19.mp4 path suffix classified as Watermarked=true even without H5 hydration")
		}
		if wmOnly, _ := res.Media.Extra["has_watermarked_fallback_only"].(bool); !wmOnly {
			t.Fatalf("expected has_watermarked_fallback_only=true for _19.mp4")
		}
		if !isWatermarkedStream(19, "", "https://sns-video-v6.xhscdn.com/stream/plain.mp4") {
			t.Fatalf("expected streamType==19 classified as watermarked")
		}
	})
}

func TestCommentTreeSubPageMultiPage200CapSchemeAndMergingEdgeCases(t *testing.T) {
	const noteID = "66cc112233445566778899aa"

	t.Run("multi-page /sub/page clears has_more and nests under parent; stale SSR never flips HasMore back", func(t *testing.T) {
		ssrComments := json.RawMessage(`{
			"hasMore": true,
			"list": [
				{
					"id": "root_1",
					"content": "SSR旧节点",
					"subCommentHasMore": true,
					"subCommentCount": 2,
					"subComments": []
				}
			]
		}`)
		extraPages := json.RawMessage(`[
			{
				"code": 0,
				"success": true,
				"data": {
					"has_more": false,
					"comments": [
						{
							"comment_id": "root_1",
							"content": "完整一级评论",
							"sub_comment_has_more": true,
							"sub_comment_count": 2
						}
					]
				}
			},
			{
				"code": 0,
				"success": true,
				"root_comment_id": "root_1",
				"data": {
					"has_more": true,
					"comments": [{"comment_id": "sub_1", "content": "子回复第1页"}]
				}
			},
			{
				"code": 0,
				"success": true,
				"root_comment_id": "root_1",
				"data": {
					"has_more": false,
					"comments": [{"comment_id": "sub_2", "content": "子回复第2页完结"}]
				}
			}
		]`)
		_, records, st := extractCommentMediaAndRecords(ssrComments, noteID, 0, parseOptions{
			includeComments:   true,
			extraCommentsJSON: extraPages,
		})
		if !st.Loaded || st.HasMore || st.CommentCount != 3 {
			t.Fatalf("expected HasMore=false after sub/page page2 completed and stale SSR ignored, got %+v", st)
		}
		if len(records) != 1 || records[0].CommentID != "root_1" || len(records[0].SubComments) != 2 {
			t.Fatalf("expected 1 L1 root with 2 nested sub_comments, got %+v", records)
		}
	})

	t.Run("non-zero code and success:false rejected in decodeCommentsPayload", func(t *testing.T) {
		for _, tc := range []struct {
			raw        string
			wantReason string
		}{
			{`{"code":-100,"success":false,"data":{"comments":[]}}`, "login_required"},
			{`{"code":300012,"success":false,"msg":"network restricted"}`, "network_restricted"},
			{`{"code":461,"success":false}`, "captcha_required"},
			{`{"code":0,"success":false,"data":{"comments":[]}}`, "invalid_response"},
		} {
			b := decodeCommentsPayload(json.RawMessage(tc.raw))
			if b.loaded || !b.hasMore || b.errorReason != tc.wantReason {
				t.Fatalf("payload %s: got loaded=%v hasMore=%v reason=%q, want false/true/%q",
					tc.raw, b.loaded, b.hasMore, b.errorReason, tc.wantReason)
			}
		}
	})

	t.Run("200-cap sets HasMore=true while still linking duplicate MediaIDs", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(`{"hasMore":false,"list":[`)
		for i := 0; i < 205; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`{"id":"c_`)
			sb.WriteString(strings.Repeat("0", 0))
			sb.WriteString(url.PathEscape(string(rune('a'+i%26))))
			sb.WriteString(`_`)
			sb.WriteString(string(rune('0' + (i/100)%10)))
			sb.WriteString(string(rune('0' + (i/10)%10)))
			sb.WriteString(string(rune('0' + i%10)))
			sb.WriteString(`","content":"img","pictures":[{"fileId":"notes_pre_post/cap_pic_`)
			sb.WriteString(string(rune('0' + (i/100)%10)))
			sb.WriteString(string(rune('0' + (i/10)%10)))
			sb.WriteString(string(rune('0' + i%10)))
			sb.WriteString(`","width":400,"height":400}]}`)
		}
		// 206th comment reuses picture 000 after cap reached -> must still link MediaIDs[0]!
		sb.WriteString(`,{"id":"c_dup_after_cap","content":"dup","pictures":[{"fileId":"notes_pre_post/cap_pic_000","width":400,"height":400}]}`)
		sb.WriteString(`]}`)

		items, records, st := extractCommentMediaAndRecords(json.RawMessage(sb.String()), noteID, 0, parseOptions{includeComments: true})
		if len(items) != maxCommentPictureItem {
			t.Fatalf("expected hard cap %d media items, got %d", maxCommentPictureItem, len(items))
		}
		if !st.HasMore {
			t.Fatalf("expected status.HasMore=true when 200-cap drops additional comment media, got %+v", st)
		}
		lastRec := records[len(records)-1]
		if lastRec.CommentID != "c_dup_after_cap" || len(lastRec.MediaIDs) != 1 || lastRec.MediaIDs[0] != items[0].ID {
			t.Fatalf("expected post-cap duplicate comment to still link existing MediaID %q, got %+v", items[0].ID, lastRec)
		}
	})

	t.Run("non-HTTP scheme rejected in isTrustedCommentImageURL and extractTokenFromImageURL", func(t *testing.T) {
		for _, evil := range []string{
			"javascript://sns-img-bd.xhscdn.com/?%0aalert(1)",
			"javascript://sns-img-bd.xhscdn.com/notes_pre_post/xss_tok",
			"file://sns-img-bd.xhscdn.com/notes_pre_post/etc_passwd",
			"data://sns-img-bd.xhscdn.com/notes_pre_post/payload",
		} {
			if isTrustedCommentImageURL(evil) {
				t.Fatalf("SECURITY VIOLATION: isTrustedCommentImageURL accepted %q", evil)
			}
			if tok := extractTokenFromImageURL(evil); tok != "" {
				t.Fatalf("SECURITY VIOLATION: extractTokenFromImageURL accepted %q -> %q", evil, tok)
			}
		}

		evilPayload := json.RawMessage(`{"hasMore":false,"list":[{"id":"c_xss","content":"xss","pictures":[{"urlDefault":"javascript://sns-img-bd.xhscdn.com/?%0aalert(1)"},{"urlDefault":"file://sns-img-bd.xhscdn.com/notes_pre_post/secret"}]}]}`)
		items, _, _ := extractCommentMediaAndRecords(evilPayload, noteID, 0, parseOptions{includeComments: true})
		if len(items) != 0 {
			t.Fatalf("SECURITY VIOLATION: non-HTTP comment images leaked into media_items: %+v", items)
		}
	})

	t.Run("EF4/EF5 pure video note hasNoteContent and 0x0 comment_live_photo stream dimension fallback", func(t *testing.T) {
		efNote := &xhsNote{
			NoteID: noteID,
			Type:   "video",
			Video: &xhsVideo{
				Stream: &xhsStreamMap{
					EF4: []xhsStreamItem{{MasterURL: "https://sns-video-v6.xhscdn.com/ef4_only.mp4", Width: 720, Height: 1280}},
				},
			},
		}
		if !hasNoteContent(efNote) {
			t.Fatalf("expected pure EF4 video note recognized by hasNoteContent via s.hasAny()")
		}

		lpPayload := json.RawMessage(`{
			"hasMore": false,
			"list": [
				{
					"id": "c_lp_dims",
					"content": "0x0 live photos",
					"pictures": [{
						"fileId": "notes_pre_post/lp_zero_dim_1",
						"width": 0,
						"height": 0,
						"livePhoto": true,
						"stream": {"h264": [{"masterUrl": "https://sns-video-v6.xhscdn.com/stream/lp1.mp4", "width": 1080, "height": 1440}]}
					}],
					"live_photo": {
						"image": {"file_id": "notes_pre_post/lp_zero_dim_2", "width": 0, "height": 0},
						"stream": {"h264": [{"masterUrl": "https://sns-video-v6.xhscdn.com/stream/lp2.mp4", "width": 720, "height": 960}]}
					}
				}
			]
		}`)
		items, _, _ := extractCommentMediaAndRecords(lpPayload, noteID, 0, parseOptions{includeComments: true})
		if len(items) != 2 || items[0].Width != 1080 || items[0].Height != 1440 || items[1].Width != 720 || items[1].Height != 960 {
			t.Fatalf("expected 0x0 comment_live_photo to fall back to liveStreams[0] dimensions, got %+v", items)
		}
	})
}

func TestDecodeJSStringLiteralSurrogatePairsAndHexEscape(t *testing.T) {
	// Single-escaped UTF-16 surrogate pairs (\uD83D\uDE00 -> 😀, \uD83C\uDF89 -> 🎉) and high-latin \xA0 (NBSP).
	rawHTML := `<script>window.__INITIAL_STATE__ = JSON.parse("{\"note\":{\"noteDetailMap\":{\"66112233445566778899aabb\":{\"note\":{\"noteId\":\"66112233445566778899aabb\",\"type\":\"normal\",\"title\":\"Emoji \uD83D\uDE00\uD83C\uDF89 NBSP\xA0end\",\"desc\":\"lone \uD83D\u0041 ok\",\"user\":{\"userId\":\"u1\"},\"imageList\":[{\"fileId\":\"notes_pre_post/emoji_1\"}]}}}}}")</script>`
	sanitized, ok := extractStateJSONFromHTML(rawHTML)
	if !ok {
		t.Fatalf("extractStateJSONFromHTML failed")
	}
	note, _, _ := locateNoteAndComments(sanitized, "66112233445566778899aabb")
	if note == nil {
		t.Fatalf("locateNoteAndComments returned nil for JSON.parse surrogate payload: %s", sanitized)
	}
	wantTitle := "Emoji 😀🎉 NBSP\u00a0end"
	if note.Title.String() != wantTitle {
		t.Fatalf("decoded title = %q, want %q", note.Title.String(), wantTitle)
	}
	if !strings.Contains(note.Desc.String(), "A ok") {
		t.Fatalf("lone surrogate must not consume following \\u0041: desc=%q", note.Desc.String())
	}
}
