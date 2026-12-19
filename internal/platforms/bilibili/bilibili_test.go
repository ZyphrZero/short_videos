package bilibili

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func TestInfoAndRegistryDetect(t *testing.T) {
	p := New(nil)
	info := p.Info()
	if info.Name != "bilibili" {
		t.Fatalf("expected Name=bilibili, got %q", info.Name)
	}
	if len(info.LegacyPaths) != 2 {
		t.Fatalf("expected both bilibili.php and index.php legacy paths, got %+v", info.LegacyPaths)
	}

	wantDomains := shareurl.PlatformHosts("bilibili")
	if !slices.Equal(info.Domains, wantDomains) {
		t.Fatalf("Info().Domains = %v, want %v", info.Domains, wantDomains)
	}
	for _, forbidden := range []string{"bilibili", "b23", "bili2233"} {
		if slices.Contains(info.Domains, forbidden) {
			t.Fatalf("Info().Domains must not contain bare keyword %q: %v", forbidden, info.Domains)
		}
	}

	reg := registry.New()
	reg.MustRegister(p)
	for _, sample := range []string{
		"【Go语言重构实战】 https://b23.tv/AbCdEfG",
		"https://bili2233.cn/xyz123",
		"https://bili.im/short1",
		"https://www.bilibili.com/video/BV1xx411c7mD/?p=2",
		"https://www.bilibili.com/video/BV1xx411c7mD?from=douyin",
		"https://m.bilibili.com/video/av170001",
	} {
		matched, _, ok := reg.Detect(sample)
		if !ok || matched == nil || matched.Info().Name != "bilibili" {
			t.Fatalf("Detect(%q) failed", sample)
		}
	}
	for _, bad := range []string{
		"https://evil-bilibili.com/video/BV1xx411c7mD",
		"https://b23-fake.example.com/AbCdEfG",
	} {
		if matched, _, ok := reg.Detect(bad); ok && matched != nil {
			t.Fatalf("Detect(%q) unexpectedly matched %q", bad, matched.Info().Name)
		}
	}
}

func TestShortLinkGETMultiPartNoNPlusOneAndSeasonMeta(t *testing.T) {
	var playurlCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "bili2233.cn" && r.URL.Path == "/xyz123":
			// Real bili2233.cn returns -404 on HEAD; ensure parser strictly uses GET!
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"code":-404}`))
				return
			}
			// Redirect carries ?p=2 which legacy cleanUrlParameters erroneously stripped!
			http.Redirect(w, r, "https://www.bilibili.com/video/BV1xx411c7mD?p=2&share_source=copy_web", http.StatusFound)

		case origHost == "api.bilibili.com" && r.URL.Path == "/x/web-interface/view":
			if r.Header.Get("Referer") != "https://www.bilibili.com/" {
				t.Errorf("missing Referer header on view API")
			}
			if !strings.Contains(r.Header.Get("Cookie"), "buvid3=") {
				t.Errorf("expected automatic buvid3 cookie on cookie-free request, got %q", r.Header.Get("Cookie"))
			}
			if r.URL.Query().Get("bvid") != "BV1xx411c7mD" {
				http.Error(w, "wrong bvid", http.StatusBadRequest)
				return
			}

			// Build a 30-episode multi-P course + ugc_season collection to verify NO N+1 playurl storm!
			var pages []map[string]any
			for i := 1; i <= 30; i++ {
				dur := int64(90 * i)
				if i == 30 {
					dur = 90061 // > 24 hours (25:01:01) to test HMS formatting without 24h wraparound or -1s bug
				}
				pages = append(pages, map[string]any{
					"cid":       10000 + i,
					"page":      i,
					"part":      fmt.Sprintf("第%d讲", i),
					"duration":  dur,
					"dimension": map[string]any{"width": 1920, "height": 1080},
				})
			}

			resp := map[string]any{
				"code":    0,
				"message": "0",
				"data": map[string]any{
					"bvid":     "BV1xx411c7mD",
					"aid":      170001,
					"videos":   30,
					"pic":      "http://i0.hdslb.com/bfs/archive/cover.jpg",
					"title":    "Go 高并发架构全套课程",
					"desc":     "全套30讲实战课程",
					"pubdate":  1735660800,
					"duration": 120000,
					"cid":      10001,
					"owner": map[string]any{
						"mid":  543210987,
						"name": "硬核UP主",
						"face": "http://i1.hdslb.com/bfs/face/up.jpg",
					},
					"stat": map[string]any{
						"view":     250000,
						"danmaku":  1800,
						"reply":    640,
						"favorite": 12000,
						"coin":     8900,
						"share":    1500,
						"like":     19000,
					},
					"pages": pages,
					"ugc_season": map[string]any{
						"id":       8801,
						"title":    "Go进阶合集",
						"cover":    "http://i0.hdslb.com/bfs/archive/season.jpg",
						"ep_count": 2,
						"sections": []map[string]any{
							{
								"id":    1,
								"title": "正片",
								"episodes": []map[string]any{
									{"id": 1, "aid": 170001, "bvid": "BV1xx411c7mD", "cid": 10001, "title": "合集第一部", "page": map[string]any{"duration": 180}},
									{"id": 2, "aid": 170002, "bvid": "BV1yy411c7mE", "cid": 20001, "title": "合集第二部", "page": map[string]any{"duration": 360}},
								},
							},
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)

		case origHost == "api.bilibili.com" && r.URL.Path == "/x/player/playurl":
			playurlCalls.Add(1)
			if gotCid := r.URL.Query().Get("cid"); gotCid != "10002" {
				t.Errorf("expected target episode P2 cid=10002, got cid=%q", gotCid)
			}
			if gotQN := r.URL.Query().Get("qn"); gotQN != "80" {
				t.Errorf("expected default cookie-free qn=80, got qn=%q", gotQN)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality":            80,
					"format":             "mp4",
					"timelength":         180000,
					"accept_quality":     []int{112, 80, 64, 32},
					"accept_description": []string{"高清 1080P+", "高清 1080P", "高清 720P", "清晰 480P"},
					"durl": []map[string]any{
						{
							"order":  1,
							"length": 180000,
							"size":   20971520,
							"url":    "https://cn-sh-fx-01.bilivideo.com/upgcxcode/p2_signed.mp4?upsig=genuine_sig&oi=1",
							"backup_url": []string{
								"https://upos-sz-mirrorhw.bilivideo.com/upgcxcode/p2_signed.mp4?upsig=mirror_sig_1",
								"http://upos-sz-mirrorali.bilivideo.com/upgcxcode/p2_signed.mp4?upsig=mirror_sig_2",
							},
						},
					},
				},
			})

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(httpxtest.NewHostRewriteClient(srv))
	res, err := p.Parse(context.Background(), &registry.ParseRequest{
		RawText: "【Go语言课程】 https://bili2233.cn/xyz123 强烈推荐！",
	})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	if calls := playurlCalls.Load(); calls != 1 {
		t.Fatalf("expected exactly 1 playurl call (no N+1 storm across 30 episodes), got %d", calls)
	}

	m := res.Media
	if m.Type != contract.MediaTypeVideo {
		t.Fatalf("expected type=video, got %q", m.Type)
	}
	if m.URL != "https://cn-sh-fx-01.bilivideo.com/upgcxcode/p2_signed.mp4?upsig=genuine_sig&oi=1" {
		t.Fatalf("unexpected primary URL: %q", m.URL)
	}
	if m.Quality != "1080p" || m.Size != 20971520 || m.SizeLabel != "20.00MB" {
		t.Fatalf("unexpected quality=%q size=%d label=%q", m.Quality, m.Size, m.SizeLabel)
	}
	if m.Duration == nil || *m.Duration != 180 {
		t.Fatalf("expected P2 duration=180s, got %v", m.Duration)
	}
	if m.Author.Name != "硬核UP主" || m.Author.ID != "543210987" || !strings.HasPrefix(m.Author.Avatar, "https://") {
		t.Fatalf("unexpected author: %+v", m.Author)
	}
	if len(m.VideoBackup) != 2 || m.VideoBackup[0].Size != 20971520 || m.VideoBackup[0].QualityType != contract.QualityType1080P {
		t.Fatalf("unexpected video_backup: %+v", m.VideoBackup)
	}

	if m.Extra["bvid"] != "BV1xx411c7mD" || m.Extra["aid"] != "170001" || m.Extra["cid"] != "10002" || m.Extra["page"] != 2 {
		t.Fatalf("unexpected extra IDs/page: bvid=%v aid=%v cid=%v page=%v", m.Extra["bvid"], m.Extra["aid"], m.Extra["cid"], m.Extra["page"])
	}
	epList, ok := m.Extra["pages"].([]EpisodeMeta)
	if !ok || len(epList) != 30 {
		t.Fatalf("expected 30 EpisodeMeta items in extra.pages, got %T (len=%d)", m.Extra["pages"], len(epList))
	}
	if epList[0].DurationFormat != "00:01:30" {
		t.Fatalf("off-by-one duration format bug: expected 00:01:30 for 90s, got %q", epList[0].DurationFormat)
	}
	if epList[29].DurationFormat != "25:01:01" {
		t.Fatalf("24h wraparound duration format bug: expected 25:01:01 for 90061s, got %q", epList[29].DurationFormat)
	}
	season, ok := m.Extra["season"].(SeasonMeta)
	if !ok || season.ID != "8801" || len(season.Episodes) != 2 {
		t.Fatalf("expected structured SeasonMeta in extra.season, got %+v", m.Extra["season"])
	}
}

func TestAVNumberNativeAndRiskControlSpiRetryAndCookieEnhancement(t *testing.T) {
	var viewAttempts atomic.Int32
	var spiCalled atomic.Bool
	var sawHighQN atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(httpxtest.HeaderOriginalHost) != "api.bilibili.com" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/x/frontend/finger/spi":
			spiCalled.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"b_3": "REAL-BUVID3-INFOC",
					"b_4": "REAL-BUVID4-VAL",
				},
			})

		case "/x/web-interface/view":
			// Ensure av170001 uses ?aid=170001 (NOT ?bvid=av170001).
			if r.URL.Query().Get("aid") != "170001" || r.URL.Query().Get("bvid") != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": -400, "message": "请求错误"})
				return
			}
			attempt := viewAttempts.Add(1)
			cookie := r.Header.Get("Cookie")
			if attempt == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": -352, "message": "风控校验失败"})
				return
			}
			if !strings.Contains(cookie, "buvid3=REAL-BUVID3-INFOC") ||
				!strings.Contains(cookie, "buvid4=REAL-BUVID4-VAL") ||
				!strings.Contains(cookie, "SESSDATA=user_vip_token") {
				t.Errorf("retry missing merged real buvid3/buvid4 + SESSDATA cookie: %q", cookie)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     "BV17x411w7KC",
					"aid":      170001,
					"title":    "AV号原生解析与高码率Cookie测试",
					"desc":     "测试描述",
					"pic":      "https://i0.hdslb.com/cover.jpg",
					"pubdate":  1735660800,
					"duration": 60,
					"cid":      99001,
					"owner":    map[string]any{"mid": 10001, "name": "老牌UP", "face": "https://i1.hdslb.com/face.jpg"},
					"pages": []map[string]any{
						{"cid": 99001, "page": 1, "part": "P1", "duration": 60, "dimension": map[string]any{"width": 3840, "height": 2160}},
					},
				},
			})

		case "/x/player/playurl":
			if r.URL.Query().Get("qn") == "112" {
				sawHighQN.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 112,
					"dash": map[string]any{
						"duration": 60,
						"video": []map[string]any{
							{"id": 80, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/dash_1080.m4s", "bandwidth": 2000000, "codecs": "avc1.640032", "width": 1920, "height": 1080},
							{"id": 112, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/dash_1080p_plus.m4s", "bandwidth": 4500000, "codecs": "hev1.1.6.L120.90", "width": 1920, "height": 1080},
						},
					},
				},
			})
		}
	}))
	defer srv.Close()

	t.Setenv("BILIBILI_COOKIE", "SESSDATA=user_vip_token")

	p := New(httpxtest.NewHostRewriteClient(srv))
	reg := registry.New()
	reg.MustRegister(p)

	// Pass bare "av170001" through Registry.ParsePlatform (simulating `?url=av170001` on legacy route).
	res, err := reg.ParsePlatform(context.Background(), "bilibili", &registry.ParseRequest{
		URL: "av170001",
	})
	if err != nil {
		t.Fatalf("ParsePlatform(av170001) failed: %v", err)
	}
	if !spiCalled.Load() {
		t.Fatalf("expected /x/frontend/finger/spi retry on -352 risk response")
	}
	if !sawHighQN.Load() {
		t.Fatalf("expected BILIBILI_COOKIE SESSDATA to unlock default qn=112")
	}
	if res.Media.URL != "https://upos-sz-mirrorcos.bilivideo.com/dash_1080p_plus.m4s" {
		t.Fatalf("expected highest DASH stream fallback, got %q", res.Media.URL)
	}
	if res.Media.Quality != "1080p+" || len(res.Media.VideoBackup) != 2 {
		t.Fatalf("unexpected quality=%q backups=%+v", res.Media.Quality, res.Media.VideoBackup)
	}
}

func TestSecurityHardeningAndErrorBoundaries(t *testing.T) {
	// Verify anchored extractIDFromParsedURL canonicalizes BV prefix and rejects non-video / dirty paths.
	uLower, _ := url.Parse("https://www.bilibili.com/video/bv1xx411c7mD/?from=douyin")
	if bv, av := extractIDFromParsedURL(uLower); bv != "BV1xx411c7mD" || av != "" {
		t.Fatalf("expected canonicalized BV1xx411c7mD, got (%q, %q)", bv, av)
	}
	for _, dirty := range []string{
		"https://www.bilibili.com/bangumi/play/ep1",
		"https://www.bilibili.com/opus/123456",
		"https://www.bilibili.com/space/1",
		"https://www.bilibili.com/prefix/video/BV1xx411c7mD",
		"https://www.bilibili.com/video/BV1xx411c7mD/extra",
		"https://www.bilibili.com/video/av0",
	} {
		u, _ := url.Parse(dirty)
		if bv, av := extractIDFromParsedURL(u); bv != "" || av != "" {
			t.Errorf("extractIDFromParsedURL(%q) = (%q, %q), want empty", dirty, bv, av)
		}
	}

	var totalHits atomic.Int32
	var evilHits atomic.Int32
	var shortCookieLeaks atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		if origHost == "evil.com" {
			evilHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		if origHost == "b23.tv" || origHost == "bili.im" {
			if r.Header.Get("Cookie") != "" {
				shortCookieLeaks.Add(1)
			}
			switch r.URL.Path {
			case "/to-evil":
				http.Redirect(w, r, "https://evil.com/video/BV1111111111", http.StatusFound)
			case "/short-ok":
				http.Redirect(w, r, "https://www.bilibili.com/video/BV1111111111?from=douyin", http.StatusFound)
			default:
				http.NotFound(w, r)
			}
			return
		}
		if origHost == "api.bilibili.com" {
			switch r.URL.Path {
			case "/x/web-interface/view":
				if r.URL.Query().Get("bvid") == "BV1404404404" {
					_ = json.NewEncoder(w).Encode(map[string]any{"code": -404, "message": "啥都木有"})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid":  "BV1111111111",
						"aid":   100,
						"title": "单P视频",
						"pages": []map[string]any{{"cid": 1, "page": 1, "part": "P1", "duration": 10}},
					},
				})
				return
			case "/x/player/playurl":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"quality": 80,
						"durl":    []map[string]any{{"url": "https://upos-sz-mirrorhw.bilivideo.com/ok.mp4", "length": 10000, "size": 1024}},
					},
				})
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	t.Setenv("BILIBILI_COOKIE", "SESSDATA=secret_bili")
	p := New(httpxtest.NewHostRewriteClient(srv))
	ctx := context.Background()

	// 1. Unknown domain, localhost backdoor, and non-video Bilibili paths must trigger 0 outbound requests.
	beforeZero := totalHits.Load()
	zeroRequestCases := []string{
		"https://example.com/video/BV1111111111",
		"https://evil-bilibili.com/video/BV1111111111",
		"http://127.0.0.1/video/BV1111111111",
		"http://localhost/video/BV1111111111",
		"https://www.bilibili.com/space/1",
		"https://www.bilibili.com/bangumi/play/ep1",
		"https://www.bilibili.com/opus/1",
		"https://www.bilibili.com/prefix/video/BV1111111111",
		"https://www.bilibili.com/video/BV1111111111/extra",
	}
	for _, raw := range zeroRequestCases {
		_, err := p.Parse(ctx, &registry.ParseRequest{URL: raw})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Errorf("Parse(%q): expected CodeBadRequest, got %v", raw, err)
		}
	}
	if delta := totalHits.Load() - beforeZero; delta != 0 {
		t.Errorf("expected 0 outbound requests for unknown/non-video Bilibili URLs, got %d", delta)
	}

	// 2. Short link redirecting to external domain must be rejected without contacting evil.com.
	_, err := p.Parse(ctx, &registry.ParseRequest{URL: "https://b23.tv/to-evil"})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected CodeBadRequest for b23.tv -> evil.com, got %v", err)
	}
	if evilHits.Load() != 0 {
		t.Errorf("expected 0 requests to evil.com, got %d", evilHits.Load())
	}

	// 3. Valid bili.im short link succeeds without leaking BILIBILI_COOKIE to short host.
	res, err := p.Parse(ctx, &registry.ParseRequest{URL: "https://bili.im/short-ok"})
	if err != nil || res.Media == nil || res.Media.URL != "https://upos-sz-mirrorhw.bilivideo.com/ok.mp4" {
		t.Fatalf("expected bili.im short link to succeed, got res=%+v err=%v", res, err)
	}
	if shortCookieLeaks.Load() != 0 {
		t.Errorf("expected 0 cookie leaks to short hosts, got %d", shortCookieLeaks.Load())
	}

	// 4. Remaining error boundaries.
	cases := []struct {
		name     string
		req      *registry.ParseRequest
		wantCode int
	}{
		{"empty request", &registry.ParseRequest{}, contract.CodeBadRequest},
		{"out of range page ?p=5", &registry.ParseRequest{URL: "https://www.bilibili.com/video/BV1111111111?p=5"}, contract.CodeBadRequest},
		{"video not found -404", &registry.ParseRequest{ID: "BV1404404404"}, contract.CodeNotFound},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.Parse(ctx, tc.req)
			if err == nil {
				t.Fatalf("expected error code %d, got nil", tc.wantCode)
			}
			var ae *contract.AppError
			if !errors.As(err, &ae) || ae.Code != tc.wantCode {
				t.Fatalf("expected code=%d, got %v", tc.wantCode, err)
			}
			wire, _ := contract.Marshal(contract.FromError(err))
			if !strings.Contains(string(wire), `"data":[]`) {
				t.Fatalf("expected data:[] on failure, got %s", string(wire))
			}
		})
	}
}
