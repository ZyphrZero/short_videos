package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/ssrf"
)

func TestProxySSRFBlocking(t *testing.T) {
	h := NewHandler(Config{})

	vectors := []string{
		"http://127.0.0.1/secret.mp4",
		"http://10.0.0.1/internal.mp4",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/loopback",
		"http://[fe80::1]/linklocal",
		"http://[::ffff:127.0.0.1]/mapped",
		"https://example.com:8080/nonstandard-port.mp4",
		"file:///etc/passwd",
	}

	for _, vec := range vectors {
		// 1. Plain url parameter
		req1 := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape(vec), nil)
		rec1 := httptest.NewRecorder()
		h.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusBadRequest {
			t.Errorf("plain url %q: expected HTTP 400, got %d (%s)", vec, rec1.Code, rec1.Body.String())
		}
		if !strings.Contains(rec1.Body.String(), `"data":[]`) {
			t.Errorf("plain url %q: expected 3.0 failure data:[], got %s", vec, rec1.Body.String())
		}

		// 2. Base64 proxyurl parameter (legacy svproxyurl.php style)
		b64 := base64.StdEncoding.EncodeToString([]byte(vec))
		req2 := httptest.NewRequest(http.MethodGet, "/api/svproxyurl.php?proxyurl="+url.QueryEscape(b64), nil)
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusBadRequest {
			t.Errorf("base64 proxyurl %q: expected HTTP 400, got %d (%s)", vec, rec2.Code, rec2.Body.String())
		}
	}
}

func TestProxyStreamingRangeHeadDownloadAndAutoReferer(t *testing.T) {
	videoData := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")

	// Upstream mock CDN validating anti-hotlink Referer across a 302 redirect hop and supporting Range
	upstreamMux := http.NewServeMux()
	upstreamMux.HandleFunc("/jump", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://www.bilibili.com/" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.Redirect(w, r, "http://upos-sz-mirrorcos.bilivideo.com/stream.mp4", http.StatusFound)
	})
	upstreamMux.HandleFunc("/stream.mp4", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://www.bilibili.com/" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") == "bytes=0-9" {
			w.Header().Set("Content-Range", "bytes 0-9/36")
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusPartialContent)
			if r.Method != http.MethodHead {
				_, _ = w.Write(videoData[:10])
			}
			return
		}
		w.Header().Set("Content-Length", "36")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(videoData)
		}
	})
	upstreamMux.HandleFunc("/ssrf-redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	})

	upstream := httptest.NewServer(upstreamMux)
	defer upstream.Close()
	upstreamAddr := upstream.Listener.Addr().String()

	// Configure Guard with mock DNS resolving public bilivideo.com to 93.184.216.34 while RawDial routes socket to httptest listener
	guard := ssrf.NewGuard(ssrf.Config{
		LookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		RawDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", upstreamAddr)
		},
	})
	h := NewHandler(Config{Guard: guard})

	// 1. Auto Referer detection + 302 cross-hop Referer preservation + Range 206 Partial Content
	target := "http://cn-gddg-ct-01-10.bilivideo.com/jump"
	b64 := base64.StdEncoding.EncodeToString([]byte(target))
	reqRange := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?proxyurl="+b64+"&type=auto&dl=1", nil)
	reqRange.Header.Set("Range", "bytes=0-9")
	recRange := httptest.NewRecorder()
	h.ServeHTTP(recRange, reqRange)

	if recRange.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d: %s", recRange.Code, recRange.Body.String())
	}
	if recRange.Body.String() != "0123456789" {
		t.Errorf("expected partial bytes 0123456789, got %q", recRange.Body.String())
	}
	if recRange.Header().Get("Content-Range") != "bytes 0-9/36" {
		t.Errorf("expected Content-Range bytes 0-9/36, got %q", recRange.Header().Get("Content-Range"))
	}
	if !strings.HasPrefix(recRange.Header().Get("Content-Disposition"), `attachment; filename="bilibili_video_`) {
		t.Errorf("expected bilibili download attachment header, got %q", recRange.Header().Get("Content-Disposition"))
	}

	// 2. HEAD probe returns headers and 0-byte body
	reqHead := httptest.NewRequest(http.MethodHead, "/api/v1/proxy?url="+url.QueryEscape("http://upos-sz-mirrorcos.bilivideo.com/stream.mp4"), nil)
	recHead := httptest.NewRecorder()
	h.ServeHTTP(recHead, reqHead)
	if recHead.Code != http.StatusOK {
		t.Fatalf("expected HEAD 200, got %d", recHead.Code)
	}
	bodyBytes, _ := io.ReadAll(recHead.Body)
	if len(bodyBytes) != 0 {
		t.Errorf("expected empty HEAD body, got %d bytes", len(bodyBytes))
	}
	if recHead.Header().Get("Content-Length") != "36" {
		t.Errorf("expected HEAD Content-Length 36, got %q", recHead.Header().Get("Content-Length"))
	}

	// 3. 302 redirect to private/metadata IP is blocked on the redirect hop!
	reqRedirSSRF := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://upos-sz-mirrorcos.bilivideo.com/ssrf-redirect"), nil)
	recRedirSSRF := httptest.NewRecorder()
	h.ServeHTTP(recRedirSSRF, reqRedirSSRF)
	if recRedirSSRF.Code != http.StatusBadRequest {
		t.Fatalf("expected 302 redirect SSRF to return 400, got %d (%s)", recRedirSSRF.Code, recRedirSSRF.Body.String())
	}
	var errEnv map[string]any
	if err := json.Unmarshal(recRedirSSRF.Body.Bytes(), &errEnv); err != nil {
		t.Fatalf("expected valid JSON error on SSRF redirect block, got %v", err)
	}

	// 4. Verify auto-preset detection for doubao & jimeng CDNs
	if got := ResolvePreset("auto", "aka.doubaocdn.com"); got.Referer != "https://www.doubao.com/" {
		t.Errorf("expected doubao referer for aka.doubaocdn.com, got %q", got.Referer)
	}
	if got := ResolvePreset("auto", "p26-dreamina-sign.byteimg.com"); got.Referer != "https://jimeng.jianying.com/" {
		t.Errorf("expected jimeng referer for dreamina CDN, got %q", got.Referer)
	}
}
