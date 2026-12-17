package bytevirt

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

func newEnv(t *testing.T, cfg map[string]string) (*Provider, provider.Env) {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/bytevirt/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != feedPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	site := domain.Site{ID: "bytevirt", Kind: Kind, BaseURL: server.URL, Config: cfg}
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
	// 4 个独立 IP + 1 个 NAT；others（WHMCS 模块 pid 108）跳过。
	if len(got) != 5 {
		t.Fatalf("want 5 products, got %d: %+v", len(got), catalog.Products)
	}
	if _, ok := got["108"]; ok {
		t.Fatal("software items in others must be skipped")
	}

	sold := got["49"]
	if sold.Name != "VPS-2560-KVM-JP" || sold.Group != "vps-jp-kvm" || sold.Stock.Status != domain.StockOut || sold.Stock.Qty == nil || *sold.Stock.Qty != 0 {
		t.Fatalf("unexpected sold-out product %+v", sold)
	}
	if len(sold.Prices) != 2 || sold.Prices[0].Amount != (domain.Money{Cents: 350, Currency: "USD"}) {
		t.Fatalf("unexpected prices %+v", sold.Prices)
	}

	counted := got["47"]
	if counted.Stock.Status != domain.StockIn || counted.Stock.Qty == nil || *counted.Stock.Qty != 6 {
		t.Fatalf("want in stock qty 6, got %+v", counted.Stock)
	}
	if counted.Region != "日本" || counted.Specs.RAMMB != 1024 || counted.Specs.CPU != "1" || counted.Specs.IPType != "1 IPv4" {
		t.Fatalf("unexpected product %+v", counted)
	}

	// 未开库存控制：有货、数量未知；年付 $16.88 不能因浮点丢分。
	uncounted := got["46"]
	if uncounted.Stock.Status != domain.StockIn || uncounted.Stock.Qty != nil {
		t.Fatalf("want in stock with unknown qty, got %+v", uncounted.Stock)
	}
	if uncounted.Prices[0].Cycle != domain.CycleAnnually || uncounted.Prices[0].Amount.Cents != 1688 {
		t.Fatalf("unexpected price %+v", uncounted.Prices)
	}
	if uncounted.URL != "https://bytevirt.com/store/vps-jp-kvm/vps-512-kvm-jp" {
		t.Fatalf("unexpected url %q", uncounted.URL)
	}

	nat := got["170"]
	if nat.Stock.Status != domain.StockIn || nat.Specs.IPType != "NAT 共享" || nat.Specs.Extra["locations"] == "" {
		t.Fatalf("unexpected nat product %+v", nat)
	}
}

func TestCatalogGroupFilter(t *testing.T) {
	p, env := newEnv(t, map[string]string{"groups": "nat-kvm"})
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Products) != 1 || catalog.Products[0].ID != "170" {
		t.Fatalf("unexpected products %+v", catalog.Products)
	}
}

func TestRefreshProduct(t *testing.T) {
	p, env := newEnv(t, nil)
	product, err := p.RefreshProduct(context.Background(), env, domain.Product{ID: "47"})
	if err != nil {
		t.Fatal(err)
	}
	if product.Name != "VPS-1024-KVM-JP" {
		t.Fatalf("unexpected product %+v", product)
	}
}

func TestParseFeedRejectsChallengePage(t *testing.T) {
	p, _ := newEnv(t, nil)
	if _, err := p.ParseFeed([]byte(`<html><head><title>Just a moment...</title></head></html>`), time.Now()); err == nil {
		t.Fatal("want error for non-JSON page")
	}
}
