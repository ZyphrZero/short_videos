package bilibili

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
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

	reg := registry.New()
	reg.MustRegister(p)
	for _, sample := range []string{
		"【Go语言重构实战】 https://b23.tv/AbCdEfG",
		"https://bili2233.cn/xyz123",
		"https://bili.im/short1",
		"https://www.bilibili.com/video/BV1xx411c7mD/?p=2",
		"https://m.bilibili.com/video/av170001",
	} {
		matched, _, ok := reg.Detect(sample)
		if !ok || matched == nil || matched.Info().Name != "bilibili" {
			t.Fatalf("Detect(%q) failed", sample)
		}
	}
}

func TestShortLinkGETMultiPartNoNPlusOneAndSeasonMeta(t *testing.T) {
	var playurlCalls atomic.Int32

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/short/bili2233":
			// Real bili2233.cn returns -404 on HEAD; ensure parser strictly uses GET!
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"code":-404}`))
				return
			}
			// Redirect carries ?p=2 which legacy cleanUrlParameters erroneously stripped!
			http.Redirect(w, r, srv.URL+"/video/BV1xx411c7mD?p=2&share_source=copy_web", http.StatusFound)

		case "/x/web-interface/view":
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

		case "/x/player/playurl":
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

	p := NewWithBaseURL(httpx.NewTestClient(srv.Client()), srv.URL)
	res, err := p.Parse(context.Background(), &registry.ParseRequest{
		RawText: "【Go语言课程】 " + srv.URL + "/short/bili2233 强烈推荐！",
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
	// Genuine signed host must be preserved (not forcibly overwritten with upos-sz-mirrorhw).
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

	// Verify extra metadata: string IDs, selected page=2, all 30 episodes with exact HMS formatting, season info, stats.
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
			// Ensure av170001 uses ?aid=170001 (NOT ?bvid=av170001 like broken BilibiliParser.php!)
			if r.URL.Query().Get("aid") != "170001" || r.URL.Query().Get("bvid") != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": -400, "message": "请求错误"})
				return
			}
			attempt := viewAttempts.Add(1)
			cookie := r.Header.Get("Cookie")
			if attempt == 1 {
				// Simulate datacenter -352 risk response on first random buvid3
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
			// Also exercise DASH fallback when durl is absent!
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

	p := NewWithBaseURL(httpx.NewTestClient(srv.Client()), srv.URL)
	reg := registry.New()
	reg.MustRegister(p)

	// Pass bare "av170001" through Registry.ParsePlatform (simulating `?url=av170001` on legacy route!)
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

func TestErrorBoundaries(t *testing.T) {
	if got := extractBVIDFromHTML(`<script>var hash="bv0000000000";</script><meta itemprop="url" content="https://www.bilibili.com/video/BV1xx411c7mD/">`); got != "BV1xx411c7mD" {
		t.Fatalf("extractBVIDFromHTML picked webpack hash instead of canonical meta BV: %q", got)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		}
	}))
	defer srv.Close()

	p := NewWithBaseURL(httpx.NewTestClient(srv.Client()), srv.URL)

	cases := []struct {
		name     string
		req      *registry.ParseRequest
		wantCode int
	}{
		{"empty request", &registry.ParseRequest{}, contract.CodeBadRequest},
		{"non-bilibili domain", &registry.ParseRequest{URL: "https://example.com/video/BV1111111111"}, contract.CodeBadRequest},
		{"out of range page ?p=5", &registry.ParseRequest{URL: "https://www.bilibili.com/video/BV1111111111?p=5"}, contract.CodeBadRequest},
		{"video not found -404", &registry.ParseRequest{ID: "BV1404404404"}, contract.CodeNotFound},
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
				t.Fatalf("expected data:[] on failure, got %s", string(wire))
			}
		})
	}
}
