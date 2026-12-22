package whmcs

import (
	"strings"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

// SixtyNet 自研前台：pid 沿用 WHMCS 的，库存看徽标而不是（总是同时存在的）下单 / 售罄按钮。
func TestParseGroupPortal(t *testing.T) {
	for _, tc := range []struct {
		file, group, id, name string
		status                domain.StockStatus
	}{
		{"sixtynet_portal_residential.html", "at-and-t-mobility-residential", "25", "Residential-STARTER", domain.StockOut},
		{"sixtynet_portal_premium.html", "los-angeles-premium-ssd", "21", "LAX-STARTER", domain.StockIn},
	} {
		products := parseSample(t, tc.file, "USD", tc.group, "https://sixtynet.net/plans/"+tc.group)
		if len(products) != 4 {
			t.Fatalf("%s: want 4 products, got %d", tc.file, len(products))
		}
		first := products[0]
		if first.ID != tc.id || first.Name != tc.name || first.Stock.Status != tc.status {
			t.Fatalf("%s: unexpected first product %+v", tc.file, first)
		}
		if first.URL != "https://sixtynet.net/account/order/"+tc.id {
			t.Fatalf("%s: unexpected url %q", tc.file, first.URL)
		}
		if len(first.Prices) != 1 || first.Prices[0].Cycle != domain.CycleMonthly || first.Prices[0].Amount != (domain.Money{Cents: 2000, Currency: "USD"}) {
			t.Fatalf("%s: unexpected price %+v", tc.file, first.Prices)
		}
	}
}

func TestPortalStock(t *testing.T) {
	for _, tc := range []struct {
		state, text string
		status      domain.StockStatus
		qty         int // -1 表示数量未知
	}{
		{"in", "3 left", domain.StockIn, 3},
		{"in", "Available", domain.StockIn, -1},
		{"out", "Sold out", domain.StockOut, 0},
		{"unknown", "Check availability", domain.StockUnknown, -1},
	} {
		doc, err := htmlutil.Parse([]byte(`<span data-stock-pid="1" data-state="` + tc.state + `">` + tc.text + `</span>`))
		if err != nil {
			t.Fatal(err)
		}
		stock := portalStock(doc.Find(portalBadge).First())
		qty := -1
		if stock.Qty != nil {
			qty = *stock.Qty
		}
		if stock.Status != tc.status || qty != tc.qty {
			t.Fatalf("%s: got %+v qty %d", strings.TrimSpace(tc.text), stock, qty)
		}
	}
}
