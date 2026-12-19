// Package registry provides the unified platform Parser interface, ParseRequest/ParseResult models,
// and an in-process platform dispatcher that replaces sv.php's HTTP self-loopback forwarding.
package registry

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

// ParseRequest encapsulates normalized input parameters for any platform parser.
type ParseRequest struct {
	// URL is the clean HTTP(S) URL extracted from user input (may be empty if querying solely by ID).
	URL string
	// RawText is the original raw text / share copywriting submitted by the caller.
	RawText string
	// Quality is an optional requested video/audio quality or level (e.g. "original", "1080p", "exhigh", "lossless").
	Quality string
	// Page is an optional 1-based episode/part index (e.g. Bilibili ?p=2).
	Page int
	// Count is an optional item count for batch endpoints (e.g. Douyin homepage ?count=18).
	Count int
	// ID is an optional explicit work, user, or song identifier (e.g. ?id=, ?ids=, ?bvid=, ?aweme_id=).
	ID string
	// Cookie is an optional per-request Cookie string from header/query/body (parsers fall back to env vars when empty).
	Cookie string
	// Mode is an optional sub-mode hint for multi-endpoint parsers (e.g. "duihua" vs "video" for Doubao).
	Mode string
	// Params holds all additional raw query/form/JSON string parameters (e.g. "level", "type", "max_cursor").
	Params map[string]string
}

// Param retrieves an extra parameter by key (case-insensitive, trimmed), returning fallback if absent or blank.
func (r *ParseRequest) Param(key, fallback string) string {
	if r == nil || len(r.Params) == 0 {
		return fallback
	}
	if v, ok := r.Params[key]; ok {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	if lower := strings.ToLower(key); lower != key {
		if v, ok := r.Params[lower]; ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return fallback
}

// ParseResult wraps either a standard 3.0 *contract.MediaData object or an extended data payload
// (such as homepage batch items or conversation multi-media extraction).
type ParseResult struct {
	// Msg overrides the default success message ("解析成功") when non-empty.
	Msg string
	// Media holds the standard 16-field 3.0 media object for single-work parsers.
	Media *contract.MediaData
	// CustomData holds extended data payloads for batch/special endpoints when Media is nil.
	CustomData any
	// ExtraFields optionally adds top-level fields alongside code/msg/data for legacy compatibility routes.
	ExtraFields map[string]any
}

// NewMediaResult creates a standard 3.0 ParseResult from a *contract.MediaData.
func NewMediaResult(media *contract.MediaData) *ParseResult {
	return &ParseResult{
		Msg:   "解析成功",
		Media: media,
	}
}

// NewCustomResult creates an extended ParseResult whose `data` payload is customData.
func NewCustomResult(customData any, msg string) *ParseResult {
	if strings.TrimSpace(msg) == "" {
		msg = "解析成功"
	}
	return &ParseResult{
		Msg:        msg,
		CustomData: customData,
	}
}

// ToResponse converts ParseResult into a contract.Response envelope.
func (r *ParseResult) ToResponse() contract.Response {
	if r == nil {
		return contract.Fail(contract.CodeNotFound, "未找到有效内容")
	}
	if r.Media != nil {
		return contract.OKWithExtra(r.Media, r.Msg, r.ExtraFields)
	}
	if r.CustomData != nil {
		return contract.OKWithExtra(r.CustomData, r.Msg, r.ExtraFields)
	}
	return contract.Fail(contract.CodeNotFound, "未找到有效内容")
}

// PlatformInfo describes a registered platform parser for routing and `/api/v1/platforms` discovery.
type PlatformInfo struct {
	// Name is the canonical lowercase platform identifier (e.g. "douyin", "kuaishou", "xiaohongshu", "bilibili",
	// "weibo", "toutiao", "pipixia", "pipigx", "zuiyou", "netease", "douyinhome", "doubao", "jimeng").
	Name string `json:"name"`
	// Label is the human-readable Chinese display name (e.g. "抖音", "网易云音乐").
	Label string `json:"label"`
	// Domains lists domain or host+path keywords used for automatic URL platform detection.
	Domains []string `json:"domains"`
	// LegacyPaths lists compatible legacy PHP/Python paths mounted for this platform.
	LegacyPaths []string `json:"legacy_paths,omitempty"`
	// RequiresCookie indicates whether login Cookie is required for normal operation.
	RequiresCookie bool `json:"requires_cookie"`
	// SupportedTypes lists supported 3.0 media types (e.g. ["video", "image", "live"]) or ["batch"].
	SupportedTypes []string `json:"supported_types,omitempty"`
}

// Parser is the unified platform parsing interface implemented by all 13 platform packages.
type Parser interface {
	Info() PlatformInfo
	Parse(ctx context.Context, req *ParseRequest) (*ParseResult, error)
}

// Matcher is an optional interface a Parser may implement for fine-grained URL matching
// (e.g. matching douyin.com/user/... for douyinhome before generic douyin.com).
type Matcher interface {
	Match(extractedURL string) bool
}

// Registry manages in-process platform parsers, aliases, and URL auto-detection.
type Registry struct {
	mu      sync.RWMutex
	order   []string
	parsers map[string]Parser
	aliases map[string]string
}

// New creates an empty Registry.
func New() *Registry {
	return &Registry{
		parsers: make(map[string]Parser),
		aliases: make(map[string]string),
	}
}

// Register adds a Parser to the registry. Registration order determines URL detection priority.
func (reg *Registry) Register(p Parser) error {
	if p == nil {
		return fmt.Errorf("registry: nil parser")
	}
	info := p.Info()
	name := normalizeKey(info.Name)
	if name == "" {
		return fmt.Errorf("registry: parser name cannot be empty")
	}

	reg.mu.Lock()
	defer reg.mu.Unlock()

	if _, exists := reg.parsers[name]; exists {
		return fmt.Errorf("registry: duplicate parser %q", name)
	}
	reg.parsers[name] = p
	reg.order = append(reg.order, name)
	return nil
}

// MustRegister registers one or more Parsers and panics on invalid or duplicate names.
func (reg *Registry) MustRegister(parsers ...Parser) {
	for _, p := range parsers {
		if err := reg.Register(p); err != nil {
			panic(err)
		}
	}
}

// RegisterAlias maps an alternate platform name (e.g. "xhs", "wyy", "ppxia") to a canonical registered platform.
func (reg *Registry) RegisterAlias(alias, canonical string) {
	a := normalizeKey(alias)
	c := normalizeKey(canonical)
	if a == "" || c == "" || a == c {
		return
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	reg.aliases[a] = c
}

// Get looks up a Parser by canonical name or registered alias.
func (reg *Registry) Get(name string) (Parser, bool) {
	p, _, ok := reg.lookup(name)
	return p, ok
}

func (reg *Registry) lookup(name string) (Parser, string, bool) {
	key := normalizeKey(name)
	if key == "" {
		return nil, "", false
	}
	reg.mu.RLock()
	defer reg.mu.RUnlock()

	if p, ok := reg.parsers[key]; ok {
		return p, key, true
	}
	if target, ok := reg.aliases[key]; ok {
		p, found := reg.parsers[target]
		return p, target, found
	}
	return nil, "", false
}

// List returns metadata for all registered parsers in registration order.
func (reg *Registry) List() []PlatformInfo {
	reg.mu.RLock()
	defer reg.mu.RUnlock()

	out := make([]PlatformInfo, 0, len(reg.order))
	for _, name := range reg.order {
		info := reg.parsers[name].Info()
		info.Name = name
		info.Domains = append([]string(nil), info.Domains...)
		info.LegacyPaths = append([]string(nil), info.LegacyPaths...)
		info.SupportedTypes = append([]string(nil), info.SupportedTypes...)
		out = append(out, info)
	}
	return out
}

// Detect extracts the first HTTP(S) URL from input and matches it against registered parsers.
// Built-in platforms match strictly via shareurl's exact host allowlist (never bare keyword substrings
// or media CDNs); custom non-built-in parsers support custom Matcher and exact multi-label domains.
func (reg *Registry) Detect(input string) (Parser, string, bool) {
	extracted, ok := httpx.ExtractURL(input)
	if !ok {
		return nil, "", false
	}
	parsed, err := url.Parse(extracted)
	if err != nil || parsed.Hostname() == "" {
		return nil, extracted, false
	}
	host := strings.ToLower(parsed.Hostname())
	path := strings.ToLower(parsed.EscapedPath())

	reg.mu.RLock()
	defer reg.mu.RUnlock()

	// Pass 1: Built-in platforms strictly use shareurl's authoritative allowlist + optional Matcher.
	if platName, matched := shareurl.MatchPlatform(extracted); matched {
		if p, exists := reg.parsers[platName]; exists {
			if m, hasMatcher := p.(Matcher); !hasMatcher || m.Match(extracted) {
				return p, extracted, true
			}
		}
		for _, name := range reg.order {
			if name == platName || !shareurl.HasPlatform(name) {
				continue
			}
			if _, parseErr := shareurl.ParseForPlatform(extracted, name); parseErr != nil {
				continue
			}
			p := reg.parsers[name]
			if m, hasMatcher := p.(Matcher); !hasMatcher || m.Match(extracted) {
				return p, extracted, true
			}
		}
	}

	// Pass 2a: Custom non-built-in parsers (e.g. unit-test stubs) with Matcher or exact host+path patterns.
	for _, name := range reg.order {
		if shareurl.HasPlatform(name) {
			continue
		}
		p := reg.parsers[name]
		if m, hasMatcher := p.(Matcher); hasMatcher {
			if m.Match(extracted) {
				return p, extracted, true
			}
			continue
		}
		for _, dom := range p.Info().Domains {
			if matchHostPathPattern(host, path, dom) {
				return p, extracted, true
			}
		}
	}

	// Pass 2b: Custom non-built-in parsers with exact multi-label host patterns (bare keywords rejected).
	for _, name := range reg.order {
		if shareurl.HasPlatform(name) {
			continue
		}
		p := reg.parsers[name]
		if _, hasMatcher := p.(Matcher); hasMatcher {
			continue
		}
		for _, dom := range p.Info().Domains {
			d := strings.ToLower(strings.TrimSpace(dom))
			if d == "" || strings.Contains(d, "/") {
				continue
			}
			if matchHostPattern(host, d) {
				return p, extracted, true
			}
		}
	}

	return nil, extracted, false
}

func matchHostPathPattern(host, path, pattern string) bool {
	d := strings.ToLower(strings.TrimSpace(pattern))
	slash := strings.IndexByte(d, '/')
	if slash <= 0 {
		return false
	}
	patHost := d[:slash]
	patPath := d[slash:]
	if !matchHostPattern(host, patHost) {
		return false
	}
	return strings.HasPrefix(path, patPath)
}

func matchHostPattern(host, pattern string) bool {
	pattern = strings.ToLower(strings.Trim(strings.TrimSpace(pattern), "."))
	if pattern == "" || !strings.Contains(pattern, ".") {
		return false
	}
	return host == pattern
}

// ParseAuto automatically detects the target platform from req.URL or req.RawText and dispatches in-process.
func (reg *Registry) ParseAuto(ctx context.Context, req *ParseRequest) (*ParseResult, error) {
	if req == nil {
		return nil, contract.ErrBadRequest("请输入有效的链接")
	}
	input := req.URL
	if strings.TrimSpace(input) == "" {
		input = req.RawText
	}
	if strings.TrimSpace(input) == "" {
		return nil, contract.ErrBadRequest("请输入有效的链接")
	}

	p, extracted, ok := reg.Detect(input)
	if extracted == "" {
		return nil, contract.ErrBadRequest("请输入有效的链接")
	}
	if !ok || p == nil {
		return nil, contract.ErrBadRequest("不支持您输入的链接平台")
	}

	cp := cloneRequest(req)
	cp.URL = extracted
	if cp.RawText == "" {
		cp.RawText = input
	}
	return invokeParser(ctx, p, cp)
}

// ParsePlatform dispatches directly to the named platform parser in-process.
// For built-in platforms, any provided URL is strictly pre-validated against shareurl
// before invoking the parser so invalid or foreign domains fail fast with zero network calls.
func (reg *Registry) ParsePlatform(ctx context.Context, platform string, req *ParseRequest) (*ParseResult, error) {
	p, canonicalName, ok := reg.lookup(platform)
	if !ok || p == nil {
		return nil, contract.ErrBadRequest("不支持的解析平台: " + strings.TrimSpace(platform))
	}
	if req == nil {
		return nil, contract.ErrBadRequest("请求参数不能为空")
	}

	cp := cloneRequest(req)
	if cp.RawText == "" && cp.URL != "" {
		cp.RawText = cp.URL
	}
	if cp.URL != "" {
		if extracted, found := httpx.ExtractURL(cp.URL); found {
			cp.URL = extracted
		} else if !strings.HasPrefix(strings.ToLower(cp.URL), "http") && cp.ID == "" {
			// Some callers pass a bare ID (e.g. BV number or song ID) in the `url` parameter.
			// Keep RawText intact and clear URL only if it's not an HTTP(S) URL.
			cp.URL = ""
		}
	} else if cp.RawText != "" {
		if extracted, found := httpx.ExtractURL(cp.RawText); found {
			cp.URL = extracted
		}
	}

	if cp.URL != "" && shareurl.HasPlatform(canonicalName) {
		if _, err := shareurl.ParseForPlatform(cp.URL, canonicalName); err != nil {
			return nil, contract.ErrBadRequest("不支持的平台链接或域名")
		}
	}

	return invokeParser(ctx, p, cp)
}

func invokeParser(ctx context.Context, p Parser, req *ParseRequest) (*ParseResult, error) {
	res, err := p.Parse(ctx, req)
	if err != nil {
		return nil, err
	}
	if res == nil || (res.Media == nil && res.CustomData == nil) {
		return nil, contract.ErrNotFound("未找到有效内容")
	}
	return res, nil
}

func cloneRequest(req *ParseRequest) *ParseRequest {
	cp := *req
	if len(req.Params) > 0 {
		cp.Params = make(map[string]string, len(req.Params))
		for k, v := range req.Params {
			cp.Params[k] = v
		}
	}
	return &cp
}

func normalizeKey(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
