package usvps24

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

func inertiaHTML(page pageData) string {
	raw, _ := json.Marshal(page)
	return `<!doctype html><div id="app" data-page="` + html.EscapeString(string(raw)) + `"></div>`
}

func TestUSVPS24ResolvePayQRsAlipayAndWechat(t *testing.T) {
	var externalGotCookie bool
	cashier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			externalGotCookie = true
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/qjm/alipay":
			_, _ = w.Write([]byte(`<html><body><div data-qr="https://qr.alipay.com/bax_usvps24_ok"></div></body></html>`))
		case "/qjm/wechat":
			_, _ = w.Write([]byte(`<html><body><script>makeCode("weixin://wxpay/bizpayurl?pr=wxUsVps24Ok");</script></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cashier.Close()

	var requestedGateways []string
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/invoices":
			props, _ := json.Marshal(map[string]any{
				"invoices": []map[string]any{
					{"id": 1998, "status": "cancelled", "total_cents": 999, "currency": "CNY", "created_at": time.Now().UTC().Format(time.RFC3339)},
					{"id": 1999, "status": "unpaid", "total_cents": 1234, "currency": "CNY", "created_at": time.Now().UTC().Format(time.DateTime)},
				},
			})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(inertiaHTML(pageData{Component: "Invoices/Index", URL: "/invoices", Version: "v1", Props: props})))
		case r.Method == http.MethodGet && r.URL.Path == "/invoices/1999":
			props, _ := json.Marshal(map[string]any{
				"invoice":  map[string]any{"id": 1999, "status": "unpaid", "total_cents": 1234, "currency": "CNY"},
				"gateways": []string{"qianjimiao.wechat", "qianjimiao.alipay", "stripe.alipay", "stripe.card"},
			})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(inertiaHTML(pageData{Component: "Invoices/Show", URL: "/invoices/1999", Version: "v1", Props: props})))
		case r.Method == http.MethodPost && r.URL.Path == "/invoices/1999/pay":
			var body struct {
				Gateway string `json:"gateway"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			requestedGateways = append(requestedGateways, body.Gateway)
			if body.Gateway == "qianjimiao.wechat" {
				w.Header().Set("X-Inertia-Location", cashier.URL+"/qjm/wechat")
			} else {
				w.Header().Set("X-Inertia-Location", cashier.URL+"/qjm/alipay")
			}
			w.WriteHeader(http.StatusConflict)
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()

	inst, err := New(domain.Site{ID: "usvps24", Kind: Kind, BaseURL: site.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := inst.(*Provider)
	client, err := fetch.NewHTTPClient(0, "")
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	sess, err := fetch.NewSession(site.URL, []*http.Cookie{{Name: "laravel_session", Value: "secret"}}, "test-ua")
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	env := provider.Env{Client: client, Session: sess}

	// 1. 默认自动模式（不带 InvoiceID，靠 /invoices 反查 1999 并回传 InvoiceID）
	res, err := p.ResolvePayQRs(context.Background(), env, provider.PayQRRequest{
		PlacedFrom: time.Now().Add(-time.Minute), PlacedTo: time.Now(),
		Result: domain.OrderResult{Total: domain.Money{Cents: 1234, Currency: "CNY"}, PayURL: "https://checkout.stripe.com/c/pay/cs_test_1"},
	})
	if err != nil {
		t.Fatalf("ResolvePayQRs auto failed: %v", err)
	}
	if res.InvoiceID != "1999" {
		t.Fatalf("expected backfilled invoice id 1999, got %q", res.InvoiceID)
	}
	if len(res.QRs) != 1 || res.QRs[0].Kind != domain.PayQRAlipay || !res.QRs[0].Native || res.QRs[0].Content != "https://qr.alipay.com/bax_usvps24_ok" {
		t.Fatalf("unexpected auto qrs: %+v", res.QRs)
	}

	// 2. 显式切换微信支付
	wxRes, err := p.ResolvePayQRs(context.Background(), env, provider.PayQRRequest{
		Result:  domain.OrderResult{InvoiceID: "1999"},
		Gateway: "qianjimiao.wechat",
	})
	if err != nil {
		t.Fatalf("ResolvePayQRs wechat failed: %v", err)
	}
	if len(wxRes.QRs) != 1 || wxRes.QRs[0].Kind != domain.PayQRWechat || !wxRes.QRs[0].Native || wxRes.QRs[0].Content != "weixin://wxpay/bizpayurl?pr=wxUsVps24Ok" {
		t.Fatalf("unexpected wechat qrs: %+v", wxRes.QRs)
	}
	if externalGotCookie {
		t.Fatal("usvps24 cookie must not leak to external cashier")
	}
	if len(requestedGateways) != 2 || requestedGateways[0] != "qianjimiao.alipay" || requestedGateways[1] != "qianjimiao.wechat" {
		t.Fatalf("unexpected gateways requested: %v", requestedGateways)
	}

	// 3. 已有非 Stripe 外部收银台链接时直接复用，不发冗余 POST /pay
	reuseRes, err := p.ResolvePayQRs(context.Background(), env, provider.PayQRRequest{
		Result: domain.OrderResult{InvoiceID: "1999", PayURL: cashier.URL + "/qjm/alipay"},
	})
	if err != nil || len(reuseRes.QRs) != 1 || !reuseRes.QRs[0].Native {
		t.Fatalf("reuse external cashier failed: %v %+v", err, reuseRes)
	}
	if len(requestedGateways) != 2 {
		t.Fatalf("expected no extra POST /pay when reusing cashier url, got %v", requestedGateways)
	}

	// 4. 下单时指定了 Stripe：沿用已有链接，不改账单的支付方式
	keep, err := p.ResolvePayQRs(context.Background(), env, provider.PayQRRequest{
		Result: domain.OrderResult{InvoiceID: "1999", PayURL: "https://checkout.stripe.com/c/pay/cs_test_1"}, OrderGateway: "stripe.card",
	})
	if err != nil || len(keep.QRs) != 1 || keep.QRs[0].Kind != domain.PayQRCashier || len(requestedGateways) != 2 {
		t.Fatalf("order gateway must be kept: %v %+v %v", err, keep, requestedGateways)
	}
}

func TestUSVPS24ResolvePayQRsLoginRedirectReturnsSessionExpired(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/invoices/1999":
			props, _ := json.Marshal(map[string]any{
				"invoice":  map[string]any{"id": 1999, "status": "unpaid"},
				"gateways": []string{"qianjimiao.alipay"},
			})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(inertiaHTML(pageData{Component: "Invoices/Show", URL: "/invoices/1999", Version: "v1", Props: props})))
		case r.Method == http.MethodPost && r.URL.Path == "/invoices/1999/pay":
			w.Header().Set("X-Inertia-Location", "/login")
			w.WriteHeader(http.StatusConflict)
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()

	inst, _ := New(domain.Site{ID: "usvps24", Kind: Kind, BaseURL: site.URL})
	client, _ := fetch.NewHTTPClient(0, "")
	sess, _ := fetch.NewSession(site.URL, nil, "test-ua")
	_, err := inst.(*Provider).ResolvePayQRs(context.Background(), provider.Env{Client: client, Session: sess}, provider.PayQRRequest{
		Result: domain.OrderResult{InvoiceID: "1999"},
	})
	if !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("expected ErrSessionExpired on /login X-Inertia-Location, got %v", err)
	}
}

func TestUSVPS24ResolvePayQRsQianjimiaoSameOriginCheckoutAndDualChannels(t *testing.T) {
	var externalGotCookie bool
	var launched []string

	// 第三方收银台（支付宝直码页 + 微信两段跳转页）
	var cashier *httptest.Server
	cashier = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			externalGotCookie = true
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/pay/toPayFormSubmit.html":
			_, _ = w.Write([]byte(`<html><body><div id="QRCode"><img id="payQRImg" src="/wxcode.images?wxurl=http%3A%2F%2Fslb.qianjimiao.cn%2Fredirect.images%3Ft%3D11%26shortCode%3D202612112341" /></div></body></html>`))
		case "/pay/submit/wx1/":
			_, _ = w.Write([]byte(`<html><body><script>window.location.replace('` + cashier.URL + `/index/pay.waph5pay/pay/id/TY001.html');</script></body></html>`))
		case "/index/pay.waph5pay/pay/id/TY001.html":
			if strings.Contains(r.Header.Get("User-Agent"), "MicroMessenger") || r.URL.Query().Get("go") == "1" {
				_, _ = w.Write([]byte(`<html><body>微信 H5 支付正常</body></html>`))
				return
			}
			_, _ = w.Write([]byte(`<html><head><title>微信支付</title></head><body><script>var scanUrl = '` + cashier.URL + `/index/pay.waph5pay/pay/id/TY001.html?go=1'; var remaining = parseInt('820', 10);</script></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cashier.Close()

	var site *httptest.Server
	site = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/invoices/1001":
			props, _ := json.Marshal(map[string]any{
				"invoice":  map[string]any{"id": 1001, "status": "unpaid", "total_cents": 18800, "currency": "CNY"},
				"gateways": []string{"qianjimiao.wechat", "qianjimiao.alipay", "stripe.card"},
			})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(inertiaHTML(pageData{Component: "Invoices/Show", URL: "/invoices/1001", Version: "v1", Props: props})))
		case r.Method == http.MethodPost && r.URL.Path == "/invoices/1001/pay":
			w.Header().Set("X-Inertia-Location", site.URL+"/payment/qianjimiao/checkout/1001?auto=alipay")
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodGet && r.URL.Path == "/payment/qianjimiao/checkout/1001":
			if r.Header.Get("Cookie") == "" {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body>
				<form method="post" action="` + site.URL + `/payment/qianjimiao/launch/1001" data-qjm-channel="微信支付" data-qjm-host="open.qianjimiao.cn/intf/wpay.html">
					<input type="hidden" name="_token" value="csrf123">
					<input type="hidden" name="channel" value="微信支付">
				</form>
				<form method="post" action="` + site.URL + `/payment/qianjimiao/launch/1001" data-qjm-channel="支付宝" data-qjm-host="open.qianjimiao.cn/intf/wapzpay.html">
					<input type="hidden" name="_token" value="csrf123">
					<input type="hidden" name="channel" value="支付宝">
				</form>
			</body></html>`))
		case r.Method == http.MethodPost && r.URL.Path == "/payment/qianjimiao/launch/1001":
			if r.Header.Get("Cookie") == "" {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			_ = r.ParseForm()
			ch := r.FormValue("channel")
			launched = append(launched, ch)
			if ch == "支付宝" {
				http.Redirect(w, r, cashier.URL+"/pay/toPayFormSubmit.html?paras=1", http.StatusFound)
				return
			}
			http.Redirect(w, r, cashier.URL+"/pay/submit/wx1/", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()

	inst, _ := New(domain.Site{ID: "usvps24", Kind: Kind, BaseURL: site.URL})
	p := inst.(*Provider)
	client, _ := fetch.NewHTTPClient(0, "")
	sess, _ := fetch.NewSession(site.URL, []*http.Cookie{
		{Name: "cloud_session", Value: "secret-session", Path: "/"},
		{Name: "XSRF-TOKEN", Value: "xsrf123", Path: "/"},
	}, "test-ua")
	env := provider.Env{Client: client, Session: sess}

	// 自动模式应同时提取支付宝 + 微信双码
	res, err := p.ResolvePayQRs(context.Background(), env, provider.PayQRRequest{
		Result: domain.OrderResult{InvoiceID: "1001"},
	})
	if err != nil {
		t.Fatalf("ResolvePayQRs auto dual failed: %v", err)
	}
	if len(res.QRs) != 2 {
		t.Fatalf("expected 2 qrs (alipay + wechat), got %d: %+v", len(res.QRs), res.QRs)
	}
	if res.QRs[0].Kind != domain.PayQRAlipay || !res.QRs[0].Native || res.QRs[0].Content != "http://slb.qianjimiao.cn/redirect.images?t=11&shortCode=202612112341" || res.QRs[0].DeepLink == "" {
		t.Fatalf("unexpected alipay qr: %+v", res.QRs[0])
	}
	if res.QRs[1].Kind != domain.PayQRWechat || !res.QRs[1].Native || res.QRs[1].Content != cashier.URL+"/index/pay.waph5pay/pay/id/TY001.html?go=1" || res.QRs[1].ExpiresAt.IsZero() {
		t.Fatalf("unexpected wechat qr: %+v", res.QRs[1])
	}
	if externalGotCookie {
		t.Fatal("merchant cookie leaked to third-party cashier")
	}
	if len(launched) != 2 || launched[0] != "支付宝" || launched[1] != "微信支付" {
		t.Fatalf("expected alipay then wechat launch, got %v", launched)
	}

	// 显式只查微信时仅发起微信表单
	launched = nil
	wxOnly, err := p.ResolvePayQRs(context.Background(), env, provider.PayQRRequest{
		Result:  domain.OrderResult{InvoiceID: "1001"},
		Gateway: "qianjimiao.wechat",
	})
	if err != nil {
		t.Fatalf("ResolvePayQRs wechat-only failed: %v", err)
	}
	if len(wxOnly.QRs) != 1 || wxOnly.QRs[0].Kind != domain.PayQRWechat || len(launched) != 1 || launched[0] != "微信支付" {
		t.Fatalf("unexpected wechat-only result: qrs=%+v launched=%v", wxOnly.QRs, launched)
	}
}

func TestUSVPS24ResolvePayQRsWechatDeadChannelRetryAndNativeExtract(t *testing.T) {
	var externalGotCookie bool
	var wechatAttempts int

	// 模拟已关闭的上游端口（对应 收银台域名解析到本机、不可达）
	deadUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadUpstream.URL + "/sdkServer/prepay?u=123"
	deadUpstream.Close()

	var cashier *httptest.Server
	cashier = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			externalGotCookie = true
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/pay/alipay":
			_, _ = w.Write([]byte(`<html><body><img src="/wxcode.images?wxurl=http%3A%2F%2Fslb.qianjimiao.cn%2Fredirect.images%3Ft%3D11%26shortCode%3D202612112342" /></body></html>`))
		case "/channel-a/wx.html":
			// 微信 UA 访问时 302 跳到挂掉的上游通道
			if strings.Contains(r.Header.Get("User-Agent"), "MicroMessenger") {
				http.Redirect(w, r, deadURL, http.StatusFound)
				return
			}
			_, _ = w.Write([]byte(`<html><head><title>微信支付</title></head><body><script>var scanUrl = '` + cashier.URL + `/channel-a/wx.html'; var remaining = parseInt('820', 10);</script></body></html>`))
		case "/channel-b/payOrderTwo.do":
			// 模拟 收银台的大体积（>8 KiB）中转页，通过 onload="pay()" + getQrcode(url) 指向下一级出码页
			pad := strings.Repeat("<!-- pad -->", 900)
			_, _ = w.Write([]byte(`<html><head><title>微信支付</title></head><body onload="pay()">` + pad + `<script>
				var url = "` + cashier.URL + `/channel-b/wxpay_pc.php?genkey=TEST1";
				getQrcode(url);
				function pay() { var _url = "` + cashier.URL + `/channel-b/wxpay_pc.php?genkey=TEST1"; location.href=_url; }
			</script></body></html>`))
		case "/channel-b/wxpay_pc.php":
			_, _ = w.Write([]byte(`<html><body><script>var url = "weixin://wxpay/bizpayurl?pr=WX_NATIVE_OK"; getQrcode(url);</script></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cashier.Close()

	var site *httptest.Server
	site = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/invoices/1002":
			props, _ := json.Marshal(map[string]any{
				"invoice":  map[string]any{"id": 1002, "status": "unpaid", "total_cents": 18800, "currency": "CNY"},
				"gateways": []string{"qianjimiao.wechat", "qianjimiao.alipay"},
			})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(inertiaHTML(pageData{Component: "Invoices/Show", URL: "/invoices/1002", Version: "v1", Props: props})))
		case r.Method == http.MethodPost && r.URL.Path == "/invoices/1002/pay":
			w.Header().Set("X-Inertia-Location", site.URL+"/payment/qianjimiao/checkout/1002?auto=alipay")
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodGet && r.URL.Path == "/payment/qianjimiao/checkout/1002":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body>
				<form method="post" action="` + site.URL + `/payment/qianjimiao/launch/1002" data-qjm-channel="支付宝"><input type="hidden" name="channel" value="支付宝"></form>
				<form method="post" action="` + site.URL + `/payment/qianjimiao/launch/1002" data-qjm-channel="微信支付"><input type="hidden" name="channel" value="微信支付"></form>
			</body></html>`))
		case r.Method == http.MethodPost && r.URL.Path == "/payment/qianjimiao/launch/1002":
			_ = r.ParseForm()
			if r.FormValue("channel") == "支付宝" {
				http.Redirect(w, r, cashier.URL+"/pay/alipay", http.StatusFound)
				return
			}
			wechatAttempts++
			if wechatAttempts == 1 {
				http.Redirect(w, r, cashier.URL+"/channel-a/wx.html", http.StatusFound)
				return
			}
			http.Redirect(w, r, cashier.URL+"/channel-b/payOrderTwo.do", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()

	inst, _ := New(domain.Site{ID: "usvps24", Kind: Kind, BaseURL: site.URL})
	p := inst.(*Provider)
	client, _ := fetch.NewHTTPClient(0, "")
	sess, _ := fetch.NewSession(site.URL, []*http.Cookie{{Name: "cloud_session", Value: "secret"}}, "test-ua")
	res, err := p.ResolvePayQRs(context.Background(), provider.Env{Client: client, Session: sess}, provider.PayQRRequest{
		Result: domain.OrderResult{InvoiceID: "1002"},
	})
	if err != nil {
		t.Fatalf("ResolvePayQRs failed: %v", err)
	}
	if wechatAttempts != 2 {
		t.Fatalf("expected 2 wechat attempts (retry after dead channel A), got %d", wechatAttempts)
	}
	if externalGotCookie {
		t.Fatal("merchant cookie leaked to external cashier")
	}
	if len(res.QRs) != 2 {
		t.Fatalf("expected 2 qrs, got %+v", res.QRs)
	}
	if res.QRs[0].Kind != domain.PayQRAlipay || !res.QRs[0].Native {
		t.Fatalf("expected native alipay qr first, got %+v", res.QRs[0])
	}
	if res.QRs[1].Kind != domain.PayQRWechat || !res.QRs[1].Native || res.QRs[1].Content != "weixin://wxpay/bizpayurl?pr=WX_NATIVE_OK" {
		t.Fatalf("expected native weixin:// qr after retry, got %+v", res.QRs[1])
	}
}

func TestUSVPS24ResolvePayQRsWechatAllChannelsDeadAndProbeUpgrade(t *testing.T) {
	var allDead bool
	var cashier *httptest.Server
	cashier = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/pay/alipay":
			_, _ = w.Write([]byte(`<html><body><img src="/wxcode.images?wxurl=http%3A%2F%2Fslb.qianjimiao.cn%2Fredirect.images%3Ft%3D11%26shortCode%3D202612112343" /></body></html>`))
		case "/wx/dead":
			if strings.Contains(r.Header.Get("User-Agent"), "MicroMessenger") {
				if allDead {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Header().Set("Location", "weixin://wxpay/bizpayurl?pr=UPGRADED302")
				w.WriteHeader(http.StatusFound)
				return
			}
			_, _ = w.Write([]byte(`<html><head><title>微信支付</title></head><body><script>var scanUrl = '` + cashier.URL + `/wx/dead';</script></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cashier.Close()

	var site *httptest.Server
	site = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/invoices/1003":
			props, _ := json.Marshal(map[string]any{
				"invoice":  map[string]any{"id": 1003, "status": "unpaid"},
				"gateways": []string{"qianjimiao.wechat", "qianjimiao.alipay"},
			})
			_, _ = w.Write([]byte(inertiaHTML(pageData{Component: "Invoices/Show", URL: "/invoices/1003", Version: "v1", Props: props})))
		case r.Method == http.MethodPost && r.URL.Path == "/invoices/1003/pay":
			w.Header().Set("X-Inertia-Location", site.URL+"/payment/qianjimiao/checkout/1003")
			w.WriteHeader(http.StatusConflict)
		case r.Method == http.MethodGet && r.URL.Path == "/payment/qianjimiao/checkout/1003":
			_, _ = w.Write([]byte(`<html><body>
				<form method="post" action="` + site.URL + `/payment/qianjimiao/launch/1003" data-qjm-channel="支付宝"><input type="hidden" name="channel" value="支付宝"></form>
				<form method="post" action="` + site.URL + `/payment/qianjimiao/launch/1003" data-qjm-channel="微信支付"><input type="hidden" name="channel" value="微信支付"></form>
			</body></html>`))
		case r.Method == http.MethodPost && r.URL.Path == "/payment/qianjimiao/launch/1003":
			_ = r.ParseForm()
			if r.FormValue("channel") == "支付宝" {
				http.Redirect(w, r, cashier.URL+"/pay/alipay", http.StatusFound)
				return
			}
			http.Redirect(w, r, cashier.URL+"/wx/dead", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()

	inst, _ := New(domain.Site{ID: "usvps24", Kind: Kind, BaseURL: site.URL})
	p := inst.(*Provider)
	client, _ := fetch.NewHTTPClient(0, "")
	sess, _ := fetch.NewSession(site.URL, []*http.Cookie{{Name: "cloud_session", Value: "secret"}}, "test-ua")
	env := provider.Env{Client: client, Session: sess}

	// 场景 1：微信全部不可达 -> 自动模式保留支付宝不推坏码，显式选微信返回清晰中文报错
	allDead = true
	autoRes, err := p.ResolvePayQRs(context.Background(), env, provider.PayQRRequest{Result: domain.OrderResult{InvoiceID: "1003"}})
	if err != nil || len(autoRes.QRs) != 1 || autoRes.QRs[0].Kind != domain.PayQRAlipay {
		t.Fatalf("auto mode must keep alipay and drop dead wechat, got res=%+v err=%v", autoRes, err)
	}
	if _, err := p.ResolvePayQRs(context.Background(), env, provider.PayQRRequest{Result: domain.OrderResult{InvoiceID: "1003"}, Gateway: "qianjimiao.wechat"}); err == nil || !strings.Contains(err.Error(), "微信支付上游通道暂不可用") {
		t.Fatalf("explicit wechat must fail with clear error when all dead, got %v", err)
	}

	// 场景 2：微信 UA 探活返回 302 weixin:// -> 自动升级为原生微信码
	allDead = false
	upRes, err := p.ResolvePayQRs(context.Background(), env, provider.PayQRRequest{Result: domain.OrderResult{InvoiceID: "1003"}, Gateway: "qianjimiao.wechat"})
	if err != nil || len(upRes.QRs) != 1 || upRes.QRs[0].Content != "weixin://wxpay/bizpayurl?pr=UPGRADED302" {
		t.Fatalf("expected probe to upgrade 302 weixin://, got res=%+v err=%v", upRes, err)
	}
}

// invoiceSite 只有账单列表和账单页的假站点；extra 处理其余路径。
func invoiceSite(t *testing.T, invoices *[]map[string]any, extra http.HandlerFunc) (*Provider, provider.Env, string) {
	t.Helper()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/invoices" {
			props, _ := json.Marshal(map[string]any{"invoices": *invoices})
			_, _ = w.Write([]byte(inertiaHTML(pageData{Component: "Invoices/Index", URL: r.URL.Path, Version: "v1", Props: props})))
			return
		}
		for _, inv := range *invoices {
			if r.Method == http.MethodGet && r.URL.Path == fmt.Sprintf("/invoices/%v", inv["id"]) {
				props, _ := json.Marshal(map[string]any{"invoice": inv, "gateways": []string{"qianjimiao.alipay", "qianjimiao.wechat"}})
				_, _ = w.Write([]byte(inertiaHTML(pageData{Component: "Invoices/Show", URL: r.URL.Path, Version: "v1", Props: props})))
				return
			}
		}
		if extra != nil {
			extra(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(site.Close)
	inst, err := New(domain.Site{ID: "usvps24", Kind: Kind, BaseURL: site.URL})
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(0, "")
	sess, _ := fetch.NewSession(site.URL, []*http.Cookie{{Name: "laravel_session", Value: "x"}}, "test-ua")
	return inst.(*Provider), provider.Env{Client: client, Session: sess}, site.URL
}

func TestLookupInvoiceIDOnlyAcceptsCertainMatch(t *testing.T) {
	placed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	invoice := func(id, cents int, created string) map[string]any {
		return map[string]any{"id": id, "status": "unpaid", "total_cents": cents, "currency": "CNY", "created_at": created}
	}
	inWindow := placed.Add(10 * time.Second).Format(time.RFC3339)
	var invoices []map[string]any
	p, env, _ := invoiceSite(t, &invoices, nil)
	cases := []struct {
		name     string
		invoices []map[string]any
		cents    int64
		known    []string
		noTime   bool
		want     string
	}{
		{name: "single match", invoices: []map[string]any{invoice(1001, 1234, inWindow)}, cents: 1234, want: "1001"},
		{name: "no zone, utc", invoices: []map[string]any{invoice(1001, 1234, "2026-01-02 03:04:10")}, cents: 1234, want: "1001"},
		{name: "no zone, beijing", invoices: []map[string]any{invoice(1001, 1234, "2026-01-02 11:04:10")}, cents: 1234, want: "1001"},
		{name: "two candidates", invoices: []map[string]any{invoice(1001, 1234, inWindow), invoice(1002, 1234, inWindow)}, cents: 1234},
		{name: "the other one already paid", invoices: []map[string]any{{"id": 1001, "status": "paid", "total_cents": 1234, "currency": "CNY", "created_at": inWindow}, invoice(1002, 1234, inWindow)}, cents: 1234},
		{name: "other taken by another order", invoices: []map[string]any{invoice(1001, 1234, inWindow), invoice(1002, 1234, inWindow)}, cents: 1234, known: []string{"1002"}, want: "1001"},
		{name: "created after this order", invoices: []map[string]any{invoice(1002, 1234, placed.Add(time.Hour).Format(time.RFC3339))}, cents: 1234},
		{name: "unknown total", invoices: []map[string]any{invoice(1001, 99900, inWindow)}},
		{name: "unparsable time", invoices: []map[string]any{invoice(1001, 1234, "a year ago")}, cents: 1234},
		{name: "missing time", invoices: []map[string]any{invoice(1001, 1234, "")}, cents: 1234},
		{name: "unknown order time", invoices: []map[string]any{invoice(1001, 1234, inWindow)}, cents: 1234, noTime: true},
	}
	for _, tc := range cases {
		invoices = tc.invoices
		req := provider.PayQRRequest{
			Result:     domain.OrderResult{Total: domain.Money{Cents: tc.cents, Currency: "CNY"}},
			PlacedFrom: placed, PlacedTo: placed.Add(20 * time.Second), KnownInvoiceIDs: tc.known,
		}
		if tc.noTime {
			req.PlacedFrom, req.PlacedTo = time.Time{}, time.Time{}
		}
		if got := p.lookupInvoiceID(context.Background(), env, req); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// 支付通道不可用时站点会退回收银台页（Laravel back()）：每个通道最多提交一次，不能来回循环。
func TestLaunchBouncedBackToCheckoutIsNotResubmitted(t *testing.T) {
	launches := 0
	invoices := []map[string]any{{"id": 1001, "status": "unpaid", "total_cents": 1234, "currency": "CNY"}}
	p, env, _ := invoiceSite(t, &invoices, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/invoices/1001/pay":
			w.Header().Set("X-Inertia-Location", "/payment/qianjimiao/checkout/1001")
			w.WriteHeader(http.StatusConflict)
		case r.URL.Path == "/payment/qianjimiao/checkout/1001":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<form method="post" action="/payment/qianjimiao/launch/1001"><input name="channel" value="支付宝"></form>
				<form method="post" action="/payment/qianjimiao/launch/1001"><input name="channel" value="微信支付"></form>`))
		case r.URL.Path == "/payment/qianjimiao/launch/1001":
			launches++
			http.Redirect(w, r, "/payment/qianjimiao/checkout/1001", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := p.ResolvePayQRs(ctx, env, provider.PayQRRequest{Result: domain.OrderResult{InvoiceID: "1001"}})
	if err != nil || hasNativeQR(res.QRs) || launches != 2 {
		t.Fatalf("auto: launches=%d err=%v qrs=%+v", launches, err, res.QRs)
	}
	launches = 0
	_, err = p.ResolvePayQRs(ctx, env, provider.PayQRRequest{Result: domain.OrderResult{InvoiceID: "1001"}, Gateway: "qianjimiao.wechat"})
	if !errors.Is(err, errLaunchRejected) || launches != 1 {
		t.Fatalf("wechat: launches=%d err=%v", launches, err)
	}
}

// 已有外部收银台链接时也要先看账单状态，不能给已付清的账单再出二维码。
func TestPaidInvoiceGetsNoQRFromReusableCashier(t *testing.T) {
	invoices := []map[string]any{{"id": 1001, "status": "paid", "total_cents": 1234, "currency": "CNY"}}
	p, env, _ := invoiceSite(t, &invoices, nil)
	req := provider.PayQRRequest{Result: domain.OrderResult{InvoiceID: "1001", PayURL: "https://qr.alipay.com/bax1"}}
	if res, err := p.ResolvePayQRs(context.Background(), env, req); !errors.Is(err, provider.ErrInvoicePaid) || len(res.QRs) != 0 || res.InvoiceID != "1001" {
		t.Fatalf("paid: %v %+v", err, res)
	}
	invoices[0]["status"] = "cancelled"
	if _, err := p.ResolvePayQRs(context.Background(), env, req); !errors.Is(err, provider.ErrInvoiceClosed) {
		t.Fatalf("cancelled: %v", err)
	}
	invoices[0]["status"] = "processing" // 不认识的状态不拦
	if res, err := p.ResolvePayQRs(context.Background(), env, req); err != nil || len(res.QRs) != 1 {
		t.Fatalf("processing: %v %+v", err, res)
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

func TestCashierRequestsAreMarkedThirdPartyAndExpiredCodeIsReissued(t *testing.T) {
	cashier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<div data-qr="https://qr.alipay.com/bax_new"></div>`))
	}))
	defer cashier.Close()
	invoices := []map[string]any{{"id": 1001, "status": "unpaid", "total_cents": 1234, "currency": "CNY"}}
	p, env, siteURL := invoiceSite(t, &invoices, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Inertia-Location", cashier.URL+"/pay")
		w.WriteHeader(http.StatusConflict)
	})
	spy := &originSpy{Client: env.Client, site: siteURL, seen: map[bool]int{}}
	env.Client = spy
	old := domain.PayQR{Kind: domain.PayQRAlipay, Content: "https://qr.alipay.com/bax_old", Native: true, ExpiresAt: time.Now().Add(-time.Hour)}
	res, err := p.ResolvePayQRs(context.Background(), env, provider.PayQRRequest{Result: domain.OrderResult{InvoiceID: "1001", PayURL: old.Content, PayQRs: []domain.PayQR{old}}})
	if err != nil || len(res.QRs) != 1 || res.QRs[0].Content != "https://qr.alipay.com/bax_new" {
		t.Fatalf("expired code must be reissued: %v %+v", err, res)
	}
	if len(spy.bad) != 0 || spy.seen[true] == 0 || spy.seen[false] == 0 {
		t.Fatalf("wrong ThirdParty flag on %v (seen %v)", spy.bad, spy.seen)
	}
}
