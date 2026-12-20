package xiaohongshu

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const sessionFileName = "web_session.json"

// AuthUserSummary carries non-sensitive display metadata for the authenticated Xiaohongshu / RedNote Web account.
type AuthUserSummary struct {
	UserID   string `json:"user_id,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	Avatar   string `json:"avatar,omitempty"`
}

// AuthSessionInfo reports non-sensitive authentication status without ever exposing raw Cookie/session tokens.
type AuthSessionInfo struct {
	LoggedIn         bool             `json:"logged_in"`
	PrimaryScope     string           `json:"primary_scope,omitempty"`
	Scopes           []string         `json:"scopes"`
	CookieNames      []string         `json:"cookie_names"`
	User             *AuthUserSummary `json:"user,omitempty"`
	Persisted        bool             `json:"persisted"`
	UpdatedAt        string           `json:"updated_at,omitempty"`
	BrowserAvailable bool             `json:"browser_available"`
}

// persistedSessionRecord is stored on disk with 0600 permissions inside a 0700 restricted config directory.
type persistedSessionRecord struct {
	PrimaryScope string                 `json:"primary_scope"`
	Cookies      map[string][]cdpCookie `json:"cookies"` // keyed by scopeXiaohongshu / scopeRedNote
	User         *AuthUserSummary       `json:"user,omitempty"`
	UpdatedAt    int64                  `json:"updated_at"`
}

// SessionStore manages hot in-memory TLD-isolated Web credentials backed by atomic 0600 file persistence.
type SessionStore struct {
	ioMu        sync.Mutex // serializes disk+memory transactions across Save() and Clear()
	mu          sync.RWMutex
	storagePath string
	record      persistedSessionRecord
	persisted   bool
}

// DefaultSessionDir returns the restricted user-local directory for persisted Xiaohongshu Web sessions
// (never defaulting to the Git workspace).
func DefaultSessionDir() string {
	if envDir := strings.TrimSpace(os.Getenv("XHS_SESSION_DIR")); envDir != "" {
		return envDir
	}
	if cfgDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
		return filepath.Join(cfgDir, "short_videos", "xiaohongshu")
	}
	return filepath.Join(os.TempDir(), "short_videos_sessions", "xiaohongshu")
}

func newSessionStore(dir string) *SessionStore {
	if strings.TrimSpace(dir) == "" {
		dir = DefaultSessionDir()
	}
	st := &SessionStore{
		storagePath: filepath.Join(dir, sessionFileName),
		record: persistedSessionRecord{
			Cookies: make(map[string][]cdpCookie),
		},
	}
	_ = st.loadFromDisk()
	return st
}

func (s *SessionStore) loadFromDisk() error {
	if s == nil || s.storagePath == "" {
		return nil
	}
	s.ioMu.Lock()
	defer s.ioMu.Unlock()

	raw, err := os.ReadFile(s.storagePath)
	if err != nil {
		return err
	}
	var rec persistedSessionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return err
	}
	cleaned := sanitizeScopedCDPCookies(rec.Cookies)
	if !hasAuthCookieInSlice(cleaned[scopeXiaohongshu]) && !hasAuthCookieInSlice(cleaned[scopeRedNote]) {
		return nil
	}
	rec.Cookies = cleaned
	if rec.User != nil && rec.User.Avatar != "" {
		rec.User.Avatar = toHTTPS(rec.User.Avatar)
	}

	s.mu.Lock()
	s.record = rec
	s.persisted = true
	s.mu.Unlock()
	return nil
}

// Save atomically updates the hot in-memory session and writes it to the restricted 0600 disk file.
// It rejects cookie sets that contain no authenticated `web_session` for xiaohongshu.com or rednote.com.
func (s *SessionStore) Save(primaryScope string, rawCookies []cdpCookie, user *AuthUserSummary) error {
	if s == nil {
		return nil
	}
	partitioned := partitionCookiesByTLDScope(rawCookies)
	cleaned := sanitizeScopedCDPCookies(partitioned)
	hasXHS := hasAuthCookieInSlice(cleaned[scopeXiaohongshu])
	hasRN := hasAuthCookieInSlice(cleaned[scopeRedNote])
	if !hasXHS && !hasRN {
		return errors.New("xiaohongshu: refusing to persist unauthenticated cookie set (missing authenticated web_session)")
	}
	switch primaryScope {
	case scopeXiaohongshu:
		if !hasXHS {
			primaryScope = scopeRedNote
		}
	case scopeRedNote:
		if !hasRN {
			primaryScope = scopeXiaohongshu
		}
	default:
		if hasXHS {
			primaryScope = scopeXiaohongshu
		} else {
			primaryScope = scopeRedNote
		}
	}

	var normUser *AuthUserSummary
	if user != nil && (strings.TrimSpace(user.UserID) != "" || strings.TrimSpace(user.Nickname) != "" || strings.TrimSpace(user.Avatar) != "") {
		normUser = &AuthUserSummary{
			UserID:   strings.TrimSpace(user.UserID),
			Nickname: strings.TrimSpace(user.Nickname),
			Avatar:   toHTTPS(user.Avatar),
		}
	}

	s.ioMu.Lock()
	defer s.ioMu.Unlock()

	now := time.Now().Unix()
	rec := persistedSessionRecord{
		PrimaryScope: primaryScope,
		Cookies:      cleaned,
		User:         normUser,
		UpdatedAt:    now,
	}

	var persistErr error
	persistedOK := false
	if s.storagePath != "" {
		if err := writeRestrictedSessionFile(s.storagePath, rec); err != nil {
			persistErr = err
		} else {
			persistedOK = true
		}
	}

	s.mu.Lock()
	s.record = rec
	s.persisted = persistedOK
	s.mu.Unlock()
	return persistErr
}

// Clear wipes both the hot in-memory session and any persisted session file on disk.
func (s *SessionStore) Clear() error {
	if s == nil {
		return nil
	}
	s.ioMu.Lock()
	defer s.ioMu.Unlock()

	s.mu.Lock()
	s.record = persistedSessionRecord{Cookies: make(map[string][]cdpCookie)}
	s.persisted = false
	path := s.storagePath
	s.mu.Unlock()

	if path != "" {
		if err := removeFileWithWindowsRetry(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func defaultOriginURLForScope(scope string) string {
	switch scope {
	case scopeXiaohongshu:
		return "https://www.xiaohongshu.com/"
	case scopeRedNote:
		return "https://www.rednote.com/"
	default:
		return ""
	}
}

func isAllowedCookieHeaderURL(scope, targetURL string) (*url.URL, bool) {
	if scope != scopeXiaohongshu && scope != scopeRedNote {
		return nil, false
	}
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || u == nil || u.Hostname() == "" || u.User != nil {
		return nil, false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, false
	}
	if shareurl.CredentialScope("xiaohongshu", targetURL) == scope {
		return u, true
	}
	host := strings.ToLower(u.Hostname())
	switch scope {
	case scopeXiaohongshu:
		if host == "edith.xiaohongshu.com" {
			return u, true
		}
	case scopeRedNote:
		if host == "edith.rednote.com" || host == "webapi.rednote.com" {
			return u, true
		}
	}
	return nil, false
}

// CookieHeaderForURL formats the sanitized HTTP Cookie header for a specific HTTPS targetURL
// within `scope` (`xiaohongshu.com` or `rednote.com`), following RFC 6265 Domain/Path matching
// and specificity ordering. Returns "" when targetURL is outside the scope or lacks an authenticated `web_session`.
func (s *SessionStore) CookieHeaderForURL(scope, targetURL string) string {
	if s == nil {
		return ""
	}
	u, ok := isAllowedCookieHeaderURL(scope, targetURL)
	if !ok {
		return ""
	}
	reqHost := strings.ToLower(u.Hostname())
	reqPath := u.Path
	if reqPath == "" {
		reqPath = "/"
	}
	isHTTPS := strings.EqualFold(u.Scheme, "https")

	s.mu.RLock()
	list := s.record.Cookies[scope]
	s.mu.RUnlock()

	active := filterNonExpiredScopedCookies(list, scope)
	if !hasAuthCookieInSlice(active) {
		return ""
	}

	type matchedCookie struct {
		cookie    cdpCookie
		pathLen   int
		exactHost bool
		domainLen int
		origIdx   int
	}
	matched := make([]matchedCookie, 0, len(active))
	for i, c := range active {
		if c.Secure && !isHTTPS {
			continue
		}
		if c.Name == "web_session" && !isAuthenticatedWebSessionValue(c.Value) {
			continue
		}
		if !isValidCookieToken(c.Name, c.Value) {
			continue
		}
		domOK, exactHost, domLen := cookieMatchesHost(c.Domain, reqHost)
		if !domOK {
			continue
		}
		cPath := c.Path
		if cPath == "" {
			cPath = "/"
		}
		if !cookieMatchesPath(cPath, reqPath) {
			continue
		}
		matched = append(matched, matchedCookie{
			cookie:    c,
			pathLen:   len(cPath),
			exactHost: exactHost,
			domainLen: domLen,
			origIdx:   i,
		})
	}
	if len(matched) == 0 {
		return ""
	}

	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].pathLen != matched[j].pathLen {
			return matched[i].pathLen > matched[j].pathLen
		}
		if matched[i].exactHost != matched[j].exactHost {
			return matched[i].exactHost
		}
		if matched[i].domainLen != matched[j].domainLen {
			return matched[i].domainLen > matched[j].domainLen
		}
		return matched[i].origIdx < matched[j].origIdx
	})

	seenName := make(map[string]struct{}, len(matched))
	parts := make([]string, 0, len(matched))
	for _, mc := range matched {
		if _, dup := seenName[mc.cookie.Name]; dup {
			continue
		}
		seenName[mc.cookie.Name] = struct{}{}
		parts = append(parts, mc.cookie.Name+"="+mc.cookie.Value)
	}
	return strings.Join(parts, "; ")
}

// CookieHeaderForScope formats the sanitized HTTP Cookie header for the primary Web origin of `scope`
// (`xiaohongshu.com` -> `https://www.xiaohongshu.com/`, `rednote.com` -> `https://www.rednote.com/`),
// returning "" when that scope has no authenticated `web_session`.
func (s *SessionStore) CookieHeaderForScope(scope string) string {
	origin := defaultOriginURLForScope(scope)
	if origin == "" {
		return ""
	}
	return s.CookieHeaderForURL(scope, origin)
}

// CDPCookiesForScope returns a copy of non-expired CDP cookies for injecting into a headless tab of that exact TLD scope,
// preserving HttpOnly/Secure/SameSite/Expires/Domain/Path while skipping `__Host-` domain cookies that CDP rejects.
func (s *SessionStore) CDPCookiesForScope(scope string) []cdpCookie {
	if s == nil || (scope != scopeXiaohongshu && scope != scopeRedNote) {
		return nil
	}
	s.mu.RLock()
	list := s.record.Cookies[scope]
	s.mu.RUnlock()

	active := filterNonExpiredScopedCookies(list, scope)
	if !hasAuthCookieInSlice(active) {
		return nil
	}
	out := make([]cdpCookie, 0, len(active))
	for _, c := range active {
		// CDP Network.setCookies rejects `__Host-` cookies when a Domain attribute is supplied.
		if c.Domain != "" && strings.HasPrefix(strings.ToLower(c.Name), "__host-") {
			continue
		}
		out = append(out, c)
	}
	return out
}

// PreferredAuthenticatedScope returns the best authenticated TLD scope (`xiaohongshu.com` or `rednote.com`)
// preferring `preferred` when it holds an active `web_session`.
func (s *SessionStore) PreferredAuthenticatedScope(preferred string) string {
	if s == nil {
		return ""
	}
	if preferred != "" && len(s.CDPCookiesForScope(preferred)) > 0 {
		return preferred
	}
	s.mu.RLock()
	prim := s.record.PrimaryScope
	s.mu.RUnlock()
	if prim != "" && len(s.CDPCookiesForScope(prim)) > 0 {
		return prim
	}
	for _, sc := range []string{scopeXiaohongshu, scopeRedNote} {
		if len(s.CDPCookiesForScope(sc)) > 0 {
			return sc
		}
	}
	return ""
}

// Info builds a non-sensitive summary of the current session (never exposing cookie values).
func (s *SessionStore) Info(browserBin string) AuthSessionInfo {
	_, binErr := DiscoverBrowserBinary(browserBin)
	info := AuthSessionInfo{
		Scopes:           []string{},
		CookieNames:      []string{},
		BrowserAvailable: binErr == nil,
	}
	if s == nil {
		return info
	}

	s.mu.RLock()
	rec := s.record
	persisted := s.persisted
	s.mu.RUnlock()

	nameSet := make(map[string]struct{})
	for _, sc := range []string{scopeXiaohongshu, scopeRedNote} {
		active := filterNonExpiredScopedCookies(rec.Cookies[sc], sc)
		if hasAuthCookieInSlice(active) {
			info.Scopes = append(info.Scopes, sc)
			for _, c := range active {
				nameSet[c.Name] = struct{}{}
			}
		}
	}

	info.LoggedIn = len(info.Scopes) > 0
	if info.LoggedIn {
		info.Persisted = persisted
		if slices.Contains(info.Scopes, rec.PrimaryScope) {
			info.PrimaryScope = rec.PrimaryScope
		} else {
			info.PrimaryScope = info.Scopes[0]
		}
		for name := range nameSet {
			info.CookieNames = append(info.CookieNames, name)
		}
		sort.Strings(info.CookieNames)
		if rec.User != nil {
			uCopy := *rec.User
			info.User = &uCopy
		}
		if rec.UpdatedAt > 0 {
			info.UpdatedAt = time.Unix(rec.UpdatedAt, 0).In(contract.ShanghaiZone).Format(contract.PublishTimeLayout)
		}
	}
	return info
}

func isRFC6265CookieNameByte(b byte) bool {
	if b < 0x21 || b > 0x7e {
		return false
	}
	switch b {
	case '(', ')', '<', '>', '@', ',', ';', ':', '\\', '"', '/', '[', ']', '?', '=', '{', '}':
		return false
	default:
		return true
	}
}

func isValidCookieToken(k, v string) bool {
	if k == "" || v == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		if !isRFC6265CookieNameByte(k[i]) {
			return false
		}
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e || v[i] == ';' {
			return false
		}
	}
	return true
}

func isScopedCookieDomain(domain, scope string) bool {
	if scope != scopeXiaohongshu && scope != scopeRedNote {
		return false
	}
	dom := strings.ToLower(strings.TrimSpace(domain))
	if dom == "" {
		return false
	}
	for i := 0; i < len(dom); i++ {
		ch := dom[i]
		isValidChar := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '.' || ch == '-'
		if !isValidChar {
			return false
		}
	}
	if strings.Contains(dom, "..") || strings.HasSuffix(dom, ".") {
		return false
	}
	base := strings.TrimPrefix(dom, ".")
	if base == "" || strings.HasPrefix(base, "-") || strings.HasSuffix(base, "-") {
		return false
	}
	return base == scope || strings.HasSuffix(base, "."+scope)
}

func isPrimaryAuthCookieDomain(domain string) bool {
	dom := strings.ToLower(strings.TrimSpace(domain))
	if !isScopedCookieDomain(dom, scopeXiaohongshu) && !isScopedCookieDomain(dom, scopeRedNote) {
		return false
	}
	switch dom {
	case ".xiaohongshu.com", "xiaohongshu.com", "www.xiaohongshu.com",
		".rednote.com", "rednote.com", "www.rednote.com":
		return true
	default:
		return false
	}
}

func isValidCookiePath(path string) bool {
	if path == "" {
		return true
	}
	if path[0] != '/' {
		return false
	}
	for i := 0; i < len(path); i++ {
		if path[i] < 0x21 || path[i] > 0x7e || path[i] == ';' {
			return false
		}
	}
	return true
}

func cookieMatchesHost(cookieDomain, reqHost string) (matched bool, exactHost bool, domainLen int) {
	dom := strings.ToLower(strings.TrimSpace(cookieDomain))
	host := strings.ToLower(strings.TrimSpace(reqHost))
	if dom == "" || host == "" {
		return false, false, 0
	}
	if strings.HasPrefix(dom, ".") {
		base := strings.TrimPrefix(dom, ".")
		if base == "" {
			return false, false, 0
		}
		if host == base || strings.HasSuffix(host, "."+base) {
			return true, false, len(base)
		}
		return false, false, 0
	}
	if host == dom {
		return true, true, len(dom)
	}
	return false, false, 0
}

func cookieMatchesPath(cookiePath, reqPath string) bool {
	cp := cookiePath
	if cp == "" {
		cp = "/"
	}
	rp := reqPath
	if rp == "" {
		rp = "/"
	}
	if rp == cp {
		return true
	}
	if !strings.HasPrefix(rp, cp) {
		return false
	}
	if strings.HasSuffix(cp, "/") {
		return true
	}
	return len(rp) > len(cp) && rp[len(cp)] == '/'
}

func filterNonExpiredScopedCookies(list []cdpCookie, scope string) []cdpCookie {
	if len(list) == 0 {
		return nil
	}
	now := float64(time.Now().Unix())
	out := make([]cdpCookie, 0, len(list))
	for _, c := range list {
		if c.Expires > 0 && c.Expires < now {
			continue
		}
		if !isScopedCookieDomain(c.Domain, scope) || !isValidCookiePath(c.Path) || !isValidCookieToken(c.Name, c.Value) {
			continue
		}
		out = append(out, c)
	}
	return out
}

func partitionCookiesByTLDScope(cookies []cdpCookie) map[string][]cdpCookie {
	out := map[string][]cdpCookie{
		scopeXiaohongshu: {},
		scopeRedNote:     {},
	}
	for _, c := range cookies {
		switch {
		case isScopedCookieDomain(c.Domain, scopeXiaohongshu):
			out[scopeXiaohongshu] = append(out[scopeXiaohongshu], c)
		case isScopedCookieDomain(c.Domain, scopeRedNote):
			out[scopeRedNote] = append(out[scopeRedNote], c)
		}
	}
	return out
}

func sanitizeScopedCDPCookies(in map[string][]cdpCookie) map[string][]cdpCookie {
	out := make(map[string][]cdpCookie)
	for _, sc := range []string{scopeXiaohongshu, scopeRedNote} {
		list := in[sc]
		if len(list) == 0 {
			continue
		}
		seen := make(map[string]int)
		var clean []cdpCookie
		for _, c := range list {
			name := strings.TrimSpace(c.Name)
			val := strings.TrimSpace(c.Value)
			dom := strings.TrimSpace(c.Domain)
			path := strings.TrimSpace(c.Path)
			if !isValidCookieToken(name, val) || !isScopedCookieDomain(dom, sc) {
				continue
			}
			if path == "" {
				path = "/"
			} else if !isValidCookiePath(path) {
				continue
			}
			c.Name = name
			c.Value = val
			c.Domain = dom
			c.Path = path
			key := strings.ToLower(dom) + "|" + c.Path + "|" + name
			if idx, dup := seen[key]; dup {
				clean[idx] = c
			} else {
				seen[key] = len(clean)
				clean = append(clean, c)
			}
		}
		if len(clean) > 0 {
			out[sc] = clean
		}
	}
	return out
}

// isAuthenticatedWebSessionValue distinguishes a real authenticated web_session (e.g. "040069...")
// from an anonymous guest activation web_session ("030037...") issued by /api/sns/web/v1/login/activate.
func isAuthenticatedWebSessionValue(val string) bool {
	v := strings.TrimSpace(val)
	if v == "" {
		return false
	}
	return !strings.HasPrefix(strings.ToLower(v), "030037")
}

func extractWebSessionValue(list []cdpCookie) string {
	now := float64(time.Now().Unix())
	var authVal string
	var fallbackVal string
	for _, c := range list {
		if c.Expires > 0 && c.Expires < now {
			continue
		}
		if !isPrimaryAuthCookieDomain(c.Domain) || !isValidCookiePath(c.Path) {
			continue
		}
		name := strings.TrimSpace(c.Name)
		val := strings.TrimSpace(c.Value)
		if name != "web_session" || !isValidCookieToken(name, val) {
			continue
		}
		if isAuthenticatedWebSessionValue(val) {
			authVal = val
		} else {
			fallbackVal = val
		}
	}
	if authVal != "" {
		return authVal
	}
	return fallbackVal
}

func hasAuthCookieInSlice(list []cdpCookie) bool {
	return isAuthenticatedWebSessionValue(extractWebSessionValue(list))
}

func writeRestrictedSessionFile(targetPath string, rec persistedSessionRecord) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create session directory: %w", err)
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, ".web_session_*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmpFile.Name()
	cleanupTmp := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		cleanupTmp()
		return err
	}
	if _, err := tmpFile.Write(data); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := renameSessionFile(tmpName, targetPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	_ = os.Chmod(targetPath, 0o600)
	return nil
}

func renameSessionFile(tmpName, targetPath string) error {
	maxAttempts := 1
	if runtime.GOOS == "windows" {
		maxAttempts = 5
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := os.Rename(tmpName, targetPath); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if attempt+1 < maxAttempts {
			time.Sleep(time.Duration(attempt+1) * 25 * time.Millisecond)
		}
	}
	return lastErr
}

func removeFileWithWindowsRetry(path string) error {
	err := os.Remove(path)
	if err == nil || os.IsNotExist(err) || runtime.GOOS != "windows" {
		return err
	}
	for attempt := 1; attempt <= 4; attempt++ {
		time.Sleep(time.Duration(attempt) * 20 * time.Millisecond)
		if err = os.Remove(path); err == nil || os.IsNotExist(err) {
			return err
		}
	}
	return err
}
