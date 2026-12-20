package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

type wireEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func newFullStackSecurityServer(t *testing.T, upstream http.HandlerFunc) http.Handler {
	t.Helper()
	upstreamSrv := httptest.NewServer(upstream)
	t.Cleanup(upstreamSrv.Close)

	reg := NewDefaultRegistry(httpxtest.NewHostRewriteClient(upstreamSrv))
	srv, err := New(Dependencies{
		Config:   Config{RateLimitRPS: 0},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	return srv.Handler()
}

func doJSONRequest(t *testing.T, h http.Handler, method, target string, body []byte) wireEnvelope {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s %s returned HTTP %d, want 200 (body=%s)", method, target, rec.Code, rec.Body.String())
	}
	var env wireEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("%s %s invalid JSON: %v (body=%s)", method, target, err, rec.Body.String())
	}
	return env
}

func assertFail400(t *testing.T, label string, env wireEnvelope) {
	t.Helper()
	if env.Code != contract.CodeBadRequest {
		t.Fatalf("%s: code = %d, want %d (msg=%q data=%s)", label, env.Code, contract.CodeBadRequest, env.Msg, string(env.Data))
	}
	if strings.TrimSpace(string(env.Data)) != "[]" {
		t.Fatalf("%s: expected data:[], got %s", label, string(env.Data))
	}
}

func writeBiliMockView(w http.ResponseWriter, bvid string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":    0,
		"message": "0",
		"data": map[string]any{
			"bvid":     bvid,
			"aid":      170001,
			"title":    "B站安全回归测试视频",
			"desc":     "E2E验证",
			"pic":      "https://i0.hdslb.com/bfs/archive/e2e.jpg",
			"pubdate":  1735660800,
			"duration": 60,
			"cid":      10001,
			"owner":    map[string]any{"mid": 10001, "name": "UP主", "face": "https://i1.hdslb.com/face.jpg"},
			"pages":    []map[string]any{{"cid": 10001, "page": 1, "part": "P1", "duration": 60}},
		},
	})
}

func writeBiliMockPlayURL(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": 0,
		"data": map[string]any{
			"quality":    80,
			"format":     "mp4",
			"timelength": 60000,
			"durl": []map[string]any{
				{
					"order":  1,
					"length": 60000,
					"size":   4194304,
					"url":    "https://cn-sh-fx-01.bilivideo.com/upgcxcode/e2e.mp4?upsig=ok",
				},
			},
		},
	})
}

func TestSecurityE2E_AggregateRoutingAntiInterferenceAndExactHostDispatch(t *testing.T) {
	var (
		biliViewHits atomic.Int32
		douyinHits   atomic.Int32
		totalHits    atomic.Int32
	)

	h := newFullStackSecurityServer(t, func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "api.bilibili.com" && r.URL.Path == "/x/web-interface/view":
			if got := r.URL.Query().Get("bvid"); got != "BV1mqyAzSEcp" {
				t.Errorf("unexpected bvid=%q", got)
			}
			biliViewHits.Add(1)
			writeBiliMockView(w, "BV1mqyAzSEcp")
		case origHost == "api.bilibili.com" && r.URL.Path == "/x/player/playurl":
			writeBiliMockPlayURL(w)
		case strings.Contains(origHost, "douyin") || strings.Contains(origHost, "amemv"):
			douyinHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			t.Errorf("unexpected upstream request: %s %s%s", r.Method, origHost, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// 1. Copywriting & query mentioning "douyin" around a real Bilibili link must route strictly to bilibili.
	noisyText := "douyin https://www.bilibili.com/video/BV1mqyAzSEcp?from=douyin"

	// GET /api/v1/parse
	envGet := doJSONRequest(t, h, http.MethodGet, "/api/v1/parse?url="+url.QueryEscape(noisyText), nil)
	if envGet.Code != contract.CodeOK || !strings.Contains(string(envGet.Data), `"bvid":"BV1mqyAzSEcp"`) {
		t.Fatalf("GET /api/v1/parse failed: code=%d data=%s", envGet.Code, string(envGet.Data))
	}

	// POST JSON /api/v1/parse
	postPayload, _ := json.Marshal(map[string]string{"url": noisyText})
	envPost := doJSONRequest(t, h, http.MethodPost, "/api/v1/parse", postPayload)
	if envPost.Code != contract.CodeOK || !strings.Contains(string(envPost.Data), `"bvid":"BV1mqyAzSEcp"`) {
		t.Fatalf("POST /api/v1/parse failed: code=%d data=%s", envPost.Code, string(envPost.Data))
	}

	// Removed legacy /api/sv.php must return HTTP 404 with 3.0 JSON (code:404, data:[]) and 0 upstream calls.
	legacySVReq := httptest.NewRequest(http.MethodGet, "/api/sv.php?url="+url.QueryEscape(noisyText), nil)
	legacySVRec := httptest.NewRecorder()
	h.ServeHTTP(legacySVRec, legacySVReq)
	if legacySVRec.Code != http.StatusNotFound || !strings.Contains(legacySVRec.Body.String(), `"code":404`) || !strings.Contains(legacySVRec.Body.String(), `"data":[]`) {
		t.Fatalf("expected removed GET /api/sv.php to return HTTP 404 + code:404 + data:[], got %d: %s", legacySVRec.Code, legacySVRec.Body.String())
	}

	if biliViewHits.Load() != 2 {
		t.Fatalf("expected 2 bilibili view calls, got %d", biliViewHits.Load())
	}
	if douyinHits.Load() != 0 {
		t.Fatalf("douyin must never be hit for bilibili URL with ?from=douyin, got %d", douyinHits.Load())
	}

	// 2. Hostile / bare-keyword / media-CDN inputs must return code:400, data:[] with 0 upstream hits.
	beforeHostile := totalHits.Load()
	hostileInputs := []string{
		"https://example.org/bilibili",
		"https://evil-bilibili.com/video/BV1xx411c7mD",
		"https://my-xhs.org/explore/66112233445566778899aabb",
		"https://fake-kuaishou.net/short-video/3x123",
		"https://jimeng-phishing.com/7350000000000000001",
		"https://weibocdn.com/foo",
		"https://toutiaocdn.com/bar",
	}

	for _, bad := range hostileInputs {
		assertFail400(t, "GET /api/v1/parse "+bad,
			doJSONRequest(t, h, http.MethodGet, "/api/v1/parse?url="+url.QueryEscape(bad), nil))
		body, _ := json.Marshal(map[string]string{"url": bad})
		assertFail400(t, "POST /api/v1/parse "+bad,
			doJSONRequest(t, h, http.MethodPost, "/api/v1/parse", body))
	}

	if got := totalHits.Load() - beforeHostile; got != 0 {
		t.Fatalf("expected 0 upstream hits for hostile aggregate inputs, got %d", got)
	}
}

func TestSecurityE2E_All13SinglePlatformRoutesRejectUnknownDomainWithZeroUpstreamCalls(t *testing.T) {
	var upstreamHits atomic.Int32
	h := newFullStackSecurityServer(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		t.Errorf("unexpected upstream request: %s %s%s", r.Method, r.Header.Get(httpxtest.HeaderOriginalHost), r.URL.RequestURI())
		w.WriteHeader(http.StatusInternalServerError)
	})

	const attackerURL = "https://attacker.com/item/123"
	escaped := url.QueryEscape(attackerURL)

	// 1. All 13 modern /api/v1/parse/{platform} endpoints
	all13 := []string{
		"douyin", "douyinhome", "kuaishou", "xiaohongshu", "bilibili",
		"weibo", "toutiao", "pipixia", "pipigx", "zuiyou", "netease", "doubao", "jimeng",
	}
	for _, plat := range all13 {
		assertFail400(t, "GET /api/v1/parse/"+plat,
			doJSONRequest(t, h, http.MethodGet, "/api/v1/parse/"+plat+"?url="+escaped, nil))
		body, _ := json.Marshal(map[string]string{"url": attackerURL})
		assertFail400(t, "POST /api/v1/parse/"+plat,
			doJSONRequest(t, h, http.MethodPost, "/api/v1/parse/"+plat, body))
	}

	// 2. Removed legacy routes must return HTTP 404 + 3.0 JSON (code:404, data:[]) with 0 upstream hits.
	for _, legacyPath := range []string{
		"/api/sv.php",
		"/api/svproxyurl.php",
		"/proxy",
		"/api/douyin/douyin.php",
		"/api/doubao/api.php",
		"/api/wyy.py",
		"/Song_V1",
	} {
		req := httptest.NewRequest(http.MethodGet, legacyPath+"?url="+escaped, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s returned HTTP %d, want 404 (body=%s)", legacyPath, rec.Code, rec.Body.String())
		}
		var env wireEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("GET %s invalid JSON: %v (body=%s)", legacyPath, err, rec.Body.String())
		}
		if env.Code != contract.CodeNotFound || strings.TrimSpace(string(env.Data)) != "[]" {
			t.Fatalf("GET %s expected code=404 data=[], got code=%d data=%s", legacyPath, env.Code, string(env.Data))
		}
	}

	if got := upstreamHits.Load(); got != 0 {
		t.Fatalf("expected 0 upstream hits across all 13 single-platform & removed legacy routes, got %d", got)
	}
}

func TestSecurityE2E_CredentialIsolationKuaishouAndXiaohongshu(t *testing.T) {
	const (
		ksSecret  = "kpf=PC_WEB; userId=ks_e2e_secret_99"
		xhsSecret = "a1=xhs_e2e_secret; web_session=xhs_sess_99"
		xhsNoteID = "66112233445566778899aabb"
	)
	t.Setenv("KUAISHOU_COOKIE", ksSecret)
	t.Setenv("XIAOHONGSHU_COOKIE", xhsSecret)

	var (
		ksShortSawNoCookie      atomic.Bool
		ksChenzhongNormalized   atomic.Bool
		ksMainSawCreds          atomic.Bool
		xhsComNormalizedNoCreds atomic.Bool
		xhsCnNoCreds            atomic.Bool
		xhsWwwCnNoCreds         atomic.Bool
		rednoteSawNoXhsCreds    atomic.Int32
		xhsMainHitsWithCreds    atomic.Int32
	)

	ksHTML := func(id string) string {
		return `<script>window.INIT_STATE = {"tusjoh_0":{"photo":{"photoId":"` + id + `","caption":"快手凭据隔离E2E","userName":"快手作者","mainMvUrls":[{"url":"https://txmov2.a.kwimgs.com/upic/` + id + `.mp4"}]}}};</script>`
	}
	xhsHTML := `<script>window.__INITIAL_STATE__ = {"note":{"noteDetailMap":{"` + xhsNoteID + `":{"note":{"noteId":"` + xhsNoteID + `","type":"video","title":"小红书凭据隔离E2E","user":{"userId":"u1","nickname":"小红书博主"},"video":{"media":{"video":{"duration":12},"stream":{"h264":[{"masterUrl":"https://sns-video-bd.xhscdn.com/e2e_xhs.mp4","qualityType":"1080P","width":1080,"height":1920}]}}}}}}}}</script>`

	h := newFullStackSecurityServer(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		cookie := r.Header.Get("Cookie")

		switch {
		// Kuaishou short link -> rotating subdomain
		case origHost == "v.kuaishou.com" && r.URL.Path == "/ks_short":
			if cookie != "" {
				t.Errorf("v.kuaishou.com leaked Cookie: %q", cookie)
			} else {
				ksShortSawNoCookie.Store(true)
			}
			http.SetCookie(w, &http.Cookie{Name: "did", Value: "anon_did_ks_e2e", Path: "/"})
			http.Redirect(w, r, "https://abc.m.chenzhongtech.com/fw/photo/3xe2e001", http.StatusFound)

		case origHost == "v.m.chenzhongtech.com" && r.URL.Path == "/fw/photo/3xe2e001":
			ksChenzhongNormalized.Store(true)
			if strings.Contains(cookie, "ks_e2e_secret_99") || strings.Contains(cookie, "kpf=PC_WEB") {
				t.Errorf("v.m.chenzhongtech.com leaked KUAISHOU_COOKIE: %q", cookie)
			}
			if !strings.Contains(cookie, "did=anon_did_ks_e2e") {
				t.Errorf("v.m.chenzhongtech.com missing anonymous session cookie did, got %q", cookie)
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(ksHTML("3xe2e001")))

		case origHost == "www.kuaishou.com" && r.URL.Path == "/short-video/3xe2e002":
			if strings.Contains(cookie, "userId=ks_e2e_secret_99") && strings.Contains(cookie, "kpf=PC_WEB") {
				ksMainSawCreds.Store(true)
			} else {
				t.Errorf("www.kuaishou.com missing KUAISHOU_COOKIE, got %q", cookie)
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(ksHTML("3xe2e002")))

		// Xiaohongshu xhs.com (normalized to xhslink.com) & xhslink.cn -> www.xiaohongshu.com
		case origHost == "xhslink.com" && r.URL.Path == "/a/xhs_short1":
			if cookie != "" {
				t.Errorf("xhslink.com leaked XIAOHONGSHU_COOKIE: %q", cookie)
			} else {
				xhsComNormalizedNoCreds.Store(true)
			}
			http.Redirect(w, r, "https://www.xiaohongshu.com/explore/"+xhsNoteID+"?xsec_token=e2e_tok", http.StatusFound)

		case origHost == "xhslink.cn" && r.URL.Path == "/a/xhs_short2":
			if cookie != "" {
				t.Errorf("xhslink.cn leaked XIAOHONGSHU_COOKIE: %q", cookie)
			} else {
				xhsCnNoCreds.Store(true)
			}
			http.Redirect(w, r, "https://www.xiaohongshu.com/explore/"+xhsNoteID+"?xsec_token=e2e_tok", http.StatusFound)

		case origHost == "www.xhslink.cn" && r.URL.Path == "/a/xhs_short3":
			if cookie != "" {
				t.Errorf("www.xhslink.cn leaked XIAOHONGSHU_COOKIE: %q", cookie)
			} else {
				xhsWwwCnNoCreds.Store(true)
			}
			http.Redirect(w, r, "https://www.rednote.com/explore/"+xhsNoteID+"?xsec_token=e2e_tok", http.StatusFound)

		case origHost == "www.rednote.com" && r.URL.Path == "/explore/"+xhsNoteID:
			if strings.Contains(cookie, "xhs_e2e_secret") || strings.Contains(cookie, "xhs_sess_99") {
				t.Errorf("www.rednote.com leaked cross-TLD XIAOHONGSHU_COOKIE: %q", cookie)
			} else {
				rednoteSawNoXhsCreds.Add(1)
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(xhsHTML))

		case origHost == "www.xiaohongshu.com" && r.URL.Path == "/explore/"+xhsNoteID:
			if strings.Contains(cookie, "a1=xhs_e2e_secret") && strings.Contains(cookie, "web_session=xhs_sess_99") {
				xhsMainHitsWithCreds.Add(1)
			} else {
				t.Errorf("www.xiaohongshu.com missing XIAOHONGSHU_COOKIE, got %q", cookie)
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(xhsHTML))

		default:
			t.Errorf("unexpected upstream request: %s %s%s", r.Method, origHost, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// 1. Kuaishou short -> rotating chenzhongtech (no KUAISHOU_COOKIE leaked, normalized to v.m.chenzhongtech.com)
	ksRes1 := doJSONRequest(t, h, http.MethodGet, "/api/v1/parse/kuaishou?url="+url.QueryEscape("https://v.kuaishou.com/ks_short"), nil)
	if ksRes1.Code != contract.CodeOK || !strings.Contains(string(ksRes1.Data), "https://txmov2.a.kwimgs.com/upic/3xe2e001.mp4") {
		t.Fatalf("kuaishou short link E2E failed: code=%d data=%s", ksRes1.Code, string(ksRes1.Data))
	}
	if !ksShortSawNoCookie.Load() || !ksChenzhongNormalized.Load() {
		t.Fatalf("expected short-no-cookie=%v and normalized-chenzhong=%v", ksShortSawNoCookie.Load(), ksChenzhongNormalized.Load())
	}

	// 2. Kuaishou main domain receives KUAISHOU_COOKIE properly
	ksRes2 := doJSONRequest(t, h, http.MethodGet, "/api/v1/parse/kuaishou?url="+url.QueryEscape("https://www.kuaishou.com/short-video/3xe2e002"), nil)
	if ksRes2.Code != contract.CodeOK || !ksMainSawCreds.Load() {
		t.Fatalf("kuaishou main domain E2E failed: code=%d sawCreds=%v data=%s", ksRes2.Code, ksMainSawCreds.Load(), string(ksRes2.Data))
	}

	// 3. Xiaohongshu xhs.com -> normalized to xhslink.com (zero cookie) -> www.xiaohongshu.com (carries XIAOHONGSHU_COOKIE)
	xhsRes1 := doJSONRequest(t, h, http.MethodGet, "/api/v1/parse/xiaohongshu?url="+url.QueryEscape("https://xhs.com/a/xhs_short1"), nil)
	if xhsRes1.Code != contract.CodeOK || !strings.Contains(string(xhsRes1.Data), "https://sns-video-bd.xhscdn.com/e2e_xhs.mp4") {
		t.Fatalf("xiaohongshu xhs.com E2E failed: code=%d data=%s", xhsRes1.Code, string(xhsRes1.Data))
	}

	// 4. Xiaohongshu xhslink.cn -> zero cookie -> www.xiaohongshu.com (carries XIAOHONGSHU_COOKIE)
	xhsRes2 := doJSONRequest(t, h, http.MethodGet, "/api/v1/parse/xiaohongshu?url="+url.QueryEscape("https://xhslink.cn/a/xhs_short2"), nil)
	if xhsRes2.Code != contract.CodeOK {
		t.Fatalf("xiaohongshu xhslink.cn E2E failed: code=%d data=%s", xhsRes2.Code, string(xhsRes2.Data))
	}

	// 5. www.xhslink.cn -> zero cookie -> www.rednote.com (MUST NOT leak XIAOHONGSHU_COOKIE across TLDs!)
	xhsRes3 := doJSONRequest(t, h, http.MethodGet, "/api/v1/parse?url="+url.QueryEscape("https://www.xhslink.cn/a/xhs_short3"), nil)
	if xhsRes3.Code != contract.CodeOK {
		t.Fatalf("www.xhslink.cn -> www.rednote.com E2E failed: code=%d msg=%q data=%s", xhsRes3.Code, xhsRes3.Msg, string(xhsRes3.Data))
	}

	// 6. Bare scheme-less www.rednote.com link via /api/v1/parse/rednote alias -> zero XIAOHONGSHU_COOKIE leak
	xhsRes4 := doJSONRequest(t, h, http.MethodPost, "/api/v1/parse/rednote", []byte(`{"url":"快看 www.rednote.com/explore/`+xhsNoteID+`?xsec_token=e2e_tok"}`))
	if xhsRes4.Code != contract.CodeOK {
		t.Fatalf("bare www.rednote.com via /api/v1/parse/rednote failed: code=%d msg=%q data=%s", xhsRes4.Code, xhsRes4.Msg, string(xhsRes4.Data))
	}

	if !xhsComNormalizedNoCreds.Load() || !xhsCnNoCreds.Load() || !xhsWwwCnNoCreds.Load() || xhsMainHitsWithCreds.Load() != 2 || rednoteSawNoXhsCreds.Load() != 2 {
		t.Fatalf("xiaohongshu credential isolation mismatch: xhsCom=%v xhsCn=%v xhsWwwCn=%v mainHits=%d rednoteNoLeakHits=%d",
			xhsComNormalizedNoCreds.Load(), xhsCnNoCreds.Load(), xhsWwwCnNoCreds.Load(), xhsMainHitsWithCreds.Load(), rednoteSawNoXhsCreds.Load())
	}
}

func TestSecurityE2E_BatchEndpointGuardrailsZeroUpstreamOnHostileAndExtractOnly(t *testing.T) {
	var upstreamHits atomic.Int32
	h := newFullStackSecurityServer(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		t.Errorf("unexpected upstream request: %s %s%s", r.Method, r.Header.Get(httpxtest.HeaderOriginalHost), r.URL.RequestURI())
		w.WriteHeader(http.StatusInternalServerError)
	})

	// 1. Hostile / spoofed bare / media CDN inputs in POST /api/v1/parse/batch text -> 400 + data:[] + 0 upstream hits
	for _, badBody := range []string{
		`{"text":"https://evil.com/1 https://fake-rednote.org/explore/66112233445566778899aabb"}`,
		`{"text":"evil-xhslink.cn/o/abc sub.xhslink.cn/a/123 https://sns-img-bd.xhscdn.com/notes_pre_post/key"}`,
		`{"extract_only":true,"text":"https://evil.com/1 evil-xhslink.cn/o/abc"}`,
	} {
		assertFail400(t, "POST /api/v1/parse/batch "+badBody,
			doJSONRequest(t, h, http.MethodPost, "/api/v1/parse/batch", []byte(badBody)))
	}

	// 2. extract_only: true on real platform links -> 200 OK + 0 upstream hits
	extEnv := doJSONRequest(t, h, http.MethodPost, "/api/v1/parse/batch",
		[]byte(`{"extract_only":true,"text":"xhslink.cn/o/abc1 和 www.rednote.com/explore/66112233445566778899aabb 和 https://b23.tv/BV1mqyAzSEcp"}`))
	if extEnv.Code != contract.CodeOK || !strings.Contains(string(extEnv.Data), `"count":3`) {
		t.Fatalf("batch extract_only failed: code=%d data=%s", extEnv.Code, string(extEnv.Data))
	}

	// 3. Full-stack offline initial_state JSON object POST to /api/v1/parse/xiaohongshu -> 200 OK + 0 upstream hits!
	const offlineNoteID = "66112233445566778899aabb"
	offlinePayload := `{
		"url": "https://www.xiaohongshu.com/explore/` + offlineNoteID + `?xsec_token=offline_tok",
		"initial_state": {
			"note": {
				"noteId": "` + offlineNoteID + `",
				"type": "normal",
				"title": "全栈WebView离线State直解",
				"user": {"userId": "5f0011223344556677889900", "nickname": "测试作者"},
				"imageList": [{"fileId": "c/notes_pre_post/1040g00831offline_key", "width": 1080, "height": 1440}]
			},
			"url": "https://www.xiaohongshu.com/explore/` + offlineNoteID + `?xsec_token=offline_tok"
		}
	}`
	offlineEnv := doJSONRequest(t, h, http.MethodPost, "/api/v1/parse/xiaohongshu", []byte(offlinePayload))
	if offlineEnv.Code != contract.CodeOK || !strings.Contains(string(offlineEnv.Data), "全栈WebView离线State直解") {
		t.Fatalf("full-stack offline initial_state POST failed: code=%d msg=%q data=%s", offlineEnv.Code, offlineEnv.Msg, string(offlineEnv.Data))
	}

	if got := upstreamHits.Load(); got != 0 {
		t.Fatalf("expected 0 upstream hits across hostile, extract_only, and offline initial_state E2E tests, got %d", got)
	}
}

func TestSecurityE2E_BilibiliPipigxNeteaseAndPlatformsMetadata(t *testing.T) {
	var (
		evilHits        atomic.Int32
		biliBangumiHits atomic.Int32
		music163Hits    atomic.Int32
		pipigxPostHits  atomic.Int32
		sawNeteaseAPI   atomic.Int32
	)

	h := newFullStackSecurityServer(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		// Bilibili valid short links (GET only)
		case origHost == "bili2233.cn" && r.URL.Path == "/e2e1":
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			http.Redirect(w, r, "https://www.bilibili.com/video/BV1mqyAzSEcp", http.StatusFound)
		case origHost == "b23.tv" && r.URL.Path == "/e2e2":
			http.Redirect(w, r, "https://www.bilibili.com/video/BV1mqyAzSEcp", http.StatusFound)
		case origHost == "bili.im" && r.URL.Path == "/e2e3":
			http.Redirect(w, r, "https://www.bilibili.com/video/BV1mqyAzSEcp", http.StatusFound)

		// Bilibili malicious short-link redirects
		case origHost == "b23.tv" && r.URL.Path == "/toEvil":
			http.Redirect(w, r, "https://evil.com/steal", http.StatusFound)
		case origHost == "b23.tv" && r.URL.Path == "/multiLoc":
			w.Header().Add("Location", "https://www.bilibili.com/video/BV1mqyAzSEcp")
			w.Header().Add("Location", "https://www.bilibili.com/video/BV1xx411c7mD")
			w.WriteHeader(http.StatusFound)
		case origHost == "b23.tv" && r.URL.Path == "/loopA":
			http.Redirect(w, r, "https://b23.tv/loopB", http.StatusFound)
		case origHost == "b23.tv" && r.URL.Path == "/loopB":
			http.Redirect(w, r, "https://b23.tv/loopA", http.StatusFound)
		case origHost == "www.bilibili.com" && strings.HasPrefix(r.URL.Path, "/bangumi/"):
			biliBangumiHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)

		// Bilibili API
		case origHost == "api.bilibili.com" && r.URL.Path == "/x/web-interface/view":
			writeBiliMockView(w, r.URL.Query().Get("bvid"))
		case origHost == "api.bilibili.com" && r.URL.Path == "/x/player/playurl":
			writeBiliMockPlayURL(w)

		// Pipigx API
		case origHost == "h5.pipigx.com" && r.URL.Path == "/ppapi/share/fetch_content":
			pipigxPostHits.Add(1)
			var body struct {
				PID int64 `json:"pid"`
				Mid int64 `json:"mid"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if body.PID != 111111 || body.Mid != 222222 {
				t.Errorf("unexpected pipigx payload: pid=%d mid=%d", body.PID, body.Mid)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"ret": 1,
				"data": {
					"post": {
						"pid": 111111,
						"mid": 222222,
						"content": "皮皮搞笑E2E视频",
						"ct": 1735660800,
						"user": {"id": 222222, "name": "搞笑达人"},
						"imgs": [{"id": 9901, "w": 720, "h": 1280}],
						"videos": {"9901": {"url": "https://file.ippzone.com/zyvd/e2e_111111.mp4", "thumb": 9901, "dur": 12.5}}
					}
				}
			}`))

		// NetEase direct web host must NEVER be hit when URL already carries #/song?id=123456
		case origHost == "music.163.com":
			music163Hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)

		// NetEase API endpoints
		case origHost == "interface3.music.163.com" && r.URL.Path == "/eapi/song/enhance/player/url/v1":
			sawNeteaseAPI.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"data":[{"id":123456,"url":"https://m801.music.126.net/e2e_123456.flac","br":999000,"size":10485760,"type":"flac","encodeType":"flac","level":"exhigh","time":200000}]}`))
		case origHost == "interface3.music.163.com" && r.URL.Path == "/api/v3/song/detail":
			sawNeteaseAPI.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"songs":[{"id":123456,"name":"网易云Fragment保留E2E","dt":200000,"publishTime":1735660800000,"ar":[{"id":1,"name":"测试歌手"}],"al":{"id":2,"name":"测试专辑","picUrl":"https://p2.music.126.net/e2e_cover.jpg"}}]}`))
		case origHost == "interface3.music.163.com" && r.URL.Path == "/api/song/lyric":
			sawNeteaseAPI.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"lrc":{"lyric":"[00:00.00] E2E歌词"}}`))

		case origHost == "evil.com":
			evilHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)

		default:
			t.Errorf("unexpected upstream request: %s %s%s", r.Method, origHost, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// 1. Bilibili valid short links (bili2233.cn / b23.tv / bili.im)
	for _, shortURL := range []string{
		"https://bili2233.cn/e2e1",
		"https://b23.tv/e2e2",
		"https://bili.im/e2e3",
	} {
		env := doJSONRequest(t, h, http.MethodGet, "/api/v1/parse/bilibili?url="+url.QueryEscape(shortURL), nil)
		if env.Code != contract.CodeOK || !strings.Contains(string(env.Data), `"bvid":"BV1mqyAzSEcp"`) {
			t.Fatalf("bilibili short link %q failed: code=%d data=%s", shortURL, env.Code, string(env.Data))
		}
	}

	// 2. Bilibili short-link guardrails & non-/video/ zero-network rejection
	for _, bad := range []struct {
		name string
		u    string
	}{
		{"external redirect", "https://b23.tv/toEvil"},
		{"multiple Location headers", "https://b23.tv/multiLoc"},
		{"redirect loop", "https://b23.tv/loopA"},
		{"non-video bangumi path", "https://www.bilibili.com/bangumi/play/ep1"},
	} {
		assertFail400(t, "bilibili "+bad.name,
			doJSONRequest(t, h, http.MethodGet, "/api/v1/parse/bilibili?url="+url.QueryEscape(bad.u), nil))
	}
	if evilHits.Load() != 0 || biliBangumiHits.Load() != 0 {
		t.Fatalf("expected 0 evil/bangumi hits, got evil=%d bangumi=%d", evilHits.Load(), biliBangumiHits.Load())
	}

	// 3. Pipigx unencoded valid URL succeeds; evil URL with outer pid/mid fails with 400 and 0 upstream calls
	ppgxOK := doJSONRequest(t, h, http.MethodGet,
		"/api/v1/parse/pipigx?url=https://h5.ippzone.com/pp/post/123?pid=111111&mid=222222", nil)
	if ppgxOK.Code != contract.CodeOK || pipigxPostHits.Load() != 1 || !strings.Contains(string(ppgxOK.Data), "https://file.ippzone.com/zyvd/e2e_111111.mp4") {
		t.Fatalf("pipigx unencoded URL failed: code=%d hits=%d data=%s", ppgxOK.Code, pipigxPostHits.Load(), string(ppgxOK.Data))
	}

	ppgxBad := doJSONRequest(t, h, http.MethodGet,
		"/api/v1/parse/pipigx?url=https://evil.com/?foo=1&pid=111111&mid=222222", nil)
	assertFail400(t, "pipigx evil URL with outer pid/mid", ppgxBad)
	if evilHits.Load() != 0 || pipigxPostHits.Load() != 1 {
		t.Fatalf("expected 0 additional upstream hits for evil pipigx URL, got evil=%d pipigxHits=%d", evilHits.Load(), pipigxPostHits.Load())
	}

	// 4. NetEase POST JSON with #/song?id=123456 preserves fragment and performs 0 short-link requests
	neBody := []byte(`{"url":"https://music.163.com/#/song?id=123456"}`)
	for _, endpoint := range []string{"/api/v1/parse/netease", "/api/v1/parse"} {
		neEnv := doJSONRequest(t, h, http.MethodPost, endpoint, neBody)
		if neEnv.Code != contract.CodeOK || !strings.Contains(string(neEnv.Data), `"song_id":"123456"`) || !strings.Contains(string(neEnv.Data), "https://m801.music.126.net/e2e_123456.flac") {
			t.Fatalf("netease fragment POST %s failed: code=%d data=%s", endpoint, neEnv.Code, string(neEnv.Data))
		}
	}
	if music163Hits.Load() != 0 {
		t.Fatalf("expected 0 short-link requests to music.163.com for direct #/song URL, got %d", music163Hits.Load())
	}
	if sawNeteaseAPI.Load() != 6 {
		t.Fatalf("expected 6 NetEase API calls across 2 requests (player/detail/lyric), got %d", sawNeteaseAPI.Load())
	}

	// 5. /api/v1/platforms metadata audit: all 13 platforms present, every domain contains '.', zero media CDNs
	platEnv := doJSONRequest(t, h, http.MethodGet, "/api/v1/platforms", nil)
	if platEnv.Code != contract.CodeOK {
		t.Fatalf("/api/v1/platforms failed: code=%d", platEnv.Code)
	}
	var platData struct {
		Count     int `json:"count"`
		Platforms []struct {
			Name    string   `json:"name"`
			Domains []string `json:"domains"`
		} `json:"platforms"`
	}
	if err := json.Unmarshal(platEnv.Data, &platData); err != nil {
		t.Fatalf("unmarshal /api/v1/platforms data: %v", err)
	}
	if platData.Count != 13 || len(platData.Platforms) != 13 {
		t.Fatalf("expected 13 platforms, got count=%d len=%d", platData.Count, len(platData.Platforms))
	}
	for _, p := range platData.Platforms {
		if len(p.Domains) == 0 {
			t.Errorf("platform %q has empty domains list", p.Name)
		}
		for _, dom := range p.Domains {
			if !strings.Contains(dom, ".") {
				t.Errorf("platform %q exposes bare keyword domain %q", p.Name, dom)
			}
			lower := strings.ToLower(dom)
			if strings.Contains(lower, "weibocdn.com") || strings.Contains(lower, "toutiaocdn.com") {
				t.Errorf("platform %q exposes media CDN %q", p.Name, dom)
			}
		}
	}
}

type countingQRAuthParser struct {
	mockPlatform
	createCalls atomic.Int32
	logoutCalls atomic.Int32
}

func (c *countingQRAuthParser) CreateAuthQRCode(_ context.Context, _ string) (any, error) {
	c.createCalls.Add(1)
	return map[string]any{"session_id": "dy_qr_sec_test", "status": "waiting"}, nil
}

func (c *countingQRAuthParser) GetAuthQRCodeStatus(_ context.Context, sessionID string) (any, error) {
	return map[string]any{"session_id": sessionID, "status": "waiting"}, nil
}

func (c *countingQRAuthParser) GetAuthQRCodeImage(_ string) ([]byte, error) {
	return []byte("\x89PNG\r\n\x1a\nmock"), nil
}

func (c *countingQRAuthParser) GetAuthSession() any {
	return map[string]any{"logged_in": false}
}

func (c *countingQRAuthParser) LogoutAuthSession() error {
	c.logoutCalls.Add(1)
	return nil
}

func TestSecurityE2E_AuthCrossSiteBlockingCORSRestrictionAndQRCreateRateLimit(t *testing.T) {
	reg := registry.New()
	dyAuth := &countingQRAuthParser{mockPlatform: mockPlatform{name: "douyin"}}
	reg.MustRegister(dyAuth)

	// 1. No API_KEY configured + production rate limit enabled:
	//    - No wildcard Access-Control-Allow-Origin: * on /api/v1/auth/*
	//    - Sec-Fetch-Site: cross-site rejected with HTTP 403 + code:401 + 0 provider calls
	//    - Dedicated per-IP rate limiter on /qrcode/create trips after burst=3 without blocking /session
	srvNoKey, err := New(Dependencies{
		Config: Config{
			APIKey:         "",
			RateLimitRPS:   30,
			RateLimitBurst: 60,
		},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srvNoKey.Handler()

	// Normal local curl & same-origin / none / same-site requests succeed without wildcard CORS.
	for _, sfs := range []string{"", "none", "same-origin", "same-site"} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/douyin/session", nil)
		req.RemoteAddr = "127.0.0.1:40001"
		if sfs != "" {
			req.Header.Set("Sec-Fetch-Site", sfs)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"code":200`) {
			t.Fatalf("session with Sec-Fetch-Site=%q failed: HTTP %d body=%s", sfs, rec.Code, rec.Body.String())
		}
		if gotACAO := rec.Header().Get("Access-Control-Allow-Origin"); gotACAO != "" {
			t.Fatalf("expected no Access-Control-Allow-Origin header on /api/v1/auth/* without API_KEY, got %q", gotACAO)
		}
		if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("expected Cache-Control: no-store on /api/v1/auth/*, got %q", rec.Header().Get("Cache-Control"))
		}
	}

	// OPTIONS preflight on /api/v1/auth/* without API_KEY must NOT emit Access-Control-Allow-Origin: *.
	optReq := httptest.NewRequest(http.MethodOptions, "/api/v1/auth/douyin/qrcode/create", nil)
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, optReq)
	if optRec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("OPTIONS /api/v1/auth/* without API_KEY emitted ACAO=%q", optRec.Header().Get("Access-Control-Allow-Origin"))
	}

	// Cross-site requests (e.g. malicious website <img src=".../qrcode/create"> or fetch) MUST be blocked with 403 and 0 provider calls.
	for _, tc := range []struct {
		method string
		path   string
		sfs    string
	}{
		{http.MethodGet, "/api/v1/auth/douyin/qrcode/create", "cross-site"},
		{http.MethodPost, "/api/v1/auth/douyin/qrcode/create", "Cross-Site"},
		{http.MethodGet, "/api/v1/auth/douyin/session", "cross-site"},
		{http.MethodPost, "/api/v1/auth/douyin/logout", "CROSS-SITE"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.RemoteAddr = "127.0.0.1:40002"
		req.Header.Set("Sec-Fetch-Site", tc.sfs)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with Sec-Fetch-Site=%q: expected HTTP 403, got %d (body=%s)", tc.method, tc.path, tc.sfs, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"code":401`) || !strings.Contains(rec.Body.String(), `"data":[]`) {
			t.Fatalf("%s %s cross-site body mismatch: %s", tc.method, tc.path, rec.Body.String())
		}
		if gotACAO := rec.Header().Get("Access-Control-Allow-Origin"); gotACAO != "" {
			t.Fatalf("cross-site rejection must not emit ACAO, got %q", gotACAO)
		}
	}
	if dyAuth.createCalls.Load() != 0 || dyAuth.logoutCalls.Load() != 0 {
		t.Fatalf("cross-site requests must never reach auth provider: create=%d logout=%d", dyAuth.createCalls.Load(), dyAuth.logoutCalls.Load())
	}

	// Dedicated per-IP QR-create rate limiter: first 3 succeed (burst=3), 4th returns code:429 without invoking CreateAuthQRCode.
	const ipA = "198.51.100.42:5555"
	for i := 1; i <= 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/douyin/qrcode/create", nil)
		req.RemoteAddr = ipA
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), `"code":200`) {
			t.Fatalf("qrcode/create #%d expected 200, got %s", i, rec.Body.String())
		}
	}
	req4 := httptest.NewRequest(http.MethodGet, "/api/v1/auth/douyin/qrcode/create", nil)
	req4.RemoteAddr = ipA
	rec4 := httptest.NewRecorder()
	h.ServeHTTP(rec4, req4)
	if !strings.Contains(rec4.Body.String(), `"code":429`) || !strings.Contains(rec4.Body.String(), `"data":[]`) {
		t.Fatalf("qrcode/create #4 expected code:429 + data:[], got %s", rec4.Body.String())
	}
	if dyAuth.createCalls.Load() != 3 {
		t.Fatalf("rate-limited qrcode/create #4 must not call provider: createCalls=%d", dyAuth.createCalls.Load())
	}

	// Same IP polling /qrcode/status and /session is NOT blocked by the QR-create limiter.
	stReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/douyin/qrcode/status?session_id=dy_qr_sec_test", nil)
	stReq.RemoteAddr = ipA
	stRec := httptest.NewRecorder()
	h.ServeHTTP(stRec, stReq)
	if !strings.Contains(stRec.Body.String(), `"code":200`) {
		t.Fatalf("qrcode/status on same IP must not be throttled by qrcode/create limiter: %s", stRec.Body.String())
	}

	// Another IP has its own independent QR-create bucket.
	otherIPReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/douyin/qrcode/create", nil)
	otherIPReq.RemoteAddr = "198.51.100.99:5555"
	otherIPRec := httptest.NewRecorder()
	h.ServeHTTP(otherIPRec, otherIPReq)
	if !strings.Contains(otherIPRec.Body.String(), `"code":200`) || dyAuth.createCalls.Load() != 4 {
		t.Fatalf("independent IP should succeed: body=%s calls=%d", otherIPRec.Body.String(), dyAuth.createCalls.Load())
	}

	// 2. With API_KEY configured: wildcard CORS is allowed for authenticated cross-origin callers,
	//    while unauthenticated cross-site requests are still blocked with code:401.
	srvWithKey, err := New(Dependencies{
		Config: Config{
			APIKey:       "auth-sec-key",
			RateLimitRPS: 0,
		},
		Registry: reg,
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New with key failed: %v", err)
	}
	hk := srvWithKey.Handler()

	unauthCross := httptest.NewRequest(http.MethodGet, "/api/v1/auth/douyin/qrcode/create", nil)
	unauthCross.Header.Set("Sec-Fetch-Site", "cross-site")
	unauthCrossRec := httptest.NewRecorder()
	hk.ServeHTTP(unauthCrossRec, unauthCross)
	if !strings.Contains(unauthCrossRec.Body.String(), `"code":401`) || dyAuth.createCalls.Load() != 4 {
		t.Fatalf("unauthenticated cross-site request with API_KEY set must fail 401 without calling provider: %s", unauthCrossRec.Body.String())
	}

	authCross := httptest.NewRequest(http.MethodGet, "/api/v1/auth/douyin/session", nil)
	authCross.Header.Set("Sec-Fetch-Site", "cross-site")
	authCross.Header.Set("X-API-Key", "auth-sec-key")
	authCrossRec := httptest.NewRecorder()
	hk.ServeHTTP(authCrossRec, authCross)
	if !strings.Contains(authCrossRec.Body.String(), `"code":200`) || authCrossRec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("authenticated cross-site call with API_KEY should pass with CORS: acao=%q body=%s",
			authCrossRec.Header().Get("Access-Control-Allow-Origin"), authCrossRec.Body.String())
	}
}
