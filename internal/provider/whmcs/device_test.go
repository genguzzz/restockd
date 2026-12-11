package whmcs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// fakeMail 记录收码请求的邮件收码器。
type fakeMail struct {
	code  string
	to    string
	since time.Time
}

func (m *fakeMail) WaitCode(_ context.Context, to string, since time.Time) (string, error) {
	m.to, m.since = to, since
	return m.code, nil
}

// fakeDeviceAuthSite 搬瓦工式登录：clientarea.php 内嵌旧版登录表单，密码通过后跳 browser_auth.php
// （真实页面快照），提交正确的邮件验证码才算登录。
func fakeDeviceAuthSite(t *testing.T) *httptest.Server {
	t.Helper()
	authPage, err := os.ReadFile("../../../testdata/whmcs/bandwagonhost_browser_auth.html")
	if err != nil {
		t.Fatal(err)
	}
	const authToken = "8f4231928577ba05a0d78f0c1201cd6e7603f375"
	state := func(r *http.Request) string {
		cookie, err := r.Cookie("WHMCSsession")
		if err != nil {
			return ""
		}
		return cookie.Value
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch {
		case r.URL.Path == "/clientarea.php":
			switch state(r) {
			case "ok":
				fmt.Fprint(w, `<html><body><a href="logout.php">Logout</a><span class="client-name">Gu Gu</span></body></html>`)
			case "pending":
				http.Redirect(w, r, "/browser_auth.php", http.StatusFound)
			default:
				fmt.Fprint(w, `<html><body><form method="post" action="dologin.php" name="frmlogin"><input type="hidden" name="token" value="t1">
<input name="username" type="text"><input name="password" type="password"><input type="checkbox" name="rememberme"></form></body></html>`)
			}
		case r.URL.Path == "/dologin.php" && r.Method == http.MethodPost:
			if r.PostForm.Get("username") != "me@example.com" || r.PostForm.Get("password") != "right" {
				http.Redirect(w, r, "/clientarea.php?incorrect=true", http.StatusFound)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "WHMCSsession", Value: "pending", Path: "/"})
			http.Redirect(w, r, "/browser_auth.php", http.StatusFound)
		case r.URL.Path == "/browser_auth.php":
			_, _ = w.Write(authPage)
		case r.URL.Path == "/do_browser_auth.php" && r.Method == http.MethodPost:
			if state(r) != "pending" || r.PostForm.Get("token") != authToken || r.PostForm.Get("auth_method") != "email" || r.PostForm.Get("browser_auth_code") != "227198" {
				http.Redirect(w, r, "/browser_auth.php", http.StatusFound)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "WHMCSsession", Value: "ok", Path: "/"})
			http.Redirect(w, r, "/clientarea.php", http.StatusFound)
		case r.URL.Path == "/logout.php":
			http.SetCookie(w, &http.Cookie{Name: "WHMCSsession", Value: "", Path: "/", MaxAge: -1})
			http.Redirect(w, r, "/clientarea.php", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/store/"):
			if state(r) == "ok" {
				fmt.Fprint(w, `<html><body><a href="logout.php">Logout</a></body></html>`)
				return
			}
			fmt.Fprint(w, `<html><body><a href="clientarea.php">Login</a></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestLoginNewDeviceVerification(t *testing.T) {
	server := fakeDeviceAuthSite(t)
	defer server.Close()
	p, env := newLoginEnv(t, server)
	mail := &fakeMail{code: "227198"}
	env.Mail = mail
	before := time.Now()
	info, err := p.Login(context.Background(), env, domain.Credentials{Username: "me@example.com", Password: "right"})
	if err != nil {
		t.Fatal(err)
	}
	if env.Session.Cookie("WHMCSsession") != "ok" || info.Identity != "Gu Gu" {
		t.Fatalf("not logged in: %+v cookie=%q", info, env.Session.Cookie("WHMCSsession"))
	}
	if mail.to != "me@example.com" || mail.since.Before(before) {
		t.Fatalf("code awaited for %q since %v (login started %v)", mail.to, mail.since, before)
	}
}

func TestLoginNewDeviceWithoutMail(t *testing.T) {
	server := fakeDeviceAuthSite(t)
	defer server.Close()
	p, env := newLoginEnv(t, server)
	_, err := p.Login(context.Background(), env, domain.Credentials{Username: "me@example.com", Password: "right"})
	if !errors.Is(err, errDeviceCodeUnavailable) || errors.Is(err, provider.ErrLoginFailed) {
		// 密码是对的：不能报 ErrLoginFailed（那会停掉自动登录）。
		t.Fatalf("want errDeviceCodeUnavailable, got %v", err)
	}
	// 会话停在验证页：再次登录先退出、重新发码，配好邮件后能完成。
	env.Mail = &fakeMail{code: "227198"}
	if _, err := p.Login(context.Background(), env, domain.Credentials{Username: "me@example.com", Password: "right"}); err != nil {
		t.Fatalf("retry from pending verification: %v", err)
	}
	if env.Session.Cookie("WHMCSsession") != "ok" {
		t.Fatalf("cookie %q after retry", env.Session.Cookie("WHMCSsession"))
	}
}

func TestLoginNewDeviceWrongCode(t *testing.T) {
	server := fakeDeviceAuthSite(t)
	defer server.Close()
	p, env := newLoginEnv(t, server)
	env.Mail = &fakeMail{code: "000000"}
	_, err := p.Login(context.Background(), env, domain.Credentials{Username: "me@example.com", Password: "right"})
	if err == nil || !strings.Contains(err.Error(), "new-device verification") || errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("want device verification error, got %v", err)
	}
}

// Ciallo Lite 配置页：必填的「我已知晓 IPv6 Only」复选框要勾上，非必填的不动。
func TestAcknowledgeRequiredCheckboxes(t *testing.T) {
	doc, err := htmlutil.Parse([]byte(`<form id="frmConfigureProduct">
<label class="checkbox" for="customfield56"><input type="checkbox" class="icheck-control" name="customfield[56]" id="customfield56" />
我已知晓 Lite 是 IPv6 Only，无 IPv4 <span class="required"> *</span></label>
<input type="checkbox" name="customfield[57]" id="customfield57" required />
<label><input type="checkbox" name="customfield[58]" /> 需要备份</label>
<label><input type="checkbox" name="customfield[59]" checked value="yes" /> 已勾选 *</label>
</form>`))
	if err != nil {
		t.Fatal(err)
	}
	form := configureForm(doc)
	values := htmlutil.FormValues(form)
	acknowledgeRequired(form, values)
	want := url.Values{"customfield[56]": {"on"}, "customfield[57]": {"on"}, "customfield[59]": {"yes"}}
	if values.Encode() != want.Encode() {
		t.Fatalf("got %s, want %s", values.Encode(), want.Encode())
	}
}

// 搬瓦工（WHMCS 5）结算页：表格行里的小计 / 今日应付，无 id 的结算表单，PayPal 为首选可开账单支付方式。
func TestLegacyCheckoutPage(t *testing.T) {
	body, err := os.ReadFile("../../../testdata/whmcs/bandwagonhost_checkout.html")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := htmlutil.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	var quote domain.Quote
	fillTotals(doc, "USD", &quote)
	if quote.Total.Cents != 5299 || quote.Subtotal.Cents != 5299 || quote.Total.Currency != "USD" {
		t.Fatalf("totals %+v", quote)
	}
	form := checkoutFormNode(doc)
	if form.Length() == 0 || !strings.Contains(form.AttrOr("action", ""), "a=checkout") {
		t.Fatal("checkout form not found")
	}
	gateway, err := pickGateway(form, "")
	if err != nil || gateway != "paypal" {
		t.Fatalf("gateway %q err %v", gateway, err)
	}
	if _, ok := detectFormCaptcha(form, doc, body, captchaCheckout); ok {
		t.Fatal("legacy checkout has no captcha")
	}
	values := htmlutil.FormValues(form)
	if values.Get("submit") != "true" || values.Get("token") == "" {
		t.Fatalf("form values %v", values)
	}
}
