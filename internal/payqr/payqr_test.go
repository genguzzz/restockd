package payqr

import (
	"bytes"
	"encoding/hex"
	"image/png"
	"strings"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
)

func TestEncodePNG(t *testing.T) {
	data, err := EncodePNG("https://qr.alipay.com/bax01234567890", 0)
	if err != nil {
		t.Fatalf("EncodePNG failed: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("invalid png: %v", err)
	}
	if img.Bounds().Dx() != DefaultPNGSize || img.Bounds().Dy() != DefaultPNGSize {
		t.Fatalf("unexpected dimensions: %v", img.Bounds())
	}

	if _, err := EncodePNG("javascript:alert(1)", 256); err == nil {
		t.Fatal("expected error for javascript: scheme")
	}
}

func TestExtractFromResponseNativeAndDeepLink(t *testing.T) {
	htmlBody := []byte(`
		<html><body>
		<script>
			var cfg = {"qrCodeUrl":"https:\/\/qr.alipay.com\/bax0987654321?t=1\u0026s=2"};
			makeCode('weixin://wxpay/bizpayurl?pr=AbCdEf123'),init();
		</script>
		</body></html>
	`)
	qrs := ExtractFromResponse("https://cashier.antom.com/pay/123", htmlBody, "https://www.dmit.io", "antom_alipay_cn")
	if len(qrs) != 2 {
		t.Fatalf("got %d qrs, want 2: %+v", len(qrs), qrs)
	}
	if qrs[0].Kind != domain.PayQRAlipay || !qrs[0].Native {
		t.Fatalf("first qr should be native alipay: %+v", qrs[0])
	}
	if qrs[0].Content != "https://qr.alipay.com/bax0987654321?t=1&s=2" {
		t.Fatalf("unexpected alipay content: %q", qrs[0].Content)
	}
	if !strings.HasPrefix(qrs[0].DeepLink, "alipays://platformapi/startapp?saId=10000007&qrcode=") {
		t.Fatalf("missing alipay deep link: %q", qrs[0].DeepLink)
	}
	if qrs[1].Kind != domain.PayQRWechat || !qrs[1].Native || qrs[1].Content != "weixin://wxpay/bizpayurl?pr=AbCdEf123" {
		t.Fatalf("second qr should be native wechat without trailing js chars: %+v", qrs[1])
	}
}

func TestNormalizeStripsMaliciousDeepLink(t *testing.T) {
	qrs := Normalize([]domain.PayQR{{
		Kind:     domain.PayQRCashier,
		Label:    "test",
		Content:  "https://checkout.stripe.com/c/pay/cs_123",
		DeepLink: "javascript:alert(document.cookie)",
	}})
	if len(qrs) != 1 || qrs[0].DeepLink != "" {
		t.Fatalf("malicious deep link must be stripped: %+v", qrs)
	}
	if SanitizeHTTPURL("javascript:alert(1)") != "" {
		t.Fatal("SanitizeHTTPURL must reject javascript:")
	}
}

func TestValidateFetchURLBlocksSSRF(t *testing.T) {
	for _, bad := range []string{
		"http://127.0.0.1:8191/v1",
		"http://169.254.169.254/latest/meta-data/",
		"http://192.168.1.1/",
		"http://10.0.0.1/",
		"http://localhost:8088/",
		"http://[::1]:8088/",
		"file:///etc/passwd",
	} {
		if _, err := ValidateFetchURL(bad, "https://www.dmit.io"); err == nil {
			t.Fatalf("expected SSRF block for %q", bad)
		}
	}
	// 合法公网域名放行
	if _, err := ValidateFetchURL("https://cashier.antom.com/pay/123", "https://www.dmit.io"); err != nil {
		t.Fatalf("expected valid public url, got %v", err)
	}
	// 本地 httptest 环回 baseURL 放行环回测试目标
	if _, err := ValidateFetchURL("http://127.0.0.1:54321/pay", "http://127.0.0.1:12345"); err != nil {
		t.Fatalf("expected loopback allowed for local test baseURL, got %v", err)
	}
}

func TestSpoofedDomainNotTreatedAsAlipay(t *testing.T) {
	if AlipayDeepLink("https://evil-alipay.com/phish") != "" {
		t.Fatal("spoofed domain must not generate alipay deep link")
	}
	qrs := ExtractFromResponse("https://evil-alipay.com/pay", []byte(`<html></html>`), "https://www.dmit.io", "")
	if len(qrs) != 1 || qrs[0].Label == "支付宝收银台" || qrs[0].DeepLink != "" {
		t.Fatalf("spoofed domain misclassified: %+v", qrs)
	}
}

func TestExtractFromResponseCashierFallback(t *testing.T) {
	qrs := ExtractFromResponse("https://pay.qianjimiao.example/order/9988", []byte(`<html><body>loading...</body></html>`), "https://usvps24.com", "qianjimiao.wechat")
	if len(qrs) != 1 {
		t.Fatalf("got %d qrs, want 1: %+v", len(qrs), qrs)
	}
	if qrs[0].Kind != domain.PayQRCashier || qrs[0].Native || qrs[0].Label != "微信收银台" {
		t.Fatalf("unexpected cashier qr: %+v", qrs[0])
	}
}

func TestFallbackFromPayURL(t *testing.T) {
	stripeQRs := FallbackFromPayURL("https://checkout.stripe.com/c/pay/cs_test_123", "https://usvps24.com", "stripe")
	if len(stripeQRs) != 1 || stripeQRs[0].Kind != domain.PayQRCashier || stripeQRs[0].Label != "Stripe 收银台" {
		t.Fatalf("unexpected stripe fallback: %+v", stripeQRs)
	}

	invQRs := FallbackFromPayURL("https://www.dmit.io/viewinvoice.php?id=1001", "https://www.dmit.io", "stripe_next")
	if len(invQRs) != 1 || invQRs[0].Kind != domain.PayQRInvoice || invQRs[0].Label != "账单付款页" {
		t.Fatalf("unexpected invoice fallback: %+v", invQRs)
	}
}

func TestIgnoreIncompleteAlipayTemplateAndExtractWechatScanURL(t *testing.T) {
	html := `<html><head><title>微信支付</title></head><body><script>
	var tpl1 = 'alipays://platformapi/startapp?appId=20000067&url=' + encodeURIComponent(x);
	var tpl2 = 'alipays://platformapi/startapp?appId=60000050&url=' + encodeURIComponent(y);
	var scanUrl = 'https://pay.example.cn/index/pay.waph5pay/pay/id/T0001.html?go=1';
	var remaining = parseInt('820', 10);
	</script></body></html>`
	qrs := ExtractFromResponse("https://pay.example.cn/index/pay.waph5pay/pay/id/T0001.html", []byte(html), "https://usvps24.com", "qianjimiao.wechat")
	if len(qrs) != 1 || qrs[0].Kind != domain.PayQRWechat || !qrs[0].Native || qrs[0].Content != "https://pay.example.cn/index/pay.waph5pay/pay/id/T0001.html?go=1" {
		t.Fatalf("expected single wechat scanUrl without broken alipay templates, got %+v", qrs)
	}
}

func TestQianjimiaoParasHexZeroHopDecode(t *testing.T) {
	inner := "qrtype=zfb&code_img_url=/wxcode.images?wxurl=http%3A%2F%2Fslb.qianjimiao.cn%2Fredirect.images%3Ft%3D11%26shortCode%3DABC123"
	u := "http://slb.qianjimiao.cn:80/pay/toPayFormSubmit.html?paras=" + hex.EncodeToString([]byte(inner))
	qrs := FallbackFromPayURL(u, "https://usvps24.com", "qianjimiao.alipay")
	if len(qrs) != 1 || qrs[0].Kind != domain.PayQRAlipay || !qrs[0].Native || qrs[0].Content != "http://slb.qianjimiao.cn/redirect.images?t=11&shortCode=ABC123" || qrs[0].DeepLink == "" {
		t.Fatalf("expected zero-hop alipay qr from paras hex, got %+v", qrs)
	}
}

func TestExtractCashierNextURLOnloadAndQrcode(t *testing.T) {
	pad := strings.Repeat("<!-- pad -->", 900) // > 8 KiB
	html := `<html><head><title>微信支付</title></head><body onload="pay()">` + pad + `
<script>
var url = "https://wxpay.example.cn/wxpay_pc.php?genkey=TEST1";
function getQrcode(url){ $("#qrImg").qrcode({text: decodeURIComponent(url)}); }
getQrcode(url);
function pay() {
    var _url = "https://wxpay.example.cn/wxpay_pc.php?genkey=TEST1";
    location.href=_url;
}
</script></body></html>`
	next := ExtractCashierNextURL([]byte(html), "http://cashier.example.cn/pay/payOrderTwo.do?order_no=1", "https://usvps24.com")
	if next != "https://wxpay.example.cn/wxpay_pc.php?genkey=TEST1" {
		t.Fatalf("expected next cashier url, got %q", next)
	}
	// 同源商家页面绝不提取跳转
	if got := ExtractCashierNextURL([]byte(html), "https://usvps24.com/invoices/1", "https://usvps24.com"); got != "" {
		t.Fatalf("same-origin merchant page must not extract next url, got %q", got)
	}
}

func TestAlipayPlusCashierSetsExpiryAndDeepLink(t *testing.T) {
	u := "https://g.alipayplus.com/page/checkout/mobile/index.html?cashierTransactionId=MOBILE_AC_CASHIER_TEST"
	qrs := FallbackFromPayURL(u, "https://www.dmit.io", "antom_alipay_cn")
	if len(qrs) != 1 || qrs[0].Kind != domain.PayQRCashier || qrs[0].DeepLink == "" || qrs[0].ExpiresAt.IsZero() {
		t.Fatalf("expected alipayplus cashier with deep link and expiry, got %+v", qrs)
	}
}

// 付款链接里常见 notify_url / timestamp / paras 等参数，不能被当成不带分号的 HTML 实体改坏。
func TestCleanPayURLKeepsQueryNames(t *testing.T) {
	want := "https://pay.example.cn/submit?pid=1&notify_url=a&timestamp=2&paras=3&copy=4&region=5"
	if got := SanitizeHTTPURL(want); got != want {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeHTTPURL(strings.ReplaceAll(want, "&", "&amp;")); got != want {
		t.Fatalf("escaped: got %q", got)
	}
	qrs := FallbackFromPayURL(want, "https://shop.example", "epay")
	if len(qrs) != 1 || qrs[0].Content != want {
		t.Fatalf("got %+v", qrs)
	}
}

// 超长链接装不进二维码，但仍是有效的付款链接。
func TestLongPayURLKeptButNotEncoded(t *testing.T) {
	long := "https://pay.example.cn/?sign=" + strings.Repeat("a", maxContentBytes)
	if SanitizeHTTPURL(long) != long {
		t.Fatal("long pay url must be kept")
	}
	if qrs := FallbackFromPayURL(long, "https://shop.example", ""); len(qrs) != 0 {
		t.Fatalf("too long for a qr code: %+v", qrs)
	}
}
