package zouter

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

func fixture(t *testing.T, name string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "zouter", name))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// fakeSite 模拟 cloud_server_products：HK / JP 用真实样本，其余组合返回空页；wrap 为真时像浏览器那样把 JSON 包在 <pre> 里。
type fakeSite struct {
	t     *testing.T
	wrap  bool
	mu    sync.Mutex
	calls []string
}

func (f *fakeSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != productsPath {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	f.calls = append(f.calls, r.URL.RawQuery)
	f.mu.Unlock()
	q := r.URL.Query()
	country, typeID := q.Get("country"), q.Get("type_id")
	if country == "" {
		country = "HK"
	}
	var payload map[string]any
	switch country {
	case "HK", "JP":
		payload = fixture(f.t, "products-"+country+".json")
	default:
		payload = fixture(f.t, "products-JP.json")
		data := payload["data"].(map[string]any)
		data["types"], data["products"], data["locations"] = []any{}, []any{}, []any{}
	}
	data := payload["data"].(map[string]any)
	data["selected"].(map[string]any)["country"] = country
	if typeID != "" && typeID != "1" {
		// 非默认机型：一个售罄的高频商品。
		data["selected"].(map[string]any)["type_id"] = 3
		data["products"] = []any{map[string]any{
			"id": 70, "product_id": 77, "billing_method": "flow", "product_name": country + " BGP Global - Performance",
			"flow": 4096, "location": map[string]any{"name": "测试", "country": "测试国", "country_code": country},
			"cloudServerType": map[string]any{"name": "高频性能型"}, "cpu": map[string]any{"cores": 16},
			"bandwidthMapping": []any{}, "stock": 0, "price": "39.00", "promotion": map[string]any{"label": "限时"},
		}}
		if country == "JP" {
			data["products"] = []any{}
		}
	}
	body, _ := json.Marshal(payload)
	if f.wrap {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><meta name="color-scheme" content="light dark"></head><body><pre style="word-wrap: break-word;">` + html.EscapeString(string(body)) + `</pre></body></html>`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func newTestProvider(t *testing.T, config map[string]string, wrap bool) (*Provider, provider.Env, *fakeSite) {
	t.Helper()
	fake := &fakeSite{t: t, wrap: wrap}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	site := domain.Site{ID: "zouter", Kind: Kind, BaseURL: server.URL, Config: config}
	instance, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := fetch.NewSession(server.URL, nil, "")
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	return instance.(*Provider), provider.Env{Site: site, Client: client, Session: session}, fake
}

func TestCatalog(t *testing.T) {
	for _, wrap := range []bool{false, true} {
		p, env, fake := newTestProvider(t, nil, wrap)
		catalog, err := p.Catalog(context.Background(), env)
		if err != nil {
			t.Fatal(err)
		}
		// HK：默认页（2 个）+ type 2/3 各一页（同一个 77，去重）；JP：默认页 2 个 + type 2 空页；DE/US/SG 无机型。
		if len(catalog.Products) != 5 {
			t.Fatalf("wrap=%v products = %d: %+v", wrap, len(catalog.Products), catalog.Products)
		}
		// 1 次落地页 + HK 2 + JP 1 + JP type2 1 + DE/US/SG 各 1。
		if len(fake.calls) != 8 {
			t.Fatalf("wrap=%v calls = %d: %v", wrap, len(fake.calls), fake.calls)
		}
		byID := map[string]domain.Product{}
		for _, item := range catalog.Products {
			byID[item.ID] = item
		}
		std := byID["45"]
		if std.Name != "HK BGP Global - Standard" || std.Group != "经典通用型" || std.URL != env.Site.BaseURL+"/products/cvm?id=45" {
			t.Fatalf("std identity = %+v", std)
		}
		if std.Stock.Status != domain.StockIn || std.Stock.Qty != nil {
			t.Fatalf("std stock = %+v", std.Stock)
		}
		if len(std.Prices) != 1 || std.Prices[0].Cycle != domain.CycleMonthly || std.Prices[0].Amount != (domain.Money{Cents: 1980, Currency: "CNY"}) {
			t.Fatalf("std prices = %+v", std.Prices)
		}
		if std.Specs.CPU != "1" || std.Specs.TrafficGB != 2048 || std.Specs.BandwidthMbps != 1000 || std.Specs.Extra["country_code"] != "HK" || std.Specs.Extra["type_id"] != "1" {
			t.Fatalf("std specs = %+v", std.Specs)
		}
		if lite := byID["42"]; lite.Stock.Status != domain.StockOut || lite.Specs.BandwidthMbps != 520 {
			t.Fatalf("lite = %+v", lite)
		}
		perf := byID["77"]
		if perf.Stock.Status != domain.StockOut || perf.Specs.Extra["type_id"] != "2" && perf.Specs.Extra["type_id"] != "3" || perf.Specs.Extra["promotion"] == "" {
			t.Fatalf("perf = %+v", perf)
		}
		if jp := byID["30"]; jp.Region == "" || jp.Stock.Status != domain.StockIn || jp.Prices[0].Amount.Cents != 2800 {
			t.Fatalf("jp = %+v", jp)
		}
	}
}

func TestCatalogFiltersAndRefresh(t *testing.T) {
	p, env, fake := newTestProvider(t, map[string]string{configCountries: "jp", configTypes: "1"}, false)
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Products) != 2 || len(fake.calls) != 1 || fake.calls[0] != "country=JP" {
		t.Fatalf("products = %d calls = %v", len(catalog.Products), fake.calls)
	}
	current := catalog.Products[1]
	fake.calls = nil
	refreshed, err := p.RefreshProduct(context.Background(), env, current)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.ID != current.ID || len(fake.calls) != 1 || fake.calls[0] != "billing_method=flow&country=JP&type_id=1" {
		t.Fatalf("refreshed = %+v calls = %v", refreshed, fake.calls)
	}
}

func TestDecodeErrors(t *testing.T) {
	if _, err := decode([]byte(`<html><title>Just a moment...</title></html>`)); err == nil {
		t.Fatal("challenge page should fail")
	}
	if _, err := decode([]byte(`{"status":401,"msg":"未登录","data":null}`)); err == nil {
		t.Fatal("api error should fail")
	}
}
