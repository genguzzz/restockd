package hostbill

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

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

// 登录（2019 主题，Cloudnium 实测）：
//
//   - GET /?cmd=login：表单字段 username（邮箱）、password、隐藏的 action=login 与 security_token。
//   - 平时没有验证码；HostBill 在多次失败后给表单加原生图片验证码（img[src*="action=captcha"]），
//     装了 hCaptcha 插件的站点由页面脚本把它换成 hCaptcha（sitekey 写在脚本里），提交字段为 h-captcha-response。
//   - 成功 302 到 /login/ → /root/；失败留在登录页，错误写在脚本 `var errors = [...]` 里（PNotify 弹窗）。
//   - 已登录页面带「?action=logout&security_token=…」退出链接，顶栏 .navbar-menu-user 为客户名、.navbar-menu-balance 为余额。

var (
	_ provider.Authenticator  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
)

const loginCaptchaAttempts = 3

var (
	captchaErrorPattern = regexp.MustCompile(`(?i)captcha|verification code|验证码`)
	// turnstileKeyPattern: a plugin swaps the image captcha for Turnstile in reCAPTCHA-compatible mode (ZgoCloud).
	turnstileKeyPattern = regexp.MustCompile(`"sitekey"\s*:\s*"(0x4[\w-]+)"`)
	hcaptchaKeyPattern  = regexp.MustCompile(`sitekey\s*:\s*['"]([0-9a-f-]{20,})['"]`)
	pageErrorsPattern   = regexp.MustCompile(`var\s+errors\s*=\s*(\[.*?\]);`)
)

type captchaRejection struct {
	solvedBy string
	message  string
}

func (e *captchaRejection) Error() string {
	return fmt.Sprintf("login captcha not accepted (solved by %s): %s", cmp.Or(e.solvedBy, "none"), e.message)
}

func (e *captchaRejection) retryable() bool { return e.solvedBy != "" && e.solvedBy != "manual" }

// page 一次请求的结果；base 为页面 <base href>（HostBill 主题都有），相对链接以它为准。
type page struct {
	resp *fetch.Response
	doc  *goquery.Document
}

func (pg *page) url() string { return pg.resp.URL }

func (pg *page) base() string {
	if href := strings.TrimSpace(pg.doc.Find("base[href]").First().AttrOr("href", "")); href != "" {
		return htmlutil.Resolve(pg.resp.URL, href)
	}
	return pg.resp.URL
}

func (p *Provider) do(ctx context.Context, env provider.Env, req *fetch.Request) (*page, error) {
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: cmp.Or(resp.URL, req.URL)}
	}
	if resp.URL == "" {
		resp.URL = req.URL
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return nil, err
	}
	if title := strings.ToLower(htmlutil.Title(resp.Body)); strings.Contains(title, "maintenance") {
		return nil, fmt.Errorf("%w: %s", provider.ErrSiteMaintenance, htmlutil.Title(resp.Body))
	}
	return &page{resp: resp, doc: doc}, nil
}

func (p *Provider) get(ctx context.Context, env provider.Env, path string) (*page, error) {
	return p.do(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.pageURL(path)})
}

// pageURL resolves "?cmd=…" and "clientarea/…"; sites without rewritten URLs keep the path behind index.php?.
func (p *Provider) pageURL(path string) string {
	if strings.HasPrefix(path, "?") || strings.Contains(path, "://") {
		return htmlutil.Resolve(p.baseURL+"/", path)
	}
	return p.siteURL("/" + strings.TrimPrefix(path, "/"))
}

func (p *Provider) post(ctx context.Context, env provider.Env, target, referer string, values url.Values) (*page, error) {
	return p.do(ctx, env, &fetch.Request{Method: http.MethodPost, URL: target, Form: values, Header: http.Header{"Referer": {referer}}})
}

// loggedIn 页面带退出链接。
func loggedIn(doc *goquery.Document) bool {
	return doc.Find(`a[href*="action=logout"]`).Length() > 0
}

// pageErrors 整页里脚本 `var errors = [...]` 的错误提示（HostBill 用 PNotify 弹出）。
func pageErrors(body []byte) []string {
	m := pageErrorsPattern.FindSubmatch(body)
	if m == nil {
		return nil
	}
	var out []string
	if err := json.Unmarshal(m[1], &out); err != nil {
		return nil
	}
	for i, item := range out {
		out[i] = htmlutil.CleanText(item)
	}
	return out
}

// CheckSession 实现 provider.SessionChecker：客户区带退出链接即已登录，顺带读客户名与余额。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	pg, err := p.get(ctx, env, "clientarea/")
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if !loggedIn(pg.doc) || findLoginForm(pg.doc) != nil && strings.Contains(pg.url(), "login") {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	return sessionInfo(pg.doc, p.currency), nil
}

func sessionInfo(doc *goquery.Document, currency string) provider.SessionInfo {
	info := provider.SessionInfo{Identity: htmlutil.CleanText(doc.Find(".navbar-menu-user b").First().Text())}
	if text := htmlutil.CleanText(doc.Find(".navbar-menu-balance .text-success, .navbar-menu-balance .text-danger").First().Text()); text != "" {
		if money, ok := htmlutil.ParseMoney(text, currency); ok {
			info.Balance = &money
		}
	}
	return info
}

// Login 实现 provider.Authenticator。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	var lastErr error
	for range loginCaptchaAttempts {
		info, err := p.loginOnce(ctx, env, creds)
		var rejected *captchaRejection
		if !errors.As(err, &rejected) || !rejected.retryable() || ctx.Err() != nil {
			return info, err
		}
		lastErr = err
	}
	return provider.SessionInfo{}, fmt.Errorf("%w (%d attempts)", lastErr, loginCaptchaAttempts)
}

func (p *Provider) loginOnce(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	loginPage, err := p.get(ctx, env, "?cmd=login")
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if loggedIn(loginPage.doc) {
		return p.CheckSession(ctx, env)
	}
	form := findLoginForm(loginPage.doc)
	if form == nil {
		return provider.SessionInfo{}, fmt.Errorf("hostbill: login form not found (%s, title %q)", loginPage.url(), htmlutil.Title(loginPage.resp.Body))
	}
	values := htmlutil.FormValues(form)
	values.Set("username", creds.Username)
	values.Set("password", creds.Password)
	values.Set("action", cmp.Or(values.Get("action"), "login"))
	if values.Get("security_token") == "" {
		values.Set("security_token", securityToken(loginPage.doc))
	}
	solvedBy := ""
	if kind, siteKey, found := loginCaptcha(loginPage.doc, form, loginPage.resp.Body); found {
		challenge := solver.Challenge{Kind: kind, SiteKey: siteKey, PageURL: loginPage.url(), Purpose: env.Site.Name + " 登录"}
		field := htmlutil.CaptchaField(kind)
		if kind == solver.KindImage {
			// 没装 hCaptcha 插件：原生图片验证码，图片与提交表单必须同一会话。
			img, err := p.do(ctx, env, &fetch.Request{Method: http.MethodGet, URL: htmlutil.Resolve(loginPage.base(), form.Find(`img[src*="action=captcha"]`).First().AttrOr("src", "?cmd=root&action=captcha"))})
			if err != nil {
				return provider.SessionInfo{}, fmt.Errorf("login captcha image: %w", err)
			}
			challenge.Image = img.resp.Body
			field = cmp.Or(form.Find(`input[name="captcha"], input[name*="captcha"]`).First().AttrOr("name", ""), "captcha")
		}
		solution, err := env.Solve(ctx, challenge)
		if err != nil {
			return provider.SessionInfo{}, err
		}
		if solution.Token == "" && len(solution.Cookies) > 0 {
			return p.CheckSession(ctx, env)
		}
		values.Set(field, solution.Token)
		if kind == solver.KindTurnstile {
			values.Set(htmlutil.CaptchaField(solver.KindRecaptchaV2), solution.Token)
			values.Del("captcha")
		}
		solvedBy = solution.SolvedBy
	}
	// 表单 action 为空（提交回 ?cmd=login）；侧栏另一个登录表单的 action 是 login/default，同样可用，统一走 ?cmd=login。
	target := htmlutil.Resolve(loginPage.base(), cmp.Or(strings.TrimSpace(form.AttrOr("action", "")), "?cmd=login"))
	submitted, err := p.post(ctx, env, target, loginPage.url(), values)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if loggedIn(submitted.doc) {
		return sessionInfo(submitted.doc, p.currency), nil
	}
	message := cmp.Or(strings.Join(pageErrors(submitted.resp.Body), "; "), "still on login page")
	if captchaErrorPattern.MatchString(message) {
		// 首次未显示验证码但提交后要求验证码，也允许带验证码重试。
		return provider.SessionInfo{}, &captchaRejection{solvedBy: cmp.Or(solvedBy, "auto"), message: message}
	}
	if findLoginForm(submitted.doc) != nil {
		if transientLoginError(message) {
			return provider.SessionInfo{}, fmt.Errorf("hostbill login temporary error: %s", message)
		}
		return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, message)
	}
	return provider.SessionInfo{}, fmt.Errorf("hostbill: login form accepted but session not active (landed on %s, title %q)", submitted.url(), htmlutil.Title(submitted.resp.Body))
}

func transientLoginError(msg string) bool {
	lower := strings.ToLower(msg)
	for _, kw := range []string{"too many", "rate limit", "try again later", "token", "csrf", "temporarily", "timeout", "expired"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// findLoginForm 带一个密码框与 username 输入框的表单（主区与侧栏各有一个，取第一个）。
func findLoginForm(doc *goquery.Document) *goquery.Selection {
	var found *goquery.Selection
	doc.Find("form").EachWithBreak(func(_ int, form *goquery.Selection) bool {
		if form.Find(`input[type="password"]`).Length() == 1 && form.Find(`input[name="username"]`).Length() > 0 {
			found = form
			return false
		}
		return true
	})
	return found
}

// securityToken 页面里任一表单的 security_token（HostBill 每页一个，POST 都要带）。
func securityToken(doc *goquery.Document) string {
	return doc.Find(`input[name="security_token"]`).First().AttrOr("value", "")
}

// loginCaptcha 原生图片验证码被 hCaptcha 插件替换时按 hCaptcha 处理；其余按通用控件探测。
func loginCaptcha(doc *goquery.Document, form *goquery.Selection, body []byte) (solver.Kind, string, bool) {
	if form.Find(`img[src*="action=captcha"], [style*="action=captcha"]`).Length() > 0 {
		if m := hcaptchaKeyPattern.FindSubmatch(body); m != nil {
			return solver.KindHCaptcha, string(m[1]), true
		}
		if m := turnstileKeyPattern.FindSubmatch(body); m != nil {
			return solver.KindTurnstile, string(m[1]), true
		}
		return solver.KindImage, "", true
	}
	if form.Find(".h-captcha[data-sitekey], .g-recaptcha[data-sitekey], .cf-turnstile[data-sitekey]").Length() > 0 {
		return htmlutil.DetectCaptcha(doc)
	}
	return "", "", false
}
