package douyin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

func newMockParser(t *testing.T, handler http.HandlerFunc) (*Parser, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return New(httpxtest.NewHostRewriteClient(srv)), srv
}

func TestParseVideo_ShortLinkAndOriginal302(t *testing.T) {
	const awemeID = "7350000000000000001"
	const vid = "v0200fg10000cabcde12345"

	parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case origHost == "v.douyin.com" && r.URL.Path == "/iYabc_1-2/":
			w.Header().Set("Location", "https://www.douyin.com/video/"+awemeID+"?previous_page=app_code_link")
			w.WriteHeader(http.StatusFound)

		case origHost == "api.amemv.com" && r.URL.Path == "/aweme/v1/aweme/detail/":
			if got := r.URL.Query().Get("aweme_id"); got != awemeID {
				t.Errorf("unexpected aweme_id query: %s", got)
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": "7350000000000000001",
					"desc": "测试原画视频 #抖音",
					"create_time": 1735660800,
					"is_top": 1,
					"author": {
						"uid": "998877665544",
						"nickname": "测试作者",
						"avatar_thumb": {
							"url_list": ["http://p3-sign.douyinpic.com/avatar.jpeg"]
						}
					},
					"music": {
						"title": "原生背景音乐",
						"author": "音乐人",
						"play_url": {"url_list": ["http://sf3-cdn-tos.douyinstatic.com/obj/music.mp3"]},
						"cover_thumb": {"url_list": ["http://p3-sign.douyinpic.com/music_cover.jpeg"]}
					},
					"statistics": {
						"play_count": 50000,
						"digg_count": 1234,
						"comment_count": 56,
						"collect_count": 78,
						"share_count": 90
					},
					"video": {
						"duration": 15230,
						"width": 1080,
						"height": 1920,
						"origin_cover": {"url_list": ["http://p3-sign.douyinpic.com/origin_cover.jpeg"]},
						"play_addr": {
							"uri": "v0200fg10000cabcde12345",
							"url_list": ["https://aweme.snssdk.com/aweme/v1/playwm/?video_id=v0200fg10000cabcde12345"]
						},
						"bit_rate": [
							{
								"gear_name": "normal_720_0",
								"bit_rate": 1200000,
								"is_h265": 0,
								"format": "mp4",
								"play_addr": {
									"width": 720,
									"height": 1280,
									"data_size": 5242880,
									"url_list": ["http://v26-web.douyinvod.com/720p/video.mp4?sign=BBB&ts=1"]
								}
							},
							{
								"gear_name": "normal_1080_0",
								"bit_rate": 2500000,
								"is_bytevc1": 1,
								"format": "mp4",
								"play_addr": {
									"width": 1080,
									"height": 1920,
									"data_size": 8388608,
									"url_list": ["http://v3-web.douyinvod.com/1080p/video.mp4?sign=AAA&ts=1"]
								}
							}
						]
					}
				}
			}`))

		case origHost == "aweme.snssdk.com" && r.URL.Path == "/aweme/v1/play/":
			if r.URL.Query().Get("video_id") != vid {
				t.Errorf("unexpected video_id: %s", r.URL.Query().Get("video_id"))
			}
			w.Header().Set("Location", "http://v3-default.douyinvod.com/orig/master.mp4?z_sig=Z1&a_sig=A2#frag")
			w.WriteHeader(http.StatusFound)

		case origHost == "v3-default.douyinvod.com" && r.Method == http.MethodHead:
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", "10485760")
			w.WriteHeader(http.StatusOK)

		default:
			t.Fatalf("unexpected request: %s %s (origHost=%s)", r.Method, r.URL.String(), origHost)
		}
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "7.79 复制打开抖音，看看【测试原画视频】 https://v.douyin.com/iYabc_1-2/，。",
	})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	m := res.Media
	if m == nil {
		t.Fatal("expected non-nil MediaData")
	}
	if m.Type != contract.MediaTypeVideo {
		t.Fatalf("expected type=video, got %q", m.Type)
	}
	if m.Quality != "original" {
		t.Errorf("expected quality=original, got %q", m.Quality)
	}
	wantURL := "https://v3-default.douyinvod.com/orig/master.mp4?z_sig=Z1&a_sig=A2&mime_type=video_mp4#frag"
	if m.URL != wantURL {
		t.Errorf("URL mismatch:\ngot:  %s\nwant: %s", m.URL, wantURL)
	}
	if m.Size != 10485760 || m.SizeLabel != "10.00MB" {
		t.Errorf("unexpected size=%d label=%q", m.Size, m.SizeLabel)
	}
	if m.Duration == nil || *m.Duration != 15.23 {
		t.Errorf("unexpected duration: %v", m.Duration)
	}
	if m.CreateTime != 1735660800 || m.PublishTime != "2025-01-01 00:00:00" {
		t.Errorf("unexpected time: %d / %q", m.CreateTime, m.PublishTime)
	}
	if m.Author.Name != "测试作者" || m.Author.ID != "998877665544" || m.Author.Avatar != "https://p3-sign.douyinpic.com/avatar.jpeg" {
		t.Errorf("unexpected author: %+v", m.Author)
	}
	if len(m.VideoBackup) != 2 {
		t.Fatalf("expected 2 structured video_backup items, got %d", len(m.VideoBackup))
	}
	if m.VideoBackup[0].Quality != "1080p" || m.VideoBackup[0].Codec != "h265" || m.VideoBackup[0].QualityType != contract.QualityType1080P {
		t.Errorf("unexpected backup[0]: %+v", m.VideoBackup[0])
	}
	if !strings.Contains(m.VideoBackup[1].URL, "v26-luna.douyinvod.com") || m.VideoBackup[1].QualityType != contract.QualityType720P {
		t.Errorf("unexpected backup[1] (v26 host rewrite): %+v", m.VideoBackup[1])
	}
	if m.Extra["aweme_id"] != awemeID || m.Extra["video_id"] != vid {
		t.Errorf("unexpected extra: %+v", m.Extra)
	}
}

func TestParseVideo_Original302FailureFallsBackToBestBitRate(t *testing.T) {
	// Verifies fix for legacy PHP/Workers bug where failed 302 probe falsely marked quality="original"
	// and overwrote valid bit_rate CDN stream with unverified play endpoint URL.
	const awemeID = "7350000000000000002"

	parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case origHost == "api.amemv.com":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": "7350000000000000002",
					"desc": "无302回退测试",
					"video": {
						"duration": 8000,
						"play_addr": {"uri": "vid_no_302"},
						"bit_rate": [
							{
								"gear_name": "normal_1080_0",
								"bit_rate": 2400000,
								"play_addr": {
									"width": 1080,
									"height": 1920,
									"data_size": 4194304,
									"url_list": ["https://v3-web.douyinvod.com/1080p/real_cdn.mp4?token=1"]
								}
							}
						]
					}
				}
			}`))
		case origHost == "aweme.snssdk.com":
			// Simulate 403 / non-302 from original play endpoint.
			w.WriteHeader(http.StatusForbidden)
		default:
			t.Fatalf("unexpected request: %s %s", origHost, r.URL.Path)
		}
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.douyin.com/video/" + awemeID,
	})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if res.Media.Quality != "1080p" {
		t.Errorf("expected quality=1080p (not falsely original), got %q", res.Media.Quality)
	}
	if !strings.HasPrefix(res.Media.URL, "https://v3-web.douyinvod.com/1080p/real_cdn.mp4") {
		t.Errorf("expected bit_rate CDN URL, got %q", res.Media.URL)
	}
	if res.Media.Size != 4194304 || res.Media.SizeLabel != "4.00MB" {
		t.Errorf("expected reused data_size 4194304 / 4.00MB, got %d / %q", res.Media.Size, res.Media.SizeLabel)
	}
}

func TestParseImageGallery_And_LivePhoto(t *testing.T) {
	const galleryID = "7350000000000000003"
	const liveID = "7350000000000000004"

	parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case origHost == "api.amemv.com":
			id := r.URL.Query().Get("aweme_id")
			w.Header().Set("Content-Type", "application/json")
			if id == galleryID {
				// Includes video.duration (BGM duration on gallery) to ensure Normalize clears duration to null.
				_, _ = w.Write([]byte(`{
					"status_code": 0,
					"aweme_detail": {
						"aweme_id": "7350000000000000003",
						"desc": "测试图集",
						"video": {"duration": 18000},
						"images": [
							{"url_list": ["http://p3-sign.douyinpic.com/img1.webp"]},
							{"url_list": ["http://p3-sign.douyinpic.com/img2.webp"]}
						]
					}
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": "7350000000000000004",
					"desc": "测试实况LivePhoto",
					"images": [
						{
							"url_list": ["https://p3-sign.douyinpic.com/live1.jpg"],
							"video": {
								"play_addr": {
									"uri": "live_vid_1",
									"url_list": ["http://v3-web.douyinvod.com/playwm/live1_fallback.mp4"]
								}
							}
						},
						{
							"url_list": ["https://p3-sign.douyinpic.com/live2.jpg"],
							"video": {
								"play_addr": {
									"uri": "live_vid_2",
									"url_list": ["http://v26-web.douyinvod.com/playwm/live2_fallback.mp4"]
								}
							}
						}
					]
				}
			}`))

		case origHost == "aweme.snssdk.com":
			vid := r.URL.Query().Get("video_id")
			if vid == "live_vid_1" {
				w.Header().Set("Location", "https://v3-default.douyinvod.com/orig/live1.mp4")
				w.WriteHeader(http.StatusFound)
				return
			}
			// live_vid_2 fails 302 and should fall back cleanly to v26-luna rewritten fallbackUrl.
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// 1. Image gallery verification
	imgRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.douyin.com/note/" + galleryID,
	})
	if err != nil {
		t.Fatalf("gallery Parse failed: %v", err)
	}
	if imgRes.Media.Type != contract.MediaTypeImage || len(imgRes.Media.Images) != 2 {
		t.Fatalf("unexpected gallery result: %+v", imgRes.Media)
	}
	rawJSON, err := contract.Marshal(imgRes.ToResponse())
	if err != nil {
		t.Fatalf("marshal gallery response: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(rawJSON, &wire); err != nil {
		t.Fatalf("unmarshal gallery json: %v", err)
	}
	dataMap := wire["data"].(map[string]any)
	if dataMap["url"] != nil || dataMap["duration"] != nil || dataMap["quality"] != "" || dataMap["size"].(float64) != 0 {
		t.Errorf("3.0 image contract violated: url=%v duration=%v quality=%v size=%v",
			dataMap["url"], dataMap["duration"], dataMap["quality"], dataMap["size"])
	}

	// 2. Live Photo verification
	liveRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		ID: liveID,
	})
	if err != nil {
		t.Fatalf("live Parse failed: %v", err)
	}
	if liveRes.Media.Type != contract.MediaTypeLive || len(liveRes.Media.LivePhoto) != 2 {
		t.Fatalf("expected type=live with 2 pairs, got %+v", liveRes.Media)
	}
	if liveRes.Media.LivePhoto[0].Video != "https://v3-default.douyinvod.com/orig/live1.mp4?mime_type=video_mp4" {
		t.Errorf("unexpected live_photo[0].video: %s", liveRes.Media.LivePhoto[0].Video)
	}
	if liveRes.Media.LivePhoto[1].Video != "https://v26-luna.douyinvod.com/play/live2_fallback.mp4?mime_type=video_mp4" {
		t.Errorf("unexpected live_photo[1].video: %s", liveRes.Media.LivePhoto[1].Video)
	}
}

func TestParse_SSRFallbackWhenMobileAPIFails(t *testing.T) {
	const awemeID = "7350000000000000005"

	parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch origHost {
		case "api.amemv.com":
			// Simulate mobile API returning empty aweme_detail.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status_code": 0, "aweme_detail": null}`))

		case "www.iesdouyin.com":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><body><script>
window._ROUTER_DATA = {"loaderData":{"video_(id)/page":{"videoInfoRes":{"item_list":[{"awemeId":"7350000000000000005","desc":"SSR降级成功 {含花括号}","createTime":1735660800,"author":{"nickname":"SSR作者","uniqueId":"ssr_01"},"video":{"duration":10500,"originCover":{"urlList":["https://p3-sign.douyinpic.com/ssr_cover.jpg"]},"bitRateList":[{"gearName":"normal_720_0","bitRate":1500000,"playAddr":[{"src":"https://v3-web.douyinvod.com/ssr/video.mp4","width":720,"height":1280,"dataSize":2097152}]}]}}]}}}};
</script></body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.douyin.com/jingxuan?modal_id=" + awemeID,
	})
	if err != nil {
		t.Fatalf("SSR fallback Parse failed: %v", err)
	}
	if res.Media.Title != "SSR降级成功 {含花括号}" || res.Media.Author.ID != "ssr_01" {
		t.Errorf("unexpected SSR media metadata: %+v", res.Media)
	}
	if res.Media.URL != "https://v3-web.douyinvod.com/ssr/video.mp4?mime_type=video_mp4" {
		t.Errorf("unexpected SSR video url: %s", res.Media.URL)
	}
}

func TestParse_ErrorBoundaries(t *testing.T) {
	parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		if origHost == "v.douyin.com" {
			w.Header().Set("Location", "https://example.org/not-douyin")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	cases := []struct {
		name     string
		req      *registry.ParseRequest
		wantCode int
	}{
		{"nil_req", nil, contract.CodeBadRequest},
		{"no_url_text", &registry.ParseRequest{RawText: "没有任何链接的纯文字"}, contract.CodeBadRequest},
		{"invalid_explicit_id", &registry.ParseRequest{ID: "mix_123"}, contract.CodeBadRequest},
		{"collection_url", &registry.ParseRequest{URL: "https://www.douyin.com/collection/7300000000000000001"}, contract.CodeBadRequest},
		{"redirect_non_douyin", &registry.ParseRequest{URL: "https://v.douyin.com/non_dy/"}, contract.CodeBadRequest},
		{"work_not_found", &registry.ParseRequest{URL: "https://www.douyin.com/video/7350000000000000999"}, contract.CodeNotFound},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parser.Parse(context.Background(), tc.req)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			var appErr *contract.AppError
			if !errors.As(err, &appErr) {
				t.Fatalf("expected *contract.AppError, got %T: %v", err, err)
			}
			if appErr.Code != tc.wantCode {
				t.Errorf("expected code %d, got %d (%s)", tc.wantCode, appErr.Code, appErr.Msg)
			}
			respBytes, _ := contract.Marshal(contract.FromError(err))
			if !strings.Contains(string(respBytes), `"data":[]`) {
				t.Errorf("expected failure response data:[], got %s", string(respBytes))
			}
		})
	}
}

func TestDualAID_PlayCountAndGalleryFallback(t *testing.T) {
	const videoID = "7350000000000000010"
	const galleryID = "7350000000000000011"

	var seenAIDs []string
	parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch origHost {
		case "api.amemv.com":
			id := r.URL.Query().Get("aweme_id")
			aid := r.URL.Query().Get("aid")
			seenAIDs = append(seenAIDs, id+":"+aid)
			w.Header().Set("Content-Type", "application/json")

			if id == videoID {
				// aid=392139 returns video with play_count=98765, share_count=0, and omits collect_count
				_, _ = w.Write([]byte(`{
					"status_code": 0,
					"aweme_detail": {
						"aweme_id": "7350000000000000010",
						"desc": "双AID视频统计测试",
						"statistics": {
							"play_count": 98765,
							"digg_count": 432,
							"share_count": 0
						},
						"video": {
							"duration": 6000,
							"play_addr_h264": {
								"width": 720,
								"height": 1280,
								"url_list": ["https://v3-web.douyinvod.com/h264/v.mp4"]
							}
						}
					}
				}`))
				return
			}

			// Gallery item: 392139 returns images stub + play_count, triggering automatic fallback to 6383
			if aid == "392139" {
				_, _ = w.Write([]byte(`{
					"status_code": 0,
					"aweme_detail": {
						"aweme_id": "7350000000000000011",
						"desc": "双AID图集回退测试",
						"statistics": {"play_count": 12345, "digg_count": 66},
						"images": [{"url_list": []}]
					}
				}`))
				return
			}
			// aid == 6383 returns full original images (without play_count)
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": "7350000000000000011",
					"desc": "双AID图集回退测试",
					"statistics": {"digg_count": 66, "comment_count": 7},
					"images": [
						{"url_list": ["https://p3-sign.douyinpic.com/full_1.webp"]},
						{"url_list": ["https://p3-sign.douyinpic.com/full_2.webp"]}
					]
				}
			}`))

		case "v3-web.douyinvod.com":
			w.WriteHeader(http.StatusOK)
		}
	})

	// 1. Video uses aid=392139 directly without hitting 6383
	seenAIDs = nil
	vRes, err := parser.Parse(context.Background(), &registry.ParseRequest{ID: videoID})
	if err != nil {
		t.Fatalf("video parse failed: %v", err)
	}
	if len(seenAIDs) != 1 || seenAIDs[0] != videoID+":392139" {
		t.Errorf("expected single aid=392139 request for video, got %v", seenAIDs)
	}
	vBytes, _ := contract.Marshal(vRes.ToResponse())
	var vWire map[string]any
	_ = json.Unmarshal(vBytes, &vWire)
	statsWire := vWire["data"].(map[string]any)["extra"].(map[string]any)["statistics"].(map[string]any)
	if statsWire["play_count"].(float64) != 98765 {
		t.Errorf("expected play_count=98765, got %v", statsWire["play_count"])
	}
	if v, hasZero := statsWire["share_count"]; !hasZero || v.(float64) != 0 {
		t.Errorf("explicit 0 share_count must be preserved, got %v", statsWire)
	}
	if _, fabricated := statsWire["collect_count"]; fabricated {
		t.Errorf("omitted collect_count must not be fabricated as 0: %v", statsWire)
	}

	// 2. Gallery tries 392139 then automatically falls back to 6383 and preserves play_count
	seenAIDs = nil
	gRes, err := parser.Parse(context.Background(), &registry.ParseRequest{ID: galleryID})
	if err != nil {
		t.Fatalf("gallery parse failed: %v", err)
	}
	if len(seenAIDs) != 2 || seenAIDs[0] != galleryID+":392139" || seenAIDs[1] != galleryID+":6383" {
		t.Errorf("expected 392139 -> 6383 fallback sequence, got %v", seenAIDs)
	}
	if gRes.Media.Type != contract.MediaTypeImage || len(gRes.Media.Images) != 2 {
		t.Errorf("expected 2 gallery images from 6383, got %+v", gRes.Media)
	}
	gBytes, _ := contract.Marshal(gRes.ToResponse())
	var gWire map[string]any
	_ = json.Unmarshal(gBytes, &gWire)
	gStats := gWire["data"].(map[string]any)["extra"].(map[string]any)["statistics"].(map[string]any)
	if gStats["play_count"].(float64) != 12345 || gStats["comment_count"].(float64) != 7 {
		t.Errorf("expected merged play_count=12345 + comment_count=7, got %v", gStats)
	}
}

func TestEnsureVideoMimeType(t *testing.T) {
	if got := EnsureVideoMimeType("https://cdn.example.com/v.mp4"); got != "https://cdn.example.com/v.mp4?mime_type=video_mp4" {
		t.Errorf("unexpected: %s", got)
	}
	// Preserve exact signed query order and fragment
	in := "https://cdn.example.com/v.mp4?z=1&a=2%2B3#t=1"
	want := "https://cdn.example.com/v.mp4?z=1&a=2%2B3&mime_type=video_mp4#t=1"
	if got := EnsureVideoMimeType(in); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// Do not duplicate existing mime_type
	already := "https://cdn.example.com/v.mp4?mime_type=video_mp4&sig=abc"
	if got := EnsureVideoMimeType(already); got != already {
		t.Errorf("should not modify existing mime_type: %q", got)
	}
}

func TestParseCommercialQingtaoVideo_Skips404OrigProbeAndPrefersDirectCDN(t *testing.T) {
	const awemeID = "7709223194523094322"
	const commVid = "v28033gi0000dbuajbfog65jrl2usdu0"

	parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case origHost == "v.douyin.com" && r.URL.Path == "/DwdzWl9Ovt8/":
			w.Header().Set("Location", "https://www.iesdouyin.com/share/video/"+awemeID+"/?region=CN&from=web_code_link")
			w.WriteHeader(http.StatusFound)

		case origHost == "api.amemv.com" && r.URL.Path == "/aweme/v1/aweme/detail/":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			// Intentionally puts a file_id-less 404 stub first, a file_id dispatcher second, and direct qingtao CDNs after
			// to verify both dead-stub filtering and direct-CDN prioritization over play dispatchers.
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": "7709223194523094322",
					"group_id": "7706026106427542838",
					"ad_aweme_source": 1,
					"desc": "kookei香薰香味笔月季白梅唐松草高颜值中性笔按动刷题笔黑0.5",
					"create_time": 1794943405,
					"statistics": {"play_count": 80, "digg_count": 0},
					"video": {
						"duration": 26982,
						"width": 720,
						"height": 1280,
						"play_addr": {
							"uri": "v28033gi0000dbuajbfog65jrl2usdu0",
							"url_list": [
								"https://aweme.snssdk.com/aweme/v1/playwm/?video_id=v28033gi0000dbuajbfog65jrl2usdu0&ratio=720p&line=0"
							]
						},
						"bit_rate": [
							{
								"gear_name": "normal_720_0",
								"bit_rate": 2560426,
								"is_h265": 0,
								"format": "mp4",
								"play_addr": {
									"uri": "v28033gi0000dbuajbfog65jrl2usdu0",
									"width": 720,
									"height": 1280,
									"data_size": 8635680,
									"url_list": [
										"https://aweme.snssdk.com/aweme/v1/play/?video_id=v28033gi0000dbuajbfog65jrl2usdu0&ratio=720p&line=0",
										"https://api-play.amemv.com/aweme/v1/play/?video_id=v28033gi0000dbuajbfog65jrl2usdu0&line=0&file_id=0ee457036ccb44858641bced9fc0b554&sign=f0765c&is_play_url=1",
										"https://v6-qingtao.douyinvod.com/5ba6f6/6b268/video/tos/cn/tos-cn-ve-51-ce/stream.mp4?a=392139&mime_type=video_mp4",
										"https://v9-qingtao.douyinvod.com/b932e6/6b268/video/tos/cn/tos-cn-ve-51-ce/stream.mp4?a=392139&mime_type=video_mp4"
									]
								}
							}
						]
					}
				}
			}`))

		case origHost == "aweme.snssdk.com" && r.URL.Path == "/aweme/v1/play/":
			t.Fatalf("must skip guaranteed-404 unparameterized /aweme/v1/play/ probe for commercial vid %s", commVid)

		default:
			t.Fatalf("unexpected request: %s %s (origHost=%s)", r.Method, r.URL.String(), origHost)
		}
	})

	// 1. Test noisy share copywriting containing WzT:/ and a@a.nd
	shareCopy := "6.41 :2pm WzT:/ 08/13 a@a.nd kookei香薰香味笔月季白梅唐松草高颜值中性笔按动刷题笔黑0.5  https://v.douyin.com/DwdzWl9Ovt8/ 复制此链接，打开Dou音搜索，直接观看视频！"
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{RawText: shareCopy})
	if err != nil {
		t.Fatalf("commercial share copy Parse failed: %v", err)
	}
	wantMain := "https://v6-qingtao.douyinvod.com/5ba6f6/6b268/video/tos/cn/tos-cn-ve-51-ce/stream.mp4?a=392139&mime_type=video_mp4"
	if res.Media.URL != wantMain {
		t.Errorf("expected direct v6-qingtao CDN URL, got %q", res.Media.URL)
	}
	if res.Media.Quality != "720p" || res.Media.Size != 8635680 || res.Media.SizeLabel != "8.24MB" {
		t.Errorf("unexpected quality/size: quality=%q size=%d label=%q", res.Media.Quality, res.Media.Size, res.Media.SizeLabel)
	}
	for _, b := range res.Media.VideoBackup {
		if strings.Contains(b.URL, "/aweme/v1/play") && !strings.Contains(b.URL, "file_id=") {
			t.Errorf("file_id-less 404 play stub leaked into video_backup: %s", b.URL)
		}
	}
	if len(res.Media.VideoBackup) != 2 {
		t.Errorf("expected 2 playable backups (file_id dispatcher + v9-qingtao mirror), got %d: %+v", len(res.Media.VideoBackup), res.Media.VideoBackup)
	}

	// 2. Test qingtao.douyin.com share URL fast-path extraction without extra redirect hop
	resQingtao, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://qingtao.douyin.com/video/" + awemeID + "?app=yumme&utm_source=copy_link",
	})
	if err != nil || resQingtao.Media.URL != wantMain {
		t.Fatalf("qingtao.douyin.com Parse failed: err=%v url=%v", err, resQingtao)
	}
}

func TestParseCommercialVideo_SSRBrokenStubRecoversViaBackupDetailMirror(t *testing.T) {
	const awemeID = "7709223194523094322"

	parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case origHost == "api.amemv.com" && r.URL.Path == "/aweme/v1/aweme/detail/":
			// Simulate primary detail endpoint outage
			w.WriteHeader(http.StatusBadGateway)

		case origHost == "www.iesdouyin.com":
			// Real-world SSR behavior for commercial video: bit_rate is null and play_addr only has a file_id-less 404 playwm stub
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><body><script>
window._ROUTER_DATA = {"loaderData":{"video_(id)/page":{"videoInfoRes":{"item_list":[{"aweme_id":"7709223194523094322","desc":"SSR商业视频残缺桩","video":{"duration":26982,"width":720,"height":1280,"bit_rate":null,"play_addr":{"uri":"v28033gi0000dbuajbfog65jrl2usdu0","url_list":["https://aweme.snssdk.com/aweme/v1/playwm/?video_id=v28033gi0000dbuajbfog65jrl2usdu0&ratio=720p&line=0"]}}}]}}}};
</script></body></html>`))

		case origHost == "aweme.snssdk.com" && r.URL.Path == "/aweme/v1/aweme/detail/":
			// Backup detail mirror succeeds and exposes video_model streams (even when bit_rate is omitted)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": "7709223194523094322",
					"desc": "镜像恢复成功",
					"video": {
						"duration": 26982,
						"width": 720,
						"height": 1280,
						"play_addr": {"uri": "v28033gi0000dbuajbfog65jrl2usdu0"},
						"video_model": "{\"video_list\":[{\"main_url\":\"https://v6-qingtao.douyinvod.com/recovered_720.mp4?mime_type=video_mp4\",\"backup_url\":\"https://v26-qingtao.douyinvod.com/recovered_720_bak.mp4?mime_type=video_mp4\",\"video_meta\":{\"definition\":\"720p\",\"quality\":\"normal\",\"vtype\":\"mp4\",\"vwidth\":720,\"vheight\":1280,\"bitrate\":2560426,\"codec_type\":\"h264\",\"size\":8635680}},{\"main_url\":\"https://v6-qingtao.douyinvod.com/recovered_540.mp4?mime_type=video_mp4\",\"video_meta\":{\"definition\":\"540p\",\"quality\":\"low\",\"vtype\":\"mp4\",\"vwidth\":576,\"vheight\":1024,\"bitrate\":1694635,\"codec_type\":\"h264\",\"size\":5715582}}]}"
					}
				}
			}`))

		default:
			t.Fatalf("unexpected request: %s %s (origHost=%s)", r.Method, r.URL.String(), origHost)
		}
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.douyin.com/video/" + awemeID,
	})
	if err != nil {
		t.Fatalf("expected recovery via backup detail mirror, got err: %v", err)
	}
	if res.Media.URL != "https://v6-qingtao.douyinvod.com/recovered_720.mp4?mime_type=video_mp4" {
		t.Errorf("unexpected recovered URL: %s", res.Media.URL)
	}
	if res.Media.Quality != "720p" || res.Media.Size != 8635680 || len(res.Media.VideoBackup) != 2 {
		t.Errorf("unexpected recovered media metadata: quality=%q size=%d backups=%d",
			res.Media.Quality, res.Media.Size, len(res.Media.VideoBackup))
	}
}

func TestParseCommercialVideo_BrokenPlayStubNeverReturnsDead200AndFileIDResolves(t *testing.T) {
	t.Run("all_channels_only_have_404_play_stub_returns_404", func(t *testing.T) {
		const awemeID = "7709223194523094322"
		parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
			origHost := r.Header.Get("X-Original-Host")
			if origHost == "www.iesdouyin.com" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(`<!doctype html><html><body><script>
window._ROUTER_DATA = {"loaderData":{"video_(id)/page":{"videoInfoRes":{"item_list":[{"aweme_id":"7709223194523094322","desc":"仅剩残缺SSR","video":{"duration":26982,"play_addr":{"uri":"v28033gi0000dbuajbfog65jrl2usdu0","url_list":["https://aweme.snssdk.com/aweme/v1/playwm/?video_id=v28033gi0000dbuajbfog65jrl2usdu0&ratio=720p&line=0"]}}}]}}}};
</script></body></html>`))
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		})

		_, err := parser.Parse(context.Background(), &registry.ParseRequest{ID: awemeID})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
			t.Fatalf("expected 404 NotFound instead of fake 200 with dead URL, got: %v", err)
		}
	})

	t.Run("dispatcher_with_file_id_resolves_302_to_direct_cdn", func(t *testing.T) {
		const awemeID = "7709223194523094323"
		parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
			origHost := r.Header.Get("X-Original-Host")
			switch {
			case origHost == "api.amemv.com" && r.URL.Path == "/aweme/v1/aweme/detail/":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"status_code": 0,
					"aweme_detail": {
						"aweme_id": "7709223194523094323",
						"desc": "仅含带file_id的play网关地址",
						"video": {
							"duration": 10000,
							"play_addr": {"uri": "v28033gi0000dbuajbfog65jrl2usdu0"},
							"bit_rate": [{
								"gear_name": "normal_720_0",
								"bit_rate": 2500000,
								"play_addr": {
									"width": 720,
									"height": 1280,
									"data_size": 4194304,
									"url_list": [
										"https://api-play.amemv.com/aweme/v1/play/?video_id=v28033gi0000dbuajbfog65jrl2usdu0&line=0&file_id=0ee457036ccb44858641bced9fc0b554&is_play_url=1"
									]
								}
							}]
						}
					}
				}`))
			case origHost == "api-play.amemv.com" && r.URL.Path == "/aweme/v1/play/":
				if r.URL.Query().Get("file_id") == "" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Location", "https://v11-chd.douyinvod.com/resolved/commercial.mp4?a=1128")
				w.WriteHeader(http.StatusFound)
			default:
				t.Fatalf("unexpected request: %s %s (origHost=%s)", r.Method, r.URL.String(), origHost)
			}
		})

		res, err := parser.Parse(context.Background(), &registry.ParseRequest{ID: awemeID})
		if err != nil {
			t.Fatalf("expected file_id dispatcher to resolve cleanly, got: %v", err)
		}
		if res.Media.URL != "https://v11-chd.douyinvod.com/resolved/commercial.mp4?a=1128&mime_type=video_mp4" {
			t.Errorf("unexpected resolved CDN URL: %s", res.Media.URL)
		}
	})
}

func TestShareURLHardeningZeroOutboundAndExternalRedirectBlock(t *testing.T) {
	info := New(nil).Info()
	if !slices.Equal(info.Domains, shareurl.PlatformHosts("douyin")) {
		t.Fatalf("Info().Domains = %v, want %v", info.Domains, shareurl.PlatformHosts("douyin"))
	}

	var totalHits atomic.Int32
	var evilHits atomic.Int32
	parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		if origHost == "evil.com" {
			evilHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		if origHost == "v.douyin.com" && r.URL.Path == "/to_evil/" {
			http.Redirect(w, r, "https://evil.com/video/7350000000000000001", http.StatusFound)
			return
		}
		if origHost == "v.douyin.com" && r.URL.Path == "/to_user/" {
			http.Redirect(w, r, "https://www.douyin.com/user/MS4wLjABAAAA_user123", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	})
	ctx := context.Background()

	// 1. Unknown domains and non-short Douyin URLs without work ID must trigger 0 outbound requests.
	before := totalHits.Load()
	for _, raw := range []string{
		"https://evil.com/video/7350000000000000001",
		"https://evil.douyin.com/video/7350000000000000001",
		"https://www.bilibili.com/video/BV1xx411c7mD",
		"https://www.douyin.com/discover",
		"https://www.douyin.com/user/MS4wLjABAAAA_user123",
	} {
		_, err := parser.Parse(ctx, &registry.ParseRequest{URL: raw})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Errorf("Parse(%q): expected CodeBadRequest, got %v", raw, err)
		}
	}
	if delta := totalHits.Load() - before; delta != 0 {
		t.Errorf("expected 0 outbound requests for unknown/non-work URLs, got %d", delta)
	}

	// 2. Short link redirecting to external domain is blocked with 0 requests to evil.com.
	_, err := parser.Parse(ctx, &registry.ParseRequest{URL: "https://v.douyin.com/to_evil/"})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected CodeBadRequest on external redirect, got %v", err)
	}
	if evilHits.Load() != 0 {
		t.Errorf("expected 0 requests to evil.com, got %d", evilHits.Load())
	}

	// 3. Short link resolving to a user homepage gives homepage hint error.
	_, err = parser.Parse(ctx, &registry.ParseRequest{URL: "https://v.douyin.com/to_user/"})
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest || !strings.Contains(appErr.Msg, "主页") {
		t.Fatalf("expected homepage hint CodeBadRequest, got %v", err)
	}
}

func TestParseVideo_ExplicitRequestedQualitySkipsOriginal302AndPreservesBackups(t *testing.T) {
	const awemeID = "7350000000000000088"
	const vid = "v0200fg10000cabcde88888"

	parser, _ := newMockParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case origHost == "api.amemv.com" && r.URL.Path == "/aweme/v1/aweme/detail/":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": "7350000000000000088",
					"desc": "显式指定720p画质选档测试",
					"video": {
						"duration": 12000,
						"width": 1080,
						"height": 1920,
						"play_addr": {
							"uri": "v0200fg10000cabcde88888",
							"url_list": ["https://aweme.snssdk.com/aweme/v1/playwm/?video_id=v0200fg10000cabcde88888"]
						},
						"bit_rate": [
							{
								"gear_name": "normal_1080_0",
								"bit_rate": 2600000,
								"is_bytevc1": 1,
								"format": "mp4",
								"play_addr": {
									"width": 1080,
									"height": 1920,
									"data_size": 8388608,
									"url_list": ["https://v3-web.douyinvod.com/1080p/video.mp4?sign=1080"]
								}
							},
							{
								"gear_name": "normal_720_0",
								"bit_rate": 1350000,
								"is_h265": 0,
								"format": "mp4",
								"play_addr": {
									"width": 720,
									"height": 1280,
									"data_size": 5242880,
									"url_list": ["https://v3-web.douyinvod.com/720p/video.mp4?sign=720"]
								}
							}
						]
					}
				}
			}`))

		case origHost == "aweme.snssdk.com" && r.URL.Path == "/aweme/v1/play/":
			t.Fatalf("must skip original 302 probe when explicit Quality=720p is requested (vid=%s)", vid)

		default:
			t.Fatalf("unexpected request: %s %s (origHost=%s)", r.Method, r.URL.String(), origHost)
		}
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL:     "https://www.douyin.com/video/" + awemeID,
		Quality: "720p",
	})
	if err != nil {
		t.Fatalf("Parse with Quality=720p failed: %v", err)
	}
	if res.Media.Quality != "720p" {
		t.Errorf("expected selected quality=720p, got %q", res.Media.Quality)
	}
	want720URL := "https://v3-web.douyinvod.com/720p/video.mp4?sign=720&mime_type=video_mp4"
	if res.Media.URL != want720URL {
		t.Errorf("selected URL = %q, want %q", res.Media.URL, want720URL)
	}
	if res.Media.Size != 5242880 || res.Media.SizeLabel != "5.00MB" {
		t.Errorf("expected 720p size 5242880 / 5.00MB, got %d / %q", res.Media.Size, res.Media.SizeLabel)
	}
	if len(res.Media.VideoBackup) != 1 {
		t.Fatalf("expected 1 remaining stream in video_backup, got %d: %+v", len(res.Media.VideoBackup), res.Media.VideoBackup)
	}
	if res.Media.VideoBackup[0].Quality != "1080p" || res.Media.VideoBackup[0].QualityType != contract.QualityType1080P {
		t.Errorf("expected 1080p stream preserved in video_backup, got %+v", res.Media.VideoBackup[0])
	}
	if !strings.Contains(res.Media.VideoBackup[0].URL, "/1080p/video.mp4") {
		t.Errorf("unexpected backup[0].URL: %q", res.Media.VideoBackup[0].URL)
	}
}

func TestDeriveQualityLabel_BitRateFallback(t *testing.T) {
	cases := []struct {
		name     string
		gearName string
		width    int
		height   int
		bitRate  int64
		want     string
	}{
		{"empty_gear_3mbps_to_1080p", "", 0, 0, 3_000_000, "1080p"},
		{"non_digit_gear_high_bitrate_to_1080p", "normal", 0, 0, 4_200_000, "1080p"},
		{"single_index_gear_1_5mbps_to_720p", "adapt_lowest_1", 0, 0, 1_500_000, "720p"},
		{"empty_gear_800kbps_to_540p", "", 0, 0, 800_000, "540p"},
		{"non_digit_gear_low_bitrate_to_360p", "lowest", 0, 0, 420_000, "360p"},
		{"zero_bitrate_preserves_gear_name", "normal", 0, 0, 0, "normal"},
		{"dimensions_take_precedence_over_bitrate", "", 720, 1280, 4_500_000, "720p"},
		{"gear_digits_540_take_precedence_over_bitrate", "normal_540_0", 0, 0, 4_500_000, "540p"},
		{"gear_digits_240_skip_bitrate_override", "custom_240p", 0, 0, 4_500_000, "custom_240p"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deriveQualityLabel(tc.gearName, tc.width, tc.height, tc.bitRate); got != tc.want {
				t.Errorf("deriveQualityLabel(%q, %d, %d, %d) = %q, want %q",
					tc.gearName, tc.width, tc.height, tc.bitRate, got, tc.want)
			}
		})
	}

	streams := extractVideoStreams(map[string]any{
		"bit_rate": []any{
			map[string]any{
				"gear_name": "normal",
				"bit_rate":  int64(1_800_000),
				"play_addr": map[string]any{
					"url_list": []any{"https://v3-web.douyinvod.com/fallback/stream.mp4"},
				},
			},
		},
	})
	if len(streams) != 1 {
		t.Fatalf("expected 1 extracted stream, got %d", len(streams))
	}
	if streams[0].Quality != "720p" || streams[0].QualityType != contract.QualityType720P {
		t.Errorf("expected bitrate fallback to produce 720p / QualityType720P, got quality=%q type=%d",
			streams[0].Quality, streams[0].QualityType)
	}
}

func TestParserIntegration_QRAuthCookiePriorityAndCommentsWiring(t *testing.T) {
	// 1. Disabled EnableBrowserAuth returns expected 500 error and non-logged-in session info.
	disabledParser := New(nil)
	if _, err := disabledParser.CreateAuthQRCode(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "未启用抖音扫码登录能力") {
		t.Fatalf("expected disabled CreateAuthQRCode error, got %v", err)
	}
	if _, err := disabledParser.GetAuthQRCodeStatus(context.Background(), "dy_qr_1"); err == nil || !strings.Contains(err.Error(), "未启用抖音扫码登录能力") {
		t.Fatalf("expected disabled GetAuthQRCodeStatus error, got %v", err)
	}
	if _, err := disabledParser.GetAuthQRCodeImage("dy_qr_1"); err == nil || !strings.Contains(err.Error(), "未启用抖音扫码登录能力") {
		t.Fatalf("expected disabled GetAuthQRCodeImage error, got %v", err)
	}
	sessAny := disabledParser.GetAuthSession()
	sessInfo, ok := sessAny.(AuthSessionInfo)
	if !ok || sessInfo.LoggedIn {
		t.Fatalf("expected AuthSessionInfo{LoggedIn:false}, got %T %+v", sessAny, sessAny)
	}
	if err := disabledParser.LogoutAuthSession(); err != nil {
		t.Fatalf("disabled LogoutAuthSession failed: %v", err)
	}
	if err := disabledParser.Close(); err != nil {
		t.Fatalf("disabled Close failed: %v", err)
	}

	// 2. Full Parser Parse + SessionStore + BrowserLauncher + Cookie priority + BrowserNotFound fallback.
	const awemeID = "7720936093516518507"
	var detailCalls atomic.Int32
	var iesFallbackCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case origHost == "api.amemv.com" && r.URL.Path == "/aweme/v1/aweme/detail/":
			detailCalls.Add(1)
			if r.Header.Get("Cookie") != "" {
				t.Errorf("detail request must remain 100%% cookie-free, got Cookie=%q", r.Header.Get("Cookie"))
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": "7720936093516518507",
					"desc": "测试实况与评论联合解析",
					"images": [
						{
							"uri": "tos-cn-i-0813/main_0",
							"width": 1440,
							"height": 1920,
							"url_list": ["https://p3-sign.douyinpic.com/main_0.webp"],
							"video": {
								"play_addr": {
									"uri": "v0d00fg10000main0",
									"url_list": ["https://v3-web.douyinvod.com/main_0.mp4"]
								}
							}
						}
					]
				}
			}`))
		case origHost == "aweme.snssdk.com" && r.URL.Path == "/aweme/v1/play/":
			w.Header().Set("Location", "https://v3-default.douyinvod.com/orig/main_0.mp4")
			w.WriteHeader(http.StatusFound)
		case origHost == "www.iesdouyin.com" && r.URL.Path == "/web/api/v2/comment/list/":
			iesFallbackCalls.Add(1)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"status_code":0,"has_more":false,"comments":[{"cid":"fb_1","text":"无浏览器降级评论","createTime":1797750000,"user":{"uid":"u_fb","nickname":"降级用户"}}]}`))
		default:
			t.Fatalf("unexpected request: %s %s (origHost=%s)", r.Method, r.URL.String(), origHost)
		}
	}))
	defer srv.Close()

	t.Setenv("DOUYIN_COOKIE", "sessionid=from_env_cookie")
	sessDir := t.TempDir()

	var browserLaunches atomic.Int32
	var lastInjectedCookies []CDPCookie
	fakeLauncher := func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
		browserLaunches.Add(1)
		mp := &mockDouyinBrowserPage{currentURL: initialURL}
		mp.evalHandler = func(_, expr string, awaitPromise bool) (string, error) {
			if !awaitPromise {
				return `{"ready":true,"captcha":false}`, nil
			}
			mp.mu.Lock()
			lastInjectedCookies = append([]CDPCookie(nil), mp.setCookies...)
			mp.mu.Unlock()
			return `{
				"loaded": true,
				"has_more": false,
				"pages": [{
					"status_code": 0,
					"has_more": 0,
					"comments": [
						{
							"cid": "c_img_1",
							"text": "普通图评论",
							"create_time": 1797750001,
							"user": {"uid": "u1", "nickname": "图用户"},
							"image_list": [{
								"origin_url": {
									"uri": "tos-cn-i-p14lwwcsbr/cmt_img_1",
									"width": 1080,
									"height": 1440,
									"url_list": ["https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/cmt_img_1.jpeg"]
								}
							}]
						},
						{
							"cid": "c_live_2",
							"text": "实况评论",
							"create_time": 1797750002,
							"user": {"uid": "u2", "nickname": "实况用户"},
							"image_list": [{
								"origin_url": {
									"uri": "tos-cn-i-p14lwwcsbr/cmt_live_2",
									"width": 1440,
									"height": 1920,
									"url_list": ["https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/cmt_live_2.jpeg"]
								},
								"live_video": {
									"url_list": ["https://v11-cold1.douyinvod.com/tos-cn-v-66411e/cmt_live_2.mp4"],
									"duration": 2.5,
									"definition": "720p",
									"size": 262144
								}
							}]
						}
					]
				}]
			}`, nil
		}
		return mp, nil
	}

	parser := NewWithOptions(Options{
		Client:            httpxtest.NewHostRewriteClient(srv),
		EnableBrowserAuth: true,
		SessionDir:        sessDir,
		BrowserLauncher:   fakeLauncher,
	})
	defer func() { _ = parser.Close() }()

	// Persist a SessionStore cookie (with HttpOnly & Secure) and verify:
	// - SessionStore() accessor exposes the shared store
	// - priority: req.Cookie > SessionStore > DOUYIN_COOKIE
	// - non-credential short-link / untrusted hosts receive empty Cookie.
	if parser.SessionStore() == nil || parser.SessionStore() != parser.sessionStore {
		t.Fatalf("expected parser.SessionStore() to return non-nil shared SessionStore")
	}
	if err := parser.sessionStore.Save([]CDPCookie{
		{Name: "sessionid", Value: "from_store_cookie", Domain: ".douyin.com", Path: "/", HTTPOnly: true, Secure: true},
	}, &AuthUserSummary{UserID: "u_dy", Nickname: "扫码测试号"}); err != nil {
		t.Fatalf("sessionStore.Save failed: %v", err)
	}
	if got := parser.resolveCookieForURL("https://v.douyin.com/DEzYDgAQbh8/", &registry.ParseRequest{Cookie: "sessionid=from_req"}); got != "" {
		t.Fatalf("must never allow credentials on short-link host v.douyin.com, got %q", got)
	}
	if got := parser.resolveCookieForURL("https://www.douyin.com/video/"+awemeID, &registry.ParseRequest{}); got != "sessionid=from_store_cookie" {
		t.Fatalf("expected SessionStore cookie over DOUYIN_COOKIE env, got %q", got)
	}
	if got := parser.resolveCookieForURL("https://www.douyin.com/video/"+awemeID, &registry.ParseRequest{Cookie: "sessionid=from_req_cookie"}); got != "sessionid=from_req_cookie" {
		t.Fatalf("expected req.Cookie over SessionStore, got %q", got)
	}

	// 2a. Invalid comments_data fails fast with 400 before detail network request.
	beforeDetails := detailCalls.Load()
	_, badErr := parser.Parse(context.Background(), &registry.ParseRequest{
		URL:    "https://www.douyin.com/note/" + awemeID,
		Params: map[string]string{"comments_data": "{invalid_json"},
	})
	var appErr *contract.AppError
	if !errors.As(badErr, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected 400 for malformed comments_data, got %v", badErr)
	}
	if detailCalls.Load() != beforeDetails {
		t.Fatalf("expected 0 detail HTTP calls on malformed comments_data")
	}

	// 2b. Default single-work Parse (no include_comments) does NOT launch browser even when EnableBrowserAuth=true & logged in.
	fastRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.douyin.com/note/" + awemeID,
	})
	if err != nil {
		t.Fatalf("default fast Parse failed: %v", err)
	}
	if browserLaunches.Load() != 0 {
		t.Fatalf("default Parse must remain 100%% browser-free, got %d browser launches", browserLaunches.Load())
	}
	if fastRes.Media.Type != contract.MediaTypeLive || len(fastRes.Media.Images) != 1 || len(fastRes.Media.LivePhoto) != 1 {
		t.Fatalf("unexpected primary live work: %+v", fastRes.Media)
	}

	// 2c. Online include_comments=1 uses SessionStore cookie via CDP EvalInDouyinPage and preserves top-level MediaData purity.
	cmtRes, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL:    "https://www.douyin.com/note/" + awemeID,
		Params: map[string]string{"include_comments": "true", "comment_max_pages": "2"},
	})
	if err != nil {
		t.Fatalf("Parse with include_comments=true failed: %v", err)
	}
	if browserLaunches.Load() != 1 {
		t.Fatalf("expected 1 browser launch for include_comments=true, got %d", browserLaunches.Load())
	}
	if len(lastInjectedCookies) != 1 || lastInjectedCookies[0].Name != "sessionid" || lastInjectedCookies[0].Value != "from_store_cookie" ||
		!lastInjectedCookies[0].HTTPOnly || !lastInjectedCookies[0].Secure {
		t.Fatalf("expected structured SessionStore cookie (preserving HttpOnly & Secure) injected into CDP page, got %+v", lastInjectedCookies)
	}
	if cmtRes.Media.Type != contract.MediaTypeLive || len(cmtRes.Media.Images) != 1 || len(cmtRes.Media.LivePhoto) != 1 {
		t.Fatalf("top-level MediaData polluted by comment media: type=%q images=%d live=%d",
			cmtRes.Media.Type, len(cmtRes.Media.Images), len(cmtRes.Media.LivePhoto))
	}
	st, ok := cmtRes.Media.Extra["comment_status"].(CommentStatus)
	if !ok || !st.Loaded || st.PictureCount != 2 || st.LivePhotoCount != 1 || st.Source != "web_comment_api" {
		t.Fatalf("unexpected comment_status: %+v", cmtRes.Media.Extra["comment_status"])
	}

	// 2d. Missing browser executable triggers ErrBrowserNotFound -> iesdouyin_v2_fallback cleanly.
	noBrowserParser := NewWithOptions(Options{
		Client:            httpxtest.NewHostRewriteClient(srv),
		EnableBrowserAuth: true,
		SessionDir:        t.TempDir(),
		BrowserBin:        "/nonexistent/douyin/browser/bin",
	})
	fbRes, err := noBrowserParser.Parse(context.Background(), &registry.ParseRequest{
		URL:    "https://www.douyin.com/note/" + awemeID,
		Params: map[string]string{"include_comments": "1"},
	})
	if err != nil {
		t.Fatalf("Parse with missing browser fallback failed: %v", err)
	}
	if iesFallbackCalls.Load() != 1 {
		t.Fatalf("expected 1 iesdouyin fallback request, got %d", iesFallbackCalls.Load())
	}
	fbStatus, ok := fbRes.Media.Extra["comment_status"].(CommentStatus)
	if !ok || !fbStatus.Loaded || fbStatus.Source != "iesdouyin_v2_fallback" {
		t.Fatalf("expected iesdouyin_v2_fallback status, got %+v", fbRes.Media.Extra["comment_status"])
	}

	// 2e. BrowserLauncher alone (without EnableBrowserAuth or SessionDir) MUST NOT touch host DefaultSessionDir().
	launcherOnlyParser := NewWithOptions(Options{
		Client:          httpxtest.NewHostRewriteClient(srv),
		BrowserLauncher: fakeLauncher,
	})
	if launcherOnlyParser.SessionStore() != nil {
		t.Fatalf("expected SessionStore()==nil when only BrowserLauncher is set without EnableBrowserAuth/SessionDir")
	}

	// 2f. Explicit req.Cookie overrides SessionStore when running include_comments=1.
	lastInjectedCookies = nil
	if _, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL:    "https://www.douyin.com/note/" + awemeID,
		Cookie: "sessionid=explicit_req_override",
		Params: map[string]string{"include_comments": "1"},
	}); err != nil {
		t.Fatalf("Parse with explicit req.Cookie failed: %v", err)
	}
	if len(lastInjectedCookies) != 1 || lastInjectedCookies[0].Value != "explicit_req_override" {
		t.Fatalf("expected explicit req.Cookie override injected into CDP, got %+v", lastInjectedCookies)
	}
}

func TestMaskedZeroPlayCountOmittedOnGalleryAID6383(t *testing.T) {
	const imgID = "7593409182155691173"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/aweme/v1/aweme/detail/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("aid") == "392139" {
			_, _ = w.Write([]byte(`{"status_code": 0, "aweme_detail": null}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"status_code": 0,
			"aweme_detail": {
				"aweme_id": "` + imgID + `",
				"desc": "他人图集作品",
				"create_time": 1735660800,
				"author": {"uid": "83563846448", "nickname": "GRZB"},
				"statistics": {"play_count": 0, "digg_count": 204782, "comment_count": 844},
				"images": [{"url_list": ["https://p3-sign.douyinpic.com/pic1.jpg"]}]
			}
		}`))
	}))
	defer srv.Close()

	parser := New(httpxtest.NewHostRewriteClient(srv))
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{ID: imgID})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	raw, _ := contract.Marshal(res.ToResponse())
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	stats := env["data"].(map[string]any)["extra"].(map[string]any)["statistics"].(map[string]any)
	if _, hasPlay := stats["play_count"]; hasPlay {
		t.Fatalf("expected masked play_count:0 to be omitted from aid=6383 gallery, got %+v", stats)
	}
	if stats["digg_count"].(float64) != 204782 {
		t.Fatalf("expected digg_count=204782 preserved, got %+v", stats)
	}
}
