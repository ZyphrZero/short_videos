package netease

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

func newMockNeteaseParser(t *testing.T, handler http.HandlerFunc) *Parser {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return New(httpxtest.NewHostRewriteClient(srv))
}

func TestEncryptDecryptEAPIVectorAndRoundTrip(t *testing.T) {
	// Deterministic test vector matching Python wyy.py:
	// apiPath = "/api/song/enhance/player/url/v1"
	// payload = `{"ids":[1901371647],"level":"exhigh","encodeType":"flac"}`
	apiPath := "/eapi/song/enhance/player/url/v1"
	payload := []byte(`{"ids":[1901371647],"level":"exhigh","encodeType":"flac"}`)

	enc, err := EncryptEAPI(apiPath, payload)
	if err != nil {
		t.Fatalf("EncryptEAPI failed: %v", err)
	}
	if enc == "" || len(enc)%32 != 0 {
		t.Fatalf("unexpected encrypted hex length: %d", len(enc))
	}

	gotPath, gotPayload, err := DecryptEAPI(enc)
	if err != nil {
		t.Fatalf("DecryptEAPI failed: %v", err)
	}
	if gotPath != "/api/song/enhance/player/url/v1" {
		t.Fatalf("got apiPath %q, want /api/song/enhance/player/url/v1", gotPath)
	}
	if string(gotPayload) != string(payload) {
		t.Fatalf("got payload %s, want %s", gotPayload, payload)
	}

	// Tampering with ciphertext must fail decryption or MD5 check.
	tampered := "00" + enc[2:]
	if _, _, err := DecryptEAPI(tampered); err == nil {
		t.Fatal("expected DecryptEAPI to reject tampered ciphertext")
	}
}

func TestExtractSongIDFormats(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"query_id", "https://music.163.com/song?id=1901371647&userid=12", "1901371647"},
		{"hash_fragment_query", "https://music.163.com/#/song?id=202373&uct2=abc", "202373"},
		{"mobile_path", "https://y.music.163.com/m/song/186016/?userid=1", "186016"},
		{"hash_path", "https://music.163.com/#/m/song/1330348068", "1330348068"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractSongIDFromString(tc.input)
			if got != tc.want {
				t.Fatalf("extractSongIDFromString(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestParseShortLinkSkyQualityAnd30Contract(t *testing.T) {
	parser := newMockNeteaseParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "163cn.tv" && r.URL.Path == "/abc123":
			if ck := r.Header.Get("Cookie"); ck != "" {
				t.Errorf("short link expansion must not send Cookie, got %q", ck)
			}
			w.Header().Set("Location", "https://music.163.com/#/song?id=1901371647")
			w.WriteHeader(http.StatusFound)

		case origHost == "interface3.music.163.com" && r.URL.Path == "/eapi/song/enhance/player/url/v1":
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm: %v", err)
			}
			// Verify Cookie injection works without hardcoding
			if !strings.Contains(r.Header.Get("Cookie"), "MUSIC_U=test_session_token") {
				t.Errorf("expected injected MUSIC_U cookie, got %q", r.Header.Get("Cookie"))
			}
			apiPath, payloadBytes, err := DecryptEAPI(r.FormValue("params"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if apiPath != "/api/song/enhance/player/url/v1" {
				http.Error(w, "bad apiPath", http.StatusBadRequest)
				return
			}
			var payload eapiURLPayload
			if err := json.Unmarshal(payloadBytes, &payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if len(payload.IDs) != 1 || payload.IDs[0] != 1901371647 {
				http.Error(w, "wrong song id", http.StatusBadRequest)
				return
			}
			if payload.Level != "sky" || payload.ImmerseType != "c51" {
				http.Error(w, "expected sky level with immerseType=c51", http.StatusBadRequest)
				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"code": 200,
				"data": [{
					"id": 1901371647,
					"url": "http://m801.music.126.net/20261219/track_1901371647.flac",
					"br": 999000,
					"size": 26214400,
					"type": "flac",
					"encodeType": "flac",
					"level": "sky",
					"time": 251000,
					"freeTrialInfo": null
				}]
			}`))

		case origHost == "interface3.music.163.com" && r.URL.Path == "/api/v3/song/detail":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"code": 200,
				"songs": [{
					"id": 1901371647,
					"name": "孤勇者",
					"dt": 251420,
					"publishTime": 1636300800000,
					"ar": [{"id": 2116, "name": "陈奕迅"}],
					"al": {
						"id": 135542211,
						"name": "孤勇者",
						"picUrl": "http://p2.music.126.net/cover.jpg"
					}
				}]
			}`))

		case origHost == "interface3.music.163.com" && r.URL.Path == "/api/song/lyric":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"code": 200,
				"lrc": {"lyric": "[00:00.00] 都是勇敢的"},
				"tlyric": {"lyric": "[00:00.00] All are brave"}
			}`))

		default:
			t.Fatalf("unexpected request: host=%s path=%s", origHost, r.URL.Path)
		}
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "分享陈奕迅的单曲《孤勇者》 https://163cn.tv/abc123 (@网易云音乐)",
		Cookie:  "test_session_token",
		Params:  map[string]string{"level": "sky"},
	})
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	m := res.Media
	if m == nil {
		t.Fatal("expected non-nil Media")
	}
	if m.Type != contract.MediaTypeVideo {
		t.Fatalf("Type = %q, want video", m.Type)
	}
	if m.Title != "孤勇者" || m.Author.Name != "陈奕迅" || m.Author.ID != "2116" {
		t.Fatalf("unexpected title/author: %+v / %+v", m.Title, m.Author)
	}
	if m.URL != "https://m801.music.126.net/20261219/track_1901371647.flac" {
		t.Fatalf("expected upgraded https URL, got %q", m.URL)
	}
	if m.Cover != "https://p2.music.126.net/cover.jpg" {
		t.Fatalf("expected upgraded https Cover, got %q", m.Cover)
	}
	if m.Music.URL != m.URL || m.Music.Title != "孤勇者" || m.Music.Author != "陈奕迅" {
		t.Fatalf("unexpected music field: %+v", m.Music)
	}
	if m.Duration == nil || *m.Duration != 251.42 {
		t.Fatalf("unexpected duration: %v", m.Duration)
	}
	if m.Extra["level_label"] != "沉浸环绕声" || m.Extra["lyric"] != "[00:00.00] 都是勇敢的" {
		t.Fatalf("unexpected extra metadata: %+v", m.Extra)
	}

	// Verify 3.0 JSON serialization envelope
	resp := res.ToResponse()
	rawJSON, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("Marshal response: %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(rawJSON, &wire); err != nil {
		t.Fatalf("Unmarshal wire JSON: %v", err)
	}
	dataMap := wire["data"].(map[string]any)
	if dataMap["size_label"] != "25.00MB" {
		t.Fatalf("size_label = %v, want 25.00MB", dataMap["size_label"])
	}
	if dataMap["publish_time"] != "2021-11-08 00:00:00" {
		t.Fatalf("publish_time = %v, want 2021-11-08 00:00:00", dataMap["publish_time"])
	}
}

func TestParseInstrumentalAndErrorBoundaries(t *testing.T) {
	parser := newMockNeteaseParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		if origHost != "interface3.music.163.com" {
			t.Fatalf("unexpected non-API request to host=%s path=%s", origHost, r.URL.Path)
		}
		switch r.URL.Path {
		case "/eapi/song/enhance/player/url/v1":
			_ = r.ParseForm()
			_, payloadBytes, err := DecryptEAPI(r.FormValue("params"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var payload eapiURLPayload
			_ = json.Unmarshal(payloadBytes, &payload)
			if payload.IDs[0] == 999999 {
				// Unavailable / copyright blocked track (url is null)
				_, _ = w.Write([]byte(`{"code":200,"data":[{"id":999999,"url":null,"size":0}]}`))
				return
			}
			// Instrumental track with size 0
			_, _ = w.Write([]byte(`{"code":200,"data":[{"id":100001,"url":"https://m7.music.126.net/inst.mp3","size":0,"level":"exhigh","time":120000}]}`))

		case "/api/v3/song/detail":
			_, _ = w.Write([]byte(`{"code":200,"songs":[{"id":100001,"name":"纯音乐","dt":0,"publishTime":0,"ar":[{"id":1,"name":"群星"}],"al":{"id":2,"name":"纯音乐集","picUrl":""}}]}`))

		case "/api/song/lyric":
			// Instrumental response without lrc object (legacy wyy.py crashed with KeyError here)
			_, _ = w.Write([]byte(`{"code":200,"nolyric":true}`))

		default:
			t.Fatalf("unexpected API path: %s", r.URL.Path)
		}
	})

	// 1. Instrumental song via legacy `ids` parameter succeeds cleanly with size_label == ""
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		Params: map[string]string{"ids": "100001"},
	})
	if err != nil {
		t.Fatalf("expected instrumental song to succeed, got %v", err)
	}
	if res.Media.Extra["lyric"] != "" || res.Media.Size != 0 || res.Media.SizeLabel != "" {
		t.Fatalf("unexpected instrumental result: %+v", res.Media)
	}

	// 1b. Bare numeric ID in URL/RawText also works cleanly.
	res, err = parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "100001",
	})
	if err != nil || res.Media.Extra["song_id"] != "100001" {
		t.Fatalf("expected bare numeric ID to succeed, got res=%+v err=%v", res, err)
	}

	// 2. Copyright-blocked song returns standard 404 AppError
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		ID: "999999",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 AppError for unavailable track, got %v", err)
	}

	// 3. Invalid level returns standard 400 AppError
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{
		ID:     "100001",
		Params: map[string]string{"level": "ultra_invalid"},
	})
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected 400 AppError for invalid level, got %v", err)
	}
}

func TestInfoDomainsMatchShareURL(t *testing.T) {
	p := New(nil)
	got := p.Info().Domains
	want := shareurl.PlatformHosts("netease")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Info().Domains = %v, want %v", got, want)
	}
}

func TestFragmentPreservation_DirectZeroShortRequestsAndRedirect(t *testing.T) {
	var shortHits int32
	parser := newMockNeteaseParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "163cn.tv" && r.URL.Path == "/frag01":
			atomic.AddInt32(&shortHits, 1)
			w.Header().Set("Location", "https://music.163.com/?from=app#/song?id=123456&uct2=xyz")
			w.WriteHeader(http.StatusFound)

		case origHost == "interface3.music.163.com" && r.URL.Path == "/eapi/song/enhance/player/url/v1":
			_ = r.ParseForm()
			_, payloadBytes, err := DecryptEAPI(r.FormValue("params"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var payload eapiURLPayload
			_ = json.Unmarshal(payloadBytes, &payload)
			if len(payload.IDs) != 1 || payload.IDs[0] != 123456 {
				t.Errorf("expected song id 123456, got %v", payload.IDs)
				http.Error(w, "wrong id", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"data":[{"id":123456,"url":"http://m8.music.126.net/frag_song.mp3","br":320000,"size":4194304,"type":"mp3","level":"exhigh","time":180000}]}`))

		case origHost == "interface3.music.163.com" && r.URL.Path == "/api/v3/song/detail":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"songs":[{"id":123456,"name":"晴天","dt":180000,"ar":[{"id":6452,"name":"周杰伦"}],"al":{"id":18905,"name":"叶惠美","picUrl":"http://p1.music.126.net/qingtian.jpg"}}]}`))

		case origHost == "interface3.music.163.com" && r.URL.Path == "/api/song/lyric":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"lrc":{"lyric":"[00:00.00] 故事的小黄花"}}`))

		default:
			t.Fatalf("unexpected request (direct links must NOT trigger web/short-link requests): host=%s path=%s", origHost, r.URL.Path)
		}
	})

	// 1. Direct URLs carrying #/song?id=123456 (with or without outer query / HTTP upgrade / mobile host)
	//    must preserve #fragment, extract song ID 123456, and make ZERO short-link HTTP requests.
	directURLs := []string{
		"https://music.163.com/#/song?id=123456",
		"http://music.163.com/#/song?id=123456",
		"https://music.163.com/?from=share#/song?id=123456&uct2=abc",
		"https://music.163.com/#/m/song/123456",
		"https://y.music.163.com/m/song/123456/?userid=1",
	}
	for _, rawURL := range directURLs {
		t.Run("direct_"+rawURL, func(t *testing.T) {
			before := atomic.LoadInt32(&shortHits)
			res, err := parser.Parse(context.Background(), &registry.ParseRequest{URL: rawURL})
			if err != nil {
				t.Fatalf("Parse(%q) failed: %v", rawURL, err)
			}
			if res.Media.Extra["song_id"] != "123456" || res.Media.Title != "晴天" {
				t.Fatalf("unexpected result for %q: %+v", rawURL, res.Media)
			}
			if after := atomic.LoadInt32(&shortHits); after != before {
				t.Fatalf("direct URL %q must not trigger short-link requests", rawURL)
			}
		})
	}

	// 2. Short link redirecting to a query + #/song?id=... destination preserves #fragment across redirect.
	before := atomic.LoadInt32(&shortHits)
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://163cn.tv/frag01",
	})
	if err != nil {
		t.Fatalf("short link fragment redirect Parse failed: %v", err)
	}
	if res.Media.Extra["song_id"] != "123456" {
		t.Fatalf("expected song_id=123456, got %+v", res.Media.Extra)
	}
	if after := atomic.LoadInt32(&shortHits); after-before != 1 {
		t.Fatalf("expected exactly 1 short-link hop, got %d", after-before)
	}
}

func TestShareURLSecurity_UnknownHostZeroRequestsAndOffPlatformRedirectBlocked(t *testing.T) {
	var hits int32
	parser := newMockNeteaseParser(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "163cn.tv" && r.URL.Path == "/evil":
			w.Header().Set("Location", "https://evil.com/#/song?id=123456")
			w.WriteHeader(http.StatusFound)
		case origHost == "163cn.tv" && r.URL.Path == "/cross":
			w.Header().Set("Location", "https://www.douyin.com/video/7401234567890123456")
			w.WriteHeader(http.StatusFound)
		default:
			t.Errorf("unexpected outbound request to host=%s path=%s", origHost, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	})

	// 1. Unknown/spoofed domains, non-short URLs without ID, and evil URLs in `ids` or paired with `ID` make ZERO requests.
	zeroReqCases := []struct {
		name string
		req  *registry.ParseRequest
	}{
		{"unknown_host_fragment", &registry.ParseRequest{URL: "https://evil.com/#/song?id=123456"}},
		{"spoofed_suffix_host", &registry.ParseRequest{URL: "https://music.163.com.evil.com/#/song?id=123456"}},
		{"other_platform", &registry.ParseRequest{URL: "https://v.douyin.com/abc123"}},
		{"non_short_without_id", &registry.ParseRequest{URL: "https://music.163.com/discover"}},
		{"non_short_mobile_without_id", &registry.ParseRequest{URL: "https://y.music.163.com/m/"}},
		{"evil_url_in_ids", &registry.ParseRequest{Params: map[string]string{"ids": "https://evil.com/#/song?id=123456"}}},
		{"evil_url_with_explicit_id", &registry.ParseRequest{URL: "https://evil.com/foo", ID: "123456"}},
		{"invalid_non_url_ids", &registry.ParseRequest{Params: map[string]string{"ids": "evil.com/song?id=123456"}}},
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
		"https://163cn.tv/evil",
		"https://163cn.tv/cross",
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
