package dmit

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

var (
	_ provider.SessionChecker = (*Provider)(nil)
	_ provider.Authenticator  = (*Provider)(nil)
)

var (
	captchaMessagePattern = regexp.MustCompile(`(?i)captcha|turnstile|验证码|驗證碼|人机验证|人機驗證`)
	twoFactorPattern      = regexp.MustCompile(`(?i)two[- ]factor|2fa|二次验证|二次驗證|双重验证|雙重驗證|两步验证|兩步驟驗證|兩步驗證`)
)

// CheckSession 实现 provider.SessionChecker：GET /clientarea.php 检查登录态、身份与余额。
func (p *Provider) CheckSession(ctx context.Context, env provider.Env) (provider.SessionInfo, error) {
	area, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + "/clientarea.php?language=english"})
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if strings.Contains(area.resp.URL, "email_verification") {
		return provider.SessionInfo{}, fmt.Errorf("%w: account email is not verified", provider.ErrSessionExpired)
	}
	if !isLoggedIn(area.doc) {
		return provider.SessionInfo{}, provider.ErrSessionExpired
	}
	return extractSessionInfo(area.doc), nil
}

// Login 实现 provider.Authenticator：提交 /clientarea.php → /dologin.php 登录表单。
func (p *Provider) Login(ctx context.Context, env provider.Env, creds domain.Credentials) (provider.SessionInfo, error) {
	loginPage, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodGet, URL: p.baseURL + "/clientarea.php?language=english"})
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if isLoggedIn(loginPage.doc) {
		return extractSessionInfo(loginPage.doc), nil
	}
	form := findLoginForm(loginPage.doc)
	if form == nil {
		return provider.SessionInfo{}, errors.New("dmit: login form not found")
	}
	values := htmlutil.FormValues(form)
	values.Set("username", creds.Username)
	values.Set(form.Find(`input[type="password"]`).First().AttrOr("name", "password"), creds.Password)
	values.Set("rememberme", "on")
	if values.Get("token") == "" {
		values.Set("token", htmlutil.CSRFToken(loginPage.doc, loginPage.resp.Body))
	}
	solvedBy, err := solvePageCaptcha(ctx, env, loginPage.doc, values, loginPage.resp.URL, env.Site.Name+" 登录", nil)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	action := htmlutil.Resolve(loginPage.resp.URL, form.AttrOr("action", "/dologin.php"))
	submitted, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodPost, URL: action, Form: values})
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if strings.Contains(submitted.resp.URL, "email_verification") {
		return provider.SessionInfo{}, fmt.Errorf("%w: account email verification required", provider.ErrLoginFailed)
	}
	if findLoginForm(submitted.doc) != nil {
		message := cmp.Or(errorMessage(submitted.doc), "still on login page")
		if captchaMessagePattern.MatchString(message) {
			return provider.SessionInfo{}, fmt.Errorf("login captcha not accepted (solved by %s): %s", cmp.Or(solvedBy, "none"), message)
		}
		return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, message)
	}
	if !isLoggedIn(submitted.doc) && twoFactorPattern.Match(submitted.resp.Body) {
		return provider.SessionInfo{}, fmt.Errorf("%w: two-factor authentication is enabled; disable it or paste cookies", provider.ErrLoginFailed)
	}
	if isLoggedIn(submitted.doc) {
		return extractSessionInfo(submitted.doc), nil
	}
	info, err := p.CheckSession(ctx, env)
	if errors.Is(err, provider.ErrSessionExpired) {
		landed := cmp.Or(htmlutil.CleanText(submitted.doc.Find("title").First().Text()), "untitled")
		if message := errorMessage(submitted.doc); message != "" {
			landed += " / " + message
		}
		return info, fmt.Errorf("%w: login form accepted but session not active (landed on %s: %s)", provider.ErrLoginFailed, submitted.resp.URL, landed)
	}
	return info, err
}

func isLoggedIn(doc *goquery.Document) bool {
	return doc.Find(`a[href*="logout"]`).Length() > 0 && findLoginForm(doc) == nil
}

func findLoginForm(doc *goquery.Document) *goquery.Selection {
	if form := doc.Find(`form[action*="dologin"]`).First(); form.Length() > 0 {
		return form
	}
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

func extractSessionInfo(doc *goquery.Document) provider.SessionInfo {
	var identity string
	if cfNode := doc.Find(".user-textinfo [data-cfemail]").First(); cfNode.Length() > 0 {
		identity = decodeCFEmail(cfNode.AttrOr("data-cfemail", ""))
	}
	if identity == "" {
		if link := doc.Find(`.user-textinfo a[href*="email-protection#"]`).First(); link.Length() > 0 {
			if _, encoded, ok := strings.Cut(link.AttrOr("href", ""), "#"); ok {
				identity = decodeCFEmail(encoded)
			}
		}
	}
	if identity == "" {
		candidate := htmlutil.CleanText(doc.Find(".user-textinfo .text-muted").First().Text())
		if !strings.Contains(strings.ToLower(candidate), "email") || !strings.Contains(strings.ToLower(candidate), "protected") {
			identity = candidate
		}
	}
	if identity == "" {
		identity = htmlutil.CleanText(doc.Find(".user-textinfo .text-default, .client-name, .user-name").First().Text())
	}
	info := provider.SessionInfo{Identity: identity}
	if money, ok := htmlutil.ParseMoney(doc.Find(".balance-text, .client-credit, .credit-balance").First().Text(), "USD"); ok {
		info.Balance = &money
	}
	return info
}

// decodeCFEmail 解码 Cloudflare 邮箱混淆（首字节为异或密钥，其余字节逐一异或）。
func decodeCFEmail(encoded string) string {
	raw, err := hex.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(raw) < 2 {
		return ""
	}
	key := raw[0]
	out := make([]byte, len(raw)-1)
	for i, b := range raw[1:] {
		out[i] = b ^ key
	}
	return string(out)
}
