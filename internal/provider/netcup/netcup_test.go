package netcup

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
	body, err := os.ReadFile("../../../testdata/netcup/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestDecodeDevalue(t *testing.T) {
	// 根对象包了 ShallowReactive；重复引用同一下标；Set / Date / 负数下标；对象自引用（循环）。
	raw := `[["ShallowReactive",1],{"a":2,"b":2,"c":3,"d":4,"e":-1,"self":1,"date":5},"x",["Set",6,7],[8,-6],["Date","2026-12-11T00:00:00Z"],1,true,3.5]`
	got, err := decodeDevalue([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	m := got.(map[string]any)
	if m["a"] != "x" || m["b"] != "x" || m["e"] != nil || m["date"] != "2026-12-11T00:00:00Z" {
		t.Fatalf("decoded %+v", m)
	}
	if set := m["c"].([]any); len(set) != 2 || set[0] != float64(1) || set[1] != true {
		t.Fatalf("set %+v", set)
	}
	if arr := m["d"].([]any); len(arr) != 2 || arr[0] != 3.5 || arr[1] != float64(0) {
		t.Fatalf("array %+v", arr)
	}
	if self := m["self"].(map[string]any); self["a"] != "x" {
		t.Fatalf("cycle %+v", self)
	}
}

func TestParseVPSPage(t *testing.T) {
	inst, _ := New(domain.Site{ID: "netcup", Kind: Kind})
	p := inst.(*Provider)
	products, err := p.ParsePage(readFixture(t, "vps.html"), "/en/server/vps")
	if err != nil {
		t.Fatal(err)
	}
	// 两张卡片：VPS 500 + VPS 1000，各 6 个机房（含 EU、SIN）；对比表里的重复条目被去重。
	if len(products) != 12 {
		for _, prod := range products {
			t.Logf("%s %s", prod.ID, prod.Name)
		}
		t.Fatalf("products = %d", len(products))
	}
	byID := map[string]domain.Product{}
	for _, prod := range products {
		byID[prod.ID] = prod
	}
	nue, ok := byID["vps-500-g12.5-iv-nue"]
	if !ok {
		t.Fatalf("missing vps-500-g12.5-iv-nue: %+v", products[0])
	}
	if nue.Name != "VPS 500 G12.5 iv NUE" || nue.Group != "vps" || nue.Region != "德国 纽伦堡" || nue.Stock.Status != domain.StockIn {
		t.Fatalf("nue: %+v", nue)
	}
	if nue.Category[0] != "VPS" || nue.Category[1] != "Nuremberg" {
		t.Fatalf("nue category: %v", nue.Category)
	}
	if nue.URL != "https://www.netcup.com/en/server/vps/vps-500-g12.5-iv-24m-eu#vps-500-g12.5-iv-1m-nue" {
		t.Fatalf("nue url: %s", nue.URL)
	}
	if nue.Specs.CPU != "2 vCore" || nue.Specs.RAMMB != 4096 || nue.Specs.DiskGB != 64 {
		t.Fatalf("nue specs: %+v", nue.Specs)
	}
	// 月单价 × 合约月数：1M 8.68、12M 7.48×12、24M 6.28×24。
	want := []struct {
		cycle domain.BillingCycle
		cents int64
	}{{domain.CycleMonthly, 868}, {domain.CycleAnnually, 8976}, {domain.CycleBiennially, 15072}}
	if len(nue.Prices) != len(want) {
		t.Fatalf("nue prices: %+v", nue.Prices)
	}
	for i, w := range want {
		if nue.Prices[i].Cycle != w.cycle || nue.Prices[i].Amount.Cents != w.cents || nue.Prices[i].Amount.Currency != "EUR" {
			t.Fatalf("price %d = %+v, want %+v", i, nue.Prices[i], w)
		}
	}
	ams := byID["vps-500-g12.5-iv-ams"]
	if ams.Stock.Status != domain.StockOut || ams.Stock.Qty == nil || *ams.Stock.Qty != 0 {
		t.Fatalf("ams should be sold out: %+v", ams.Stock)
	}
	if sin := byID["vps-1000-g12.5-iv-sin"]; sin.Region != "新加坡" || sin.Stock.Status != domain.StockIn {
		t.Fatalf("sin: %+v", sin)
	}
	if eu := byID["vps-500-g12.5-iv-eu"]; eu.URL != "https://www.netcup.com/en/server/vps/vps-500-g12.5-iv-24m-eu#vps-500-g12.5-iv-1m-eu" {
		t.Fatalf("eu url: %s", eu.URL)
	}
}

func TestParseRootServerPage(t *testing.T) {
	inst, _ := New(domain.Site{ID: "netcup", Kind: Kind, Config: map[string]string{"locations": "nue, sin"}})
	products, err := inst.(*Provider).ParsePage(readFixture(t, "root-server.html"), "/en/server/root-server")
	if err != nil {
		t.Fatal(err)
	}
	if len(products) == 0 {
		t.Fatal("no products")
	}
	for _, prod := range products {
		if prod.Group != "root-server" || prod.Category[0] != "Root Server" {
			t.Fatalf("group: %+v", prod)
		}
		if loc := prod.Specs.Location; loc != "Nuremberg" && loc != "Singapore" {
			t.Fatalf("location filter leaked %s", prod.ID)
		}
	}
	rs := products[0]
	if rs.Specs.CPU != "2 dedicated cores" || rs.Specs.RAMMB != 4096 || rs.Specs.DiskGB != 64 || rs.Specs.Extra["disk_type"] != "NVMe" {
		t.Fatalf("rs specs: %+v", rs.Specs)
	}
}

func TestCatalogFetchesPages(t *testing.T) {
	var hits []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.Path)
		switch r.URL.Path {
		case "/en/server/vps":
			_, _ = w.Write(readFixture(t, "vps.html"))
		case "/en/server/root-server":
			_, _ = w.Write(readFixture(t, "root-server.html"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	site := domain.Site{ID: "netcup", Kind: Kind, BaseURL: server.URL, Config: map[string]string{"pages": "/en/server/vps, en/server/root-server"}}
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
	if len(hits) != 2 || len(catalog.Products) <= 12 {
		t.Fatalf("hits=%v products=%d", hits, len(catalog.Products))
	}

	site.Config = map[string]string{"pages": "/en/server/missing"}
	inst, _ = provider.New(site)
	if _, err := inst.Catalog(context.Background(), provider.Env{Site: site, Client: client, Session: session}); err == nil {
		t.Fatal("expected error for 404 page")
	}
}
