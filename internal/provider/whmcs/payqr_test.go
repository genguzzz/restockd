package whmcs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

func TestResolveInvoicePayQRsSwitchToAlipayAndIsolateCookie(t *testing.T) {
	var externalGotCookie bool
	cashier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			externalGotCookie = true
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><script>var qrCodeUrl="https:\/\/qr.alipay.com\/bax0555666777";</script></body></html>`))
	}))
	defer cashier.Close()

	var switchedTo string
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/modules/gateways/antom_alipay.php" {
			// 模拟同域网关脚本 302 跨域跳转到第三方收银台
			http.Redirect(w, r, cashier.URL+"/pay", http.StatusFound)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/viewinvoice.php" {
			_ = r.ParseForm()
			switchedTo = r.FormValue("gateway")
			_, _ = w.Write([]byte(`<html><body>
				<div class="invoice-status"><span class="unpaid">Unpaid</span></div>
				<form method="post" action="/viewinvoice.php?id=1001">
					<input type="hidden" name="token" value="tok1"/>
					<select name="gateway">
						<option value="stripe_next">Stripe</option>
						<option value="antom_alipay_cn" selected>Alipay</option>
					</select>
				</form>
				<div class="payment-btn-container">
					<form method="post" action="/modules/gateways/antom_alipay.php">
						<input type="hidden" name="invoice" value="1001"/>
						<button type="submit">Pay Now</button>
					</form>
				</div>
			</body></html>`))
			return
		}
		if r.URL.Path == "/viewinvoice.php" {
			_, _ = w.Write([]byte(`<html><body>
				<div class="invoice-status"><span class="unpaid">Unpaid</span></div>
				<form method="post" action="/viewinvoice.php?id=1001">
					<input type="hidden" name="token" value="tok1"/>
					<input type="hidden" name="paymentmethod" value="change"/>
					<select name="gateway">
						<option value="stripe_next" selected>Stripe</option>
						<option value="antom_alipay_cn">Alipay</option>
						<option value="banktransfer">Bank</option>
					</select>
				</form>
				<div class="payment-btn-container">
					<a href="https://checkout.stripe.com/c/pay/cs_test_1">Pay</a>
				</div>
			</body></html>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer site.Close()

	client, err := fetch.NewHTTPClient(0, "")
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	sess, err := fetch.NewSession(site.URL, []*http.Cookie{{Name: "WHMCSUser", Value: "secret-cookie"}}, "test-ua")
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	env := provider.Env{Client: client, Session: sess}
	res, err := ResolveInvoicePayQRs(context.Background(), env, site.URL, provider.PayQRRequest{
		Result: domain.OrderResult{InvoiceID: "1001", PayURL: site.URL + "/viewinvoice.php?id=1001"},
	}, "language=english")
	if err != nil {
		t.Fatalf("ResolveInvoicePayQRs failed: %v", err)
	}
	if switchedTo != "antom_alipay_cn" {
		t.Fatalf("expected switch to antom_alipay_cn, got %q", switchedTo)
	}
	if externalGotCookie {
		t.Fatal("merchant cookie must not leak across same-origin 302 to third-party cashier host")
	}
	if len(res.QRs) != 1 || res.QRs[0].Kind != domain.PayQRAlipay || !res.QRs[0].Native || res.QRs[0].Content != "https://qr.alipay.com/bax0555666777" {
		t.Fatalf("unexpected qrs: %+v", res.QRs)
	}
	if !strings.HasPrefix(res.QRs[0].DeepLink, "alipays://") {
		t.Fatalf("expected alipay deep link, got %q", res.QRs[0].DeepLink)
	}

	// 下单时指定了支付方式：沿用它，不改账单的支付方式。
	switchedTo = ""
	res, err = ResolveInvoicePayQRs(context.Background(), env, site.URL, provider.PayQRRequest{
		Result: domain.OrderResult{InvoiceID: "1001"}, OrderGateway: "stripe_next",
	}, "")
	if err != nil || switchedTo != "" || len(res.QRs) != 1 || res.QRs[0].Content != "https://checkout.stripe.com/c/pay/cs_test_1" {
		t.Fatalf("order gateway must be kept: err=%v switched=%q qrs=%+v", err, switchedTo, res.QRs)
	}
}

func TestResolveInvoicePayQRsCaptures302AlipayScheme(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/modules/gateways/alipay.php" {
			w.Header().Set("Location", "alipays://platformapi/startapp?saId=10000007&qrcode=https%3A%2F%2Fqr.alipay.com%2Fbax302")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body>
			<header><a href="https://twitter.com/merchant">Twitter</a></header>
			<div class="invoice-status"><span class="unpaid">Unpaid</span></div>
			<a href="/modules/gateways/alipay.php?id=99">Pay</a>
		</body></html>`))
	}))
	defer site.Close()

	client, _ := fetch.NewHTTPClient(0, "")
	sess, _ := fetch.NewSession(site.URL, nil, "test-ua")
	res, err := ResolveInvoicePayQRs(context.Background(), provider.Env{Client: client, Session: sess}, site.URL, provider.PayQRRequest{
		Result: domain.OrderResult{InvoiceID: "99"},
	}, "")
	if err != nil {
		t.Fatalf("ResolveInvoicePayQRs failed: %v", err)
	}
	if len(res.QRs) != 1 || res.QRs[0].Kind != domain.PayQRAlipay || !res.QRs[0].Native || !strings.HasPrefix(res.QRs[0].Content, "alipays://") {
		t.Fatalf("expected alipays:// 302 capture, got %+v", res.QRs)
	}
}

func TestResolveInvoicePayQRsDoesNotGrabHeaderExternalLinkWithoutContainer(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body>
			<header><a href="https://twitter.com/merchant">Twitter</a></header>
			<div class="invoice-status"><span class="unpaid">Unpaid</span></div>
		</body></html>`))
	}))
	defer site.Close()

	client, _ := fetch.NewHTTPClient(0, "")
	sess, _ := fetch.NewSession(site.URL, nil, "test-ua")
	res, err := ResolveInvoicePayQRs(context.Background(), provider.Env{Client: client, Session: sess}, site.URL, provider.PayQRRequest{
		Result: domain.OrderResult{InvoiceID: "100", PayURL: site.URL + "/viewinvoice.php?id=100"},
	}, "")
	if err != nil {
		t.Fatalf("ResolveInvoicePayQRs failed: %v", err)
	}
	if len(res.QRs) != 1 || res.QRs[0].Kind != domain.PayQRInvoice || strings.Contains(res.QRs[0].Content, "twitter.com") {
		t.Fatalf("must fallback to invoice url, not header social link: %+v", res.QRs)
	}
}

func TestResolveInvoicePayQRsRejectsPaidInvoice(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><body><div class="invoice-status"><span class="paid">Paid</span></div></body></html>`))
	}))
	defer site.Close()

	client, err := fetch.NewHTTPClient(0, "")
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	sess, err := fetch.NewSession(site.URL, nil, "test-ua")
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	env := provider.Env{Client: client, Session: sess}
	_, err = ResolveInvoicePayQRs(context.Background(), env, site.URL, provider.PayQRRequest{
		Result: domain.OrderResult{InvoiceID: "1001"},
	}, "")
	if !errors.Is(err, provider.ErrInvoicePaid) {
		t.Fatalf("expected paid invoice error, got %v", err)
	}
}

func TestResolveInvoicePayQRsFollowsThirdPartyWechatCashierJSJump(t *testing.T) {
	var cashier *httptest.Server
	cashier = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/payOrder":
			pad := strings.Repeat("<!-- pad -->", 900)
			_, _ = w.Write([]byte(`<html><body onload="pay()">` + pad + `<script>
				var url = "` + cashier.URL + `/wxpay_pc.php?genkey=WH1";
				getQrcode(url);
				function pay() { var _url = "` + cashier.URL + `/wxpay_pc.php?genkey=WH1"; location.href=_url; }
			</script></body></html>`))
		case "/wxpay_pc.php":
			_, _ = w.Write([]byte(`<html><body><script>var url = "weixin://wxpay/bizpayurl?pr=WHMCS_NATIVE_WX";</script></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cashier.Close()

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/modules/gateways/wxpay.php" {
			http.Redirect(w, r, cashier.URL+"/payOrder", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`<html><body>
			<div class="invoice-status"><span class="unpaid">Unpaid</span></div>
			<div class="payment-btn-container"><a href="/modules/gateways/wxpay.php?id=88">Pay WeChat</a></div>
		</body></html>`))
	}))
	defer site.Close()

	client, _ := fetch.NewHTTPClient(0, "")
	sess, _ := fetch.NewSession(site.URL, nil, "test-ua")
	res, err := ResolveInvoicePayQRs(context.Background(), provider.Env{Client: client, Session: sess}, site.URL, provider.PayQRRequest{
		Result:  domain.OrderResult{InvoiceID: "88"},
		Gateway: "wxpay",
	}, "")
	if err != nil {
		t.Fatalf("ResolveInvoicePayQRs failed: %v", err)
	}
	if len(res.QRs) != 1 || res.QRs[0].Kind != domain.PayQRWechat || !res.QRs[0].Native || res.QRs[0].Content != "weixin://wxpay/bizpayurl?pr=WHMCS_NATIVE_WX" {
		t.Fatalf("expected native weixin:// through JS jump, got %+v", res.QRs)
	}
}

func payQREnv(t *testing.T, siteURL string) provider.Env {
	t.Helper()
	client, err := fetch.NewHTTPClient(0, "")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := fetch.NewSession(siteURL, []*http.Cookie{{Name: "WHMCSUser", Value: "secret"}}, "test-ua")
	if err != nil {
		t.Fatal(err)
	}
	return provider.Env{Client: client, Session: sess}
}

// 第三方收银台跳回或自动提交表单到商家域名时必须停止，不能带着账号会话去请求它指定的地址。
func TestThirdPartyCashierCannotDriveMerchantSession(t *testing.T) {
	var siteURL string
	cashier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, siteURL+"/clientarea.php?action=evil", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`<form method="post" action="` + siteURL + `/clientarea.php?action=evil"><input type="hidden" name="a" value="b"></form><script>document.forms[0].submit()</script>`))
	}))
	defer cashier.Close()
	target, hits := "", 0
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/clientarea.php" {
			hits++
			return
		}
		_, _ = w.Write([]byte(`<div class="invoice-status"><span class="unpaid">Unpaid</span></div><div class="payment-btn-container"><a href="` + target + `">Pay</a></div>`))
	}))
	defer site.Close()
	siteURL = site.URL
	for _, path := range []string{"/redirect", "/form"} {
		target = cashier.URL + path
		_, err := ResolveInvoicePayQRs(context.Background(), payQREnv(t, site.URL), site.URL, provider.PayQRRequest{Result: domain.OrderResult{InvoiceID: "1"}}, "")
		if err != nil || hits != 0 {
			t.Fatalf("%s: merchant hit %d times, err=%v", path, hits, err)
		}
	}
}

func TestInvoiceStatusPrefersClassAndKnowsChinese(t *testing.T) {
	for markup, want := range map[string]string{
		`<span class="paid">Bezahlt</span>`:          "paid",
		`<span class="unpaid">Offen</span>`:          "unpaid",
		`<span class="badge">已支付</span>`:             "paid",
		`<span class="badge">未支付</span>`:             "unpaid",
		`<span class="badge">待支付</span>`:             "unpaid",
		`<span class="badge">已付款</span>`:             "paid",
		`<span class="badge">已取消</span>`:             "cancelled",
		`<span class="badge">Refunded</span>`:        "refunded",
		`<span class="badge">Something</span>`:       "",
		`</div><span class="paid">12.34</span><div>`: "",
		`</div><span class="paid">Paid</span><div>`:  "paid",
	} {
		doc, err := htmlutil.Parse([]byte(`<div class="invoice-status">` + markup + `</div>`))
		if err != nil {
			t.Fatal(err)
		}
		if got := invoiceStatus(doc); got != want {
			t.Errorf("%s: got %q, want %q", markup, got, want)
		}
	}
}

// 二维码不能贴错支付方式：账单没有这个方式、或站点没有真正切换时都要报错。
func TestUserGatewayMustActuallySwitch(t *testing.T) {
	options, posts := "", 0
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<div class="invoice-status"><span class="unpaid">Unpaid</span></div>
			<form method="post" action="/viewinvoice.php?id=1"><select name="gateway">` + options + `</select></form>
			<div data-qr="https://pay.example/wx"></div>`))
	}))
	defer site.Close()
	resolve := func() (provider.PayQRResolution, error) {
		return ResolveInvoicePayQRs(context.Background(), payQREnv(t, site.URL), site.URL, provider.PayQRRequest{Result: domain.OrderResult{InvoiceID: "1"}, Gateway: "alipay"}, "")
	}
	options = `<option value="wxpay" selected>WeChat</option>`
	if res, err := resolve(); err == nil || posts != 0 || len(res.QRs) != 0 {
		t.Fatalf("not offered: err=%v posts=%d qrs=%+v", err, posts, res.QRs)
	}
	options = `<option value="wxpay" selected>WeChat</option><option value="alipay">Alipay</option>`
	if res, err := resolve(); err == nil || posts != 1 || len(res.QRs) != 0 {
		t.Fatalf("not switched: err=%v posts=%d qrs=%+v", err, posts, res.QRs)
	}
}

// originSpy 记录每个请求是否标记为第三方。
type originSpy struct {
	fetch.Client
	site string
	bad  []string
	seen map[bool]int
}

func (s *originSpy) Do(ctx context.Context, sess *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	external := !strings.HasPrefix(req.URL, s.site+"/")
	s.seen[external]++
	if req.ThirdParty != external {
		s.bad = append(s.bad, req.URL)
	}
	return s.Client.Do(ctx, sess, req)
}

func TestWHMCSCashierRequestsAreMarkedThirdParty(t *testing.T) {
	cashier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<div data-qr="https://qr.alipay.com/bax1"></div>`))
	}))
	defer cashier.Close()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/modules/gateways/pay.php" {
			http.Redirect(w, r, cashier.URL+"/pay", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<div class="payment-btn-container"><a href="/modules/gateways/pay.php">Pay</a></div>`))
	}))
	defer site.Close()
	env := payQREnv(t, site.URL)
	spy := &originSpy{Client: env.Client, site: site.URL, seen: map[bool]int{}}
	env.Client = spy
	res, err := ResolveInvoicePayQRs(context.Background(), env, site.URL, provider.PayQRRequest{Result: domain.OrderResult{InvoiceID: "1"}}, "")
	if err != nil || !hasNativeQR(res.QRs) || len(spy.bad) != 0 || spy.seen[true] == 0 || spy.seen[false] < 2 {
		t.Fatalf("err=%v qrs=%+v wrong flag on %v (seen %v)", err, res.QRs, spy.bad, spy.seen)
	}
}

// 商家站内页面上只自动提交网关回调表单：账单页的切换支付方式表单、购物车表单都带着账号会话，不能自动提交。
func TestAutoSubmitFormSkipsSiteForms(t *testing.T) {
	base := "https://shop.example"
	page := base + "/viewinvoice.php?id=9&paymentfailed=true"
	cases := []struct {
		action string
		want   bool
	}{
		{"/viewinvoice.php?id=9", false},
		{"/cart.php?a=checkout", false},
		{"/modules/gateways/callback/alipay.php", true},
		{"https://cashier.example/pay", true},
	}
	for _, c := range cases {
		html := `<html><body><form method="post" action="` + c.action + `"><input type="hidden" name="token" value="t"></form></body></html>`
		doc, err := htmlutil.Parse([]byte(html))
		if err != nil {
			t.Fatal(err)
		}
		if got := findAutoSubmitForm(doc, page, base, []byte(html)) != nil; got != c.want {
			t.Errorf("action %s: follow=%v, want %v", c.action, got, c.want)
		}
	}
}
