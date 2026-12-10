package whmcs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

// WHMCS PhoneVerification 插件（SixtyNet 在用）：结算页注入脚本，下单前要用短信验证客户资料里的手机号。
//   POST index.php?m=PhoneVerification  csrf_token, action=request, request_type=SMS, phone_number(国内格式), countrycode, icphone(国际格式) → "sent" | "phone_exist" | 其它
//   POST index.php?m=PhoneVerification  csrf_token, action=verify, code, phone_number → "Verified"
// csrf 在页面脚本 var phoneVerificationCsrf = '...'。

var phoneVerificationCSRF = regexp.MustCompile(`var\s+phoneVerificationCsrf\s*=\s*'([0-9a-fA-F]+)'`)

// phoneVerificationToken 页面带插件时返回其 csrf。
func phoneVerificationToken(body []byte) (string, bool) {
	match := phoneVerificationCSRF.FindSubmatch(body)
	if match == nil {
		return "", false
	}
	return string(match[1]), true
}

// phoneParts 把 E.164 号码拆成插件要的三种写法：国家码、国内号码（北美按 (406) 208-0550）、国际格式。
type phoneParts struct {
	countryCode, national, international string
}

// 常见国家码（最长前缀优先）；其余按 1 位国家码处理不可靠，直接报错让用户检查号码。
var countryCodes = []string{"852", "853", "886", "1", "7", "33", "44", "49", "60", "61", "65", "66", "81", "82", "84", "86"}

func splitPhone(e164 string) (phoneParts, error) {
	digits := strings.TrimPrefix(strings.Map(func(r rune) rune {
		if r == '+' || (r >= '0' && r <= '9') {
			return r
		}
		return -1
	}, e164), "+")
	best := ""
	for _, code := range countryCodes {
		if strings.HasPrefix(digits, code) && len(code) > len(best) {
			best = code
		}
	}
	if best == "" || len(digits)-len(best) < 6 {
		return phoneParts{}, fmt.Errorf("phone %q: want E.164 like +14062080550", e164)
	}
	national := digits[len(best):]
	parts := phoneParts{countryCode: best, national: national, international: "+" + best + " " + national}
	if best == "1" && len(national) == 10 {
		parts.national = fmt.Sprintf("(%s) %s-%s", national[:3], national[3:6], national[6:])
		parts.international = fmt.Sprintf("+1 %s-%s-%s", national[:3], national[3:6], national[6:])
	}
	return parts, nil
}

// errPhoneVerifyUnavailable 不能自动验证（没配 smshub 或账号没填手机号）：保留站点原错误，账号标记待处理。
var errPhoneVerifyUnavailable = errors.New("automatic phone verification unavailable")

// verifyPhone 用插件接口发短信、经 smshub 收码并提交验证。
func (p *Provider) verifyPhone(ctx context.Context, env provider.Env, csrf string) error {
	if env.SMS == nil || env.Account == nil || env.Account.Phone == "" {
		return errPhoneVerifyUnavailable
	}
	parts, err := splitPhone(env.Account.Phone)
	if err != nil {
		return err
	}
	since := time.Now()
	reply, err := p.phoneVerificationCall(ctx, env, url.Values{
		"csrf_token": {csrf}, "action": {"request"}, "request_type": {"SMS"},
		"phone_number": {parts.national}, "countrycode": {parts.countryCode}, "icphone": {parts.international},
	})
	if err != nil {
		return fmt.Errorf("request sms: %w", err)
	}
	switch reply {
	case "sent":
	case "phone_exist":
		return fmt.Errorf("%w: %s is already verified by another client on this site", provider.ErrAccountAction, env.Account.Phone)
	default:
		return fmt.Errorf("request sms: site replied %q", reply)
	}
	env.Logger().Info("whmcs phone verification sms sent", "phone", env.Account.Phone)
	code, err := env.SMS.WaitCode(ctx, env.Account.Phone, since)
	if err != nil {
		return err
	}
	reply, err = p.phoneVerificationCall(ctx, env, url.Values{"csrf_token": {csrf}, "action": {"verify"}, "code": {code}, "phone_number": {parts.national}})
	if err != nil {
		return fmt.Errorf("verify code: %w", err)
	}
	if reply != "Verified" {
		return fmt.Errorf("verify code: site replied %q", reply)
	}
	env.Logger().Info("whmcs phone verified", "phone", env.Account.Phone, "elapsed", time.Since(since).Round(time.Second))
	return nil
}

func (p *Provider) phoneVerificationCall(ctx context.Context, env provider.Env, form url.Values) (string, error) {
	resp, err := env.Client.Do(ctx, env.Session, &fetch.Request{
		Method: http.MethodPost,
		URL:    p.baseURL + "/index.php?m=PhoneVerification",
		Form:   form,
		Header: http.Header{"X-Requested-With": {"XMLHttpRequest"}, "Referer": {p.baseURL + "/cart.php?a=checkout"}},
	})
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", &fetch.HTTPError{StatusCode: resp.StatusCode, URL: resp.URL}
	}
	return strings.TrimSpace(string(resp.Body)), nil
}

// VerifyPhone 立即验证账号手机号：从结算页取插件 csrf，发短信、收码、提交（界面「验证手机」）。
func (p *Provider) VerifyPhone(ctx context.Context, env provider.Env) error {
	checkout, err := p.get(ctx, env, "/cart.php?a=checkout")
	if err != nil {
		return fmt.Errorf("checkout page: %w", err)
	}
	csrf, ok := phoneVerificationToken(checkout.resp.Body)
	if !ok {
		return fmt.Errorf("%w: the site does not ask for phone verification", provider.ErrNotSupported)
	}
	if err := p.verifyPhone(ctx, env, csrf); err != nil {
		if errors.Is(err, errPhoneVerifyUnavailable) {
			return fmt.Errorf("%w: set the account phone and the smshub settings first", err)
		}
		return err
	}
	return nil
}
