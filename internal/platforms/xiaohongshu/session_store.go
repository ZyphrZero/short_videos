package xiaohongshu

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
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
	if len(cleaned) == 0 {
		return nil
	}
	rec.Cookies = cleaned

	s.mu.Lock()
	s.record = rec
	s.persisted = true
	s.mu.Unlock()
	return nil
}

// Save atomically updates the hot in-memory session and writes it to the restricted 0600 disk file.
func (s *SessionStore) Save(primaryScope string, rawCookies []cdpCookie, user *AuthUserSummary) error {
	if s == nil {
		return nil
	}
	partitioned := partitionCookiesByTLDScope(rawCookies)
	cleaned := sanitizeScopedCDPCookies(partitioned)
	if primaryScope == "" {
		if hasAuthCookieInSlice(cleaned[scopeXiaohongshu]) {
			primaryScope = scopeXiaohongshu
		} else if hasAuthCookieInSlice(cleaned[scopeRedNote]) {
			primaryScope = scopeRedNote
		}
	}

	now := time.Now().Unix()
	rec := persistedSessionRecord{
		PrimaryScope: primaryScope,
		Cookies:      cleaned,
		User:         user,
		UpdatedAt:    now,
	}

	s.ioMu.Lock()
	defer s.ioMu.Unlock()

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
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// CookieHeaderForScope formats the sanitized HTTP Cookie header for a specific TLD scope
// (`xiaohongshu.com` or `rednote.com`), returning "" when that scope has no authenticated `web_session`.
func (s *SessionStore) CookieHeaderForScope(scope string) string {
	if s == nil || (scope != scopeXiaohongshu && scope != scopeRedNote) {
		return ""
	}
	s.mu.RLock()
	list := s.record.Cookies[scope]
	s.mu.RUnlock()

	if !hasAuthCookieInSlice(list) {
		return ""
	}
	now := float64(time.Now().Unix())
	jar := newSafeCookieJar()
	for _, c := range list {
		if c.Expires > 0 && c.Expires < now {
			continue
		}
		jar.setSafe(c.Name, c.Value)
	}
	return jar.format()
}

// CDPCookiesForScope returns a copy of non-expired CDP cookies for injecting into a headless tab of that exact TLD scope.
func (s *SessionStore) CDPCookiesForScope(scope string) []cdpCookie {
	if s == nil || (scope != scopeXiaohongshu && scope != scopeRedNote) {
		return nil
	}
	s.mu.RLock()
	list := s.record.Cookies[scope]
	s.mu.RUnlock()

	if !hasAuthCookieInSlice(list) {
		return nil
	}
	now := float64(time.Now().Unix())
	out := make([]cdpCookie, 0, len(list))
	for _, c := range list {
		if c.Expires > 0 && c.Expires < now {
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

	now := float64(time.Now().Unix())
	nameSet := make(map[string]struct{})
	for _, sc := range []string{scopeXiaohongshu, scopeRedNote} {
		list := rec.Cookies[sc]
		var active []cdpCookie
		for _, c := range list {
			if c.Expires > 0 && c.Expires < now {
				continue
			}
			active = append(active, c)
		}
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

func partitionCookiesByTLDScope(cookies []cdpCookie) map[string][]cdpCookie {
	out := map[string][]cdpCookie{
		scopeXiaohongshu: {},
		scopeRedNote:     {},
	}
	for _, c := range cookies {
		dom := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(c.Domain)), ".")
		switch {
		case dom == scopeXiaohongshu || strings.HasSuffix(dom, "."+scopeXiaohongshu):
			out[scopeXiaohongshu] = append(out[scopeXiaohongshu], c)
		case dom == scopeRedNote || strings.HasSuffix(dom, "."+scopeRedNote):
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
			checkDom := strings.TrimPrefix(strings.ToLower(dom), ".")
			if name == "" || val == "" || (checkDom != sc && !strings.HasSuffix(checkDom, "."+sc)) {
				continue
			}
			// Reject control bytes or cookie separator injection.
			tmpJar := newSafeCookieJar()
			tmpJar.setSafe(name, val)
			if tmpJar.isEmpty() {
				continue
			}
			if c.Path == "" {
				c.Path = "/"
			}
			c.Name = name
			c.Value = val
			c.Domain = dom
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
	v := ""
	for _, c := range list {
		if c.Expires > 0 && c.Expires < now {
			continue
		}
		if c.Name == "web_session" && strings.TrimSpace(c.Value) != "" {
			v = strings.TrimSpace(c.Value)
		}
	}
	return v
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
