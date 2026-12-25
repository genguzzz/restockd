package whmcs

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

const portalOrderPage = `<main><form method="get"><label for="o41">China Premium</label><select id="o41" name="o41"><option value="93" selected>none</option><option value="94">AS9929 (+$10.00 USD)</option></select></form>
<aside><table><tbody><tr><td>LAX-STARTER</td><td class="num">$20.00 USD</td></tr>DISCOUNT</tbody><tfoot><tr class="total"><td>Due today</td><td class="num">TOTAL</td></tr></tfoot></table>
<form id="order-form" method="post" action="/account/order/21"><input type="hidden" name="csrf" value="c"><input type="hidden" name="cycle" value="monthly">
<select name="method"><option value="binancepay">Binance Pay</option><option value="Nihaopay">Alipay (+5%)</option></select><input type="checkbox" name="tos" required></form></aside></main>`

type portalClient struct {
	order string
	done  string
	reqs  []*fetch.Request
}

func (c *portalClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	c.reqs = append(c.reqs, req)
	resp := &fetch.Response{StatusCode: 200, URL: req.URL}
	switch {
	case strings.Contains(req.URL, "/store/"):
		resp.Body = []byte(`<article class="plan"><span data-stock-pid="21"></span></article>`)
	case req.Method == http.MethodPost:
		resp.Body = []byte(c.done)
	default:
		resp.Body = []byte(c.order)
	}
	return resp, nil
}

func portalPlace(t *testing.T, client *portalClient, spec domain.OrderSpec) (domain.OrderResult, error) {
	t.Helper()
	inst, err := New(domain.Site{ID: "sixtynet", BaseURL: "https://sixtynet.net", Config: map[string]string{configGroups: "lax"}})
	if err != nil {
		t.Fatal(err)
	}
	return inst.(*Provider).PlaceOrder(context.Background(), provider.Env{Client: client}, spec)
}

func TestPortalOrder(t *testing.T) {
	plain := strings.NewReplacer("DISCOUNT", "", "TOTAL", "$20.00 USD").Replace(portalOrderPage)
	discounted := strings.NewReplacer("DISCOUNT", `<tr><td>Discount</td><td class="num">-$4.00 USD</td></tr>`, "TOTAL", "$16.00 USD").Replace(portalOrderPage)
	done := `<main><p>Invoice #11568 · $21.00 USD</p><form id="pay-form" data-back="/account/invoices/11568"></form></main>`

	client := &portalClient{order: discounted, done: done}
	result, err := portalPlace(t, client, domain.OrderSpec{ProductID: "21", Cycle: "monthly", Coupon: "OK", Options: map[string]string{"China Premium": "AS9929"}})
	if err != nil || result.InvoiceID != "11568" || result.Total.Cents != 2100 || result.PayURL != "https://sixtynet.net/account/invoices/11568" {
		t.Fatalf("result: %+v %v", result, err)
	}
	sent := client.reqs[len(client.reqs)-1]
	if sent.Form.Get("method") != "Nihaopay" || sent.Form.Get("tos") != "on" || sent.Form.Get("csrf") != "c" {
		t.Fatalf("form: %v", sent.Form)
	}
	if priced := client.reqs[len(client.reqs)-2].URL; !strings.Contains(priced, "o41=94") || !strings.Contains(priced, "promo=OK") {
		t.Fatalf("selection: %s", priced)
	}
	if _, err := portalPlace(t, &portalClient{order: plain}, domain.OrderSpec{ProductID: "21", Coupon: "BAD"}); !errors.Is(err, provider.ErrCouponInvalid) {
		t.Fatalf("coupon: %v", err)
	}
	sold := &portalClient{order: `<main><p class="alert">This plan is sold out right now.</p></main>`}
	if _, err := portalPlace(t, sold, domain.OrderSpec{ProductID: "25"}); !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("sold out: %v", err)
	}
}

func TestScriptInsertedTurnstile(t *testing.T) {
	body := []byte(`jQuery("form").before('<div class="cf-turnstile" data-sitekey="0xKEY" data-theme="auto"></div>');`)
	if captcha, ok := scriptTurnstile(body); !ok || captcha.siteKey != "0xKEY" {
		t.Fatalf("captcha: %+v %v", captcha, ok)
	}
}
