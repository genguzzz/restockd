package netcup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

// fakeShop 商店页、商品详情页 + 购物车 API。夹具里的商品号 6287 替换成实际加购的商品号。
type fakeShop struct {
	t         *testing.T
	server    *httptest.Server
	productID string
	detail    map[string]any
	voucher   string
	carts     int
}

func newFakeShop(t *testing.T) *fakeShop {
	f := &fakeShop{t: t}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeShop) serve(w http.ResponseWriter, r *http.Request) {
	cart := func(name string) {
		body := strings.ReplaceAll(string(readFixture(f.t, name)), "6287", f.productID)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
	switch {
	case r.URL.Path == "/en/server/vps":
		_, _ = w.Write(readFixture(f.t, "vps.html"))
	case r.URL.Path == "/en/server/vps/vps-500-g12.5-iv-24m-eu":
		_, _ = w.Write(readFixture(f.t, "product.html"))
	case r.URL.Path == "/api/shop/cart" && r.Method == http.MethodPost:
		var payload struct {
			Item struct {
				ProductID   json.Number `json:"productId"`
				Type        string      `json:"type"`
				VoucherCode string      `json:"voucherCode"`
			} `json:"item"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if payload.Item.Type == "voucher" {
			if payload.Item.VoucherCode != "GOOD" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"error":true,"statusCode":400,"message":"[POST] upstream 400","data":{"success":false,"errors":[{"code":"cartError","message":"The voucher code is not valid."}]}}`)
				return
			}
			f.voucher = payload.Item.VoucherCode
			cart("cart_add.json")
			return
		}
		if _, err := r.Cookie("cartId"); err == nil {
			f.t.Errorf("cart should start empty")
		}
		f.carts++
		f.productID = payload.Item.ProductID.String()
		http.SetCookie(w, &http.Cookie{Name: "cartId", Value: "995876", Path: "/"})
		cart("cart_add.json")
	case r.URL.Path == "/api/shop/order/cart/995876/item/1765219/detail":
		_ = json.NewDecoder(r.Body).Decode(&f.detail)
		_, _ = fmt.Fprint(w, `{"success":true,"errors":[],"result":{"id":1,"type":"serverNetwork","serverNetwork":{"ipv4":1,"ipv6":1}}}`)
	case r.URL.Path == "/api/shop/order/cart/995876/item":
		cart("cart_items.json")
	default:
		http.NotFound(w, r)
	}
}

func newShopEnv(t *testing.T, f *fakeShop) (*Provider, provider.Env) {
	site := domain.Site{ID: "netcup", Kind: Kind, BaseURL: f.server.URL}
	inst, err := provider.New(site)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(f.server.URL, nil, "")
	return inst.(*Provider), provider.Env{Site: site, Client: client, Session: session}
}

func TestDryRunCart(t *testing.T) {
	f := newFakeShop(t)
	p, env := newShopEnv(t, f)
	spec := domain.OrderSpec{ProductID: "vps-500-g12.5-iv-nue", Cycle: domain.CycleBiennially, DryRun: true}
	result, err := p.PlaceOrder(context.Background(), env, spec)
	if err != nil {
		t.Fatal(err)
	}
	// 夹具：netPrice 9.85 + IPv4 0.50，计费 24 个月 → 248.40 EUR。
	if result.Total.Cents != 24840 || result.Total.Currency != "EUR" || !strings.Contains(result.Message, "dry run") {
		t.Fatalf("result: %+v", result)
	}
	if f.productID != "6100" {
		t.Fatalf("shop product id = %q, want 6100 (24M NUE from the product page)", f.productID)
	}
	if net, _ := f.detail["serverNetwork"].(map[string]any); net["ipv4"] != float64(1) || f.detail["type"] != "serverNetwork" {
		t.Fatalf("detail: %v", f.detail)
	}

	// 第二次干跑从新购物车开始；优惠码有效。
	spec.Coupon = "GOOD"
	quote, err := p.Quote(context.Background(), env, spec)
	if err != nil || !quote.CouponValid || f.voucher != "GOOD" || f.carts != 2 {
		t.Fatalf("quote: %+v err=%v carts=%d", quote, err, f.carts)
	}
}

func TestCouponAndRealOrderRejected(t *testing.T) {
	f := newFakeShop(t)
	p, env := newShopEnv(t, f)
	_, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "vps-500-g12.5-iv-nue", Cycle: domain.CycleMonthly, Coupon: "BAD", DryRun: true})
	if !errors.Is(err, provider.ErrCouponInvalid) || !strings.Contains(err.Error(), "not valid") {
		t.Fatalf("coupon: %v", err)
	}
	_, err = p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "vps-500-g12.5-iv-nue", Cycle: domain.CycleMonthly})
	if !errors.Is(err, provider.ErrNotSupported) {
		t.Fatalf("real order: %v", err)
	}
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "vps-500-g12.5-iv-ams", DryRun: true}); !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("sold out: %v", err)
	}
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "vps-500-g12.5-iv-nue", Cycle: domain.CycleQuarterly, DryRun: true}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("cycle: %v", err)
	}
}
