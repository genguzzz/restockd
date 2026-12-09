package whmcs

import (
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/solver"
)

func TestDetectCaptchaAddonConfig(t *testing.T) {
	// NovixLink（megabre_turnstile）：页面无 data-sitekey，配置注入在 window.novixCaptcha。
	body := `<html><head><script>window.dataLayer = window.dataLayer || [];</script>
<script>window.novixCaptcha = {"contexts":["login","checkoutCompletion"],"template":"lagom2","mode":"managed","siteKey":"0xSITE","responseField":"megabre_turnstile_response","providerField":"megabre_captcha_provider","hcaptchaEnabled":true,"initialProvider":"turnstile","strings":{"pending":"Verifying; please wait."}};</script>
</head><body><form id="frmCheckout"></form></body></html>`
	doc, _ := goquery.NewDocumentFromReader(strings.NewReader(body))
	captcha, ok := detectCaptcha(doc, []byte(body), captchaCheckout)
	if !ok || captcha.kind != solver.KindTurnstile || captcha.siteKey != "0xSITE" || captcha.action != captchaCheckout || captcha.field != "megabre_turnstile_response" || captcha.extra.Get("megabre_captcha_provider") != "turnstile" {
		t.Fatalf("addon config not detected: %+v ok=%v", captcha, ok)
	}
	if _, ok := detectCaptcha(doc, []byte(body), "submitTicket"); ok {
		t.Fatal("contexts outside the addon's list need no captcha")
	}
	plain := `<form><div class="cf-turnstile" data-sitekey="0xPLAIN"></div></form>`
	plainDoc, _ := goquery.NewDocumentFromReader(strings.NewReader(plain))
	if captcha, ok := detectCaptcha(plainDoc, []byte(plain), captchaLogin); !ok || captcha.siteKey != "0xPLAIN" || captcha.field != "cf-turnstile-response" {
		t.Fatalf("plain widget not detected: %+v", captcha)
	}
	none := `<form id="frmCheckout"></form><script>window.cfg = {"a":1};</script>`
	noneDoc, _ := goquery.NewDocumentFromReader(strings.NewReader(none))
	if _, ok := detectCaptcha(noneDoc, []byte(none), captchaCheckout); ok {
		t.Fatal("no captcha expected")
	}
}

func TestDetectCaptchaImage(t *testing.T) {
	body := `<html><body><form id="frmCheckout">
<img id="inputCaptchaImage" src="/includes/verifyimage.php" alt="验证码"/>
<input id="inputCaptcha" type="text" name="code"/>
</form></body></html>`
	doc, _ := goquery.NewDocumentFromReader(strings.NewReader(body))
	captcha, ok := detectCaptcha(doc, []byte(body), captchaCheckout)
	if !ok || captcha.kind != solver.KindImage || captcha.imageURL != "/includes/verifyimage.php" || captcha.field != "code" {
		t.Fatalf("image captcha not detected: %+v ok=%v", captcha, ok)
	}
}

func TestDetectFormCaptchaScopesSubmitAndPrefetchable(t *testing.T) {
	// 页首弹窗也有 .btn-recaptcha 时，目标表单必须取自己的提交按钮；且隐形 reCAPTCHA 不得预取。
	body := `<html><head><script>var recaptcha = {"siteKey":"6LKEY","apiObject":"grecaptcha"};</script></head><body>
<form id="modalLogin"><button id="modalSubmit" class="btn-recaptcha btn-recaptcha-invisible"></button></form>
<form id="mainLogin"><button id="login" class="btn-recaptcha btn-recaptcha-invisible"></button></form>
</body></html>`
	doc, _ := goquery.NewDocumentFromReader(strings.NewReader(body))
	captcha, ok := detectFormCaptcha(doc.Find("#mainLogin"), doc, []byte(body), captchaLogin)
	if !ok || captcha.submit != "#login" || !captcha.invisible || captcha.prefetchable() {
		t.Fatalf("unexpected form captcha: %+v ok=%v", captcha, ok)
	}
	// 带 data-sitekey 的隐形按钮也要识别出 submit 选择器。
	widget := `<form id="mainLogin"><button id="btnGo" class="g-recaptcha btn-recaptcha btn-recaptcha-invisible" data-sitekey="6LKEY" data-size="invisible"></button></form>`
	wdoc, _ := goquery.NewDocumentFromReader(strings.NewReader(widget))
	captcha, ok = detectFormCaptcha(wdoc.Find("#mainLogin"), wdoc, []byte(widget), captchaLogin)
	if !ok || captcha.submit != "#btnGo" || !captcha.invisible || captcha.prefetchable() {
		t.Fatalf("widget invisible captcha must keep submit selector: %+v ok=%v", captcha, ok)
	}
}
