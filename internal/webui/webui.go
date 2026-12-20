// Package webui embeds the zero-dependency Web Studio frontend assets into the single Go binary.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
)

//go:embed static
var embeddedFS embed.FS

const htmlCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; connect-src 'self'; font-src 'self' data:; object-src 'none'; base-uri 'self'; frame-ancestors 'self'"

// ErrAssetNotFound indicates the requested static file does not exist in the embedded bundle.
var ErrAssetNotFound = fs.ErrNotExist

// ReadAsset returns the raw bytes and deterministic Content-Type of an embedded static asset
// relative to `static/` (for example `"index.html"`, `"css/styles.css"`, `"js/app.js"`).
func ReadAsset(relPath string) ([]byte, string, error) {
	cleaned := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(relPath)), "/")
	if cleaned == "" || cleaned == "." {
		return nil, "", ErrAssetNotFound
	}
	if strings.Contains(cleaned, "..") {
		return nil, "", ErrAssetNotFound
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if strings.HasPrefix(seg, ".") {
			return nil, "", ErrAssetNotFound
		}
	}

	fullPath := "static/" + cleaned
	info, err := fs.Stat(embeddedFS, fullPath)
	if err != nil || info.IsDir() {
		return nil, "", ErrAssetNotFound
	}

	data, err := embeddedFS.ReadFile(fullPath)
	if err != nil {
		return nil, "", err
	}
	return data, contentTypeForExt(path.Ext(cleaned)), nil
}

// ServeIndex writes the embedded `index.html` response for the canonical `/ui` entrypoint.
func ServeIndex(w http.ResponseWriter, r *http.Request) {
	data, ct, err := ReadAsset("index.html")
	if err != nil {
		http.Error(w, "webui index unavailable", http.StatusInternalServerError)
		return
	}
	setCommonSecurityHeaders(w)
	w.Header().Set("Content-Security-Policy", htmlCSP)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// ServeStaticAsset serves non-HTML static assets relative to `/ui/` (e.g. `css/styles.css`, `js/app.js`, `favicon.svg`).
// `index.html` is deliberately excluded here so `/ui` remains the single canonical HTML page entrypoint.
func ServeStaticAsset(w http.ResponseWriter, r *http.Request, relPath string) bool {
	trimmed := strings.TrimPrefix(strings.TrimSpace(relPath), "/")
	if trimmed == "" || strings.EqualFold(trimmed, "index.html") || strings.HasSuffix(strings.ToLower(trimmed), ".html") {
		return false
	}

	data, ct, err := ReadAsset(trimmed)
	if err != nil {
		return false
	}

	setCommonSecurityHeaders(w)
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	return true
}

func setCommonSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
}

func contentTypeForExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	case ".png":
		return "image/png"
	case ".ico":
		return "image/x-icon"
	default:
		return "application/octet-stream"
	}
}
