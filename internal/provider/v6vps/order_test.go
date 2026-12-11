package v6vps

import (
	"context"
	"errors"
	"net/http"
	"os"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

const base = "https://my.v6vps.com"

type routeClient struct {
	routes map[string]*fetch.Response
	reqs   []*fetch.Request
}

func (c *routeClient) Do(_ context.Context, _ *fetch.Session, req *fetch.Request) (*fetch.Response, error) {
	c.reqs = append(c.reqs, req)
	resp, ok := c.routes[req.Method+" "+req.URL]
	if !ok {
		return &fetch.Response{StatusCode: http.StatusNotFound, URL: req.URL}, nil
	}
	return resp, nil
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("../../../testdata/v6vps/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func page(t *testing.T, name, finalURL string) *fetch.Response {
	return &fetch.Response{StatusCode: http.StatusOK, Body: fixture(t, name), URL: finalURL}
}

type fakeSolver struct{ got []solver.Challenge }

func (s *fakeSolver) Name() string              { return "fake" }
func (s *fakeSolver) Supports(solver.Kind) bool { return true }
func (s *fakeSolver) Solve(_ context.Context, c solver.Challenge) (solver.Solution, error) {
	s.got = append(s.got, c)
	return solver.Solution{Token: "tok"}, nil
}

func newProvider(t *testing.T) *Provider {
	t.Helper()
	inst, err := New(domain.Site{ID: "v6vps", Kind: Kind, BaseURL: base})
	if err != nil {
		t.Fatal(err)
	}
	return inst.(*Provider)
}

func TestLoginSolvesTurnstile(t *testing.T) {
	p := newProvider(t)
	client := &routeClient{routes: map[string]*fetch.Response{
		"GET " + base + "/login":  page(t, "login.html", base+"/login"),
		"POST " + base + "/login": page(t, "my.html", base+"/my"),
	}}
	solve := &fakeSolver{}
	info, err := p.Login(context.Background(), provider.Env{Client: client, Solver: solve}, domain.Credentials{Username: "a@b.c", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "user+v6vps01@example.com" || info.Balance == nil || info.Balance.Currency != "USD" || info.Balance.Cents != 0 {
		t.Fatalf("info = %+v", info)
	}
	if len(solve.got) != 1 || solve.got[0].Kind != solver.KindTurnstile || solve.got[0].SiteKey != "0x4AAAAAAGLNGO7jyeTQWIr-" {
		t.Fatalf("challenges = %+v", solve.got)
	}
	post := client.reqs[1].Form
	if post.Get("csrf") == "" || post.Get("email") != "a@b.c" || post.Get("cf-turnstile-response") != "tok" || post.Get("remember") != "1" {
		t.Fatalf("login form = %v", post)
	}
}

func TestLoginCaptchaRejectedIsNotLoginFailed(t *testing.T) {
	p := newProvider(t)
	client := &routeClient{routes: map[string]*fetch.Response{
		"GET " + base + "/login":  page(t, "login.html", base+"/login"),
		"POST " + base + "/login": page(t, "login_failed.html", base+"/login"),
	}}
	_, err := p.Login(context.Background(), provider.Env{Client: client, Solver: &fakeSolver{}}, domain.Credentials{Username: "a@b.c", Password: "pw"})
	if err == nil || errors.Is(err, provider.ErrLoginFailed) {
		t.Fatalf("captcha failure must be retryable, got %v", err)
	}
}

func TestDryRunAndPlaceOrder(t *testing.T) {
	p := newProvider(t)
	client := &routeClient{routes: map[string]*fetch.Response{
		"GET " + base + "/store":    page(t, "store.html", base+"/store"),
		"GET " + base + "/order/19": page(t, "order_19.html", base+"/order/19"),
	}}
	env := provider.Env{Client: client}
	result, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "香港-V6-Nano", Cycle: domain.CycleAnnually, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.Total != (domain.Money{Cents: 2160, Currency: "USD"}) {
		t.Fatalf("dry run = %+v", result)
	}
	for _, req := range client.reqs {
		if req.Method == http.MethodPost {
			t.Fatal("dry run must not submit")
		}
	}

	client.routes["POST "+base+"/order/19"] = &fetch.Response{StatusCode: http.StatusOK, Body: []byte(`<main><h1>付款</h1></main>`), URL: base + "/pay/8812"}
	result, err = p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "19", Coupon: "SAVE10"})
	if err != nil {
		t.Fatal(err)
	}
	if result.InvoiceID != "8812" || result.Total.Cents != 200 {
		t.Fatalf("result = %+v", result)
	}
	form := client.reqs[len(client.reqs)-1].Form
	if form.Get("months") != "1" || form.Get("promo") != "SAVE10" || form.Get("agree") != "1" || form.Get("gateway") != "v6alipay" || !validRootPassword(form.Get("root_password")) || form.Get("csrf") == "" {
		t.Fatalf("order form = %v", form)
	}

	client.routes["POST "+base+"/order/19"] = &fetch.Response{StatusCode: http.StatusOK, Body: []byte(`<main><div class="err-box">优惠码无效</div><form method="post"><input name="root_password"></form></main>`), URL: base + "/order/19"}
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "19", Coupon: "BAD"}); !errors.Is(err, provider.ErrCouponInvalid) {
		t.Fatalf("want coupon invalid, got %v", err)
	}
}

func TestOrderPageLoggedOut(t *testing.T) {
	p := newProvider(t)
	client := &routeClient{routes: map[string]*fetch.Response{
		"GET " + base + "/order/19": {StatusCode: http.StatusOK, Body: []byte(`<main><h1>香港 V6 Nano</h1><div class="card"><p class="sub">请先登录后再下单。</p><a class="btn pri block" href="/login">登录</a></div></main>`), URL: base + "/order/19"},
	}}
	if _, err := p.Quote(context.Background(), provider.Env{Client: client}, domain.OrderSpec{ProductID: "19"}); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("want session expired, got %v", err)
	}
}
