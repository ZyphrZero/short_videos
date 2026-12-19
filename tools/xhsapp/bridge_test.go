package xhsapp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// TestMain doubles as the signer-bridge helper process: when
// XHSAPP_TEST_BRIDGE=1 is set the test binary speaks the JSON-lines bridge
// protocol instead of running tests.
func TestMain(m *testing.M) {
	if os.Getenv("XHSAPP_TEST_BRIDGE") == "1" {
		runTestBridge()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runTestBridge() {
	reader := bufio.NewReader(os.Stdin)
	writer := bufio.NewWriter(os.Stdout)
	rounds := 0
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			Op      string      `json:"op"`
			Method  string      `json:"method"`
			URL     string      `json:"url"`
			Headers http.Header `json:"headers"`
			Body    []byte      `json:"body"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(line), &req); err != nil {
			fmt.Fprintln(writer, `{"ok":false,"error":"bad json"}`)
			_ = writer.Flush()
			continue
		}
		switch req.Op {
		case "ping":
			fmt.Fprintln(writer, `{"ok":true,"version":"bridge-test-1"}`)
		case "roundtrip":
			switch {
			case strings.Contains(req.URL, "crash"):
				os.Exit(2)
			case strings.Contains(req.URL, "fail"):
				fmt.Fprintln(writer, `{"ok":false,"error":"simulated signer failure"}`)
			case strings.Contains(req.URL, "reject"):
				fmt.Fprintln(writer, `{"ok":true,"status":406,"attempts":2,"body":"eyJzdWNjZXNzIjp0cnVlLCJjb2RlIjowLCJkYXRhIjpudWxsfQ=="}`)
			default:
				rounds++
				resp := map[string]any{
					"ok":       true,
					"status":   200,
					"attempts": rounds,
					"headers":  map[string][]string{"X-Test": {"1"}},
					"body":     []byte(`{"success":true,"code":0,"data":{"note_id":"n1","images_list":[]}}`),
				}
				b, _ := json.Marshal(resp)
				fmt.Fprintln(writer, string(b))
			}
		default:
			fmt.Fprintln(writer, `{"ok":false,"error":"unknown op"}`)
		}
		_ = writer.Flush()
	}
}

func newTestBridge(t *testing.T) *BridgeSigner {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	b, err := NewBridgeSigner(BridgeConfig{
		Command: []string{exe, "-test.run=^$"},
		Env:     []string{"XHSAPP_TEST_BRIDGE=1"},
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewBridgeSigner: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func TestBridgeSignerRoundTrip(t *testing.T) {
	b := newTestBridge(t)
	ctx := context.Background()

	resp, err := b.RoundTrip(ctx, &SignedRequest{
		Method:  http.MethodGet,
		URL:     "https://example.test/api/ok",
		Headers: http.Header{"Cookie": {"a=1"}},
		Body:    []byte("payload"),
	})
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if resp.Status != 200 || resp.Attempts != 1 {
		t.Fatalf("response = {status:%d attempts:%d}", resp.Status, resp.Attempts)
	}
	if got := resp.Headers.Get("X-Test"); got != "1" {
		t.Fatalf("X-Test header = %q", got)
	}
	var env Envelope
	if err := json.Unmarshal(resp.Body, &env); err != nil || env.Code.Int() != 0 || !env.Success {
		t.Fatalf("body = %s (err %v)", resp.Body, err)
	}

	// The helper reports the cumulative round counter as `attempts`.
	resp, err = b.RoundTrip(ctx, &SignedRequest{Method: http.MethodGet, URL: "https://example.test/api/ok"})
	if err != nil {
		t.Fatalf("second RoundTrip: %v", err)
	}
	if resp.Attempts != 2 {
		t.Fatalf("second attempts = %d, want 2", resp.Attempts)
	}
}

func TestBridgeSignerErrorResponses(t *testing.T) {
	b := newTestBridge(t)
	ctx := context.Background()

	if _, err := b.RoundTrip(ctx, &SignedRequest{Method: http.MethodGet, URL: "https://example.test/fail"}); err == nil || !strings.Contains(err.Error(), "simulated signer failure") {
		t.Fatalf("err = %v, want signer error text", err)
	}
	// A signer-level error must not poison the bridge.
	if _, err := b.RoundTrip(ctx, &SignedRequest{Method: http.MethodGet, URL: "https://example.test/ok"}); err != nil {
		t.Fatalf("bridge unusable after signer error: %v", err)
	}

	// A 406 body returned by the helper is surfaced verbatim.
	resp, err := b.RoundTrip(ctx, &SignedRequest{Method: http.MethodGet, URL: "https://example.test/reject"})
	if err != nil {
		t.Fatalf("reject RoundTrip: %v", err)
	}
	if resp.Status != 406 || resp.Attempts != 2 {
		t.Fatalf("reject response = {status:%d attempts:%d}", resp.Status, resp.Attempts)
	}
}

func TestBridgeSignerProcessCrash(t *testing.T) {
	b := newTestBridge(t)
	ctx := context.Background()
	if _, err := b.RoundTrip(ctx, &SignedRequest{Method: http.MethodGet, URL: "https://example.test/crash"}); err == nil {
		t.Fatal("expected error when the signer process exits mid-request")
	}
	if _, err := b.RoundTrip(ctx, &SignedRequest{Method: http.MethodGet, URL: "https://example.test/ok"}); err == nil {
		t.Fatal("expected the bridge to stay broken after a process crash")
	}
}

func TestBridgeSignerContextCancel(t *testing.T) {
	b := newTestBridge(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.RoundTrip(ctx, &SignedRequest{Method: http.MethodGet, URL: "https://example.test/ok"}); err == nil {
		t.Fatal("expected error for a cancelled context")
	}
}

func TestNewBridgeSignerRejectsBadCommand(t *testing.T) {
	if _, err := NewBridgeSigner(BridgeConfig{}); err == nil {
		t.Fatal("expected error for empty command")
	}
	if _, err := NewBridgeSigner(BridgeConfig{Command: []string{"definitely-not-a-real-binary-xyz"}}); err == nil {
		t.Fatal("expected error for a missing binary")
	}
}
