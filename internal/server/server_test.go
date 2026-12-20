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
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/platforms/douyin"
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

	// 4b. Verify /api/v1/parse/doubao accepts POST {"share_id":"...","mode":"duihua"} and X-Tt-Token-Supplement header
	var capturedTokenSupp string
	var capturedDoubaoMode string
	doubaoSrvReg := registry.New()
	doubaoSrvReg.MustRegister(&mockPlatform{
		name:    "doubao",
		domains: []string{"doubao.com"},
		fn: func(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
			capturedTokenSupp = req.Param("token_supplement", "")
			capturedDoubaoMode = req.Mode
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
	dbReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse/doubao", bytes.NewBufferString(`{"share_id":"a27174e7c9908","mode":"duihua"}`))
	dbReq.Header.Set("Content-Type", "application/json")
	dbReq.Header.Set("X-Tt-Token-Supplement", "supp_token_test_val")
	dbRec := httptest.NewRecorder()
	doubaoSrv.Handler().ServeHTTP(dbRec, dbReq)
	if dbRec.Code != http.StatusOK || !strings.Contains(dbRec.Body.String(), "doubao_share:a27174e7c9908") {
		t.Fatalf("expected /api/v1/parse/doubao share_id dispatch to succeed, got %d: %s", dbRec.Code, dbRec.Body.String())
	}
	if capturedTokenSupp != "supp_token_test_val" {
		t.Errorf("expected X-Tt-Token-Supplement injected into req.Params, got %q", capturedTokenSupp)
	}
	if capturedDoubaoMode != "duihua" {
		t.Errorf("expected mode=duihua forwarded on /api/v1/parse/doubao, got %q", capturedDoubaoMode)
	}

	// 5. All 13 modern /api/v1/parse/{platform} routes dispatch with valid platform URLs & mode query param,
	//    while all removed legacy PHP/Python/root-proxy routes strictly return HTTP 404 + 3.0 JSON (code:404, data:[]).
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
	srvNoLimit, _ := New(Dependencies{
		Config:   Config{RateLimitRPS: 0},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	for _, item := range allNames {
		sampleURL, ok := platformSampleURLs[item.name]
		if !ok {
			t.Fatalf("missing sample URL for platform %q", item.name)
		}
		target := "/api/v1/parse/" + item.name + "?url=" + url.QueryEscape(sampleURL)
		wantMode := ""
		if item.name == "doubao" {
			target += "&mode=video"
			wantMode = "video"
		}
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.RemoteAddr = "198.51.100.99:2000"
		rec := httptest.NewRecorder()
		srvNoLimit.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("modern route %s returned HTTP %d", target, rec.Code)
		}
		var env map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env["code"] != float64(200) {
			t.Errorf("modern route %s unexpected payload: %s", target, rec.Body.String())
		}
		if wantMode != "" {
			dataMap, _ := env["data"].(map[string]any)
			if title, _ := dataMap["title"].(string); !strings.Contains(title, item.name+"|"+wantMode+"|") {
				t.Errorf("modern route %s did not forward mode=%q: title=%q", target, wantMode, title)
			}
		}
	}

	removedLegacyPaths := []string{
		"/api/sv.php",
		"/api/svproxyurl.php",
		"/proxy",
		"/api/douyin/douyin.php",
		"/api/douyin-home/home.php",
		"/api/kuaishou/ksjx.php",
		"/api/xiaohongshu/xhsjx.php",
		"/api/bilibili/bilibili.php",
		"/api/bilibili/index.php",
		"/api/weibo.php",
		"/api/weibo_v.php",
		"/api/toutiao.php",
		"/api/ppxia.php",
		"/api/pipigx.php",
		"/api/zuiyou.php",
		"/api/doubao/api.php",
		"/api/doubao/video/api.php",
		"/api/doubao/duihua/duihua.php",
		"/api/jimengai/index.php",
		"/api/wyy.py",
		"/api/wyy",
		"/api/Song_V1",
		"/Song_V1",
	}
	for _, legacyPath := range removedLegacyPaths {
		req := httptest.NewRequest(http.MethodGet, legacyPath, nil)
		rec := httptest.NewRecorder()
		srvNoLimit.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("removed legacy route %s returned HTTP %d, want 404 (body=%s)", legacyPath, rec.Code, rec.Body.String())
		}
		var env map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Errorf("removed legacy route %s returned invalid JSON: %v (body=%s)", legacyPath, err, rec.Body.String())
			continue
		}
		if env["code"] != float64(contract.CodeNotFound) || !strings.Contains(rec.Body.String(), `"data":[]`) {
			t.Errorf("removed legacy route %s expected 3.0 404 JSON with data:[], got %s", legacyPath, rec.Body.String())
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

	// 1. /api/v1/platforms reports all 13 platforms without legacy_paths/.php metadata
	platReq := httptest.NewRequest(http.MethodGet, "/api/v1/platforms", nil)
	platRec := httptest.NewRecorder()
	h.ServeHTTP(platRec, platReq)
	if platRec.Code != http.StatusOK || !strings.Contains(platRec.Body.String(), `"count":13`) {
		t.Fatalf("expected count:13 in /api/v1/platforms, got %s", platRec.Body.String())
	}
	if strings.Contains(platRec.Body.String(), "legacy_paths") || strings.Contains(platRec.Body.String(), ".php") {
		t.Fatalf("/api/v1/platforms must not expose removed legacy paths: %s", platRec.Body.String())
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

	// 3. Verify missing parameter on all modern parse endpoints returns HTTP 200 + code:400/401 + data:[] (never 404)
	endpoints := []string{"/api/v1/parse"}
	for _, info := range list {
		endpoints = append(endpoints, "/api/v1/parse/"+info.Name)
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
		"/api/v1/parse/bilibili?url=" + url.QueryEscape("https://example.com/item/1"),
		"/api/v1/parse/bilibili?url=" + url.QueryEscape("https://evil-bilibili.com/video/BV1xx411c7mD"),
		"/api/v1/parse/pipigx?url=" + url.QueryEscape("https://example.com/item/1") + "&pid=123456",
		"/api/v1/parse/weibo?url=" + url.QueryEscape("https://f.video.weibocdn.com/0001.mp4"),
		"/api/v1/parse/kuaishou?url=" + url.QueryEscape("https://fake-kuaishou.net/short-video/3x123"),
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

	// 4. DefaultMaxParseBodyBytes is 4 MiB (accepts ~2 MiB multi-page comments_data) and oversize errors hint MAX_PARSE_BODY_BYTES.
	if DefaultMaxParseBodyBytes != 4<<20 {
		t.Fatalf("expected DefaultMaxParseBodyBytes == 4 MiB, got %d", DefaultMaxParseBodyBytes)
	}
	twoMiBPad := strings.Repeat("B", 2<<20)
	twoMiBPayload := `{"url":"https://www.rednote.com/explore/66112233445566778899aabb","comments_data":[{"pad":"` + twoMiBPad + `"}]}`
	twoMiBReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse/rednote", strings.NewReader(twoMiBPayload))
	twoMiBReq.Header.Set("Content-Type", "application/json")
	twoMiBRec := httptest.NewRecorder()
	h.ServeHTTP(twoMiBRec, twoMiBReq)
	if twoMiBRec.Code != http.StatusOK || !strings.Contains(twoMiBRec.Body.String(), `"code":200`) {
		t.Fatalf("expected ~2 MiB comments_data payload to succeed under 4 MiB default limit, got %d %s", twoMiBRec.Code, twoMiBRec.Body.String())
	}

	// Custom MaxParseBodyBytes cap enforced cleanly with 400 + data:[] + MAX_PARSE_BODY_BYTES hint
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
	if overRec.Code != http.StatusOK ||
		!strings.Contains(overRec.Body.String(), `"code":400`) ||
		!strings.Contains(overRec.Body.String(), `"data":[]`) ||
		!strings.Contains(overRec.Body.String(), "MAX_PARSE_BODY_BYTES") {
		t.Fatalf("expected oversized body to fail with code:400, data:[], and MAX_PARSE_BODY_BYTES hint, got %d %s", overRec.Code, overRec.Body.String())
	}

	overBatchReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse/batch", strings.NewReader(payload))
	overBatchReq.Header.Set("Content-Type", "application/json")
	overBatchRec := httptest.NewRecorder()
	smallSrv.Handler().ServeHTTP(overBatchRec, overBatchReq)
	if overBatchRec.Code != http.StatusOK ||
		!strings.Contains(overBatchRec.Body.String(), `"code":400`) ||
		!strings.Contains(overBatchRec.Body.String(), `"data":[]`) ||
		!strings.Contains(overBatchRec.Body.String(), "MAX_PARSE_BODY_BYTES") {
		t.Fatalf("expected oversized batch body to hint MAX_PARSE_BODY_BYTES, got %d %s", overBatchRec.Code, overBatchRec.Body.String())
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

type stubStatusMsgResult struct {
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	Message   string `json:"message"`
}

func (r *stubStatusMsgResult) StatusMessage() string {
	if r == nil {
		return ""
	}
	return r.Message
}

type stubStatusMsgAuthParser struct {
	mockPlatform
}

func (s *stubStatusMsgAuthParser) CreateAuthQRCode(_ context.Context, _ string) (any, error) {
	return map[string]any{"session_id": "dy_qr_msg1", "status": "waiting"}, nil
}

func (s *stubStatusMsgAuthParser) GetAuthQRCodeStatus(_ context.Context, sessionID string) (any, error) {
	return &stubStatusMsgResult{
		SessionID: sessionID,
		Status:    "scanned",
		Message:   "已扫码，请在抖音 App 确认登录",
	}, nil
}

func (s *stubStatusMsgAuthParser) GetAuthQRCodeImage(_ string) ([]byte, error) {
	return []byte("\x89PNG\r\n\x1a\nmock"), nil
}

func (s *stubStatusMsgAuthParser) GetAuthSession() any {
	return map[string]any{"logged_in": false}
}

func (s *stubStatusMsgAuthParser) LogoutAuthSession() error {
	return nil
}

func TestDouyinEnvConfigStatusMessageAndBatchCommentParams(t *testing.T) {
	t.Setenv("DOUYIN_SESSION_DIR", "/tmp/dy_sess_test")
	t.Setenv("DOUYIN_BROWSER_BIN", "/usr/bin/chromium-test")
	t.Setenv("DOUYIN_BROWSER_PROXY", "http://127.0.0.1:7890")

	cfg := ConfigFromEnv()
	if cfg.DouyinSessionDir != "/tmp/dy_sess_test" ||
		cfg.DouyinBrowserBin != "/usr/bin/chromium-test" ||
		cfg.DouyinBrowserProxy != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected Douyin ConfigFromEnv fields: %+v", cfg)
	}

	var gotMaxPages, gotCommentAll, gotPaginate string
	reg := registry.New()
	dyStub := &stubStatusMsgAuthParser{
		mockPlatform: mockPlatform{
			name:    "douyin",
			domains: []string{"douyin.com", "v.douyin.com"},
			fn: func(_ context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
				gotMaxPages = req.Param("comment_max_pages", "")
				gotCommentAll = req.Param("comment_all", "")
				gotPaginate = req.Param("paginate_comments", "")
				md := contract.NewMediaData()
				md.Title = "dy_batch_comments"
				md.URL = "https://v3-web.douyinvod.com/test.mp4"
				return registry.NewMediaResult(md), nil
			},
		},
	}
	reg.MustRegister(dyStub)
	reg.RegisterAlias("dy", "douyin")

	srv, err := New(Dependencies{
		Config:   Config{RateLimitRPS: -1},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srv.Handler()

	// 1. StatusMessage() interface populates top-level Response.Msg for non-XHS QRAuthProvider
	stReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/dy/qrcode/status?session_id=dy_qr_msg1", nil)
	stRec := httptest.NewRecorder()
	h.ServeHTTP(stRec, stReq)
	if !strings.Contains(stRec.Body.String(), `"msg":"已扫码，请在抖音 App 确认登录"`) {
		t.Fatalf("expected top-level msg from StatusMessage(), got %s", stRec.Body.String())
	}

	// 2. Batch endpoint forwards comment_max_pages, comment_all, and paginate_comments
	batchBody := `{
		"urls": ["https://www.douyin.com/video/7350000000000000001"],
		"include_comments": true,
		"comment_max_pages": 4,
		"comment_all": true,
		"paginate_comments": false
	}`
	bReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse/batch", strings.NewReader(batchBody))
	bReq.Header.Set("Content-Type", "application/json")
	bRec := httptest.NewRecorder()
	h.ServeHTTP(bRec, bReq)
	if !strings.Contains(bRec.Body.String(), `"succeeded":1`) {
		t.Fatalf("batch request failed: %s", bRec.Body.String())
	}
	if gotMaxPages != "4" || gotCommentAll != "true" || gotPaginate != "false" {
		t.Fatalf("batch comment params not forwarded: max_pages=%q comment_all=%q paginate=%q",
			gotMaxPages, gotCommentAll, gotPaginate)
	}

	// 3. Unencoded outer query recovery strips &comment_all= and &paginate_comments=
	rawQ := "url=https://www.douyin.com/video/7350000000000000001?previous_page=app_code_link&from_ssr=1&include_comments=1&comment_all=1&paginate_comments=0"
	recovered := recoverUnencodedQueryURL(rawQ)
	if recovered != "https://www.douyin.com/video/7350000000000000001?previous_page=app_code_link&from_ssr=1" {
		t.Fatalf("unexpected recovered URL: %q", recovered)
	}
}

func TestDefaultRegistryDouyinQRAuthRoutesAndCommentsEndToEnd(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		if origHost == "api.amemv.com" && r.URL.Path == "/aweme/v1/aweme/detail/" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": "7720936093516518507",
					"desc": "服务端路由抖音评论离线注入测试",
					"images": [
						{"uri": "tos-cn-i-0813/img_main", "width": 1080, "height": 1440, "url_list": ["https://p3-sign.douyinpic.com/img_main.webp"]}
					]
				}
			}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()

	// 1. Default hermetic registry (EnableDouyinBrowserAuth=false): session/logout return 200, qrcode/create returns 500 disabled error.
	disabledReg := NewDefaultRegistry(httpxtest.NewHostRewriteClient(upstream))
	disabledSrv, err := New(Dependencies{
		Config:   Config{RateLimitRPS: -1},
		Registry: disabledReg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	dh := disabledSrv.Handler()

	sessReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/douyin/session", nil)
	sessRec := httptest.NewRecorder()
	dh.ServeHTTP(sessRec, sessReq)
	if !strings.Contains(sessRec.Body.String(), `"code":200`) || !strings.Contains(sessRec.Body.String(), `"logged_in":false`) {
		t.Fatalf("expected /api/v1/auth/douyin/session code=200 logged_in=false, got %s", sessRec.Body.String())
	}

	disCreateReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/dy/qrcode/create", nil)
	disCreateRec := httptest.NewRecorder()
	dh.ServeHTTP(disCreateRec, disCreateReq)
	if !strings.Contains(disCreateRec.Body.String(), `"code":500`) || !strings.Contains(disCreateRec.Body.String(), "未启用抖音扫码登录能力") {
		t.Fatalf("expected disabled /api/v1/auth/dy/qrcode/create to return 500 disabled msg, got %s", disCreateRec.Body.String())
	}

	// 2. Enabled Douyin browser auth registry: routes wire to real *douyin.Parser and offline comments_data parses comment_image + comment_live_photo.
	enabledReg := NewDefaultRegistryWithOptions(httpxtest.NewHostRewriteClient(upstream), RegistryOptions{
		EnableDouyinBrowserAuth: true,
		DouyinSessionDir:        t.TempDir(),
		DouyinBrowserBin:        "/nonexistent/douyin/chrome-for-test",
	})
	enabledSrv, err := New(Dependencies{
		Config:   Config{RateLimitRPS: -1},
		Registry: enabledReg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("enabled server.New failed: %v", err)
	}
	defer func() { _ = enabledSrv.Close() }()
	eh := enabledSrv.Handler()

	enCreateReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/douyin/qrcode/create", nil)
	enCreateRec := httptest.NewRecorder()
	eh.ServeHTTP(enCreateRec, enCreateReq)
	if !strings.Contains(enCreateRec.Body.String(), `"code":500`) || !strings.Contains(enCreateRec.Body.String(), "DOUYIN_BROWSER_BIN") {
		t.Fatalf("expected enabled /api/v1/auth/douyin/qrcode/create to invoke real QR coordinator, got %s", enCreateRec.Body.String())
	}

	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/douyin/logout", nil)
	logoutRec := httptest.NewRecorder()
	eh.ServeHTTP(logoutRec, logoutReq)
	if !strings.Contains(logoutRec.Body.String(), `"code":200`) || !strings.Contains(logoutRec.Body.String(), `"logged_in":false`) {
		t.Fatalf("unexpected /api/v1/auth/douyin/logout response: %s", logoutRec.Body.String())
	}

	parseBody := `{
		"url": "https://www.douyin.com/note/7720936093516518507",
		"comments_data": {
			"comments": [
				{
					"cid": "772100001",
					"text": "服务端实况评论测试",
					"create_time": 1797750000,
					"user": {"uid": "9001", "nickname": "测试喵"},
					"image_list": [
						{
							"origin_url": {
								"uri": "tos-cn-i-p14lwwcsbr/srv_lp_1",
								"width": 1080,
								"height": 1440,
								"url_list": ["https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/srv_lp_1.jpeg"]
							},
							"live_video": {
								"url_list": ["https://v11-cold1.douyinvod.com/tos-cn-v-66411e/srv_lp_1.mp4"],
								"duration": 2.4,
								"definition": "720p",
								"size": 196608
							}
						}
					]
				}
			]
		}
	}`
	pReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse/douyin", strings.NewReader(parseBody))
	pReq.Header.Set("Content-Type", "application/json")
	pRec := httptest.NewRecorder()
	eh.ServeHTTP(pRec, pReq)
	if !strings.Contains(pRec.Body.String(), `"code":200`) ||
		!strings.Contains(pRec.Body.String(), `"kind":"comment_live_photo"`) ||
		!strings.Contains(pRec.Body.String(), `"duration_ms":2400`) {
		t.Fatalf("expected comment_live_photo with duration_ms=2400 from /api/v1/parse/douyin, got %s", pRec.Body.String())
	}
}

func TestServerEffectiveParseTimeoutExpansionForIncludeComments(t *testing.T) {
	newTimeoutTestServer := func(t *testing.T, parseTimeout time.Duration, outRem *atomic.Int64) http.Handler {
		t.Helper()
		reg := registry.New()
		reg.MustRegister(&mockPlatform{
			name:    "douyin",
			domains: []string{"douyin.com", "v.douyin.com"},
			fn: func(ctx context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
				if dl, ok := ctx.Deadline(); ok {
					outRem.Store(time.Until(dl).Milliseconds())
				} else {
					outRem.Store(-1)
				}
				md := contract.NewMediaData()
				md.Title = "timeout_probe"
				md.URL = "https://v3-web.douyinvod.com/probe.mp4"
				return registry.NewMediaResult(md), nil
			},
		})
		reg.RegisterAlias("dy", "douyin")
		srv, err := New(Dependencies{
			Config: Config{
				ParseTimeout: parseTimeout,
				RateLimitRPS: -1,
			},
			Registry: reg,
			Logger:   newSilentLogger(),
		})
		if err != nil {
			t.Fatalf("server.New failed: %v", err)
		}
		return srv.Handler()
	}

	// 1. Default 25s ParseTimeout: normal & offline comments_data stay ~25s; online include_comments expands to 60s.
	var remMS atomic.Int64
	defaultH := newTimeoutTestServer(t, 0, &remMS) // 0 -> default 25s

	// 1a. Normal parse without include_comments -> ~25s
	reqNormal := httptest.NewRequest(http.MethodGet, "/api/v1/parse/douyin?url="+url.QueryEscape("https://www.douyin.com/video/7350000000000000001"), nil)
	recNormal := httptest.NewRecorder()
	defaultH.ServeHTTP(recNormal, reqNormal)
	if got := remMS.Load(); got < 20000 || got > 26000 {
		t.Fatalf("expected default normal parse timeout ~25s, got %dms", got)
	}

	// 1b. Offline comments_data without online include_comments -> stays ~25s
	reqOffline := httptest.NewRequest(http.MethodPost, "/api/v1/parse/douyin",
		strings.NewReader(`{"url":"https://www.douyin.com/video/7350000000000000001","comments_data":{"comments":[]}}`))
	reqOffline.Header.Set("Content-Type", "application/json")
	recOffline := httptest.NewRecorder()
	defaultH.ServeHTTP(recOffline, reqOffline)
	if got := remMS.Load(); got < 20000 || got > 26000 {
		t.Fatalf("expected offline comments_data parse timeout ~25s, got %dms", got)
	}

	// 1c. Online include_comments=1 across auto-parse, platform-parse (GET/POST), and batch-parse -> expands to ~60s
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{
			name:   "auto_parse_get",
			method: http.MethodGet,
			path:   "/api/v1/parse?url=" + url.QueryEscape("https://www.douyin.com/video/7350000000000000001") + "&include_comments=1",
		},
		{
			name:   "platform_parse_post",
			method: http.MethodPost,
			path:   "/api/v1/parse/douyin",
			body:   `{"url":"https://www.douyin.com/video/7350000000000000001","include_comments":true}`,
		},
		{
			name:   "platform_parse_get",
			method: http.MethodGet,
			path:   "/api/v1/parse/douyin?url=" + url.QueryEscape("https://www.douyin.com/video/7350000000000000001") + "&include_comments=true",
		},
		{
			name:   "batch_parse_post",
			method: http.MethodPost,
			path:   "/api/v1/parse/batch",
			body:   `{"urls":["https://www.douyin.com/video/7350000000000000001"],"include_comments":true}`,
		},
	} {
		remMS.Store(0)
		var req *http.Request
		if tc.body != "" {
			req = httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
		} else {
			req = httptest.NewRequest(tc.method, tc.path, nil)
		}
		rec := httptest.NewRecorder()
		defaultH.ServeHTTP(rec, req)
		if got := remMS.Load(); got < 55000 || got > 61000 {
			t.Fatalf("%s: expected expanded parse timeout ~60s for online include_comments, got %dms (body=%s)", tc.name, got, rec.Body.String())
		}
	}

	// 2. Explicit short test timeout (< 15s) MUST be preserved without expanding to 60s.
	var shortRemMS atomic.Int64
	shortH := newTimeoutTestServer(t, 2*time.Second, &shortRemMS)
	reqShort := httptest.NewRequest(http.MethodGet, "/api/v1/parse/douyin?url="+url.QueryEscape("https://www.douyin.com/video/7350000000000000001")+"&include_comments=1", nil)
	recShort := httptest.NewRecorder()
	shortH.ServeHTTP(recShort, reqShort)
	if got := shortRemMS.Load(); got <= 0 || got > 2500 {
		t.Fatalf("expected short test timeout (<15s) preserved at ~2s, got %dms", got)
	}

	// 3. Explicit larger timeout (>= 60s) MUST NOT be shrunk.
	var longRemMS atomic.Int64
	longH := newTimeoutTestServer(t, 90*time.Second, &longRemMS)
	reqLong := httptest.NewRequest(http.MethodGet, "/api/v1/parse/douyin?url="+url.QueryEscape("https://www.douyin.com/video/7350000000000000001")+"&include_comments=1", nil)
	recLong := httptest.NewRecorder()
	longH.ServeHTTP(recLong, reqLong)
	if got := longRemMS.Load(); got < 85000 || got > 91000 {
		t.Fatalf("expected larger configured timeout ~90s preserved, got %dms", got)
	}
}

func TestRecoverUnencodedQueryURL_ShareTextPlusAndParamBoundaries(t *testing.T) {
	cases := []struct {
		name     string
		rawQuery string
		want     string
	}{
		{
			name:     "raw_douyin_share_text_with_ampersand_and_outer_marker",
			rawQuery: "url=6.41%20%E5%A4%8D%E5%88%B6%E6%89%93%E5%BC%80%E6%8A%96%E9%9F%B3%E3%80%90R&B%E9%9F%B3%E4%B9%90%E3%80%91https://v.douyin.com/xxx/&include_comments=1",
			want:     "6.41 复制打开抖音【R&B音乐】https://v.douyin.com/xxx/",
		},
		{
			name:     "preserves_literal_plus_instead_of_space",
			rawQuery: "url=https://www.douyin.com/video/7350000000000000001?sig=ab+cd&from_ssr=1&include_comments=1",
			want:     "https://www.douyin.com/video/7350000000000000001?sig=ab+cd&from_ssr=1",
		},
		{
			name:     "never_matches_foo_url_prefix",
			rawQuery: "foo_url=https://evil.com/?a=1&b=2",
			want:     "",
		},
		{
			name:     "skips_foo_url_and_matches_case_insensitive_URL_boundary",
			rawQuery: "foo_url=1&URL=https://www.douyin.com/video/7350000000000000001?a=1&b=2&INCLUDE_COMMENTS=1",
			want:     "https://www.douyin.com/video/7350000000000000001?a=1&b=2",
		},
		{
			name:     "truncates_case_insensitively_at_comments_data",
			rawQuery: "url=https://www.douyin.com/video/7350000000000000001?a=1&b=2&COMMENTS_DATA=%5B%5D",
			want:     "https://www.douyin.com/video/7350000000000000001?a=1&b=2",
		},
		{
			name:     "truncates_at_initial_state",
			rawQuery: "url=https://www.xiaohongshu.com/explore/661122?xsec_token=a+b&xsec_source=pc&initial_state=%7B%7D",
			want:     "https://www.xiaohongshu.com/explore/661122?xsec_token=a+b&xsec_source=pc",
		},
		{
			name:     "truncates_at_token_supplement_and_x_headers_and_p",
			rawQuery: "url=https://www.bilibili.com/video/BV1xx411c7mD?spm_id_from=333&vd_source=abc&p=2&token_supplement=t1&x-tt-token-supplement=t2&x-rednote-cookie=c1",
			want:     "https://www.bilibili.com/video/BV1xx411c7mD?spm_id_from=333&vd_source=abc",
		},
		{
			name:     "truncates_at_x_rednote_cookie_and_token_supplement",
			rawQuery: "url=https://www.doubao.com/thread/abc?foo=1&bar=2&X-TT-TOKEN-SUPPLEMENT=tok&x-rednote-cookie=ck",
			want:     "https://www.doubao.com/thread/abc?foo=1&bar=2",
		},
		{
			name:     "stray_percent_in_share_text_does_not_fail",
			rawQuery: "url=%E3%80%90100%好评&R&B%E3%80%91https://v.douyin.com/xxx/&include_comments=1",
			want:     "【100%好评&R&B】https://v.douyin.com/xxx/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := recoverUnencodedQueryURL(tc.rawQuery); got != tc.want {
				t.Fatalf("recoverUnencodedQueryURL(%q) = %q, want %q", tc.rawQuery, got, tc.want)
			}
		})
	}

	// End-to-end decodeParseRequest verification with raw Douyin share text containing `&` and literal `+`
	req := httptest.NewRequest(http.MethodGet, "/api/v1/parse", nil)
	req.URL.RawQuery = "url=6.41%20%E5%A4%8D%E5%88%B6%E6%89%93%E5%BC%80%E6%8A%96%E9%9F%B3%E3%80%90R&B%E9%9F%B3%E4%B9%90%E3%80%91https://v.douyin.com/abc+123/&include_comments=1"
	parsed, err := decodeParseRequest(req)
	if err != nil {
		t.Fatalf("decodeParseRequest failed: %v", err)
	}
	if parsed.URL != "https://v.douyin.com/abc+123/" {
		t.Fatalf("expected extracted URL with preserved '+', got %q (raw=%q)", parsed.URL, parsed.RawText)
	}
	if parsed.Param("include_comments", "") != "1" {
		t.Fatalf("expected outer include_comments=1 preserved, got %q", parsed.Param("include_comments", ""))
	}
}

func TestRecoverUnencodedQueryURL_XiaohongshuTypeShareIDAndNoIDPollution(t *testing.T) {
	const wantXHSURL = "https://www.xiaohongshu.com/explore/6adec6ab000000000d03ab64?app_platform=ios&type=normal&share_id=123&xsec_token=AB123+&xsec_source=app_share"

	cases := []struct {
		name      string
		rawQuery  string
		wantURL   string
		wantID    string
		wantInc   string
		wantShare string
	}{
		{
			name:     "xhs_full_unencoded_with_type_share_id_plus_and_include_comments",
			rawQuery: "url=" + wantXHSURL + "&include_comments=0",
			wantURL:  wantXHSURL,
			wantID:   "",
			wantInc:  "0",
		},
		{
			name:     "xhs_unencoded_only_type_and_share_id_no_xsec_token",
			rawQuery: "url=https://www.xiaohongshu.com/explore/6adec6ab000000000d03ab64?app_platform=ios&type=normal&share_id=123",
			wantURL:  "https://www.xiaohongshu.com/explore/6adec6ab000000000d03ab64?app_platform=ios&type=normal&share_id=123",
			wantID:   "",
		},
		{
			name:     "xhs_unencoded_with_preceding_outer_param_and_trailing_include_comments",
			rawQuery: "resolve_red_id=1&URL=" + wantXHSURL + "&INCLUDE_COMMENTS=1",
			wantURL:  wantXHSURL,
			wantID:   "",
			wantInc:  "1",
		},
		{
			name:     "doubao_unencoded_url_with_inner_share_id",
			rawQuery: "url=https://www.doubao.com/video-sharing?foo=1&share_id=57216634472798210&video_id=v0269cg10004&mode=video",
			wantURL:  "https://www.doubao.com/video-sharing?foo=1&share_id=57216634472798210&video_id=v0269cg10004",
			wantID:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := recoverUnencodedQueryURL(tc.rawQuery); got != tc.wantURL {
				t.Fatalf("recoverUnencodedQueryURL(%q) = %q, want %q", tc.rawQuery, got, tc.wantURL)
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/parse", nil)
			req.URL.RawQuery = tc.rawQuery
			parsed, err := decodeParseRequest(req)
			if err != nil {
				t.Fatalf("decodeParseRequest failed: %v", err)
			}
			if parsed.URL != tc.wantURL {
				t.Fatalf("parsed.URL = %q, want %q", parsed.URL, tc.wantURL)
			}
			if parsed.ID != tc.wantID {
				t.Fatalf("parsed.ID = %q, want %q (inner share_id must not pollute req.ID)", parsed.ID, tc.wantID)
			}
			if got := parsed.Param("share_id", ""); got != tc.wantShare {
				t.Fatalf("parsed.Param(share_id) = %q, want %q", got, tc.wantShare)
			}
			if got := parsed.Param("type", ""); got != "" {
				t.Fatalf("inner type leaked into parsed.Params: %q", got)
			}
			if got := parsed.Param("include_comments", ""); got != tc.wantInc {
				t.Fatalf("parsed.Param(include_comments) = %q, want %q", got, tc.wantInc)
			}
		})
	}

	// End-to-end HTTP GET /api/v1/parse with unencoded Xiaohongshu canonical URL + bare Doubao GET ?share_id=...
	var (
		capturedXHSURL string
		capturedXHSID  string
		capturedXHSInc string
		capturedDBID   string
		capturedDBSID  string
	)
	reg := registry.New()
	reg.MustRegister(
		&mockPlatform{
			name:    "xiaohongshu",
			domains: []string{"xiaohongshu.com", "rednote.com", "xhslink.com"},
			fn: func(_ context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
				capturedXHSURL = req.URL
				capturedXHSID = req.ID
				capturedXHSInc = req.Param("include_comments", "")
				md := contract.NewMediaData()
				md.Title = "xhs_ok"
				md.URL = "https://sns-img-bd.xhscdn.com/ok.jpg"
				return registry.NewMediaResult(md), nil
			},
		},
		&mockPlatform{
			name:    "doubao",
			domains: []string{"doubao.com"},
			fn: func(_ context.Context, req *registry.ParseRequest) (*registry.ParseResult, error) {
				capturedDBID = req.ID
				capturedDBSID = req.Param("share_id", "")
				md := contract.NewMediaData()
				md.Title = "doubao_ok"
				md.URL = "https://aka.doubaocdn.com/ok.mp4"
				return registry.NewMediaResult(md), nil
			},
		},
	)
	srv, err := New(Dependencies{
		Config:   Config{RateLimitRPS: -1},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srv.Handler()

	xhsReq := httptest.NewRequest(http.MethodGet, "/api/v1/parse", nil)
	xhsReq.URL.RawQuery = "url=" + wantXHSURL + "&include_comments=0"
	xhsRec := httptest.NewRecorder()
	h.ServeHTTP(xhsRec, xhsReq)
	if xhsRec.Code != http.StatusOK || !strings.Contains(xhsRec.Body.String(), `"code":200`) {
		t.Fatalf("GET /api/v1/parse unencoded XHS URL failed: %d %s", xhsRec.Code, xhsRec.Body.String())
	}
	if capturedXHSURL != wantXHSURL {
		t.Fatalf("handler received req.URL = %q, want %q", capturedXHSURL, wantXHSURL)
	}
	if capturedXHSID != "" {
		t.Fatalf("handler received polluted req.ID = %q, want empty", capturedXHSID)
	}
	if capturedXHSInc != "0" {
		t.Fatalf("handler received include_comments = %q, want \"0\"", capturedXHSInc)
	}

	// Bare GET /api/v1/parse/doubao?share_id=... (without url=) must continue working cleanly.
	dbReq := httptest.NewRequest(http.MethodGet, "/api/v1/parse/doubao?share_id=a27174e7c9908", nil)
	dbRec := httptest.NewRecorder()
	h.ServeHTTP(dbRec, dbReq)
	if dbRec.Code != http.StatusOK || !strings.Contains(dbRec.Body.String(), `"code":200`) {
		t.Fatalf("GET /api/v1/parse/doubao?share_id=... failed: %d %s", dbRec.Code, dbRec.Body.String())
	}
	if capturedDBID != "a27174e7c9908" || capturedDBSID != "a27174e7c9908" {
		t.Fatalf("bare doubao share_id mismatch: req.ID=%q share_id=%q", capturedDBID, capturedDBSID)
	}
}

func TestDefaultRegistryDouyinHomeSharesQRSessionStoreAndLogout(t *testing.T) {
	const secUID = "MS4wLjABAAAA_shared_qr_store_1"
	t.Setenv("DOUYIN_COOKIE", "")

	sessDir := t.TempDir()
	seedStore := douyin.NewSessionStore(sessDir)
	if err := seedStore.Save([]douyin.CDPCookie{
		{Name: "sessionid", Value: "shared_qr_session_val_99", Domain: ".douyin.com", Path: "/", Secure: true, HTTPOnly: true},
		{Name: "ttwid", Value: "shared_ttwid_99", Domain: ".douyin.com", Path: "/"},
	}, &douyin.AuthUserSummary{UserID: "u_shared_1", Nickname: "共享会话测试"}); err != nil {
		t.Fatalf("seedStore.Save failed: %v", err)
	}

	var homeCalls atomic.Int32
	var seenCookie atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		if origHost == "www.douyin.com" && r.URL.Path == "/aweme/v1/web/aweme/post/" {
			homeCalls.Add(1)
			seenCookie.Store(r.Header.Get("Cookie"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status_code": 0,
				"has_more": 0,
				"max_cursor": 0,
				"aweme_list": [
					{
						"aweme_id": "7351000000000000123",
						"desc": "共享扫码会话主页作品",
						"create_time": 1735660800,
						"author": {"uid": "1001", "sec_uid": "` + secUID + `", "nickname": "主页作者"},
						"images": [{"url_list": ["https://p3-sign.douyinpic.com/shared_home.jpg"]}]
					}
				]
			}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()

	reg := NewDefaultRegistryWithOptions(httpxtest.NewHostRewriteClient(upstream), RegistryOptions{
		EnableDouyinBrowserAuth: true,
		DouyinSessionDir:        sessDir,
	})
	srv, err := New(Dependencies{
		Config:   Config{RateLimitRPS: 0},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	defer func() { _ = srv.Close() }()
	h := srv.Handler()

	// 1. /api/v1/auth/douyin/session sees cold-loaded persisted session without wildcard CORS.
	sessReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/douyin/session", nil)
	sessRec := httptest.NewRecorder()
	h.ServeHTTP(sessRec, sessReq)
	if !strings.Contains(sessRec.Body.String(), `"logged_in":true`) || !strings.Contains(sessRec.Body.String(), `"nickname":"共享会话测试"`) {
		t.Fatalf("expected cold-loaded session, got %s", sessRec.Body.String())
	}
	if sessRec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("expected no wildcard ACAO on /api/v1/auth/douyin/session, got %q", sessRec.Header().Get("Access-Control-Allow-Origin"))
	}

	// 2. Auto-parse on Douyin user profile URL routes to douyinhome (registered BEFORE douyin) and reuses shared SessionStore.
	parseReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse", strings.NewReader(`{"url":"https://www.douyin.com/user/`+secUID+`"}`))
	parseReq.Header.Set("Content-Type", "application/json")
	parseRec := httptest.NewRecorder()
	h.ServeHTTP(parseRec, parseReq)
	if !strings.Contains(parseRec.Body.String(), `"code":200`) || !strings.Contains(parseRec.Body.String(), `"共享扫码会话主页作品"`) {
		t.Fatalf("expected douyinhome to succeed using shared QR SessionStore, got %s", parseRec.Body.String())
	}
	gotCookie, _ := seenCookie.Load().(string)
	if !strings.Contains(gotCookie, "sessionid=shared_qr_session_val_99") {
		t.Fatalf("expected douyinhome to send shared QR sessionid cookie, got %q", gotCookie)
	}
	if homeCalls.Load() != 1 {
		t.Fatalf("expected 1 douyinhome upstream call, got %d", homeCalls.Load())
	}

	// 3. Logout via /api/v1/auth/douyin/logout immediately clears the shared SessionStore for douyinhome too.
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/douyin/logout", nil)
	logoutRec := httptest.NewRecorder()
	h.ServeHTTP(logoutRec, logoutReq)
	if !strings.Contains(logoutRec.Body.String(), `"code":200`) || !strings.Contains(logoutRec.Body.String(), `"logged_in":false`) {
		t.Fatalf("logout failed: %s", logoutRec.Body.String())
	}

	afterLogoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/parse", strings.NewReader(`{"url":"https://www.douyin.com/user/`+secUID+`"}`))
	afterLogoutReq.Header.Set("Content-Type", "application/json")
	afterLogoutRec := httptest.NewRecorder()
	h.ServeHTTP(afterLogoutRec, afterLogoutReq)
	if !strings.Contains(afterLogoutRec.Body.String(), `"code":401`) || !strings.Contains(afterLogoutRec.Body.String(), `"data":[]`) {
		t.Fatalf("expected 401 after logout cleared shared SessionStore, got %s", afterLogoutRec.Body.String())
	}
	if homeCalls.Load() != 1 {
		t.Fatalf("expected 0 additional upstream calls after logout, got %d", homeCalls.Load())
	}
}
