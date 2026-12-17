package hostbill

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

const (
	fixtureLA         = "../../../testdata/hostbill/cloudnium-cart-la.html"
	fixtureLAIPv6     = "../../../testdata/hostbill/cloudnium-cart-la-ipv6.html"
	fixtureZgoTokyo   = "../../../testdata/hostbill/zgovps-cart-tokyo.html"
	fixtureZgoSpecial = "../../../testdata/hostbill/zgovps-cart-special-offer.html"
)

func loadFixture(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// Cloudnium 洛杉矶 KVM 分类（2026-12 抓取）：9 个商品，LA-1~3 无货，其余有货。
func TestParseCategoryCloudniumLA(t *testing.T) {
	page, err := ParseCategory(loadFixture(t, fixtureLA), "los-angeles---kvm-vps", "https://portal.cloudnium.net/cart/los-angeles---kvm-vps/", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != "Los Angeles - KVM VPS" {
		t.Fatalf("title %q", page.Title)
	}
	if len(page.Categories) != 17 || page.Categories[0] != "dallas--tx----kvm-vps" {
		t.Fatalf("categories: %v", page.Categories)
	}
	if len(page.Products) != 9 {
		t.Fatalf("want 9 products, got %d", len(page.Products))
	}
	first := page.Products[0]
	if first.ID != "200" || first.Name != "LA-1" || first.Group != "los-angeles---kvm-vps" || first.Stock.Status != domain.StockOut || first.Stock.Qty == nil || *first.Stock.Qty != 0 {
		t.Fatalf("first: %+v", first)
	}
	if len(first.Prices) != 1 || first.Prices[0] != (domain.Price{Cycle: domain.CycleMonthly, Amount: domain.Money{Cents: 599, Currency: "USD"}, RefID: "m"}) {
		t.Fatalf("first prices: %+v", first.Prices)
	}
	if first.URL != "https://portal.cloudnium.net/?cmd=cart&action=add&id=200" || first.Region != "美国 洛杉矶" {
		t.Fatalf("url / region: %q %q", first.URL, first.Region)
	}
	specs := first.Specs
	if specs.RAMMB != 2000 || specs.DiskGB != 20 || specs.TrafficGB != 2000 || specs.BandwidthMbps != 10000 || specs.IPType != "IPv4" || specs.CPU != "2 vCPU Intel(R) Xeon(R) Platinum 8168" {
		t.Fatalf("specs: %+v", specs)
	}
	third := page.Products[2]
	if third.Stock.Status != domain.StockOut || len(third.Prices) != 4 {
		t.Fatalf("third: %+v", third)
	}
	annual, ok := third.PriceFor(domain.CycleAnnually)
	if !ok || annual.Amount.Cents != 6000 {
		t.Fatalf("LA-3 annual: %+v", third.Prices)
	}
	if semi, ok := third.PriceFor(domain.CycleSemiannually); !ok || semi.Amount.Cents != 3000 {
		t.Fatalf("LA-3 semiannual: %+v", third.Prices)
	}
	in := 0
	for _, product := range page.Products {
		if product.Stock.Status == domain.StockIn {
			in++
		}
	}
	if in != 6 || page.Products[3].Stock.Status != domain.StockIn || page.Products[3].Stock.Qty != nil {
		t.Fatalf("in stock count %d, LA-4 %+v", in, page.Products[3].Stock)
	}
}

func TestParseCategoryCloudniumIPv6(t *testing.T) {
	page, err := ParseCategory(loadFixture(t, fixtureLAIPv6), "los-angeles-ipv6-vps", "https://portal.cloudnium.net/cart/los-angeles-ipv6-vps/", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != "Los Angeles IPV6 VPS" || len(page.Products) == 0 {
		t.Fatalf("page: %q %d", page.Title, len(page.Products))
	}
	first := page.Products[0]
	if first.ID != "420" || first.Name != "IPv6-1" || first.Stock.Status != domain.StockIn || first.Specs.IPType != "IPv6" || first.Line != "IPv6 Only" || first.Region != "美国 洛杉矶" {
		t.Fatalf("first: %+v", first)
	}
	if first.Specs.RAMMB != 512 || first.Specs.DiskGB != 10 {
		t.Fatalf("specs: %+v", first.Specs)
	}
	if price, ok := first.PriceFor(domain.CycleMonthly); !ok || price.Amount.Cents != 150 {
		t.Fatalf("prices: %+v", first.Prices)
	}
}

func TestCategorySlug(t *testing.T) {
	cases := map[string]string{
		"cart/los-angeles---kvm-vps/":                              "los-angeles---kvm-vps",
		"https://portal.cloudnium.net/cart/buffalo--ny-ipv6-vps-/": "buffalo--ny-ipv6-vps-",
		"/cart/seattle-ipv6-vps":                                   "seattle-ipv6-vps",
		"cart/":                                                    "",
		"cart/default":                                             "",
		"https://x/cart/a/b/":                                      "",
		"index.php?/cart/tokyo-intel-vps/&step=0":                  "tokyo-intel-vps",
		"https://clients.zgovps.com/index.php?/cart/special-offer/": "special-offer",
	}
	for in, want := range cases {
		if got := categorySlug(in); got != want {
			t.Errorf("categorySlug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRegion(t *testing.T) {
	cases := map[string]string{
		"chicago-il---kvm-vps":         "美国 芝加哥",
		"toronto--can---kvm-vps":       "加拿大 多伦多",
		"Seattle,WA - KVM VPS":         "美国 西雅图",
		"dallas--tx----kvm-vps":        "美国 得州",
		"port-edwards--wi----kvm-vps-": "美国 威斯康星",
		"Buffalo, NY. - KVM VPS":       "美国 布法罗",
		"falkenstein-intel-vps":        "德国",
	}
	for in, want := range cases {
		if got := region(in); got != want {
			t.Errorf("region(%q) = %q, want %q", in, got, want)
		}
	}
}

// 配置分类时逐个抓 cart/<slug>/；未配置时从 /cart/ 发现分类。
func TestCatalogFetchesCategories(t *testing.T) {
	la := string(loadFixture(t, fixtureLA))
	ipv6 := string(loadFixture(t, fixtureLAIPv6))
	var paths []string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var body string
		switch r.URL.Path {
		case "/cart/los-angeles---kvm-vps/":
			body = la
		case "/cart/los-angeles-ipv6-vps/":
			body = ipv6
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(strings.ReplaceAll(body, "https://portal.cloudnium.net/", server.URL+"/")))
	}))
	defer server.Close()

	site := domain.Site{ID: "cloudnium", Kind: Kind, BaseURL: server.URL + "/", Config: map[string]string{configCategories: "los-angeles---kvm-vps, cart/los-angeles-ipv6-vps/"}}
	instance, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	env := provider.Env{Site: site, Client: client, Session: session}
	catalog, err := instance.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 || len(catalog.Products) < 10 {
		t.Fatalf("paths %v, %d products", paths, len(catalog.Products))
	}
	if got := catalog.Products[0].URL; got != server.URL+"/?cmd=cart&action=add&id=200" {
		t.Fatalf("url %q", got)
	}

	refreshed, err := instance.(provider.ProductRefresher).RefreshProduct(context.Background(), env, domain.Product{ID: "203", Group: "los-angeles---kvm-vps"})
	if err != nil || refreshed.Name != "LA-4" || refreshed.Stock.Status != domain.StockIn {
		t.Fatalf("refresh: %+v %v", refreshed, err)
	}
}

// ZgoVPS default 订单页（2026-12 抓取，未开友好网址）：每个商品一个加购表单，名称在 <strong>，价格在周期下拉里，
// 无货时提交按钮为 disabled 的「Out of stock!」。东京 Intel：Starter 有货，其余 3 个无货。
func TestParseCategoryZgoVPSDefaultTheme(t *testing.T) {
	page, err := ParseCategory(loadFixture(t, fixtureZgoTokyo), "tokyo-intel-vps", "https://clients.zgovps.com/index.php?/cart/tokyo-intel-vps/", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != "Tokyo Intel VPS" || len(page.Categories) != 15 || page.Categories[0] != "special-offer" {
		t.Fatalf("title %q categories %v", page.Title, page.Categories)
	}
	if len(page.Products) != 4 {
		t.Fatalf("want 4 products, got %d", len(page.Products))
	}
	first := page.Products[0]
	if first.ID != "127" || first.Name != "Starter" || first.Stock.Status != domain.StockIn || first.Stock.Qty != nil || first.Region != "日本 东京" {
		t.Fatalf("first: %+v", first)
	}
	want := []domain.Price{
		{Cycle: domain.CycleQuarterly, Amount: domain.Money{Cents: 2000, Currency: "USD"}, RefID: "q"},
		{Cycle: domain.CycleSemiannually, Amount: domain.Money{Cents: 3800, Currency: "USD"}, RefID: "s"},
		{Cycle: domain.CycleAnnually, Amount: domain.Money{Cents: 7200, Currency: "USD"}, RefID: "a"},
	}
	if len(first.Prices) != 3 || first.Prices[0] != want[0] || first.Prices[1] != want[1] || first.Prices[2] != want[2] {
		t.Fatalf("prices: %+v", first.Prices)
	}
	if first.URL != "https://clients.zgovps.com/?cmd=cart&action=add&id=127" {
		t.Fatalf("url %q", first.URL)
	}
	specs := first.Specs
	if specs.CPU != "1 Core Intel(R) Xeon(R) Gold 6248" || specs.RAMMB != 1000 || specs.DiskGB != 10 || specs.TrafficGB != 500 || specs.BandwidthMbps != 100 || specs.IPType != "IPv4" {
		t.Fatalf("specs: %+v", specs)
	}
	for _, product := range page.Products[1:] {
		if product.Stock.Status != domain.StockOut {
			t.Fatalf("%s should be out of stock: %+v", product.Name, product.Stock)
		}
	}
	if page.Products[2].Specs.TrafficGB != 1500 {
		t.Fatalf("Pro traffic: %+v", page.Products[2].Specs)
	}
}

// 特价分类商品名带机房，地区从商品名识别。
func TestParseCategoryZgoVPSSpecialOffer(t *testing.T) {
	page, err := ParseCategory(loadFixture(t, fixtureZgoSpecial), "special-offer", "https://clients.zgovps.com/index.php?/cart/special-offer/", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Products) != 4 {
		t.Fatalf("want 4 products, got %d", len(page.Products))
	}
	la, de := page.Products[0], page.Products[2]
	if la.ID != "146" || la.Region != "美国 洛杉矶" || la.Stock.Status != domain.StockIn || len(la.Prices) != 1 || la.Prices[0].Cycle != domain.CycleAnnually || la.Prices[0].Amount.Cents != 5800 {
		t.Fatalf("la: %+v", la)
	}
	if de.ID != "160" || de.Region != "德国 法兰克福" || de.Specs.BandwidthMbps != 200 || de.Specs.TrafficGB != 1000 {
		t.Fatalf("de: %+v", de)
	}
}

// 未开友好网址的站点：/cart/<slug>/ 404 后自动切到 index.php?/cart/<slug>/；base_url 写成 …/index.php? 时直接走该路由。
func TestCatalogRouteParamFallback(t *testing.T) {
	tokyo := string(loadFixture(t, fixtureZgoTokyo))
	var requests []string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.RequestURI())
		if r.URL.Path == "/index.php" && r.URL.RawQuery == "/cart/tokyo-intel-vps/" {
			_, _ = w.Write([]byte(strings.ReplaceAll(tokyo, "https://clients.zgovps.com/", server.URL+"/")))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	for _, base := range []string{server.URL + "/", server.URL + "/index.php?"} {
		requests = nil
		site := domain.Site{ID: "zgovps", Kind: Kind, BaseURL: base, Config: map[string]string{configCategories: "tokyo-intel-vps"}}
		instance, err := New(site)
		if err != nil {
			t.Fatal(err)
		}
		session, _ := fetch.NewSession(server.URL, nil, "")
		env := provider.Env{Site: site, Client: client, Session: session}
		catalog, err := instance.Catalog(context.Background(), env)
		if err != nil {
			t.Fatalf("base %s: %v (requests %v)", base, err, requests)
		}
		if len(catalog.Products) != 4 || catalog.Products[0].URL != server.URL+"/?cmd=cart&action=add&id=127" {
			t.Fatalf("base %s: %+v", base, catalog.Products)
		}
		if got := instance.(*Provider).CategoryURL("x"); got != server.URL+"/index.php?/cart/x/" {
			t.Fatalf("category url %q", got)
		}
		wantRequests := 2
		if strings.HasSuffix(base, "index.php?") {
			wantRequests = 1
		}
		if len(requests) != wantRequests {
			t.Fatalf("base %s: requests %v", base, requests)
		}
	}
}
