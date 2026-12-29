package missionhost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

const testKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleExampleExampleExampleExampleExample you@laptop"

func readFixture(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/missionhost/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// fakeSite 模拟 missionhost.org：/plans 页、发码 / 验码、portal/me 与 checkout。
type fakeSite struct {
	t          *testing.T
	unmanaged  string
	managed    string
	mu         sync.Mutex
	codes      int
	checkout   func(w http.ResponseWriter, payload checkoutPayload)
	lastTokens []string
	payloads   []checkoutPayload
}

func (f *fakeSite) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	authed := r.Header.Get("X-Session-Token") == "tok-1"
	switch {
	case r.URL.Path == "/plans" && r.URL.Query().Get("type") == "managed":
		_, _ = w.Write([]byte(f.managed))
	case r.URL.Path == "/plans":
		_, _ = w.Write([]byte(f.unmanaged))
	case r.URL.Path == "/api/auth/request-login":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["purpose"] != "checkout" || body["email"] != "box@example.org" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"detail":"bad request"}`))
			return
		}
		f.codes++
		_, _ = w.Write([]byte(`{"ok":true}`))
	case r.URL.Path == "/api/auth/verify-code":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["code"] != "123456" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"Invalid code"}`))
			return
		}
		_, _ = w.Write([]byte(`{"session_token":"tok-1"}`))
	case r.URL.Path == "/api/portal/me":
		if !authed {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"Invalid or expired session"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":7,"email":"box@example.org"}`))
	case r.URL.Path == "/api/checkout":
		f.lastTokens = append(f.lastTokens, r.Header.Get("X-Session-Token"))
		var payload checkoutPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			f.t.Errorf("checkout body: %v", err)
		}
		f.payloads = append(f.payloads, payload)
		f.checkout(w, payload)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type stubMail struct{ to string }

func (m *stubMail) WaitCode(_ context.Context, to string, _ time.Time) (string, error) {
	m.to = to
	return "123456", nil
}

func newEnv(t *testing.T, fake *fakeSite, config map[string]string) (*Provider, provider.Env) {
	t.Helper()
	fake.t = t
	if fake.unmanaged == "" {
		fake.unmanaged = readFixture(t, "plans.html")
	}
	if fake.managed == "" {
		fake.managed = readFixture(t, "plans-managed.html")
	}
	server := httptest.NewServer(http.HandlerFunc(fake.handler))
	t.Cleanup(server.Close)
	site := domain.Site{ID: "missionhost", Kind: Kind, Name: "MissionHost", BaseURL: server.URL, Config: config}
	instance, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	account := &domain.Account{ID: "a1", Credentials: domain.Credentials{Username: "box@example.org", Password: "email-code"}}
	return instance.(*Provider), provider.Env{Site: site, Client: client, Session: session, Account: account, Mail: &stubMail{}}
}

func TestCatalogFromFixtures(t *testing.T) {
	p, env := newEnv(t, &fakeSite{}, nil)
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Products) != 16 {
		t.Fatalf("products = %d, want 16 (8 unmanaged + 8 managed)", len(catalog.Products))
	}
	first := catalog.Products[0]
	if first.ID != "1" || first.Name != "VPS 512MB - 1 vCPU (Unmanaged)" || first.Group != "Unmanaged" {
		t.Fatalf("first product = %+v", first)
	}
	if first.Region != "美国 田纳西" || first.Line != "家宽 (Residential)" {
		t.Fatalf("region/line = %q / %q", first.Region, first.Line)
	}
	if first.Specs.CPU != "1" || first.Specs.RAMMB != 512 || first.Specs.DiskGB != 20 || first.Specs.TrafficGB != 1000 {
		t.Fatalf("specs = %+v", first.Specs)
	}
	if price, ok := first.PriceFor(domain.CycleMonthly); !ok || price.Amount.Cents != 400 || price.Amount.Currency != "USD" {
		t.Fatalf("price = %+v", first.Prices)
	}
	if first.Stock.Status != domain.StockOut || !strings.HasSuffix(first.URL, "/order?plan_id=1") {
		t.Fatalf("stock/url = %+v %s", first.Stock, first.URL)
	}
	managed := catalog.Products[8]
	if managed.ID != "2" || managed.Group != "Managed" || managed.Prices[0].Amount.Cents != 700 {
		t.Fatalf("managed product = %+v", managed)
	}
	if last := catalog.Products[7]; last.ID != "13" || last.Specs.RAMMB != 16384 || last.Specs.CPU != "8" {
		t.Fatalf("16GB plan = %+v", last)
	}
}

func TestCatalogInStockAndTypes(t *testing.T) {
	// JSON-LD 里第一个套餐改成有货（只替换 <script> 里未转义的那份）。
	page := strings.Replace(readFixture(t, "plans.html"), `"availability":"https://schema.org/SoldOut"`, `"availability":"https://schema.org/InStock"`, 1)
	p, env := newEnv(t, &fakeSite{unmanaged: page}, map[string]string{"types": "unmanaged"})
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Products) != 8 {
		t.Fatalf("products = %d, want 8", len(catalog.Products))
	}
	if catalog.Products[0].Stock.Status != domain.StockIn || catalog.Products[1].Stock.Status != domain.StockOut {
		t.Fatalf("stock = %+v / %+v", catalog.Products[0].Stock, catalog.Products[1].Stock)
	}
	if _, err := New(domain.Site{Config: map[string]string{"types": "cheap"}}); err == nil {
		t.Fatal("unknown type accepted")
	}
}

func TestCatalogWithoutPlanList(t *testing.T) {
	p, env := newEnv(t, &fakeSite{unmanaged: "<html><body>maintenance</body></html>"}, map[string]string{"types": "unmanaged"})
	if _, err := p.Catalog(context.Background(), env); err == nil {
		t.Fatal("expected error for page without JSON-LD")
	}
}

func TestLoginWithEmailCode(t *testing.T) {
	fake := &fakeSite{}
	p, env := newEnv(t, fake, nil)
	if _, err := p.CheckSession(context.Background(), env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("check without token = %v", err)
	}
	info, err := p.Login(context.Background(), env, env.Account.Credentials)
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "box@example.org" || fake.codes != 1 || env.Mail.(*stubMail).to != "box@example.org" {
		t.Fatalf("identity=%q codes=%d", info.Identity, fake.codes)
	}
	if sessionToken(env.Session) != "tok-1" {
		t.Fatal("token not kept in session")
	}
	// token 随 Cookie 持久化：新会话带上导出的 Cookie 仍是登录态。
	restored, _ := fetch.NewSession(env.Session.BaseURL().String(), env.Session.Cookies(), "")
	env.Session = restored
	if _, err := p.CheckSession(context.Background(), env); err != nil {
		t.Fatalf("restored session: %v", err)
	}
}

func TestLoginNeedsMail(t *testing.T) {
	p, env := newEnv(t, &fakeSite{}, nil)
	env.Mail = nil
	if _, err := p.Login(context.Background(), env, env.Account.Credentials); err == nil || errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("login without mailhub = %v", err)
	}
}

func loggedIn(t *testing.T, p *Provider, env provider.Env) {
	t.Helper()
	if _, err := p.Login(context.Background(), env, env.Account.Credentials); err != nil {
		t.Fatal(err)
	}
}

func TestPlaceOrderCreatesCheckout(t *testing.T) {
	fake := &fakeSite{checkout: func(w http.ResponseWriter, _ checkoutPayload) {
		_, _ = w.Write([]byte(`{"checkout_url":"https://checkout.stripe.com/c/pay/cs_live_a1B2c3#fid"}`))
	}}
	p, env := newEnv(t, fake, map[string]string{"ssh_key": testKey})
	loggedIn(t, p, env)
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "1", Cycle: domain.CycleMonthly, OS: "Debian 13", Options: map[string]string{"invite": "inv-9"}})
	if err != nil {
		t.Fatal(err)
	}
	if result.PayURL != "https://checkout.stripe.com/c/pay/cs_live_a1B2c3#fid" || result.OrderID != "cs_live_a1B2c3" || result.Total.Cents != 400 {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(result.Message, "not offered") {
		t.Fatalf("message should note the OS fallback: %q", result.Message)
	}
	got := fake.payloads[0]
	want := checkoutPayload{PlanID: 1, Invite: "inv-9", SSHKey: testKey, OS: "Ubuntu 26.04 LTS", Username: "ubuntu"}
	if got != want || fake.lastTokens[0] != "tok-1" {
		t.Fatalf("payload = %+v token=%q", got, fake.lastTokens[0])
	}
}

func TestPlaceOrderErrors(t *testing.T) {
	status := http.StatusServiceUnavailable
	fake := &fakeSite{checkout: func(w http.ResponseWriter, _ checkoutPayload) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"detail":"New VPS servers go to people on the waitlist first. You have not been charged."}`))
	}}
	p, env := newEnv(t, fake, map[string]string{"ssh_key": testKey})
	spec := domain.OrderSpec{ProductID: "1", Cycle: domain.CycleMonthly}

	if _, err := p.PlaceOrder(context.Background(), env, spec); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("no token = %v", err)
	}
	loggedIn(t, p, env)
	if _, err := p.PlaceOrder(context.Background(), env, spec); !errors.Is(err, provider.ErrOutOfStock) || !strings.Contains(err.Error(), "waitlist") {
		t.Fatalf("503 = %v", err)
	}
	status = http.StatusUnauthorized
	if _, err := p.PlaceOrder(context.Background(), env, spec); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("401 = %v", err)
	}
	status = http.StatusUnprocessableEntity
	if _, err := p.PlaceOrder(context.Background(), env, spec); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("422 = %v", err)
	}

	cases := map[string]domain.OrderSpec{
		"cycle":    {ProductID: "1", Cycle: domain.CycleAnnually},
		"coupon":   {ProductID: "1", Coupon: "X"},
		"username": {ProductID: "1", Options: map[string]string{"username": "root"}},
		"key":      {ProductID: "1", SSHKey: "-----BEGIN OPENSSH PRIVATE KEY-----"},
		"plan":     {ProductID: "abc"},
	}
	for name, bad := range cases {
		if _, err := p.PlaceOrder(context.Background(), env, bad); !errors.Is(err, provider.ErrOrderRejected) && !errors.Is(err, provider.ErrCouponInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	noKey, envNoKey := newEnv(t, fake, nil)
	if _, err := noKey.PlaceOrder(context.Background(), envNoKey, spec); !errors.Is(err, provider.ErrOrderRejected) || !strings.Contains(err.Error(), "SSH") {
		t.Fatalf("missing key = %v", err)
	}
}

func TestDryRunNeverChecksOut(t *testing.T) {
	fake := &fakeSite{checkout: func(w http.ResponseWriter, _ checkoutPayload) {
		t.Error("dry run must not call /api/checkout")
	}}
	p, env := newEnv(t, fake, nil)
	loggedIn(t, p, env)
	spec := domain.OrderSpec{ProductID: "1", Cycle: domain.CycleMonthly, SSHKey: testKey, DryRun: true}
	if _, err := p.PlaceOrder(context.Background(), env, spec); !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("sold-out dry run = %v", err)
	}
	fake.unmanaged = strings.Replace(readFixture(t, "plans.html"), `"availability":"https://schema.org/SoldOut"`, `"availability":"https://schema.org/InStock"`, 1)
	result, err := p.PlaceOrder(context.Background(), env, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.Total.Cents != 400 || !strings.Contains(result.Message, "dry run") {
		t.Fatalf("dry run result = %+v", result)
	}
}

func TestSizeAndStockHelpers(t *testing.T) {
	if got := sizeMB(ramPattern.FindStringSubmatch("2 vCPU / 1.5 GiB RAM")); got != 1536 {
		t.Fatalf("1.5 GiB = %d", got)
	}
	if got := sizeMB(transferPattern.FindStringSubmatch("1,000 GiB transfer")); got != 1000*1024 {
		t.Fatalf("1,000 GiB = %d", got)
	}
	if stock("https://schema.org/PreOrder").Status != domain.StockPreorder || stock("").Status != domain.StockUnknown {
		t.Fatal("stock mapping")
	}
	if planID("https://missionhost.org/order?plan_id=21") != "21" || planID("https://missionhost.org/order") != "" {
		t.Fatal("planID")
	}
}
