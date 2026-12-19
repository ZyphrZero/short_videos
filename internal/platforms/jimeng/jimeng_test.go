package jimeng

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

func newMockJimengParser(t *testing.T, handler http.HandlerFunc) *Parser {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return New(httpxtest.NewHostRewriteClient(srv))
}

func TestParse_MultiHopShortLinkAndFull30VideoContract(t *testing.T) {
	const itemID = "7401234567890123456"

	parser := newMockJimengParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "v.jimeng.aiseet.atry.com" && r.URL.Path == "/abcXYZ":
			if ck := r.Header.Get("Cookie"); ck != "" {
				t.Errorf("short link hop 1 must not send Cookie, got %q", ck)
			}
			// Non-/s/ short link with 307 redirect (failed in legacy Jimeng index.php)
			w.Header().Set("Location", "https://jimeng.jianying.com/s/hop2")
			w.WriteHeader(http.StatusTemporaryRedirect)

		case origHost == "jimeng.jianying.com" && r.URL.Path == "/s/hop2":
			if ck := r.Header.Get("Cookie"); ck != "" {
				t.Errorf("short link hop 2 must not send Cookie, got %q", ck)
			}
			w.Header().Set("Location", "/ai-tool/work-detail?item_id="+itemID)
			w.WriteHeader(http.StatusFound)

		case origHost == "jimeng.jianying.com" && r.URL.Path == "/mweb/v1/get_item_info":
			if r.Method != http.MethodPost {
				t.Errorf("expected POST, got %s", r.Method)
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["published_item_id"] != itemID {
				t.Errorf("unexpected published_item_id: %q", body["published_item_id"])
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"ret": "0",
				"errmsg": "ok",
				"data": {
					"common_attr": {
						"published_item_id": "7401234567890123456",
						"description": "即梦AI生成：云海日出延时摄影",
						"create_time": 1735660800,
						"update_time": 1735664400,
						"aspect_ratio": 1.77,
						"cover_url_map": {
							"720": "http://p11-dreamina-sign.byteimg.com/cover_720.webp",
							"1080": "http://p11-dreamina-sign.byteimg.com/cover_1080.webp"
						},
						"share_url": "https://jimeng.jianying.com/ai-tool/work/7401234567890123456"
					},
					"author": {
						"name": "即梦设计师",
						"uid": "jm_uid_888",
						"sec_uid": "MS4wLjAB_jm",
						"avatar_url": "http://p26-dreamina-sign.byteimg.com/avatar.webp",
						"description": "AI视觉艺术"
					},
					"statistic": {
						"play_num": 9800,
						"favorite_num": 321,
						"usage_num": 45
					},
					"video": {
						"video_id": "v_jm_001",
						"duration_ms": 5750,
						"origin_video": {
							"video_url": "http://v3-dreamina-de.jianying.com/origin_raw.mp4",
							"width": 1920,
							"height": 1080,
							"br": 4200000,
							"size": 7340032,
							"fps": 30,
							"format": "mp4",
							"definition": "origin"
						},
						"transcoded_video": {
							"origin": {
								"video_url": "http://v3-dreamnia.jimeng.com/trans_origin.mp4",
								"width": 1920,
								"height": 1080,
								"br": 4000000,
								"size": 6291456,
								"definition": "origin"
							},
							"720p": {
								"video_url": "http://v26-dreamina-de.jianying.com/trans_720p.mp4",
								"width": 1280,
								"height": 720,
								"br": 1500000,
								"size": 2097152,
								"definition": "720p"
							}
						}
					}
				}
			}`))

		default:
			t.Fatalf("unexpected request: %s %s", origHost, r.URL.String())
		}
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "我在即梦AI生成了一段视频：https://v.jimeng.aiseet.atry.com/abcXYZ，快来看看",
		Cookie:  "session_secret=must_not_send_to_short_host",
	})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	m := res.Media
	if m.Type != contract.MediaTypeVideo {
		t.Fatalf("expected type=video, got %s", m.Type)
	}
	if m.URL != "https://v3-dreamnia.jimeng.com/trans_origin.mp4" {
		t.Errorf("unexpected main URL: %s", m.URL)
	}
	if m.Author.ID != "jm_uid_888" || m.Author.Name != "即梦设计师" || m.Author.Avatar != "https://p26-dreamina-sign.byteimg.com/avatar.webp" {
		t.Errorf("unexpected author: %+v", m.Author)
	}
	if m.Cover != "https://p11-dreamina-sign.byteimg.com/cover_1080.webp" {
		t.Errorf("unexpected cover: %s", m.Cover)
	}
	// Verify all 6 previously missing 3.0 base fields!
	if m.Size != 6291456 || m.SizeLabel != "6.00MB" {
		t.Errorf("expected size=6291456 / 6.00MB, got %d / %q", m.Size, m.SizeLabel)
	}
	if m.CreateTime != 1735660800 || m.PublishTime != "2025-01-01 00:00:00" {
		t.Errorf("expected create_time/publish_time, got %d / %q", m.CreateTime, m.PublishTime)
	}
	if m.Duration == nil || *m.Duration != 5.75 {
		t.Errorf("expected fractional duration 5.75, got %v", m.Duration)
	}
	if len(m.VideoBackup) != 2 {
		t.Fatalf("expected 2 video_backup entries, got %d", len(m.VideoBackup))
	}
	if m.VideoBackup[1].QualityType != contract.QualityType720P || m.VideoBackup[1].SizeLabel != "2.00MB" {
		t.Errorf("unexpected 720p backup metadata: %+v", m.VideoBackup[1])
	}

	// Verify wire JSON contains all 16 fixed base fields and empty music `{}` + live_photo `[]`
	wireBytes, err := contract.Marshal(res.ToResponse())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var env map[string]any
	if err := json.Unmarshal(wireBytes, &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	dataMap := env["data"].(map[string]any)
	requiredFields := []string{
		"type", "title", "desc", "author", "cover", "url", "quality", "duration",
		"size", "size_label", "create_time", "publish_time", "images", "live_photo", "music", "extra",
	}
	for _, f := range requiredFields {
		if _, exists := dataMap[f]; !exists {
			t.Errorf("missing required 3.0 field %q in serialized data", f)
		}
	}
	if _, polluted := dataMap["video_id"]; polluted {
		t.Errorf("non-standard top-level video_id must not pollute 3.0 MediaData")
	}
}

func TestParse_ImageGalleryWorkAndBareID(t *testing.T) {
	const imgItemID = "7409999999999999999"

	parser := newMockJimengParser(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"ret": "0",
			"data": {
				"common_attr": {
					"published_item_id": "7409999999999999999",
					"description": "即梦AI插画图集",
					"create_time": 1735660800
				},
				"author": {"name": "画师", "uid": "u_paint"},
				"image_list": [
					{"origin_image_url": "http://p11-dreamina-sign.byteimg.com/art1.png"},
					{"origin_image_url": "http://p11-dreamina-sign.byteimg.com/art2.png"}
				]
			}
		}`))
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		ID: imgItemID,
	})
	if err != nil {
		t.Fatalf("image work Parse failed: %v", err)
	}
	if res.Media.Type != contract.MediaTypeImage || len(res.Media.Images) != 2 {
		t.Fatalf("expected type=image with 2 images, got %+v", res.Media)
	}
	if res.Media.Images[0] != "https://p11-dreamina-sign.byteimg.com/art1.png" {
		t.Errorf("unexpected image[0]: %s", res.Media.Images[0])
	}

	// Bare numeric ID passed in RawText must also succeed.
	res, err = parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: imgItemID,
	})
	if err != nil {
		t.Fatalf("bare numeric RawText Parse failed: %v", err)
	}
	if res.Media.Extra["item_id"] != imgItemID {
		t.Errorf("unexpected bare numeric item_id: %+v", res.Media.Extra)
	}
}

func TestRegistryAutoDetectAndErrorBoundaries(t *testing.T) {
	reg := registry.New()
	p := newMockJimengParser(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ret": "404", "errmsg": "item not found"}`))
	})
	reg.MustRegister(p)

	if got, want := p.Info().Domains, shareurl.PlatformHosts("jimeng"); !reflect.DeepEqual(got, want) {
		t.Fatalf("Info().Domains = %v, want %v", got, want)
	}
	for _, d := range p.Info().Domains {
		if d == "jimeng" {
			t.Fatalf("Info().Domains must not contain bare keyword %q", d)
		}
	}

	for _, u := range []string{
		"https://jimeng.jianying.com/ai-tool/work/7401234567890123456",
		"https://v.jimeng.aiseet.atry.com/xyz123",
		"https://www.jimeng.com/s/abc",
		"https://jimeng.com/s/abc",
	} {
		detected, _, ok := reg.Detect(u)
		if !ok || detected.Info().Name != "jimeng" {
			t.Errorf("expected registry to detect jimeng for %s, got ok=%v", u, ok)
		}
	}

	// Bare-keyword fake domains must NOT be detected as jimeng.
	for _, fake := range []string{
		"https://jimeng-phishing.com/ai-tool/work/7401234567890123456",
		"https://my-jimeng.org/s/abc",
		"https://example.com/jimeng/7401234567890123456",
	} {
		if detected, _, ok := reg.Detect(fake); ok {
			t.Errorf("expected bare-keyword fake domain %s to be rejected, but detected %q", fake, detected.Info().Name)
		}
	}

	_, err := p.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://jimeng.jianying.com/ai-tool/work/7401234567890123456",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError, got %v", err)
	}
	wire, _ := contract.Marshal(contract.FromError(err))
	if !strings.Contains(string(wire), `"data":[]`) {
		t.Errorf("expected data:[], got %s", string(wire))
	}
}

func TestShareURLSecurity_UnknownHostZeroRequestsAndOffPlatformRedirectBlocked(t *testing.T) {
	var hits int32
	parser := newMockJimengParser(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "v.jimeng.aiseet.atry.com" && r.URL.Path == "/evil":
			w.Header().Set("Location", "https://evil.com/ai-tool/work/7401234567890123456")
			w.WriteHeader(http.StatusFound)
		case origHost == "www.jimeng.com" && r.URL.Path == "/s/cross":
			w.Header().Set("Location", "https://www.douyin.com/video/7401234567890123456")
			w.WriteHeader(http.StatusFound)
		default:
			t.Errorf("unexpected outbound request to host=%s path=%s", origHost, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	})

	// 1. Unknown hosts, bare-keyword fake domains, non-short URLs without ID, and evil URL+ID combos make ZERO requests.
	zeroReqCases := []struct {
		name string
		req  *registry.ParseRequest
	}{
		{"unknown_host", &registry.ParseRequest{URL: "https://evil.com/ai-tool/work/7401234567890123456"}},
		{"bare_keyword_fake_host", &registry.ParseRequest{URL: "https://jimeng-phishing.com/ai-tool/work/7401234567890123456"}},
		{"unlisted_subdomain", &registry.ParseRequest{URL: "https://evil.jimeng.com/s/abc"}},
		{"other_platform", &registry.ParseRequest{URL: "https://v.douyin.com/abc123"}},
		{"non_short_without_id", &registry.ParseRequest{URL: "https://jimeng.jianying.com/ai-tool/home"}},
		{"non_short_www_without_id", &registry.ParseRequest{URL: "https://www.jimeng.com/about"}},
		{"evil_url_with_explicit_id", &registry.ParseRequest{URL: "https://evil.com/foo", ID: "7401234567890123456"}},
	}

	for _, tc := range zeroReqCases {
		t.Run(tc.name, func(t *testing.T) {
			before := atomic.LoadInt32(&hits)
			_, err := parser.Parse(context.Background(), tc.req)
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
				t.Fatalf("expected 400 BadRequest, got %v", err)
			}
			if after := atomic.LoadInt32(&hits); after != before {
				t.Fatalf("expected zero network requests, got %d", after-before)
			}
		})
	}

	// 2. Short links redirecting off-platform must be blocked immediately without contacting external host or API.
	for _, shortURL := range []string{
		"https://v.jimeng.aiseet.atry.com/evil",
		"https://www.jimeng.com/s/cross",
	} {
		t.Run("redirect_block_"+shortURL, func(t *testing.T) {
			before := atomic.LoadInt32(&hits)
			_, err := parser.Parse(context.Background(), &registry.ParseRequest{URL: shortURL})
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
				t.Fatalf("expected 400 BadRequest for off-platform redirect %s, got %v", shortURL, err)
			}
			if after := atomic.LoadInt32(&hits); after-before != 1 {
				t.Fatalf("expected exactly 1 short-link hop request before blocking, got %d", after-before)
			}
		})
	}
}
