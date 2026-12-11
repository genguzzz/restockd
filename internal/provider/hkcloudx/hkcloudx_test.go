package hkcloudx

import (
	"context"
	"os"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

type stubClient struct {
	body []byte
	urls []string
}

func (c *stubClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	c.urls = append(c.urls, req.URL)
	return &fetch.Response{StatusCode: 200, Body: c.body, URL: req.URL}, nil
}

func catalog(t *testing.T, cfg map[string]string) (domain.Catalog, *stubClient) {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/hkcloudx/order.html")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := New(domain.Site{ID: "hkcloudx", Kind: Kind, BaseURL: "https://my.hkcloudx.com", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	client := &stubClient{body: body}
	out, err := inst.Catalog(context.Background(), provider.Env{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	return out, client
}

func TestCatalogDefaultSkipsDedicated(t *testing.T) {
	out, client := catalog(t, nil)
	if len(client.urls) != 1 || client.urls[0] != "https://my.hkcloudx.com/order" {
		t.Fatalf("requests = %v", client.urls)
	}
	if len(out.Products) != 6 {
		t.Fatalf("want 6 products, got %d", len(out.Products))
	}
	byID := map[string]domain.Product{}
	for _, product := range out.Products {
		byID[product.ID] = product
		if product.Group == "独立服务器" || product.Group == "站群服务器" {
			t.Fatalf("dedicated category not skipped: %s", product.ID)
		}
	}

	soldOut := byID["香港云主机-Intel-1H1G"]
	if soldOut.Stock.Status != domain.StockOut || soldOut.URL != "https://my.hkcloudx.com/order" || soldOut.Region != "中国香港" {
		t.Fatalf("sold out = %+v", soldOut)
	}

	hk := byID["香港云主机-Intel-2H2G"]
	if hk.Name != "香港云主机 Intel-2H2G" || hk.Group != "香港云主机" || hk.URL != "https://my.hkcloudx.com/order/273" {
		t.Fatalf("hk = %+v", hk)
	}
	if hk.Stock.Status != domain.StockIn || hk.Stock.Qty == nil || *hk.Stock.Qty != 5 {
		t.Fatalf("hk stock = %+v", hk.Stock)
	}
	monthly, ok := hk.PriceFor(domain.CycleMonthly)
	if !ok || monthly.Amount != (domain.Money{Cents: 400, Currency: "USD"}) {
		t.Fatalf("hk monthly = %+v", hk.Prices)
	}
	annual, ok := hk.PriceFor(domain.CycleAnnually)
	if !ok || annual.Amount != (domain.Money{Cents: 4000, Currency: "USD"}) {
		t.Fatalf("hk annual = %+v", hk.Prices)
	}
	if s := hk.Specs; s.CPU != "2" || s.RAMMB != 2048 || s.DiskGB != 40 || s.BandwidthMbps != 10 || s.Extra["traffic"] != "不限" || s.Extra["cpu_model"] != "8259CL/8269CY" {
		t.Fatalf("hk specs = %+v", s)
	}

	us := byID["美国云主机-Intel-1H1G"]
	if us.Region != "美国" || *us.Stock.Qty != 6 {
		t.Fatalf("us = %+v", us)
	}

	cf := byID["香港CloudFlare云主机-16H32G"]
	if cf.Line != "CloudFlare 高防" || cf.Region != "中国香港" || cf.URL != "https://my.hkcloudx.com/order/2" || cf.Specs.BandwidthMbps != 100 {
		t.Fatalf("cf = %+v", cf)
	}
}

func TestCatalogCategoryFilters(t *testing.T) {
	out, _ := catalog(t, map[string]string{configSkipCategories: ""})
	if len(out.Products) != 8 {
		t.Fatalf("no skip: want 8 products, got %d", len(out.Products))
	}
	var dedicated domain.Product
	for _, product := range out.Products {
		if product.Group == "独立服务器" {
			dedicated = product
		}
	}
	if dedicated.Line != "独服 (Bare Metal)" || dedicated.Specs.RAMMB != 32*1024 || dedicated.Specs.DiskGB != 960 || dedicated.Specs.IPType != "3 个 IPv4" {
		t.Fatalf("dedicated = %+v", dedicated)
	}

	out, _ = catalog(t, map[string]string{configCategories: "cloudflare云主机"})
	if len(out.Products) != 2 {
		t.Fatalf("only cloudflare: want 2 products, got %d", len(out.Products))
	}
}
