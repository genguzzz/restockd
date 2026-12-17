package misaka

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

type stubClient struct {
	mu     sync.Mutex
	bodies map[string][]byte
	urls   []string
}

func (c *stubClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	c.mu.Lock()
	c.urls = append(c.urls, req.URL)
	c.mu.Unlock()
	body, ok := c.bodies[req.URL]
	if !ok {
		return &fetch.Response{StatusCode: 404, URL: req.URL}, nil
	}
	return &fetch.Response{StatusCode: 200, Body: body, URL: req.URL}, nil
}

func fixture(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/misaka/hongkong.html")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestCatalogFromFixture(t *testing.T) {
	inst, err := New(domain.Site{ID: "misaka", Kind: Kind, Config: map[string]string{configLocations: "HongKong"}})
	if err != nil {
		t.Fatal(err)
	}
	client := &stubClient{bodies: map[string][]byte{"https://www.misaka.io/locations/hongkong": fixture(t)}}
	catalog, err := inst.Catalog(context.Background(), provider.Env{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if len(client.urls) != 1 {
		t.Fatalf("requests = %v", client.urls)
	}
	if len(catalog.Products) != 20 {
		t.Fatalf("want 20 products, got %d", len(catalog.Products))
	}
	byID := map[string]domain.Product{}
	inStock := 0
	for _, product := range catalog.Products {
		byID[product.ID] = product
		if product.Region != "中国香港" || product.Group != "Hong Kong" || product.Specs.Location != "Equinix HK2" {
			t.Errorf("%s: region=%q group=%q location=%q", product.ID, product.Region, product.Group, product.Specs.Location)
		}
		if product.Stock.Status == domain.StockIn {
			inStock++
		}
	}
	// 页面上 S3N-2C3G 及以上 8 个 Premium 套餐显示 Deploy，其余显示 Sold out。
	if inStock != 8 {
		t.Fatalf("in stock = %d, want 8", inStock)
	}

	sold := byID["hkg12/s3n-1c1g"]
	if sold.Name != "S3N-1C1G" || sold.Line != "Premium" || sold.URL != "https://www.misaka.io/locations/hongkong" {
		t.Fatalf("s3n-1c1g = %+v", sold)
	}
	if sold.Stock.Status != domain.StockOut || sold.Stock.Reason != "out_of_stock" {
		t.Fatalf("s3n-1c1g stock = %+v", sold.Stock)
	}
	if s := sold.Specs; s.CPU != "1" || s.RAMMB != 1024 || s.DiskGB != 16 || s.TrafficGB != 1024 || s.Extra["plan_id"] != "572" || s.Extra["location"] != "hongkong" {
		t.Fatalf("s3n-1c1g specs = %+v", s)
	}
	want := []domain.Price{
		{Cycle: domain.CycleMonthly, Amount: domain.Money{Cents: 1000, Currency: "USD"}},
		{Cycle: domain.CycleSemiannually, Amount: domain.Money{Cents: 5940, Currency: "USD"}},
		{Cycle: domain.CycleAnnually, Amount: domain.Money{Cents: 11000, Currency: "USD"}},
	}
	if len(sold.Prices) != 3 || sold.Prices[0] != want[0] || sold.Prices[1] != want[1] || sold.Prices[2] != want[2] {
		t.Fatalf("s3n-1c1g prices = %+v", sold.Prices)
	}

	// available 为真时即使 unavailable_reason 仍带着旧值也算有货。
	deploy := byID["hkg12/s3n-2c3g"]
	if deploy.Stock.Status != domain.StockIn || deploy.Stock.Qty != nil {
		t.Fatalf("s3n-2c3g stock = %+v", deploy.Stock)
	}
	plus := byID["hkg12/s3p2-1c1g"]
	if plus.Line != "Premium Plus" || plus.Stock.Status != domain.StockOut || len(plus.Category) != 2 || !strings.HasPrefix(plus.Category[0], "Standard NVMe") {
		t.Fatalf("s3p2-1c1g = %+v", plus)
	}
}

func TestRefreshProduct(t *testing.T) {
	inst, _ := New(domain.Site{ID: "misaka", Kind: Kind})
	client := &stubClient{bodies: map[string][]byte{"https://www.misaka.io/locations/hongkong": fixture(t)}}
	refresher := inst.(provider.ProductRefresher)
	got, err := refresher.RefreshProduct(context.Background(), provider.Env{Client: client}, domain.Product{
		ID: "hkg12/s3n-2c4g", Specs: domain.Specs{Extra: map[string]string{"location": "hongkong"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "S3N-2C4G" || got.Stock.Status != domain.StockIn || len(client.urls) != 1 {
		t.Fatalf("refresh = %+v, urls %v", got, client.urls)
	}
	if _, err := refresher.RefreshProduct(context.Background(), provider.Env{Client: client}, domain.Product{ID: "x"}); !errors.Is(err, provider.ErrNotSupported) {
		t.Fatalf("refresh without location: %v", err)
	}
}

func TestCatalogFailsWhenAnyLocationFails(t *testing.T) {
	inst, _ := New(domain.Site{ID: "misaka", Kind: Kind, Config: map[string]string{configLocations: "hongkong, tokyo"}})
	client := &stubClient{bodies: map[string][]byte{"https://www.misaka.io/locations/hongkong": fixture(t)}}
	if _, err := inst.Catalog(context.Background(), provider.Env{Client: client}); err == nil {
		t.Fatal("want error when one location page fails")
	}
	sort.Strings(client.urls)
	if len(client.urls) != 2 {
		t.Fatalf("requests = %v", client.urls)
	}
}

func TestDefaultLocations(t *testing.T) {
	inst, _ := New(domain.Site{ID: "misaka", Kind: Kind})
	if got := len(inst.(*Provider).locations); got != 38 {
		t.Fatalf("default locations = %d", got)
	}
	for _, loc := range defaultLocations {
		if regionLabels[loc] == "" {
			t.Errorf("no region label for %s", loc)
		}
	}
}

func TestPageWithoutInventory(t *testing.T) {
	if _, err := parseLocation([]byte(`<html><title>x</title></html>`), "x", "u"); err == nil {
		t.Fatal("want error without inventory")
	}
	if _, err := parseLocation([]byte(`<script>a={inventory:$R[1]={}}</script>`), "x", "u"); err == nil {
		t.Fatal("want error for empty inventory")
	}
}

func TestSerovalLiteral(t *testing.T) {
	src := `x={inventory:$R[3]={"a-b":$R[4]=[$R[5]={n:-1.5e2,t:!0,f:!1,u:void 0,z:null,r:$R[2],s:"q\"\\\x3Cé",e:[]}]}}`
	raw, err := parseSerovalAt(src, "inventory:")
	if err != nil {
		t.Fatal(err)
	}
	obj := raw.(map[string]any)["a-b"].([]any)[0].(map[string]any)
	if obj["n"] != -150.0 || obj["t"] != true || obj["f"] != false || obj["u"] != nil || obj["z"] != nil || obj["r"] != nil {
		t.Fatalf("obj = %#v", obj)
	}
	if obj["s"] != `q"\<é` {
		t.Fatalf("s = %q", obj["s"])
	}
	for _, bad := range []string{`inventory:{a:1`, `inventory:{a 1}`, `inventory:new Map()`, `inventory:"x`} {
		if _, err := parseSerovalAt(bad, "inventory:"); !errors.Is(err, errSerovalSyntax) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

type flakyClient struct {
	calls int
	body  []byte
}

func (c *flakyClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	c.calls++
	if c.calls == 1 {
		return &fetch.Response{StatusCode: 200, Body: []byte(`<script>a={inventory:$R[1]={zrh01:$R[2]=[]}}</script>`), URL: req.URL}, nil
	}
	return &fetch.Response{StatusCode: 200, Body: c.body, URL: req.URL}, nil
}

func TestRetryOnEmptyInventory(t *testing.T) {
	retryDelay = 0
	inst, _ := New(domain.Site{ID: "misaka", Kind: Kind, Config: map[string]string{configLocations: "hongkong"}})
	client := &flakyClient{body: fixture(t)}
	catalog, err := inst.Catalog(context.Background(), provider.Env{Client: client})
	if err != nil {
		t.Fatal(err)
	}
	if client.calls != 2 || len(catalog.Products) != 20 {
		t.Fatalf("calls = %d, products = %d", client.calls, len(catalog.Products))
	}
	client = &flakyClient{body: []byte("<html></html>")}
	if _, err := inst.Catalog(context.Background(), provider.Env{Client: client}); err == nil || client.calls != 2 {
		t.Fatalf("calls = %d, err = %v", client.calls, err)
	}
}
