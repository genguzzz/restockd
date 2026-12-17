package whmcs

import (
	"os"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
)

// 新接入站点的商品组页回归：数量文本（N Available / N 可用）、「标签 | 数值」规格、按组 slug 兜底地区。
func TestParseGroupSiteSamples(t *testing.T) {
	type want struct {
		id, name, region string
		status           domain.StockStatus
		qty              int
		cents            int64
		cpu              string
		ramMB            int
	}
	cases := []struct {
		file, currency, group, pageURL string
		count                          int
		checks                         []want
	}{
		{"radonet_store_softbank.html", "USD", "japan-yokohama-softbank-biz-vps", "https://radonet.co.uk/index.php?rp=/store/japan-yokohama-softbank-biz-vps", 4, []want{
			{"75", "Softbank M Package", "日本", domain.StockIn, 9, 6000, "2", 2048},
			{"78", "Softbank Dedicated", "日本", domain.StockOut, 0, 36000, "", 0},
		}},
		{"sanet_store_cloud.html", "USD", "cloud-server", "https://portal.sa.net/store/cloud-server", 3, []want{
			{"329", "Premium VPS", "", domain.StockOut, 0, 9995, "", 4096},
		}},
		{"tcscloud_store_dynamic.html", "USD", "taiwan-vps-dynamic", "https://billing.tcscloud.net/index.php?rp=/store/taiwan-vps-dynamic", 4, []want{
			{"110", "DH2-HINET-1000M DYN", "中国台湾", domain.StockIn, 3, 5999, "2", 2048},
			{"108", "DH1-HINET-500M DYN", "中国台湾", domain.StockOut, 0, 2199, "1", 1536},
		}},
		{"zorocloud_store_jpcn2.html", "CNY", "jp-cn2", "https://my.zorocloud.com/store/jp-cn2", 5, []want{
			{"343", "JP-CN2-Plus", "日本", domain.StockOut, 0, 5900, "", 1024},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			body, err := os.ReadFile("../../../testdata/whmcs/" + tc.file)
			if err != nil {
				t.Fatal(err)
			}
			instance, err := New(domain.Site{Kind: Kind, BaseURL: "https://example.test", Config: map[string]string{"groups": tc.group, "currency": tc.currency}})
			if err != nil {
				t.Fatal(err)
			}
			products, err := instance.(*Provider).ParseGroup(body, tc.group, tc.pageURL)
			if err != nil {
				t.Fatal(err)
			}
			if len(products) != tc.count {
				t.Fatalf("want %d products, got %d", tc.count, len(products))
			}
			byID := map[string]domain.Product{}
			for _, product := range products {
				byID[product.ID] = product
			}
			for _, w := range tc.checks {
				got, ok := byID[w.id]
				if !ok {
					t.Fatalf("product %s missing", w.id)
				}
				if got.Name != w.name || got.Region != w.region {
					t.Fatalf("product %s: name %q region %q", w.id, got.Name, got.Region)
				}
				if got.Stock.Status != w.status || got.Stock.Qty == nil || *got.Stock.Qty != w.qty {
					t.Fatalf("product %s: stock %+v", w.id, got.Stock)
				}
				if len(got.Prices) != 1 || got.Prices[0].Amount.Cents != w.cents || got.Prices[0].Amount.Currency != tc.currency {
					t.Fatalf("product %s: prices %+v", w.id, got.Prices)
				}
				if got.Specs.CPU != w.cpu || got.Specs.RAMMB != w.ramMB {
					t.Fatalf("product %s: specs %+v", w.id, got.Specs)
				}
			}
		})
	}
}

func TestParseSpecsPipeLabels(t *testing.T) {
	specs := parseSpecsHTML("CPU | 2 vCore<br>RAM | 1.5 GB<br>Disk | 20 GB<br>IP | 1 動態IP")
	if specs.CPU != "2" || specs.RAMMB != 1536 || specs.DiskGB != 20 || specs.IPType != "1 動態IP" {
		t.Fatalf("unexpected specs %+v", specs)
	}
}
