package zorocloud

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

func TestCatalogReadsOnlyTheStockFeed(t *testing.T) {
	body, err := os.ReadFile("../../../testdata/zorocloud/stock.json")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	site := domain.Site{ID: "zorocloud", Kind: Kind, BaseURL: server.URL}
	instance, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := instance.(provider.ProductRefresher); ok {
		t.Fatal("must not expose the WHMCS product refresh: it fetches group pages")
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	catalog, err := instance.Catalog(context.Background(), provider.Env{Site: site, Client: client, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != feedPath {
		t.Fatalf("want one request to the feed, got %v", paths)
	}
	got := map[string]domain.Product{}
	for _, product := range catalog.Products {
		got[product.ID] = product
	}
	if len(got) != 4 {
		t.Fatalf("want 4 products, got %d", len(got))
	}

	hk := got["42"]
	if hk.Name != "HK-CN2GIA-Plus" || hk.Stock.Status != domain.StockIn || hk.Stock.Qty != nil || hk.Region != "中国香港" || hk.Line != "CN2 GIA" {
		t.Fatalf("unexpected product %+v", hk)
	}
	if hk.Specs.RAMMB != 1024 || hk.Specs.DiskGB != 20 || hk.Specs.TrafficGB != 200 || hk.Specs.BandwidthMbps != 5 || hk.Specs.Extra["电信"] != "双程 CN2 GIA 香港" {
		t.Fatalf("unexpected specs %+v", hk.Specs)
	}
	// 周期从短到长；¥139.65 不能因浮点丢分。
	want := []domain.Price{
		{Cycle: domain.CycleMonthly, Amount: domain.Money{Cents: 4900, Currency: "CNY"}, Setup: domain.Money{Currency: "CNY"}},
		{Cycle: domain.CycleQuarterly, Amount: domain.Money{Cents: 13965, Currency: "CNY"}, Setup: domain.Money{Currency: "CNY"}},
		{Cycle: domain.CycleAnnually, Amount: domain.Money{Cents: 49980, Currency: "CNY"}, Setup: domain.Money{Currency: "CNY"}},
	}
	if len(hk.Prices) != len(want) {
		t.Fatalf("unexpected prices %+v", hk.Prices)
	}
	for i := range want {
		if hk.Prices[i] != want[i] {
			t.Fatalf("price %d: want %+v, got %+v", i, want[i], hk.Prices[i])
		}
	}

	if sold := got["37"]; sold.Stock.Status != domain.StockOut || sold.Specs.Extra["ddos"] != "50G" {
		t.Fatalf("unexpected sold-out product %+v", sold)
	}
	if it := got["451"]; it.Group != "意大利 家宽住宅 BGP（原生双ISP）" {
		t.Fatalf("group name not cleaned: %q", it.Group)
	}
}

func TestParseFeedRejectsOtherPages(t *testing.T) {
	for _, body := range []string{`<html><title>Attention Required!</title></html>`, `{"products":[]}`} {
		if _, err := parseFeed([]byte(body), time.Now()); err == nil {
			t.Fatalf("want an error for %q", body)
		}
	}
}
