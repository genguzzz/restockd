package sixclouds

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

const orderPage = `<main><form action="" method="POST"><input type="hidden" name="$ACTION_KEY" value="k1">
<input type="hidden" name="pid" value="170"><input type="radio" name="planSubId" value="92" checked><input type="radio" name="planSubId" value="95" disabled>
<label><input type="radio" name="cycle" value="monthly" checked><span>月付</span><span>¥50.00</span></label>
<label><input type="radio" name="cycle" value="annually"><span>年付</span><span>¥500.00</span><span>折合 ¥41.67/月</span></label>
<button type="button"><span>Debian</span><span>3 个版本</span></button><label><input type="radio" name="os" value="20"><span>13</span></label><label><input type="radio" name="os" value="13" checked><span>12</span></label>
<input name="rootpw"><input name="qty" value="1"><input name="promo"><input type="checkbox" name="accept"></form></main>`

type flowClient struct {
	get, post *fetch.Response
	sent      *fetch.Request
}

func (c *flowClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	if req.Method == http.MethodPost {
		c.sent = req
		return c.post, nil
	}
	return c.get, nil
}

func reply(url, body string) *fetch.Response {
	return &fetch.Response{StatusCode: 200, URL: "https://666clouds.com" + url, Body: []byte(body)}
}

func place(t *testing.T, client *flowClient, spec domain.OrderSpec) (domain.OrderResult, error) {
	t.Helper()
	inst, err := New(domain.Site{ID: "666clouds", Kind: Kind})
	if err != nil {
		t.Fatal(err)
	}
	return inst.(*Provider).PlaceOrder(context.Background(), provider.Env{Client: client}, spec)
}

func TestPlaceOrder(t *testing.T) {
	client := &flowClient{get: reply("/shop/170", orderPage), post: reply("/ordered?order=1&invoice=581893", "")}
	result, err := place(t, client, domain.OrderSpec{ProductID: "170-92", Cycle: domain.CycleAnnually, OS: "debian-13", Qty: 2})
	if err != nil || result.InvoiceID != "581893" || result.PayURL != "https://666clouds.com/pay/581893" || result.Total.Cents != 100000 {
		t.Fatalf("result: %+v %v", result, err)
	}
	body := string(client.sent.JSON)
	for _, want := range []string{"$ACTION_KEY\"\r\n\r\nk1\r\n", "\"os\"\r\n\r\n20\r\n", "\"cycle\"\r\n\r\nannually\r\n", "\"accept\"\r\n\r\non\r\n", "\"qty\"\r\n\r\n2\r\n"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in %s", want, body)
		}
	}
	if !strings.HasPrefix(client.sent.Header.Get("Content-Type"), "multipart/form-data; boundary=") {
		t.Fatalf("content type: %s", client.sent.Header.Get("Content-Type"))
	}
}

func TestOrderRefusals(t *testing.T) {
	sold := reply("/shop/170", `<main><p role="alert">该套餐库存不足</p></main>`)
	coupon := reply("/shop/170", `<main><p role="alert">优惠码无效</p></main>`)
	for name, tc := range map[string]struct {
		client *flowClient
		spec   domain.OrderSpec
		want   error
	}{
		"visitor":        {&flowClient{get: reply("/login", "")}, domain.OrderSpec{ProductID: "170-92"}, provider.ErrSessionExpired},
		"plan disabled":  {&flowClient{get: reply("/shop/170", orderPage)}, domain.OrderSpec{ProductID: "170-95"}, provider.ErrOutOfStock},
		"unknown cycle":  {&flowClient{get: reply("/shop/170", orderPage)}, domain.OrderSpec{ProductID: "170-92", Cycle: domain.CycleBiennially}, provider.ErrOrderRejected},
		"sold out":       {&flowClient{get: reply("/shop/170", orderPage), post: sold}, domain.OrderSpec{ProductID: "170-92"}, provider.ErrOutOfStock},
		"invalid coupon": {&flowClient{get: reply("/shop/170", orderPage), post: coupon}, domain.OrderSpec{ProductID: "170-92", Coupon: "x"}, provider.ErrCouponInvalid},
	} {
		if _, err := place(t, tc.client, tc.spec); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
