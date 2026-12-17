package paymenter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/htmlutil"
)

func goqueryDoc(html string) (*goquery.Document, error) {
	return htmlutil.Parse([]byte(html))
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/paymenter/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// fakeStore 模拟 AetherCloud：GET 分类页渲染 Manassas（区域 10），Livewire 调用按 setSelectedRegion 参数返回对应区域。
type fakeStore struct {
	mu     sync.Mutex
	posts  []string
	pages  map[string][]byte
	server *httptest.Server
	t      *testing.T
}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/products/global":
		body := strings.ReplaceAll(string(f.pages["get"]), `https:\/\/aethercloud.io`, strings.ReplaceAll(f.server.URL, "/", `\/`))
		_, _ = io.WriteString(w, body)
	case r.Method == http.MethodPost && r.URL.Path == "/paymenter/update":
		var payload struct {
			Token      string `json:"_token"`
			Components []struct {
				Snapshot string         `json:"snapshot"`
				Calls    []livewireCall `json:"calls"`
			} `json:"components"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			f.t.Errorf("decode: %v", err)
		}
		if payload.Token != "GdDk3i5qofv7ri3UOGG0mhgwd8l6r5AWlcnbfjpF" || r.Header.Get("X-Livewire") == "" {
			f.t.Errorf("missing csrf / livewire header: %q", payload.Token)
		}
		if len(payload.Components) != 1 || !strings.Contains(payload.Components[0].Snapshot, "aether-custom.livewire.products") {
			f.t.Errorf("wrong snapshot posted")
		}
		calls := payload.Components[0].Calls
		last := calls[len(calls)-1]
		region, _ := json.Marshal(last.Params[0])
		f.mu.Lock()
		f.posts = append(f.posts, last.Method+"("+string(region)+")")
		f.mu.Unlock()
		body, ok := f.pages["region"+string(region)]
		if !ok {
			http.Error(w, "unknown", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	default:
		http.NotFound(w, r)
	}
}

func TestCatalogWalksLivewireRegions(t *testing.T) {
	store := &fakeStore{t: t, pages: map[string][]byte{
		"get":     readFixture(t, "aether-global.html"),
		"region3": readFixture(t, "aether-update-region3.json"),
		"region9": readFixture(t, "aether-update-region9.json"),
	}}
	store.server = httptest.NewServer(store)
	defer store.server.Close()

	inst, err := New(domain.Site{ID: "aethercloud", Kind: Kind, BaseURL: store.server.URL, Config: map[string]string{configCategories: "global"}})
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(store.server.URL, nil, "")
	catalog, err := inst.Catalog(context.Background(), provider.Env{Client: client, Session: session})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(store.posts, ",") != "setSelectedRegion(3),setSelectedRegion(9)" {
		t.Fatalf("posts = %v", store.posts)
	}
	if len(catalog.Products) != 12 {
		t.Fatalf("want 12 products, got %d", len(catalog.Products))
	}
	byName := map[string]domain.Product{}
	for _, prod := range catalog.Products {
		byName[prod.Name] = prod
	}
	nova := byName["Manassas Nova"]
	if nova.ID != "23" || nova.Stock.Status != domain.StockIn || nova.Region != "美国 Manassas" || nova.Line != "Global Network" {
		t.Fatalf("nova = %+v", nova)
	}
	if len(nova.Prices) != 1 || nova.Prices[0].Cycle != domain.CycleMonthly || nova.Prices[0].Amount != (domain.Money{Cents: 400, Currency: "USD"}) {
		t.Fatalf("nova prices = %+v", nova.Prices)
	}
	if nova.Specs.CPU != "1 vCPU" || nova.Specs.RAMMB != 2048 || nova.Specs.DiskGB != 40 || nova.Specs.BandwidthMbps != 2500 || nova.Specs.TrafficGB != 4096 || nova.Specs.IPType != "1 IPv4 + 1 IPv6 (/64)" {
		t.Fatalf("nova specs = %+v", nova.Specs)
	}
	if strings.Join(nova.Category, "/") != "United States/Manassas" || nova.Group != "global" || !strings.HasSuffix(nova.URL, "/products/global") {
		t.Fatalf("nova category/url = %v %q", nova.Category, nova.URL)
	}
	if apex := byName["Manassas Apex"]; apex.Stock.Status != domain.StockOut || apex.Prices[0].Amount.Cents != 1080 {
		t.Fatalf("apex = %+v", apex)
	}
	if prime := byName["New-Jersey Prime"]; prime.Stock.Status != domain.StockIn || prime.Stock.Reason != "Low stock" || prime.Region != "美国 New Jersey" {
		t.Fatalf("nj prime = %+v", prime)
	}
	if la := byName["Los Angeles Nova"]; la.Stock.Status != domain.StockOut || la.Region != "美国 洛杉矶" {
		t.Fatalf("la nova = %+v", la)
	}
}

func TestParseListingStandardTheme(t *testing.T) {
	p := &Provider{baseURL: "https://shop.example", currency: "USD"}
	html := `<html><body><div class="grid">
<div class="card"><h2>Frankfurt KVM 1G</h2><p>1 vCore</p><h3>€3,50 / month</h3><a href="/products/vps/fra-1g">View</a></div>
<div class="card"><h2>Tokyo KVM 2G</h2><h3>$1,234.50</h3><button disabled>Tokyo KVM 2G is out of stock</button><a href="https://shop.example/products/vps/tyo-2g">View</a></div>
</div></body></html>`
	doc, err := goqueryDoc(html)
	if err != nil {
		t.Fatal(err)
	}
	products, _ := p.parseListing(doc, "vps", "https://shop.example/products/vps")
	if len(products) != 2 {
		t.Fatalf("got %d", len(products))
	}
	fra := products[0]
	if fra.ID != "fra-1g" || fra.Stock.Status != domain.StockIn || fra.Prices[0].Amount != (domain.Money{Cents: 350, Currency: "EUR"}) || fra.Region != "德国 法兰克福" {
		t.Fatalf("fra = %+v", fra)
	}
	tyo := products[1]
	if tyo.Stock.Status != domain.StockOut || tyo.Prices[0].Amount.Cents != 123450 {
		t.Fatalf("tyo = %+v", tyo)
	}
}

func TestParseMoneyFormats(t *testing.T) {
	cases := map[string]int64{"$4,00": 400, "$10,80": 1080, "€1.000,00": 100000, "$1,234.56": 123456, "$1,234": 123400, "5 USD": 500}
	for text, want := range cases {
		got, ok := parseMoney(text, "USD")
		if !ok || got.Cents != want {
			t.Errorf("parseMoney(%q) = %+v %v, want %d", text, got, ok, want)
		}
	}
}
