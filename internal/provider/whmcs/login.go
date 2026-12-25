package whmcs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

var _ provider.Authenticator = (*Provider)(nil)

// loginPaths WHMCS 8（/login 与 rp 路由）与旧版（clientarea.php 内嵌表单）的登录入口，依次尝试。
var loginPaths = []string{"/login", "/index.php?rp=/login", "/clientarea.php"}

// twoFactorPattern 登录后要求二次验证（暂不支持自动完成）。
var twoFactorPattern = regexp.MustCompile(`(?i)two[- ]factor|2fa|二次验证|二次驗證|双重验证|雙重驗證|两步验证|兩步驟驗證|兩步驗證`)

// errCaptchaRejected 站点拒收了登录验证码 token。
var errCaptchaRejected = errors.New("login captcha not accepted")

// Login 实现 provider.Authenticator：提交 WHMCS 登录表单，验证码交给 Solver，成功后以 CheckSession 确认。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	if p.usesPortal(ctx, env) {
		return p.portalLogin(ctx, env, creds)
	}
	var lastErr error
	for range captchaAttempts {
		info, err := p.loginOnce(ctx, env, creds)
		var rejected *captchaRejection
		if !errors.As(err, &rejected) || !rejected.retryable() || ctx.Err() != nil {
			return info, err
		}
		lastErr = err
	}
	return provider.SessionInfo{}, fmt.Errorf("%w (%d attempts)", lastErr, captchaAttempts)
}

func (p *Provider) loginOnce(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	form, loginPage, err := p.findLoginForm(ctx, env)
	if err == nil && form == nil && loginPage != nil && deviceAuthForm(loginPage.doc) != nil {
		// 上次登录停在新设备验证页（验证码可能早已过期）：退出后重新走密码登录，让站点发新码。
		if _, logoutErr := fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + "/logout.php"}); logoutErr != nil {
			return provider.SessionInfo{}, fmt.Errorf("leave pending device verification: %w", logoutErr)
		}
		form, loginPage, err = p.findLoginForm(ctx, env)
	}
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if form == nil {
		// 没有登录表单且已带退出链接：会话本来就有效。
		if loginPage != nil && loginPage.doc.Find(`a[href*="logout"]`).Length() > 0 {
			return p.CheckSession(ctx, env)
		}
		return provider.SessionInfo{}, errors.New("login form not found")
	}
	values := htmlutil.FormValues(form)
	userField := "username"
	if form.Find(`input[name="username"]`).Length() == 0 && form.Find(`input[name="email"]`).Length() > 0 {
		userField = "email"
	}
	values.Set(userField, creds.Username)
	values.Set(form.Find(`input[type="password"]`).First().AttrOr("name", "password"), creds.Password)
	values.Set("rememberme", "on")
	if values.Get("token") == "" {
		values.Set("token", htmlutil.CSRFToken(loginPage.doc, loginPage.resp.Body))
	}
	formURL := loginPage.resp.URL
	if captcha, _, ok := detectAddonCaptcha(loginPage.resp.Body, captchaCheckout); ok {
		p.rememberCheckoutCaptcha(captcha)
	}
	solvedBy, cookiesOnly, err := solveCaptcha(ctx, env, loginPage, form, values, captchaLogin, formURL, env.Site.Name+" 登录", nil)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if cookiesOnly {
		return p.CheckSession(ctx, env)
	}
	action := htmlutil.Resolve(formURL, form.AttrOr("action", formURL))
	submittedAt := time.Now()
	submitted, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodPost, URL: action, Form: values})
	if err != nil {
		// Login succeeded but WHMCS redirected to a relative "clientarea.php" that does not exist under /index.php/.
		var httpErr *fetch.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound && strings.HasSuffix(httpErr.URL, "/index.php/clientarea.php") {
			return p.CheckSession(ctx, env)
		}
		return provider.SessionInfo{}, err
	}
	result := submitted.doc
	if deviceForm := deviceAuthForm(result); deviceForm != nil {
		// 密码已通过，站点要求新设备邮件验证码。
		if err := p.completeDeviceAuth(ctx, env, submitted, deviceForm, creds.Username, submittedAt); err != nil {
			return provider.SessionInfo{}, err
		}
		return p.CheckSession(ctx, env)
	}
	if passwordForm(result) != nil {
		message := errorMessage(result)
		if message == "" {
			message = "still on login page"
			if solvedBy != "" {
				// WHMCS always explains a wrong password; captcha add-ons may just show the form again.
				return provider.SessionInfo{}, &captchaRejection{base: errCaptchaRejected, solvedBy: solvedBy, message: message}
			}
		}
		if captchaMessagePattern.MatchString(message) {
			// 验证码没通过不代表密码错：不能按 ErrLoginFailed 处理（那会标记凭据被拒、停掉自动登录）。
			return provider.SessionInfo{}, &captchaRejection{base: errCaptchaRejected, solvedBy: solvedBy, message: message}
		}
		return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, message)
	}
	if result.Find(`a[href*="logout"]`).Length() == 0 && twoFactorPattern.Match(submitted.resp.Body) {
		return provider.SessionInfo{}, fmt.Errorf("%w: two-factor authentication is enabled; disable it or paste cookies", provider.ErrLoginFailed)
	}
	info, err := p.CheckSession(ctx, env)
	if errors.Is(err, provider.ErrSessionExpired) {
		// 带上表单提交后落到的页面，便于判断是二次验证、安全提示还是会话没保持住。
		landed := cmp.Or(htmlutil.CleanText(result.Find("title").First().Text()), "untitled")
		if message := errorMessage(result); message != "" {
			landed += " / " + message
		}
		return info, fmt.Errorf("%w: site accepted the form but the session is not logged in (landed on %s: %s)", provider.ErrLoginFailed, submitted.resp.URL, landed)
	}
	return info, err
}

// loginCandidates 按已知站点路由习惯排登录入口：未开短网址或之前已命中过某入口时优先试它，避免每次重试先吃一次 404。
func (p *Provider) loginCandidates() []string {
	p.mu.Lock()
	preferred, routeParam := p.loginPath, p.routeParam
	p.mu.Unlock()
	base := loginPaths
	if routeParam {
		base = []string{"/index.php?rp=/login", "/login", "/clientarea.php"}
	}
	if preferred == "" || preferred == base[0] {
		return base
	}
	out := make([]string, 0, len(base)+1)
	out = append(out, preferred)
	for _, path := range base {
		if path != preferred {
			out = append(out, path)
		}
	}
	return out
}

func (p *Provider) rememberLoginPath(path string) {
	p.mu.Lock()
	p.loginPath = path
	p.mu.Unlock()
}

// findLoginForm 依次打开登录入口，返回第一个带密码框的表单及其所在页面；已登录（有退出链接）时 form 为 nil。
func (p *Provider) findLoginForm(ctx context.Context, env provider.Env) (*goquery.Selection, *page, error) {
	var last *page
	var lastErr error
	for _, path := range p.loginCandidates() {
		loaded, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + path})
		if err != nil {
			lastErr = err
			continue
		}
		last, lastErr = loaded, nil
		if form := passwordForm(loaded.doc); form != nil {
			p.rememberLoginPath(path)
			return form, loaded, nil
		}
		if loaded.doc.Find(`a[href*="logout"]`).Length() > 0 {
			return nil, loaded, nil
		}
	}
	return nil, last, lastErr
}

// passwordForm 页面上带密码框与用户名 / 邮箱框的表单（排除注册、改密等多密码框表单）。
func passwordForm(doc *goquery.Document) *goquery.Selection {
	var found *goquery.Selection
	doc.Find("form").EachWithBreak(func(_ int, form *goquery.Selection) bool {
		if form.Find(`input[type="password"]`).Length() == 1 && form.Find(`input[name="username"], input[name="email"]`).Length() > 0 {
			found = form
			return false
		}
		return true
	})
	return found
}
