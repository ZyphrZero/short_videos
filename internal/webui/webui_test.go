package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEmbeddedAssetsIntegrityAndMIMETypes(t *testing.T) {
	cases := []struct {
		relPath string
		wantCT  string
		needle  string
	}{
		{"index.html", "text/html; charset=utf-8", "ShortVideos Studio"},
		{"favicon.svg", "image/svg+xml", "<svg"},
		{"css/styles.css", "text/css; charset=utf-8", "--bg-canvas"},
		{"js/app.js", "text/javascript; charset=utf-8", "bootstrapServerMetadata"},
		{"js/api.js", "text/javascript; charset=utf-8", "buildProxyUrl"},
		{"js/platforms.js", "text/javascript; charset=utf-8", "PLATFORM_META"},
		{"js/media-renderer.js", "text/javascript; charset=utf-8", "renderMediaResultCard"},
		{"js/batch-home.js", "text/javascript; charset=utf-8", "initBatchAndHomeControllers"},
		{"js/auth-modal.js", "text/javascript; charset=utf-8", "initAuthController"},
		{"js/json-viewer.js", "text/javascript; charset=utf-8", "createJsonViewerElement"},
	}

	for _, tc := range cases {
		data, ct, err := ReadAsset(tc.relPath)
		if err != nil {
			t.Fatalf("ReadAsset(%q) failed: %v", tc.relPath, err)
		}
		if len(data) == 0 {
			t.Fatalf("ReadAsset(%q) returned empty bytes", tc.relPath)
		}
		if ct != tc.wantCT {
			t.Errorf("ReadAsset(%q) Content-Type = %q, want %q", tc.relPath, ct, tc.wantCT)
		}
		if !strings.Contains(string(data), tc.needle) {
			t.Errorf("ReadAsset(%q) missing expected marker %q", tc.relPath, tc.needle)
		}
	}

	for _, bad := range []string{"", ".", "../go.mod", ".hidden", "js/.secret.js", "css", "nonexistent.js"} {
		if _, _, err := ReadAsset(bad); err == nil {
			t.Errorf("ReadAsset(%q) expected error, got nil", bad)
		}
	}
}

func TestServeIndexAndStaticAssetSeparation(t *testing.T) {
	getReq := httptest.NewRequest(http.MethodGet, "/ui", nil)
	getRec := httptest.NewRecorder()
	ServeIndex(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("ServeIndex GET status = %d, want 200", getRec.Code)
	}
	if csp := getRec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("ServeIndex missing strict script-src CSP: %q", csp)
	}
	if rp := getRec.Header().Get("Referrer-Policy"); rp != "no-referrer" {
		t.Errorf("ServeIndex Referrer-Policy = %q, want no-referrer", rp)
	}
	if xcto := getRec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Errorf("ServeIndex X-Content-Type-Options = %q, want nosniff", xcto)
	}
	if getRec.Body.Len() == 0 {
		t.Error("ServeIndex GET returned empty body")
	}

	headReq := httptest.NewRequest(http.MethodHead, "/ui", nil)
	headRec := httptest.NewRecorder()
	ServeIndex(headRec, headReq)
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Errorf("ServeIndex HEAD status=%d len=%d, want 200 and empty body", headRec.Code, headRec.Body.Len())
	}

	// ServeStaticAsset must reject empty / index.html so `/ui` stays the sole HTML entrypoint.
	for _, disallowed := range []string{"", "index.html", "INDEX.HTML"} {
		rec := httptest.NewRecorder()
		if ServeStaticAsset(rec, httptest.NewRequest(http.MethodGet, "/ui/"+disallowed, nil), disallowed) {
			t.Errorf("ServeStaticAsset(%q) must return false", disallowed)
		}
	}
}
