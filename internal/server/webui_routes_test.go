package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebUISingleEntrypointAndRootJSONPurity(t *testing.T) {
	srv, err := New(Dependencies{
		Config: Config{
			APIKey:       "ui-test-secret",
			RateLimitRPS: 0,
		},
		Registry: NewDefaultRegistry(nil),
		Logger:   newSilentLogger(),
	})
	if err != nil {
		t.Fatalf("server.New failed: %v", err)
	}
	h := srv.Handler()

	// 1. Root `/` NEVER serves HTML even when a browser sends `Accept: text/html`;
	// it remains purely a protected 3.0 ServiceInfo JSON endpoint.
	browserRootUnauth := httptest.NewRequest(http.MethodGet, "/", nil)
	browserRootUnauth.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	browserRootUnauthRec := httptest.NewRecorder()
	h.ServeHTTP(browserRootUnauthRec, browserRootUnauth)
	if ct := browserRootUnauthRec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("GET / with Accept: text/html must return JSON, got Content-Type %q", ct)
	}
	if !strings.Contains(browserRootUnauthRec.Body.String(), `"code":401`) || !strings.Contains(browserRootUnauthRec.Body.String(), `"data":[]`) {
		t.Fatalf("unauthenticated browser GET / expected 401 JSON, got %s", browserRootUnauthRec.Body.String())
	}

	browserRootAuth := httptest.NewRequest(http.MethodGet, "/", nil)
	browserRootAuth.Header.Set("Accept", "text/html,application/xhtml+xml")
	browserRootAuth.Header.Set("X-API-Key", "ui-test-secret")
	browserRootAuthRec := httptest.NewRecorder()
	h.ServeHTTP(browserRootAuthRec, browserRootAuth)
	if browserRootAuthRec.Code != http.StatusOK || !strings.Contains(browserRootAuthRec.Body.String(), `"service":"short_videos"`) {
		t.Fatalf("authenticated browser GET / expected ServiceInfo JSON, got %d: %s", browserRootAuthRec.Code, browserRootAuthRec.Body.String())
	}

	// 2. Canonical `/ui` is the ONLY frontend HTML entrypoint and loads publicly so users can input API keys.
	uiReq := httptest.NewRequest(http.MethodGet, "/ui", nil)
	uiRec := httptest.NewRecorder()
	h.ServeHTTP(uiRec, uiReq)
	if uiRec.Code != http.StatusOK {
		t.Fatalf("GET /ui status = %d, want 200", uiRec.Code)
	}
	if ct := uiRec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("GET /ui Content-Type = %q, want text/html; charset=utf-8", ct)
	}
	if !strings.Contains(uiRec.Body.String(), "ShortVideos Studio") {
		t.Errorf("GET /ui body missing frontend markup")
	}

	// 3. `/ui/` and `/ui/index.html` permanently redirect (308) to canonical `/ui`.
	for _, alias := range []string{"/ui/", "/ui/index.html", "/ui/?tab=batch"} {
		req := httptest.NewRequest(http.MethodGet, alias, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusPermanentRedirect {
			t.Errorf("GET %s status = %d, want 308 redirect to /ui", alias, rec.Code)
		}
		wantLoc := "/ui"
		if strings.Contains(alias, "?") {
			wantLoc = "/ui?tab=batch"
		}
		if loc := rec.Header().Get("Location"); loc != wantLoc {
			t.Errorf("GET %s Location = %q, want %q", alias, loc, wantLoc)
		}
	}

	// 4. Static JS/CSS/SVG assets under `/ui/*` work cleanly without X-API-Key.
	assetChecks := []struct {
		path   string
		wantCT string
	}{
		{"/ui/css/styles.css", "text/css; charset=utf-8"},
		{"/ui/js/app.js", "text/javascript; charset=utf-8"},
		{"/ui/favicon.svg", "image/svg+xml"},
	}
	for _, ac := range assetChecks {
		req := httptest.NewRequest(http.MethodGet, ac.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200", ac.path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != ac.wantCT {
			t.Errorf("GET %s Content-Type = %q, want %q", ac.path, ct, ac.wantCT)
		}
	}

	// 5. Missing `/ui/*` asset returns 404 3.0 JSON (`data:[]`).
	missReq := httptest.NewRequest(http.MethodGet, "/ui/js/does-not-exist.js", nil)
	missRec := httptest.NewRecorder()
	h.ServeHTTP(missRec, missReq)
	if missRec.Code != http.StatusNotFound || !strings.Contains(missRec.Body.String(), `"data":[]`) {
		t.Errorf("GET missing asset expected 404 3.0 JSON, got %d: %s", missRec.Code, missRec.Body.String())
	}

	// 6. Disallowed method `POST /ui` returns 405 with Allow: GET, HEAD and 3.0 JSON (`data:[]`).
	postReq := httptest.NewRequest(http.MethodPost, "/ui", strings.NewReader("{}"))
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /ui status = %d, want 405", postRec.Code)
	}
	if allow := postRec.Header().Get("Allow"); allow != "GET, HEAD" {
		t.Errorf("POST /ui Allow = %q, want GET, HEAD", allow)
	}
	var errEnv map[string]any
	if err := json.Unmarshal(postRec.Body.Bytes(), &errEnv); err != nil || !strings.Contains(postRec.Body.String(), `"data":[]`) {
		t.Errorf("POST /ui body invalid 3.0 error JSON: %s", postRec.Body.String())
	}
}
