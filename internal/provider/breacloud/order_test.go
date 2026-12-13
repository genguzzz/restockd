package breacloud

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

// fakeSite 模拟 brea.cloud 登录、刷新与下单接口；密码按前端 enc1 格式加密后才认。
type fakeSite struct {
	t       *testing.T
	key     *rsa.PrivateKey
	mu      sync.Mutex
	access  string
	orders  []map[string]any
	limit   int
	refresh int
}

func (f *fakeSite) decrypt(value string) string {
	parts := strings.SplitN(value, ":", 3)
	if len(parts) != 3 || parts[0] != "enc1" || parts[1] != "kid1" {
		f.t.Errorf("not enc1: %q", value)
		return ""
	}
	cipherText, _ := base64.StdEncoding.DecodeString(parts[2])
	plain, err := rsa.DecryptOAEP(sha256.New(), nil, f.key, cipherText, nil)
	if err != nil {
		f.t.Errorf("decrypt: %v", err)
		return ""
	}
	var payload struct {
		T int64  `json:"t"`
		P string `json:"p"`
		N string `json:"n"`
	}
	_ = json.Unmarshal(plain, &payload)
	if len(payload.N) != 32 || time.Since(time.Unix(payload.T, 0)) > time.Minute {
		f.t.Errorf("bad enc1 envelope: %+v", payload)
	}
	return payload.P
}

func (f *fakeSite) handler(products []byte) http.Handler {
	ok := func(w http.ResponseWriter, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "OK", "message": "ok", "data": data})
	}
	fail := func(w http.ResponseWriter, status int, code, message string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": message, "data": nil})
	}
	client := map[string]any{"id": 3245, "email": "me@example.com", "currency": "HKD", "balance": 12340000}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/api/v1")
		var body map[string]any
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		authed := r.Header.Get("Authorization") == "Bearer "+f.access && f.access != ""
		switch {
		case path == "/products":
			_, _ = w.Write(products)
		case path == "/auth/pubkey":
			der, _ := x509.MarshalPKIXPublicKey(&f.key.PublicKey)
			ok(w, map[string]any{"alg": "RSA-OAEP-256", "key_id": "kid1", "public_key": base64.StdEncoding.EncodeToString(der)})
		case path == "/auth/login":
			if body["email"] != "me@example.com" || f.decrypt(body["password"].(string)) != "right" || body["remember"] != true {
				fail(w, http.StatusUnauthorized, "ERR_INVALID_CREDENTIALS", "邮箱或密码错误")
				return
			}
			f.access = "acc-1"
			ok(w, map[string]any{"client": client, "token": map[string]any{"access_token": "acc-1", "refresh_token": "ref-1", "expires_in": 900}})
		case path == "/auth/refresh":
			if body["refresh_token"] != "ref-1" {
				fail(w, http.StatusUnauthorized, "ERR_UNAUTHORIZED", "invalid refresh")
				return
			}
			f.refresh++
			f.access = "acc-2"
			ok(w, map[string]any{"token": map[string]any{"access_token": "acc-2", "refresh_token": "ref-1", "expires_in": 900}})
		case !authed:
			fail(w, http.StatusUnauthorized, "ERR_UNAUTHORIZED", "unauthorized")
		case path == "/me":
			ok(w, map[string]any{"client": client})
		case path == "/orders/product-limit/83":
			ok(w, map[string]any{"held": 1, "max_per_client": f.limit, "remaining": map[bool]int{true: -1, false: 0}[f.limit == 0]})
		case path == "/meta/os-templates":
			if r.URL.Query().Get("pool") != "14" {
				f.t.Errorf("os templates pool = %q", r.URL.Query().Get("pool"))
			}
			ok(w, map[string]any{"os_templates": []map[string]any{
				{"id": 1370, "template_name": "centos-7", "os_name": "CentOS 7"},
				{"id": 962, "template_name": "debian-12", "os_name": "Debian 12"},
				{"id": 1400, "template_name": "ubuntu-24.04", "os_name": "Ubuntu 24.04 LTS"},
			}})
		case path == "/promotions/validate":
			if body["code"] != "GOOD" {
				fail(w, http.StatusBadRequest, "ERR_PROMO_INVALID", "优惠码无效或已过期")
				return
			}
			if body["subtotal"].(float64) != 60500000 || body["product_id"].(float64) != 83 {
				f.t.Errorf("validate body: %+v", body)
			}
			ok(w, map[string]any{"discount": 10500000})
		case path == "/orders" && r.Method == http.MethodPost:
			f.orders = append(f.orders, body)
			ok(w, map[string]any{"order": map[string]any{"id": 501}, "invoice": map[string]any{"id": 9001, "status": "unpaid"}})
		default:
			http.NotFound(w, r)
		}
	})
}

func newOrderEnv(t *testing.T) (*Provider, provider.Env, *fakeSite) {
	t.Helper()
	products, err := os.ReadFile("../../../testdata/breacloud/products.json")
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	site := &fakeSite{t: t, key: key}
	server := httptest.NewServer(site.handler(products))
	t.Cleanup(server.Close)
	cfg := domain.Site{ID: "breacloud", Name: "BreaCloud", Kind: Kind, BaseURL: server.URL}
	instance, _ := New(cfg)
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	return instance.(*Provider), provider.Env{Site: cfg, Client: client, Session: session, Account: &domain.Account{ID: "a1"}}, site
}

func TestLoginAndRefresh(t *testing.T) {
	p, env, site := newOrderEnv(t)
	ctx := context.Background()
	if _, err := p.CheckSession(ctx, env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("no token should be expired, got %v", err)
	}
	if _, err := p.Login(ctx, env, domain.Credentials{Username: "me@example.com", Password: "wrong"}); !errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("wrong password: %v", err)
	}
	info, err := p.Login(ctx, env, domain.Credentials{Username: "me@example.com", Password: "right"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "me@example.com" || info.Balance == nil || info.Balance.Cents != 1234 || info.Balance.Currency != "HKD" {
		t.Fatalf("session info wrong: %+v", info)
	}
	if env.Session.Cookie(accessCookie) != "acc-1" || env.Session.Cookie(refreshCookie) != "ref-1" {
		t.Fatal("tokens not stored in session")
	}

	// access 过期：自动 refresh 后重试成功，新 token 写回会话。
	site.access = "rotated"
	if _, err := p.CheckSession(ctx, env); err != nil {
		t.Fatal(err)
	}
	if site.refresh != 1 || env.Session.Cookie(accessCookie) != "acc-2" {
		t.Fatalf("refresh not used: %d %q", site.refresh, env.Session.Cookie(accessCookie))
	}
	// refresh 也失效：报会话过期，交给引擎重新登录。
	site.access = "rotated"
	env.Session.SetCookies([]*http.Cookie{{Name: refreshCookie, Value: "stale", Path: "/"}})
	if _, err := p.CheckSession(ctx, env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("stale refresh should expire session, got %v", err)
	}
}

func TestPlaceOrder(t *testing.T) {
	p, env, site := newOrderEnv(t)
	ctx := context.Background()
	if _, err := p.Login(ctx, env, domain.Credentials{Username: "me@example.com", Password: "right"}); err != nil {
		t.Fatal(err)
	}

	// 演练：用池价格（伦敦 60.50/月）算价，不提交。
	result, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "83-14", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.Total.Cents != 6050 || len(site.orders) != 0 || !strings.Contains(result.Message, "os=debian-12") || !strings.Contains(result.Message, "gateway=invoice") {
		t.Fatalf("dry run wrong: %+v orders=%d", result, len(site.orders))
	}

	quote, err := p.Quote(ctx, env, domain.OrderSpec{ProductID: "83-14", Coupon: "GOOD"})
	if err != nil {
		t.Fatal(err)
	}
	if !quote.CouponValid || quote.Discount.Cents != 1050 || quote.Total.Cents != 5000 {
		t.Fatalf("coupon quote wrong: %+v", quote)
	}
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "83-14", Coupon: "BAD"}); !errors.Is(err, provider.ErrCouponInvalid) {
		t.Fatalf("bad coupon: %v", err)
	}

	result, err = p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "83-14", Coupon: "GOOD", OS: "ubuntu", Hostname: "box1"})
	if err != nil {
		t.Fatal(err)
	}
	if result.OrderID != "501" || result.InvoiceID != "9001" || result.Total.Cents != 5000 || !strings.HasSuffix(result.PayURL, "/invoices/9001") {
		t.Fatalf("result wrong: %+v", result)
	}
	if len(site.orders) != 1 {
		t.Fatalf("want 1 order, got %d", len(site.orders))
	}
	order := site.orders[0]
	item := order["items"].([]any)[0].(map[string]any)
	if order["gateway"] != "invoice" || order["promo_code"] != "GOOD" || order["currency"] != "HKD" {
		t.Fatalf("order body wrong: %+v", order)
	}
	if item["product_id"].(float64) != 83 || item["pool_id"].(float64) != 14 || item["cycle"] != "monthly" || item["os_template"] != "ubuntu-24.04" || item["domain"] != "box1" {
		t.Fatalf("item wrong: %+v", item)
	}
	if pw := site.decrypt(item["root_password"].(string)); len(pw) < 10 || item["ssh_key"] != nil {
		t.Fatalf("root password wrong (len %d)", len(pw))
	}

	// 年付 + SSH 公钥 + 指定支付方式。
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "83-14", Cycle: domain.CycleAnnually, SSHKey: "ssh-ed25519 AAAA me", Gateway: "alipay_page"}); err != nil {
		t.Fatal(err)
	}
	item = site.orders[1]["items"].([]any)[0].(map[string]any)
	if item["cycle"] != "annually" || item["ssh_key"] != "ssh-ed25519 AAAA me" || item["root_password"] != nil || site.orders[1]["gateway"] != "alipay_page" {
		t.Fatalf("annual order wrong: %+v", site.orders[1])
	}

	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "83-14", Cycle: domain.CycleQuarterly}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("missing cycle should be rejected: %v", err)
	}
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "700-18"}); !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("sold-out product should be out of stock: %v", err)
	}
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "89-16"}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("usage-billed product should be rejected: %v", err)
	}
	site.limit = 1
	if _, err := p.PlaceOrder(ctx, env, domain.OrderSpec{ProductID: "83-14", DryRun: true}); !errors.Is(err, provider.ErrOrderRejected) || errors.Is(err, provider.ErrAccountAction) {
		t.Fatalf("per-client limit should reject order without global account lockout: %v", err)
	}
}
