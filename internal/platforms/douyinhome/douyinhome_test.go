package douyinhome

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/platforms/douyin"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

func newMockHomeParser(t *testing.T, handler http.HandlerFunc) *Parser {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	zeroDelay := time.Duration(0)
	return NewWithOptions(Options{
		Client:    httpxtest.NewHostRewriteClient(srv),
		PageDelay: &zeroDelay,
	})
}

func TestParse_MissingCookieReturns401WithoutNetworkCall(t *testing.T) {
	t.Setenv("DOUYIN_COOKIE", "")
	called := false
	parser := newMockHomeParser(t, func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	})

	_, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.douyin.com/user/MS4wLjABAAAA_mock_user_123",
	})
	if called {
		t.Fatal("should not issue network call when cookie is missing")
	}
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeUnauthorized {
		t.Fatalf("expected 401 AppError, got %v", err)
	}
	wire, _ := contract.Marshal(contract.FromError(err))
	if !strings.Contains(string(wire), `"data":[]`) {
		t.Errorf("expected data:[], got %s", string(wire))
	}
}

func TestParse_ShortLinkAndMultiPageBatch(t *testing.T) {
	const secUID = "MS4wLjABAAAA_mock-user_987654"
	t.Setenv("DOUYIN_COOKIE", "mock_env_flag=1")

	pageCalls := 0
	parser := newMockHomeParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case origHost == "v.douyin.com" && r.URL.Path == "/iY_user-1/":
			// Hyphen and underscore in short link path (failed in legacy PHP regex).
			w.Header().Set("Location", "https://www.douyin.com/user/"+secUID+"?from_tab_name=main")
			w.WriteHeader(http.StatusFound)

		case origHost == "www.douyin.com" && r.URL.Path == "/aweme/v1/web/aweme/post/":
			pageCalls++
			if gotCookie := r.Header.Get("Cookie"); gotCookie != "mock_env_flag=1" {
				t.Errorf("unexpected Cookie header: %q", gotCookie)
			}
			if gotUID := r.URL.Query().Get("sec_user_id"); gotUID != secUID {
				t.Errorf("unexpected sec_user_id: %q", gotUID)
			}
			cursor := r.URL.Query().Get("max_cursor")
			w.Header().Set("Content-Type", "application/json")
			if cursor == "0" {
				_, _ = w.Write([]byte(`{
					"status_code": 0,
					"has_more": 1,
					"max_cursor": 1735660800000,
					"aweme_list": [
						{
							"aweme_id": "7351000000000000001",
							"desc": "主页第一条视频 #测试",
							"create_time": 1735660800,
							"author": {"uid": "1001", "sec_uid": "` + secUID + `", "nickname": "主页作者"},
							"text_extra": [{"hashtag_name": "测试"}],
							"statistics": {"digg_count": 88, "play_count": 1000},
							"video": {
								"duration": 12000,
								"cover": {"url_list": ["http://p3-sign.douyinpic.com/c1.jpg"]},
								"bit_rate": [
									{
										"gear_name": "normal_1080_0",
										"bit_rate": 2200000,
										"play_addr": {
											"width": 1080,
											"height": 1920,
											"data_size": 3145728,
											"url_list": ["http://v3-web.douyinvod.com/playwm/home_v1.mp4"]
										}
									}
								]
							}
						}
					]
				}`))
				return
			}
			// Page 2: returns an image gallery item and has_more=0
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"has_more": 0,
				"max_cursor": 1735600000000,
				"aweme_list": [
					{
						"aweme_id": "7351000000000000002",
						"desc": "主页第二条图集",
						"create_time": 1735600000,
						"author": {"uid": "1001", "nickname": "主页作者"},
						"images": [
							{"url_list": ["http://p3-sign.douyinpic.com/g1.jpg"]},
							{"url_list": ["http://p3-sign.douyinpic.com/g2.jpg"]}
						]
					}
				]
			}`))

		default:
			t.Fatalf("unexpected request: %s %s", origHost, r.URL.String())
		}
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "长按复制此条消息，打开抖音查看他的主页 https://v.douyin.com/iY_user-1/。",
		Count:   20,
	})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if pageCalls != 2 {
		t.Errorf("expected 2 paginated calls, got %d", pageCalls)
	}

	items, ok := res.CustomData.([]*contract.MediaData)
	if !ok || len(items) != 2 {
		t.Fatalf("expected 2 *contract.MediaData items, got %T (%v)", res.CustomData, res.CustomData)
	}

	// Item 1: Video
	if items[0].Type != contract.MediaTypeVideo {
		t.Errorf("item[0] expected video, got %s", items[0].Type)
	}
	if items[0].URL != "https://v3-web.douyinvod.com/play/home_v1.mp4?mime_type=video_mp4" {
		t.Errorf("item[0] unexpected URL: %s", items[0].URL)
	}
	if items[0].Author.Name != "主页作者" || items[0].Author.ID != "1001" {
		t.Errorf("item[0] unexpected author: %+v", items[0].Author)
	}
	if items[0].PublishTime != "2025-01-01 00:00:00" {
		t.Errorf("item[0] unexpected publish_time: %s", items[0].PublishTime)
	}

	// Item 2: Image gallery
	if items[1].Type != contract.MediaTypeImage || len(items[1].Images) != 2 {
		t.Errorf("item[1] unexpected image item: %+v", items[1])
	}

	// Check wire envelope has pagination alongside data array
	rawBytes, err := contract.Marshal(res.ToResponse())
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(rawBytes, &envelope); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	pag, ok := envelope["pagination"].(map[string]any)
	if !ok || pag["total"].(float64) != 2 || pag["has_more"] != false {
		t.Errorf("unexpected pagination: %+v", envelope["pagination"])
	}
}

func TestMatcher_CoexistsWithSingleWorkDouyin(t *testing.T) {
	reg := registry.New()
	reg.MustRegister(New(httpx.NewTestClient(nil)), douyin.New(httpx.NewTestClient(nil)))

	// Pure profile URL -> douyinhome
	p1, _, ok := reg.Detect("https://www.douyin.com/user/MS4wLjABAAAA_user123")
	if !ok || p1.Info().Name != "douyinhome" {
		t.Fatalf("expected douyinhome for profile URL, got ok=%v info=%v", ok, p1)
	}

	// Profile URL with modal_id popup -> single-work douyin
	p2, _, ok := reg.Detect("https://www.douyin.com/user/MS4wLjABAAAA_user123?modal_id=7350000000000000001")
	if !ok || p2.Info().Name != "douyin" {
		t.Fatalf("expected douyin for modal_id URL on profile page, got ok=%v info=%v", ok, p2)
	}

	// Standard video URL -> douyin
	p3, _, ok := reg.Detect("https://v.douyin.com/iYabc123/")
	if !ok || p3.Info().Name != "douyin" {
		t.Fatalf("expected douyin for short link, got ok=%v info=%v", ok, p3)
	}

	// Untrusted / spoofed Douyin subdomains must be rejected by Match.
	homeParser := New(httpx.NewTestClient(nil))
	for _, bad := range []string{
		"https://evil.douyin.com/user/MS4wLjABAAAA_user123",
		"https://evil.com/user/MS4wLjABAAAA_user123",
		"https://v.douyin.com/user/MS4wLjABAAAA_user123",
	} {
		if homeParser.Match(bad) {
			t.Errorf("Match(%q) = true, want false", bad)
		}
	}
}

func TestShareURLHardeningZeroOutboundAndExternalRedirectBlock(t *testing.T) {
	t.Setenv("DOUYIN_COOKIE", "mock_env_flag=1")

	var totalHits atomic.Int32
	var evilHits atomic.Int32
	var shortCookieLeaks atomic.Int32

	parser := newMockHomeParser(t, func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		if origHost == "evil.com" {
			evilHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		if origHost == "v.douyin.com" {
			if r.Header.Get("Cookie") != "" {
				shortCookieLeaks.Add(1)
			}
			http.Redirect(w, r, "https://evil.com/user/MS4wLjABAAAA_user123", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	})
	ctx := context.Background()

	// 1. Unknown domain and non-short URL without sec_uid must make 0 outbound requests.
	before := totalHits.Load()
	for _, raw := range []string{
		"https://evil.com/user/MS4wLjABAAAA_user123",
		"https://evil.douyin.com/user/MS4wLjABAAAA_user123",
		"https://www.douyin.com/discover",
		"https://www.bilibili.com/video/BV1xx411c7mD",
	} {
		_, err := parser.Parse(ctx, &registry.ParseRequest{URL: raw})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Errorf("Parse(%q): expected CodeBadRequest, got %v", raw, err)
		}
	}
	if delta := totalHits.Load() - before; delta != 0 {
		t.Errorf("expected 0 outbound requests for unknown/non-profile URLs, got %d", delta)
	}

	// 2. Short link redirecting to external domain is blocked with 0 hits to evil.com and 0 cookie leaks.
	_, err := parser.Parse(ctx, &registry.ParseRequest{URL: "https://v.douyin.com/to_evil/"})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected CodeBadRequest on external redirect, got %v", err)
	}
	if evilHits.Load() != 0 {
		t.Errorf("expected 0 requests to evil.com, got %d", evilHits.Load())
	}
	if shortCookieLeaks.Load() != 0 {
		t.Errorf("expected 0 cookie leaks to v.douyin.com, got %d", shortCookieLeaks.Load())
	}
}
