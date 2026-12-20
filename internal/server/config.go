// Package server implements the HTTP service, middleware chain (panic recovery, structured slog,
// CORS, IP token-bucket rate limiting, optional X-API-Key authentication), modern /api/v1/* routes,
// and 100% compatible legacy PHP/Python routes.
package server

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultMaxParseBodyBytes is the default 4 MiB body limit for POST /api/v1/parse* endpoints
// (accommodating client WebView pre-extracted initial_state and multi-page comments_data JSON payloads).
const DefaultMaxParseBodyBytes int64 = 4 << 20

// Config holds runtime HTTP server, security, rate-limit, and proxy configuration.
type Config struct {
	// Addr is the TCP listen address (env: PORT or LISTEN_ADDR, default ":8080").
	Addr string
	// APIKey enables X-API-Key authentication when non-empty (env: API_KEY).
	APIKey string
	// ParseTimeout bounds single-request platform parsing time (env: PARSE_TIMEOUT_SEC, default 25s).
	ParseTimeout time.Duration
	// AuthTimeout bounds single QR-code creation or status polling time (env: AUTH_TIMEOUT_SEC, default 30s).
	AuthTimeout time.Duration
	// ProxyTimeout bounds single-request media streaming time (env: PROXY_TIMEOUT_SEC, default 300s).
	ProxyTimeout time.Duration
	// MaxParseBodyBytes caps POST body size on parse endpoints (env: MAX_PARSE_BODY_BYTES, default 4 MiB).
	MaxParseBodyBytes int64
	// RateLimitRPS sets per-IP token refill rate per second; <= 0 disables rate limiting (env: RATE_LIMIT_RPS, default 30).
	RateLimitRPS float64
	// RateLimitBurst sets per-IP maximum token burst (env: RATE_LIMIT_BURST, default 60).
	RateLimitBurst int
	// TrustProxyHeaders controls whether X-Forwarded-For / X-Real-IP are trusted for client IP extraction (env: TRUST_PROXY_HEADERS, default false).
	TrustProxyHeaders bool
	// ProxyWhitelistFile optionally points to download_whitelist.txt to restrict proxy target domains (env: PROXY_WHITELIST_FILE).
	ProxyWhitelistFile string
	// ProxyAllowedSuffixes optionally specifies comma-separated domain suffixes allowed by the proxy (env: PROXY_ALLOWED_SUFFIXES).
	ProxyAllowedSuffixes []string
	// XHSSessionDir overrides the restricted local directory for persisted Xiaohongshu Web sessions (env: XHS_SESSION_DIR).
	XHSSessionDir string
	// XHSBrowserBin overrides the local Chrome/Chromium/Edge binary path for Xiaohongshu Web QR login (env: XHS_BROWSER_BIN).
	XHSBrowserBin string
	// XHSBrowserProxy controls headless Chrome proxy mode: ""/"direct" (default: --no-proxy-server), "system", or explicit proxy URL (env: XHS_BROWSER_PROXY).
	XHSBrowserProxy string
	// DouyinSessionDir overrides the restricted local directory for persisted Douyin Web sessions (env: DOUYIN_SESSION_DIR).
	DouyinSessionDir string
	// DouyinBrowserBin overrides the local Chrome/Chromium/Edge binary path for Douyin Web QR login and comment fetching (env: DOUYIN_BROWSER_BIN).
	DouyinBrowserBin string
	// DouyinBrowserProxy controls headless Chrome proxy mode for Douyin: ""/"direct" (default: --no-proxy-server), "system", or explicit proxy URL (env: DOUYIN_BROWSER_PROXY).
	DouyinBrowserProxy string
}

// ConfigFromEnv loads server configuration from environment variables with production-safe defaults.
func ConfigFromEnv() Config {
	addr := strings.TrimSpace(os.Getenv("LISTEN_ADDR"))
	if addr == "" {
		addr = strings.TrimSpace(os.Getenv("ADDR"))
	}
	if addr == "" {
		port := strings.TrimSpace(os.Getenv("PORT"))
		if port == "" {
			port = "8080"
		}
		if strings.Contains(port, ":") {
			addr = port
		} else {
			addr = ":" + port
		}
	}

	parseTimeout := envDurationSeconds("PARSE_TIMEOUT_SEC", 25*time.Second)
	authTimeout := envDurationSeconds("AUTH_TIMEOUT_SEC", 30*time.Second)
	proxyTimeout := envDurationSeconds("PROXY_TIMEOUT_SEC", 300*time.Second)
	maxParseBody := envInt64("MAX_PARSE_BODY_BYTES", DefaultMaxParseBodyBytes)
	if maxParseBody <= 0 {
		maxParseBody = DefaultMaxParseBodyBytes
	}
	rps := envFloat("RATE_LIMIT_RPS", 30.0)
	burst := envInt("RATE_LIMIT_BURST", 60)
	trustProxy := envBool("TRUST_PROXY_HEADERS", false)

	var suffixes []string
	if rawSuffixes := strings.TrimSpace(os.Getenv("PROXY_ALLOWED_SUFFIXES")); rawSuffixes != "" {
		for _, part := range strings.Split(rawSuffixes, ",") {
			if s := strings.TrimSpace(part); s != "" {
				suffixes = append(suffixes, s)
			}
		}
	}

	return Config{
		Addr:                 addr,
		APIKey:               strings.TrimSpace(os.Getenv("API_KEY")),
		ParseTimeout:         parseTimeout,
		AuthTimeout:          authTimeout,
		ProxyTimeout:         proxyTimeout,
		MaxParseBodyBytes:    maxParseBody,
		RateLimitRPS:         rps,
		RateLimitBurst:       burst,
		TrustProxyHeaders:    trustProxy,
		ProxyWhitelistFile:   strings.TrimSpace(os.Getenv("PROXY_WHITELIST_FILE")),
		ProxyAllowedSuffixes: suffixes,
		XHSSessionDir:        strings.TrimSpace(os.Getenv("XHS_SESSION_DIR")),
		XHSBrowserBin:        strings.TrimSpace(os.Getenv("XHS_BROWSER_BIN")),
		XHSBrowserProxy:      strings.TrimSpace(os.Getenv("XHS_BROWSER_PROXY")),
		DouyinSessionDir:     strings.TrimSpace(os.Getenv("DOUYIN_SESSION_DIR")),
		DouyinBrowserBin:     strings.TrimSpace(os.Getenv("DOUYIN_BROWSER_BIN")),
		DouyinBrowserProxy:   strings.TrimSpace(os.Getenv("DOUYIN_BROWSER_PROXY")),
	}
}

func envInt64(key string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fallback
	}
	return v
}

func envDurationSeconds(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	if sec, err := strconv.Atoi(raw); err == nil && sec > 0 {
		return time.Duration(sec) * time.Second
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return fallback
}

func envFloat(key string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fallback
	}
	return v
}

func envInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
}

func envBool(key string, fallback bool) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
