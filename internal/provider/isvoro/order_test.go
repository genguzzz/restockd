package isvoro

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

// shopSite 模拟 isvoro 登录（hCaptcha）、Cookie 刷新（pmt_refresh 轮换、Path=/api/v1/auth）、购物车与结算。
type shopSite struct {
	t         *testing.T
	mu        sync.Mutex
	access    string
	refresh   string
	refreshes int
	cart      []map[string]any
	coupon    string
	checkouts []map[string]any
	cancelled []string
}

func (f *shopSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ok := func(data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "success", "data": data})
	}
	fail := func(status int, message string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": -1, "message": message})
	}
	issue := func() {
		f.access = "acc-" + time.Now().Format("150405.000000")
		f.refresh = "ref-" + f.access
		http.SetCookie(w, &http.Cookie{Name: "pmt_access", Value: f.access, Path: "/", MaxAge: 900, HttpOnly: true})
		http.SetCookie(w, &http.Cookie{Name: "pmt_refresh", Value: f.refresh, Path: "/api/v1/auth", MaxAge: 2592000, HttpOnly: true})
		http.SetCookie(w, &http.Cookie{Name: "pmt_csrf", Value: "csrf1", Path: "/", MaxAge: 86400})
	}
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	if r.Method != http.MethodGet && r.URL.Path != "/api/v1/auth/login" && r.Header.Get("X-CSRF-Token") != "csrf1" {
		fail(http.StatusForbidden, "csrf token mismatch")
		return
	}
	cookie := func(name string) string {
		if c, err := r.Cookie(name); err == nil {
			return c.Value
		}
		return ""
	}
	authed := f.access != "" && cookie("pmt_access") == f.access
	switch path := strings.TrimPrefix(r.URL.Path, "/api/v1"); {
	case path == "/products":
		_, _ = w.Write(readFixture(f.t, "products-page"+r.URL.Query().Get("page")+".json"))
	case path == "/products/hkbgpstandard":
		_, _ = w.Write(readFixture(f.t, "product-hkbgpstandard.json"))
	case path == "/captcha/config":
		ok(map[string]any{"type": "hcaptcha", "site_key": "site-key-1", "script_url": "https://js.hcaptcha.com/1/api.js"})
	case path == "/auth/login":
		if body["captcha_token"] != "HC-OK" || body["captcha_provider"] != "hcaptcha" {
			fail(http.StatusBadRequest, "captcha verification required")
			return
		}
		if body["email"] != "me@example.com" || body["password"] != "right" {
			fail(http.StatusUnauthorized, "invalid credentials")
			return
		}
		issue()
		ok(map[string]any{"user": map[string]any{"id": 8237, "email": "me@example.com"}})
	case path == "/auth/refresh":
		if f.refresh == "" || cookie("pmt_refresh") != f.refresh {
			fail(http.StatusUnauthorized, "refresh token reused")
			return
		}
		f.refreshes++
		issue()
		ok(map[string]any{"refreshed_at": 1})
	case !authed:
		fail(http.StatusUnauthorized, "AUTH_NOT_LOGGED_IN")
	case path == "/auth/me":
		ok(map[string]any{"id": 8237, "email": "me@example.com"})
	case path == "/checkout/gateways":
		ok([]map[string]any{{"id": 60, "name": "USDT (TRC20)", "extension": "USDT_TRC20", "enabled": true}, {"id": 65, "name": "支付宝", "extension": "Antom", "enabled": true}})
	case path == "/cart" && r.Method == http.MethodDelete:
		f.cart, f.coupon = nil, ""
		ok(map[string]any{"message": "cart cleared"})
	case path == "/cart/items":
		f.cart = append(f.cart, body)
		ok(f.cartView())
	case path == "/cart/coupon":
		if body["code"] != "SAVE10" {
			fail(http.StatusBadRequest, "coupon not found")
			return
		}
		f.coupon = "SAVE10"
		ok(f.cartView())
	case path == "/checkout":
		if len(f.cart) != 1 {
			fail(http.StatusBadRequest, "cart is empty")
			return
		}
		body["cart"] = f.cart[0]
		body["coupon"] = f.coupon
		f.checkouts = append(f.checkouts, body)
		f.cart = nil
		ok(map[string]any{"invoice_id": 7001, "redirect_url": "/invoices/7001/pay"})
	case strings.HasPrefix(path, "/invoices/") && strings.HasSuffix(path, "/cancel"):
		f.cancelled = append(f.cancelled, strings.TrimSuffix(strings.TrimPrefix(path, "/invoices/"), "/cancel"))
		ok(nil)
	default:
		http.NotFound(w, r)
	}
}

func (f *shopSite) cartView() map[string]any {
	var items []map[string]any
	price := 0.0
	for _, item := range f.cart {
		unit := 59.0
		if item["plan_id"].(float64) == 317 {
			unit = 590
		}
		price += unit
		items = append(items, map[string]any{"product_id": item["product_id"], "plan_id": item["plan_id"], "checkout_config": item["checkout_config"], "unit_price": unit})
	}
	discount := 0.0
	if f.coupon != "" {
		discount = 5.9
	}
	return map[string]any{"currency_code": "CNY", "items": items, "subtotal": price, "setup_fee": 0, "discount": discount, "member_discount": 0, "total": price - discount}
}

type hcaptchaSolver struct{ calls []solver.Challenge }

func (s *hcaptchaSolver) Name() string                   { return "test" }
func (s *hcaptchaSolver) Supports(kind solver.Kind) bool { return kind == solver.KindHCaptcha }
func (s *hcaptchaSolver) Solve(_ context.Context, challenge solver.Challenge) (solver.Solution, error) {
	s.calls = append(s.calls, challenge)
	return solver.Solution{Token: "HC-OK"}, nil
}

func newShopEnv(t *testing.T) (*Provider, provider.Env, *shopSite, *hcaptchaSolver) {
	t.Helper()
	site := &shopSite{t: t}
	server := httptest.NewServer(site)
	t.Cleanup(server.Close)
	cfg := domain.Site{ID: "isvoro", Name: "Isvoro", Kind: Kind, BaseURL: server.URL}
	instance, _ := New(cfg)
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	slv := &hcaptchaSolver{}
	return instance.(*Provider), provider.Env{Site: cfg, Client: client, Session: session, Solver: slv, Account: &domain.Account{ID: "a1"}}, site, slv
}

func TestLoginRefreshAndRestore(t *testing.T) {
	p, env, site, slv := newShopEnv(t)
	ctx := context.Background()
	if _, err := p.Login(ctx, env, domain.Credentials{Username: "me@example.com", Password: "wrong"}); !errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("wrong password: %v", err)
	}
	info, err := p.Login(ctx, env, domain.Credentials{Username: "me@example.com", Password: "right"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "me@example.com" || len(slv.calls) != 2 || slv.calls[1].SiteKey != "site-key-1" || !strings.HasSuffix(slv.calls[1].PageURL, "/login") {
		t.Fatalf("login wrong: %+v %+v", info, slv.calls)
	}
	if env.Session.Cookie(refreshCopy) != site.refresh {
		t.Fatal("refresh token copy not kept at root path")
	}

	// 引擎持久化只导出根路径 Cookie：模拟重启后用导出的 Cookie 重建会话，且 access 已过期。
	restored, _ := fetch.NewSession(env.Site.BaseURL, env.Session.Cookies(), "")
	env.Session = restored
	site.access = "expired"
	if _, err := p.CheckSession(ctx, env); err != nil {
		t.Fatalf("check after restore: %v", err)
	}
	if site.refreshes != 1 || env.Session.Cookie(refreshCopy) != site.refresh {
		t.Fatalf("refresh not rotated into copy: refreshes=%d", site.refreshes)
	}

	// refresh 被拒（已轮换 / 吊销）时报会话过期，交给引擎重新登录。
	site.access, site.refresh = "expired", "revoked"
	if _, err := p.CheckSession(ctx, env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("revoked refresh should expire session, got %v", err)
	}
}

func TestPlaceOrderIsvoro(t *testing.T) {
	p, env, site, _ := newShopEnv(t)
	ctx := context.Background()
	if _, err := p.Login(ctx, env, domain.Credentials{Username: "me@example.com", Password: "right"}); err != nil {
		t.Fatal(err)
	}

	result, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "160", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.Total.Cents != 5900 || result.Total.Currency != "CNY" || len(site.checkouts) != 0 || len(site.cart) != 0 {
		t.Fatalf("dry run wrong: %+v checkouts=%d cart=%d", result, len(site.checkouts), len(site.cart))
	}
	if !strings.Contains(result.Message, "os:22") || !strings.Contains(result.Message, "USDT") {
		t.Fatalf("defaults wrong: %s", result.Message)
	}

	quote, err := p.Quote(ctx, env, domain.OrderSpec{ProductID: "160", Coupon: "SAVE10"})
	if err != nil {
		t.Fatal(err)
	}
	if !quote.CouponValid || quote.Discount.Cents != 590 || quote.Total.Cents != 5310 || len(site.cart) != 0 {
		t.Fatalf("quote wrong: %+v", quote)
	}
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "160", Coupon: "BAD"}); !errors.Is(err, provider.ErrCouponInvalid) {
		t.Fatalf("bad coupon: %v", err)
	}

	// 过期的 access 在下单途中自动刷新。
	site.access = "expired"
	result, err = p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "160", Cycle: domain.CycleAnnually, OS: "Ubuntu 24.04", Coupon: "SAVE10", Gateway: "支付宝"})
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceID != "7001" || result.PayURL != env.Site.BaseURL+"/invoices/7001/pay" || result.Total.Cents != 58410 {
		t.Fatalf("result wrong: %+v", result)
	}
	order := site.checkouts[0]
	cart := order["cart"].(map[string]any)
	if order["gateway_id"].(float64) != 65 || order["coupon"] != "SAVE10" || cart["plan_id"].(float64) != 317 || cart["checkout_config"].(map[string]any)["os"] != "32" {
		t.Fatalf("checkout wrong: %+v", order)
	}

	if err := p.CancelOrder(ctx, env, result); err != nil || len(site.cancelled) != 1 || site.cancelled[0] != "7001" {
		t.Fatalf("cancel: %v %v", err, site.cancelled)
	}

	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "159"}); !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("sold out (no detail) should be out of stock: %v", err)
	}
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "160", Cycle: domain.CycleQuarterly}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("missing cycle: %v", err)
	}
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "160", OS: "windows"}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("unknown os: %v", err)
	}
}
