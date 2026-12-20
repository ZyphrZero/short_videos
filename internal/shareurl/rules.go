// Package shareurl provides the single authoritative platform domain allowlist,
// URL pre-validation/normalization, credential host boundary checks, and
// controlled same-platform short-link expansion for all 13 supported platforms.
package shareurl

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

// MaxURLLength caps raw share URLs and redirect Location headers to prevent abuse.
const MaxURLLength = 8192

// Sentinel errors returned by share URL validation and normalization.
var (
	ErrInvalidURL       = errors.New("shareurl: invalid URL")
	ErrUnsupportedHost  = errors.New("shareurl: unsupported host")
	ErrPlatformMismatch = errors.New("shareurl: URL does not belong to target platform")
	ErrInvalidShortPath = errors.New("shareurl: invalid short-link path")
)

var (
	// shortPathRe permits only clean alphanumeric/hyphen/underscore path segments on short links.
	shortPathRe = regexp.MustCompile(`^/[A-Za-z0-9_-]+(?:/[A-Za-z0-9_-]+)*/?$`)

	// Kuaishou rotating mobile share subdomains (e.g. m.chenzhongtech.com, c.m.chenzhongtech.com)
	// are accepted ONLY when the path is a clean /fw/photo/<id> share page.
	kuaishouRotatingHostRe = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)?m\.chenzhongtech\.com$`)
	kuaishouPhotoPathRe    = regexp.MustCompile(`^/fw/photo/[A-Za-z0-9_-]+/?$`)

	// Douyin homepage auto-detection patterns (matching internal/platforms/douyinhome).
	douyinUserPathRe = regexp.MustCompile(`/user/(self|[A-Za-z0-9_-]{6,256})(?:[/?#]|$)`)
	douyinSecUIDRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{6,256}$`)
)

// ParsedURL represents a validated, normalized HTTPS platform share URL.
type ParsedURL struct {
	// Platform is the canonical lowercase platform identifier.
	Platform string
	// Raw is the original unnormalized URL passed by the caller.
	Raw string
	// URL is the canonical HTTPS URL preserving query string and #fragment.
	URL string
	// Host is the canonical lowercase hostname after any platform host normalization.
	Host string
	// IsShort reports whether the URL is a platform short link that requires expansion.
	IsShort bool
	// Parsed holds the normalized *url.URL (Scheme="https", Host=Host, Fragment preserved).
	Parsed *url.URL
}

// RequestURL returns the normalized HTTPS URL with #fragment stripped,
// suitable for outbound HTTP requests and redirect loop deduplication.
func (p *ParsedURL) RequestURL() string {
	if p == nil || p.Parsed == nil {
		return ""
	}
	cp := *p.Parsed
	cp.Fragment = ""
	cp.RawFragment = ""
	return cp.String()
}

type platformRule struct {
	name                  string
	hosts                 []string
	shortHosts            []string
	shortPathPrefixes     []string
	credentialHosts       []string
	defaultScope          string
	extraCredentialScopes map[string]string
	normalizeHost         func(host, path, escapedPath string) string
	matchAuto             func(u *url.URL, host string, isShort bool) bool

	hostSet            map[string]struct{}
	shortHostSet       map[string]struct{}
	credentialHostSet  map[string]struct{}
	credentialScopeMap map[string]string
	allHosts           []string
}

var (
	platformRules     []*platformRule
	platformByName    map[string]*platformRule
	allKnownBareHosts map[string]struct{}
)

func init() {
	douyinMainHosts := []string{
		"douyin.com", "www.douyin.com", "m.douyin.com",
		"iesdouyin.com", "www.iesdouyin.com", "m.iesdouyin.com",
	}

	rawRules := []*platformRule{
		{
			// Registered before douyin so MatchPlatform routes pure user profile URLs to douyinhome.
			name:            "douyinhome",
			hosts:           append([]string(nil), douyinMainHosts...),
			shortHosts:      []string{"v.douyin.com"},
			credentialHosts: append([]string(nil), douyinMainHosts...),
			matchAuto: func(u *url.URL, _ string, isShort bool) bool {
				if isShort || u == nil {
					return false
				}
				q := u.Query()
				if q.Get("modal_id") != "" || q.Get("aweme_id") != "" || q.Get("vid") != "" {
					return false
				}
				if douyinUserPathRe.MatchString(u.Path) {
					return true
				}
				return douyinSecUIDRe.MatchString(strings.TrimSpace(q.Get("sec_uid"))) ||
					douyinSecUIDRe.MatchString(strings.TrimSpace(q.Get("sec_user_id")))
			},
		},
		{
			name: "douyin",
			hosts: []string{
				"douyin.com", "www.douyin.com", "m.douyin.com",
				"iesdouyin.com", "www.iesdouyin.com", "m.iesdouyin.com",
				"qingtao.douyin.com",
			},
			shortHosts:      []string{"v.douyin.com"},
			credentialHosts: append([]string(nil), douyinMainHosts...),
		},
		{
			name: "kuaishou",
			hosts: []string{
				"kuaishou.com", "www.kuaishou.com", "m.kuaishou.com",
				"v.m.chenzhongtech.com",
				"kwai.com", "www.kwai.com", "m.kwai.com",
				"gifshow.com", "www.gifshow.com",
			},
			shortHosts:        []string{"v.kuaishou.com"},
			shortPathPrefixes: []string{"/f/"},
			// Strictly limited to primary Kuaishou web domains; excludes v.m.chenzhongtech.com and short hosts.
			credentialHosts: []string{"kuaishou.com", "www.kuaishou.com", "m.kuaishou.com"},
			normalizeHost: func(host, path, escapedPath string) string {
				if kuaishouRotatingHostRe.MatchString(host) &&
					kuaishouPhotoPathRe.MatchString(path) &&
					kuaishouPhotoPathRe.MatchString(escapedPath) {
					return "v.m.chenzhongtech.com"
				}
				return ""
			},
		},
		{
			name: "xiaohongshu",
			hosts: []string{
				"xiaohongshu.com", "www.xiaohongshu.com", "m.xiaohongshu.com",
				"rednote.com", "www.rednote.com", "m.rednote.com",
			},
			shortHosts: []string{"xhslink.com", "www.xhslink.com", "xhslink.cn", "www.xhslink.cn", "xhs.com"},
			// Default credentialHosts strictly limited to xiaohongshu.com TLD so XIAOHONGSHU_COOKIE never leaks to rednote.com or short hosts.
			credentialHosts: []string{"xiaohongshu.com", "www.xiaohongshu.com", "m.xiaohongshu.com"},
			defaultScope:    "xiaohongshu.com",
			extraCredentialScopes: map[string]string{
				"rednote.com":     "rednote.com",
				"www.rednote.com": "rednote.com",
				"m.rednote.com":   "rednote.com",
			},
			normalizeHost: func(host, _, _ string) string {
				if host == "xhs.com" {
					return "xhslink.com"
				}
				return ""
			},
		},
		{
			name:            "bilibili",
			hosts:           []string{"bilibili.com", "www.bilibili.com", "m.bilibili.com"},
			shortHosts:      []string{"b23.tv", "bili2233.cn", "bili.im"},
			credentialHosts: []string{"bilibili.com", "www.bilibili.com", "m.bilibili.com", "api.bilibili.com"},
		},
		{
			name:            "weibo",
			hosts:           []string{"weibo.com", "www.weibo.com", "video.weibo.com", "m.weibo.cn", "weibo.cn", "www.weibo.cn"},
			shortHosts:      []string{"t.cn"},
			credentialHosts: []string{"weibo.com", "www.weibo.com", "video.weibo.com", "m.weibo.cn", "weibo.cn", "www.weibo.cn"},
		},
		{
			name: "toutiao",
			hosts: []string{
				"toutiao.com", "www.toutiao.com", "m.toutiao.com",
				"ixigua.com", "www.ixigua.com", "m.ixigua.com",
				"365yg.com", "www.365yg.com",
			},
			shortHosts:        []string{"adshare.toutiao.com"},
			shortPathPrefixes: []string{"/is/"},
			credentialHosts:   []string{"toutiao.com", "www.toutiao.com", "m.toutiao.com"},
		},
		{
			name: "pipixia",
			hosts: []string{
				"pipix.com", "www.pipix.com", "h5.pipix.com",
				"pipixia.com", "www.pipixia.com", "h5.pipixia.com",
			},
			shortPathPrefixes: []string{"/s/"},
			credentialHosts: []string{
				"pipix.com", "www.pipix.com", "h5.pipix.com",
				"pipixia.com", "www.pipixia.com", "h5.pipixia.com",
			},
		},
		{
			name: "pipigx",
			hosts: []string{
				"h5.ippzone.com", "share.ippzone.com", "ippzone.com",
				"h5.pipigx.com", "www.pipigx.com", "pipigx.com",
			},
			shortPathPrefixes: []string{"/s/"},
			credentialHosts: []string{
				"h5.ippzone.com", "share.ippzone.com", "ippzone.com",
				"h5.pipigx.com", "www.pipigx.com", "pipigx.com",
			},
		},
		{
			name: "zuiyou",
			hosts: []string{
				"izuiyou.com", "www.izuiyou.com", "h5.izuiyou.com", "share.izuiyou.com",
				"share.xiaochuankeji.cn",
			},
			shortHosts:        []string{"s.izuiyou.com"},
			shortPathPrefixes: []string{"/s/"},
			credentialHosts: []string{
				"izuiyou.com", "www.izuiyou.com", "h5.izuiyou.com", "share.izuiyou.com",
				"share.xiaochuankeji.cn",
			},
		},
		{
			name:            "netease",
			hosts:           []string{"music.163.com", "y.music.163.com"},
			shortHosts:      []string{"163cn.tv"},
			credentialHosts: []string{"music.163.com", "y.music.163.com", "interface3.music.163.com"},
		},
		{
			name:              "doubao",
			hosts:             []string{"doubao.com", "www.doubao.com", "m.doubao.com"},
			shortPathPrefixes: []string{"/s/"},
			credentialHosts:   []string{"doubao.com", "www.doubao.com", "m.doubao.com", "api-normal.doubao.com"},
		},
		{
			name:              "jimeng",
			hosts:             []string{"jimeng.jianying.com", "jimeng.com", "www.jimeng.com"},
			shortHosts:        []string{"v.jimeng.aiseet.atry.com"},
			shortPathPrefixes: []string{"/s/"},
			credentialHosts:   []string{"jimeng.jianying.com", "jimeng.com", "www.jimeng.com"},
		},
	}

	platformRules = make([]*platformRule, 0, len(rawRules))
	platformByName = make(map[string]*platformRule, len(rawRules))
	allKnownBareHosts = make(map[string]struct{}, 64)

	for _, r := range rawRules {
		r.hostSet = make(map[string]struct{}, len(r.hosts))
		r.shortHostSet = make(map[string]struct{}, len(r.shortHosts))
		r.credentialHostSet = make(map[string]struct{}, len(r.credentialHosts))
		r.credentialScopeMap = make(map[string]string, len(r.credentialHosts)+len(r.extraCredentialScopes))

		defScope := r.defaultScope
		if defScope == "" {
			defScope = r.name
		}

		seenAll := make(map[string]struct{}, len(r.hosts)+len(r.shortHosts))
		for _, h := range r.hosts {
			lh := strings.ToLower(h)
			r.hostSet[lh] = struct{}{}
			allKnownBareHosts[lh] = struct{}{}
			if _, ok := seenAll[lh]; !ok {
				seenAll[lh] = struct{}{}
				r.allHosts = append(r.allHosts, lh)
			}
		}
		for _, h := range r.shortHosts {
			lh := strings.ToLower(h)
			r.shortHostSet[lh] = struct{}{}
			allKnownBareHosts[lh] = struct{}{}
			if _, ok := seenAll[lh]; !ok {
				seenAll[lh] = struct{}{}
				r.allHosts = append(r.allHosts, lh)
			}
		}
		for _, h := range r.credentialHosts {
			lh := strings.ToLower(h)
			r.credentialHostSet[lh] = struct{}{}
			r.credentialScopeMap[lh] = defScope
		}
		for h, scope := range r.extraCredentialScopes {
			lh := strings.ToLower(h)
			if scope != "" {
				r.credentialScopeMap[lh] = scope
			}
		}

		platformRules = append(platformRules, r)
		platformByName[r.name] = r
	}
}

// Parse validates and normalizes rawURL against all 13 platform rules in priority order.
func Parse(rawURL string) (*ParsedURL, error) {
	u, host, _, err := parseAndValidateBaseURL(rawURL)
	if err != nil {
		return nil, err
	}

	for _, rule := range platformRules {
		canonicalHost, isShort, matchedPrefix, ok := matchRuleHost(rule, u, host)
		if !ok {
			continue
		}
		if rule.matchAuto != nil && !rule.matchAuto(u, canonicalHost, isShort) {
			continue
		}
		if isShort {
			if err := validateShortPath(u, matchedPrefix); err != nil {
				return nil, err
			}
		}
		return buildParsedURL(rule.name, rawURL, u, canonicalHost, isShort), nil
	}

	return nil, fmt.Errorf("%w: %q", ErrUnsupportedHost, host)
}

// ParseForPlatform validates and normalizes rawURL strictly against the named platform's rule.
// Unlike Parse/MatchPlatform, douyinhome and douyin can each validate Douyin short/web links independently.
func ParseForPlatform(rawURL, platform string) (*ParsedURL, error) {
	u, host, _, err := parseAndValidateBaseURL(rawURL)
	if err != nil {
		return nil, err
	}

	target := normalizePlatformName(platform)
	rule, exists := platformByName[target]
	if !exists {
		return nil, fmt.Errorf("%w: unknown platform %q", ErrPlatformMismatch, platform)
	}

	canonicalHost, isShort, matchedPrefix, ok := matchRuleHost(rule, u, host)
	if !ok {
		// Distinguish a valid host belonging to a different platform from an unknown/untrusted host.
		for _, other := range platformRules {
			if other.name == rule.name {
				continue
			}
			if _, _, _, otherOK := matchRuleHost(other, u, host); otherOK {
				return nil, fmt.Errorf("%w: host %q belongs to %q, not %q", ErrPlatformMismatch, host, other.name, rule.name)
			}
		}
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedHost, host)
	}

	if isShort {
		if err := validateShortPath(u, matchedPrefix); err != nil {
			return nil, err
		}
	}

	return buildParsedURL(rule.name, rawURL, u, canonicalHost, isShort), nil
}

// MatchPlatform identifies the canonical platform name for rawURL using strict allowlist rules.
func MatchPlatform(rawURL string) (string, bool) {
	p, err := Parse(rawURL)
	if err != nil {
		return "", false
	}
	return p.Platform, true
}

// AllowsCredentials reports whether rawURL is an HTTPS URL whose host is explicitly
// permitted to receive default platform credentials (e.g. Cookie / auth tokens) for platform.
func AllowsCredentials(platform, rawURL string) bool {
	rule, ok := platformByName[normalizePlatformName(platform)]
	if !ok || len(rule.credentialHostSet) == 0 {
		return false
	}
	_, host, scheme, err := parseAndValidateBaseURL(rawURL)
	if err != nil || scheme != "https" {
		return false
	}
	_, allowed := rule.credentialHostSet[host]
	return allowed
}

// IsContentHost reports whether rawURL is a valid HTTPS non-short content URL belonging to platform
// (e.g. both www.xiaohongshu.com and www.rednote.com for "xiaohongshu", excluding short hosts/paths).
func IsContentHost(platform, rawURL string) bool {
	_, _, scheme, err := parseAndValidateBaseURL(rawURL)
	if err != nil || scheme != "https" {
		return false
	}
	parsed, err := ParseForPlatform(rawURL, platform)
	if err != nil || parsed == nil || parsed.IsShort {
		return false
	}
	return true
}

// CredentialScope returns the isolated credential bucket identifier for an HTTPS URL belonging to platform
// (for example, "xiaohongshu.com" vs "rednote.com"), or "" when credentials must not be sent to rawURL.
func CredentialScope(platform, rawURL string) string {
	rule, ok := platformByName[normalizePlatformName(platform)]
	if !ok || len(rule.credentialScopeMap) == 0 {
		return ""
	}
	_, host, scheme, err := parseAndValidateBaseURL(rawURL)
	if err != nil || scheme != "https" {
		return ""
	}
	return rule.credentialScopeMap[host]
}

// ExtractBareURL scans text for the first scheme-less share/short URL matching an exact allowlisted
// platform host (or strictly targetPlatform when non-empty) and returns its normalized HTTPS ParsedURL.
func ExtractBareURL(text, targetPlatform string) (*ParsedURL, bool) {
	all := extractBareURLsInternal(text, targetPlatform, true)
	if len(all) == 0 {
		return nil, false
	}
	return all[0], true
}

// ExtractAllBareURLs scans text for all scheme-less share/short URLs matching exact allowlisted
// platform hosts (or strictly targetPlatform when non-empty), deduplicated by canonical HTTPS URL in order.
// Substrings already covered by an explicit `scheme://...` URI token are never re-extracted as bare URLs.
func ExtractAllBareURLs(text, targetPlatform string) []*ParsedURL {
	return extractBareURLsInternal(text, targetPlatform, false)
}

func extractBareURLsInternal(text, targetPlatform string, firstOnly bool) []*ParsedURL {
	if text == "" {
		return nil
	}
	target := normalizePlatformName(targetPlatform)
	if target != "" && !HasPlatform(target) {
		return nil
	}

	schemeSpans := findExplicitSchemeSpans(text)
	spanIdx := 0

	var out []*ParsedURL
	var seen map[string]struct{}
	n := len(text)

	for i := 0; i < n; i++ {
		for spanIdx < len(schemeSpans) && i >= schemeSpans[spanIdx][1] {
			spanIdx++
		}
		if spanIdx < len(schemeSpans) && i >= schemeSpans[spanIdx][0] && i < schemeSpans[spanIdx][1] {
			i = schemeSpans[spanIdx][1] - 1
			continue
		}

		b := text[i]
		if !isASCIIAlphaNum(b) {
			continue
		}
		if i > 0 && isForbiddenBareLeftBoundary(text[i-1]) {
			continue
		}

		maxEnd := n
		if spanIdx < len(schemeSpans) && schemeSpans[spanIdx][0] < maxEnd {
			maxEnd = schemeSpans[spanIdx][0]
		}
		end := i
		for end < maxEnd && !isBareTokenStopByte(text[end]) {
			end++
		}

		rawToken := text[i:end]
		trimmed := trimTrailingBareURLPunct(rawToken)
		slashIdx := strings.IndexByte(trimmed, '/')
		if slashIdx <= 0 || slashIdx+1 >= len(trimmed) {
			continue
		}

		hostPart := strings.ToLower(trimmed[:slashIdx])
		if colon := strings.IndexByte(hostPart, ':'); colon >= 0 {
			if hostPart[colon+1:] != "443" {
				continue
			}
			hostPart = hostPart[:colon]
		}
		if !strings.Contains(hostPart, ".") {
			continue
		}
		if _, known := allKnownBareHosts[hostPart]; !known && !kuaishouRotatingHostRe.MatchString(hostPart) {
			continue
		}

		var (
			parsed *ParsedURL
			err    error
		)
		fullCandidate := "https://" + trimmed
		if target != "" {
			parsed, err = ParseForPlatform(fullCandidate, target)
		} else {
			parsed, err = Parse(fullCandidate)
		}
		if err != nil || parsed == nil {
			continue
		}

		parsed.Raw = trimmed
		if firstOnly {
			return []*ParsedURL{parsed}
		}
		if seen == nil {
			seen = make(map[string]struct{})
		}
		if _, dup := seen[parsed.URL]; !dup {
			seen[parsed.URL] = struct{}{}
			out = append(out, parsed)
		}
		i = end - 1
	}

	return out
}

func findExplicitSchemeSpans(text string) [][2]int {
	var spans [][2]int
	n := len(text)
	offset := 0
	for offset < n {
		idx := strings.Index(text[offset:], "://")
		if idx < 0 {
			break
		}
		colonPos := offset + idx
		sStart := colonPos
		for sStart > 0 && isSchemeChar(text[sStart-1]) {
			sStart--
		}
		if sStart < colonPos && isASCIIAlpha(text[sStart]) {
			sEnd := colonPos + 3
			for sEnd < n && !isBareTokenStopByte(text[sEnd]) {
				sEnd++
			}
			spans = append(spans, [2]int{sStart, sEnd})
			offset = sEnd
			continue
		}
		offset = colonPos + 3
	}
	return spans
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIAlphaNum(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9')
}

func isSchemeChar(b byte) bool {
	return isASCIIAlphaNum(b) || b == '+' || b == '-' || b == '.'
}

func isForbiddenBareLeftBoundary(prev byte) bool {
	if isASCIIAlphaNum(prev) {
		return true
	}
	switch prev {
	case '-', '_', '.', '/', ':', '@', '\\', '%', '$':
		return true
	default:
		return false
	}
}

func isBareTokenStopByte(b byte) bool {
	return b <= 0x20 || b >= 0x7f || b == '"' || b == '\'' || b == '<' || b == '>' || b == '`' || b == '\\'
}

func trimTrailingBareURLPunct(s string) string {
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

// HasPlatform reports whether platform is one of the built-in canonical platforms
// (ignoring surrounding whitespace and ASCII case).
func HasPlatform(platform string) bool {
	_, ok := platformByName[normalizePlatformName(platform)]
	return ok
}

// PlatformHosts returns a copy of all exact allowlisted share and short-link hosts for platform.
// It returns nil for unknown platforms.
func PlatformHosts(platform string) []string {
	rule, ok := platformByName[normalizePlatformName(platform)]
	if !ok {
		return nil
	}
	out := make([]string, len(rule.allHosts))
	copy(out, rule.allHosts)
	return out
}

func normalizePlatformName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func hasInvalidURLBytes(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b <= 0x20 || b == 0x7f || b == '\\' {
			return true
		}
	}
	return false
}

// parseAndValidateBaseURL enforces pre-flight syntax, length, control-char, backslash,
// userinfo, scheme, and strict scheme-port binding checks.
func parseAndValidateBaseURL(rawURL string) (u *url.URL, host string, scheme string, err error) {
	if rawURL == "" || len(rawURL) > MaxURLLength {
		return nil, "", "", fmt.Errorf("%w: empty or exceeds %d bytes", ErrInvalidURL, MaxURLLength)
	}
	if hasInvalidURLBytes(rawURL) {
		return nil, "", "", fmt.Errorf("%w: contains whitespace, control characters, or backslash", ErrInvalidURL)
	}

	parsed, parseErr := url.Parse(rawURL)
	if parseErr != nil || parsed == nil || parsed.Opaque != "" {
		return nil, "", "", fmt.Errorf("%w: malformed URL", ErrInvalidURL)
	}

	scheme = strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, "", "", fmt.Errorf("%w: unsupported scheme %q", ErrInvalidURL, parsed.Scheme)
	}
	if parsed.User != nil {
		return nil, "", "", fmt.Errorf("%w: userinfo is not allowed", ErrInvalidURL)
	}
	if parsed.Host == "" || strings.ContainsAny(parsed.Host, "[]") {
		return nil, "", "", fmt.Errorf("%w: missing or unsupported host", ErrInvalidURL)
	}

	if strings.Contains(parsed.Host, ":") {
		h, portStr, splitErr := net.SplitHostPort(parsed.Host)
		if splitErr != nil || h == "" || portStr == "" {
			return nil, "", "", fmt.Errorf("%w: invalid host:port", ErrInvalidURL)
		}
		if (scheme == "http" && portStr != "80") || (scheme == "https" && portStr != "443") {
			return nil, "", "", fmt.Errorf("%w: port %q does not match scheme %q", ErrInvalidURL, portStr, scheme)
		}
		host = strings.ToLower(h)
	} else {
		host = strings.ToLower(parsed.Host)
	}

	if host == "" || strings.HasSuffix(host, ".") {
		return nil, "", "", fmt.Errorf("%w: invalid hostname", ErrInvalidURL)
	}
	return parsed, host, scheme, nil
}

func matchRuleHost(rule *platformRule, u *url.URL, host string) (canonicalHost string, isShort bool, matchedPrefix string, ok bool) {
	canonicalHost = host
	if rule.normalizeHost != nil {
		if norm := rule.normalizeHost(host, u.Path, u.EscapedPath()); norm != "" {
			canonicalHost = norm
		}
	}

	if _, isShortHost := rule.shortHostSet[canonicalHost]; isShortHost {
		return canonicalHost, true, "", true
	}
	if _, isMainHost := rule.hostSet[canonicalHost]; isMainHost {
		for _, prefix := range rule.shortPathPrefixes {
			if strings.HasPrefix(u.Path, prefix) {
				return canonicalHost, true, prefix, true
			}
		}
		return canonicalHost, false, "", true
	}
	return "", false, "", false
}

func validateShortPath(u *url.URL, matchedPrefix string) error {
	p := u.Path
	ep := u.EscapedPath()
	if !shortPathRe.MatchString(p) || !shortPathRe.MatchString(ep) {
		return fmt.Errorf("%w: %q", ErrInvalidShortPath, ep)
	}
	if matchedPrefix != "" {
		rest := strings.TrimSuffix(strings.TrimPrefix(p, matchedPrefix), "/")
		if rest == "" {
			return fmt.Errorf("%w: missing short code after %q", ErrInvalidShortPath, matchedPrefix)
		}
	}
	return nil
}

func buildParsedURL(platform, rawURL string, u *url.URL, canonicalHost string, isShort bool) *ParsedURL {
	norm := *u
	norm.Scheme = "https"
	norm.Host = canonicalHost
	return &ParsedURL{
		Platform: platform,
		Raw:      rawURL,
		URL:      norm.String(),
		Host:     canonicalHost,
		IsShort:  isShort,
		Parsed:   &norm,
	}
}
