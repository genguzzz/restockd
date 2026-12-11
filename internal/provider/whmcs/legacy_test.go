package whmcs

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

// 搬瓦工：v5 时代 web20cart 模板，div.cartbox table.noborders，页面不显示库存。
func TestParseGroupLegacyCartbox(t *testing.T) {
	body, err := os.ReadFile("../../../testdata/whmcs/bandwagonhost_cart_gid1.html")
	if err != nil {
		t.Fatal(err)
	}
	instance, err := New(domain.Site{ID: "bandwagonhost", BaseURL: "https://bandwagonhost.com", Config: map[string]string{"groups": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	products, err := instance.(*Provider).ParseGroup(body, "1", "https://bandwagonhost.com/cart.php?gid=1")
	if err != nil {
		t.Fatal(err)
	}
	if len(products) != 5 {
		t.Fatalf("want 5 products, got %d", len(products))
	}
	byID := map[string]domain.Product{}
	for _, product := range products {
		byID[product.ID] = product
		if product.Stock.Status != domain.StockUnknown {
			t.Fatalf("legacy page has no stock, want unknown: %s %+v", product.ID, product.Stock)
		}
		if len(product.Category) != 1 || product.Category[0] != "VPS - Self-managed" {
			t.Fatalf("unexpected category %v", product.Category)
		}
	}
	promo := byID["46"]
	if promo.Name != "80G KVM - PROMO VPS" || promo.URL != "https://bandwagonhost.com/cart.php?a=add&pid=46" {
		t.Fatalf("unexpected product %+v", promo)
	}
	wantPrices := []domain.Price{
		{Cycle: domain.CycleMonthly, Amount: domain.Money{Cents: 1999, Currency: "USD"}},
		{Cycle: domain.CycleQuarterly, Amount: domain.Money{Cents: 5999, Currency: "USD"}},
		{Cycle: domain.CycleSemiannually, Amount: domain.Money{Cents: 10799, Currency: "USD"}},
		{Cycle: domain.CycleAnnually, Amount: domain.Money{Cents: 19999, Currency: "USD"}},
	}
	if len(promo.Prices) != len(wantPrices) {
		t.Fatalf("unexpected prices %+v", promo.Prices)
	}
	for i, want := range wantPrices {
		if got := promo.Prices[i]; got.Cycle != want.Cycle || got.Amount != want.Amount {
			t.Fatalf("price %d: want %+v got %+v", i, want, got)
		}
	}
	specs := promo.Specs
	if specs.DiskGB != 80 || specs.RAMMB != 4096 || specs.CPU != "4" || specs.TrafficGB != 3000 || specs.BandwidthMbps != 1000 {
		t.Fatalf("unexpected specs %+v", specs)
	}
	if first := byID["45"]; len(first.Prices) != 2 || first.Prices[0].Cycle != domain.CycleSemiannually {
		t.Fatalf("unexpected promo 40G prices %+v", first.Prices)
	}
	var singapore, dubai domain.Product
	for _, product := range products {
		switch {
		case strings.Contains(product.Name, "SINGAPORE"):
			singapore = product
		case strings.Contains(product.Name, "DUBAI"):
			dubai = product
		}
	}
	if singapore.Region != "新加坡" || singapore.Line != "CN2 GIA" {
		t.Fatalf("unexpected singapore classification %q %q", singapore.Region, singapore.Line)
	}
	if dubai.Region != "阿联酋 迪拜" {
		t.Fatalf("unexpected dubai region %q", dubai.Region)
	}
}

func TestClassifyAddResponse(t *testing.T) {
	body, err := os.ReadFile("../../../testdata/whmcs/bandwagonhost_add_oos.html")
	if err != nil {
		t.Fatal(err)
	}
	stock, err := classifyAddResponse(&fetch.Response{StatusCode: http.StatusOK, Body: body})
	if err != nil || stock.Status != domain.StockOut || stock.Qty == nil || *stock.Qty != 0 || stock.Reason != "Out of Stock" {
		t.Fatalf("want out of stock, got %+v %v", stock, err)
	}
	redirect := &fetch.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"cart.php"}}}
	if stock, err := classifyAddResponse(redirect); err != nil || stock.Status != domain.StockIn {
		t.Fatalf("redirect to cart should be in stock, got %+v %v", stock, err)
	}
	confPage := &fetch.Response{StatusCode: http.StatusOK, Body: []byte(`<html><body><form id="frmConfigureProduct"><select name="billingcycle"></select></form></body></html>`)}
	if stock, err := classifyAddResponse(confPage); err != nil || stock.Status != domain.StockIn {
		t.Fatalf("configure page should be in stock, got %+v %v", stock, err)
	}
	if stock, _ := classifyAddResponse(&fetch.Response{StatusCode: http.StatusOK, Body: []byte(`<html><body>hello</body></html>`)}); stock.Status != domain.StockUnknown {
		t.Fatalf("unrecognized page should be unknown, got %+v", stock)
	}
}

// fakeLegacySite 旧版购物车：gid=1 商品组页，a=add 按 pid 返回缺货页或跳转购物车，记录请求与 Cookie。
type fakeLegacySite struct {
	mu       sync.Mutex
	adds     []string
	cookies  []string
	groupHit int
	instock  map[string]bool
	group    []byte
	oos      []byte
}

func (f *fakeLegacySite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	query := r.URL.Query()
	switch {
	case r.URL.Path == "/cart.php" && query.Get("gid") == "1":
		f.groupHit++
		http.SetCookie(w, &http.Cookie{Name: "PHPSESSID", Value: "main"})
		_, _ = w.Write(f.group)
	case r.URL.Path == "/cart.php" && query.Get("a") == "add":
		pid := query.Get("pid")
		f.adds = append(f.adds, pid)
		f.cookies = append(f.cookies, r.Header.Get("Cookie"))
		if f.instock[pid] {
			http.SetCookie(w, &http.Cookie{Name: "PHPSESSID", Value: "cart-" + pid})
			http.Redirect(w, r, "/cart.php", http.StatusFound)
			return
		}
		_, _ = w.Write(f.oos)
	default:
		http.NotFound(w, r)
	}
}

func newLegacyEnv(t *testing.T, config map[string]string, watched []string) (*Provider, provider.Env, *fakeLegacySite) {
	t.Helper()
	group, err := os.ReadFile("../../../testdata/whmcs/bandwagonhost_cart_gid1.html")
	if err != nil {
		t.Fatal(err)
	}
	oos, err := os.ReadFile("../../../testdata/whmcs/bandwagonhost_add_oos.html")
	if err != nil {
		t.Fatal(err)
	}
	site := &fakeLegacySite{instock: map[string]bool{"46": true}, group: group, oos: oos}
	server := httptest.NewServer(site)
	t.Cleanup(server.Close)
	config["groups"] = "1"
	config[configProbeDelay] = "0"
	siteCfg := domain.Site{ID: "bwh", BaseURL: server.URL, Config: config}
	instance, err := New(siteCfg)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, []*http.Cookie{{Name: "cf_clearance", Value: "ok"}}, "")
	return instance.(*Provider), provider.Env{Site: siteCfg, Client: client, Session: session, Watched: watched}, site
}

func TestCatalogProbesOnlyWatchedProducts(t *testing.T) {
	p, env, site := newLegacyEnv(t, map[string]string{configProbeAddStock: "true", configProbeProducts: "45"}, []string{"46", "999"})
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(site.adds, ",") != "45,46" {
		t.Fatalf("should probe pinned 45 and watched 46 only, got %v", site.adds)
	}
	for _, cookie := range site.cookies {
		if strings.Contains(cookie, "PHPSESSID") || !strings.Contains(cookie, "cf_clearance=ok") {
			t.Fatalf("probe must use a throwaway session keeping only non-cart cookies, got %q", cookie)
		}
	}
	if env.Session.Cookie("PHPSESSID") != "main" {
		t.Fatalf("probe must not touch the main session, got %q", env.Session.Cookie("PHPSESSID"))
	}
	for _, product := range catalog.Products {
		want := domain.StockUnknown
		switch product.ID {
		case "45":
			want = domain.StockOut
		case "46":
			want = domain.StockIn
		}
		if product.Stock.Status != want {
			t.Fatalf("product %s: want %s, got %+v", product.ID, want, product.Stock)
		}
	}
}

func TestCatalogNoProbeWhenDisabled(t *testing.T) {
	p, env, site := newLegacyEnv(t, map[string]string{}, []string{"46"})
	if _, err := p.Catalog(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if len(site.adds) != 0 {
		t.Fatalf("probing disabled, got adds %v", site.adds)
	}
}

func TestRefreshProductProbesLegacyProduct(t *testing.T) {
	p, env, site := newLegacyEnv(t, map[string]string{configProbeAddStock: "true"}, nil)
	got, err := p.RefreshProduct(context.Background(), env, domain.Product{ID: "46", Group: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Stock.Status != domain.StockIn || len(site.adds) != 1 || site.adds[0] != "46" {
		t.Fatalf("want single probe of 46 in stock, got %+v adds %v", got.Stock, site.adds)
	}
}

// 关注取消 / 单品刷新后的下一轮不再探测：沿用近期探测结果，不在「有货 ↔ 未知」间跳。
func TestCatalogReusesRecentProbe(t *testing.T) {
	p, env, site := newLegacyEnv(t, map[string]string{configProbeAddStock: "true"}, []string{"46"})
	if _, err := p.Catalog(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	env.Watched = nil
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(site.adds) != 1 {
		t.Fatalf("second round should not probe, got %v", site.adds)
	}
	for _, product := range catalog.Products {
		if product.ID == "46" && (product.Stock.Status != domain.StockIn || !strings.Contains(product.Stock.Reason, "probed")) {
			t.Fatalf("want remembered in_stock, got %+v", product.Stock)
		}
	}
	p.applyRecentProbes(catalog.Products[:0], time.Now().Add(probeMemory+time.Minute))
	if len(p.lastProbe) != 0 {
		t.Fatalf("expired probes should be dropped, got %v", p.lastProbe)
	}
}

func TestParseProbeConfigRejectsBadValues(t *testing.T) {
	if _, err := New(domain.Site{BaseURL: "https://x", Config: map[string]string{"groups": "1", configProbeAddStock: "maybe"}}); err == nil {
		t.Fatal("want error for bad bool")
	}
	if _, err := New(domain.Site{BaseURL: "https://x", Config: map[string]string{"groups": "1", configProbeDelay: "-1"}}); err == nil {
		t.Fatal("want error for negative delay")
	}
}
