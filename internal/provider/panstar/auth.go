package panstar

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

// tokenCookieName 会话里的合成 Cookie 名：前端把 accessToken 存在 localStorage，这里借 Cookie 罐持久化。
const tokenCookieName = "panstar_access_token"

func sessionToken(session *fetch.Session) string {
	if session == nil {
		return ""
	}
	return strings.TrimSpace(session.Cookie(tokenCookieName))
}

func saveSessionToken(session *fetch.Session, token string) {
	if session == nil || token == "" {
		return
	}
	session.SetCookies([]*http.Cookie{{Name: tokenCookieName, Value: token, Path: "/"}})
}

// Login 实现 provider.Authenticator：POST /auth/login 换取 Bearer accessToken（约 24 小时有效）。
// 站点 turnstile-config 中 userLogin=false，密码登录不需要人机验证；开了两步验证（TOTP）的账号不支持。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	var resp struct {
		AccessToken  string `json:"accessToken"`
		MFASatisfied *bool  `json:"mfaSatisfied"`
		MFARequired  bool   `json:"mfaRequired"`
		TOTPRequired bool   `json:"totpRequired"`
	}
	body := map[string]any{"username": creds.Username, "password": creds.Password, "rememberLogin": true}
	if err := p.call(ctx, env, http.MethodPost, "/auth/login", body, &resp, false, http.Header{"Referer": {p.baseURL + "/login"}}); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && isLoginCredentialFailure(apiErr) {
			return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, apiErr.msg)
		}
		return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
	}
	if resp.MFARequired || resp.TOTPRequired {
		return provider.SessionInfo{}, fmt.Errorf("%w: account requires two-factor (TOTP) login, not supported", provider.ErrLoginFailed)
	}
	if resp.AccessToken == "" {
		return provider.SessionInfo{}, errors.New("panstar: login response missing accessToken")
	}
	saveSessionToken(env.Session, resp.AccessToken)
	return p.CheckSession(ctx, env)
}

func isLoginCredentialFailure(apiErr *apiError) bool {
	if apiErr.httpStatus >= http.StatusInternalServerError || apiErr.code == 500 || apiErr.httpStatus == http.StatusTooManyRequests || apiErr.httpStatus == http.StatusForbidden || apiErr.httpStatus == http.StatusRequestTimeout {
		return false
	}
	lower := strings.ToLower(apiErr.key + " " + apiErr.msg)
	if strings.Contains(lower, "<!doctype") || strings.Contains(lower, "<html") || strings.Contains(lower, "turnstile") || strings.Contains(lower, "captcha") || strings.Contains(lower, "rate") || strings.Contains(lower, "too many") || strings.Contains(lower, "频繁") {
		return false
	}
	return apiErr.httpStatus < http.StatusInternalServerError
}

// CheckSession 实现 provider.SessionChecker：GET /user/current 确认 token 有效。
// 余额字段单位未公开（新账号为 0），不回报余额以免误导。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	var user struct {
		ID       int    `json:"id"`
		Username string `json:"username"`
		Email    string `json:"email"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/user/current", nil, &user, true, nil); err != nil {
		return provider.SessionInfo{}, err
	}
	if user.ID == 0 && user.Email == "" {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	return provider.SessionInfo{Identity: cmp.Or(user.Email, user.Username, "ID:"+strconv.Itoa(user.ID))}, nil
}
