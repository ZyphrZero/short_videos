package xiaohongshu

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	qrSessionTTL              = 300 * time.Second
	maxActiveQRSessions       = 2
	maxConcurrentQRCreates    = 2
	qrCloseWaitTimeout        = 4 * time.Second
	defaultCommentMaxPages    = 30
	maxAllowedCommentMaxPages = 60
	defaultSubCommentMaxPages = 40
)

// QRCodeCreateOptions configures QR-code login creation.
type QRCodeCreateOptions struct {
	// Site selects "auto" (default: tries xiaohongshu.com and auto-falls back to rednote.com on geo/300012),
	// "xiaohongshu", or "rednote".
	Site string
}

// QRCodeCreateResult is returned by POST/GET /api/v1/auth/xiaohongshu/qrcode/create.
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

// QRCodeStatusResult is returned by GET/POST /api/v1/auth/xiaohongshu/qrcode/status.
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

// browserPageHandle abstracts a headless CDP tab so unit tests can run deterministically offline.
type browserPageHandle interface {
	Navigate(ctx context.Context, targetURL string) error
	EvalString(ctx context.Context, expression string, awaitPromise bool) (string, error)
	GetCookies(ctx context.Context, urls []string) ([]cdpCookie, error)
	SetCookies(ctx context.Context, cookies []cdpCookie) error
	Close()
}

type browserLauncherFunc func(ctx context.Context, browserBin, initialURL string) (browserPageHandle, error)

func newDefaultBrowserLauncher(browserProxy string) browserLauncherFunc {
	return func(ctx context.Context, browserBin, initialURL string) (browserPageHandle, error) {
		return launchHeadlessCDP(ctx, browserBin, browserProxy, initialURL)
	}
}

type activeQRFlow struct {
	mu              sync.Mutex
	sessionID       string
	qrID            string
	site            string
	qrDataURI       string
	qrPNGBytes      []byte
	initialSessions map[string]string
	createdAt       time.Time
	expiresAt       time.Time
	page            browserPageHandle
	timer           *time.Timer
	finalStatus     string // non-empty once terminal ("confirmed" | "expired" | "verification_required")
	finalMsg        string
}

func (f *activeQRFlow) detachBrowserLocked() browserPageHandle {
	if f.timer != nil {
		f.timer.Stop()
		f.timer = nil
	}
	p := f.page
	f.page = nil
	return p
}

func (f *activeQRFlow) closeBrowserLocked() {
	if p := f.detachBrowserLocked(); p != nil {
		go p.Close()
	}
}

type qrAuthCoordinator struct {
	mu         sync.Mutex
	browserBin string
	launcher   browserLauncherFunc
	store      *SessionStore
	createSem  chan struct{}
	closed     bool
	flows      map[string]*activeQRFlow
	order      []string
}

func newQRAuthCoordinator(browserBin, browserProxy string, store *SessionStore, launcher browserLauncherFunc) *qrAuthCoordinator {
	if launcher == nil {
		launcher = newDefaultBrowserLauncher(browserProxy)
	}
	return &qrAuthCoordinator{
		browserBin: browserBin,
		launcher:   launcher,
		store:      store,
		createSem:  make(chan struct{}, maxConcurrentQRCreates),
		flows:      make(map[string]*activeQRFlow),
	}
}

func (m *qrAuthCoordinator) isClosed() bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	return closed
}

func (m *qrAuthCoordinator) drainAndCloseFlows(markClosed bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if markClosed {
		m.closed = true
	}
	flows := make([]*activeQRFlow, 0, len(m.flows))
	for _, f := range m.flows {
		flows = append(flows, f)
	}
	m.flows = make(map[string]*activeQRFlow)
	m.order = nil
	m.mu.Unlock()

	closeFlowsSynchronously(flows, qrCloseWaitTimeout)
}

func closeFlowsSynchronously(flows []*activeQRFlow, timeout time.Duration) {
	if len(flows) == 0 {
		return
	}
	pages := make([]browserPageHandle, 0, len(flows))
	for _, f := range flows {
		if f == nil {
			continue
		}
		f.mu.Lock()
		if f.finalStatus == "" {
			f.finalStatus = "expired"
			f.finalMsg = "扫码会话已关闭"
		}
		if p := f.detachBrowserLocked(); p != nil {
			pages = append(pages, p)
		}
		f.mu.Unlock()
	}
	if len(pages) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, p := range pages {
		wg.Add(1)
		go func(page browserPageHandle) {
			defer wg.Done()
			page.Close()
		}(p)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (m *qrAuthCoordinator) Close() {
	m.drainAndCloseFlows(true)
}

func (m *qrAuthCoordinator) CreateQRCode(ctx context.Context, opts QRCodeCreateOptions) (*QRCodeCreateResult, error) {
	if m == nil {
		return nil, contract.ErrInternal("二维码登录组件未初始化")
	}
	if m.isClosed() {
		return nil, contract.ErrInternal("二维码登录组件已关闭")
	}
	if m.createSem != nil {
		select {
		case m.createSem <- struct{}{}:
			defer func() { <-m.createSem }()
		default:
			return nil, contract.ErrTooManyRequests("当前二维码创建请求过多，请稍后重试")
		}
	}
	sitePref := normalizeQRSitePref(opts.Site)
	initURL := "https://www.xiaohongshu.com/explore"
	activeSite := scopeXiaohongshu
	if sitePref == scopeRedNote {
		initURL = "https://www.rednote.com/"
		activeSite = scopeRedNote
	}

	page, err := m.launcher(ctx, m.browserBin, initURL)
	if err != nil {
		if errors.Is(err, ErrBrowserNotFound) {
			return nil, contract.WrapError(contract.CodeInternalError, "未检测到本机 Chrome/Edge 浏览器，请安装浏览器或配置 XHS_BROWSER_BIN", err)
		}
		return nil, contract.WrapError(contract.CodeInternalError, "启动无头浏览器生成二维码失败", err)
	}

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			page.Close()
		}
	}()

	pollCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()

	var (
		qrID      string
		qrDataURI string
		pngBytes  []byte
		switched  bool
	)

	ticker := time.NewTicker(450 * time.Millisecond)
	defer ticker.Stop()

	for {
		if m.isClosed() {
			return nil, contract.ErrInternal("二维码登录组件已关闭")
		}
		probeOut, evalErr := m.probeOrOpenQRModal(pollCtx, page)
		if evalErr == nil && probeOut != nil {
			if strings.Contains(strings.ToLower(probeOut.Href), "rednote.com") {
				activeSite = scopeRedNote
			}
			// On overseas egress IPs, `xiaohongshu.com` redirects guest activation to `/website-login/error?error_code=300012`.
			// In default `auto` mode, seamlessly fall back to official `www.rednote.com` (which supports QR scan for both CN & overseas accounts).
			if probeOut.NetRisk300012 {
				if sitePref == "" && !switched {
					switched = true
					activeSite = scopeRedNote
					_ = page.Navigate(pollCtx, "https://www.rednote.com/")
					goto waitNext
				}
				return nil, contract.ErrTooManyRequests("当前服务端出口网络访问 xiaohongshu.com 受限 (300012)，请使用 site=rednote 或切换网络后重试")
			}
			if probeOut.RiskBlocked {
				return nil, contract.ErrTooManyRequests("触发小红书安全验证拦截，请稍后重试")
			}
			if strings.HasPrefix(probeOut.QRImage, "data:image/") && len(probeOut.QRImage) > 120 {
				decoded, decErr := decodeDataURIPNG(probeOut.QRImage)
				if decErr == nil && len(decoded) > 0 {
					paddedPNG, paddedURI := ensureQRCodeQuietZonePNG(decoded, probeOut.QRImage)
					qrID = probeOut.QRID
					qrDataURI = paddedURI
					pngBytes = paddedPNG
					break
				}
			}
		}

	waitNext:
		select {
		case <-pollCtx.Done():
			return nil, contract.ErrTimeout("等待小红书登录二维码生成超时，请稍后重试")
		case <-ticker.C:
		}
	}

	sessionID, err := generateQRSessionID()
	if err != nil {
		return nil, contract.WrapError(contract.CodeInternalError, "生成扫码会话 ID 失败", err)
	}

	initialSessions := make(map[string]string, 2)
	if initCookies, ckErr := page.GetCookies(pollCtx, []string{
		"https://www.xiaohongshu.com",
		"https://edith.xiaohongshu.com",
		"https://www.rednote.com",
		"https://webapi.rednote.com",
		"https://edith.rednote.com",
	}); ckErr == nil {
		for sc, list := range partitionCookiesByTLDScope(initCookies) {
			if wsVal := extractWebSessionValue(list); wsVal != "" {
				initialSessions[sc] = wsVal
			}
		}
	}

	now := time.Now()
	flow := &activeQRFlow{
		sessionID:       sessionID,
		qrID:            qrID,
		site:            activeSite,
		qrDataURI:       qrDataURI,
		qrPNGBytes:      pngBytes,
		initialSessions: initialSessions,
		createdAt:       now,
		expiresAt:       now.Add(qrSessionTTL),
		page:            page,
	}

	if err := m.registerFlow(flow); err != nil {
		return nil, err
	}
	cleanupOnErr = false

	return &QRCodeCreateResult{
		SessionID: sessionID,
		QRID:      qrID,
		Site:      activeSite,
		Status:    "waiting",
		QRImage:   qrDataURI,
		ImageURL:  "/api/v1/auth/xiaohongshu/qrcode/image?session_id=" + url.QueryEscape(sessionID),
		ExpiresIn: int(qrSessionTTL.Seconds()),
		CreatedAt: now.In(contract.ShanghaiZone).Format(contract.PublishTimeLayout),
	}, nil
}

func (m *qrAuthCoordinator) registerFlow(flow *activeQRFlow) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return contract.ErrInternal("二维码登录组件已关闭")
	}
	// Reap finalized/expired flows and cap active headless processes to maxActiveQRSessions.
	now := time.Now()
	var victimPages []browserPageHandle
	aliveOrder := make([]string, 0, len(m.order)+1)
	liveIDs := make([]string, 0, len(m.order))
	for _, id := range m.order {
		existing, ok := m.flows[id]
		if !ok {
			continue
		}
		existing.mu.Lock()
		expired := now.After(existing.expiresAt)
		hasPage := existing.page != nil
		if expired {
			if existing.finalStatus == "" {
				existing.finalStatus = "expired"
				existing.finalMsg = "二维码已过期，请重新获取"
			}
			if hasPage {
				if p := existing.detachBrowserLocked(); p != nil {
					victimPages = append(victimPages, p)
				}
				hasPage = false
			}
		}
		existing.mu.Unlock()

		if expired && !hasPage {
			// Keep up to a handful of recent finalized statuses, drop old expired metadata
			if now.Sub(existing.expiresAt) > 5*time.Minute {
				delete(m.flows, id)
				continue
			}
		} else if hasPage {
			liveIDs = append(liveIDs, id)
		}
		aliveOrder = append(aliveOrder, id)
	}

	for len(liveIDs) >= maxActiveQRSessions {
		evictID := liveIDs[0]
		liveIDs = liveIDs[1:]
		if old := m.flows[evictID]; old != nil {
			old.mu.Lock()
			if old.finalStatus == "" {
				old.finalStatus = "expired"
				old.finalMsg = "二维码已被新会话替换或已过期"
			}
			if p := old.detachBrowserLocked(); p != nil {
				victimPages = append(victimPages, p)
			}
			old.mu.Unlock()
		}
	}

	flow.mu.Lock()
	ttl := time.Until(flow.expiresAt)
	if ttl <= 0 {
		ttl = qrSessionTTL
	}
	flow.timer = time.AfterFunc(ttl, func() {
		flow.mu.Lock()
		if flow.finalStatus == "" {
			flow.finalStatus = "expired"
			flow.finalMsg = "二维码已过期，请重新获取"
		}
		flow.closeBrowserLocked()
		flow.mu.Unlock()
	})
	flow.mu.Unlock()

	m.flows[flow.sessionID] = flow
	m.order = append(aliveOrder, flow.sessionID)
	m.mu.Unlock()

	for _, p := range victimPages {
		go p.Close()
	}
	return nil
}

func (m *qrAuthCoordinator) lookupFlow(sessionID string) (*activeQRFlow, error) {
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

func (m *qrAuthCoordinator) GetQRCodeStatus(ctx context.Context, sessionID string) (*QRCodeStatusResult, error) {
	f, err := m.lookupFlow(sessionID)
	if err != nil {
		return nil, err
	}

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
		f.closeBrowserLocked()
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
	if errors.Is(stateErr, ErrCDPClosed) {
		f.finalStatus = "expired"
		f.finalMsg = "扫码浏览器会话已断开，请重新生成二维码"
		f.closeBrowserLocked()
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
	cookies, ckErr := f.page.GetCookies(evalCtx, []string{
		"https://www.xiaohongshu.com",
		"https://edith.xiaohongshu.com",
		"https://www.rednote.com",
		"https://webapi.rednote.com",
		"https://edith.rednote.com",
	})
	if errors.Is(ckErr, ErrCDPClosed) || (stateErr != nil && ckErr != nil && ctx.Err() == nil) {
		f.finalStatus = "expired"
		f.finalMsg = "扫码浏览器会话已断开，请重新生成二维码"
		f.closeBrowserLocked()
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

	hasConfirmedScopeCookie := func(part map[string][]cdpCookie) (xhsOK, rnOK bool) {
		wsXHS := extractWebSessionValue(part[scopeXiaohongshu])
		wsRN := extractWebSessionValue(part[scopeRedNote])
		xhsOK = isAuthenticatedWebSessionValue(wsXHS) && wsXHS != f.initialSessions[scopeXiaohongshu]
		rnOK = isAuthenticatedWebSessionValue(wsRN) && wsRN != f.initialSessions[scopeRedNote]
		return xhsOK, rnOK
	}

	partitioned := partitionCookiesByTLDScope(cookies)
	hasXHSAuth, hasRNAuth := hasConfirmedScopeCookie(partitioned)
	loggedInByCookie := hasXHSAuth || hasRNAuth
	loggedInByPinia := state != nil && state.LoggedIn && !state.IsGuest

	// If Pinia reports loggedIn or cross-region redirect is in flight, allow up to 1.2s for Set-Cookie (`web_session`) to land.
	if !loggedInByCookie && loggedInByPinia {
		time.Sleep(600 * time.Millisecond)
		if c2, err2 := f.page.GetCookies(evalCtx, []string{
			"https://www.xiaohongshu.com",
			"https://edith.xiaohongshu.com",
			"https://www.rednote.com",
			"https://edith.rednote.com",
		}); err2 == nil {
			cookies = c2
			partitioned = partitionCookiesByTLDScope(cookies)
			hasXHSAuth, hasRNAuth = hasConfirmedScopeCookie(partitioned)
			loggedInByCookie = hasXHSAuth || hasRNAuth
		}
	}

	if ckErr == nil && loggedInByCookie {
		// Allow cross-region SSO redirect / userInfo hydration to settle briefly before closing the browser.
		if state == nil || state.Nickname == "" || !(hasXHSAuth && hasRNAuth) {
			time.Sleep(500 * time.Millisecond)
			if s2, sErr2 := m.inspectLiveQRState(evalCtx, f.page); sErr2 == nil && s2 != nil {
				state = s2
			}
			if c2, err2 := f.page.GetCookies(evalCtx, []string{
				"https://www.xiaohongshu.com",
				"https://edith.xiaohongshu.com",
				"https://www.rednote.com",
				"https://edith.rednote.com",
			}); err2 == nil {
				cookies = c2
				partitioned = partitionCookiesByTLDScope(cookies)
				hasXHSAuth, hasRNAuth = hasConfirmedScopeCookie(partitioned)
			}
		}
		primaryScope := f.site
		if hasXHSAuth {
			primaryScope = scopeXiaohongshu
		} else if hasRNAuth {
			primaryScope = scopeRedNote
		}
		var userSummary *AuthUserSummary
		if state != nil && !state.IsGuest && (state.UserID != "" || state.Nickname != "") {
			userSummary = &AuthUserSummary{
				UserID:   state.UserID,
				Nickname: state.Nickname,
				Avatar:   toHTTPS(state.Avatar),
			}
		}
		saveErr := m.store.Save(primaryScope, cookies, userSummary)
		f.site = primaryScope
		f.finalStatus = "confirmed"
		if saveErr != nil {
			f.finalMsg = "扫码登录成功，会话已在内存生效，但本地持久化保存失败"
		} else {
			f.finalMsg = "扫码登录成功，会话已在内存生效并完成受限持久化"
		}
		f.closeBrowserLocked()

		info := m.store.Info(m.browserBin)
		return &QRCodeStatusResult{
			SessionID: f.sessionID,
			QRID:      f.qrID,
			Site:      f.site,
			Status:    "confirmed",
			Message:   f.finalMsg,
			LoggedIn:  true,
			ExpiresIn: 0,
			Session:   &info,
		}, nil
	}

	if stateErr == nil && state != nil {
		if state.QRID != "" {
			f.qrID = state.QRID
		}
		if state.NetRisk300012 {
			f.finalStatus = "network_restricted"
			f.finalMsg = "扫码确认后跨区跳转至 xiaohongshu.com 时被当前出口网络限制 (300012)，请切换国内/直连网络后重试"
			f.closeBrowserLocked()
			return &QRCodeStatusResult{
				SessionID: f.sessionID,
				QRID:      f.qrID,
				Site:      f.site,
				Status:    f.finalStatus,
				Message:   f.finalMsg,
				LoggedIn:  false,
				ExpiresIn: 0,
			}, nil
		}
		if state.RiskBlocked {
			f.finalStatus = "verification_required"
			f.finalMsg = "触发小红书二次安全验证拦截，请稍后重新生成二维码"
			f.closeBrowserLocked()
			return &QRCodeStatusResult{
				SessionID: f.sessionID,
				QRID:      f.qrID,
				Site:      f.site,
				Status:    f.finalStatus,
				Message:   f.finalMsg,
				LoggedIn:  false,
				ExpiresIn: 0,
			}, nil
		}
		switch strings.ToLower(strings.TrimSpace(state.QRStatus)) {
		case "out_dated", "outdated", "expired", "invalid":
			f.finalStatus = "expired"
			f.finalMsg = "二维码已过期，请重新生成"
			f.closeBrowserLocked()
			return &QRCodeStatusResult{
				SessionID: f.sessionID,
				QRID:      f.qrID,
				Site:      f.site,
				Status:    "expired",
				Message:   f.finalMsg,
				LoggedIn:  false,
				ExpiresIn: 0,
			}, nil
		case "scanned":
			return &QRCodeStatusResult{
				SessionID: f.sessionID,
				QRID:      f.qrID,
				Site:      f.site,
				Status:    "scanned",
				Message:   "已扫码，请在手机小红书 App 中点击确认登录",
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
		Message:   "等待使用小红书 App 扫码",
		LoggedIn:  false,
		ExpiresIn: remSec,
	}, nil
}

func (m *qrAuthCoordinator) Logout() error {
	if m == nil {
		return nil
	}
	m.drainAndCloseFlows(false)
	if m.store != nil {
		return m.store.Clear()
	}
	return nil
}

type qrModalProbe struct {
	Href          string `json:"href"`
	QRID          string `json:"qr_id"`
	QRStatus      string `json:"qr_status"`
	QRImage       string `json:"qr_image"`
	LoggedIn      bool   `json:"logged_in"`
	IsGuest       bool   `json:"is_guest"`
	UserID        string `json:"user_id"`
	Nickname      string `json:"nickname"`
	Avatar        string `json:"avatar"`
	RiskBlocked   bool   `json:"risk_blocked"`
	NetRisk300012 bool   `json:"net_risk_300012"`
}

const jsOpenAndReadQRModal = `(() => {
	const href = String(location.href || '');
	const lowerHref = href.toLowerCase();
	if (lowerHref.includes('/website-login/error') && lowerHref.includes('300012')) {
		return JSON.stringify({ href, net_risk_300012: true });
	}
	if (lowerHref.includes('/website-login/captcha') || lowerHref.includes('/web-login/captcha')) {
		return JSON.stringify({ href, risk_blocked: true });
	}

	const app = document.querySelector('#app')?.__vue_app__;
	const stores = app?.config?.globalProperties?.$pinia?._s;
	const ov = stores?.get('overseasLogin');
	const lg = stores?.get('login');
	const us = stores?.get('user');

	if (ov?.inAntiSpamChecking || ov?.inAntiSpamCheckQrcodeStatus || lg?.inAntiSpamChecking || lg?.inAntiSpamCheckQrcodeStatus) {
		return JSON.stringify({ href, risk_blocked: true });
	}

	let qrImg = document.querySelector('img.qrcode-img');
	if (!qrImg) {
		const all = Array.from(document.querySelectorAll('button, a, div, span'));
		const qrTab = all.find(el => el.children.length === 0 && /^(二维码|扫码登录|QR\s*Code)$/i.test((el.textContent || '').trim()));
		const phoneOrQr = all.find(el => el.children.length === 0 && /使用手机号或扫码登录|Phone or QR/i.test((el.textContent || '').trim()));
		if (phoneOrQr) {
			phoneOrQr.click();
		} else if (qrTab && document.querySelector('.xhs-login-tabs')) {
			qrTab.click();
		} else {
			const loginEl = all.find(el => el.children.length === 0 && /^(登录|Log in)$/i.test((el.textContent || '').trim()));
			if (loginEl) loginEl.click();
		}
	}

	qrImg = document.querySelector('img.qrcode-img');
	const activeStore = (ov?.qrData?.image) ? ov : ((lg?.qrData?.image) ? lg : (ov || lg));
	const imgSrc = (qrImg && qrImg.src) || activeStore?.qrData?.image || '';
	const uInfo = us?.userInfo || {};

	return JSON.stringify({
		href,
		qr_id: String(activeStore?.qrData?.backend?.qrId || ''),
		qr_status: String(activeStore?.qrData?.status || ''),
		qr_image: String(imgSrc),
		logged_in: Boolean(us?.loggedIn && !uInfo.guest),
		is_guest: Boolean(uInfo.guest),
		user_id: String(uInfo.userId || uInfo.user_id || ''),
		nickname: String(uInfo.nickname || uInfo.nickName || ''),
		avatar: String(uInfo.images || uInfo.imageb || uInfo.avatar || '')
	});
})()`

const jsInspectQRStatusOnly = `(() => {
	const href = String(location.href || '');
	const lowerHref = href.toLowerCase();
	if (lowerHref.includes('/website-login/error') && lowerHref.includes('300012')) {
		return JSON.stringify({ href, net_risk_300012: true });
	}
	if (lowerHref.includes('/website-login/captcha') || lowerHref.includes('/web-login/captcha')) {
		return JSON.stringify({ href, risk_blocked: true });
	}
	const app = document.querySelector('#app')?.__vue_app__;
	const stores = app?.config?.globalProperties?.$pinia?._s;
	const ov = stores?.get('overseasLogin');
	const lg = stores?.get('login');
	const us = stores?.get('user');

	if (ov?.inAntiSpamChecking || ov?.inAntiSpamCheckQrcodeStatus || lg?.inAntiSpamChecking || lg?.inAntiSpamCheckQrcodeStatus) {
		return JSON.stringify({ href, risk_blocked: true });
	}
	const activeStore = (ov?.qrData?.backend?.qrId) ? ov : ((lg?.qrData?.backend?.qrId) ? lg : (ov || lg));
	const uInfo = us?.userInfo || {};

	return JSON.stringify({
		href,
		qr_id: String(activeStore?.qrData?.backend?.qrId || ''),
		qr_status: String(activeStore?.qrData?.status || ''),
		logged_in: Boolean(us?.loggedIn && !uInfo.guest),
		is_guest: Boolean(uInfo.guest),
		user_id: String(uInfo.userId || uInfo.user_id || ''),
		nickname: String(uInfo.nickname || uInfo.nickName || ''),
		avatar: String(uInfo.images || uInfo.imageb || uInfo.avatar || '')
	});
})()`

func (m *qrAuthCoordinator) probeOrOpenQRModal(ctx context.Context, page browserPageHandle) (*qrModalProbe, error) {
	raw, err := page.EvalString(ctx, jsOpenAndReadQRModal, false)
	if err != nil || raw == "" {
		return nil, err
	}
	var out qrModalProbe
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *qrAuthCoordinator) inspectLiveQRState(ctx context.Context, page browserPageHandle) (*qrModalProbe, error) {
	raw, err := page.EvalString(ctx, jsInspectQRStatusOnly, false)
	if err != nil || raw == "" {
		return nil, err
	}
	var out qrModalProbe
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func normalizeQRSitePref(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "xiaohongshu", "xiaohongshu.com", "xhs", "cn":
		return scopeXiaohongshu
	case "rednote", "rednote.com", "overseas", "global":
		return scopeRedNote
	default:
		return ""
	}
}

func decodeDataURIPNG(dataURI string) ([]byte, error) {
	comma := strings.IndexByte(dataURI, ',')
	if comma < 0 {
		return nil, errors.New("invalid data URI")
	}
	b64 := strings.TrimSpace(dataURI[comma+1:])
	return base64.StdEncoding.DecodeString(b64)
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

func generateQRSessionID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "xhs_qr_" + hex.EncodeToString(buf[:]), nil
}

// --- Logged-In Full Paginated Comment Fetcher via Official Pinia Store ---

type paginatedBrowserCommentsResult struct {
	LoggedIn    bool            `json:"logged_in"`
	RiskBlocked bool            `json:"risk_blocked"`
	NetRisk     bool            `json:"net_risk"`
	Pages       int             `json:"pages"`
	SubPages    int             `json:"sub_pages"`
	Note        json.RawMessage `json:"note"`
	Comments    json.RawMessage `json:"comments"`
}

// fetchPaginatedCommentsViaBrowser opens the target note in an isolated headless tab carrying ONLY
// the authenticated TLD's cookies, drives Pinia `noteStore.noteRequest.fetchComments` & `fetchSubComments`
// up to `maxPages`, and returns the full hydrated `comments` tree (and optional `note` object).
func (p *Parser) fetchPaginatedCommentsViaBrowser(
	ctx context.Context,
	noteID string,
	targetURL string,
	xsec xsecPair,
	cookieStore *scopedCookieStore,
	maxPages int,
) (*paginatedBrowserCommentsResult, error) {
	if p == nil || !reBareNoteID.MatchString(noteID) {
		return nil, errors.New("invalid note ID")
	}
	if maxPages <= 0 {
		maxPages = defaultCommentMaxPages
	}
	if maxPages > maxAllowedCommentMaxPages {
		maxPages = maxAllowedCommentMaxPages
	}

	targetScope := canonicalScopeForTarget(targetURL)
	scopesToTry := p.resolveAuthenticatedScopesForComments(targetScope, cookieStore)
	if len(scopesToTry) == 0 {
		return nil, errors.New("no authenticated Web session available for full comment pagination")
	}

	launcher := p.browserLauncher()
	var lastErr error
	for _, sc := range scopesToTry {
		cdpCookies := p.buildScopedCDPCookies(sc, cookieStore)
		if len(cdpCookies) == 0 {
			continue
		}
		notePageURL := buildAuthenticatedNotePageURL(sc, noteID, xsec)

		res, err := runSingleScopeCommentPagination(ctx, launcher, p.opts.BrowserBin, sc, notePageURL, noteID, cdpCookies, maxPages)
		if err != nil {
			lastErr = err
			continue
		}
		if res.NetRisk {
			// Try alternate authenticated TLD scope ONLY if that scope independently holds its own valid credentials.
			lastErr = errors.New("upstream returned 300012 network check on " + sc)
			continue
		}
		if len(res.Comments) > 0 {
			return res, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("paginated comment extraction returned empty comments")
}

func (p *Parser) resolveAuthenticatedScopesForComments(preferredScope string, cookieStore *scopedCookieStore) []string {
	var out []string
	addIfAuth := func(sc string) {
		if sc != scopeXiaohongshu && sc != scopeRedNote {
			return
		}
		for _, existing := range out {
			if existing == sc {
				return
			}
		}
		if len(p.buildScopedCDPCookies(sc, cookieStore)) > 0 {
			out = append(out, sc)
		}
	}

	addIfAuth(preferredScope)
	if p.sessions != nil {
		addIfAuth(p.sessions.PreferredAuthenticatedScope(preferredScope))
	}
	addIfAuth(scopeXiaohongshu)
	addIfAuth(scopeRedNote)
	return out
}

// buildScopedCDPCookies returns CDP cookies strictly belonging to `scope` (never mixing across TLDs),
// requiring `web_session` to be present so we never waste headless browser launches on unauthenticated requests.
func (p *Parser) buildScopedCDPCookies(scope string, cookieStore *scopedCookieStore) []cdpCookie {
	if scope != scopeXiaohongshu && scope != scopeRedNote {
		return nil
	}
	// 1. Prefer explicit per-request / env cookies in cookieStore if they include `web_session` for this exact TLD.
	if cookieStore != nil {
		if b := cookieStore.buckets[scope]; b != nil && b.businessJar != nil && b.businessJar.values["web_session"] != "" {
			dom := "." + scope
			out := make([]cdpCookie, 0, len(b.businessJar.order))
			for _, k := range b.businessJar.order {
				v := b.businessJar.values[k]
				if v == "" {
					continue
				}
				out = append(out, cdpCookie{
					Name:   k,
					Value:  v,
					Domain: dom,
					Path:   "/",
					Secure: true,
				})
			}
			return out
		}
	}
	// 2. Otherwise use hot QR-authenticated session cookies for this exact TLD scope.
	if p.sessions != nil {
		return p.sessions.CDPCookiesForScope(scope)
	}
	return nil
}

func canonicalScopeForTarget(targetURL string) string {
	if canonicalWebHostForURL(targetURL) == "www.rednote.com" {
		return scopeRedNote
	}
	return scopeXiaohongshu
}

func buildAuthenticatedNotePageURL(scope, noteID string, xsec xsecPair) string {
	q := url.Values{}
	if xsec.Token != "" {
		q.Set("xsec_token", xsec.Token)
		src := strings.TrimSpace(xsec.Source)
		if src == "" {
			src = "app_share"
		}
		q.Set("xsec_source", src)
	}
	qs := ""
	if len(q) > 0 {
		qs = "?" + q.Encode()
	}
	if scope == scopeRedNote {
		return "https://www.rednote.com/discovery/item/" + url.PathEscape(noteID) + qs
	}
	return "https://www.xiaohongshu.com/explore/" + url.PathEscape(noteID) + qs
}

func runSingleScopeCommentPagination(
	ctx context.Context,
	launcher browserLauncherFunc,
	browserBin string,
	_ string,
	notePageURL string,
	noteID string,
	cookies []cdpCookie,
	maxPages int,
) (*paginatedBrowserCommentsResult, error) {
	page, err := launcher(ctx, browserBin, "about:blank")
	if err != nil {
		return nil, err
	}
	defer page.Close()

	if err := page.SetCookies(ctx, cookies); err != nil {
		return nil, err
	}
	if err := page.Navigate(ctx, notePageURL); err != nil {
		return nil, err
	}

	jsExpr := buildPiniaCommentPaginationJS(noteID, maxPages, defaultSubCommentMaxPages)
	raw, err := page.EvalString(ctx, jsExpr, true)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("empty pagination script response")
	}

	var res paginatedBrowserCommentsResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func buildPiniaCommentPaginationJS(noteID string, maxPages, maxSubPages int) string {
	noteIDJSON, _ := json.Marshal(noteID)
	return fmt.Sprintf(`(async () => {
	const targetId = %s;
	const maxPages = %d;
	const maxSubPages = %d;
	const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

	let noteStore = null;
	let userStore = null;
	let ovStore = null;
	let lgStore = null;
	let detail = null;

	for (let i = 0; i < 24; i++) {
		const href = String(location.href || '').toLowerCase();
		if (href.includes('/website-login/error') && href.includes('300012')) {
			return JSON.stringify({ net_risk: true });
		}
		if (href.includes('/website-login/captcha') || href.includes('/web-login/captcha')) {
			return JSON.stringify({ risk_blocked: true });
		}
		const app = document.querySelector('#app')?.__vue_app__;
		const stores = app?.config?.globalProperties?.$pinia?._s;
		if (stores) {
			noteStore = stores.get('note');
			userStore = stores.get('user');
			ovStore = stores.get('overseasLogin');
			lgStore = stores.get('login');
			detail = noteStore?.noteDetailMap?.[targetId];
			if (detail && detail.note && (detail.note.noteId || detail.note.id)) {
				break;
			}
		}
		await sleep(300);
	}

	if (!detail || !noteStore) {
		return JSON.stringify({ logged_in: Boolean(userStore?.loggedIn && !userStore?.userInfo?.guest) });
	}

	// Wait briefly for initial first-page comment request if already in flight.
	for (let i = 0; i < 12; i++) {
		if (detail.comments && !detail.comments.loading && (detail.comments.firstRequestFinish || (detail.comments.list && detail.comments.list.length > 0))) {
			break;
		}
		await sleep(250);
	}

	const isRiskActive = () => {
		const h = String(location.href || '').toLowerCase();
		return h.includes('/captcha') || Boolean(ovStore?.inAntiSpamChecking || lgStore?.inAntiSpamChecking);
	};

	const loggedIn = Boolean(userStore?.loggedIn && !userStore?.userInfo?.guest);
	let pages = 0;
	let subPages = 0;

	if (loggedIn && noteStore.noteRequest && typeof noteStore.noteRequest.fetchComments === 'function') {
		if (detail.comments && (!detail.comments.list || detail.comments.list.length === 0) && detail.comments.hasMore !== false) {
			try {
				await noteStore.noteRequest.fetchComments(targetId, noteStore.topCommentId || '');
				pages++;
			} catch (_) {}
		}

		while (detail.comments && detail.comments.hasMore && pages < maxPages) {
			if (isRiskActive()) break;
			const prevLen = (detail.comments.list || []).length;
			const prevCur = String(detail.comments.cursor || '');
			try {
				await noteStore.noteRequest.fetchComments(targetId, noteStore.topCommentId || '');
			} catch (_) {
				break;
			}
			pages++;
			await sleep(160);
			const curLen = (detail.comments.list || []).length;
			const curCur = String(detail.comments.cursor || '');
			if (curLen <= prevLen && curCur === prevCur) {
				break;
			}
		}

		if (typeof noteStore.noteRequest.fetchSubComments === 'function' && detail.comments && Array.isArray(detail.comments.list)) {
			for (const cmt of detail.comments.list) {
				if (subPages >= maxSubPages || isRiskActive()) break;
				if (!cmt || cmt.invalid) continue;
				const subCnt = Number(cmt.subCommentCount || 0);
				let hasUnloadedSub = Boolean(cmt.hasMore) || (!cmt.expended && (Boolean(cmt.subCommentHasMore) || subCnt > ((cmt.subComments || []).length)));
				while (hasUnloadedSub && subPages < maxSubPages) {
					if (isRiskActive()) break;
					const prevSubLen = (cmt.subComments || []).length;
					const prevSubCur = String(cmt.subCommentCursor || '');
					try {
						await noteStore.noteRequest.fetchSubComments(cmt, targetId);
					} catch (_) {
						break;
					}
					subPages++;
					await sleep(140);
					const nowSubLen = (cmt.subComments || []).length;
					const nowSubCur = String(cmt.subCommentCursor || '');
					if (nowSubLen <= prevSubLen && nowSubCur === prevSubCur) {
						break;
					}
					hasUnloadedSub = Boolean(cmt.hasMore);
				}
			}
		}
	}

	return JSON.stringify({
		logged_in: loggedIn,
		risk_blocked: isRiskActive(),
		pages,
		sub_pages: subPages,
		note: detail.note,
		comments: detail.comments
	});
})()`, string(noteIDJSON), maxPages, maxSubPages)
}
