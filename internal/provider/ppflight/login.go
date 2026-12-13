package ppflight

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

var (
	_ provider.Authenticator  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
)

const (
	loginPath     = "/dashboard/login?locale=en_US"
	altchaPath    = "/dashboard/security/altcha/challenge/login"
	dashboardPath = "/dashboard/?locale=en_US"
	walletPath    = "/dashboard/wallet?locale=en_US"
)

// Login 实现 provider.Authenticator：与登录页一致 POST /dashboard/login {_token,email,password,remember,altcha}。
// 登录页带 ALTCHA（PBKDF2 工作量证明），本地求解，不需要外部 Solver。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	resp, err := p.get(ctx, env, loginPath)
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("login page: %w", err)
	}
	if !isLoginURL(resp.URL) {
		return p.CheckSession(ctx, env) // 已登录：登录页被重定向回控制台
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	form := loginForm(doc)
	if form == nil {
		return provider.SessionInfo{}, fmt.Errorf("login form not found (title %q)", htmlutil.Title(resp.Body))
	}
	values := htmlutil.FormValues(form)
	values.Set("email", creds.Username)
	values.Set("password", creds.Password)
	values.Set("remember", "1")
	if widget := form.Find("altcha-widget").First(); widget.Length() > 0 {
		payload, err := p.altcha(ctx, env, cmp.Or(widget.AttrOr("challenge", ""), altchaPath))
		if err != nil {
			return provider.SessionInfo{}, err
		}
		values.Set(cmp.Or(widget.AttrOr("name", ""), "altcha"), payload)
	}
	action := htmlutil.Resolve(p.baseURL+loginPath, cmp.Or(form.AttrOr("action", ""), "/dashboard/login"))
	resp, err = env.Client.Do(ctx, env.Session, &fetch.Request{
		Method: http.MethodPost,
		URL:    action,
		Form:   values,
	})
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("login submit: %w", err)
	}
	if err := loginOutcome(resp); err != nil {
		return provider.SessionInfo{}, err
	}
	return p.CheckSession(ctx, env)
}

// loginForm 找带 email + password 的表单（页面上还有切换语言的表单）。
func loginForm(doc *goquery.Document) *goquery.Selection {
	var found *goquery.Selection
	doc.Find("form").EachWithBreak(func(_ int, form *goquery.Selection) bool {
		if form.Find(`input[name="email"]`).Length() > 0 && form.Find(`input[name="password"]`).Length() > 0 {
			found = form
			return false
		}
		return true
	})
	return found
}

// loginOutcome 成功时 302 到 /dashboard；失败时回到登录页并显示错误。
// 两步验证等中间页也算失败（无法自动完成），把页面标题带出来。
func loginOutcome(resp *fetch.Response) error {
	switch resp.StatusCode {
	case 419:
		return fmt.Errorf("login: csrf token expired (http 419)")
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("login http %d: %s", resp.StatusCode, pageMessage(resp.Body))
	}
	if isLoginURL(resp.URL) {
		message := pageMessage(resp.Body)
		lower := strings.ToLower(message)
		if message == "" || strings.Contains(lower, "altcha") || strings.Contains(lower, "captcha") || strings.Contains(lower, "verification") || strings.Contains(lower, "too many") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "csrf") || strings.Contains(lower, "try again") {
			return fmt.Errorf("login transient error: %s", cmp.Or(message, "still on login page"))
		}
		return fmt.Errorf("%w: %s", provider.ErrLoginFailed, message)
	}
	path := pathOf(resp.URL)
	if !strings.HasPrefix(path, "/dashboard") || strings.Contains(path, "two-factor") || strings.Contains(path, "verify") {
		return fmt.Errorf("%w: login landed on %s (%q)", provider.ErrLoginFailed, path, htmlutil.Title(resp.Body))
	}
	return nil
}

// CheckSession 控制台页带出账户名，账户余额页带出余额（USD）。被重定向到登录页即会话失效。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	resp, err := p.get(ctx, env, dashboardPath)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if isLoginURL(resp.URL) {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	info := provider.SessionInfo{Identity: dashboardIdentity(resp.Body)}
	if wResp, err := p.get(ctx, env, walletPath); err == nil && !isLoginURL(wResp.URL) {
		if balance, ok := walletBalance(wResp.Body); ok {
			info.Balance = &balance
		}
	}
	if info.Identity == "" && info.Balance == nil {
		doc, err := htmlutil.Parse(resp.Body)
		if err != nil || doc.Find(`a[href*="logout"], form[action*="logout"]`).Length() == 0 {
			return provider.SessionInfo{}, provider.ErrSessionExpired
		}
		info.Identity = "logged in"
	}
	return info, nil
}

// dashboardIdentity 控制台页 script[data-a2-hydration] 里的 account.name。
func dashboardIdentity(body []byte) string {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return ""
	}
	name := ""
	doc.Find("script[data-a2-hydration]").EachWithBreak(func(_ int, script *goquery.Selection) bool {
		var data struct {
			Account struct {
				Name  string `json:"name"`
				Email string `json:"email"`
			} `json:"account"`
		}
		if json.Unmarshal([]byte(script.Text()), &data) == nil {
			name = cmp.Or(data.Account.Email, data.Account.Name)
		}
		return name == ""
	})
	return strings.TrimSpace(name)
}

// walletBalance 账户余额页 <div class="wallet-total"><small>USD</small> 0.00</div>。
func walletBalance(body []byte) (domain.Money, bool) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return domain.Money{}, false
	}
	text := htmlutil.CleanText(doc.Find(".wallet-total").First().Text())
	if text == "" {
		return domain.Money{}, false
	}
	money, ok := htmlutil.ParseMoney(text, defaultCurrency)
	if !ok {
		return domain.Money{}, false
	}
	return money, true
}

// altcha 取挑战并本地求解。
func (p *Provider) altcha(ctx context.Context, env provider.Env, challengeURL string) (string, error) {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{
		Method: http.MethodGet,
		URL:    htmlutil.Resolve(p.baseURL+"/", challengeURL),
		Header: http.Header{"Accept": {"application/json"}},
	})
	if err != nil {
		return "", fmt.Errorf("altcha challenge: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("altcha challenge: %w", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL})
	}
	return solveAltcha(ctx, resp.Body)
}

func (p *Provider) get(ctx context.Context, env provider.Env, path string) (*fetch.Response, error) {
	target := htmlutil.Resolve(p.baseURL+"/", path)
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: target})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: target}
	}
	if resp.URL == "" {
		resp.URL = target
	}
	return resp, nil
}

func isLoginURL(raw string) bool {
	return strings.HasPrefix(pathOf(raw), "/dashboard/login") || pathOf(raw) == "/login"
}

func pathOf(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return parsed.Path
}

// pageMessage 页面上的错误 / 提示文字（Laravel 校验错误、闪存消息）。
func pageMessage(body []byte) string {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return ""
	}
	var messages []string
	seen := map[string]bool{}
	doc.Find(`[role="alert"], .alert, .candidate-alert, .form-error, .field-error, .invalid-feedback, .error, .errors li, .notice-error`).Each(func(_ int, el *goquery.Selection) {
		text := htmlutil.CleanText(el.Text())
		if text != "" && !seen[text] && len(text) < 400 {
			seen[text] = true
			messages = append(messages, text)
		}
	})
	return strings.Join(messages, "; ")
}
