package httpx

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
