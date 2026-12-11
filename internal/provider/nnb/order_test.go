package nnb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

const api = "https://api.nnb.ltd/api/v1"

type routeClient struct {
	routes map[string]*fetch.Response
	reqs   []*fetch.Request
}

func (c *routeClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	c.reqs = append(c.reqs, req)
	resp, ok := c.routes[req.Method+" "+req.URL]
	if !ok {
		return &fetch.Response{StatusCode: http.StatusNotFound, Body: []byte(`{"code":404,"msg":"Resource not found"}`), URL: req.URL}, nil
	}
	return resp, nil
}

func jsonResp(t *testing.T, status int, fixtureOrBody string) *fetch.Response {
	t.Helper()
	body := []byte(fixtureOrBody)
	if fixtureOrBody[0] != '{' {
		var err error
		if body, err = os.ReadFile("../../../testdata/nnb/" + fixtureOrBody); err != nil {
			t.Fatal(err)
		}
	}
	return &fetch.Response{StatusCode: status, Body: body}
}

type fakeSolver struct{ n int }

func (s *fakeSolver) Name() string              { return "fake" }
func (s *fakeSolver) Supports(solver.Kind) bool { return true }
func (s *fakeSolver) Solve(context.Context, solver.Challenge) (solver.Solution, error) {
	s.n++
	return solver.Solution{Token: "tok"}, nil
}

func newEnv(t *testing.T, client *routeClient, loggedIn bool) (*Provider, provider.Env, *fakeSolver) {
	t.Helper()
	inst, err := New(domain.Site{ID: "nnb", Kind: Kind, BaseURL: "https://nnb.ltd"})
	if err != nil {
		t.Fatal(err)
	}
	session, err := fetch.NewSession("https://nnb.ltd", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if loggedIn {
		saveSessionValue(session, jwtCookieName, "jwt-1")
	}
	solve := &fakeSolver{}
	return inst.(*Provider), provider.Env{Client: client, Session: session, Solver: solve}, solve
}

func orderRoutes(t *testing.T) map[string]*fetch.Response {
	return map[string]*fetch.Response{
		"GET " + api + "/nodes":             jsonResp(t, 200, "nodes.json"),
		"GET " + api + "/nodes/2/templates": jsonResp(t, 200, "templates.json"),
		"GET " + api + "/user/wallet":       jsonResp(t, 200, "wallet.json"),
		"GET " + api + "/user/ssh-keys":     jsonResp(t, 200, `{"code":200,"msg":"OK","data":{"items":[],"max":20}}`),
		"GET " + api + "/captcha":           jsonResp(t, 200, `{"code":200,"msg":"OK","data":{"provider":"turnstile","site_key":"0xKEY"}}`),
	}
}

func TestLoginStoresJWT(t *testing.T) {
	client := &routeClient{routes: orderRoutes(t)}
	client.routes["POST "+api+"/user/login"] = jsonResp(t, 200, `{"code":200,"msg":"Signed in successfully","data":{"email":"a@b.c","token":"jwt-xyz","username":"ab"}}`)
	p, env, solve := newEnv(t, client, false)
	info, err := p.Login(context.Background(), env, domain.Credentials{Username: "a@b.c", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "a@b.c" || info.Balance == nil || info.Balance.Currency != "CNY" || solve.n != 1 {
		t.Fatalf("info = %+v solves=%d", info, solve.n)
	}
	login := client.reqs[1]
	if login.Header.Get("X-Captcha-Token") != "tok" {
		t.Fatalf("login headers = %v", login.Header)
	}
	if last := client.reqs[len(client.reqs)-1]; last.Header.Get("Authorization") != "Bearer jwt-xyz" {
		t.Fatalf("wallet auth = %v", last.Header)
	}

	client.routes["POST "+api+"/user/login"] = jsonResp(t, 400, `{"code":400,"msg":"Invalid username or password"}`)
	if _, err := p.Login(context.Background(), env, domain.Credentials{Username: "a@b.c", Password: "bad"}); !errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("want login failed, got %v", err)
	}
	client.routes["POST "+api+"/user/login"] = jsonResp(t, 400, `{"code":400,"msg":"Captcha verification failed"}`)
	if _, err := p.Login(context.Background(), env, domain.Credentials{Username: "a@b.c", Password: "pw"}); err == nil || errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("captcha failure must be retryable, got %v", err)
	}
}

func TestDryRunPricesAndStopsBeforeSubmit(t *testing.T) {
	client := &routeClient{routes: orderRoutes(t)}
	client.routes["GET "+api+"/user/coupons/check?billing_mode=monthly&code=TEN&node_id=2"] = jsonResp(t, 200, `{"code":200,"msg":"OK","data":{"code":"TEN","discount_type":"percent","value":10}}`)
	p, env, solve := newEnv(t, client, true)

	spec := domain.OrderSpec{ProductID: "2", Cycle: domain.CycleAnnually, Coupon: "TEN", SSHKey: "ssh-ed25519 AAAA k", DryRun: true}
	result, err := p.PlaceOrder(context.Background(), env, spec)
	if err != nil {
		t.Fatal(err)
	}
	// 23 元/月 × 12 × 80%（年付 8 折）= 220.80，再 9 折 = 198.72。
	if result.Total != (domain.Money{Cents: 19872, Currency: "CNY"}) {
		t.Fatalf("result = %+v", result)
	}
	if solve.n != 0 {
		t.Fatal("dry run must not solve the order captcha")
	}
	for _, req := range client.reqs {
		if req.Method == http.MethodPost {
			t.Fatalf("dry run must not post: %s", req.URL)
		}
	}

	// 没有公钥：拒绝。
	spec.SSHKey = ""
	if _, err := p.PlaceOrder(context.Background(), env, spec); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("want rejected without ssh key, got %v", err)
	}
	// 优惠码不存在。
	client.routes["GET "+api+"/user/coupons/check?billing_mode=monthly&code=NOPE&node_id=2"] = jsonResp(t, 400, `{"code":400,"msg":"The coupon does not exist or has been disabled"}`)
	if _, err := p.Quote(context.Background(), env, domain.OrderSpec{ProductID: "2", Coupon: "NOPE", SSHKey: "ssh-ed25519 AAAA k"}); !errors.Is(err, provider.ErrCouponInvalid) {
		t.Fatalf("want coupon invalid, got %v", err)
	}
}

func TestPlaceOrderCheckoutWhenBalanceShort(t *testing.T) {
	client := &routeClient{routes: orderRoutes(t)}
	client.routes["POST "+api+"/user/services/checkout"] = jsonResp(t, 200, `{"code":200,"msg":"OK","data":{"checkout_url":"https://pay.example/c/1","order_no":"T123"}}`)
	p, env, solve := newEnv(t, client, true)
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "2", Gateway: "USDT", SSHKey: "ssh-ed25519 AAAA k", Hostname: "web1"})
	if err != nil {
		t.Fatal(err)
	}
	if result.PayURL != "https://pay.example/c/1" || result.OrderID != "T123" || result.Total.Cents != 2300 || solve.n != 1 {
		t.Fatalf("result = %+v solves=%d", result, solve.n)
	}
	post := client.reqs[len(client.reqs)-1]
	var body map[string]any
	if err := json.Unmarshal(post.JSON, &body); err != nil {
		t.Fatal(err)
	}
	if post.Header.Get("X-Captcha-Token") != "tok" || body["method"] != "epay" || body["use_balance"] != true || body["node_id"] != float64(2) ||
		body["months"] != float64(1) || body["primary_nic"] != float64(1) || body["traffic_gb"] != float64(1000) || body["template_id"] != float64(17) ||
		body["ssh_keys"] != "ssh-ed25519 AAAA k" || body["name"] != "web1" || body["billing_mode"] != "monthly" || body["auto_renew"] != false {
		t.Fatalf("checkout body = %v headers = %v", body, post.Header)
	}

	client.routes["POST "+api+"/user/services/checkout"] = jsonResp(t, 401, `{"code":401,"msg":"Unauthorized"}`)
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "2", SSHKey: "ssh-ed25519 AAAA k"}); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("want session expired, got %v", err)
	}
}
