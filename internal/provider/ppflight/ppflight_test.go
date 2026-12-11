package ppflight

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

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/ppflight/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestParsePage(t *testing.T) {
	inst, _ := New(domain.Site{ID: "ppflight", Kind: Kind})
	products, err := inst.(*Provider).ParsePage(readFixture(t, "buy.html"), "https://www.ppflight.com/buy?locale=en_US")
	if err != nil {
		t.Fatal(err)
	}
	if len(products) != 4 {
		t.Fatalf("products = %d", len(products))
	}
	mini := products[0]
	if mini.ID != "us-lax02-ntt-mini" || mini.Name != "NTT-MINI" || mini.Group != "us-lax02" || mini.Region != "美国 洛杉矶" || mini.Line != "ISP/RESIDENTIAL" {
		t.Fatalf("mini: %+v", mini)
	}
	if mini.Stock.Status != domain.StockOut || mini.Stock.Qty == nil || *mini.Stock.Qty != 0 || mini.Stock.Reason != "Sold out" {
		t.Fatalf("mini stock: %+v", mini.Stock)
	}
	if len(mini.Category) != 2 || mini.Category[0] != "US.LAX02" || mini.Category[1] != "ISP/RESIDENTIAL" {
		t.Fatalf("mini category: %v", mini.Category)
	}
	if len(mini.Prices) != 3 || mini.Prices[0].Cycle != domain.CycleMonthly || mini.Prices[0].Amount.Cents != 468 || mini.Prices[0].Amount.Currency != "USD" ||
		mini.Prices[1].Cycle != domain.CycleQuarterly || mini.Prices[2].Cycle != domain.CycleAnnually || mini.Prices[2].Amount.Cents != 4500 {
		t.Fatalf("mini prices: %+v", mini.Prices)
	}
	if s := mini.Specs; s.CPU != "1 vCPU" || s.RAMMB != 768 || s.DiskGB != 10 || s.TrafficGB != 500 || s.BandwidthMbps != 500 || s.IPType != "1 IPv4" || s.Extra["architecture"] != "AMD EPYC" {
		t.Fatalf("mini specs: %+v", s)
	}
	if mini.URL != "https://www.ppflight.com/buy?locale=en_US" {
		t.Fatalf("sold-out url: %s", mini.URL)
	}

	l3 := products[2]
	if l3.ID != "us-lax02-glide-l3" || l3.Stock.Status != domain.StockIn || l3.URL != "https://www.ppflight.com/?pid=72&locale=en_US" || l3.Line != "9929CMIN2/CUGVIP/CMIN2" {
		t.Fatalf("l3: %+v", l3)
	}
	if l3.Specs.TrafficGB != 1800 || l3.Specs.BandwidthMbps != 400 || l3.Specs.RAMMB != 2048 {
		t.Fatalf("l3 specs: %+v", l3.Specs)
	}

	sg := products[3]
	if sg.ID != "sg-sg-ovh-s1" || sg.Region != "新加坡" || sg.Stock.Status != domain.StockIn || len(sg.Prices) != 2 || sg.Prices[1].Amount.Cents != 6000 {
		t.Fatalf("sg: %+v", sg)
	}
}

func TestRegionFilterAndCatalog(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/buy" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(readFixture(t, "buy.html"))
	}))
	t.Cleanup(server.Close)
	site := domain.Site{ID: "ppflight", Kind: Kind, BaseURL: server.URL, Config: map[string]string{"regions": "sg.sg"}}
	inst, err := provider.New(site)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	catalog, err := inst.Catalog(context.Background(), provider.Env{Site: site, Client: client, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Products) != 1 || catalog.Products[0].ID != "sg-sg-ovh-s1" {
		t.Fatalf("filtered: %+v", catalog.Products)
	}
}

func TestEmptyPageIsError(t *testing.T) {
	inst, _ := New(domain.Site{ID: "ppflight", Kind: Kind})
	if _, err := inst.(*Provider).ParsePage([]byte("<html><title>Just a moment...</title></html>"), "https://www.ppflight.com/buy"); err == nil {
		t.Fatal("expected error for page without plan cards")
	}
}

func TestSlugKeepsPlus(t *testing.T) {
	if a, b := slug("US.LAX02 LIFT S3"), slug("US.LAX02 LIFT S3+"); a == b || b != "us-lax02-lift-s3-plus" {
		t.Fatalf("slug collision: %q %q", a, b)
	}
}

func TestRegionOf(t *testing.T) {
	for label, want := range map[string]string{"US.LAX02": "美国 洛杉矶", "SG.SG": "新加坡", "JP.TYO1": "日本 东京", "US.XYZ": "美国"} {
		if got := regionOf(label); got != want {
			t.Errorf("regionOf(%q) = %q, want %q", label, got, want)
		}
	}
}
