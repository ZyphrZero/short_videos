package douyin

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	cdpWSGUID             = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxCDPFrameBytes      = 16 << 20 // 16 MiB cap for large comment trees
	cdpStartupTimeout     = 12 * time.Second
	defaultCDPEvalTimeout = 45 * time.Second
	cdpPageReadyBudget    = 12 * time.Second
)

var (
	// ErrBrowserNotFound indicates no local Chrome, Chromium, or Edge binary was found.
	ErrBrowserNotFound = errors.New("douyin: local Chrome/Edge browser executable not found (set DOUYIN_BROWSER_BIN)")
	// ErrCDPClosed indicates the local DevTools WebSocket connection is closed.
	ErrCDPClosed = errors.New("douyin: CDP websocket connection closed")
	// ErrCaptchaRequired indicates Douyin presented a real visible CAPTCHA / security verification gate.
	ErrCaptchaRequired = errors.New("douyin: upstream security verification (CAPTCHA) required")
)

// DiscoverBrowserBinary locates a local Chrome, Chromium, or Microsoft Edge executable.
func DiscoverBrowserBinary(preferred string) (string, error) {
	return findBrowserBinary(preferred)
}

// findBrowserBinary locates a local Chrome, Chromium, or Microsoft Edge executable,
// checking preferred, DOUYIN_BROWSER_BIN, and standard OS installation paths.
func findBrowserBinary(preferred string) (string, error) {
	if p := strings.TrimSpace(preferred); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
		if resolved, err := exec.LookPath(p); err == nil {
			return resolved, nil
		}
		return "", fmt.Errorf("%w: %q", ErrBrowserNotFound, p)
	}
	if envBin := strings.TrimSpace(os.Getenv("DOUYIN_BROWSER_BIN")); envBin != "" {
		if st, err := os.Stat(envBin); err == nil && !st.IsDir() {
			return envBin, nil
		}
		if resolved, err := exec.LookPath(envBin); err == nil {
			return resolved, nil
		}
	}

	var candidates []string
	switch runtime.GOOS {
	case "windows":
		for _, envDir := range []string{
			os.Getenv("PROGRAMFILES"),
			os.Getenv("PROGRAMFILES(X86)"),
			os.Getenv("LOCALAPPDATA"),
		} {
			if strings.TrimSpace(envDir) == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(envDir, "Google", "Chrome", "Application", "chrome.exe"),
				filepath.Join(envDir, "Microsoft", "Edge", "Application", "msedge.exe"),
				filepath.Join(envDir, "Chromium", "Application", "chrome.exe"),
			)
		}
		candidates = append(candidates,
			`C:\Program Files\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
			`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
		)
	case "darwin":
		candidates = append(candidates,
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		)
	default:
		for _, binName := range []string{
			"google-chrome",
			"google-chrome-stable",
			"chromium",
			"chromium-browser",
			"microsoft-edge",
			"microsoft-edge-stable",
		} {
			if resolved, err := exec.LookPath(binName); err == nil {
				return resolved, nil
			}
		}
	}

	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", ErrBrowserNotFound
}

// CDPCookie represents a browser cookie transferred via CDP Network.getCookies / Network.setCookies.
type CDPCookie struct {
	Name     string  `json:"name"`
	Value    string  `json:"value"`
	Domain   string  `json:"domain"`
	Path     string  `json:"path"`
	Expires  float64 `json:"expires,omitempty"`
	HTTPOnly bool    `json:"httpOnly,omitempty"`
	Secure   bool    `json:"secure,omitempty"`
	SameSite string  `json:"sameSite,omitempty"`
}

type cdpCookie = CDPCookie

// browserPageHandle abstracts a headless CDP tab so unit tests can run hermetically offline.
type browserPageHandle interface {
	Navigate(ctx context.Context, targetURL string) error
	EvalString(ctx context.Context, expression string, awaitPromise bool) (string, error)
	GetCookies(ctx context.Context, urls []string) ([]cdpCookie, error)
	SetCookies(ctx context.Context, cookies []cdpCookie) error
	Close()
}

// browserNewDocumentScriptInstaller is an optional capability on browserPageHandle for pre-navigation
// CDP Page.addScriptToEvaluateOnNewDocument injection.
type browserNewDocumentScriptInstaller interface {
	AddScriptOnNewDocument(ctx context.Context, source string) error
}

type browserLauncherFunc func(ctx context.Context, browserBin, initialURL string) (browserPageHandle, error)

func newDefaultBrowserLauncher(browserProxy string) browserLauncherFunc {
	return func(ctx context.Context, browserBin, initialURL string) (browserPageHandle, error) {
		return launchHeadlessCDP(ctx, browserBin, browserProxy, initialURL)
	}
}

// CDPEvalConfig configures an isolated one-shot JavaScript evaluation on a Douyin Web page via headless CDP.
type CDPEvalConfig struct {
	BrowserBin   string
	BrowserProxy string
	TargetURL    string
	CookieHeader string
	Cookies      []CDPCookie
	EvalJS       string
	Timeout      time.Duration
	Launcher     browserLauncherFunc
}

const jsCheckDouyinPageReadyAndCaptcha = `(() => {
	const captchaNodes = document.querySelectorAll('.captcha_verify_container, #captcha_container');
	for (const el of captchaNodes) {
		if (el && el.id !== 'nocaptcha-container' && el.offsetWidth > 10 && el.offsetHeight > 10) {
			return JSON.stringify({ ready: true, captcha: true });
		}
	}
	const href = String(location.href || '');
	if (!href || href === 'about:blank') {
		return JSON.stringify({ ready: false, captcha: false });
	}
	const state = String(document.readyState || '');
	const hasBdms = Boolean(window.bdms);
	const fetchWrapped = typeof window.fetch === 'function' && !String(window.fetch).includes('[native code]');
	const ready = state === 'complete' && hasBdms && fetchWrapped;
	return JSON.stringify({ ready, captcha: false });
})()`

// EvalInDouyinPage launches an ephemeral headless browser tab (`about:blank`), optionally injects
// sanitized `.douyin.com` cookies when CookieHeader is non-empty and TargetURL is an allowlisted
// Douyin credential host, navigates to TargetURL, checks for any real visible CAPTCHA DOM (excluding
// Douyin's hidden 0x0 `#nocaptcha-container`), evaluates async Promise JS (`awaitPromise: true`),
// and always terminates the browser and deletes its temporary `--user-data-dir`.
func EvalInDouyinPage(ctx context.Context, cfg CDPEvalConfig) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	targetURL := strings.TrimSpace(cfg.TargetURL)
	if targetURL == "" {
		return "", errors.New("douyin: empty CDP target URL")
	}
	evalJS := strings.TrimSpace(cfg.EvalJS)
	if evalJS == "" {
		return "", errors.New("douyin: empty CDP EvalJS expression")
	}

	if cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	} else if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultCDPEvalTimeout)
		defer cancel()
	}

	launcher := cfg.Launcher
	if launcher == nil {
		launcher = newDefaultBrowserLauncher(cfg.BrowserProxy)
	}

	page, err := launcher(ctx, cfg.BrowserBin, "about:blank")
	if err != nil {
		return "", err
	}
	defer page.Close()

	if shareurl.AllowsCredentials("douyin", targetURL) {
		var cookies []CDPCookie
		if len(cfg.Cookies) > 0 {
			cookies = sanitizeDouyinCDPCookiesForInjection(cfg.Cookies, targetURL)
		} else if rawCookie := strings.TrimSpace(cfg.CookieHeader); rawCookie != "" {
			cookies = parseDouyinCookieHeaderToCDPCookies(rawCookie, ".douyin.com")
		}
		if len(cookies) > 0 {
			if err := page.SetCookies(ctx, cookies); err != nil {
				return "", err
			}
		}
	}

	if err := page.Navigate(ctx, targetURL); err != nil {
		return "", err
	}

	var out string
	for attempt := 0; attempt <= 2; attempt++ {
		if err := waitDouyinPageReadyNoCaptcha(ctx, page); err != nil {
			return "", err
		}
		var evalErr error
		out, evalErr = page.EvalString(ctx, evalJS, true)
		if evalErr == nil {
			break
		}
		if attempt < 2 && ctx.Err() == nil && isTransientCDPNavigationContextError(evalErr) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
			continue
		}
		return "", evalErr
	}

	// If EvalJS returned a valid JSON payload (e.g. partial comments collected before an in-loop
	// visible CAPTCHA halted pagination), return it intact rather than letting a post-eval DOM
	// check discard already-fetched data.
	if trimmed := strings.TrimSpace(out); trimmed != "" && json.Valid([]byte(trimmed)) {
		return out, nil
	}

	// Post-check visible CAPTCHA DOM when EvalJS returned empty or non-JSON output.
	if err := checkDouyinVisibleCaptchaOnce(ctx, page); err != nil {
		return "", err
	}

	return out, nil
}

func isTransientCDPNavigationContextError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "execution context was destroyed") ||
		strings.Contains(msg, "cannot find context") ||
		strings.Contains(msg, "inspected target navigated")
}

type douyinPageReadyProbe struct {
	Ready   *bool `json:"ready"`
	Captcha bool  `json:"captcha"`
}

func waitDouyinPageReadyNoCaptcha(ctx context.Context, page browserPageHandle) error {
	deadline := time.Now().Add(cdpPageReadyBudget)
	for {
		raw, err := page.EvalString(ctx, jsCheckDouyinPageReadyAndCaptcha, false)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Transient navigation / context swap (e.g. /video/<id> -> /note/<id>); retry within budget.
			if time.Now().After(deadline) {
				return nil
			}
		} else if trimmed := strings.TrimSpace(raw); trimmed != "" {
			var probe douyinPageReadyProbe
			if json.Unmarshal([]byte(trimmed), &probe) == nil {
				if probe.Captcha {
					return contract.WrapError(contract.CodeTooManyRequests, "触发抖音安全验证拦截，请稍后重试", ErrCaptchaRequired)
				}
				// When Ready is nil (e.g. minimal mock returning "{}") or explicitly true, proceed immediately.
				if probe.Ready == nil || *probe.Ready {
					return nil
				}
			} else {
				// Non-JSON mock output -> proceed directly to main EvalJS.
				return nil
			}
		} else {
			return nil
		}

		if time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func checkDouyinVisibleCaptchaOnce(ctx context.Context, page browserPageHandle) error {
	raw, err := page.EvalString(ctx, jsCheckDouyinPageReadyAndCaptcha, false)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil
	}
	var probe douyinPageReadyProbe
	if json.Unmarshal([]byte(raw), &probe) == nil && probe.Captcha {
		return contract.WrapError(contract.CodeTooManyRequests, "触发抖音安全验证拦截，请稍后重试", ErrCaptchaRequired)
	}
	return nil
}

// cdpBrowserSession manages one ephemeral headless Chromium process and its primary page target CDP connection.
type cdpBrowserSession struct {
	cmd        *exec.Cmd
	procGroup  *cdpProcessGroup
	profileDir string
	port       int
	ws         *cdpWSConn
	waitDone   chan struct{}
	closeOnce  sync.Once
}

func resolveDouyinBrowserProxyArgs(explicit string) (args []string, stripProxyEnv bool) {
	val := strings.TrimSpace(explicit)
	if val == "" {
		val = strings.TrimSpace(os.Getenv("DOUYIN_BROWSER_PROXY"))
	}
	lower := strings.ToLower(val)
	switch lower {
	case "", "direct", "none", "off":
		// Match httpx's default direct connection so host OS/Clash proxies do not interfere with Douyin login/comments.
		return []string{"--no-proxy-server"}, true
	case "system", "auto":
		return nil, false
	default:
		return []string{"--proxy-server=" + val}, false
	}
}

func douyinEnvWithoutProxyVars(base []string) []string {
	out := make([]string, 0, len(base))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "http_proxy", "https_proxy", "all_proxy":
			continue
		default:
			out = append(out, entry)
		}
	}
	return out
}

func launchHeadlessCDP(ctx context.Context, browserBin, browserProxy, initialURL string) (*cdpBrowserSession, error) {
	binPath, err := findBrowserBinary(browserBin)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(initialURL) == "" {
		initialURL = "about:blank"
	}

	port, err := pickFreeCDPLoopbackPort()
	if err != nil {
		return nil, fmt.Errorf("douyin: allocate loopback port: %w", err)
	}

	profileDir, err := os.MkdirTemp("", "sv_dy_cdp_*")
	if err != nil {
		return nil, fmt.Errorf("douyin: create temp browser profile: %w", err)
	}

	proxyArgs, stripProxyEnv := resolveDouyinBrowserProxyArgs(browserProxy)
	args := []string{
		"--headless=new",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--remote-debugging-address=127.0.0.1",
		"--remote-allow-origins=*",
		"--user-data-dir=" + profileDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-sync",
		"--disable-extensions",
		"--disable-popup-blocking",
		"--disable-gpu",
		"--disable-crash-reporter",
		"--mute-audio",
		"--window-size=1440,900",
		"--user-agent=Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		"--disable-blink-features=AutomationControlled",
	}
	args = append(args, proxyArgs...)
	args = append(args, initialURL)

	// Detach from caller's short request ctx so QR polling sessions survive across HTTP calls;
	// explicit Close() or TTL reaper always terminates the subprocess tree and removes profileDir.
	cmd := exec.Command(binPath, args...)
	prepareCDPCommand(cmd)
	if stripProxyEnv {
		cmd.Env = douyinEnvWithoutProxyVars(os.Environ())
	}
	if startErr := cmd.Start(); startErr != nil {
		_ = os.RemoveAll(profileDir)
		return nil, fmt.Errorf("douyin: start headless browser: %w", startErr)
	}

	// Bind the browser process tree before waiting/reaping so every spawned child inherits the group.
	procGroup := attachCDPProcessTree(cmd)

	waitDone := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(waitDone)
	}()

	sess := &cdpBrowserSession{
		cmd:        cmd,
		procGroup:  procGroup,
		profileDir: profileDir,
		port:       port,
		waitDone:   waitDone,
	}

	startCtx, cancel := context.WithTimeout(ctx, cdpStartupTimeout)
	defer cancel()

	wsURL, waitErr := waitForCDPPageWebSocket(startCtx, port)
	if waitErr != nil {
		sess.Close()
		return nil, waitErr
	}

	wsConn, dialErr := dialCDPWebSocket(startCtx, wsURL)
	if dialErr != nil {
		sess.Close()
		return nil, dialErr
	}
	sess.ws = wsConn

	_, _ = sess.Call(startCtx, "Page.enable", nil)
	_, _ = sess.Call(startCtx, "Network.enable", nil)
	return sess, nil
}

func (s *cdpBrowserSession) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if s == nil || s.ws == nil {
		return nil, ErrCDPClosed
	}
	return s.ws.Call(ctx, method, params)
}

func (s *cdpBrowserSession) Navigate(ctx context.Context, targetURL string) error {
	_, err := s.Call(ctx, "Page.navigate", map[string]any{"url": targetURL})
	return err
}

func (s *cdpBrowserSession) AddScriptOnNewDocument(ctx context.Context, source string) error {
	if strings.TrimSpace(source) == "" {
		return nil
	}
	_, err := s.Call(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": source})
	return err
}

func (s *cdpBrowserSession) EvalString(ctx context.Context, expression string, awaitPromise bool) (string, error) {
	raw, err := s.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
		"awaitPromise":  awaitPromise,
	})
	if err != nil {
		return "", err
	}
	var resp struct {
		Result struct {
			Type  string          `json:"type"`
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", err
	}
	if resp.ExceptionDetails != nil {
		return "", fmt.Errorf("douyin: CDP JS exception: %s", resp.ExceptionDetails.Text)
	}
	if len(resp.Result.Value) == 0 || string(resp.Result.Value) == "null" {
		return "", nil
	}
	if resp.Result.Value[0] == '"' {
		var str string
		if err := json.Unmarshal(resp.Result.Value, &str); err == nil {
			return str, nil
		}
	}
	return string(resp.Result.Value), nil
}

func (s *cdpBrowserSession) GetCookies(ctx context.Context, urls []string) ([]cdpCookie, error) {
	params := map[string]any{}
	if len(urls) > 0 {
		params["urls"] = urls
	}
	raw, err := s.Call(ctx, "Network.getCookies", params)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Cookies []cdpCookie `json:"cookies"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return resp.Cookies, nil
}

func (s *cdpBrowserSession) SetCookies(ctx context.Context, cookies []cdpCookie) error {
	if len(cookies) == 0 {
		return nil
	}
	_, err := s.Call(ctx, "Network.setCookies", map[string]any{
		"cookies": cookies,
	})
	return err
}

func (s *cdpBrowserSession) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		sentBrowserClose := false
		if s.ws != nil {
			if !s.ws.closed.Load() {
				closeCtx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
				_, err := s.ws.Call(closeCtx, "Browser.close", nil)
				if err == nil || errors.Is(err, ErrCDPClosed) || errors.Is(err, io.EOF) {
					sentBrowserClose = true
				}
				cancel()
			}
			_ = s.ws.Close()
		}
		if s.cmd != nil && s.cmd.Process != nil {
			exited := false
			if sentBrowserClose && s.waitDone != nil {
				select {
				case <-s.waitDone:
					exited = true
				case <-time.After(2 * time.Second):
				}
			}
			if !exited {
				s.procGroup.KillTree(s.cmd)
				if s.waitDone != nil {
					select {
					case <-s.waitDone:
					case <-time.After(2 * time.Second):
					}
				}
			}
		}
		if s.procGroup != nil {
			s.procGroup.Close()
		}
		if s.profileDir != "" {
			removeDirWithBackoff(s.profileDir, 2*time.Second)
		}
	})
}

func removeDirWithBackoff(dir string, maxWait time.Duration) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	if err := os.RemoveAll(dir); err == nil || os.IsNotExist(err) {
		return
	}
	deadline := time.Now().Add(maxWait)
	delay := 50 * time.Millisecond
	for time.Now().Before(deadline) {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		sleepDur := delay
		if sleepDur > rem {
			sleepDur = rem
		}
		time.Sleep(sleepDur)
		if err := os.RemoveAll(dir); err == nil || os.IsNotExist(err) {
			return
		}
		if delay < 250*time.Millisecond {
			delay += 50 * time.Millisecond
		}
	}
	_ = os.RemoveAll(dir)
}

func pickFreeCDPLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return 0, errors.New("unexpected listener address type")
	}
	return addr.Port, nil
}

func waitForCDPPageWebSocket(ctx context.Context, port int) (string, error) {
	listURL := fmt.Sprintf("http://127.0.0.1:%d/json/list", port)
	hc := &http.Client{Timeout: 1500 * time.Millisecond}

	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err != nil {
			return "", err
		}
		resp, err := hc.Do(req)
		if err == nil {
			body, rErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			if rErr == nil && resp.StatusCode == http.StatusOK {
				var targets []struct {
					Type                 string `json:"type"`
					WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
				}
				if json.Unmarshal(body, &targets) == nil {
					for _, t := range targets {
						if t.Type == "page" && strings.HasPrefix(t.WebSocketDebuggerURL, "ws://127.0.0.1:") {
							return t.WebSocketDebuggerURL, nil
						}
					}
				}
			}
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("douyin: timed out waiting for headless browser DevTools endpoint: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// --- Minimal Pure-Stdlib RFC 6455 Loopback WebSocket RPC Client for CDP ---

type cdpWSConn struct {
	conn    net.Conn
	br      *bufio.Reader
	writeMu sync.Mutex
	callMu  sync.Mutex // serializes CDP RPC calls on a single page session cleanly
	nextID  atomic.Int64
	closed  atomic.Bool
}

func dialCDPWebSocket(ctx context.Context, wsURL string) (*cdpWSConn, error) {
	u, err := url.Parse(wsURL)
	if err != nil || u.Scheme != "ws" {
		return nil, fmt.Errorf("douyin: invalid CDP ws URL %q", wsURL)
	}
	// Strictly enforce loopback-only CDP connections.
	host := u.Hostname()
	if host != "127.0.0.1" && host != "localhost" {
		return nil, fmt.Errorf("douyin: refusing non-loopback CDP host %q", host)
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, err
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	handshake := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		path, u.Host, secKey,
	)

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	if _, err := io.WriteString(conn, handshake); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 64*1024)
	reqDummy, _ := http.NewRequest(http.MethodGet, "http://"+u.Host+path, nil)
	resp, err := http.ReadResponse(br, reqDummy)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, fmt.Errorf("douyin: CDP websocket upgrade failed with HTTP %d", resp.StatusCode)
	}

	sum := sha1.Sum([]byte(secKey + cdpWSGUID))
	wantAccept := base64.StdEncoding.EncodeToString(sum[:])
	if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")), wantAccept) {
		_ = conn.Close()
		return nil, errors.New("douyin: CDP websocket Sec-WebSocket-Accept mismatch")
	}

	_ = conn.SetDeadline(time.Time{})
	return &cdpWSConn{
		conn: conn,
		br:   br,
	}, nil
}

func (w *cdpWSConn) Close() error {
	if w == nil {
		return nil
	}
	if w.closed.Swap(true) {
		return nil
	}
	return w.conn.Close()
}

func (w *cdpWSConn) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if w == nil || w.closed.Load() {
		return nil, ErrCDPClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.callMu.Lock()
	defer w.callMu.Unlock()

	if w.closed.Load() {
		return nil, ErrCDPClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	id := w.nextID.Add(1)
	if params == nil {
		params = map[string]any{}
	}
	reqBytes, err := json.Marshal(map[string]any{
		"id":     id,
		"method": method,
		"params": params,
	})
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(20 * time.Second)
	if d, ok := ctx.Deadline(); ok {
		deadline = d
	}
	_ = w.conn.SetDeadline(deadline)

	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		_ = w.conn.SetDeadline(time.Now())
	})
	defer func() {
		if !stopCancel() {
			<-cancelDone
		}
		if !w.closed.Load() {
			_ = w.conn.SetDeadline(time.Time{})
		}
	}()

	if err := w.writeFrame(0x1, reqBytes); err != nil {
		_ = w.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	for {
		msgBytes, err := w.readMessage()
		if err != nil {
			_ = w.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		var env struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(msgBytes, &env); err != nil {
			continue
		}
		if env.ID != id {
			continue
		}
		if env.Error != nil {
			return nil, fmt.Errorf("douyin: CDP %s error (%d): %s", method, env.Error.Code, env.Error.Message)
		}
		return env.Result, nil
	}
}

func (w *cdpWSConn) writeFrame(opcode byte, payload []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	var maskKey [4]byte
	if _, err := rand.Read(maskKey[:]); err != nil {
		return err
	}

	n := len(payload)
	hdr := make([]byte, 0, 14)
	hdr = append(hdr, 0x80|(opcode&0x0F))
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 65535:
		hdr = append(hdr, 0x80|126, 0, 0)
		binary.BigEndian.PutUint16(hdr[len(hdr)-2:], uint16(n))
	default:
		hdr = append(hdr, 0x80|127, 0, 0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint64(hdr[len(hdr)-8:], uint64(n))
	}
	hdr = append(hdr, maskKey[:]...)

	frame := make([]byte, len(hdr)+n)
	copy(frame, hdr)
	for i := 0; i < n; i++ {
		frame[len(hdr)+i] = payload[i] ^ maskKey[i%4]
	}
	_, err := w.conn.Write(frame)
	return err
}

func (w *cdpWSConn) readMessage() ([]byte, error) {
	var assembled []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(w.br, h[:]); err != nil {
			return nil, err
		}
		fin := (h[0] & 0x80) != 0
		opcode := h[0] & 0x0F
		masked := (h[1] & 0x80) != 0
		length := uint64(h[1] & 0x7F)

		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(w.br, ext[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}

		if length > maxCDPFrameBytes || uint64(len(assembled))+length > maxCDPFrameBytes {
			return nil, errors.New("douyin: CDP frame exceeded 16 MiB safety limit")
		}

		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(w.br, maskKey[:]); err != nil {
				return nil, err
			}
		}

		chunk := make([]byte, int(length))
		if _, err := io.ReadFull(w.br, chunk); err != nil {
			return nil, err
		}
		if masked {
			for i := range chunk {
				chunk[i] ^= maskKey[i%4]
			}
		}

		switch opcode {
		case 0x8: // Close
			_ = w.Close()
			return nil, ErrCDPClosed
		case 0x9: // Ping -> reply Pong
			if err := w.writeFrame(0xA, chunk); err != nil {
				return nil, err
			}
			continue
		case 0xA: // Pong
			continue
		case 0x0, 0x1, 0x2:
			assembled = append(assembled, chunk...)
			if fin {
				return assembled, nil
			}
		default:
			if fin {
				return assembled, nil
			}
		}
	}
}
