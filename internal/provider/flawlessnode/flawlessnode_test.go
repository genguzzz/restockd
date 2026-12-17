package flawlessnode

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
	body, err := os.ReadFile("../../../testdata/flawlessnode/deploy.md")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := New(domain.Site{ID: "flawlessnode", Kind: Kind, BaseURL: "https://panel.flawlessnode.com/"})
	if err != nil {
		t.Fatal(err)
	}
	client := &stubClient{body: body}
	catalog, err := inst.Catalog(context.Background(), provider.Env{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if len(client.urls) != 1 || client.urls[0] != "https://panel.flawlessnode.com/deploy.md" {
		t.Fatalf("requests = %v", client.urls)
	}
	if len(catalog.Products) != 22 {
		t.Fatalf("want 22 products, got %d", len(catalog.Products))
	}
	in, out := 0, 0
	byID := map[string]domain.Product{}
	for _, product := range catalog.Products {
		byID[product.ID] = product
		if product.Region != "美国 洛杉矶" {
			t.Errorf("%s: region %q", product.ID, product.Region)
		}
		if len(product.Prices) == 0 {
			t.Errorf("%s: no prices", product.ID)
		}
		switch product.Stock.Status {
		case domain.StockIn:
			in++
		case domain.StockOut:
			out++
		default:
			t.Errorf("%s: stock %q", product.ID, product.Stock.Status)
		}
	}
	if in != 15 || out != 7 {
		t.Fatalf("in=%d out=%d, want 15/7", in, out)
	}

	m := byID["LAX-Bandwidth-Basic-M"]
	if m.Name != "LAX Basic 流量型 Basic M" || m.Group != "LAX-Basic" || m.Stock.Status != domain.StockIn {
		t.Fatalf("Basic M = %+v", m)
	}
	if m.URL != "https://panel.flawlessnode.com/deploy?region=LAX1&net=LAX-Basic&type=Bandwidth&size=LAX-Bandwidth-Basic-M" {
		t.Errorf("url %q", m.URL)
	}
	if m.Specs.CPU != "4 vCPU" || m.Specs.RAMMB != 4096 || m.Specs.DiskGB != 30 || m.Specs.TrafficGB != 16*1024 || m.Specs.BandwidthMbps != 3000 {
		t.Errorf("specs %+v", m.Specs)
	}
	if m.Specs.IPType != "1 IPv4 + 1 × /64 subnet" || m.Line != "LAX Basic · AS60068" {
		t.Errorf("ip=%q line=%q", m.Specs.IPType, m.Line)
	}
	if len(m.Prices) != 3 || m.Prices[0].Cycle != domain.CycleMonthly || m.Prices[0].Amount != (domain.Money{Cents: 2000, Currency: "USD"}) ||
		m.Prices[1].Cycle != domain.CycleQuarterly || m.Prices[2].Cycle != domain.CycleAnnually || m.Prices[2].Amount.Cents != 20000 {
		t.Errorf("prices %+v", m.Prices)
	}

	s := byID["LAX-Bandwidth-Basic-S"]
	if s.Stock.Status != domain.StockOut || s.Stock.Qty == nil || *s.Stock.Qty != 0 {
		t.Errorf("Basic S stock %+v", s.Stock)
	}
	if s.URL != "https://panel.flawlessnode.com/deploy?net=LAX-Basic&region=LAX1&size=LAX-Bandwidth-Basic-S&type=Bandwidth" {
		t.Errorf("out-of-stock url %q", s.URL)
	}

	// Plus 网络没有 IPv6 列：列按表头对齐。
	plus := byID["LAX-Bandwidth-Plus-XS"]
	if plus.Specs.IPType != "1 IPv4" || plus.Prices[0].Amount.Cents != 1900 || plus.Specs.BandwidthMbps != 500 {
		t.Errorf("Plus XS %+v %+v", plus.Specs, plus.Prices)
	}
	if byID["LAX-Bandwidth-Pro-XL"].Line != "CUII 9929" {
		t.Errorf("Pro line %q", byID["LAX-Bandwidth-Pro-XL"].Line)
	}
	if got := byID["LAX-Bandwidth-Pro-L"].Prices; got[2].Amount.Cents != 129000 {
		t.Errorf("thousands separator %+v", got)
	}
	// 只有年付 / 季付的套餐。
	special := byID["LAX-Pro-Special-1-v2"]
	if len(special.Prices) != 1 || special.Prices[0].Cycle != domain.CycleAnnually || special.Stock.Status != domain.StockOut {
		t.Errorf("special %+v", special)
	}
	if _, ok := byID["Custom-Order-84"]; ok {
		t.Error("bundles must be ignored")
	}
}

func TestParseDeployRejectsEmpty(t *testing.T) {
	inst, _ := New(domain.Site{ID: "flawlessnode", Kind: Kind})
	if _, err := inst.(*Provider).ParseDeploy("<html><title>Just a moment...</title></html>"); err == nil {
		t.Fatal("want error for page without plans")
	}
}
