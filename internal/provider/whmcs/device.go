package whmcs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// deviceCodeField 搬瓦工（64clouds 改版 WHMCS 5）新设备登录验证：密码通过后跳到 browser_auth.php，
// 向账号邮箱发 6 位验证码，表单提交到 do_browser_auth.php；通过后下发记住设备的 Cookie。
const deviceCodeField = "browser_auth_code"

// errDeviceCodeUnavailable 需要邮件验证码但没配置 mailhub（或账号名不是邮箱）。
var errDeviceCodeUnavailable = errors.New("new-device verification code was emailed; configure mailhub (settings → 邮件验证码) or paste cookies from a browser")

// deviceAuthForm 新设备验证表单（找不到返回 nil）。
func deviceAuthForm(doc *goquery.Document) *goquery.Selection {
	form := doc.Find(`form`).FilterFunction(func(_ int, form *goquery.Selection) bool {
		return form.Find(`input[name="`+deviceCodeField+`"]`).Length() > 0
	}).First()
	if form.Length() == 0 {
		return nil
	}
	return form
}

// completeDeviceAuth 经 env.Mail 等待发到登录邮箱的验证码并提交；sent 为触发发码的登录提交时间。
func (p *Provider) completeDeviceAuth(ctx context.Context, env provider.Env, landed *page, form *goquery.Selection, email string, sent time.Time) error {
	if env.Mail == nil || !strings.Contains(email, "@") {
		return errDeviceCodeUnavailable
	}
	code, err := env.Mail.WaitCode(ctx, email, sent)
	if err != nil {
		return fmt.Errorf("new-device verification: %w", err)
	}
	values := htmlutil.FormValues(form)
	values.Set(deviceCodeField, code)
	if values.Get("token") == "" {
		values.Set("token", htmlutil.CSRFToken(landed.doc, landed.resp.Body))
	}
	action := htmlutil.Resolve(landed.resp.URL, form.AttrOr("action", landed.resp.URL))
	result, err := fetchPage(ctx, env, &fetch.Request{Method: http.MethodPost, URL: action, Form: values})
	if err != nil {
		return fmt.Errorf("new-device verification: %w", err)
	}
	if deviceAuthForm(result.doc) != nil {
		message := errorMessage(result.doc)
		if message == "" {
			message = "code not accepted"
		}
		return fmt.Errorf("new-device verification: %s", message)
	}
	env.Logger().Info("whmcs new-device verification passed", "landed", result.resp.URL)
	return nil
}
