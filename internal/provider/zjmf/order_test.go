package zjmf

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// fakeYunyoo 模拟云悠的登录、客户中心、加购、购物车、优惠码与结算。
type fakeYunyoo struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	loggedIn bool
	items    int
	removed  []string
	added    url.Values
	login    url.Values
	promo    string
	checkout url.Values
}

func newFakeYunyoo(t *testing.T) *fakeYunyoo {
	f := &fakeYunyoo{t: t}
	f.server = httptest.NewServer(f)
	t.Cleanup(f.server.Close)
	return f
}

const loginPage = `<html><body><form id="loginForm" action="/login?action=email" method="post" data-login-error="%s">
<input type="hidden" name="token" value="login-token"><input id="emailInp" type="text" name="email" value="">
<input id="emailPwdInp" type="password" name="password">
<input id="captcha_allow_login_email_captcha" type="text" name="captcha" disabled />
<button id="loginBtn" type="button">登入</button></form>
<script>document.getElementById('secondVerifySubmit').addEventListener('click', function () { if (!code) { toastr.error('请输入验证码'); } });</script>
%s</body></html>`

// view 购物车校验值：随内容变化，用旧值修改会被拒绝。
func (f *fakeYunyoo) view() string { return fmt.Sprintf("view-%d", f.items) }

func (f *fakeYunyoo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	query := r.URL.Query()
	authed := func() bool {
		if !f.loggedIn {
			http.Redirect(w, r, "/login", http.StatusFound)
		}
		return f.loggedIn
	}
	switch {
	case r.URL.Path == "/login" && r.Method == http.MethodGet:
		fmt.Fprintf(w, loginPage, "0", "")
	case r.URL.Path == "/login" && r.Method == http.MethodPost:
		f.login = r.PostForm
		if r.PostForm.Get("password") == "right" && r.PostForm.Get("token") == "login-token" {
			f.loggedIn = true
			http.Redirect(w, r, "/clientarea", http.StatusFound)
			return
		}
		fmt.Fprintf(w, loginPage, "1", `<script>$(function () { toastr.error('账号或密码错误'); });</script>`)
	case r.URL.Path == "/verify":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, `{"status":400,"msg":"未开启验证码2"}`)
	case r.URL.Path == "/clientarea":
		if !authed() {
			return
		}
		_, _ = io.WriteString(w, `<html><body><a href="logout">退出</a>
<div class="media-body ml-3"><h5 class="text-primary">demo-user <span class="badge badge-primary">ID:28026</span></h5></div>
<div class="d-flex flex-column"><span class="d-inline-flex fz-12"> 可用余额 </span><div class="row"><div class="col-auto"><h1 class="yunyoo-num m-0"> 12.50 <small>元</small></h1></div></div></div>
</body></html>`)
	case r.URL.Path == "/cart" && query.Get("gid") == "18":
		_, _ = w.Write(readFixture(f.t, "yunyoo-gid18.html"))
	case r.URL.Path == "/cart" && query.Get("action") == "configureproduct":
		if !authed() {
			return
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write(readFixture(f.t, "yunyoo-configure-174.html"))
			return
		}
		f.added = r.PostForm
		f.items++
		http.Redirect(w, r, "/cart?action=viewcart", http.StatusFound)
	case r.URL.Path == "/cart" && query.Get("action") == "viewcart":
		if !authed() {
			return
		}
		switch query.Get("statuscart") {
		case "":
			if f.items <= 0 {
				_, _ = io.WriteString(w, `<html><title>购物车</title><body>购物车为空</body></html>`)
				return
			}
			body := string(readFixture(f.t, "yunyoo-viewcart.html"))
			if f.items > 1 {
				body = strings.Replace(body, `<input type="hidden" name="i" value="0">`, `<input type="hidden" name="i" value="0"><input type="hidden" name="i" value="1">`, 1)
			}
			_, _ = io.WriteString(w, strings.Replace(body, "cart-view-0", f.view(), 1))
		case "remove":
			if r.PostForm.Get("cart_view") != f.view() {
				_, _ = io.WriteString(w, `{"status":400,"msg":"购物车已变化，请刷新"}`)
				return
			}
			f.removed = append(f.removed, r.PostForm.Get("i"))
			f.items--
			_, _ = io.WriteString(w, `{"status":200,"msg":"移除成功"}`)
		case "promo":
			f.promo = r.PostForm.Get("promo")
			if f.promo == "GOOD" && r.PostForm.Get("cart_view") == f.view() {
				_, _ = io.WriteString(w, `{"SuccessMsg":"ok"}`)
				return
			}
			_, _ = io.WriteString(w, `{"ErrorMsg":"您输入的优惠码不存在"}`)
		case "checkout":
			f.checkout = r.PostForm
			http.Redirect(w, r, "/viewbilling?id=555", http.StatusFound)
		}
	default:
		http.NotFound(w, r)
	}
}

func yunyooEnv(t *testing.T, f *fakeYunyoo) (*Provider, provider.Env) {
	t.Helper()
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(f.server.URL, nil, "")
	return newProvider(t, f.server.URL, nil), provider.Env{Site: domain.Site{ID: "yunyoo", Name: "云悠"}, Client: client, Session: session}
}

func TestLoginAndCheckSession(t *testing.T) {
	f := newFakeYunyoo(t)
	p, env := yunyooEnv(t, f)
	if _, err := p.CheckSession(context.Background(), env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("anonymous CheckSession err = %v", err)
	}
	_, err := p.Login(context.Background(), env, domain.Credentials{Username: "buyer@example.com", Password: "wrong"})
	if !errors.Is(err, provider.ErrLoginFailed) || !strings.Contains(err.Error(), "账号或密码错误") {
		t.Fatalf("wrong password err = %v", err)
	}
	info, err := p.Login(context.Background(), env, domain.Credentials{Username: "buyer@example.com", Password: "right"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "demo-user ID:28026" || info.Balance == nil || *info.Balance != (domain.Money{Cents: 1250, Currency: "CNY"}) {
		t.Fatalf("info = %+v balance=%v", info, info.Balance)
	}
	if f.login.Get("email") != "buyer@example.com" || f.login.Has("captcha") {
		t.Fatalf("login form = %v", f.login)
	}
}

func TestPlaceOrderAddsToCartAndChecksOut(t *testing.T) {
	f := newFakeYunyoo(t)
	f.loggedIn = true
	f.items = 1 // 购物车里有一条残留
	p, env := yunyooEnv(t, f)

	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "18-tcvm-mini", Hostname: "web1", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if f.checkout != nil {
		t.Fatal("dry run must not submit checkout")
	}
	if result.Total != (domain.Money{Cents: 1599, Currency: "CNY"}) || !strings.Contains(result.Message, "gateway=StripeAlipay") {
		t.Fatalf("dry run = %+v", result)
	}
	if strings.Join(f.removed, ",") != "0,0" || f.items != 0 {
		t.Fatalf("removed = %v items = %d", f.removed, f.items)
	}
	// Debian 12 为默认系统；表单默认值、主机名与 CSRF token 原样带上。
	if f.added.Get("configoption[4566]") != "16580" || f.added.Get("billingcycle") != "monthly" || f.added.Get("host") != "web1" ||
		f.added.Get("token") != "conf-token" || f.added.Get("pid") != "174" || f.added.Get("configoption[4571]") != "10" {
		t.Fatalf("added = %v", f.added)
	}

	_, err = p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "18-tcvm-mini", Coupon: "BAD"})
	if !errors.Is(err, provider.ErrCouponInvalid) || f.checkout != nil {
		t.Fatalf("bad coupon err = %v", err)
	}

	f.items = 0
	result, err = p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "18-tcvm-mini", OS: "ubuntu 24", Gateway: "epusdt", Coupon: "GOOD"})
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceID != "555" || !strings.HasSuffix(result.PayURL, "/viewbilling?id=555") {
		t.Fatalf("result = %+v", result)
	}
	if f.added.Get("configoption[4566]") != "16579" {
		t.Fatalf("ubuntu 24 os = %q", f.added.Get("configoption[4566]"))
	}
	if f.checkout.Get("payment") != "Epusdt" || f.checkout.Get("terms") != "1" || f.checkout.Get("token") != "cart-token" || f.checkout.Get("promo") != "GOOD" || f.checkout.Get("checkout_snapshot") != "snapshot-0" || f.checkout.Has("paymt") {
		t.Fatalf("checkout = %v", f.checkout)
	}
}

func TestPlaceOrderSoldOutHasNoBuyLink(t *testing.T) {
	f := newFakeYunyoo(t)
	f.loggedIn = true
	p, env := yunyooEnv(t, f)
	_, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "18-tcvm-basic", DryRun: true})
	if !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("err = %v", err)
	}
}

func TestPickOS(t *testing.T) {
	doc, err := htmlutil.Parse(readFixture(t, "yunyoo-configure-174.html"))
	if err != nil {
		t.Fatal(err)
	}
	configID, images := osImages(configureForm(doc))
	if configID != "4566" || len(images) != 19 {
		t.Fatalf("config %s, %d images", configID, len(images))
	}
	for want, id := range map[string]string{"": "16580", "ubuntu 22": "16570", "Rocky 10": "16583", "16592": "16592", "windows": "16592"} {
		got, err := pickOS(images, want)
		if err != nil || got.id != id {
			t.Errorf("pickOS(%q) = %+v %v, want %s", want, got, err, id)
		}
	}
	if _, err := pickOS(images, "freebsd"); !errors.Is(err, provider.ErrOrderRejected) {
		t.Errorf("freebsd err = %v", err)
	}
}
