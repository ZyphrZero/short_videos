package xiaohongshu

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	scopeXiaohongshu = "xiaohongshu.com"
	scopeRedNote     = "rednote.com"
)

var (
	reNoteIDPatterns = []*regexp.Regexp{
		regexp.MustCompile(`^/discovery/item/([a-zA-Z0-9]{16,36})/?$`),
		regexp.MustCompile(`^/explore/([a-zA-Z0-9]{16,36})/?$`),
		regexp.MustCompile(`^/[a-zA-Z]{2}(?:-[a-zA-Z]{2,8})?/explore/([a-zA-Z0-9]{16,36})/?$`),
		regexp.MustCompile(`^/user/profile/[a-zA-Z0-9_-]+/([a-zA-Z0-9]{16,36})/?$`),
		regexp.MustCompile(`^/search_result/([a-zA-Z0-9]{16,36})/?$`),
		regexp.MustCompile(`^/board/[a-zA-Z0-9_-]+/([a-zA-Z0-9]{16,36})/?$`),
		regexp.MustCompile(`^/item/([a-zA-Z0-9]{16,36})/?$`),
		regexp.MustCompile(`^/note/([a-zA-Z0-9]{16,36})/?$`),
	}
	reBareNoteID = regexp.MustCompile(`^[a-zA-Z0-9]{16,36}$`)

	reXsecTokenJSON   = regexp.MustCompile(`"xsec_token"\s*:\s*"([^"]+)"`)
	reXsecSourceJSON  = regexp.MustCompile(`"xsec_source"\s*:\s*"([^"]+)"`)
	reXsecTokenQuery  = regexp.MustCompile(`xsec_token=([^&"'\s<>]+)`)
	reXsecSourceQuery = regexp.MustCompile(`xsec_source=([^&"'\s<>]+)`)
)

type xsecPair struct {
	Token  string
	Source string
}

func (xp *xsecPair) merge(other xsecPair) {
	if other.Token != "" {
		xp.Token = other.Token
	}
	if other.Source != "" {
		xp.Source = other.Source
	}
}

type resolvedInput struct {
	rawURL           string
	explicitNoteID   string
	detectedURLCount int
}

func resolveInput(req *registry.ParseRequest) (resolvedInput, error) {
	var out resolvedInput
	if req == nil {
		return out, contract.ErrBadRequest("请输入有效的小红书链接")
	}

	if cntStr := req.Param("detected_url_count", ""); cntStr != "" {
		if n, err := strconv.Atoi(cntStr); err == nil && n > 0 {
			out.detectedURLCount = n
		}
	}

	explicitID := strings.TrimSpace(req.ID)
	if explicitID == "" {
		explicitID = req.Param("note_id", req.Param("item_id", ""))
	}
	if explicitID != "" && reBareNoteID.MatchString(explicitID) {
		out.explicitNoteID = explicitID
	}

	// Count valid Xiaohongshu links in RawText when not pre-supplied by registry.
	if out.detectedURLCount == 0 && strings.TrimSpace(req.RawText) != "" {
		out.detectedURLCount = countValidXHSLinks(req.RawText)
	}

	// 1. Inspect req.URL first.
	if raw := strings.TrimSpace(req.URL); raw != "" {
		lower := strings.ToLower(raw)
		if (strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")) &&
			!strings.ContainsAny(raw, " \t\r\n") && !containsNonASCII(raw) {
			out.rawURL = raw
			return out, nil
		}
		if urls := httpx.ExtractAllURLs(raw); len(urls) > 0 {
			for _, u := range urls {
				if _, err := shareurl.ParseForPlatform(u, "xiaohongshu"); err == nil {
					out.rawURL = u
					return out, nil
				}
			}
			// Input carried HTTP(S) URLs, none of which belong to Xiaohongshu/RedNote.
			return out, contract.ErrBadRequest("不支持的平台链接或域名")
		}
		if strings.Contains(raw, "://") {
			return out, contract.ErrBadRequest("请输入有效的小红书链接")
		}
		if bare, ok := shareurl.ExtractBareURL(raw, "xiaohongshu"); ok && bare != nil {
			out.rawURL = bare.URL
			return out, nil
		}
	}

	// 2. Inspect req.RawText (supporting multi-URL share text and scheme-less bare links).
	if rawText := strings.TrimSpace(req.RawText); rawText != "" {
		if urls := httpx.ExtractAllURLs(rawText); len(urls) > 0 {
			for _, u := range urls {
				if _, err := shareurl.ParseForPlatform(u, "xiaohongshu"); err == nil {
					out.rawURL = u
					return out, nil
				}
			}
			return out, contract.ErrBadRequest("不支持的平台链接或域名")
		}
		if strings.Contains(rawText, "://") {
			return out, contract.ErrBadRequest("请输入有效的小红书链接")
		}
		if bare, ok := shareurl.ExtractBareURL(rawText, "xiaohongshu"); ok && bare != nil {
			out.rawURL = bare.URL
			return out, nil
		}
	}

	// 3. Fallback to explicit or bare note ID when no URL was supplied.
	if out.explicitNoteID != "" {
		out.rawURL = "https://www.xiaohongshu.com/explore/" + out.explicitNoteID
		return out, nil
	}
	for _, cand := range []string{strings.TrimSpace(req.URL), strings.TrimSpace(req.RawText)} {
		if cand != "" && reBareNoteID.MatchString(cand) {
			out.explicitNoteID = cand
			out.rawURL = "https://www.xiaohongshu.com/explore/" + cand
			return out, nil
		}
	}

	return out, contract.ErrBadRequest("请输入有效的小红书链接")
}

func countValidXHSLinks(text string) int {
	seen := make(map[string]struct{})
	for _, u := range httpx.ExtractAllURLs(text) {
		if p, err := shareurl.ParseForPlatform(u, "xiaohongshu"); err == nil && p != nil {
			seen[p.URL] = struct{}{}
		}
	}
	for _, p := range shareurl.ExtractAllBareURLs(text, "xiaohongshu") {
		if p != nil {
			seen[p.URL] = struct{}{}
		}
	}
	return len(seen)
}

func containsNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

// resolveTargetNote validates rawURL against xiaohongshu/rednote rules and expands short links via shareurl.Resolve
// without ever transmitting business cookies. It stops as soon as a valid content host + note ID is reached and safely
// unwraps single- or double-encoded login/captcha redirectPath targets with same-platform re-validation.
func (p *Parser) resolveTargetNote(ctx context.Context, rawURL string) (targetURL, noteID string, xsec xsecPair, anonCookies map[string]string, err error) {
	xsec.merge(extractXsecFromURL(rawURL, true))

	res, err := shareurl.Resolve(ctx, p.client, rawURL, "xiaohongshu", shareurl.ResolveOptions{
		UserAgent:             httpx.DesktopUA,
		Accept:                "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		AcceptLanguage:        "zh-CN,zh;q=0.9,en;q=0.8",
		MaxHops:               4,
		CollectSessionCookies: true,
		UnwrapRedirect: func(u *url.URL) (string, bool) {
			if u == nil {
				return "", false
			}
			curRaw := u.String()
			isGate, _ := classifyGatePath(u.Path, u.Query())
			xsec.merge(extractXsecFromURL(curRaw, !isGate))
			if extractNoteID(curRaw) != "" {
				return "", false
			}
			wrapped := extractWrappedRedirectURL(u)
			if wrapped == "" {
				return "", false
			}
			xsec.merge(extractXsecFromURL(wrapped, true))
			return wrapped, true
		},
		StopWhen: func(u *url.URL) bool {
			if u == nil {
				return false
			}
			curRaw := u.String()
			isGate, _ := classifyGatePath(u.Path, u.Query())
			xsec.merge(extractXsecFromURL(curRaw, !isGate))
			return shareurl.IsContentHost("xiaohongshu", curRaw) && extractNoteID(curRaw) != ""
		},
	})
	if err != nil {
		return "", "", xsec, nil, err
	}

	finalURL := res.FinalURL
	xsec.merge(extractXsecFromURL(finalURL, true))

	// Handle direct non-short login/captcha-wrapped URLs (Hops == 0) with strict same-platform re-validation.
	if extractNoteID(finalURL) == "" && res.Parsed != nil && res.Parsed.Parsed != nil {
		if wrapped := extractWrappedRedirectURL(res.Parsed.Parsed); wrapped != "" {
			unwrappedParsed, unwrapErr := shareurl.ParseForPlatform(wrapped, "xiaohongshu")
			if unwrapErr != nil {
				return "", "", xsec, nil, unwrapErr
			}
			finalURL = unwrappedParsed.URL
			xsec.merge(extractXsecFromURL(finalURL, true))
		}
	}

	noteID = extractNoteID(finalURL)
	if noteID == "" {
		return finalURL, "", xsec, res.SessionCookies, nil
	}
	if !shareurl.IsContentHost("xiaohongshu", finalURL) {
		return "", "", xsec, nil, shareurl.ErrUnsupportedHost
	}

	return ensureXsecParams(finalURL, xsec), noteID, xsec, res.SessionCookies, nil
}

func extractWrappedRedirectURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	q := u.Query()
	for _, key := range []string{"redirectPath", "redirect_url", "redirect", "originalUrl", "returnUrl", "target"} {
		v := strings.TrimSpace(q.Get(key))
		if v == "" {
			continue
		}
		// Unwrap up to 1 additional layer of percent-encoding (e.g. `https%3A%2F%2F...` or `%2Fexplore%2F...`).
		lowerV := strings.ToLower(v)
		if strings.HasPrefix(lowerV, "http%3a") || strings.HasPrefix(lowerV, "https%3a") || strings.HasPrefix(lowerV, "%2f") {
			if decoded, err := url.QueryUnescape(v); err == nil && strings.TrimSpace(decoded) != "" {
				v = strings.TrimSpace(decoded)
				lowerV = strings.ToLower(v)
			}
		}
		if strings.HasPrefix(lowerV, "http://") || strings.HasPrefix(lowerV, "https://") {
			return v
		}
		if strings.HasPrefix(v, "//") {
			return "https:" + v
		}
		if strings.HasPrefix(v, "/") {
			if resolved, err := u.Parse(v); err == nil && resolved != nil {
				return resolved.String()
			}
		}
		if strings.Contains(v, ":") {
			return v
		}
	}
	return ""
}

func ensureXsecParams(rawURL string, xsec xsecPair) string {
	if xsec.Token == "" && xsec.Source == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	q := u.Query()
	changed := false
	if xsec.Token != "" && q.Get("xsec_token") == "" {
		q.Set("xsec_token", xsec.Token)
		changed = true
	}
	if xsec.Source != "" && q.Get("xsec_source") == "" {
		q.Set("xsec_source", xsec.Source)
		changed = true
	}
	if changed {
		u.RawQuery = q.Encode()
		return u.String()
	}
	return rawURL
}

func extractNoteID(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil || u == nil {
		return ""
	}
	pathStr := u.Path
	escapedPath := u.EscapedPath()
	for _, re := range reNoteIDPatterns {
		if m := re.FindStringSubmatch(pathStr); len(m) == 2 {
			if em := re.FindStringSubmatch(escapedPath); len(em) == 2 {
				return m[1]
			}
		}
	}
	switch strings.TrimSuffix(pathStr, "/") {
	case "", "/discovery/item", "/explore", "/search_result", "/item", "/note":
		q := u.Query()
		for _, key := range []string{"note_id", "item_id", "id"} {
			if val := strings.TrimSpace(q.Get(key)); reBareNoteID.MatchString(val) {
				return val
			}
		}
	}
	return ""
}

func extractXsecFromURL(rawURL string, allowFallbackTokenKey bool) xsecPair {
	u, err := url.Parse(rawURL)
	if err != nil {
		return xsecPair{}
	}
	q := u.Query()
	tok := strings.TrimSpace(q.Get("xsec_token"))
	if tok == "" && allowFallbackTokenKey {
		tok = strings.TrimSpace(q.Get("token"))
	}
	src := strings.TrimSpace(q.Get("xsec_source"))
	return xsecPair{Token: tok, Source: src}
}

func extractXsecFromHTML(html string) xsecPair {
	var out xsecPair
	if m := reXsecTokenJSON.FindStringSubmatch(html); len(m) == 2 {
		out.Token = strings.TrimSpace(m[1])
	} else if m := reXsecTokenQuery.FindStringSubmatch(html); len(m) == 2 {
		if decoded, err := url.QueryUnescape(m[1]); err == nil && decoded != "" {
			out.Token = strings.TrimSpace(decoded)
		} else {
			out.Token = strings.TrimSpace(m[1])
		}
	}
	if m := reXsecSourceJSON.FindStringSubmatch(html); len(m) == 2 {
		out.Source = strings.TrimSpace(m[1])
	} else if m := reXsecSourceQuery.FindStringSubmatch(html); len(m) == 2 {
		if decoded, err := url.QueryUnescape(m[1]); err == nil && decoded != "" {
			out.Source = strings.TrimSpace(decoded)
		} else {
			out.Source = strings.TrimSpace(m[1])
		}
	}
	return out
}

func canonicalWebHostForURL(targetURL string) string {
	if shareurl.CredentialScope("xiaohongshu", targetURL) == scopeRedNote {
		return "www.rednote.com"
	}
	if u, err := url.Parse(targetURL); err == nil {
		h := strings.ToLower(u.Hostname())
		if h == "rednote.com" || strings.HasSuffix(h, ".rednote.com") {
			return "www.rednote.com"
		}
	}
	return "www.xiaohongshu.com"
}

// isMobileDiscoveryURL reports whether rawURL points to a mobile H5 `/discovery/item/` route.
func isMobileDiscoveryURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u == nil {
		return false
	}
	return strings.HasPrefix(strings.ToLower(u.Path), "/discovery/item/")
}

// buildExploreURL constructs the PC Web `/explore/<noteID>` URL on the matching TLD host,
// preserving paired `xsec_token` and `xsec_source` so logged-in Web sessions receive full PC SSR comments.
func buildExploreURL(targetURL, noteID string, xsec xsecPair) string {
	host := canonicalWebHostForURL(targetURL)
	base := "https://" + host + "/explore/" + url.PathEscape(noteID)
	q := url.Values{}
	if xsec.Token != "" {
		q.Set("xsec_token", xsec.Token)
		src := strings.TrimSpace(xsec.Source)
		if src == "" {
			src = "app_share"
		}
		q.Set("xsec_source", src)
	} else if xsec.Source != "" {
		q.Set("xsec_source", strings.TrimSpace(xsec.Source))
	}
	if len(q) > 0 {
		return base + "?" + q.Encode()
	}
	return base
}

// buildDiscoveryURL constructs the mobile discovery item fallback URL on the matching TLD host,
// preserving the original `xsec_source` paired with `xsec_token` instead of unconditionally overwriting it
// or hardcoding `type=video` onto image/live notes.
func buildDiscoveryURL(targetURL, noteID string, xsec xsecPair) string {
	host := canonicalWebHostForURL(targetURL)
	q := url.Values{}
	q.Set("app_platform", "android")
	q.Set("ignoreEngage", "true")
	q.Set("app_version", "8.69.5")
	q.Set("share_from_user_hidden", "true")
	src := strings.TrimSpace(xsec.Source)
	if src == "" {
		src = "app_share"
	}
	q.Set("xsec_source", src)
	if xsec.Token != "" {
		q.Set("xsec_token", xsec.Token)
	}
	return "https://" + host + "/discovery/item/" + url.PathEscape(noteID) + "?" + q.Encode()
}

// --- Cross-TLD Scoped & Sanitized Cookie Jars ---

type safeCookieJar struct {
	order  []string
	values map[string]string
}

func newSafeCookieJar() *safeCookieJar {
	return &safeCookieJar{values: make(map[string]string)}
}

func parseSafeCookies(raw string) *safeCookieJar {
	j := newSafeCookieJar()
	raw = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, raw)
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		if eq <= 0 {
			continue
		}
		j.setSafe(part[:eq], part[eq+1:])
	}
	return j
}

func (j *safeCookieJar) setSafe(k, v string) {
	k = strings.TrimSpace(k)
	v = strings.TrimSpace(v)
	if !isValidCookieToken(k, v) {
		return
	}
	if _, exists := j.values[k]; !exists {
		j.order = append(j.order, k)
	}
	j.values[k] = v
}

func (j *safeCookieJar) mergeMap(m map[string]string) {
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		j.setSafe(k, m[k])
	}
}

func (j *safeCookieJar) isEmpty() bool {
	return j == nil || len(j.values) == 0
}

func (j *safeCookieJar) format() string {
	if j == nil || len(j.order) == 0 {
		return ""
	}
	parts := make([]string, 0, len(j.order))
	for _, k := range j.order {
		if v := j.values[k]; v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, "; ")
}

type scopeCookieBucket struct {
	anonJar          *safeCookieJar
	businessJar      *safeCookieJar // explicit per-request or env credentials (never flattened from SessionStore)
	usesSessionStore bool           // true when active business credentials for this scope come from SessionStore
	credJar          *safeCookieJar
}

type scopedCookieStore struct {
	sessionStore *SessionStore
	buckets      map[string]*scopeCookieBucket
}

func newScopedCookieStore(req *registry.ParseRequest, initialRawURL, resolvedTargetURL string, anonShortCookies map[string]string, sessionStore *SessionStore) *scopedCookieStore {
	store := &scopedCookieStore{
		sessionStore: sessionStore,
		buckets: map[string]*scopeCookieBucket{
			scopeXiaohongshu: {
				anonJar:     newSafeCookieJar(),
				businessJar: newSafeCookieJar(),
				credJar:     newSafeCookieJar(),
			},
			scopeRedNote: {
				anonJar:     newSafeCookieJar(),
				businessJar: newSafeCookieJar(),
				credJar:     newSafeCookieJar(),
			},
		},
	}

	// Anonymous cookies from short-link expansion attach ONLY to the destination TLD bucket.
	targetScope := shareurl.CredentialScope("xiaohongshu", resolvedTargetURL)
	if targetScope != "" {
		if b := store.buckets[targetScope]; b != nil {
			b.anonJar.mergeMap(anonShortCookies)
		}
	}

	// Resolve TLD-isolated business credentials with unified priority:
	// - xiaohongshu.com: req.Cookie (when not targeting rednote) > SessionStore(xiaohongshu.com) > XIAOHONGSHU_COOKIE
	// - rednote.com:     rednote_cookie param > req.Cookie (when targeting rednote) > SessionStore(rednote.com) > REDNOTE_COOKIE
	// - XIAOHONGSHU_COOKIE NEVER enters rednote.com; REDNOTE_COOKIE / rednote_cookie NEVER enters xiaohongshu.com.
	reqCookie := ""
	rednoteParamCookie := ""
	if req != nil {
		reqCookie = strings.TrimSpace(req.Cookie)
		if reqCookie == "" {
			reqCookie = strings.TrimSpace(req.Param("cookie", ""))
		}
		rednoteParamCookie = strings.TrimSpace(req.Param("rednote_cookie", ""))
	}

	initialIsRedNote := false
	if parsedInit, err := shareurl.ParseForPlatform(initialRawURL, "xiaohongshu"); err == nil && parsedInit != nil {
		if shareurl.CredentialScope("xiaohongshu", parsedInit.URL) == scopeRedNote {
			initialIsRedNote = true
		}
	}

	// 1. xiaohongshu.com scope
	xhsExplicit := ""
	if !initialIsRedNote && reqCookie != "" {
		xhsExplicit = reqCookie
	}
	if jar := parseSafeCookies(xhsExplicit); !jar.isEmpty() {
		store.buckets[scopeXiaohongshu].businessJar = jar
	} else if sessionStore != nil && sessionStore.CookieHeaderForScope(scopeXiaohongshu) != "" {
		store.buckets[scopeXiaohongshu].usesSessionStore = true
	} else if envJar := parseSafeCookies(strings.TrimSpace(os.Getenv("XIAOHONGSHU_COOKIE"))); !envJar.isEmpty() {
		store.buckets[scopeXiaohongshu].businessJar = envJar
	}

	// 2. rednote.com scope (`rednote_cookie` > `req.Cookie` when targeting rednote > `SessionStore` > `REDNOTE_COOKIE`)
	rnExplicit := rednoteParamCookie
	if rnExplicit == "" && initialIsRedNote && reqCookie != "" {
		rnExplicit = reqCookie
	}
	if jar := parseSafeCookies(rnExplicit); !jar.isEmpty() {
		store.buckets[scopeRedNote].businessJar = jar
	} else if sessionStore != nil && sessionStore.CookieHeaderForScope(scopeRedNote) != "" {
		store.buckets[scopeRedNote].usesSessionStore = true
	} else if envJar := parseSafeCookies(strings.TrimSpace(os.Getenv("REDNOTE_COOKIE"))); !envJar.isEmpty() {
		store.buckets[scopeRedNote].businessJar = envJar
	}

	return store
}

func (s *scopedCookieStore) hasBusinessCookie(scope string) bool {
	if s == nil {
		return false
	}
	b := s.buckets[scope]
	if b == nil {
		return false
	}
	if !b.businessJar.isEmpty() {
		return true
	}
	if b.usesSessionStore && s.sessionStore != nil {
		return s.sessionStore.CookieHeaderForScope(scope) != ""
	}
	return false
}

// headerForURL computes the outbound Cookie header dynamically on EVERY redirect hop:
//   - Returns "" for short links, non-HTTPS URLs, and untrusted hosts;
//   - Merges `anonJar -> (businessJar or RFC 6265 SessionStore cookies for reqURL) -> credJar` within
//     the exact TLD bucket so anonymous first-hop cookies never overwrite paired `a1`/`web_session`
//     business credentials and credentials never cross TLDs.
func (s *scopedCookieStore) headerForURL(reqURL string) (cookieHeader string, scope string) {
	if s == nil {
		return "", ""
	}
	scope = shareurl.CredentialScope("xiaohongshu", reqURL)
	if scope == "" {
		return "", ""
	}
	b := s.buckets[scope]
	if b == nil {
		return "", scope
	}
	bizJar := b.businessJar
	if b.usesSessionStore && s.sessionStore != nil {
		if hdr := s.sessionStore.CookieHeaderForURL(scope, reqURL); hdr != "" {
			bizJar = parseSafeCookies(hdr)
		}
	}
	merged := newSafeCookieJar()
	for _, jar := range []*safeCookieJar{b.anonJar, bizJar, b.credJar} {
		if jar == nil {
			continue
		}
		for _, k := range jar.order {
			merged.setSafe(k, jar.values[k])
		}
	}
	return merged.format(), scope
}

func (s *scopedCookieStore) recordResponseCookies(scope string, cookies []*http.Cookie) {
	if s == nil || scope == "" || len(cookies) == 0 {
		return
	}
	b := s.buckets[scope]
	if b == nil {
		return
	}
	for _, c := range cookies {
		if c != nil {
			b.credJar.setSafe(c.Name, c.Value)
		}
	}
}

// --- Risk-Control & Login-Gate Aware HTML Fetcher ---

type gateKind int

const (
	gateNone gateKind = iota
	gateLogin
	gateCaptcha
)

type fetchOutcome struct {
	body            []byte
	finalURL        string
	status          int
	gate            gateKind
	usedBusinessCok bool
}

func classifyGatePath(path string, q url.Values) (isGate bool, kind gateKind) {
	lower := strings.ToLower(strings.TrimSpace(path))
	switch {
	case strings.HasPrefix(lower, "/website-login/captcha") ||
		strings.HasPrefix(lower, "/web-login/captcha") ||
		strings.Contains(lower, "/captcha"):
		return true, gateCaptcha
	case lower == "/login" ||
		strings.HasPrefix(lower, "/login/") ||
		strings.HasPrefix(lower, "/web-login") ||
		strings.HasPrefix(lower, "/website-login"):
		return true, gateLogin
	case strings.HasPrefix(lower, "/404/sec_") || lower == "/404":
		if q != nil {
			switch strings.TrimSpace(q.Get("error_code")) {
			case "300012", "300014", "300031":
				return true, gateCaptcha
			}
		}
	}
	return false, gateNone
}

func isCaptchaHTMLShell(html string) bool {
	if strings.Contains(html, "__INITIAL_STATE__") && strings.Contains(html, `"noteId"`) {
		return false
	}
	lower := strings.ToLower(html)
	return strings.Contains(lower, "/website-login/captcha") ||
		(strings.Contains(lower, "verifyuuid") && strings.Contains(lower, "verifytype"))
}

func hasForbiddenLocationBytes(s string) bool {
	if len(s) > shareurl.MaxURLLength {
		return true
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f || s[i] == '\\' {
			return true
		}
	}
	return false
}

// fetchHTML fetches a Xiaohongshu / RedNote page using manually controlled DoNoRedirect hops (up to 3 hops).
// Every hop re-validates platform domain membership, dynamically scopes cookies by TLD, and stops cleanly
// without hitting `/login` or `/website-login/captcha` while surfacing explicit gate telemetry.
func (p *Parser) fetchHTML(ctx context.Context, targetURL, userAgent string, cookieStore *scopedCookieStore) (fetchOutcome, error) {
	var out fetchOutcome
	parsed, err := shareurl.ParseForPlatform(targetURL, "xiaohongshu")
	if err != nil {
		return out, err
	}

	const maxFetchRedirects = 3
	current := parsed.RequestURL()
	out.finalURL = current
	seen := map[string]struct{}{current: {}}

	for hop := 0; hop <= maxFetchRedirects; hop++ {
		parsedCur, valErr := shareurl.ParseForPlatform(current, "xiaohongshu")
		if valErr != nil {
			return out, valErr
		}
		reqURL := parsedCur.RequestURL()
		out.finalURL = reqURL

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if reqErr != nil {
			return out, reqErr
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/webp,image/apng,*/*;q=0.8")
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")

		cookieHdr, scope := cookieStore.headerForURL(reqURL)
		if cookieHdr != "" {
			req.Header.Set("Cookie", cookieHdr)
		}
		if cookieStore.hasBusinessCookie(scope) {
			out.usedBusinessCok = true
		}

		resp, doErr := p.client.DoNoRedirect(req)
		if doErr != nil {
			return out, doErr
		}
		out.status = resp.StatusCode
		cookieStore.recordResponseCookies(scope, resp.Cookies())

		if resp.StatusCode == 461 || resp.StatusCode == 471 || resp.StatusCode == http.StatusTooManyRequests {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			out.gate = gateCaptcha
			return out, nil
		}

		if httpx.IsRedirectStatus(resp.StatusCode) {
			locs := resp.Header.Values("Location")
			if len(locs) > 1 {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				return out, httpx.ErrMultipleLocations
			}
			if len(locs) == 1 {
				loc := strings.Trim(locs[0], " \t")
				if loc != "" {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()

					if hop == maxFetchRedirects {
						return out, httpx.ErrTooManyRedirects
					}
					if hasForbiddenLocationBytes(loc) {
						return out, shareurl.ErrInvalidURL
					}
					nextURL, parseErr := req.URL.Parse(loc)
					if parseErr != nil || nextURL == nil {
						return out, shareurl.ErrInvalidURL
					}
					nextParsed, nextErr := shareurl.ParseForPlatform(nextURL.String(), "xiaohongshu")
					if nextErr != nil {
						return out, nextErr
					}
					if isGate, kind := classifyGatePath(nextParsed.Parsed.Path, nextParsed.Parsed.Query()); isGate {
						out.gate = kind
						return out, nil
					}
					nextReqURL := nextParsed.RequestURL()
					if _, visited := seen[nextReqURL]; visited {
						return out, shareurl.ErrRedirectLoop
					}
					seen[nextReqURL] = struct{}{}
					current = nextReqURL
					continue
				}
			}
		}

		body, readErr := httpx.ReadResponseBody(resp, p.client.MaxBodyBytes())
		if readErr != nil {
			return out, readErr
		}
		out.body = body
		if isCaptchaHTMLShell(string(body)) {
			out.gate = gateCaptcha
		}
		return out, nil
	}

	return out, httpx.ErrTooManyRedirects
}
