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
	qrPendingTTL                 = 300 * time.Second
	qrScannedExtension           = 60 * time.Second
	maxActiveQRSessions          = 2
	maxConcurrentQRCreates       = 2
	qrCloseWaitTimeout           = 4 * time.Second
	defaultCommentMaxPages       = 30
	maxAllowedCommentMaxPages    = 60
	defaultSubCommentMaxPages    = 40
	commentBrowserTimeout        = 55 * time.Second
	commentSoftDeadlineReserve   = 3500 * time.Millisecond
	minCommentSoftDeadlineMS     = int64(4000)
	defaultCommentSoftDeadlineMS = int64((commentBrowserTimeout - commentSoftDeadlineReserve) / time.Millisecond)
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
	rawQRDataURI    string // unpadded DOM img.src captured at creation time for rotation detection
	qrDataURI       string
	qrPNGBytes      []byte
	initialSessions map[string]string
	createdAt       time.Time
	expiresAt       time.Time
	scannedExtended bool
	page            browserPageHandle
	timer           *time.Timer
	finalStatus     string // non-empty once terminal ("confirmed" | "expired" | "verification_required" | "network_restricted")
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

func (f *activeQRFlow) armTimerLocked(d time.Duration) {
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

func closePagesSynchronously(pages []browserPageHandle, timeout time.Duration) {
	if len(pages) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, p := range pages {
		if p == nil {
			continue
		}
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
	closePagesSynchronously(pages, timeout)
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
		qrID         string
		rawQRDataURI string
		qrDataURI    string
		pngBytes     []byte
		switched     bool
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
	if initCookies, ckErr := page.GetCookies(pollCtx, xhsCookieQueryURLs()); ckErr == nil {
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
		rawQRDataURI:    rawQRDataURI,
		qrDataURI:       qrDataURI,
		qrPNGBytes:      pngBytes,
		initialSessions: initialSessions,
		createdAt:       now,
		expiresAt:       now.Add(qrPendingTTL),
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
		ExpiresIn: int(qrPendingTTL.Seconds()),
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
		ttl = qrPendingTTL
	}
	flow.armTimerLocked(ttl)
	flow.mu.Unlock()

	m.flows[flow.sessionID] = flow
	m.order = append(aliveOrder, flow.sessionID)
	m.mu.Unlock()

	closePagesSynchronously(victimPages, 2*time.Second)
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
	if errors.Is(stateErr, ErrCDPClosed) {
		f.finalStatus = "expired"
		f.finalMsg = "扫码浏览器会话已断开，请重新生成二维码"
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
	cookies, ckErr := f.page.GetCookies(evalCtx, xhsCookieQueryURLs())
	if errors.Is(ckErr, ErrCDPClosed) || (stateErr != nil && ckErr != nil && ctx.Err() == nil) {
		f.finalStatus = "expired"
		f.finalMsg = "扫码浏览器会话已断开，请重新生成二维码"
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

	hasConfirmedScopeCookie := func(part map[string][]cdpCookie) (xhsOK, rnOK bool) {
		wsXHS := extractWebSessionValue(part[scopeXiaohongshu])
		wsRN := extractWebSessionValue(part[scopeRedNote])
		xhsOK = isAuthenticatedWebSessionValue(wsXHS) && wsXHS != f.initialSessions[scopeXiaohongshu]
		rnOK = isAuthenticatedWebSessionValue(wsRN) && wsRN != f.initialSessions[scopeRedNote]
		return xhsOK, rnOK
	}

	partitioned := partitionCookiesByTLDScope(cookies)
	hasXHSAuth, hasRNAuth := hasConfirmedScopeCookie(partitioned)
	loggedInByCookie := ckErr == nil && (hasXHSAuth || hasRNAuth)
	loggedInByPinia := state != nil && state.LoggedIn && !state.IsGuest

	// If Pinia reports loggedIn or cross-region redirect is in flight, allow up to ~1s for Set-Cookie (`web_session`) to land.
	if !loggedInByCookie && loggedInByPinia {
	waitCookieLoop:
		for retry := 0; retry < 2 && !loggedInByCookie; retry++ {
			select {
			case <-evalCtx.Done():
				break waitCookieLoop
			case <-time.After(500 * time.Millisecond):
			}
			if c2, err2 := f.page.GetCookies(evalCtx, xhsCookieQueryURLs()); err2 == nil {
				cookies = c2
				ckErr = nil
				partitioned = partitionCookiesByTLDScope(cookies)
				hasXHSAuth, hasRNAuth = hasConfirmedScopeCookie(partitioned)
				loggedInByCookie = hasXHSAuth || hasRNAuth
			} else if errors.Is(err2, ErrCDPClosed) {
				ckErr = err2
				break waitCookieLoop
			}
		}
	}

	if errors.Is(ckErr, ErrCDPClosed) {
		f.finalStatus = "expired"
		f.finalMsg = "扫码浏览器会话已断开，请重新生成二维码"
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

	if ckErr == nil && loggedInByCookie {
		// Allow cross-region SSO redirect / userInfo hydration to settle briefly before closing the browser.
		if state == nil || state.Nickname == "" || !(hasXHSAuth && hasRNAuth) {
			select {
			case <-evalCtx.Done():
			case <-time.After(500 * time.Millisecond):
			}
			for attempt := 0; attempt < 2 && evalCtx.Err() == nil; attempt++ {
				s2, sErr2 := m.inspectLiveQRState(evalCtx, f.page)
				if sErr2 == nil && s2 != nil {
					state = s2
					if state.Nickname != "" || state.UserID != "" {
						break
					}
				} else if attempt == 0 && isTransientCDPNavigationContextError(sErr2) {
					select {
					case <-evalCtx.Done():
					case <-time.After(350 * time.Millisecond):
						continue
					}
				}
				break
			}
			if c2, err2 := f.page.GetCookies(evalCtx, xhsCookieQueryURLs()); err2 == nil {
				p2 := partitionCookiesByTLDScope(c2)
				x2, r2 := hasConfirmedScopeCookie(p2)
				if x2 || r2 {
					cookies = c2
					partitioned = p2
					hasXHSAuth, hasRNAuth = x2, r2
				}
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
		pageToClose = f.detachBrowserLocked()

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
		if state.QRID != "" && f.qrID == "" {
			f.qrID = state.QRID
		}
		if state.NetRisk300012 {
			f.finalStatus = "network_restricted"
			f.finalMsg = "扫码确认后跨区跳转至 xiaohongshu.com 时被当前出口网络限制 (300012)，请切换国内/直连网络后重试"
			pageToClose = f.detachBrowserLocked()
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
			pageToClose = f.detachBrowserLocked()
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

		// QR rotation guard: if the page silently replaced `qr_id` or `<img src>`, mark this session expired
		// and close the headless browser immediately so callers never scan a stale/mismatched code.
		qrRotatedByID := f.qrID != "" && state.QRID != "" && state.QRID != f.qrID
		qrRotatedByImage := strings.HasPrefix(state.QRImage, "data:image/") &&
			state.QRImage != f.rawQRDataURI &&
			state.QRImage != f.qrDataURI
		if qrRotatedByID || qrRotatedByImage {
			f.finalStatus = "expired"
			f.finalMsg = "二维码已过期并发生刷新，请重新生成二维码"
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

		qrStatusLower := strings.ToLower(strings.TrimSpace(state.QRStatus))
		if state.DOMExpired || qrStatusLower == "out_dated" || qrStatusLower == "outdated" || qrStatusLower == "expired" || qrStatusLower == "invalid" {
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

		if state.DOMScanned || qrStatusLower == "scan_success" || qrStatusLower == "scanned" {
			if !f.scannedExtended {
				f.scannedExtended = true
				if minExp := now.Add(qrScannedExtension); f.expiresAt.Before(minExp) {
					f.expiresAt = minExp
					f.armTimerLocked(time.Until(f.expiresAt))
				}
				remSec = max(0, int(f.expiresAt.Sub(now).Seconds()))
			}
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

func xhsCookieQueryURLs() []string {
	return []string{
		"https://www.xiaohongshu.com",
		"https://edith.xiaohongshu.com",
		"https://www.rednote.com",
		"https://webapi.rednote.com",
		"https://edith.rednote.com",
	}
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
	DOMScanned    bool   `json:"dom_scanned"`
	DOMExpired    bool   `json:"dom_expired"`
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

	const isVisible = (el) => {
		if (!el) return false;
		const st = window.getComputedStyle ? window.getComputedStyle(el) : null;
		if (st && (st.display === 'none' || st.visibility === 'hidden' || st.opacity === '0')) return false;
		return (el.offsetWidth || 0) > 0 && (el.offsetHeight || 0) > 0;
	};
	const inspectQRStatusDOM = () => {
		const statusEl = document.querySelector('.qrcode .status');
		if (!isVisible(statusEl)) return { dom_scanned: false, dom_expired: false };
		const txt = String(statusEl.textContent || '');
		const hasRefresh = Boolean(statusEl.querySelector('.refresh'));
		const domExpired = hasRefresh || txt.includes('二维码已过期') || txt.includes('点击刷新') || /expired/i.test(txt);
		const domScanned = !domExpired && (txt.includes('扫码成功') || txt.includes('请在手机上确认') || /scanned|confirm/i.test(txt));
		return { dom_scanned: domScanned, dom_expired: domExpired };
	};

	const app = document.querySelector('#app')?.__vue_app__;
	const stores = app?.config?.globalProperties?.$pinia?._s;
	const ov = stores?.get('overseasLogin');
	const lg = stores?.get('login');
	const us = stores?.get('user');

	if (ov?.inAntiSpamChecking || ov?.inAntiSpamCheckQrcodeStatus || lg?.inAntiSpamChecking || lg?.inAntiSpamCheckQrcodeStatus) {
		return JSON.stringify({ href, risk_blocked: true });
	}

	let qrImg = document.querySelector('img.qrcode-img');
	if (!qrImg && Date.now() - (window.__svXhsQRClickAt || 0) > 1500) {
		const all = Array.from(document.querySelectorAll('button, a, div, span')).filter(el => el.children.length === 0 && isVisible(el));
		const qrTab = all.find(el => /^(二维码|扫码登录|QR\s*Code)$/i.test((el.textContent || '').trim()));
		const phoneOrQr = all.find(el => /使用手机号或扫码登录|Phone or QR/i.test((el.textContent || '').trim()));
		if (phoneOrQr) {
			window.__svXhsQRClickAt = Date.now();
			phoneOrQr.click();
		} else if (qrTab && document.querySelector('.xhs-login-tabs')) {
			window.__svXhsQRClickAt = Date.now();
			qrTab.click();
		} else {
			const loginEl = all.find(el => /^(登录|Log in)$/i.test((el.textContent || '').trim()));
			if (loginEl) {
				window.__svXhsQRClickAt = Date.now();
				loginEl.click();
			}
		}
	}

	qrImg = document.querySelector('img.qrcode-img');
	const activeStore = (ov?.qrData?.image) ? ov : ((lg?.qrData?.image) ? lg : (ov || lg));
	const imgSrc = (qrImg && qrImg.src) || activeStore?.qrData?.image || '';
	const uInfo = us?.userInfo || {};
	const domState = inspectQRStatusDOM();

	return JSON.stringify({
		href,
		qr_id: String(activeStore?.qrData?.backend?.qrId || ''),
		qr_status: String(activeStore?.qrData?.status || ''),
		qr_image: String(imgSrc),
		dom_scanned: domState.dom_scanned,
		dom_expired: domState.dom_expired,
		logged_in: Boolean(us?.loggedIn && !uInfo.guest),
		is_guest: Boolean(uInfo.guest),
		user_id: String(uInfo.userId || uInfo.user_id || ''),
		nickname: String(uInfo.nickname || uInfo.nickName || ''),
		avatar: String(uInfo.images || uInfo.imageb || uInfo.image || uInfo.avatar || '')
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
	const isVisible = (el) => {
		if (!el) return false;
		const st = window.getComputedStyle ? window.getComputedStyle(el) : null;
		if (st && (st.display === 'none' || st.visibility === 'hidden' || st.opacity === '0')) return false;
		return (el.offsetWidth || 0) > 0 && (el.offsetHeight || 0) > 0;
	};
	const inspectQRStatusDOM = () => {
		const statusEl = document.querySelector('.qrcode .status');
		if (!isVisible(statusEl)) return { dom_scanned: false, dom_expired: false };
		const txt = String(statusEl.textContent || '');
		const hasRefresh = Boolean(statusEl.querySelector('.refresh'));
		const domExpired = hasRefresh || txt.includes('二维码已过期') || txt.includes('点击刷新') || /expired/i.test(txt);
		const domScanned = !domExpired && (txt.includes('扫码成功') || txt.includes('请在手机上确认') || /scanned|confirm/i.test(txt));
		return { dom_scanned: domScanned, dom_expired: domExpired };
	};

	const app = document.querySelector('#app')?.__vue_app__;
	const stores = app?.config?.globalProperties?.$pinia?._s;
	const ov = stores?.get('overseasLogin');
	const lg = stores?.get('login');
	const us = stores?.get('user');

	if (ov?.inAntiSpamChecking || ov?.inAntiSpamCheckQrcodeStatus || lg?.inAntiSpamChecking || lg?.inAntiSpamCheckQrcodeStatus) {
		return JSON.stringify({ href, risk_blocked: true });
	}
	const activeStore = (ov?.qrData?.backend?.qrId) ? ov : ((lg?.qrData?.backend?.qrId) ? lg : (ov || lg));
	const qrEl = document.querySelector('.qrcode-img') || document.querySelector('.qrcode img');
	const imgSrc = (qrEl && qrEl.src) || activeStore?.qrData?.image || '';
	const uInfo = us?.userInfo || {};
	const domState = inspectQRStatusDOM();

	return JSON.stringify({
		href,
		qr_id: String(activeStore?.qrData?.backend?.qrId || ''),
		qr_status: String(activeStore?.qrData?.status || ''),
		qr_image: String(imgSrc),
		dom_scanned: domState.dom_scanned,
		dom_expired: domState.dom_expired,
		logged_in: Boolean(us?.loggedIn && !uInfo.guest),
		is_guest: Boolean(uInfo.guest),
		user_id: String(uInfo.userId || uInfo.user_id || ''),
		nickname: String(uInfo.nickname || uInfo.nickName || ''),
		avatar: String(uInfo.images || uInfo.imageb || uInfo.image || uInfo.avatar || '')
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

// isValidQRCodePNG strictly verifies that rawPNG is a decodable PNG image at least 64x64 pixels
// (fail-closed against non-PNG data URIs like SVG/WebP/JPEG and tiny UI placeholder icons).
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

func generateQRSessionID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "xhs_qr_" + hex.EncodeToString(buf[:]), nil
}

// --- Logged-In Full Paginated Comment Fetcher via Official Pinia Store ---

type paginatedBrowserCommentsResult struct {
	LoggedIn          bool            `json:"logged_in"`
	RiskBlocked       bool            `json:"risk_blocked"`
	NetRisk           bool            `json:"net_risk"`
	TruncatedByBudget bool            `json:"truncated_by_budget"`
	LoginRequired     bool            `json:"login_required"`
	FetchError        string          `json:"fetch_error,omitempty"`
	ErrorReason       string          `json:"error_reason,omitempty"`
	Pages             int             `json:"pages"`
	SubPages          int             `json:"sub_pages"`
	Note              json.RawMessage `json:"note"`
	Comments          json.RawMessage `json:"comments"`
}

func xhsCommentSoftDeadline(ctx context.Context) (int64, int64) {
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok {
			softAt := dl.Add(-commentSoftDeadlineReserve)
			budget := time.Until(softAt).Milliseconds()
			if budget < minCommentSoftDeadlineMS {
				budget = minCommentSoftDeadlineMS
			}
			return budget, softAt.UnixMilli()
		}
	}
	return defaultCommentSoftDeadlineMS, 0
}

func hasNonEmptyJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 2 && trimmed[0] == '{'
}

// fetchPaginatedCommentsViaBrowser opens the target note in an isolated headless tab carrying ONLY
// the authenticated TLD's cookies, drives Pinia `noteStore.noteRequest.fetchComments` & `fetchSubComments`
// up to `maxPages` / `maxSubPages` (pass `0, 0` for note-only recovery without comment pagination),
// and returns the hydrated `comments` tree (and optional `note` object) plus structured error flags.
func (p *Parser) fetchPaginatedCommentsViaBrowser(
	ctx context.Context,
	noteID string,
	targetURL string,
	xsec xsecPair,
	cookieStore *scopedCookieStore,
	maxPages int,
	maxSubPages int,
) (*paginatedBrowserCommentsResult, error) {
	if p == nil || !reBareNoteID.MatchString(noteID) {
		return nil, errors.New("invalid note ID")
	}
	if maxPages < 0 {
		maxPages = defaultCommentMaxPages
	}
	if maxPages > maxAllowedCommentMaxPages {
		maxPages = maxAllowedCommentMaxPages
	}
	if maxSubPages < 0 {
		maxSubPages = defaultSubCommentMaxPages
	}
	if maxSubPages > defaultSubCommentMaxPages {
		maxSubPages = defaultSubCommentMaxPages
	}

	targetScope := canonicalScopeForTarget(targetURL)
	scopesToTry := p.resolveAuthenticatedScopesForComments(targetScope, cookieStore)
	if len(scopesToTry) == 0 {
		return nil, errors.New("no authenticated Web session available for full comment pagination")
	}

	launcher := p.browserLauncher()
	var lastErr error
	var lastRes *paginatedBrowserCommentsResult
	for _, sc := range scopesToTry {
		cdpCookies := p.buildScopedCDPCookies(sc, cookieStore)
		if len(cdpCookies) == 0 {
			continue
		}
		notePageURL := buildAuthenticatedNotePageURL(sc, noteID, xsec)

		res, err := runSingleScopeCommentPagination(ctx, launcher, p.opts.BrowserBin, sc, notePageURL, noteID, cdpCookies, maxPages, maxSubPages)
		if err != nil {
			lastErr = err
			continue
		}
		lastRes = res
		if res.NetRisk {
			// Try alternate authenticated TLD scope ONLY if that scope independently holds its own valid credentials.
			lastErr = errors.New("upstream returned 300012 network check on " + sc)
			continue
		}
		if maxPages == 0 && maxSubPages == 0 {
			if hasNonEmptyJSONObject(res.Note) {
				return res, nil
			}
			continue
		}
		batch := decodeCommentsPayload(res.Comments)
		if res.LoggedIn && batch.loaded {
			return res, nil
		}
		if batch.loaded && len(batch.nodes) > 0 {
			return res, nil
		}
	}
	if lastRes != nil {
		return lastRes, nil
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
// preferring structured `SessionStore.CDPCookiesForScope` (preserving HttpOnly/Expires/SameSite/Domain/Path)
// when `cookieStore` resolved credentials from `SessionStore`, and guarding explicit request/env credentials
// with `isAuthenticatedWebSessionValue` (never launching Chrome for guest `030037...`) while skipping `__Host-`.
func (p *Parser) buildScopedCDPCookies(scope string, cookieStore *scopedCookieStore) []cdpCookie {
	if scope != scopeXiaohongshu && scope != scopeRedNote {
		return nil
	}
	if cookieStore != nil {
		if b := cookieStore.buckets[scope]; b != nil {
			if b.usesSessionStore {
				if p.sessions != nil {
					return p.sessions.CDPCookiesForScope(scope)
				}
				return nil
			}
			if !b.businessJar.isEmpty() {
				if !isAuthenticatedWebSessionValue(b.businessJar.values["web_session"]) {
					return nil
				}
				dom := "." + scope
				out := make([]cdpCookie, 0, len(b.businessJar.order))
				for _, k := range b.businessJar.order {
					v := b.businessJar.values[k]
					if v == "" || strings.HasPrefix(strings.ToLower(k), "__host-") {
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
	}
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
	maxSubPages int,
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

	softDeadlineMS, softDeadlineUnixMS := xhsCommentSoftDeadline(ctx)
	jsExpr := buildPiniaCommentPaginationJS(noteID, maxPages, maxSubPages, softDeadlineMS, softDeadlineUnixMS)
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

func buildPiniaCommentPaginationJS(noteID string, maxPages, maxSubPages int, softDeadlineMS int64, softDeadlineUnixMS ...int64) string {
	if maxPages < 0 {
		maxPages = defaultCommentMaxPages
	}
	if maxPages > maxAllowedCommentMaxPages {
		maxPages = maxAllowedCommentMaxPages
	}
	if maxSubPages < 0 {
		maxSubPages = defaultSubCommentMaxPages
	}
	if maxSubPages > defaultSubCommentMaxPages {
		maxSubPages = defaultSubCommentMaxPages
	}
	if softDeadlineMS <= 0 {
		softDeadlineMS = defaultCommentSoftDeadlineMS
	} else if softDeadlineMS < minCommentSoftDeadlineMS {
		softDeadlineMS = minCommentSoftDeadlineMS
	}
	var absDeadlineUnixMS int64
	if len(softDeadlineUnixMS) > 0 && softDeadlineUnixMS[0] > 0 {
		absDeadlineUnixMS = softDeadlineUnixMS[0]
	}

	noteIDJSON, _ := json.Marshal(noteID)
	return fmt.Sprintf(`(async () => {
	const targetId = %s;
	const maxPages = %d;
	const maxSubPages = %d;
	const softDeadlineMS = %d;
	const softDeadlineUnixMS = %d;
	const now0 = Date.now();
	const deadlineAt = (softDeadlineUnixMS > 0 && now0 > 1e12)
		? Math.min(now0 + softDeadlineMS, Math.max(now0 + 1000, softDeadlineUnixMS))
		: (now0 + softDeadlineMS);
	const remainingBudgetMS = () => deadlineAt - Date.now();
	const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

	let noteStore = null;
	let userStore = null;
	let ovStore = null;
	let lgStore = null;
	let detail = null;
	let netRisk = false;
	let riskBlocked = false;
	let truncatedByBudget = false;
	let loginRequired = false;
	let fetchError = '';

	const isNetRiskActive = () => {
		const h = String(location.href || '').toLowerCase();
		return (h.includes('/website-login/error') || h.includes('/404/sec_') || h.includes('/404')) &&
			(h.includes('300012') || h.includes('300014') || h.includes('300031'));
	};
	const isRiskActive = () => {
		const h = String(location.href || '').toLowerCase();
		return h.includes('/captcha') || Boolean(
			ovStore?.inAntiSpamChecking || ovStore?.inAntiSpamCheckQrcodeStatus ||
			lgStore?.inAntiSpamChecking || lgStore?.inAntiSpamCheckQrcodeStatus
		);
	};
	const classifyCatchErr = (err) => {
		const code = Number(err?.code ?? err?.data?.code ?? err?.response?.data?.code ?? err?.status ?? err?.response?.status ?? 0);
		const msg = String(err?.message || err?.msg || err?.data?.msg || err || '').toLowerCase();
		if (code === 300012 || code === 300014 || code === 300031 || msg.includes('300012')) return 'network_restricted';
		if (code === 461 || code === 471 || code === 429 || msg.includes('captcha') || msg.includes('verify') || msg.includes('验证')) return 'captcha_required';
		if (code === -100 || code === 401 || msg.includes('login') || msg.includes('登录') || msg.includes('未登录')) return 'login_required';
		return 'browser_error';
	};
	const recordCatchErr = (err) => {
		const reason = classifyCatchErr(err);
		if (reason === 'network_restricted') netRisk = true;
		else if (reason === 'captcha_required') riskBlocked = true;
		else if (reason === 'login_required') loginRequired = true;
		else if (!fetchError) fetchError = String(err?.message || err?.msg || err || 'fetch_error');
	};
	const computeErrorReason = () => {
		if (netRisk) return 'network_restricted';
		if (riskBlocked) return 'captcha_required';
		if (loginRequired) return 'login_required';
		if (truncatedByBudget) return 'timeout';
		if (fetchError) return 'browser_error';
		return '';
	};

	for (let i = 0; i < 24; i++) {
		if (isNetRiskActive()) {
			netRisk = true;
			return JSON.stringify({ net_risk: true, error_reason: 'network_restricted' });
		}
		if (isRiskActive()) {
			riskBlocked = true;
			return JSON.stringify({ risk_blocked: true, error_reason: 'captcha_required' });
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
		if (remainingBudgetMS() <= 300) {
			truncatedByBudget = true;
			break;
		}
		await sleep(300);
	}

	const loggedIn = Boolean(userStore?.loggedIn && !userStore?.userInfo?.guest);
	if (!detail || !noteStore) {
		if (!loggedIn && !netRisk && !riskBlocked && !truncatedByBudget) {
			loginRequired = true;
		}
		return JSON.stringify({
			logged_in: loggedIn,
			risk_blocked: riskBlocked,
			net_risk: netRisk,
			truncated_by_budget: truncatedByBudget,
			login_required: loginRequired,
			error_reason: computeErrorReason()
		});
	}

	// Note-only recovery mode (maxPages === 0 && maxSubPages === 0): skip ALL comment API waits/fetches.
	if (maxPages === 0 && maxSubPages === 0) {
		return JSON.stringify({
			logged_in: loggedIn,
			risk_blocked: isRiskActive(),
			net_risk: isNetRiskActive(),
			truncated_by_budget: truncatedByBudget,
			error_reason: computeErrorReason(),
			pages: 0,
			sub_pages: 0,
			note: detail.note
		});
	}

	// Wait briefly for initial first-page comment request if already in flight.
	for (let i = 0; i < 12; i++) {
		if (isNetRiskActive()) {
			netRisk = true;
			break;
		}
		if (isRiskActive()) {
			riskBlocked = true;
			break;
		}
		if (detail.comments && !detail.comments.loading && (detail.comments.firstRequestFinish || (detail.comments.list && detail.comments.list.length > 0))) {
			break;
		}
		if (remainingBudgetMS() <= 250) {
			truncatedByBudget = true;
			break;
		}
		await sleep(250);
	}

	if (!loggedIn) {
		loginRequired = true;
	}

	let pages = 0;
	let subPages = 0;

	if (loggedIn && !netRisk && !riskBlocked && !truncatedByBudget && noteStore.noteRequest && typeof noteStore.noteRequest.fetchComments === 'function') {
		if (maxPages > 0 && detail.comments && (!detail.comments.list || detail.comments.list.length === 0) && detail.comments.hasMore !== false) {
			if (remainingBudgetMS() <= 0) {
				truncatedByBudget = true;
			} else {
				try {
					await noteStore.noteRequest.fetchComments(targetId, noteStore.topCommentId || '');
					pages++;
				} catch (err) {
					recordCatchErr(err);
				}
			}
		}

		while (!netRisk && !riskBlocked && !loginRequired && !truncatedByBudget && !fetchError && detail.comments && detail.comments.hasMore && pages < maxPages) {
			if (isNetRiskActive()) {
				netRisk = true;
				break;
			}
			if (isRiskActive()) {
				riskBlocked = true;
				break;
			}
			if (remainingBudgetMS() <= 0) {
				truncatedByBudget = true;
				break;
			}
			const prevLen = (detail.comments.list || []).length;
			const prevCur = String(detail.comments.cursor || '');
			try {
				await noteStore.noteRequest.fetchComments(targetId, noteStore.topCommentId || '');
			} catch (err) {
				recordCatchErr(err);
				break;
			}
			pages++;
			if (isNetRiskActive()) {
				netRisk = true;
				break;
			}
			if (isRiskActive()) {
				riskBlocked = true;
				break;
			}
			if (remainingBudgetMS() <= 160) {
				truncatedByBudget = true;
				break;
			}
			await sleep(160);
			const curLen = (detail.comments.list || []).length;
			const curCur = String(detail.comments.cursor || '');
			if (curLen <= prevLen && curCur === prevCur) {
				break;
			}
		}

		if (maxSubPages > 0 && !netRisk && !riskBlocked && !loginRequired && !truncatedByBudget && typeof noteStore.noteRequest.fetchSubComments === 'function' && detail.comments && Array.isArray(detail.comments.list)) {
			for (const cmt of detail.comments.list) {
				if (subPages >= maxSubPages || netRisk || riskBlocked || loginRequired || truncatedByBudget) break;
				if (isNetRiskActive()) {
					netRisk = true;
					break;
				}
				if (isRiskActive()) {
					riskBlocked = true;
					break;
				}
				if (!cmt || cmt.invalid) continue;
				const subCnt = Number(cmt.subCommentCount || 0);
				let hasUnloadedSub = Boolean(cmt.hasMore) || (!cmt.expended && (Boolean(cmt.subCommentHasMore) || subCnt > ((cmt.subComments || []).length)));
				while (hasUnloadedSub && subPages < maxSubPages) {
					if (isNetRiskActive()) {
						netRisk = true;
						break;
					}
					if (isRiskActive()) {
						riskBlocked = true;
						break;
					}
					if (remainingBudgetMS() <= 0) {
						truncatedByBudget = true;
						break;
					}
					const prevSubLen = (cmt.subComments || []).length;
					const prevSubCur = String(cmt.subCommentCursor || '');
					try {
						await noteStore.noteRequest.fetchSubComments(cmt, targetId);
					} catch (err) {
						recordCatchErr(err);
						break;
					}
					subPages++;
					if (isNetRiskActive()) {
						netRisk = true;
						break;
					}
					if (isRiskActive()) {
						riskBlocked = true;
						break;
					}
					if (remainingBudgetMS() <= 140) {
						truncatedByBudget = true;
						break;
					}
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

	if (isNetRiskActive()) netRisk = true;
	if (isRiskActive()) riskBlocked = true;

	return JSON.stringify({
		logged_in: loggedIn,
		risk_blocked: riskBlocked,
		net_risk: netRisk,
		truncated_by_budget: truncatedByBudget,
		login_required: loginRequired,
		fetch_error: fetchError,
		error_reason: computeErrorReason(),
		pages,
		sub_pages: subPages,
		note: detail.note,
		comments: detail.comments
	});
})()`, string(noteIDJSON), maxPages, maxSubPages, softDeadlineMS, absDeadlineUnixMS)
}
