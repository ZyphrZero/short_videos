package httpx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/ssrf"
)

func TestExtractFirstURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "douyin share text with trailing Chinese without space",
			in:   "7.79 复制打开抖音，看看【测试作品】https://v.douyin.com/iY123abc/看看这个视频！",
			want: "https://v.douyin.com/iY123abc/",
		},
		{
			name: "xiaohongshu url with query params and trailing Chinese comma",
			in:   "小红书分享 https://www.xiaohongshu.com/explore/65a1b2c3?xsec_token=ABC_123&xsec_source=pc_feed，复制本条信息打开App",
			want: "https://www.xiaohongshu.com/explore/65a1b2c3?xsec_token=ABC_123&xsec_source=pc_feed",
		},
		{
			name: "url wrapped in ASCII quotes or punctuation",
			in:   `请解析 ("https://b23.tv/xyz987").`,
			want: "https://b23.tv/xyz987",
		},
		{
			name: "percent-encoded UTF-8 query preserved",
			in:   "链接 https://example.com/search?q=%E4%B8%AD%E6%96%87&page=1。",
			want: "https://example.com/search?q=%E4%B8%AD%E6%96%87&page=1",
		},
		{
			name: "no url",
			in:   "这是一段没有链接的普通文本",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractFirstURL(tc.in); got != tc.want {
				t.Errorf("ExtractFirstURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestExtractAllURLs(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "multiple share links separated by Chinese copywriting and newlines and deduplicated",
			in:   "第一篇 https://xhslink.com/a/noteOne，快来看！\n第二篇 https://www.rednote.com/explore/66112233445566778899aabb?xsec_token=tok1 重复 https://xhslink.com/a/noteOne。",
			want: []string{
				"https://xhslink.com/a/noteOne",
				"https://www.rednote.com/explore/66112233445566778899aabb?xsec_token=tok1",
			},
		},
		{
			name: "nested redirect query param preserved as single URL",
			in:   "跳转 https://www.xiaohongshu.com/login?redirectPath=https://www.xiaohongshu.com/explore/66112233445566778899aabb 之后 https://b23.tv/AbCdEf",
			want: []string{
				"https://www.xiaohongshu.com/login?redirectPath=https://www.xiaohongshu.com/explore/66112233445566778899aabb",
				"https://b23.tv/AbCdEf",
			},
		},
		{
			name: "glued urls without space",
			in:   "https://xhslink.cn/o/abc1https://xhslink.cn/o/abc2",
			want: []string{
				"https://xhslink.cn/o/abc1",
				"https://xhslink.cn/o/abc2",
			},
		},
		{
			name: "empty or no urls",
			in:   "没有任何协议头的文本 xhslink.cn/o/abc",
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractAllURLs(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("ExtractAllURLs(%q) = %v, want %v", tc.in, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("ExtractAllURLs[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestClientRedirectAndBodyLimitAndProbe(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/short", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/mid", http.StatusFound)
	})
	mux.HandleFunc("/mid", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/final?vid=123", http.StatusFound)
	})
	mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/oversized", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("A"), 2048))
	})
	mux.HandleFunc("/media.mp4", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Range", "bytes 0-0/10485760")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte{0})
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewTestClient(srv.Client())
	ctx := context.Background()

	// 1. Single-hop non-following 302 Location extraction
	loc, err := client.GetRedirectLocation(ctx, srv.URL+"/short", map[string]string{"User-Agent": MobileUA})
	if err != nil {
		t.Fatalf("GetRedirectLocation failed: %v", err)
	}
	if loc != srv.URL+"/mid" {
		t.Errorf("expected single-hop location %s/mid, got %s", srv.URL, loc)
	}

	// 2. Multi-hop ResolveRedirect
	finalURL, err := client.ResolveRedirect(ctx, srv.URL+"/short", nil, 5)
	if err != nil {
		t.Fatalf("ResolveRedirect failed: %v", err)
	}
	if !strings.HasSuffix(finalURL, "/final?vid=123") {
		t.Errorf("expected final URL ending in /final?vid=123, got %s", finalURL)
	}

	// 3. Body limit enforcement prevents OOM
	_, _, _, err = client.GetBytes(ctx, srv.URL+"/oversized", nil, 1024)
	if !errors.Is(err, ErrBodyTooLarge) {
		t.Errorf("expected ErrBodyTooLarge, got %v", err)
	}

	// 4. ProbeContentLength via Range fallback when HEAD returns 405
	size, err := client.ProbeContentLength(ctx, srv.URL+"/media.mp4", nil)
	if err != nil || size != 10485760 {
		t.Errorf("expected probed size 10485760, got %d (err=%v)", size, err)
	}

	// 5. Verify production DefaultClient enforces strict TLS (InsecureSkipVerify == false)
	prod := NewDefaultClient()
	tr, ok := prod.HTTPClient().Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatalf("production HTTP client must enforce strict TLS verification")
	}
}

func TestIsRedirectStatus(t *testing.T) {
	allowed := map[int]bool{
		http.StatusMovedPermanently:  true, // 301
		http.StatusFound:             true, // 302
		http.StatusSeeOther:          true, // 303
		http.StatusTemporaryRedirect: true, // 307
		http.StatusPermanentRedirect: true, // 308
	}
	for code := 100; code <= 599; code++ {
		want := allowed[code]
		if got := IsRedirectStatus(code); got != want {
			t.Errorf("IsRedirectStatus(%d) = %v, want %v", code, got, want)
		}
	}
}

func TestRedirectHardening(t *testing.T) {
	var selfLoopHits atomic.Int32
	var twoLoopHits atomic.Int32
	var forbiddenFollowHits atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/ok-with-location", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/should-not-follow")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/not-modified-with-location", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/should-not-follow")
		w.WriteHeader(http.StatusNotModified)
	})
	mux.HandleFunc("/should-not-follow", func(w http.ResponseWriter, r *http.Request) {
		forbiddenFollowHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/multi-loc", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Location", "/first")
		w.Header().Add("Location", "/second")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/blank-loc", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "   ")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/loop-self", func(w http.ResponseWriter, r *http.Request) {
		selfLoopHits.Add(1)
		http.Redirect(w, r, "/loop-self", http.StatusFound)
	})
	mux.HandleFunc("/loop-a", func(w http.ResponseWriter, r *http.Request) {
		twoLoopHits.Add(1)
		http.Redirect(w, r, "/loop-b", http.StatusFound)
	})
	mux.HandleFunc("/loop-b", func(w http.ResponseWriter, r *http.Request) {
		twoLoopHits.Add(1)
		http.Redirect(w, r, "/loop-a", http.StatusFound)
	})
	for _, code := range []int{301, 302, 303, 307, 308} {
		status := code
		mux.HandleFunc(fmt.Sprintf("/r/%d", status), func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "/done")
			w.WriteHeader(status)
		})
	}
	mux.HandleFunc("/done", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("done"))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewTestClient(srv.Client())
	ctx := context.Background()

	// 200 with Location must be rejected by GetRedirectLocation and not followed by ResolveRedirect.
	if _, err := client.GetRedirectLocation(ctx, srv.URL+"/ok-with-location", nil); !errors.Is(err, ErrNoRedirectLocation) {
		t.Errorf("GetRedirectLocation on 200+Location: expected ErrNoRedirectLocation, got %v", err)
	}
	if _, err := client.GetRedirectLocation(ctx, srv.URL+"/not-modified-with-location", nil); !errors.Is(err, ErrNoRedirectLocation) {
		t.Errorf("GetRedirectLocation on 304+Location: expected ErrNoRedirectLocation, got %v", err)
	}
	if _, err := client.GetRedirectLocation(ctx, srv.URL+"/blank-loc", nil); !errors.Is(err, ErrNoRedirectLocation) {
		t.Errorf("GetRedirectLocation on blank Location: expected ErrNoRedirectLocation, got %v", err)
	}
	if got, err := client.ResolveRedirect(ctx, srv.URL+"/ok-with-location", nil, 5); err != nil || got != srv.URL+"/ok-with-location" {
		t.Errorf("ResolveRedirect on 200+Location: got (%q, %v), want (%q, nil)", got, err, srv.URL+"/ok-with-location")
	}
	if got, err := client.ResolveRedirect(ctx, srv.URL+"/not-modified-with-location", nil, 5); err != nil || got != srv.URL+"/not-modified-with-location" {
		t.Errorf("ResolveRedirect on 304+Location: got (%q, %v), want (%q, nil)", got, err, srv.URL+"/not-modified-with-location")
	}
	if forbiddenFollowHits.Load() != 0 {
		t.Errorf("expected non-redirect Location never to be followed, got %d hits", forbiddenFollowHits.Load())
	}

	// Multiple Location headers must return ErrMultipleLocations.
	if _, err := client.GetRedirectLocation(ctx, srv.URL+"/multi-loc", nil); !errors.Is(err, ErrMultipleLocations) {
		t.Errorf("GetRedirectLocation on multiple Location headers: expected ErrMultipleLocations, got %v", err)
	}
	if _, err := client.ResolveRedirect(ctx, srv.URL+"/multi-loc", nil, 5); !errors.Is(err, ErrMultipleLocations) {
		t.Errorf("ResolveRedirect on multiple Location headers: expected ErrMultipleLocations, got %v", err)
	}

	// Redirect cycles must return ErrTooManyRedirects immediately without exhausting maxHops.
	if _, err := client.ResolveRedirect(ctx, srv.URL+"/loop-self", nil, 10); !errors.Is(err, ErrTooManyRedirects) {
		t.Errorf("ResolveRedirect on self-loop: expected ErrTooManyRedirects, got %v", err)
	}
	if selfLoopHits.Load() != 1 {
		t.Errorf("expected self-loop detection after 1 request, got %d", selfLoopHits.Load())
	}

	if _, err := client.ResolveRedirect(ctx, srv.URL+"/loop-a", nil, 10); !errors.Is(err, ErrTooManyRedirects) {
		t.Errorf("ResolveRedirect on 2-cycle: expected ErrTooManyRedirects, got %v", err)
	}
	if twoLoopHits.Load() != 2 {
		t.Errorf("expected 2-cycle detection after 2 requests, got %d", twoLoopHits.Load())
	}

	// All 5 standard redirect codes (301/302/303/307/308) must be accepted.
	for _, code := range []int{301, 302, 303, 307, 308} {
		target := fmt.Sprintf("%s/r/%d", srv.URL, code)
		loc, err := client.GetRedirectLocation(ctx, target, nil)
		if err != nil || loc != srv.URL+"/done" {
			t.Errorf("GetRedirectLocation status %d: got (%q, %v), want (%q, nil)", code, loc, err, srv.URL+"/done")
		}
		finalURL, err := client.ResolveRedirect(ctx, target, nil, 5)
		if err != nil || finalURL != srv.URL+"/done" {
			t.Errorf("ResolveRedirect status %d: got (%q, %v), want (%q, nil)", code, finalURL, err, srv.URL+"/done")
		}
	}
}

func TestDefaultClientTransportHardeningAndEnvProxyOptIn(t *testing.T) {
	prod := NewDefaultClient()
	tr, ok := prod.HTTPClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", prod.HTTPClient().Transport)
	}
	if tr.Proxy != nil {
		t.Errorf("NewDefaultClient must disable env proxy (Proxy == nil), got non-nil Proxy")
	}
	if tr.MaxResponseHeaderBytes != 32<<10 {
		t.Errorf("NewDefaultClient MaxResponseHeaderBytes = %d, want %d", tr.MaxResponseHeaderBytes, 32<<10)
	}
	if tr.DialContext == nil {
		t.Errorf("NewDefaultClient must configure Guard.DialContext")
	}

	optIn := NewClient(Options{
		Guard:         ssrf.DefaultGuard(),
		AllowEnvProxy: true,
	})
	optInTr := optIn.HTTPClient().Transport.(*http.Transport)
	if optInTr.Proxy == nil {
		t.Errorf("AllowEnvProxy=true must retain http.ProxyFromEnvironment")
	}
	if optInTr.MaxResponseHeaderBytes != 32<<10 {
		t.Errorf("AllowEnvProxy=true MaxResponseHeaderBytes = %d, want %d", optInTr.MaxResponseHeaderBytes, 32<<10)
	}

	noGuard := NewClient(Options{})
	noGuardTr := noGuard.HTTPClient().Transport.(*http.Transport)
	if noGuardTr.Proxy == nil {
		t.Errorf("client without Guard must retain http.ProxyFromEnvironment")
	}
	if noGuardTr.MaxResponseHeaderBytes != 32<<10 {
		t.Errorf("client without Guard MaxResponseHeaderBytes = %d, want %d", noGuardTr.MaxResponseHeaderBytes, 32<<10)
	}
}

func TestClientWithGuardValidatesPreFlightAndRedirectHops(t *testing.T) {
	var dialCount atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/to-loopback", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1/secret", http.StatusFound)
	})
	mux.HandleFunc("/to-mismatch-port", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com:80/secret", http.StatusFound)
	})
	mux.HandleFunc("/to-userinfo", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://user:pass@example.com/secret", http.StatusFound)
	})
	mux.HandleFunc("/hop/", func(w http.ResponseWriter, r *http.Request) {
		var n int
		_, _ = fmt.Sscanf(r.URL.Path, "/hop/%d", &n)
		http.Redirect(w, r, fmt.Sprintf("/hop/%d", n+1), http.StatusFound)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvAddr := srv.Listener.Addr().String()

	guard := ssrf.NewGuard(ssrf.Config{
		LookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		RawDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCount.Add(1)
			var d net.Dialer
			return d.DialContext(ctx, "tcp", srvAddr)
		},
	})
	client := NewClient(Options{Guard: guard})
	ctx := context.Background()

	// Pre-flight checks must reject invalid URLs before dialing.
	preFlightCases := []struct {
		name    string
		rawURL  string
		wantErr error
	}{
		{"userinfo", "https://user:pass@example.com/video", ssrf.ErrInvalidURL},
		{"backslash in path", `https://example.com/a\b`, ssrf.ErrInvalidURL},
		{"backslash in query", `https://example.com/?q=a\b`, ssrf.ErrInvalidURL},
		{"https on port 80", "https://example.com:80/video", ssrf.ErrDisallowedPort},
		{"http on port 443", "http://example.com:443/video", ssrf.ErrDisallowedPort},
	}
	for _, tc := range preFlightCases {
		t.Run("preflight_"+tc.name, func(t *testing.T) {
			before := dialCount.Load()

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, tc.rawURL, nil)
			if err != nil {
				t.Fatalf("http.NewRequestWithContext(%q) failed unexpectedly: %v", tc.rawURL, err)
			}
			if _, err := client.Do(req); !errors.Is(err, tc.wantErr) {
				t.Errorf("Do(%q): expected %v, got %v", tc.rawURL, tc.wantErr, err)
			}
			if _, err := client.DoNoRedirect(req); !errors.Is(err, tc.wantErr) {
				t.Errorf("DoNoRedirect(%q): expected %v, got %v", tc.rawURL, tc.wantErr, err)
			}
			if _, _, _, err := client.GetBytes(ctx, tc.rawURL, nil, 1024); !errors.Is(err, tc.wantErr) {
				t.Errorf("GetBytes(%q): expected %v, got %v", tc.rawURL, tc.wantErr, err)
			}
			if dialCount.Load() != before {
				t.Errorf("expected zero dial attempts for blocked URL %q, got %d", tc.rawURL, dialCount.Load()-before)
			}
		})
	}

	// followClient.CheckRedirect must validate every hop and enforce the 10-hop cap.
	redirectCases := []struct {
		path    string
		wantErr error
	}{
		{"/to-loopback", ssrf.ErrBlockedIP},
		{"/to-mismatch-port", ssrf.ErrDisallowedPort},
		{"/to-userinfo", ssrf.ErrInvalidURL},
		{"/hop/0", ErrTooManyRedirects},
	}
	for _, tc := range redirectCases {
		t.Run("redirect_"+tc.path, func(t *testing.T) {
			_, _, _, err := client.GetBytes(ctx, "http://example.com"+tc.path, nil, 1024)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("GetBytes(%q): expected %v, got %v", tc.path, tc.wantErr, err)
			}
		})
	}
}
