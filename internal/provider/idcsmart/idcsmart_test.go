package idcsmart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

func TestEncryptPassword(t *testing.T) {
	enc, err := EncryptPassword("test123456")
	if err != nil {
		t.Fatal(err)
	}
	if enc == "" || enc == "test123456" {
		t.Fatalf("unexpected encrypted output: %q", enc)
	}
}

func TestCatalogLoginQuoteAndOrder(t *testing.T) {
	var mu sync.Mutex
	stockQty := 0
	var lastSettle map[string]any

	expectedPass, err := EncryptPassword("Secret!99")
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		writeOK := func(data any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "msg": "请求成功", "data": data})
		}
		switch {
		case r.URL.Path == "/console/v1/common":
			writeOK(map[string]any{"currency_code": "USD"})
		case r.URL.Path == "/console/v1/gateway":
			writeOK(map[string]any{"list": []map[string]any{{"name": "GlobalAliPayPlus"}}})
		case r.URL.Path == "/console/v1/product":
			writeOK(map[string]any{"list": []map[string]any{
				{
					"id": 10, "name": "DE 9929", "module": "mf_cloud", "price": "4.99",
					"stock_control": 1, "qty": stockQty,
					"product_group_name_first": "云服务器", "product_group_name_second": "德国",
					"event_promotions": []map[string]any{{
						"id": 5, "name": "DE 40% OFF", "type": "percent", "value": "40.00",
						"start_time":  time.Now().Add(-time.Hour).Unix(),
						"end_time":    time.Now().Add(time.Hour).Unix(),
						"cycle_limit": 1, "cycle": []string{"monthly", "annually"},
					}},
				},
			}})
		case r.URL.Path == "/console/v1/product/10/stock":
			writeOK(map[string]any{"product": map[string]any{"id": 10, "stock_control": 1, "qty": stockQty}})
		case r.URL.Path == "/console/v1/product/10/mf_cloud/order_page":
			writeOK(map[string]any{
				"config": map[string]any{"rand_ssh_port": 3},
				"data_center": []map[string]any{{
					"city": []map[string]any{{
						"area": []map[string]any{{
							"recommend_config": []map[string]any{{
								"id": 5, "name": "1C1G", "data_center_id": 30, "line_id": 53,
								"cpu": 1, "memory": 1, "system_disk_size": 10, "system_disk_type": "SSD",
								"bw": 500, "flow": 500, "ip_num": 1, "bill_type": "flow",
							}},
						}},
					}},
				}},
			})
		case r.URL.Path == "/console/v1/product/10/mf_cloud/image":
			writeOK(map[string]any{"list": []map[string]any{{
				"name": "Debian", "image": []map[string]any{{"id": 1301, "name": "Debian 13"}},
			}}})
		case r.URL.Path == "/console/v1/product/10/mf_cloud/duration":
			writeOK([]map[string]any{
				{"id": 121, "name": "1个月", "price": "4.99", "num": 1, "unit": "month"},
				{"id": 124, "name": "1年", "price": "59.88", "num": 12, "unit": "month"},
			})
		case r.URL.Path == "/console/v1/login" && r.Method == http.MethodPost:
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["account"] != "shandun01@nodeseek.org" || req["password"] != expectedPass {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": 400, "msg": "账号或密码错误"})
				return
			}
			writeOK(map[string]any{"jwt": "jwt-token-abc"})
		case r.URL.Path == "/console/v1/account":
			if r.Header.Get("Authorization") != "Bearer jwt-token-abc" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"status": 401, "msg": "未登录"})
				return
			}
			writeOK(map[string]any{"account": map[string]any{"id": 14390, "username": "shandun01", "email": "shandun01@nodeseek.org", "credit": "12.50"}})
		case r.URL.Path == "/console/v1/product/10/config_option":
			writeOK(map[string]any{
				"price": "4.99", "price_total": "3.00",
				"price_event_promotion_discount": "1.99", "price_promo_code_discount": "0.00",
			})
		case r.URL.Path == "/console/v1/product/settle":
			if r.Header.Get("Authorization") != "Bearer jwt-token-abc" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&lastSettle)
			if stockQty <= 0 {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": 400, "msg": "商品库存不足"})
				return
			}
			writeOK(map[string]any{"order_id": 8899, "amount": "3.00"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	site := domain.Site{ID: "shandun", Kind: Kind, Name: "ShanDun", BaseURL: srv.URL}
	inst, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	p := inst.(*Provider)
	client, err := fetch.NewHTTPClient(5*time.Second, "")
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := fetch.NewSession(srv.URL, nil, "")
	env := provider.Env{Site: site, Client: client, Session: sess}

	// 1. Catalog
	cat, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatalf("Catalog: %v", err)
	}
	if len(cat.Products) != 1 {
		t.Fatalf("expected 1 product, got %d", len(cat.Products))
	}
	prod := cat.Products[0]
	if prod.ID != "10:5" || prod.Name != "DE 9929 · 1C1G" || prod.Specs.CPU != "1" || prod.Specs.RAMMB != 1024 || prod.Specs.DiskGB != 10 || prod.Specs.BandwidthMbps != 500 || prod.Specs.TrafficGB != 500 {
		t.Fatalf("unexpected product: %+v", prod)
	}
	if prod.Stock.Status != domain.StockOut {
		t.Fatalf("expected StockOut, got %+v", prod.Stock)
	}

	// 2. Login + CheckSession
	info, err := p.Login(context.Background(), env, domain.Credentials{Username: "shandun01@nodeseek.org", Password: "Secret!99"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if info.Identity != "shandun01@nodeseek.org" || info.Balance == nil || info.Balance.Cents != 1250 {
		t.Fatalf("unexpected session info: %+v", info)
	}
	if sess.Cookie(jwtCookieName) != "jwt-token-abc" {
		t.Fatalf("jwt cookie not persisted")
	}

	// 3. PlaceOrder while sold out → ErrOutOfStock
	_, err = p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "10:5", Cycle: domain.CycleMonthly})
	if !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("expected ErrOutOfStock, got %v", err)
	}

	// 4. Restock → RefreshProduct → DryRun → Real PlaceOrder
	mu.Lock()
	stockQty = 3
	mu.Unlock()
	refreshed, err := p.RefreshProduct(context.Background(), env, prod)
	if err != nil || refreshed.Stock.Status != domain.StockIn || refreshed.Stock.Qty == nil || *refreshed.Stock.Qty != 3 {
		t.Fatalf("unexpected refreshed product: %+v err=%v", refreshed.Stock, err)
	}
	dry, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "10:5", Cycle: domain.CycleMonthly, DryRun: true})
	if err != nil || dry.Total.Cents != 300 || lastSettle != nil {
		t.Fatalf("unexpected dry run: %+v err=%v settle=%v", dry, err, lastSettle)
	}
	placed, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "10:5", Cycle: domain.CycleMonthly})
	if err != nil {
		t.Fatalf("PlaceOrder: %v", err)
	}
	if placed.OrderID != "8899" || placed.Total.Cents != 300 {
		t.Fatalf("unexpected order result: %+v", placed)
	}
	cf, _ := lastSettle["customfield"].(map[string]any)
	if cf["event_promotion"] != float64(5) {
		t.Fatalf("expected event_promotion=5 in settle customfield, got %+v", cf)
	}
}

// 详情缓存过期那一轮逐个重拉详情很慢；库存要在报之前重读，不能用十几秒前列表里的旧值。
func TestCatalogRereadsStockAfterSlowDetailRefresh(t *testing.T) {
	for _, tc := range []struct {
		name       string
		detailWait time.Duration
		wantLists  int32
		wantStatus domain.StockStatus
	}{
		{"slow details re-read stock", 60 * time.Millisecond, 2, domain.StockOut},
		{"fast details keep first read", 0, 1, domain.StockIn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := staleStockAfter
			staleStockAfter = 30 * time.Millisecond
			t.Cleanup(func() { staleStockAfter = old })
			var lists atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				writeOK := func(data any) {
					_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "msg": "ok", "data": data})
				}
				switch r.URL.Path {
				case "/console/v1/common":
					writeOK(map[string]any{"currency_code": "USD"})
				case "/console/v1/gateway":
					writeOK(map[string]any{"list": []map[string]any{}})
				case "/console/v1/product":
					qty := 1 // 第一次读到有货，详情拉完时已被买走
					if lists.Add(1) > 1 {
						qty = 0
					}
					writeOK(map[string]any{"list": []map[string]any{{"id": 10, "name": "DE 9929", "module": "mf_cloud", "price": "4.99", "stock_control": 1, "qty": qty}}})
				case "/console/v1/product/10/mf_cloud/order_page":
					time.Sleep(tc.detailWait)
					writeOK(map[string]any{"data_center": []map[string]any{}})
				default:
					writeOK(map[string]any{"list": []map[string]any{}})
				}
			}))
			defer srv.Close()
			site := domain.Site{ID: "shandun", Kind: Kind, Name: "ShanDun", BaseURL: srv.URL}
			inst, err := New(site)
			if err != nil {
				t.Fatal(err)
			}
			client, _ := fetch.NewHTTPClient(5*time.Second, "")
			sess, _ := fetch.NewSession(srv.URL, nil, "")
			cat, err := inst.Catalog(context.Background(), provider.Env{Site: site, Client: client, Session: sess})
			if err != nil {
				t.Fatal(err)
			}
			if len(cat.Products) != 1 || cat.Products[0].Stock.Status != tc.wantStatus || lists.Load() != tc.wantLists {
				t.Fatalf("products=%+v lists=%d, want status %s lists %d", cat.Products, lists.Load(), tc.wantStatus, tc.wantLists)
			}
		})
	}
}

// 详情缓存同时过期时不能一轮重拉全部商品（请求成串会触发 Cloudflare）：每轮只重拉 detailRefreshPerPoll 个，其余用旧详情。
func TestCatalogSpreadsStaleDetailRefresh(t *testing.T) {
	var detailCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		writeOK := func(data any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "msg": "ok", "data": data})
		}
		switch {
		case r.URL.Path == "/console/v1/common":
			writeOK(map[string]any{"currency_code": "USD"})
		case r.URL.Path == "/console/v1/product":
			list := []map[string]any{}
			for id := 1; id <= 5; id++ {
				list = append(list, map[string]any{"id": id, "name": fmt.Sprintf("P%d", id), "module": "mf_cloud", "price": "4.99", "stock_control": 1, "qty": 1})
			}
			writeOK(map[string]any{"list": list})
		case strings.HasSuffix(r.URL.Path, "/mf_cloud/order_page"):
			detailCalls.Add(1)
			writeOK(map[string]any{"data_center": []map[string]any{}})
		default:
			writeOK(map[string]any{"list": []map[string]any{}})
		}
	}))
	defer srv.Close()
	site := domain.Site{ID: "shandun", Kind: Kind, Name: "ShanDun", BaseURL: srv.URL}
	inst, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	sess, _ := fetch.NewSession(srv.URL, nil, "")
	env := provider.Env{Site: site, Client: client, Session: sess}
	if _, err := inst.Catalog(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if got := detailCalls.Load(); got != 5 {
		t.Fatalf("first poll must load every missing detail, got %d", got)
	}
	p := inst.(*Provider)
	p.mu.Lock()
	for _, detail := range p.detailCache {
		detail.fetchedAt = time.Now().Add(-2 * metaCacheTTL)
	}
	p.mu.Unlock()
	detailCalls.Store(0)
	cat, err := inst.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if got := detailCalls.Load(); got != detailRefreshPerPoll || len(cat.Products) != 5 {
		t.Fatalf("stale poll refreshed %d details (want %d), products=%d", got, detailRefreshPerPoll, len(cat.Products))
	}
}
