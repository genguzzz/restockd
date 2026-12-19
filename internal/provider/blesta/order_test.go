package blesta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// fakeShop 按 LowEndRack 实测（2026-12-10）的页面结构模拟 Blesta 订单流程：
// 配置页只有 pricing_id + 主机名（须是完整域名）；无货时加购物车被移出；购物车页有优惠码 / 退出 / 结算三个表单。
type fakeShop struct {
	mu        sync.Mutex
	inStock   bool
	loggedIn  bool
	cart      []string // 购物车里的 pricing_id
	removed   bool     // 上次加购物车时因无货被移出
	hostnames []string
	checkouts int
	removes   int
	// ajaxCheckout 购物车页不带结算表单，由 cart.js 从 /order/signup/index/order 拉（VPS.Taxi 实测 2026-12-19）。
	ajaxCheckout bool
	// gatewayStep 结算后停在支付方式页，不选网关提交也会建单但页面报错（VPS.Taxi 实测 2026-12-19）。
	gatewayStep bool
	orders      []string // 订单历史里的订单号，新的在前
	hideOrders  bool     // 订单历史不显示任何订单
}

func (s *fakeShop) ordersPage() string {
	var b strings.Builder
	b.WriteString(`<html><body>` + logoutForm + `<table id="orders"><thead><tr><th>Plan</th><th>Order #</th><th>Status</th><th>Invoice #</th><th>Total</th></tr></thead><tbody>`)
	for i, number := range s.orders {
		if s.hideOrders {
			break
		}
		fmt.Fprintf(&b, `<tr><td>…</td><td>%s</td><td>Accepted</td><td>INV-%d</td><td>$3.99</td></tr>`, number, 5000+len(s.orders)-i)
	}
	b.WriteString(`</tbody></table></body></html>`)
	return b.String()
}

const logoutForm = `<form method="post" action="/client/logout"><input type="hidden" name="_csrf_token" value="c"></form>`

func (s *fakeShop) cartPage() string {
	var b strings.Builder
	b.WriteString(`<html><head><title>Dedicated and Virtual Private Servers | LowEndRack</title></head><body>`)
	if s.loggedIn {
		b.WriteString(logoutForm)
	}
	if s.removed {
		b.WriteString(`<div class="alert alert-danger">× Some items have been removed from your cart because of package restrictions</div>`)
	}
	b.WriteString(`<table class="table">`)
	total := 0
	for i, id := range s.cart {
		fmt.Fprintf(&b, `<tr><td>2TB VPS (%s)</td><td><a href="/order/cart/remove/order/%d/">Remove</a></td></tr>`, id, i)
		total += 399
	}
	fmt.Fprintf(&b, `</table><p>Subtotal: $%d.%02d</p><p>Total Due Today: $%d.%02d</p>`, total/100, total%100, total/100, total%100)
	b.WriteString(`<form method="post" action="/order/cart/applycoupon/order"><input type="hidden" name="_csrf_token" value="c"><input name="coupon"></form>`)
	if s.ajaxCheckout {
		b.WriteString(`<div id="create-account"></div></body></html>`)
		return b.String()
	}
	b.WriteString(`<form method="post" action="/order/checkout/index/order"><input type="hidden" name="_csrf_token" value="c"><input type="hidden" name="set_vars" value="true"><input type="checkbox" name="agree_tos" value="true"></form>`)
	b.WriteString(`</body></html>`)
	return b.String()
}

func (s *fakeShop) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case r.URL.Path == "/client/":
			if !s.loggedIn {
				http.Redirect(w, r, "/client/login/", http.StatusFound)
				return
			}
			fmt.Fprint(w, `<html><body><nav class="navbar"><a class="dropdown-toggle" href="/client/"><i class="fa-user"></i> Gu Gu</a></nav>`+logoutForm+`</body></html>`)
		case r.URL.Path == "/client/login/":
			fmt.Fprint(w, `<html><body><form><input name="username"><input type="password" name="password"></form></body></html>`)
		case r.URL.Path == "/order/cart/index/order":
			fmt.Fprint(w, s.cartPage())
			s.removed = false
		case r.URL.Path == "/order/orders/":
			fmt.Fprint(w, s.ordersPage())
		case r.URL.Path == "/client/invoices/":
			fmt.Fprintf(w, `<html><body>`+logoutForm+`<table id="invoices"><tbody><tr><td>INV-%d</td><td><a href="/client/pay/method/%d/">Pay</a></td></tr></tbody></table></body></html>`, 5000+len(s.orders), 4000+len(s.orders))
		case r.URL.Path == "/order/checkout/index/order" && r.Method == http.MethodPost && s.gatewayStep:
			r.ParseForm()
			if r.PostForm.Get("set_vars") != "" {
				fmt.Fprint(w, `<html><body>`+logoutForm+`<form method="post" action="/order/checkout/index/order"><input type="hidden" name="_csrf_token" value="c"><input type="radio" name="gateway" value="10"> Alipay <input type="radio" name="gateway" value="3"> Crypto</form></body></html>`)
				return
			}
			s.checkouts++
			s.cart = nil
			s.orders = append([]string{fmt.Sprintf("6b2677%d", len(s.orders))}, s.orders...)
			fmt.Fprint(w, `<html><body>`+logoutForm+`<div class="alert alert-danger">× You must select a method of payment in order to continue.</div></body></html>`)
		case r.URL.Path == "/order/signup/index/order":
			if r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
				t.Errorf("signup fragment without XHR header")
			}
			fragment := `<div>` + logoutForm + `<form method="post" action="/order/checkout/index/order"><input type="hidden" name="_csrf_token" value="c"><input type="hidden" name="set_vars" value="true"><input type="checkbox" name="agree_tos" value="true"></form></div>`
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(fragment)
		case strings.HasPrefix(r.URL.Path, "/order/cart/remove/order/"):
			s.removes++
			if len(s.cart) > 0 {
				s.cart = s.cart[1:]
			}
			http.Redirect(w, r, "/order/cart/index/order", http.StatusFound)
		case r.URL.Path == "/order/config/index/order/" && r.Method == http.MethodGet:
			fmt.Fprint(w, `<html><body><form method="post" action="/order/config/index/order/?group_id=5&amp;pricing_id=12">
<input type="hidden" name="_csrf_token" value="c"><select name="pricing_id"><option value="12" data-period="1 Month @ " selected="selected">1 Month @ $3.99</option><option value="13" data-period="1 Year @ ">1 Year @ $39.99</option></select>
<input type="hidden" name="group_id" value="5"><input type="hidden" name="uuid" value=""><input type="text" name="proxmox_hostname" value=""><button type="submit">Continue</button></form></body></html>`)
		case r.URL.Path == "/order/config/index/order/" && r.Method == http.MethodPost:
			r.ParseForm()
			host := r.PostForm.Get("proxmox_hostname")
			s.hostnames = append(s.hostnames, host)
			if !strings.Contains(host, ".") {
				fmt.Fprint(w, `<html><body><div class="alert alert-danger">× The hostname appears to be invalid.</div><form><select name="pricing_id"></select></form></body></html>`)
				return
			}
			if s.inStock {
				s.cart = append(s.cart, r.PostForm.Get("pricing_id"))
			} else {
				s.removed = true
			}
			http.Redirect(w, r, "/order/cart/index/order", http.StatusFound)
		case r.URL.Path == "/order/checkout/index/order" && r.Method == http.MethodPost:
			r.ParseForm()
			if r.PostForm.Get("agree_tos") == "" {
				t.Errorf("checkout without agree_tos: %v", r.PostForm)
			}
			s.checkouts++
			s.cart = nil
			http.Redirect(w, r, "/client/pay/method/4321/", http.StatusFound)
		case r.URL.Path == "/client/pay/method/4321/":
			fmt.Fprint(w, `<html><head><title>Pay Invoice | LowEndRack</title></head><body>`+logoutForm+`<h3>Invoice #4321</h3></body></html>`)
		default:
			http.NotFound(w, r)
		}
	})
}

func newOrderEnv(t *testing.T, shop *fakeShop) (*Provider, provider.Env, func()) {
	t.Helper()
	server := httptest.NewServer(shop.handler(t))
	instance, err := New(domain.Site{ID: "ler", Kind: Kind, BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	p := instance.(*Provider)
	p.rememberGroups([]domain.Product{{ID: "12", Group: "5", Prices: []domain.Price{{Cycle: domain.CycleMonthly, RefID: "12"}, {Cycle: domain.CycleAnnually, RefID: "13"}}}})
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	return p, provider.Env{Site: domain.Site{ID: "ler", BaseURL: server.URL}, Client: client, Session: session}, server.Close
}

func TestPlaceOrderOutOfStock(t *testing.T) {
	shop := &fakeShop{loggedIn: true}
	p, env, done := newOrderEnv(t, shop)
	defer done()
	_, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Cycle: domain.CycleMonthly, Qty: 1})
	if !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("want ErrOutOfStock, got %v", err)
	}
	if shop.checkouts != 0 {
		t.Fatal("must not check out")
	}
	// 主机名没给：补成完整域名（「gugu-test」这种会被站点拒绝）。
	if len(shop.hostnames) != 1 || !strings.HasSuffix(shop.hostnames[0], ".example.com") {
		t.Fatalf("hostname: %v", shop.hostnames)
	}
}

func TestPlaceOrderDryRunEmptiesCart(t *testing.T) {
	shop := &fakeShop{loggedIn: true, inStock: true, cart: []string{"leftover"}}
	p, env, done := newOrderEnv(t, shop)
	defer done()
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Cycle: domain.CycleMonthly, Hostname: "gugu", Qty: 1, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.Total.Cents != 399 || shop.checkouts != 0 {
		t.Fatalf("dry run: %+v checkouts=%d", result, shop.checkouts)
	}
	// 残留的 leftover 先被清掉，试下单后购物车也清空。
	if len(shop.cart) != 0 || shop.removes != 2 {
		t.Fatalf("cart %v, removes %d", shop.cart, shop.removes)
	}
	if shop.hostnames[0] != "gugu.example.com" {
		t.Fatalf("hostname: %v", shop.hostnames)
	}
}

func TestPlaceOrderChecksOut(t *testing.T) {
	shop := &fakeShop{loggedIn: true, inStock: true}
	p, env, done := newOrderEnv(t, shop)
	defer done()
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Cycle: domain.CycleMonthly, Hostname: "vps1.example.org", Qty: 1})
	if err != nil {
		t.Fatal(err)
	}
	if shop.checkouts != 1 || result.InvoiceID != "4321" || !strings.HasSuffix(result.PayURL, "/client/pay/method/4321/") || result.Total.Cents != 399 {
		t.Fatalf("result %+v checkouts=%d", result, shop.checkouts)
	}
}

func TestPlaceOrderAjaxCheckoutForm(t *testing.T) {
	shop := &fakeShop{loggedIn: true, inStock: true, ajaxCheckout: true}
	p, env, done := newOrderEnv(t, shop)
	defer done()
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Cycle: domain.CycleMonthly, Hostname: "vps1.example.org", Qty: 1, DryRun: true}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Cycle: domain.CycleMonthly, Hostname: "vps1.example.org", Qty: 1})
	if err != nil {
		t.Fatal(err)
	}
	if shop.checkouts != 1 || result.InvoiceID != "4321" {
		t.Fatalf("result %+v checkouts=%d", result, shop.checkouts)
	}
}

func TestPlaceOrderReconcilesWithOrderHistory(t *testing.T) {
	shop := &fakeShop{loggedIn: true, inStock: true, gatewayStep: true, orders: []string{"6b2600old"}}
	p, env, done := newOrderEnv(t, shop)
	defer done()
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Cycle: domain.CycleMonthly, Hostname: "vps1.example.org", Qty: 1})
	if err != nil {
		t.Fatal(err)
	}
	if shop.checkouts != 1 || result.OrderID != "6b26771" || result.InvoiceID != "4002" || !strings.HasSuffix(result.PayURL, "/client/pay/method/4002/") {
		t.Fatalf("result %+v checkouts=%d", result, shop.checkouts)
	}
}

// 结算后报错且订单历史里没有新单：包装成 ErrOrderRejected，引擎不重试（重试会重复下单）。
func TestPlaceOrderCheckoutErrorIsPermanent(t *testing.T) {
	shop := &fakeShop{loggedIn: true, inStock: true, gatewayStep: true, hideOrders: true}
	p, env, done := newOrderEnv(t, shop)
	defer done()
	_, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Cycle: domain.CycleMonthly, Hostname: "vps1.example.org", Qty: 1})
	if !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("want ErrOrderRejected, got %v", err)
	}
}

// 数量 2：Blesta 每次配置只加一件，要配置两次。
func TestPlaceOrderQuantity(t *testing.T) {
	shop := &fakeShop{loggedIn: true, inStock: true}
	p, env, done := newOrderEnv(t, shop)
	defer done()
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Cycle: domain.CycleMonthly, Qty: 2, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(shop.hostnames) != 2 || result.Total.Cents != 798 {
		t.Fatalf("want 2 packages / $7.98, got %d hostnames, %+v", len(shop.hostnames), result)
	}
}

func TestPlaceOrderPicksCycle(t *testing.T) {
	shop := &fakeShop{loggedIn: true, inStock: true}
	p, env, done := newOrderEnv(t, shop)
	defer done()
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Cycle: domain.CycleAnnually, Qty: 1, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Cycle: domain.CycleQuarterly, Qty: 1, DryRun: true}); err == nil {
		t.Fatal("quarterly is not offered")
	}
}

func TestSessionExpired(t *testing.T) {
	shop := &fakeShop{}
	p, env, done := newOrderEnv(t, shop)
	defer done()
	if _, err := p.CheckSession(context.Background(), env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("CheckSession: %v", err)
	}
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "12", Qty: 1}); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("PlaceOrder: %v", err)
	}
	shop.loggedIn = true
	info, err := p.CheckSession(context.Background(), env)
	if err != nil || info.Identity != "Gu Gu" {
		t.Fatalf("logged in: %+v %v", info, err)
	}
	doc, _ := htmlutil.Parse([]byte(`<html><head><title>Client #1908 | LowEndRack</title></head><body></body></html>`))
	if got := clientTitle(doc); got != "Client #1908" {
		t.Fatalf("client title: %q", got)
	}
}

func TestOrderHostname(t *testing.T) {
	cases := map[string]string{"gugu.example.com": "gugu.example.com", "gugu": "gugu.example.com", "my box": "my-box.example.com"}
	for in, want := range cases {
		if got := orderHostname(in, false); got != want {
			t.Errorf("%q: want %q, got %q", in, want, got)
		}
	}
	if got := orderHostname("", false); !hostnamePattern.MatchString(got) {
		t.Errorf("generated hostname %q is not a FQDN", got)
	}
	short := map[string]string{"gugu.example.com": "gugu", "gugu": "gugu", "my box": "my-box"}
	for in, want := range short {
		if got := orderHostname(in, true); got != want {
			t.Errorf("short %q: want %q, got %q", in, want, got)
		}
	}
	if got := orderHostname("", true); strings.Contains(got, ".") || !strings.HasPrefix(got, "vps-") {
		t.Errorf("generated short hostname %q", got)
	}
}
