package vmiss

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/engine"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/vmiss/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func newTestProvider(t *testing.T, cfg map[string]string) *Provider {
	t.Helper()
	inst, err := New(domain.Site{ID: "vmiss", Kind: Kind, Name: "VMISS", BaseURL: "https://app.vmiss.com", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	return inst.(*Provider)
}

func TestDiscoverGroupsFromFixture(t *testing.T) {
	body := readFixture(t, "cn_hk_std.html")
	doc, err := htmlutil.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	got := discoverGroups(doc)
	want := []string{
		"dedicated-server",
		"dedicated-server-la-9929",
		"cn-hong-kong-bgp",
		"cn-hk-std",
		"cn-hong-kong-intl",
		"jp-osaka-iij",
		"jp-tokyo-bgp",
		"jp-tokyo-iij",
		"jp-tokyo-std",
		"kr-seoul-intl",
		"us-los-angeles-tri",
		"us-los-angeles-9929",
		"us-los-angeles-cmin2",
		"us-los-angeles-cn2",
		"others",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("discoverGroups:\n got  = %v\n want = %v", got, want)
	}
}

func TestParseGroupVPS(t *testing.T) {
	p := newTestProvider(t, nil)
	body := readFixture(t, "cn_hk_std.html")
	products, err := p.ParseGroup(body, "cn-hk-std", "https://app.vmiss.com/store/cn-hk-std")
	if err != nil {
		t.Fatal(err)
	}
	if len(products) != 5 {
		t.Fatalf("want 5 products, got %d", len(products))
	}
	basic := products[0]
	if basic.ID != "90" || basic.Name != "CN.HK.STD.Basic" || basic.Group != "cn-hk-std" {
		t.Fatalf("basic meta wrong: %+v", basic)
	}
	if !slices.Equal(basic.Category, []string{"Hong Kong", "STD"}) || basic.Region != "中国香港" || basic.Line != "STD 标准" {
		t.Fatalf("taxonomy wrong: cat=%v region=%q line=%q", basic.Category, basic.Region, basic.Line)
	}
	if basic.Stock.Status != domain.StockIn || basic.Stock.Qty == nil || *basic.Stock.Qty != 2 {
		t.Fatalf("want 2 available, got %+v", basic.Stock)
	}
	if len(basic.Prices) != 1 || basic.Prices[0].Cycle != domain.CycleMonthly || basic.Prices[0].Amount != (domain.Money{Cents: 1200, Currency: "CAD"}) {
		t.Fatalf("price wrong: %+v", basic.Prices)
	}
	s := basic.Specs
	if s.CPU != "1" || s.RAMMB != 1024 || s.DiskGB != 10 || s.BandwidthMbps != 100 || s.TrafficGB != 300 || !strings.Contains(s.IPType, "IPv4") {
		t.Fatalf("specs wrong: %+v", s)
	}
	if basic.URL != "https://app.vmiss.com/store/cn-hk-std/basic" {
		t.Fatalf("order url wrong: %s", basic.URL)
	}
}

func TestParseGroupMultiCycleINTL(t *testing.T) {
	p := newTestProvider(t, nil)
	body := readFixture(t, "cn_hk_intl.html")
	products, err := p.ParseGroup(body, "cn-hong-kong-intl", "https://app.vmiss.com/store/cn-hong-kong-intl")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]domain.Product{}
	for _, prod := range products {
		byID[prod.ID] = prod
	}
	if basic := byID["38"]; basic.Prices[0].Cycle != domain.CycleAnnually || basic.Prices[0].Amount != (domain.Money{Cents: 3000, Currency: "CAD"}) {
		t.Fatalf("product38 should be $30.00 CAD annually, got %+v", basic.Prices)
	}
	if pro := byID["40"]; pro.Prices[0].Cycle != domain.CycleSemiannually || pro.Prices[0].Amount != (domain.Money{Cents: 5400, Currency: "CAD"}) {
		t.Fatalf("product40 should be $54.00 CAD semiannually, got %+v", pro.Prices)
	}
	if ultra := byID["43"]; ultra.Prices[0].Cycle != domain.CycleMonthly || ultra.Prices[0].Amount != (domain.Money{Cents: 1800, Currency: "CAD"}) {
		t.Fatalf("product43 should be $18.00 CAD monthly, got %+v", ultra.Prices)
	}
}

func TestParseGroupDedicatedServerDisambiguatesNames(t *testing.T) {
	p := newTestProvider(t, nil)
	body := readFixture(t, "dedicated_server.html")
	products, err := p.ParseGroup(body, "dedicated-server", "https://app.vmiss.com/store/dedicated-server")
	if err != nil {
		t.Fatal(err)
	}
	if len(products) != 3 {
		t.Fatalf("want 3 dedicated servers, got %d", len(products))
	}
	byID := map[string]domain.Product{}
	for _, prod := range products {
		byID[prod.ID] = prod
	}
	p107, p106 := byID["107"], byID["106"]
	if p107.Name != "DS.CN.HK.BGP.V2 (32G)" || p106.Name != "DS.CN.HK.BGP.V2 (64G)" {
		t.Fatalf("duplicate DS names must be disambiguated by RAM: 107=%q 106=%q", p107.Name, p106.Name)
	}
	if !slices.Equal(p107.Category, []string{"Dedicated Server", "Hong Kong"}) || p107.Region != "中国香港" || p107.Line != "独服 (Bare Metal)" {
		t.Fatalf("DS taxonomy wrong: cat=%v region=%q line=%q", p107.Category, p107.Region, p107.Line)
	}
	if p107.Stock.Status != domain.StockIn || p107.Stock.Qty == nil || *p107.Stock.Qty != 3 {
		t.Fatalf("p107 stock wrong: %+v", p107.Stock)
	}
	if p107.Specs.RAMMB != 32768 || p107.Specs.DiskGB != 960 || p107.Specs.IPType != "3 IPv4" {
		t.Fatalf("p107 specs wrong: %+v", p107.Specs)
	}
	if !strings.Contains(p107.Specs.Extra["cpu_model"], "6138") {
		t.Fatalf("expected cpu_model in Extra: %+v", p107.Specs.Extra)
	}
}

func TestParseGroupOthersOneTime(t *testing.T) {
	p := newTestProvider(t, nil)
	body := readFixture(t, "others.html")
	products, err := p.ParseGroup(body, "others", "https://app.vmiss.com/store/others")
	if err != nil {
		t.Fatal(err)
	}
	if len(products) != 1 || products[0].ID != "30" || products[0].Name != "IP Replacement" {
		t.Fatalf("unexpected others product: %+v", products)
	}
	if len(products[0].Prices) != 1 || products[0].Prices[0].Cycle != domain.CycleOneTime || products[0].Prices[0].Amount != (domain.Money{Cents: 500, Currency: "CAD"}) {
		t.Fatalf("IP Replacement should be $5.00 CAD onetime, got %+v", products[0].Prices)
	}
}

func TestClassifyGroupAllAndFutureGroups(t *testing.T) {
	cases := []struct {
		title    string
		slug     string
		wantCat  []string
		wantReg  string
		wantLine string
	}{
		{"CN - HongKong - BGP", "cn-hong-kong-bgp", []string{"Hong Kong", "BGP"}, "中国香港", "BGP 优化"},
		{"JP - Osaka - IIJ", "jp-osaka-iij", []string{"Osaka", "IIJ"}, "日本 大阪", "IIJ"},
		{"JP - Tokyo - IIJ", "jp-tokyo-iij", []string{"Tokyo", "IIJ"}, "日本 东京", "IIJ"},
		{"KR - Seoul - INTL", "kr-seoul-intl", []string{"Seoul", "INTL"}, "韩国 首尔", "INTL 国际"},
		{"US - LosAngeles - CN2 GIA", "us-los-angeles-cn2", []string{"Los Angeles", "CN2 GIA"}, "美国 洛杉矶", "CN2 GIA"},
		{"US - LosAngeles - CMIN2", "us-los-angeles-cmin2", []string{"Los Angeles", "CMIN2"}, "美国 洛杉矶", "CMIN2"},
		{"US - LosAngeles - 9929", "us-los-angeles-9929", []string{"Los Angeles", "9929"}, "美国 洛杉矶", "CUII 9929"},
		{"US - LosAngeles - TRI", "us-los-angeles-tri", []string{"Los Angeles", "TRI"}, "美国 洛杉矶", "TRI 三网优化"},
		{"Dedicated Server - LA - 9929", "dedicated-server-la-9929", []string{"Dedicated Server", "Los Angeles"}, "美国 洛杉矶", "独服 (Bare Metal)"},
		{"SG - Singapore - BGP", "sg-singapore-bgp", []string{"Singapore", "BGP"}, "新加坡", "BGP 优化"},
		{"US - SanJose - CMIN2", "us-sanjose-cmin2", []string{"San Jose", "CMIN2"}, "美国 圣何塞", "CMIN2"},
	}
	for _, tc := range cases {
		cat, reg, line := classifyGroup(tc.title, tc.slug)
		if !slices.Equal(cat, tc.wantCat) || reg != tc.wantReg || line != tc.wantLine {
			t.Errorf("classifyGroup(%q, %q) = (%v, %q, %q), want (%v, %q, %q)", tc.title, tc.slug, cat, reg, line, tc.wantCat, tc.wantReg, tc.wantLine)
		}
	}
}

// TestCatalogAutoDiscoveryAndNewMachineDetection 验证自动发现全部分组、首页不重复请求，
// 且服务端后续新增分组或新机型时能立即被发现并产生 new_product / restock 事件。
func TestCatalogAutoDiscoveryAndNewMachineDetection(t *testing.T) {
	var (
		mu       sync.Mutex
		hasNew   bool
		hitPaths []string
	)
	page := func(slug, title string, groups [][2]string, cards string) string {
		var sb strings.Builder
		sb.WriteString(`<html><head><title>` + title + ` - VMISS</title></head><body><div class="sidebar">`)
		for _, g := range groups {
			active := ""
			if g[0] == slug {
				active = " active"
			}
			fmt.Fprintf(&sb, `<a id="Secondary_Sidebar-Categories-%s" class="list-group-item%s" href="/store/%s">%s</a>`, g[0], active, g[0], g[1])
		}
		sb.WriteString(`</div><h1 class="main-header-title">` + title + `</h1><div class="products">` + cards + `</div></body></html>`)
		return sb.String()
	}
	card := func(pid, name, price, qty, href string) string {
		return fmt.Sprintf(`<div class="package" id="product%s"><h3 class="package-title">%s</h3><div class="price-amount">%s</div><div class="price-cycle">Monthly</div><div class="package-qty">%s</div><div class="package-content">1 Core
1024 MB
10GB SSD
100Mbps Port
500GB Bandwidth
1 IPv4 Included</div><a class="btn-order-now" href="%s">Order Now</a></div>`, pid, name, price, qty, href)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hitPaths = append(hitPaths, r.URL.Path)
		includeNew := hasNew
		mu.Unlock()

		groups := [][2]string{{"cn-hk-std", "CN - HongKong - STD"}, {"jp-tokyo-iij", "JP - Tokyo - IIJ"}}
		if includeNew {
			groups = append(groups, [2]string{"sg-singapore-bgp", "SG - Singapore - BGP"})
		}
		switch r.URL.Path {
		case "/store":
			http.Redirect(w, r, "/store/cn-hk-std?language=english", http.StatusFound)
		case "/store/cn-hk-std":
			cards := card("90", "CN.HK.STD.Basic", "$12.00 CAD", "0 Available", "/store/cn-hk-std/basic")
			if includeNew {
				cards += card("199", "CN.HK.STD.Mini", "$6.00 CAD", "5 Available", "/store/cn-hk-std/mini")
			}
			fmt.Fprint(w, page("cn-hk-std", "CN - HongKong - STD", groups, cards))
		case "/store/jp-tokyo-iij":
			fmt.Fprint(w, page("jp-tokyo-iij", "JP - Tokyo - IIJ", groups, card("67", "JP.TKY.IIJ.Basic", "$5.00 CAD", "3 Available", "/store/jp-tokyo-iij/basic")))
		case "/store/sg-singapore-bgp":
			fmt.Fprint(w, page("sg-singapore-bgp", "SG - Singapore - BGP", groups, card("201", "SG.BGP.Basic", "$8.00 CAD", "10 Available", "/store/sg-singapore-bgp/basic")))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	site := domain.Site{ID: "vmiss", Kind: Kind, Name: "VMISS", BaseURL: srv.URL, Config: map[string]string{}}
	inst, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	p := inst.(*Provider)
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(srv.URL, nil, "")
	env := provider.Env{Site: site, Client: client, Session: session}

	// 首次轮询：发现 2 个分组、2 款商品，且落地页 cn-hk-std 不重复拉取。
	cat1, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatalf("first catalog: %v", err)
	}
	if len(cat1.Products) != 2 {
		t.Fatalf("want 2 products initially, got %d", len(cat1.Products))
	}
	mu.Lock()
	firstHits := append([]string(nil), hitPaths...)
	hitPaths = nil
	hasNew = true
	mu.Unlock()
	if !slices.Equal(firstHits, []string{"/store", "/store/cn-hk-std", "/store/jp-tokyo-iij"}) {
		t.Fatalf("landing group should not be fetched twice, got %v", firstHits)
	}

	// 服务端新增：旧分组内加新机型 199 + 新增新加坡分组与机型 201。
	cat2, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatalf("second catalog: %v", err)
	}
	if len(cat2.Products) != 4 {
		t.Fatalf("want 4 products after server adds new group & plan, got %d", len(cat2.Products))
	}
	events := engine.Diff("vmiss", cat1.Products, cat2.Products)
	newIDs := map[string]bool{}
	restockIDs := map[string]bool{}
	for _, ev := range events {
		if ev.Type == domain.EventNewProduct {
			newIDs[ev.ProductID] = true
		}
		if ev.Type == domain.EventRestock {
			restockIDs[ev.ProductID] = true
		}
	}
	if !newIDs["199"] || !newIDs["201"] || !restockIDs["199"] || !restockIDs["201"] {
		t.Fatalf("expected new_product + restock for both 199 and 201, got events=%+v", events)
	}

	// 单品刷新仅拉取该商品所属分组。
	mu.Lock()
	hitPaths = nil
	mu.Unlock()
	refreshed, err := p.RefreshProduct(context.Background(), env, domain.Product{ID: "201", Group: "sg-singapore-bgp"})
	if err != nil {
		t.Fatalf("RefreshProduct: %v", err)
	}
	if refreshed.ID != "201" || refreshed.Region != "新加坡" || refreshed.Stock.Qty == nil || *refreshed.Stock.Qty != 10 {
		t.Fatalf("unexpected refreshed product: %+v", refreshed)
	}
	mu.Lock()
	refreshHits := append([]string(nil), hitPaths...)
	mu.Unlock()
	if !slices.Equal(refreshHits, []string{"/store/sg-singapore-bgp"}) {
		t.Fatalf("RefreshProduct should hit only target group, got %v", refreshHits)
	}
}

// TestPlaceOrderPrefersInvoiceGatewayOverStripe 验证 VMISS 下单默认跳过 stripe 信用卡，自动选择账单支付（motionpayalipay）并匹配系统。
func TestPlaceOrderPrefersInvoiceGatewayOverStripe(t *testing.T) {
	const tok = "0123456789abcdef0123456789abcdef01234567"
	var gotConf, gotCheckout url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		page := func(b string) {
			fmt.Fprint(w, `<html><body><a href="/logout.php">Logout</a><div class="active-client"><span class="item-text">Gu Gen</span></div><input type="hidden" name="token" value="`+tok+`"/>`+b+`</body></html>`)
		}
		switch {
		case r.URL.Path == "/clientarea.php":
			page(`<div class="client-credit">$0.00 CAD</div>`)
		case r.URL.Path == "/cart.php" && r.URL.Query().Get("a") == "view":
			page(``)
		case r.URL.Path == "/cart.php" && r.URL.Query().Get("a") == "empty":
			http.Redirect(w, r, "/cart.php?a=view", http.StatusFound)
		case r.URL.Path == "/cart.php" && r.URL.Query().Get("a") == "add":
			http.Redirect(w, r, "/cart.php?a=confproduct&i=0", http.StatusFound)
		case r.URL.Path == "/cart.php" && r.URL.Query().Get("a") == "confproduct":
			page(`<form id="frmConfigureProduct" method="post" action="/cart.php?a=confproduct">
<input type="hidden" name="token" value="` + tok + `"/>
<input type="hidden" name="i" value="0"/>
<input type="radio" name="billingcycle" value="monthly" checked/>
<select name="configoption[35]"><option value="180" selected>AlmaLinux 9</option><option value="171">Debian 13</option></select>
<input type="text" name="hostname" value=""/><input type="text" name="rootpw" value="N/A"/>
<input type="text" name="ns1prefix" value="ns1"/><input type="text" name="ns2prefix" value="ns2"/>
</form>`)
		case r.URL.Path == "/cart.php" && r.Method == http.MethodPost && r.PostForm.Get("a") == "confproduct":
			gotConf = r.PostForm
		case r.URL.Path == "/cart.php" && r.URL.Query().Get("a") == "checkout" && r.Method == http.MethodGet:
			page(`<form id="frmCheckout" method="post" action="/cart.php?a=checkout">
<input type="hidden" name="token" value="` + tok + `"/>
<input type="radio" name="paymentmethod" value="stripe" data-payment-type="RemoteCreditCard" checked/>
<input type="radio" name="paymentmethod" value="motionpayalipay" data-payment-type="Invoices"/>
<input type="radio" name="paymentmethod" value="cryptomusgateway" data-payment-type="Invoices"/>
<input type="checkbox" name="accepttos"/>
<span id="totalDueToday">$12.00 CAD</span>
</form>`)
		case r.URL.Path == "/cart.php" && r.URL.Query().Get("a") == "checkout" && r.Method == http.MethodPost:
			gotCheckout = r.PostForm
			http.Redirect(w, r, "/viewinvoice.php?id=649982", http.StatusFound)
		case r.URL.Path == "/viewinvoice.php":
			page(`<title>Invoice #VMISS-2026641165 - VMISS</title>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	site := domain.Site{ID: "vmiss", Kind: Kind, Name: "VMISS", BaseURL: srv.URL}
	inst, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	p := inst.(*Provider)
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(srv.URL, nil, "")
	env := provider.Env{Site: site, Client: client, Session: session}

	info, err := p.CheckSession(context.Background(), env)
	if err != nil || info.Identity != "Gu Gen" {
		t.Fatalf("CheckSession: info=%+v err=%v", info, err)
	}

	res, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "90", Cycle: domain.CycleMonthly, OS: "Debian 13"})
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if res.InvoiceID != "649982" || !strings.HasSuffix(res.PayURL, "/viewinvoice.php?id=649982") {
		t.Fatalf("unexpected order result: %+v", res)
	}
	if gotConf.Get("configoption[35]") != "171" {
		t.Fatalf("OS Debian 13 should select value 171, got %q", gotConf.Get("configoption[35]"))
	}
	if gotCheckout.Get("paymentmethod") != "motionpayalipay" {
		t.Fatalf("must prefer invoice gateway motionpayalipay over RemoteCreditCard stripe, got %q", gotCheckout.Get("paymentmethod"))
	}
}
