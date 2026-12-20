package douyin

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	scopeDouyin           = "douyin.com"
	douyinSessionFileName = "web_session.json"
)

// AuthUserSummary carries non-sensitive display metadata for the authenticated Douyin Web account.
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

// persistedDouyinSessionRecord is stored on disk with 0600 permissions inside a 0700 restricted config directory.
type persistedDouyinSessionRecord struct {
	PrimaryScope string                 `json:"primary_scope"`
	Cookies      map[string][]CDPCookie `json:"cookies"` // keyed by scopeDouyin ("douyin.com")
	User         *AuthUserSummary       `json:"user,omitempty"`
	UpdatedAt    int64                  `json:"updated_at"`
}

// SessionStore manages hot in-memory Douyin Web credentials backed by atomic 0600 file persistence.
type SessionStore struct {
	ioMu        sync.Mutex // serializes disk + memory transactions across Save/Clear/loadFromDisk
	mu          sync.RWMutex
	storagePath string
	record      persistedDouyinSessionRecord
	persisted   bool
}

// DefaultSessionDir returns the restricted user-local directory for persisted Douyin Web sessions
// (never defaulting inside the Git repository).
func DefaultSessionDir() string {
	if envDir := strings.TrimSpace(os.Getenv("DOUYIN_SESSION_DIR")); envDir != "" {
		return envDir
	}
	if cfgDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
		return filepath.Join(cfgDir, "short_videos", "douyin")
	}
	return filepath.Join(os.TempDir(), "short_videos_sessions", "douyin")
}

// NewSessionStore constructs a SessionStore rooted at dir (or DefaultSessionDir() when empty)
// and best-effort loads any existing valid session from disk.
func NewSessionStore(dir string) *SessionStore {
	return newSessionStore(dir)
}

func newSessionStore(dir string) *SessionStore {
	if strings.TrimSpace(dir) == "" {
		dir = DefaultSessionDir()
	}
	st := &SessionStore{
		storagePath: filepath.Join(dir, douyinSessionFileName),
		record: persistedDouyinSessionRecord{
			Cookies: make(map[string][]CDPCookie),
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
	var rec persistedDouyinSessionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return err
	}
	cleaned := sanitizeDouyinCDPCookies(rec.Cookies[scopeDouyin])
	if !IsAuthenticatedDouyinCookies(cleaned) {
		return nil
	}
	rec.PrimaryScope = scopeDouyin
	rec.Cookies = map[string][]CDPCookie{
		scopeDouyin: cleaned,
	}
	if rec.User != nil && rec.User.Avatar != "" {
		rec.User.Avatar = ToHTTPS(rec.User.Avatar)
	}

	s.mu.Lock()
	s.record = rec
	s.persisted = true
	s.mu.Unlock()
	return nil
}

// Save atomically updates the hot in-memory session and writes it to the restricted 0600 disk file.
// It rejects cookie sets that do not contain a real authenticated `.douyin.com` `sessionid` or `sessionid_ss`.
func (s *SessionStore) Save(rawCookies []CDPCookie, user *AuthUserSummary) error {
	if s == nil {
		return nil
	}
	cleaned := sanitizeDouyinCDPCookies(rawCookies)
	if !IsAuthenticatedDouyinCookies(cleaned) {
		return errors.New("douyin: refusing to persist unauthenticated cookie set (missing sessionid/sessionid_ss)")
	}

	var normUser *AuthUserSummary
	if user != nil && (strings.TrimSpace(user.UserID) != "" || strings.TrimSpace(user.Nickname) != "" || strings.TrimSpace(user.Avatar) != "") {
		normUser = &AuthUserSummary{
			UserID:   strings.TrimSpace(user.UserID),
			Nickname: strings.TrimSpace(user.Nickname),
			Avatar:   ToHTTPS(user.Avatar),
		}
	}

	s.ioMu.Lock()
	defer s.ioMu.Unlock()

	now := time.Now().Unix()
	rec := persistedDouyinSessionRecord{
		PrimaryScope: scopeDouyin,
		Cookies: map[string][]CDPCookie{
			scopeDouyin: cleaned,
		},
		User:      normUser,
		UpdatedAt: now,
	}

	var persistErr error
	persistedOK := false
	if s.storagePath != "" {
		if err := writeRestrictedDouyinSessionFile(s.storagePath, rec); err != nil {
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
	s.record = persistedDouyinSessionRecord{Cookies: make(map[string][]CDPCookie)}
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

// CookieHeaderForURL returns the sanitized HTTP Cookie header for targetURL ONLY when
// shareurl.AllowsCredentials("douyin", targetURL) permits credential transmission and the store holds
// an active authenticated Douyin session (`sessionid` or `sessionid_ss`).
// Matching follows RFC 6265 Domain & Path matching and specificity ordering.
func (s *SessionStore) CookieHeaderForURL(targetURL string) string {
	if s == nil || !shareurl.AllowsCredentials("douyin", targetURL) {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || u.Hostname() == "" {
		return ""
	}
	reqHost := strings.ToLower(u.Hostname())
	reqPath := u.Path
	if reqPath == "" {
		reqPath = "/"
	}
	isHTTPS := strings.EqualFold(u.Scheme, "https")

	s.mu.RLock()
	list := s.record.Cookies[scopeDouyin]
	s.mu.RUnlock()

	active := filterNonExpiredDouyinCookies(list)
	if !IsAuthenticatedDouyinCookies(active) {
		return ""
	}

	type matchedCookie struct {
		cookie    CDPCookie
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
		if !isValidDouyinCookieToken(c.Name, c.Value) {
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

// CookieHeader returns the sanitized HTTP Cookie header for primary Douyin Web requests (`https://www.douyin.com/`).
func (s *SessionStore) CookieHeader() string {
	return s.CookieHeaderForURL("https://www.douyin.com/")
}

// CDPCookies returns a copy of active authenticated `.douyin.com` CDP cookies, or nil when not logged in.
func (s *SessionStore) CDPCookies() []CDPCookie {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	list := s.record.Cookies[scopeDouyin]
	s.mu.RUnlock()

	active := filterNonExpiredDouyinCookies(list)
	if !IsAuthenticatedDouyinCookies(active) {
		return nil
	}
	return active
}

// CDPCookiesForURL returns structured active authenticated CDP cookies matching targetURL's host
// (preserving HttpOnly/Secure/SameSite/Expires) when targetURL is an allowlisted Douyin credential host.
func (s *SessionStore) CDPCookiesForURL(targetURL string) []CDPCookie {
	if s == nil || !shareurl.AllowsCredentials("douyin", targetURL) {
		return nil
	}
	active := s.CDPCookies()
	if len(active) == 0 {
		return nil
	}
	return sanitizeDouyinCDPCookiesForInjection(active, targetURL)
}

// Info builds a non-sensitive summary of the current session (never exposing raw cookie values).
func (s *SessionStore) Info(browserBin string) AuthSessionInfo {
	_, binErr := findBrowserBinary(browserBin)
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

	active := filterNonExpiredDouyinCookies(rec.Cookies[scopeDouyin])
	if !IsAuthenticatedDouyinCookies(active) {
		return info
	}

	info.LoggedIn = true
	info.PrimaryScope = scopeDouyin
	info.Scopes = []string{scopeDouyin}
	info.Persisted = persisted

	nameSet := make(map[string]struct{}, len(active))
	for _, c := range active {
		nameSet[c.Name] = struct{}{}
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
	return info
}

// ResolveDouyinCookieHeader resolves the effective sanitized Cookie header for targetURL with priority:
// reqCookie -> SessionStore -> envCookie, strictly gated by shareurl.AllowsCredentials("douyin", targetURL).
func ResolveDouyinCookieHeader(targetURL, reqCookie string, store *SessionStore, envCookie string) string {
	if !shareurl.AllowsCredentials("douyin", targetURL) {
		return ""
	}
	if hdr := parseDouyinSafeCookies(reqCookie).format(); hdr != "" {
		return hdr
	}
	if store != nil {
		if hdr := store.CookieHeaderForURL(targetURL); hdr != "" {
			return hdr
		}
	}
	if hdr := parseDouyinSafeCookies(envCookie).format(); hdr != "" {
		return hdr
	}
	return ""
}

// IsAuthenticatedDouyinCookies reports whether cookies contain a non-empty, non-expired `.douyin.com`
// `sessionid` or `sessionid_ss` authentication cookie. Guest cookies (`ttwid`, `odin_tt`,
// `passport_csrf_token`, `s_v_web_id`, `__ac_nonce`, `UIFID_TEMP`, etc.) are never classified as logged in.
func IsAuthenticatedDouyinCookies(cookies []CDPCookie) bool {
	sid, sidSS := extractDouyinAuthSessionValues(cookies)
	return sid != "" || sidSS != ""
}

// IsAuthenticatedDouyinCookieHeader reports whether a raw HTTP Cookie header string contains
// a non-empty `sessionid` or `sessionid_ss` token.
func IsAuthenticatedDouyinCookieHeader(rawCookie string) bool {
	jar := parseDouyinSafeCookies(rawCookie)
	return jar.values["sessionid"] != "" || jar.values["sessionid_ss"] != ""
}

func isDouyinCookieDomain(domain string) bool {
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
	return base == scopeDouyin || strings.HasSuffix(base, "."+scopeDouyin)
}

func isDouyinAuthCookieDomain(domain string) bool {
	if !isDouyinCookieDomain(domain) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(domain)) {
	case ".douyin.com", "douyin.com", "www.douyin.com":
		return true
	default:
		return false
	}
}

func isValidDouyinCookiePath(path string) bool {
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

func extractDouyinAuthSessionValues(cookies []CDPCookie) (sessionID, sessionIDSS string) {
	now := float64(time.Now().Unix())
	for _, c := range cookies {
		if c.Expires > 0 && c.Expires < now {
			continue
		}
		if !isDouyinAuthCookieDomain(c.Domain) {
			continue
		}
		if !isValidDouyinCookiePath(c.Path) {
			continue
		}
		name := strings.TrimSpace(c.Name)
		val := strings.TrimSpace(c.Value)
		if val == "" || !isValidDouyinCookieToken(name, val) {
			continue
		}
		switch name {
		case "sessionid":
			sessionID = val
		case "sessionid_ss":
			sessionIDSS = val
		}
	}
	return sessionID, sessionIDSS
}

func filterNonExpiredDouyinCookies(list []CDPCookie) []CDPCookie {
	if len(list) == 0 {
		return nil
	}
	now := float64(time.Now().Unix())
	out := make([]CDPCookie, 0, len(list))
	for _, c := range list {
		if c.Expires > 0 && c.Expires < now {
			continue
		}
		if !isDouyinCookieDomain(c.Domain) || !isValidDouyinCookiePath(c.Path) {
			continue
		}
		out = append(out, c)
	}
	return out
}

func sanitizeDouyinCDPCookies(list []CDPCookie) []CDPCookie {
	if len(list) == 0 {
		return nil
	}
	seen := make(map[string]int, len(list))
	var clean []CDPCookie
	for _, c := range list {
		name := strings.TrimSpace(c.Name)
		val := strings.TrimSpace(c.Value)
		dom := strings.TrimSpace(c.Domain)
		path := strings.TrimSpace(c.Path)
		if name == "" || val == "" || !isDouyinCookieDomain(dom) {
			continue
		}
		if !isValidDouyinCookieToken(name, val) {
			continue
		}
		if path == "" {
			path = "/"
		} else if !isValidDouyinCookiePath(path) {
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
	return clean
}

func sanitizeDouyinCDPCookiesForInjection(list []CDPCookie, targetURL string) []CDPCookie {
	active := filterNonExpiredDouyinCookies(sanitizeDouyinCDPCookies(list))
	if len(active) == 0 {
		return nil
	}
	var reqHost string
	if u, err := url.Parse(strings.TrimSpace(targetURL)); err == nil && u.Hostname() != "" {
		reqHost = strings.ToLower(u.Hostname())
	}
	out := make([]CDPCookie, 0, len(active))
	for _, c := range active {
		// CDP Network.setCookies rejects `__Host-` cookies when a Domain attribute is supplied.
		if c.Domain != "" && strings.HasPrefix(strings.ToLower(c.Name), "__host-") {
			continue
		}
		if reqHost != "" {
			if ok, _, _ := cookieMatchesHost(c.Domain, reqHost); !ok {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func parseDouyinCookieHeaderToCDPCookies(rawHeader, domain string) []CDPCookie {
	jar := parseDouyinSafeCookies(rawHeader)
	if jar.isEmpty() {
		return nil
	}
	domain = strings.TrimSpace(domain)
	if domain == "" {
		domain = ".douyin.com"
	}
	if !isDouyinCookieDomain(domain) {
		return nil
	}
	out := make([]CDPCookie, 0, len(jar.order))
	for _, k := range jar.order {
		v := jar.values[k]
		if v == "" {
			continue
		}
		// Never inject `__Host-` cookies with a Domain attribute (RFC 6265bis forbids Domain on __Host-).
		if strings.HasPrefix(strings.ToLower(k), "__host-") {
			continue
		}
		out = append(out, CDPCookie{
			Name:   k,
			Value:  v,
			Domain: domain,
			Path:   "/",
			Secure: true,
		})
	}
	return out
}

type douyinSafeCookieJar struct {
	order  []string
	values map[string]string
}

func newDouyinSafeCookieJar() *douyinSafeCookieJar {
	return &douyinSafeCookieJar{values: make(map[string]string)}
}

func parseDouyinSafeCookies(raw string) *douyinSafeCookieJar {
	j := newDouyinSafeCookieJar()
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

func isValidDouyinCookieToken(k, v string) bool {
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

func (j *douyinSafeCookieJar) setSafe(k, v string) {
	k = strings.TrimSpace(k)
	v = strings.TrimSpace(v)
	if !isValidDouyinCookieToken(k, v) {
		return
	}
	if _, exists := j.values[k]; !exists {
		j.order = append(j.order, k)
	}
	j.values[k] = v
}

func (j *douyinSafeCookieJar) isEmpty() bool {
	return j == nil || len(j.values) == 0
}

func (j *douyinSafeCookieJar) format() string {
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

func writeRestrictedDouyinSessionFile(targetPath string, rec persistedDouyinSessionRecord) error {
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
	if err := renameFileWithWindowsRetry(tmpName, targetPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	_ = os.Chmod(targetPath, 0o600)
	return nil
}

func renameFileWithWindowsRetry(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	for attempt := 1; attempt <= 4; attempt++ {
		time.Sleep(time.Duration(attempt) * 20 * time.Millisecond)
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
	}
	return err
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
