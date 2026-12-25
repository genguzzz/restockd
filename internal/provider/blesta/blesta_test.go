package blesta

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

const fixture = "../../../testdata/blesta/lowendrack_packages.html"

func loadFixture(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// LowEndRack 订单页（2026-12-09 抓取）：一个分组、7 个套餐，全部无货。
func TestParsePackagesLowEndRack(t *testing.T) {
	page, err := ParsePackages([]byte(loadFixture(t)), "https://lowendrack.com/order/main/packages/order/?group_id=5", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if page.GroupID != "5" || page.Title != "Dedicated and Virtual Private Servers" || len(page.Groups) != 0 {
		t.Fatalf("page: %+v", page)
	}
	if len(page.Products) != 7 {
		t.Fatalf("want 7 packages, got %d", len(page.Products))
	}
	first := page.Products[0]
	if first.ID != "12" || first.Name != "2TB VPS" || first.Stock.Status != domain.StockOut {
		t.Fatalf("first package: %+v", first)
	}
	if len(first.Prices) != 1 || first.Prices[0].Cycle != domain.CycleMonthly || first.Prices[0].Amount != (domain.Money{Cents: 399, Currency: "USD"}) || first.Prices[0].RefID != "12" {
		t.Fatalf("prices: %+v", first.Prices)
	}
	specs := first.Specs
	if specs.CPU != "1 vCore E5-2670v1" || specs.RAMMB != 2048 || specs.DiskGB != 2048 || specs.BandwidthMbps != 1000 || specs.Location != "Houston, Texas" {
		t.Fatalf("specs: %+v", specs)
	}
	if first.Region != "美国 休斯顿" || first.URL != "https://lowendrack.com/order/config/index/order/?group_id=5&pricing_id=12" {
		t.Fatalf("region / url: %q %q", first.Region, first.URL)
	}
	for _, product := range page.Products {
		if product.Stock.Status != domain.StockOut {
			t.Errorf("%s should be out of stock", product.Name)
		}
	}
}

// inStock 把第一个套餐改成有货的样子：去掉 sold-btn 与禁用的下拉框。
func inStock(body string) string {
	body = strings.Replace(body, `<select name="pricing_id" class="form-control" disabled="disabled">`, `<select name="pricing_id" class="form-control">`, 1)
	body = strings.Replace(body, `<div class="order sold-btn card-footer">`, `<div class="order card-footer">`, 1)
	return strings.Replace(body, `<div disabled="disabled" class="btn btn-danger btn-lg btn-block">Out of Stock</div>`, `<button type="submit" class="btn btn-success btn-lg btn-block">Order</button>`, 1)
}

func TestParsePackagesInStock(t *testing.T) {
	page, err := ParsePackages([]byte(inStock(loadFixture(t))), "https://lowendrack.com/order/main/packages/order/?group_id=5", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if page.Products[0].Stock.Status != domain.StockIn || page.Products[1].Stock.Status != domain.StockOut {
		t.Fatalf("stock: %v / %v", page.Products[0].Stock, page.Products[1].Stock)
	}
}

// 未配置分组：入口跳到默认分组，再顺着页面上的 group_id 链接抓其它分组；同一套餐不重复。
func TestCatalogDiscoversGroups(t *testing.T) {
	base := loadFixture(t)
	withLink := strings.Replace(base, `<h3>Please Make a Selection</h3>`, `<h3>Please Make a Selection</h3><a href="/order/main/packages/order/?group_id=7">Dedicated</a>`, 1)
	group7 := strings.Replace(inStock(base), `value="12" selected="selected">`, `value="99" selected="selected">`, 1)
	var hits []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.RequestURI())
		switch {
		case r.URL.Path == "/order/main/index/order":
			http.Redirect(w, r, "/order/main/packages/order/?group_id=5", http.StatusFound)
		case r.URL.Path == "/order/main/packages/order/" && r.URL.Query().Get("group_id") == "5":
			w.Write([]byte(withLink))
		case r.URL.Path == "/order/main/packages/order/" && r.URL.Query().Get("group_id") == "7":
			w.Write([]byte(group7))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	instance, err := New(domain.Site{ID: "ler", Kind: Kind, BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	catalog, err := instance.Catalog(context.Background(), provider.Env{Site: domain.Site{ID: "ler", BaseURL: server.URL}, Client: client, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	// group 5 的 7 个 + group 7 里改了 ID 的 1 个（其余 6 个与 group 5 重复，去重）。
	if len(catalog.Products) != 8 {
		t.Fatalf("want 8 products, got %d (hits %v)", len(catalog.Products), hits)
	}
	last := catalog.Products[7]
	if last.ID != "99" || last.Group != "7" || last.Stock.Status != domain.StockIn {
		t.Fatalf("group 7 product: %+v", last)
	}
}

func TestParseCycle(t *testing.T) {
	cases := map[string]domain.BillingCycle{"1 Month @ ": domain.CycleMonthly, "3 Months @ ": domain.CycleQuarterly, "6 Months": domain.CycleSemiannually,
		"1 Year @ ": domain.CycleAnnually, "12 Months": domain.CycleAnnually, "1 个月 ": domain.CycleMonthly, "3 个月": domain.CycleQuarterly, "1 年 ": domain.CycleAnnually, "2 Years": domain.CycleBiennially, "One time": domain.CycleOneTime, "5 Months": ""}
	for text, want := range cases {
		if got := parseCycle(text); got != want {
			t.Errorf("%q: want %q, got %q", text, want, got)
		}
	}
}

func TestNewRejectsNonNumericGroup(t *testing.T) {
	if _, err := New(domain.Site{BaseURL: "https://x.test", Config: map[string]string{"groups": "vps"}}); err == nil {
		t.Fatal("non-numeric group must be rejected")
	}
	if _, err := New(domain.Site{}); err == nil {
		t.Fatal("base_url is required")
	}
}

// VPS.Taxi 定制模板（2026-12-17 抓取，group 4 LA Premium）：配置在 <table> 里，地点在无标签的描述句里，
// 分组标题是 .section-title h3；4 个套餐全部 Sold out。
func TestParsePackagesTableSpecs(t *testing.T) {
	body, err := os.ReadFile("../../../testdata/blesta/vpstaxi_packages.html")
	if err != nil {
		t.Fatal(err)
	}
	page, err := ParsePackages(body, "https://my.vps.taxi/order/main/packages/vps/?group_id=4", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if page.GroupID != "4" || page.Title != "LA Premium" || strings.Join(page.Groups, ",") != "6,11,13" {
		t.Fatalf("page: %+v", page)
	}
	if len(page.Products) != 4 {
		t.Fatalf("want 4 packages, got %d", len(page.Products))
	}
	first := page.Products[0]
	if first.ID != "7" || first.Name != "LA 512M" || first.Stock.Status != domain.StockOut || first.Region != "美国 洛杉矶" {
		t.Fatalf("first package: %+v", first)
	}
	if len(first.Prices) != 2 || first.Prices[1].Cycle != domain.CycleAnnually || first.Prices[1].Amount != (domain.Money{Cents: 3000, Currency: "USD"}) || first.Prices[1].RefID != "12" {
		t.Fatalf("prices: %+v", first.Prices)
	}
	specs := first.Specs
	if specs.CPU != "1 vCPU" || specs.RAMMB != 512 || specs.DiskGB != 10 || specs.TrafficGB != 500 || specs.BandwidthMbps != 300 || specs.Location != "Los Angeles, USA" {
		t.Fatalf("specs: %+v", specs)
	}
	for _, product := range page.Products {
		if product.Stock.Status != domain.StockOut {
			t.Errorf("%s should be out of stock", product.Name)
		}
	}
	// 去掉第一个卡片的 sold-btn 即视为有货。
	inStockBody := strings.Replace(string(body), `<div class="order sold-btn card-footer">`, `<div class="order card-footer">`, 1)
	inStockBody = strings.Replace(inStockBody, `<div disabled="disabled" class="btn btn-danger btn-lg btn-block">Sold out</div>`, `<button type="submit" class="btn btn-success">Order</button>`, 1)
	page, err = ParsePackages([]byte(inStockBody), "https://my.vps.taxi/order/main/packages/vps/?group_id=4", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if page.Products[0].Stock.Status != domain.StockIn || page.Products[1].Stock.Status != domain.StockOut {
		t.Fatalf("stock: %v / %v", page.Products[0].Stock, page.Products[1].Stock)
	}
}

// 同一模板的中文界面（抓取器带 Accept-Language: zh-CN，group 6 东京 SoftBank）：周期「1 个月」「1 年」、配置标签「内存」「流量」「端口」。
func TestParsePackagesChinese(t *testing.T) {
	body, err := os.ReadFile("../../../testdata/blesta/vpstaxi_packages_zh.html")
	if err != nil {
		t.Fatal(err)
	}
	page, err := ParsePackages(body, "https://my.vps.taxi/order/main/packages/vps/?group_id=6&ztnv_l=1", "USD")
	if err != nil {
		t.Fatal(err)
	}
	if page.GroupID != "6" || len(page.Products) != 5 {
		t.Fatalf("page: %+v", page)
	}
	first := page.Products[0]
	if first.ID != "34" || first.Stock.Status != domain.StockOut || first.Region != "日本 东京" {
		t.Fatalf("first package: %+v", first)
	}
	if len(first.Prices) != 2 || first.Prices[0].Cycle != domain.CycleMonthly || first.Prices[0].Amount != (domain.Money{Cents: 300, Currency: "USD"}) ||
		first.Prices[1].Cycle != domain.CycleAnnually || first.Prices[1].RefID != "35" {
		t.Fatalf("prices: %+v", first.Prices)
	}
	specs := first.Specs
	if specs.RAMMB != 512 || specs.DiskGB != 10 || specs.TrafficGB != 1024 || specs.BandwidthMbps != 1000 || specs.Location != "日本东京" {
		t.Fatalf("specs: %+v", specs)
	}
}

func TestRegion(t *testing.T) {
	cases := map[string]string{"Houston, Texas": "美国 休斯顿", "Los Angeles, USA": "美国 洛杉矶", "Tokyo, Japan": "日本 东京", "Singapore": "新加坡", "": ""}
	for location, want := range cases {
		if got := region(location); got != want {
			t.Errorf("%q: want %q, got %q", location, want, got)
		}
	}
}

// VPS.Taxi's own template: the ID is only in the order link, so a sold-out plan keeps the ID seen earlier.
func TestPlanCardsRememberIDs(t *testing.T) {
	card := func(name, stock, link string) string {
		return `<li class="vt-plan"><h2>` + name + `</h2><span class="vt-stock">` + stock + `</span><p class="vt-plan-price"><strong>$6.00</strong>/3 months</p>` + link + `</li>`
	}
	link := `<a href="/order/config/index/vps/?group_id=4&amp;pricing_id=63">Select</a>`
	parse := func(body string) domain.Product {
		page, err := ParsePackages([]byte(`<h1>LA</h1><ul class="vt-plans">`+body+`</ul>`), "https://my.vps.taxi/order/main/packages/vps/?group_id=4", "USD")
		if err != nil || len(page.Products) != 1 {
			t.Fatalf("page: %+v %v", page, err)
		}
		return page.Products[0]
	}
	p := &Provider{}
	if unknown := p.identify(parse(card("A", "Sold out", ""))); unknown.ID != "" {
		t.Fatalf("unknown: %+v", unknown)
	}
	in := p.identify(parse(card("A", "4 left", link)))
	if in.ID != "63" || in.Stock.Status != domain.StockIn || *in.Stock.Qty != 4 || len(in.Prices) != 1 || in.Prices[0].Cycle != domain.CycleQuarterly {
		t.Fatalf("in stock: %+v", in)
	}
	if out := p.identify(parse(card("A", "Sold out", ""))); out.ID != "63" || out.Stock.Status != domain.StockOut {
		t.Fatalf("sold out: %+v", out)
	}
}
