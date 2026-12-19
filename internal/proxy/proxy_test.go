package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/httpx"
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

func TestProxyWithDownloadWhitelistAllowsQingtaoToIdouyinvodRedirect(t *testing.T) {
	videoPayload := []byte("QINGTAO_MP4_STREAM_PAYLOAD")

	upstreamMux := http.NewServeMux()
	upstreamMux.HandleFunc("/tos-cn-ve-51-ce/jump.mp4", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://www.douyin.com/" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.Redirect(w, r, "http://240e-f7-a060-210-1-0-0-f9-neabd457.free-lbv6.idouyinvod.com/v6-qingtao.douyinvod.com/final.mp4", http.StatusFound)
	})
	upstreamMux.HandleFunc("/v6-qingtao.douyinvod.com/final.mp4", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://www.douyin.com/" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(videoPayload)
	})

	upstream := httptest.NewServer(upstreamMux)
	defer upstream.Close()
	upstreamAddr := upstream.Listener.Addr().String()

	al, err := ssrf.LoadWhitelistFile(filepath.Join("..", "..", "download_whitelist.txt"))
	if err != nil {
		t.Fatalf("LoadWhitelistFile failed: %v", err)
	}
	guard := ssrf.NewGuard(ssrf.Config{
		Allowlist: al,
		LookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		RawDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", upstreamAddr)
		},
	})
	h := NewHandler(Config{Guard: guard})

	target := "http://v6-qingtao.douyinvod.com/tos-cn-ve-51-ce/jump.mp4"
	req := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape(target)+"&type=auto", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK through download_whitelist.txt across qingtao -> idouyinvod redirect, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != string(videoPayload) {
		t.Errorf("unexpected streamed payload: %q", rec.Body.String())
	}
}

func TestProxyHardeningTransportMultiLocationAndSchemePortMismatch(t *testing.T) {
	// 1. Default transport must disable env proxy and bound response header size to 32 KiB.
	defaultHandler := NewHandler(Config{})
	tr, ok := defaultHandler.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected default *http.Transport, got %T", defaultHandler.client.Transport)
	}
	if tr.Proxy != nil {
		t.Errorf("default proxy transport must have Proxy == nil, got non-nil")
	}
	if tr.MaxResponseHeaderBytes != 32<<10 {
		t.Errorf("default proxy MaxResponseHeaderBytes = %d, want %d", tr.MaxResponseHeaderBytes, 32<<10)
	}
	if tr.DialContext == nil {
		t.Errorf("default proxy transport must set DialContext")
	}

	// 2. Initial URL with scheme-port mismatch must be blocked with HTTP 400.
	for _, vec := range []string{
		"https://example.com:80/video.mp4",
		"http://example.com:443/video.mp4",
		`https://example.com/a\b.mp4`,
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape(vec), nil)
		rec := httptest.NewRecorder()
		defaultHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("scheme-port/char vector %q: expected 400, got %d (%s)", vec, rec.Code, rec.Body.String())
		}
	}

	// 3. Upstream redirect hardening: multiple Location headers, scheme-port mismatch on hop, and non-redirect 304+Location.
	var forbiddenTargetHits atomic.Int32
	upstreamMux := http.NewServeMux()
	upstreamMux.HandleFunc("/multi-loc", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Location", "http://upos-sz-mirrorcos.bilivideo.com/should-not-hit")
		w.Header().Add("Location", "http://upos-sz-mirrorcos.bilivideo.com/other")
		w.WriteHeader(http.StatusFound)
	})
	upstreamMux.HandleFunc("/redir-port-mismatch", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://upos-sz-mirrorcos.bilivideo.com:80/should-not-hit", http.StatusFound)
	})
	upstreamMux.HandleFunc("/not-modified-loc", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://upos-sz-mirrorcos.bilivideo.com/should-not-hit")
		w.WriteHeader(http.StatusNotModified)
	})
	upstreamMux.HandleFunc("/should-not-hit", func(w http.ResponseWriter, r *http.Request) {
		forbiddenTargetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	upstream := httptest.NewServer(upstreamMux)
	defer upstream.Close()
	upstreamAddr := upstream.Listener.Addr().String()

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

	// Multi-Location: fetchWithManualRedirects returns ErrMultipleLocations and ServeHTTP rejects with 502.
	if _, _, err := h.fetchWithManualRedirects(context.Background(), http.MethodGet, "http://upos-sz-mirrorcos.bilivideo.com/multi-loc", presets["bilibili"], "video", http.Header{}); !errors.Is(err, httpx.ErrMultipleLocations) {
		t.Errorf("fetchWithManualRedirects multi-Location: expected ErrMultipleLocations, got %v", err)
	}
	reqMulti := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://upos-sz-mirrorcos.bilivideo.com/multi-loc"), nil)
	recMulti := httptest.NewRecorder()
	h.ServeHTTP(recMulti, reqMulti)
	if recMulti.Code != http.StatusBadGateway {
		t.Errorf("multi-Location ServeHTTP: expected 502, got %d (%s)", recMulti.Code, recMulti.Body.String())
	}

	// Scheme-port mismatch on redirect hop: blocked with 400.
	reqPortHop := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://upos-sz-mirrorcos.bilivideo.com/redir-port-mismatch"), nil)
	recPortHop := httptest.NewRecorder()
	h.ServeHTTP(recPortHop, reqPortHop)
	if recPortHop.Code != http.StatusBadRequest {
		t.Errorf("redirect scheme-port mismatch: expected 400, got %d (%s)", recPortHop.Code, recPortHop.Body.String())
	}

	// 304 Not Modified with Location must NOT be followed as a redirect.
	req304 := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://upos-sz-mirrorcos.bilivideo.com/not-modified-loc"), nil)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Errorf("304 with Location: expected 304 passthrough, got %d (%s)", rec304.Code, rec304.Body.String())
	}

	if forbiddenTargetHits.Load() != 0 {
		t.Errorf("expected /should-not-hit to receive 0 requests, got %d", forbiddenTargetHits.Load())
	}
}
