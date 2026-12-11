package panstar

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "panstar", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// fakeSite 模拟 panstar.ai 的 /api/ecs/catalog 接口；encrypt 为真时按站点方式 AES-GCM 加密响应。
type fakeSite struct {
	t       *testing.T
	p       *Provider
	encrypt bool
	mu      sync.Mutex
	paths   []string
}

func (f *fakeSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.RequestURI())
	f.mu.Unlock()
	empty := []byte(`{"code":0,"msg":"ok","data":[]}`)
	var body []byte
	switch r.URL.Path {
	case "/api/ecs/catalog/regions":
		body = fixture(f.t, "regions.json")
	case "/api/ecs/catalog/products-by-region":
		body = empty
		if r.URL.Query().Get("regionId") == "6" {
			body = fixture(f.t, "products-by-region-6.json")
		}
	case "/api/ecs/catalog/plans":
		body = empty
		if r.URL.Query().Get("productId") == "15" {
			body = fixture(f.t, "plans-product15.json")
		}
	default:
		http.NotFound(w, r)
		return
	}
	if f.encrypt {
		iv := make([]byte, 12)
		_, _ = rand.Read(iv)
		sealed := f.p.aead.Seal(nil, iv, body, nil)
		w.Header().Set("X-Api-Encrypt", "1")
		w.Header().Set("X-Api-Encrypt-Iv", base64.StdEncoding.EncodeToString(iv))
		body, _ = json.Marshal(map[string]string{"ciphertext": base64.StdEncoding.EncodeToString(sealed)})
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func newTestProvider(t *testing.T, config map[string]string, encrypt bool) (*Provider, provider.Env, *fakeSite) {
	t.Helper()
	fake := &fakeSite{t: t, encrypt: encrypt}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	site := domain.Site{ID: "panstar", Kind: Kind, BaseURL: server.URL, Config: config}
	instance, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	fake.p = instance.(*Provider)
	session, _ := fetch.NewSession(server.URL, nil, "")
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	return fake.p, provider.Env{Site: site, Client: client, Session: session}, fake
}

func TestCatalogEncrypted(t *testing.T) {
	p, env, fake := newTestProvider(t, nil, true)
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	// 3 个上架套餐（归档的 999 与下架商品 99 跳过），地区 10 与商品 30 无套餐。
	if len(catalog.Products) != 3 {
		t.Fatalf("products = %d, want 3", len(catalog.Products))
	}
	for _, path := range fake.paths {
		if strings.Contains(path, "productId=99") {
			t.Fatalf("delisted product fetched: %v", fake.paths)
		}
	}

	nano := catalog.Products[0]
	if nano.ID != "393" || nano.Name != "LAXPre Nano · 流量优化型" || nano.Group != "LAX Premium" {
		t.Fatalf("nano identity = %+v", nano)
	}
	if nano.Stock.Status != domain.StockOut || nano.Stock.Qty == nil || *nano.Stock.Qty != 0 {
		t.Fatalf("nano stock = %+v", nano.Stock)
	}
	if nano.Line != "CN2 + 9929 + CMI2" || nano.Specs.Location != "洛杉矶" || nano.Specs.RAMMB != 1024 || nano.Specs.TrafficGB != 512 || nano.Specs.BandwidthMbps != 500 {
		t.Fatalf("nano line/specs = %q %+v", nano.Line, nano.Specs)
	}
	if want := "/servers?nodeId=12&planId=393&productId=15&regionId=6"; !strings.HasSuffix(nano.URL, want) {
		t.Fatalf("nano url = %s", nano.URL)
	}
	wantPrices := map[domain.BillingCycle]int64{
		domain.CycleMonthly: 699, domain.CycleQuarterly: 2097, domain.CycleSemiannually: 4194, domain.CycleAnnually: 6990,
	}
	if len(nano.Prices) != len(wantPrices) {
		t.Fatalf("nano prices = %+v", nano.Prices)
	}
	for _, price := range nano.Prices {
		if price.Amount.Currency != "USD" || price.Amount.Cents != wantPrices[price.Cycle] {
			t.Fatalf("nano %s price = %s", price.Cycle, price.Amount)
		}
	}

	mini := catalog.Products[1]
	if mini.Stock.Status != domain.StockIn || mini.Stock.Qty == nil || *mini.Stock.Qty != 3 {
		t.Fatalf("mini stock = %+v", mini.Stock)
	}

	yearly := catalog.Products[2]
	if len(yearly.Prices) != 1 || yearly.Prices[0].Cycle != domain.CycleAnnually || yearly.Prices[0].Amount.Cents != 26000 {
		t.Fatalf("annual-only prices = %+v", yearly.Prices)
	}
	if yearly.Stock.Status != domain.StockIn || yearly.Stock.Qty != nil {
		t.Fatalf("annual-only stock = %+v", yearly.Stock)
	}
}

func TestCatalogRegionFilterAndRefresh(t *testing.T) {
	p, env, fake := newTestProvider(t, map[string]string{configRegions: "洛杉矶"}, false)
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range fake.paths {
		if strings.Contains(path, "regionId=10") {
			t.Fatalf("filtered region fetched: %v", fake.paths)
		}
	}
	current := catalog.Products[1]
	fake.paths = nil
	refreshed, err := p.RefreshProduct(context.Background(), env, current)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.paths) != 1 || fake.paths[0] != "/api/ecs/catalog/plans?productId=15" {
		t.Fatalf("refresh requests = %v", fake.paths)
	}
	if refreshed.ID != current.ID || refreshed.Region != current.Region || refreshed.Line != current.Line || refreshed.URL != current.URL {
		t.Fatalf("refreshed = %+v, current = %+v", refreshed, current)
	}

	none, _, _ := newTestProvider(t, map[string]string{configRegions: "999"}, false)
	if _, err := none.Catalog(context.Background(), env); err == nil {
		t.Fatal("unmatched region filter should fail")
	}
}

func TestDecryptWrongKey(t *testing.T) {
	_, env, _ := newTestProvider(t, nil, true)
	other, err := New(domain.Site{Kind: Kind, BaseURL: env.Site.BaseURL, Config: map[string]string{configAPIKey: base64.StdEncoding.EncodeToString(make([]byte, 32))}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Catalog(context.Background(), env); err == nil || !strings.Contains(err.Error(), "decrypt failed") {
		t.Fatalf("err = %v", err)
	}
}

func TestStockPausedWithResume(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	resume := now.Unix() + 3600
	plan := rawPlan{LevelStockPaused: true, LevelStockResumeAt: &resume}
	if got := stock(plan, now); got.Status != domain.StockClosed {
		t.Fatalf("paused with resume = %+v", got)
	}
	plan = rawPlan{LevelStockPaused: float64(1)}
	if got := stock(plan, now); got.Status != domain.StockOut {
		t.Fatalf("paused = %+v", got)
	}
}
