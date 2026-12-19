// Package httpx provides a connection-pooled, strict-TLS, size-bounded HTTP client
// along with URL extraction, non-following 302 Location extraction, and User-Agent presets.
package httpx

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jiuhunwl/short_videos/internal/ssrf"
)

// Common User-Agent presets for desktop and mobile scraping.
const (
	DesktopUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
	MobileUA  = "Mozilla/5.0 (iPhone; CPU iPhone OS 17_4 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.4 Mobile/15E148 Safari/604.1"
	AndroidUA = "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Mobile Safari/537.36"
)

// DefaultMaxBodyBytes bounds upstream HTML/JSON response reads to 16 MiB to prevent OOM.
const DefaultMaxBodyBytes int64 = 16 << 20

// Sentinel errors returned by httpx helpers.
var (
	ErrBodyTooLarge       = errors.New("httpx: response body exceeds maximum allowed size")
	ErrNoRedirectLocation = errors.New("httpx: response did not contain a redirect Location header")
	ErrTooManyRedirects   = errors.New("httpx: exceeded maximum redirect hops")
	ErrMultipleLocations  = errors.New("httpx: response contained multiple Location headers")
)

// IsRedirectStatus reports whether code is one of the standard HTTP redirect status codes (301, 302, 303, 307, 308).
func IsRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// Options configures an httpx.Client.
type Options struct {
	// Timeout is the overall per-request fallback timeout (default 20s).
	Timeout time.Duration
	// MaxBodyBytes caps ReadBodyLimit / GetBytes / PostForm reads (default 16 MiB).
	MaxBodyBytes int64
	// UserAgent sets the default User-Agent header when omitted on a request (default DesktopUA).
	UserAgent string
	// Guard enables SSRF IP-pinned dialing when non-nil. Use ssrf.DefaultGuard() in production.
	Guard *ssrf.Guard
	// AllowEnvProxy permits honoring HTTP_PROXY/HTTPS_PROXY environment variables even when Guard is set.
	// Defaults to false so environment proxies cannot bypass Guard.DialContext.
	AllowEnvProxy bool
	// Transport overrides the underlying RoundTripper (useful for unit tests with httptest.Server).
	Transport http.RoundTripper
	// HTTPClient wraps an existing *http.Client (useful for unit tests with httptest.NewTLSServer).
	HTTPClient *http.Client
}

// Client wraps pooled following and non-following *http.Client instances with bounded body reads.
type Client struct {
	followClient     *http.Client
	noRedirectClient *http.Client
	guard            *ssrf.Guard
	maxBodyBytes     int64
	defaultUA        string
}

// NewClient constructs a pooled Client with strict TLS verification (MinVersion TLS 1.2, InsecureSkipVerify=false).
func NewClient(opts Options) *Client {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	maxBytes := opts.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBodyBytes
	}
	ua := opts.UserAgent
	if ua == "" {
		ua = DesktopUA
	}

	var follow *http.Client
	if opts.HTTPClient != nil {
		cp := *opts.HTTPClient
		if cp.Timeout == 0 {
			cp.Timeout = timeout
		}
		follow = &cp
	} else {
		rt := opts.Transport
		if rt == nil {
			proxyFunc := http.ProxyFromEnvironment
			if opts.Guard != nil && !opts.AllowEnvProxy {
				proxyFunc = nil
			}
			tr := &http.Transport{
				Proxy:                  proxyFunc,
				ForceAttemptHTTP2:      true,
				MaxIdleConns:           200,
				MaxIdleConnsPerHost:    32,
				IdleConnTimeout:        90 * time.Second,
				TLSHandshakeTimeout:    10 * time.Second,
				ResponseHeaderTimeout:  15 * time.Second,
				ExpectContinueTimeout:  1 * time.Second,
				MaxResponseHeaderBytes: 32 << 10,
				TLSClientConfig: &tls.Config{
					MinVersion: tls.VersionTLS12,
				},
			}
			if opts.Guard != nil {
				tr.DialContext = opts.Guard.DialContext
			}
			rt = tr
		}
		follow = &http.Client{
			Transport: rt,
			Timeout:   timeout,
		}
		if opts.Guard != nil {
			guard := opts.Guard
			follow.CheckRedirect = func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return ErrTooManyRedirects
				}
				if req != nil && req.Response != nil && len(req.Response.Header.Values("Location")) > 1 {
					return ErrMultipleLocations
				}
				if req != nil && req.URL != nil {
					if err := validateURLWithGuard(guard, req.URL); err != nil {
						return err
					}
				}
				return nil
			}
		}
	}

	noRedir := *follow
	noRedir.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &Client{
		followClient:     follow,
		noRedirectClient: &noRedir,
		guard:            opts.Guard,
		maxBodyBytes:     maxBytes,
		defaultUA:        ua,
	}
}

// NewDefaultClient returns a production Client with pooled transport, strict TLS, and SSRF Guard enabled.
func NewDefaultClient() *Client {
	return NewClient(Options{
		Guard: ssrf.DefaultGuard(),
	})
}

// NewTestClient wraps an existing *http.Client (such as srv.Client() from httptest.NewServer) without SSRF loopback blocking.
func NewTestClient(hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	return NewClient(Options{HTTPClient: hc})
}

// HTTPClient returns the underlying redirect-following *http.Client.
func (c *Client) HTTPClient() *http.Client {
	return c.followClient
}

// NoRedirectHTTPClient returns the underlying non-redirect-following *http.Client sharing the same connection pool.
func (c *Client) NoRedirectHTTPClient() *http.Client {
	return c.noRedirectClient
}

// MaxBodyBytes returns the configured response body read limit.
func (c *Client) MaxBodyBytes() int64 {
	if c == nil || c.maxBodyBytes <= 0 {
		return DefaultMaxBodyBytes
	}
	return c.maxBodyBytes
}

// Do executes req using the pooled redirect-following client, applying default User-Agent if unset.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	if err := c.validateRequest(req); err != nil {
		return nil, err
	}
	c.applyDefaultHeaders(req)
	return c.followClient.Do(req)
}

// DoNoRedirect executes req without following 3xx redirects.
func (c *Client) DoNoRedirect(req *http.Request) (*http.Response, error) {
	if err := c.validateRequest(req); err != nil {
		return nil, err
	}
	c.applyDefaultHeaders(req)
	return c.noRedirectClient.Do(req)
}

func (c *Client) validateRequest(req *http.Request) error {
	if c == nil || c.guard == nil || req == nil || req.URL == nil {
		return nil
	}
	return validateURLWithGuard(c.guard, req.URL)
}

func validateURLWithGuard(guard *ssrf.Guard, u *url.URL) error {
	if guard == nil || u == nil {
		return nil
	}
	if hasForbiddenRawURLChar(u.Host) ||
		hasForbiddenRawURLChar(u.RawPath) ||
		hasForbiddenRawURLChar(u.RawQuery) ||
		hasForbiddenRawURLChar(u.RawFragment) {
		return ssrf.ErrInvalidURL
	}
	_, err := guard.ValidateURL(u.String())
	return err
}

func hasForbiddenRawURLChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f || s[i] == '\\' {
			return true
		}
	}
	return false
}

func (c *Client) applyDefaultHeaders(req *http.Request) {
	if req == nil {
		return
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	if req.Header.Get("User-Agent") == "" {
		ua := DesktopUA
		if c != nil && c.defaultUA != "" {
			ua = c.defaultUA
		}
		req.Header.Set("User-Agent", ua)
	}
}

// ReadBodyLimit reads at most maxBytes from r (using DefaultMaxBodyBytes if maxBytes <= 0)
// and returns ErrBodyTooLarge if the stream exceeds maxBytes.
func ReadBodyLimit(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBodyBytes
	}
	limited := io.LimitReader(r, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w (%d bytes limit)", ErrBodyTooLarge, maxBytes)
	}
	return data, nil
}

// ReadResponseBody reads and closes resp.Body up to maxBytes, transparently handling explicit gzip responses.
func ReadResponseBody(resp *http.Response, maxBytes int64) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, nil
	}
	defer resp.Body.Close()

	var reader io.Reader = resp.Body
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		reader = gz
	}
	return ReadBodyLimit(reader, maxBytes)
}

// GetBytes performs an HTTP GET and returns (body, statusCode, responseHeader, error) with bounded body reading.
func (c *Client) GetBytes(ctx context.Context, rawURL string, headers map[string]string, maxBytes int64) ([]byte, int, http.Header, error) {
	if c != nil && c.guard != nil {
		if _, err := c.guard.ValidateURL(rawURL); err != nil {
			return nil, 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, nil, err
	}
	applyHeaders(req, headers)

	resp, err := c.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	limit := maxBytes
	if limit <= 0 {
		limit = c.MaxBodyBytes()
	}
	body, err := ReadResponseBody(resp, limit)
	return body, resp.StatusCode, resp.Header, err
}

// GetJSON performs an HTTP GET and unmarshals the JSON body into dst.
func (c *Client) GetJSON(ctx context.Context, rawURL string, headers map[string]string, dst any) (int, error) {
	body, status, _, err := c.GetBytes(ctx, rawURL, headers, c.MaxBodyBytes())
	if err != nil {
		return status, err
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return status, err
	}
	return status, nil
}

// PostForm sends an application/x-www-form-urlencoded POST request and reads a bounded response body.
func (c *Client) PostForm(ctx context.Context, rawURL string, form url.Values, headers map[string]string, maxBytes int64) ([]byte, int, http.Header, error) {
	var encoded string
	if form != nil {
		encoded = form.Encode()
	}
	return c.PostBytes(ctx, rawURL, "application/x-www-form-urlencoded", []byte(encoded), headers, maxBytes)
}

// PostBytes sends a POST request with raw payload and contentType and reads a bounded response body.
func (c *Client) PostBytes(ctx context.Context, rawURL string, contentType string, payload []byte, headers map[string]string, maxBytes int64) ([]byte, int, http.Header, error) {
	if c != nil && c.guard != nil {
		if _, err := c.guard.ValidateURL(rawURL); err != nil {
			return nil, 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	applyHeaders(req, headers)

	resp, err := c.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	limit := maxBytes
	if limit <= 0 {
		limit = c.MaxBodyBytes()
	}
	body, err := ReadResponseBody(resp, limit)
	return body, resp.StatusCode, resp.Header, err
}

// GetRedirectLocation sends a single non-following GET request and extracts the resolved 3xx Location URL.
// It drains up to 4 KiB and closes the response body so the underlying TCP connection can be reused.
func (c *Client) GetRedirectLocation(ctx context.Context, rawURL string, headers map[string]string) (string, error) {
	if c != nil && c.guard != nil {
		if _, err := c.guard.ValidateURL(rawURL); err != nil {
			return "", err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	applyHeaders(req, headers)

	resp, err := c.DoNoRedirect(req)
	if err != nil {
		return "", err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if !IsRedirectStatus(resp.StatusCode) {
		return "", fmt.Errorf("%w (status %d)", ErrNoRedirectLocation, resp.StatusCode)
	}
	locs := resp.Header.Values("Location")
	if len(locs) == 0 {
		return "", fmt.Errorf("%w (status %d)", ErrNoRedirectLocation, resp.StatusCode)
	}
	if len(locs) > 1 {
		return "", fmt.Errorf("%w (status %d, count %d)", ErrMultipleLocations, resp.StatusCode, len(locs))
	}
	loc := strings.TrimSpace(locs[0])
	if loc == "" {
		return "", fmt.Errorf("%w (status %d)", ErrNoRedirectLocation, resp.StatusCode)
	}
	resolved, err := req.URL.Parse(loc)
	if err != nil {
		return "", err
	}
	return resolved.String(), nil
}

// ResolveRedirect manually follows 3xx redirects up to maxHops (default 10), re-applying headers on each hop,
// and returns the final effective URL without downloading the final destination body.
func (c *Client) ResolveRedirect(ctx context.Context, rawURL string, headers map[string]string, maxHops int) (string, error) {
	if maxHops <= 0 {
		maxHops = 10
	}
	current := rawURL
	seen := make(map[string]struct{}, maxHops+1)
	for hop := 0; hop < maxHops; hop++ {
		if _, visited := seen[current]; visited {
			return current, ErrTooManyRedirects
		}
		seen[current] = struct{}{}

		if c != nil && c.guard != nil {
			if _, err := c.guard.ValidateURL(current); err != nil {
				return current, err
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return current, err
		}
		applyHeaders(req, headers)

		resp, err := c.DoNoRedirect(req)
		if err != nil {
			return current, err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		if !IsRedirectStatus(resp.StatusCode) {
			return current, nil
		}
		locs := resp.Header.Values("Location")
		if len(locs) == 0 {
			return current, nil
		}
		if len(locs) > 1 {
			return current, fmt.Errorf("%w (status %d, count %d)", ErrMultipleLocations, resp.StatusCode, len(locs))
		}
		loc := strings.TrimSpace(locs[0])
		if loc == "" {
			return current, nil
		}
		if c != nil && c.guard != nil && hasForbiddenRawURLChar(loc) {
			return current, ssrf.ErrInvalidURL
		}
		next, err := req.URL.Parse(loc)
		if err != nil {
			return current, err
		}
		nextURL := next.String()
		if _, visited := seen[nextURL]; visited {
			return nextURL, ErrTooManyRedirects
		}
		current = nextURL
	}
	return current, ErrTooManyRedirects
}

// ProbeContentLength probes a media URL's byte size using HEAD (falling back to GET Range: bytes=0-0).
// Returns 0 without error when the upstream server does not advertise file size.
func (c *Client) ProbeContentLength(ctx context.Context, rawURL string, headers map[string]string) (int64, error) {
	if c != nil && c.guard != nil {
		if _, err := c.guard.ValidateURL(rawURL); err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return 0, err
	}
	applyHeaders(req, headers)

	resp, err := c.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.ContentLength > 0 {
			return resp.ContentLength, nil
		}
	}

	// Fallback: 1-byte Range request and parse Content-Range: bytes 0-0/10485760
	rangeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	applyHeaders(rangeReq, headers)
	rangeReq.Header.Set("Range", "bytes=0-0")

	rangeResp, err := c.Do(rangeReq)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(rangeResp.Body, 1024))
	_ = rangeResp.Body.Close()

	if cr := rangeResp.Header.Get("Content-Range"); cr != "" {
		if slash := strings.LastIndexByte(cr, '/'); slash >= 0 && slash+1 < len(cr) {
			if total, parseErr := strconv.ParseInt(strings.TrimSpace(cr[slash+1:]), 10, 64); parseErr == nil && total > 0 {
				return total, nil
			}
		}
	}
	if rangeResp.StatusCode == http.StatusOK && rangeResp.ContentLength > 0 {
		return rangeResp.ContentLength, nil
	}
	return 0, nil
}

func applyHeaders(req *http.Request, headers map[string]string) {
	for k, v := range headers {
		if strings.TrimSpace(k) != "" {
			req.Header.Set(k, v)
		}
	}
}

// ExtractFirstURL extracts the first HTTP(S) URL from mixed share copywriting text.
// Unlike naive regexes, it stops cleanly at non-ASCII characters (e.g. Chinese text appended without spaces)
// and trims trailing punctuation while keeping balanced parentheses.
func ExtractFirstURL(text string) string {
	u, _ := ExtractURL(text)
	return u
}

// ExtractURL extracts the first HTTP(S) URL from text and reports whether a valid URL was found.
func ExtractURL(text string) (string, bool) {
	u, _, ok := extractURLFromOffset(text, 0)
	return u, ok
}

// ExtractAllURLs extracts all valid HTTP(S) URLs from text in appearance order, deduplicating exact repeats.
func ExtractAllURLs(text string) []string {
	if text == "" {
		return nil
	}
	var out []string
	var seen map[string]struct{}
	offset := 0
	for offset < len(text) {
		u, nextOffset, ok := extractURLFromOffset(text, offset)
		if nextOffset <= offset {
			break
		}
		offset = nextOffset
		if !ok || u == "" {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{})
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out
}

func extractURLFromOffset(text string, offset int) (candidate string, nextOffset int, ok bool) {
	if offset < 0 || offset >= len(text) {
		return "", len(text), false
	}
	sub := text[offset:]
	lower := strings.ToLower(sub)
	start := -1
	prefixLen := 0
	for _, prefix := range []string{"https://", "http://"} {
		idx := strings.Index(lower, prefix)
		if idx >= 0 && (start == -1 || idx < start) {
			start = idx
			prefixLen = len(prefix)
		}
	}
	if start < 0 {
		return "", len(text), false
	}

	rest := sub[start:]
	end := len(rest)
	for i, r := range rest {
		// Valid URI characters are printable ASCII excluding whitespace, quotes, and angle brackets.
		if r <= 0x20 || r >= 0x7f || r == '"' || r == '\'' || r == '<' || r == '>' || r == '`' || r == '\\' {
			end = i
			break
		}
	}
	// If another http(s):// was glued directly onto the path without whitespace (and not as a `?key=https://...` query value), stop before it.
	if end > prefixLen {
		lowerToken := lower[start : start+end]
		for _, prefix := range []string{"https://", "http://"} {
			if glueIdx := strings.Index(lowerToken[prefixLen:], prefix); glueIdx >= 0 {
				candEnd := prefixLen + glueIdx
				if candEnd < end && rest[candEnd-1] != '=' && !strings.Contains(rest[:candEnd], "?") {
					end = candEnd
				}
			}
		}
	}

	nextOffset = offset + start + end
	if end <= prefixLen {
		return "", offset + start + prefixLen, false
	}

	trimmed := trimTrailingURLPunct(rest[:end])
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Hostname() == "" {
		return "", nextOffset, false
	}
	return trimmed, nextOffset, true
}

func trimTrailingURLPunct(s string) string {
	for len(s) > 0 {
		last := s[len(s)-1]
		switch last {
		case '.', ',', ';', ':', '!', '?':
			s = s[:len(s)-1]
		case ')':
			if strings.Count(s, "(") < strings.Count(s, ")") {
				s = s[:len(s)-1]
			} else {
				return s
			}
		case ']':
			if strings.Count(s, "[") < strings.Count(s, "]") {
				s = s[:len(s)-1]
			} else {
				return s
			}
		case '}':
			if strings.Count(s, "{") < strings.Count(s, "}") {
				s = s[:len(s)-1]
			} else {
				return s
			}
		default:
			return s
		}
	}
	return s
}
