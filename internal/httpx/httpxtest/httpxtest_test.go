package httpxtest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestHostRewriteClientRedirectsAndOriginalHeaders(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/abc", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(HeaderOriginalHost); got != "v.douyin.com" {
			t.Errorf("X-Original-Host = %q, want v.douyin.com", got)
		}
		if got := r.Header.Get(HeaderOriginalScheme); got != "https" {
			t.Errorf("X-Original-Scheme = %q, want https", got)
		}
		// Relative 302 redirect on the same production domain.
		w.Header().Set("Location", "/step2?from=short")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/step2", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(HeaderOriginalHost); got != "v.douyin.com" {
			t.Errorf("step2 X-Original-Host = %q, want v.douyin.com", got)
		}
		if got := r.Header.Get(HeaderOriginalScheme); got != "https" {
			t.Errorf("step2 X-Original-Scheme = %q, want https", got)
		}
		// Absolute 302 redirect across production domains.
		w.Header().Set("Location", "https://www.douyin.com/video/7123456789012345678")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/video/7123456789012345678", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(HeaderOriginalHost); got != "www.douyin.com" {
			t.Errorf("final X-Original-Host = %q, want www.douyin.com", got)
		}
		if got := r.Header.Get(HeaderOriginalScheme); got != "https" {
			t.Errorf("final X-Original-Scheme = %q, want https", got)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("video-ok"))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewHostRewriteClient(srv)
	ctx := context.Background()

	// 1. Single-hop relative Location resolves against original https://v.douyin.com.
	loc, err := client.GetRedirectLocation(ctx, "https://v.douyin.com/abc", nil)
	if err != nil {
		t.Fatalf("GetRedirectLocation(relative) failed: %v", err)
	}
	if loc != "https://v.douyin.com/step2?from=short" {
		t.Errorf("relative Location resolved to %q, want https://v.douyin.com/step2?from=short", loc)
	}

	// 2. Single-hop absolute Location resolves to target production domain.
	absLoc, err := client.GetRedirectLocation(ctx, loc, nil)
	if err != nil {
		t.Fatalf("GetRedirectLocation(absolute) failed: %v", err)
	}
	if absLoc != "https://www.douyin.com/video/7123456789012345678" {
		t.Errorf("absolute Location resolved to %q, want https://www.douyin.com/video/7123456789012345678", absLoc)
	}

	// 3. Multi-hop ResolveRedirect traverses both relative and absolute redirects offline.
	finalURL, err := client.ResolveRedirect(ctx, "https://v.douyin.com/abc", nil, 5)
	if err != nil {
		t.Fatalf("ResolveRedirect failed: %v", err)
	}
	if finalURL != "https://www.douyin.com/video/7123456789012345678" {
		t.Errorf("ResolveRedirect = %q, want https://www.douyin.com/video/7123456789012345678", finalURL)
	}

	// 4. Following GetBytes fetches final body and Do preserves real final resp.Request.URL.
	body, status, _, err := client.GetBytes(ctx, "https://v.douyin.com/abc", nil, 1024)
	if err != nil {
		t.Fatalf("GetBytes failed: %v", err)
	}
	if status != http.StatusOK || string(body) != "video-ok" {
		t.Errorf("GetBytes = (%d, %q), want (200, video-ok)", status, string(body))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://v.douyin.com/abc", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext failed: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.Request == nil || resp.Request.URL.String() != "https://www.douyin.com/video/7123456789012345678" {
		t.Errorf("resp.Request.URL = %v, want https://www.douyin.com/video/7123456789012345678", resp.Request)
	}
	// Original request must not have been mutated by HostRewriteTransport.
	if req.URL.Host != "v.douyin.com" || req.Header.Get(HeaderOriginalHost) != "" {
		t.Errorf("original request was mutated: host=%q origHeader=%q", req.URL.Host, req.Header.Get(HeaderOriginalHost))
	}
}

func TestNewHostRewriteClientWithTargetAndTLSServer(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderOriginalHost) != "b23.tv" || r.Header.Get(HeaderOriginalScheme) != "http" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("tls-ok"))
	}))
	defer srv.Close()

	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", srv.URL, err)
	}
	client := NewHostRewriteClientWithTarget(target, srv.Client().Transport)
	body, status, _, err := client.GetBytes(context.Background(), "http://b23.tv/xyz", nil, 1024)
	if err != nil {
		t.Fatalf("GetBytes via TLS target failed: %v", err)
	}
	if status != http.StatusOK || string(body) != "tls-ok" {
		t.Errorf("got (%d, %q), want (200, tls-ok)", status, string(body))
	}
}
