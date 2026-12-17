package dmit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

func newTestEnv(t *testing.T, baseURL string, slv solver.Solver) provider.Env {
	t.Helper()
	client, err := fetch.NewHTTPClient(0, "")
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	sess, err := fetch.NewSession(baseURL, nil, "")
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return provider.Env{Site: domain.Site{Name: "DMIT", BaseURL: baseURL}, Client: client, Session: sess, Solver: slv}
}

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "dmit", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func TestParseCartFixture(t *testing.T) {
	raw, err := New(domain.Site{Kind: Kind, BaseURL: "https://www.dmit.io"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := raw.(*Provider)
	products, err := p.ParseCart(loadFixture(t, "cart.html"), "https://www.dmit.io/cart.php?language=english")
	if err != nil {
		t.Fatalf("ParseCart: %v", err)
	}
	if len(products) != 8 {
		t.Fatalf("got %d products, want 8", len(products))
	}

	byID := map[string]domain.Product{}
	for _, prod := range products {
		byID[prod.ID] = prod
	}

	hkg := byID["265"]
	if hkg.Name != "HKG.AS3.Pro.TINY" {
		t.Fatalf("pid 265 name = %q", hkg.Name)
	}
	if hkg.Group != "Hong Kong · Pro" {
		t.Fatalf("pid 265 group = %q", hkg.Group)
	}
	if len(hkg.Category) != 2 || hkg.Category[0] != "Hong Kong" || hkg.Category[1] != "Pro" || hkg.Region != "中国香港" || hkg.Line != "Premium (Pro)" {
		t.Fatalf("pid 265 taxonomy = cat:%v region:%q line:%q", hkg.Category, hkg.Region, hkg.Line)
	}
	if hkg.Stock.Status != domain.StockIn {
		t.Fatalf("pid 265 stock = %+v, want in", hkg.Stock)
	}
	if len(hkg.Prices) != 1 || hkg.Prices[0].Amount.Cents != 3990 || hkg.Prices[0].Amount.Currency != "USD" || hkg.Prices[0].Cycle != domain.CycleMonthly {
		t.Fatalf("pid 265 prices = %+v", hkg.Prices)
	}
	if hkg.Specs.CPU != "1" || hkg.Specs.RAMMB != 1024 || hkg.Specs.DiskGB != 20 {
		t.Fatalf("pid 265 specs = %+v", hkg.Specs)
	}
	if hkg.Specs.TrafficGB != 500 || hkg.Specs.BandwidthMbps != 1000 {
		t.Fatalf("pid 265 traffic/bw = %d/%d", hkg.Specs.TrafficGB, hkg.Specs.BandwidthMbps)
	}
	if !strings.Contains(hkg.Specs.Location, "Hong Kong") || !strings.Contains(hkg.Specs.IPType, "IPv4") {
		t.Fatalf("pid 265 location/ip = %q / %q", hkg.Specs.Location, hkg.Specs.IPType)
	}
	if hkg.Specs.Extra["generation"] != "AS3" || hkg.Specs.Extra["routing"] != "Premium" || hkg.Specs.Extra["transfer"] != "Bidirectional" {
		t.Fatalf("pid 265 extra = %+v", hkg.Specs.Extra)
	}

	lax := byID["253"]
	if lax.Name != "LAX.AS3.Pro.TINY" || lax.Group != "Los Angeles · Pro" {
		t.Fatalf("pid 253 = %q / %q", lax.Name, lax.Group)
	}
	if lax.Stock.Status != domain.StockOut || lax.Stock.Qty == nil || *lax.Stock.Qty != 0 {
		t.Fatalf("pid 253 stock = %+v, want out qty=0", lax.Stock)
	}

	// Verify region + network filtering.
	filteredRaw, err := New(domain.Site{
		Kind:   Kind,
		Config: map[string]string{configRegions: "LAX, TYO", configNetworks: "Premium"},
	})
	if err != nil {
		t.Fatalf("New filtered: %v", err)
	}
	filtered, err := filteredRaw.(*Provider).ParseCart(loadFixture(t, "cart.html"), "https://www.dmit.io/cart.php?language=english")
	if err != nil {
		t.Fatalf("ParseCart filtered: %v", err)
	}
	if len(filtered) != 2 {
		t.Fatalf("filtered len = %d (%+v), want 2 (LAX Pro + TYO Pro)", len(filtered), filtered)
	}
}

func TestCatalogExtraPIDs(t *testing.T) {
	cartHTML := loadFixture(t, "cart.html")
	oosHTML := []byte(`<html><head><title>Shopping Cart</title></head><body><h1>Out of Stock</h1><p>We are currently out of stock on this item.</p></body></html>`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/cart.php" && r.URL.Query().Get("a") == "":
			_, _ = w.Write(cartHTML)
		case r.URL.Path == "/cart.php" && r.URL.Query().Get("a") == "add":
			switch r.URL.Query().Get("pid") {
			case "183", "186", "188":
				_, _ = w.Write(oosHTML)
			case "218":
				_, _ = w.Write([]byte(`<html><head><title>Configure - DMIT</title></head><body><div class="product-info"><span class="product-title">LAX.EB.CORONA</span></div><form id="frmConfigureProduct"><select name="billingcycle"><option value="annually">$49.90 USD Annually</option></select></form></body></html>`))
			case "999":
				_, _ = w.Write([]byte(`<html><head><title>Configure - DMIT</title></head><body><div class="product-info"><span class="product-title">LAX.Custom</span></div><form id="frmConfigureProduct"><select name="billingcycle"><option value="annually">$39.90 USD Annually</option></select></form></body></html>`))
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 留空 extra_pids 时默认也会探测 4 个内置特价 PID。
	rawDefault, err := New(domain.Site{
		Kind:    Kind,
		BaseURL: srv.URL,
		Config:  map[string]string{configRegions: "HKG", configNetworks: "Pro"},
	})
	if err != nil {
		t.Fatalf("New default: %v", err)
	}
	env := newTestEnv(t, srv.URL, nil)
	catDefault, err := rawDefault.Catalog(context.Background(), env)
	if err != nil {
		t.Fatalf("Catalog default: %v", err)
	}
	if len(catDefault.Products) != 5 {
		t.Fatalf("got %d products, want 5 (1 HKG Pro + 4 builtin extra)", len(catDefault.Products))
	}
	byID := map[string]domain.Product{}
	for _, prod := range catDefault.Products {
		byID[prod.ID] = prod
	}
	for id, wantName := range map[string]string{"183": "LAX.Pro.WEE", "186": "LAX.Pro.MALIBU", "188": "LAX.EB.WEE"} {
		if byID[id].Stock.Status != domain.StockOut || byID[id].Name != wantName {
			t.Fatalf("builtin %s = %+v, want OOS %q", id, byID[id], wantName)
		}
	}
	if byID["218"].Stock.Status != domain.StockIn || byID["218"].Name != "LAX.EB.CORONA" || len(byID["218"].Prices) != 1 || byID["218"].Prices[0].Amount.Cents != 4990 {
		t.Fatalf("builtin 218 = %+v", byID["218"])
	}

	// 追加 extra_pids 与内置合并去重，并支持覆盖内置名称。
	rawMerged, err := New(domain.Site{
		Kind:    Kind,
		BaseURL: srv.URL,
		Config:  map[string]string{configRegions: "HKG", configNetworks: "Pro", configExtraPID: "183, 218:CustomCorona, 999"},
	})
	if err != nil {
		t.Fatalf("New merged: %v", err)
	}
	catMerged, err := rawMerged.Catalog(context.Background(), env)
	if err != nil {
		t.Fatalf("Catalog merged: %v", err)
	}
	if len(catMerged.Products) != 6 {
		t.Fatalf("got %d products, want 6 (1 HKG Pro + 4 builtin + 1 custom)", len(catMerged.Products))
	}
	byID = map[string]domain.Product{}
	for _, prod := range catMerged.Products {
		byID[prod.ID] = prod
	}
	if byID["183"].Name != "LAX.Pro.WEE" {
		t.Fatalf("pid 183 without name should keep builtin name, got %q", byID["183"].Name)
	}
	if byID["218"].Name != "CustomCorona" {
		t.Fatalf("pid 218 name override failed, got %q", byID["218"].Name)
	}
	if byID["999"].Stock.Status != domain.StockIn || byID["999"].Name != "LAX.Custom" {
		t.Fatalf("custom 999 = %+v", byID["999"])
	}
}

func TestLoginAndCheckSession(t *testing.T) {
	var mu sync.Mutex
	loggedIn := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		isAuthed := loggedIn
		mu.Unlock()
		switch r.URL.Path {
		case "/clientarea.php":
			if !isAuthed {
				_, _ = w.Write([]byte(`<html><head><title>Client Area - DMIT</title></head><body><form method="post" action="/dologin.php" class="login-form"><input type="hidden" name="token" value="csrf123"><input name="username"><input type="password" name="password"></form></body></html>`))
				return
			}
			_, _ = w.Write([]byte(`<html><head><title>Client Area - DMIT</title></head><body><div class="user-textinfo"><span class="text-default">Gengu Lin</span><span class="text-muted">gengu@example.com</span></div><div class="balance-text">$12.50 USD</div><a href="/logout.php">Logout</a></body></html>`))
		case "/dologin.php":
			_ = r.ParseForm()
			if r.FormValue("username") == "gengu@example.com" && r.FormValue("password") == "secret" && r.FormValue("token") == "csrf123" {
				mu.Lock()
				loggedIn = true
				mu.Unlock()
				http.Redirect(w, r, "/clientarea.php", http.StatusFound)
				return
			}
			_, _ = w.Write([]byte(`<html><head><title>Login</title></head><body><div class="alert alert-danger">Login Details Incorrect.</div><form method="post" action="/dologin.php"><input name="username"><input type="password" name="password"></form></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	raw, _ := New(domain.Site{Kind: Kind, BaseURL: srv.URL})
	p := raw.(*Provider)
	env := newTestEnv(t, srv.URL, nil)

	if _, err := p.CheckSession(context.Background(), env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("CheckSession before login = %v, want ErrSessionExpired", err)
	}
	if _, err := p.Login(context.Background(), env, domain.Credentials{Username: "gengu@example.com", Password: "wrong"}); !errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("Login wrong password = %v, want ErrLoginFailed", err)
	}
	info, err := p.Login(context.Background(), env, domain.Credentials{Username: "gengu@example.com", Password: "secret"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if info.Identity != "gengu@example.com" || info.Balance == nil || info.Balance.Cents != 1250 {
		t.Fatalf("Login info = %+v", info)
	}
	info2, err := p.CheckSession(context.Background(), env)
	if err != nil || info2.Identity != "gengu@example.com" {
		t.Fatalf("CheckSession after login = %+v, err=%v", info2, err)
	}
	if got := decodeCFEmail("3a5d5f545d4f7a5f425b574a565f14595557"); got != "gengu@example.com" {
		t.Fatalf("decodeCFEmail = %q, want gengu@example.com", got)
	}
}

type stubSolver struct {
	mu    sync.Mutex
	token string
	seen  solver.Challenge
}

func (s *stubSolver) Name() string              { return "stub" }
func (s *stubSolver) Supports(solver.Kind) bool { return true }
func (s *stubSolver) Solve(_ context.Context, c solver.Challenge) (solver.Solution, error) {
	s.mu.Lock()
	s.seen = c
	tok := s.token
	s.mu.Unlock()
	return solver.Solution{Token: tok, SolvedBy: "stub"}, nil
}

func TestPlaceOrderDryRunAndSubmit(t *testing.T) {
	var (
		mu             sync.Mutex
		gotSSHKey      string
		gotBetaAck     string
		gotTurnstile   string
		gotGateway     string
		submitCalls    int
		rejectSSHOnAdd bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/cart.php" && q.Get("a") == "view":
			_, _ = w.Write([]byte(`<html><body><a href="/logout.php">Logout</a><input type="hidden" name="token" value="tok1"></body></html>`))
		case r.URL.Path == "/cart.php" && q.Get("a") == "empty":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/cart.php" && q.Get("a") == "add":
			_, _ = w.Write([]byte(`<html><body><a href="/logout.php">Logout</a><form id="frmConfigureProduct"><input type="hidden" name="token" value="tok2"><input type="hidden" name="i" value="0"><input type="hidden" name="beta_ack" value="" id="inputBetaAck"><select name="billingcycle"><option value="monthly" selected>Monthly</option></select><input name="hostname" value=""><input name="rootpw" value="N/A"><textarea id="dmitSshKey" name="customfield[2278]"></textarea></form></body></html>`))
		case r.URL.Path == "/cart.php" && r.Method == http.MethodPost && q.Get("a") == "":
			_ = r.ParseForm()
			mu.Lock()
			gotSSHKey = r.FormValue("customfield[2278]")
			gotBetaAck = r.FormValue("beta_ack")
			reject := rejectSSHOnAdd
			mu.Unlock()
			if reject {
				// Simulate FlareSolverr wrapping bare <li> error in <html><body>...</body></html>
				_, _ = w.Write([]byte(`<html><head></head><body><li>Please enter an SSH public key, or generate one in your browser.</li></body></html>`))
				return
			}
			_, _ = w.Write([]byte(`<html><head></head><body></body></html>`))
		case r.URL.Path == "/cart.php" && q.Get("a") == "checkout" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`<html><body><a href="/logout.php">Logout</a><div id="subtotal">$39.90 USD</div><div id="totalDueToday">$39.90 USD</div><form id="frmCheckout" method="post" action="/cart.php?a=checkout"><input type="hidden" name="token" value="tok3"><input type="radio" name="paymentmethod" value="stripe_next" checked><input type="radio" name="paymentmethod" value="antom_alipay_cn"><div class="cf-turnstile" data-sitekey="0x4AAAAAAGRTGgI3bhlA34sH"></div></form></body></html>`))
		case r.URL.Path == "/cart.php" && q.Get("a") == "checkout" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			mu.Lock()
			submitCalls++
			gotGateway = r.FormValue("paymentmethod")
			gotTurnstile = r.FormValue("cf-turnstile-response")
			mu.Unlock()
			http.Redirect(w, r, "/cart.php?a=complete&id=99881", http.StatusFound)
		case r.URL.Path == "/cart.php" && q.Get("a") == "complete":
			_, _ = w.Write([]byte(`<html><body><a href="/logout.php">Logout</a><p>Your Order Number is: <strong>99881</strong></p><a href="viewinvoice.php?id=77665">Pay Invoice</a></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	raw, _ := New(domain.Site{Kind: Kind, BaseURL: srv.URL})
	p := raw.(*Provider)
	stub := &stubSolver{token: "ts-token-ok"}
	env := newTestEnv(t, srv.URL, stub)

	// 1. DryRun fills ephemeral ssh-ed25519 key and stops before checkout submit.
	dryRes, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "265", Gateway: "antom_alipay_cn", DryRun: true})
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if dryRes.Total.Cents != 3990 || !strings.Contains(dryRes.Message, "gateway=antom_alipay_cn") || !strings.Contains(dryRes.Message, "captcha=turnstile") {
		t.Fatalf("DryRun result = %+v", dryRes)
	}
	mu.Lock()
	ssh1, beta1, submits1 := gotSSHKey, gotBetaAck, submitCalls
	mu.Unlock()
	if !strings.HasPrefix(ssh1, "ssh-ed25519 ") {
		t.Fatalf("expected auto-generated ssh-ed25519 pubkey, got %q", ssh1)
	}
	if beta1 != "1" {
		t.Fatalf("expected beta_ack=1, got %q", beta1)
	}
	if submits1 != 0 {
		t.Fatalf("DryRun should not submit checkout, got %d submits", submits1)
	}

	// 2. Full PlaceOrder uses provided SSHKey, solves Turnstile, and parses OrderID + InvoiceID.
	res, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{
		ProductID: "265",
		Gateway:   "antom_alipay_cn",
		SSHKey:    "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey user@host",
	})
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if res.OrderID != "99881" || res.InvoiceID != "77665" || res.PayURL != srv.URL+"/viewinvoice.php?id=77665" {
		t.Fatalf("PlaceOrder result = %+v", res)
	}
	mu.Lock()
	ssh2, gw2, ts2 := gotSSHKey, gotGateway, gotTurnstile
	mu.Unlock()
	if ssh2 != "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey user@host" || gw2 != "antom_alipay_cn" || ts2 != "ts-token-ok" {
		t.Fatalf("unexpected submitted values: ssh=%q gw=%q ts=%q", ssh2, gw2, ts2)
	}

	// 3. FlareSolverr-wrapped AJAX <li> error surfaces ErrOrderRejected.
	mu.Lock()
	rejectSSHOnAdd = true
	mu.Unlock()
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "265", DryRun: true}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("expected ErrOrderRejected on wrapped ajax error, got %v", err)
	}
}

func TestRefreshProduct(t *testing.T) {
	var hitPaths []string
	var oos bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitPaths = append(hitPaths, r.URL.RequestURI())
		if oos {
			_, _ = w.Write([]byte(`<html><body><h1>Out of Stock</h1><p>We are currently out of stock on this item.</p></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<html><body><form id="frmConfigureProduct">
			<select id="inputBillingcycle" name="billingcycle">
				<option value="monthly">$6.90 USD Monthly</option>
				<option value="quarterly">$20.00 USD Quarterly</option>
				<option value="annually">$69.00 USD Annually</option>
			</select>
		</form></body></html>`))
	}))
	defer srv.Close()

	raw, err := New(domain.Site{Kind: Kind, BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	p := raw.(*Provider)
	env := newTestEnv(t, srv.URL, nil)
	base := domain.Product{
		ID:       "198",
		SiteID:   "dmit",
		Name:     "LAX.EB.INTRO",
		Category: []string{"LAX", "Eyeball"},
		Region:   "LAX",
		Line:     "Eyeball",
		Specs:    domain.Specs{CPU: "1", RAMMB: 1024},
		Stock:    domain.Stock{Status: domain.StockOut},
		Prices: []domain.Price{
			{Cycle: domain.CycleMonthly, Amount: domain.Money{Cents: 600, Currency: "USD"}, Setup: domain.Money{Cents: 100, Currency: "USD"}},
		},
	}

	// 1. In stock: preserves metadata, updates stock and matching cycle price (keeps setup fee).
	refreshed, err := p.RefreshProduct(context.Background(), env, base)
	if err != nil {
		t.Fatalf("RefreshProduct in stock: %v", err)
	}
	if refreshed.Stock.Status != domain.StockIn {
		t.Fatalf("want StockIn, got %+v", refreshed.Stock)
	}
	if refreshed.Name != "LAX.EB.INTRO" || refreshed.Region != "LAX" || refreshed.Specs.CPU != "1" {
		t.Fatalf("metadata lost: %+v", refreshed)
	}
	if len(refreshed.Prices) != 1 || refreshed.Prices[0].Cycle != domain.CycleMonthly || refreshed.Prices[0].Amount.Cents != 690 || refreshed.Prices[0].Setup.Cents != 100 {
		t.Fatalf("unexpected prices: %+v", refreshed.Prices)
	}
	if len(hitPaths) != 1 || hitPaths[0] != "/cart.php?a=add&pid=198&language=english" {
		t.Fatalf("unexpected requests: %v", hitPaths)
	}

	// 2. Out of stock: updates stock to StockOut qty 0 and preserves existing prices.
	oos = true
	refreshedOOS, err := p.RefreshProduct(context.Background(), env, refreshed)
	if err != nil {
		t.Fatalf("RefreshProduct OOS: %v", err)
	}
	if refreshedOOS.Stock.Status != domain.StockOut || refreshedOOS.Stock.Qty == nil || *refreshedOOS.Stock.Qty != 0 {
		t.Fatalf("want StockOut qty 0, got %+v", refreshedOOS.Stock)
	}
	if len(refreshedOOS.Prices) != 1 || refreshedOOS.Prices[0].Amount.Cents != 690 {
		t.Fatalf("OOS should preserve prices, got %+v", refreshedOOS.Prices)
	}

	// 3. Empty ID returns ErrNotSupported.
	if _, err := p.RefreshProduct(context.Background(), env, domain.Product{}); !errors.Is(err, provider.ErrNotSupported) {
		t.Fatalf("want ErrNotSupported, got %v", err)
	}
}

// cancelServer 模拟 DMIT 客户区：服务列表页由前端渲染（HTML 无 productdetails 链接），数据来自 get_products.php。
func cancelServer(t *testing.T, kernel func(w http.ResponseWriter), servicesHTML string, cancelPosts *int) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.URL.Path == kernelProductsPath:
			kernel(w)
		case r.URL.Path == "/clientarea.php" && q.Get("action") == "services":
			_, _ = w.Write([]byte(servicesHTML))
		case r.URL.Path == "/clientarea.php" && q.Get("action") == "productdetails":
			invoice := map[string]string{"1002": "900002", "1000": "900001", "1001": "555"}[q.Get("id")]
			_, _ = w.Write([]byte(`<html><body><a href="/logout.php">Logout</a><a href="viewinvoice.php?id=` + invoice + `">Invoice</a></body></html>`))
		case r.URL.Path == "/clientarea.php" && q.Get("action") == "cancel" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`<html><body><a href="/logout.php">Logout</a><form method="post" action="/clientarea.php?action=cancel&id=` + q.Get("id") + `"><input type="hidden" name="token" value="tk"><textarea name="cancellationreason"></textarea><select name="type"><option value="Immediate">Immediate</option></select></form></body></html>`))
		case r.URL.Path == "/clientarea.php" && q.Get("action") == "cancel" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			if r.FormValue("type") != "Immediate" || r.FormValue("token") != "tk" {
				t.Errorf("unexpected cancel form: %v", r.Form)
			}
			mu.Lock()
			*cancelPosts++
			mu.Unlock()
			_, _ = w.Write([]byte(`<html><body><a href="/logout.php">Logout</a><div class="alert alert-success">Cancellation Request Received</div></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestCancelOrderViaKernelProducts(t *testing.T) {
	const jsRendered = `<html><body><a href="/logout.php">Logout</a><div id="app">Loading...</div></body></html>`
	kernelJSON := `{"result":"success","data":{"items":[{"id":1000,"status":"active"},{"id":1002,"productname":"HKG.AS3.T1.TINY","status":"pending"}],"total":2}}`

	t.Run("pending service is reported as not supported without visiting cancel page", func(t *testing.T) {
		posts := 0
		srv := cancelServer(t, func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(kernelJSON))
		}, jsRendered, &posts)
		defer srv.Close()
		raw, _ := New(domain.Site{Kind: Kind, BaseURL: srv.URL})
		err := raw.(*Provider).CancelOrder(context.Background(), newTestEnv(t, srv.URL, nil), domain.OrderResult{PayURL: srv.URL + "/viewinvoice.php?id=900002"})
		if !errors.Is(err, provider.ErrNotSupported) || !strings.Contains(err.Error(), "1002") || !strings.Contains(err.Error(), "pending") {
			t.Fatalf("expected ErrNotSupported for pending service 1002, got %v", err)
		}
		if posts != 0 {
			t.Fatalf("pending service must not be cancelled, got %d posts", posts)
		}
	})

	// 订单付款后仍是「已锁单」：非待开通的服务一律不提交取消，哪怕取消页给了表单。
	for _, status := range []string{"active", "Suspended", "cancelled", ""} {
		t.Run("service with status "+strconv.Quote(status)+" is never cancelled", func(t *testing.T) {
			posts := 0
			body := `{"result":"success","data":{"items":[{"id":1000,"status":"` + status + `"}]}}`
			srv := cancelServer(t, func(w http.ResponseWriter) {
				// 经 FlareSolverr 取回时 JSON 包在 <pre> 里。
				_, _ = w.Write([]byte(`<html><head></head><body><pre style="word-wrap: break-word;">` + strings.ReplaceAll(body, `"`, "&quot;") + `</pre></body></html>`))
			}, jsRendered, &posts)
			defer srv.Close()
			raw, _ := New(domain.Site{Kind: Kind, BaseURL: srv.URL})
			err := raw.(*Provider).CancelOrder(context.Background(), newTestEnv(t, srv.URL, nil), domain.OrderResult{InvoiceID: "900001"})
			if !errors.Is(err, provider.ErrNotSupported) || !strings.Contains(err.Error(), "1000") {
				t.Fatalf("expected ErrNotSupported for service 1000, got %v", err)
			}
			if posts != 0 {
				t.Fatalf("service must not be cancelled, got %d posts", posts)
			}
		})
	}

	t.Run("HTML fallback has no status and is never cancelled", func(t *testing.T) {
		posts := 0
		srv := cancelServer(t, func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) },
			`<html><body><a href="/logout.php">Logout</a><a href="clientarea.php?action=productdetails&amp;id=1001">svc</a></body></html>`, &posts)
		defer srv.Close()
		raw, _ := New(domain.Site{Kind: Kind, BaseURL: srv.URL})
		err := raw.(*Provider).CancelOrder(context.Background(), newTestEnv(t, srv.URL, nil), domain.OrderResult{InvoiceID: "555"})
		if !errors.Is(err, provider.ErrNotSupported) || !strings.Contains(err.Error(), "1001") {
			t.Fatalf("expected ErrNotSupported for service 1001, got %v", err)
		}
		if posts != 0 {
			t.Fatalf("service must not be cancelled, got %d posts", posts)
		}
	})

	t.Run("kernel error is surfaced when nothing is found", func(t *testing.T) {
		posts := 0
		srv := cancelServer(t, func(w http.ResponseWriter) { _, _ = w.Write([]byte(`not json`)) }, jsRendered, &posts)
		defer srv.Close()
		raw, _ := New(domain.Site{Kind: Kind, BaseURL: srv.URL})
		err := raw.(*Provider).CancelOrder(context.Background(), newTestEnv(t, srv.URL, nil), domain.OrderResult{InvoiceID: "900002"})
		if err == nil || !strings.Contains(err.Error(), kernelProductsPath) {
			t.Fatalf("expected kernel parse error, got %v", err)
		}
	})
}
