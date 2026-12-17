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
	"github.com/genguzzz/restockd/internal/store"
)

const payQRResolveTimeout = 55 * time.Second

// orderOpLockKey 订单级互斥锁键：取消订单与二维码写库共用，防止已取消的订单被写回 placed。
func orderOpLockKey(orderID string) string { return "order:" + orderID }

// payQRLockKey 同一订单同时只允许一次手动刷新；刷新要访问站点，不占用 orderOpLockKey，以免挡住取消订单和自动提码写库。
func payQRLockKey(orderID string) string { return "payqr:" + orderID }

// needsPayQREnrich 只有已下单、未付清、有账号会话的订单才去站点提取二维码。
func needsPayQREnrich(order domain.Order) bool {
	return order.Status == domain.OrderPlaced && !order.Result.Paid && order.AccountID != ""
}

// canResolvePayQRs 站点的 provider 能从账单页 / 收银台提取二维码。
func (e *Engine) canResolvePayQRs(site domain.Site) bool {
	inst, err := e.providerFor(site)
	if err != nil {
		return false
	}
	_, ok := inst.(provider.PayQRResolver)
	return ok
}

// enrichOrderPayQRs 锁单成功后尽力从站点账单页 / 收银台提取支付二维码（带独立超时），写库并广播。
// cancelled 表示提码期间订单已被用户取消，调用方不再推送付款通知；closed 表示站点已关闭账单，通知不能再催付款。
func (e *Engine) enrichOrderPayQRs(ctx context.Context, site domain.Site, order *domain.Order) (cancelled, closed bool) {
	if !needsPayQREnrich(*order) {
		return false, false
	}
	resolveCtx, cancel := context.WithTimeout(ctx, payQRResolveTimeout)
	defer cancel()
	res, err := e.resolveOrderPayQRs(resolveCtx, site, *order, "")
	if err != nil && !errors.Is(err, provider.ErrNotSupported) {
		e.log.Warn("resolve order pay qr failed, keeping fallback", "order", order.ID, "site", site.ID, "invoice", order.Result.InvoiceID, "err", err)
	}

	closed = errors.Is(err, provider.ErrInvoiceClosed)

	lock := e.orderLocks.Get(orderOpLockKey(order.ID))
	lock.Lock()
	defer lock.Unlock()
	storeCtx, storeCancel := e.payQRStoreCtx()
	defer storeCancel()
	latest, getErr := e.store.GetOrder(storeCtx, order.ID)
	switch {
	case getErr == nil && latest.Status == domain.OrderCancelled:
		*order = latest
		return true, closed
	case getErr == nil && latest.Status == domain.OrderPlaced:
		refreshed := !sameQRs(latest.Result.PayQRs, order.Result.PayQRs)
		*order = latest
		if latest.Result.Paid || (refreshed && !errors.Is(err, provider.ErrInvoicePaid)) {
			return false, closed // 用户在提码期间手动刷新过，以那次的结果为准
		}
	case getErr != nil && !errors.Is(getErr, store.ErrNotFound):
		// 读不到库里的状态就不写，免得覆盖取消；通知仍用内存里的订单。
		e.log.Warn("reload order before saving pay qr", "order", order.ID, "err", getErr)
		applyPayQRs(order, res, err)
		return false, closed
	default:
		// 库里还不是 placed：锁单后的第一次保存失败了，下面再存一次，通知照发。
	}
	applyPayQRs(order, res, err)
	if err := e.store.SaveOrder(storeCtx, *order); err != nil {
		e.log.Warn("save order pay qr", "order", order.ID, "err", err)
	}
	e.bus.Publish("order", *order)
	return false, closed
}

func (e *Engine) payQRStoreCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(e.rootCtx), 10*time.Second)
}

// applyPayQRs 把提码结果并入订单。
func applyPayQRs(order *domain.Order, res provider.PayQRResolution, err error) {
	order.Result.InvoiceID = cmp.Or(order.Result.InvoiceID, res.InvoiceID)
	if errors.Is(err, provider.ErrInvoicePaid) {
		order.Result.Paid, order.Result.PayQRs = true, nil
		return
	}
	if len(res.QRs) > 0 {
		order.Result.PayQRs = keepQRAge(res.QRs, order.Result.PayQRs)
	}
}

// keepQRAge 站点返回的还是原来那张码时，沿用原来的获取时间和有效期：重新读一遍不会让码延期。
func keepQRAge(next, prev []domain.PayQR) []domain.PayQR {
	out := slices.Clone(next)
	for i := range out {
		j := slices.IndexFunc(prev, func(qr domain.PayQR) bool { return qr.Content == out[i].Content })
		if j < 0 || prev[j].ExpiresAt.IsZero() {
			continue
		}
		out[i].FetchedAt = prev[j].FetchedAt
		if out[i].ExpiresAt.IsZero() || prev[j].ExpiresAt.Before(out[i].ExpiresAt) {
			out[i].ExpiresAt = prev[j].ExpiresAt
		}
	}
	return out
}

func sameQRs(a, b []domain.PayQR) bool {
	return slices.EqualFunc(a, b, func(x, y domain.PayQR) bool {
		return x.Content == y.Content && x.FetchedAt.Equal(y.FetchedAt)
	})
}

func hasNativeQR(qrs []domain.PayQR) bool {
	return slices.ContainsFunc(qrs, func(qr domain.PayQR) bool { return qr.Native })
}

func hasLiveNativeQR(qrs []domain.PayQR, now time.Time) bool {
	return slices.ContainsFunc(qrs, func(qr domain.PayQR) bool {
		return qr.Native && (qr.ExpiresAt.IsZero() || qr.ExpiresAt.After(now))
	})
}

// RefreshOrderPayQRs 手动刷新或按指定支付方式（如 antom_alipay_cn / qianjimiao.wechat / qianjimiao.alipay）重新提取订单支付二维码。
// 站点上已付清时把订单标为已付清并返回。
func (e *Engine) RefreshOrderPayQRs(ctx context.Context, orderID, gateway string) (domain.Order, error) {
	refreshLock := e.orderLocks.Get(payQRLockKey(orderID))
	if !refreshLock.TryLock() {
		return domain.Order{}, ErrOrderInFlight
	}
	defer refreshLock.Unlock()

	order, err := e.payableOrder(ctx, orderID)
	if err != nil {
		return order, err
	}
	site, err := e.store.GetSite(ctx, order.SiteID)
	if err != nil {
		return order, err
	}
	gateway = strings.TrimSpace(gateway)

	var res provider.PayQRResolution
	var resolveErr error
	if order.AccountID != "" {
		resolveCtx, cancel := context.WithTimeout(ctx, e.interactiveTimeout())
		defer cancel()
		res, resolveErr = e.resolveOrderPayQRs(resolveCtx, site, order, gateway)
		if resolveErr != nil && !errors.Is(resolveErr, provider.ErrNotSupported) && !errors.Is(resolveErr, provider.ErrInvoicePaid) {
			return order, resolveErr
		}
	}

	lock := e.orderLocks.Get(orderOpLockKey(orderID))
	lock.Lock()
	defer lock.Unlock()
	storeCtx, storeCancel := e.payQRStoreCtx()
	defer storeCancel()
	// 提码期间订单可能已被取消，或自动提码已写入，重新读取再合并。
	if order, err = e.payableOrder(storeCtx, orderID); err != nil {
		return order, err
	}
	if hasLiveNativeQR(order.Result.PayQRs, time.Now()) && !hasNativeQR(res.QRs) && (gateway == "" || !slices.ContainsFunc(res.QRs, func(qr domain.PayQR) bool { return qr.Kind != domain.PayQRInvoice })) {
		res.QRs = nil // 没取到新的扫码串，只有网页链接：保留还能用的原生码
	}
	applyPayQRs(&order, res, resolveErr)
	if !order.Result.Paid && len(order.Result.PayQRs) == 0 {
		order.Result.PayQRs = payqr.FallbackFromPayURL(order.Result.PayURL, site.BaseURL, cmp.Or(gateway, order.Spec.Gateway))
		if len(order.Result.PayQRs) == 0 {
			return order, invalidf("order %s has no payment url or qr code available", order.ID)
		}
	}
	if err := e.store.SaveOrder(storeCtx, order); err != nil {
		return order, err
	}
	e.bus.Publish("order", order)
	return order, nil
}

// payableOrder 读取订单并确认它仍待付款。
func (e *Engine) payableOrder(ctx context.Context, orderID string) (domain.Order, error) {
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
	return order, nil
}

// knownInvoiceIDs 同站点其他订单已记录的账单号。
func (e *Engine) knownInvoiceIDs(ctx context.Context, order domain.Order) ([]string, error) {
	orders, err := e.store.ListOrders(ctx, 500)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, other := range orders {
		if other.ID != order.ID && other.SiteID == order.SiteID && other.Result.InvoiceID != "" {
			ids = append(ids, other.Result.InvoiceID)
		}
	}
	return ids, nil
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
	req := provider.PayQRRequest{
		Result:       order.Result,
		Gateway:      gateway,
		OrderGateway: order.Spec.Gateway,
		PlacedFrom:   order.CreatedAt,
		PlacedTo:     order.CreatedAt.Add(time.Duration(order.DurationMs) * time.Millisecond),
	}
	if order.Result.InvoiceID == "" {
		if req.KnownInvoiceIDs, err = e.knownInvoiceIDs(ctx, order); err != nil {
			return provider.PayQRResolution{}, err
		}
	}
	err = e.run(ctx, c, true, func() error {
		var resolveErr error
		res, resolveErr = resolver.ResolvePayQRs(ctx, c.env, req)
		return resolveErr
	})
	if err != nil {
		return provider.PayQRResolution{InvoiceID: res.InvoiceID}, fmt.Errorf("resolve pay qr: %w", err)
	}
	res.QRs = payqr.Normalize(res.QRs)
	return res, nil
}
