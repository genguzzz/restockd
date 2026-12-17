package whmcs

import (
	"os"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
)

// parseSample 用站点样本页跑 ParseGroup。
func parseSample(t *testing.T, file, currency, group, pageURL string) []domain.Product {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/whmcs/" + file)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := New(domain.Site{Kind: Kind, BaseURL: "https://example.com", Config: map[string]string{"groups": group, "currency": currency}})
	if err != nil {
		t.Fatal(err)
	}
	products, err := instance.(*Provider).ParseGroup(body, group, pageURL)
	if err != nil {
		t.Fatal(err)
	}
	return products
}

// 旧版 standard_cart（AkkoCloud）卡片 id 是序号，真实 pid 取自 cart.php?a=add&pid=N 按钮。
func TestParseGroupStandardCartPIDFromOrderButton(t *testing.T) {
	products := parseSample(t, "akkocloud_gid27.html", "CNY", "27", "https://www.akkocloud.com/cart.php?gid=27")
	if len(products) != 8 {
		t.Fatalf("want 8 products, got %d", len(products))
	}
	first := products[0]
	if first.ID != "153" || first.Name != "英国伦敦KVM-CN2-A2 mini 年付特惠套餐" {
		t.Fatalf("unexpected first product %+v", first)
	}
	if first.URL != "https://www.akkocloud.com/cart.php?a=add&pid=153" {
		t.Fatalf("unexpected url %q", first.URL)
	}
	if first.Stock.Status != domain.StockIn || first.Stock.Qty == nil || *first.Stock.Qty != 2 {
		t.Fatalf("want in stock qty 2, got %+v", first.Stock)
	}
	if len(first.Prices) != 1 || first.Prices[0].Cycle != domain.CycleAnnually || first.Prices[0].Amount != (domain.Money{Cents: 49900, Currency: "CNY"}) {
		t.Fatalf("unexpected price %+v", first.Prices)
	}
	if first.Specs.RAMMB != 1024 || first.Specs.DiskGB != 15 {
		t.Fatalf("unexpected specs %+v", first.Specs)
	}
	// 未开库存控制的商品只有下单按钮。
	if third := products[2]; third.ID != "154" || third.Stock.Status != domain.StockIn || third.Stock.Qty != nil {
		t.Fatalf("unexpected third product %+v", third)
	}
}

// 自定义套餐卡片模板（ATTVPS）：.plan-name / .plan-price / .plan-specs；隐藏的标准卡片（xproductN）只有按钮。
func TestParseGroupPlanCards(t *testing.T) {
	products := parseSample(t, "attvps_store.html", "USD", "us-fixed-home-ip-vps", "https://attvps.com/store/us-fixed-home-ip-vps")
	wantIDs := []string{"1", "2", "3", "5"}
	if len(products) != len(wantIDs) {
		t.Fatalf("want %d products, got %d", len(wantIDs), len(products))
	}
	for i, product := range products {
		if product.ID != wantIDs[i] {
			t.Fatalf("product %d id %q, want %q", i, product.ID, wantIDs[i])
		}
	}
	basic := products[0]
	if basic.Name != "基础版" || basic.URL != "https://attvps.com/store/us-fixed-home-ip-vps/basic" {
		t.Fatalf("unexpected basic %+v", basic)
	}
	if len(basic.Prices) != 1 || basic.Prices[0].Cycle != domain.CycleMonthly || basic.Prices[0].Amount != (domain.Money{Cents: 2888, Currency: "USD"}) {
		t.Fatalf("unexpected price %+v", basic.Prices)
	}
	if basic.Specs.CPU != "2" || basic.Specs.RAMMB != 4096 || basic.Specs.DiskGB != 20 || basic.Specs.BandwidthMbps != 50 {
		t.Fatalf("unexpected specs %+v", basic.Specs)
	}
	if basic.Stock.Status != domain.StockIn {
		t.Fatalf("want in stock, got %+v", basic.Stock)
	}
}

// Lagom2（Backwaves，繁体中文）：「N 可用」数量、HK$ 价格、「vRAM 2GB」内存写法。
func TestParseGroupLagomTraditionalChinese(t *testing.T) {
	products := parseSample(t, "backwaves_tkyiijshare.html", "HKD", "tkyiijshare", "https://backwaves.net/store/tkyiijshare")
	if len(products) != 4 {
		t.Fatalf("want 4 products, got %d", len(products))
	}
	first := products[0]
	if first.ID != "7" || first.Name != "TKY | BGP | IIJ 01" {
		t.Fatalf("unexpected first product %+v", first)
	}
	if first.Stock.Status != domain.StockIn || first.Stock.Qty == nil || *first.Stock.Qty != 6 {
		t.Fatalf("want in stock qty 6, got %+v", first.Stock)
	}
	if len(first.Prices) != 1 || first.Prices[0].Cycle != domain.CycleMonthly || first.Prices[0].Amount != (domain.Money{Cents: 3990, Currency: "HKD"}) {
		t.Fatalf("unexpected price %+v", first.Prices)
	}
	if first.Specs.RAMMB != 2048 || first.Specs.CPU != "2" || first.Specs.DiskGB != 15 || first.Specs.TrafficGB != 1000 {
		t.Fatalf("unexpected specs %+v", first.Specs)
	}
}

// WHMCS 8 standard_cart（Bocchi）：卡片 id 即 pid，「0 Available」为缺货。
func TestParseGroupStandardCartAvailable(t *testing.T) {
	products := parseSample(t, "bocchi_tokyo.html", "USD", "tokyo-pulse-performance", "https://bocchi.sh/store/tokyo-pulse-performance")
	if len(products) != 6 {
		t.Fatalf("want 6 products, got %d", len(products))
	}
	first := products[0]
	if first.ID != "13" || first.Name != "TYO-Pulse 1" || first.Stock.Status != domain.StockOut || first.Stock.Qty == nil || *first.Stock.Qty != 0 {
		t.Fatalf("unexpected first product %+v", first)
	}
	pro := products[2]
	if pro.ID != "17" || pro.Stock.Status != domain.StockIn || pro.Stock.Qty == nil || *pro.Stock.Qty != 1 {
		t.Fatalf("unexpected pulse 2 pro %+v", pro)
	}
	if len(pro.Prices) != 1 || pro.Prices[0].Amount != (domain.Money{Cents: 2349, Currency: "USD"}) || pro.Prices[0].Cycle != domain.CycleMonthly {
		t.Fatalf("unexpected price %+v", pro.Prices)
	}
	if pro.URL != "https://bocchi.sh/store/tokyo-pulse-performance/tyo-pulse-2-pro" {
		t.Fatalf("unexpected url %q", pro.URL)
	}
}
