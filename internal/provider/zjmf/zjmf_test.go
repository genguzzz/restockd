package zjmf

import (
	"context"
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

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/zjmf/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func newProvider(t *testing.T, baseURL string, cfg map[string]string) *Provider {
	t.Helper()
	inst, err := New(domain.Site{ID: "yunyoo", Kind: Kind, BaseURL: baseURL, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	return inst.(*Provider)
}

func TestParsePageYunyooTrafficGroup(t *testing.T) {
	p := newProvider(t, "https://yunyoo.cc", nil)
	page, err := p.ParsePage(readFixture(t, "yunyoo-gid16.html"), "https://yunyoo.cc/cart?fid=5&gid=16")
	if err != nil {
		t.Fatal(err)
	}
	if page.fid != "5" || page.gid != "16" || page.typeName != "流量云服务器" {
		t.Fatalf("page ids = fid %q gid %q type %q", page.fid, page.gid, page.typeName)
	}
	if len(page.types) != 3 || page.types[2].fid != "7" {
		t.Fatalf("types = %+v", page.types)
	}
	if len(page.regions) != 9 || page.regions[0].gid != "16" || page.regions[0].name != "香港九龙" {
		t.Fatalf("regions = %+v", page.regions)
	}
	products := page.products("16")
	if len(products) != 4 {
		t.Fatalf("want 4 products, got %d", len(products))
	}
	mini := products[0]
	if mini.ID != "16-tcvm-mini" || mini.Name != "香港四区 TCVM - Mini" || mini.Group != "16" {
		t.Fatalf("mini = %+v", mini)
	}
	if mini.Stock.Status != domain.StockOut || mini.Stock.Qty == nil || *mini.Stock.Qty != 0 {
		t.Fatalf("stock = %+v", mini.Stock)
	}
	if len(mini.Prices) != 1 || mini.Prices[0].Cycle != domain.CycleMonthly || mini.Prices[0].Amount != (domain.Money{Cents: 1599, Currency: "CNY"}) {
		t.Fatalf("prices = %+v", mini.Prices)
	}
	if mini.Region != "中国香港" || mini.Line != "混合优化线路 流量计费 (HK4)" {
		t.Fatalf("region/line = %q / %q", mini.Region, mini.Line)
	}
	if strings.Join(mini.Category, "/") != "流量云服务器/香港九龙" {
		t.Fatalf("category = %v", mini.Category)
	}
	if mini.Specs.RAMMB != 512 || mini.Specs.DiskGB != 30 || mini.Specs.BandwidthMbps != 100 || mini.Specs.TrafficGB != 400 {
		t.Fatalf("specs = %+v", mini.Specs)
	}
	if mini.URL != "https://yunyoo.cc/cart?fid=5&gid=16" {
		t.Fatalf("url = %q", mini.URL)
	}
	if plus := products[2]; plus.Specs.RAMMB != 2048 || plus.Specs.BandwidthMbps != 150 {
		t.Fatalf("plus specs = %+v", plus.Specs)
	}
}

func TestParsePageYunyooInStock(t *testing.T) {
	p := newProvider(t, "https://yunyoo.cc", nil)
	page, err := p.ParsePage(readFixture(t, "yunyoo-gid18.html"), "https://yunyoo.cc/cart?fid=5&gid=18")
	if err != nil {
		t.Fatal(err)
	}
	products := page.products("18")
	if len(products) != 4 {
		t.Fatalf("want 4 products, got %d", len(products))
	}
	mini := products[0]
	if mini.ID != "18-tcvm-mini" || mini.Stock.Status != domain.StockIn || mini.Stock.Qty != nil || mini.Stock.Reason != "较少" {
		t.Fatalf("mini = %+v", mini)
	}
	if mini.URL != "https://yunyoo.cc/cart?action=configureproduct&pid=100" || mini.Region != "英国" {
		t.Fatalf("mini url/region = %q %q", mini.URL, mini.Region)
	}
	if products[1].Stock.Status != domain.StockOut {
		t.Fatalf("basic = %+v", products[1].Stock)
	}
}

func TestParseStockInStockCard(t *testing.T) {
	p := newProvider(t, "https://yunyoo.cc", nil)
	html := `<html><body><section id="yy-cart-page" data-first-group-id="1" data-product-group-id="13">
<a class="list-group-item yy-cart-region-item active" href="/cart?fid=1&amp;gid=13"><span class="yy-cart-region-name">洛杉矶C.Std.T</span><span class="yy-cart-region-subtitle">CMIN2+9929 流量计费 (US3)</span></a>
<article class="card card-product yy-cart-product"><div class="card-body">
<h3 class="product-name yy-cart-product-name">洛杉矶C.Std.T - Basic</h3>
<div class="product-price"><span class="badge yy-cart-stock yy-cart-stock-warning">库存 3</span>
<div class="yy-cart-price"><span class="price-amount yy-cart-price-current">¥199.00</span><span class="yy-cart-price-cycle">/年 起</span></div></div>
<a class="btn w-100 yy-cart-buy" href="/cart?action=configureproduct&amp;pid=42">立即购买</a></div></article>
<article class="card card-product yy-cart-product"><div class="card-body">
<h3 class="product-name yy-cart-product-name">洛杉矶独享</h3>
<div class="product-price"><span class="badge yy-cart-stock yy-cart-stock-success">有货</span>
<div class="yy-cart-price"><span class="price-amount yy-cart-price-current">¥9.90</span></div></div></div></article>
</section></body></html>`
	page, err := p.ParsePage([]byte(html), "https://yunyoo.cc/cart?fid=1&gid=13")
	if err != nil {
		t.Fatal(err)
	}
	products := page.products("13")
	if len(products) != 2 {
		t.Fatalf("got %d products", len(products))
	}
	basic := products[0]
	if basic.Stock.Status != domain.StockIn || basic.Stock.Qty == nil || *basic.Stock.Qty != 3 {
		t.Fatalf("stock = %+v", basic.Stock)
	}
	if basic.URL != "https://yunyoo.cc/cart?action=configureproduct&pid=42" {
		t.Fatalf("url = %q", basic.URL)
	}
	if basic.Prices[0].Cycle != domain.CycleAnnually || basic.Prices[0].Amount.Cents != 19900 {
		t.Fatalf("price = %+v", basic.Prices)
	}
	if basic.Region != "美国 洛杉矶" {
		t.Fatalf("region = %q", basic.Region)
	}
	cn := products[1]
	if cn.Stock.Status != domain.StockIn || cn.Stock.Qty != nil || !strings.HasPrefix(cn.ID, "13-") || len(cn.ID) < 8 {
		t.Fatalf("chinese-only product = %+v", cn)
	}
}

// fakeSite 按 gid 返回固定页面：/cart 落到 fid=1 的第一个组（与云悠行为一致），fid=5 落到 gid 16。
type fakeSite struct {
	mu    sync.Mutex
	paths []string
	pages map[string][]byte
}

func (f *fakeSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.RequestURI())
	f.mu.Unlock()
	gid := r.URL.Query().Get("gid")
	switch {
	case gid == "" && r.URL.Query().Get("fid") == "5":
		gid = "16"
	case gid == "":
		gid = "13"
	}
	body, ok := f.pages[gid]
	if !ok {
		// 其余组返回空商品页
		body = []byte(`<html><body><section data-first-group-id="1" data-product-group-id="` + gid + `"></section></body></html>`)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(body)
}

func TestCatalogDiscoversGroups(t *testing.T) {
	site := &fakeSite{pages: map[string][]byte{"13": readFixture(t, "yunyoo-gid13.html"), "16": readFixture(t, "yunyoo-gid16.html")}}
	server := httptest.NewServer(site)
	defer server.Close()
	p := newProvider(t, server.URL, map[string]string{configExcludeFids: "7", configExcludeGids: "33"})
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	catalog, err := p.Catalog(context.Background(), provider.Env{Client: client, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	// /cart（fid 1 → gid 13）+ fid 1 其余 5 组（排除 33）+ /cart?fid=5（gid 16）+ fid 5 其余 8 组
	if len(site.paths) != 15 {
		t.Fatalf("requests = %d %v", len(site.paths), site.paths)
	}
	for _, path := range site.paths {
		if strings.Contains(path, "fid=7") || strings.Contains(path, "gid=33") || strings.Contains(path, "gid=34") {
			t.Fatalf("excluded group fetched: %s", path)
		}
	}
	if len(catalog.Products) != 8 {
		t.Fatalf("want 8 products, got %d", len(catalog.Products))
	}
	first := catalog.Products[0]
	if first.ID != "13-c-std-t-basic" || first.Group != "13" || first.Category[0] != "经典云服务器" || first.Region != "美国 洛杉矶" {
		t.Fatalf("first = %+v", first)
	}
}

func TestCatalogConfiguredGids(t *testing.T) {
	site := &fakeSite{pages: map[string][]byte{"16": readFixture(t, "yunyoo-gid16.html")}}
	server := httptest.NewServer(site)
	defer server.Close()
	p := newProvider(t, server.URL, map[string]string{configGids: "5:16"})
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	catalog, err := p.Catalog(context.Background(), provider.Env{Client: client, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	if len(site.paths) != 1 || site.paths[0] != "/cart?fid=5&gid=16" || len(catalog.Products) != 4 {
		t.Fatalf("paths %v products %d", site.paths, len(catalog.Products))
	}
}

func TestNewRejectsBadGid(t *testing.T) {
	if _, err := New(domain.Site{BaseURL: "https://x", Config: map[string]string{configGids: "abc"}}); err == nil {
		t.Fatal("want error")
	}
}
