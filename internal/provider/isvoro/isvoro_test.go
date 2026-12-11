package isvoro

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/isvoro/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

type fakeSite struct {
	t              *testing.T
	categoryCalls  atomic.Int32
	productsCalls  atomic.Int32
	failCategories bool
}

func (f *fakeSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v1/categories":
		f.categoryCalls.Add(1)
		if f.failCategories {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(readFixture(f.t, "categories.json"))
	case "/api/v1/products":
		f.productsCalls.Add(1)
		if r.URL.Query().Get("per_page") != "100" {
			f.t.Errorf("per_page = %q", r.URL.Query().Get("per_page"))
		}
		switch r.URL.Query().Get("page") {
		case "1":
			_, _ = w.Write(readFixture(f.t, "products-page1.json"))
		case "2":
			_, _ = w.Write(readFixture(f.t, "products-page2.json"))
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func newEnv(t *testing.T, fake *fakeSite, cfg map[string]string) (*Provider, provider.Env) {
	t.Helper()
	fake.t = t
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	site := domain.Site{ID: "isvoro", Kind: Kind, BaseURL: server.URL, Config: cfg}
	instance, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	return instance.(*Provider), provider.Env{Site: site, Client: client, Session: session}
}

func byID(products []domain.Product) map[string]domain.Product {
	out := map[string]domain.Product{}
	for _, product := range products {
		out[product.ID] = product
	}
	return out
}

func TestCatalog(t *testing.T) {
	fake := &fakeSite{}
	p, env := newEnv(t, fake, nil)
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	got := byID(catalog.Products)
	// 166 物理机默认排除，900 隐藏商品跳过。
	if len(got) != 5 {
		t.Fatalf("want 5 products, got %d: %v", len(got), got)
	}
	if _, ok := got["166"]; ok {
		t.Fatal("物理机 should be excluded by default")
	}
	if _, ok := got["900"]; ok {
		t.Fatal("hidden product should be skipped")
	}

	core := got["159"]
	if core.Name != "HK BGP Core" || core.Group != "HK BGP" || !slices.Equal(core.Category, []string{"中国香港", "HK BGP"}) {
		t.Fatalf("meta wrong: %+v", core)
	}
	if core.Region != "中国香港" || core.Line != "BGP 优化" {
		t.Fatalf("taxonomy wrong: region=%q line=%q", core.Region, core.Line)
	}
	if core.Stock.Status != domain.StockOut || core.Stock.Qty == nil || *core.Stock.Qty != 0 {
		t.Fatalf("stock wrong: %+v", core.Stock)
	}
	if core.URL != env.Site.BaseURL+"/buy/hkbgp" {
		t.Fatalf("url wrong: %s", core.URL)
	}
	wantPrices := []domain.Price{
		{Cycle: domain.CycleMonthly, Amount: domain.Money{Cents: 2900, Currency: "CNY"}, Setup: domain.Money{Currency: "CNY"}, RefID: "314"},
		{Cycle: domain.CycleAnnually, Amount: domain.Money{Cents: 29900, Currency: "CNY"}, Setup: domain.Money{Currency: "CNY"}, RefID: "315"},
	}
	if !slices.Equal(core.Prices, wantPrices) {
		t.Fatalf("prices wrong: %+v", core.Prices)
	}
	s := core.Specs
	if s.CPU != "2" || s.RAMMB != 1024 || s.DiskGB != 15 || s.TrafficGB != 500 || s.BandwidthMbps != 300 || s.IPType != "IPv4" || s.Location != "中国香港" {
		t.Fatalf("specs wrong: %+v", s)
	}

	standard := got["160"]
	if standard.Stock.Status != domain.StockIn || *standard.Stock.Qty != 3 {
		t.Fatalf("standard stock wrong: %+v", standard.Stock)
	}
	if len(standard.Prices) != 2 {
		t.Fatalf("hidden plan should be skipped: %+v", standard.Prices)
	}

	usla := got["182"]
	if usla.Region != "美国" || !slices.Equal(usla.Category, []string{"美国", "USLAPR"}) || usla.Line != "USLAPR" {
		t.Fatalf("usla taxonomy wrong: %+v", usla)
	}
	if usla.Stock.Status != domain.StockIn || *usla.Stock.Qty != 89 {
		t.Fatalf("usla stock wrong: %+v", usla.Stock)
	}
	if price, _ := usla.PriceFor(domain.CycleMonthly); price.Amount.Cents != 5990 {
		t.Fatalf("usla monthly 59.9 wrong: %+v", price)
	}

	// 分类缓存：第二次抓取不再请求分类。
	if _, err := p.Catalog(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if fake.categoryCalls.Load() != 1 || fake.productsCalls.Load() != 4 {
		t.Fatalf("calls: categories=%d products=%d", fake.categoryCalls.Load(), fake.productsCalls.Load())
	}
}

func TestCatalogFilters(t *testing.T) {
	p, env := newEnv(t, &fakeSite{}, map[string]string{"categories": "us", "exclude_categories": ""})
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, product := range catalog.Products {
		ids = append(ids, product.ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"181", "182"}) {
		t.Fatalf("filter by parent slug: %v", ids)
	}

	p, env = newEnv(t, &fakeSite{}, map[string]string{"exclude_categories": ""})
	catalog, err = p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	dedicated, ok := byID(catalog.Products)["166"]
	if !ok {
		t.Fatal("empty exclude list should keep 物理机")
	}
	if !slices.Equal(dedicated.Category, []string{"物理机"}) || dedicated.Prices[0].Setup.Cents != 5000 {
		t.Fatalf("dedicated wrong: %+v", dedicated)
	}
}

func TestCatalogWithoutCategories(t *testing.T) {
	p, env := newEnv(t, &fakeSite{failCategories: true}, nil)
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Products) != 5 {
		t.Fatalf("want 5 products, got %d", len(catalog.Products))
	}
	core := byID(catalog.Products)["159"]
	// 分类接口失败时仍出商品，分类只剩线路一级，线路仍可推断。
	if core.Line != "BGP 优化" || !slices.Equal(core.Category, []string{"HK BGP"}) {
		t.Fatalf("fallback taxonomy wrong: %+v", core)
	}
}

func TestPlanCycle(t *testing.T) {
	cases := []struct {
		period int
		unit   string
		want   domain.BillingCycle
		ok     bool
	}{
		{1, "month", domain.CycleMonthly, true},
		{3, "month", domain.CycleQuarterly, true},
		{6, "month", domain.CycleSemiannually, true},
		{1, "year", domain.CycleAnnually, true},
		{2, "year", domain.CycleBiennially, true},
		{2, "month", "", false},
		{1, "day", "", false},
	}
	for _, c := range cases {
		got, ok := planCycle(rawPlan{BillingPeriod: c.period, BillingUnit: c.unit, Type: "recurring"})
		if got != c.want || ok != c.ok {
			t.Errorf("planCycle(%d %s) = %q %v", c.period, c.unit, got, ok)
		}
	}
}
