package idcsmart

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/payqr"
	"github.com/genguzzz/restockd/internal/provider"
)

var _ provider.PayQRResolver = (*Provider)(nil)

var payHrefPattern = regexp.MustCompile(`(?i)<a\b[^>]*\bhref\s*=\s*["'](https?://[^"']+)["']`)

// ResolvePayQRs 实现 provider.PayQRResolver：POST /console/v1/pay 对已有订单发起支付（不扣款、不建新订单），
// 从返回的按钮 HTML 里取付款码。未指定支付方式时选支付宝。
func (p *Provider) ResolvePayQRs(ctx context.Context, env provider.Env, req provider.PayQRRequest) (provider.PayQRResolution, error) {
	orderID := strings.TrimSpace(cmp.Or(req.Result.InvoiceID, req.Result.OrderID))
	if orderID == "" {
		return provider.PayQRResolution{}, nil
	}
	if sessionJWT(env.Session) == "" {
		return provider.PayQRResolution{}, provider.ErrSessionExpired
	}
	gateway := cmp.Or(strings.TrimSpace(req.Gateway), strings.TrimSpace(req.OrderGateway))
	if gateway == "" {
		for _, name := range p.ensureGateways(ctx, env) {
			if strings.Contains(strings.ToLower(name), "alipay") {
				gateway = name
				break
			}
		}
	}
	if gateway == "" {
		return provider.PayQRResolution{InvoiceID: orderID}, nil
	}
	var pay struct {
		HTML string `json:"html"`
	}
	err := p.call(ctx, env, http.MethodPost, "/console/v1/pay", map[string]any{"id": json.Number(orderID), "gateway": gateway}, &pay, true)
	if err != nil {
		if errors.Is(err, provider.ErrSessionExpired) {
			return provider.PayQRResolution{InvoiceID: orderID}, err
		}
		return provider.PayQRResolution{InvoiceID: orderID}, cmp.Or(p.closedOrderErr(ctx, env, orderID), fmt.Errorf("pay order %s with %s: %w", orderID, gateway, err))
	}
	now := time.Now()
	res := provider.PayQRResolution{InvoiceID: orderID}
	if m := payHrefPattern.FindStringSubmatch(pay.HTML); m != nil {
		if qr, ok := payqr.FromAlipayPlusCheckout(m[1], gateway, now); ok {
			res.QRs = append(res.QRs, qr)
			return res, nil
		}
	}
	res.QRs = payqr.ExtractFromResponse(p.baseURL+"/finance.htm", []byte(pay.HTML), p.baseURL, gateway)
	return res, nil
}

// closedOrderErr 发起支付被拒后查订单状态：已付清 / 已取消时返回对应错误，查不到或仍待付款返回 nil。
func (p *Provider) closedOrderErr(ctx context.Context, env provider.Env, orderID string) error {
	var detail struct {
		Order struct {
			Status string `json:"status"`
		} `json:"order"`
	}
	if err := p.call(ctx, env, http.MethodGet, "/console/v1/order/"+orderID, nil, &detail, true); err != nil {
		return nil
	}
	switch strings.ToLower(detail.Order.Status) {
	case "paid":
		return fmt.Errorf("%w: order %s", provider.ErrInvoicePaid, orderID)
	case "cancelled", "refunded":
		return fmt.Errorf("%w: order %s is %s", provider.ErrInvoiceClosed, orderID, detail.Order.Status)
	}
	return nil
}
