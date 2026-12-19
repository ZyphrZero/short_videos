package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

type mockPlatform struct {
	name    string
	domains []string
	fn      func(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error)
}

func (m *mockPlatform) Info() registry.PlatformInfo {
	return registry.PlatformInfo{
		Name:           m.name,
		Label:          m.name,
		Domains:        m.domains,
		SupportedTypes: []string{contract.MediaTypeVideo},
	}
}

func (m *mockPlatform) Parse(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
	if m.fn != nil {
		return m.fn(ctx, req)
	}
	md := contract.NewMediaData()
	md.Title = m.name + "|" + req.Mode + "|" + req.ID + "|" + req.URL
	md.URL = "https://cdn.example.com/" + m.name + ".mp4"
	return registry.NewMediaResult(md), nil
}

func newSilentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestServerMiddlewaresAuthRateLimitAndRoutes(t *testing.T) {
	reg := registry.New()
	allNames := []struct {
		name    string
		domains []string
	}{
		{"douyinhome", []string{"douyin.com/user/"}},
		{"douyin", []string{"douyin.com", "iesdouyin.com"}},
		{"kuaishou", []string{"kuaishou.com", "kwai.com"}},
		{"xiaohongshu", []string{"xiaohongshu.com", "xhslink.com"}},
		{"bilibili", []string{"bilibili.com", "b23.tv"}},
		{"weibo", []string{"weibo.com", "weibo.cn", "t.cn"}},
		{"toutiao", []string{"toutiao.com"}},
		{"pipixia", []string{"pipix.com"}},
		{"pipigx", []string{"ippzone.com", "pipigx.com"}},
		{"zuiyou", []string{"izuiyou.com", "xiaochuankeji.cn"}},
		{"netease", []string{"music.163.com", "163cn.tv"}},
		{"doubao", []string{"doubao.com"}},
		{"jimeng", []string{"jimeng.jianying.com"}},
	}
	for _, item := range allNames {
		reg.MustRegister(&mockPlatform{name: item.name, domains: item.domains})
	}
	reg.RegisterAlias("panic-test", "douyin")
	_ = reg.Register(&mockPlatform{
		name: "panicker",
		fn: func(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
			panic("simulated parser crash")
		},
	})

	srv, err := New(Dependencies{
		Config: Config{
			APIKey:         "test-secret-key",
			RateLimitRPS:   100,
			RateLimitBurst: 3,
		},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srv.Handler()

	// 1. CORS OPTIONS preflight -> HTTP 204 No Content without needing API key
	optReq := httptest.NewRequest(http.MethodOptions, "/api/v1/parse", nil)
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, optReq)
	if optRec.Code != http.StatusNoContent {
		t.Fatalf("expected OPTIONS 204, got %d", optRec.Code)
	}

	// 2. /healthz bypasses X-API-Key auth
	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthRec := httptest.NewRecorder()
	h.ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK || !strings.Contains(healthRec.Body.String(), `"code":200`) {
		t.Fatalf("expected /healthz 200, got %d: %s", healthRec.Code, healthRec.Body.String())
	}

	// 3. Missing/wrong X-API-Key -> code:401 and strict data:[]
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/v1/platforms", nil)
	unauthReq.RemoteAddr = "203.0.113.10:12345"
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	if !strings.Contains(unauthRec.Body.String(), `"code":401`) || !strings.Contains(unauthRec.Body.String(), `"data":[]`) {
		t.Fatalf("expected code:401 and data:[], got %s", unauthRec.Body.String())
	}

	// 4. POST JSON with large 19-digit integer ID preserves full string precision + X-API-Key passes
	postBody := bytes.NewBufferString(`{"url":"https://www.douyin.com/video/7345678901234567891","id":7345678901234567891}`)
	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse", postBody)
	postReq.RemoteAddr = "198.51.100.1:1000"
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("X-API-Key", "test-secret-key")
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, postReq)
	if !strings.Contains(postRec.Body.String(), "7345678901234567891") {
		t.Fatalf("expected 19-digit ID preserved without float64 loss, got %s", postRec.Body.String())
	}

	// 4b. Verify new consolidated /api/doubao/api.php route accepts POST {"share_id":"..."} and X-Tt-Token-Supplement header
	var capturedTokenSupp string
	doubaoSrvReg := registry.New()
	doubaoSrvReg.MustRegister(&mockPlatform{
		name:    "doubao",
		domains: []string{"doubao.com"},
		fn: func(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
			capturedTokenSupp = req.Param("token_supplement", "")
			md := contract.NewMediaData()
			md.Title = "doubao_share:" + req.ID
			md.URL = "https://cdn.example.com/doubao_orig.mp4"
			return registry.NewMediaResult(md), nil
		},
	})
	doubaoSrv, _ := New(Dependencies{
		Config:   Config{RateLimitRPS: 0},
		Registry: doubaoSrvReg,
		Logger:   newSilentLogger(),
	})
	dbReq := httptest.NewRequest(http.MethodPost, "/api/doubao/api.php", bytes.NewBufferString(`{"share_id":"a27174e7c9908"}`))
	dbReq.Header.Set("Content-Type", "application/json")
	dbReq.Header.Set("X-Tt-Token-Supplement", "supp_token_test_val")
	dbRec := httptest.NewRecorder()
	doubaoSrv.Handler().ServeHTTP(dbRec, dbReq)
	if dbRec.Code != http.StatusOK || !strings.Contains(dbRec.Body.String(), "doubao_share:a27174e7c9908") {
		t.Fatalf("expected /api/doubao/api.php share_id dispatch to succeed, got %d: %s", dbRec.Code, dbRec.Body.String())
	}
	if capturedTokenSupp != "supp_token_test_val" {
		t.Errorf("expected X-Tt-Token-Supplement injected into req.Params, got %q", capturedTokenSupp)
	}

	// 5. All legacy PHP/Python routes are mounted and dispatch with valid platform URLs & expected Mode
	platformSampleURLs := map[string]string{
		"douyin":      "https://www.douyin.com/video/7350000000000000001",
		"douyinhome":  "https://www.douyin.com/user/MS4wLjABAAAA12345",
		"kuaishou":    "https://www.kuaishou.com/short-video/3x9876543210987",
		"xiaohongshu": "https://www.xiaohongshu.com/explore/66112233445566778899aabb",
		"bilibili":    "https://www.bilibili.com/video/BV1xx411c7mD",
		"weibo":       "https://weibo.com/tv/show/1034:5028912345678901",
		"toutiao":     "https://www.toutiao.com/video/7421234567890123456",
		"pipixia":     "https://h5.pipix.com/item/7330000000000000002",
		"pipigx":      "https://h5.pipigx.com/pp/post/12345678",
		"zuiyou":      "https://h5.izuiyou.com/post/66667777",
		"netease":     "https://music.163.com/song?id=1901371647",
		"doubao":      "https://www.doubao.com/thread/xfWrXeAkpf70HCdZq",
		"jimeng":      "https://jimeng.jianying.com/ai-tool/work/7401234567890123456",
	}
	for _, lr := range DefaultLegacyRoutes {
		sampleURL, ok := platformSampleURLs[lr.Platform]
		if !ok {
			t.Fatalf("missing sample URL for legacy route platform %q", lr.Platform)
		}
		req := httptest.NewRequest(http.MethodGet, lr.Path+"?url="+url.QueryEscape(sampleURL), nil)
		req.RemoteAddr = "198.51.100.99:2000"
		srvNoLimit, _ := New(Dependencies{
			Config:   Config{RateLimitRPS: 0},
			Registry: reg,
			Logger:   newSilentLogger(),
		})
		rec := httptest.NewRecorder()
		srvNoLimit.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("legacy route %s returned HTTP %d", lr.Path, rec.Code)
		}
		var env map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env["code"] != float64(200) {
			t.Errorf("legacy route %s unexpected payload: %s", lr.Path, rec.Body.String())
		}
		if lr.Mode != "" {
			dataMap, _ := env["data"].(map[string]any)
			if title, _ := dataMap["title"].(string); !strings.Contains(title, lr.Platform+"|"+lr.Mode+"|") {
				t.Errorf("legacy route %s did not forward Mode=%q: title=%q", lr.Path, lr.Mode, title)
			}
		}
	}

	// 6. Panic recovery returns clean 500 JSON with data:[]
	panicReq := httptest.NewRequest(http.MethodGet, "/api/v1/parse/panicker?url=https://example.com/1", nil)
	panicReq.RemoteAddr = "198.51.100.77:3000"
	panicReq.Header.Set("X-API-Key", "test-secret-key")
	panicRec := httptest.NewRecorder()
	h.ServeHTTP(panicRec, panicReq)
	if !strings.Contains(panicRec.Body.String(), `"code":500`) || !strings.Contains(panicRec.Body.String(), `"data":[]`) {
		t.Errorf("expected panic recovery 500 with data:[], got %s", panicRec.Body.String())
	}

	// 7. Rate limiter triggers 429 with data:[] when burst (3) is exhausted from same IP
	limitedIP := "203.0.113.55:9999"
	got429 := false
	for i := 0; i < 6; i++ {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/platforms", nil)
		r.RemoteAddr = limitedIP
		r.Header.Set("X-API-Key", "test-secret-key")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if strings.Contains(w.Body.String(), `"code":429`) && strings.Contains(w.Body.String(), `"data":[]`) {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Error("expected rate limiter to return code:429 with data:[] after exceeding burst")
	}
}

func TestNewDefaultRegistryAll13PlatformsAndRoutes(t *testing.T) {
	reg := NewDefaultRegistry(nil)
	list := reg.List()
	if len(list) != 13 {
		t.Fatalf("expected 13 registered platforms, got %d", len(list))
	}

	srv, err := New(Dependencies{
		Config:   Config{RateLimitRPS: 0},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srv.Handler()

	// 1. /api/v1/platforms reports all 13 platforms
	platReq := httptest.NewRequest(http.MethodGet, "/api/v1/platforms", nil)
	platRec := httptest.NewRecorder()
	h.ServeHTTP(platRec, platReq)
	if platRec.Code != http.StatusOK || !strings.Contains(platRec.Body.String(), `"count":13`) {
		t.Fatalf("expected count:13 in /api/v1/platforms, got %s", platRec.Body.String())
	}

	// 2. Verify URL auto-detection matches all 13 platforms accurately
	detectCases := []struct {
		input string
		want  string
	}{
		{"https://www.douyin.com/user/MS4wLjABAAAA12345", "douyinhome"},
		{"https://www.douyin.com/user/MS4wLjABAAAA12345?modal_id=7345678901234567891", "douyin"},
		{"7.79 复制打开抖音 https://v.douyin.com/iY123abc/ 看看", "douyin"},
		{"https://v.kuaishou.com/abc123", "kuaishou"},
		{"https://www.xiaohongshu.com/explore/65a1b2c3", "xiaohongshu"},
		{"https://b23.tv/BV1xx411c7mD", "bilibili"},
		{"https://weibo.com/tv/show/1034:123456", "weibo"},
		{"https://m.toutiao.com/is/i8x123/", "toutiao"},
		{"https://h5.pipix.com/s/abc123/", "pipixia"},
		{"https://h5.pipigx.com/pp/post/12345", "pipigx"},
		{"https://share.xiaochuankeji.cn/hybrid/share/post?pid=123", "zuiyou"},
		{"https://163cn.tv/abc123", "netease"},
		{"https://www.doubao.com/thread/abc123", "doubao"},
		{"https://jimeng.jianying.com/s/abc123", "jimeng"},
	}
	for _, tc := range detectCases {
		p, _, ok := reg.Detect(tc.input)
		if !ok || p == nil || p.Info().Name != tc.want {
			got := "<nil>"
			if p != nil {
				got = p.Info().Name
			}
			t.Errorf("Detect(%q) = %s (ok=%v), want %s", tc.input, got, ok, tc.want)
		}
	}

	// 3. Verify missing parameter on modern & all legacy endpoints returns HTTP 200 + code:400/401 + data:[] (never 404)
	endpoints := []string{"/api/v1/parse", "/api/sv.php"}
	for _, info := range list {
		endpoints = append(endpoints, "/api/v1/parse/"+info.Name)
	}
	for _, lr := range DefaultLegacyRoutes {
		endpoints = append(endpoints, lr.Path)
	}
	for _, ep := range endpoints {
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("endpoint %s without params returned HTTP %d, expected HTTP 200", ep, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"data":[]`) {
			t.Errorf("endpoint %s failure response missing strict data:[]: %s", ep, rec.Body.String())
		}
	}
}

func TestServerSinglePlatformRoutesRejectInvalidDomainsBeforeParser(t *testing.T) {
	var parserCalls atomic.Int32
	reg := registry.New()
	for _, name := range []string{"douyin", "bilibili", "pipigx", "weibo", "kuaishou"} {
		platName := name
		reg.MustRegister(&mockPlatform{
			name: platName,
			fn: func(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
				parserCalls.Add(1)
				md := contract.NewMediaData()
				md.Title = platName + ":" + req.ID + ":" + req.URL
				md.URL = "https://cdn.example.com/" + platName + ".mp4"
				return registry.NewMediaResult(md), nil
			},
		})
	}

	srv, err := New(Dependencies{
		Config:   Config{RateLimitRPS: 0},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srv.Handler()

	blockedPaths := []string{
		"/api/v1/parse/douyin?url=" + url.QueryEscape("https://example.com/item/1"),
		"/api/v1/parse/douyin?url=" + url.QueryEscape("https://evil-bilibili.com/video/BV1xx411c7mD"),
		"/api/bilibili/bilibili.php?url=" + url.QueryEscape("https://example.com/item/1"),
		"/api/bilibili/bilibili.php?url=" + url.QueryEscape("https://evil-bilibili.com/video/BV1xx411c7mD"),
		"/api/pipigx.php?url=" + url.QueryEscape("https://example.com/item/1") + "&pid=123456",
		"/api/weibo.php?url=" + url.QueryEscape("https://f.video.weibocdn.com/0001.mp4"),
		"/api/kuaishou/ksjx.php?url=" + url.QueryEscape("https://fake-kuaishou.net/short-video/3x123"),
	}

	for _, target := range blockedPaths {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s returned HTTP %d, want 200", target, rec.Code)
		}
		var env map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("GET %s invalid JSON: %v (%s)", target, err, rec.Body.String())
		}
		if env["code"] != float64(contract.CodeBadRequest) {
			t.Errorf("GET %s code = %v, want 400 (body=%s)", target, env["code"], rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"data":[]`) {
			t.Errorf("GET %s expected data:[], got %s", target, rec.Body.String())
		}
	}

	if got := parserCalls.Load(); got != 0 {
		t.Fatalf("expected 0 parser invocations for blocked domains, got %d", got)
	}

	// Explicit ID without URL must still reach the parser.
	idReq := httptest.NewRequest(http.MethodGet, "/api/v1/parse/bilibili?id=BV1xx411c7mD", nil)
	idRec := httptest.NewRecorder()
	h.ServeHTTP(idRec, idReq)
	if idRec.Code != http.StatusOK || !strings.Contains(idRec.Body.String(), `"code":200`) {
		t.Fatalf("expected bare ID request to succeed, got %d: %s", idRec.Code, idRec.Body.String())
	}
	if got := parserCalls.Load(); got != 1 {
		t.Fatalf("expected 1 parser call for bare ID request, got %d", got)
	}
}

func TestServerRednoteAliasInitialStatePassthroughAndBodyLimit(t *testing.T) {
	var (
		capturedInitialState string
		capturedRedCookie    string
		capturedPlatCookie   string
		capturedCodec        string
		capturedImageFormat  string
		capturedDetectedCnt  string
		capturedURL          string
	)

	reg := registry.New()
	reg.MustRegister(&mockPlatform{
		name:    "xiaohongshu",
		domains: []string{"xiaohongshu.com", "rednote.com", "xhslink.com", "xhslink.cn"},
		fn: func(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
			capturedInitialState = req.Param("initial_state", "")
			capturedRedCookie = req.Param("rednote_cookie", "")
			capturedPlatCookie = req.Cookie
			capturedCodec = req.Param("codec", "")
			capturedImageFormat = req.Param("image_format", "")
			capturedDetectedCnt = req.Param("detected_url_count", "")
			capturedURL = req.URL

			md := contract.NewMediaData()
			md.Title = "xhs_state_ok"
			md.URL = "https://sns-video-bd.xhscdn.com/test.mp4"
			return registry.NewMediaResult(md), nil
		},
	})
	reg.RegisterAlias("rednote", "xiaohongshu")

	srv, err := New(Dependencies{
		Config:   Config{RateLimitRPS: 0},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srv.Handler()

	// 1. Root "/" advertises /api/v1/parse/batch and CORS exposes X-Rednote-Cookie
	rootReq := httptest.NewRequest(http.MethodGet, "/", nil)
	rootRec := httptest.NewRecorder()
	h.ServeHTTP(rootRec, rootReq)
	if !strings.Contains(rootRec.Body.String(), `"/api/v1/parse/batch"`) {
		t.Fatalf("expected root endpoints to include /api/v1/parse/batch, got %s", rootRec.Body.String())
	}
	if !strings.Contains(rootRec.Header().Get("Access-Control-Allow-Headers"), "X-Rednote-Cookie") {
		t.Fatalf("expected CORS allow headers to include X-Rednote-Cookie, got %q", rootRec.Header().Get("Access-Control-Allow-Headers"))
	}

	// 2. POST > 64 KiB nested JSON initial_state object via /api/v1/parse/rednote alias + X-Rednote-Cookie
	largePad := strings.Repeat("A", 90*1024) // ~90 KiB > old 64 KiB cap, < 1 MiB new default cap
	payload := `{"url":"www.rednote.com/explore/66112233445566778899aabb","codec":"h264","image_format":"original","initial_state":{"note":{"noteId":"66112233445566778899aabb","pad":"` + largePad + `"}}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/parse/rednote", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Platform-Cookie", "a1=xhs_cookie")
	req.Header.Set("X-Rednote-Cookie", "web_session=rednote_sess_1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"code":200`) {
		t.Fatalf("POST /api/v1/parse/rednote with 90KiB initial_state failed: %d %s", rec.Code, rec.Body.String())
	}
	if capturedURL != "https://www.rednote.com/explore/66112233445566778899aabb" {
		t.Errorf("unexpected capturedURL: %q", capturedURL)
	}
	if !strings.HasPrefix(capturedInitialState, `{"note":{"noteId":"66112233445566778899aabb"`) || len(capturedInitialState) < 90*1024 {
		t.Errorf("initial_state JSON object was not preserved accurately (len=%d)", len(capturedInitialState))
	}
	if capturedRedCookie != "web_session=rednote_sess_1" || capturedPlatCookie != "a1=xhs_cookie" {
		t.Errorf("cookie headers mismatch: plat=%q rednote=%q", capturedPlatCookie, capturedRedCookie)
	}
	if capturedCodec != "h264" || capturedImageFormat != "original" || capturedDetectedCnt != "1" {
		t.Errorf("params mismatch: codec=%q fmt=%q cnt=%q", capturedCodec, capturedImageFormat, capturedDetectedCnt)
	}

	// 3. Verify DefaultRegistry keeps platform count == 13 while registering "rednote" alias
	defReg := NewDefaultRegistry(nil)
	if len(defReg.List()) != 13 {
		t.Fatalf("expected 13 canonical platforms, got %d", len(defReg.List()))
	}
	if p, ok := defReg.Get("rednote"); !ok || p == nil || p.Info().Name != "xiaohongshu" {
		t.Fatalf("expected 'rednote' alias to resolve to xiaohongshu, got ok=%v p=%v", ok, p)
	}

	// 4. Custom MaxParseBodyBytes cap enforced cleanly with 400 + data:[]
	smallSrv, err := New(Dependencies{
		Config:   Config{RateLimitRPS: 0, MaxParseBodyBytes: 1024},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("smallSrv New failed: %v", err)
	}
	overReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse/rednote", strings.NewReader(payload))
	overReq.Header.Set("Content-Type", "application/json")
	overRec := httptest.NewRecorder()
	smallSrv.Handler().ServeHTTP(overRec, overReq)
	if overRec.Code != http.StatusOK || !strings.Contains(overRec.Body.String(), `"code":400`) || !strings.Contains(overRec.Body.String(), `"data":[]`) {
		t.Fatalf("expected oversized body to fail with code:400 and data:[], got %d %s", overRec.Code, overRec.Body.String())
	}
}

func TestServerBatchParseExtractOnlyConcurrencyLimitsAndAuth(t *testing.T) {
	var (
		parserCalls atomic.Int32
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
	)

	recordConcurrency := func() func() {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		return func() {
			inFlight.Add(-1)
		}
	}

	reg := registry.New()
	reg.MustRegister(
		&mockPlatform{
			name:    "xiaohongshu",
			domains: []string{"xiaohongshu.com", "rednote.com", "xhslink.com", "xhslink.cn"},
			fn: func(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
				parserCalls.Add(1)
				done := recordConcurrency()
				defer done()
				md := contract.NewMediaData()
				md.Title = "xhs|" + req.Quality + "|" + req.Param("codec", "") + "|" + req.Param("image_format", "") + "|" + req.Param("rednote_cookie", "")
				md.URL = "https://sns-video-bd.xhscdn.com/xhs.mp4"
				return registry.NewMediaResult(md), nil
			},
		},
		&mockPlatform{
			name:    "bilibili",
			domains: []string{"bilibili.com", "b23.tv"},
			fn: func(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
				parserCalls.Add(1)
				done := recordConcurrency()
				defer done()
				if strings.Contains(req.URL, "BV1missing00") {
					return nil, contract.ErrNotFound("稿件不存在")
				}
				md := contract.NewMediaData()
				md.Title = "bili_ok"
				md.URL = "https://upos-sz-mirrorcos.bilivideo.com/bili.mp4"
				return registry.NewMediaResult(md), nil
			},
		},
		&mockPlatform{
			name:    "douyin",
			domains: []string{"douyin.com", "v.douyin.com"},
			fn: func(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
				parserCalls.Add(1)
				done := recordConcurrency()
				defer done()
				md := contract.NewMediaData()
				md.Title = "dy_ok|" + req.Cookie
				md.URL = "https://v3-web.douyinvod.com/dy.mp4"
				return registry.NewMediaResult(md), nil
			},
		},
	)

	srv, err := New(Dependencies{
		Config: Config{
			APIKey:       "batch-secret",
			RateLimitRPS: 0,
		},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srv.Handler()

	// 1. Missing API key rejected by middleware with 401 + data:[]
	unauthReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse/batch", strings.NewReader(`{"text":"https://xhslink.com/a/1"}`))
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	if !strings.Contains(unauthRec.Body.String(), `"code":401`) || !strings.Contains(unauthRec.Body.String(), `"data":[]`) {
		t.Fatalf("expected 401 for unauthenticated batch call, got %s", unauthRec.Body.String())
	}

	// 2. Non-POST rejected with 400 + data:[]
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/parse/batch", nil)
	getReq.Header.Set("X-API-Key", "batch-secret")
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if !strings.Contains(getRec.Body.String(), `"code":400`) || !strings.Contains(getRec.Body.String(), `"data":[]`) {
		t.Fatalf("expected GET /api/v1/parse/batch to return code:400, got %s", getRec.Body.String())
	}

	// 3. extract_only: true performs 0 parser calls, preserves appearance order across urls[] + bare/http text, and deduplicates canonical URLs
	extractPayload := `{
		"extract_only": true,
		"urls": ["http://xhs.com/a/short1"],
		"text": "第一条裸链 xhslink.cn/o/bare1 重复短链 https://xhslink.com/a/short1 海外 www.rednote.com/explore/66112233445566778899aabb B站 https://b23.tv/BV1xx411c7mD"
	}`
	extReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse/batch", strings.NewReader(extractPayload))
	extReq.Header.Set("Content-Type", "application/json")
	extReq.Header.Set("X-API-Key", "batch-secret")
	extRec := httptest.NewRecorder()
	h.ServeHTTP(extRec, extReq)

	if parserCalls.Load() != 0 {
		t.Fatalf("extract_only must perform 0 parser calls, got %d", parserCalls.Load())
	}
	var extEnv struct {
		Code int `json:"code"`
		Data struct {
			Count int                `json:"count"`
			Items []batchExtractItem `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(extRec.Body.Bytes(), &extEnv); err != nil || extEnv.Code != contract.CodeOK {
		t.Fatalf("extract_only response invalid: err=%v body=%s", err, extRec.Body.String())
	}
	if extEnv.Data.Count != 4 || len(extEnv.Data.Items) != 4 {
		t.Fatalf("expected 4 deduplicated extracted items, got count=%d items=%+v", extEnv.Data.Count, extEnv.Data.Items)
	}
	wantURLs := []string{
		"https://xhslink.com/a/short1",
		"https://xhslink.cn/o/bare1",
		"https://www.rednote.com/explore/66112233445566778899aabb",
		"https://b23.tv/BV1xx411c7mD",
	}
	wantShorts := []bool{true, true, false, true}
	for i := range wantURLs {
		if extEnv.Data.Items[i].Index != i || extEnv.Data.Items[i].URL != wantURLs[i] || extEnv.Data.Items[i].IsShort != wantShorts[i] {
			t.Fatalf("item[%d] = %+v, want url=%q isShort=%v", i, extEnv.Data.Items[i], wantURLs[i], wantShorts[i])
		}
	}

	// 4. Over-10-items cap fails fast with 400 and 0 parser calls
	var eleven []string
	for i := 0; i < 11; i++ {
		eleven = append(eleven, "https://xhslink.com/a/item"+strings.Repeat("x", i+1))
	}
	overCapBody, _ := json.Marshal(map[string]any{"urls": eleven})
	capReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse/batch", bytes.NewReader(overCapBody))
	capReq.Header.Set("Content-Type", "application/json")
	capReq.Header.Set("X-API-Key", "batch-secret")
	capRec := httptest.NewRecorder()
	h.ServeHTTP(capRec, capReq)
	if !strings.Contains(capRec.Body.String(), `"code":400`) || !strings.Contains(capRec.Body.String(), `"data":[]`) {
		t.Fatalf("expected >10 batch items to fail with 400 + data:[], got %s", capRec.Body.String())
	}
	if parserCalls.Load() != 0 {
		t.Fatalf("expected 0 parser calls when exceeding 10-item cap, got %d", parserCalls.Load())
	}

	// 5. Concurrent batch execution: mixed successes, 404 item, invalid domain in urls[], semaphore <= 3, and shared params inheritance
	batchPayload := `{
		"urls": [
			"https://www.xhslink.cn/a/ok1",
			"https://evil.example.com/steal",
			"https://www.bilibili.com/video/BV1missing00",
			"www.rednote.com/explore/66112233445566778899aabb",
			"https://v.douyin.com/iY123abc/",
			"https://www.bilibili.com/video/BV1xx411c7mD"
		],
		"quality": "1080p",
		"codec": "h264",
		"image_format": "original"
	}`
	bReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse/batch", strings.NewReader(batchPayload))
	bReq.Header.Set("Content-Type", "application/json")
	bReq.Header.Set("X-API-Key", "batch-secret")
	bReq.Header.Set("X-Platform-Cookie", "plat_ck=1")
	bReq.Header.Set("X-Rednote-Cookie", "rn_ck=2")
	bRec := httptest.NewRecorder()
	h.ServeHTTP(bRec, bReq)

	var batchEnv struct {
		Code int `json:"code"`
		Data struct {
			Total     int `json:"total"`
			Succeeded int `json:"succeeded"`
			Failed    int `json:"failed"`
			Items     []struct {
				Index    int             `json:"index"`
				InputURL string          `json:"input_url"`
				Platform string          `json:"platform"`
				Code     int             `json:"code"`
				Msg      string          `json:"msg"`
				Data     json.RawMessage `json:"data"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bRec.Body.Bytes(), &batchEnv); err != nil || batchEnv.Code != contract.CodeOK {
		t.Fatalf("batch parse failed: err=%v body=%s", err, bRec.Body.String())
	}
	if batchEnv.Data.Total != 6 || batchEnv.Data.Succeeded != 4 || batchEnv.Data.Failed != 2 {
		t.Fatalf("unexpected batch counts: %+v", batchEnv.Data)
	}
	if gotMax := maxInFlight.Load(); gotMax > batchParseConcurrency {
		t.Fatalf("batch concurrency exceeded semaphore %d: maxInFlight=%d", batchParseConcurrency, gotMax)
	}
	// Evil URL at index 1 and missing Bilibili at index 2 must serialize data strictly as []
	if batchEnv.Data.Items[1].Code != contract.CodeBadRequest || strings.TrimSpace(string(batchEnv.Data.Items[1].Data)) != "[]" {
		t.Fatalf("expected item[1] evil URL code=400 data=[], got code=%d data=%s", batchEnv.Data.Items[1].Code, string(batchEnv.Data.Items[1].Data))
	}
	if batchEnv.Data.Items[2].Code != contract.CodeNotFound || strings.TrimSpace(string(batchEnv.Data.Items[2].Data)) != "[]" {
		t.Fatalf("expected item[2] missing video code=404 data=[], got code=%d data=%s", batchEnv.Data.Items[2].Code, string(batchEnv.Data.Items[2].Data))
	}
	// Successful items carry inherited params and full 3.0 MediaData
	if !strings.Contains(string(batchEnv.Data.Items[0].Data), `"title":"xhs|1080p|h264|original|rn_ck=2"`) {
		t.Fatalf("expected item[0] to inherit shared params, got %s", string(batchEnv.Data.Items[0].Data))
	}
	if !strings.Contains(string(batchEnv.Data.Items[4].Data), `"title":"dy_ok|plat_ck=1"`) {
		t.Fatalf("expected item[4] to inherit platform cookie, got %s", string(batchEnv.Data.Items[4].Data))
	}
}

func TestDecodeParseRequestPreservesCommentsDataJSON(t *testing.T) {
	body := `{
		"url": "https://www.xiaohongshu.com/explore/6ac624ab000000001403bb20",
		"initial_state": {"note": {"noteId": "6ac624ab000000001403bb20"}},
		"comments_data": [{"data": {"comments": [{"comment_id": "c1"}], "has_more": false}}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/parse/xiaohongshu", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	parsed, err := decodeParseRequest(req)
	if err != nil {
		t.Fatalf("decodeParseRequest failed: %v", err)
	}
	if got := parsed.Param("comments_data", ""); !strings.HasPrefix(got, "[{") || !strings.Contains(got, `"comment_id":"c1"`) {
		t.Fatalf("expected JSON array comments_data preserved verbatim, got %q", got)
	}
}

type stubQRAuthParser struct {
	mockPlatform
	loggedIn atomic.Bool
	closed   atomic.Bool
}

func (s *stubQRAuthParser) Close() error {
	s.closed.Store(true)
	return nil
}

func (s *stubQRAuthParser) CreateAuthQRCode(_ context.Context, site string) (any, error) {
	if site == "" {
		site = "auto"
	}
	return map[string]any{
		"session_id": "xhs_qr_test123",
		"site":       site,
		"status":     "waiting",
		"image_url":  "/api/v1/auth/xiaohongshu/qrcode/image?session_id=xhs_qr_test123",
	}, nil
}

func (s *stubQRAuthParser) GetAuthQRCodeStatus(_ context.Context, sessionID string) (any, error) {
	if sessionID != "xhs_qr_test123" {
		return nil, contract.ErrNotFound("会话不存在")
	}
	s.loggedIn.Store(true)
	return map[string]any{
		"session_id": sessionID,
		"status":     "confirmed",
		"logged_in":  true,
	}, nil
}

func (s *stubQRAuthParser) GetAuthQRCodeImage(sessionID string) ([]byte, error) {
	if sessionID != "xhs_qr_test123" {
		return nil, contract.ErrNotFound("二维码不存在")
	}
	return []byte("\x89PNG\r\n\x1a\nmockpng"), nil
}

func (s *stubQRAuthParser) GetAuthSession() any {
	return map[string]any{
		"logged_in":    s.loggedIn.Load(),
		"cookie_names": []string{"a1", "web_session"},
	}
}

func (s *stubQRAuthParser) LogoutAuthSession() error {
	s.loggedIn.Store(false)
	return nil
}

func TestAuthQRCodeRoutesAliasesAndAPIKeyGuard(t *testing.T) {
	reg := registry.New()
	xhsAuthStub := &stubQRAuthParser{
		mockPlatform: mockPlatform{name: "xiaohongshu"},
	}
	dyStub := &mockPlatform{name: "douyin"}
	reg.MustRegister(xhsAuthStub, dyStub)
	reg.RegisterAlias("xhs", "xiaohongshu")
	reg.RegisterAlias("rednote", "xiaohongshu")

	srv, err := New(Dependencies{
		Config: Config{
			APIKey:       "qr-secret-key",
			RateLimitRPS: -1,
		},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srv.Handler()

	// 1. Missing X-API-Key on auth endpoint -> 401
	unauthReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/xiaohongshu/qrcode/create", nil)
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, unauthReq)
	if !strings.Contains(unauthRec.Body.String(), `"code":401`) {
		t.Fatalf("expected 401 without X-API-Key on qrcode/create, got %s", unauthRec.Body.String())
	}

	// 2. Unsupported platform (douyin) -> 400; unknown platform -> 404
	dyReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/douyin/session", nil)
	dyReq.Header.Set("X-API-Key", "qr-secret-key")
	dyRec := httptest.NewRecorder()
	h.ServeHTTP(dyRec, dyReq)
	if !strings.Contains(dyRec.Body.String(), `"code":400`) {
		t.Fatalf("expected 400 for platform without QRAuthProvider, got %s", dyRec.Body.String())
	}

	unkReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/unknownplat/session", nil)
	unkReq.Header.Set("X-API-Key", "qr-secret-key")
	unkRec := httptest.NewRecorder()
	h.ServeHTTP(unkRec, unkReq)
	if !strings.Contains(unkRec.Body.String(), `"code":404`) {
		t.Fatalf("expected 404 for unknown platform, got %s", unkRec.Body.String())
	}

	// 3. Create QR via alias `xhs` + JSON body
	createReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/xhs/qrcode/create", strings.NewReader(`{"site":"rednote"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("X-API-Key", "qr-secret-key")
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	if !strings.Contains(createRec.Body.String(), `"code":200`) || !strings.Contains(createRec.Body.String(), `"site":"rednote"`) {
		t.Fatalf("unexpected qrcode/create response: %s", createRec.Body.String())
	}
	if !strings.Contains(createRec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("expected Cache-Control: no-store on auth responses, got %q", createRec.Header().Get("Cache-Control"))
	}

	// 4. Fetch binary PNG via `/qrcode/image` (valid session -> 200 image/png; missing session -> 404 JSON)
	imgReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/xiaohongshu/qrcode/image?session_id=xhs_qr_test123", nil)
	imgReq.Header.Set("X-API-Key", "qr-secret-key")
	imgRec := httptest.NewRecorder()
	h.ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK || imgRec.Header().Get("Content-Type") != "image/png" || !strings.HasPrefix(imgRec.Body.String(), "\x89PNG\r\n\x1a\n") {
		t.Fatalf("unexpected qrcode/image response: status=%d ct=%q len=%d", imgRec.Code, imgRec.Header().Get("Content-Type"), imgRec.Body.Len())
	}

	img404Req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/xiaohongshu/qrcode/image?session_id=missing", nil)
	img404Req.Header.Set("X-API-Key", "qr-secret-key")
	img404Rec := httptest.NewRecorder()
	h.ServeHTTP(img404Rec, img404Req)
	if img404Rec.Code != http.StatusNotFound || !strings.Contains(img404Rec.Body.String(), `"code":404`) {
		t.Fatalf("expected HTTP 404 + 3.0 JSON on missing QR image, got status=%d body=%s", img404Rec.Code, img404Rec.Body.String())
	}

	// 5. Poll status -> confirmed -> inspect session via `rednote` alias -> DELETE logout -> Close()
	stReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/xiaohongshu/qrcode/status?session_id=xhs_qr_test123", nil)
	stReq.Header.Set("X-API-Key", "qr-secret-key")
	stRec := httptest.NewRecorder()
	h.ServeHTTP(stRec, stReq)
	if !strings.Contains(stRec.Body.String(), `"status":"confirmed"`) {
		t.Fatalf("unexpected qrcode/status response: %s", stRec.Body.String())
	}

	sessReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/rednote/session", nil)
	sessReq.Header.Set("X-API-Key", "qr-secret-key")
	sessRec := httptest.NewRecorder()
	h.ServeHTTP(sessRec, sessReq)
	if !strings.Contains(sessRec.Body.String(), `"logged_in":true`) {
		t.Fatalf("expected logged_in=true on session check, got %s", sessRec.Body.String())
	}

	logoutReq := httptest.NewRequest(http.MethodDelete, "/api/v1/auth/xiaohongshu/logout", nil)
	logoutReq.Header.Set("X-API-Key", "qr-secret-key")
	logoutRec := httptest.NewRecorder()
	h.ServeHTTP(logoutRec, logoutReq)
	if !strings.Contains(logoutRec.Body.String(), `"logged_in":false`) {
		t.Fatalf("expected logged_in=false after DELETE logout, got %s", logoutRec.Body.String())
	}

	if err := srv.Close(); err != nil || !xhsAuthStub.closed.Load() {
		t.Fatalf("expected srv.Close() to close registered io.Closer parsers, err=%v closed=%v", err, xhsAuthStub.closed.Load())
	}
}
