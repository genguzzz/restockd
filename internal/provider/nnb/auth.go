package nnb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

// 登录与会话：
//
//   - GET /api/v1/captcha 给出验证码配置（provider=turnstile 与 site_key）；登录、下单请求都把 token 放在 X-Captcha-Token 头。
//   - POST /api/v1/user/login {username（邮箱或用户名）, password, keep_login} -> data.token（JWT，keep_login 时 15 天）。
//   - 之后所有请求带 Authorization: Bearer <JWT>；站点不用 Cookie。JWT 存成会话里的合成 Cookie（引擎自动持久化），
//     邮箱另存一个合成 Cookie 供会话检查显示身份（没有单独的「当前用户」接口）。
//   - GET /api/v1/user/wallet 读余额，401 即会话失效。

const (
	jwtCookieName  = "nnb_jwt"
	userCookieName = "nnb_user"
)

var (
	_ provider.Authenticator  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
)

// apiError 接口返回的业务错误（HTTP 4xx/5xx 或 code 非 0/200）。
type apiError struct {
	status  int
	code    int
	message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("api http %d code %d: %s", e.status, e.code, e.message)
}

type envelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// call 调用 /api/v1 接口：带 Origin / Referer 与 JWT（有的话），captcha 非空时加 X-Captcha-Token，data 解到 out。
func (p *Provider) call(ctx context.Context, env provider.Env, method, path string, body any, out any, captcha string) error {
	req := &fetch.Request{Method: method, URL: p.apiURL + "/api/v1" + path, Header: http.Header{
		"Accept":  {"application/json"},
		"Origin":  {p.baseURL},
		"Referer": {p.baseURL + "/"},
	}}
	if jwt := sessionValue(env.Session, jwtCookieName); jwt != "" && path != "/captcha" && path != "/user/login" {
		req.Header.Set("Authorization", "Bearer "+jwt)
	}
	if captcha != "" {
		req.Header.Set("X-Captcha-Token", captcha)
	}
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		req.JSON = raw
	}
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return err
	}
	var payload envelope
	if err := json.Unmarshal(bytes.TrimSpace(resp.Body), &payload); err != nil {
		if resp.StatusCode >= http.StatusBadRequest {
			return &apiError{status: resp.StatusCode, message: http.StatusText(resp.StatusCode)}
		}
		return fmt.Errorf("decode %s: %w", path, err)
	}
	if resp.StatusCode >= http.StatusBadRequest || (payload.Code != 0 && payload.Code != http.StatusOK && payload.Code != http.StatusCreated) {
		return &apiError{status: resp.StatusCode, code: payload.Code, message: payload.Msg}
	}
	if out != nil && len(payload.Data) > 0 && string(payload.Data) != "null" {
		if err := json.Unmarshal(payload.Data, out); err != nil {
			return fmt.Errorf("decode %s data: %w", path, err)
		}
	}
	return nil
}

func sessionValue(session *fetch.Session, name string) string {
	if session == nil {
		return ""
	}
	return strings.TrimSpace(session.Cookie(name))
}

func saveSessionValue(session *fetch.Session, name, value string) {
	if session == nil || value == "" {
		return
	}
	session.SetCookies([]*http.Cookie{{Name: name, Value: value, Path: "/"}})
}

func isUnauthorized(err error) bool {
	var apiErr *apiError
	return errors.As(err, &apiErr) && (apiErr.status == http.StatusUnauthorized || apiErr.code == http.StatusUnauthorized)
}

// isCaptchaError 验证码没过（不是账号问题，可以重试）。
func isCaptchaError(err error) bool {
	var apiErr *apiError
	if !errors.As(err, &apiErr) {
		return false
	}
	lower := strings.ToLower(apiErr.message)
	return strings.Contains(lower, "captcha") || strings.Contains(lower, "turnstile") || strings.Contains(lower, "人机") || strings.Contains(lower, "验证码")
}

// solveCaptcha 按 /captcha 配置求解；站点关闭验证码时返回空 token。
func (p *Provider) solveCaptcha(ctx context.Context, env provider.Env, pageURL, purpose string) (string, error) {
	var cfg struct {
		Provider string `json:"provider"`
		SiteKey  string `json:"site_key"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/captcha", nil, &cfg, ""); err != nil {
		return "", fmt.Errorf("captcha config: %w", err)
	}
	if cfg.SiteKey == "" || (cfg.Provider != "" && cfg.Provider != "turnstile") {
		if cfg.Provider != "" && cfg.Provider != "turnstile" && cfg.SiteKey != "" {
			return "", fmt.Errorf("unsupported captcha provider %q", cfg.Provider)
		}
		return "", nil
	}
	solution, err := env.Solve(ctx, solver.Challenge{Kind: solver.KindTurnstile, SiteKey: cfg.SiteKey, PageURL: pageURL, Purpose: purpose})
	if err != nil {
		return "", err
	}
	return solution.Token, nil
}

// Login 实现 provider.Authenticator。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	token, err := p.solveCaptcha(ctx, env, p.baseURL+"/auth/login", env.Site.Name+" 登录")
	if err != nil {
		return provider.SessionInfo{}, err
	}
	var resp struct {
		Token    string `json:"token"`
		Email    string `json:"email"`
		Username string `json:"username"`
	}
	payload := map[string]any{"username": creds.Username, "password": creds.Password, "keep_login": true}
	if err := p.call(ctx, env, http.MethodPost, "/user/login", payload, &resp, token); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && !isCaptchaError(err) && isCredentialError(apiErr) {
			return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, apiErr.message)
		}
		return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
	}
	if resp.Token == "" {
		return provider.SessionInfo{}, errors.New("login: response has no token")
	}
	saveSessionValue(env.Session, jwtCookieName, resp.Token)
	saveSessionValue(env.Session, userCookieName, firstNonEmpty(resp.Email, resp.Username))
	return p.CheckSession(ctx, env)
}

func isCredentialError(apiErr *apiError) bool {
	if apiErr.status == http.StatusTooManyRequests || apiErr.status == http.StatusForbidden || apiErr.status == http.StatusRequestTimeout || apiErr.status >= http.StatusInternalServerError {
		return false
	}
	lower := strings.ToLower(apiErr.message)
	if strings.Contains(lower, "<!doctype") || strings.Contains(lower, "<html") || strings.Contains(lower, "too many") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "频繁") {
		return false
	}
	return apiErr.status >= 400 && apiErr.status < 500
}

type wallet struct {
	Balance      money `json:"balance"`
	CheckoutMin  money `json:"checkout_min"`
	TopupMethods []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	} `json:"topup_methods"`
}

func (p *Provider) wallet(ctx context.Context, env provider.Env) (wallet, error) {
	if sessionValue(env.Session, jwtCookieName) == "" {
		return wallet{}, provider.ErrSessionExpired
	}
	var out wallet
	if err := p.call(ctx, env, http.MethodGet, "/user/wallet", nil, &out, ""); err != nil {
		if isUnauthorized(err) {
			return wallet{}, provider.ErrSessionExpired
		}
		return wallet{}, err
	}
	return out, nil
}

// CheckSession 实现 provider.SessionChecker。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	w, err := p.wallet(ctx, env)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	balance := cny(w.Balance.Raw)
	return provider.SessionInfo{Identity: sessionValue(env.Session, userCookieName), Balance: &balance}, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
