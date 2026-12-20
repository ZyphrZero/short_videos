package douyin

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
)

type mockDouyinBrowserPage struct {
	mu           sync.Mutex
	currentURL   string
	navHistory   []string
	initScripts  []string
	setCookies   []CDPCookie
	liveCookies  []CDPCookie
	qrStatusStep int
	closed       atomic.Bool
	closeDelay   time.Duration
	evalHandler  func(currentURL, expr string, awaitPromise bool) (string, error)
	cookieErr    error
}

func (m *mockDouyinBrowserPage) AddScriptOnNewDocument(_ context.Context, source string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.initScripts = append(m.initScripts, source)
	return nil
}

func (m *mockDouyinBrowserPage) Navigate(_ context.Context, targetURL string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.currentURL = targetURL
	m.navHistory = append(m.navHistory, targetURL)
	return nil
}

func (m *mockDouyinBrowserPage) EvalString(_ context.Context, expression string, awaitPromise bool) (string, error) {
	m.mu.Lock()
	curURL := m.currentURL
	fn := m.evalHandler
	m.mu.Unlock()
	if fn != nil {
		return fn(curURL, expression, awaitPromise)
	}
	return "{}", nil
}

func (m *mockDouyinBrowserPage) GetCookies(_ context.Context, _ []string) ([]CDPCookie, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cookieErr != nil {
		return nil, m.cookieErr
	}
	out := make([]CDPCookie, len(m.liveCookies))
	copy(out, m.liveCookies)
	return out, nil
}

func (m *mockDouyinBrowserPage) SetCookies(_ context.Context, cookies []CDPCookie) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setCookies = append(m.setCookies, cookies...)
	return nil
}

func (m *mockDouyinBrowserPage) Close() {
	if m.closeDelay > 0 {
		time.Sleep(m.closeDelay)
	}
	m.closed.Store(true)
}

func buildRealPNGDataURI(t *testing.T, w, h int, fill color.Color) ([]byte, string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if (x+y)%2 == 0 {
				img.Set(x, y, fill)
			} else {
				img.Set(x, y, color.White)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode failed: %v", err)
	}
	raw := buf.Bytes()
	return raw, "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)
}

func waitMockClosed(t *testing.T, mp *mockDouyinBrowserPage) {
	t.Helper()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for !mp.closed.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !mp.closed.Load() {
		t.Fatalf("expected headless browser page to be closed promptly")
	}
}

func TestQRCodeLoginLifecyclePersistenceAndRedaction(t *testing.T) {
	sessionDir := t.TempDir()
	_, tiny22IconURI := buildRealPNGDataURI(t, 22, 22, color.Black)
	_, realQRURI := buildRealPNGDataURI(t, 200, 200, color.Black)
	const secretSessionID = "dy_secret_sessionid_9988776655443322"
	const secretSessionIDSS = "dy_secret_sessionid_ss_112233445566"

	var activeMock *mockDouyinBrowserPage
	var openPolls atomic.Int32
	launcher := func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
		mp := &mockDouyinBrowserPage{
			currentURL: initialURL,
			navHistory: []string{initialURL},
			// Populate all real-world Douyin guest cookies from #7 to verify zero false-positive login detection.
			liveCookies: []CDPCookie{
				{Name: "ttwid", Value: "1%7Cguest_ttwid_token", Domain: ".douyin.com", Path: "/", Secure: true},
				{Name: "odin_tt", Value: "guest_odin_tt_hex", Domain: ".douyin.com", Path: "/"},
				{Name: "passport_csrf_token", Value: "guest_csrf_1", Domain: ".douyin.com", Path: "/"},
				{Name: "passport_csrf_token_default", Value: "guest_csrf_2", Domain: ".douyin.com", Path: "/"},
				{Name: "__ac_nonce", Value: "06789abc", Domain: ".douyin.com", Path: "/"},
				{Name: "__ac_signature", Value: "_02B4Z6wo00f01", Domain: ".douyin.com", Path: "/"},
				{Name: "s_v_web_id", Value: "verify_guest_sv", Domain: ".douyin.com", Path: "/"},
				{Name: "UIFID_TEMP", Value: "guest_uifid", Domain: ".douyin.com", Path: "/"},
				{Name: "web_sign_token", Value: "guest_wst", Domain: ".douyin.com", Path: "/"},
			},
		}
		mp.evalHandler = func(curURL, expr string, awaitPromise bool) (string, error) {
			if awaitPromise && strings.Contains(expr, "/aweme/v1/web/user/profile/self/") {
				return `{
					"status_code": 0,
					"user": {
						"uid": "3847887118146347",
						"nickname": "抖音扫码测试号",
						"avatar_thumb": {
							"url_list": ["http://p11.douyinpic.com/aweme/100x100/test_avatar.jpeg"]
						}
					}
				}`, nil
			}
			// Simulate tick 1 returning a 22x22 icon (which must be rejected) and tick 2 returning the real 200x200 QR PNG.
			if strings.Contains(expr, "window.showAccount") {
				n := openPolls.Add(1)
				if n == 1 {
					return fmt.Sprintf(`{"href":%q,"qr_id":"","qr_status":"","qr_image":%q}`, curURL, tiny22IconURI), nil
				}
				return fmt.Sprintf(`{"href":%q,"qr_id":"089feb66_hl","qr_status":"1","qr_image":%q}`, curURL, realQRURI), nil
			}

			mp.mu.Lock()
			step := mp.qrStatusStep
			mp.mu.Unlock()
			switch step {
			case 0:
				return fmt.Sprintf(`{"href":%q,"qr_id":"089feb66_hl","qr_status":"1","qr_image":%q}`, curURL, realQRURI), nil
			case 1:
				return fmt.Sprintf(`{"href":%q,"qr_id":"089feb66_hl","qr_status":"2","dom_scanned":true}`, curURL), nil
			default:
				return fmt.Sprintf(`{"href":%q,"qr_id":"089feb66_hl","qr_status":"3"}`, curURL), nil
			}
		}
		activeMock = mp
		return mp, nil
	}

	store := newSessionStore(sessionDir)
	coord := newQRAuthCoordinatorWithLauncher(store, "", "", launcher)
	t.Cleanup(func() { _ = coord.Close() })

	ctx := context.Background()
	created, err := coord.CreateQRCode(ctx, "")
	if err != nil {
		t.Fatalf("CreateQRCode failed: %v", err)
	}
	if !strings.HasPrefix(created.SessionID, "dy_qr_") || created.Site != "douyin.com" || created.Status != "waiting" || created.QRID != "089feb66_hl" {
		t.Fatalf("unexpected CreateQRCode result: %+v", created)
	}
	if !strings.HasPrefix(created.ImageURL, "/api/v1/auth/douyin/qrcode/image?session_id=dy_qr_") {
		t.Fatalf("unexpected image_url: %q", created.ImageURL)
	}
	if created.ExpiresIn != int(qrPendingTTL.Seconds()) {
		t.Fatalf("expected expires_in=%d, got %d", int(qrPendingTTL.Seconds()), created.ExpiresIn)
	}
	if len(activeMock.initScripts) != 1 || !strings.Contains(activeMock.initScripts[0], "ensureMonitor") {
		t.Fatalf("expected pre-navigation AddScriptOnNewDocument monitor hook installed, got %d scripts", len(activeMock.initScripts))
	}
	if openPolls.Load() < 2 {
		t.Fatalf("expected 22x22 icon on first poll to be rejected, openPolls=%d", openPolls.Load())
	}

	// Verify quiet-zone padded PNG dimensions: 200x200 + 2*20px quiet zone = 240x240 (>= 160x160).
	gotPNG, err := coord.GetQRCodeImage(created.SessionID)
	if err != nil {
		t.Fatalf("GetQRCodeImage failed: %v", err)
	}
	imgCfg, err := png.DecodeConfig(bytes.NewReader(gotPNG))
	if err != nil || imgCfg.Width != 240 || imgCfg.Height != 240 {
		t.Fatalf("expected 240x240 quiet-zone padded QR PNG, got cfg=%+v err=%v", imgCfg, err)
	}

	// Step 0 -> waiting (guest cookies MUST NOT be treated as logged in, and padded vs raw URI MUST NOT trigger auto-rotation expiry!)
	stWaiting, err := coord.GetQRCodeStatus(ctx, created.SessionID)
	if err != nil || stWaiting.Status != "waiting" || stWaiting.LoggedIn {
		t.Fatalf("expected waiting status, got err=%v st=%+v", err, stWaiting)
	}
	if stWaiting.StatusMessage() == "" || stWaiting.StatusMessage() != stWaiting.Message {
		t.Fatalf("StatusMessage() mismatch: got %q want %q", stWaiting.StatusMessage(), stWaiting.Message)
	}
	var nilStatus *QRCodeStatusResult
	if nilStatus.StatusMessage() != "" {
		t.Fatalf("expected empty StatusMessage on nil receiver")
	}

	// Step 1 -> scanned (extends expires_in once by ~60s for phone confirmation)
	activeMock.mu.Lock()
	activeMock.qrStatusStep = 1
	activeMock.mu.Unlock()
	stScanned, err := coord.GetQRCodeStatus(ctx, created.SessionID)
	if err != nil || stScanned.Status != "scanned" || stScanned.LoggedIn {
		t.Fatalf("expected scanned status, got err=%v st=%+v", err, stScanned)
	}
	if stScanned.ExpiresIn <= int(qrPendingTTL.Seconds()) || stScanned.ExpiresIn > int((qrPendingTTL+qrScannedExtension).Seconds()) {
		t.Fatalf("expected scanned transition to extend expires_in once by 60s, got %d", stScanned.ExpiresIn)
	}
	stScanned2, err := coord.GetQRCodeStatus(ctx, created.SessionID)
	if err != nil || stScanned2.Status != "scanned" || stScanned2.ExpiresIn > stScanned.ExpiresIn {
		t.Fatalf("expected second scanned poll NOT to extend deadline again, first=%d second=%d err=%v", stScanned.ExpiresIn, stScanned2.ExpiresIn, err)
	}

	// Step 2 -> confirmed with `.douyin.com` sessionid + sessionid_ss
	activeMock.mu.Lock()
	activeMock.qrStatusStep = 2
	activeMock.liveCookies = append(activeMock.liveCookies,
		CDPCookie{Name: "sessionid", Value: secretSessionID, Domain: ".douyin.com", Path: "/", HTTPOnly: true, Secure: true},
		CDPCookie{Name: "sessionid_ss", Value: secretSessionIDSS, Domain: ".douyin.com", Path: "/", HTTPOnly: true, Secure: true},
		CDPCookie{Name: "LOGIN_STATUS", Value: "1", Domain: ".douyin.com", Path: "/", Secure: true},
		// Foreign domain cookie must never be persisted!
		CDPCookie{Name: "sessionid", Value: "foreign_evil_token", Domain: ".evil.example.com", Path: "/"},
	)
	activeMock.mu.Unlock()

	stConfirmed, err := coord.GetQRCodeStatus(ctx, created.SessionID)
	if err != nil || stConfirmed.Status != "confirmed" || !stConfirmed.LoggedIn || stConfirmed.Session == nil {
		t.Fatalf("expected confirmed status with session summary, got err=%v st=%+v", err, stConfirmed)
	}
	if stConfirmed.Session.User == nil ||
		stConfirmed.Session.User.UserID != "3847887118146347" ||
		stConfirmed.Session.User.Nickname != "抖音扫码测试号" ||
		stConfirmed.Session.User.Avatar != "https://p11.douyinpic.com/aweme/100x100/test_avatar.jpeg" {
		t.Fatalf("unexpected confirmed user summary: %+v", stConfirmed.Session.User)
	}
	waitMockClosed(t, activeMock)

	// SECURITY INVARIANT: Raw Cookie/session values MUST NEVER appear in any API response JSON.
	rawCreateJSON, _ := json.Marshal(created)
	rawStatusJSON, _ := json.Marshal(stConfirmed)
	rawInfoJSON, _ := json.Marshal(store.Info(""))
	for _, secret := range []string{secretSessionID, secretSessionIDSS, "guest_ttwid_token", "foreign_evil_token"} {
		if bytes.Contains(rawCreateJSON, []byte(secret)) ||
			bytes.Contains(rawStatusJSON, []byte(secret)) ||
			bytes.Contains(rawInfoJSON, []byte(secret)) {
			t.Fatalf("SECURITY VIOLATION: raw cookie value %q leaked in JSON output", secret)
		}
	}

	// Verify restricted disk file persistence & POSIX permissions
	persistedFile := filepath.Join(sessionDir, douyinSessionFileName)
	fi, err := os.Stat(persistedFile)
	if err != nil {
		t.Fatalf("expected persisted session file at %s: %v", persistedFile, err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on web_session.json, got %o", fi.Mode().Perm())
	}

	// Reload a brand-new SessionStore from disk and verify credential boundary gating
	reloaded := NewSessionStore(sessionDir)
	reloadedInfo := reloaded.Info("")
	if !reloadedInfo.LoggedIn || !reloadedInfo.Persisted || reloadedInfo.PrimaryScope != "douyin.com" {
		t.Fatalf("expected reloaded SessionStore to restore douyin.com session, got %+v", reloadedInfo)
	}

	// Allowed HTTPS credential hosts matching RFC 6265 `.douyin.com` domain cookies
	for _, allowedURL := range []string{
		"https://www.douyin.com/video/7720936093516518507",
		"https://douyin.com/",
		"https://m.douyin.com/share/video/7720936093516518507",
	} {
		hdr := reloaded.CookieHeaderForURL(allowedURL)
		if !strings.Contains(hdr, "sessionid="+secretSessionID) {
			t.Fatalf("expected sessionid cookie for allowed URL %q, got %q", allowedURL, hdr)
		}
		if strings.Contains(hdr, "foreign_evil_token") {
			t.Fatalf("SECURITY VIOLATION: foreign domain cookie persisted: %q", hdr)
		}
	}

	// Forbidden hosts/schemes (short link, plain HTTP, qingtao subdomain, external domain, and cross-domain iesdouyin.com under RFC 6265)
	for _, forbiddenURL := range []string{
		"http://www.douyin.com/video/7720936093516518507",
		"https://v.douyin.com/DEzYDgAQbh8/",
		"https://qingtao.douyin.com/video/7720936093516518507",
		"https://evil.example.com/video/7720936093516518507",
		"https://www.iesdouyin.com/share/note/7720936093516518507",
	} {
		if hdr := reloaded.CookieHeaderForURL(forbiddenURL); hdr != "" {
			t.Fatalf("SECURITY VIOLATION: CookieHeaderForURL leaked credentials to %q: %q", forbiddenURL, hdr)
		}
	}

	// Verify priority order: reqCookie -> SessionStore -> envCookie
	const targetVideoURL = "https://www.douyin.com/video/7720936093516518507"
	if got := ResolveDouyinCookieHeader(targetVideoURL, "sessionid=req_override", reloaded, "sessionid=env_fallback"); got != "sessionid=req_override" {
		t.Fatalf("expected reqCookie priority, got %q", got)
	}
	if got := ResolveDouyinCookieHeader(targetVideoURL, "", reloaded, "sessionid=env_fallback"); !strings.Contains(got, "sessionid="+secretSessionID) {
		t.Fatalf("expected SessionStore second priority, got %q", got)
	}
	if got := ResolveDouyinCookieHeader("https://v.douyin.com/DEzYDgAQbh8/", "sessionid=req_override", reloaded, "sessionid=env_fallback"); got != "" {
		t.Fatalf("expected short link to receive zero cookies even with reqCookie, got %q", got)
	}

	// Logout clears memory AND removes persisted file
	if err := coord.Logout(); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if store.Info("").LoggedIn {
		t.Fatalf("expected LoggedIn=false after Logout")
	}
	if _, statErr := os.Stat(persistedFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected persisted session file removed after Logout, statErr=%v", statErr)
	}
}

func TestQRCodeAutoRotationExpiryEvictionAndVerificationStates(t *testing.T) {
	ctx := context.Background()
	_, qrURI1 := buildRealPNGDataURI(t, 160, 160, color.Black)
	_, qrURI2 := buildRealPNGDataURI(t, 160, 160, color.RGBA{R: 20, G: 20, B: 20, A: 255})

	t.Run("AutoRotatedQRImageMarksSessionExpiredAndClosesBrowser", func(t *testing.T) {
		var rotated atomic.Bool
		var pageRef *mockDouyinBrowserPage
		coord := newQRAuthCoordinatorWithLauncher(newSessionStore(t.TempDir()), "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initURL}
			mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
				activeImg := qrURI1
				if rotated.Load() {
					activeImg = qrURI2
				}
				return fmt.Sprintf(`{"href":%q,"qr_id":"tok_rot_1","qr_status":"1","qr_image":%q}`, curURL, activeImg), nil
			}
			pageRef = mp
			return mp, nil
		})
		t.Cleanup(func() { _ = coord.Close() })

		created, err := coord.CreateQRCode(ctx, "")
		if err != nil {
			t.Fatalf("CreateQRCode failed: %v", err)
		}

		// Before rotation -> waiting
		st1, err := coord.GetQRCodeStatus(ctx, created.SessionID)
		if err != nil || st1.Status != "waiting" {
			t.Fatalf("expected waiting before rotation, got err=%v st=%+v", err, st1)
		}

		// Simulate qr_sdk_bundle_184.js auto-rotating img.src to a new base64 QR code
		rotated.Store(true)
		st2, err := coord.GetQRCodeStatus(ctx, created.SessionID)
		if err != nil || st2.Status != "expired" || st2.LoggedIn {
			t.Fatalf("expected auto-rotated QR to immediately expire session, got err=%v st=%+v", err, st2)
		}
		waitMockClosed(t, pageRef)
	})

	t.Run("RiskBlockedReturnsVerificationRequiredAnd429OnCreate", func(t *testing.T) {
		// 1. RiskBlocked during CreateQRCode -> 429 TooManyRequests + closes browser
		var createPage *mockDouyinBrowserPage
		coordCreateBlocked := newQRAuthCoordinatorWithLauncher(newSessionStore(t.TempDir()), "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initURL}
			mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
				return fmt.Sprintf(`{"href":%q,"risk_blocked":true}`, curURL), nil
			}
			createPage = mp
			return mp, nil
		})
		_, err := coordCreateBlocked.CreateQRCode(ctx, "")
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeTooManyRequests {
			t.Fatalf("expected 429 CodeTooManyRequests on risk-blocked CreateQRCode, got %v", err)
		}
		waitMockClosed(t, createPage)

		// 2. RiskBlocked during GetQRCodeStatus -> verification_required + closes browser
		var riskTriggered atomic.Bool
		var pollPage *mockDouyinBrowserPage
		coordPollBlocked := newQRAuthCoordinatorWithLauncher(newSessionStore(t.TempDir()), "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initURL}
			mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
				if riskTriggered.Load() {
					return fmt.Sprintf(`{"href":%q,"risk_blocked":true}`, curURL), nil
				}
				return fmt.Sprintf(`{"href":%q,"qr_id":"tok_risk","qr_status":"1","qr_image":%q}`, curURL, qrURI1), nil
			}
			pollPage = mp
			return mp, nil
		})
		created, err := coordPollBlocked.CreateQRCode(ctx, "")
		if err != nil {
			t.Fatalf("CreateQRCode failed: %v", err)
		}
		riskTriggered.Store(true)
		st, err := coordPollBlocked.GetQRCodeStatus(ctx, created.SessionID)
		if err != nil || st.Status != "verification_required" || st.LoggedIn {
			t.Fatalf("expected verification_required status, got err=%v st=%+v", err, st)
		}
		waitMockClosed(t, pollPage)
	})

	t.Run("MaxActiveQRSessionsEvictsOldestAndCloseTerminatesAll", func(t *testing.T) {
		var pages []*mockDouyinBrowserPage
		var mu sync.Mutex
		coord := newQRAuthCoordinator(newSessionStore(t.TempDir()), "", "")
		coord.launcher = func(_ context.Context, _, initURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initURL}
			mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
				return fmt.Sprintf(`{"href":%q,"qr_id":"tok_cap","qr_status":"1","qr_image":%q}`, curURL, qrURI1), nil
			}
			mu.Lock()
			pages = append(pages, mp)
			mu.Unlock()
			return mp, nil
		}

		c1, err1 := coord.CreateQRCode(ctx, "")
		c2, err2 := coord.CreateQRCode(ctx, "")
		c3, err3 := coord.CreateQRCode(ctx, "")
		if err1 != nil || err2 != nil || err3 != nil {
			t.Fatalf("CreateQRCode failed: %v / %v / %v", err1, err2, err3)
		}

		// Session 1 must be evicted & closed when session 3 exceeds maxActiveQRSessions (2).
		waitMockClosed(t, pages[0])
		st1, err := coord.GetQRCodeStatus(ctx, c1.SessionID)
		if err != nil || st1.Status != "expired" {
			t.Fatalf("expected evicted session 1 to report expired, got err=%v st=%+v", err, st1)
		}
		if pages[1].closed.Load() || pages[2].closed.Load() {
			t.Fatalf("expected sessions 2 and 3 (%s, %s) to remain open", c2.SessionID, c3.SessionID)
		}

		// Close() must terminate all remaining active browsers.
		if err := coord.Close(); err != nil {
			t.Fatalf("coord.Close() returned error: %v", err)
		}
		waitMockClosed(t, pages[1])
		waitMockClosed(t, pages[2])
	})

	t.Run("CheckQrconnectRefusedAndDOMExpiredMarkSessionExpired", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			payload string
		}{
			{name: "status_4", payload: `{"qr_id":"tok_exp","qr_status":"4"}`},
			{name: "status_refused", payload: `{"qr_id":"tok_exp","qr_status":"refused"}`},
			{name: "dom_expired", payload: `{"qr_id":"tok_exp","qr_status":"1","dom_expired":true}`},
			{name: "qr_id_rotated", payload: `{"qr_id":"tok_exp_new_rotated","qr_status":"1"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var trigger atomic.Bool
				var mpRef *mockDouyinBrowserPage
				coord := newQRAuthCoordinatorWithLauncher(newSessionStore(t.TempDir()), "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
					mp := &mockDouyinBrowserPage{currentURL: initURL}
					mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
						if trigger.Load() {
							return tc.payload, nil
						}
						return fmt.Sprintf(`{"href":%q,"qr_id":"tok_exp","qr_status":"1","qr_image":%q}`, curURL, qrURI1), nil
					}
					mpRef = mp
					return mp, nil
				})
				created, err := coord.CreateQRCode(ctx, "")
				if err != nil {
					t.Fatalf("CreateQRCode failed: %v", err)
				}
				trigger.Store(true)
				st, err := coord.GetQRCodeStatus(ctx, created.SessionID)
				if err != nil || st.Status != "expired" || st.LoggedIn {
					t.Fatalf("expected expired status for %s, got err=%v st=%+v", tc.name, err, st)
				}
				waitMockClosed(t, mpRef)
			})
		}
	})
}

func TestIsAuthenticatedDouyinCookiesAndSessionDirIsolation(t *testing.T) {
	// 1. Guest cookies ONLY must NEVER be classified as authenticated
	guestOnly := []CDPCookie{
		{Name: "ttwid", Value: "1%7Cguest", Domain: ".douyin.com", Path: "/"},
		{Name: "odin_tt", Value: "odin123", Domain: ".douyin.com", Path: "/"},
		{Name: "passport_csrf_token", Value: "csrf123", Domain: ".douyin.com", Path: "/"},
		{Name: "s_v_web_id", Value: "verify_123", Domain: ".douyin.com", Path: "/"},
		{Name: "UIFID_TEMP", Value: "uifid_123", Domain: ".douyin.com", Path: "/"},
	}
	if IsAuthenticatedDouyinCookies(guestOnly) {
		t.Fatalf("guest cookies were falsely classified as authenticated")
	}

	store := NewSessionStore(t.TempDir())
	if err := store.Save(guestOnly, nil); err == nil {
		t.Fatalf("expected SessionStore.Save to reject guest-only cookies")
	}

	// 2. Expired or foreign-domain sessionid must be rejected
	past := float64(time.Now().Add(-10 * time.Minute).Unix())
	if IsAuthenticatedDouyinCookies([]CDPCookie{
		{Name: "sessionid", Value: "expired_tok", Domain: ".douyin.com", Path: "/", Expires: past},
	}) {
		t.Fatalf("expired sessionid was falsely classified as authenticated")
	}
	if IsAuthenticatedDouyinCookies([]CDPCookie{
		{Name: "sessionid", Value: "evil_tok", Domain: ".evil.com", Path: "/"},
	}) {
		t.Fatalf("foreign domain sessionid was falsely classified as authenticated")
	}

	// 3. Valid `.douyin.com` sessionid_ss is accepted
	future := float64(time.Now().Add(24 * time.Hour).Unix())
	validSS := []CDPCookie{
		{Name: "sessionid_ss", Value: "valid_ss_tok_01", Domain: ".douyin.com", Path: "/", Expires: future, HTTPOnly: true, Secure: true},
	}
	if !IsAuthenticatedDouyinCookies(validSS) {
		t.Fatalf("expected valid .douyin.com sessionid_ss to be authenticated")
	}

	// 4. DefaultSessionDir honors DOUYIN_SESSION_DIR and never points inside current repo when unset
	customDir := filepath.Join(t.TempDir(), "custom_dy_sess")
	t.Setenv("DOUYIN_SESSION_DIR", customDir)
	if got := DefaultSessionDir(); got != customDir {
		t.Fatalf("DefaultSessionDir() with env = %q, want %q", got, customDir)
	}
	t.Setenv("DOUYIN_SESSION_DIR", "")
	defDir := DefaultSessionDir()
	cwd, _ := os.Getwd()
	if cwd != "" && strings.HasPrefix(strings.ToLower(filepath.Clean(defDir)), strings.ToLower(filepath.Clean(cwd))) {
		t.Fatalf("DefaultSessionDir() %q must not reside inside repository directory %q", defDir, cwd)
	}
}

func TestEvalInDouyinPageAndNocaptchaContainerExclusion(t *testing.T) {
	// Static audit of JS expressions: `#nocaptcha-container` exclusion & 10x10 visible size threshold
	for name, js := range map[string]string{
		"jsCheckDouyinPageReadyAndCaptcha": jsCheckDouyinPageReadyAndCaptcha,
		"jsOpenAndReadDouyinQRModal":       jsOpenAndReadDouyinQRModal,
		"jsInspectDouyinQRStatus":          jsInspectDouyinQRStatus,
	} {
		if !strings.Contains(js, "nocaptcha-container") || !strings.Contains(js, "offsetWidth > 10") || !strings.Contains(js, "offsetHeight > 10") {
			t.Fatalf("%s missing required #nocaptcha-container exclusion or >10px visibility guard", name)
		}
	}

	ctx := context.Background()

	// 1. Authenticated comment evaluation injects `.douyin.com` cookies on about:blank, navigates, awaits Promise, and closes browser
	var captured *mockDouyinBrowserPage
	out, err := EvalInDouyinPage(ctx, CDPEvalConfig{
		TargetURL:    "https://www.douyin.com/video/7720936093516518507",
		CookieHeader: "sessionid=dy_cmt_sess; ttwid=dy_ttwid\r\n; bad=val;ue",
		EvalJS:       "(async () => JSON.stringify({ok: true, count: 68}))()",
		Timeout:      5 * time.Second,
		Launcher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
			if initialURL != "about:blank" {
				t.Errorf("expected initialURL about:blank before cookie injection, got %q", initialURL)
			}
			mp := &mockDouyinBrowserPage{currentURL: initialURL}
			mp.evalHandler = func(curURL, expr string, awaitPromise bool) (string, error) {
				if !awaitPromise {
					return `{"ready":true,"captcha":false}`, nil
				}
				return `{"ok":true,"count":68}`, nil
			}
			captured = mp
			return mp, nil
		},
	})
	if err != nil || out != `{"ok":true,"count":68}` {
		t.Fatalf("EvalInDouyinPage unexpected result: out=%q err=%v", out, err)
	}
	if captured == nil || !captured.closed.Load() {
		t.Fatalf("expected EvalInDouyinPage to always close browser session")
	}
	if len(captured.setCookies) < 2 || captured.setCookies[0].Domain != ".douyin.com" {
		t.Fatalf("expected .douyin.com cookies injected via Network.setCookies, got %+v", captured.setCookies)
	}
	if len(captured.navHistory) != 1 || captured.navHistory[0] != "https://www.douyin.com/video/7720936093516518507" {
		t.Fatalf("unexpected navigation history: %v", captured.navHistory)
	}

	// 2. Visible CAPTCHA DOM immediately aborts with 429 + ErrCaptchaRequired and closes browser
	var captchaPage *mockDouyinBrowserPage
	_, err = EvalInDouyinPage(ctx, CDPEvalConfig{
		TargetURL: "https://www.douyin.com/video/7720936093516518507",
		EvalJS:    "(async () => 'should-not-run')()",
		Launcher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initialURL}
			mp.evalHandler = func(_, _ string, awaitPromise bool) (string, error) {
				if awaitPromise {
					t.Errorf("EvalJS must NOT run when visible CAPTCHA DOM is detected")
				}
				return `{"ready":true,"captcha":true}`, nil
			}
			captchaPage = mp
			return mp, nil
		},
	})
	if !errors.Is(err, ErrCaptchaRequired) {
		t.Fatalf("expected ErrCaptchaRequired when visible captcha detected, got %v", err)
	}
	if captchaPage == nil || !captchaPage.closed.Load() {
		t.Fatalf("expected browser closed immediately on CAPTCHA detection")
	}

	// 3. ErrBrowserNotFound propagates cleanly for HTTP fallback detection
	_, err = EvalInDouyinPage(ctx, CDPEvalConfig{
		BrowserBin: filepath.Join(t.TempDir(), "nonexistent_chrome_binary"),
		TargetURL:  "https://www.douyin.com/video/7720936093516518507",
		EvalJS:     "1+1",
	})
	if !errors.Is(err, ErrBrowserNotFound) {
		t.Fatalf("expected errors.Is(err, ErrBrowserNotFound), got %v", err)
	}

	// 4. Static audit of WAF bootstrap guard: require window.bdms + wrapped window.fetch (no byted_acrawler/body false-positive)
	if !strings.Contains(jsCheckDouyinPageReadyAndCaptcha, "Boolean(window.bdms)") ||
		!strings.Contains(jsCheckDouyinPageReadyAndCaptcha, "[native code]") ||
		strings.Contains(jsCheckDouyinPageReadyAndCaptcha, "byted_acrawler") ||
		strings.Contains(jsCheckDouyinPageReadyAndCaptcha, "Boolean(document.body)") {
		t.Fatalf("jsCheckDouyinPageReadyAndCaptcha must require window.bdms and wrapped window.fetch: %s", jsCheckDouyinPageReadyAndCaptcha)
	}

	// 5. Transient main-frame navigation context destruction retries waitDouyinPageReadyNoCaptcha + EvalString up to 2 times
	var asyncAttempts atomic.Int32
	var readyProbes atomic.Int32
	var retryPage *mockDouyinBrowserPage
	retryOut, retryErr := EvalInDouyinPage(ctx, CDPEvalConfig{
		TargetURL: "https://www.douyin.com/note/7720936093516518507",
		EvalJS:    "(async () => JSON.stringify({loaded: true}))()",
		Timeout:   5 * time.Second,
		Launcher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initialURL}
			mp.evalHandler = func(_, _ string, awaitPromise bool) (string, error) {
				if !awaitPromise {
					n := readyProbes.Add(1)
					if n == 1 {
						return `{"ready":false,"captcha":false}`, nil
					}
					return `{"ready":true,"captcha":false}`, nil
				}
				switch asyncAttempts.Add(1) {
				case 1:
					return "", errors.New("douyin: CDP Runtime.evaluate error (-32000): Execution context was destroyed.")
				case 2:
					return "", errors.New("douyin: CDP Runtime.evaluate error (-32000): Inspected target navigated or closed")
				default:
					return `{"loaded":true}`, nil
				}
			}
			retryPage = mp
			return mp, nil
		},
	})
	if retryErr != nil || retryOut != `{"loaded":true}` {
		t.Fatalf("expected transient navigation context error to recover on retry, got out=%q err=%v", retryOut, retryErr)
	}
	if asyncAttempts.Load() != 3 {
		t.Fatalf("expected 3 async EvalString attempts (2 transient errors + 1 success), got %d", asyncAttempts.Load())
	}
	if readyProbes.Load() < 4 {
		t.Fatalf("expected readiness probe to re-run across retries + post-captcha check, got %d", readyProbes.Load())
	}
	if retryPage == nil || !retryPage.closed.Load() {
		t.Fatalf("expected browser session closed after retry completion")
	}
}

func TestCDPLoopbackWebSocketRPCProxyAndBrowserDiscovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Non-loopback host MUST be rejected immediately
	if _, err := dialCDPWebSocket(ctx, "ws://evil.example.com:9222/devtools/page/1"); err == nil || !strings.Contains(err.Error(), "non-loopback") {
		t.Fatalf("expected non-loopback CDP URL rejection, got err=%v", err)
	}

	// 2. Spin up minimal RFC 6455 loopback server verifying masked client frames, Ping/Pong, and JSON-RPC Call
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	defer ln.Close()

	pongReceived := make(chan string, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()

		br := bufio.NewReader(conn)
		req, reqErr := http.ReadRequest(br)
		if reqErr != nil {
			return
		}
		secKey := strings.TrimSpace(req.Header.Get("Sec-WebSocket-Key"))
		sum := sha1.Sum([]byte(secKey + cdpWSGUID))
		acceptVal := base64.StdEncoding.EncodeToString(sum[:])

		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", acceptVal)

		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return
		}
		if hdr[1]&0x80 == 0 {
			return // RFC 6455 requires client-to-server frames to be masked
		}
		payloadLen := int(hdr[1] & 0x7f)
		if payloadLen == 126 {
			var ext [2]byte
			_, _ = io.ReadFull(br, ext[:])
			payloadLen = int(binary.BigEndian.Uint16(ext[:]))
		}
		var maskKey [4]byte
		_, _ = io.ReadFull(br, maskKey[:])
		payload := make([]byte, payloadLen)
		_, _ = io.ReadFull(br, payload)
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}

		var rpcReq struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		_ = json.Unmarshal(payload, &rpcReq)

		writeServerFrame := func(opcode byte, body []byte) {
			frame := []byte{0x80 | opcode}
			if len(body) < 126 {
				frame = append(frame, byte(len(body)))
			} else {
				frame = append(frame, 126, byte(len(body)>>8), byte(len(body)))
			}
			frame = append(frame, body...)
			_, _ = conn.Write(frame)
		}

		// Send unsolicited CDP event + Ping frame before matching RPC response
		writeServerFrame(0x1, []byte(`{"method":"Page.loadEventFired","params":{"timestamp":1.23}}`))
		writeServerFrame(0x9, []byte("dy-ping"))

		if _, err := io.ReadFull(br, hdr[:]); err == nil && (hdr[0]&0x0f) == 0xA {
			pLen := int(hdr[1] & 0x7f)
			var mKey [4]byte
			_, _ = io.ReadFull(br, mKey[:])
			pBody := make([]byte, pLen)
			_, _ = io.ReadFull(br, pBody)
			for i := range pBody {
				pBody[i] ^= mKey[i%4]
			}
			pongReceived <- string(pBody)
		}

		respJSON := fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"string","value":"dy-cdp-ok:%s"}}}`, rpcReq.ID, rpcReq.Method)
		writeServerFrame(0x1, []byte(respJSON))
	}()

	wsURL := "ws://" + ln.Addr().String() + "/devtools/page/mock_dy_1"
	ws, err := dialCDPWebSocket(ctx, wsURL)
	if err != nil {
		t.Fatalf("dialCDPWebSocket failed: %v", err)
	}
	defer ws.Close()

	sess := &cdpBrowserSession{ws: ws}
	val, err := sess.EvalString(ctx, "1+1", false)
	if err != nil || val != "dy-cdp-ok:Runtime.evaluate" {
		t.Fatalf("EvalString unexpected result: val=%q err=%v", val, err)
	}

	select {
	case pong := <-pongReceived:
		if pong != "dy-ping" {
			t.Fatalf("unexpected pong payload: %q", pong)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for client WebSocket Pong frame")
	}

	// 3. Proxy mode & environment stripping checks
	t.Setenv("DOUYIN_BROWSER_PROXY", "")
	args, strip := resolveDouyinBrowserProxyArgs("")
	if len(args) != 1 || args[0] != "--no-proxy-server" || !strip {
		t.Fatalf("expected default direct mode (--no-proxy-server + strip env), got args=%v strip=%v", args, strip)
	}
	t.Setenv("DOUYIN_BROWSER_PROXY", "system")
	argsSys, stripSys := resolveDouyinBrowserProxyArgs("")
	if len(argsSys) != 0 || stripSys {
		t.Fatalf("expected DOUYIN_BROWSER_PROXY=system to inherit proxy, got args=%v strip=%v", argsSys, stripSys)
	}
	argsExp, stripExp := resolveDouyinBrowserProxyArgs("http://127.0.0.1:7890")
	if len(argsExp) != 1 || argsExp[0] != "--proxy-server=http://127.0.0.1:7890" || stripExp {
		t.Fatalf("expected explicit proxy arg, got args=%v strip=%v", argsExp, stripExp)
	}
	filtered := douyinEnvWithoutProxyVars([]string{"PATH=/usr/bin", "HTTP_PROXY=http://127.0.0.1:7890", "https_proxy=http://127.0.0.1:7890", "ALL_PROXY=socks5://127.0.0.1:7890", "HOME=/tmp"})
	if len(filtered) != 2 || filtered[0] != "PATH=/usr/bin" || filtered[1] != "HOME=/tmp" {
		t.Fatalf("unexpected douyinEnvWithoutProxyVars output: %v", filtered)
	}

	// 4. findBrowserBinary honors DOUYIN_BROWSER_BIN
	fakeBin := filepath.Join(t.TempDir(), "fake-chrome.exe")
	if err := os.WriteFile(fakeBin, []byte("stub"), 0o700); err != nil {
		t.Fatalf("WriteFile fakeBin: %v", err)
	}
	t.Setenv("DOUYIN_BROWSER_BIN", fakeBin)
	gotBin, err := findBrowserBinary("")
	if err != nil || gotBin != fakeBin {
		t.Fatalf("expected findBrowserBinary to pick DOUYIN_BROWSER_BIN %q, got %q err=%v", fakeBin, gotBin, err)
	}
}

func TestQRAuthCoordinator_SyncCloseLogoutPostCloseCreateAndConcurrencySem(t *testing.T) {
	ctx := context.Background()
	_, realQRURI := buildRealPNGDataURI(t, 180, 180, color.Black)

	t.Run("SyncCloseAndLogoutWaitForBrowserCloseAndLogoutAllowsRelogin", func(t *testing.T) {
		var pages []*mockDouyinBrowserPage
		var mu sync.Mutex
		store := newSessionStore(t.TempDir())
		coord := newQRAuthCoordinatorWithLauncher(store, "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{
				currentURL: initURL,
				closeDelay: 120 * time.Millisecond,
			}
			mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
				return fmt.Sprintf(`{"href":%q,"qr_id":"tok_sync","qr_status":"1","qr_image":%q}`, curURL, realQRURI), nil
			}
			mu.Lock()
			pages = append(pages, mp)
			mu.Unlock()
			return mp, nil
		})

		if _, err := coord.CreateQRCode(ctx, ""); err != nil {
			t.Fatalf("CreateQRCode 1 failed: %v", err)
		}
		if _, err := coord.CreateQRCode(ctx, ""); err != nil {
			t.Fatalf("CreateQRCode 2 failed: %v", err)
		}

		// Logout MUST wait synchronously for both active pages to finish Close() before returning.
		if err := coord.Logout(); err != nil {
			t.Fatalf("Logout failed: %v", err)
		}
		if !pages[0].closed.Load() || !pages[1].closed.Load() {
			t.Fatalf("expected Logout() to synchronously close all active pages before returning: p0=%v p1=%v",
				pages[0].closed.Load(), pages[1].closed.Load())
		}

		// Coordinator must remain usable after Logout() so user can initiate a fresh login.
		if _, err := coord.CreateQRCode(ctx, ""); err != nil {
			t.Fatalf("CreateQRCode after Logout failed: %v", err)
		}
		if err := coord.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
		if !pages[2].closed.Load() {
			t.Fatalf("expected Close() to synchronously close active page before returning")
		}
		// After Close(), new CreateQRCode must fail fast without launching a browser.
		beforeLen := len(pages)
		if _, err := coord.CreateQRCode(ctx, ""); err == nil {
			t.Fatalf("expected CreateQRCode after Close() to return error")
		}
		if len(pages) != beforeLen {
			t.Fatalf("CreateQRCode after Close() must not invoke launcher")
		}
	})

	t.Run("InFlightCreateFinishingAfterCloseImmediatelyClosesOrphanPage", func(t *testing.T) {
		launched := make(chan *mockDouyinBrowserPage, 1)
		proceed := make(chan struct{})
		coord := newQRAuthCoordinatorWithLauncher(newSessionStore(t.TempDir()), "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initURL}
			mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
				<-proceed
				return fmt.Sprintf(`{"href":%q,"qr_id":"tok_race","qr_status":"1","qr_image":%q}`, curURL, realQRURI), nil
			}
			launched <- mp
			return mp, nil
		})

		errCh := make(chan error, 1)
		go func() {
			_, err := coord.CreateQRCode(ctx, "")
			errCh <- err
		}()

		mp := <-launched
		_ = coord.Close()
		close(proceed)

		if err := <-errCh; err == nil {
			t.Fatalf("expected CreateQRCode finishing after Close() to return error")
		}
		if !mp.closed.Load() {
			t.Fatalf("expected orphan page launched before Close() to be synchronously closed")
		}
		coord.mu.Lock()
		nFlows := len(coord.flows)
		coord.mu.Unlock()
		if nFlows != 0 {
			t.Fatalf("expected 0 registered flows after Close(), got %d", nFlows)
		}
	})

	t.Run("PreLaunchConcurrencySemaphoreReturns429BeforeLauncher", func(t *testing.T) {
		var launchCount atomic.Int32
		entered := make(chan struct{}, maxConcurrentQRCreates)
		release := make(chan struct{})
		coord := newQRAuthCoordinatorWithLauncher(newSessionStore(t.TempDir()), "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
			launchCount.Add(1)
			entered <- struct{}{}
			<-release
			mp := &mockDouyinBrowserPage{currentURL: initURL}
			mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
				return fmt.Sprintf(`{"href":%q,"qr_id":"tok_sem","qr_status":"1","qr_image":%q}`, curURL, realQRURI), nil
			}
			return mp, nil
		})
		t.Cleanup(func() { _ = coord.Close() })

		var wg sync.WaitGroup
		for i := 0; i < maxConcurrentQRCreates; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = coord.CreateQRCode(ctx, "")
			}()
		}
		for i := 0; i < maxConcurrentQRCreates; i++ {
			<-entered
		}

		// 3rd concurrent CreateQRCode must immediately fail with 429 BEFORE invoking launcher().
		_, err := coord.CreateQRCode(ctx, "")
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeTooManyRequests {
			t.Fatalf("expected 429 CodeTooManyRequests when createSem saturated, got %v", err)
		}
		if got := launchCount.Load(); got != maxConcurrentQRCreates {
			t.Fatalf("launcher must not be invoked when createSem saturated: got %d, want %d", got, maxConcurrentQRCreates)
		}

		close(release)
		wg.Wait()
	})
}

func TestQRAuthCoordinator_CDPClosedFailFastPersistenceFailureUserRetryAndEviction(t *testing.T) {
	ctx := context.Background()
	_, realQRURI := buildRealPNGDataURI(t, 180, 180, color.Black)

	t.Run("FailFastOnErrCDPClosedAndDualProbeError", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			evalErr   error
			cookieErr error
		}{
			{name: "cdp_closed_on_eval", evalErr: ErrCDPClosed, cookieErr: nil},
			{name: "cdp_closed_on_cookie", evalErr: nil, cookieErr: ErrCDPClosed},
			{name: "dual_probe_errors", evalErr: errors.New("eval failed"), cookieErr: errors.New("cookie failed")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var trigger atomic.Bool
				var mpRef *mockDouyinBrowserPage
				coord := newQRAuthCoordinatorWithLauncher(newSessionStore(t.TempDir()), "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
					mp := &mockDouyinBrowserPage{currentURL: initURL}
					mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
						if trigger.Load() {
							if tc.evalErr != nil {
								return "", tc.evalErr
							}
							return fmt.Sprintf(`{"href":%q,"qr_id":"tok_dead","qr_status":"1","qr_image":%q}`, curURL, realQRURI), nil
						}
						return fmt.Sprintf(`{"href":%q,"qr_id":"tok_dead","qr_status":"1","qr_image":%q}`, curURL, realQRURI), nil
					}
					mpRef = mp
					return mp, nil
				})
				t.Cleanup(func() { _ = coord.Close() })

				created, err := coord.CreateQRCode(ctx, "")
				if err != nil {
					t.Fatalf("CreateQRCode failed: %v", err)
				}
				trigger.Store(true)
				mpRef.mu.Lock()
				mpRef.cookieErr = tc.cookieErr
				mpRef.mu.Unlock()

				st, err := coord.GetQRCodeStatus(ctx, created.SessionID)
				if err != nil || st.Status != "expired" || st.LoggedIn {
					t.Fatalf("expected immediate expired on %s, got err=%v st=%+v", tc.name, err, st)
				}
				if !strings.Contains(st.Message, "断开") {
					t.Fatalf("expected clear disconnect message, got %q", st.Message)
				}
				waitMockClosed(t, mpRef)
			})
		}
	})

	t.Run("DiskPersistenceFailureReportsTruthfulMessageAndPersistedFalse", func(t *testing.T) {
		sessionDir := t.TempDir()
		// Create a non-empty directory at web_session.json so os.Rename fails deterministically cross-platform.
		blocker := filepath.Join(sessionDir, douyinSessionFileName)
		if err := os.MkdirAll(filepath.Join(blocker, "nested"), 0o700); err != nil {
			t.Fatalf("mkdir blocker: %v", err)
		}

		var mpRef *mockDouyinBrowserPage
		coord := newQRAuthCoordinatorWithLauncher(newSessionStore(sessionDir), "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initURL}
			mp.evalHandler = func(curURL, expr string, awaitPromise bool) (string, error) {
				if awaitPromise && strings.Contains(expr, "/aweme/v1/web/user/profile/self/") {
					return `{"user_id":"u_mem","nickname":"内存用户"}`, nil
				}
				return fmt.Sprintf(`{"href":%q,"qr_id":"tok_diskfail","qr_status":"1","qr_image":%q}`, curURL, realQRURI), nil
			}
			mpRef = mp
			return mp, nil
		})
		t.Cleanup(func() { _ = coord.Close() })

		created, err := coord.CreateQRCode(ctx, "")
		if err != nil {
			t.Fatalf("CreateQRCode failed: %v", err)
		}
		mpRef.mu.Lock()
		mpRef.liveCookies = []CDPCookie{
			{Name: "sessionid", Value: "mem_only_sid", Domain: ".douyin.com", Path: "/", HTTPOnly: true, Secure: true},
		}
		mpRef.mu.Unlock()

		st, err := coord.GetQRCodeStatus(ctx, created.SessionID)
		if err != nil || st.Status != "confirmed" || !st.LoggedIn || st.Session == nil {
			t.Fatalf("expected confirmed in memory, got err=%v st=%+v", err, st)
		}
		if st.Session.Persisted {
			t.Fatalf("expected Session.Persisted=false when disk write fails, got true")
		}
		if !strings.Contains(st.Message, "持久化失败") {
			t.Fatalf("expected truthful persistence failure message, got %q", st.Message)
		}
	})

	t.Run("FetchAuthenticatedUserSummaryRetriesOnNavDestroyAndSSOHost", func(t *testing.T) {
		var profileAttempts atomic.Int32
		var mpRef *mockDouyinBrowserPage
		coord := newQRAuthCoordinatorWithLauncher(newSessionStore(t.TempDir()), "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initURL}
			mp.evalHandler = func(curURL, expr string, awaitPromise bool) (string, error) {
				if awaitPromise && strings.Contains(expr, "/aweme/v1/web/user/profile/self/") {
					switch profileAttempts.Add(1) {
					case 1:
						return "", errors.New("douyin: CDP Runtime.evaluate error (-32000): Execution context was destroyed.")
					case 2:
						return `{"retry":true,"host":"sso.douyin.com"}`, nil
					default:
						return `{"user_id":"u_recovered","nickname":"跳转恢复号","avatar":"http://p11.douyinpic.com/a.jpg"}`, nil
					}
				}
				return fmt.Sprintf(`{"href":%q,"qr_id":"tok_retry_user","qr_status":"1","qr_image":%q}`, curURL, realQRURI), nil
			}
			mpRef = mp
			return mp, nil
		})
		t.Cleanup(func() { _ = coord.Close() })

		created, err := coord.CreateQRCode(ctx, "")
		if err != nil {
			t.Fatalf("CreateQRCode failed: %v", err)
		}
		mpRef.mu.Lock()
		mpRef.liveCookies = []CDPCookie{
			{Name: "sessionid", Value: "sid_retry_user", Domain: ".douyin.com", Path: "/"},
		}
		mpRef.mu.Unlock()

		st, err := coord.GetQRCodeStatus(ctx, created.SessionID)
		if err != nil || st.Status != "confirmed" || st.Session == nil || st.Session.User == nil {
			t.Fatalf("expected confirmed with recovered user, got err=%v st=%+v", err, st)
		}
		if st.Session.User.UserID != "u_recovered" || st.Session.User.Nickname != "跳转恢复号" {
			t.Fatalf("unexpected recovered user summary: %+v", st.Session.User)
		}
		if profileAttempts.Load() != 3 {
			t.Fatalf("expected 3 profile attempts (2 retries + 1 success), got %d", profileAttempts.Load())
		}
	})

	t.Run("RejectsNonPNGDataURIFailClosedAndDoesNotEvictHealthyFlowForExpiredVictim", func(t *testing.T) {
		nonPNGSVG := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("<svg></svg>", 30)))
		var polls atomic.Int32
		var pages []*mockDouyinBrowserPage
		coord := newQRAuthCoordinatorWithLauncher(newSessionStore(t.TempDir()), "", "", func(_ context.Context, _, initURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initURL}
			mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
				if polls.Add(1) == 1 {
					return fmt.Sprintf(`{"href":%q,"qr_id":"tok_svg","qr_status":"1","qr_image":%q}`, curURL, nonPNGSVG), nil
				}
				return fmt.Sprintf(`{"href":%q,"qr_id":"tok_ok","qr_status":"1","qr_image":%q}`, curURL, realQRURI), nil
			}
			pages = append(pages, mp)
			return mp, nil
		})
		t.Cleanup(func() { _ = coord.Close() })

		c1, err := coord.CreateQRCode(ctx, "")
		if err != nil {
			t.Fatalf("CreateQRCode 1 failed: %v", err)
		}
		if polls.Load() < 2 {
			t.Fatalf("expected non-PNG SVG data URI on poll 1 to be rejected fail-closed, polls=%d", polls.Load())
		}
		c2, err := coord.CreateQRCode(ctx, "")
		if err != nil {
			t.Fatalf("CreateQRCode 2 failed: %v", err)
		}

		// Force flow 2 (newer) to be expired while still holding an unclosed page, keeping flow 1 healthy.
		// Creating flow 3 MUST evict expired flow 2 only, NOT healthy flow 1!
		coord.mu.Lock()
		f2 := coord.flows[c2.SessionID]
		coord.mu.Unlock()
		f2.mu.Lock()
		f2.expiresAt = time.Now().Add(-5 * time.Second)
		f2.mu.Unlock()

		c3, err := coord.CreateQRCode(ctx, "")
		if err != nil {
			t.Fatalf("CreateQRCode 3 failed: %v", err)
		}
		if pages[0].closed.Load() {
			t.Fatalf("healthy flow 1 (%s) must NOT be evicted when expired flow 2 (%s) is a victim", c1.SessionID, c2.SessionID)
		}
		if !pages[1].closed.Load() {
			t.Fatalf("expired flow 2 (%s) must be closed as a victim", c2.SessionID)
		}
		if pages[2].closed.Load() {
			t.Fatalf("newly registered flow 3 (%s) must stay open", c3.SessionID)
		}
	})
}

func TestQRAuthJSMonitorProbes_NodeExecution(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping QR JS monitor verification")
	}

	harness := fmt.Sprintf(`
globalThis.location = { href: 'https://www.douyin.com/', origin: 'https://www.douyin.com', hostname: 'www.douyin.com' };
globalThis.performance = { getEntriesByType: () => [] };
let showAccountCalls = 0;
let fakeNow = 10000;
Date.now = () => fakeNow;

const hiddenParentNode = { offsetWidth: 0, offsetHeight: 0, children: [{}], textContent: '二维码已失效', _style: { display: 'block', visibility: 'visible', opacity: '1' } };
const zeroOpacityNode = { offsetWidth: 100, offsetHeight: 40, children: [], textContent: '已扫码', _style: { display: 'block', visibility: 'visible', opacity: '0' } };
const visibleNode = { offsetWidth: 120, offsetHeight: 40, children: [], textContent: '已扫码', _style: { display: 'block', visibility: 'visible', opacity: '1' } };

let activeExpiredNode = hiddenParentNode;
let activeScannedNode = zeroOpacityNode;

globalThis.document = {
	querySelectorAll: () => [],
	querySelector: (sel) => {
		if (sel === '#douyin_login_comp_scan_code_qrcode_expired') return activeExpiredNode;
		if (sel === '#douyin_login_comp_scan_code_avatar') return activeScannedNode;
		return null;
	}
};

function FakeXHR() { this._listeners = {}; }
FakeXHR.prototype.open = function(m, u) { this._url = u; };
FakeXHR.prototype.addEventListener = function(ev, cb) { this._listeners[ev] = cb; };
FakeXHR.prototype.getResponseHeader = function() { return ''; };
FakeXHR.prototype.send = function() {
	if (this._listeners.load) this._listeners.load();
};

globalThis.XMLHttpRequest = FakeXHR;
globalThis.window = {
	XMLHttpRequest: FakeXHR,
	getComputedStyle: (el) => el._style,
	showAccount: () => { showAccountCalls++; },
	fetch: async (input) => ({
		headers: { get: () => '' },
		clone: () => ({ text: async () => JSON.stringify({ data: { token: 'tok_from_url_obj', status: '2' } }) })
	})
};

(async () => {
	// 1. Install pre-nav monitor init script
	%s;

	// 2. Test XHR responseType === 'json' capturing error_code: 4031 and qr_status
	const xhr = new FakeXHR();
	xhr.responseType = 'json';
	xhr.response = { data: { status: '2', error_code: 0 } };
	xhr.open('GET', 'https://sso.douyin.com/passport/web/check_qrconnect/?token=tok_xhr_json');
	xhr.send();
	const afterXHR = { qrId: window.__svDouyinQR.qrId, checkStatus: window.__svDouyinQR.checkStatus };

	// 3. Test fetch with URL instance (input.href)
	await window.fetch(new URL('https://sso.douyin.com/passport/web/get_qrcode/?aid=6383'));
	await new Promise(r => setTimeout(r, 10));
	const afterFetchURL = { qrId: window.__svDouyinQR.qrId };

	// 4. Test isNodeActive rejects hidden parent (offsetWidth=0 with text/children) and opacity='0'
	const probeHidden = JSON.parse(%s);

	// 5. Test showAccount else-if updates lastOpenAt (no spam between 1200ms and 2000ms)
	fakeNow += 1300;
	JSON.parse(%s);
	const callsAfterFirstElseIf = showAccountCalls;
	fakeNow += 400; // 1700ms since first, 400ms since else-if -> must NOT re-trigger!
	JSON.parse(%s);
	const callsAfter400ms = showAccountCalls;

	// 6. Visible node with opacity='1' & positive width/height returns true
	activeScannedNode = visibleNode;
	const probeVisible = JSON.parse(%s);

	console.log(JSON.stringify({
		afterXHR,
		afterFetchURL,
		probeHidden,
		probeVisible,
		callsAfterFirstElseIf,
		callsAfter400ms
	}));
})().catch(e => { console.error(e); process.exit(1); });
`, jsDouyinQRMonitorInitScript, jsInspectDouyinQRStatus, jsOpenAndReadDouyinQRModal, jsOpenAndReadDouyinQRModal, jsInspectDouyinQRStatus)

	out, runErr := exec.Command(nodeBin, "-e", harness).CombinedOutput()
	if runErr != nil {
		t.Fatalf("node execution of QR JS monitor probes failed: %v\noutput: %s", runErr, string(out))
	}
	var res struct {
		AfterXHR              struct{ QRID, CheckStatus string } `json:"afterXHR"`
		AfterFetchURL         struct{ QRID string }              `json:"afterFetchURL"`
		ProbeHidden           douyinQRModalProbe                 `json:"probeHidden"`
		ProbeVisible          douyinQRModalProbe                 `json:"probeVisible"`
		CallsAfterFirstElseIf int                                `json:"callsAfterFirstElseIf"`
		CallsAfter400ms       int                                `json:"callsAfter400ms"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("unmarshal node output failed: %v (%s)", err, string(out))
	}
	if res.AfterXHR.QRID != "tok_xhr_json" || res.AfterXHR.CheckStatus != "2" {
		t.Errorf("XHR responseType=json hook failed: %+v", res.AfterXHR)
	}
	if res.AfterFetchURL.QRID != "tok_from_url_obj" {
		t.Errorf("fetch URL instance hook failed: %+v", res.AfterFetchURL)
	}
	if res.ProbeHidden.DOMExpired || res.ProbeHidden.DOMScanned {
		t.Errorf("isNodeActive falsely reported hidden/zero-opacity nodes as active: %+v", res.ProbeHidden)
	}
	if !res.ProbeVisible.DOMScanned {
		t.Errorf("isNodeActive failed to detect visible active node: %+v", res.ProbeVisible)
	}
	if res.CallsAfterFirstElseIf != 1 || res.CallsAfter400ms != 1 {
		t.Errorf("showAccount else-if failed to update st.lastOpenAt: first=%d after400ms=%d", res.CallsAfterFirstElseIf, res.CallsAfter400ms)
	}
}

func TestSessionStore_RFC6265MatchingSanitizationAndConcurrentSaveClear(t *testing.T) {
	// 1. sso.douyin.com host-only sessionid MUST NOT be accepted as authenticated.
	if IsAuthenticatedDouyinCookies([]CDPCookie{
		{Name: "sessionid", Value: "sso_only_sid", Domain: "sso.douyin.com", Path: "/"},
	}) {
		t.Fatalf("sso.douyin.com host-only sessionid must NOT be classified as authenticated")
	}
	if !IsAuthenticatedDouyinCookies([]CDPCookie{
		{Name: "sessionid", Value: "www_sid", Domain: "www.douyin.com", Path: "/"},
	}) {
		t.Fatalf("www.douyin.com sessionid should be accepted")
	}

	// 2. Domain/Path validation in sanitizeDouyinCDPCookies + token tightening + __Host- skipping.
	sanitized := sanitizeDouyinCDPCookies([]CDPCookie{
		{Name: "sessionid", Value: "good_sid", Domain: ".douyin.com", Path: "/", HTTPOnly: true, Secure: true},
		{Name: "bad_dom", Value: "1", Domain: "bad\r\n.douyin.com", Path: "/"},
		{Name: "bad_path", Value: "1", Domain: ".douyin.com", Path: "/bad\r\npath"},
		{Name: "bad:name", Value: "1", Domain: ".douyin.com", Path: "/"},
		{Name: "bad_val_space", Value: "a b", Domain: ".douyin.com", Path: "/"},
		{Name: "bad_val_nonascii", Value: "中文", Domain: ".douyin.com", Path: "/"},
	})
	if len(sanitized) != 1 || sanitized[0].Name != "sessionid" {
		t.Fatalf("expected only valid sessionid cookie after sanitization, got %+v", sanitized)
	}

	parsedCDP := parseDouyinCookieHeaderToCDPCookies("sessionid=ok_1; __Host-csrf=must_skip; bad/name=1; ok_token=abc-123; space_val=a b", ".douyin.com")
	if len(parsedCDP) != 2 || parsedCDP[0].Name != "sessionid" || parsedCDP[1].Name != "ok_token" {
		t.Fatalf("expected __Host- and invalid RFC 6265 tokens stripped, got %+v", parsedCDP)
	}

	// 3. RFC 6265 Domain & Path matching and specificity ordering in CookieHeaderForURL.
	store := NewSessionStore(t.TempDir())
	err := store.Save([]CDPCookie{
		{Name: "sessionid", Value: "main_sid", Domain: ".douyin.com", Path: "/", HTTPOnly: true, Secure: true},
		{Name: "ttwid", Value: "root_ttwid", Domain: ".douyin.com", Path: "/"},
		{Name: "ttwid", Value: "www_ttwid", Domain: "www.douyin.com", Path: "/"},
		{Name: "ttwid", Value: "sso_ttwid", Domain: "sso.douyin.com", Path: "/"},
		{Name: "ttwid", Value: "passport_ttwid", Domain: ".douyin.com", Path: "/passport"},
		{Name: "aweme_flag", Value: "deep_val", Domain: ".douyin.com", Path: "/aweme/v1"},
		{Name: "aweme_flag", Value: "root_val", Domain: ".douyin.com", Path: "/"},
		{Name: "__Host-skip", Value: "secret", Domain: "www.douyin.com", Path: "/", Secure: true},
	}, &AuthUserSummary{UserID: "u1", Nickname: "RFC测试"})
	if err != nil {
		t.Fatalf("SessionStore.Save failed: %v", err)
	}

	hdrVideo := store.CookieHeaderForURL("https://www.douyin.com/video/7720936093516518507")
	if !strings.Contains(hdrVideo, "ttwid=www_ttwid") || strings.Contains(hdrVideo, "sso_ttwid") || strings.Contains(hdrVideo, "passport_ttwid") || strings.Contains(hdrVideo, "root_ttwid") {
		t.Fatalf("unexpected ttwid selection on www.douyin.com/video/: %q", hdrVideo)
	}
	if !strings.Contains(hdrVideo, "aweme_flag=root_val") || strings.Contains(hdrVideo, "deep_val") {
		t.Fatalf("unexpected path-scoped cookie on /video/: %q", hdrVideo)
	}

	hdrAweme := store.CookieHeaderForURL("https://www.douyin.com/aweme/v1/web/aweme/post/")
	if !strings.Contains(hdrAweme, "aweme_flag=deep_val") {
		t.Fatalf("expected longer path /aweme/v1 to take precedence over /, got %q", hdrAweme)
	}
	if idxDeep, idxSess := strings.Index(hdrAweme, "aweme_flag=deep_val"), strings.Index(hdrAweme, "sessionid=main_sid"); idxDeep < 0 || idxSess < 0 || idxDeep > idxSess {
		t.Fatalf("expected RFC 6265 specificity order (longer path before root path), got %q", hdrAweme)
	}

	hdrMobile := store.CookieHeaderForURL("https://m.douyin.com/share/video/1")
	if !strings.Contains(hdrMobile, "ttwid=root_ttwid") || strings.Contains(hdrMobile, "www_ttwid") {
		t.Fatalf("expected m.douyin.com to receive .douyin.com cookie only (not www.douyin.com host-only), got %q", hdrMobile)
	}
	if hdrIES := store.CookieHeaderForURL("https://www.iesdouyin.com/share/video/1"); hdrIES != "" {
		t.Fatalf("expected RFC 6265 domain mismatch to block .douyin.com cookies on iesdouyin.com, got %q", hdrIES)
	}

	// Structured CDPCookiesForURL preserves HttpOnly/Secure and excludes sso.douyin.com & __Host-.
	cdpList := store.CDPCookiesForURL("https://www.douyin.com/video/1")
	var foundHTTPOnlySession bool
	for _, c := range cdpList {
		if c.Domain == "sso.douyin.com" {
			t.Fatalf("sso.douyin.com cookie leaked into CDPCookiesForURL for www.douyin.com: %+v", c)
		}
		if strings.HasPrefix(strings.ToLower(c.Name), "__host-") {
			t.Fatalf("__Host- cookie leaked into CDPCookiesForURL: %+v", c)
		}
		if c.Name == "sessionid" && c.HTTPOnly && c.Secure {
			foundHTTPOnlySession = true
		}
	}
	if !foundHTTPOnlySession {
		t.Fatalf("expected structured CDPCookiesForURL to preserve HttpOnly & Secure on sessionid, got %+v", cdpList)
	}

	// 4. Concurrent Save() and Clear() under -race must keep memory & disk consistent without resurrection.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				if (id+i)%2 == 0 {
					_ = store.Save([]CDPCookie{
						{Name: "sessionid", Value: fmt.Sprintf("sid_%d_%d", id, i), Domain: ".douyin.com", Path: "/", HTTPOnly: true, Secure: true},
					}, nil)
				} else {
					_ = store.Clear()
				}
			}
		}(g)
	}
	wg.Wait()

	// Final Clear() MUST wipe both memory and disk cleanly.
	if err := store.Clear(); err != nil {
		t.Fatalf("final Clear failed: %v", err)
	}
	if store.Info("").LoggedIn {
		t.Fatalf("expected LoggedIn=false after final Clear()")
	}
	if _, err := os.Stat(store.storagePath); !os.IsNotExist(err) {
		t.Fatalf("expected session file absent after final Clear(), stat err=%v", err)
	}
}

func TestEvalInDouyinPage_PreservesPartialJSONOnPostCaptchaAndStructuredCookies(t *testing.T) {
	ctx := context.Background()
	var evalRan atomic.Bool
	var capturedCookies []CDPCookie

	out, err := EvalInDouyinPage(ctx, CDPEvalConfig{
		TargetURL: "https://www.douyin.com/video/7720936093516518507",
		Cookies: []CDPCookie{
			{Name: "sessionid", Value: "structured_sid", Domain: ".douyin.com", Path: "/", HTTPOnly: true, Secure: true},
			{Name: "__Host-bad", Value: "skip_me", Domain: "www.douyin.com", Path: "/", Secure: true},
			{Name: "sso_tok", Value: "skip_sso", Domain: "sso.douyin.com", Path: "/"},
		},
		EvalJS: "(async () => 'partial')()",
		Launcher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
			mp := &mockDouyinBrowserPage{currentURL: initialURL}
			mp.evalHandler = func(_, _ string, awaitPromise bool) (string, error) {
				if !awaitPromise {
					// Pre-eval clean, post-eval visible CAPTCHA DOM (simulating mid-pagination captcha).
					if evalRan.Load() {
						return `{"ready":true,"captcha":true}`, nil
					}
					return `{"ready":true,"captcha":false}`, nil
				}
				evalRan.Store(true)
				mp.mu.Lock()
				capturedCookies = append([]CDPCookie(nil), mp.setCookies...)
				mp.mu.Unlock()
				return `{"loaded":true,"has_more":true,"risk_blocked":true,"pages":[{"status_code":0,"comments":[{"cid":"c1","text":"已抓取首屏"}]}]}`, nil
			}
			return mp, nil
		},
	})
	if err != nil {
		t.Fatalf("expected valid partial JSON returned intact despite post-eval captcha, got err=%v", err)
	}
	if !strings.Contains(out, `"c1"`) || !strings.Contains(out, `"risk_blocked":true`) {
		t.Fatalf("unexpected partial JSON output: %q", out)
	}
	if len(capturedCookies) != 1 || capturedCookies[0].Name != "sessionid" || !capturedCookies[0].HTTPOnly || !capturedCookies[0].Secure {
		t.Fatalf("expected structured HttpOnly/Secure sessionid cookie only (skipping __Host- and sso), got %+v", capturedCookies)
	}
}

func TestCDPWebSocket_CloseOnTimeoutAndCloseFrame(t *testing.T) {
	startMockWS := func(t *testing.T, handler func(conn net.Conn, br *bufio.Reader)) string {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			br := bufio.NewReader(conn)
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			secKey := strings.TrimSpace(req.Header.Get("Sec-WebSocket-Key"))
			sum := sha1.Sum([]byte(secKey + cdpWSGUID))
			acceptVal := base64.StdEncoding.EncodeToString(sum[:])
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", acceptVal)
			handler(conn, br)
		}()
		return "ws://" + ln.Addr().String() + "/devtools/page/test"
	}

	t.Run("TimeoutClosesConnPreventingFrameDesync", func(t *testing.T) {
		wsURL := startMockWS(t, func(conn net.Conn, br *bufio.Reader) {
			// Read request then send only 1 byte of frame header and stall so client times out mid-frame.
			var buf [256]byte
			_, _ = br.Read(buf[:])
			_, _ = conn.Write([]byte{0x81})
			time.Sleep(500 * time.Millisecond)
		})
		ws, err := dialCDPWebSocket(context.Background(), wsURL)
		if err != nil {
			t.Fatalf("dialCDPWebSocket: %v", err)
		}
		defer ws.Close()

		callCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		if _, err := ws.Call(callCtx, "Runtime.evaluate", nil); err == nil {
			t.Fatalf("expected timeout error on stalled half-frame")
		}
		if !ws.closed.Load() {
			t.Fatalf("expected cdpWSConn to be marked closed immediately after timeout/read error")
		}
		if _, err := ws.Call(context.Background(), "Runtime.evaluate", nil); !errors.Is(err, ErrCDPClosed) {
			t.Fatalf("expected subsequent Call on closed WS to return ErrCDPClosed, got %v", err)
		}
	})

	t.Run("CloseOpcodeMarksConnClosedAndBrowserCloseEOFIsGraceful", func(t *testing.T) {
		wsURL := startMockWS(t, func(conn net.Conn, br *bufio.Reader) {
			var buf [256]byte
			_, _ = br.Read(buf[:])
			// Send WebSocket Close frame (opcode 0x8, len 0) immediately (as Chromium often does on Browser.close).
			_, _ = conn.Write([]byte{0x88, 0x00})
		})
		ws, err := dialCDPWebSocket(context.Background(), wsURL)
		if err != nil {
			t.Fatalf("dialCDPWebSocket: %v", err)
		}

		profileDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(profileDir, "lockfile"), []byte("x"), 0o600); err != nil {
			t.Fatalf("write lockfile: %v", err)
		}
		waitDone := make(chan struct{})
		go func() {
			time.Sleep(100 * time.Millisecond)
			close(waitDone)
		}()

		sess := &cdpBrowserSession{
			ws:         ws,
			profileDir: profileDir,
			waitDone:   waitDone,
		}
		sess.Close()

		if !ws.closed.Load() {
			t.Fatalf("expected WS Close opcode 0x8 to mark cdpWSConn closed")
		}
		if _, statErr := os.Stat(profileDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected profileDir removed on Close(), statErr=%v", statErr)
		}
	})
}

func TestCDPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_DY_CDP_HELPER") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func TestCDPProcessTreeAttachAndKillTree(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=TestCDPHelperProcess")
	cmd.Env = append(os.Environ(), "GO_WANT_DY_CDP_HELPER=1")
	prepareCDPCommand(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper subprocess: %v", err)
	}
	pg := attachCDPProcessTree(cmd)
	if pg == nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		t.Fatalf("expected attachCDPProcessTree to succeed on %s", runtime.GOOS)
	}

	waitDone := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(waitDone)
	}()

	pg.KillTree(cmd)
	pg.Close()

	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("expected KillTree to terminate helper process promptly")
	}
}
