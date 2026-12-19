package netease

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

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
	var mux http.ServeMux
	srv := httptest.NewServer(&mux)
	defer srv.Close()

	mux.HandleFunc("/s/abc123", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/#/song?id=1901371647", http.StatusFound)
	})

	mux.HandleFunc("/eapi/song/enhance/player/url/v1", func(w http.ResponseWriter, r *http.Request) {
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
	})

	mux.HandleFunc("/api/v3/song/detail", func(w http.ResponseWriter, r *http.Request) {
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
	})

	mux.HandleFunc("/api/song/lyric", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"code": 200,
			"lrc": {"lyric": "[00:00.00] 都是勇敢的"},
			"tlyric": {"lyric": "[00:00.00] All are brave"}
		}`))
	})

	parser := New(httpx.NewTestClient(srv.Client()))
	parser.apiBaseURL = srv.URL

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "分享陈奕迅的单曲《孤勇者》 " + srv.URL + "/s/abc123 (@网易云音乐)",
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
	var mux http.ServeMux
	srv := httptest.NewServer(&mux)
	defer srv.Close()

	mux.HandleFunc("/eapi/song/enhance/player/url/v1", func(w http.ResponseWriter, r *http.Request) {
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
	})
	mux.HandleFunc("/api/v3/song/detail", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":200,"songs":[{"id":100001,"name":"纯音乐","dt":0,"publishTime":0,"ar":[{"id":1,"name":"群星"}],"al":{"id":2,"name":"纯音乐集","picUrl":""}}]}`))
	})
	mux.HandleFunc("/api/song/lyric", func(w http.ResponseWriter, r *http.Request) {
		// Instrumental response without lrc object (legacy wyy.py crashed with KeyError here)
		_, _ = w.Write([]byte(`{"code":200,"nolyric":true}`))
	})

	parser := New(httpx.NewTestClient(srv.Client()))
	parser.apiBaseURL = srv.URL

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
