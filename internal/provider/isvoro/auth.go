package isvoro

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

// 会话 Cookie：pmt_access（Path=/，15 分钟）、pmt_refresh（Path=/api/v1/auth，30 天，每次刷新轮换）、
// pmt_csrf（非 HttpOnly，写请求要回填到 X-CSRF-Token 头）。
//
// 引擎只按站点根路径导出 / 恢复 Cookie，pmt_refresh 的 Path 不是根路径，导出时会丢；
// 所以另存一份根路径副本 refreshCopy，恢复会话后再按原 Path 写回 jar。
const (
	accessCookie = "pmt_access"
	refreshName  = "pmt_refresh"
	csrfCookie   = "pmt_csrf"
	refreshCopy  = "isvoro_refresh"
	authPath     = "/api/v1/auth"
)

var captchaMessage = regexp.MustCompile(`(?i)captcha|验证码|人机`)

// apiError 站点 {code: -1, message} 错误。
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string { return fmt.Sprintf("http %d: %s", e.status, e.message) }

// call 调用 /api/v1 接口并解出 data；会话过期（401）时先用 refresh 换新再重试一次。
func (p *Provider) call(ctx context.Context, env provider.Env, method, path string, body, out any) error {
	err := p.callOnce(ctx, env, method, path, body, out)
	if !errors.Is(err, provider.ErrSessionExpired) || strings.HasPrefix(path, "/auth/") {
		return err
	}
	if refreshErr := p.refresh(ctx, env); refreshErr != nil {
		return refreshErr
	}
	return p.callOnce(ctx, env, method, path, body, out)
}

func (p *Provider) callOnce(ctx context.Context, env provider.Env, method, path string, body, out any) error {
	header := http.Header{
		"Accept":          {"application/json"},
		"Accept-Language": {"zh-CN"},
		"Origin":          {p.baseURL},
		"Referer":         {p.baseURL + "/buy"},
	}
	if method != http.MethodGet {
		if token := cookieValue(env.Session, csrfCookie); token != "" {
			header.Set("X-CSRF-Token", token)
		}
	}
	req := &fetch.Request{Method: method, URL: p.baseURL + "/api/v1" + path, Header: header}
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		req.JSON = encoded
	}
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		var payload struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(resp.Body, &payload)
		return fmt.Errorf("%w: %s", provider.ErrSessionExpired, cmp.Or(payload.Message, "unauthorized"))
	}
	var payload struct {
		Code    *int            `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		if resp.StatusCode >= http.StatusBadRequest {
			return &apiError{status: resp.StatusCode, message: strings.TrimSpace(string(resp.Body[:min(len(resp.Body), 200)]))}
		}
		return fmt.Errorf("decode %s: %w", path, err)
	}
	if resp.StatusCode >= http.StatusBadRequest || (payload.Code != nil && *payload.Code != 0) {
		return &apiError{status: resp.StatusCode, message: cmp.Or(payload.Message, http.StatusText(resp.StatusCode))}
	}
	if out == nil || len(payload.Data) == 0 || string(payload.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(payload.Data, out); err != nil {
		return fmt.Errorf("decode %s data: %w", path, err)
	}
	return nil
}

func cookieValue(session *fetch.Session, name string) string {
	if session == nil {
		return ""
	}
	return strings.TrimSpace(session.Cookie(name))
}

func (p *Provider) authURL() *url.URL {
	parsed, _ := url.Parse(p.baseURL + authPath + "/refresh")
	return parsed
}

// jarRefresh jar 里按原 Path 存放的 pmt_refresh。
func (p *Provider) jarRefresh(session *fetch.Session) string {
	if session == nil {
		return ""
	}
	for _, cookie := range session.Jar().Cookies(p.authURL()) {
		if cookie.Name == refreshName {
			return cookie.Value
		}
	}
	return ""
}

// syncRefresh 登录 / 刷新后把最新 pmt_refresh 复制成根路径副本，随账号会话持久化。
func (p *Provider) syncRefresh(session *fetch.Session) {
	if value := p.jarRefresh(session); value != "" {
		session.SetCookies([]*http.Cookie{{Name: refreshCopy, Value: value, Path: "/"}})
	}
}

// restoreRefresh 从持久化恢复的会话没有原 Path 的 pmt_refresh 时，用副本写回。
func (p *Provider) restoreRefresh(session *fetch.Session) bool {
	if p.jarRefresh(session) != "" {
		return true
	}
	value := cookieValue(session, refreshCopy)
	if value == "" {
		return false
	}
	session.Jar().SetCookies(p.authURL(), []*http.Cookie{{Name: refreshName, Value: value, Path: authPath, Secure: strings.HasPrefix(p.baseURL, "https://"), HttpOnly: true}})
	return true
}

// refresh POST /auth/refresh（带 pmt_refresh Cookie 与 CSRF 头）换新 pmt_access；失败返回 ErrSessionExpired（引擎会重新登录）。
func (p *Provider) refresh(ctx context.Context, env provider.Env) error {
	if env.Session == nil || !p.restoreRefresh(env.Session) {
		return fmt.Errorf("%w: no refresh token", provider.ErrSessionExpired)
	}
	if err := p.callOnce(ctx, env, http.MethodPost, "/auth/refresh", nil, nil); err != nil {
		var apiErr *apiError
		if errors.Is(err, provider.ErrSessionExpired) || (errors.As(err, &apiErr) && apiErr.status < http.StatusInternalServerError && apiErr.status != http.StatusTooManyRequests) {
			return fmt.Errorf("%w: refresh: %v", provider.ErrSessionExpired, err)
		}
		return fmt.Errorf("refresh: %w", err)
	}
	p.syncRefresh(env.Session)
	return nil
}

type rawUser struct {
	ID         int    `json:"id"`
	Email      string `json:"email"`
	Suspended  bool   `json:"suspended"`
	TFAEnabled bool   `json:"tfa_enabled"`
}

// CheckSession 实现 provider.SessionChecker：GET /auth/me，access 过期时先刷新。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	var user rawUser
	err := p.callOnce(ctx, env, http.MethodGet, "/auth/me", nil, &user)
	if errors.Is(err, provider.ErrSessionExpired) {
		if refreshErr := p.refresh(ctx, env); refreshErr != nil {
			return provider.SessionInfo{}, refreshErr
		}
		err = p.callOnce(ctx, env, http.MethodGet, "/auth/me", nil, &user)
	}
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if user.ID == 0 && user.Email == "" {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	p.syncRefresh(env.Session)
	return provider.SessionInfo{Identity: cmp.Or(user.Email, fmt.Sprintf("ID:%d", user.ID))}, nil
}

// Login 实现 provider.Authenticator：GET /captcha/config 取验证配置（目前是 hCaptcha），交 env.Solve 求解后
// POST /auth/login {email, password, captcha_token, captcha_provider}。开了两步验证的账号不支持自动登录。
//
// hCaptcha 常出图片题，自动求解服务不一定能过；登录成功后靠 pmt_refresh（30 天滚动）续期，平时不必再登录。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	var captcha struct {
		Type    string `json:"type"`
		SiteKey string `json:"site_key"`
	}
	if err := p.callOnce(ctx, env, http.MethodGet, "/captcha/config", nil, &captcha); err != nil {
		return provider.SessionInfo{}, fmt.Errorf("captcha config: %w", err)
	}
	body := map[string]any{"email": creds.Username, "password": creds.Password}
	if captcha.SiteKey != "" && captcha.Type != "" && !strings.EqualFold(captcha.Type, "none") {
		kind, ok := captchaKind(captcha.Type)
		if !ok {
			return provider.SessionInfo{}, fmt.Errorf("login: unsupported captcha type %q", captcha.Type)
		}
		solution, err := env.Solve(ctx, solver.Challenge{Kind: kind, SiteKey: captcha.SiteKey, PageURL: p.baseURL + "/login", Purpose: cmp.Or(env.Site.Name, "Isvoro") + " 登录"})
		if err != nil {
			return provider.SessionInfo{}, err
		}
		body["captcha_token"], body["captcha_provider"] = solution.Token, strings.ToLower(captcha.Type)
	}
	var resp struct {
		User        rawUser `json:"user"`
		TFARequired bool    `json:"tfa_required"`
	}
	if err := p.callOnce(ctx, env, http.MethodPost, "/auth/login", body, &resp); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && !captchaMessage.MatchString(apiErr.message) && isCredentialFailure(apiErr) {
			return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, apiErr.message)
		}
		if errors.Is(err, provider.ErrSessionExpired) && !captchaMessage.MatchString(err.Error()) {
			return provider.SessionInfo{}, fmt.Errorf("%w: %v", provider.ErrLoginFailed, err)
		}
		return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
	}
	if resp.TFARequired {
		return provider.SessionInfo{}, fmt.Errorf("%w: account has 2FA enabled", provider.ErrLoginFailed)
	}
	if cookieValue(env.Session, accessCookie) == "" {
		return provider.SessionInfo{}, errors.New("login: no session cookie returned")
	}
	p.syncRefresh(env.Session)
	if resp.User.Email != "" {
		return provider.SessionInfo{Identity: resp.User.Email}, nil
	}
	return p.CheckSession(ctx, env)
}

func isCredentialFailure(apiErr *apiError) bool {
	if apiErr.status == http.StatusTooManyRequests || apiErr.status == http.StatusForbidden || apiErr.status == http.StatusRequestTimeout || apiErr.status >= http.StatusInternalServerError {
		return false
	}
	lower := strings.ToLower(apiErr.message)
	if strings.Contains(lower, "<!doctype") || strings.Contains(lower, "<html") || strings.Contains(lower, "too many") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "csrf") {
		return false
	}
	return (apiErr.status >= 400 && apiErr.status < 500) || (apiErr.status == http.StatusOK && apiErr.message != "")
}

func captchaKind(name string) (solver.Kind, bool) {
	switch strings.ToLower(name) {
	case "hcaptcha":
		return solver.KindHCaptcha, true
	case "turnstile", "cloudflare":
		return solver.KindTurnstile, true
	case "recaptcha", "recaptcha_v2", "google":
		return solver.KindRecaptchaV2, true
	}
	return "", false
}
