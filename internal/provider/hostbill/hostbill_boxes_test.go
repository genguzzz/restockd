package hostbill

import (
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
)

// V.PS（vps.hosting，2026-12 抓取）：Cloud KVM VPS → Düsseldorf 子分类，分类方块选择页。
// 导航里没有指向本子分类的链接、大标题是通用文案，分类名取选中方块对应的 <title>；104 有货，112~114 无货。
func TestParseCategoryBoxesSubcategory(t *testing.T) {
	page, err := ParseCategory(loadFixture(t, "../../../testdata/hostbill/vps-cart-duesseldorf.html"), "duesseldorf-cloud-kvm-vps", "https://vps.hosting/cart/duesseldorf-cloud-kvm-vps/", "EUR")
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != "Düsseldorf Cloud KVM VPS" {
		t.Fatalf("title %q", page.Title)
	}
	if len(page.Products) != 4 {
		t.Fatalf("want 4 products, got %d", len(page.Products))
	}
	want := map[string]domain.StockStatus{"104": domain.StockIn, "112": domain.StockOut, "113": domain.StockOut, "114": domain.StockOut}
	for _, product := range page.Products {
		if product.Stock.Status != want[product.ID] {
			t.Errorf("%s stock %q, want %q", product.ID, product.Stock.Status, want[product.ID])
		}
		if product.Region != "德国 杜塞尔多夫" || len(product.Category) != 1 || product.Category[0] != page.Title {
			t.Errorf("%s region %q category %v", product.ID, product.Region, product.Category)
		}
	}
	first := page.Products[0]
	if first.Name != "Starter" || len(first.Prices) == 0 || first.Prices[0].Cycle != domain.CycleMonthly || first.Prices[0].Amount != (domain.Money{Cents: 695, Currency: "EUR"}) {
		t.Fatalf("first %+v", first)
	}
}
