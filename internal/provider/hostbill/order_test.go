package hostbill

import (
	"context"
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
)

const (
	fixtureLogin       = "../../../testdata/hostbill/cloudnium-login.html"
	fixtureLoginFailed = "../../../testdata/hostbill/cloudnium-login-failed.html"
	fixtureClientArea  = "../../../testdata/hostbill/cloudnium-clientarea.html"
	fixtureConfig      = "../../../testdata/hostbill/cloudnium-config-203.html"
	fixtureCouponBad   = "../../../testdata/hostbill/cloudnium-coupon-invalid.html"
	fixtureCartSummary = "../../../testdata/hostbill/cloudnium-cart-summary.html"
)

// fakePortal 按 Cloudnium 实测流程模拟 HostBill：登录、选商品、配置、优惠码、make=order、结算。
type fakePortal struct {
	t        *testing.T
	server   *httptest.Server
	mu       sync.Mutex
	pages    map[string]string
	loggedIn bool
	clears   int
	inCart   int
	posts    []string
	config   map[string]string
	checkout map[string]string
	// stepFive 结算后像 Cloudnium 一样落到 /cart/&step=5（不带账单号）。
	stepFive bool
	invoices []int
	// serveNoInvoice 结算不生成账单（缺货）。
	serveNoInvoice bool
}

func newFakePortal(t *testing.T) *fakePortal {
	f := &fakePortal{t: t, pages: map[string]string{}}
	for key, path := range map[string]string{
		"login": fixtureLogin, "failed": fixtureLoginFailed, "client": fixtureClientArea, "config": fixtureConfig,
		"coupon": fixtureCouponBad, "summary": fixtureCartSummary, "category": fixtureLA,
	} {
		f.pages[key] = string(loadFixture(t, path))
	}
	// 分类页快照是未登录抓的：补退出链接与 security_token 当登录态。
	f.pages["category"] = strings.Replace(f.pages["category"], "</body>", `<a href="?action=logout&security_token=x">Logout</a><form><input type="hidden" name="security_token" value="tok"/></form></body>`, 1)
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakePortal) write(w http.ResponseWriter, key string) {
	_, _ = w.Write([]byte(strings.ReplaceAll(f.pages[key], "https://portal.cloudnium.net/", f.server.URL+"/")))
}

func (f *fakePortal) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	query := r.URL.Query()
	switch {
	case r.URL.Path == "/" && query.Get("cmd") == "login" && r.Method == http.MethodGet:
		f.write(w, "login")
	case r.URL.Path == "/" && query.Get("cmd") == "login":
		if r.PostForm.Get("password") != "secret" || r.PostForm.Get("security_token") == "" || r.PostForm.Get("action") != "login" {
			f.write(w, "failed")
			return
		}
		f.loggedIn = true
		http.Redirect(w, r, "/root/", http.StatusFound)
	case r.URL.Path == "/root/" || r.URL.Path == "/clientarea/":
		if !f.loggedIn {
			f.write(w, "login")
			return
		}
		f.write(w, "client")
	case r.URL.Path == "/" && query.Get("cmd") == "cart" && query.Get("clear") == "true":
		f.clears++
		f.inCart = 0
		http.Redirect(w, r, "/products/", http.StatusFound)
	case r.URL.Path == "/products/":
		_, _ = w.Write([]byte("<html><title>Products</title></html>"))
	case r.URL.Path == "/cart/los-angeles---kvm-vps/" && r.Method == http.MethodGet:
		f.write(w, "category")
	case r.URL.Path == "/" && query.Get("cmd") == "cart" && r.Method == http.MethodPost:
		if r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
			f.t.Errorf("cart XHR without X-Requested-With")
		}
		switch {
		case query.Get("addcoupon") == "true":
			f.posts = append(f.posts, "coupon:"+r.PostForm.Get("promocode"))
			if r.PostForm.Get("promocode") == "BAD" {
				f.write(w, "coupon")
				return
			}
			f.write(w, "config")
		case r.PostForm.Get("id") != "":
			f.posts = append(f.posts, "select:"+r.PostForm.Get("id"))
			f.write(w, "config")
		default:
			f.posts = append(f.posts, "configure")
			f.config = map[string]string{}
			for key := range r.PostForm {
				f.config[key] = r.PostForm.Get(key)
			}
			f.write(w, "config")
		}
	case r.URL.Path == "/cart/los-angeles---kvm-vps/" && r.PostForm.Get("make") == "order":
		if r.PostForm.Get("security_token") == "" {
			f.t.Errorf("make=order without security_token")
		}
		f.inCart++
		http.Redirect(w, r, "/cart/", http.StatusFound)
	case r.URL.Path == "/cart/" && r.Method == http.MethodGet:
		f.write(w, "summary")
	case r.URL.Path == "/cart" && r.PostForm.Get("make") == "checkout":
		f.checkout = map[string]string{}
		for key := range r.PostForm {
			f.checkout[key] = r.PostForm.Get(key)
		}
		if f.stepFive {
			if f.inCart > 0 && !f.serveNoInvoice {
				f.invoices = append(f.invoices, f.invoices[len(f.invoices)-1]+1)
			}
			http.Redirect(w, r, "/cart/&step=5", http.StatusFound)
			return
		}
		http.Redirect(w, r, "/clientarea/invoice/4321/", http.StatusFound)
	case r.URL.Path == "/cart/&step=5":
		_, _ = w.Write([]byte("<html><title>Place new Order - Cloudnium LLC.</title><body>Place new Order</body></html>"))
	case r.URL.Path == "/clientarea/invoices/":
		var links strings.Builder
		for i := len(f.invoices) - 1; i >= 0; i-- {
			fmt.Fprintf(&links, `<a href="clientarea/invoice/%d/">#%d</a>`, f.invoices[i], f.invoices[i])
		}
		_, _ = w.Write([]byte("<html><body>" + links.String() + "</body></html>"))
	case strings.HasPrefix(r.URL.Path, "/clientarea/invoice/"):
		_, _ = w.Write([]byte("<html><title>Invoice #4321</title><body>Invoice #4321 Unpaid</body></html>"))
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func (f *fakePortal) env(t *testing.T) (provider.Provider, provider.Env) {
	site := domain.Site{ID: "cloudnium", Name: "Cloudnium", Kind: Kind, BaseURL: f.server.URL + "/", Config: map[string]string{configCategories: "los-angeles---kvm-vps"}}
	instance, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(f.server.URL, nil, "")
	return instance, provider.Env{Site: site, Client: client, Session: session}
}

func TestLoginAndCheckSession(t *testing.T) {
	portal := newFakePortal(t)
	instance, env := portal.env(t)
	auth := instance.(provider.Authenticator)

	_, err := auth.Login(context.Background(), env, domain.Credentials{Username: "user@example.com", Password: "wrong"})
	if !errors.Is(err, provider.ErrLoginFailed) || !strings.Contains(err.Error(), "E-mail and/or password is incorrect") {
		t.Fatalf("bad password: %v", err)
	}
	info, err := auth.Login(context.Background(), env, domain.Credentials{Username: "user@example.com", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "Gu" || info.Balance == nil || info.Balance.Cents != 0 || info.Balance.Currency != "USD" {
		t.Fatalf("info: %+v", info)
	}
	if _, err := instance.(provider.SessionChecker).CheckSession(context.Background(), env); err != nil {
		t.Fatalf("check session: %v", err)
	}
}

func TestCheckSessionExpired(t *testing.T) {
	portal := newFakePortal(t)
	instance, env := portal.env(t)
	if _, err := instance.(provider.SessionChecker).CheckSession(context.Background(), env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("want expired, got %v", err)
	}
}

func TestPlaceOrderDryRunAndCheckout(t *testing.T) {
	portal := newFakePortal(t)
	portal.loggedIn = true
	instance, env := portal.env(t)
	orderer := instance.(provider.Orderer)

	spec := domain.OrderSpec{ProductID: "203", Cycle: domain.CycleQuarterly, OS: "debian 12", SSHKey: "ssh-ed25519 AAAA test", DryRun: true}
	result, err := orderer.PlaceOrder(context.Background(), env, spec)
	if err != nil {
		t.Fatal(err)
	}
	// 汇总页快照是季付 $18.00。
	if result.Total.Cents != 1800 || result.Total.Currency != "USD" || !strings.Contains(result.Message, "LA-4") || !strings.Contains(result.Message, "43=Alipay") {
		t.Fatalf("dry run: %+v", result)
	}
	if portal.checkout != nil {
		t.Fatal("dry run must not submit checkout")
	}
	if portal.inCart != 0 || portal.clears != 2 {
		t.Fatalf("cart must be cleared before and after: inCart %d clears %d", portal.inCart, portal.clears)
	}
	cfg := portal.config
	if cfg["cycle"] != "q" || cfg["custom[1595]"] != "6700" || cfg["custom[1230]"] != "5692" || cfg["custom[1233]"] != "5704" || cfg["custom[1232][5703]"] != "1" || cfg["custom[1253][5774][new]"] != "ssh-ed25519 AAAA test" {
		t.Fatalf("config: %v", cfg)
	}

	spec.DryRun = false
	spec.Gateway = "credit"
	result, err = orderer.PlaceOrder(context.Background(), env, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceID != "4321" || !strings.HasSuffix(result.PayURL, "/clientarea/invoice/4321/") || result.Total.Cents != 1800 {
		t.Fatalf("result: %+v", result)
	}
	if portal.checkout["gateway"] != "58" || portal.checkout["make"] != "checkout" || portal.checkout["submit"] != "Checkout" {
		t.Fatalf("checkout form: %v", portal.checkout)
	}
}

func TestPlaceOrderCouponRejected(t *testing.T) {
	portal := newFakePortal(t)
	portal.loggedIn = true
	instance, env := portal.env(t)
	_, err := instance.(provider.Orderer).PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "203", Coupon: "BAD", DryRun: true})
	if !errors.Is(err, provider.ErrCouponInvalid) || !strings.Contains(err.Error(), "doesn't exist") {
		t.Fatalf("want coupon rejected, got %v", err)
	}
	if portal.inCart != 0 {
		t.Fatal("must not add to cart after coupon rejection")
	}
}

func TestPlaceOrderUnknownCycle(t *testing.T) {
	portal := newFakePortal(t)
	portal.loggedIn = true
	instance, env := portal.env(t)
	_, err := instance.(provider.Orderer).PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "203", Cycle: domain.CycleTriennially, DryRun: true})
	if !errors.Is(err, provider.ErrOrderRejected) || !strings.Contains(err.Error(), "not offered") {
		t.Fatalf("want cycle error, got %v", err)
	}
}

// LA-5 的配置表单多一个「Hostname」块（input name=domain，不在 .option-val 里），空着 make=order 会被拒。
func TestConfigValuesHostnameAndOS(t *testing.T) {
	reply, err := parseCartReply(loadFixture(t, "../../../testdata/hostbill/cloudnium-config-204.html"))
	if err != nil {
		t.Fatal(err)
	}
	form := reply.doc.Find("form#cartforms")
	values, notes := configValues(form, domain.OrderSpec{OS: "Debian 12", Hostname: "my box"})
	if values.Get("domain") != "my-box.example.com" || values.Get("custom[1596]") != "6710" || len(notes) != 0 {
		t.Fatalf("values %v notes %v", values, notes)
	}
	values, notes = configValues(form, domain.OrderSpec{OS: "Windows"})
	if !hostnamePattern.MatchString(values.Get("domain")) || len(notes) != 1 {
		t.Fatalf("default hostname %q notes %v", values.Get("domain"), notes)
	}
}

func TestParseCartReply(t *testing.T) {
	reply, err := parseCartReply(loadFixture(t, fixtureCouponBad))
	if err != nil {
		t.Fatal(err)
	}
	if len(reply.Errors) != 1 || reply.Errors[0] != "The promotion code you have entered doesn't exist" {
		t.Fatalf("errors: %v", reply.Errors)
	}
	if code, err := cycleCode(reply.doc, domain.CycleAnnually); err != nil || code != "a" {
		t.Fatalf("cycle: %q %v", code, err)
	}
}

func TestPlaceOrderLandsOnStepFive(t *testing.T) {
	portal := newFakePortal(t)
	portal.loggedIn = true
	portal.stepFive = true
	portal.invoices = []int{29103}
	instance, env := portal.env(t)
	orderer := instance.(provider.Orderer)
	spec := domain.OrderSpec{ProductID: "203", Cycle: domain.CycleQuarterly}
	result, err := orderer.PlaceOrder(context.Background(), env, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceID != "29104" || !strings.HasSuffix(result.PayURL, "/clientarea/invoice/29104/") {
		t.Fatalf("result: %+v", result)
	}
	// 成功后必须清空购物车：留着的商品会在下次打开 step=5 时再下一单。
	if portal.inCart != 0 {
		t.Fatalf("cart must be cleared after checkout: inCart %d", portal.inCart)
	}
	// 缺货：同样落到第 5 步但没有新账单，不能把旧账单当成这次的。
	portal.mu.Lock()
	portal.invoices, portal.serveNoInvoice = []int{29104}, true
	portal.mu.Unlock()
	if _, err := orderer.PlaceOrder(context.Background(), env, spec); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("step 5 without a new invoice must fail, got %v", err)
	}
}
