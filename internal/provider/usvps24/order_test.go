package usvps24

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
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
	"github.com/genguzzz/restockd/internal/solver"
)

// fakeSite 模拟 usvps24 的 Inertia 接口。
type fakeSite struct {
	t            *testing.T
	mu           sync.Mutex
	page         map[string]any
	version      string
	checkoutBody map[string]any
	checkoutHdr  http.Header
	rejectWith   string
	// 图片验证码：imageCodes 依次作为每张图的答案，requireImage 时结算校验 img_captcha。
	requireImage bool
	imageCodes   []string
	currentCode  string
	vcodeHits    int
	checkoutHits int
	cartErrors   map[string]any
	lastGet      string // 会话里的"上一页"：Laravel back() 无 Referer 时跳回它
	jsonHits     int
	htmlHits     int
	stockHits    int
}

func newFakeSite(t *testing.T, loggedIn bool) *fakeSite {
	raw, err := os.ReadFile("../../../testdata/usvps24/orders_create.json")
	if err != nil {
		t.Fatal(err)
	}
	var page map[string]any
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	props := page["props"].(map[string]any)
	props["isGuest"] = !loggedIn
	props["balanceCents"] = 1234
	if loggedIn {
		props["auth"] = map[string]any{"user": map[string]any{"email": "me@example.com", "name": "me"}}
	}
	return &fakeSite{t: t, page: page, version: page["version"].(string)}
}

func (f *fakeSite) writePage(w http.ResponseWriter, r *http.Request, page map[string]any) {
	data, _ := json.Marshal(page)
	if r.Header.Get("X-Inertia") == "true" {
		w.Header().Set("X-Inertia", "true")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
		f.jsonHits++
		return
	}
	f.htmlHits++
	fmt.Fprintf(w, `<html><body><div id="app" data-page="%s"></div></body></html>`, html.EscapeString(string(data)))
}

func (f *fakeSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "XSRF-TOKEN", Value: "abc%3D%3D", Path: "/"})
	if r.Header.Get("X-Inertia") == "true" && r.Header.Get("X-Inertia-Version") != f.version {
		w.Header().Set("X-Inertia-Location", r.URL.String())
		w.WriteHeader(http.StatusConflict)
		return
	}
	back := r.Referer()
	if back == "" {
		back = f.lastGet
	}
	if r.Method == http.MethodGet && r.URL.Path != "/cart" {
		f.lastGet = r.URL.String()
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/stock":
		raw, _ := os.ReadFile("../../../testdata/usvps24/stock.json")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
		f.stockHits++
	case r.Method == http.MethodGet && r.URL.Path == "/orders/create":
		f.writePage(w, r, f.page)
	case r.Method == http.MethodPost && r.URL.Path == "/orders/coupon/preview":
		if r.Header.Get("X-XSRF-TOKEN") != "abc==" {
			w.WriteHeader(419)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if body["coupon_code"] != "bf2026" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"优惠码无效","errors":{"coupon_code":["优惠码无效"]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":"bf2026","discount_cents":3760}`))
	case r.Method == http.MethodGet && r.URL.Path == "/checkout/vcode":
		f.currentCode = f.imageCodes[min(f.vcodeHits, len(f.imageCodes)-1)]
		f.vcodeHits++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("PNG:" + f.currentCode))
	case r.Method == http.MethodPost && r.URL.Path == "/cart/checkout":
		f.checkoutHdr = r.Header.Clone()
		f.checkoutBody = nil
		f.checkoutHits++
		_ = json.NewDecoder(r.Body).Decode(&f.checkoutBody)
		if f.requireImage {
			got, _ := f.checkoutBody["img_captcha"].(string)
			switch {
			case got == "":
				f.cartErrors = map[string]any{"img_captcha": "Please enter the image code first. If you do not see the code image above the checkout button, refresh the page and try again."}
			case got != f.currentCode:
				f.cartErrors = map[string]any{"img_captcha": "The image code is incorrect."}
			default:
				f.cartErrors = nil
			}
			f.currentCode = "" // 站点用过即作废
			if f.cartErrors != nil {
				http.Redirect(w, r, back, http.StatusFound)
				return
			}
		}
		if f.rejectWith != "" {
			http.Redirect(w, r, back, http.StatusFound)
			return
		}
		http.Redirect(w, r, "/invoices/777", http.StatusFound)
	case r.Method == http.MethodGet && r.URL.Path == "/invoices/777":
		f.writePage(w, r, map[string]any{"component": "Invoices/Show", "url": "/invoices/777", "version": f.version, "props": map[string]any{"errors": map[string]any{}}})
	case r.Method == http.MethodGet && r.URL.Path == "/cart":
		errs := f.cartErrors
		if errs == nil {
			errs = map[string]any{"items.0": f.rejectWith}
		}
		f.writePage(w, r, map[string]any{"component": "Cart", "url": "/cart", "version": f.version, "props": map[string]any{"errors": errs}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type tokenSolver struct{ challenge solver.Challenge }

func (s *tokenSolver) Name() string              { return "test" }
func (s *tokenSolver) Supports(solver.Kind) bool { return true }
func (s *tokenSolver) Solve(_ context.Context, challenge solver.Challenge) (solver.Solution, error) {
	s.challenge = challenge
	return solver.Solution{Token: "TURNSTILE-OK"}, nil
}

func newEnv(t *testing.T, fake *fakeSite, slv solver.Solver) (*Provider, provider.Env) {
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	site := domain.Site{ID: "usvps24", Name: "usvps24", Kind: Kind, BaseURL: server.URL}
	instance, _ := New(site)
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	return instance.(*Provider), provider.Env{Site: site, Client: client, Session: session, Solver: slv, Account: &domain.Account{ID: "a1"}}
}

// 每次读首屏拿当前版本：站点发版后不会因为旧版本 409。
func TestLoadCheckoutReturnsCurrentVersion(t *testing.T) {
	fake := newFakeSite(t, false)
	p, env := newEnv(t, fake, nil)
	for _, version := range []string{fake.version, "new-build"} {
		fake.version = version
		fake.page["version"] = version
		props, got, err := p.loadCheckout(context.Background(), env)
		if err != nil {
			t.Fatal(err)
		}
		if got != version || len(props.Products) != 11 {
			t.Fatalf("want version %q and 11 products, got %q / %d", version, got, len(props.Products))
		}
	}
}

func TestParseCheckoutResultLocations(t *testing.T) {
	quote := domain.Quote{}
	base := "https://usvps24.com"
	respWith := func(status int, location string) *fetch.Response {
		return &fetch.Response{StatusCode: status, Header: http.Header{"X-Inertia-Location": {location}}}
	}
	if result, err := parseCheckoutResult(respWith(http.StatusConflict, "/invoices/42"), base, quote); err != nil || result.InvoiceID != "42" || result.PayURL != base+"/invoices/42" {
		t.Fatalf("invoice redirect: %+v %v", result, err)
	}
	if result, err := parseCheckoutResult(respWith(http.StatusConflict, "https://pay.example.com/checkout?id=1"), base, quote); err != nil || result.PayURL != "https://pay.example.com/checkout?id=1" {
		t.Fatalf("external payment redirect: %+v %v", result, err)
	}
	for _, location := range []string{base + "/cart/checkout", "/login", base + "/invoices/abc"} {
		if result, err := parseCheckoutResult(respWith(http.StatusConflict, location), base, quote); err == nil {
			t.Fatalf("%s must not count as a placed order: %+v", location, result)
		}
	}
}

// 监控只能打公开库存接口，绝不能碰下单页（站点会封 IP 6 小时）。
func TestCatalogOnlyHitsStockAPI(t *testing.T) {
	fake := newFakeSite(t, false)
	p, env := newEnv(t, fake, nil)
	for i := 0; i < 3; i++ {
		catalog, err := p.Catalog(context.Background(), env)
		if err != nil {
			t.Fatal(err)
		}
		if len(catalog.Products) != 11 {
			t.Fatalf("want 11 products, got %d", len(catalog.Products))
		}
	}
	if fake.stockHits != 3 || fake.htmlHits != 0 || fake.jsonHits != 0 {
		t.Fatalf("catalog must only use stock api: stock=%d html=%d json=%d", fake.stockHits, fake.htmlHits, fake.jsonHits)
	}
}

func TestCatalogEnrichedAfterOrderPageLoad(t *testing.T) {
	fake := newFakeSite(t, false)
	p, env := newEnv(t, fake, nil)
	if _, _, err := p.loadCheckout(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	catalog, err := p.Catalog(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	var pinnacle domain.Product
	for _, product := range catalog.Products {
		if product.ID == "pinnacle-network-2" {
			pinnacle = product
		}
	}
	if pinnacle.Specs.Extra["product_id"] != "21" || len(pinnacle.Options) != 2 {
		t.Fatalf("expected enrichment from order page, got %+v", pinnacle)
	}
	if len(catalog.Gateways) != 2 || catalog.Promo == nil {
		t.Fatalf("gateways/promo should come from cached order page: %+v", catalog)
	}
}

func TestPlaceOrderSubmitsCheckout(t *testing.T) {
	fake := newFakeSite(t, true)
	slv := &tokenSolver{}
	p, env := newEnv(t, fake, slv)
	spec := domain.OrderSpec{ProductID: "pinnacle-network-2", Cycle: domain.CycleMonthly, Coupon: "bf2026", Gateway: "qianjimiao", OS: "debian-12", Qty: 1, Options: map[string]string{"bandwidth_mbps": "200", "ip_count": "1"}}
	result, err := p.PlaceOrder(context.Background(), env, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceID != "777" || !strings.HasSuffix(result.PayURL, "/invoices/777") {
		t.Fatalf("unexpected result %+v", result)
	}
	if result.Total != (domain.Money{Cents: 18800 - 3760, Currency: "CNY"}) {
		t.Fatalf("unexpected total %+v", result.Total)
	}
	if slv.challenge.Kind != solver.KindTurnstile || slv.challenge.SiteKey == "" || !strings.HasSuffix(slv.challenge.PageURL, "/cart") {
		t.Fatalf("unexpected challenge %+v", slv.challenge)
	}
	body := fake.checkoutBody
	if body["coupon_code"] != "bf2026" || body["gateway"] != "qianjimiao" || body["cf_turnstile_response"] != "TURNSTILE-OK" || body["purchase_terms_ack"] != true {
		t.Fatalf("unexpected checkout body %v", body)
	}
	items := body["items"].([]any)
	item := items[0].(map[string]any)
	if item["product_id"].(float64) != 21 || item["period"] != "monthly" || item["os"] != "debian-12" || item["qty"].(float64) != 1 {
		t.Fatalf("unexpected item %v", item)
	}
	if specs := item["specs"].(map[string]any); specs["bandwidth_mbps"].(float64) != 200 {
		t.Fatalf("option values must be numeric: %v", specs)
	}
	if fake.checkoutHdr.Get("X-XSRF-TOKEN") != "abc==" || fake.checkoutHdr.Get("X-Inertia") != "true" || fake.checkoutHdr.Get("X-Inertia-Version") == "" {
		t.Fatalf("missing headers %v", fake.checkoutHdr)
	}
}

func TestPlaceOrderRejectedOutOfStock(t *testing.T) {
	fake := newFakeSite(t, true)
	fake.rejectWith = "库存不足"
	p, env := newEnv(t, fake, &tokenSolver{})
	_, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "21", Cycle: domain.CycleMonthly})
	if !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("want ErrOutOfStock, got %v", err)
	}
}

func TestPlaceOrderGuards(t *testing.T) {
	guest := newFakeSite(t, false)
	p, env := newEnv(t, guest, &tokenSolver{})
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "21", Cycle: domain.CycleMonthly}); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("guest must get ErrSessionExpired, got %v", err)
	}
	fake := newFakeSite(t, true)
	p, env = newEnv(t, fake, &tokenSolver{})
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "10", Cycle: domain.CycleMonthly}); !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("sold out product must fail fast, got %v", err)
	}
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "21", Cycle: domain.CycleMonthly, Coupon: "WRONG"}); !errors.Is(err, provider.ErrCouponInvalid) || !strings.Contains(err.Error(), "优惠码无效") {
		t.Fatalf("invalid coupon must abort, got %v", err)
	}
	if fake.checkoutBody != nil {
		t.Fatal("checkout must not be submitted when guards fail")
	}
	p, env = newEnv(t, fake, nil)
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "21", Cycle: domain.CycleMonthly}); err == nil || !strings.Contains(err.Error(), "no solver") {
		t.Fatalf("want no solver error, got %v", err)
	}
}

func TestDryRunAndSessionCheck(t *testing.T) {
	fake := newFakeSite(t, true)
	p, env := newEnv(t, fake, &tokenSolver{})
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "21", Cycle: domain.CycleMonthly, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if fake.checkoutBody != nil || !strings.Contains(result.Message, "dry run") {
		t.Fatalf("dry run submitted or wrong message: %+v", result)
	}
	info, err := p.CheckSession(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "me@example.com" || info.Balance.Cents != 1234 {
		t.Fatalf("unexpected info %+v", info)
	}
}

// imageSolver Turnstile 给固定 token；图片验证码按 answers 依次作答（模拟 OCR），并记录收到的图片。
type imageSolver struct {
	mu        sync.Mutex
	answers   []string
	images    []string
	turnstile int
}

func (s *imageSolver) Name() string              { return "test" }
func (s *imageSolver) Supports(solver.Kind) bool { return true }
func (s *imageSolver) Solve(_ context.Context, challenge solver.Challenge) (solver.Solution, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if challenge.Kind != solver.KindImage {
		s.turnstile++
		return solver.Solution{Token: fmt.Sprintf("TURNSTILE-%d", s.turnstile)}, nil
	}
	s.images = append(s.images, string(challenge.Image))
	answer := s.answers[min(len(s.images)-1, len(s.answers)-1)]
	return solver.Solution{Token: answer}, nil
}

func imageSite(t *testing.T, prop bool, codes ...string) *fakeSite {
	fake := newFakeSite(t, true)
	fake.requireImage = true
	fake.imageCodes = codes
	fake.page["props"].(map[string]any)["checkoutImageCaptcha"] = prop
	return fake
}

var imageSpec = domain.OrderSpec{ProductID: "21", Cycle: domain.CycleMonthly}

// 图片验证码认错一次：换新图、重解 Turnstile 后再提交成功，订单信息里留下每次的答案。
func TestPlaceOrderImageCodeRetry(t *testing.T) {
	fake := imageSite(t, true, "K7PQB", "CR4KQ")
	slv := &imageSolver{answers: []string{"K7PQ8", "CR4KQ"}}
	p, env := newEnv(t, fake, slv)
	result, err := p.PlaceOrder(context.Background(), env, imageSpec)
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceID != "777" || fake.checkoutHits != 2 || fake.vcodeHits != 2 || slv.turnstile != 2 {
		t.Fatalf("want success on 2nd attempt: %+v checkout=%d vcode=%d turnstile=%d", result, fake.checkoutHits, fake.vcodeHits, slv.turnstile)
	}
	if slv.images[0] != "PNG:K7PQB" || fake.checkoutBody["img_captcha"] != "CR4KQ" || fake.checkoutBody["cf_turnstile_response"] != "TURNSTILE-2" {
		t.Fatalf("unexpected image/body: %v %v", slv.images, fake.checkoutBody)
	}
	if !strings.Contains(result.Message, "attempts=2 image_codes=K7PQ8,CR4KQ") {
		t.Fatalf("message should record codes: %q", result.Message)
	}
}

// 站点未在 props 标记、却在结算时要求图片验证码（刚上线）：识别出缺码后补码重试，之后锁单直接先取码。
func TestPlaceOrderImageCodeDiscovered(t *testing.T) {
	fake := imageSite(t, false, "F3HDN", "2DW37")
	slv := &imageSolver{answers: []string{"F3HDN", "2DW37"}}
	p, env := newEnv(t, fake, slv)
	result, err := p.PlaceOrder(context.Background(), env, imageSpec)
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceID != "777" || fake.checkoutHits != 2 || fake.vcodeHits != 1 {
		t.Fatalf("want missing-code rejection then success: %+v checkout=%d vcode=%d", result, fake.checkoutHits, fake.vcodeHits)
	}
	fake.checkoutHits = 0
	if _, err := p.PlaceOrder(context.Background(), env, imageSpec); err != nil || fake.checkoutHits != 1 || fake.vcodeHits != 2 {
		t.Fatalf("later orders must fetch the code up front: err=%v checkout=%d vcode=%d", err, fake.checkoutHits, fake.vcodeHits)
	}
}

// 一直认错：最多提交 maxCheckoutAttempts 次，返回站点拒绝原文。
func TestPlaceOrderImageCodeGivesUp(t *testing.T) {
	fake := imageSite(t, true, "AAAAA")
	p, env := newEnv(t, fake, &imageSolver{answers: []string{"BBBBB"}})
	_, err := p.PlaceOrder(context.Background(), env, imageSpec)
	if !errors.Is(err, provider.ErrOrderRejected) || !strings.Contains(err.Error(), "image code is incorrect") || fake.checkoutHits != maxCheckoutAttempts {
		t.Fatalf("want rejection after %d attempts, got %v (checkout=%d)", maxCheckoutAttempts, err, fake.checkoutHits)
	}
}

// 试下单也走一遍取图与识别，验证求解链路，但不提交。
func TestDryRunReadsImageCode(t *testing.T) {
	fake := imageSite(t, true, "MS29C")
	p, env := newEnv(t, fake, &imageSolver{answers: []string{"MS29C"}})
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "21", Cycle: domain.CycleMonthly, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if fake.checkoutHits != 0 || !strings.Contains(result.Message, "image_code=MS29C") {
		t.Fatalf("dry run: checkout=%d message=%q", fake.checkoutHits, result.Message)
	}
}

// 未登录时验证码地址跳登录页（HTML）：按会话失效处理，触发自动重新登录。
func TestImageCodeNeedsSession(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>login</html>"))
	}))
	t.Cleanup(server.Close)
	site := domain.Site{ID: "usvps24", Name: "usvps24", Kind: Kind, BaseURL: server.URL}
	instance, _ := New(site)
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	env := provider.Env{Site: site, Client: client, Session: session, Solver: &imageSolver{answers: []string{"X"}}}
	if _, err := instance.(*Provider).imageCode(context.Background(), env, "t"); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("want ErrSessionExpired, got %v", err)
	}
}

// 邮箱未验证的账号：直接报明确原因，不提交、不当成会话过期。
func TestPlaceOrderEmailUnverified(t *testing.T) {
	fake := imageSite(t, true, "AAAAA")
	fake.page["props"].(map[string]any)["emailVerified"] = false
	p, env := newEnv(t, fake, &imageSolver{answers: []string{"AAAAA"}})
	_, err := p.PlaceOrder(context.Background(), env, imageSpec)
	if !errors.Is(err, provider.ErrOrderRejected) || !strings.Contains(err.Error(), "邮箱未验证") || fake.checkoutHits != 0 || fake.vcodeHits != 0 {
		t.Fatalf("want email-unverified rejection without submitting, got %v (checkout=%d vcode=%d)", err, fake.checkoutHits, fake.vcodeHits)
	}
}

// 站点存在生效中的全站促销且商品未标记 no_discount：未显式填优惠码时自动尝试并带入下单。
func TestAutoAppliesActiveSitePromo(t *testing.T) {
	fake := newFakeSite(t, true)
	now := time.Now().UTC()
	fake.page["props"].(map[string]any)["promo"] = map[string]any{
		"code":      "bf2026",
		"percent":   20,
		"starts_at": now.Add(-time.Hour).UnixMilli(),
		"ends_at":   now.Add(time.Hour).UnixMilli(),
	}
	p, env := newEnv(t, fake, nil)

	quote, err := p.Quote(context.Background(), env, domain.OrderSpec{ProductID: "21", Cycle: domain.CycleMonthly, Qty: 1})
	if err != nil {
		t.Fatal(err)
	}
	if !quote.CouponValid || quote.Discount.Cents != 3760 {
		t.Fatalf("want active site promo auto-applied, got %+v", quote)
	}

	// no_discount=true 的特价商品必须跳过自动促销。
	for _, raw := range fake.page["props"].(map[string]any)["products"].([]any) {
		raw.(map[string]any)["no_discount"] = true
	}
	quote, err = p.Quote(context.Background(), env, domain.OrderSpec{ProductID: "21", Cycle: domain.CycleMonthly, Qty: 1})
	if err != nil {
		t.Fatal(err)
	}
	if quote.CouponValid || quote.Discount.Cents != 0 {
		t.Fatalf("no_discount product must skip auto promo, got %+v", quote)
	}
}
