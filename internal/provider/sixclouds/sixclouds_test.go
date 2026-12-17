package sixclouds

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

func readFixture(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/666clouds/shop.html")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestCatalogParsesRSCPlans(t *testing.T) {
	body := readFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/shop" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer server.Close()
	inst, err := New(domain.Site{ID: "666clouds", Kind: Kind, BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	catalog, err := inst.Catalog(context.Background(), provider.Env{Client: client, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Products) != 59 {
		t.Fatalf("want 59 plans, got %d", len(catalog.Products))
	}
	byID := map[string]domain.Product{}
	for _, prod := range catalog.Products {
		if byID[prod.ID].ID != "" {
			t.Fatalf("duplicate id %s", prod.ID)
		}
		byID[prod.ID] = prod
	}

	// 有货（带数量）：美国 CN2 GIA 1核1G
	gia := byID["193-59"]
	if gia.Name != "美国原生IP三网CN2 GIA大带宽 · 1核1G" || gia.Group != "美国US" || gia.Stock.Status != domain.StockIn || gia.Stock.Qty == nil || *gia.Stock.Qty != 423 {
		t.Fatalf("gia = %+v", gia)
	}
	if gia.Region == "" || gia.Line != "CN2 GIA" {
		t.Errorf("gia region/line = %q %q", gia.Region, gia.Line)
	}
	if monthly, ok := gia.PriceFor(domain.CycleMonthly); !ok || monthly.Amount != (domain.Money{Cents: 5500, Currency: "CNY"}) {
		t.Fatalf("gia monthly = %+v", gia.Prices)
	}
	if len(gia.Prices) != 4 { // monthly / quarterly / semiannually / annually，-1.00 的周期不提供
		t.Fatalf("gia prices = %+v", gia.Prices)
	}
	if gia.Specs.CPU != "1 vCPU" || gia.Specs.RAMMB != 1024 || gia.Specs.DiskGB != 15 || gia.Specs.BandwidthMbps != 200 || gia.Specs.TrafficGB != 820 {
		t.Fatalf("gia specs = %+v", gia.Specs)
	}
	if gia.URL != server.URL+"/shop/193?planSubId=59&cycle=monthly" {
		t.Fatalf("gia url = %q", gia.URL)
	}
	// 不限量
	if unlimited := byID["187-88"]; unlimited.Stock.Status != domain.StockIn || unlimited.Stock.Qty != nil {
		t.Fatalf("187-88 = %+v", unlimited.Stock)
	}
	// 缺货套餐（商品 "部分缺货"）与整体缺货商品（AT&T 家宽 "暂时缺货"）
	if out := byID["187-89"]; out.Stock.Status != domain.StockOut {
		t.Fatalf("187-89 = %+v", out.Stock)
	}
	if att := byID["226-87"]; att.Stock.Status != domain.StockOut || att.Line != "AT&T 家宽" {
		t.Fatalf("226-87 = %+v", att)
	}
	if ph := byID["214-121"]; ph.Region != "菲律宾" || ph.Group != "菲律宾PH" {
		t.Errorf("214-121 region/group = %q %q", ph.Region, ph.Group)
	}
	// 仅年付的特价套餐
	special := byID["231-67"]
	if len(special.Prices) != 1 || special.Prices[0].Cycle != domain.CycleAnnually || special.Prices[0].Amount.Cents != 49900 || special.URL != server.URL+"/shop/231?planSubId=67&cycle=annually" {
		t.Fatalf("231-67 = %+v", special)
	}
}

func TestExtractShopDataRejectsChallengePage(t *testing.T) {
	_, err := extractShopData([]byte(`<html><head><title>Just a moment...</title></head><body></body></html>`))
	if err == nil {
		t.Fatal("want error")
	}
}

func TestNoteStock(t *testing.T) {
	cases := map[string]domain.StockStatus{"现货": domain.StockIn, "部分缺货": domain.StockIn, "暂时缺货": domain.StockOut, "已售罄": domain.StockOut, "": domain.StockUnknown}
	for note, want := range cases {
		if got := noteStock(note).Status; got != want {
			t.Errorf("noteStock(%q) = %v, want %v", note, got, want)
		}
	}
}
