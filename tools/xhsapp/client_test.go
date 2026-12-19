package xhsapp

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type fakeSigner struct {
	mu      sync.Mutex
	calls   []*SignedRequest
	handler func(call int, req *SignedRequest) (*SignedResponse, error)
}

func (f *fakeSigner) RoundTrip(_ context.Context, req *SignedRequest) (*SignedResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	n := len(f.calls)
	f.mu.Unlock()
	return f.handler(n, req)
}

func (f *fakeSigner) Close() error { return nil }

func (f *fakeSigner) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func testProfile() *Profile {
	return &Profile{
		AppVersion: "9.48.0",
		Build:      "9480809",
		Platform:   "android",
		DeviceID:   "11111111-2222-4333-8444-555555555555",
		UserAgent:  "xhs-test-ua/1.0",
		Cookies: map[string]string{
			"a1":        "a1-value",
			"sessionid": "sid-value",
			"sid_tt":    "sidtt-value",
		},
	}
}

func TestClientImageFeedRetriesAfter406(t *testing.T) {
	signer := &fakeSigner{}
	signer.handler = func(call int, _ *SignedRequest) (*SignedResponse, error) {
		if call == 1 {
			return &SignedResponse{
				Status:   http.StatusNotAcceptable,
				Headers:  http.Header{"Xy-Ter-Str": {"seed-from-406"}},
				Body:     []byte(`{"success":true,"code":0,"msg":"","data":null}`),
				Attempts: 1,
			}, nil
		}
		return &SignedResponse{
			Status:   http.StatusOK,
			Body:     []byte(`{"success":true,"code":0,"msg":"成功","data":` + imageFeedFixture + `}`),
			Attempts: 1,
		}, nil
	}
	client, err := NewClient(ClientConfig{Profile: testProfile(), Signer: signer})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	data, env, err := client.ImageFeed(context.Background(), ImageFeedParams{NoteID: "65a000000000000000000001"})
	if err != nil {
		t.Fatalf("ImageFeed: %v", err)
	}
	if got := signer.callCount(); got != 2 {
		t.Fatalf("round trips = %d, want 2 (initial 406 + retry)", got)
	}
	if env.Attempts != 2 || env.HTTPStatus != http.StatusOK {
		t.Fatalf("envelope = {attempts:%d http:%d}, want {2 200}", env.Attempts, env.HTTPStatus)
	}

	first := signer.calls[0]
	if first.Method != http.MethodGet {
		t.Fatalf("method = %q, want GET", first.Method)
	}
	if !strings.HasPrefix(first.URL, DefaultBaseURL+ImageFeedPath+"?") {
		t.Fatalf("url = %q", first.URL)
	}
	for _, want := range []string{"note_id=65a000000000000000000001", "page=1", "num=1"} {
		if !strings.Contains(first.URL, want) {
			t.Fatalf("url %q missing %q", first.URL, want)
		}
	}
	if got, want := first.Headers.Get("Cookie"), "a1=a1-value; sessionid=sid-value; sid_tt=sidtt-value"; got != want {
		t.Fatalf("Cookie = %q, want %q", got, want)
	}
	if got := first.Headers.Get("User-Agent"); got != "xhs-test-ua/1.0" {
		t.Fatalf("User-Agent = %q", got)
	}
	if signer.calls[1].URL != first.URL {
		t.Fatalf("retry url = %q, want %q", signer.calls[1].URL, first.URL)
	}
	if data.NoteID != "65a000000000000000000001" || len(data.ImagesList) != 3 {
		t.Fatalf("decoded note = %q images=%d", data.NoteID, len(data.ImagesList))
	}
}

func TestClientClassifiesUpstreamFailures(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantErr   error
		wantCalls int
	}{
		{"session expired", 200, `{"success":false,"code":-100,"msg":"登录已过期","data":null}`, ErrSessionExpired, 1},
		{"device risk http 461", 461, `{"success":false,"code":300014,"msg":"设备异常","data":null}`, ErrDeviceRisk, 1},
		{"device risk code only", 200, `{"success":false,"code":300014,"msg":"设备异常","data":null}`, ErrDeviceRisk, 1},
		{"signature always rejected", 406, `{"success":true,"code":0,"data":null}`, ErrSignatureRejected, 2},
		{"business error", 200, `{"success":false,"code":-1,"msg":"oops"}`, ErrUpstream, 1},
		{"non json gateway error", 502, `<html>bad gateway</html>`, ErrUpstream, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			signer := &fakeSigner{handler: func(int, *SignedRequest) (*SignedResponse, error) {
				return &SignedResponse{Status: tc.status, Body: []byte(tc.body)}, nil
			}}
			client, err := NewClient(ClientConfig{Profile: testProfile(), Signer: signer})
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			_, _, err = client.ImageFeed(context.Background(), ImageFeedParams{NoteID: "65a000000000000000000001"})
			if err == nil {
				t.Fatal("expected an error")
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("errors.Is(%v, %v) = false", err, tc.wantErr)
			}
			if got := signer.callCount(); got != tc.wantCalls {
				t.Fatalf("round trips = %d, want %d", got, tc.wantCalls)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error type = %T, want *APIError", err)
			}
		})
	}
}

func TestClientWrapsSignerFailure(t *testing.T) {
	signer := &fakeSigner{handler: func(int, *SignedRequest) (*SignedResponse, error) {
		return nil, errors.New("bridge down")
	}}
	client, err := NewClient(ClientConfig{Profile: testProfile(), Signer: signer})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.Do(context.Background(), http.MethodGet, ImageFeedPath, nil, nil)
	if !errors.Is(err, ErrSignerUnavailable) {
		t.Fatalf("err = %v, want ErrSignerUnavailable", err)
	}
}

func TestNewClientValidation(t *testing.T) {
	if _, err := NewClient(ClientConfig{Profile: testProfile()}); err == nil {
		t.Fatal("expected error when signer is missing")
	}
	if _, err := NewClient(ClientConfig{Profile: &Profile{}, Signer: &fakeSigner{}}); err == nil {
		t.Fatal("expected error for an invalid profile")
	}
	if _, err := NewClient(ClientConfig{Profile: testProfile(), Signer: &fakeSigner{}, BaseURL: "ftp://example.test"}); err == nil {
		t.Fatal("expected error for an invalid base URL")
	}
}
