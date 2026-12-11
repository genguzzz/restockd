package hkcloudx

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

// routeClient 按「方法 + URL」返回预设响应，记录全部请求。
type routeClient struct {
	routes map[string]*fetch.Response
	reqs   []*fetch.Request
}

func (c *routeClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	c.reqs = append(c.reqs, req)
	resp, ok := c.routes[req.Method+" "+req.URL]
	if !ok {
		return &fetch.Response{StatusCode: http.StatusNotFound, URL: req.URL}, nil
	}
	return resp, nil
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/hkcloudx/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func page(t *testing.T, name, finalURL string) *fetch.Response {
	return &fetch.Response{StatusCode: http.StatusOK, Body: fixture(t, name), URL: finalURL}
}

func newProvider(t *testing.T) *Provider {
	t.Helper()
	inst, err := New(domain.Site{ID: "hkcloudx", Kind: Kind, BaseURL: "https://my.hkcloudx.com"})
	if err != nil {
		t.Fatal(err)
	}
	return inst.(*Provider)
}

const base = "https://my.hkcloudx.com"

func TestDryRunResolvesPIDAndFillsForm(t *testing.T) {
	p := newProvider(t)
	client := &routeClient{routes: map[string]*fetch.Response{
		"GET " + base + "/order":     page(t, "order.html", base+"/order"),
		"GET " + base + "/order/273": page(t, "order_273.html", base+"/order/273"),
	}}
	env := provider.Env{Client: client}
	spec := domain.OrderSpec{ProductID: "香港云主机-Intel-2H2G", Cycle: domain.CycleAnnually, OS: "Ubuntu 24.04", Hostname: "hk box_1", DryRun: true, Qty: 1}
	result, err := p.PlaceOrder(context.Background(), env, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.Total != (domain.Money{Cents: 4000, Currency: "USD"}) || result.InvoiceID != "" {
		t.Fatalf("result = %+v", result)
	}
	for _, req := range client.reqs {
		if req.Method == http.MethodPost {
			t.Fatalf("dry run must not submit: %s", req.URL)
		}
	}
	// 第二次直接用目录里记下的 pid，不再拉目录页。
	client.reqs = nil
	quote, err := p.Quote(context.Background(), env, domain.OrderSpec{ProductID: "香港云主机-Intel-2H2G", Coupon: "X"})
	if err != nil {
		t.Fatal(err)
	}
	if len(client.reqs) != 1 || quote.Total.Cents != 400 || quote.CouponValid {
		t.Fatalf("quote = %+v, reqs = %d", quote, len(client.reqs))
	}

	form, err := parseOrderForm(fixture(t, "order_273.html"), base+"/order/273")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := form.fill(spec); err != nil {
		t.Fatal(err)
	}
	want := url.Values{"csrf": {"testcsrftoken0123456789abcdef"}, "months": {"12"}, "os": {"ubuntu2404"}, "label": {"hk-box-1"}, "ssh_key": {""}}
	if form.values.Encode() != want.Encode() {
		t.Fatalf("form = %v", form.values)
	}
}

func TestPlaceOrderSubmitsAndReadsInvoice(t *testing.T) {
	p := newProvider(t)
	client := &routeClient{routes: map[string]*fetch.Response{
		"GET " + base + "/order/273":  page(t, "order_273.html", base+"/order/273"),
		"POST " + base + "/order/273": {StatusCode: http.StatusOK, Body: []byte(`<html><main><h1>账单 #1234</h1></main></html>`), URL: base + "/invoices/1234"},
	}}
	result, err := p.PlaceOrder(context.Background(), provider.Env{Client: client}, domain.OrderSpec{ProductID: "273", SSHKey: "ssh-ed25519 AAAA test"})
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceID != "1234" || result.PayURL != base+"/invoices/1234" || result.Total.Cents != 400 {
		t.Fatalf("result = %+v", result)
	}
	post := client.reqs[len(client.reqs)-1]
	if post.Form.Get("ssh_key") != "ssh-ed25519 AAAA test" || post.Form.Get("months") != "1" || post.Header.Get("Origin") != base {
		t.Fatalf("post = %+v", post)
	}
}

func TestPlaceOrderRejectedAndSessionExpired(t *testing.T) {
	p := newProvider(t)
	client := &routeClient{routes: map[string]*fetch.Response{
		"GET " + base + "/order/273":  page(t, "order_273.html", base+"/order/273"),
		"POST " + base + "/order/273": {StatusCode: http.StatusOK, Body: []byte(`<main><div class="alert alert--warn notice">公告</div><div class="alert alert--error">该套餐库存不足</div></main>`), URL: base + "/order/273"},
	}}
	if _, err := p.PlaceOrder(context.Background(), provider.Env{Client: client}, domain.OrderSpec{ProductID: "273"}); !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("want out of stock, got %v", err)
	}
	expired := &routeClient{routes: map[string]*fetch.Response{
		"GET " + base + "/order/273": page(t, "login_failed.html", base+"/login"),
	}}
	if _, err := p.PlaceOrder(context.Background(), provider.Env{Client: expired}, domain.OrderSpec{ProductID: "273", DryRun: true}); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("want session expired, got %v", err)
	}
}

func TestLoginAndCheckSession(t *testing.T) {
	p := newProvider(t)
	client := &routeClient{routes: map[string]*fetch.Response{
		"GET " + base + "/login":   page(t, "login_failed.html", base+"/login"),
		"POST " + base + "/login":  page(t, "account.html", base+"/services"),
		"GET " + base + "/account": page(t, "account.html", base+"/account"),
	}}
	info, err := p.Login(context.Background(), provider.Env{Client: client}, domain.Credentials{Username: "a@b.c", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "user+hk01@example.com" || info.Balance == nil || *info.Balance != (domain.Money{Currency: "USD"}) {
		t.Fatalf("info = %+v", info)
	}
	post := client.reqs[1]
	if post.Form.Get("email") != "a@b.c" || post.Header.Get("Referer") != base+"/login" {
		t.Fatalf("login post = %+v", post)
	}

	failed := &routeClient{routes: map[string]*fetch.Response{
		"GET " + base + "/login":  page(t, "login_failed.html", base+"/login"),
		"POST " + base + "/login": {StatusCode: http.StatusUnauthorized, Body: fixture(t, "login_failed.html"), URL: base + "/login"},
	}}
	if _, err := p.Login(context.Background(), provider.Env{Client: failed}, domain.Credentials{Username: "a@b.c", Password: "bad"}); !errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("want login failed, got %v", err)
	}
}
