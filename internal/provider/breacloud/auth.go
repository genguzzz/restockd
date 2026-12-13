package breacloud

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

// 登录态：站点下发 access_token（约 15 分钟）+ refresh_token（Bearer 头，不走 Cookie）。
// 两者存成会话里的合成 Cookie，引擎随账号会话一起持久化；access 过期时用 refresh 换新，不用重新输密码。
const (
	accessCookie  = "breacloud_access"
	refreshCookie = "breacloud_refresh"
)

// apiError 站点 {code, message} 错误。
type apiError struct {
	status  int
	code    string
	message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("http %d %s: %s", e.status, e.code, e.message)
}

// call 调用 /api/v1 接口并解出 data。auth 为 true 时带 Bearer，401 先用 refresh_token 换新再重试一次。
func (p *Provider) call(ctx context.Context, env provider.Env, method, path string, body, out any, auth bool) error {
	err := p.callOnce(ctx, env, method, path, body, out, auth)
	if !auth || !errors.Is(err, provider.ErrSessionExpired) {
		return err
	}
	if err := p.refresh(ctx, env); err != nil {
		return err
	}
	return p.callOnce(ctx, env, method, path, body, out, auth)
}

func (p *Provider) callOnce(ctx context.Context, env provider.Env, method, path string, body, out any, auth bool) error {
	header := http.Header{
		"Accept":          {"application/json"},
		"Accept-Language": {"zh-CN"},
		"Origin":          {p.baseURL},
		"Referer":         {p.baseURL + "/"},
	}
	if auth {
		token := sessionValue(env.Session, accessCookie)
		if token == "" {
			return provider.ErrSessionExpired
		}
		header.Set("Authorization", "Bearer "+token)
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
	if resp.StatusCode == http.StatusUnauthorized && auth {
		var payload struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(resp.Body, &payload)
		return fmt.Errorf("%w: %s", provider.ErrSessionExpired, cmp.Or(payload.Message, payload.Code, "unauthorized"))
	}
	var payload struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resp.Body, &payload); err != nil {
		if resp.StatusCode >= http.StatusBadRequest {
			return &apiError{status: resp.StatusCode, message: strings.TrimSpace(string(resp.Body[:min(len(resp.Body), 200)]))}
		}
		return fmt.Errorf("decode %s: %w", path, err)
	}
	if resp.StatusCode >= http.StatusBadRequest || (payload.Code != "" && !strings.EqualFold(payload.Code, "OK")) {
		return &apiError{status: resp.StatusCode, code: payload.Code, message: cmp.Or(payload.Message, http.StatusText(resp.StatusCode))}
	}
	if out == nil || len(payload.Data) == 0 || string(payload.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(payload.Data, out); err != nil {
		return fmt.Errorf("decode %s data: %w", path, err)
	}
	return nil
}

func sessionValue(session *fetch.Session, name string) string {
	if session == nil {
		return ""
	}
	return strings.TrimSpace(session.Cookie(name))
}

type rawToken struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

func saveTokens(session *fetch.Session, token rawToken) {
	if session == nil || token.AccessToken == "" {
		return
	}
	cookies := []*http.Cookie{{Name: accessCookie, Value: token.AccessToken, Path: "/"}}
	if token.RefreshToken != "" {
		cookies = append(cookies, &http.Cookie{Name: refreshCookie, Value: token.RefreshToken, Path: "/"})
	}
	session.SetCookies(cookies)
}

// refresh POST /auth/refresh {refresh_token} → data.token；refresh_token 也失效时返回 ErrSessionExpired（引擎会用托管密码重新登录）。
func (p *Provider) refresh(ctx context.Context, env provider.Env) error {
	refreshToken := sessionValue(env.Session, refreshCookie)
	if refreshToken == "" {
		return provider.ErrSessionExpired
	}
	var resp struct {
		Token rawToken `json:"token"`
	}
	if err := p.callOnce(ctx, env, http.MethodPost, "/auth/refresh", map[string]string{"refresh_token": refreshToken}, &resp, false); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.status < http.StatusInternalServerError {
			return fmt.Errorf("%w: refresh: %s", provider.ErrSessionExpired, apiErr.message)
		}
		return fmt.Errorf("refresh: %w", err)
	}
	if resp.Token.AccessToken == "" {
		return fmt.Errorf("%w: refresh returned no token", provider.ErrSessionExpired)
	}
	if resp.Token.RefreshToken == "" {
		resp.Token.RefreshToken = refreshToken
	}
	saveTokens(env.Session, resp.Token)
	return nil
}

type rawClient struct {
	ID       int    `json:"id"`
	Email    string `json:"email"`
	Status   string `json:"status"`
	Currency string `json:"currency"`
	Balance  int64  `json:"balance"`
}

func (p *Provider) sessionInfo(client rawClient) provider.SessionInfo {
	currency := strings.ToUpper(cmp.Or(client.Currency, p.currency))
	balance := domain.Money{Cents: (client.Balance + microPerCent/2) / microPerCent, Currency: currency}
	return provider.SessionInfo{Identity: cmp.Or(client.Email, fmt.Sprintf("ID:%d", client.ID)), Balance: &balance}
}

// CheckSession 实现 provider.SessionChecker：GET /me（access 过期时先自动 refresh）。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	var resp struct {
		Client rawClient `json:"client"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/me", nil, &resp, true); err != nil {
		return provider.SessionInfo{}, err
	}
	if resp.Client.ID == 0 && resp.Client.Email == "" {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	return p.sessionInfo(resp.Client), nil
}

// Login 实现 provider.Authenticator：POST /auth/login {email, password(enc1), remember}。
// 站点开关 captcha_login 目前为关，登录不需要验证码；开了 2FA 的账号不支持自动登录。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	password, err := p.encrypt(ctx, env, creds.Password)
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("encrypt password: %w", err)
	}
	var resp struct {
		Client      rawClient `json:"client"`
		Token       rawToken  `json:"token"`
		TOTPRequire bool      `json:"totp_required"`
	}
	body := map[string]any{"email": creds.Username, "password": password, "remember": true}
	if err := p.callOnce(ctx, env, http.MethodPost, "/auth/login", body, &resp, false); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && isCredentialFailure(apiErr) {
			return provider.SessionInfo{}, fmt.Errorf("%w: %s %s", provider.ErrLoginFailed, apiErr.code, apiErr.message)
		}
		return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
	}
	if resp.Token.AccessToken == "" {
		if resp.TOTPRequire {
			return provider.SessionInfo{}, fmt.Errorf("%w: account has 2FA enabled", provider.ErrLoginFailed)
		}
		return provider.SessionInfo{}, errors.New("breacloud: login response has no token")
	}
	saveTokens(env.Session, resp.Token)
	if resp.Client.ID != 0 || resp.Client.Email != "" {
		return p.sessionInfo(resp.Client), nil
	}
	return p.CheckSession(ctx, env)
}

func isCredentialFailure(apiErr *apiError) bool {
	if apiErr.status == http.StatusTooManyRequests || apiErr.status == http.StatusForbidden || apiErr.status == http.StatusRequestTimeout || apiErr.status >= http.StatusInternalServerError {
		return false
	}
	lower := strings.ToLower(apiErr.code + " " + apiErr.message)
	if strings.Contains(lower, "<!doctype") || strings.Contains(lower, "<html") || strings.Contains(lower, "captcha") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many") {
		return false
	}
	return (apiErr.status >= 400 && apiErr.status < 500) || (apiErr.status == http.StatusOK && apiErr.code != "")
}

// encrypt 前端 enc1 加密（登录密码与下单 root 密码都用）：GET /auth/pubkey 取 RSA 公钥，
// RSA-OAEP-SHA256 加密 JSON {t: 站点时间秒, p: 明文, n: 16 字节随机 hex}，结果为 "enc1:{key_id}:{base64}"。
func (p *Provider) encrypt(ctx context.Context, env provider.Env, plain string) (string, error) {
	if plain == "" || strings.HasPrefix(plain, "enc1:") {
		return plain, nil
	}
	var key struct {
		KeyID     string `json:"key_id"`
		PublicKey string `json:"public_key"`
	}
	if err := p.callOnce(ctx, env, http.MethodGet, "/auth/pubkey", nil, &key, false); err != nil {
		return "", fmt.Errorf("pubkey: %w", err)
	}
	der, err := base64.StdEncoding.DecodeString(key.PublicKey)
	if err != nil {
		return "", fmt.Errorf("pubkey: %w", err)
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return "", fmt.Errorf("pubkey: %w", err)
	}
	pub, ok := parsed.(*rsa.PublicKey)
	if !ok || key.KeyID == "" {
		return "", errors.New("pubkey: not an RSA key")
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	message, _ := json.Marshal(map[string]any{"t": time.Now().Unix(), "p": plain, "n": hex.EncodeToString(nonce)})
	cipherText, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, message, nil)
	if err != nil {
		return "", err
	}
	return "enc1:" + key.KeyID + ":" + base64.StdEncoding.EncodeToString(cipherText), nil
}
