package xiaohongshu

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
	"net/http/httptest"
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
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

type mockBrowserPage struct {
	mu             sync.Mutex
	currentURL     string
	navHistory     []string
	setCookies     []cdpCookie
	liveCookies    []cdpCookie
	getCookiesErr  error
	qrStatusStep   int
	closed         atomic.Bool
	closeDelay     time.Duration
	onClose        func()
	evalHandler    func(currentURL, expr string, awaitPromise bool) (string, error)
}

func (m *mockBrowserPage) Navigate(_ context.Context, targetURL string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.currentURL = targetURL
	m.navHistory = append(m.navHistory, targetURL)
	return nil
}

func (m *mockBrowserPage) EvalString(_ context.Context, expression string, awaitPromise bool) (string, error) {
	m.mu.Lock()
	curURL := m.currentURL
	fn := m.evalHandler
	m.mu.Unlock()
	if fn != nil {
		return fn(curURL, expression, awaitPromise)
	}
	return "{}", nil
}

func (m *mockBrowserPage) GetCookies(_ context.Context, _ []string) ([]cdpCookie, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.getCookiesErr != nil {
		return nil, m.getCookiesErr
	}
	out := make([]cdpCookie, len(m.liveCookies))
	copy(out, m.liveCookies)
	return out, nil
}

func (m *mockBrowserPage) SetCookies(_ context.Context, cookies []cdpCookie) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setCookies = append(m.setCookies, cookies...)
	return nil
}

func (m *mockBrowserPage) Close() {
	if m.closeDelay > 0 {
		time.Sleep(m.closeDelay)
	}
	m.closed.Store(true)
	if m.onClose != nil {
		m.onClose()
	}
}

func buildSyntheticPNGBytes() []byte {
	return buildSyntheticPNGBytesWithSize(64, 64)
}

func buildSyntheticPNGBytesWithSize(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if (x/8+y/8)%2 == 0 {
				img.Set(x, y, color.Black)
			} else {
				img.Set(x, y, color.White)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func TestQRCodeLoginLifecyclePersistenceAndTLDIsolation(t *testing.T) {
	sessionDir := t.TempDir()
	pngBytes := buildSyntheticPNGBytes()
	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
	const secretToken = "secret_rn_session_val_9988776655"

	var activeMock *mockBrowserPage
	launcher := func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
		mp := &mockBrowserPage{
			currentURL: initialURL,
			navHistory: []string{initialURL},
			// Simulate real-world guest activation `web_session` (030037...) issued before any QR scan
			liveCookies: []cdpCookie{
				{Name: "a1", Value: "rn_guest_a1", Domain: ".rednote.com", Path: "/"},
				{Name: "web_session", Value: "030037guest_activation_token_112233", Domain: ".rednote.com", Path: "/", HTTPOnly: true, Secure: true},
			},
		}
		mp.evalHandler = func(curURL, expr string, _ bool) (string, error) {
			// Simulate overseas IP 300012 redirect on xiaohongshu.com, succeeding after auto-fallback to rednote.com
			if strings.Contains(curURL, "xiaohongshu.com") {
				return `{"href":"https://www.xiaohongshu.com/website-login/error?error_code=300012","net_risk_300012":true}`, nil
			}
			mp.mu.Lock()
			step := mp.qrStatusStep
			mp.mu.Unlock()

			if strings.Contains(expr, "img.qrcode-img") {
				return fmt.Sprintf(`{"href":%q,"qr_id":"qr_990011","qr_status":"un_scanned","qr_image":%q,"logged_in":false,"is_guest":true,"user_id":"6b26d7d7000000000d036c95"}`, curURL, dataURI), nil
			}
			switch step {
			case 0:
				return fmt.Sprintf(`{"href":%q,"qr_id":"qr_990011","qr_status":"un_scanned","logged_in":false,"is_guest":true,"user_id":"6b26d7d7000000000d036c95"}`, curURL), nil
			case 1:
				return fmt.Sprintf(`{"href":%q,"qr_id":"qr_990011","qr_status":"scanned","logged_in":false,"is_guest":true,"user_id":"6b26d7d7000000000d036c95"}`, curURL), nil
			default:
				return fmt.Sprintf(`{"href":%q,"qr_id":"qr_990011","qr_status":"confirmed","logged_in":true,"is_guest":false,"user_id":"u_rn_88","nickname":"扫码测试账号","avatar":"http://sns-avatar-qc.xhscdn.com/avatar/u88.jpg"}`, curURL), nil
			}
		}
		activeMock = mp
		return mp, nil
	}

	p := NewWithOptions(Options{
		EnableBrowserAuth: true,
		SessionDir:        sessionDir,
		browserLauncher:   launcher,
	})
	t.Cleanup(func() { _ = p.Close() })

	ctx := context.Background()
	created, err := p.CreateLoginQRCode(ctx, "auto")
	if err != nil {
		t.Fatalf("CreateLoginQRCode(auto) failed: %v", err)
	}
	if created.Site != scopeRedNote || created.Status != "waiting" || created.QRID != "qr_990011" {
		t.Fatalf("expected auto fallback to rednote.com waiting state, got %+v", created)
	}
	if !strings.HasPrefix(created.ImageURL, "/api/v1/auth/xiaohongshu/qrcode/image?session_id=") {
		t.Fatalf("unexpected image_url: %q", created.ImageURL)
	}

	gotPNG, err := p.GetLoginQRCodeImage(created.SessionID)
	if err != nil || !isValidQRCodePNG(gotPNG) {
		t.Fatalf("GetLoginQRCodeImage invalid PNG: err=%v len=%d", err, len(gotPNG))
	}
	wantPaddedPNG, err := decodeDataURIPNG(created.QRImage)
	if err != nil || !bytes.Equal(gotPNG, wantPaddedPNG) {
		t.Fatalf("GetLoginQRCodeImage must match quiet-zone padded QRImage: err=%v len=%d/%d", err, len(gotPNG), len(wantPaddedPNG))
	}

	// Step 0 -> waiting
	stWaiting, err := p.GetLoginQRCodeStatus(ctx, created.SessionID)
	if err != nil || stWaiting.Status != "waiting" || stWaiting.LoggedIn {
		t.Fatalf("expected waiting status, got err=%v st=%+v", err, stWaiting)
	}

	// Step 1 -> scanned
	activeMock.mu.Lock()
	activeMock.qrStatusStep = 1
	activeMock.mu.Unlock()
	stScanned, err := p.GetLoginQRCodeStatus(ctx, created.SessionID)
	if err != nil || stScanned.Status != "scanned" || stScanned.LoggedIn {
		t.Fatalf("expected scanned status, got err=%v st=%+v", err, stScanned)
	}

	// Step 2 -> confirmed with Set-Cookie (`web_session`) on .rednote.com
	activeMock.mu.Lock()
	activeMock.qrStatusStep = 2
	activeMock.liveCookies = []cdpCookie{
		{Name: "a1", Value: "rn_a1_val", Domain: ".rednote.com", Path: "/"},
		{Name: "web_session", Value: secretToken, Domain: ".rednote.com", Path: "/", HTTPOnly: true, Secure: true},
		// Foreign domain cookie must never be persisted
		{Name: "evil_track", Value: "nope", Domain: ".evil.example.com", Path: "/"},
	}
	activeMock.mu.Unlock()

	stConfirmed, err := p.GetLoginQRCodeStatus(ctx, created.SessionID)
	if err != nil || stConfirmed.Status != "confirmed" || !stConfirmed.LoggedIn || stConfirmed.Session == nil {
		t.Fatalf("expected confirmed status with session summary, got err=%v st=%+v", err, stConfirmed)
	}
	if stConfirmed.Session.User == nil || stConfirmed.Session.User.Nickname != "扫码测试账号" || !strings.HasPrefix(stConfirmed.Session.User.Avatar, "https://") {
		t.Fatalf("expected HTTPS user summary on confirmed session, got %+v", stConfirmed.Session.User)
	}

	// Verify headless QR browser is closed immediately after confirmation
	deadline := time.Now().Add(time.Second)
	for !activeMock.closed.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !activeMock.closed.Load() {
		t.Fatalf("expected QR headless browser to close immediately upon confirmation")
	}

	// Credential non-disclosure check: JSON output of status & session info MUST NEVER contain secretToken
	rawStatusJSON, _ := json.Marshal(stConfirmed)
	rawInfoJSON, _ := json.Marshal(p.GetAuthSessionInfo())
	if bytes.Contains(rawStatusJSON, []byte(secretToken)) || bytes.Contains(rawInfoJSON, []byte(secretToken)) {
		t.Fatalf("SECURITY VIOLATION: raw web_session secret leaked in API response JSON")
	}

	// Verify restricted disk file persistence & permission bits (on POSIX)
	persistedFile := filepath.Join(sessionDir, sessionFileName)
	fi, err := os.Stat(persistedFile)
	if err != nil {
		t.Fatalf("expected persisted session file at %s: %v", persistedFile, err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on web_session.json, got %o", fi.Mode().Perm())
	}

	// Reload a brand-new Parser instance from the same SessionDir -> session auto-restores!
	pReloaded := NewWithOptions(Options{
		EnableBrowserAuth: true,
		SessionDir:        sessionDir,
	})
	infoReloaded := pReloaded.GetAuthSessionInfo()
	if !infoReloaded.LoggedIn || !infoReloaded.Persisted || infoReloaded.PrimaryScope != scopeRedNote {
		t.Fatalf("expected reloaded parser to restore persisted rednote.com session, got %+v", infoReloaded)
	}

	// Strict TLD isolation: rednote.com session MUST NOT leak to xiaohongshu.com requests
	cs := newScopedCookieStore(&registry.ParseRequest{}, "", "", nil, pReloaded.sessions)
	if gotXHS, _ := cs.headerForURL("https://www.xiaohongshu.com/explore/6ac624ab000000001403bb20"); gotXHS != "" {
		t.Fatalf("SECURITY VIOLATION: rednote.com session leaked to xiaohongshu.com: %q", gotXHS)
	}
	if gotRN, _ := cs.headerForURL("https://www.rednote.com/explore/6ac624ab000000001403bb20"); !strings.Contains(gotRN, "web_session="+secretToken) {
		t.Fatalf("expected rednote.com cookie header from persisted store, got %q", gotRN)
	}

	// Logout clears memory AND removes persisted file
	if err := pReloaded.Logout(); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if pReloaded.GetAuthSessionInfo().LoggedIn {
		t.Fatalf("expected LoggedIn=false after Logout")
	}
	if _, statErr := os.Stat(persistedFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected persisted session file removed after Logout, statErr=%v", statErr)
	}
}

func TestLoggedInFullPaginatedCommentsEnrichment(t *testing.T) {
	const noteID = "6ac624ab000000001403bb20"
	sessionDir := t.TempDir()

	// Pre-seed authenticated xiaohongshu.com + rednote.com sessions to also verify TLD isolation on SetCookies
	seedStore := newSessionStore(sessionDir)
	if err := seedStore.Save(scopeXiaohongshu, []cdpCookie{
		{Name: "a1", Value: "xhs_a1", Domain: ".xiaohongshu.com", Path: "/"},
		{Name: "web_session", Value: "xhs_logged_in_sess_01", Domain: ".xiaohongshu.com", Path: "/", HTTPOnly: true, Secure: true},
		{Name: "web_session", Value: "rn_other_sess_02", Domain: ".rednote.com", Path: "/", HTTPOnly: true, Secure: true},
	}, &AuthUserSummary{UserID: "u_xhs_1", Nickname: "正式登录用户"}); err != nil {
		t.Fatalf("seedStore.Save failed: %v", err)
	}

	// Mock SSR note server returning initial 1-comment preview with hasMore=true (no comment pictures on SSR page 1)
	ssrState := `{
		"note": {
			"firstNoteId": "` + noteID + `",
			"noteDetailMap": {
				"` + noteID + `": {
					"note": {
						"noteId": "` + noteID + `",
						"type": "normal",
						"title": "10张极品古风live实况图素材",
						"desc": "登录全量评论拉取测试",
						"time": 1756012000000,
						"user": {"userId": "author_1", "nickname": "古风作者"},
						"interactInfo": {"likedCount": "520", "commentCount": "38"},
						"imageList": [
							{
								"fileId": "notes_pre_post/main_lp_01",
								"width": 1080,
								"height": 1440,
								"urlDefault": "http://sns-webpic-qc.xhscdn.com/20260329/main_lp_01!nd_dft_wlteh_webp_3",
								"livePhoto": true,
								"stream": {"h264": [{"masterUrl": "http://sns-video-bd.xhscdn.com/stream/main_lp_01.mp4", "duration": 2100}]}
							}
						]
					},
					"comments": {
						"hasMore": true,
						"cursor": "cursor_p1",
						"list": [
							{
								"id": "cmt_preview_1",
								"content": "前排打卡（无图预览）",
								"userInfo": {"userId": "u_p1", "nickname": "路人甲"}
							}
						]
					}
				}
			}
		}
	}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify server-side persisted xiaohongshu.com session cookie was automatically sent on /explore/ SSR request
		if !strings.Contains(r.Header.Get("Cookie"), "web_session=xhs_logged_in_sess_01") {
			t.Errorf("expected SSR request to carry persisted xiaohongshu.com session cookie, got %q", r.Header.Get("Cookie"))
		}
		if strings.Contains(r.Header.Get("Cookie"), "rn_other_sess_02") {
			t.Errorf("SECURITY VIOLATION: rednote.com cookie leaked onto xiaohongshu.com SSR request")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body><script>window.__INITIAL_STATE__="+ssrState+"</script></body></html>")
	}))
	defer srv.Close()

	var capturedPage *mockBrowserPage
	paginatedLauncher := func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
		mp := &mockBrowserPage{
			currentURL: initialURL,
			navHistory: []string{initialURL},
		}
		mp.evalHandler = func(curURL, _ string, awaitPromise bool) (string, error) {
			if !awaitPromise {
				return "{}", nil
			}
			// Return 3 paginated L1 pages + 1 expanded sub-comment page containing static image + 2 Live Photos
			return `{
				"logged_in": true,
				"pages": 3,
				"sub_pages": 1,
				"comments": {
					"hasMore": false,
					"list": [
						{
							"id": "cmt_preview_1",
							"content": "前排打卡（无图预览）",
							"userInfo": {"userId": "u_p1", "nickname": "路人甲"}
						},
						{
							"id": "cmt_page2_static",
							"content": "第2页交作业静态原图",
							"userInfo": {"userId": "u_p2", "nickname": "画师乙"},
							"pictures": [
								{
									"fileId": "notes_pre_post/cmt_p2_img",
									"width": 1440,
									"height": 1920,
									"urlDefault": "https://sns-webpic-qc.xhscdn.com/20260329/cmt_p2_img!nd_dft_wlteh_webp_3"
								}
							],
							"subCommentHasMore": false,
							"subComments": [
								{
									"id": "cmt_sub_live_1",
									"content": "楼中楼展开后的实况返图",
									"userInfo": {"userId": "u_sub_1", "nickname": "实况控"},
									"pictures": [
										{
											"fileId": "notes_pre_post/cmt_sub_lp_1",
											"width": 1080,
											"height": 1440,
											"livePhoto": true,
											"stream": {"h264": [{"masterUrl": "https://sns-video-bd.xhscdn.com/stream/cmt_sub_lp_1.mp4", "duration": 1800}]}
										}
									]
								}
							]
						},
						{
							"id": "cmt_page3_live_2",
							"content": "第3页尾页实况图",
							"userInfo": {"userId": "u_p3", "nickname": "古风迷"},
							"live_photo": {
								"image": {"file_id": "notes_pre_post/cmt_p3_lp_2", "url_default": "https://ci.xiaohongshu.com/notes_pre_post/cmt_p3_lp_2", "width": 1080, "height": 1440},
								"video": {"master_url": "https://sns-video-v6.xhscdn.com/stream/cmt_p3_lp_2.mov"}
							}
						}
					]
				}
			}`, nil
		}
		capturedPage = mp
		return mp, nil
	}

	httpClient := httpxtest.NewHostRewriteClient(srv)
	p := NewWithOptions(Options{
		Client:            httpClient,
		EnableBrowserAuth: true,
		SessionDir:        sessionDir,
		browserLauncher:   paginatedLauncher,
	})
	t.Cleanup(func() { _ = p.Close() })

	res, err := p.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.xiaohongshu.com/discovery/item/" + noteID + "?xsec_token=tok_full_cmt&xsec_source=app_share",
		Params: map[string]string{
			"include_comments":  "true",
			"comment_max_pages": "15",
		},
	})
	if err != nil {
		t.Fatalf("logged-in paginated Parse failed: %v", err)
	}
	if capturedPage == nil || !capturedPage.closed.Load() {
		t.Fatalf("expected headless pagination tab to run and close cleanly")
	}
	for _, ck := range capturedPage.setCookies {
		if !strings.HasSuffix(ck.Domain, "xiaohongshu.com") {
			t.Fatalf("SECURITY VIOLATION: non-xiaohongshu cookie injected into xiaohongshu.com tab: %+v", ck)
		}
	}

	st, ok := res.Media.Extra["comment_status"].(CommentStatus)
	if !ok {
		t.Fatalf("missing comment_status in Extra")
	}
	if st.Source != "web_session_paginated" || !st.Loaded || st.HasMore || st.PictureCount != 3 || st.LivePhotoCount != 2 {
		t.Fatalf("unexpected paginated comment_status: %+v", st)
	}

	items, ok := res.Media.Extra["media_items"].([]UnifiedMediaItem)
	if !ok || len(items) != 4 {
		t.Fatalf("expected 4 total media_items (1 main live_photo + 1 comment_image + 2 comment_live_photo), got %d: %+v", len(items), items)
	}
	if items[0].Kind != "live_photo" || items[1].Kind != "comment_image" || items[2].Kind != "comment_live_photo" || items[3].Kind != "comment_live_photo" {
		t.Fatalf("unexpected item kinds sequence: %q, %q, %q, %q", items[0].Kind, items[1].Kind, items[2].Kind, items[3].Kind)
	}
}

func TestCDPLoopbackWebSocketRPCAndSecurity(t *testing.T) {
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
		sum := sha1.Sum([]byte(secKey + wsGUID))
		acceptVal := base64.StdEncoding.EncodeToString(sum[:])

		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", acceptVal)

		// Read client's masked JSON-RPC request frame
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

		// Send an unsolicited CDP event + a Ping frame before sending the matching RPC response
		writeServerFrame(0x1, []byte(`{"method":"Page.loadEventFired","params":{"timestamp":1.23}}`))
		writeServerFrame(0x9, []byte("ping-probe"))

		// Read client's Pong frame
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

		respJSON := fmt.Sprintf(`{"id":%d,"result":{"result":{"type":"string","value":"cdp-ok:%s"}}}`, rpcReq.ID, rpcReq.Method)
		writeServerFrame(0x1, []byte(respJSON))
	}()

	wsURL := "ws://" + ln.Addr().String() + "/devtools/page/mock1"
	ws, err := dialCDPWebSocket(ctx, wsURL)
	if err != nil {
		t.Fatalf("dialCDPWebSocket failed: %v", err)
	}
	defer ws.Close()

	sess := &cdpBrowserSession{ws: ws}
	val, err := sess.EvalString(ctx, "1+1", false)
	if err != nil || val != "cdp-ok:Runtime.evaluate" {
		t.Fatalf("EvalString unexpected result: val=%q err=%v", val, err)
	}

	select {
	case pong := <-pongReceived:
		if pong != "ping-probe" {
			t.Fatalf("unexpected pong payload: %q", pong)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for client WebSocket Pong frame")
	}
}

func TestResolveBrowserProxyArgs(t *testing.T) {
	t.Setenv("XHS_BROWSER_PROXY", "")
	args, strip := resolveBrowserProxyArgs("")
	if len(args) != 1 || args[0] != "--no-proxy-server" || !strip {
		t.Fatalf("expected default direct mode (--no-proxy-server + strip env), got args=%v strip=%v", args, strip)
	}

	argsSys, stripSys := resolveBrowserProxyArgs("system")
	if len(argsSys) != 0 || stripSys {
		t.Fatalf("expected system mode to inherit proxy, got args=%v strip=%v", argsSys, stripSys)
	}

	argsExp, stripExp := resolveBrowserProxyArgs("http://127.0.0.1:8080")
	if len(argsExp) != 1 || argsExp[0] != "--proxy-server=http://127.0.0.1:8080" || stripExp {
		t.Fatalf("expected explicit proxy arg, got args=%v strip=%v", argsExp, stripExp)
	}

	filtered := envWithoutProxyVars([]string{"PATH=/usr/bin", "HTTP_PROXY=http://127.0.0.1:7890", "https_proxy=http://127.0.0.1:7890", "ALL_PROXY=socks5://127.0.0.1:7890", "HOME=/tmp"})
	if len(filtered) != 2 || filtered[0] != "PATH=/usr/bin" || filtered[1] != "HOME=/tmp" {
		t.Fatalf("unexpected envWithoutProxyVars output: %v", filtered)
	}
}

func newInstantQRDataURI() string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buildSyntheticPNGBytes())
}

func TestQRAuthSyncCloseLogoutAndPostCloseReject(t *testing.T) {
	sessionDir := t.TempDir()
	dataURI := newInstantQRDataURI()

	var pagesMu sync.Mutex
	var createdPages []*mockBrowserPage
	var closeCompleted atomic.Int32

	launcher := func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
		mp := &mockBrowserPage{
			currentURL: initialURL,
			closeDelay: 60 * time.Millisecond,
			onClose: func() {
				closeCompleted.Add(1)
			},
		}
		mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
			return fmt.Sprintf(`{"href":%q,"qr_id":"qr_sync_1","qr_status":"un_scanned","qr_image":%q}`, curURL, dataURI), nil
		}
		pagesMu.Lock()
		createdPages = append(createdPages, mp)
		pagesMu.Unlock()
		return mp, nil
	}

	p := NewWithOptions(Options{
		EnableBrowserAuth: true,
		SessionDir:        sessionDir,
		browserLauncher:   launcher,
	})

	ctx := context.Background()
	if _, err := p.CreateLoginQRCode(ctx, "rednote"); err != nil {
		t.Fatalf("first CreateLoginQRCode failed: %v", err)
	}
	if _, err := p.CreateLoginQRCode(ctx, "rednote"); err != nil {
		t.Fatalf("second CreateLoginQRCode failed: %v", err)
	}

	// Logout MUST synchronously wait for all active browser pages to finish closing,
	// yet keep the coordinator open for subsequent logins.
	if err := p.Logout(); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if got := closeCompleted.Load(); got != 2 {
		t.Fatalf("expected Logout to synchronously close both pages before returning, got %d", got)
	}

	// Coordinator MUST remain usable after Logout.
	if _, err := p.CreateLoginQRCode(ctx, "rednote"); err != nil {
		t.Fatalf("CreateLoginQRCode after Logout failed: %v", err)
	}

	// Close MUST synchronously wait for the active page to finish closing.
	if err := p.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if got := closeCompleted.Load(); got != 3 {
		t.Fatalf("expected Close to synchronously close active page before returning, got %d", got)
	}

	// Subsequent CreateLoginQRCode after Close MUST fail immediately without launching a browser.
	if _, err := p.CreateLoginQRCode(ctx, "rednote"); err == nil {
		t.Fatalf("expected CreateLoginQRCode after Close to fail")
	}

	// Verify in-flight CreateQRCode finishing after Close() closes its newly launched page and never leaks an orphan flow.
	launchEntered := make(chan struct{})
	releaseLaunch := make(chan struct{})
	var orphanPage *mockBrowserPage
	p2 := NewWithOptions(Options{
		EnableBrowserAuth: true,
		SessionDir:        t.TempDir(),
		browserLauncher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
			close(launchEntered)
			<-releaseLaunch
			mp := &mockBrowserPage{currentURL: initialURL}
			mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
				return fmt.Sprintf(`{"href":%q,"qr_id":"qr_race","qr_status":"un_scanned","qr_image":%q}`, curURL, dataURI), nil
			}
			orphanPage = mp
			return mp, nil
		},
	})
	errCh := make(chan error, 1)
	go func() {
		_, err := p2.CreateLoginQRCode(ctx, "rednote")
		errCh <- err
	}()
	<-launchEntered
	_ = p2.Close()
	close(releaseLaunch)
	if err := <-errCh; err == nil {
		t.Fatalf("expected in-flight CreateLoginQRCode to fail after Close()")
	}
	if orphanPage == nil || !orphanPage.closed.Load() {
		t.Fatalf("expected newly launched page to be synchronously closed when coordinator was already closed")
	}
}

func TestQRAuthPreLaunchConcurrencySemaphore(t *testing.T) {
	dataURI := newInstantQRDataURI()
	entered := make(chan struct{}, maxConcurrentQRCreates)
	release := make(chan struct{})
	var launchCalls atomic.Int32

	p := NewWithOptions(Options{
		EnableBrowserAuth: true,
		SessionDir:        t.TempDir(),
		browserLauncher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
			launchCalls.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			mp := &mockBrowserPage{currentURL: initialURL}
			mp.evalHandler = func(curURL, _ string, _ bool) (string, error) {
				return fmt.Sprintf(`{"href":%q,"qr_id":"qr_sem","qr_status":"un_scanned","qr_image":%q}`, curURL, dataURI), nil
			}
			return mp, nil
		},
	})
	t.Cleanup(func() { _ = p.Close() })

	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make([]error, maxConcurrentQRCreates)
	for i := 0; i < maxConcurrentQRCreates; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = p.CreateLoginQRCode(ctx, "rednote")
		}(i)
	}
	for i := 0; i < maxConcurrentQRCreates; i++ {
		<-entered
	}

	// 3rd concurrent request MUST be rejected with 429 BEFORE launcher() is ever invoked.
	_, err429 := p.CreateLoginQRCode(ctx, "rednote")
	if err429 == nil {
		t.Fatalf("expected 429 error when concurrent CreateQRCode semaphore is saturated")
	}
	var appErr *contract.AppError
	if !errors.As(err429, &appErr) || appErr.Code != contract.CodeTooManyRequests {
		t.Fatalf("expected CodeTooManyRequests (429), got %v", err429)
	}
	if got := launchCalls.Load(); got != int32(maxConcurrentQRCreates) {
		t.Fatalf("launcher must NOT be called when semaphore saturated: got %d launches, want %d", got, maxConcurrentQRCreates)
	}

	close(release)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("initial CreateLoginQRCode[%d] failed: %v", i, err)
		}
	}

	// After slots are released, a subsequent call succeeds.
	if _, err := p.CreateLoginQRCode(ctx, "rednote"); err != nil {
		t.Fatalf("expected CreateLoginQRCode to succeed after semaphore release, got %v", err)
	}
}

func TestQRAuthFailFastOnCDPClosedAndDualProbeError(t *testing.T) {
	dataURI := newInstantQRDataURI()

	t.Run("ErrCDPClosed fails fast to expired", func(t *testing.T) {
		var mp *mockBrowserPage
		p := NewWithOptions(Options{
			EnableBrowserAuth: true,
			SessionDir:        t.TempDir(),
			browserLauncher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
				page := &mockBrowserPage{currentURL: initialURL}
				page.evalHandler = func(curURL, expr string, _ bool) (string, error) {
					if strings.Contains(expr, "img.qrcode-img") {
						return fmt.Sprintf(`{"href":%q,"qr_id":"qr_closed","qr_status":"un_scanned","qr_image":%q}`, curURL, dataURI), nil
					}
					return "", ErrCDPClosed
				}
				mp = page
				return page, nil
			},
		})
		t.Cleanup(func() { _ = p.Close() })

		created, err := p.CreateLoginQRCode(context.Background(), "rednote")
		if err != nil {
			t.Fatalf("CreateLoginQRCode failed: %v", err)
		}
		st, err := p.GetLoginQRCodeStatus(context.Background(), created.SessionID)
		if err != nil {
			t.Fatalf("GetLoginQRCodeStatus failed: %v", err)
		}
		if st.Status != "expired" || st.LoggedIn || st.ExpiresIn != 0 {
			t.Fatalf("expected fail-fast expired status on ErrCDPClosed, got %+v", st)
		}
		deadline := time.Now().Add(time.Second)
		for !mp.closed.Load() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !mp.closed.Load() {
			t.Fatalf("expected browser page to be closed on ErrCDPClosed")
		}
	})

	t.Run("dual probe error fails fast while single transient eval error stays waiting", func(t *testing.T) {
		var mp *mockBrowserPage
		p := NewWithOptions(Options{
			EnableBrowserAuth: true,
			SessionDir:        t.TempDir(),
			browserLauncher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
				page := &mockBrowserPage{currentURL: initialURL}
				page.evalHandler = func(curURL, expr string, _ bool) (string, error) {
					if strings.Contains(expr, "img.qrcode-img") {
						return fmt.Sprintf(`{"href":%q,"qr_id":"qr_dual","qr_status":"un_scanned","qr_image":%q}`, curURL, dataURI), nil
					}
					return "", errors.New("execution context destroyed")
				}
				mp = page
				return page, nil
			},
		})
		t.Cleanup(func() { _ = p.Close() })

		created, err := p.CreateLoginQRCode(context.Background(), "rednote")
		if err != nil {
			t.Fatalf("CreateLoginQRCode failed: %v", err)
		}

		// Only EvalString fails while GetCookies succeeds -> remains waiting.
		st1, err := p.GetLoginQRCodeStatus(context.Background(), created.SessionID)
		if err != nil || st1.Status != "waiting" {
			t.Fatalf("expected waiting when only eval fails transiently, got err=%v st=%+v", err, st1)
		}

		// Now both EvalString and GetCookies fail while ctx is alive -> fail-fast expired.
		mp.mu.Lock()
		mp.getCookiesErr = errors.New("broken pipe")
		mp.mu.Unlock()
		st2, err := p.GetLoginQRCodeStatus(context.Background(), created.SessionID)
		if err != nil || st2.Status != "expired" || st2.ExpiresIn != 0 {
			t.Fatalf("expected fail-fast expired on dual probe failure, got err=%v st=%+v", err, st2)
		}
	})
}

func TestQRAuthSaveErrorTruthfulMessageAndSkipExpiredVictims(t *testing.T) {
	dataURI := newInstantQRDataURI()

	t.Run("disk persistence failure reports truthful message instead of claiming persisted", func(t *testing.T) {
		blockerFile := filepath.Join(t.TempDir(), "not_a_dir")
		if err := os.WriteFile(blockerFile, []byte("x"), 0o600); err != nil {
			t.Fatalf("WriteFile blocker: %v", err)
		}
		var mp *mockBrowserPage
		p := NewWithOptions(Options{
			EnableBrowserAuth: true,
			SessionDir:        blockerFile, // MkdirAll(blockerFile) fails because it's a regular file
			browserLauncher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
				page := &mockBrowserPage{currentURL: initialURL}
				page.evalHandler = func(curURL, expr string, _ bool) (string, error) {
					if strings.Contains(expr, "img.qrcode-img") {
						return fmt.Sprintf(`{"href":%q,"qr_id":"qr_saveerr","qr_status":"un_scanned","qr_image":%q}`, curURL, dataURI), nil
					}
					return fmt.Sprintf(`{"href":%q,"qr_id":"qr_saveerr","qr_status":"confirmed","logged_in":true,"is_guest":false,"user_id":"u1","nickname":"内存会话"}`, curURL), nil
				}
				mp = page
				return page, nil
			},
		})
		t.Cleanup(func() { _ = p.Close() })

		created, err := p.CreateLoginQRCode(context.Background(), "rednote")
		if err != nil {
			t.Fatalf("CreateLoginQRCode failed: %v", err)
		}
		mp.mu.Lock()
		mp.liveCookies = []cdpCookie{
			{Name: "web_session", Value: "040069mem_only_token_123456", Domain: ".rednote.com", Path: "/", HTTPOnly: true, Secure: true},
		}
		mp.mu.Unlock()

		st, err := p.GetLoginQRCodeStatus(context.Background(), created.SessionID)
		if err != nil {
			t.Fatalf("GetLoginQRCodeStatus failed: %v", err)
		}
		if st.Status != "confirmed" || !st.LoggedIn || st.Session == nil || st.Session.Persisted {
			t.Fatalf("expected confirmed in-memory session with Persisted=false, got %+v", st)
		}
		if strings.Contains(st.Message, "完成受限持久化") || !strings.Contains(st.Message, "持久化保存失败") {
			t.Fatalf("expected truthful persistence failure message, got %q", st.Message)
		}
	})

	t.Run("registerFlow skips expired victims when counting liveIDs", func(t *testing.T) {
		store := newSessionStore(t.TempDir())
		coord := newQRAuthCoordinator("", "", store, nil)
		t.Cleanup(func() { coord.Close() })

		now := time.Now()
		pageLive := &mockBrowserPage{}
		pageExpired := &mockBrowserPage{}
		pageNew := &mockBrowserPage{}

		flowLive := &activeQRFlow{
			sessionID: "flow_live",
			site:      scopeRedNote,
			createdAt: now,
			expiresAt: now.Add(5 * time.Minute),
			page:      pageLive,
		}
		flowExpired := &activeQRFlow{
			sessionID: "flow_expired",
			site:      scopeRedNote,
			createdAt: now.Add(-6 * time.Minute),
			expiresAt: now.Add(-10 * time.Second),
			page:      pageExpired,
		}
		coord.mu.Lock()
		coord.flows[flowLive.sessionID] = flowLive
		coord.flows[flowExpired.sessionID] = flowExpired
		coord.order = []string{flowLive.sessionID, flowExpired.sessionID}
		coord.mu.Unlock()

		flowNew := &activeQRFlow{
			sessionID: "flow_new",
			site:      scopeRedNote,
			createdAt: now,
			expiresAt: now.Add(5 * time.Minute),
			page:      pageNew,
		}
		if err := coord.registerFlow(flowNew); err != nil {
			t.Fatalf("registerFlow failed: %v", err)
		}

		deadline := time.Now().Add(time.Second)
		for !pageExpired.closed.Load() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !pageExpired.closed.Load() {
			t.Fatalf("expected expired victim page to be closed")
		}
		flowLive.mu.Lock()
		stillHasPage := flowLive.page != nil
		liveStatus := flowLive.finalStatus
		flowLive.mu.Unlock()
		if !stillHasPage || liveStatus != "" || pageLive.closed.Load() {
			t.Fatalf("legitimate live flow MUST NOT be evicted when expired victim frees a slot: hasPage=%v status=%q closed=%v", stillHasPage, liveStatus, pageLive.closed.Load())
		}
	})
}

func TestSessionStoreConcurrentSaveClearSerialization(t *testing.T) {
	dir := t.TempDir()
	st := newSessionStore(dir)

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				if (worker+i)%2 == 0 {
					_ = st.Save(scopeXiaohongshu, []cdpCookie{
						{Name: "web_session", Value: fmt.Sprintf("040069tok_%d_%d", worker, i), Domain: ".xiaohongshu.com", Path: "/"},
					}, &AuthUserSummary{UserID: fmt.Sprintf("u_%d", worker)})
				} else {
					_ = st.Clear()
				}
				_ = st.Info("")
				_ = st.CookieHeaderForScope(scopeXiaohongshu)
			}
		}(g)
	}
	wg.Wait()

	// Final Clear must leave memory and disk consistently empty.
	if err := st.Clear(); err != nil {
		t.Fatalf("final Clear failed: %v", err)
	}
	if info := st.Info(""); info.LoggedIn || info.Persisted {
		t.Fatalf("expected LoggedIn=false Persisted=false after final Clear, got %+v", info)
	}
	if _, err := os.Stat(filepath.Join(dir, sessionFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected session file removed after final Clear, err=%v", err)
	}

	// Final Save must leave memory and disk consistently populated.
	if err := st.Save(scopeXiaohongshu, []cdpCookie{
		{Name: "web_session", Value: "040069final_ok", Domain: ".xiaohongshu.com", Path: "/"},
	}, &AuthUserSummary{UserID: "u_final"}); err != nil {
		t.Fatalf("final Save failed: %v", err)
	}
	if info := st.Info(""); !info.LoggedIn || !info.Persisted {
		t.Fatalf("expected LoggedIn=true Persisted=true after final Save, got %+v", info)
	}
	if _, err := os.Stat(filepath.Join(dir, sessionFileName)); err != nil {
		t.Fatalf("expected session file present after final Save, err=%v", err)
	}
}

func startMockCDPWSServer(t *testing.T, handler func(conn net.Conn, br *bufio.Reader)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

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
		sum := sha1.Sum([]byte(secKey + wsGUID))
		acceptVal := base64.StdEncoding.EncodeToString(sum[:])
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", acceptVal)

		handler(conn, br)
	}()
	return "ws://" + ln.Addr().String() + "/devtools/page/test"
}

func readOneMaskedClientFrame(br *bufio.Reader) error {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return err
	}
	payloadLen := int(hdr[1] & 0x7f)
	if payloadLen == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return err
		}
		payloadLen = int(binary.BigEndian.Uint16(ext[:]))
	}
	var maskKey [4]byte
	if _, err := io.ReadFull(br, maskKey[:]); err != nil {
		return err
	}
	payload := make([]byte, payloadLen)
	_, err := io.ReadFull(br, payload)
	return err
}

func TestCDPWSConnClosesOnErrorCancelAndCloseFrame(t *testing.T) {
	t.Run("Close opcode 0x8 closes connection and marks closed", func(t *testing.T) {
		wsURL := startMockCDPWSServer(t, func(conn net.Conn, br *bufio.Reader) {
			if err := readOneMaskedClientFrame(br); err != nil {
				return
			}
			// Send unmasked RFC 6455 Close frame (FIN=1, opcode=0x8, len=0)
			_, _ = conn.Write([]byte{0x88, 0x00})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ws, err := dialCDPWebSocket(ctx, wsURL)
		if err != nil {
			t.Fatalf("dialCDPWebSocket failed: %v", err)
		}
		defer ws.Close()

		_, callErr := ws.Call(ctx, "Runtime.evaluate", map[string]any{"expression": "1"})
		if !errors.Is(callErr, ErrCDPClosed) {
			t.Fatalf("expected ErrCDPClosed on Close frame, got %v", callErr)
		}
		if !ws.closed.Load() {
			t.Fatalf("expected ws.closed=true after receiving Close opcode 0x8")
		}
		if _, err2 := ws.Call(ctx, "Runtime.evaluate", nil); !errors.Is(err2, ErrCDPClosed) {
			t.Fatalf("expected subsequent Call on closed ws to fail immediately with ErrCDPClosed, got %v", err2)
		}
	})

	t.Run("timeout mid-read closes connection preventing stream desync", func(t *testing.T) {
		serverRelease := make(chan struct{})
		t.Cleanup(func() { close(serverRelease) })
		wsURL := startMockCDPWSServer(t, func(conn net.Conn, br *bufio.Reader) {
			if err := readOneMaskedClientFrame(br); err != nil {
				return
			}
			// Send partial frame header without payload so client blocks mid-frame until timeout
			_, _ = conn.Write([]byte{0x81, 0x10, '{', '"', 'i'})
			<-serverRelease
		})
		ws, err := dialCDPWebSocket(context.Background(), wsURL)
		if err != nil {
			t.Fatalf("dialCDPWebSocket failed: %v", err)
		}
		defer ws.Close()

		callCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		_, callErr := ws.Call(callCtx, "Runtime.evaluate", map[string]any{"expression": "1"})
		if !errors.Is(callErr, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded on mid-frame timeout, got %v", callErr)
		}
		if !ws.closed.Load() {
			t.Fatalf("expected ws.closed=true immediately after readMessage timeout error")
		}
		if _, err2 := ws.Call(context.Background(), "Runtime.evaluate", nil); !errors.Is(err2, ErrCDPClosed) {
			t.Fatalf("expected subsequent Call after timeout to return ErrCDPClosed, got %v", err2)
		}
	})

	t.Run("Browser.close EOF triggers graceful waitDone and cleans profileDir", func(t *testing.T) {
		profileDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(profileDir, "Preferences"), []byte("{}"), 0o600); err != nil {
			t.Fatalf("seed profileDir failed: %v", err)
		}
		browserCloseSeen := make(chan struct{})
		wsURL := startMockCDPWSServer(t, func(conn net.Conn, br *bufio.Reader) {
			if err := readOneMaskedClientFrame(br); err != nil {
				return
			}
			close(browserCloseSeen)
			// Simulate Chromium closing TCP immediately upon receiving Browser.close (io.EOF)
		})
		ws, err := dialCDPWebSocket(context.Background(), wsURL)
		if err != nil {
			t.Fatalf("dialCDPWebSocket failed: %v", err)
		}

		waitDone := make(chan struct{})
		go func() {
			<-browserCloseSeen
			time.Sleep(80 * time.Millisecond)
			close(waitDone)
		}()

		sess := &cdpBrowserSession{
			profileDir: profileDir,
			ws:         ws,
			waitDone:   waitDone,
		}
		start := time.Now()
		sess.Close()
		elapsed := time.Since(start)
		if elapsed < 50*time.Millisecond {
			t.Fatalf("expected Close() to wait for graceful waitDone after Browser.close EOF, returned in %v", elapsed)
		}
		if _, statErr := os.Stat(profileDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected profileDir removed after Close(), statErr=%v", statErr)
		}
	})
}

func TestCDPProcHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_XHS_CDP_HELPER_PROCESS") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func TestCDPProcessTreeKillAndCleanup(t *testing.T) {
	profileDir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCDPProcHelperProcess$")
	cmd.Env = append(os.Environ(), "GO_WANT_XHS_CDP_HELPER_PROCESS=1")
	configureCDPProcessAttrs(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper subprocess failed: %v", err)
	}
	procHandle := attachCDPProcessTree(cmd)
	if !procHandle.hasProcessTreeGuard() {
		t.Fatalf("expected OS process-tree guard (Windows Job Object / Unix pgid) to attach cleanly")
	}
	waitDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waitDone)
	}()

	sess := &cdpBrowserSession{
		cmd:        cmd,
		profileDir: profileDir,
		proc:       procHandle,
		waitDone:   waitDone,
	}
	sess.Close()

	if runtime.GOOS == "windows" && procHandle.hasProcessTreeGuard() {
		t.Fatalf("expected Windows Job Object handle to be closed and cleared after Close()")
	}

	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected helper subprocess tree to terminate cleanly via cdpBrowserSession.Close()")
	}
	if _, err := os.Stat(profileDir); !os.IsNotExist(err) {
		t.Fatalf("expected profileDir removed after process tree exit, err=%v", err)
	}
}

func TestCommentStatusErrorReasonSchema(t *testing.T) {
	clean := CommentStatus{
		Requested: true,
		Loaded:    true,
		Source:    "web_session_paginated",
	}
	rawClean, err := json.Marshal(clean)
	if err != nil {
		t.Fatalf("marshal clean CommentStatus: %v", err)
	}
	if strings.Contains(string(rawClean), "error_reason") {
		t.Fatalf("expected error_reason omitted when empty, got %s", rawClean)
	}

	withErr := CommentStatus{
		Requested:   true,
		Loaded:      false,
		HasMore:     true,
		Source:      "web_session_paginated",
		ErrorReason: "login_required",
	}
	rawErr, err := json.Marshal(withErr)
	if err != nil {
		t.Fatalf("marshal error CommentStatus: %v", err)
	}
	if !strings.Contains(string(rawErr), `"error_reason":"login_required"`) {
		t.Fatalf("expected error_reason serialized when non-empty, got %s", rawErr)
	}
}

func TestCookieRFC6265ValidationDomainPathHostPrefixAndRedNotePriority(t *testing.T) {
	t.Run("RFC 6265 token, domain, path validation and __Host- filtering", func(t *testing.T) {
		jar := newSafeCookieJar()
		jar.setSafe("good_name", "good_val_123")
		jar.setSafe("bad:name", "val")
		jar.setSafe("bad/name", "val")
		jar.setSafe("bad@name", "val")
		jar.setSafe("non_ascii_名", "val")
		jar.setSafe("space_val", "a b")
		jar.setSafe("non_ascii_val", "中文值")
		if got := jar.format(); got != "good_name=good_val_123" {
			t.Fatalf("expected only RFC 6265 valid token kept, got %q", got)
		}

		store := newSessionStore(t.TempDir())
		// Save MUST reject unauthenticated / guest cookie sets.
		if err := store.Save(scopeXiaohongshu, []cdpCookie{
			{Name: "web_session", Value: "030037guest_only", Domain: ".xiaohongshu.com", Path: "/"},
		}, nil); err == nil {
			t.Fatalf("expected Save to reject guest-only cookie slice")
		}

		// Save valid session alongside malformed domain/path, __Host-, subdomain edith, and subpath cookies.
		if err := store.Save(scopeXiaohongshu, []cdpCookie{
			{Name: "web_session", Value: "040069root_auth_tok", Domain: ".xiaohongshu.com", Path: "/", HTTPOnly: true, Secure: true, SameSite: "Lax", Expires: float64(time.Now().Add(time.Hour).Unix())},
			{Name: "a1", Value: "root_a1", Domain: ".xiaohongshu.com", Path: "/"},
			{Name: "a1", Value: "www_exact_a1", Domain: "www.xiaohongshu.com", Path: "/"},
			{Name: "a1", Value: "explore_path_a1", Domain: "www.xiaohongshu.com", Path: "/explore"},
			{Name: "a1", Value: "edith_sub_a1", Domain: "edith.xiaohongshu.com", Path: "/"},
			// Subdomain guest web_session after primary auth web_session MUST NOT invalidate login!
			{Name: "web_session", Value: "030037edith_guest", Domain: "edith.xiaohongshu.com", Path: "/"},
			// Primary host guest web_session after primary auth MUST NOT override auth value!
			{Name: "web_session", Value: "030037www_guest", Domain: "www.xiaohongshu.com", Path: "/"},
			// __Host- cookie must be omitted from CDP domain injection
			{Name: "__Host-csrf", Value: "host_tok", Domain: ".xiaohongshu.com", Path: "/", Secure: true},
			// Malformed domain & path must be stripped by sanitizeScopedCDPCookies
			{Name: "bad_dom", Value: "x", Domain: "bad\r\n.xiaohongshu.com", Path: "/"},
			{Name: "bad_path", Value: "x", Domain: ".xiaohongshu.com", Path: "/bad\r\n;x"},
			{Name: "bad_rel_path", Value: "x", Domain: ".xiaohongshu.com", Path: "relative"},
		}, nil); err != nil {
			t.Fatalf("Save valid session failed: %v", err)
		}

		// Secondary Save with empty/guest slice MUST NOT overwrite existing valid session!
		if err := store.Save(scopeXiaohongshu, []cdpCookie{}, nil); err == nil {
			t.Fatalf("expected Save to refuse overwriting valid session with empty slice")
		}
		if !store.Info("").LoggedIn {
			t.Fatalf("existing valid session must stay intact after rejected Save")
		}

		// RFC 6265 CookieHeaderForURL matching & specificity
		hdrRoot := store.CookieHeaderForURL(scopeXiaohongshu, "https://www.xiaohongshu.com/")
		if !strings.Contains(hdrRoot, "a1=www_exact_a1") || strings.Contains(hdrRoot, "edith_sub_a1") || strings.Contains(hdrRoot, "explore_path_a1") {
			t.Fatalf("unexpected www root cookie header: %q", hdrRoot)
		}
		hdrExplore := store.CookieHeaderForURL(scopeXiaohongshu, "https://www.xiaohongshu.com/explore/66112233445566778899aabb")
		if !strings.Contains(hdrExplore, "a1=explore_path_a1") || !strings.Contains(hdrExplore, "web_session=040069root_auth_tok") {
			t.Fatalf("expected /explore subpath cookie to outrank / on /explore/: %q", hdrExplore)
		}
		hdrEdith := store.CookieHeaderForURL(scopeXiaohongshu, "https://edith.xiaohongshu.com/api/sns/web/v1/feed")
		if !strings.Contains(hdrEdith, "a1=edith_sub_a1") {
			t.Fatalf("expected edith exact host cookie on edith URL, got %q", hdrEdith)
		}
		if hdrHTTP := store.CookieHeaderForURL(scopeXiaohongshu, "http://www.xiaohongshu.com/explore/1"); hdrHTTP != "" {
			t.Fatalf("expected empty cookie header on non-HTTPS URL, got %q", hdrHTTP)
		}
		if hdrCross := store.CookieHeaderForURL(scopeXiaohongshu, "https://www.rednote.com/explore/1"); hdrCross != "" {
			t.Fatalf("expected empty cookie header on cross-TLD URL, got %q", hdrCross)
		}

		// CDPCookiesForScope skips __Host- and preserves structured attributes
		cdpCks := store.CDPCookiesForScope(scopeXiaohongshu)
		foundAuthStructured := false
		for _, c := range cdpCks {
			if strings.HasPrefix(strings.ToLower(c.Name), "__host-") {
				t.Fatalf("CDPCookiesForScope must filter __Host- cookies: %+v", c)
			}
			if c.Name == "bad_dom" || c.Name == "bad_path" || c.Name == "bad_rel_path" {
				t.Fatalf("malformed cookie survived sanitization: %+v", c)
			}
			if c.Name == "web_session" && c.Value == "040069root_auth_tok" && c.HTTPOnly && c.SameSite == "Lax" && c.Expires > 0 {
				foundAuthStructured = true
			}
		}
		if !foundAuthStructured {
			t.Fatalf("expected structured HttpOnly/SameSite/Expires web_session in CDPCookiesForScope, got %+v", cdpCks)
		}

		// buildScopedCDPCookies uses structured SessionStore cookies (branch 2 no longer dead code!)
		// AND guards explicit guest 030037... credentials from launching Chrome.
		p := NewWithOptions(Options{SessionDir: filepath.Dir(store.storagePath)})
		csFromStore := newScopedCookieStore(&registry.ParseRequest{}, "https://www.xiaohongshu.com/explore/66112233445566778899aabb", "https://www.xiaohongshu.com/explore/66112233445566778899aabb", nil, p.sessions)
		builtStore := p.buildScopedCDPCookies(scopeXiaohongshu, csFromStore)
		hasHTTPOnly := false
		for _, c := range builtStore {
			if c.Name == "web_session" && c.HTTPOnly && c.SameSite == "Lax" {
				hasHTTPOnly = true
			}
		}
		if !hasHTTPOnly {
			t.Fatalf("buildScopedCDPCookies must preserve structured SessionStore cookies, got %+v", builtStore)
		}

		// Guest explicit cookie MUST return nil from buildScopedCDPCookies (never launch Chrome!)
		csGuest := newScopedCookieStore(&registry.ParseRequest{Cookie: "web_session=030037guest_abc; a1=g1"}, "https://www.xiaohongshu.com/explore/66112233445566778899aabb", "https://www.xiaohongshu.com/explore/66112233445566778899aabb", nil, p.sessions)
		if gotGuest := p.buildScopedCDPCookies(scopeXiaohongshu, csGuest); len(gotGuest) != 0 {
			t.Fatalf("expected nil CDP cookies for guest 030037 web_session, got %+v", gotGuest)
		}

		// Explicit authenticated cookie skips __Host-
		csExp := newScopedCookieStore(&registry.ParseRequest{Cookie: "web_session=040069exp_ok; __Host-x=1; a1=e1"}, "https://www.xiaohongshu.com/explore/66112233445566778899aabb", "https://www.xiaohongshu.com/explore/66112233445566778899aabb", nil, nil)
		builtExp := p.buildScopedCDPCookies(scopeXiaohongshu, csExp)
		for _, c := range builtExp {
			if strings.HasPrefix(strings.ToLower(c.Name), "__host-") {
				t.Fatalf("explicit buildScopedCDPCookies must skip __Host-, got %+v", builtExp)
			}
		}
		if len(builtExp) != 2 {
			t.Fatalf("expected 2 explicit CDP cookies (web_session, a1), got %+v", builtExp)
		}
	})

	t.Run("REDNOTE_COOKIE fallback priority: rednote_cookie > req.Cookie > SessionStore > REDNOTE_COOKIE", func(t *testing.T) {
		t.Setenv("REDNOTE_COOKIE", "web_session=040069env_rednote; a1=env_rn")
		rnURL := "https://www.rednote.com/explore/66112233445566778899aabb"

		store := newSessionStore(t.TempDir())
		if err := store.Save(scopeRedNote, []cdpCookie{
			{Name: "web_session", Value: "040069store_rednote", Domain: ".rednote.com", Path: "/", Secure: true},
		}, nil); err != nil {
			t.Fatalf("Save rednote session: %v", err)
		}

		// 1. No request cookie, SessionStore present -> SessionStore beats REDNOTE_COOKIE env!
		cs1 := newScopedCookieStore(&registry.ParseRequest{URL: rnURL}, rnURL, rnURL, nil, store)
		if hdr, _ := cs1.headerForURL(rnURL); !strings.Contains(hdr, "040069store_rednote") || strings.Contains(hdr, "040069env_rednote") {
			t.Fatalf("expected SessionStore to outrank REDNOTE_COOKIE env, got %q", hdr)
		}

		// 2. req.Cookie on rednote target -> req.Cookie beats SessionStore and REDNOTE_COOKIE!
		cs2 := newScopedCookieStore(&registry.ParseRequest{URL: rnURL, Cookie: "web_session=040069req_rednote"}, rnURL, rnURL, nil, store)
		if hdr, _ := cs2.headerForURL(rnURL); !strings.Contains(hdr, "040069req_rednote") {
			t.Fatalf("expected req.Cookie to outrank SessionStore & REDNOTE_COOKIE, got %q", hdr)
		}

		// 3. Explicit rednote_cookie param -> beats req.Cookie, SessionStore, REDNOTE_COOKIE!
		cs3 := newScopedCookieStore(&registry.ParseRequest{
			URL:    rnURL,
			Cookie: "web_session=040069req_rednote",
			Params: map[string]string{"rednote_cookie": "web_session=040069param_rednote"},
		}, rnURL, rnURL, nil, store)
		if hdr, _ := cs3.headerForURL(rnURL); !strings.Contains(hdr, "040069param_rednote") {
			t.Fatalf("expected rednote_cookie param to outrank all others, got %q", hdr)
		}

		// 4. No request cookie and empty SessionStore -> falls back to REDNOTE_COOKIE env!
		cs4 := newScopedCookieStore(&registry.ParseRequest{URL: rnURL}, rnURL, rnURL, nil, nil)
		if hdr, _ := cs4.headerForURL(rnURL); !strings.Contains(hdr, "040069env_rednote") {
			t.Fatalf("expected REDNOTE_COOKIE env fallback when no req/store cookie, got %q", hdr)
		}
	})
}

func TestBrowserCommentPaginationSoftTimeoutNullGuardErrorReasonAndZeroRecovery(t *testing.T) {
	const noteID = "6ac624ab000000001403bb20"

	t.Run("buildPiniaCommentPaginationJS injects dual-anchor soft deadline and 0-page fast return", func(t *testing.T) {
		js := buildPiniaCommentPaginationJS(noteID, 0, 0, 12000, 1790000000000)
		for _, want := range []string{
			"const maxPages = 0;",
			"const maxSubPages = 0;",
			"const softDeadlineMS = 12000;",
			"const softDeadlineUnixMS = 1790000000000;",
			"if (maxPages === 0 && maxSubPages === 0)",
			"classifyCatchErr",
			"network_restricted",
			"captcha_required",
			"truncated_by_budget",
		} {
			if !strings.Contains(js, want) {
				t.Fatalf("expected %q in pagination JS", want)
			}
		}
	})

	t.Run("browser note recovery with include_comments=0 passes maxPages=0 and maxSubPages=0", func(t *testing.T) {
		sessionDir := t.TempDir()
		st := newSessionStore(sessionDir)
		// Authenticated rednote.com QR session recovers a xiaohongshu.com URL whose anonymous direct HTTP hits /login.
		_ = st.Save(scopeRedNote, []cdpCookie{
			{Name: "web_session", Value: "040069rec_rn_sess", Domain: ".rednote.com", Path: "/", Secure: true},
		}, nil)

		// Direct HTTP bounces anonymous xiaohongshu.com request to /login -> triggers browser note recovery!
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/login", http.StatusFound)
		}))
		defer srv.Close()

		var capturedExpr string
		p := NewWithOptions(Options{
			Client:            httpxtest.NewHostRewriteClient(srv),
			EnableBrowserAuth: true,
			SessionDir:        sessionDir,
			browserLauncher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
				mp := &mockBrowserPage{currentURL: initialURL}
				mp.evalHandler = func(_, expr string, _ bool) (string, error) {
					capturedExpr = expr
					return `{"logged_in":true,"pages":0,"sub_pages":0,"note":{"noteId":"` + noteID + `","type":"normal","title":"Recovered","imageList":[{"fileId":"notes_pre_post/rec_img","width":1080,"height":1440}]}}`, nil
				}
				return mp, nil
			},
		})
		t.Cleanup(func() { _ = p.Close() })

		res, err := p.Parse(context.Background(), &registry.ParseRequest{
			URL: "https://www.xiaohongshu.com/explore/" + noteID,
		})
		if err != nil || res.Media == nil || res.Media.Title != "Recovered" {
			t.Fatalf("expected browser note recovery to succeed, got res=%+v err=%v", res, err)
		}
		if !strings.Contains(capturedExpr, "const maxPages = 0;") || !strings.Contains(capturedExpr, "const maxSubPages = 0;") {
			t.Fatalf("note recovery without include_comments MUST pass maxPages=0, maxSubPages=0, got expr=%s", capturedExpr)
		}
	})

	t.Run("null/{}/firstRequestFinish:false never wipe SSR comments and ErrorReason wires cleanly", func(t *testing.T) {
		ssrHTML := `<script>window.__INITIAL_STATE__ = {
			"note": {"noteDetailMap": {"` + noteID + `": {
				"note": {
					"noteId": "` + noteID + `",
					"type": "normal",
					"title": "SSR评论保留测试",
					"imageList": [{"fileId": "notes_pre_post/main_keep", "width": 1080, "height": 1440}]
				},
				"comments": {
					"hasMore": true,
					"list": [{
						"id": "ssr_keep_1",
						"content": "有效SSR评论",
						"userInfo": {"userId": "u_s1", "nickname": "SSR用户"},
						"pictures": [{"fileId": "notes_pre_post/ssr_cmt_img", "width": 800, "height": 800}]
					}]
				}
			}}}
		};</script>`

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/explore/"+noteID {
				_, _ = w.Write([]byte(ssrHTML))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		cases := []struct {
			name           string
			evalResp       string
			evalErr        error
			wantReason     string
			wantCommentID  string
			wantLoaded     bool
			wantMediaCount int
		}{
			{
				name:           "null comments preserves SSR comments",
				evalResp:       `{"logged_in":true,"comments":null}`,
				wantReason:     "invalid_response",
				wantCommentID:  "ssr_keep_1",
				wantLoaded:     true,
				wantMediaCount: 2,
			},
			{
				name:           "empty object comments preserves SSR comments",
				evalResp:       `{"logged_in":true,"comments":{}}`,
				wantReason:     "invalid_response",
				wantCommentID:  "ssr_keep_1",
				wantLoaded:     true,
				wantMediaCount: 2,
			},
			{
				name:           "firstRequestFinish:false preserves SSR comments",
				evalResp:       `{"logged_in":true,"comments":{"list":[],"hasMore":true,"firstRequestFinish":false}}`,
				wantReason:     "invalid_response",
				wantCommentID:  "ssr_keep_1",
				wantLoaded:     true,
				wantMediaCount: 2,
			},
			{
				name:           "logged_in:false sets login_required and preserves SSR",
				evalResp:       `{"logged_in":false,"login_required":true,"error_reason":"login_required","comments":{"list":[]}}`,
				wantReason:     "login_required",
				wantCommentID:  "ssr_keep_1",
				wantLoaded:     true,
				wantMediaCount: 2,
			},
			{
				name:           "net_risk sets network_restricted and preserves SSR",
				evalResp:       `{"net_risk":true,"error_reason":"network_restricted"}`,
				wantReason:     "network_restricted",
				wantCommentID:  "ssr_keep_1",
				wantLoaded:     true,
				wantMediaCount: 2,
			},
			{
				name:           "soft timeout preserves partial paginated comments with error_reason=timeout",
				evalResp:       `{"logged_in":true,"truncated_by_budget":true,"error_reason":"timeout","pages":5,"comments":{"hasMore":true,"list":[{"id":"partial_p5","content":"部分已抓评论","userInfo":{"userId":"u_p5","nickname":"分页用户"}}]}}`,
				wantReason:     "timeout",
				wantCommentID:  "partial_p5",
				wantLoaded:     true,
				wantMediaCount: 1,
			},
			{
				name:           "risk_blocked sets captcha_required with partial paginated comments",
				evalResp:       `{"logged_in":true,"risk_blocked":true,"error_reason":"captcha_required","pages":2,"comments":{"hasMore":true,"list":[{"id":"partial_cap","content":"风控前已抓评论","userInfo":{"userId":"u_c","nickname":"用户"}}]}}`,
				wantReason:     "captcha_required",
				wantCommentID:  "partial_cap",
				wantLoaded:     true,
				wantMediaCount: 1,
			},
			{
				name:           "Go context.DeadlineExceeded sets timeout and preserves SSR",
				evalErr:        context.DeadlineExceeded,
				wantReason:     "timeout",
				wantCommentID:  "ssr_keep_1",
				wantLoaded:     true,
				wantMediaCount: 2,
			},
			{
				name:           "generic browser error sets browser_error and preserves SSR",
				evalErr:        errors.New("cdp websocket crash"),
				wantReason:     "browser_error",
				wantCommentID:  "ssr_keep_1",
				wantLoaded:     true,
				wantMediaCount: 2,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sessionDir := t.TempDir()
				st := newSessionStore(sessionDir)
				_ = st.Save(scopeXiaohongshu, []cdpCookie{
					{Name: "web_session", Value: "040069pag_err_sess", Domain: ".xiaohongshu.com", Path: "/", Secure: true},
				}, nil)

				p := NewWithOptions(Options{
					Client:            httpxtest.NewHostRewriteClient(srv),
					EnableBrowserAuth: true,
					SessionDir:        sessionDir,
					browserLauncher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
						mp := &mockBrowserPage{currentURL: initialURL}
						mp.evalHandler = func(_, _ string, _ bool) (string, error) {
							return tc.evalResp, tc.evalErr
						}
						return mp, nil
					},
				})
				t.Cleanup(func() { _ = p.Close() })

				res, err := p.Parse(context.Background(), &registry.ParseRequest{
					URL:    "https://www.xiaohongshu.com/explore/" + noteID,
					Params: map[string]string{"include_comments": "1"},
				})
				if err != nil {
					t.Fatalf("Parse failed: %v", err)
				}
				cs := res.Media.Extra["comment_status"].(CommentStatus)
				if cs.Loaded != tc.wantLoaded || !cs.HasMore || cs.ErrorReason != tc.wantReason {
					t.Fatalf("unexpected comment_status: got %+v, want loaded=%v hasMore=true reason=%q", cs, tc.wantLoaded, tc.wantReason)
				}
				cmts := res.Media.Extra["comments"].([]CommentItem)
				if len(cmts) == 0 || cmts[0].CommentID != tc.wantCommentID {
					t.Fatalf("unexpected comments: got %+v, want first=%q", cmts, tc.wantCommentID)
				}
				items := res.Media.Extra["media_items"].([]UnifiedMediaItem)
				if len(items) != tc.wantMediaCount {
					t.Fatalf("expected %d media_items, got %d (%+v)", tc.wantMediaCount, len(items), items)
				}
			})
		}
	})
}

func TestQRAuthScanSuccessFloorExtensionRotationDOMAndParity(t *testing.T) {
	dataURI := newInstantQRDataURI()
	otherPNG := buildSyntheticPNGBytesWithSize(80, 80)
	otherDataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(otherPNG)

	t.Run("isValidQRCodePNG rejects non-PNG and tiny icons (<64x64)", func(t *testing.T) {
		if isValidQRCodePNG([]byte("<svg></svg>")) {
			t.Fatalf("expected SVG rejected")
		}
		if isValidQRCodePNG(buildSyntheticPNGBytesWithSize(32, 32)) {
			t.Fatalf("expected 32x32 PNG rejected")
		}
		if !isValidQRCodePNG(buildSyntheticPNGBytesWithSize(64, 64)) {
			t.Fatalf("expected 64x64 PNG accepted")
		}
	})

	t.Run("scan_success, dom_scanned, 60s floor extension, and dom_expired synchronous close", func(t *testing.T) {
		var mp *mockBrowserPage
		var probeResp atomic.Value
		probeResp.Store(`{"href":"https://www.xiaohongshu.com/explore","qr_id":"qr_floor_1","qr_status":"scan_success"}`)

		p := NewWithOptions(Options{
			EnableBrowserAuth: true,
			SessionDir:        t.TempDir(),
			browserLauncher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
				page := &mockBrowserPage{currentURL: initialURL}
				page.evalHandler = func(curURL, expr string, _ bool) (string, error) {
					if strings.Contains(expr, "img.qrcode-img") {
						return fmt.Sprintf(`{"href":%q,"qr_id":"qr_floor_1","qr_status":"un_scanned","qr_image":%q}`, curURL, dataURI), nil
					}
					return probeResp.Load().(string), nil
				}
				mp = page
				return page, nil
			},
		})
		t.Cleanup(func() { _ = p.Close() })

		created, err := p.CreateLoginQRCode(context.Background(), "xiaohongshu")
		if err != nil {
			t.Fatalf("CreateLoginQRCode failed: %v", err)
		}
		if created.ExpiresIn != 300 {
			t.Fatalf("expected 300s QR pending TTL, got %d", created.ExpiresIn)
		}

		// Force flow near expiry (15s remaining) so first scan_success triggers 60s floor extension.
		flow, _ := p.qrAuth.lookupFlow(created.SessionID)
		flow.mu.Lock()
		flow.expiresAt = time.Now().Add(15 * time.Second)
		flow.mu.Unlock()

		stScanned, err := p.GetLoginQRCodeStatus(context.Background(), created.SessionID)
		if err != nil || stScanned.Status != "scanned" || stScanned.ExpiresIn < 55 || stScanned.ExpiresIn > 61 {
			t.Fatalf("expected scan_success -> scanned with 60s floor extension, got err=%v st=%+v", err, stScanned)
		}

		// Second scan poll with dom_scanned must NOT keep extending endlessly.
		flow.mu.Lock()
		prevExp := flow.expiresAt
		flow.mu.Unlock()
		probeResp.Store(`{"href":"https://www.xiaohongshu.com/explore","qr_id":"qr_floor_1","qr_status":"un_scanned","dom_scanned":true}`)
		stDomScan, err := p.GetLoginQRCodeStatus(context.Background(), created.SessionID)
		if err != nil || stDomScan.Status != "scanned" {
			t.Fatalf("expected dom_scanned -> scanned, got err=%v st=%+v", err, stDomScan)
		}
		flow.mu.Lock()
		if !flow.expiresAt.Equal(prevExp) {
			t.Fatalf("floor extension must apply only once")
		}
		flow.mu.Unlock()

		// dom_expired marks expired and synchronously closes browser BEFORE returning.
		probeResp.Store(`{"href":"https://www.xiaohongshu.com/explore","qr_id":"qr_floor_1","qr_status":"un_scanned","dom_expired":true}`)
		stExp, err := p.GetLoginQRCodeStatus(context.Background(), created.SessionID)
		if err != nil || stExp.Status != "expired" {
			t.Fatalf("expected dom_expired -> expired, got err=%v st=%+v", err, stExp)
		}
		if !mp.closed.Load() {
			t.Fatalf("expected synchronous browser close on dom_expired before GetLoginQRCodeStatus returns")
		}
	})

	t.Run("qr_id and qr_image rotation mark expired and synchronously close browser", func(t *testing.T) {
		for _, mode := range []string{"qr_id_rotation", "qr_image_rotation"} {
			t.Run(mode, func(t *testing.T) {
				var mp *mockBrowserPage
				p := NewWithOptions(Options{
					EnableBrowserAuth: true,
					SessionDir:        t.TempDir(),
					browserLauncher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
						page := &mockBrowserPage{currentURL: initialURL}
						page.evalHandler = func(curURL, expr string, _ bool) (string, error) {
							if strings.Contains(expr, "img.qrcode-img") {
								return fmt.Sprintf(`{"href":%q,"qr_id":"qr_orig","qr_status":"un_scanned","qr_image":%q}`, curURL, dataURI), nil
							}
							if mode == "qr_id_rotation" {
								return fmt.Sprintf(`{"href":%q,"qr_id":"qr_rotated_new","qr_status":"un_scanned","qr_image":%q}`, curURL, dataURI), nil
							}
							return fmt.Sprintf(`{"href":%q,"qr_id":"qr_orig","qr_status":"un_scanned","qr_image":%q}`, curURL, otherDataURI), nil
						}
						mp = page
						return page, nil
					},
				})
				t.Cleanup(func() { _ = p.Close() })

				created, err := p.CreateLoginQRCode(context.Background(), "xiaohongshu")
				if err != nil {
					t.Fatalf("CreateLoginQRCode failed: %v", err)
				}
				st, err := p.GetLoginQRCodeStatus(context.Background(), created.SessionID)
				if err != nil || st.Status != "expired" || st.QRID != "qr_orig" {
					t.Fatalf("expected expired without overwriting original qr_id, got err=%v st=%+v", err, st)
				}
				if !mp.closed.Load() {
					t.Fatalf("expected synchronous browser close on %s", mode)
				}
			})
		}
	})

	t.Run("GetCookies retry clears transient ckErr, guards SSO overwrite, and retries profile on nav destroy", func(t *testing.T) {
		var ckCalls atomic.Int32
		var statusEvalCalls atomic.Int32
		var capturedURLs []string
		var urlsMu sync.Mutex

		// Use custom wrapper implementing browserPageHandle to simulate per-call GetCookies transitions.
		p := NewWithOptions(Options{
			EnableBrowserAuth: true,
			SessionDir:        t.TempDir(),
			browserLauncher: func(_ context.Context, _, initialURL string) (browserPageHandle, error) {
				mp := &cookieRetryMockPage{
					currentURL: initialURL,
					onGetCookies: func(urls []string) ([]cdpCookie, error) {
						urlsMu.Lock()
						capturedURLs = append([]string(nil), urls...)
						urlsMu.Unlock()
						n := ckCalls.Add(1)
						switch n {
						case 1:
							// Initial snapshot during CreateQRCode
							return nil, nil
						case 2:
							// First GetCookies in GetQRCodeStatus fails transiently
							return nil, errors.New("transient ipc blip")
						case 3:
							// Retry GetCookies succeeds with confirmed cookie
							return []cdpCookie{
								{Name: "web_session", Value: "040069confirmed_after_retry", Domain: ".rednote.com", Path: "/", HTTPOnly: true, Secure: true},
							}, nil
						default:
							// Second settle GetCookies during SSO redirect returns guest cookie -> MUST NOT overwrite confirmed!
							return []cdpCookie{
								{Name: "web_session", Value: "030037sso_transient_guest", Domain: ".rednote.com", Path: "/"},
							}, nil
						}
					},
					onEval: func(curURL, expr string) (string, error) {
						if strings.Contains(expr, "img.qrcode-img") {
							return fmt.Sprintf(`{"href":%q,"qr_id":"qr_retry","qr_status":"un_scanned","qr_image":%q}`, curURL, dataURI), nil
						}
						n := statusEvalCalls.Add(1)
						switch n {
						case 1:
							// Initial status eval reports Pinia logged in (nickname still empty)
							return fmt.Sprintf(`{"href":%q,"qr_id":"qr_retry","qr_status":"confirmed","logged_in":true,"is_guest":false}`, curURL), nil
						case 2:
							// First post-confirm profile eval hits navigation context destroy -> should retry!
							return "", errors.New("Execution context was destroyed")
						default:
							return fmt.Sprintf(`{"href":%q,"qr_id":"qr_retry","qr_status":"confirmed","logged_in":true,"is_guest":false,"user_id":"u_retry","nickname":"重试成功昵称","avatar":"http://sns-avatar-qc.xhscdn.com/a.jpg"}`, curURL), nil
						}
					},
				}
				return mp, nil
			},
		})
		t.Cleanup(func() { _ = p.Close() })

		created, err := p.CreateLoginQRCode(context.Background(), "rednote")
		if err != nil {
			t.Fatalf("CreateLoginQRCode failed: %v", err)
		}
		st, err := p.GetLoginQRCodeStatus(context.Background(), created.SessionID)
		if err != nil || st.Status != "confirmed" || !st.LoggedIn {
			t.Fatalf("expected confirmed after clearing transient ckErr, got err=%v st=%+v", err, st)
		}
		if st.Session == nil || st.Session.User == nil || st.Session.User.Nickname != "重试成功昵称" {
			t.Fatalf("expected profile recovered after nav-destroy retry, got %+v", st.Session)
		}
		if hdr := p.sessions.CookieHeaderForScope(scopeRedNote); !strings.Contains(hdr, "040069confirmed_after_retry") {
			t.Fatalf("SSO guest cookie must NOT overwrite confirmed web_session, got %q", hdr)
		}
		urlsMu.Lock()
		hasWebAPI := false
		for _, u := range capturedURLs {
			if u == "https://webapi.rednote.com" {
				hasWebAPI = true
			}
		}
		urlsMu.Unlock()
		if !hasWebAPI {
			t.Fatalf("expected xhsCookieQueryURLs() to include https://webapi.rednote.com, got %v", capturedURLs)
		}
	})

	t.Run("NewWithOptions isolation and GetAuthSessionInfo BrowserBin parity (#52 #8)", func(t *testing.T) {
		// 1. Only browserLauncher set -> MUST NOT initialize sessions or qrAuth (zero host %APPDATA% access!)
		pLauncherOnly := NewWithOptions(Options{
			browserLauncher: func(_ context.Context, _, _ string) (browserPageHandle, error) {
				return &mockBrowserPage{}, nil
			},
			BrowserBin: filepath.Join(t.TempDir(), "nonexistent-browser-bin-xyz"),
		})
		if pLauncherOnly.sessions != nil || pLauncherOnly.qrAuth != nil {
			t.Fatalf("Options{browserLauncher} alone must NOT initialize sessions or qrAuth")
		}
		if info := pLauncherOnly.GetAuthSessionInfo(); info.BrowserAvailable {
			t.Fatalf("GetAuthSessionInfo must pass p.opts.BrowserBin when sessions==nil, got BrowserAvailable=true")
		}

		// 2. SessionDir without EnableBrowserAuth -> initializes sessions ONLY, NOT qrAuth!
		pDirOnly := NewWithOptions(Options{
			EnableBrowserAuth: false,
			SessionDir:        t.TempDir(),
		})
		if pDirOnly.sessions == nil || pDirOnly.qrAuth != nil {
			t.Fatalf("SessionDir without EnableBrowserAuth must initialize sessions only (qrAuth must be nil)")
		}
		if _, err := pDirOnly.CreateLoginQRCode(context.Background(), "auto"); err == nil {
			t.Fatalf("expected CreateLoginQRCode to fail when EnableBrowserAuth=false")
		}
	})
}

type cookieRetryMockPage struct {
	currentURL   string
	closed       atomic.Bool
	onGetCookies func(urls []string) ([]cdpCookie, error)
	onEval       func(curURL, expr string) (string, error)
}

func (m *cookieRetryMockPage) Navigate(_ context.Context, u string) error {
	m.currentURL = u
	return nil
}

func (m *cookieRetryMockPage) EvalString(_ context.Context, expr string, _ bool) (string, error) {
	if m.onEval != nil {
		return m.onEval(m.currentURL, expr)
	}
	return "{}", nil
}

func (m *cookieRetryMockPage) GetCookies(_ context.Context, urls []string) ([]cdpCookie, error) {
	if m.onGetCookies != nil {
		return m.onGetCookies(urls)
	}
	return nil, nil
}

func (m *cookieRetryMockPage) SetCookies(_ context.Context, _ []cdpCookie) error { return nil }
func (m *cookieRetryMockPage) Close()                                           { m.closed.Store(true) }
