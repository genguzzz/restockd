package breacloud

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

func newEnv(t *testing.T, cfg map[string]string) (*Provider, provider.Env) {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/breacloud/products.json")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/products" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("currency") != "HKD" {
			t.Errorf("currency = %q", r.URL.Query().Get("currency"))
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	site := domain.Site{ID: "breacloud", Kind: Kind, BaseURL: server.URL, Config: cfg}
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
	p, env := newEnv(t, nil)
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	got := byID(catalog.Products)
	// 89/91/112/80/118/700 各 1 个池，83 有 3 个池；701 非 active 跳过。
	if len(got) != 9 {
		t.Fatalf("want 9 items, got %d", len(got))
	}
	if _, ok := got["701-16"]; ok {
		t.Fatal("inactive product should be skipped")
	}

	la := got["89-16"]
	if la.Name != "intel.1c1g · 洛杉矶 Pro 大陆优化" || la.Group != "洛杉矶Pro" || !slices.Equal(la.Category, []string{"洛杉矶Pro", "洛杉矶 Pro 大陆优化"}) {
		t.Fatalf("meta wrong: %+v", la)
	}
	if la.Region != "美国 洛杉矶" || la.Line != "Pro 大陆优化" {
		t.Fatalf("taxonomy wrong: region=%q line=%q", la.Region, la.Line)
	}
	if la.Stock.Status != domain.StockIn || la.Stock.Qty != nil {
		t.Fatalf("unlimited stock wrong: %+v", la.Stock)
	}
	if !slices.Equal(la.Prices, []domain.Price{{Cycle: domain.CycleMonthly, Amount: domain.Money{Cents: 1400, Currency: "HKD"}, Setup: domain.Money{Currency: "HKD"}, RefID: "monthly"}}) {
		t.Fatalf("price wrong: %+v", la.Prices)
	}
	if la.URL != env.Site.BaseURL+"/products?mode=hourly&product=intel-1c1g&region=16" {
		t.Fatalf("url wrong: %s", la.URL)
	}
	if s := la.Specs; s.CPU != "1" || s.RAMMB != 1024 || s.DiskGB != 20 || s.BandwidthMbps != 256 || s.Location != "洛杉矶" || s.IPType != "IPv4 ×1 + IPv6 ×1" {
		t.Fatalf("specs wrong: %+v", s)
	}

	if fra := got["91-17"]; fra.Region != "德国 法兰克福" {
		t.Fatalf("pool region should win over group name: %q", fra.Region)
	}
	if full := got["112-17"]; full.Stock.Status != domain.StockOut || full.Stock.Reason == "" {
		t.Fatalf("unavailable pool should be out of stock: %+v", full.Stock)
	}

	if paris := got["83-13"]; len(paris.Prices) != 6 || paris.Prices[5].Cycle != domain.CycleTriennially || paris.Prices[5].Amount.Cents != 59400 {
		t.Fatalf("multi-cycle prices wrong: %+v", paris.Prices)
	}
	// 伦敦池有自己的价格表（含重复周期），覆盖商品级价格。
	standard := got["83-14"]
	if len(standard.Prices) != 2 || standard.Prices[0].Amount.Cents != 6050 || standard.Prices[1].Cycle != domain.CycleAnnually || standard.Prices[1].Amount.Cents != 72600 {
		t.Fatalf("pool prices wrong: %+v", standard.Prices)
	}
	if standard.Region != "英国 伦敦" || !standard.Stock.Status.Orderable() {
		t.Fatalf("london pool wrong: %+v", standard)
	}
	if got["83-13"].Region != "巴黎" {
		t.Fatalf("unknown location should fall back to raw text: %q", got["83-13"].Region)
	}
	if standard.Specs.Extra["traffic"] != "不限量" || !strings.Contains(standard.URL, "mode=periodic") {
		t.Fatalf("standard extras wrong: %+v %s", standard.Specs.Extra, standard.URL)
	}

	gia := got["80-18"]
	if gia.Line != "CN2 GIA" || gia.Stock.Status != domain.StockIn || gia.Stock.Qty == nil || *gia.Stock.Qty != 2 {
		t.Fatalf("limited stock wrong: line=%q %+v", gia.Line, gia.Stock)
	}
	if zero := got["700-18"]; zero.Stock.Status != domain.StockOut || zero.Stock.Qty == nil || *zero.Stock.Qty != 0 {
		t.Fatalf("limited zero wrong: %+v", zero.Stock)
	}
	if custom := got["118-16"]; custom.Group != "其他" {
		t.Fatalf("group-less product wrong: %+v", custom)
	}
}

func TestCatalogGroupFilter(t *testing.T) {
	p, env := newEnv(t, map[string]string{"groups": "特惠主机"})
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	for _, product := range catalog.Products {
		if product.Group != "特惠主机" {
			t.Fatalf("unexpected group %q", product.Group)
		}
	}
	if len(catalog.Products) != 5 {
		t.Fatalf("want 5 items in 特惠主机, got %d", len(catalog.Products))
	}
	p, env = newEnv(t, map[string]string{"groups": "2"})
	catalog, _ = p.Catalog(context.Background(), env)
	if len(catalog.Products) != 3 {
		t.Fatalf("filter by gid: want 3, got %d", len(catalog.Products))
	}
}
