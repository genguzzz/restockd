package ppflight

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
)

const testEntry = "5492e0f2-2f33-4cc9-94b6-acde29509d03"

// fakeSite 模拟 PPFlight：登录页（ALTCHA）、控制台、套餐页、/buy/entry、配置页、优惠码与结算。
type fakeSite struct {
	t        *testing.T
	server   *httptest.Server
	mu       sync.Mutex
	loggedIn bool
	password string
	checkout map[string][]string
	entries  []map[string]any
}

func newFakeSite(t *testing.T) *fakeSite {
	f := &fakeSite{t: t, password: "right-password"}
	f.server = httptest.NewServer(f)
	t.Cleanup(f.server.Close)
	return f
}

// page 返回夹具，并把绝对地址换成测试服务器。
func (f *fakeSite) page(w http.ResponseWriter, name string, extra string) {
	body := strings.ReplaceAll(string(readFixture(f.t, name)), "https://www.ppflight.com", f.server.URL)
	if extra != "" {
		body = strings.Replace(body, "<body", extra+"<body", 1)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, body)
}

func (f *fakeSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/dashboard/login" && r.Method == http.MethodGet:
		if f.loggedIn {
			http.Redirect(w, r, "/dashboard/", http.StatusFound)
			return
		}
		f.page(w, "login.html", "")
	case r.URL.Path == "/dashboard/login-failed":
		f.page(w, "login.html", `<div role="alert">These credentials do not match our records.</div>`)
	case r.URL.Path == "/dashboard/login" && r.Method == http.MethodPost:
		_ = r.ParseForm()
		altcha, err := base64.StdEncoding.DecodeString(r.PostForm.Get("altcha"))
		if err != nil || !strings.Contains(string(altcha), `"derivedKey":"9f66271a27dfa859ef57c6f9ea6a90ec`) {
			http.Error(w, "bad altcha", http.StatusUnprocessableEntity)
			return
		}
		if r.PostForm.Get("_token") == "" || r.PostForm.Get("email") != "me@example.com" {
			http.Error(w, "bad form", http.StatusUnprocessableEntity)
			return
		}
		if r.PostForm.Get("password") != f.password {
			http.Redirect(w, r, "/dashboard/login-failed?locale=en_US", http.StatusFound)
			return
		}
		f.loggedIn = true
		http.Redirect(w, r, "/dashboard/", http.StatusFound)
	case r.URL.Path == altchaPath:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(readFixture(f.t, "altcha_challenge.json"))
	case strings.HasPrefix(r.URL.Path, "/dashboard"):
		if !f.loggedIn {
			http.Redirect(w, r, "/dashboard/login?locale=en_US", http.StatusFound)
			return
		}
		if r.URL.Path == "/dashboard/wallet" {
			f.page(w, "wallet.html", "")
			return
		}
		f.page(w, "dashboard.html", "")
	case r.URL.Path == "/buy" && r.Method == http.MethodGet:
		f.page(w, "buy.html", "")
	case r.URL.Path == entryPath:
		if !f.loggedIn {
			http.Error(w, `{"message":"Unauthenticated."}`, http.StatusUnauthorized)
			return
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		f.entries = append(f.entries, payload)
		w.Header().Set("Content-Type", "application/json")
		if payload["intent"] == "preview" {
			_, _ = io.WriteString(w, `{"plan":"GLIDE L3","version":"v1","steps":[{"key":"order_notice_accepted","title":"Order announcement"}]}`)
			return
		}
		if payload["version"] != "v1" || payload["order_notice_accepted"] != true {
			http.Error(w, `{"message":"Please accept the notice."}`, http.StatusUnprocessableEntity)
			return
		}
		_, _ = io.WriteString(w, `{"redirect":"/?pid=72&entry=`+testEntry+`&locale=en_US"}`)
	case r.URL.Path == "/" && r.URL.Query().Get("entry") == testEntry:
		f.page(w, "configure.html", "")
	case r.URL.Path == "/buy/promotion-quote":
		_ = r.ParseMultipartForm(1 << 20)
		w.Header().Set("Content-Type", "application/json")
		if r.FormValue("promo_code") != "SAVE10" || r.FormValue("billing_cycle") != "quarterly" || r.FormValue("_token") == "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"reason_code":"invalid_code","message":"This promotion code was not found."}`)
			return
		}
		_, _ = io.WriteString(w, `{"quote":{"final_amount_minor":1445,"discount_amount_minor":160,"duration":"once","wallet_allowed":true}}`)
	case r.URL.Path == "/buy/checkout" && r.Method == http.MethodPost:
		_ = r.ParseForm()
		f.checkout = r.PostForm
		http.Redirect(w, r, "https://checkout.stripe.com/c/pay/cs_test_123", http.StatusFound)
	default:
		http.NotFound(w, r)
	}
}

func newTestEnv(t *testing.T, f *fakeSite) (*Provider, provider.Env) {
	t.Helper()
	site := domain.Site{ID: "ppflight", Name: "PPFlight", Kind: Kind, BaseURL: f.server.URL}
	inst, err := provider.New(site)
	if err != nil {
		t.Fatal(err)
	}
	client, _ := fetch.NewHTTPClient(10*time.Second, "")
	session, _ := fetch.NewSession(f.server.URL, nil, "")
	return inst.(*Provider), provider.Env{Site: site, Client: client, Session: session}
}

func TestLoginWithAltcha(t *testing.T) {
	f := newFakeSite(t)
	p, env := newTestEnv(t, f)
	info, err := p.Login(context.Background(), env, domain.Credentials{Username: "me@example.com", Password: "right-password"})
	if err != nil {
		t.Fatal(err)
	}
	if info.Identity != "Gu Gu" || info.Balance == nil || info.Balance.Cents != 0 || info.Balance.Currency != "USD" {
		t.Fatalf("session info: %+v", info)
	}
	// 已登录时再次登录直接返回会话信息。
	if _, err := p.Login(context.Background(), env, domain.Credentials{Username: "me@example.com", Password: "right-password"}); err != nil {
		t.Fatal(err)
	}
}

func TestLoginWrongPassword(t *testing.T) {
	f := newFakeSite(t)
	p, env := newTestEnv(t, f)
	_, err := p.Login(context.Background(), env, domain.Credentials{Username: "me@example.com", Password: "nope"})
	if !errors.Is(err, provider.ErrLoginFailed) || !strings.Contains(err.Error(), "do not match") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckSessionExpired(t *testing.T) {
	f := newFakeSite(t)
	p, env := newTestEnv(t, f)
	if _, err := p.CheckSession(context.Background(), env); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("err = %v", err)
	}
}

func TestDryRunAndPlaceOrder(t *testing.T) {
	f := newFakeSite(t)
	f.loggedIn = true
	p, env := newTestEnv(t, f)
	spec := domain.OrderSpec{ProductID: "us-lax02-glide-l3", Cycle: domain.CycleQuarterly, OS: "debian 12", Hostname: "lax", DryRun: true}
	result, err := p.PlaceOrder(context.Background(), env, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.Total.Cents != 1605 || !strings.Contains(result.Message, "dry run") || f.checkout != nil {
		t.Fatalf("dry run: %+v checkout=%v", result, f.checkout)
	}
	if len(f.entries) != 2 || f.entries[0]["plan_id"] != float64(72) || f.entries[1]["intent"] != "accept" {
		t.Fatalf("entries: %v", f.entries)
	}

	spec.DryRun = false
	spec.Coupon = "SAVE10"
	result, err = p.PlaceOrder(context.Background(), env, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.PayURL != "https://checkout.stripe.com/c/pay/cs_test_123" || result.Total.Cents != 1445 {
		t.Fatalf("result: %+v", result)
	}
	form := f.checkout
	for key, want := range map[string]string{
		"plan_id": "70", "billing_cycle": "quarterly", "os": "debian-12-amd64", "server_label": "lax", "payment_gateway_id": "1",
		"promo_code": "SAVE10", "order_notice_accepted": "1", "legal_accepted": "1", "aup_accepted": "1", "privacy_acknowledged": "1",
		"country_eligibility_confirmed": "1", "website": "", "payment_schedule": "one_time", "idempotency_key": "91822925-e3c3-4f8f-a33d-9e99bc2cb46f",
	} {
		if got := firstValue(form[key]); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if len(form["legal_document_ids[]"]) != 3 || form["use_wallet"] != nil || form["expected_external_minor"] != nil {
		t.Errorf("form: %v", form)
	}
}

func firstValue(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func TestCouponRejected(t *testing.T) {
	f := newFakeSite(t)
	f.loggedIn = true
	p, env := newTestEnv(t, f)
	_, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "us-lax02-glide-l3", Cycle: domain.CycleMonthly, Coupon: "BAD", DryRun: true})
	if !errors.Is(err, provider.ErrCouponInvalid) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v", err)
	}
}

func TestOrderGuards(t *testing.T) {
	f := newFakeSite(t)
	f.loggedIn = true
	p, env := newTestEnv(t, f)
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "us-lax02-ntt-mini", DryRun: true}); !errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("sold out: %v", err)
	}
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "us-lax02-glide-l3", Cycle: domain.CycleBiennially, DryRun: true}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("cycle: %v", err)
	}
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "us-lax02-glide-l3", OS: "windows", DryRun: true}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("os: %v", err)
	}
	f.loggedIn = false
	if _, err := p.PlaceOrder(context.Background(), env, domain.OrderSpec{ProductID: "us-lax02-glide-l3", DryRun: true}); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("logged out: %v", err)
	}
}

func TestEntryTarget(t *testing.T) {
	for body, want := range map[string]string{
		`{"redirect":"https://www.ppflight.com/?pid=70&entry=` + testEntry + `"}`: "https://www.ppflight.com/?pid=70&entry=" + testEntry,
		`{"entry":"` + testEntry + `"}`:                                           "/?pid=70&entry=" + testEntry + "&locale=en_US",
		`{"entry":{"uuid":"` + testEntry + `"}}`:                                  "/?pid=70&entry=" + testEntry + "&locale=en_US",
		`{"version":"v1","steps":[]}`:                                             "",
	} {
		if got := entryTarget([]byte(body), 70); got != want {
			t.Errorf("entryTarget(%s) = %q, want %q", body, got, want)
		}
	}
}

func TestCheckoutResultReturnsToConfigure(t *testing.T) {
	f := newFakeSite(t)
	p, env := newTestEnv(t, f)
	resp := &fetch.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {f.server.URL + "/buy?locale=en_US"}}}
	if _, err := p.checkoutResult(context.Background(), env, resp, domain.Quote{}); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("err = %v", err)
	}
	resp.Header.Set("Location", "/dashboard/invoices/123")
	result, err := p.checkoutResult(context.Background(), env, resp, domain.Quote{})
	if err != nil || result.InvoiceID != "123" {
		t.Fatalf("invoice: %+v %v", result, err)
	}
}

func TestCheckoutResultFollowsPurchaseQueue(t *testing.T) {
	queuePollInterval, queueWait = 10*time.Millisecond, 200*time.Millisecond
	const invoice = "f3b9a590-4801-40a8-b809-4078ae031f57"
	var polls int
	mux := http.NewServeMux()
	mux.HandleFunc("/purchase-queue/ready", func(w http.ResponseWriter, r *http.Request) {
		if polls++; polls < 3 {
			_, _ = io.WriteString(w, "<html><body>Processing your order…</body></html>")
			return
		}
		http.Redirect(w, r, "/dashboard/invoices/"+invoice, http.StatusFound)
	})
	mux.HandleFunc("/purchase-queue/link", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `<html><body><a href="/dashboard/invoices/`+invoice+`">View invoice</a></body></html>`)
	})
	mux.HandleFunc("/purchase-queue/stuck", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<html><body>Processing your order…</body></html>")
	})
	mux.HandleFunc("/purchase-queue/rejected", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/buy?locale=en_US", http.StatusFound)
	})
	mux.HandleFunc("/dashboard/invoices/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<html><body>Invoice INV-005318</body></html>")
	})
	mux.HandleFunc("/buy", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<html><body>buy</body></html>")
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	site := domain.Site{ID: "ppflight", Name: "PPFlight", Kind: Kind, BaseURL: server.URL}
	inst, err := provider.New(site)
	if err != nil {
		t.Fatal(err)
	}
	p := inst.(*Provider)
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	env := provider.Env{Site: site, Client: client, Session: session}
	checkout := func(token string) (domain.OrderResult, error) {
		resp := &fetch.Response{StatusCode: http.StatusSeeOther, Header: http.Header{"Location": {server.URL + "/purchase-queue/" + token}}}
		return p.checkoutResult(context.Background(), env, resp, domain.Quote{})
	}
	for _, token := range []string{"ready", "link"} {
		result, err := checkout(token)
		if err != nil || result.InvoiceID != invoice || !strings.HasSuffix(result.PayURL, "/dashboard/invoices/"+invoice) {
			t.Fatalf("%s: %+v %v", token, result, err)
		}
	}
	if polls != 3 {
		t.Fatalf("polls = %d, want 3", polls)
	}
	// 一直排队：按已下单返回，不报错（避免重复下单）。
	result, err := checkout("stuck")
	if err != nil || result.InvoiceID != "" || !strings.Contains(result.PayURL, "/purchase-queue/stuck") {
		t.Fatalf("stuck: %+v %v", result, err)
	}
	if _, err := checkout("rejected"); !errors.Is(err, provider.ErrOrderRejected) {
		t.Fatalf("rejected: %v", err)
	}
}

// 排队页 HTML 一直不变，结果只在 /status 接口里（2026-12-17 线上两单售罄被误记成已下单）。
func TestPurchaseQueueStatusAPI(t *testing.T) {
	queuePollInterval, queueWait = 10*time.Millisecond, 300*time.Millisecond
	const invoice = "401733dd-956e-4896-a74c-9a5e5ca3218a"
	queuePage := `<html><body><section data-checkout-queue data-status-url="/purchase-queue/T/status"><strong>Checking your position…</strong>
<form method="POST" action="/purchase-queue/T/continue" data-queue-continue hidden><input type="hidden" name="_token" value="csrf1"></form></section></body></html>`
	statuses := map[string][]string{
		"soldout":   {`{"state":"waiting","position":2}`, `{"state":"processing"}`, `{"state":"failed","error":"plan_capacity_unavailable","message":"This plan sold out before your turn. Please choose another plan.","retry_url":"/?pid=70"}`},
		"limit":     {`{"state":"failed","error":"plan_customer_limit_reached","message":"You have reached the purchase limit for this plan."}`},
		"attention": {`{"state":"failed","error":"queue_order_needs_attention","message":"Your order was recorded, but its invoice is not ready.","order_url":"/dashboard/orders/55"}`},
		"orderurl":  {`{"state":"processing"}`, `{"state":"complete","order_url":"/dashboard/invoices/` + invoice + `"}`},
		"continue":  {`{"state":"complete"}`},
		"login":     {`401`},
		"pending":   {`{"state":"waiting","position":9}`},
	}
	var mu sync.Mutex
	polls := map[string]int{}
	var continued url.Values
	mux := http.NewServeMux()
	mux.HandleFunc("/purchase-queue/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/purchase-queue/"), "/")
		token := parts[0]
		switch {
		case len(parts) == 1:
			_, _ = io.WriteString(w, strings.ReplaceAll(queuePage, "/T/", "/"+token+"/"))
		case parts[1] == "status":
			mu.Lock()
			seq := statuses[token]
			i := min(polls[token], len(seq)-1)
			polls[token]++
			mu.Unlock()
			if seq[i] == "401" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, seq[i])
		case parts[1] == "continue" && r.Method == http.MethodPost:
			_ = r.ParseForm()
			continued = r.PostForm
			http.Redirect(w, r, "/dashboard/invoices/"+invoice, http.StatusFound)
		}
	})
	mux.HandleFunc("/dashboard/invoices/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<html><body>Invoice</body></html>")
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	site := domain.Site{ID: "ppflight", Name: "PPFlight", Kind: Kind, BaseURL: server.URL}
	inst, err := provider.New(site)
	if err != nil {
		t.Fatal(err)
	}
	p := inst.(*Provider)
	client, _ := fetch.NewHTTPClient(5*time.Second, "")
	session, _ := fetch.NewSession(server.URL, nil, "")
	env := provider.Env{Site: site, Client: client, Session: session}
	checkout := func(token string) (domain.OrderResult, error) {
		resp := &fetch.Response{StatusCode: http.StatusSeeOther, Header: http.Header{"Location": {server.URL + "/purchase-queue/" + token}}}
		return p.checkoutResult(context.Background(), env, resp, domain.Quote{})
	}

	if _, err := checkout("soldout"); !errors.Is(err, provider.ErrOutOfStock) || !strings.Contains(err.Error(), "sold out before your turn") {
		t.Fatalf("soldout: %v", err)
	}
	if _, err := checkout("limit"); !errors.Is(err, provider.ErrOrderRejected) || errors.Is(err, provider.ErrOutOfStock) {
		t.Fatalf("limit: %v", err)
	}
	if result, err := checkout("attention"); err != nil || !strings.HasSuffix(result.PayURL, "/dashboard/orders/55") {
		t.Fatalf("attention: %+v %v", result, err)
	}
	if result, err := checkout("orderurl"); err != nil || result.InvoiceID != invoice {
		t.Fatalf("orderurl: %+v %v", result, err)
	}
	if result, err := checkout("continue"); err != nil || result.InvoiceID != invoice || continued.Get("_token") != "csrf1" {
		t.Fatalf("continue: %+v %v token=%v", result, err, continued)
	}
	if _, err := checkout("login"); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("login: %v", err)
	}
	// 到点还在排队：按已下单返回（不能重下）。
	if result, err := checkout("pending"); err != nil || result.InvoiceID != "" || !strings.Contains(result.PayURL, "/purchase-queue/pending") {
		t.Fatalf("pending: %+v %v", result, err)
	}
}
