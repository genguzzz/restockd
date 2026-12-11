package nnb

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
	body, err := os.ReadFile("../../../testdata/nnb/nodes.json")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := New(domain.Site{ID: "nnb", Kind: Kind, BaseURL: "https://nnb.ltd"})
	if err != nil {
		t.Fatal(err)
	}
	client := &stubClient{body: body}
	catalog, err := inst.Catalog(context.Background(), provider.Env{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if len(client.urls) != 1 || client.urls[0] != "https://api.nnb.ltd/api/v1/nodes" {
		t.Fatalf("requests = %v", client.urls)
	}
	if len(catalog.Products) != 2 {
		t.Fatalf("want 2 products, got %d", len(catalog.Products))
	}
	perf := catalog.Products[0]
	if perf.ID != "2" || perf.Name != "TY #2 Performance" || perf.Group != "日本" || perf.Region != "日本 东京" {
		t.Fatalf("product = %+v", perf)
	}
	if perf.URL != "https://nnb.ltd/dashboard/create?node=2" {
		t.Fatalf("url = %s", perf.URL)
	}
	if perf.Line != "Skyline 网络" {
		t.Fatalf("line = %q", perf.Line)
	}
	if perf.Stock.Status != domain.StockIn {
		t.Fatalf("stock = %+v", perf.Stock)
	}
	if perf.Specs.CPU != "1" || perf.Specs.RAMMB != 1024 || perf.Specs.DiskGB != 10 || perf.Specs.TrafficGB != 1000 {
		t.Fatalf("specs = %+v", perf.Specs)
	}
	// 起价 = base 23 元（最低配置不额外计费，主网卡 0 元）；季付 9 折、半年 85 折、年付 8 折。
	want := map[domain.BillingCycle]int64{
		domain.CycleMonthly:      2300,
		domain.CycleQuarterly:    6210,
		domain.CycleSemiannually: 11730,
		domain.CycleAnnually:     22080,
	}
	if len(perf.Prices) != len(want) {
		t.Fatalf("prices = %+v", perf.Prices)
	}
	for _, price := range perf.Prices {
		if price.Amount.Currency != "CNY" || price.Amount.Cents != want[price.Cycle] {
			t.Fatalf("%s price = %+v, want %d CNY cents", price.Cycle, price.Amount, want[price.Cycle])
		}
	}
	std := catalog.Products[1]
	if monthly, _ := std.PriceFor(domain.CycleMonthly); monthly.Amount.Cents != 1500 {
		t.Fatalf("std monthly = %+v", monthly)
	}
	if std.Specs.RAMMB != 512 {
		t.Fatalf("std ram = %d", std.Specs.RAMMB)
	}
}

func TestStock(t *testing.T) {
	cases := []struct {
		item node
		want domain.StockStatus
	}{
		{node{Status: "active", Orderable: true, Provisionable: true, MonthlyAvailable: true}, domain.StockIn},
		{node{Status: "active", Orderable: true, Provisionable: false, MonthlyAvailable: true}, domain.StockOut},
		{node{Status: "active", Orderable: false, Provisionable: true, MonthlyAvailable: true}, domain.StockOut},
		{node{Status: "active", Orderable: true, Provisionable: true}, domain.StockOut},
		{node{Status: "maintenance", Orderable: true, Provisionable: true, MonthlyAvailable: true}, domain.StockClosed},
	}
	for i, tc := range cases {
		if got := stock(tc.item).Status; got != tc.want {
			t.Errorf("case %d: stock = %s, want %s", i, got, tc.want)
		}
	}
}

func TestParseNodesError(t *testing.T) {
	p := &Provider{baseURL: defaultBaseURL, apiURL: defaultAPIURL}
	if _, err := p.parseNodes([]byte(`{"code":500,"msg":"boom","data":{}}`)); err == nil {
		t.Fatal("want error for non-200 code")
	}
	if _, err := p.parseNodes([]byte(`{"code":200,"msg":"OK","data":{"items":[]}}`)); err == nil {
		t.Fatal("want error for empty list")
	}
}
