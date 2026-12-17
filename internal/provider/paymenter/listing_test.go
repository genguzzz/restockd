package paymenter

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

func readBugnet(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/bugnet/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// 默认主题：只有可购买的商品带 /checkout 链接（BUG NET 东京分类：Bromine、Iodine 有货，其余售罄）。
func TestParseListingCheckoutLinks(t *testing.T) {
	p := &Provider{baseURL: "https://bug.pw", currency: "GBP"}
	doc, err := htmlutil.Parse(readBugnet(t, "category-japan-tokyo-performance.html"))
	if err != nil {
		t.Fatal(err)
	}
	products, hasCheckout := p.parseListing(doc, "japan-tokyo-performance", "https://bug.pw/products/japan-tokyo-performance")
	if !hasCheckout || len(products) != 4 {
		t.Fatalf("hasCheckout=%v products=%d", hasCheckout, len(products))
	}
	want := map[string]domain.StockStatus{
		"tokyo-vps-chlorine-1230": domain.StockOut,
		"tokyo-vps-bromine-2445":  domain.StockIn,
		"tokyo-vps-fluorine-1120": domain.StockOut,
		"tokyo-vps-iodine-4875":   domain.StockIn,
	}
	for _, prod := range products {
		if prod.Stock.Status != want[prod.ID] {
			t.Errorf("%s stock = %+v, want %v", prod.ID, prod.Stock, want[prod.ID])
		}
		if prod.URL != "https://bug.pw/products/japan-tokyo-performance/"+prod.ID {
			t.Errorf("%s url = %q", prod.ID, prod.URL)
		}
	}
	if bromine := products[1]; bromine.Name != "Tokyo VPS Bromine 2445" || len(bromine.Prices) != 1 || bromine.Prices[0].Amount != (domain.Money{Cents: 1199, Currency: "GBP"}) {
		t.Fatalf("bromine = %+v", bromine)
	}
}

func TestParseDetailStock(t *testing.T) {
	for name, want := range map[string]domain.StockStatus{"detail-sold-out.html": domain.StockOut, "detail-in-stock.html": domain.StockIn} {
		doc, err := htmlutil.Parse(readBugnet(t, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := parseDetailStock(doc.Selection); got.Status != want {
			t.Errorf("%s = %+v, want %v", name, got, want)
		}
	}
}

// 页面上没有任何结账链接（整个分类售罄或主题不显示结账按钮）时逐个读取详情页。
func TestCatalogFallsBackToDetailPages(t *testing.T) {
	listing := strings.ReplaceAll(string(readBugnet(t, "category-japan-tokyo-performance.html")), "/checkout", "/buy-disabled")
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/products/japan-tokyo-performance":
			_, _ = io.WriteString(w, strings.ReplaceAll(listing, "https://bug.pw", server.URL))
		case "/products/japan-tokyo-performance/tokyo-vps-bromine-2445":
			_, _ = w.Write(readBugnet(t, "detail-in-stock.html"))
		default:
			_, _ = w.Write(readBugnet(t, "detail-sold-out.html"))
		}
	}))
	defer server.Close()
	inst, err := New(domain.Site{ID: "bugnet", Kind: Kind, BaseURL: server.URL, Config: map[string]string{configCategories: "japan-tokyo-performance", configCurrency: "GBP"}})
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	catalog, err := inst.Catalog(context.Background(), provider.Env{Client: client, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	in := 0
	for _, prod := range catalog.Products {
		if prod.Stock.Status == domain.StockIn {
			in++
			if prod.ID != "tokyo-vps-bromine-2445" {
				t.Errorf("unexpected in stock: %s", prod.ID)
			}
		}
	}
	if len(catalog.Products) != 4 || in != 1 {
		t.Fatalf("products=%d in=%d", len(catalog.Products), in)
	}
}
