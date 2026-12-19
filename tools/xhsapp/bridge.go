package xhsapp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	defaultBridgeTimeout = 30 * time.Second
	maxBridgeStderrBytes = 8 << 10
)

// BridgeConfig launches an external signer process that owns the native
// libxyass.so stack (unidbg, a Frida-controlled emulator, ...). The process
// speaks the JSON-lines protocol documented in README.md.
type BridgeConfig struct {
	Command []string
	Dir     string
	Env     []string
	Timeout time.Duration
}

// BridgeSigner drives a signer subprocess over stdin/stdout, one JSON object
// per line. Calls are serialized because the native HMAC chain is stateful.
type BridgeSigner struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  *bufio.Reader
	stderr  *tailBuffer
	timeout time.Duration

	mu     sync.Mutex
	closed bool
	broken error
	state  map[string]string
}

type bridgeRequest struct {
	Op      string    `json:"op"`
	Method  string    `json:"method,omitempty"`
	URL     string    `json:"url,omitempty"`
	Headers headerMap `json:"headers,omitempty"`
	Body    []byte    `json:"body,omitempty"`
	Status  int       `json:"status,omitempty"`
}

type bridgeResponse struct {
	OK       bool         `json:"ok"`
	Error    string       `json:"error,omitempty"`
	Version  string       `json:"version,omitempty"`
	Status   int          `json:"status,omitempty"`
	Headers  headerMap    `json:"headers,omitempty"`
	Body     []byte       `json:"body,omitempty"`
	Attempts int          `json:"attempts,omitempty"`
	State    *BridgeState `json:"state,omitempty"`
}

// BridgeState is the native signer's persistent state echoed by the bridge
// after every roundtrip (currently the SharedPreferences map, including the
// rolling main_hmac).
type BridgeState struct {
	Prefs map[string]string `json:"prefs,omitempty"`
}

// headerMap accepts both {"name":"value"} and {"name":["v1","v2"]} so a
// signer written in any language can return headers in its natural shape.
type headerMap http.Header

func (h *headerMap) UnmarshalJSON(b []byte) error {
	if len(bytes.TrimSpace(b)) == 0 || bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		*h = nil
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := http.Header{}
	for k, v := range raw {
		var one string
		if err := json.Unmarshal(v, &one); err == nil {
			out.Set(k, one)
			continue
		}
		var many []string
		if err := json.Unmarshal(v, &many); err != nil {
			return fmt.Errorf("xhsapp: header %q must be a string or a string array", k)
		}
		for _, s := range many {
			out.Add(k, s)
		}
	}
	*h = headerMap(out)
	return nil
}

// NewBridgeSigner starts the signer process and verifies it answers `ping`.
func NewBridgeSigner(cfg BridgeConfig) (*BridgeSigner, error) {
	if len(cfg.Command) == 0 || strings.TrimSpace(cfg.Command[0]) == "" {
		return nil, errors.New("xhsapp: bridge command is empty")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultBridgeTimeout
	}
	cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...)
	cmd.Dir = cfg.Dir
	if len(cfg.Env) > 0 {
		cmd.Env = append(os.Environ(), cfg.Env...)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("xhsapp: bridge stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("xhsapp: bridge stdout: %w", err)
	}
	stderr := &tailBuffer{max: maxBridgeStderrBytes}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("xhsapp: start signer bridge: %w", err)
	}
	b := &BridgeSigner{
		cmd:     cmd,
		stdin:   stdin,
		stdout:  bufio.NewReaderSize(stdout, 64*1024),
		stderr:  stderr,
		timeout: timeout,
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if _, err := b.call(ctx, bridgeRequest{Op: "ping"}); err != nil {
		b.kill()
		return nil, fmt.Errorf("xhsapp: signer bridge ping failed: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}
	return b, nil
}

// RoundTrip forwards one request to the signer process and returns the final
// response produced by the native interceptor (including its internal
// Xy-Ter-Str handling and 406 retry).
func (b *BridgeSigner) RoundTrip(ctx context.Context, req *SignedRequest) (*SignedResponse, error) {
	if req == nil {
		return nil, errors.New("xhsapp: nil signed request")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	resp, err := b.call(ctx, bridgeRequest{
		Op:      "roundtrip",
		Method:  req.Method,
		URL:     req.URL,
		Headers: headerMap(req.Headers),
		Body:    req.Body,
	})
	if err != nil {
		return nil, err
	}
	if resp.Status == 0 {
		return nil, errors.New("xhsapp: signer bridge returned no HTTP status")
	}
	return &SignedResponse{
		Status:   resp.Status,
		Headers:  http.Header(resp.Headers),
		Body:     resp.Body,
		Attempts: resp.Attempts,
	}, nil
}

// Close asks the signer to exit, then kills it if it does not stop promptly.
func (b *BridgeSigner) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	_ = b.stdin.Close()
	cmd := b.cmd
	b.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
	return nil
}

func (b *BridgeSigner) call(ctx context.Context, req bridgeRequest) (*bridgeResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("xhsapp: signer bridge is closed")
	}
	if b.broken != nil {
		return nil, b.broken
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("xhsapp: signer bridge: %w", err)
	}
	line, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("xhsapp: encode bridge request: %w", err)
	}
	line = append(line, '\n')
	if _, err := b.stdin.Write(line); err != nil {
		b.broken = fmt.Errorf("xhsapp: write to signer bridge: %w", err)
		return nil, b.broken
	}

	type readResult struct {
		line []byte
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		l, err := b.stdout.ReadBytes('\n')
		ch <- readResult{l, err}
	}()
	timer := time.NewTimer(b.timeout)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		b.kill()
		return nil, fmt.Errorf("xhsapp: signer bridge: %w", ctx.Err())
	case <-timer.C:
		b.kill()
		b.broken = fmt.Errorf("xhsapp: signer bridge timed out after %s", b.timeout)
		return nil, b.broken
	case res := <-ch:
		if res.err != nil {
			b.broken = fmt.Errorf("xhsapp: signer process closed the connection: %w (stderr: %s)", res.err, strings.TrimSpace(b.stderr.String()))
			return nil, b.broken
		}
		var resp bridgeResponse
		if err := json.Unmarshal(bytes.TrimSpace(res.line), &resp); err != nil {
			b.broken = fmt.Errorf("xhsapp: signer bridge returned invalid JSON: %w", err)
			return nil, b.broken
		}
		if !resp.OK {
			msg := strings.TrimSpace(resp.Error)
			if msg == "" {
				msg = "unknown signer error"
			}
			return nil, fmt.Errorf("xhsapp: signer error: %s", msg)
		}
		if resp.State != nil && resp.State.Prefs != nil {
			b.state = make(map[string]string, len(resp.State.Prefs))
			for k, v := range resp.State.Prefs {
				b.state[k] = v
			}
		}
		return &resp, nil
	}
}

// HMAC returns the latest main_hmac reported by the native signer, or "".
func (b *BridgeSigner) HMAC() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state["main_hmac"]
}

// State returns a copy of the latest native signer state (SharedPreferences).
func (b *BridgeSigner) State() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.state) == 0 {
		return nil
	}
	out := make(map[string]string, len(b.state))
	for k, v := range b.state {
		out[k] = v
	}
	return out
}

// kill terminates the process; callers must hold b.mu.
func (b *BridgeSigner) kill() {
	if b.cmd == nil || b.cmd.Process == nil {
		return
	}
	_ = b.cmd.Process.Kill()
	_ = b.cmd.Wait()
}

// tailBuffer keeps the last max bytes written to it (signer stderr).
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
