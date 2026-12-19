package egress

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/fetch"
)

// stubClient 按 URL 返回预设结果并计数。
type stubClient struct {
	mu     sync.Mutex
	calls  int
	result func(req *fetch.Request) (*fetch.Response, error)
}

func (s *stubClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.result(req)
}

func ok() (*fetch.Response, error) { return &fetch.Response{StatusCode: 200}, nil }

func limited() (*fetch.Response, error) {
	return &fetch.Response{StatusCode: 429}, &fetch.RateLimitError{RetryAfter: time.Hour}
}

var connectRefused = &url.Error{Op: "Get", URL: "https://x", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: errors.New("connection refused")}}
var midStreamReset = &url.Error{Op: "Post", URL: "https://x", Err: io.ErrUnexpectedEOF}

func newClient(routes ...Route) *Client {
	return &Client{SiteID: "s", Routes: routes, Health: NewHealth()}
}

func TestPriorityAndRateLimitFallback(t *testing.T) {
	primary := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		if req.URL == "https://shop.test/orders/create" {
			return limited()
		}
		return ok()
	}}
	backup := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return ok() }}
	client := newClient(Route{ID: "a", Client: primary}, Route{ID: "b", Client: backup})
	session, _ := fetch.NewSession("https://shop.test", nil, "")

	if _, err := client.Do(context.Background(), session, &fetch.Request{Method: "GET", URL: "https://shop.test/api/v1/stock"}); err != nil || primary.calls != 1 || backup.calls != 0 {
		t.Fatalf("highest priority route must serve first: err=%v a=%d b=%d", err, primary.calls, backup.calls)
	}
	if _, err := client.Do(context.Background(), session, &fetch.Request{Method: "GET", URL: "https://shop.test/orders/create"}); err != nil || backup.calls != 1 {
		t.Fatalf("429 must fall back to the next route: err=%v b=%d", err, backup.calls)
	}
	// 冷却只针对被限流的路径：/orders 走备用，/api 仍走主线。
	_, _ = client.Do(context.Background(), session, &fetch.Request{Method: "GET", URL: "https://shop.test/orders/create"})
	if primary.calls != 2 || backup.calls != 2 {
		t.Fatalf("rate-limited route must be skipped for that path: a=%d b=%d", primary.calls, backup.calls)
	}
	_, _ = client.Do(context.Background(), session, &fetch.Request{Method: "GET", URL: "https://shop.test/api/v1/stock"})
	if primary.calls != 3 {
		t.Fatalf("other paths must keep using the primary route: a=%d", primary.calls)
	}
}

func TestAllRoutesCoolingSendsNothing(t *testing.T) {
	only := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return limited() }}
	client := newClient(Route{ID: "a", Client: only})
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	req := &fetch.Request{Method: "GET", URL: "https://shop.test/orders/create"}
	for i := 0; i < 3; i++ {
		_, err := client.Do(context.Background(), session, req)
		var rateLimit *fetch.RateLimitError
		if !errors.As(err, &rateLimit) {
			t.Fatalf("want rate limit error, got %v", err)
		}
	}
	if only.calls != 1 {
		t.Fatalf("a cooling route must not be requested again, got %d calls", only.calls)
	}
}

func TestPostFallbackOnlyBeforeConnecting(t *testing.T) {
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	post := &fetch.Request{Method: "POST", URL: "https://shop.test/cart/checkout", JSON: []byte(`{}`)}

	down := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return nil, connectRefused }}
	backup := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return ok() }}
	if _, err := newClient(Route{ID: "a", Client: down}, Route{ID: "b", Client: backup}).Do(context.Background(), session, post); err != nil || backup.calls != 1 {
		t.Fatalf("connect failure must fall back even for POST: err=%v b=%d", err, backup.calls)
	}

	reset := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return nil, midStreamReset }}
	backup2 := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return ok() }}
	if _, err := newClient(Route{ID: "a", Client: reset}, Route{ID: "b", Client: backup2}).Do(context.Background(), session, post); err == nil || backup2.calls != 0 {
		t.Fatalf("POST that may have reached the site must not be resent: err=%v b=%d", err, backup2.calls)
	}

	get := &fetch.Request{Method: "GET", URL: "https://shop.test/x"}
	reset2 := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return nil, midStreamReset }}
	backup3 := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return ok() }}
	if _, err := newClient(Route{ID: "a", Client: reset2}, Route{ID: "b", Client: backup3}).Do(context.Background(), session, get); err != nil || backup3.calls != 1 {
		t.Fatalf("idempotent GET may be retried on another route: err=%v", err)
	}
}

func TestConnectFailureCoolsRouteForAllSites(t *testing.T) {
	health := NewHealth()
	down := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return nil, connectRefused }}
	backup := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return ok() }}
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	for _, site := range []string{"s1", "s2"} {
		client := &Client{SiteID: site, Routes: []Route{{ID: "a", Client: down, Proxy: "http://127.0.0.1:1"}, {ID: "b", Client: backup}}, Health: health}
		if _, err := client.Do(context.Background(), session, &fetch.Request{URL: "https://" + site + ".test/"}); err != nil {
			t.Fatal(err)
		}
	}
	if down.calls != 1 {
		t.Fatalf("a dead proxy must be skipped by every site while cooling, got %d calls", down.calls)
	}
}

// 直连拨号失败说明目标站点挂了：只冷却该 host，其它站点照常直连。
func TestDirectDialFailureCoolsOnlyThatHost(t *testing.T) {
	health := NewHealth()
	dialFailed := &url.Error{Op: "Get", URL: "https://down.test/", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}
	direct := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		if strings.Contains(req.URL, "down.test") {
			return nil, dialFailed
		}
		return ok()
	}}
	session, _ := fetch.NewSession("https://down.test", nil, "")
	client := &Client{SiteID: "s1", Routes: []Route{{ID: Direct, Client: direct}}, Health: health}
	if _, err := client.Do(context.Background(), session, &fetch.Request{URL: "https://down.test/"}); err == nil {
		t.Fatal("want dial error")
	}
	if wait := health.Cooling("s1", Direct, "https://down.test/x"); wait <= 0 {
		t.Fatal("the unreachable host should cool down")
	}
	other := &Client{SiteID: "s2", Routes: []Route{{ID: Direct, Client: direct}}, Health: health}
	if _, err := other.Do(context.Background(), session, &fetch.Request{URL: "https://up.test/"}); err != nil {
		t.Fatalf("other sites must keep using direct: %v", err)
	}
}

func TestRateLimitWithoutRetryAfterUsesDefaultCooldown(t *testing.T) {
	health := NewHealth()
	only := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 429}, &fetch.RateLimitError{}
	}}
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	client := &Client{SiteID: "s", Routes: []Route{{ID: "a", Client: only}}, Health: health}
	_, _ = client.Do(context.Background(), session, &fetch.Request{URL: "https://shop.test/orders/create"})
	if wait := health.Cooling("s", "a", "https://shop.test/orders/create"); wait < 59*time.Minute {
		t.Fatalf("missing Retry-After must cool for the default hour, got %s", wait)
	}
	client.RateLimitCooldown = 6 * time.Hour
	client.Health = NewHealth()
	_, _ = client.Do(context.Background(), session, &fetch.Request{URL: "https://shop.test/orders/create"})
	if wait := client.Health.Cooling("s", "a", "https://shop.test/orders/create"); wait < 5*time.Hour {
		t.Fatalf("site-specific cooldown not applied, got %s", wait)
	}
}

func TestHealthPrunesExpiredKeys(t *testing.T) {
	health := NewHealth()
	now := time.Now()
	health.now = func() time.Time { return now }
	health.cool(coolKey{route: "a"}, time.Minute)
	health.cool(coolKey{route: "b"}, time.Hour)
	now = now.Add(2 * time.Minute)
	health.cool(coolKey{route: "c"}, time.Minute)
	if len(health.until) != 2 {
		t.Fatalf("expired keys must be dropped, got %v", health.until)
	}
	if health.Cooling("s", "b", "https://x/") <= 0 || health.Cooling("s", "a", "https://x/") != 0 {
		t.Fatal("unexpected cooling state")
	}
}

type stubBrowser struct {
	proxies []string
	reqs    []*fetch.Request
}

func (b *stubBrowser) Do(_ context.Context, session *fetch.Session, req *fetch.Request, proxyURL string) (*fetch.Response, error) {
	b.proxies = append(b.proxies, proxyURL)
	b.reqs = append(b.reqs, req)
	session.SetCookies([]*http.Cookie{{Name: "cf_clearance", Value: "ok"}})
	return &fetch.Response{StatusCode: 200, Body: []byte("browser")}, nil
}

func TestBrowserSolvesChallengeOnSameRoute(t *testing.T) {
	route := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		if req.JSON != nil {
			return &fetch.Response{StatusCode: 200, Body: []byte("http")}, nil
		}
		return &fetch.Response{StatusCode: 403}, &fetch.ChallengeError{Kind: "cloudflare", URL: req.URL}
	}}
	browser := &stubBrowser{}
	client := &Client{SiteID: "s", Routes: []Route{{ID: "p", Client: route, Proxy: "socks5://127.0.0.1:1080"}}, Health: NewHealth(), Browser: browser}
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	resp, err := client.Do(context.Background(), session, &fetch.Request{URL: "https://shop.test/store"})
	if err != nil || string(resp.Body) != "browser" || browser.proxies[0] != "socks5://127.0.0.1:1080" {
		t.Fatalf("plain GET must be served by the browser through the route proxy: %v %v", err, browser.proxies)
	}
	// JSON 请求浏览器发不了：浏览器只过质询，再用原客户端重发。
	route.result = func(req *fetch.Request) (*fetch.Response, error) {
		if session.Cookie("cf_clearance") == "ok" {
			return &fetch.Response{StatusCode: 200, Body: []byte("http")}, nil
		}
		return &fetch.Response{StatusCode: 403}, &fetch.ChallengeError{Kind: "cloudflare", URL: req.URL}
	}
	session, _ = fetch.NewSession("https://shop.test", nil, "")
	resp, err = client.Do(context.Background(), session, &fetch.Request{Method: "POST", URL: "https://shop.test/api", JSON: []byte(`{}`)})
	if err != nil || string(resp.Body) != "http" || browser.reqs[1].Method != "GET" || browser.reqs[1].JSON != nil {
		t.Fatalf("json request must be resent by the route client after clearance: %v %+v", err, browser.reqs[1])
	}
}

func TestRegistryApplyEvictsClientsAndResetsCooling(t *testing.T) {
	health := NewHealth()
	registry := NewRegistry(&stubClient{}, time.Second, health)
	registry.Apply(Settings{Proxies: []Proxy{{ID: "p", URL: "http://127.0.0.1:1", Enabled: true}, {ID: "q", URL: "http://127.0.0.1:2", Enabled: true}}})
	_, _ = registry.Route("p")
	_, _ = registry.Route("q")
	health.cool(coolKey{route: "p"}, time.Hour)
	health.cool(coolKey{route: "q"}, time.Hour)
	registry.Apply(Settings{Proxies: []Proxy{{ID: "p", URL: "http://127.0.0.1:3", Enabled: true}, {ID: "q", URL: "http://127.0.0.1:2", Enabled: true}}})
	if len(registry.clients) != 1 {
		t.Fatalf("clients for unregistered urls must be dropped, got %d", len(registry.clients))
	}
	if health.Cooling("s", "p", "https://x/") != 0 {
		t.Fatal("a proxy whose url changed is a new egress and must not stay cooling")
	}
	if health.Cooling("s", "q", "https://x/") <= 0 {
		t.Fatal("unchanged proxy must keep its cooldown")
	}
}

func TestRegistryRoutes(t *testing.T) {
	direct := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return ok() }}
	registry := NewRegistry(direct, time.Second, NewHealth())
	registry.Apply(Settings{Proxies: []Proxy{
		{ID: "dmit", Name: "dmit LA", URL: "socks5://127.0.0.1:10820", Enabled: true},
		{ID: "off", URL: "http://127.0.0.1:1", Enabled: false},
	}})
	ids := func(routes []Route) (out []string) {
		for _, route := range routes {
			out = append(out, route.ID)
		}
		return
	}
	routes, err := registry.Routes("s", nil)
	if err != nil || len(routes) != 1 || routes[0].ID != Direct {
		t.Fatalf("no preference and no default means direct: %v %v", ids(routes), err)
	}
	routes, _ = registry.Routes("s", []string{"dmit", "off", Direct, "dmit"})
	if got := ids(routes); len(got) != 2 || got[0] != Direct || got[1] != "dmit" {
		t.Fatalf("explicit chain must put direct first, drop disabled and duplicates: %v", got)
	}
	if _, err := registry.Routes("s", []string{"off", "missing"}); !errors.Is(err, ErrNoEgress) {
		t.Fatalf("explicit chain with nothing usable must fail rather than leak to direct: %v", err)
	}
	registry.Apply(Settings{Proxies: []Proxy{{ID: "dmit", URL: "socks5://127.0.0.1:10820", Enabled: true}}, Default: []string{"dmit", Direct}})
	routes, _ = registry.Routes("s", nil)
	if got := ids(routes); len(got) != 2 || got[1] != "dmit" {
		t.Fatalf("default chain must apply to sites without their own: %v", got)
	}
	a, _ := registry.Routes("x", []string{"dmit"})
	b, _ := registry.Routes("y", []string{"dmit"})
	if a[0].Client != b[0].Client {
		t.Fatal("proxy clients must be shared per URL")
	}
}

func TestStaleClearanceDroppedBeforeBrowser(t *testing.T) {
	session, _ := fetch.NewSession("https://www.shop.test", nil, "")
	// 粘贴导入的主机 Cookie 与服务端下发的父域 Cookie 都要删掉。
	session.SetCookies([]*http.Cookie{{Name: "cf_clearance", Value: "stale"}, {Name: "sid", Value: "1"}})
	shop, _ := url.Parse("https://www.shop.test/")
	session.Jar().SetCookies(shop, []*http.Cookie{{Name: "cf_clearance", Value: "stale2", Domain: ".shop.test", Path: "/"}})
	route := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		if session.Cookie("cf_clearance") != "" {
			return &fetch.Response{StatusCode: 403}, &fetch.ChallengeError{Kind: "cloudflare", URL: req.URL}
		}
		return &fetch.Response{StatusCode: 200, Body: []byte("http")}, nil
	}}
	browser := &stubBrowser{}
	client := &Client{SiteID: "s", Routes: []Route{{ID: "p", Client: route}}, Health: NewHealth(), Browser: browser}
	resp, err := client.Do(context.Background(), session, &fetch.Request{URL: "https://www.shop.test/store"})
	if err != nil || string(resp.Body) != "http" || len(browser.reqs) != 0 || route.calls != 2 {
		t.Fatalf("stale clearance must be dropped and the request retried without the browser: %v calls=%d browser=%d", err, route.calls, len(browser.reqs))
	}
	if session.Cookie("sid") != "1" {
		t.Fatal("other cookies must be kept")
	}
	// 没有 cf_clearance 时照常交给浏览器，不额外重试。
	route.calls = 0
	route.result = func(req *fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 403}, &fetch.ChallengeError{Kind: "cloudflare", URL: req.URL}
	}
	if _, err := client.Do(context.Background(), session, &fetch.Request{URL: "https://www.shop.test/store"}); err != nil || route.calls != 1 || len(browser.reqs) != 1 {
		t.Fatalf("challenge without clearance goes straight to the browser: %v calls=%d", err, route.calls)
	}
}

// ProxyFor 报告接下来会用的出口代理：第一个未冷却的出口，直连为空串。
func TestProxyForSkipsCoolingRoutes(t *testing.T) {
	health := NewHealth()
	client := &Client{SiteID: "s", Health: health, Routes: []Route{{ID: "p1", Proxy: "socks5://127.0.0.1:10808"}, {ID: Direct}}}
	if got, err := client.ProxyFor("https://shop.example/login"); err != nil || got != "socks5://127.0.0.1:10808" {
		t.Fatalf("first route proxy expected, got %q %v", got, err)
	}
	health.cool(coolKey{route: "p1"}, time.Minute)
	if got, err := client.ProxyFor("https://shop.example/login"); err != nil || got != "" {
		t.Fatalf("cooling proxy must be skipped (direct next), got %q %v", got, err)
	}
}

// 只配了代理又都在冷却时必须报错：返回空串会让求解服务改走直连。
func TestProxyForWithoutUsableRouteFails(t *testing.T) {
	health := NewHealth()
	client := &Client{SiteID: "s", Health: health, Routes: []Route{{ID: "p1", Proxy: "socks5://127.0.0.1:10808"}}}
	health.cool(coolKey{route: "p1"}, time.Minute)
	got, err := client.ProxyFor("https://shop.example/login")
	var rateLimit *fetch.RateLimitError
	if got != "" || !errors.As(err, &rateLimit) || rateLimit.RetryAfter <= 0 {
		t.Fatalf("want a cooling error, got %q %v", got, err)
	}
	client.Routes = nil
	if _, err := client.ProxyFor("https://shop.example/login"); !errors.Is(err, ErrNoEgress) {
		t.Fatalf("want ErrNoEgress, got %v", err)
	}
}

func TestChromeClientPreferredAndRecoversFromCFBlock(t *testing.T) {
	session, _ := fetch.NewSession("https://www.shop.test", []*http.Cookie{{Name: "cf_clearance", Value: "good"}}, "")
	stdRoute := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		return nil, errors.New("std client should not be called when Browser and Chrome are set")
	}}
	chromeRoute := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		if session.Cookie("cf_clearance") == "good" {
			return &fetch.Response{StatusCode: 200, Body: []byte("chrome-ok")}, nil
		}
		if session.Cookie("cf_clearance") == "stale" {
			return &fetch.Response{StatusCode: 403, Body: []byte("<title>Attention Required! | Cloudflare</title>")}, nil
		}
		return &fetch.Response{StatusCode: 403}, &fetch.ChallengeError{Kind: "cloudflare", URL: req.URL}
	}}
	browser := &stubBrowser{}
	client := &Client{
		SiteID:  "s",
		Routes:  []Route{{ID: Direct, Client: stdRoute, Chrome: chromeRoute}},
		Health:  NewHealth(),
		Browser: browser,
	}

	// 1) 有效 cf_clearance：走 Chrome 客户端直接返回，不触发 Browser。
	resp, err := client.Do(context.Background(), session, &fetch.Request{URL: "https://www.shop.test/cart.php"})
	if err != nil || string(resp.Body) != "chrome-ok" || stdRoute.calls != 0 || chromeRoute.calls != 1 || len(browser.reqs) != 0 {
		t.Fatalf("expected Chrome client direct hit: err=%v body=%q std=%d chrome=%d browser=%d", err, resp.Body, stdRoute.calls, chromeRoute.calls, len(browser.reqs))
	}

	// 2) 失效 cf_clearance 触发 403 Attention Required：自动丢弃旧 Cookie，重试转 Challenge 后交 Browser 重过。
	session.SetCookies([]*http.Cookie{{Name: "cf_clearance", Value: "stale"}})
	chromeRoute.calls = 0
	resp, err = client.Do(context.Background(), session, &fetch.Request{URL: "https://www.shop.test/cart.php"})
	if err != nil || string(resp.Body) != "browser" || chromeRoute.calls != 2 || len(browser.reqs) != 1 {
		t.Fatalf("expected CF block recovery via browser: err=%v body=%q chrome=%d browser=%d", err, resp.Body, chromeRoute.calls, len(browser.reqs))
	}
	if session.Cookie("cf_clearance") != "ok" {
		t.Fatalf("expected refreshed cf_clearance from browser, got %q", session.Cookie("cf_clearance"))
	}
}

func TestRateLimitedRoutes(t *testing.T) {
	h := NewHealth()
	now := time.Date(2026, 12, 14, 5, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	h.cool(limitKey("vmiss", "dmit", "https://app.vmiss.com/store/a"), time.Hour)
	h.cool(limitKey("vmiss", "dmit", "https://app.vmiss.com/cart.php"), time.Hour)
	h.cool(limitKey("vmiss", "direct", "https://app.vmiss.com/store/a"), time.Minute)
	h.cool(limitKey("other", "zouter", "https://x.example/"), time.Hour)
	h.cool(coolKey{route: "kddi"}, time.Hour) // connection cooldown is not a rate limit
	if got := h.RateLimitedRoutes("vmiss"); got != 2 {
		t.Fatalf("got %d routes, want 2", got)
	}
	now = now.Add(2 * time.Minute)
	if got := h.RateLimitedRoutes("vmiss"); got != 1 {
		t.Fatalf("after direct expired: got %d, want 1", got)
	}
	var nilHealth *Health
	if nilHealth.RateLimitedRoutes("vmiss") != 0 {
		t.Fatal("nil health should report 0")
	}
}

func TestFallbackOnBlocked(t *testing.T) {
	c := &Client{SiteID: "netcup", Health: NewHealth()}
	req := &fetch.Request{Method: http.MethodGet, URL: "https://www.netcup.com/en/server/vps"}
	reason, ok := c.fallbackReason(context.Background(), req, Route{ID: "direct"}, nil, &fetch.BlockedError{Kind: "anubis", URL: req.URL})
	if !ok || reason != "blocked by anubis" {
		t.Fatalf("got %q %v, want fallback", reason, ok)
	}
	if c.Health.Cooling("netcup", "direct", req.URL) <= 0 {
		t.Fatal("blocked route should be cooling")
	}
	if c.Health.RateLimitedRoutes("netcup") != 1 {
		t.Fatal("blocked route should count for throttling")
	}
}

// GET 拿到空白文档（源站按 IP 丢弃，LowEndRack）换出口并冷却；POST 的空文档可能是正常结果，不换。
func TestFallbackOnEmptyPage(t *testing.T) {
	c := &Client{SiteID: "lowendrack", Health: NewHealth()}
	empty := &fetch.Response{StatusCode: http.StatusOK, Body: []byte("<html><head></head><body></body></html>")}
	get := &fetch.Request{Method: http.MethodGet, URL: "https://lowendrack.com/order/main/index/order"}
	if reason, ok := c.fallbackReason(context.Background(), get, Route{ID: "direct"}, empty, nil); !ok || reason != "blocked by empty page" {
		t.Fatalf("GET: got %q %v, want fallback", reason, ok)
	}
	if c.Health.Cooling("lowendrack", "direct", get.URL) <= 0 {
		t.Fatal("empty-page route should be cooling")
	}
	post := &fetch.Request{Method: http.MethodPost, URL: "https://example.com/cart.php?a=confproduct"}
	if reason, ok := c.fallbackReason(context.Background(), post, Route{ID: "direct"}, empty, nil); ok {
		t.Fatalf("POST: got fallback %q", reason)
	}
}

func TestDirectModeAutoSolvesCFReplaysWithChromeAndSharesClearance(t *testing.T) {
	clearances := NewClearanceCache()
	var stdCalls, chromeCalls atomic.Int32
	stdRoute := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		stdCalls.Add(1)
		return &fetch.Response{StatusCode: 403}, &fetch.ChallengeError{Kind: "cloudflare", URL: req.URL}
	}}
	chromeRoute := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		chromeCalls.Add(1)
		return &fetch.Response{StatusCode: 200, Body: []byte(`{"status":200}`)}, nil
	}}
	browser := &stubBrowser{}
	client := &Client{
		SiteID:       "shandun",
		Routes:       []Route{{ID: Direct, Client: stdRoute, Chrome: chromeRoute}},
		Health:       NewHealth(),
		Clearances:   clearances,
		Browser:      browser,
		PreferChrome: false, // direct 模式未显式开启 flaresolverr
	}

	// 1) 匿名会话请求带自定义头的 JSON 接口遇 CF 质询：自动过盾，并用 Chrome 客户端重放拿到原始 JSON。
	anonSession, _ := fetch.NewSession("https://www.shandun.net", nil, "")
	apiReq := &fetch.Request{
		Method: http.MethodGet,
		URL:    "https://www.shandun.net/console/v1/product?page=1&limit=100",
		Header: http.Header{"Accept": {"application/json"}},
	}
	resp, err := client.Do(context.Background(), anonSession, apiReq)
	if err != nil || string(resp.Body) != `{"status":200}` {
		t.Fatalf("expected automatic CF solve + Chrome replay: err=%v body=%q", err, resp.Body)
	}
	if stdCalls.Load() != 1 || chromeCalls.Load() != 1 || len(browser.reqs) != 1 {
		t.Fatalf("unexpected call counts: std=%d chrome=%d browser=%d", stdCalls.Load(), chromeCalls.Load(), len(browser.reqs))
	}

	// 2) 另一个账号会话访问同域名：直接命中 ClearanceCache 复用 cf_clearance 并走 Chrome 客户端，零次浏览器调用。
	acctSession, _ := fetch.NewSession("https://www.shandun.net", []*http.Cookie{{Name: "idcsmart_jwt", Value: "tok"}}, "")
	resp, err = client.Do(context.Background(), acctSession, apiReq)
	if err != nil || string(resp.Body) != `{"status":200}` {
		t.Fatalf("expected cached clearance reuse for second session: err=%v", err)
	}
	if stdCalls.Load() != 1 || chromeCalls.Load() != 2 || len(browser.reqs) != 1 {
		t.Fatalf("second session must reuse cache without calling browser: std=%d chrome=%d browser=%d", stdCalls.Load(), chromeCalls.Load(), len(browser.reqs))
	}
	if acctSession.Cookie("cf_clearance") != "ok" || acctSession.Cookie("idcsmart_jwt") != "tok" {
		t.Fatalf("clearance must be injected while preserving account cookies: cf=%q jwt=%q", acctSession.Cookie("cf_clearance"), acctSession.Cookie("idcsmart_jwt"))
	}
}

type blockingBrowser struct {
	calls atomic.Int32
	gate  chan struct{}
}

func (b *blockingBrowser) Do(_ context.Context, session *fetch.Session, req *fetch.Request, _ string) (*fetch.Response, error) {
	b.calls.Add(1)
	<-b.gate
	session.SetUserAgent("Mozilla/5.0 Chrome/152.0.0.0")
	session.SetCookies([]*http.Cookie{{Name: "cf_clearance", Value: "shared-cc", Expires: time.Now().Add(time.Hour)}})
	return &fetch.Response{StatusCode: 200, Body: []byte("ok")}, nil
}

func TestClearanceSingleflightDeduplicatesConcurrentSolves(t *testing.T) {
	clearances := NewClearanceCache()
	browser := &blockingBrowser{gate: make(chan struct{})}
	stdRoute := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 403}, &fetch.ChallengeError{Kind: "cloudflare", URL: req.URL}
	}}
	chromeRoute := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 200, Body: []byte("chrome-json")}, nil
	}}
	client := &Client{
		SiteID:     "shandun",
		Routes:     []Route{{ID: Direct, Client: stdRoute, Chrome: chromeRoute}},
		Health:     NewHealth(),
		Clearances: clearances,
		Browser:    browser,
	}

	const n = 5
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			s, _ := fetch.NewSession("https://www.shandun.net", nil, "")
			req := &fetch.Request{URL: "https://www.shandun.net/console/v1/product", Header: http.Header{"Accept": {"application/json"}}}
			resp, err := client.Do(context.Background(), s, req)
			if err == nil && string(resp.Body) != "chrome-json" {
				err = errors.New("unexpected body: " + string(resp.Body))
			}
			errs[idx] = err
		}(i)
	}
	// 等第一个协程进入浏览器后再放行。
	for browser.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(15 * time.Millisecond)
	close(browser.gate)
	wg.Wait()

	if browser.calls.Load() != 1 {
		t.Fatalf("expected singleflight to invoke browser once, got %d", browser.calls.Load())
	}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d failed: %v", i, err)
		}
	}
}

type preWrapBrowser struct{}

func (preWrapBrowser) Do(_ context.Context, session *fetch.Session, _ *fetch.Request, _ string) (*fetch.Response, error) {
	session.SetCookies([]*http.Cookie{{Name: "cf_clearance", Value: "cc"}})
	return &fetch.Response{
		StatusCode: 200,
		Body:       []byte(`<html><head><meta charset="utf-8"></head><body><pre>{"status":200,"msg":"a&amp;b"}</pre></body></html>`),
	}, nil
}

func TestChromePreWrappedJSONReplaysAndUnwrapsFallback(t *testing.T) {
	// 1) 有可用 Chrome 客户端时，重放拿到原始裸 JSON。
	session, _ := fetch.NewSession("https://api.test", nil, "")
	stdRoute := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 403}, &fetch.ChallengeError{Kind: "cloudflare", URL: req.URL}
	}}
	chromeRoute := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 200, Body: []byte(`{"status":200,"source":"chrome"}`)}, nil
	}}
	client := &Client{
		SiteID:  "api",
		Routes:  []Route{{ID: Direct, Client: stdRoute, Chrome: chromeRoute}},
		Health:  NewHealth(),
		Browser: preWrapBrowser{},
	}
	resp, err := client.Do(context.Background(), session, &fetch.Request{URL: "https://api.test/v1/list"})
	if err != nil || string(resp.Body) != `{"status":200,"source":"chrome"}` {
		t.Fatalf("expected Chrome replay for <pre>-wrapped JSON: err=%v body=%q", err, resp.Body)
	}

	// 2) 重放也失败时，自动剥离 <pre> 壳并反转义 HTML 实体。
	session2, _ := fetch.NewSession("https://api.test", nil, "")
	client2 := &Client{
		SiteID:  "api",
		Routes:  []Route{{ID: Direct, Client: stdRoute}},
		Health:  NewHealth(),
		Browser: preWrapBrowser{},
	}
	resp, err = client2.Do(context.Background(), session2, &fetch.Request{URL: "https://api.test/v1/list"})
	if err != nil || string(resp.Body) != `{"status":200,"msg":"a&b"}` {
		t.Fatalf("expected <pre> unwrap fallback: err=%v body=%q", err, resp.Body)
	}
}

func TestCloudflareBlockFallsBackToNextRoute(t *testing.T) {
	health := NewHealth()
	blocked := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 403, Body: []byte("<title>Attention Required! | Cloudflare</title>")}, nil
	}}
	clean := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 200, Body: []byte("clean-ok")}, nil
	}}
	client := &Client{
		SiteID: "s",
		Routes: []Route{{ID: "r1", Client: blocked}, {ID: "r2", Client: clean}},
		Health: health,
	}
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	resp, err := client.Do(context.Background(), session, &fetch.Request{Method: http.MethodGet, URL: "https://shop.test/store"})
	if err != nil || string(resp.Body) != "clean-ok" || blocked.calls != 1 || clean.calls != 1 {
		t.Fatalf("CF block must fall back to clean route: err=%v body=%q r1=%d r2=%d", err, resp.Body, blocked.calls, clean.calls)
	}
	if wait := health.Cooling("s", "r1", "https://shop.test/other"); wait <= 0 {
		t.Fatalf("blocked route should be cooled for the host, got %s", wait)
	}
}

func TestSingleRouteRetriesTransientTimeout(t *testing.T) {
	timeoutErr := &url.Error{Op: "Get", URL: "https://shop.test/store", Err: context.DeadlineExceeded}
	var calls int
	only := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) {
		calls++
		if calls == 1 {
			return nil, timeoutErr
		}
		return &fetch.Response{StatusCode: 200, Body: []byte("retry-ok")}, nil
	}}
	client := &Client{SiteID: "s", Routes: []Route{{ID: Direct, Client: only}}, Health: NewHealth(), RetryDelay: time.Millisecond}
	session, _ := fetch.NewSession("https://shop.test", nil, "")

	resp, err := client.Do(context.Background(), session, &fetch.Request{Method: http.MethodGet, URL: "https://shop.test/store"})
	if err != nil || string(resp.Body) != "retry-ok" || calls != 2 {
		t.Fatalf("single route GET timeout should retry once: err=%v body=%q calls=%d", err, resp.Body, calls)
	}

	// POST 超时不原地重试，避免重复下单。
	postCalls := 0
	onlyPost := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) {
		postCalls++
		return nil, timeoutErr
	}}
	postClient := &Client{SiteID: "s", Routes: []Route{{ID: Direct, Client: onlyPost}}, Health: NewHealth(), RetryDelay: time.Millisecond}
	if _, err := postClient.Do(context.Background(), session, &fetch.Request{Method: http.MethodPost, URL: "https://shop.test/order", JSON: []byte(`{}`)}); err == nil || postCalls != 1 {
		t.Fatalf("POST timeout must not retry: err=%v calls=%d", err, postCalls)
	}
}

func TestTransientGatewayFallbackAndRetry(t *testing.T) {
	session, _ := fetch.NewSession("https://shop.test", nil, "")

	// 多出口遇到 Cloudflare 522 自动回退到下一条出口。
	gw522 := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 522, Body: []byte("origin timed out")}, nil
	}}
	backup := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 200, Body: []byte("backup-ok")}, nil
	}}
	multi := &Client{SiteID: "s", Routes: []Route{{ID: "r1", Client: gw522}, {ID: "r2", Client: backup}}, Health: NewHealth(), RetryDelay: time.Millisecond}
	resp, err := multi.Do(context.Background(), session, &fetch.Request{Method: http.MethodGet, URL: "https://shop.test/store"})
	if err != nil || resp.StatusCode != 200 || string(resp.Body) != "backup-ok" || gw522.calls != 1 || backup.calls != 1 {
		t.Fatalf("522 should fall back to next route: err=%v resp=%+v r1=%d r2=%d", err, resp, gw522.calls, backup.calls)
	}

	// 单出口遇到 520 原地重试一次。
	var singleCalls int
	flaky := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) {
		singleCalls++
		if singleCalls == 1 {
			return &fetch.Response{StatusCode: 520, Body: []byte("web server error")}, nil
		}
		return &fetch.Response{StatusCode: 200, Body: []byte("recovered")}, nil
	}}
	single := &Client{SiteID: "s", Routes: []Route{{ID: Direct, Client: flaky}}, Health: NewHealth(), RetryDelay: time.Millisecond}
	resp, err = single.Do(context.Background(), session, &fetch.Request{Method: http.MethodGet, URL: "https://shop.test/store"})
	if err != nil || resp.StatusCode != 200 || string(resp.Body) != "recovered" || singleCalls != 2 {
		t.Fatalf("single route 520 should retry once: err=%v resp=%+v calls=%d", err, resp, singleCalls)
	}
}

func TestClientNoFallbackStopsAtFirstRoute(t *testing.T) {
	r1 := &stubClient{result: func(_ *fetch.Request) (*fetch.Response, error) {
		return nil, errors.New("EOF")
	}}
	r2 := &stubClient{result: func(_ *fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 200}, nil
	}}
	health := NewHealth()
	client := &Client{
		SiteID: "usvps24",
		Routes: []Route{
			{ID: "p1", Client: r1, Proxy: "http://127.0.0.1:1081"},
			{ID: "p2", Client: r2, Proxy: "http://127.0.0.1:1082"},
		},
		Health: health,
	}
	_, err := client.Do(context.Background(), nil, &fetch.Request{
		Method:     http.MethodGet,
		URL:        "https://cashier.example.cn/sdkServer/prepay",
		NoFallback: true,
	})
	if err == nil || r1.calls != 1 || r2.calls != 0 {
		t.Fatalf("NoFallback must fail immediately on first route without touching r2: err=%v r1=%d r2=%d", err, r1.calls, r2.calls)
	}
	if wait := health.Cooling("usvps24", "p1", "https://cashier.example.cn/sdkServer/prepay"); wait != 0 {
		t.Fatalf("NoFallback probe must not cool route p1, got %v", wait)
	}
}

// 第三方收银台的 429 照常换出口，但不能冷却出口、拖慢站点轮询。
func TestThirdPartyFailureDoesNotCoolRoutes(t *testing.T) {
	limited := &stubClient{result: func(_ *fetch.Request) (*fetch.Response, error) {
		return nil, &fetch.RateLimitError{}
	}}
	ok := &stubClient{result: func(_ *fetch.Request) (*fetch.Response, error) {
		return &fetch.Response{StatusCode: 200, Body: []byte("ok")}, nil
	}}
	health := NewHealth()
	client := &Client{SiteID: "shop", Health: health, Routes: []Route{{ID: "p1", Client: limited}, {ID: "p2", Client: ok}}}
	resp, err := client.Do(context.Background(), nil, &fetch.Request{Method: http.MethodGet, URL: "https://cashier.example/pay", ThirdParty: true})
	if err != nil || resp.StatusCode != 200 || ok.calls != 1 {
		t.Fatalf("must fall back to p2: %v %+v", err, resp)
	}
	if n := health.RateLimitedRoutes("shop"); n != 0 {
		t.Fatalf("site must not be throttled, got %d limited routes", n)
	}
}

// 组 ID 在优先级里按顺序展开成组内出口，组外的出口照常排在前后。
func TestRegistryExpandsGroups(t *testing.T) {
	r := NewRegistry(&stubClient{}, time.Second, NewHealth())
	r.Apply(Settings{
		Proxies: []Proxy{
			{ID: "a", URL: "socks5://127.0.0.1:1", Enabled: true},
			{ID: "n1", URL: "socks5://127.0.0.1:2", Enabled: true},
			{ID: "n2", URL: "socks5://127.0.0.1:3", Enabled: false},
			{ID: "n3", URL: "socks5://127.0.0.1:4", Enabled: true},
		},
		Groups: map[string][]string{"sub-x": {"n1", "n2", "n3"}},
	})
	routes, err := r.Routes("s", []string{"sub-x", "a", Direct})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, route := range routes {
		ids = append(ids, route.ID)
	}
	if strings.Join(ids, ",") != "direct,n1,n3,a" {
		t.Fatalf("got %v", ids)
	}
	if route, err := r.Route("sub-x"); err != nil || route.ID != "n1" {
		t.Fatalf("group route: %v %v", route.ID, err)
	}
}

// Anubis 工作量证明页：同一出口上算出答案、提交后重发原请求，不换出口也不冷却。
func TestAnubisChallengeSolvedOnSameRoute(t *testing.T) {
	wall, err := os.ReadFile("../../testdata/netcup/anubis_403.html")
	if err != nil {
		t.Fatal(err)
	}
	const page = "https://www.netcup.com/en/server/vps"
	passed := false
	primary := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		if strings.Contains(req.URL, "/.within.website/x/cmd/anubis/api/pass-challenge?") {
			passed = true
			return ok()
		}
		if !passed {
			resp := &fetch.Response{StatusCode: http.StatusForbidden, Body: wall, URL: req.URL}
			return resp, fetch.Classify(resp)
		}
		return ok()
	}}
	backup := &stubClient{result: func(*fetch.Request) (*fetch.Response, error) { return ok() }}
	client := newClient(Route{ID: "a", Client: primary}, Route{ID: "b", Client: backup})
	session, _ := fetch.NewSession("https://www.netcup.com", nil, "")

	resp, err := client.Do(context.Background(), session, &fetch.Request{Method: http.MethodGet, URL: page})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("challenge should be solved in place: resp=%v err=%v", resp, err)
	}
	if primary.calls != 3 || backup.calls != 0 {
		t.Fatalf("want page + pass + page on the primary route only: a=%d b=%d", primary.calls, backup.calls)
	}
	if client.Health.Cooling("s", "a", page) > 0 {
		t.Fatal("a solved challenge must not cool the route")
	}
}

func TestPollRoutesSkipExcludedExits(t *testing.T) {
	registry := NewRegistry(nil, time.Second, nil)
	registry.Apply(Settings{
		Proxies: []Proxy{
			{ID: "dmit", URL: "socks5://127.0.0.1:1", Enabled: true},
			{ID: "cox-lv", URL: "socks5://127.0.0.1:2", Enabled: true},
			{ID: "zouter", URL: "socks5://127.0.0.1:3", Enabled: true},
		},
		Default:     []string{"dmit", Direct},
		PollExclude: []string{"dmit", "relayed"},
		Groups:      map[string][]string{"relayed": {"cox-lv"}},
	})
	joinIDs := func(routes []Route) string {
		out := []string{}
		for _, route := range routes {
			out = append(out, route.ID)
		}
		return strings.Join(out, ",")
	}
	cases := []struct {
		preferred []string
		want      string
	}{
		{[]string{"dmit", "zouter"}, "zouter"},
		{[]string{"cox-lv", "dmit"}, ""}, // site's own exits all excluded -> error, never a silent switch
		{nil, Direct},
		{[]string{"zouter", Direct}, Direct + ",zouter"},
	}
	for _, c := range cases {
		routes, err := registry.PollRoutes("s", c.preferred)
		if c.want == "" {
			if !errors.Is(err, ErrNoEgress) {
				t.Errorf("PollRoutes(%v) = %s, %v; want ErrNoEgress", c.preferred, joinIDs(routes), err)
			}
			continue
		}
		if err != nil || joinIDs(routes) != c.want {
			t.Errorf("PollRoutes(%v) = %s, %v; want %s", c.preferred, joinIDs(routes), err, c.want)
		}
	}
	// Non-poll requests (login, orders) still use the excluded exits.
	if routes, _ := registry.Routes("s", []string{"dmit", "zouter"}); joinIDs(routes) != "dmit,zouter" {
		t.Errorf("Routes must be unaffected: %s", joinIDs(routes))
	}
}

func TestRoutesOrderByLatency(t *testing.T) {
	health := NewHealth()
	now := time.Unix(1_800_000_000, 0)
	health.now = func() time.Time { return now }
	r := NewRegistry(nil, time.Second, health)
	r.Apply(Settings{Proxies: []Proxy{
		{ID: "a", URL: "socks5://127.0.0.1:1", Enabled: true},
		{ID: "b", URL: "socks5://127.0.0.1:2", Enabled: true},
		{ID: "c", URL: "socks5://127.0.0.1:3", Enabled: true},
		{ID: "d", URL: "socks5://127.0.0.1:4", Enabled: true},
	}})
	order := func(site string, chain ...string) string {
		routes, err := r.Routes(site, chain)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(routes))
		for _, route := range routes {
			ids = append(ids, route.ID)
		}
		return strings.Join(ids, ",")
	}
	if got := order("s", "a", "b", Direct, "c"); got != "direct,a,b,c" {
		t.Fatalf("no measurements: direct first, rest in configured order; got %s", got)
	}
	health.recordLatency("s", "c", 100*time.Millisecond)
	health.recordLatency("s", "b", 300*time.Millisecond)
	health.recordLatency("s", Direct, 900*time.Millisecond)
	health.recordLatency("other", "a", time.Millisecond)
	if got := order("s", "a", "b", Direct, "c", "d"); got != "direct,c,b,a,d" {
		t.Fatalf("measured exits by latency, unmeasured after in configured order; got %s", got)
	}
	// The average moves towards new samples: b drops below c.
	for range 5 {
		health.recordLatency("s", "b", 10*time.Millisecond)
	}
	if got := order("s", "c", "b"); got != "b,c" {
		t.Fatalf("got %s", got)
	}
	now = now.Add(latencyTTL)
	if got := order("s", "c", "b"); got != "c,b" {
		t.Fatalf("expired measurements fall back to configured order; got %s", got)
	}
}

// An exit that keeps failing on a site is rotated to the end: its cooldown doubles per consecutive failure, polls
// served by the backup while it cools are no longer degraded, and it stops slowing the scheduler. One success resets it.
func TestRepeatedFailuresRotateExit(t *testing.T) {
	health := NewHealth()
	now := time.Unix(1_800_000_000, 0)
	health.now = func() time.Time { return now }
	directOK := false
	direct := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) {
		if directOK {
			return ok()
		}
		return &fetch.Response{StatusCode: 403, Body: []byte("<title>Attention Required! | Cloudflare</title>")}, nil
	}}
	backup := &stubClient{result: func(req *fetch.Request) (*fetch.Response, error) { return ok() }}
	client := &Client{SiteID: "s", Routes: []Route{{ID: Direct, Client: direct}, {ID: "b", Client: backup}}, Health: health}
	session, _ := fetch.NewSession("https://shop.test", nil, "")
	poll := func() []string {
		ctx, report := fetch.WithReport(context.Background())
		if _, err := client.Do(ctx, session, &fetch.Request{Method: http.MethodGet, URL: "https://shop.test/store"}); err != nil {
			t.Fatal(err)
		}
		return report.Notes()
	}
	var waits []time.Duration
	for i := 1; i <= rotateAfter; i++ {
		poll()
		waits = append(waits, health.Cooling("s", Direct, "https://shop.test/store"))
		if i < rotateAfter {
			if notes := poll(); len(notes) == 0 {
				t.Fatalf("failure %d: backup while the preferred exit cools is still degraded", i)
			}
			if got := health.RateLimitedRoutes("s"); got != 1 {
				t.Fatalf("failure %d: cooling exit should throttle, got %d", i, got)
			}
		}
		now = now.Add(waits[i-1])
	}
	if waits[0] != challengeCooldown || waits[1] != 2*challengeCooldown || waits[2] != 4*challengeCooldown {
		t.Fatalf("cooldown should double per consecutive failure, got %v", waits)
	}
	now = now.Add(-waits[rotateAfter-1] + time.Second) // still cooling after the 3rd failure
	if !health.Rotated("s", Direct) {
		t.Fatal("direct should be rotated after repeated failures")
	}
	if notes := poll(); len(notes) != 0 {
		t.Fatalf("rotated exit cooling must not mark polls degraded: %v", notes)
	}
	if got := health.RateLimitedRoutes("s"); got != 0 {
		t.Fatalf("rotated exit must not throttle polling, got %d", got)
	}
	r := NewRegistry(nil, time.Second, health)
	r.Apply(Settings{Proxies: []Proxy{{ID: "b", URL: "socks5://127.0.0.1:1", Enabled: true}}})
	if routes, _ := r.Routes("s", []string{Direct, "b"}); routes[0].ID != "b" {
		t.Fatalf("rotated direct should go last, got %s first", routes[0].ID)
	}
	if backoff(challengeCooldown, 20) != maxBackoff || backoff(time.Hour, 1) != time.Hour {
		t.Fatal("backoff cap")
	}
	directOK = true
	health.succeed("s", Direct)
	if health.Rotated("s", Direct) {
		t.Fatal("success resets the streak")
	}
}
