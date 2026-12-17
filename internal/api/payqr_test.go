package api

import (
	"bytes"
	"context"
	"image/png"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
)

func TestOrderPayQRPNGAndRefreshEndpoints(t *testing.T) {
	ts := newTestServer(t)
	ctx := context.Background()
	order := domain.Order{
		ID:          "ord-qr-1",
		SiteID:      "dmit",
		ProductID:   "183",
		ProductName: "LAX.Pro.WEE",
		Status:      domain.OrderPlaced,
		CreatedAt:   time.Now().UTC(),
		Result: domain.OrderResult{
			InvoiceID: "1001",
			PayURL:    "https://www.dmit.io/viewinvoice.php?id=1001",
			PayQRs: []domain.PayQR{{
				Kind:    domain.PayQRAlipay,
				Label:   "支付宝扫码",
				Content: "https://qr.alipay.com/bax_api_test",
				Native:  true,
			}},
		},
	}
	if err := ts.store.SaveOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	if err := ts.store.SaveSite(ctx, domain.Site{ID: "dmit", Kind: "usvps24", Name: "DMIT", BaseURL: "https://www.dmit.io", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	// 1. 未登录必须返回 401
	resp, err := ts.client.Get(ts.http.URL + "/api/orders/ord-qr-1/pay-qr.png")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated png, got %d", resp.StatusCode)
	}

	// 2. 登录后返回有效 PNG 及安全头
	loginResp, _, _ := ts.do(http.MethodPost, "/api/login", `{"password":"pw"}`)
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: %d", loginResp.StatusCode)
	}
	for _, c := range loginResp.Cookies() {
		if c.Name == sessionCookie {
			ts.cookie = c
		}
	}

	req, _ := http.NewRequest(http.MethodGet, ts.http.URL+"/api/orders/ord-qr-1/pay-qr.png?index=0&size=256", nil)
	req.AddCookie(ts.cookie)
	pngResp, err := ts.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(pngResp.Body)
	pngResp.Body.Close()
	if pngResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", pngResp.StatusCode, string(raw))
	}
	if ct := pngResp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("expected image/png, got %q", ct)
	}
	if csp := pngResp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("missing strict CSP header: %q", csp)
	}
	if _, err := png.Decode(bytes.NewReader(raw)); err != nil {
		t.Fatalf("invalid png response: %v", err)
	}

	// 3. 非法 index / size 返回 400；越界 index 返回 404
	for _, query := range []string{"index=abc", "index=-1", "size=9999", "size=10"} {
		badReq, _ := http.NewRequest(http.MethodGet, ts.http.URL+"/api/orders/ord-qr-1/pay-qr.png?"+query, nil)
		badReq.AddCookie(ts.cookie)
		badResp, err := ts.client.Do(badReq)
		if err != nil {
			t.Fatal(err)
		}
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("query %s: expected 400, got %d", query, badResp.StatusCode)
		}
	}

	req404, _ := http.NewRequest(http.MethodGet, ts.http.URL+"/api/orders/ord-qr-1/pay-qr.png?index=9", nil)
	req404.AddCookie(ts.cookie)
	resp404, err := ts.client.Do(req404)
	if err != nil {
		t.Fatal(err)
	}
	resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for out-of-range index, got %d", resp404.StatusCode)
	}

	// 4. POST /api/orders/{id}/pay-qr 支持 Chunked 空体（ContentLength == -1）且不覆盖已有原生码
	chunkedReq, _ := http.NewRequest(http.MethodPost, ts.http.URL+"/api/orders/ord-qr-1/pay-qr", io.NopCloser(strings.NewReader("   ")))
	chunkedReq.ContentLength = -1
	chunkedReq.AddCookie(ts.cookie)
	chunkedResp, err := ts.client.Do(chunkedReq)
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(chunkedResp.Body)
	chunkedResp.Body.Close()
	if chunkedResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for chunked empty body, got %d: %s", chunkedResp.StatusCode, string(bodyBytes))
	}
	if !strings.Contains(string(bodyBytes), "https://qr.alipay.com/bax_api_test") {
		t.Fatalf("existing native qr must be preserved: %s", string(bodyBytes))
	}
}
