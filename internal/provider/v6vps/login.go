package v6vps

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

// 登录：GET /login 拿隐藏域 csrf（与预会话 Cookie v6b_pc 相同）和 Turnstile sitekey；
// POST /login（表单 csrf、email、password、remember=1、cf-turnstile-response，校验 Origin）。
// 成功 303 到 /my 并设 v6b_sid；失败回到登录页，.err-box 写原因（「人机验证未通过」「邮箱或密码错误」等）。

var (
	_ provider.Authenticator  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
)

// Login 实现 provider.Authenticator。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	loginURL := p.baseURL + "/login"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: loginURL})
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("login page: %w", err)
	}
	if !isLoginURL(resp.URL) && resp.StatusCode == http.StatusOK {
		return p.CheckSession(ctx, env) // 已登录（被重定向离开登录页）
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	form := doc.Find(`form[action="/login"]`).First()
	if form.Length() == 0 {
		return provider.SessionInfo{}, fmt.Errorf("login form not found (http %d)", resp.StatusCode)
	}
	values := htmlutil.FormValues(form)
	values.Set("email", creds.Username)
	values.Set("password", creds.Password)
	values.Set("remember", "1")
	if kind, siteKey, ok := htmlutil.DetectCaptcha(doc); ok {
		solution, err := env.Solve(ctx, solver.Challenge{Kind: kind, SiteKey: siteKey, PageURL: loginURL, Purpose: env.Site.Name + " 登录"})
		if err != nil {
			return provider.SessionInfo{}, err
		}
		values.Set(htmlutil.CaptchaField(kind), solution.Token)
	}
	header := http.Header{"Origin": {p.baseURL}, "Referer": {loginURL}}
	resp, err = env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: loginURL, Form: values, Header: header})
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
	}
	if isLoginURL(resp.URL) || resp.StatusCode >= http.StatusBadRequest {
		return provider.SessionInfo{}, loginError(resp)
	}
	return parseHome(resp.Body)
}

// transientLoginFailure 验证码、CSRF 或限流不是账号密码问题，不能触发 ErrLoginFailed（否则引擎会停用自动登录）。
var transientLoginFailure = []string{"人机验证", "captcha", "verification", "turnstile", "csrf", "token", "too many", "rate limit", "频繁", "稍后"}

func loginError(resp *fetch.Response) error {
	if resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		return &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return fmt.Errorf("login http %d", resp.StatusCode)
	}
	message := errorText(doc)
	if message == "" {
		return fmt.Errorf("login http %d: still on login page", resp.StatusCode)
	}
	lower := strings.ToLower(message)
	for _, word := range transientLoginFailure {
		if strings.Contains(lower, word) {
			return fmt.Errorf("login transient error: %s", message)
		}
	}
	return fmt.Errorf("%w: %s", provider.ErrLoginFailed, message)
}

// CheckSession 实现 provider.SessionChecker：GET /my，未登录会被 303 到 /login。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	homeURL := p.baseURL + "/my"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: homeURL})
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if isLoginURL(resp.URL) {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	if resp.StatusCode != http.StatusOK {
		return provider.SessionInfo{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: homeURL}
	}
	return parseHome(resp.Body)
}

// parseHome 控制台首页：顶栏 .top-u .em 是邮箱（经 Cloudflare 混淆），统计卡片「账户余额 / Account credit」是余额。
func parseHome(body []byte) (provider.SessionInfo, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	info := provider.SessionInfo{Identity: htmlutil.TextWithCFEmail(doc.Find(".top-u .em").First())}
	doc.Find(".stat").EachWithBreak(func(_ int, stat *goquery.Selection) bool {
		label := strings.ToLower(stat.Find(".stat-l").Text())
		if !strings.Contains(label, "余额") && !strings.Contains(label, "credit") && !strings.Contains(label, "balance") {
			return true
		}
		if money, ok := htmlutil.ParseMoney(htmlutil.CleanText(stat.Find(".stat-n").Text()), "USD"); ok {
			info.Balance = &money
		}
		return false
	})
	if info.Identity == "" {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	return info, nil
}

func errorText(doc *goquery.Document) string {
	return htmlutil.CleanText(doc.Find(".err-box, .alert").Not(".notice").First().Text())
}

func isLoginURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Path == "/login"
}
