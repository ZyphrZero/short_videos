package xhsapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the App API origin used by the Android client.
	DefaultBaseURL = "https://edith.xiaohongshu.com"

	// maxRoundTrips is how many complete signed round trips the client makes
	// when the API still answers HTTP 406. The native interceptor already
	// retries once after consuming Xy-Ter-Str; this second trip mirrors the
	// verified "same instance, request again" behaviour of the native probe.
	maxRoundTrips = 2

	maxResponseBytes = 8 << 20
)

var (
	ErrSessionExpired    = errors.New("xhsapp: app session expired (code -100)")
	ErrDeviceRisk        = errors.New("xhsapp: device rejected by risk control (http 461 / code 300014)")
	ErrSignatureRejected = errors.New("xhsapp: signature rejected (http 406) after retry")
	ErrUpstream          = errors.New("xhsapp: upstream returned a business error")
	ErrSignerUnavailable = errors.New("xhsapp: signer unavailable")
)

// APIError classifies an upstream failure. Use errors.Is with the sentinel
// errors above.
type APIError struct {
	Kind       error
	HTTPStatus int
	Code       int
	Msg        string
	Attempts   int
}

func (e *APIError) Error() string {
	kind := "upstream error"
	switch {
	case errors.Is(e.Kind, ErrSessionExpired):
		kind = "app session expired (code -100)"
	case errors.Is(e.Kind, ErrDeviceRisk):
		kind = "device rejected by risk control (http 461 / code 300014)"
	case errors.Is(e.Kind, ErrSignatureRejected):
		kind = "signature rejected (http 406) after retry"
	}
	return fmt.Sprintf("xhsapp: %s: http=%d code=%d msg=%q attempts=%d", kind, e.HTTPStatus, e.Code, e.Msg, e.Attempts)
}

func (e *APIError) Unwrap() error { return e.Kind }

// Envelope is the common App API response wrapper.
type Envelope struct {
	Success    bool            `json:"success"`
	Code       flexInt         `json:"code"`
	Msg        string          `json:"msg"`
	Data       json.RawMessage `json:"data"`
	HTTPStatus int             `json:"-"`
	Attempts   int             `json:"-"`
}

// ClientConfig wires a Client to an exported profile and a signer.
type ClientConfig struct {
	Profile    *Profile
	Signer     Signer
	BaseURL    string
	HTTPClient *http.Client
}

// Client replays App API calls for one device profile.
type Client struct {
	profile *Profile
	signer  Signer
	baseURL string
}

// NewClient validates cfg and builds a Client.
func NewClient(cfg ClientConfig) (*Client, error) {
	if err := cfg.Profile.Validate(); err != nil {
		return nil, err
	}
	if cfg.Signer == nil {
		return nil, errors.New("xhsapp: signer is required")
	}
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("xhsapp: invalid base URL %q", base)
	}
	return &Client{
		profile: cfg.Profile,
		signer:  cfg.Signer,
		baseURL: strings.TrimRight(base, "/"),
	}, nil
}

// Profile returns the profile the client replays.
func (c *Client) Profile() *Profile { return c.profile }

// Do sends one API call and classifies the response.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body []byte) (*Envelope, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	header := http.Header{}
	if ua := strings.TrimSpace(c.profile.UserAgent); ua != "" {
		header.Set("User-Agent", ua)
	}
	if ck := c.profile.CookieHeader(); ck != "" {
		header.Set("Cookie", ck)
	}
	device := DeviceInfoFromProfile(c.profile)
	device.ApplyAppHeaders(header, c.profile.Cookies["sessionid"], time.Now())

	var last *SignedResponse
	trips := 0
	for trip := 0; trip < maxRoundTrips; trip++ {
		trips++
		resp, err := c.signer.RoundTrip(ctx, &SignedRequest{
			Method:  method,
			URL:     target,
			Headers: header.Clone(),
			Body:    body,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrSignerUnavailable, err)
		}
		last = resp
		if resp.Status != http.StatusNotAcceptable {
			break
		}
	}
	if last == nil {
		return nil, fmt.Errorf("%w: no response", ErrSignerUnavailable)
	}
	if len(last.Body) > maxResponseBytes {
		return nil, fmt.Errorf("xhsapp: response body exceeds %d bytes", maxResponseBytes)
	}

	env := &Envelope{HTTPStatus: last.Status, Attempts: trips}
	if len(last.Body) > 0 {
		// A non-JSON body is tolerated: classification below falls back to the
		// HTTP status.
		_ = json.Unmarshal(last.Body, env)
	}

	code := env.Code.Int()
	switch {
	case last.Status == http.StatusNotAcceptable:
		return nil, &APIError{Kind: ErrSignatureRejected, HTTPStatus: last.Status, Code: code, Msg: env.Msg, Attempts: trips}
	case last.Status == 461 || code == 300014:
		return nil, &APIError{Kind: ErrDeviceRisk, HTTPStatus: last.Status, Code: code, Msg: env.Msg, Attempts: trips}
	case code == -100:
		return nil, &APIError{Kind: ErrSessionExpired, HTTPStatus: last.Status, Code: code, Msg: env.Msg, Attempts: trips}
	case last.Status != http.StatusOK:
		return nil, &APIError{Kind: ErrUpstream, HTTPStatus: last.Status, Code: code, Msg: env.Msg, Attempts: trips}
	case !env.Success:
		return nil, &APIError{Kind: ErrUpstream, HTTPStatus: last.Status, Code: code, Msg: env.Msg, Attempts: trips}
	}
	return env, nil
}
