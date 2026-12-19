package xiaohongshu

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

type mockBrowserPage struct {
	mu           sync.Mutex
	currentURL   string
	navHistory   []string
	setCookies   []cdpCookie
	liveCookies  []cdpCookie
	qrStatusStep int
	closed       atomic.Bool
	evalHandler  func(currentURL, expr string, awaitPromise bool) (string, error)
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
	m.closed.Store(true)
}

func buildSyntheticPNGBytes() []byte {
	// Valid PNG magic header + padding > 120 base64 chars so qrcode_auth data URI validation passes.
	buf := make([]byte, 140)
	copy(buf, []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"))
	for i := 16; i < len(buf); i++ {
		buf[i] = byte(i & 0xff)
	}
	return buf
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
	if err != nil || !bytes.Equal(gotPNG, pngBytes) {
		t.Fatalf("GetLoginQRCodeImage mismatch: err=%v len=%d", err, len(gotPNG))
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
