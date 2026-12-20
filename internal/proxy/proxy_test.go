package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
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
	if _, _, err := h.fetchWithManualRedirects(context.Background(), nil, http.MethodGet, "http://upos-sz-mirrorcos.bilivideo.com/multi-loc", presets["bilibili"], "video", http.Header{}); !errors.Is(err, httpx.ErrMultipleLocations) {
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

func makeBMFFPayload(major string, compat []string, extraBody string) []byte {
	boxSize := uint32(16 + 4*len(compat))
	buf := make([]byte, boxSize)
	binary.BigEndian.PutUint32(buf[0:4], boxSize)
	copy(buf[4:8], "ftyp")
	copy(buf[8:12], major)
	binary.BigEndian.PutUint32(buf[12:16], 0)
	for i, c := range compat {
		copy(buf[16+4*i:20+4*i], c)
	}
	return append(buf, []byte(extraBody)...)
}

func newMockProxyHandler(t *testing.T, upstream *httptest.Server, allowlist *ssrf.Allowlist, idleTimeout time.Duration) *Handler {
	t.Helper()
	upstreamAddr := upstream.Listener.Addr().String()
	guard := ssrf.NewGuard(ssrf.Config{
		Allowlist: allowlist,
		LookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		RawDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", upstreamAddr)
		},
	})
	return NewHandler(Config{
		Guard:       guard,
		IdleTimeout: idleTimeout,
	})
}

func TestXiaohongshuAndRedNoteWhitelistAndReferer(t *testing.T) {
	whitelistPath := filepath.Join("..", "..", "download_whitelist.txt")

	// 1. Verify download_whitelist.txt remains strictly sorted without duplicates or main web domains.
	f, err := os.Open(whitelistPath)
	if err != nil {
		t.Fatalf("open download_whitelist.txt: %v", err)
	}
	defer f.Close()

	var prev string
	lineNo := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			t.Errorf("unexpected blank line at download_whitelist.txt:%d", lineNo)
			continue
		}
		if prev != "" && line <= prev {
			t.Errorf("download_whitelist.txt not strictly sorted/deduplicated at line %d: %q after %q", lineNo, line, prev)
		}
		prev = line
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan download_whitelist.txt: %v", err)
	}

	al, err := ssrf.LoadWhitelistFile(whitelistPath)
	if err != nil {
		t.Fatalf("LoadWhitelistFile failed: %v", err)
	}

	allowedCDNHosts := []string{
		"sns-img-bd.xhscdn.com",
		"sns-img-hw.xhscdn.com",
		"sns-img-qc.xhscdn.com",
		"sns-img-al.xhscdn.com",
		"sns-img-ak.xhscdn.com",
		"sns-avatar-qc.xhscdn.com",
		"sns-avatar-hw.xhscdn.com",
		"sns-avatar-bd.xhscdn.com",
		"sns-webpic-qc.xhscdn.com",
		"sns-video-bd.xhscdn.com",
		"sns-new-edge99.xhscdn.com",
		"sns-web-i10.rednotecdn.com",
		"sns-img-hw.rednotecdn.com",
		"sns-video-bd.rednotecdn.com",
		"ci.xiaohongshu.com",
		"ci.rednote.com",
		"qimg.xiaohongshu.com",
		"picasso-static.xiaohongshu.com",
		"v.xiaohongshu.com",
		"store.xiaohongshu.com",
	}
	for _, host := range allowedCDNHosts {
		if !al.Allows(host) {
			t.Errorf("expected download_whitelist.txt to allow media CDN host %q", host)
		}
	}

	blockedWebHosts := []string{
		"xiaohongshu.com",
		"www.xiaohongshu.com",
		"m.xiaohongshu.com",
		"rednote.com",
		"www.rednote.com",
		"m.rednote.com",
		"xhslink.com",
		"www.xhslink.com",
		"xhslink.cn",
		"www.xhslink.cn",
	}
	for _, host := range blockedWebHosts {
		if al.Allows(host) {
			t.Errorf("download_whitelist.txt MUST NOT allow main web/short-link host %q", host)
		}
	}

	// 2. Verify ResolvePreset & outbound Referer isolation between Xiaohongshu and RedNote CDNs.
	if p := ResolvePreset("auto", "sns-web-i10.rednotecdn.com"); p.Referer != "https://www.rednote.com/" || p.Label != "xiaohongshu" {
		t.Errorf("unexpected preset for rednotecdn.com: %+v", p)
	}
	if p := ResolvePreset("rednote", "cdn.example.com"); p.Referer != "https://www.rednote.com/" || p.Label != "xiaohongshu" {
		t.Errorf("unexpected preset for explicit type=rednote: %+v", p)
	}
	if p := ResolvePreset("auto", "sns-img-bd.xhscdn.com"); p.Referer != "https://www.xiaohongshu.com/" || p.Label != "xiaohongshu" {
		t.Errorf("unexpected preset for xhscdn.com: %+v", p)
	}

	// 3. Verify Accept header defaults and HEIC / QuickTime additions.
	if got := acceptHeaderFor(""); got != "*/*" {
		t.Errorf("acceptHeaderFor(\"\") = %q, want */*", got)
	}
	if got := acceptHeaderFor("image"); !strings.Contains(got, "image/heic") || !strings.Contains(got, "image/heif") {
		t.Errorf("acceptHeaderFor(\"image\") missing heic/heif: %q", got)
	}
	if got := acceptHeaderFor("video"); !strings.Contains(got, "video/quicktime") {
		t.Errorf("acceptHeaderFor(\"video\") missing video/quicktime: %q", got)
	}

	// 4. End-to-end proxy request through whitelist: RedNote CDN gets RedNote Referer; main web host blocked with 0 hits.
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		switch r.Host {
		case "sns-web-i10.rednotecdn.com":
			if got := r.Header.Get("Referer"); got != "https://www.rednote.com/" {
				http.Error(w, "wrong referer: "+got, http.StatusForbidden)
				return
			}
		case "sns-img-bd.xhscdn.com":
			if got := r.Header.Get("Referer"); got != "https://www.xiaohongshu.com/" {
				http.Error(w, "wrong referer: "+got, http.StatusForbidden)
				return
			}
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 16, 'J', 'F', 'I', 'F', 0, 1, 1, 0, 0, 1})
	}))
	defer upstream.Close()

	h := newMockProxyHandler(t, upstream, al, 0)

	for _, blockedURL := range []string{
		"https://www.xiaohongshu.com/explore/66112233445566778899aabb",
		"https://www.rednote.com/explore/66112233445566778899aabb",
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape(blockedURL), nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"data":[]`) {
			t.Fatalf("expected 400 block for web host %q, got %d: %s", blockedURL, rec.Code, rec.Body.String())
		}
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits for blocked web hosts, got %d", upstreamHits.Load())
	}

	for _, okURL := range []string{
		"http://sns-web-i10.rednotecdn.com/oss-sg/notes_pre_post/img1",
		"http://sns-img-bd.xhscdn.com/c/notes_pre_post/img2",
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape(okURL)+"&type=auto", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 OK for %q, got %d: %s", okURL, rec.Code, rec.Body.String())
		}
	}
}

func TestMagicSniffingExtensionlessHEICMOVAVIFAndCIFormat(t *testing.T) {
	heicBytes := makeBMFFPayload("heic", []string{"mif1", "heic"}, strings.Repeat("HEIC_PIXEL_DATA_", 8))
	movBytes := makeBMFFPayload("qt  ", []string{"qt  "}, strings.Repeat("MOV_VIDEO_ATOMS_", 8))
	avifCompatBytes := makeBMFFPayload("mif1", []string{"mif1", "miaf", "avif"}, strings.Repeat("AVIF_OBU_STREAM_", 6))
	mp4Bytes := makeBMFFPayload("isom", []string{"isom", "iso2", "avc1", "mp41"}, strings.Repeat("MP4_H264_STREAM_", 6))
	pngBytes := append([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, []byte(strings.Repeat("PNG_CHUNK_", 8))...)
	jpegBytes := append([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x18, 'E', 'x', 'i', 'f', 0x00, 0x00}, []byte(strings.Repeat("JPEG_SCAN_", 8))...)
	gifBytes := append([]byte("GIF89a\x10\x00\x10\x00\x80\x00\x00"), []byte(strings.Repeat("GIF_LZW_", 8))...)
	webpBytes := append([]byte("RIFF\x24\x00\x00\x00WEBPVP8 "), []byte(strings.Repeat("WEBP_DATA_", 6))...)
	webmBytes := append([]byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01, 0x42, 0xF7, 0x81}, []byte("WEBM_CLUSTER_PAYLOAD")...)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/c/notes_pre_post/token_heic":
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.Method != http.MethodHead {
				_, _ = w.Write(heicBytes)
			}
		case "/spectrum/origin_mov":
			// Simulate object storage omitting Content-Type completely
			if r.Method != http.MethodHead {
				_, _ = w.Write(movBytes)
			}
		case "/notes_uhdr/token_avif":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(avifCompatBytes)
		case "/stream/origin_mp4":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(mp4Bytes)
		case "/raw_png":
			w.Header().Set("Content-Type", "binary/octet-stream")
			_, _ = w.Write(pngBytes)
		case "/raw_jpg":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(jpegBytes)
		case "/raw_gif":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(gifBytes)
		case "/raw_webp":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(webpBytes)
		case "/raw_webm":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(webmBytes)
		case "/explicit_heic":
			w.Header().Set("Content-Type", "image/heic ; charset=binary")
			_, _ = w.Write(heicBytes)
		case "/ci_token":
			w.Header().Set("Content-Type", "application/octet-stream")
			// Short 8-byte stub (<12B) to verify CI query param `/format/png` fallback when magic isn't triggered
			_, _ = w.Write([]byte("SHORTPNG"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	h := newMockProxyHandler(t, upstream, nil, 0)

	cases := []struct {
		name      string
		targetURL string
		wantCT    string
		wantProxy string
		wantExt   string
		wantBody  []byte
	}{
		{
			name:      "extensionless octet-stream HEIC sniffed to image/heic (.heic)",
			targetURL: "http://sns-img-bd.xhscdn.com/c/notes_pre_post/token_heic",
			wantCT:    "image/heic",
			wantProxy: "xiaohongshu-image-proxy",
			wantExt:   ".heic",
			wantBody:  heicBytes,
		},
		{
			name:      "extensionless empty Content-Type QuickTime MOV sniffed to video/quicktime (.mov)",
			targetURL: "http://sns-video-bd.xhscdn.com/spectrum/origin_mov",
			wantCT:    "video/quicktime",
			wantProxy: "xiaohongshu-video-proxy",
			wantExt:   ".mov",
			wantBody:  movBytes,
		},
		{
			name:      "extensionless compatible-brand AVIF sniffed within 64-byte ftyp box (.avif)",
			targetURL: "http://sns-img-bd.xhscdn.com/notes_uhdr/token_avif",
			wantCT:    "image/avif",
			wantProxy: "xiaohongshu-image-proxy",
			wantExt:   ".avif",
			wantBody:  avifCompatBytes,
		},
		{
			name:      "extensionless ISO-BMFF MP4 sniffed to video/mp4 (.mp4)",
			targetURL: "http://sns-video-bd.xhscdn.com/stream/origin_mp4",
			wantCT:    "video/mp4",
			wantProxy: "xiaohongshu-video-proxy",
			wantExt:   ".mp4",
			wantBody:  mp4Bytes,
		},
		{
			name:      "extensionless PNG sniffed (.png)",
			targetURL: "http://sns-img-hw.xhscdn.com/raw_png",
			wantCT:    "image/png",
			wantProxy: "xiaohongshu-image-proxy",
			wantExt:   ".png",
			wantBody:  pngBytes,
		},
		{
			name:      "extensionless JPEG sniffed (.jpg)",
			targetURL: "http://sns-img-bd.xhscdn.com/raw_jpg",
			wantCT:    "image/jpeg",
			wantProxy: "xiaohongshu-image-proxy",
			wantExt:   ".jpg",
			wantBody:  jpegBytes,
		},
		{
			name:      "extensionless GIF sniffed (.gif)",
			targetURL: "http://sns-img-bd.xhscdn.com/raw_gif",
			wantCT:    "image/gif",
			wantProxy: "xiaohongshu-image-proxy",
			wantExt:   ".gif",
			wantBody:  gifBytes,
		},
		{
			name:      "extensionless WebP sniffed (.webp)",
			targetURL: "http://sns-img-qc.xhscdn.com/raw_webp",
			wantCT:    "image/webp",
			wantProxy: "xiaohongshu-image-proxy",
			wantExt:   ".webp",
			wantBody:  webpBytes,
		},
		{
			name:      "extensionless WebM sniffed (.webm)",
			targetURL: "http://sns-video-hw.xhscdn.com/raw_webm",
			wantCT:    "video/webm",
			wantProxy: "xiaohongshu-video-proxy",
			wantExt:   ".webm",
			wantBody:  webmBytes,
		},
		{
			name:      "explicit image/heic Content-Type with whitespace before semicolon",
			targetURL: "http://sns-img-bd.xhscdn.com/explicit_heic",
			wantCT:    "image/heic ; charset=binary",
			wantProxy: "xiaohongshu-image-proxy",
			wantExt:   ".heic",
			wantBody:  heicBytes,
		},
		{
			name:      "ci.xiaohongshu.com imageView2/2/w/0/format/png query extension inference",
			targetURL: "http://ci.xiaohongshu.com/ci_token?imageView2/2/w/0/format/png",
			wantCT:    "application/octet-stream",
			wantProxy: "xiaohongshu-image-proxy",
			wantExt:   ".png",
			wantBody:  []byte("SHORTPNG"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape(tc.targetURL)+"&dl=1", nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
			}
			if gotCT := rec.Header().Get("Content-Type"); gotCT != tc.wantCT {
				t.Errorf("Content-Type = %q, want %q", gotCT, tc.wantCT)
			}
			if gotProxy := rec.Header().Get("X-Proxy"); gotProxy != tc.wantProxy {
				t.Errorf("X-Proxy = %q, want %q", gotProxy, tc.wantProxy)
			}
			disp := rec.Header().Get("Content-Disposition")
			if !strings.HasSuffix(disp, tc.wantExt+`"`) {
				t.Errorf("Content-Disposition = %q, want filename ending with %s", disp, tc.wantExt)
			}
			if !bytes.Equal(rec.Body.Bytes(), tc.wantBody) {
				t.Errorf("streamed body mismatch: got %d bytes, want %d bytes", rec.Body.Len(), len(tc.wantBody))
			}
		})
	}

	// Verify inline image request sets 24h Cache-Control and HEAD on sns-img-bd classifies as image without body.
	reqInline := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://sns-img-bd.xhscdn.com/c/notes_pre_post/token_heic"), nil)
	recInline := httptest.NewRecorder()
	h.ServeHTTP(recInline, reqInline)
	if recInline.Code != http.StatusOK || recInline.Header().Get("Cache-Control") != "public, max-age=86400" {
		t.Errorf("expected inline HEIC image to get Cache-Control max-age=86400, got code=%d cc=%q", recInline.Code, recInline.Header().Get("Cache-Control"))
	}

	reqHeadImg := httptest.NewRequest(http.MethodHead, "/api/v1/proxy?url="+url.QueryEscape("http://sns-img-bd.xhscdn.com/c/notes_pre_post/token_heic"), nil)
	recHeadImg := httptest.NewRecorder()
	h.ServeHTTP(recHeadImg, reqHeadImg)
	if recHeadImg.Code != http.StatusOK || recHeadImg.Header().Get("X-Proxy") != "xiaohongshu-image-proxy" {
		t.Errorf("expected HEAD on sns-img-bd to classify as image, got code=%d X-Proxy=%q", recHeadImg.Code, recHeadImg.Header().Get("X-Proxy"))
	}

	// Unit-check direct suffix inference for .heic, .heif, .mov, .avif, .jpeg
	suffixChecks := []struct {
		u    string
		kind string
		want string
	}{
		{"https://sns-img-bd.xhscdn.com/photo.heic", "image", "heic"},
		{"https://sns-img-bd.xhscdn.com/photo.heif", "image", "heic"},
		{"https://sns-img-bd.xhscdn.com/photo.jpeg", "image", "jpg"},
		{"https://sns-img-bd.xhscdn.com/photo.avif", "image", "avif"},
		{"https://sns-video-bd.xhscdn.com/clip.mov", "video", "mov"},
	}
	for _, sc := range suffixChecks {
		if got := inferFileExtension("application/octet-stream", sc.kind, sc.u); got != sc.want {
			t.Errorf("inferFileExtension(%q) = %q, want %q", sc.u, got, sc.want)
		}
	}
}

func TestRangeExemptions416ValidatorPassthroughAndNonMedia502Blocking(t *testing.T) {
	// Deliberately craft mid-stream slice starting with "<!DOCTYPE html>" to prove offset>0 206 skips magic/HTML sniffing.
	midStreamBytes := []byte("<!DOCTYPE html>MID_STREAM_BINARY_COINCIDENCE_PAYLOAD")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/resumable.bin":
			rng := r.Header.Get("Range")
			switch rng {
			case "bytes=1024-":
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Range", "bytes 1024-1075/2048")
				w.Header().Set("ETag", `"etag-resumable-v1"`)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(midStreamBytes)
			case "bytes=0-0":
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Range", "bytes 0-0/2048")
				w.Header().Set("Content-Length", "1")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte{'<'})
			case "bytes=2048-":
				w.Header().Set("Content-Range", "bytes */2048")
				w.Header().Set("ETag", `"etag-resumable-v1"`)
				w.Header().Set("Last-Modified", "Wed, 01 Jan 2025 00:00:00 GMT")
				w.Header().Set("Accept-Ranges", "bytes")
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			default:
				w.WriteHeader(http.StatusOK)
			}
		case "/html-error-200":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html><body>Risk Control Login Page</body></html>"))
		case "/json-error-200":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":403,"msg":"signature expired"}`))
		case "/disguised-html-as-jpeg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("  \r\n<!DOCTYPE html><html><body>403</body></html>"))
		case "/disguised-json-as-octet":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"error":"access_denied","status":403}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	h := newMockProxyHandler(t, upstream, nil, 0)

	// 1. Mid-stream Range: bytes=1024- (206) MUST bypass leading-byte sniffing and pass through intact.
	reqMid := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://sns-video-bd.xhscdn.com/resumable.bin"), nil)
	reqMid.Header.Set("Range", "bytes=1024-")
	recMid := httptest.NewRecorder()
	h.ServeHTTP(recMid, reqMid)
	if recMid.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content for mid-stream Range, got %d: %s", recMid.Code, recMid.Body.String())
	}
	if !bytes.Equal(recMid.Body.Bytes(), midStreamBytes) {
		t.Fatalf("mid-stream payload altered: got %q", recMid.Body.String())
	}

	// 2. 1-byte probe Range: bytes=0-0 (<12B) MUST NOT be false-positived as NON_MEDIA.
	reqProbe1B := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://sns-img-bd.xhscdn.com/resumable.bin"), nil)
	reqProbe1B.Header.Set("Range", "bytes=0-0")
	recProbe1B := httptest.NewRecorder()
	h.ServeHTTP(recProbe1B, reqProbe1B)
	if recProbe1B.Code != http.StatusPartialContent || recProbe1B.Body.String() != "<" || recProbe1B.Header().Get("Content-Range") != "bytes 0-0/2048" {
		t.Fatalf("1-byte Range probe failed: code=%d cr=%q body=%q", recProbe1B.Code, recProbe1B.Header().Get("Content-Range"), recProbe1B.Body.String())
	}

	// 3. 416 Range Not Satisfiable MUST preserve Content-Range, ETag, Last-Modified, and Accept-Ranges for Android ResumableTransfer.
	req416 := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://sns-video-bd.xhscdn.com/resumable.bin"), nil)
	req416.Header.Set("Range", "bytes=2048-")
	rec416 := httptest.NewRecorder()
	h.ServeHTTP(rec416, req416)
	if rec416.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("expected HTTP 416, got %d", rec416.Code)
	}
	if got := rec416.Header().Get("Content-Range"); got != "bytes */2048" {
		t.Errorf("416 missing Content-Range: got %q, want %q", got, "bytes */2048")
	}
	if got := rec416.Header().Get("ETag"); got != `"etag-resumable-v1"` {
		t.Errorf("416 missing ETag: got %q", got)
	}
	if got := rec416.Header().Get("Last-Modified"); got != "Wed, 01 Jan 2025 00:00:00 GMT" {
		t.Errorf("416 missing Last-Modified: got %q", got)
	}
	if got := rec416.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("416 missing Accept-Ranges: got %q", got)
	}

	// 4. Pseudo-media 200 OK responses (HTML/JSON headers or disguised HTML/JSON bodies) MUST be blocked with HTTP 502 and zero Cache-Control.
	for _, badPath := range []string{
		"/html-error-200",
		"/json-error-200",
		"/disguised-html-as-jpeg",
		"/disguised-json-as-octet",
	} {
		target := "http://sns-img-bd.xhscdn.com" + badPath
		reqBad := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape(target)+"&mediatype=image", nil)
		recBad := httptest.NewRecorder()
		h.ServeHTTP(recBad, reqBad)

		if recBad.Code != http.StatusBadGateway {
			t.Errorf("%s: expected HTTP 502 Bad Gateway, got %d (%s)", badPath, recBad.Code, recBad.Body.String())
		}
		if cc := recBad.Header().Get("Cache-Control"); cc != "" {
			t.Errorf("%s: pseudo-media error response must NOT set Cache-Control, got %q", badPath, cc)
		}
		var env struct {
			Code int   `json:"code"`
			Data []any `json:"data"`
		}
		if err := json.Unmarshal(recBad.Body.Bytes(), &env); err != nil || env.Code != contract.CodeInternalError || env.Data == nil || len(env.Data) != 0 {
			t.Errorf("%s: expected 3.0 failure JSON (code=500, data=[]), got %s (err=%v)", badPath, recBad.Body.String(), err)
		}
	}
}

func TestIdleTimeoutAllowsFlowingStreamAndAbortsStalledUpstream(t *testing.T) {
	mp4Chunk := makeBMFFPayload("isom", []string{"isom"}, "CHUNK0_")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flowing.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			_, _ = w.Write(mp4Chunk)
			if fl != nil {
				fl.Flush()
			}
			// Total duration 5 * 25ms = 125ms > IdleTimeout (70ms), but each chunk arrives well within 70ms.
			for i := 0; i < 5; i++ {
				time.Sleep(25 * time.Millisecond)
				_, _ = w.Write([]byte("ACTIVE_DATA_BLOCK_"))
				if fl != nil {
					fl.Flush()
				}
			}
		case "/stalled-headers.mp4":
			select {
			case <-time.After(300 * time.Millisecond):
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
				return
			}
		case "/stalled-midbody.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat(mp4Chunk, 4))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-time.After(400 * time.Millisecond):
				_, _ = w.Write([]byte("TOO_LATE"))
			case <-r.Context().Done():
				return
			}
		}
	}))
	defer upstream.Close()

	h := newMockProxyHandler(t, upstream, nil, 70*time.Millisecond)

	// 1. Actively flowing stream exceeding single IdleTimeout window succeeds completely.
	reqFlow := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://sns-video-bd.xhscdn.com/flowing.mp4"), nil)
	recFlow := httptest.NewRecorder()
	h.ServeHTTP(recFlow, reqFlow)
	if recFlow.Code != http.StatusOK {
		t.Fatalf("expected actively flowing stream to succeed with 200, got %d: %s", recFlow.Code, recFlow.Body.String())
	}
	wantLen := len(mp4Chunk) + 5*len("ACTIVE_DATA_BLOCK_")
	if recFlow.Body.Len() != wantLen {
		t.Errorf("flowing stream length = %d, want %d", recFlow.Body.Len(), wantLen)
	}

	// 2. Stalled upstream connection aborts promptly with 504 Gateway Timeout (code: 504, data: []).
	reqStall := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://sns-video-bd.xhscdn.com/stalled-headers.mp4"), nil)
	recStall := httptest.NewRecorder()
	h.ServeHTTP(recStall, reqStall)
	if recStall.Code != http.StatusGatewayTimeout || !strings.Contains(recStall.Body.String(), `"code":504`) || !strings.Contains(recStall.Body.String(), `"data":[]`) {
		t.Fatalf("expected stalled upstream to return HTTP 504 with code:504 data:[], got %d: %s", recStall.Code, recStall.Body.String())
	}

	// 3. Mid-body stall aborts promptly without hanging for minutes, and short StreamTimeout clamps IdleTimeout automatically.
	upstreamAddr := upstream.Listener.Addr().String()
	shortStreamHandler := NewHandler(Config{
		Guard: ssrf.NewGuard(ssrf.Config{
			LookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			},
			RawDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", upstreamAddr)
			},
		}),
		StreamTimeout: 60 * time.Millisecond,
	})
	start := time.Now()
	reqMidStall := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://sns-video-bd.xhscdn.com/stalled-midbody.mp4"), nil)
	recMidStall := httptest.NewRecorder()
	shortStreamHandler.ServeHTTP(recMidStall, reqMidStall)
	if elapsed := time.Since(start); elapsed >= 300*time.Millisecond {
		t.Errorf("expected mid-body stall to abort quickly (~60ms), took %v", elapsed)
	}
	if strings.Contains(recMidStall.Body.String(), "TOO_LATE") {
		t.Errorf("stalled tail chunk should not have been delivered")
	}
}

func TestDouyinCommentCDNWhitelistAndImageSuffixClassification(t *testing.T) {
	whitelistPath := filepath.Join("..", "..", "download_whitelist.txt")
	al, err := ssrf.LoadWhitelistFile(whitelistPath)
	if err != nil {
		t.Fatalf("LoadWhitelistFile failed: %v", err)
	}

	allowedDouyinCDNHosts := []string{
		"p3-bk.byteimg.com",
		"v9-zj.zjcdn.com",
		"p1.ibytedtos.com",
		"p5-ex-gddgtc-sign.douyinpic.com",
		"v11-cold1.douyinvod.com",
		"douyinpic.com",
		"byteimg.com",
		"ibytedtos.com",
		"zjcdn.com",
	}
	for _, host := range allowedDouyinCDNHosts {
		if !al.Allows(host) {
			t.Errorf("expected download_whitelist.txt to allow Douyin CDN host %q", host)
		}
	}

	blockedLookalikes := []string{
		"evilbyteimg.com",
		"byteimg.com.evil.example",
		"evilzjcdn.com",
		"ibytedtos.com.attacker.test",
	}
	for _, host := range blockedLookalikes {
		if al.Allows(host) {
			t.Errorf("download_whitelist.txt MUST NOT allow spoofed host %q", host)
		}
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Referer"); got != "https://www.douyin.com/" {
			http.Error(w, "unexpected referer: "+got, http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/tos-cn-i-0813/cmt_empty_ct~tplv-p14lwwcsbr-7.image":
			// Intentionally omit Content-Type (HEAD skips magic sniffing)
			w.WriteHeader(http.StatusOK)
		case "/tos-cn-i-0813/cmt_octet~tplv-p14lwwcsbr-7.image":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				// Short stub (<12B) so classification relies on .image suffix / image CDN host rather than magic sniffing
				_, _ = w.Write([]byte("SHORTIMG"))
			}
		case "/obj/tos-cn-i-0813/extensionless_avatar":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
		case "/comment_live/clip.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte("LIVE_VIDEO_STREAM"))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	h := newMockProxyHandler(t, upstream, al, 0)

	// 1. HEAD on douyinpic.com .image with empty Content-Type -> image/jpeg + douyin-image-proxy + Cache-Control
	reqHeadEmpty := httptest.NewRequest(http.MethodHead, "/api/v1/proxy?url="+url.QueryEscape("http://p5-ex-gddgtc-sign.douyinpic.com/tos-cn-i-0813/cmt_empty_ct~tplv-p14lwwcsbr-7.image?x-expires=999")+"&type=auto", nil)
	recHeadEmpty := httptest.NewRecorder()
	h.ServeHTTP(recHeadEmpty, reqHeadEmpty)
	if recHeadEmpty.Code != http.StatusOK {
		t.Fatalf("HEAD douyinpic .image (empty CT): expected 200, got %d: %s", recHeadEmpty.Code, recHeadEmpty.Body.String())
	}
	if ct := recHeadEmpty.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/") {
		t.Errorf("HEAD douyinpic .image (empty CT): Content-Type = %q, want image/*", ct)
	}
	if xp := recHeadEmpty.Header().Get("X-Proxy"); xp != "douyin-image-proxy" {
		t.Errorf("HEAD douyinpic .image (empty CT): X-Proxy = %q, want douyin-image-proxy", xp)
	}
	if cc := recHeadEmpty.Header().Get("Cache-Control"); cc != "public, max-age=86400" {
		t.Errorf("HEAD douyinpic .image (empty CT): Cache-Control = %q, want public, max-age=86400", cc)
	}

	// 2. HEAD on douyinpic.com .image with application/octet-stream -> douyin-image-proxy + Cache-Control
	reqHeadOctet := httptest.NewRequest(http.MethodHead, "/api/v1/proxy?url="+url.QueryEscape("http://p5-ex-gddgtc-sign.douyinpic.com/tos-cn-i-0813/cmt_octet~tplv-p14lwwcsbr-7.image?lk3s=1")+"&type=auto", nil)
	recHeadOctet := httptest.NewRecorder()
	h.ServeHTTP(recHeadOctet, reqHeadOctet)
	if recHeadOctet.Code != http.StatusOK || recHeadOctet.Header().Get("X-Proxy") != "douyin-image-proxy" {
		t.Fatalf("HEAD douyinpic .image (octet-stream): got code=%d X-Proxy=%q", recHeadOctet.Code, recHeadOctet.Header().Get("X-Proxy"))
	}

	// 3. GET with dl=1 on p3-bk.byteimg.com .image (octet-stream) -> classified as image with .jpg download extension (not .mp4)
	reqByteimg := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape("http://p3-bk.byteimg.com/tos-cn-i-0813/cmt_octet~tplv-p14lwwcsbr-7.image")+"&type=auto&dl=1", nil)
	recByteimg := httptest.NewRecorder()
	h.ServeHTTP(recByteimg, reqByteimg)
	if recByteimg.Code != http.StatusOK {
		t.Fatalf("GET p3-bk.byteimg.com .image: expected 200, got %d: %s", recByteimg.Code, recByteimg.Body.String())
	}
	if xp := recByteimg.Header().Get("X-Proxy"); xp != "douyin-image-proxy" {
		t.Errorf("GET p3-bk.byteimg.com .image: X-Proxy = %q, want douyin-image-proxy", xp)
	}
	if disp := recByteimg.Header().Get("Content-Disposition"); !strings.HasSuffix(disp, `.jpg"`) {
		t.Errorf("GET p3-bk.byteimg.com .image: Content-Disposition = %q, want .jpg suffix", disp)
	}

	// 4. HEAD on extensionless p1.ibytedtos.com (octet-stream) -> classified as image via isImageCDNHost
	reqIbytedtos := httptest.NewRequest(http.MethodHead, "/api/v1/proxy?url="+url.QueryEscape("http://p1.ibytedtos.com/obj/tos-cn-i-0813/extensionless_avatar")+"&type=auto", nil)
	recIbytedtos := httptest.NewRecorder()
	h.ServeHTTP(recIbytedtos, reqIbytedtos)
	if recIbytedtos.Code != http.StatusOK || recIbytedtos.Header().Get("X-Proxy") != "douyin-image-proxy" {
		t.Fatalf("HEAD p1.ibytedtos.com: got code=%d X-Proxy=%q", recIbytedtos.Code, recIbytedtos.Header().Get("X-Proxy"))
	}

	// 5. GET on v9-zj.zjcdn.com and v11-cold1.douyinvod.com video URLs pass whitelist and classify as video
	for _, vidURL := range []string{
		"http://v9-zj.zjcdn.com/comment_live/clip.mp4",
		"http://v11-cold1.douyinvod.com/comment_live/clip.mp4",
	} {
		reqVid := httptest.NewRequest(http.MethodGet, "/api/v1/proxy?url="+url.QueryEscape(vidURL)+"&type=auto", nil)
		recVid := httptest.NewRecorder()
		h.ServeHTTP(recVid, reqVid)
		if recVid.Code != http.StatusOK || recVid.Header().Get("X-Proxy") != "douyin-video-proxy" {
			t.Fatalf("GET %s: got code=%d X-Proxy=%q body=%s", vidURL, recVid.Code, recVid.Header().Get("X-Proxy"), recVid.Body.String())
		}
	}

	// 6. Direct detectMediaKind checks: .image suffix works on arbitrary hosts while explicit .mp4 still wins over image CDN host
	if got := detectMediaKind("application/octet-stream", "", "https://cdn.example.com/path/photo~tplv.image?sig=1"); got != "image" {
		t.Errorf("detectMediaKind(.image) = %q, want image", got)
	}
	if got := detectMediaKind("application/octet-stream", "", "https://p3-bk.byteimg.com/media/clip.mp4"); got != "video" {
		t.Errorf("detectMediaKind(byteimg .mp4) = %q, want video", got)
	}
}

func TestExtractUnencodedURLQueryBoundaryAndSignedPlusPreservation(t *testing.T) {
	unitCases := []struct {
		name     string
		rawQuery string
		want     string
	}{
		{
			name:     "never_matches_proxyurl_prefix",
			rawQuery: "proxyurl=aHR0cHM6Ly9leGFtcGxlLmNvbS9hLm1wNA==&extra=1",
			want:     "",
		},
		{
			name:     "skips_proxyurl_and_matches_url_boundary_with_literal_plus",
			rawQuery: "proxyurl=aHR0cHM6Ly9ldmlsLmNvbS94&url=https://sns-webpic-qc.xhscdn.com/pic.webp?sign=AB12+CD34&t=1700000000&type=auto",
			want:     "https://sns-webpic-qc.xhscdn.com/pic.webp?sign=AB12+CD34&t=1700000000",
		},
		{
			name:     "case_insensitive_URL_key_and_trailing_markers",
			rawQuery: "foo_url=1&URL=https://sns-img-bd.xhscdn.com/photo.jpg?sig=ab+cd%3D%3D&exp=999&TYPE=xiaohongshu&DL=1",
			want:     "https://sns-img-bd.xhscdn.com/photo.jpg?sig=ab+cd==&exp=999",
		},
		{
			name:     "single_param_signed_url_preserves_literal_plus",
			rawQuery: "url=https://sns-webpic-qc.xhscdn.com/pic.webp?sign=AB12+CD34&type=auto",
			want:     "https://sns-webpic-qc.xhscdn.com/pic.webp?sign=AB12+CD34",
		},
		{
			name:     "percent_encoded_url_does_not_swallow_unrelated_param",
			rawQuery: "url=https%3A%2F%2Fsns-img-bd.xhscdn.com%2Fa.jpg%3Fsign%3Dab%2Bcd&extra=1",
			want:     "https://sns-img-bd.xhscdn.com/a.jpg?sign=ab+cd",
		},
	}

	for _, tc := range unitCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractUnencodedURLQuery(tc.rawQuery, "url="); got != tc.want {
				t.Fatalf("extractUnencodedURLQuery(%q) = %q, want %q", tc.rawQuery, got, tc.want)
			}
		})
	}

	// End-to-end proxy verification: literal '+' in signed CDN URLs must pass guard.ValidateURL
	// and arrive intact at upstream, while proxyurl= must never collide with url=.
	webpBytes := append([]byte("RIFF\x24\x00\x00\x00WEBPVP8 "), []byte(strings.Repeat("WEBP_DATA_", 4))...)
	var lastRawQuery atomic.Value
	var lastReferer atomic.Value

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastRawQuery.Store(r.URL.RawQuery)
		lastReferer.Store(r.Header.Get("Referer"))
		w.Header().Set("Content-Type", "image/webp")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(webpBytes)
	}))
	defer upstream.Close()

	h := newMockProxyHandler(t, upstream, nil, 0)

	// 1. Unencoded signed URL with literal '+' and multiple query params + trailing &type=auto
	reqMulti := httptest.NewRequest(http.MethodGet, "/api/v1/proxy", nil)
	reqMulti.URL.RawQuery = "url=http://sns-webpic-qc.xhscdn.com/signed.webp?sign=AB12+CD34&t=1700000000&type=auto"
	recMulti := httptest.NewRecorder()
	h.ServeHTTP(recMulti, reqMulti)
	if recMulti.Code != http.StatusOK {
		t.Fatalf("signed CDN URL (multi-param with '+') failed: code=%d body=%s", recMulti.Code, recMulti.Body.String())
	}
	if gotQ, _ := lastRawQuery.Load().(string); gotQ != "sign=AB12+CD34&t=1700000000" {
		t.Fatalf("upstream received RawQuery = %q, want %q", gotQ, "sign=AB12+CD34&t=1700000000")
	}
	if gotRef, _ := lastReferer.Load().(string); gotRef != "https://www.xiaohongshu.com/" {
		t.Fatalf("upstream received Referer = %q, want xiaohongshu referer", gotRef)
	}

	// 2. Unencoded signed URL with a single query param containing literal '+' (both with &type=auto and standalone)
	for _, rawQ := range []string{
		"url=http://sns-webpic-qc.xhscdn.com/signed.webp?sign=AB12+CD34&type=auto",
		"url=http://sns-webpic-qc.xhscdn.com/signed.webp?sign=AB12+CD34",
	} {
		lastRawQuery.Store("")
		reqSingle := httptest.NewRequest(http.MethodGet, "/api/v1/proxy", nil)
		reqSingle.URL.RawQuery = rawQ
		recSingle := httptest.NewRecorder()
		h.ServeHTTP(recSingle, reqSingle)
		if recSingle.Code != http.StatusOK {
			t.Fatalf("signed CDN URL (%s) failed: code=%d body=%s", rawQ, recSingle.Code, recSingle.Body.String())
		}
		if gotQ, _ := lastRawQuery.Load().(string); gotQ != "sign=AB12+CD34" {
			t.Fatalf("upstream received RawQuery = %q for %q, want %q", gotQ, rawQ, "sign=AB12+CD34")
		}
	}

	// 3. proxyurl= before url= must NOT hijack url= via substring match
	blockedB64 := base64.StdEncoding.EncodeToString([]byte("http://127.0.0.1/ssrf.webp"))
	lastRawQuery.Store("")
	reqBoth := httptest.NewRequest(http.MethodGet, "/api/v1/proxy", nil)
	reqBoth.URL.RawQuery = "proxyurl=" + blockedB64 + "&url=http://sns-webpic-qc.xhscdn.com/signed.webp?sign=XY+99&t=1&type=auto"
	recBoth := httptest.NewRecorder()
	h.ServeHTTP(recBoth, reqBoth)
	if recBoth.Code != http.StatusOK {
		t.Fatalf("proxyurl= + url= collision check failed: code=%d body=%s", recBoth.Code, recBoth.Body.String())
	}
	if gotQ, _ := lastRawQuery.Load().(string); gotQ != "sign=XY+99&t=1" {
		t.Fatalf("upstream received RawQuery = %q, want %q", gotQ, "sign=XY+99&t=1")
	}

	// 4. proxyurl= alone with extra param must still decode proxyurl cleanly
	okB64 := base64.StdEncoding.EncodeToString([]byte("http://sns-webpic-qc.xhscdn.com/b64.webp?sig=p+q"))
	lastRawQuery.Store("")
	reqProxyOnly := httptest.NewRequest(http.MethodGet, "/api/v1/proxy", nil)
	reqProxyOnly.URL.RawQuery = "proxyurl=" + url.QueryEscape(okB64) + "&extra=1&type=auto"
	recProxyOnly := httptest.NewRecorder()
	h.ServeHTTP(recProxyOnly, reqProxyOnly)
	if recProxyOnly.Code != http.StatusOK {
		t.Fatalf("proxyurl-only request failed: code=%d body=%s", recProxyOnly.Code, recProxyOnly.Body.String())
	}
	if gotQ, _ := lastRawQuery.Load().(string); gotQ != "sig=p+q" {
		t.Fatalf("proxyurl-only upstream RawQuery = %q, want %q", gotQ, "sig=p+q")
	}

	// 5. Actual encoded space (%20) in URL MUST still be rejected by guard.ValidateURL with HTTP 400.
	reqSpace := httptest.NewRequest(http.MethodGet, "/api/v1/proxy", nil)
	reqSpace.URL.RawQuery = "url=http://sns-webpic-qc.xhscdn.com/signed.webp?sign=AB%20CD&t=1&type=auto"
	recSpace := httptest.NewRecorder()
	h.ServeHTTP(recSpace, reqSpace)
	if recSpace.Code != http.StatusBadRequest {
		t.Fatalf("expected percent-encoded space %%20 to be rejected with 400, got %d (%s)", recSpace.Code, recSpace.Body.String())
	}
}
