package whmcs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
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
	if err == nil || !strings.Contains(err.Error(), "paid") {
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
