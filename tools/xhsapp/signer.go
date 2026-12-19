package xhsapp

import (
	"context"
	"net/http"
)

// SignedRequest is one API call handed to the device-bound signing stack.
// Headers carries the non-signature headers (User-Agent, Cookie, ...) that
// must be present on the request before the native interceptor runs.
type SignedRequest struct {
	Method  string      `json:"method"`
	URL     string      `json:"url"`
	Headers http.Header `json:"headers,omitempty"`
	Body    []byte      `json:"body,omitempty"`
}

// SignedResponse is the final HTTP response produced by the native stack.
// Attempts is the number of times the native interceptor called Chain.proceed
// (2 means it consumed Xy-Ter-Str, updated main_hmac and retried after a 406).
type SignedResponse struct {
	Status   int         `json:"status"`
	Headers  http.Header `json:"headers,omitempty"`
	Body     []byte      `json:"body,omitempty"`
	Attempts int         `json:"attempts,omitempty"`
}

// Signer executes requests through the device-bound native signing stack
// (libxyass.so). The HMAC chain inside the native library is stateful, so a
// Signer must be driven sequentially; use one Signer per device profile.
type Signer interface {
	RoundTrip(ctx context.Context, req *SignedRequest) (*SignedResponse, error)
	Close() error
}
