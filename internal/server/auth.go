package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/platforms/xiaohongshu"
)

const maxAuthBodyBytes int64 = 64 << 10

// QRAuthProvider is an optional interface a platform parser may implement to expose
// Web QR-code login, status polling, session inspection, and logout endpoints under
// `/api/v1/auth/{platform}/*`.
type QRAuthProvider interface {
	CreateAuthQRCode(ctx context.Context, site string) (any, error)
	GetAuthQRCodeStatus(ctx context.Context, sessionID string) (any, error)
	GetAuthQRCodeImage(sessionID string) ([]byte, error)
	GetAuthSession() any
	LogoutAuthSession() error
}

type xhsQRAuthAdapter struct {
	parser *xiaohongshu.Parser
}

func (a xhsQRAuthAdapter) CreateAuthQRCode(ctx context.Context, site string) (any, error) {
	return a.parser.CreateLoginQRCode(ctx, site)
}

func (a xhsQRAuthAdapter) GetAuthQRCodeStatus(ctx context.Context, sessionID string) (any, error) {
	return a.parser.GetLoginQRCodeStatus(ctx, sessionID)
}

func (a xhsQRAuthAdapter) GetAuthQRCodeImage(sessionID string) ([]byte, error) {
	return a.parser.GetLoginQRCodeImage(sessionID)
}

func (a xhsQRAuthAdapter) GetAuthSession() any {
	return a.parser.GetAuthSessionInfo()
}

func (a xhsQRAuthAdapter) LogoutAuthSession() error {
	return a.parser.Logout()
}

func (s *Server) authTimeout() time.Duration {
	if s != nil && s.cfg.AuthTimeout > 0 {
		return s.cfg.AuthTimeout
	}
	return 30 * time.Second
}

func (s *Server) resolveQRAuthProvider(platform string) (QRAuthProvider, error) {
	platform = strings.TrimSpace(platform)
	if platform == "" {
		return nil, contract.ErrBadRequest("请指定登录目标平台")
	}
	p, ok := s.reg.Get(platform)
	if !ok || p == nil {
		return nil, contract.ErrNotFound("不支持的平台: " + platform)
	}
	if xp, ok := p.(*xiaohongshu.Parser); ok {
		return xhsQRAuthAdapter{parser: xp}, nil
	}
	if qp, ok := p.(QRAuthProvider); ok {
		return qp, nil
	}
	return nil, contract.ErrBadRequest("该平台暂不支持扫码登录: " + p.Info().Name)
}

func setNoStoreHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
}

func (s *Server) handleAuthQRCodeCreate(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w)
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 POST 请求"))
		return
	}
	if s.qrCreateLimiter != nil {
		clientIP := extractClientIP(r, s.cfg.TrustProxyHeaders)
		if !s.qrCreateLimiter.Allow(clientIP, time.Now()) {
			w.Header().Set("Retry-After", "5")
			writeJSON(w, http.StatusOK, contract.Fail(contract.CodeTooManyRequests, "二维码创建请求过于频繁，请稍后重试"))
			return
		}
	}
	provider, err := s.resolveQRAuthProvider(r.PathValue("platform"))
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	params, err := decodeAuthParams(r)
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.authTimeout())
	defer cancel()

	res, err := provider.CreateAuthQRCode(ctx, params["site"])
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	writeJSON(w, http.StatusOK, contract.OK(res, "二维码生成成功"))
}

func (s *Server) handleAuthQRCodeStatus(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w)
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 POST 请求"))
		return
	}
	provider, err := s.resolveQRAuthProvider(r.PathValue("platform"))
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	params, err := decodeAuthParams(r)
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	sessionID := firstNonEmpty(params["session_id"], params["sessionid"], params["id"])
	if sessionID == "" {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "缺少扫码会话参数 session_id"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.authTimeout())
	defer cancel()

	res, err := provider.GetAuthQRCodeStatus(ctx, sessionID)
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	msg := "状态查询成功"
	if xhsRes, ok := res.(*xiaohongshu.QRCodeStatusResult); ok && xhsRes != nil && strings.TrimSpace(xhsRes.Message) != "" {
		msg = xhsRes.Message
	} else if sm, ok := res.(interface{ StatusMessage() string }); ok && sm != nil {
		if m := strings.TrimSpace(sm.StatusMessage()); m != "" {
			msg = m
		}
	}
	writeJSON(w, http.StatusOK, contract.OK(res, msg))
}

func (s *Server) handleAuthQRCodeImage(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 HEAD 请求"))
		return
	}
	provider, err := s.resolveQRAuthProvider(r.PathValue("platform"))
	if err != nil {
		writeJSON(w, httpStatusForAuthBinaryError(err), contract.FromError(err))
		return
	}
	q := r.URL.Query()
	sessionID := firstNonEmpty(q.Get("session_id"), q.Get("sessionId"), q.Get("id"))
	if sessionID == "" {
		badErr := contract.ErrBadRequest("缺少扫码会话参数 session_id")
		writeJSON(w, http.StatusBadRequest, contract.FromError(badErr))
		return
	}
	pngBytes, err := provider.GetAuthQRCodeImage(sessionID)
	if err != nil {
		writeJSON(w, httpStatusForAuthBinaryError(err), contract.FromError(err))
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.Itoa(len(pngBytes)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(pngBytes)
	}
}

func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 GET 或 HEAD 请求"))
		return
	}
	provider, err := s.resolveQRAuthProvider(r.PathValue("platform"))
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	info := provider.GetAuthSession()
	writeJSON(w, http.StatusOK, contract.OK(info, "获取成功"))
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w)
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		writeJSON(w, http.StatusOK, contract.Fail(contract.CodeBadRequest, "仅支持 POST 或 DELETE 请求"))
		return
	}
	provider, err := s.resolveQRAuthProvider(r.PathValue("platform"))
	if err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	if err := provider.LogoutAuthSession(); err != nil {
		writeJSON(w, http.StatusOK, contract.FromError(err))
		return
	}
	info := provider.GetAuthSession()
	writeJSON(w, http.StatusOK, contract.OK(info, "已退出登录"))
}

func httpStatusForAuthBinaryError(err error) int {
	var appErr *contract.AppError
	if errors.As(err, &appErr) && appErr != nil {
		switch contract.NormalizeCode(appErr.Code) {
		case contract.CodeBadRequest:
			return http.StatusBadRequest
		case contract.CodeUnauthorized:
			return http.StatusUnauthorized
		case contract.CodeNotFound:
			return http.StatusNotFound
		case contract.CodeTooManyRequests:
			return http.StatusTooManyRequests
		case contract.CodeGatewayTimeout:
			return http.StatusGatewayTimeout
		default:
			return http.StatusInternalServerError
		}
	}
	return http.StatusInternalServerError
}

func decodeAuthParams(r *http.Request) (map[string]string, error) {
	params := make(map[string]string)
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			params[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(vals[0])
		}
	}
	if r.Method != http.MethodPost || r.Body == nil {
		return params, nil
	}
	body, err := httpx.ReadBodyLimit(r.Body, maxAuthBodyBytes)
	if err != nil {
		return nil, contract.ErrBadRequest("请求体过大或读取失败")
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return params, nil
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	switch {
	case strings.Contains(ct, "application/json") || (ct == "" && trimmed[0] == '{'):
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &rawMap); err != nil {
			return nil, contract.ErrBadRequest("JSON 请求体格式不正确")
		}
		for k, rawVal := range rawMap {
			key := strings.ToLower(strings.TrimSpace(k))
			if key == "" {
				continue
			}
			if s := decodeJSONParamValue(key, rawVal); s != "" {
				params[key] = s
			}
		}
	default:
		vals, err := url.ParseQuery(string(trimmed))
		if err != nil {
			return nil, contract.ErrBadRequest("表单请求体格式不正确")
		}
		for k, list := range vals {
			if len(list) > 0 {
				params[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(list[0])
			}
		}
	}
	return params, nil
}
