package douyin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
)

const (
	qrPendingTTL           = 65 * time.Second
	qrScannedExtension     = 60 * time.Second
	qrCloseWaitTimeout     = 4 * time.Second
	maxActiveQRSessions    = 2
	maxConcurrentQRCreates = 2
	douyinQRHomeURL        = "https://www.douyin.com/"
)

// QRCodeCreateResult is returned by POST/GET /api/v1/auth/douyin/qrcode/create.
type QRCodeCreateResult struct {
	SessionID string `json:"session_id"`
	QRID      string `json:"qr_id,omitempty"`
	Site      string `json:"site"`
	Status    string `json:"status"` // "waiting"
	QRImage   string `json:"qr_image"`
	ImageURL  string `json:"image_url"`
	ExpiresIn int    `json:"expires_in"`
	CreatedAt string `json:"created_at"`
}

// QRCodeStatusResult is returned by GET/POST /api/v1/auth/douyin/qrcode/status.
type QRCodeStatusResult struct {
	SessionID string           `json:"session_id"`
	QRID      string           `json:"qr_id,omitempty"`
	Site      string           `json:"site"`
	Status    string           `json:"status"` // "waiting" | "scanned" | "confirmed" | "expired" | "verification_required"
	Message   string           `json:"message"`
	LoggedIn  bool             `json:"logged_in"`
	ExpiresIn int              `json:"expires_in"`
	Session   *AuthSessionInfo `json:"session,omitempty"`
}

// StatusMessage exposes r.Message to internal/server/auth.go for top-level 3.0 Response.Msg hydration.
func (r *QRCodeStatusResult) StatusMessage() string {
	if r == nil {
		return ""
	}
	return r.Message
}

type activeDouyinQRFlow struct {
	mu                 sync.Mutex
	sessionID          string
	qrID               string
	site               string
	rawQRDataURI       string // unpadded DOM img.src captured at creation time for auto-rotation detection
	qrDataURI          string // quiet-zone padded data URI returned to API callers
	qrPNGBytes         []byte
	initialSessionID   string
	initialSessionIDSS string
	createdAt          time.Time
	expiresAt          time.Time
	scannedExtended    bool
	page               browserPageHandle
	timer              *time.Timer
	finalStatus        string // non-empty once terminal ("confirmed" | "expired" | "verification_required")
	finalMsg           string
}

func (f *activeDouyinQRFlow) detachBrowserLocked() browserPageHandle {
	if f.timer != nil {
		f.timer.Stop()
		f.timer = nil
	}
	p := f.page
	f.page = nil
	return p
}

func (f *activeDouyinQRFlow) armTimerLocked(d time.Duration) {
	if f.timer != nil {
		f.timer.Stop()
	}
	if d < 0 {
		d = 0
	}
	f.timer = time.AfterFunc(d, func() {
		var p browserPageHandle
		f.mu.Lock()
		if f.finalStatus == "" && !time.Now().Before(f.expiresAt) {
			f.finalStatus = "expired"
			f.finalMsg = "二维码已过期，请重新获取"
			p = f.detachBrowserLocked()
		}
		f.mu.Unlock()
		if p != nil {
			p.Close()
		}
	})
}

func closePagesSynchronously(pages []browserPageHandle, maxWait time.Duration) {
	if len(pages) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, p := range pages {
		if p == nil {
			continue
		}
		wg.Add(1)
		go func(h browserPageHandle) {
			defer wg.Done()
			h.Close()
		}(p)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	if maxWait <= 0 {
		<-done
		return
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

type qrAuthCoordinator struct {
	mu           sync.Mutex
	closed       bool
	store        *SessionStore
	browserBin   string
	browserProxy string
	launcher     browserLauncherFunc
	createSem    chan struct{}
	flows        map[string]*activeDouyinQRFlow
	order        []string
}

func newQRAuthCoordinator(store *SessionStore, browserBin, browserProxy string) *qrAuthCoordinator {
	return newQRAuthCoordinatorWithLauncher(store, browserBin, browserProxy, nil)
}

func newQRAuthCoordinatorWithLauncher(store *SessionStore, browserBin, browserProxy string, launcher browserLauncherFunc) *qrAuthCoordinator {
	if launcher == nil {
		launcher = newDefaultBrowserLauncher(browserProxy)
	}
	return &qrAuthCoordinator{
		store:        store,
		browserBin:   browserBin,
		browserProxy: browserProxy,
		launcher:     launcher,
		createSem:    make(chan struct{}, maxConcurrentQRCreates),
		flows:        make(map[string]*activeDouyinQRFlow),
	}
}

func (m *qrAuthCoordinator) closeActiveFlows(markClosed bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if markClosed {
		m.closed = true
	}
	flows := make([]*activeDouyinQRFlow, 0, len(m.flows))
	for _, f := range m.flows {
		flows = append(flows, f)
	}
	m.flows = make(map[string]*activeDouyinQRFlow)
	m.order = nil
	m.mu.Unlock()

	pages := make([]browserPageHandle, 0, len(flows))
	for _, f := range flows {
		f.mu.Lock()
		if p := f.detachBrowserLocked(); p != nil {
			pages = append(pages, p)
		}
		f.mu.Unlock()
	}
	closePagesSynchronously(pages, qrCloseWaitTimeout)
}

// Close permanently shuts down the coordinator and synchronously closes all active browser sessions.
func (m *qrAuthCoordinator) Close() error {
	m.closeActiveFlows(true)
	return nil
}

// Logout synchronously terminates any active QR sessions and wipes both in-memory and disk persisted sessions.
func (m *qrAuthCoordinator) Logout() error {
	if m == nil {
		return nil
	}
	m.closeActiveFlows(false)
	if m.store != nil {
		return m.store.Clear()
	}
	return nil
}

// CreateQRCode launches a detached headless browser, installs pre-navigation passport hooks,
// navigates to https://www.douyin.com/, opens the login modal, extracts the real QR PNG
// (strictly validating PNG >= 64x64), pads a pure-white quiet zone, and registers an active
// polling session capped by qrPendingTTL (65s) and maxActiveQRSessions (2).
func (m *qrAuthCoordinator) CreateQRCode(ctx context.Context, _ string) (*QRCodeCreateResult, error) {
	if m == nil {
		return nil, contract.ErrInternal("二维码登录组件未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	isClosed := m.closed
	m.mu.Unlock()
	if isClosed {
		return nil, contract.ErrInternal("二维码登录服务已关闭")
	}

	if m.createSem != nil {
		select {
		case m.createSem <- struct{}{}:
			defer func() { <-m.createSem }()
		default:
			return nil, contract.ErrTooManyRequests("当前二维码创建请求过多，请稍后重试")
		}
	}

	launcher := m.launcher
	if launcher == nil {
		launcher = newDefaultBrowserLauncher(m.browserProxy)
	}

	page, err := launcher(ctx, m.browserBin, "about:blank")
	if err != nil {
		if errors.Is(err, ErrBrowserNotFound) {
			return nil, contract.WrapError(contract.CodeInternalError, "未检测到本机 Chrome/Edge 浏览器，请安装浏览器或配置 DOUYIN_BROWSER_BIN", err)
		}
		return nil, contract.WrapError(contract.CodeInternalError, "启动无头浏览器生成抖音二维码失败", err)
	}

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			page.Close()
		}
	}()

	pollCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	if installer, ok := page.(browserNewDocumentScriptInstaller); ok {
		_ = installer.AddScriptOnNewDocument(pollCtx, jsDouyinQRMonitorInitScript)
	}
	if err := page.Navigate(pollCtx, douyinQRHomeURL); err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "打开抖音登录页面失败", err)
	}

	var (
		qrID         string
		rawQRDataURI string
		qrDataURI    string
		pngBytes     []byte
	)

	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()

	for {
		m.mu.Lock()
		closedNow := m.closed
		m.mu.Unlock()
		if closedNow {
			return nil, contract.ErrInternal("二维码登录服务已关闭")
		}

		probeOut, evalErr := m.probeOrOpenQRModal(pollCtx, page)
		if evalErr == nil && probeOut != nil {
			if probeOut.RiskBlocked {
				return nil, contract.ErrTooManyRequests("触发抖音安全验证拦截，请稍后重试")
			}
			if strings.HasPrefix(probeOut.QRImage, "data:image/") && len(probeOut.QRImage) > 200 {
				decoded, decErr := decodeDouyinDataURIPNG(probeOut.QRImage)
				if decErr == nil && len(decoded) > 0 && isValidQRCodePNG(decoded) {
					paddedPNG, paddedURI := ensureQRCodeQuietZonePNG(decoded, probeOut.QRImage)
					qrID = probeOut.QRID
					rawQRDataURI = probeOut.QRImage
					qrDataURI = paddedURI
					pngBytes = paddedPNG
					break
				}
			}
		}

		select {
		case <-pollCtx.Done():
			return nil, contract.ErrTimeout("等待抖音登录二维码生成超时，请稍后重试")
		case <-ticker.C:
		}
	}

	sessionID, err := generateDouyinQRSessionID()
	if err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "生成扫码会话 ID 失败", err)
	}

	var initSID, initSIDSS string
	if initCookies, ckErr := page.GetCookies(pollCtx, douyinCookieQueryURLs()); ckErr == nil {
		initSID, initSIDSS = extractDouyinAuthSessionValues(initCookies)
	}

	now := time.Now()
	flow := &activeDouyinQRFlow{
		sessionID:          sessionID,
		qrID:               qrID,
		site:               scopeDouyin,
		rawQRDataURI:       rawQRDataURI,
		qrDataURI:          qrDataURI,
		qrPNGBytes:         pngBytes,
		initialSessionID:   initSID,
		initialSessionIDSS: initSIDSS,
		createdAt:          now,
		expiresAt:          now.Add(qrPendingTTL),
		page:               page,
	}

	if !m.registerFlow(flow) {
		return nil, contract.ErrInternal("二维码登录服务已关闭")
	}
	cleanupOnErr = false

	return &QRCodeCreateResult{
		SessionID: sessionID,
		QRID:      qrID,
		Site:      scopeDouyin,
		Status:    "waiting",
		QRImage:   qrDataURI,
		ImageURL:  "/api/v1/auth/douyin/qrcode/image?session_id=" + url.QueryEscape(sessionID),
		ExpiresIn: int(qrPendingTTL.Seconds()),
		CreatedAt: now.In(contract.ShanghaiZone).Format(contract.PublishTimeLayout),
	}, nil
}

func (m *qrAuthCoordinator) registerFlow(flow *activeDouyinQRFlow) bool {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return false
	}

	now := time.Now()
	var victims []*activeDouyinQRFlow
	aliveOrder := make([]string, 0, len(m.order)+1)
	liveIDs := make([]string, 0, len(m.order))
	for _, id := range m.order {
		existing, ok := m.flows[id]
		if !ok {
			continue
		}
		existing.mu.Lock()
		isExpiredTime := now.After(existing.expiresAt)
		if isExpiredTime && existing.finalStatus == "" {
			existing.finalStatus = "expired"
			existing.finalMsg = "二维码已过期，请重新获取"
		}
		inactive := isExpiredTime || existing.finalStatus != ""
		hasPage := existing.page != nil
		existing.mu.Unlock()

		if inactive && !hasPage {
			if now.Sub(existing.expiresAt) > 5*time.Minute {
				delete(m.flows, id)
				continue
			}
		} else if inactive && hasPage {
			victims = append(victims, existing)
		} else if hasPage {
			liveIDs = append(liveIDs, id)
		}
		aliveOrder = append(aliveOrder, id)
	}

	for len(liveIDs) >= maxActiveQRSessions {
		evictID := liveIDs[0]
		liveIDs = liveIDs[1:]
		if old := m.flows[evictID]; old != nil {
			victims = append(victims, old)
		}
	}

	flow.mu.Lock()
	flow.armTimerLocked(time.Until(flow.expiresAt))
	flow.mu.Unlock()

	m.flows[flow.sessionID] = flow
	m.order = append(aliveOrder, flow.sessionID)
	m.mu.Unlock()

	victimPages := make([]browserPageHandle, 0, len(victims))
	for _, v := range victims {
		v.mu.Lock()
		if v.finalStatus == "" {
			v.finalStatus = "expired"
			v.finalMsg = "二维码已被新会话替换或已过期"
		}
		if p := v.detachBrowserLocked(); p != nil {
			victimPages = append(victimPages, p)
		}
		v.mu.Unlock()
	}
	closePagesSynchronously(victimPages, 2*time.Second)
	return true
}

func (m *qrAuthCoordinator) lookupFlow(sessionID string) (*activeDouyinQRFlow, error) {
	if m == nil {
		return nil, contract.ErrInternal("二维码登录组件未初始化")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		if len(m.order) == 0 {
			return nil, contract.ErrNotFound("当前没有进行中的扫码登录会话，请先调用 qrcode/create")
		}
		sessionID = m.order[len(m.order)-1]
	}
	f, ok := m.flows[sessionID]
	if !ok || f == nil {
		return nil, contract.ErrNotFound("扫码会话不存在或已清理，请重新生成二维码")
	}
	return f, nil
}

// GetQRCodeImage returns a copy of the quiet-zone padded QR PNG bytes for sessionID.
func (m *qrAuthCoordinator) GetQRCodeImage(sessionID string) ([]byte, error) {
	f, err := m.lookupFlow(sessionID)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.qrPNGBytes) == 0 {
		return nil, contract.ErrNotFound("二维码图片不可用")
	}
	cp := make([]byte, len(f.qrPNGBytes))
	copy(cp, f.qrPNGBytes)
	return cp, nil
}

// GetQRCodeStatus polls the active Douyin QR session, detects auto-rotated QR images as expired,
// hydrates AuthUserSummary from `/aweme/v1/web/user/profile/self/` upon confirmation, persists
// `.douyin.com` cookies to SessionStore, and closes the headless browser on any terminal state.
func (m *qrAuthCoordinator) GetQRCodeStatus(ctx context.Context, sessionID string) (*QRCodeStatusResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	f, err := m.lookupFlow(sessionID)
	if err != nil {
		return nil, err
	}

	var pageToClose browserPageHandle
	defer func() {
		if pageToClose != nil {
			pageToClose.Close()
		}
	}()

	f.mu.Lock()
	defer f.mu.Unlock()

	now := time.Now()
	remSec := max(0, int(f.expiresAt.Sub(now).Seconds()))

	if f.finalStatus != "" {
		res := &QRCodeStatusResult{
			SessionID: f.sessionID,
			QRID:      f.qrID,
			Site:      f.site,
			Status:    f.finalStatus,
			Message:   f.finalMsg,
			LoggedIn:  f.finalStatus == "confirmed",
			ExpiresIn: 0,
		}
		if f.finalStatus == "confirmed" && m.store != nil {
			info := m.store.Info(m.browserBin)
			res.Session = &info
		}
		return res, nil
	}

	if now.After(f.expiresAt) || f.page == nil {
		f.finalStatus = "expired"
		f.finalMsg = "二维码已过期，请重新生成"
		pageToClose = f.detachBrowserLocked()
		return &QRCodeStatusResult{
			SessionID: f.sessionID,
			QRID:      f.qrID,
			Site:      f.site,
			Status:    "expired",
			Message:   f.finalMsg,
			LoggedIn:  false,
			ExpiresIn: 0,
		}, nil
	}

	evalCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	state, stateErr := m.inspectLiveQRState(evalCtx, f.page)
	cookies, ckErr := f.page.GetCookies(evalCtx, douyinCookieQueryURLs())

	hasNewAuthenticatedSession := func(cks []CDPCookie) bool {
		sid, sidSS := extractDouyinAuthSessionValues(cks)
		if sid != "" && sid != f.initialSessionID {
			return true
		}
		if sidSS != "" && sidSS != f.initialSessionIDSS {
			return true
		}
		return false
	}

	loggedInByCookie := ckErr == nil && hasNewAuthenticatedSession(cookies)
	confirmedByCheckAPI := state != nil && isDouyinQRConfirmedStatus(state.QRStatus)

	// If check_qrconnect just reported status "3"/"confirmed" while SSO Set-Cookie redirect is in flight,
	// wait briefly for `.douyin.com` `sessionid` / `sessionid_ss` cookies to land.
	if !loggedInByCookie && confirmedByCheckAPI {
	waitCookieLoop:
		for retry := 0; retry < 2 && !loggedInByCookie; retry++ {
			select {
			case <-evalCtx.Done():
				break waitCookieLoop
			case <-time.After(500 * time.Millisecond):
			}
			if c2, err2 := f.page.GetCookies(evalCtx, douyinCookieQueryURLs()); err2 == nil {
				cookies = c2
				ckErr = nil
				loggedInByCookie = hasNewAuthenticatedSession(cookies)
			} else if errors.Is(err2, ErrCDPClosed) {
				ckErr = err2
				break waitCookieLoop
			}
		}
	}

	if ckErr == nil && loggedInByCookie {
		userSummary := m.fetchAuthenticatedUserSummary(evalCtx, f.page, state)
		if c2, err2 := f.page.GetCookies(evalCtx, douyinCookieQueryURLs()); err2 == nil && hasNewAuthenticatedSession(c2) {
			cookies = c2
		}
		var saveErr error
		if m.store != nil {
			saveErr = m.store.Save(cookies, userSummary)
		}
		f.finalStatus = "confirmed"
		if saveErr != nil {
			f.finalMsg = "扫码登录成功，会话已在内存生效，但磁盘持久化失败（重启后需重新扫码）"
		} else {
			f.finalMsg = "扫码登录成功，会话已在内存生效并完成受限持久化"
		}
		pageToClose = f.detachBrowserLocked()

		var infoPtr *AuthSessionInfo
		if m.store != nil {
			info := m.store.Info(m.browserBin)
			infoPtr = &info
		}
		return &QRCodeStatusResult{
			SessionID: f.sessionID,
			QRID:      f.qrID,
			Site:      f.site,
			Status:    "confirmed",
			Message:   f.finalMsg,
			LoggedIn:  true,
			ExpiresIn: 0,
			Session:   infoPtr,
		}, nil
	}

	// Fail-fast when headless Chrome crashed or CDP WS disconnected instead of pretending "waiting".
	if errors.Is(stateErr, ErrCDPClosed) || errors.Is(ckErr, ErrCDPClosed) ||
		(stateErr != nil && ckErr != nil && ctx.Err() == nil) {
		f.finalStatus = "expired"
		f.finalMsg = "扫码浏览器连接已断开，请重新生成二维码"
		pageToClose = f.detachBrowserLocked()
		return &QRCodeStatusResult{
			SessionID: f.sessionID,
			QRID:      f.qrID,
			Site:      f.site,
			Status:    "expired",
			Message:   f.finalMsg,
			LoggedIn:  false,
			ExpiresIn: 0,
		}, nil
	}

	if stateErr == nil && state != nil {
		if state.QRID != "" && f.qrID == "" {
			f.qrID = state.QRID
		}
		if state.RiskBlocked {
			f.finalStatus = "verification_required"
			f.finalMsg = "触发抖音二次安全验证拦截，请稍后重新生成二维码"
			pageToClose = f.detachBrowserLocked()
			return &QRCodeStatusResult{
				SessionID: f.sessionID,
				QRID:      f.qrID,
				Site:      f.site,
				Status:    "verification_required",
				Message:   f.finalMsg,
				LoggedIn:  false,
				ExpiresIn: 0,
			}, nil
		}

		// Auto-rotation expiry guard: Douyin's qr_sdk_bundle_184.js rotates `<img src>` or QR token to a brand-new
		// code on timeout/refusal. Immediately mark this session_id expired and close the headless browser
		// so callers never display or scan a stale mismatched code.
		qrRotatedByImage := strings.HasPrefix(state.QRImage, "data:image/") &&
			state.QRImage != f.rawQRDataURI &&
			state.QRImage != f.qrDataURI
		qrRotatedByID := f.qrID != "" && state.QRID != "" && state.QRID != f.qrID
		if qrRotatedByImage || qrRotatedByID {
			f.finalStatus = "expired"
			f.finalMsg = "二维码已过期并发生自动刷新，请重新生成二维码"
			pageToClose = f.detachBrowserLocked()
			return &QRCodeStatusResult{
				SessionID: f.sessionID,
				QRID:      f.qrID,
				Site:      f.site,
				Status:    "expired",
				Message:   f.finalMsg,
				LoggedIn:  false,
				ExpiresIn: 0,
			}, nil
		}

		if state.DOMExpired || isDouyinQRExpiredStatus(state.QRStatus) {
			f.finalStatus = "expired"
			f.finalMsg = "二维码已过期，请重新生成"
			pageToClose = f.detachBrowserLocked()
			return &QRCodeStatusResult{
				SessionID: f.sessionID,
				QRID:      f.qrID,
				Site:      f.site,
				Status:    "expired",
				Message:   f.finalMsg,
				LoggedIn:  false,
				ExpiresIn: 0,
			}, nil
		}

		if state.DOMScanned || isDouyinQRScannedStatus(state.QRStatus) || confirmedByCheckAPI {
			if !f.scannedExtended {
				f.scannedExtended = true
				f.expiresAt = f.expiresAt.Add(qrScannedExtension)
				f.armTimerLocked(time.Until(f.expiresAt))
				remSec = max(0, int(f.expiresAt.Sub(now).Seconds()))
			}
			return &QRCodeStatusResult{
				SessionID: f.sessionID,
				QRID:      f.qrID,
				Site:      f.site,
				Status:    "scanned",
				Message:   "已扫码，请在手机抖音 App 中点击确认登录",
				LoggedIn:  false,
				ExpiresIn: remSec,
			}, nil
		}
	}

	return &QRCodeStatusResult{
		SessionID: f.sessionID,
		QRID:      f.qrID,
		Site:      f.site,
		Status:    "waiting",
		Message:   "等待使用抖音 App 扫码",
		LoggedIn:  false,
		ExpiresIn: remSec,
	}, nil
}

func douyinCookieQueryURLs() []string {
	return []string{
		"https://www.douyin.com",
		"https://douyin.com",
	}
}

func isDouyinQRScannedStatus(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "2", "scanned":
		return true
	default:
		return false
	}
}

func isDouyinQRConfirmedStatus(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "3", "confirmed":
		return true
	default:
		return false
	}
}

func isDouyinQRExpiredStatus(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "4", "5", "refused", "expired", "out_dated", "outdated", "invalid":
		return true
	default:
		return false
	}
}

type douyinQRModalProbe struct {
	Href        string `json:"href"`
	QRID        string `json:"qr_id"`
	QRStatus    string `json:"qr_status"`
	QRImage     string `json:"qr_image"`
	DOMScanned  bool   `json:"dom_scanned"`
	DOMExpired  bool   `json:"dom_expired"`
	RiskBlocked bool   `json:"risk_blocked"`
	UserID      string `json:"user_id"`
	Nickname    string `json:"nickname"`
	Avatar      string `json:"avatar"`
}

const jsDouyinQRMonitorPrelude = `
	const ensureMonitor = () => {
		if (window.__svDouyinQR) return window.__svDouyinQR;
		const st = {
			qrId: '',
			checkStatus: '',
			errorCode: 0,
			bdturingVerify: false,
			lastOpenAt: 0
		};
		const captureTokenFromURL = (rawURL) => {
			try {
				const u = new URL(String(rawURL || ''), location.origin);
				if (u.pathname.includes('/passport/web/check_qrconnect')) {
					const tok = u.searchParams.get('token');
					if (tok) st.qrId = tok;
				}
			} catch (_) {}
		};
		const handlePassportJSON = (rawURL, payload, verifyHdr) => {
			if (verifyHdr) st.bdturingVerify = true;
			if (!rawURL) return;
			const uStr = String(rawURL);
			captureTokenFromURL(uStr);
			if (!payload) return;
			try {
				const parsed = (typeof payload === 'string') ? JSON.parse(payload) : payload;
				const d = parsed && parsed.data;
				if (!d) return;
				if (uStr.includes('/passport/web/get_qrcode')) {
					if (d.token) st.qrId = String(d.token);
					if (Number(d.error_code) === 4031) st.errorCode = 4031;
				} else if (uStr.includes('/passport/web/check_qrconnect')) {
					if (d.status !== undefined && d.status !== null && String(d.status) !== '') {
						st.checkStatus = String(d.status);
					}
					if (d.error_code !== undefined && d.error_code !== null) {
						st.errorCode = Number(d.error_code) || 0;
					}
				}
			} catch (_) {}
		};

		if (typeof window.XMLHttpRequest === 'function') {
			const origOpen = XMLHttpRequest.prototype.open;
			const origSend = XMLHttpRequest.prototype.send;
			XMLHttpRequest.prototype.open = function(method, url, ...rest) {
				this.__svURL = String(url || '');
				captureTokenFromURL(this.__svURL);
				return origOpen.call(this, method, url, ...rest);
			};
			XMLHttpRequest.prototype.send = function(...args) {
				const u = this.__svURL || '';
				if (u.includes('/passport/web/get_qrcode') || u.includes('/passport/web/check_qrconnect')) {
					this.addEventListener('load', () => {
						try {
							const vHdr = this.getResponseHeader && this.getResponseHeader('bdturing-verify');
							const payload = (this.responseType === 'json')
								? this.response
								: ((this.responseType === '' || this.responseType === 'text') ? this.responseText : '');
							handlePassportJSON(u, payload, Boolean(vHdr));
						} catch (_) {}
					});
				}
				return origSend.apply(this, args);
			};
		}

		if (typeof window.fetch === 'function') {
			const origFetch = window.fetch;
			window.fetch = async function(input, init) {
				const reqURL = (typeof input === 'string')
					? input
					: ((input && typeof input === 'object') ? (input.url || input.href || String(input)) : '');
				captureTokenFromURL(reqURL);
				const resp = await origFetch.call(this, input, init);
				try {
					if (reqURL.includes('/passport/web/get_qrcode') || reqURL.includes('/passport/web/check_qrconnect')) {
						const vHdr = resp.headers && resp.headers.get('bdturing-verify');
						resp.clone().text().then(txt => handlePassportJSON(reqURL, txt, Boolean(vHdr))).catch(() => {});
					}
				} catch (_) {}
				return resp;
			};
		}

		window.__svDouyinQR = st;
		return st;
	};

	const hasRealVisibleCaptcha = () => {
		const nodes = document.querySelectorAll('.captcha_verify_container, #captcha_container');
		for (const el of nodes) {
			if (el && el.id !== 'nocaptcha-container' && el.offsetWidth > 10 && el.offsetHeight > 10) {
				return true;
			}
		}
		return false;
	};

	const findRealDouyinQRImg = () => {
		const selectors = [
			'#douyin_login_comp_scan_code_qrcode img[aria-label="二维码"]',
			'#animate_qrcode_container img[aria-label="二维码"]',
			'#douyin_login_comp_scan_code_qrcode img',
			'#animate_qrcode_container img'
		];
		for (const sel of selectors) {
			const imgs = document.querySelectorAll(sel);
			for (const img of imgs) {
				if (!img || typeof img.src !== 'string' || !img.src.startsWith('data:image/')) {
					continue;
				}
				if (Number(img.naturalWidth || 0) >= 120) {
					return img;
				}
			}
		}
		return null;
	};

	const recoverQRTokenFromPerf = (st) => {
		if (st.qrId) return st.qrId;
		try {
			const entries = performance.getEntriesByType('resource') || [];
			for (let i = entries.length - 1; i >= 0; i--) {
				const name = String(entries[i]?.name || '');
				if (name.includes('/passport/web/check_qrconnect')) {
					const tok = new URL(name, location.origin).searchParams.get('token');
					if (tok) {
						st.qrId = tok;
						return tok;
					}
				}
			}
		} catch (_) {}
		return '';
	};

	const isNodeActive = (sel) => {
		const el = document.querySelector(sel);
		if (!el) return false;
		const style = window.getComputedStyle ? window.getComputedStyle(el) : null;
		if (style && (style.display === 'none' || style.visibility === 'hidden' || style.opacity === '0')) return false;
		return el.offsetWidth > 0 && el.offsetHeight > 0;
	};
`

const jsDouyinQRMonitorInitScript = `(() => {` + jsDouyinQRMonitorPrelude + `
	ensureMonitor();
})();`

const jsOpenAndReadDouyinQRModal = `(() => {` + jsDouyinQRMonitorPrelude + `
	const href = String(location.href || '');
	const st = ensureMonitor();
	if (hasRealVisibleCaptcha() || st.bdturingVerify || st.errorCode === 4031) {
		return JSON.stringify({ href, risk_blocked: true });
	}

	let qrImg = findRealDouyinQRImg();
	const modalMounted = Boolean(
		document.querySelector('#douyin_login_comp_scan_code_qrcode') ||
		document.querySelector('#animate_qrcode_container')
	);
	if (!qrImg && !modalMounted && Date.now() - (st.lastOpenAt || 0) > 2000) {
		st.lastOpenAt = Date.now();
		const leaves = Array.from(document.querySelectorAll('button, p, span, div, a'));
		const loginBtn = leaves.find(el =>
			el.children.length === 0 &&
			(el.textContent || '').trim() === '登录' &&
			el.offsetWidth > 0 &&
			el.offsetHeight > 0
		);
		if (loginBtn) {
			loginBtn.click();
		} else if (typeof window.showAccount === 'function') {
			try { window.showAccount(); } catch (_) {}
		}
	} else if (!qrImg && !modalMounted && typeof window.showAccount === 'function' && Date.now() - (st.lastOpenAt || 0) > 1200) {
		st.lastOpenAt = Date.now();
		try { window.showAccount(); } catch (_) {}
	}

	qrImg = findRealDouyinQRImg();
	const qrId = recoverQRTokenFromPerf(st);

	return JSON.stringify({
		href,
		qr_id: String(qrId || ''),
		qr_status: String(st.checkStatus || ''),
		qr_image: String((qrImg && qrImg.src) || ''),
		dom_scanned: isNodeActive('#douyin_login_comp_scan_code_avatar'),
		dom_expired: isNodeActive('#douyin_login_comp_scan_code_qrcode_expired')
	});
})()`

const jsInspectDouyinQRStatus = `(() => {` + jsDouyinQRMonitorPrelude + `
	const href = String(location.href || '');
	const st = ensureMonitor();
	if (hasRealVisibleCaptcha() || st.bdturingVerify || st.errorCode === 4031) {
		return JSON.stringify({ href, risk_blocked: true });
	}
	const qrImg = findRealDouyinQRImg();
	const qrId = recoverQRTokenFromPerf(st);

	return JSON.stringify({
		href,
		qr_id: String(qrId || ''),
		qr_status: String(st.checkStatus || ''),
		qr_image: String((qrImg && qrImg.src) || ''),
		dom_scanned: isNodeActive('#douyin_login_comp_scan_code_avatar'),
		dom_expired: isNodeActive('#douyin_login_comp_scan_code_qrcode_expired')
	});
})()`

const jsFetchDouyinSelfProfile = `(async () => {
	try {
		const host = String((typeof location !== 'undefined' && location.hostname) || '').toLowerCase();
		if (host && host !== 'www.douyin.com' && host !== 'douyin.com') {
			return JSON.stringify({ retry: true, host });
		}
		const resp = await fetch('/aweme/v1/web/user/profile/self/?device_platform=webapp&aid=6383&channel=channel_pc_web', {
			method: 'GET',
			credentials: 'include',
			headers: { 'Accept': 'application/json, text/plain, */*' }
		});
		if (!resp || !resp.ok) {
			return JSON.stringify({ retry: true, status: (resp && resp.status) || 0 });
		}
		const data = await resp.json();
		if (!data || Number(data.status_code) !== 0 || !data.user) {
			return '{}';
		}
		const u = data.user;
		const pickAvatar = (node) => {
			if (!node) return '';
			if (typeof node === 'string') return node;
			if (Array.isArray(node.url_list) && node.url_list.length > 0) return String(node.url_list[0] || '');
			if (Array.isArray(node.urlList) && node.urlList.length > 0) return String(node.urlList[0] || '');
			return '';
		};
		const avatar = pickAvatar(u.avatar_thumb) || pickAvatar(u.avatar_medium) || pickAvatar(u.avatar_larger);
		return JSON.stringify({
			user_id: String(u.uid || u.unique_id || u.short_id || u.sec_uid || ''),
			nickname: String(u.nickname || ''),
			avatar: String(avatar || '')
		});
	} catch (_) {
		return JSON.stringify({ retry: true });
	}
})()`

func (m *qrAuthCoordinator) probeOrOpenQRModal(ctx context.Context, page browserPageHandle) (*douyinQRModalProbe, error) {
	raw, err := page.EvalString(ctx, jsOpenAndReadDouyinQRModal, false)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, err
	}
	var out douyinQRModalProbe
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *qrAuthCoordinator) inspectLiveQRState(ctx context.Context, page browserPageHandle) (*douyinQRModalProbe, error) {
	raw, err := page.EvalString(ctx, jsInspectDouyinQRStatus, false)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, err
	}
	var out douyinQRModalProbe
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *qrAuthCoordinator) fetchAuthenticatedUserSummary(ctx context.Context, page browserPageHandle, fallback *douyinQRModalProbe) *AuthUserSummary {
	if page != nil {
	fetchProfileLoop:
		for attempt := 0; attempt <= 2; attempt++ {
			raw, err := page.EvalString(ctx, jsFetchDouyinSelfProfile, true)
			if err != nil {
				if attempt < 2 && ctx.Err() == nil && isTransientCDPNavigationContextError(err) {
					select {
					case <-ctx.Done():
						break fetchProfileLoop
					case <-time.After(350 * time.Millisecond):
						continue
					}
				}
				break
			}
			if strings.TrimSpace(raw) == "" {
				break
			}
			var parsed struct {
				Retry    bool   `json:"retry"`
				Host     string `json:"host"`
				UserID   string `json:"user_id"`
				Nickname string `json:"nickname"`
				Avatar   string `json:"avatar"`
				// Also support raw upstream `/aweme/v1/web/user/profile/self/` JSON payloads directly in tests.
				StatusCode *int           `json:"status_code"`
				User       map[string]any `json:"user"`
			}
			if json.Unmarshal([]byte(raw), &parsed) == nil {
				if strings.TrimSpace(parsed.UserID) != "" || strings.TrimSpace(parsed.Nickname) != "" {
					return &AuthUserSummary{
						UserID:   strings.TrimSpace(parsed.UserID),
						Nickname: strings.TrimSpace(parsed.Nickname),
						Avatar:   ToHTTPS(parsed.Avatar),
					}
				}
				if parsed.StatusCode != nil && *parsed.StatusCode == 0 && len(parsed.User) > 0 {
					uid := firstNonEmpty(
						asString(parsed.User["uid"]),
						asString(parsed.User["unique_id"]),
						asString(parsed.User["short_id"]),
						asString(parsed.User["sec_uid"]),
					)
					nick := strings.TrimSpace(asString(parsed.User["nickname"]))
					avatar := firstNonEmpty(
						firstURLFromNode(parsed.User["avatar_thumb"]),
						firstURLFromNode(parsed.User["avatar_medium"]),
						firstURLFromNode(parsed.User["avatar_larger"]),
					)
					if uid != "" || nick != "" {
						return &AuthUserSummary{
							UserID:   uid,
							Nickname: nick,
							Avatar:   ToHTTPS(avatar),
						}
					}
				}
				if parsed.Retry && attempt < 2 && ctx.Err() == nil {
					select {
					case <-ctx.Done():
						break fetchProfileLoop
					case <-time.After(350 * time.Millisecond):
						continue
					}
				}
			}
			break
		}
	}
	if fallback != nil && (strings.TrimSpace(fallback.UserID) != "" || strings.TrimSpace(fallback.Nickname) != "") {
		return &AuthUserSummary{
			UserID:   strings.TrimSpace(fallback.UserID),
			Nickname: strings.TrimSpace(fallback.Nickname),
			Avatar:   ToHTTPS(fallback.Avatar),
		}
	}
	return nil
}

func decodeDouyinDataURIPNG(dataURI string) ([]byte, error) {
	comma := strings.IndexByte(dataURI, ',')
	if comma < 0 {
		return nil, errors.New("invalid data URI")
	}
	b64 := strings.TrimSpace(dataURI[comma+1:])
	return base64.StdEncoding.DecodeString(b64)
}

// isValidQRCodePNG strictly verifies that rawPNG is a decodable PNG image at least 64x64 pixels
// (fail-closed against non-PNG data URIs like SVG/JPEG/WebP and tiny UI icons like Douyin's 22x22 icon).
func isValidQRCodePNG(rawPNG []byte) bool {
	cfg, err := png.DecodeConfig(bytes.NewReader(rawPNG))
	if err != nil {
		return false
	}
	return cfg.Width >= 64 && cfg.Height >= 64
}

// ensureQRCodeQuietZonePNG adds a pure-white quiet-zone border (and 2x nearest-neighbor upscale when <= 160px)
// so dark-mode UIs never merge finder corners with dark backgrounds.
func ensureQRCodeQuietZonePNG(rawPNG []byte, fallbackURI string) ([]byte, string) {
	src, err := png.Decode(bytes.NewReader(rawPNG))
	if err != nil {
		return rawPNG, fallbackURI
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || w > 1024 || h > 1024 {
		return rawPNG, fallbackURI
	}
	scale := 1
	if w <= 160 && h <= 160 {
		scale = 2
	}
	const pad = 20
	dst := image.NewRGBA(image.Rect(0, 0, w*scale+pad*2, h*scale+pad*2))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := src.At(b.Min.X+x, b.Min.Y+y)
			for dy := 0; dy < scale; dy++ {
				for dx := 0; dx < scale; dx++ {
					dst.Set(pad+x*scale+dx, pad+y*scale+dy, c)
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return rawPNG, fallbackURI
	}
	encoded := buf.Bytes()
	return encoded, "data:image/png;base64," + base64.StdEncoding.EncodeToString(encoded)
}

func generateDouyinQRSessionID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "dy_qr_" + hex.EncodeToString(buf[:]), nil
}
