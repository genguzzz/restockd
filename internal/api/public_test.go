package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/engine"
)

func TestSanitizerReason(t *testing.T) {
	clean := newSanitizer([]string{"www.dmit.io", "app.vmiss.com"}, []string{"dmit", "shandun", "cox-lv", "Home CN"})
	cases := map[string]string{
		"出口 shandun 冷却中":                               "线路冷却中",
		"出口 direct 重试（http 503）":                       "线路重试（http 503）",
		"出口 softbank network error，改走 cox-lv":          "network error，切换备用线路",
		"出口 zouter 冷却中；出口 dmit 冷却中":                    "线路冷却中",
		"出口 dmit blocked by anubis，改走 zouter；http_5xx": "blocked by anubis，切换备用线路；http_5xx",
		"timeout": "timeout",
	}
	for in, want := range cases {
		if got := clean.reason(in); got != want {
			t.Errorf("reason(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSanitizerText(t *testing.T) {
	clean := newSanitizer([]string{"www.dmit.io", "portal.cloudnium.net", "novixlink.com"}, []string{"dmit", "shandun", "cox-lv", "node-ab12"})
	cases := map[string]string{
		// merchant URLs stay (query dropped); the exit "dmit" inside www.dmit.io is not touched
		"challenge cloudflare at https://www.dmit.io/cart.php?language=english": "challenge cloudflare at https://www.dmit.io/cart.php",
		"http 503 at https://novixlink.com/index.php?rp=/store/cox-isp-vps":     "http 503 at https://novixlink.com/index.php",
		// solver / proxy addresses
		`flaresolverr: Post "http://172.18.0.1:8191/v1": context deadline exceeded`: `flaresolverr: Post "[内部地址]": context deadline exceeded`,
		"socks connect tcp 127.0.0.1:10820->1.2.3.4:443: i/o timeout":               "socks connect tcp [ip]->[ip]: i/o timeout",
		"proxyconnect tcp: dial tcp [2001:db8::1]:1080: connection refused":         "proxyconnect tcp: dial tcp [ip]: connection refused",
		"socks5://user:pass@bero.example.org:10808 failed":                          "[内部地址] failed",
		"dial tcp bero.example.org:10808: refused":                                  "dial tcp [内部地址]: refused",
		// exit ids from egress errors and bare words
		"egress shandun: connection reset":                     "egress: connection reset",
		"no usable egress for this site (site x: dmit,cox-lv)": "no usable egress for this site",
		"via cox-lv then node-ab12 failed":                     "via 线路 then 线路 failed",
		"account a@b.example failed":                           "account [email] failed",
		// merchant bare host in a page title is kept
		`no product cards (got https://portal.cloudnium.net/cart/x/, title "cloudnium.net | 504: Gateway time-out")`: `no product cards (got https://portal.cloudnium.net/cart/x/, title "cloudnium.net | 504: Gateway time-out")`,
		"site under maintenance: Down for Maintenance (Err 3)":                                                       "site under maintenance: Down for Maintenance (Err 3)",
		"all egress routes cooling down: rate limited, retry after 3m0.5s":                                           "all egress routes cooling down: rate limited, retry after 3m0.5s",
		"Get \"https://x.test/a\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)":       "Get \"[内部地址]\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)",
		"at 12:30:45 ok": "at 12:30:45 ok",
		"lookup Proxy.Internal.Net: no such host":       "lookup [内部地址]: no such host",
		"dial tcp localhost:9222: connection refused":   "dial tcp [内部地址]: connection refused",
		"Post internal-solver:8191 failed":              "Post [内部地址] failed",
		"context.DeadlineExceeded after Client.Timeout": "context.DeadlineExceeded after Client.Timeout",
	}
	for in, want := range cases {
		if got := clean.text(in); got != want {
			t.Errorf("text(%q)\n got %q\nwant %q", in, got, want)
		}
	}
	if got := clean.productURL("https://user:pw@www.dmit.io/cart.php?a=add&pid=1#x"); got != "https://www.dmit.io/cart.php?a=add&pid=1" {
		t.Errorf("productURL: %q", got)
	}
	if got := clean.productURL("http://10.0.0.1/x"); got != "" {
		t.Errorf("productURL internal: %q", got)
	}
}

func TestPublicSLAReportStripsExits(t *testing.T) {
	clean := newSanitizer([]string{"shop.test"}, []string{"dmit", "shandun"})
	report := engine.SLAReport{Sites: []engine.SiteSLA{
		{
			SiteID: "a", Name: "A", StateReason: "出口 dmit 冷却中",
			Routes:    []engine.SLAReason{{Key: "dmit", Count: 9}},
			Reasons:   []engine.SLAReason{{Key: "出口 dmit 冷却中", Count: 2}, {Key: "出口 shandun 冷却中", Count: 3}, {Key: "timeout", Count: 4}},
			Buckets:   []engine.SLABucket{{Reason: "出口 shandun network error，改走 dmit"}},
			Incidents: []engine.SLAIncident{{Reason: "error", Detail: "egress dmit: dial tcp 10.1.2.3:1080: refused"}},
			Samples:   []domain.PollSample{{Route: "shandun", Reason: "出口 dmit 重试（network error）", Detail: "http 503 at https://shop.test/x?token=1"}},
		},
		{SiteID: "disabled", Name: "B"},
	}}
	out := publicSLAReport(report, map[string]string{"a": "A"}, clean)
	if len(out.Sites) != 1 {
		t.Fatalf("disabled site must be dropped: %+v", out.Sites)
	}
	encoded, _ := json.Marshal(out)
	for _, leaked := range []string{"dmit", "shandun", "10.1.2.3", "token"} {
		if strings.Contains(string(encoded), leaked) {
			t.Errorf("public SLA leaks %q: %s", leaked, encoded)
		}
	}
	site := out.Sites[0]
	if len(site.Routes) != 0 || site.Samples[0].Route != "" {
		t.Errorf("routes must be empty: %+v", site)
	}
	if len(site.Reasons) != 2 || site.Reasons[0] != (engine.SLAReason{Key: "线路冷却中", Count: 5}) {
		t.Errorf("reasons must merge after sanitizing: %+v", site.Reasons)
	}
	if report.Sites[0].Routes[0].Key != "dmit" || report.Sites[0].Samples[0].Route != "shandun" {
		t.Errorf("input report must not be modified")
	}
}

func TestPublicEndpoints(t *testing.T) {
	server := newTestServer(t)
	ctx := context.Background()
	for _, site := range []domain.Site{
		{ID: "s1", Kind: "whmcs", Name: "Shop One", BaseURL: "https://shop.test", Enabled: true, Config: map[string]string{"groups": "g"}, HiddenProducts: []string{"hidden"}},
		{ID: "s2", Kind: "whmcs", Name: "Off", BaseURL: "https://off.test", Enabled: false, Config: map[string]string{"groups": "g"}},
	} {
		if err := server.store.SaveSite(ctx, site); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Now().Add(-2 * time.Hour)
	for siteID, ids := range map[string][]string{"s1": {"p1", "hidden"}, "s2": {"q1"}} {
		var products []domain.Product
		inStock := map[string]bool{}
		for _, id := range ids {
			product := domain.Product{ID: id, SiteID: siteID, Name: "Plan " + id, URL: "https://shop.test/p/" + id, Stock: domain.Stock{Status: domain.StockIn}}
			if err := server.store.UpsertProduct(ctx, siteID, product); err != nil {
				t.Fatal(err)
			}
			products = append(products, product)
			inStock[id] = true
		}
		if _, err := server.store.TrackStock(ctx, siteID, products, inStock, t0); err != nil {
			t.Fatal(err)
		}
	}
	if err := server.store.AddPollSample(ctx, domain.PollSample{SiteID: "s1", At: t0, NextAt: t0.Add(time.Minute), State: domain.PollDegraded, Route: "dmit", Reason: "出口 dmit 冷却中"}); err != nil {
		t.Fatal(err)
	}

	// No login needed.
	resp, body, _ := server.do(http.MethodGet, "/api/public/stock-windows?range=7d", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("public stock windows: %d %v", resp.StatusCode, body)
	}
	windows := body["windows"].([]any)
	if len(windows) != 1 || windows[0].(map[string]any)["product_id"] != "p1" {
		t.Fatalf("only enabled sites and visible products: %v", windows)
	}
	sites := body["sites"].([]any)
	if len(sites) != 1 || sites[0].(map[string]any)["name"] != "Shop One" {
		t.Fatalf("sites: %v", sites)
	}
	if resp, _, _ := server.do(http.MethodGet, "/api/public/stock-windows?range=5y", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown range must be rejected: %d", resp.StatusCode)
	}

	resp, body, _ = server.do(http.MethodGet, "/api/public/sla?hours=72&buckets=72&site_id=s1", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("public sla: %d %v", resp.StatusCode, body)
	}
	encoded, _ := json.Marshal(body)
	if strings.Contains(string(encoded), "dmit") {
		t.Fatalf("public sla leaks the exit: %s", encoded)
	}
	for _, query := range []string{"hours=100&buckets=72", "hours=72&buckets=720", "hours=72&buckets=72&site_id=s2", "hours=72&buckets=72&site_id=nope"} {
		resp, body, _ := server.do(http.MethodGet, "/api/public/sla?"+query, "")
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s must be refused: %d %v", query, resp.StatusCode, body)
		}
	}
	// The full endpoints stay behind the password.
	for _, path := range []string{"/api/sla", "/api/stock-windows", "/api/sites", "/api/egress"} {
		if resp, _, _ := server.do(http.MethodGet, path, ""); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s without login: %d", path, resp.StatusCode)
		}
	}
}

func TestPublicGateRateLimitAndCache(t *testing.T) {
	gate := newPublicGate()
	calls := 0
	build := func(context.Context) (any, int, error) {
		calls++
		return map[string]int{"n": calls}, http.StatusOK, nil
	}
	get := func(ip string) (*http.Response, string) {
		req := httptest.NewRequest(http.MethodGet, "/api/public/sla", nil)
		req.RemoteAddr = "127.0.0.1:5000"
		req.Header.Set("X-Real-IP", ip)
		rec := httptest.NewRecorder()
		gate.serve(rec, req, "k", build)
		body, _ := io.ReadAll(rec.Result().Body)
		return rec.Result(), string(body)
	}
	for range publicRateLimit + 10 {
		if resp, _ := get("203.0.113.7"); resp.StatusCode != http.StatusOK {
			t.Fatalf("cached answers are not rate limited: %d", resp.StatusCode)
		}
	}
	if calls != 1 {
		t.Fatalf("responses must be cached, built %d times", calls)
	}
	// uncached work is limited per IP (IPv6 per /64)
	for i := range publicRateLimit {
		if !gate.allow("2001:db8:1:2::"+strconv.Itoa(i+1), time.Now()) {
			t.Fatalf("within limit at %d", i)
		}
	}
	if gate.allow("2001:db8:1:2:ffff::9", time.Now()) {
		t.Fatal("same /64 shares one budget")
	}
	if !gate.allow("203.0.113.8", time.Now()) {
		t.Fatal("another IP has its own budget")
	}
	failing := func(context.Context) (any, int, error) { return nil, 0, io.ErrUnexpectedEOF }
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	rec := httptest.NewRecorder()
	gate.serve(rec, req, "fail", failing)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "EOF") {
		t.Fatalf("internal errors must not be echoed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestClientIPTrustsRealIPOnlyFromLoopback(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Real-IP", "198.51.100.2")
	if got := clientIP(req); got != "198.51.100.2" {
		t.Fatalf("behind proxy: %s", got)
	}
	req.RemoteAddr = "192.0.2.9:1234"
	if got := clientIP(req); got != "192.0.2.9" {
		t.Fatalf("direct caller must not spoof X-Real-IP: %s", got)
	}
}

func TestCrossOriginWritesRefused(t *testing.T) {
	server := newTestServer(t)
	server.login()
	post := func(headers map[string]string) int {
		req, _ := http.NewRequest(http.MethodPost, server.http.URL+"/api/logout", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		resp, err := server.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.Header.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("missing X-Frame-Options")
		}
		return resp.StatusCode
	}
	if code := post(map[string]string{"Origin": "https://img.example.org", "Sec-Fetch-Site": "same-site"}); code != http.StatusForbidden {
		t.Fatalf("sibling-subdomain POST: %d", code)
	}
	if code := post(map[string]string{"Origin": "https://evil.test"}); code != http.StatusForbidden {
		t.Fatalf("cross-origin POST: %d", code)
	}
	if code := post(map[string]string{"Origin": server.http.URL, "Sec-Fetch-Site": "same-origin"}); code != http.StatusOK {
		t.Fatalf("same-origin POST: %d", code)
	}
	if code := post(nil); code != http.StatusOK {
		t.Fatalf("non-browser POST: %d", code)
	}
}
