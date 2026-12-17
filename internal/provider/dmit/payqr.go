package dmit

import (
	"context"

	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/provider/whmcs"
)

var _ provider.PayQRResolver = (*Provider)(nil)

// ResolvePayQRs 实现 provider.PayQRResolver：访问 DMIT WHMCS 账单页，
// 优先切换并展开 antom_alipay_cn 提取支付宝扫码串 / Antom 收银台直链，兜底回落 Stripe 直链或账单页。
func (p *Provider) ResolvePayQRs(ctx context.Context, env provider.Env, req provider.PayQRRequest) (provider.PayQRResolution, error) {
	return whmcs.ResolveInvoicePayQRs(ctx, env, p.baseURL, req, "language=english")
}
