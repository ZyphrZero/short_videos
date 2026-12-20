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

func TestParse_SessionStoreFallbackAndCookiePriority(t *testing.T) {
	const secUID = "MS4wLjABAAAA_qr_session_home_1"
	t.Setenv("DOUYIN_COOKIE", "")

	store := douyin.NewSessionStore(t.TempDir())
	if err := store.Save([]douyin.CDPCookie{
		{Name: "sessionid", Value: "qr_sess_token_abc", Domain: ".douyin.com", Path: "/", Secure: true, HTTPOnly: true},
		{Name: "ttwid", Value: "qr_ttwid_xyz", Domain: ".douyin.com", Path: "/"},
	}, &douyin.AuthUserSummary{UserID: "u_qr_1", Nickname: "扫码测试用户"}); err != nil {
		t.Fatalf("store.Save failed: %v", err)
	}

	var observedCookies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		if origHost == "www.douyin.com" && r.URL.Path == "/aweme/v1/web/aweme/post/" {
			observedCookies = append(observedCookies, r.Header.Get("Cookie"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"has_more": 0,
				"max_cursor": 0,
				"aweme_list": [
					{
						"aweme_id": "7351000000000000099",
						"desc": "扫码会话复用主页测试",
						"create_time": 1735660800,
						"author": {"uid": "1001", "sec_uid": "` + secUID + `", "nickname": "主页作者"},
						"images": [{"url_list": ["https://p3-sign.douyinpic.com/qr_home.jpg"]}]
					}
				]
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	zeroDelay := time.Duration(0)
	parser := NewWithOptions(Options{
		Client:       httpxtest.NewHostRewriteClient(srv),
		PageDelay:    &zeroDelay,
		SessionStore: store,
	})

	// 1. DOUYIN_COOKIE empty & req.Cookie empty -> falls back to QR SessionStore.
	res1, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.douyin.com/user/" + secUID,
	})
	if err != nil {
		t.Fatalf("Parse with QR SessionStore fallback failed: %v", err)
	}
	items1, ok := res1.CustomData.([]*contract.MediaData)
	if !ok || len(items1) != 1 {
		t.Fatalf("expected 1 MediaData item, got %T (%v)", res1.CustomData, res1.CustomData)
	}
	if len(observedCookies) != 1 || !strings.Contains(observedCookies[0], "sessionid=qr_sess_token_abc") {
		t.Fatalf("expected QR SessionStore cookie to be sent, got %v", observedCookies)
	}

	// 2. DOUYIN_COOKIE set, req.Cookie empty -> SessionStore still takes priority over DOUYIN_COOKIE.
	t.Setenv("DOUYIN_COOKIE", "sessionid=env_fallback_cookie")
	if _, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.douyin.com/user/" + secUID,
	}); err != nil {
		t.Fatalf("Parse with SessionStore > DOUYIN_COOKIE failed: %v", err)
	}
	if len(observedCookies) != 2 || !strings.Contains(observedCookies[1], "sessionid=qr_sess_token_abc") {
		t.Fatalf("expected SessionStore to beat DOUYIN_COOKIE, got %q", observedCookies[1])
	}

	// 3. Explicit req.Cookie takes highest priority over both SessionStore and DOUYIN_COOKIE.
	if _, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL:    "https://www.douyin.com/user/" + secUID,
		Cookie: "sessionid=explicit_req_cookie",
	}); err != nil {
		t.Fatalf("Parse with req.Cookie priority failed: %v", err)
	}
	if len(observedCookies) != 3 || observedCookies[2] != "sessionid=explicit_req_cookie" {
		t.Fatalf("expected explicit req.Cookie priority, got %q", observedCookies[2])
	}
}

func TestParse_ControlCharCookieRejectionAndUntrustedPostEndpointGating(t *testing.T) {
	const secUID = "MS4wLjABAAAA_sec_gate_test_1"
	t.Setenv("DOUYIN_COOKIE", "sessionid=env_valid_cookie")

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	zeroDelay := time.Duration(0)
	parser := NewWithOptions(Options{
		Client:    httpxtest.NewHostRewriteClient(srv),
		PageDelay: &zeroDelay,
	})

	// 1. Explicit req.Cookie carrying control chars (< 0x20 or 0x7f) must be rejected with 401 and 0 outbound hits.
	for _, badCookie := range []string{
		"sessionid=abc\r\nX-Injected: 1",
		"sessionid=abc\x00def",
		"sessionid=abc\x07bell",
		"sessionid=abc\x1funitsep",
		"sessionid=abc\x7fdel",
	} {
		_, err := parser.Parse(context.Background(), &registry.ParseRequest{
			URL:    "https://www.douyin.com/user/" + secUID,
			Cookie: badCookie,
		})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeUnauthorized {
			t.Errorf("Parse(badCookie=%q): expected 401 AppError, got %v", badCookie, err)
		}
	}

	// 2. sanitizeHeaderValue must strip all control chars < 0x20 and 0x7f.
	if got := sanitizeHeaderValue("a\x00b\x07c\x09d\x1fe\x7ff\r\ng"); got != "abcdefg" {
		t.Errorf("sanitizeHeaderValue stripped unexpectedly: got %q, want %q", got, "abcdefg")
	}

	// 3. Untrusted / non-HTTPS / short-link custom PostEndpoint must be blocked by AllowsCredentials with 0 outbound hits.
	for _, untrustedEP := range []string{
		"https://evil.com/aweme/v1/web/aweme/post/",
		"http://www.douyin.com/aweme/v1/web/aweme/post/",
		"https://v.douyin.com/aweme/v1/web/aweme/post/",
		"https://evil.douyin.com/aweme/v1/web/aweme/post/",
	} {
		p := NewWithOptions(Options{
			Client:       httpxtest.NewHostRewriteClient(srv),
			PostEndpoint: untrustedEP,
			PageDelay:    &zeroDelay,
		})
		_, err := p.Parse(context.Background(), &registry.ParseRequest{
			URL:    "https://www.douyin.com/user/" + secUID,
			Cookie: "sessionid=valid_cookie_123",
		})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeUnauthorized {
			t.Errorf("untrusted PostEndpoint %q: expected 401 AppError, got %v", untrustedEP, err)
		}
	}

	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 outbound hits for control-char cookies and untrusted PostEndpoints, got %d", got)
	}
}

func TestParse_Argus403AutoUpgradesToSameOriginBrowserEvalAndRespectsCookiePriority(t *testing.T) {
	const secUID = "MS4wLjABAAAA_argus_cdp_upgrade_1"
	t.Setenv("DOUYIN_COOKIE", "")

	store := douyin.NewSessionStore(t.TempDir())
	if err := store.Save([]douyin.CDPCookie{
		{Name: "sessionid", Value: "qr_sess_argus_ok", Domain: ".douyin.com", Path: "/", Secure: true, HTTPOnly: true},
		{Name: "UIFID", Value: "uifid_token_123", Domain: ".douyin.com", Path: "/", Secure: true},
	}, &douyin.AuthUserSummary{UserID: "u_argus", Nickname: "扫码用户"}); err != nil {
		t.Fatalf("store.Save failed: %v", err)
	}

	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("Blocked by ArgusSecurityPlugin Uifid Not Found"))
	}))
	defer srv.Close()

	var (
		evalCalls       int
		capturedTarget  string
		capturedHdr     string
		capturedCookies []douyin.CDPCookie
	)
	zeroDelay := time.Duration(0)
	parser := NewWithOptions(Options{
		Client:            httpxtest.NewHostRewriteClient(srv),
		PageDelay:         &zeroDelay,
		SessionStore:      store,
		EnableBrowserAuth: true,
		BrowserEval: func(ctx context.Context, targetURL, cookieHeader string, cdpCookies []douyin.CDPCookie, asyncJSExpr string) (string, error) {
			evalCalls++
			capturedTarget = targetURL
			capturedHdr = cookieHeader
			capturedCookies = cdpCookies
			return `{
				"http_status": 200,
				"status_code": 0,
				"has_more": true,
				"max_cursor": 1797180904000,
				"has_aweme_list": true,
				"aweme_list": [
					{
						"aweme_id": "7718872194121511589",
						"desc": "同源 bdms 签名拉取成功",
						"create_time": 1735660800,
						"author": {"uid": "10001", "sec_uid": "` + secUID + `", "nickname": "测试作者"},
						"images": [{"url_list": ["https://p3-sign.douyinpic.com/cdp_ok.jpg"]}]
					}
				]
			}`, nil
		},
	})

	// 1. SessionStore credentials: injects structured CDPCookies on Argus 403 upgrade.
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.douyin.com/user/" + secUID,
	})
	if err != nil {
		t.Fatalf("Parse failed after Argus 403 -> BrowserEval upgrade: %v", err)
	}
	if evalCalls != 1 {
		t.Fatalf("expected 1 BrowserEval call, got %d", evalCalls)
	}
	if capturedTarget != "https://www.douyin.com/user/"+secUID {
		t.Errorf("unexpected CDP targetURL: %q", capturedTarget)
	}
	if len(capturedCookies) == 0 {
		t.Errorf("expected structured SessionStore CDPCookies to be passed, got empty")
	}
	items, ok := res.CustomData.([]*contract.MediaData)
	if !ok || len(items) != 1 || items[0].Title != "同源 bdms 签名拉取成功" {
		t.Fatalf("unexpected parsed items: %+v", res.CustomData)
	}

	// 2. Explicit request cookie override: must NOT leak/mix SessionStore CDPCookies into BrowserEval.
	if _, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL:    "https://www.douyin.com/user/" + secUID,
		Cookie: "sessionid=override_explicit_token",
	}); err != nil {
		t.Fatalf("Parse with explicit req.Cookie failed: %v", err)
	}
	if len(capturedCookies) != 0 {
		t.Errorf("expected nil CDPCookies when explicit req.Cookie is supplied, got %d cookies", len(capturedCookies))
	}
	if capturedHdr != "sessionid=override_explicit_token" {
		t.Errorf("expected explicit req.Cookie header, got %q", capturedHdr)
	}
}

func TestParse_BareDouyinUniqueIDRejectedAndSelfProfileResolution(t *testing.T) {
	const selfSecUID = "MS4wLjABAAAA_mock_self_user_001"
	t.Setenv("DOUYIN_COOKIE", "sessionid=self_test_cookie")

	var outboundHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outboundHits.Add(1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case origHost == "www.douyin.com" && r.URL.Path == "/aweme/v1/web/user/profile/self/":
			_, _ = w.Write([]byte(`{"status_code":0,"user":{"uid":"10001","sec_uid":"` + selfSecUID + `","nickname":"测试作者"}}`))
		case origHost == "www.douyin.com" && r.URL.Path == "/aweme/v1/web/aweme/post/":
			if got := r.URL.Query().Get("sec_user_id"); got != selfSecUID {
				t.Errorf("sec_user_id = %q, want %q", got, selfSecUID)
			}
			_, _ = w.Write([]byte(`{"status_code":0,"has_more":0,"max_cursor":0,"aweme_list":[{"aweme_id":"7700000000000000001","desc":"我的主页作品","create_time":1735660800,"author":{"uid":"10001","sec_uid":"` + selfSecUID + `","nickname":"测试作者"},"images":[{"url_list":["https://p3-sign.douyinpic.com/self1.jpg"]}]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	zeroDelay := time.Duration(0)
	parser := NewWithOptions(Options{
		Client:    httpxtest.NewHostRewriteClient(srv),
		PageDelay: &zeroDelay,
	})

	// 1. Bare numeric Douyin ID (e.g. "618554732") must return 400 BadRequest with 0 outbound calls.
	for _, nonSecUID := range []string{"618554732", "my_douyin_account"} {
		_, err := parser.Parse(context.Background(), &registry.ParseRequest{ID: nonSecUID})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Fatalf("Parse(ID=%q): expected 400 BadRequest, got %v", nonSecUID, err)
		}
	}
	if got := outboundHits.Load(); got != 0 {
		t.Fatalf("expected 0 outbound calls for bare non-sec_uid inputs, got %d", got)
	}

	// 2. `self` and `https://www.douyin.com/user/self` resolve current authenticated user's sec_uid and fetch works.
	for _, req := range []*registry.ParseRequest{
		{ID: "self"},
		{URL: "https://www.douyin.com/user/self"},
	} {
		res, err := parser.Parse(context.Background(), req)
		if err != nil {
			t.Fatalf("Parse(%+v) failed: %v", req, err)
		}
		items, ok := res.CustomData.([]*contract.MediaData)
		if !ok || len(items) != 1 || items[0].Title != "我的主页作品" {
			t.Fatalf("unexpected self works: %+v", res.CustomData)
		}
	}
}

func TestParse_DouyinAccountIDLookupViaCDPAndExactNotFound(t *testing.T) {
	const (
		anchorSelfSecUID = "MS4wLjABAAAA_self_anchor_001"
		targetSecUID     = "MS4wLjABAAAAY6Qwlsihn2FMHkGABTlwOQvKDZXTmnWKz1UXEhTn_4E"
	)
	t.Setenv("DOUYIN_COOKIE", "sessionid=acct_lookup_cookie")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		if origHost == "www.douyin.com" && r.URL.Path == "/aweme/v1/web/user/profile/self/" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status_code":0,"user":{"sec_uid":"` + anchorSelfSecUID + `"}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	var capturedAnchor string
	var capturedJS string
	zeroDelay := time.Duration(0)
	parser := NewWithOptions(Options{
		Client:            httpxtest.NewHostRewriteClient(srv),
		PageDelay:         &zeroDelay,
		EnableBrowserAuth: true,
		BrowserEval: func(ctx context.Context, targetURL, cookieHeader string, cdpCookies []douyin.CDPCookie, asyncJSExpr string) (string, error) {
			capturedAnchor = targetURL
			capturedJS = asyncJSExpr
			if strings.Contains(asyncJSExpr, `"618554732"`) {
				return `{
					"resolved_sec_uid": "` + targetSecUID + `",
					"http_status": 200,
					"status_code": 0,
					"has_more": true,
					"max_cursor": 1790000000000,
					"has_aweme_list": true,
					"aweme_list": [
						{
							"aweme_id": "7700000000000000732",
							"desc": "抖音号精确匹配作品",
							"create_time": 1735660800,
							"author": {"uid": "83563846448", "sec_uid": "` + targetSecUID + `", "nickname": "GRZB"},
							"images": [{"url_list": ["https://p3-sign.douyinpic.com/grzb1.jpg"]}]
						}
					]
				}`, nil
			}
			return `{"user_not_found": true, "http_status": 200, "aweme_list": []}`, nil
		},
	})

	// 1. Exact Douyin account ID ("@618554732" -> "618554732") resolves sec_uid and returns works + pagination.sec_uid.
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{ID: "@618554732"})
	if err != nil {
		t.Fatalf("Parse(@618554732) failed: %v", err)
	}
	if capturedAnchor != "https://www.douyin.com/user/"+anchorSelfSecUID {
		t.Errorf("expected fast self profile anchor URL, got %q", capturedAnchor)
	}
	if !strings.Contains(capturedJS, `"618554732"`) {
		t.Errorf("expected normalized accountId in JS")
	}
	pag, ok := res.ExtraFields["pagination"].(Pagination)
	if !ok || pag.SecUID != targetSecUID || !pag.HasMore {
		t.Fatalf("expected pagination.SecUID=%q, got %+v", targetSecUID, res.ExtraFields["pagination"])
	}

	// 2. Non-existent Douyin account ID returns 404 NotFound (never mismatched to similar accounts).
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{ID: "nonexistent_account_999"})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 NotFound for unmatched account ID, got %v", err)
	}
}

func TestParse_EnrichesZeroVideoPlayCountViaCookieFreeAID392139AndOmitsMaskedGalleryZero(t *testing.T) {
	const (
		secUID = "MS4wLjABAAAA_enrich_play_count_1"
		vidID  = "7676367575256706929"
		imgID  = "7593409182155691173"
	)
	t.Setenv("DOUYIN_COOKIE", "sessionid=secret_session_must_not_leak")

	var detailCalls atomic.Int32
	var detailCookieLeaks atomic.Int32
	var imgDetailCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case origHost == "www.douyin.com" && r.URL.Path == "/aweme/v1/web/aweme/post/":
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"has_more": 0,
				"max_cursor": 0,
				"aweme_list": [
					{
						"aweme_id": "` + vidID + `",
						"desc": "他人主页视频",
						"create_time": 1735660800,
						"author": {"uid": "83563846448", "sec_uid": "` + secUID + `", "nickname": "GRZB"},
						"statistics": {"play_count": 0, "digg_count": 4550, "comment_count": 105},
						"video": {
							"duration": 10000,
							"play_addr": {"url_list": ["https://v3-web.douyinvod.com/play/v1.mp4"]}
						}
					},
					{
						"aweme_id": "` + imgID + `",
						"desc": "他人主页图集",
						"create_time": 1735660700,
						"author": {"uid": "83563846448", "sec_uid": "` + secUID + `", "nickname": "GRZB"},
						"statistics": {"play_count": 0, "digg_count": 204782, "comment_count": 844},
						"images": [{"url_list": ["https://p3-sign.douyinpic.com/img1.jpg"]}]
					}
				]
			}`))
		case origHost == "api.amemv.com" && r.URL.Path == "/aweme/v1/aweme/detail/":
			detailCalls.Add(1)
			if r.Header.Get("Cookie") != "" {
				detailCookieLeaks.Add(1)
			}
			if r.URL.Query().Get("aweme_id") == imgID {
				imgDetailCalls.Add(1)
			}
			if r.URL.Query().Get("aid") != "392139" {
				t.Errorf("expected aid=392139, got %q", r.URL.Query().Get("aid"))
			}
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": "` + vidID + `",
					"statistics": {"play_count": 41924, "digg_count": 4550}
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	zeroDelay := time.Duration(0)
	parser := NewWithOptions(Options{
		Client:    httpxtest.NewHostRewriteClient(srv),
		PageDelay: &zeroDelay,
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{ID: secUID})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if detailCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 detail call (video only), got %d", detailCalls.Load())
	}
	if imgDetailCalls.Load() != 0 {
		t.Fatalf("expected 0 detail calls for image gallery, got %d", imgDetailCalls.Load())
	}
	if detailCookieLeaks.Load() != 0 {
		t.Fatalf("expected 0 Cookie headers leaked to api.amemv.com, got %d", detailCookieLeaks.Load())
	}

	items := res.CustomData.([]*contract.MediaData)
	vidStats := items[0].Extra["statistics"].(*contract.Statistics)
	if vidStats.PlayCount == nil || *vidStats.PlayCount != 41924 {
		t.Fatalf("expected enriched video play_count=41924, got %+v", vidStats)
	}
	imgStats := items[1].Extra["statistics"].(*contract.Statistics)
	if imgStats.PlayCount != nil {
		t.Fatalf("expected masked gallery play_count omitted (nil), got %d", *imgStats.PlayCount)
	}
	if imgStats.DiggCount == nil || *imgStats.DiggCount != 204782 {
		t.Fatalf("expected gallery digg_count=204782 preserved, got %+v", imgStats)
	}
}
