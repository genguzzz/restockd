package blesta

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
	"github.com/genguzzz/restockd/internal/solver"
)

var _ provider.Authenticator = (*Provider)(nil)

const loginCaptchaAttempts = 3

var (
	captchaErrorPattern = regexp.MustCompile(`(?i)captcha|recaptcha|hcaptcha|turnstile|验证码|驗證碼|人机验证|人機驗證`)
	twoFactorPattern    = regexp.MustCompile(`(?i)two[- ]factor|one[- ]time password|otp|2fa`)
)

type captchaRejection struct {
	solvedBy string
	message  string
}

func (e *captchaRejection) Error() string {
	return fmt.Sprintf("login captcha not accepted (solved by %s): %s", cmp.Or(e.solvedBy, "none"), e.message)
}

func (e *captchaRejection) retryable() bool { return e.solvedBy != "" && e.solvedBy != "manual" }

// Login 实现 provider.Authenticator：提交 Blesta /client/login/ 表单，遇到验证码交 env.Solve，成功后以 CheckSession 确认。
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
	loginPage, err := p.get(ctx, env, "/client/login/")
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if loggedIn(loginPage.doc) {
		return p.CheckSession(ctx, env)
	}
	form := findLoginForm(loginPage.doc)
	if form == nil {
		return provider.SessionInfo{}, fmt.Errorf("blesta: login form not found (%s, title %q)", loginPage.url(), htmlutil.Title(loginPage.resp.Body))
	}
	values := htmlutil.FormValues(form)
	userField := "username"
	if form.Find(`input[name="username"]`).Length() == 0 && form.Find(`input[name="email"]`).Length() > 0 {
		userField = "email"
	}
	values.Set(userField, creds.Username)
	values.Set(form.Find(`input[type="password"]`).First().AttrOr("name", "password"), creds.Password)
	if form.Find(`input[name="remember_me"]`).Length() > 0 {
		values.Set("remember_me", cmp.Or(form.Find(`input[name="remember_me"]`).AttrOr("value", ""), "true"))
	}
	solvedBy := ""
	if kind, siteKey, found := htmlutil.DetectCaptcha(loginPage.doc); found {
		challenge := solver.Challenge{
			Kind:      kind,
			SiteKey:   siteKey,
			Invisible: kind == solver.KindRecaptchaV2 && htmlutil.InvisibleRecaptcha(loginPage.doc),
			PageURL:   loginPage.url(),
			Purpose:   env.Site.Name + " 登录",
		}
		solution, err := env.Solve(ctx, challenge)
		if err != nil {
			return provider.SessionInfo{}, err
		}
		if solution.Token == "" && len(solution.Cookies) > 0 {
			return p.CheckSession(ctx, env)
		}
		values.Set(htmlutil.CaptchaField(kind), solution.Token)
		solvedBy = solution.SolvedBy
	}
	submitted, err := p.post(ctx, env, loginPage.url(), form.AttrOr("action", "/client/login/"), values)
	if err != nil {
		return provider.SessionInfo{}, err
	}
	if loggedIn(submitted.doc) {
		return p.CheckSession(ctx, env)
	}
	if findLoginForm(submitted.doc) != nil || strings.Contains(submitted.url(), "/client/login") {
		message := cmp.Or(errorText(submitted.doc), "still on login page")
		if captchaErrorPattern.MatchString(message) {
			return provider.SessionInfo{}, &captchaRejection{solvedBy: solvedBy, message: message}
		}
		if twoFactorPattern.MatchString(message) || submitted.doc.Find(`input[name="otp"]`).Length() > 0 {
			return provider.SessionInfo{}, fmt.Errorf("%w: two-factor authentication is enabled; disable it or paste cookies", provider.ErrLoginFailed)
		}
		return provider.SessionInfo{}, fmt.Errorf("%w: %s", provider.ErrLoginFailed, message)
	}
	info, err := p.CheckSession(ctx, env)
	if errors.Is(err, provider.ErrSessionExpired) {
		landed := cmp.Or(htmlutil.CleanText(submitted.doc.Find("title").First().Text()), "untitled")
		if message := errorText(submitted.doc); message != "" {
			landed += " / " + message
		}
		return info, fmt.Errorf("%w: login form accepted but session not active (landed on %s: %s)", provider.ErrLoginFailed, submitted.url(), landed)
	}
	return info, err
}

func findLoginForm(doc *goquery.Document) *goquery.Selection {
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
