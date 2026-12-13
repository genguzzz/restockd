package idcsmart

import (
	"bytes"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

const (
	// jwtCookieName 会话里的合成 Cookie 名：引擎会自动持久化并回写，避免为 JWT 另开存储通道。
	jwtCookieName = "idcsmart_jwt"
	// aesKey / aesIV 智简魔方 v10 前端登录加密固定参数（login.js encrypt()）。
	aesKey = "idcsmart.finance"
	aesIV  = "9311019310287172"

	loginCaptchaAttempts = 3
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

// EncryptPassword 智简魔方 v10 前端 AES-128-CBC + PKCS7 加密（login.js encrypt()），自研前端的 v10 站点（如 zouter）同样使用。
func EncryptPassword(plain string) (string, error) {
	block, err := aes.NewCipher([]byte(aesKey))
	if err != nil {
		return "", err
	}
	bs := block.BlockSize()
	pad := bs - len(plain)%bs
	padded := append([]byte(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, []byte(aesIV)).CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out), nil
}

// CheckSession 实现 provider.SessionChecker：GET /console/v1/account 确认 JWT 有效并读余额。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	var resp struct {
		Account struct {
			ID       int             `json:"id"`
			Username string          `json:"username"`
			Email    string          `json:"email"`
			Credit   json.RawMessage `json:"credit"`
		} `json:"account"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/console/v1/account", nil, &resp, true); err != nil {
		return provider.SessionInfo{}, err
	}
	if resp.Account.ID == 0 && resp.Account.Email == "" && resp.Account.Username == "" {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	currency := p.ensureCurrency(ctx, env)
	bal := parseRawMoney(resp.Account.Credit, currency)
	return provider.SessionInfo{
		Identity: cmp.Or(resp.Account.Email, resp.Account.Username, fmt.Sprintf("ID:%d", resp.Account.ID)),
		Balance:  &bal,
	}, nil
}

var (
	captchaImgPattern   = regexp.MustCompile(`data:image/[a-zA-Z0-9+.-]+;base64,([A-Za-z0-9+/=]+)`)
	captchaTokenPattern = regexp.MustCompile(`(?i)(?:name=["']token["'][^>]*value=|token\s*[:=]\s*)["']([A-Za-z0-9_-]{8,})["']`)
	captchaMsgPattern   = regexp.MustCompile(`(?i)captcha|验证码|驗證碼|图形验证|圖形驗證`)
	credFailPattern     = regexp.MustCompile(`(?i)password|密码|密碼|账号不存在|帳號不存在|用户名|用戶名|not exist|incorrect|invalid credentials|account does not exist`)
)

// Login 实现 provider.Authenticator：POST /console/v1/login，需要图形验证码时交 env.Solve(KindImage)。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	encPass, err := EncryptPassword(creds.Password)
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("encrypt password: %w", err)
	}
	captchaCode, captchaToken := "", ""
	for attempt := range loginCaptchaAttempts {
		payload := map[string]any{
			"type":              "password",
			"account":           creds.Username,
			"phone_code":        "86",
			"code":              "",
			"password":          encPass,
			"remember_password": "1",
			"captcha":           captchaCode,
			"token":             captchaToken,
		}
		var loginResp struct {
			JWT string `json:"jwt"`
		}
		err := p.call(ctx, env, http.MethodPost, "/console/v1/login", payload, &loginResp, false)
		if err == nil && loginResp.JWT != "" {
			saveSessionJWT(env.Session, loginResp.JWT)
			return p.CheckSession(ctx, env)
		}
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			explicitCredErr := credFailPattern.MatchString(apiErr.message) && !captchaMsgPattern.MatchString(apiErr.message)
			needCaptcha := captchaMsgPattern.MatchString(apiErr.message)
			if !explicitCredErr && len(apiErr.data) > 0 {
				var extra struct {
					Captcha int `json:"captcha"`
				}
				if json.Unmarshal(apiErr.data, &extra) == nil && extra.Captcha == 1 {
					needCaptcha = true
				}
			}
			if needCaptcha && attempt+1 < loginCaptchaAttempts {
				code, tok, solveErr := p.solveImageCaptcha(ctx, env)
				if solveErr != nil {
					return provider.SessionInfo{}, solveErr
				}
				captchaCode, captchaToken = code, tok
				continue
			}
			if needCaptcha {
				return provider.SessionInfo{}, fmt.Errorf("login captcha not accepted: %s", apiErr.message)
			}
			if isLoginCredentialError(apiErr) {
				return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, apiErr.message)
			}
			return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
		}
		if err != nil {
			return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
		}
		return provider.SessionInfo{}, errors.New("idcsmart: login response missing jwt")
	}
	return provider.SessionInfo{}, errors.New("login: exhausted captcha attempts")
}

func isLoginCredentialError(apiErr *apiError) bool {
	if apiErr.httpStatus >= http.StatusInternalServerError || apiErr.httpStatus == http.StatusTooManyRequests || apiErr.httpStatus == http.StatusForbidden {
		return false
	}
	lower := strings.ToLower(apiErr.message)
	if strings.Contains(lower, "<!doctype") || strings.Contains(lower, "<html") || strings.Contains(lower, "too many") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "频繁") {
		return false
	}
	return apiErr.apiStatus == 400 || apiErr.apiStatus == 401 || apiErr.apiStatus == 422 ||
		(apiErr.httpStatus >= 400 && apiErr.httpStatus < 500)
}

func (p *Provider) solveImageCaptcha(ctx context.Context, env provider.Env) (code, token string, err error) {
	var resp struct {
		HTML    string `json:"html"`
		Captcha string `json:"captcha"`
		Token   string `json:"token"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/console/v1/captcha", nil, &resp, false); err != nil {
		return "", "", fmt.Errorf("fetch captcha: %w", err)
	}
	token = resp.Token
	b64 := ""
	if m := captchaImgPattern.FindStringSubmatch(cmp.Or(resp.Captcha, resp.HTML)); m != nil {
		b64 = m[1]
	}
	if token == "" {
		if m := captchaTokenPattern.FindStringSubmatch(resp.HTML); m != nil {
			token = m[1]
		}
	}
	if b64 == "" {
		return "", "", errors.New("idcsmart: captcha image not found in /console/v1/captcha response")
	}
	imgBytes, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", "", fmt.Errorf("decode captcha image: %w", err)
	}
	solution, err := env.Solve(ctx, solver.Challenge{
		Kind:    solver.KindImage,
		Image:   imgBytes,
		PageURL: p.baseURL + "/login.htm",
		Purpose: env.Site.Name + " 登录图形验证码",
	})
	if err != nil {
		return "", "", err
	}
	code = strings.TrimSpace(solution.Token)
	if code == "" {
		return "", "", errors.New("idcsmart: empty captcha solution")
	}
	return code, token, nil
}
