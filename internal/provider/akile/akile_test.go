package akile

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
	reqs []*fetch.Request
}

func (c *stubClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	c.reqs = append(c.reqs, req)
	return &fetch.Response{StatusCode: 200, Body: c.body, URL: req.URL}, nil
}

func loadCatalog(t *testing.T, config map[string]string) (domain.Catalog, *stubClient) {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/akile/store_v3.json")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := New(domain.Site{ID: "akile", Kind: Kind, BaseURL: "https://akile.ai", Config: config})
	if err != nil {
		t.Fatal(err)
	}
	client := &stubClient{body: body}
	catalog, err := inst.Catalog(context.Background(), provider.Env{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	return catalog, client
}

func find(t *testing.T, catalog domain.Catalog, id string) domain.Product {
	t.Helper()
	for _, product := range catalog.Products {
		if product.ID == id {
			return product
		}
	}
	t.Fatalf("product %s not found", id)
	return domain.Product{}
}

func TestCatalogFromFixture(t *testing.T) {
	catalog, client := loadCatalog(t, nil)
	if len(client.reqs) != 1 || client.reqs[0].URL != "https://api.akile.ai/api/v1/store/GetVpsStoreV3" {
		t.Fatalf("requests = %+v", client.reqs)
	}
	// 澳门 6 + JPIIJ 9 + 首尔 3；韩国 KRBGP 节点 plans 为 null，不产出商品。
	if len(catalog.Products) != 18 {
		t.Fatalf("want 18 products, got %d", len(catalog.Products))
	}

	std := find(t, catalog, "821")
	if std.Name != "JPIIJ-Standard" || std.Group != "JPIIJ" || std.Region != "日本" || std.Line != "JPIIJ" {
		t.Fatalf("product = %+v", std)
	}
	if len(std.Category) != 2 || std.Category[0] != "日本" || std.Category[1] != "JPIIJ" {
		t.Fatalf("category = %v", std.Category)
	}
	if std.URL != "https://akile.ai/shop/server?areaId=5&nodeId=9&planId=821&type=traffic" {
		t.Fatalf("url = %s", std.URL)
	}
	if std.Stock.Status != domain.StockIn || std.Stock.Qty == nil || *std.Stock.Qty != 9 {
		t.Fatalf("stock = %+v", std.Stock)
	}
	if std.Specs.CPU != "1" || std.Specs.RAMMB != 1024 || std.Specs.DiskGB != 20 || std.Specs.TrafficGB != 5000 || std.Specs.BandwidthMbps != 1000 || std.Specs.Extra["reset_traffic"] != "100.00 CNY" {
		t.Fatalf("specs = %+v", std.Specs)
	}
	if monthly, ok := std.PriceFor(domain.CycleMonthly); !ok || monthly.Amount.Cents != 9860 || monthly.Amount.Currency != "CNY" || monthly.RefID != "1172" {
		t.Fatalf("monthly = %+v", monthly)
	}

	mini := find(t, catalog, "1012")
	if mini.Stock.Status != domain.StockOut {
		t.Fatalf("mini stock = %+v", mini.Stock)
	}
	if mini.Region != "中国澳门" || mini.Specs.Extra["description"] != "澳门广播IP 机器位置在HK" {
		t.Fatalf("mini = %+v", mini)
	}
	annual, ok := mini.PriceFor(domain.CycleAnnually)
	if !ok || annual.Amount.Cents != 24990 {
		t.Fatalf("mini annual = %+v", annual)
	}

	dedicated := find(t, catalog, "903")
	if dedicated.Specs.Extra["traffic"] != "不限流量" || dedicated.Specs.TrafficGB != 0 {
		t.Fatalf("dedicated = %+v", dedicated.Specs)
	}
	if dedicated.URL != "https://akile.ai/shop/server?areaId=5&nodeId=9&planId=903&type=bandwidth" {
		t.Fatalf("dedicated url = %s", dedicated.URL)
	}

	seoul := find(t, catalog, "886")
	if seoul.Region != "韩国 首尔" || seoul.Line != "BGP 优化" || seoul.Specs.Extra["description"] != "韩国原生地址 三网优化 E5-2680V2/DDR3/Nvme SSD" {
		t.Fatalf("seoul = %+v", seoul)
	}
}

func TestCatalogFilter(t *testing.T) {
	catalog, _ := loadCatalog(t, map[string]string{configAreas: "5", configNodes: "jpiij, Seoul BGP Pro"})
	if len(catalog.Products) != 9 {
		t.Fatalf("want 9 JPIIJ products, got %d", len(catalog.Products))
	}
	for _, product := range catalog.Products {
		if product.Group != "JPIIJ" {
			t.Fatalf("unexpected product %+v", product)
		}
	}
}

func TestStock(t *testing.T) {
	cases := []struct {
		plan plan
		want domain.StockStatus
	}{
		{plan{Stock: 3}, domain.StockIn},
		{plan{Stock: 0}, domain.StockOut},
		{plan{Stock: -1}, domain.StockOut},
		{plan{Stock: 5, PreSale: true}, domain.StockPreorder},
		{plan{Stock: 0, PreSale: true}, domain.StockOut},
	}
	for i, tc := range cases {
		if got := stock(tc.plan).Status; got != tc.want {
			t.Errorf("case %d: stock = %s, want %s", i, got, tc.want)
		}
	}
}

func TestParseStoreErrors(t *testing.T) {
	p := &Provider{baseURL: defaultBaseURL, apiURL: defaultAPIURL}
	if _, err := p.parseStore([]byte(`{"status_code":1,"status_msg":"boom","data":null}`)); err == nil {
		t.Fatal("want error for non-zero status")
	}
	if _, err := p.parseStore([]byte(`{"status_code":0,"status_msg":"ok","data":{"areas":[]}}`)); err == nil {
		t.Fatal("want error for empty list")
	}
	if _, err := p.parseStore([]byte(`<html>`)); err == nil {
		t.Fatal("want error for non-JSON body")
	}
}
