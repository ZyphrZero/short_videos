package xhsapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// App login endpoints and constants recovered from the 8.84.5.5 APK
// (com.xingin.account.AccountManager / kq5.s / uz7.u).
const (
	VfcCodePath     = "/api/sns/v1/system_service/vfc_code"
	CheckCodePath   = "/api/sns/v1/system_service/check_code"
	LoginByCodePath = "/api/sns/v4/user/login/code"

	// LoginSMSType is the verify-code "type" the login screen uses.
	LoginSMSType = "login"
	// DefaultZone is the mainland China phone zone.
	DefaultZone = "86"
)

// DebugHook, when set, is called with every request the login flow builds
// right before it is handed to the signer. It is meant for local debugging.
var DebugHook func(method, target string, header http.Header, body []byte)

// LoginConfig wires the SMS login flow to a signer bridge.
type LoginConfig struct {
	Signer         Signer
	BaseURL        string
	UserAgent      string
	DeviceID       string
	AndroidID      string
	AndroidVersion string
	Cookies        map[string]string
}

// LoginFlow runs the App's SMS verification-code login against the live API.
// It keeps a cookie jar across steps (vfc_code / check_code / login) and
// forwards every request through the native signer.
type LoginFlow struct {
	signer         Signer
	baseURL        string
	userAgent      string
	device         DeviceInfo
	androidID      string
	androidVersion string
	cookies        map[string]string
}

// NewLoginFlow validates cfg and creates a flow.
func NewLoginFlow(cfg LoginConfig) (*LoginFlow, error) {
	if cfg.Signer == nil {
		return nil, errors.New("xhsapp: signer is required")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("xhsapp: invalid base URL %q", cfg.BaseURL)
	}
	ua := strings.TrimSpace(cfg.UserAgent)
	androidID := strings.TrimSpace(cfg.AndroidID)
	if androidID == "" {
		androidID = "0123456789abcdef"
	}
	androidVersion := strings.TrimSpace(cfg.AndroidVersion)
	if androidVersion == "" {
		androidVersion = DefaultAndroidVersion
	}
	device := NewDeviceInfo(cfg.DeviceID)
	device.AndroidVersion = androidVersion
	f := &LoginFlow{
		signer:         cfg.Signer,
		baseURL:        base,
		userAgent:      ua,
		device:         device,
		androidID:      androidID,
		androidVersion: androidVersion,
		cookies:        map[string]string{},
	}
	for k, v := range cfg.Cookies {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			f.cookies[k] = v
		}
	}
	return f, nil
}

// Cookies returns a copy of the current cookie jar.
func (f *LoginFlow) Cookies() map[string]string {
	out := make(map[string]string, len(f.cookies))
	for k, v := range f.cookies {
		out[k] = v
	}
	return out
}

// VerifyCodeResult is the decoded data of vfc_code / check_code.
type VerifyCodeResult struct {
	UserExists   bool            `json:"user_exists,omitempty"`
	Exists       bool            `json:"exists,omitempty"`
	NeedPassword bool            `json:"need_passwd,omitempty"`
	Token        string          `json:"token,omitempty"`
	Raw          json.RawMessage `json:"raw,omitempty"`
}

// SendCode asks the server to send the login SMS (GET vfc_code).
func (f *LoginFlow) SendCode(ctx context.Context, phone, zone string) (*VerifyCodeResult, error) {
	phone, zone, err := normalizePhone(phone, zone)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("phone", phone)
	q.Set("zone", zone)
	q.Set("type", LoginSMSType)
	resp, err := f.call(ctx, http.MethodGet, VfcCodePath, q, nil)
	if err != nil {
		return nil, err
	}
	env, err := f.decodeOK(resp, "vfc_code")
	if err != nil {
		return nil, err
	}
	out := &VerifyCodeResult{Raw: env.Data}
	var data struct {
		UserExists flexBool `json:"user_exists"`
	}
	if len(env.Data) > 0 {
		_ = json.Unmarshal(env.Data, &data)
	}
	out.UserExists = data.UserExists.Bool()
	return out, nil
}

// CheckCode verifies the SMS code and returns the mobile_token (GET check_code).
func (f *LoginFlow) CheckCode(ctx context.Context, phone, zone, code string) (*VerifyCodeResult, error) {
	phone, zone, err := normalizePhone(phone, zone)
	if err != nil {
		return nil, err
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, errors.New("xhsapp: sms code is required")
	}
	q := url.Values{}
	q.Set("phone", phone)
	q.Set("zone", zone)
	q.Set("code", code)
	q.Set("type", LoginSMSType)
	resp, err := f.call(ctx, http.MethodGet, CheckCodePath, q, nil)
	if err != nil {
		return nil, err
	}
	env, err := f.decodeOK(resp, "check_code")
	if err != nil {
		return nil, err
	}
	out := &VerifyCodeResult{Raw: env.Data}
	var data struct {
		Token        flexString `json:"token"`
		Exists       flexBool   `json:"exists"`
		NeedPassword flexBool   `json:"need_passwd"`
	}
	if len(env.Data) > 0 {
		_ = json.Unmarshal(env.Data, &data)
	}
	out.Token = data.Token.String()
	out.Exists = data.Exists.Bool()
	out.NeedPassword = data.NeedPassword.Bool()
	return out, nil
}

// LoginByCode completes the login with the mobile_token (POST login/code).
// It returns the raw signed response (the login body and Set-Cookie headers).
func (f *LoginFlow) LoginByCode(ctx context.Context, phone, zone, mobileToken string) (*SignedResponse, error) {
	phone, zone, err := normalizePhone(phone, zone)
	if err != nil {
		return nil, err
	}
	mobileToken = strings.TrimSpace(mobileToken)
	if mobileToken == "" {
		return nil, errors.New("xhsapp: mobile_token is required")
	}
	form := url.Values{}
	form.Set("mobile_token", mobileToken)
	form.Set("zone", zone)
	form.Set("phone", phone)
	// Device/account fields the App adds via AccountManager.b(map), jl.e0.a/b.
	form.Set("type", "phone")
	form.Set("android_id", f.androidID)
	form.Set("android_version", f.androidVersion)
	form.Set("gaid", "")
	form.Set("oaid", "")
	form.Set("pasteboard", "")
	form.Set("category", "")
	form.Set("mac", "")
	form.Set("attribution_id", "")
	form.Set("imei_encrypted", "")
	form.Set("imei", "")
	form.Set("idfa", "")
	form.Set("idfv", "")
	form.Set("channel", "")
	form.Set("ruleId", "1")
	form.Set("after_register", "false")
	form.Set("source", "")
	form.Set("acct_group_id", "")
	return f.call(ctx, http.MethodPost, LoginByCodePath, nil, form)
}

func normalizePhone(phone, zone string) (string, string, error) {
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return "", "", errors.New("xhsapp: phone is required")
	}
	for _, r := range phone {
		if r < '0' || r > '9' {
			return "", "", fmt.Errorf("xhsapp: invalid phone %q", phone)
		}
	}
	zone = strings.TrimSpace(zone)
	if zone == "" {
		zone = DefaultZone
	}
	return phone, zone, nil
}

func (f *LoginFlow) call(ctx context.Context, method, path string, query, form url.Values) (*SignedResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target := f.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	header := http.Header{}
	if f.userAgent != "" {
		header.Set("User-Agent", f.userAgent)
	}
	if ck := cookieHeader(f.cookies); ck != "" {
		header.Set("Cookie", ck)
	}
	f.device.ApplyAppHeaders(header, "", time.Now())
	var body []byte
	if method == http.MethodPost {
		header.Set("Content-Type", "application/x-www-form-urlencoded")
		if form != nil {
			body = []byte(form.Encode())
		}
	}
	if DebugHook != nil {
		DebugHook(method, target, header.Clone(), body)
	}
	resp, err := f.signer.RoundTrip(ctx, &SignedRequest{
		Method:  method,
		URL:     target,
		Headers: header,
		Body:    body,
	})
	if err != nil {
		return nil, err
	}
	f.absorbCookies(resp.Headers)
	return resp, nil
}

func (f *LoginFlow) absorbCookies(h http.Header) {
	if h == nil {
		return
	}
	for _, raw := range h.Values("Set-Cookie") {
		for _, line := range strings.Split(raw, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			pair := line
			if i := strings.Index(pair, ";"); i >= 0 {
				pair = pair[:i]
			}
			eq := strings.Index(pair, "=")
			if eq <= 0 {
				continue
			}
			name := strings.TrimSpace(pair[:eq])
			value := strings.TrimSpace(pair[eq+1:])
			if name == "" || value == "" {
				continue
			}
			f.cookies[name] = value
		}
	}
}

func (f *LoginFlow) decodeOK(resp *SignedResponse, label string) (*Envelope, error) {
	if resp.Status == http.StatusNotAcceptable {
		return nil, &APIError{Kind: ErrSignatureRejected, HTTPStatus: resp.Status, Attempts: resp.Attempts}
	}
	if resp.Status == 461 {
		return nil, &APIError{Kind: ErrDeviceRisk, HTTPStatus: resp.Status, Attempts: resp.Attempts}
	}
	env := &Envelope{HTTPStatus: resp.Status, Attempts: resp.Attempts}
	if len(resp.Body) > 0 {
		_ = json.Unmarshal(resp.Body, env)
	}
	code := env.Code.Int()
	if resp.Status != http.StatusOK || !env.Success {
		kind := ErrUpstream
		switch code {
		case -100:
			kind = ErrSessionExpired
		case 300014:
			kind = ErrDeviceRisk
		}
		return nil, &APIError{Kind: kind, HTTPStatus: resp.Status, Code: code, Msg: firstNonEmpty(env.Msg, label+" failed"), Attempts: resp.Attempts}
	}
	return env, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func cookieHeader(cookies map[string]string) string {
	if len(cookies) == 0 {
		return ""
	}
	keys := make([]string, 0, len(cookies))
	for k := range cookies {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := strings.TrimSpace(cookies[k])
		if v == "" {
			continue
		}
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}
