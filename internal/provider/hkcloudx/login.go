package hkcloudx

import (
	"cmp"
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
)

// 登录：POST /login（表单 email、password），没有验证码和 csrf，但校验 Origin / Referer（缺了报「请求来源不正确」）。
// 成功 303 到 /services 并设 __Host-hkx_sid（12 小时）；失败 401 回登录页，.alert--error 写原因。

var (
	_ provider.Authenticator  = (*Provider)(nil)
	_ provider.SessionChecker = (*Provider)(nil)
)

// Login 实现 provider.Authenticator。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	loginURL := p.baseURL + "/login"
	// 先打开登录页，和浏览器一样带着站点 Cookie 提交。
	getResp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: loginURL})
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("login page: %w", err)
	}
	if !isLoginURL(getResp.URL) && getResp.StatusCode == http.StatusOK {
		return p.CheckSession(ctx, env)
	}
	form := url.Values{"email": {creds.Username}, "password": {creds.Password}}
	header := http.Header{"Origin": {p.baseURL}, "Referer": {loginURL}}
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodPost, URL: loginURL, Form: form, Header: header})
	if err != nil {
		return provider.SessionInfo{}, fmt.Errorf("login: %w", err)
	}
	if err := loginError(resp); err != nil {
		return provider.SessionInfo{}, err
	}
	return p.CheckSession(ctx, env)
}

// loginError 还停在登录页（或报错页）即失败：有明确提示且非限流/来源校验失败的按账号密码错误处理。
func loginError(resp *fetch.Response) error {
	if !isLoginURL(resp.URL) && resp.StatusCode < http.StatusBadRequest {
		return nil
	}
	if resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		return &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	doc, err := htmlutil.Parse(resp.Body)
	if err != nil {
		return fmt.Errorf("login http %d", resp.StatusCode)
	}
	if message := errorText(doc); message != "" {
		lower := strings.ToLower(message)
		if strings.Contains(lower, "too many") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "频繁") || strings.Contains(lower, "来源") || strings.Contains(lower, "csrf") {
			return fmt.Errorf("login transient error: %s", message)
		}
		return fmt.Errorf("%w: %s", provider.ErrLoginFailed, message)
	}
	return fmt.Errorf("login http %d: %s", resp.StatusCode, htmlutil.Title(resp.Body))
}

// CheckSession 实现 provider.SessionChecker：GET /account，未登录会被 303 到 /login；读邮箱与余额。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	accountURL := p.baseURL + "/account"
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{Method: http.MethodGet, URL: accountURL})
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if isLoginURL(resp.URL) {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	if resp.StatusCode != http.StatusOK {
		return provider.SessionInfo{}, &fetch.HTTPError{StatusCode: resp.StatusCode, URL: accountURL}
	}
	return parseAccount(resp.Body)
}

func parseAccount(body []byte) (provider.SessionInfo, error) {
	doc, err := htmlutil.Parse(body)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if doc.Find(`a[href="/logout"], form[action="/logout"]`).Length() == 0 && doc.Find(`input[name="password"]`).Length() > 0 && doc.Find("h2.card__h").Length() == 0 {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	user := doc.Find(".nav__user").First()
	info := provider.SessionInfo{Identity: cmp.Or(strings.TrimSpace(user.AttrOr("title", "")), htmlutil.TextWithCFEmail(user))}
	doc.Find("h2.card__h").EachWithBreak(func(_ int, head *goquery.Selection) bool {
		if !strings.Contains(head.Text(), "余额") {
			return true
		}
		if money, ok := htmlutil.ParseMoney(htmlutil.CleanText(head.Find(".badge").Text()), "USD"); ok {
			info.Balance = &money
		}
		return false
	})
	if info.Identity == "" && info.Balance == nil {
		return provider.SessionInfo{}, errNoBalance
	}
	return info, nil
}
