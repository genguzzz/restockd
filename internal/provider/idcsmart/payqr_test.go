package idcsmart

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/payqr"
	"github.com/genguzzz/restockd/internal/provider"
)

func TestResolvePayQRs(t *testing.T) {
	const code = "281666040090aaaaBBBBccccDDDDeeeeFFFF"
	const checkout = "https://open-sea.alipayplus.com/api/open/v1/ac/cashier/self/codevalue/checkout.htm?codeValue=" + code
	status := "Unpaid"
	var gotPay map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok := func(data any) { _ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "data": data}) }
		switch r.URL.Path {
		case "/console/v1/gateway":
			ok(map[string]any{"list": []map[string]any{{"name": "Stripe"}, {"name": "GlobalAliPayPlus"}}})
		case "/console/v1/pay":
			_ = json.NewDecoder(r.Body).Decode(&gotPay)
			if status != "Unpaid" {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": 400, "msg": "訂單已支付"})
				return
			}
			ok(map[string]any{"html": "<a id='global_ali_pay_plus' class='el-button' href='" + checkout + "' target='_blank'>去支付</a>"})
		case "/console/v1/order/8899":
			ok(map[string]any{"order": map[string]any{"id": 8899, "status": status}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	site := domain.Site{ID: "shandun", Kind: Kind, BaseURL: srv.URL}
	inst, err := New(site)
	if err != nil {
		t.Fatal(err)
	}
	client, err := fetch.NewHTTPClient(5*time.Second, "")
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := fetch.NewSession(srv.URL, nil, "")
	env := provider.Env{Site: site, Client: client, Session: sess}
	resolver := inst.(provider.PayQRResolver)
	req := provider.PayQRRequest{Result: domain.OrderResult{OrderID: "8899", InvoiceID: "8899"}}

	if _, err := resolver.ResolvePayQRs(context.Background(), env, req); !errors.Is(err, provider.ErrSessionExpired) {
		t.Fatalf("want ErrSessionExpired without a session, got %v", err)
	}
	saveSessionJWT(sess, "jwt-token-abc")
	res, err := resolver.ResolvePayQRs(context.Background(), env, req)
	if err != nil {
		t.Fatal(err)
	}
	qrs := payqr.Normalize(res.QRs)
	if len(qrs) != 1 || qrs[0].Content != code || qrs[0].DeepLink != checkout || !qrs[0].Native || qrs[0].Kind != domain.PayQRAlipay || qrs[0].ExpiresAt.IsZero() {
		t.Fatalf("unexpected qrs: %+v", qrs)
	}
	if gotPay["gateway"] != "GlobalAliPayPlus" || gotPay["id"] != float64(8899) {
		t.Fatalf("unexpected pay request: %v", gotPay)
	}
	if png, err := payqr.EncodePNG(qrs[0].Content, 0); err != nil || len(png) == 0 {
		t.Fatalf("encode: %v", err)
	}
	status = "Paid"
	if _, err := resolver.ResolvePayQRs(context.Background(), env, req); !errors.Is(err, provider.ErrInvoicePaid) {
		t.Fatalf("want ErrInvoicePaid, got %v", err)
	}
	status = "Cancelled"
	if _, err := resolver.ResolvePayQRs(context.Background(), env, req); !errors.Is(err, provider.ErrInvoiceClosed) {
		t.Fatalf("want ErrInvoiceClosed, got %v", err)
	}
}
