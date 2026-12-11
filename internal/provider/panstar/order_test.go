package panstar

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

type stubSolver struct {
	mu         sync.Mutex
	challenges []solver.Challenge
}

func (s *stubSolver) Name() string              { return "stub" }
func (s *stubSolver) Supports(solver.Kind) bool { return true }
func (s *stubSolver) Solve(_ context.Context, ch solver.Challenge) (solver.Solution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.challenges = append(s.challenges, ch)
	return solver.Solution{Token: "ts-token"}, nil
}

// shopSite 模拟登录、目录与下单接口，响应全部按站点方式加密。
type shopSite struct {
	t       *testing.T
	p       *Provider
	mu      sync.Mutex
	bodies  map[string]map[string]any
	headers map[string]http.Header
	created int
}

func (f *shopSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/ecs")
	var body map[string]any
	if data, _ := io.ReadAll(r.Body); len(data) > 0 {
		_ = json.Unmarshal(data, &body)
	}
	f.mu.Lock()
	f.bodies[path] = body
	f.headers[path] = r.Header.Clone()
	f.mu.Unlock()
	authed := r.Header.Get("Authorization") == "Bearer tok-1"
	trusted := r.Header.Get("Sec-Fetch-Site") == "same-origin" && r.Header.Get("X-Requested-With") == "XMLHttpRequest"
	ok := func(data string) []byte { return []byte(`{"code":0,"msg":"ok","data":` + data + `}`) }
	empty := ok(`[]`)
	var out []byte
	status := http.StatusOK
	switch {
	case path == "/catalog/regions":
		out = fixture(f.t, "regions.json")
	case path == "/catalog/products-by-region":
		out = empty
		if r.URL.Query().Get("regionId") == "6" {
			out = fixture(f.t, "products-by-region-6.json")
		}
	case path == "/catalog/plans":
		out = empty
		if r.URL.Query().Get("productId") == "15" {
			out = fixture(f.t, "plans-product15.json")
		}
	case path == "/catalog/provisioning-images":
		out = fixture(f.t, "provisioning-images.json")
	case path == "/auth/login":
		if body["password"] != "pw" {
			out = []byte(`{"code":20,"msg":"用户名或密码错误","messageKey":"LOGIN_FAILED","data":""}`)
			break
		}
		out = ok(`{"uid":11878,"accessToken":"tok-1","refreshToken":"r","mfaSatisfied":false}`)
	case path == "/auth/turnstile-config":
		out = ok(`{"enabled":true,"levelStockCheckoutSiteKey":"0xLEVEL","levelStockCheckoutSecurityState":"REQUIRED","scenarios":{"userLogin":false,"levelStockCheckout":true}}`)
	case !authed:
		status = http.StatusUnauthorized
		out = []byte(`{"code":10,"msg":"登陆过期或未登陆","messageKey":"Token_Expired","data":""}`)
	case !trusted && r.Method == http.MethodPost:
		status = http.StatusForbidden
		out = []byte(`{"code":741,"msg":"请求来源校验失败","messageKey":"TRUSTED_BROWSER_REQUEST_REQUIRED","data":""}`)
	case path == "/user/current":
		out = ok(`{"id":11878,"username":"u_x","email":"ps01@example.org","balance":0}`)
	case path == "/coupon/claim":
		if body["code"] == "SAVE10" {
			out = ok(`{"claimId":55,"couponCode":"SAVE10"}`)
		} else {
			out = []byte(`{"code":310,"msg":"优惠券不存在或已停用","messageKey":"COUPON_NOT_FOUND","data":""}`)
		}
	case path == "/coupon/my-coupons":
		out = empty
	case path == "/checkout/create/challenge-intent":
		out = ok(`{"required":true,"intentId":"in-1","cdata":"cd-1","expiresAt":1797005200}`)
	case path == "/checkout/create/preview":
		out = fixture(f.t, "preview.json")
		if body["couponClaimId"] != nil {
			out = []byte(strings.Replace(string(out), `"status":"NONE","couponClaimId":null`, `"status":"APPLIED","couponClaimId":55`, 1))
		}
	case path == "/instances/create-order":
		f.created++
		out = ok(`{"orderId":7788,"orderSn":"PS202612110001","paid":false}`)
	default:
		http.NotFound(w, r)
		return
	}
	iv := make([]byte, 12)
	_, _ = rand.Read(iv)
	sealed := f.p.aead.Seal(nil, iv, out, nil)
	w.Header().Set("X-Api-Encrypt", "1")
	w.Header().Set("X-Api-Encrypt-Iv", base64.StdEncoding.EncodeToString(iv))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	encoded, _ := json.Marshal(map[string]string{"ciphertext": base64.StdEncoding.EncodeToString(sealed)})
	_, _ = w.Write(encoded)
}

func newShop(t *testing.T) (*Provider, provider.Env, *shopSite, *stubSolver) {
	t.Helper()
	fake := &shopSite{t: t, bodies: map[string]map[string]any{}, headers: map[string]http.Header{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	site := domain.Site{ID: "panstar", Name: "PanstarCloud", Kind: Kind, BaseURL: server.URL}
	instance, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	fake.p = instance.(*Provider)
	session, _ := fetch.NewSession(server.URL, nil, "")
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	slv := &stubSolver{}
	return fake.p, provider.Env{Site: site, Client: client, Session: session, Solver: slv}, fake, slv
}

func TestLoginAndSession(t *testing.T) {
	p, env, _, _ := newShop(t)
	if _, err := p.CheckSession(context.Background(), env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("anonymous session err = %v", err)
	}
	if _, err := p.Login(context.Background(), env, domain.Credentials{Username: "ps01@example.org", Password: "bad"}); !errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("bad password err = %v", err)
	}
	info, err := p.Login(context.Background(), env, domain.Credentials{Username: "ps01@example.org", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "ps01@example.org" || sessionToken(env.Session) != "tok-1" {
		t.Fatalf("info = %+v token %q", info, sessionToken(env.Session))
	}
	saveSessionToken(env.Session, "stale")
	if _, err := p.CheckSession(context.Background(), env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("stale token err = %v", err)
	}
}

func TestPlaceOrder(t *testing.T) {
	p, env, fake, slv := newShop(t)
	saveSessionToken(env.Session, "tok-1")

	// 冷启动没有目录缓存：先补拉目录找到套餐 393 的商品 15。dry run 不创建订单。
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "393", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if fake.created != 0 || result.Total.Cents != 1199 || result.Total.Currency != "USD" || !strings.Contains(result.Message, "dry run") {
		t.Fatalf("dry run = %+v created %d", result, fake.created)
	}
	preview := fake.bodies["/checkout/create/preview"]
	if preview["planId"] != 393.0 || preview["cycle"] != 1.0 || preview["templateImageId"] != 1.0 || preview["requestSubmitAuth"] != true {
		t.Fatalf("preview body = %v", preview)
	}

	result, err = p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "393", Cycle: domain.CycleQuarterly, OS: "ubuntu", Coupon: "SAVE10"})
	if err != nil {
		t.Fatal(err)
	}
	if fake.created != 1 || result.OrderID != "7788" || result.InvoiceID != "PS202612110001" || !strings.HasSuffix(result.PayURL, "/console/billing/orders/PS202612110001") {
		t.Fatalf("order = %+v", result)
	}
	create := fake.bodies["/instances/create-order"]
	key := fake.headers["/instances/create-order"].Get("Idempotency-Key")
	if create["createToken"] != "ct_test" || create["cycle"] != 3.0 || create["templateImageId"] != 12.0 || create["couponClaimId"] != 55.0 ||
		key == "" || create["idempotencyKey"] != key || len(create["sshPassword"].(string)) != 24 {
		t.Fatalf("create body = %v key %q", create, key)
	}

	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "393", Coupon: "NOPE"}); !errors.Is(err, provider.ErrCouponInvalid) {
		t.Fatalf("bad coupon err = %v", err)
	}
	// 年付套餐默认按年下单，不支持的周期直接拒绝。
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "149", DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if fake.bodies["/checkout/create/preview"]["cycle"] != 12.0 {
		t.Fatalf("annual plan preview = %v", fake.bodies["/checkout/create/preview"])
	}
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "149", Cycle: domain.CycleMonthly, DryRun: true}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("monthly on annual plan err = %v", err)
	}

	// 等级库存套餐：先申请 challenge intent，Turnstile 带 cData，预览带 token 与 intent。
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "144", DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if len(slv.challenges) != 1 || slv.challenges[0].SiteKey != "0xLEVEL" || slv.challenges[0].CData != "cd-1" {
		t.Fatalf("challenges = %+v", slv.challenges)
	}
	preview = fake.bodies["/checkout/create/preview"]
	if preview["turnstileToken"] != "ts-token" || preview["challengeIntentId"] != "in-1" {
		t.Fatalf("level-stock preview = %v", preview)
	}
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "123456", DryRun: true}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("unknown plan err = %v", err)
	}
}

func TestSSHPassword(t *testing.T) {
	for range 20 {
		pw, err := sshPassword()
		if err != nil {
			t.Fatal(err)
		}
		if len(pw) != 24 || !strings.ContainsAny(pw, "ABCDEFGHJKLMNPQRSTUVWXYZ") || !strings.ContainsAny(pw, "abcdefghijkmnopqrstuvwxyz") || !strings.ContainsAny(pw, "23456789") {
			t.Fatalf("password %q", pw)
		}
	}
}
