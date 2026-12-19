// Package httpxtest provides reusable offline HTTP test helpers for platform unit tests
// without importing net/http/httptest into production packages.
package httpxtest

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/jiuhunwl/short_videos/internal/httpx"
)

// HeaderOriginalHost and HeaderOriginalScheme carry the original request host and scheme
// before HostRewriteTransport rewrites the request to the local test server.
const (
	HeaderOriginalHost   = "X-Original-Host"
	HeaderOriginalScheme = "X-Original-Scheme"
)

// HostRewriteTransport implements http.RoundTripper by cloning each request,
// recording req.URL.Host in X-Original-Host and req.URL.Scheme in X-Original-Scheme,
// rewriting clone.URL.Scheme and clone.URL.Host to Target, and delegating to Base.
type HostRewriteTransport struct {
	Target *url.URL
	Base   http.RoundTripper
}

// RoundTrip rewrites req to Target while preserving original host/scheme headers and resp.Request.
func (t *HostRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t == nil || t.Target == nil {
		return nil, errors.New("httpxtest: HostRewriteTransport.Target is nil")
	}
	if req == nil || req.URL == nil {
		return nil, errors.New("httpxtest: request or request URL is nil")
	}

	clone := req.Clone(req.Context())
	if clone.Header == nil {
		clone.Header = make(http.Header)
	}
	clone.Header.Set(HeaderOriginalHost, req.URL.Host)
	clone.Header.Set(HeaderOriginalScheme, req.URL.Scheme)
	clone.URL.Scheme = t.Target.Scheme
	clone.URL.Host = t.Target.Host
	clone.Host = t.Target.Host

	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(clone)
	if err != nil {
		return nil, err
	}
	if resp != nil {
		resp.Request = req
	}
	return resp, nil
}

// NewHostRewriteClient constructs an *httpx.Client that transparently routes requests for any
// production hostname (e.g. https://v.douyin.com/abc) to srv.
func NewHostRewriteClient(srv *httptest.Server) *httpx.Client {
	if srv == nil {
		return httpx.NewTestClient(nil)
	}
	target, err := url.Parse(srv.URL)
	if err != nil {
		panic("httpxtest: invalid httptest.Server URL: " + err.Error())
	}
	var base http.RoundTripper
	if sc := srv.Client(); sc != nil {
		base = sc.Transport
	}
	return NewHostRewriteClientWithTarget(target, base)
}

// NewHostRewriteClientWithTarget constructs an *httpx.Client backed by HostRewriteTransport
// pointing to target using base (defaulting to http.DefaultTransport when nil).
func NewHostRewriteClientWithTarget(target *url.URL, base http.RoundTripper) *httpx.Client {
	if base == nil {
		base = http.DefaultTransport
	}
	var targetCopy *url.URL
	if target != nil {
		cp := *target
		targetCopy = &cp
	}
	return httpx.NewClient(httpx.Options{
		Timeout: 5 * time.Second,
		Transport: &HostRewriteTransport{
			Target: targetCopy,
			Base:   base,
		},
	})
}
