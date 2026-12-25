package paymenter

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

var (
	_ provider.Authenticator  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
)

const loginCaptchaAttempts = 3

var (
	// scriptSiteKeyPattern Paymenter 的验证码控件由脚本渲染（turnstile.render('#cf-turnstile', {sitekey: '…'})），
	// 页面上没有 data-sitekey。
	scriptSiteKeyPattern = regexp.MustCompile(`sitekey\s*:\s*['"]([^'"]+)['"]`)
	creditsPattern       = regexp.MustCompile(`Credits:\s*([^\s<]+)`)
	captchaErrorPattern  = regexp.MustCompile(`(?i)captcha|turnstile|human`)
)

// htmlPage 一次 GET 得到的已解析页面。
type htmlPage struct {
	resp *fetch.Response
	doc  *goquery.Document
}

func (p *Provider) getPage(ctx context.Context, env provider.Env, path string) (*htmlPage, error) {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + path})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return nil, err
	}
	return &htmlPage{resp: resp, doc: doc}, nil
}

// getAuthed 需要登录的页面：被重定向到登录页即视为会话失效。
func (p *Provider) getAuthed(ctx context.Context, env provider.Env, path string) (*htmlPage, error) {
	loaded, err := p.getPage(ctx, env, path)
	if err != nil {
		return nil, err
	}
	if isLoginURL(loaded.resp.URL) || componentSnapshot(loaded.doc, "auth.login") != "" {
		return nil, provider.ErrSessionExpired
	}
	return loaded, nil
}

func isLoginURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	path := strings.TrimRight(parsed.Path, "/")
	return path == "/login" || strings.HasSuffix(path, "/login")
}

// CheckSession 实现 provider.SessionChecker：/account 的 client.account 组件给出姓名与邮箱，页头「Credits: $x」为余额。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	account, err := p.getAuthed(ctx, env, "/account")
	if err != nil {
		return provider.SessionInfo{}, err
	}
	raw := componentSnapshot(account.doc, "client.account")
	if raw == "" {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	var snap struct {
		Data struct {
			FirstName string `json:"first_name"`
			LastName  string `json:"last_name"`
			Email     string `json:"email"`
		} `json:"data"`
	}
	_ = json.Unmarshal([]byte(raw), &snap)
	info := provider.SessionInfo{Identity: cmp.Or(snap.Data.Email, strings.TrimSpace(snap.Data.FirstName+" "+snap.Data.LastName))}
	if m := creditsPattern.FindSubmatch(account.resp.Body); m != nil {
		if money, ok := parseMoney(string(m[1]), p.currency); ok {
			info.Balance = &money
		}
	}
	return info, nil
}

// Login 实现 provider.Authenticator：/login 是 Livewire 组件 auth.login，邮箱、密码与验证码 token 作为属性更新后调用 submit；
// 成功时组件返回跳转（/dashboard），失败时 memo.errors 带字段错误。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	var lastErr error
	for range loginCaptchaAttempts {
		info, retry, err := p.loginOnce(ctx, env, creds)
		if !retry || ctx.Err() != nil {
			return info, err
		}
		lastErr = err
	}
	return provider.SessionInfo{}, fmt.Errorf("%w (%d attempts)", lastErr, loginCaptchaAttempts)
}

func (p *Provider) loginOnce(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, bool, error) {
	loginPage, err := p.getPage(ctx, env, "/login")
	if err != nil {
		return provider.SessionInfo{}, false, err
	}
	snapshot := componentSnapshot(loginPage.doc, "auth.login")
	if snapshot == "" {
		if !isLoginURL(loginPage.resp.URL) {
			// 已登录时 /login 会跳走。
			info, err := p.CheckSession(ctx, env)
			return info, false, err
		}
		return provider.SessionInfo{}, false, errors.New("paymenter: login component not found")
	}
	updates := map[string]any{"email": creds.Username, "password": creds.Password, "remember": true}
	solvedBy := ""
	if kind, siteKey, ok := loginCaptcha(loginPage.doc, loginPage.resp.Body); ok {
		solution, err := env.Solve(ctx, solver.Challenge{
			Kind:    kind,
			SiteKey: siteKey,
			PageURL: p.baseURL + "/login",
			Purpose: env.Site.Name + " 登录",
		})
		if err != nil {
			return provider.SessionInfo{}, false, err
		}
		updates["captcha"] = solution.Token
		solvedBy = solution.SolvedBy
	}
	lp := p.livewirePageOf(env, loginPage.doc, loginPage.resp.Body, loginPage.resp.URL)
	result, err := lp.update(ctx, snapshot, updates, []livewireCall{{Method: "submit", Params: []any{}}})
	if err != nil {
		return provider.SessionInfo{}, false, fmt.Errorf("login: %w", err)
	}
	if result.redirect == "" || isLoginURL(result.redirect) {
		message := cmp.Or(result.errorText(), "no redirect after submit")
		if captchaErrorPattern.MatchString(message) {
			// 验证码被拒不代表密码错：自动求解的可以重试，人工给的 token 重试也没用。
			return provider.SessionInfo{}, solvedBy != "" && solvedBy != "manual", fmt.Errorf("login captcha not accepted: %s", message)
		}
		lower := strings.ToLower(message)
		if strings.Contains(lower, "too many") || strings.Contains(lower, "throttle") || strings.Contains(lower, "try again") {
			return provider.SessionInfo{}, false, fmt.Errorf("paymenter login rate limited: %s", message)
		}
		return provider.SessionInfo{}, false, fmt.Errorf("%w: %s", provider.ErrLoginFailed, message)
	}
	if strings.Contains(result.redirect, "/2fa") || strings.Contains(result.redirect, "two-factor") {
		return provider.SessionInfo{}, false, fmt.Errorf("%w: two-factor authentication is enabled; disable it or paste cookies", provider.ErrLoginFailed)
	}
	info, err := p.CheckSession(ctx, env)
	if errors.Is(err, provider.ErrSessionExpired) {
		return info, false, fmt.Errorf("%w: site accepted the login but the session is not logged in (redirect %s)", provider.ErrLoginFailed, result.redirect)
	}
	return info, false, err
}

// loginCaptcha 登录页的验证码：先找标准控件（data-sitekey），再找脚本渲染的 Turnstile / hCaptcha / reCAPTCHA。
func loginCaptcha(doc *goquery.Document, body []byte) (solver.Kind, string, bool) {
	if kind, siteKey, ok := htmlutil.DetectCaptcha(doc); ok {
		return kind, siteKey, true
	}
	// Newer versions keep the script inside a wire:effects attribute, so its quotes are HTML-escaped.
	m := scriptSiteKeyPattern.FindStringSubmatch(html.UnescapeString(string(body)))
	if m == nil {
		return "", "", false
	}
	lower := strings.ToLower(string(body))
	switch {
	case strings.Contains(lower, "turnstile"):
		return solver.KindTurnstile, m[1], true
	case strings.Contains(lower, "hcaptcha"):
		return solver.KindHCaptcha, m[1], true
	case strings.Contains(lower, "recaptcha"):
		return solver.KindRecaptchaV2, m[1], true
	}
	return "", "", false
}
