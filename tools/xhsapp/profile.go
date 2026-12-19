// Package xhsapp implements the server-side replay path for the Xiaohongshu
// Android app note-detail API (GET /api/sns/v1/note/imagefeed).
//
// The package owns everything that is pure protocol: the exported device
// profile, the bridge to the device-bound native signer (libxyass.so), the
// imagefeed request builder, and the parser that extracts Live Photo streams
// including their audio-track metadata. Request signing, the Xy-Ter-Str ->
// main_hmac update and the 406 retry all happen inside the native interceptor
// and are therefore delegated to the external signer process; see README.md.
package xhsapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Profile is the exported identity of one activated Xiaohongshu app install.
// It is produced once by the bootstrap step (see README.md) and then reused by
// the server-side replay stack. Treat the file as a credential: it carries the
// live App session cookies, the device HMAC seed and the cached SSK state.
type Profile struct {
	Name       string            `json:"name,omitempty"`
	AppVersion string            `json:"app_version"`
	Build      string            `json:"build"`
	Platform   string            `json:"platform,omitempty"`
	DeviceID   string            `json:"device_id"`
	InstallID  string            `json:"install_id,omitempty"`
	UserID     string            `json:"user_id,omitempty"`
	UserAgent  string            `json:"user_agent,omitempty"`
	Cookies    map[string]string `json:"cookies"`
	HMAC       string            `json:"hmac,omitempty"`
	SSK        *SSKState         `json:"ssk,omitempty"`
	Tiny       map[string]string `json:"tiny,omitempty"`
	Extra      map[string]string `json:"extra,omitempty"`
	ExportedAt time.Time         `json:"exported_at,omitempty"`
	ExpiresAt  time.Time         `json:"expires_at,omitempty"`
}

// sessionCookieNames are the App login cookies. Web-only cookies (web_session,
// webId, ...) are not accepted here because the App API rejects them with
// code -100.
var sessionCookieNames = []string{"sessionid", "sessionid_ss", "sid_tt"}

// LoadProfile reads, decodes and validates a profile JSON file.
func LoadProfile(path string) (*Profile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("xhsapp: read profile: %w", err)
	}
	var p Profile
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("xhsapp: decode profile: %w", err)
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// Validate checks the fields required to replay App requests.
func (p *Profile) Validate() error {
	if p == nil {
		return errors.New("xhsapp: nil profile")
	}
	if strings.TrimSpace(p.DeviceID) == "" {
		return errors.New("xhsapp: profile.device_id is required")
	}
	if strings.TrimSpace(p.Build) == "" {
		return errors.New("xhsapp: profile.build is required")
	}
	if len(p.Cookies) == 0 {
		return errors.New("xhsapp: profile.cookies is empty; an App login session is required")
	}
	hasSession := false
	for _, name := range sessionCookieNames {
		if strings.TrimSpace(p.Cookies[name]) != "" {
			hasSession = true
			break
		}
	}
	if !hasSession {
		return errors.New("xhsapp: profile.cookies has no App session cookie (sessionid / sessionid_ss / sid_tt)")
	}
	if p.SSK != nil {
		if err := p.SSK.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Expired reports whether the profile's soft expiry (if any) has passed.
func (p *Profile) Expired(now time.Time) bool {
	return p != nil && !p.ExpiresAt.IsZero() && now.After(p.ExpiresAt)
}

// CookieHeader renders the profile cookies as a deterministic Cookie header
// value (keys sorted so the signed request is reproducible).
func (p *Profile) CookieHeader() string {
	if p == nil || len(p.Cookies) == 0 {
		return ""
	}
	keys := make([]string, 0, len(p.Cookies))
	for k := range p.Cookies {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := strings.TrimSpace(p.Cookies[k])
		if v == "" {
			continue
		}
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}

// Redacted returns a deep copy safe to log: every secret value is replaced by
// "***" while the key names and non-secret metadata stay visible.
func (p *Profile) Redacted() *Profile {
	if p == nil {
		return nil
	}
	out := *p
	out.Cookies = redactMap(p.Cookies)
	out.Tiny = redactMap(p.Tiny)
	out.Extra = redactMap(p.Extra)
	if strings.TrimSpace(out.HMAC) != "" {
		out.HMAC = "***"
	}
	if p.SSK != nil {
		ssk := *p.SSK
		if strings.TrimSpace(ssk.KeyB64) != "" {
			ssk.KeyB64 = "***"
		}
		if strings.TrimSpace(ssk.StateB64) != "" {
			ssk.StateB64 = "***"
		}
		out.SSK = &ssk
	}
	return &out
}

func redactMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if strings.TrimSpace(v) == "" {
			out[k] = ""
			continue
		}
		out[k] = "***"
	}
	return out
}
