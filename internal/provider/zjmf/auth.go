package zjmf

import (
	"cmp"
	"context"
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

var (
	_ provider.Authenticator  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
)

const (
	// loginCaptchaName 邮箱登录的图形验证码名（GET /verify?name=…）：登录失败次数到阈值后才开启，未开启时返回 JSON。
	loginCaptchaName     = "allow_login_email_captcha"
	loginCaptchaAttempts = 3
)

var (
	captchaMessagePattern = regexp.MustCompile(`验证码|驗證碼|(?i)captcha`)
	// toastrPattern 页面加载即弹出的提示（登录失败时 $(function () { toastr.error('账号或密码错误'); })）；
	// 页面里其它事件回调中的 toastr 文案（如「请输入验证码」）不算。
	toastrPattern = regexp.MustCompile(`\$\(\s*function\s*\(\)\s*\{\s*toastr\.(?:error|warning)\(\s*['"]([^'"]+)['"]`)
)

// page 一次请求得到的已解析页面。
type page struct {
	resp *fetch.Response
	doc  *goquery.Document
}

func fetchPage(ctx context.Context, env provider.Env, req *fetch.Request) (*page, error) {
	resp, err := env.Client.Do(ctx, env.Session, req)
	if err != nil {
		if fetch.IsChallenge(err) {
			return nil, fmt.Errorf("%w (zjmf: set the site's fetch mode to flaresolverr; the cart pages sit behind a Cloudflare challenge)", err)
		}
		return nil, err
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return nil, err
	}
	return &page{resp: resp, doc: doc}, nil
}

// get 需要登录的页面：落到登录页即视为会话失效。
func (p *Provider) get(ctx context.Context, env provider.Env, path string) (*page, error) {
	loaded, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + path})
	if err != nil {
		return nil, err
	}
	if isLoginPage(loaded) {
		return nil, provider.ErrSessionExpired
	}
	return loaded, nil
}

func isLoginPage(loaded *page) bool {
	if parsed, err := url.Parse(loaded.resp.URL); err == nil && (parsed.Path == "/login" || strings.HasSuffix(parsed.Path, "/login")) {
		return true
	}
	return loaded.doc.Find("form#loginForm").Length() > 0
}

// CheckSession 实现 provider.SessionChecker：客户中心带退出链接即已登录，顺带读用户名与可用余额。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	area, err := p.get(ctx, env, "/clientarea")
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if area.doc.Find(`a[href*="logout"]`).Length() == 0 {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	return parseClientArea(area.doc, p.currency), nil
}

// parseClientArea 客户中心的身份（用户名 + 客户 ID）与「可用余额」。
func parseClientArea(doc *goquery.Document, currency string) provider.SessionInfo {
	var info provider.SessionInfo
	if head := doc.Find(".media-body h5").First(); head.Length() > 0 {
		name := htmlutil.CleanText(head.Clone().Children().Remove().End().Text())
		info.Identity = strings.TrimSpace(name + " " + htmlutil.CleanText(head.Find(".badge").First().Text()))
	}
	if info.Identity == "" {
		info.Identity = htmlutil.CleanText(doc.Find(`[key="t-henry"]`).First().Text())
	}
	doc.Find("span, div, p").EachWithBreak(func(_ int, label *goquery.Selection) bool {
		if htmlutil.CleanText(label.Text()) != "可用余额" {
			return true
		}
		amount := label.Parent().Find("h1, h2, h3, .yunyoo-num").First()
		text := htmlutil.CleanText(amount.Clone().Children().Remove().End().Text())
		if money, ok := htmlutil.ParseMoney(text, currency); ok {
			money.Currency = currency
			info.Balance = &money
		}
		return false
	})
	return info
}

// Login 实现 provider.Authenticator：提交邮箱登录表单（/login?action=email）；站点开启图形验证码时交 env.Solve(KindImage)。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	forceCaptcha := false
	var lastErr error
	for range loginCaptchaAttempts {
		info, captchaRejected, err := p.loginOnce(ctx, env, creds, forceCaptcha)
		if !captchaRejected || ctx.Err() != nil {
			return info, err
		}
		forceCaptcha, lastErr = true, err
	}
	return provider.SessionInfo{}, fmt.Errorf("%w (%d attempts)", lastErr, loginCaptchaAttempts)
}

func (p *Provider) loginOnce(ctx context.Context, env provider.Env, creds domain.Credentials, forceCaptcha bool) (provider.SessionInfo, bool, error) {
	loginPage, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + "/login"})
	if err != nil {
		return provider.SessionInfo{}, false, err
	}
	form := loginPage.doc.Find("form#loginForm").First()
	if form.Length() == 0 {
		if loginPage.doc.Find(`a[href*="logout"]`).Length() > 0 {
			info, err := p.CheckSession(ctx, env)
			return info, false, err
		}
		return provider.SessionInfo{}, false, errors.New("zjmf: login form not found")
	}
	values := htmlutil.FormValues(form)
	values.Set("email", creds.Username)
	values.Set("password", creds.Password)
	if values.Get("token") == "" {
		values.Set("token", htmlutil.CSRFToken(loginPage.doc, loginPage.resp.Body))
	}
	solvedBy := ""
	if code, by, err := p.loginCaptcha(ctx, env, forceCaptcha); err != nil {
		return provider.SessionInfo{}, false, err
	} else if code != "" {
		values.Set("captcha", code)
		solvedBy = by
	}
	action := htmlutil.Resolve(loginPage.resp.URL, cmp.Or(strings.TrimSpace(form.AttrOr("action", "")), "/login?action=email"))
	result, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodPost, URL: action, Form: values})
	if err != nil {
		return provider.SessionInfo{}, false, err
	}
	if isLoginPage(result) {
		message := loginError(result)
		if captchaMessagePattern.MatchString(message) {
			// 登录失败次数到阈值后站点开启图形验证码：自动打码失败可重试，人工验证码不重复弹窗。
			return provider.SessionInfo{}, solvedBy != "manual", fmt.Errorf("login captcha required or rejected: %s", cmp.Or(message, "still on login page"))
		}
		if transientLoginMessage(message) {
			return provider.SessionInfo{}, false, fmt.Errorf("zjmf login temporary error: %s", message)
		}
		return provider.SessionInfo{}, false, fmt.Errorf("%w: %s", provider.ErrLoginFailed, cmp.Or(message, "still on login page"))
	}
	info, err := p.CheckSession(ctx, env)
	if errors.Is(err, provider.ErrSessionExpired) {
		return info, false, fmt.Errorf("zjmf: site accepted the form but the session is not logged in (landed on %s)", result.resp.URL)
	}
	return info, false, err
}

func transientLoginMessage(msg string) bool {
	lower := strings.ToLower(msg)
	for _, kw := range []string{"too many", "频繁", "稍后", "rate limit", "token", "csrf", "过期"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// loginCaptcha 站点开启了登录图形验证码（/verify 返回图片）时识别出验证码；未开启返回空串。
func (p *Provider) loginCaptcha(ctx context.Context, env provider.Env, force bool) (string, string, error) {
	captchaURL := p.baseURL + "/verify?name=" + loginCaptchaName
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: captchaURL})
	if err != nil {
		return "", "", fmt.Errorf("login captcha: %w", err)
	}
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "image/") {
		if force {
			return "", "", fmt.Errorf("login captcha requested but %s returned no image: %s", captchaURL, strings.TrimSpace(string(resp.Body[:min(len(resp.Body), 200)])))
		}
		return "", "", nil
	}
	solution, err := env.Solve(ctx, solver.Challenge{
		Kind:    solver.KindImage,
		Image:   resp.Body,
		PageURL: p.baseURL + "/login",
		Purpose: env.Site.Name + " 登录图形验证码",
	})
	if err != nil {
		return "", "", err
	}
	code := strings.TrimSpace(solution.Token)
	if code == "" {
		return "", "", errors.New("zjmf: empty captcha solution")
	}
	return code, solution.SolvedBy, nil
}

// loginError 登录页上的报错：提示框或 toastr 脚本里的文案。
func loginError(result *page) string {
	if text := htmlutil.CleanText(result.doc.Find(".alert-danger, .alert-warning, .invalid-feedback:not(:empty)").First().Text()); text != "" {
		return text
	}
	if m := toastrPattern.FindSubmatch(result.resp.Body); m != nil {
		return string(m[1])
	}
	return ""
}
