package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/engine"
	_ "github.com/genguzzz/restockd/internal/provider/usvps24"
	_ "github.com/genguzzz/restockd/internal/provider/whmcs"
	"github.com/genguzzz/restockd/internal/store"
	"github.com/genguzzz/restockd/internal/updater"
)

type testServer struct {
	t      *testing.T
	http   *httptest.Server
	client *http.Client
	cookie *http.Cookie
	store  *store.Store
	api    *Server
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng, err := engine.New(engine.Options{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Stop)
	static := fstest.MapFS{"index.html": {Data: []byte("<html>spa</html>")}, "assets/app.js": {Data: []byte("console.log(1)")}}
	handler, err := New(ctx, Options{Engine: eng, Store: st, Password: "pw", Static: static})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &testServer{t: t, http: server, client: server.Client(), store: st, api: handler}
}

func (s *testServer) do(method, path, body string) (*http.Response, map[string]any, []any) {
	s.t.Helper()
	req, _ := http.NewRequest(method, s.http.URL+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.cookie != nil {
		req.AddCookie(s.cookie)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw json.RawMessage
	_ = json.NewDecoder(resp.Body).Decode(&raw)
	var object map[string]any
	var list []any
	if json.Unmarshal(raw, &object) != nil {
		_ = json.Unmarshal(raw, &list)
	}
	return resp, object, list
}

func (s *testServer) login() {
	resp, _, _ := s.do(http.MethodPost, "/api/login", `{"password":"pw"}`)
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("login status %d", resp.StatusCode)
	}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == sessionCookie {
			s.cookie = cookie
		}
	}
	if s.cookie == nil || !s.cookie.HttpOnly {
		s.t.Fatal("session cookie missing or not HttpOnly")
	}
}

func TestAuthRequired(t *testing.T) {
	server := newTestServer(t)
	if resp, _, _ := server.do(http.MethodGet, "/api/sites", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", resp.StatusCode)
	}
	if resp, body, _ := server.do(http.MethodPost, "/api/login", `{"password":"nope"}`); resp.StatusCode != http.StatusUnauthorized || body["error"] == nil {
		t.Fatalf("wrong password should be 401 with error, got %d %v", resp.StatusCode, body)
	}
	server.cookie = &http.Cookie{Name: sessionCookie, Value: "99999999999.deadbeef"}
	if resp, _, _ := server.do(http.MethodGet, "/api/me", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatal("forged cookie accepted")
	}
	server.cookie = nil
	server.login()
	if resp, body, _ := server.do(http.MethodGet, "/api/me", ""); resp.StatusCode != http.StatusOK || body["version"] != updater.Version {
		t.Fatalf("me failed: %d %v", resp.StatusCode, body)
	}
}

func TestLoginRateLimited(t *testing.T) {
	server := newTestServer(t)
	for i := 0; i < loginMaxFailures; i++ {
		server.do(http.MethodPost, "/api/login", `{"password":"bad"}`)
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/login", `{"password":"pw"}`); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("want 429 after repeated failures, got %d", resp.StatusCode)
	}
}

func TestSettingsMaskRoundTrip(t *testing.T) {
	server := newTestServer(t)
	server.login()
	_, saved, _ := server.do(http.MethodPut, "/api/settings", `{"telegram":{"enabled":true,"bot_token":"123:SECRET","chat_id":"42"},"email":{"password":"mailpw"},"solver":{"external_token":"ext"},"notify_events":["restock"]}`)
	telegram := saved["telegram"].(map[string]any)
	if telegram["bot_token"] != engine.SecretMask || telegram["chat_id"] != "42" {
		t.Fatalf("secret not masked: %v", telegram)
	}
	// 回传掩码不应覆盖原值
	server.do(http.MethodPut, "/api/settings", `{"telegram":{"enabled":true,"bot_token":"******","chat_id":"43"},"email":{"password":"******"},"solver":{"external_token":""},"notify_events":["order"]}`)
	_, current, _ := server.do(http.MethodGet, "/api/settings", "")
	if current["telegram"].(map[string]any)["bot_token"] != engine.SecretMask {
		t.Fatal("bot token lost after masked round trip")
	}
	if current["solver"].(map[string]any)["external_token"] != "" {
		t.Fatal("explicitly cleared secret should be empty")
	}
}

func TestAccountCookiesNeverReturned(t *testing.T) {
	server := newTestServer(t)
	server.login()
	resp, site, _ := server.do(http.MethodPost, "/api/sites", `{"kind":"usvps24","name":"u","base_url":"https://usvps24.com","config":{},"interval_sec":60,"fetch_mode":"direct","enabled":false}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create site %d %v", resp.StatusCode, site)
	}
	siteID := site["id"].(string)
	_, account, _ := server.do(http.MethodPost, "/api/accounts", `{"site_id":"`+siteID+`","label":"main","cookies_raw":"laravel_session=TOPSECRET; XSRF-TOKEN=x"}`)
	if names, _ := account["cookie_names"].([]any); len(names) != 2 {
		t.Fatalf("cookie names missing: %v", account)
	}
	resp2, _, list := server.do(http.MethodGet, "/api/accounts", "")
	raw, _ := json.Marshal(list)
	if resp2.StatusCode != http.StatusOK || strings.Contains(string(raw), "TOPSECRET") {
		t.Fatalf("cookie value leaked: %s", raw)
	}
	if resp, body, _ := server.do(http.MethodPost, "/api/accounts/"+account["id"].(string)+"/cookies", `{"raw":"   "}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty cookies should 400, got %d %v", resp.StatusCode, body)
	}
}

func TestAccountViewAndErrorMapping(t *testing.T) {
	server := newTestServer(t)
	server.login()
	_, site, _ := server.do(http.MethodPost, "/api/sites", `{"kind":"usvps24","name":"u","base_url":"https://usvps24.com","config":{},"enabled":false}`)
	siteID := site["id"].(string)
	_, account, _ := server.do(http.MethodPost, "/api/accounts", `{"site_id":"`+siteID+`","label":"main","username":"me","password":"pw"}`)
	if account["username"] != "me" || account["has_password"] != true || account["password"] != nil {
		t.Fatalf("credential view wrong: %v", account)
	}
	id := account["id"].(string)
	// password 回传掩码不修改。
	_, updated, _ := server.do(http.MethodPut, "/api/accounts/"+id, `{"site_id":"`+siteID+`","label":"renamed","password":"`+engine.SecretMask+`"}`)
	if updated["label"] != "renamed" || updated["has_password"] != true {
		t.Fatalf("masked password must be kept: %v", updated)
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/watches", `{"site_id":"`+siteID+`","product_id":"1","account_id":"`+id+`","enabled":true}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create watch %d", resp.StatusCode)
	}
	if resp, body, _ := server.do(http.MethodDelete, "/api/accounts/"+id, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("deleting a referenced account should 400, got %d %v", resp.StatusCode, body)
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/accounts/missing/check", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown account should 404, got %d", resp.StatusCode)
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/sites/"+siteID+"/poll", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("polling a disabled site should 400, got %d", resp.StatusCode)
	}
	if resp, _, _ := server.do(http.MethodPut, "/api/settings", `{"egress":{"proxies":[{"id":"direct","url":"http://x:1"}]}}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid proxy id should 400, got %d", resp.StatusCode)
	}
	if resp, body, _ := server.do(http.MethodPost, "/api/egress/nope/test", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown egress should 400, got %d %v", resp.StatusCode, body)
	}
}

func TestProductOrderStateAndDuplicateGuard(t *testing.T) {
	server := newTestServer(t)
	server.login()
	ctx := context.Background()
	_, site, _ := server.do(http.MethodPost, "/api/sites", `{"kind":"usvps24","name":"u","base_url":"https://usvps24.com","config":{},"enabled":false}`)
	siteID := site["id"].(string)
	_, account, _ := server.do(http.MethodPost, "/api/accounts", `{"site_id":"`+siteID+`","label":"main"}`)
	accountID := account["id"].(string)
	_ = server.store.ReplaceProducts(ctx, siteID, []domain.Product{{ID: "1", Name: "A"}, {ID: "2", Name: "B"}})
	placedAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond)
	_ = server.store.SaveOrder(ctx, domain.Order{ID: "o1", SiteID: siteID, ProductID: "1", AccountID: accountID, Status: domain.OrderPlaced, Result: domain.OrderResult{InvoiceID: "9", PayURL: "https://pay/9"}, CreatedAt: placedAt})

	_, _, products := server.do(http.MethodGet, "/api/sites/"+siteID+"/products", "")
	if len(products) != 2 {
		t.Fatalf("want 2 products, got %v", products)
	}
	first, second := products[0].(map[string]any), products[1].(map[string]any)
	last, _ := first["last_order"].(map[string]any)
	if last["status"] != "placed" || last["invoice_id"] != "9" || last["pay_url"] != "https://pay/9" || first["last_placed_at"] == nil {
		t.Fatalf("order state missing: %v", first)
	}
	if _, has := second["last_order"]; has || second["last_placed_at"] != nil {
		t.Fatalf("product without orders must omit state: %v", second)
	}

	resp, body, _ := server.do(http.MethodPost, "/api/sites/"+siteID+"/products/1/order", `{"account_id":"`+accountID+`","dry_run":false}`)
	existing, _ := body["order"].(map[string]any)
	if resp.StatusCode != http.StatusConflict || existing["id"] != "o1" || body["error"] == nil {
		t.Fatalf("duplicate order should 409 with existing order, got %d %v", resp.StatusCode, body)
	}
	if resp, body, _ := server.do(http.MethodPost, "/api/sites/"+siteID+"/products/1/order", `{"dry_run":true}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing account should 400, got %d %v", resp.StatusCode, body)
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/sites/"+siteID+"/products/nope/order", `{"account_id":"`+accountID+`"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown product should 404, got %d", resp.StatusCode)
	}
}

func TestHideProducts(t *testing.T) {
	server := newTestServer(t)
	server.login()
	ctx := context.Background()
	_, site, _ := server.do(http.MethodPost, "/api/sites", `{"kind":"usvps24","name":"u","base_url":"https://usvps24.com","config":{},"enabled":false}`)
	siteID := site["id"].(string)
	in := domain.Stock{Status: domain.StockIn}
	_ = server.store.ReplaceProducts(ctx, siteID, []domain.Product{{ID: "1", Name: "定制套餐", Stock: in}, {ID: "2", Name: "B", Stock: in}})
	resp, hidden, _ := server.do(http.MethodPost, "/api/sites/"+siteID+"/products/1/hide", "")
	if resp.StatusCode != http.StatusOK || hidden["product_count"] != 1.0 || hidden["in_stock_count"] != 1.0 || hidden["hidden_count"] != 1.0 {
		t.Fatalf("hide: %d %v", resp.StatusCode, hidden)
	}
	if ids, _ := hidden["hidden_products"].([]any); len(ids) != 1 || ids[0] != "1" {
		t.Fatalf("hidden_products: %v", hidden)
	}
	// 普通 PUT 站点不会清掉隐藏列表。
	server.do(http.MethodPut, "/api/sites/"+siteID, `{"kind":"usvps24","name":"renamed","base_url":"https://usvps24.com","config":{},"enabled":false}`)
	// 站点是停用的（测试里不真的去轮询）：按站点查询仍返回其商品。
	for _, path := range []string{"/api/products?site_id=" + siteID, "/api/sites/" + siteID + "/products"} {
		if _, _, list := server.do(http.MethodGet, path, ""); len(list) != 1 || list[0].(map[string]any)["id"] != "2" {
			t.Fatalf("%s must exclude hidden products: %v", path, list)
		}
	}
	_, _, all := server.do(http.MethodGet, "/api/products?include_hidden=1&site_id="+siteID, "")
	if len(all) != 2 || all[0].(map[string]any)["hidden"] != true || all[1].(map[string]any)["hidden"] != nil {
		t.Fatalf("include_hidden must list and flag hidden products: %v", all)
	}
	if prices, ok := all[0].(map[string]any)["prices"].([]any); !ok || len(prices) != 0 {
		t.Fatalf("nil prices must serialize as [], got %#v", all[0].(map[string]any)["prices"])
	}
	// 不按站点查询时，已停用站点的商品既不列出也不计入统计。
	if _, _, list := server.do(http.MethodGet, "/api/products", ""); len(list) != 0 {
		t.Fatalf("products of disabled sites must not be listed: %v", list)
	}
	if _, stats, _ := server.do(http.MethodGet, "/api/stats", ""); stats["products"] != 0.0 {
		t.Fatalf("stats must exclude disabled sites: %v", stats)
	}
	_, shown, _ := server.do(http.MethodPost, "/api/sites/"+siteID+"/products/1/unhide", "")
	if shown["product_count"] != 2.0 || shown["hidden_count"] != 0.0 || shown["hidden_products"] != nil {
		t.Fatalf("unhide: %v", shown)
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/sites/missing/products/1/hide", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown site should 404, got %d", resp.StatusCode)
	}
}

func TestSiteValidationAndProviders(t *testing.T) {
	server := newTestServer(t)
	server.login()
	if resp, _, _ := server.do(http.MethodPost, "/api/sites", `{"kind":"whmcs","name":"x","base_url":"https://x.test","config":{}}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing required groups should 400, got %d", resp.StatusCode)
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/sites", `{"kind":"nope","name":"x","base_url":"https://x.test"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatal("unknown kind accepted")
	}
	_, _, providers := server.do(http.MethodGet, "/api/providers", "")
	kinds := map[string]bool{}
	for _, item := range providers {
		meta := item.(map[string]any)
		kinds[meta["kind"].(string)] = true
		if meta["default_interval_sec"].(float64) <= 0 {
			t.Fatalf("default interval missing: %v", meta)
		}
	}
	if !kinds["whmcs"] || !kinds["usvps24"] {
		t.Fatalf("providers missing: %v", kinds)
	}
}

func TestSPAFallback(t *testing.T) {
	server := newTestServer(t)
	for _, path := range []string{"/", "/watches", "/settings"} {
		resp, err := server.client.Get(server.http.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64)
		n, _ := resp.Body.Read(buf)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(buf[:n]), "spa") {
			t.Fatalf("%s: status %d body %q", path, resp.StatusCode, buf[:n])
		}
	}
	resp, _ := server.client.Get(server.http.URL + "/assets/app.js")
	resp.Body.Close()
	if !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
		t.Fatal("assets should be immutable cached")
	}
	if resp, _, _ := server.do(http.MethodGet, "/api/nope", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown api should 404 not SPA, got %d", resp.StatusCode)
	}
}

// 关停时 SSE 连接立即收尾，不让 http.Server.Shutdown 等到超时。
func TestShutdownClosesStreams(t *testing.T) {
	s := newTestServer(t)
	s.login()
	req, _ := http.NewRequest(http.MethodGet, s.http.URL+"/api/stream", nil)
	req.AddCookie(s.cookie)
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != ": connected\n" {
		t.Fatalf("stream not open: %q %v", line, err)
	}
	s.http.Config.RegisterOnShutdown(s.api.CloseStreams)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	if err := s.http.Config.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown blocked by the open stream: %v after %s", err, time.Since(started))
	}
}

func TestQueryStockWindows(t *testing.T) {
	server := newTestServer(t)
	server.login()
	ctx := context.Background()
	product := domain.Product{ID: "p1", SiteID: "s1", Name: "Tokyo Pro", Region: "日本 东京", Stock: domain.Stock{Status: domain.StockIn}}
	if err := server.store.UpsertProduct(ctx, "s1", product); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-2 * time.Hour)
	if _, err := server.store.TrackStock(ctx, "s1", []domain.Product{product}, map[string]bool{"p1": true}, t0); err != nil {
		t.Fatal(err)
	}
	// 已下架商品（products 表里没有）也要返回在售期。
	gone := domain.Product{ID: "gone", Stock: domain.Stock{Status: domain.StockIn}}
	if _, err := server.store.TrackStock(ctx, "s2", []domain.Product{gone}, map[string]bool{"gone": true}, t0); err != nil {
		t.Fatal(err)
	}
	resp, body, _ := server.do(http.MethodGet, "/api/stock-windows?since="+strconv.FormatInt(t0.Add(-time.Hour).UnixMilli(), 10), "")
	if resp.StatusCode != http.StatusOK || len(body["windows"].([]any)) != 2 || body["truncated"] != false {
		t.Fatalf("query: %d %v", resp.StatusCode, body)
	}
	products := body["products"].([]any)
	if len(products) != 1 || products[0].(map[string]any)["name"] != "Tokyo Pro" || products[0].(map[string]any)["region"] != "日本 东京" {
		t.Fatalf("products: %v", products)
	}
	_, body, _ = server.do(http.MethodGet, "/api/stock-windows?site_id=s2", "")
	if windows := body["windows"].([]any); len(windows) != 1 || windows[0].(map[string]any)["product_id"] != "gone" {
		t.Fatalf("by site: %v", body)
	}
	if resp, _, _ := server.do(http.MethodGet, "/api/stock-windows?since=abc", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad since: %d", resp.StatusCode)
	}
}

func TestUpdateEndpoints(t *testing.T) {
	server := newTestServer(t)
	server.login()
	_, body, _ := server.do(http.MethodGet, "/api/update", "")
	if body["current"] != updater.Version || body["mode"] != updater.ModeDev || body["can_apply"] != false {
		t.Fatalf("update state: %v", body)
	}
	if resp, _, _ := server.do(http.MethodPost, "/api/update/apply", `{"tag":"v9.9.9"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("apply without upgrader: %d", resp.StatusCode)
	}
}

func TestMultiAccountWatchCRUDAndBatchValidation(t *testing.T) {
	server := newTestServer(t)
	server.login()
	ctx := context.Background()
	_, site, _ := server.do(http.MethodPost, "/api/sites", `{"kind":"usvps24","name":"s","base_url":"https://usvps24.com","config":{},"enabled":false}`)
	siteID := site["id"].(string)
	if err := server.store.UpsertProduct(ctx, siteID, domain.Product{ID: "p1", Name: "VPS", Stock: domain.Stock{Status: domain.StockIn}}); err != nil {
		t.Fatal(err)
	}
	_, a1, _ := server.do(http.MethodPost, "/api/accounts", `{"site_id":"`+siteID+`","label":"u1","cookie_header":"sid=1"}`)
	_, a2, _ := server.do(http.MethodPost, "/api/accounts", `{"site_id":"`+siteID+`","label":"u2","cookie_header":"sid=2"}`)
	id1, id2 := a1["id"].(string), a2["id"].(string)

	resp, watch, _ := server.do(http.MethodPost, "/api/watches", `{"site_id":"`+siteID+`","product_id":"p1","account_ids":["`+id1+`","`+id2+`"],"egress":["direct"],"cycle":"monthly","qty":1,"auto_order":true,"enabled":true}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create multi-account watch: %d %v", resp.StatusCode, watch)
	}
	if watch["account_id"] != id1 {
		t.Fatalf("primary account_id not synced: %v", watch)
	}
	ids, _ := watch["account_ids"].([]any)
	if len(ids) != 2 || ids[0] != id1 || ids[1] != id2 {
		t.Fatalf("account_ids not persisted: %v", watch["account_ids"])
	}
	egressList, _ := watch["egress"].([]any)
	if len(egressList) != 1 || egressList[0] != "direct" {
		t.Fatalf("egress not persisted: %v", watch["egress"])
	}
}
