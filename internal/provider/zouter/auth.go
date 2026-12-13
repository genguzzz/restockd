package zouter

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/provider/idcsmart"
	"github.com/genguzzz/restockd/internal/solver"
)

// 控制台是智简魔方业务系统 v10（mf_cloud 模块）套了自研 Nuxt 前端，接口在 /api/console/v1 下：
//   - 登录：POST /login {type:password, account, password(AES，与 idcsmart 前端相同), token, captcha}，返回 data.jwt，
//     之后 Authorization: Bearer <jwt>。/common 的 captcha_client_login=1 时要先过验证码：/captcha 返回
//     Turnstile 插件的 HTML（含 sitekey），token 填 Turnstile 结果、captcha 填前端随机串 "@xxxx"；图形验证码同 idcsmart。
//   - 整站在 Cloudflare 托管质询后面：JSON 请求遇质询时出口层先用浏览器拿 cf_clearance 再重发。

const (
	apiPrefix = "/api/console/v1"
	// jwtCookieName 会话里的合成 Cookie 名：引擎持久化 Cookie 罐，借它保存 JWT。
	jwtCookieName = "zouter_jwt"
)

func sessionJWT(session *fetch.Session) string {
	if session == nil {
		return ""
	}
	return strings.TrimSpace(session.Cookie(jwtCookieName))
}

func saveSessionJWT(session *fetch.Session, jwt string) {
	if session == nil || jwt == "" {
		return
	}
	session.SetCookies([]*http.Cookie{{Name: jwtCookieName, Value: jwt, Path: "/"}})
}

// apiError 接口返回的业务错误（status 非 200）。
type apiError struct {
	httpStatus int
	apiStatus  int
	message    string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("http %d (status %d): %s", e.httpStatus, e.apiStatus, e.message)
}

// call 调 /api/console/v1 JSON 接口；auth 为真时附加 Bearer JWT。
func (p *Provider) call(ctx context.Context, env provider.Env, method, path string, body, out any, auth bool) error {
	header := http.Header{
		"Accept":   {"application/json"},
		"Language": {"zh-cn"},
		"Referer":  {p.baseURL + "/"},
	}
	if method != http.MethodGet {
		header.Set("Origin", p.baseURL)
	}
	if auth {
		jwt := sessionJWT(env.Session)
		if jwt == "" {
			return provider.ErrSessionExpired
		}
		header.Set("Authorization", "Bearer "+jwt)
	}
	req := &fetch.Request{Method: method, URL: p.baseURL + apiPrefix + path, Header: header}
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
		return provider.ErrSessionExpired
	}
	text := strings.TrimSpace(string(resp.Body))
	if strings.HasPrefix(text, "<") {
		match := preRe.FindStringSubmatch(text)
		if match == nil {
			return &apiError{httpStatus: resp.StatusCode, message: "unexpected html: " + htmlutil.Title(resp.Body)}
		}
		text = html.UnescapeString(match[1])
	}
	var envResp envelope
	if err := json.Unmarshal([]byte(text), &envResp); err != nil {
		if resp.StatusCode >= http.StatusBadRequest {
			return &apiError{httpStatus: resp.StatusCode, message: text[:min(len(text), 200)]}
		}
		return fmt.Errorf("zouter %s: decode: %w", path, err)
	}
	if auth && (envResp.Status == http.StatusUnauthorized || envResp.Status == http.StatusMethodNotAllowed) {
		return provider.ErrSessionExpired
	}
	if resp.StatusCode >= http.StatusBadRequest || (envResp.Status != 0 && envResp.Status != http.StatusOK) {
		return &apiError{httpStatus: resp.StatusCode, apiStatus: envResp.Status, message: cmp.Or(envResp.Msg, http.StatusText(resp.StatusCode))}
	}
	if out == nil || len(envResp.Data) == 0 || string(envResp.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(envResp.Data, out); err != nil {
		return fmt.Errorf("zouter %s: decode data: %w", path, err)
	}
	return nil
}

// CheckSession 实现 provider.SessionChecker：GET /account 确认 JWT 有效并读余额（人民币）。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	var resp struct {
		Account struct {
			ID       int             `json:"id"`
			Username string          `json:"username"`
			Email    string          `json:"email"`
			Credit   json.RawMessage `json:"credit"`
		} `json:"account"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/account", nil, &resp, true); err != nil {
		return provider.SessionInfo{}, err
	}
	if resp.Account.ID == 0 && resp.Account.Email == "" {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	info := provider.SessionInfo{Identity: cmp.Or(resp.Account.Email, resp.Account.Username, "ID:"+strconv.Itoa(resp.Account.ID))}
	if balance, ok := rawMoney(resp.Account.Credit); ok {
		info.Balance = &balance
	}
	return info, nil
}

var (
	turnstileKeyRe  = regexp.MustCompile(`['"]sitekey['"]\s*:\s*['"]([^'"]+)['"]`)
	captchaImageRe  = regexp.MustCompile(`data:image/[a-zA-Z0-9+.-]+;base64,([A-Za-z0-9+/=]+)`)
	captchaMessage  = regexp.MustCompile(`(?i)captcha|验证码|人机`)
	loginCaptchaMax = 2
)

// Login 实现 provider.Authenticator。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	password, err := idcsmart.EncryptPassword(creds.Password)
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("encrypt password: %w", err)
	}
	var common struct {
		CaptchaClientLogin string `json:"captcha_client_login"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/common", nil, &common, false); err != nil {
		return provider.SessionInfo{}, fmt.Errorf("load login settings: %w", err)
	}
	needCaptcha := common.CaptchaClientLogin == "1"
	for attempt := 0; ; attempt++ {
		payload := map[string]any{
			"type":              "password",
			"account":           creds.Username,
			"password":          password,
			"phone_code":        "86",
			"remember_password": "1",
			"token":             "",
			"captcha":           "",
		}
		if needCaptcha {
			token, captcha, err := p.solveLoginCaptcha(ctx, env)
			if err != nil {
				return provider.SessionInfo{}, err
			}
			payload["token"], payload["captcha"] = token, captcha
		}
		var resp struct {
			JWT string `json:"jwt"`
		}
		err := p.call(ctx, env, http.MethodPost, "/login", payload, &resp, false)
		if err == nil && resp.JWT != "" {
			saveSessionJWT(env.Session, resp.JWT)
			return p.CheckSession(ctx, env)
		}
		var apiErr *apiError
		if !errors.As(err, &apiErr) {
			if err == nil {
				err = errors.New("response missing jwt")
			}
			return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
		}
		if captchaMessage.MatchString(apiErr.message) && attempt+1 < loginCaptchaMax {
			needCaptcha = true
			continue
		}
		if captchaMessage.MatchString(apiErr.message) {
			return provider.SessionInfo{}, fmt.Errorf("login captcha not accepted: %s", apiErr.message)
		}
		if isLoginCredentialFailure(apiErr) {
			return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, apiErr.message)
		}
		return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
	}
}

func isLoginCredentialFailure(apiErr *apiError) bool {
	if apiErr.httpStatus >= http.StatusInternalServerError || apiErr.httpStatus == http.StatusTooManyRequests || apiErr.httpStatus == http.StatusForbidden {
		return false
	}
	lower := strings.ToLower(apiErr.message)
	if strings.Contains(lower, "unexpected html:") || strings.Contains(lower, "too many") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "频繁") {
		return false
	}
	return apiErr.apiStatus == 400 || apiErr.apiStatus == 401 || apiErr.apiStatus == 422 ||
		(apiErr.httpStatus >= 400 && apiErr.httpStatus < 500)
}

// solveLoginCaptcha 取 /captcha：Turnstile 插件返回 (turnstile token, "@随机串")，图形验证码返回 (captcha token, 识别结果)。
func (p *Provider) solveLoginCaptcha(ctx context.Context, env provider.Env) (token, captcha string, err error) {
	var resp struct {
		HTML    string `json:"html"`
		Captcha string `json:"captcha"`
		Token   string `json:"token"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/captcha", nil, &resp, false); err != nil {
		return "", "", fmt.Errorf("fetch captcha: %w", err)
	}
	purpose := env.Site.Name + " 登录"
	if match := turnstileKeyRe.FindStringSubmatch(resp.HTML); match != nil {
		solution, err := env.Solve(ctx, solver.Challenge{Kind: solver.KindTurnstile, SiteKey: match[1], PageURL: p.baseURL + "/login", Purpose: purpose})
		if err != nil {
			return "", "", err
		}
		random, err := randomString("abcdefghijklmnopqrstuvwxyz0123456789", 11)
		if err != nil {
			return "", "", err
		}
		return solution.Token, "@" + random, nil
	}
	match := captchaImageRe.FindStringSubmatch(cmp.Or(resp.Captcha, resp.HTML))
	if match == nil {
		return "", "", errors.New("zouter: unsupported login captcha (no turnstile sitekey or image)")
	}
	image, err := base64.StdEncoding.DecodeString(match[1])
	if err != nil {
		return "", "", fmt.Errorf("decode captcha image: %w", err)
	}
	solution, err := env.Solve(ctx, solver.Challenge{Kind: solver.KindImage, Image: image, PageURL: p.baseURL + "/login", Purpose: purpose + "图形验证码"})
	if err != nil {
		return "", "", err
	}
	return resp.Token, strings.TrimSpace(solution.Token), nil
}

func randomString(alphabet string, n int) (string, error) {
	out := make([]byte, n)
	for i := range out {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		out[i] = alphabet[k.Int64()]
	}
	return string(out), nil
}

// rawMoney 解析 "19.98" / 19.98 形式的人民币金额。
func rawMoney(raw json.RawMessage) (domain.Money, bool) {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if text == "" || text == "null" {
		return domain.Money{}, false
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return domain.Money{}, false
	}
	return domain.Money{Cents: int64(math.Round(value * 100)), Currency: currency}, true
}
