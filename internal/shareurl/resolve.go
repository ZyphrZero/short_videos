package shareurl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jiuhunwl/short_videos/internal/httpx"
)

const (
	// DefaultMaxHops is the default maximum number of redirect hops permitted when expanding a short link.
	DefaultMaxHops = 3
	// DefaultTimeout is the default independent timeout budget for short-link expansion.
	DefaultTimeout = 5 * time.Second

	maxRedirectDrainBytes = 4096
)

// Sentinel errors returned during short-link expansion.
var (
	ErrRedirectLoop      = errors.New("shareurl: redirect loop detected")
	ErrTooManyHops       = errors.New("shareurl: exceeded maximum redirect hops")
	ErrMultipleLocations = errors.New("shareurl: response contained multiple Location headers")
	ErrNotRedirect       = errors.New("shareurl: expected 3xx redirect response")
)

// ResolveOptions configures controlled same-platform short-link expansion.
type ResolveOptions struct {
	// UserAgent sets the outbound User-Agent header (defaults to httpx.DesktopUA).
	UserAgent string
	// Accept optionally sets the Accept header on expansion GET requests.
	Accept string
	// AcceptLanguage optionally sets the Accept-Language header on expansion GET requests.
	AcceptLanguage string
	// MaxHops limits redirect hops (defaults to DefaultMaxHops = 3 when <= 0).
	MaxHops int
	// Timeout caps the total expansion duration (defaults to DefaultTimeout = 5s when <= 0).
	Timeout time.Duration
	// CollectSessionCookies records anonymous Set-Cookie pairs returned on redirect hops
	// without ever sending business cookies during short-link expansion.
	CollectSessionCookies bool
	// StopWhen stops expansion immediately when it returns true for a validated URL.
	StopWhen func(*url.URL) bool
	// UnwrapRedirect optionally extracts an embedded target URL (e.g. login?redirectPath=...).
	// Any unwrapped URL is re-validated via ParseForPlatform before acceptance.
	UnwrapRedirect func(*url.URL) (string, bool)
}

// ResolveResult holds the validated final URL and optional anonymous session cookies.
type ResolveResult struct {
	// FinalURL is the canonical HTTPS destination URL (preserving query and #fragment).
	FinalURL string
	// Parsed is the validated ParsedURL corresponding to FinalURL.
	Parsed *ParsedURL
	// Hops is the number of HTTP redirect hops actually performed (0 for non-short URLs).
	Hops int
	// SessionCookies holds anonymous Set-Cookie name/value pairs collected when CollectSessionCookies is true.
	SessionCookies map[string]string
}

// FormatSessionCookies formats collected SessionCookies as a deterministic "k1=v1; k2=v2" string.
func (r *ResolveResult) FormatSessionCookies() string {
	if r == nil || len(r.SessionCookies) == 0 {
		return ""
	}
	keys := make([]string, 0, len(r.SessionCookies))
	for k, v := range r.SessionCookies {
		if k != "" && v != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+r.SessionCookies[k])
	}
	return strings.Join(parts, "; ")
}

// Resolve validates rawURL against platform and expands short links with strict same-platform,
// single-Location, loop-checked, hop-bounded, cookie-free GET requests.
// Non-short URLs return immediately with Hops=0 and zero network requests.
func Resolve(ctx context.Context, client *httpx.Client, rawURL, platform string, opts ResolveOptions) (*ResolveResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	parsed, err := ParseForPlatform(rawURL, platform)
	if err != nil {
		return nil, err
	}

	// Non-short URLs require zero network requests.
	if !parsed.IsShort {
		return &ResolveResult{
			FinalURL: parsed.URL,
			Parsed:   parsed,
			Hops:     0,
		}, nil
	}

	// Allow caller to stop immediately if the short URL already carries an extractable identifier.
	if opts.StopWhen != nil && opts.StopWhen(cloneURL(parsed.Parsed)) {
		return &ResolveResult{
			FinalURL: parsed.URL,
			Parsed:   parsed,
			Hops:     0,
		}, nil
	}

	if client == nil {
		return nil, errors.New("shareurl: nil http client")
	}

	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = httpx.DesktopUA
	}
	maxHops := opts.MaxHops
	if maxHops <= 0 {
		maxHops = DefaultMaxHops
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	resolveCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	seen := map[string]struct{}{
		parsed.RequestURL(): {},
	}
	current := parsed
	var sessionCookies map[string]string

	for hop := 1; hop <= maxHops; hop++ {
		reqURL := current.RequestURL()
		req, reqErr := http.NewRequestWithContext(resolveCtx, http.MethodGet, reqURL, nil)
		if reqErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidURL, reqErr)
		}
		// Never send business or session cookies during short-link expansion.
		req.Header.Set("User-Agent", ua)
		if opts.Accept != "" {
			req.Header.Set("Accept", opts.Accept)
		}
		if opts.AcceptLanguage != "" {
			req.Header.Set("Accept-Language", opts.AcceptLanguage)
		}

		resp, doErr := client.DoNoRedirect(req)
		if doErr != nil {
			return nil, doErr
		}

		if opts.CollectSessionCookies {
			for _, c := range resp.Cookies() {
				if name, val, ok := sanitizeCookiePair(c.Name, c.Value); ok {
					if sessionCookies == nil {
						sessionCookies = make(map[string]string)
					}
					sessionCookies[name] = val
				}
			}
		}

		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRedirectDrainBytes))
		_ = resp.Body.Close()

		if !isRedirectStatus(resp.StatusCode) {
			return nil, fmt.Errorf("%w: status %d", ErrNotRedirect, resp.StatusCode)
		}

		locs := resp.Header.Values("Location")
		if len(locs) == 0 {
			return nil, fmt.Errorf("%w: missing Location header (status %d)", ErrNotRedirect, resp.StatusCode)
		}
		if len(locs) > 1 {
			return nil, fmt.Errorf("%w: received %d Location headers", ErrMultipleLocations, len(locs))
		}

		loc := strings.Trim(locs[0], " \t")
		if loc == "" {
			return nil, fmt.Errorf("%w: empty Location header (status %d)", ErrNotRedirect, resp.StatusCode)
		}
		if len(loc) > MaxURLLength || hasInvalidURLBytes(loc) {
			return nil, fmt.Errorf("%w: unsafe redirect Location", ErrInvalidURL)
		}

		nextRaw := loc
		lowerLoc := strings.ToLower(loc)
		if !strings.HasPrefix(lowerLoc, "http://") && !strings.HasPrefix(lowerLoc, "https://") {
			nextURL, parseErr := req.URL.Parse(loc)
			if parseErr != nil || nextURL == nil {
				return nil, fmt.Errorf("%w: malformed redirect Location", ErrInvalidURL)
			}
			nextRaw = nextURL.String()
		}

		nextParsed, valErr := ParseForPlatform(nextRaw, platform)
		if valErr != nil {
			return nil, valErr
		}

		if opts.UnwrapRedirect != nil {
			if unwrapped, ok := opts.UnwrapRedirect(cloneURL(nextParsed.Parsed)); ok {
				unwrappedParsed, unwrapErr := ParseForPlatform(unwrapped, platform)
				if unwrapErr != nil {
					return nil, unwrapErr
				}
				nextParsed = unwrappedParsed
			}
		}

		nextReqURL := nextParsed.RequestURL()
		if _, visited := seen[nextReqURL]; visited {
			return nil, fmt.Errorf("%w: %s", ErrRedirectLoop, nextReqURL)
		}
		seen[nextReqURL] = struct{}{}

		if (opts.StopWhen != nil && opts.StopWhen(cloneURL(nextParsed.Parsed))) || !nextParsed.IsShort {
			return &ResolveResult{
				FinalURL:       nextParsed.URL,
				Parsed:         nextParsed,
				Hops:           hop,
				SessionCookies: sessionCookies,
			}, nil
		}

		current = nextParsed
	}

	return nil, fmt.Errorf("%w: exceeded %d hops", ErrTooManyHops, maxHops)
}

func isRedirectStatus(code int) bool {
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

func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	cp := *u
	if u.User != nil {
		userCopy := *u.User
		cp.User = &userCopy
	}
	return &cp
}

func sanitizeCookiePair(name, value string) (string, string, bool) {
	name = strings.TrimSpace(name)
	value = strings.TrimSpace(value)
	if name == "" || value == "" {
		return "", "", false
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b <= 0x20 || b == 0x7f || b == ';' || b == '=' {
			return "", "", false
		}
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b < 0x20 || b == 0x7f || b == ';' {
			return "", "", false
		}
	}
	return name, value, true
}
