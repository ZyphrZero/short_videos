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

