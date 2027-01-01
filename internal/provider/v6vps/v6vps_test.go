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
	// 改版后的 /store：三条产品线，表格行和手机卡片重复，只算一次；ID 与改版前一致。
	want := []struct {
		id, name, line, orderID string
		status                  domain.StockStatus
		qty                     int // -1 = 未知
		monthly, yearly         int64
	}{
		{"香港-V6-LXC", "香港 V6 LXC", "原生 IPv6", "", domain.StockOut, 0, 120, 1200},
		{"香港-V6-Nano", "香港 V6 Nano", "原生 IPv6", "19", domain.StockIn, -1, 200, 2160},
		{"香港-V6-Micro", "香港 V6 Micro", "原生 IPv6", "20", domain.StockIn, -1, 300, 3240},
		{"香港-V6-Mini", "香港 V6 Mini", "原生 IPv6", "21", domain.StockIn, -1, 500, 5400},
		{"香港-V6-Pro", "香港 V6 Pro", "原生 IPv6", "22", domain.StockIn, -1, 800, 8640},
		{"HK-独立IPv4-中国优化", "HK 独立IPv4 中国优化", "独立 IPv4 中国优化", "24979", domain.StockIn, -1, 599, 5990},
		{"HK-独立IPv4-中国优化-2C2G", "HK 独立IPv4 中国优化 2C2G", "独立 IPv4 中国优化", "24980", domain.StockIn, -1, 1990, 19900},
		{"HK-独立IPv4-中国优化-A区", "HK 独立IPv4 中国优化 A区", "独立 IPv4 中国优化", "24981", domain.StockIn, -1, 599, 5990},
		{"HK-独立IPv4-中国优化-A区-2C2G", "HK 独立IPv4 中国优化 A区 2C2G", "独立 IPv4 中国优化", "24982", domain.StockIn, -1, 1990, 19900},
		{"HK-独立IPv4-中国优化-A区-4C4G", "HK 独立IPv4 中国优化 A区 4C4G", "独立 IPv4 中国优化", "24985", domain.StockIn, 4, 3980, 39800},
	}
	if len(catalog.Products) != len(want) {
		t.Fatalf("want %d products, got %d", len(want), len(catalog.Products))
	}
	byID := map[string]domain.Product{}
	for _, product := range catalog.Products {
		byID[product.ID] = product
		if product.Region != "中国香港" || product.Group != "香港 IPv6 VPS" {
			t.Errorf("%s: region=%q group=%q", product.ID, product.Region, product.Group)
		}
	}
	for _, w := range want {
		got, ok := byID[w.id]
		if !ok {
			t.Errorf("missing %s", w.id)
			continue
		}
		if got.Name != w.name || got.Line != w.line || got.Specs.Extra["order_id"] != w.orderID {
			t.Errorf("%s: name=%q line=%q order_id=%q", w.id, got.Name, got.Line, got.Specs.Extra["order_id"])
		}
		wantURL := "https://my.v6vps.com/store"
		if w.orderID != "" {
			wantURL = "https://my.v6vps.com/order/" + w.orderID
		}
		if got.URL != wantURL {
			t.Errorf("%s: url=%q", w.id, got.URL)
		}
		if got.Stock.Status != w.status || (w.qty < 0) != (got.Stock.Qty == nil) || (got.Stock.Qty != nil && *got.Stock.Qty != w.qty) {
			t.Errorf("%s: stock=%+v", w.id, got.Stock)
		}
		if len(got.Prices) != 2 ||
			got.Prices[0] != (domain.Price{Cycle: domain.CycleMonthly, Amount: domain.Money{Cents: w.monthly, Currency: "USD"}}) ||
			got.Prices[1] != (domain.Price{Cycle: domain.CycleAnnually, Amount: domain.Money{Cents: w.yearly, Currency: "USD"}}) {
			t.Errorf("%s: prices=%+v", w.id, got.Prices)
		}
	}

	micro := byID["香港-V6-Micro"]
	if s := micro.Specs; s.CPU != "1" || s.RAMMB != 1024 || s.DiskGB != 5 || s.TrafficGB != 2048 || s.BandwidthMbps != 500 ||
		s.IPType != "/64 IPv6 + 共享 IPv4" || s.Extra["virtualization"] != "KVM" {
		t.Fatalf("micro specs = %+v", s)
	}
	lxc := byID["香港-V6-LXC"]
	if s := lxc.Specs; s.CPU != "1" || s.Extra["cpu_limit"] != "20%" || s.Extra["virtualization"] != "LXC" || s.RAMMB != 512 || s.DiskGB != 1 || s.BandwidthMbps != 200 {
		t.Fatalf("lxc specs = %+v", s)
	}
	big := byID["HK-独立IPv4-中国优化-A区-4C4G"]
	if s := big.Specs; s.CPU != "4" || s.RAMMB != 4096 || s.DiskGB != 10 || s.TrafficGB != 2000 || s.BandwidthMbps != 300 ||
		s.IPType != "独立 IPv4" || s.Extra["virtualization"] != "KVM" {
		t.Fatalf("4c4g specs = %+v", s)
	}
}

func TestEmptyPage(t *testing.T) {
	p := &Provider{baseURL: defaultBaseURL}
	if _, err := p.parseStore([]byte(`<html><body><main><h1>x</h1></main></body></html>`)); err == nil {
		t.Fatal("want error for page without products")
	}
}
