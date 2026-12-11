package paymenter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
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

const fakeCSRF = "test-csrf-token"

func scriptConfig(base string) string {
	return fmt.Sprintf(`<script>window.livewireScriptConfig = {"csrf":"%s","uri":"%s\/paymenter\/update","progressBar":""};</script>`, fakeCSRF, strings.ReplaceAll(base, "/", `\/`))
}

func snapshotAttr(name string, data map[string]any) string {
	raw, _ := json.Marshal(map[string]any{"data": data, "memo": map[string]any{"id": "x", "name": name, "errors": []any{}}, "checksum": "c"})
	return html.EscapeString(string(raw))
}

// fakeShop 模拟 AetherCloud 的登录、分步商店与购物车（Livewire update 按 snapshot 的组件名分派）。
type fakeShop struct {
	t      *testing.T
	server *httptest.Server

	mu         sync.Mutex
	loggedIn   bool
	items      map[string]int
	coupon     string
	storeCalls []string
	cartCalls  []string
	checkout   map[string]any
	loginForm  map[string]any
}

func newFakeShop(t *testing.T) *fakeShop {
	shop := &fakeShop{t: t, items: map[string]int{"111": 1}}
	shop.server = httptest.NewServer(shop)
	t.Cleanup(shop.server.Close)
	return shop
}

func (f *fakeShop) cartData() map[string]any {
	quantities := map[string]any{}
	for id, n := range f.items {
		quantities[id] = n
	}
	price, discount := 4.0, 0.0
	if f.coupon == "GOOD" {
		price, discount = 3.6, 0.4
	}
	var total any
	if len(f.items) > 0 {
		total = []any{map[string]any{"price": price, "setup_fee": 0, "discount": discount, "original_price": 4, "original_setup_fee": 0,
			"currency": map[string]any{"code": "USD"}, "formatted": map[string]any{"total": fmt.Sprintf("$%.2f", price)}}, map[string]any{"s": "price"}}
	}
	return map[string]any{
		"total":       total,
		"gateway":     8,
		"gateways":    []any{[]any{[]any{nil, map[string]any{"key": 8, "s": "mdl"}}, []any{nil, map[string]any{"key": 23, "s": "mdl"}}}, map[string]any{"s": "arr"}},
		"coupon":      nil,
		"use_credits": true,
		"tos":         nil,
		"quantities":  []any{quantities, map[string]any{"s": "arr"}},
	}
}

func (f *fakeShop) cartHTML() string {
	var b strings.Builder
	for id := range f.items {
		fmt.Fprintf(&b, `<select id="plan_%s"><option value="87" selected>Monthly (month)</option><option value="88">Quarterly (3 months)</option><option value="90">Annually (12 months)</option></select>`, id)
	}
	return b.String()
}

func (f *fakeShop) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	base := f.server.URL
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/login":
		fmt.Fprintf(w, `<html><head><script src="https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit"></script></head><body>
<form wire:snapshot="%s" wire:name="auth.login" wire:submit="submit"><input wire:model="email"><input type="password" wire:model="password">
<div id="cf-turnstile"></div><script>turnstile.render('#cf-turnstile', { sitekey: '0xSITEKEY', size: 'flexible' });</script></form>%s</body></html>`,
			snapshotAttr("auth.login", map[string]any{"email": "", "password": "", "remember": false, "captcha": ""}), scriptConfig(base))
	case r.Method == http.MethodGet && r.URL.Path == "/account":
		if !f.loggedIn {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		fmt.Fprintf(w, `<html><body><span class="block truncate">Credits: $1.50</span><div wire:snapshot="%s" wire:name="client.account"></div></body></html>`,
			snapshotAttr("client.account", map[string]any{"first_name": "Gu", "last_name": "Gu", "email": "buyer@example.com"}))
	case r.Method == http.MethodGet && r.URL.Path == "/cart":
		if !f.loggedIn {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		fmt.Fprintf(w, `<html><body><div wire:snapshot="%s" wire:name="cart">%s</div>%s</body></html>`, snapshotAttr("cart", f.cartData()), f.cartHTML(), scriptConfig(base))
	case r.Method == http.MethodGet && r.URL.Path == "/products/global":
		// 打开分步商店时站点把默认套餐放进购物车。
		if len(f.items) == 0 {
			f.items["222"] = 1
		}
		body := strings.ReplaceAll(string(readFixture(f.t, "aether-global.html")), `https:\/\/aethercloud.io`, strings.ReplaceAll(base, "/", `\/`))
		_, _ = io.WriteString(w, body)
	case r.Method == http.MethodPost && r.URL.Path == "/paymenter/update":
		f.update(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeShop) update(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Token      string `json:"_token"`
		Components []struct {
			Snapshot string         `json:"snapshot"`
			Updates  map[string]any `json:"updates"`
			Calls    []livewireCall `json:"calls"`
		} `json:"components"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Components) != 1 {
		f.t.Errorf("decode update: %v", err)
		http.Error(w, "bad", http.StatusBadRequest)
		return
	}
	component := payload.Components[0]
	var snap struct {
		Memo struct {
			Name string `json:"name"`
		} `json:"memo"`
	}
	_ = json.Unmarshal([]byte(component.Snapshot), &snap)
	effects := map[string]any{}
	newSnapshot := component.Snapshot
	switch {
	case snap.Memo.Name == "auth.login":
		f.loginForm = component.Updates
		if component.Updates["captcha"] == "turnstile-token" && component.Updates["password"] == "right" {
			f.loggedIn = true
			effects["redirect"] = f.server.URL + "/dashboard"
		} else {
			raw, _ := json.Marshal(map[string]any{"data": map[string]any{}, "memo": map[string]any{"name": "auth.login", "errors": map[string]any{"email": []string{"These credentials do not match our records."}}}})
			newSnapshot = string(raw)
		}
	case strings.Contains(snap.Memo.Name, "aether-custom"):
		for _, call := range component.Calls {
			raw, _ := json.Marshal(call.Params)
			f.storeCalls = append(f.storeCalls, call.Method+string(raw))
		}
		effects["html"] = string(readFixture(f.t, "aether-select-plan.html"))
	case snap.Memo.Name == "cart":
		for key, value := range component.Updates {
			if key == "coupon" {
				f.coupon = fmt.Sprint(value)
			}
		}
		for _, call := range component.Calls {
			raw, _ := json.Marshal(call.Params)
			f.cartCalls = append(f.cartCalls, call.Method+string(raw))
			switch call.Method {
			case "removeProduct":
				delete(f.items, fmt.Sprint(call.Params[0]))
			case "applyCoupon":
				if f.coupon != "GOOD" {
					f.coupon = ""
					effects["dispatches"] = []any{map[string]any{"name": "notify", "params": []any{map[string]any{"message": "Coupon code not found", "type": "error"}}}}
				}
			case "checkout":
				f.checkout = component.Updates
				effects["redirect"] = f.server.URL + "/invoices/777?pay"
			}
		}
		raw, _ := json.Marshal(map[string]any{"data": f.cartData(), "memo": map[string]any{"name": "cart", "errors": []any{}}})
		newSnapshot = string(raw)
		effects["html"] = f.cartHTML()
	default:
		f.t.Errorf("unexpected component %q", snap.Memo.Name)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"components": []any{map[string]any{"snapshot": newSnapshot, "effects": effects}}})
}

type fakeSolver struct{ challenges []solver.Challenge }

func (s *fakeSolver) Name() string              { return "fake" }
func (s *fakeSolver) Supports(solver.Kind) bool { return true }
func (s *fakeSolver) Solve(_ context.Context, c solver.Challenge) (solver.Solution, error) {
	s.challenges = append(s.challenges, c)
	return solver.Solution{Token: "turnstile-token", SolvedBy: "fake"}, nil
}

func shopEnv(t *testing.T, shop *fakeShop) (*Provider, provider.Env, *fakeSolver) {
	t.Helper()
	inst, err := New(domain.Site{ID: "aethercloud", Name: "AetherCloud", Kind: Kind, BaseURL: shop.server.URL, Config: map[string]string{configCategories: "global"}})
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(shop.server.URL, nil, "")
	solve := &fakeSolver{}
	return inst.(*Provider), provider.Env{Site: domain.Site{ID: "aethercloud", Name: "AetherCloud"}, Client: client, Session: session, Solver: solve}, solve
}

func TestLoginSolvesTurnstileAndChecksSession(t *testing.T) {
	shop := newFakeShop(t)
	p, env, solve := shopEnv(t, shop)

	if _, err := p.CheckSession(context.Background(), env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("anonymous CheckSession err = %v", err)
	}
	if _, err := p.Login(context.Background(), env, domain.Credentials{Username: "buyer@example.com", Password: "wrong"}); !errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("wrong password err = %v", err)
	}
	info, err := p.Login(context.Background(), env, domain.Credentials{Username: "buyer@example.com", Password: "right"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "buyer@example.com" || info.Balance == nil || *info.Balance != (domain.Money{Cents: 150, Currency: "USD"}) {
		t.Fatalf("info = %+v balance=%v", info, info.Balance)
	}
	if len(solve.challenges) != 2 || solve.challenges[0].Kind != solver.KindTurnstile || solve.challenges[0].SiteKey != "0xSITEKEY" || !strings.HasSuffix(solve.challenges[0].PageURL, "/login") {
		t.Fatalf("challenges = %+v", solve.challenges)
	}
	if shop.loginForm["email"] != "buyer@example.com" || shop.loginForm["remember"] != true {
		t.Fatalf("login form = %v", shop.loginForm)
	}
}

func TestPlaceOrderSelectsPlanAndChecksOut(t *testing.T) {
	shop := newFakeShop(t)
	shop.loggedIn = true
	p, env, _ := shopEnv(t, shop)
	p.rememberPath("23", storePath{category: "global", group: "1", country: "4", region: "10"})

	// 无效优惠码：中止，不结算。
	_, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "23", Coupon: "BAD", DryRun: true})
	if !errors.Is(err, provider.ErrCouponInvalid) {
		t.Fatalf("bad coupon err = %v", err)
	}

	shop.storeCalls, shop.cartCalls = nil, nil
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "23", Cycle: domain.CycleAnnually, Coupon: "GOOD", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if shop.checkout != nil {
		t.Fatal("dry run must not check out")
	}
	if result.Total != (domain.Money{Cents: 360, Currency: "USD"}) || !strings.Contains(result.Message, "gateway=8") {
		t.Fatalf("dry run result = %+v", result)
	}
	wantStore := `setSelectedGroup[1],setSelectedCountry[4],setSelectedRegion[10],selectPlan[23],setCheckoutSelection[23,"template_id","12"]`
	if got := strings.Join(shop.storeCalls, ","); got != wantStore {
		t.Fatalf("store calls = %s", got)
	}
	// 购物车先清掉残留（打开商店前），选好后改年付、应用优惠码。
	wantCart := `removeProduct[222],updatePlan[222,"90"],applyCoupon[]`
	if got := strings.Join(shop.cartCalls, ","); got != wantCart {
		t.Fatalf("cart calls = %s", got)
	}

	shop.coupon = ""
	result, err = p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "23", Gateway: "23"})
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceID != "777" || result.Total != (domain.Money{Cents: 400, Currency: "USD"}) {
		t.Fatalf("result = %+v", result)
	}
	if shop.checkout["tos"] != true || shop.checkout["use_credits"] != false || shop.checkout["gateway"] != float64(23) {
		t.Fatalf("checkout updates = %v", shop.checkout)
	}

	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "23", Gateway: "99", DryRun: true}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("unknown gateway err = %v", err)
	}
}

func TestOSChoicesAndMatching(t *testing.T) {
	choices := osChoices(string(readFixture(t, "aether-select-plan.html")), 23)
	if pick, ok := matchTemplate(choices, "debian 12"); !ok || pick.value != "12" || pick.active {
		t.Fatalf("debian 12 = %+v %v", pick, ok)
	}
	if got := activeTemplate(choices); got != "Debian 11 (Bullseye) Minimal" {
		t.Fatalf("active = %q", got)
	}
	if _, ok := matchTemplate(choices, "ubuntu 24"); ok {
		t.Fatal("ubuntu templates are not rendered until the group is selected")
	}
}
