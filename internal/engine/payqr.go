package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/payqr"
	"github.com/genguzzz/restockd/internal/provider"
)

const payQRResolveTimeout = 55 * time.Second

// orderOpLockKey 订单级互斥锁键：CancelOrder、RefreshOrderPayQRs 与锁单后 enrichOrderPayQRs 写库共用，
// 防止已取消订单被后台提码复活，或用户手动切换的新二维码被旧提码覆盖。
func orderOpLockKey(orderID string) string { return "order:" + orderID }

// enrichOrderPayQRs 锁单成功后尽力从站点账单页 / 收银台提取支付二维码（带独立超时），写库并广播。
// 写库与取消订单共用订单级锁；返回 true 表示提码期间订单已被用户取消，调用方不再推送付款通知。
func (e *Engine) enrichOrderPayQRs(ctx context.Context, site domain.Site, order *domain.Order) (cancelled bool) {
	if order.Status != domain.OrderPlaced || order.Result.Paid || order.AccountID == "" {
		return false
	}
	resolveCtx, cancel := context.WithTimeout(ctx, payQRResolveTimeout)
	defer cancel()
	res, err := e.resolveOrderPayQRs(resolveCtx, site, *order, "")
	if err != nil && !errors.Is(err, provider.ErrNotSupported) {
		e.log.Warn("resolve order pay qr failed, keeping fallback", "order", order.ID, "site", site.ID, "invoice", order.Result.InvoiceID, "err", err)
	}

	lock := e.orderLocks.Get(orderOpLockKey(order.ID))
	lock.Lock()
	defer lock.Unlock()
	storeCtx, storeCancel := context.WithTimeout(context.WithoutCancel(e.rootCtx), 10*time.Second)
	defer storeCancel()
	if latest, getErr := e.store.GetOrder(storeCtx, order.ID); getErr == nil {
		manual := hasNewerManualQRs(latest.Result.PayQRs, order.Result.PayQRs)
		*order = latest
		if latest.Status != domain.OrderPlaced {
			return true
		}
		if manual {
			return false // 用户在提码期间手动刷新出了二维码，不覆盖
		}
	}
	if err != nil || (len(res.QRs) == 0 && res.InvoiceID == "") {
		return false
	}
	if order.Result.InvoiceID == "" {
		order.Result.InvoiceID = res.InvoiceID
	}
	if len(res.QRs) > 0 {
		order.Result.PayQRs = res.QRs
	}
	if err := e.store.SaveOrder(storeCtx, *order); err != nil {
		e.log.Warn("save order pay qr", "order", order.ID, "err", err)
	}
	e.bus.Publish("order", *order)
	return false
}

// hasNewerManualQRs 提码前只有兜底码、库里却已有原生码，说明用户期间手动刷新成功。
func hasNewerManualQRs(latest, initial []domain.PayQR) bool {
	native := func(qr domain.PayQR) bool { return qr.Native }
	return slices.ContainsFunc(latest, native) && !slices.ContainsFunc(initial, native)
}

// RefreshOrderPayQRs 手动刷新或按指定支付方式（如 antom_alipay_cn / qianjimiao.wechat / qianjimiao.alipay）重新提取订单支付二维码。
func (e *Engine) RefreshOrderPayQRs(ctx context.Context, orderID, gateway string) (domain.Order, error) {
	lock := e.orderLocks.Get(orderOpLockKey(orderID))
	if !lock.TryLock() {
		return domain.Order{}, ErrOrderInFlight
	}
	defer lock.Unlock()

	order, err := e.store.GetOrder(ctx, orderID)
	if err != nil {
		return domain.Order{}, err
	}
	if order.Status != domain.OrderPlaced {
		return order, invalidf("only placed orders can refresh payment QR codes (status %s)", order.Status)
	}
	if order.Result.Paid {
		return order, invalidf("order %s is already paid", order.ID)
	}
	site, err := e.store.GetSite(ctx, order.SiteID)
	if err != nil {
		return order, err
	}
	gateway = strings.TrimSpace(gateway)

	var res provider.PayQRResolution
	if order.AccountID != "" {
		resolveCtx, cancel := context.WithTimeout(ctx, e.interactiveTimeout())
		defer cancel()
		res, err = e.resolveOrderPayQRs(resolveCtx, site, order, gateway)
		if err != nil && !errors.Is(err, provider.ErrNotSupported) {
			return order, err
		}
	}

	if res.InvoiceID != "" && order.Result.InvoiceID == "" {
		order.Result.InvoiceID = res.InvoiceID
	}
	switch {
	case len(res.QRs) > 0:
		order.Result.PayQRs = res.QRs
	case len(order.Result.PayQRs) == 0:
		// 仅在订单原本没有二维码时才写兜底码，绝不覆盖已有原生扫码串
		order.Result.PayQRs = payqr.FallbackFromPayURL(order.Result.PayURL, site.BaseURL, cmp.Or(gateway, order.Spec.Gateway))
	}
	if len(order.Result.PayQRs) == 0 {
		return order, invalidf("order %s has no payment url or qr code available", order.ID)
	}

	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(e.rootCtx), 10*time.Second)
	defer saveCancel()
	if err := e.store.SaveOrder(saveCtx, order); err != nil {
		return order, err
	}
	e.bus.Publish("order", order)
	return order, nil
}

func (e *Engine) resolveOrderPayQRs(ctx context.Context, site domain.Site, order domain.Order, gateway string) (provider.PayQRResolution, error) {
	c, err := e.prepare(ctx, site, order.AccountID)
	if err != nil {
		return provider.PayQRResolution{}, err
	}
	resolver, ok := c.inst.(provider.PayQRResolver)
	if !ok {
		return provider.PayQRResolution{}, provider.ErrNotSupported
	}
	var res provider.PayQRResolution
	req := provider.PayQRRequest{Result: order.Result, Gateway: gateway, OrderGateway: order.Spec.Gateway}
	err = e.run(ctx, c, true, func() error {
		var resolveErr error
		res, resolveErr = resolver.ResolvePayQRs(ctx, c.env, req)
		return resolveErr
	})
	if err != nil {
		return provider.PayQRResolution{}, fmt.Errorf("resolve pay qr: %w", err)
	}
	res.QRs = payqr.Normalize(res.QRs)
	return res, nil
}
