package v6vps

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

func TestCatalogFromFixture(t *testing.T) {
	body, err := os.ReadFile("../../../testdata/v6vps/store.html")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := New(domain.Site{ID: "v6vps", Kind: Kind, BaseURL: "https://my.v6vps.com/"})
	if err != nil {
		t.Fatal(err)
	}
	client := &stubClient{body: body}
	catalog, err := inst.Catalog(context.Background(), provider.Env{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if len(client.urls) != 1 || client.urls[0] != "https://my.v6vps.com/store" {
		t.Fatalf("requests = %v", client.urls)
	}
	if len(catalog.Products) != 7 {
		t.Fatalf("want 7 products, got %d", len(catalog.Products))
	}
	byID := map[string]domain.Product{}
	for _, product := range catalog.Products {
		byID[product.ID] = product
		if product.Region != "中国香港" || product.Group != "香港 IPv6 VPS" {
			t.Errorf("%s: region=%q group=%q", product.ID, product.Region, product.Group)
		}
	}

	micro := byID["香港-V6-Micro"]
	if micro.Name != "香港 V6 Micro" || micro.URL != "https://my.v6vps.com/order/20" || micro.Line != "原生 IPv6" {
		t.Fatalf("micro = %+v", micro)
	}
	if micro.Stock.Status != domain.StockIn || micro.Stock.Qty == nil || *micro.Stock.Qty != 4 {
		t.Fatalf("micro stock = %+v", micro.Stock)
	}
	if len(micro.Prices) != 1 || micro.Prices[0].Cycle != domain.CycleMonthly || micro.Prices[0].Amount != (domain.Money{Cents: 300, Currency: "USD"}) {
		t.Fatalf("micro prices = %+v", micro.Prices)
	}
	if s := micro.Specs; s.CPU != "1" || s.RAMMB != 1024 || s.DiskGB != 5 || s.TrafficGB != 2048 || s.BandwidthMbps != 500 || s.Extra["virtualization"] != "KVM" {
		t.Fatalf("micro specs = %+v", s)
	}

	// 无标记且有购买链接：有货、数量未知。
	nano := byID["香港-V6-Nano"]
	if nano.Stock.Status != domain.StockIn || nano.Stock.Qty != nil {
		t.Fatalf("nano stock = %+v", nano.Stock)
	}

	// 缺货：没有 /order 链接，ID 仍由名称决定。
	v4 := byID["HK-独立IPv4-中国优化"]
	if v4.Stock.Status != domain.StockOut || v4.URL != "https://my.v6vps.com/store" || v4.Line != "独立 IPv4 中国优化" {
		t.Fatalf("v4 = %+v", v4)
	}
	if v4.Prices[0].Amount.Cents != 599 {
		t.Fatalf("v4 price = %+v", v4.Prices)
	}

	lxc := byID["香港-V6-LXC"]
	if lxc.Specs.Extra["virtualization"] != "LXC" || lxc.Specs.RAMMB != 512 || *lxc.Stock.Qty != 3 {
		t.Fatalf("lxc = %+v", lxc)
	}
}

func TestEmptyPage(t *testing.T) {
	p := &Provider{baseURL: defaultBaseURL}
	if _, err := p.parseStore([]byte(`<html><body><main><h1>x</h1></main></body></html>`)); err == nil {
		t.Fatal("want error for page without products")
	}
}
