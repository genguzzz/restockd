package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
	"github.com/genguzzz/restockd/internal/store"
)

const (
	// orderTimeout 包含人工验证等待时间。
	orderTimeout = 8 * time.Minute
	// retryCooldown 自动锁单失败后同一关注的冷却时间，防止每轮都打站点。
	retryCooldown = 45 * time.Second
	maxAttempts   = 3
	attemptDelay  = 1500 * time.Millisecond
)

// triggerWatches 对可下单商品的自动锁单关注异步执行锁单。
func (e *Engine) triggerWatches(site domain.Site, products map[string]domain.Product, watches []domain.Watch) {
	for _, watch := range watches {
		product, ok := products[watch.ProductID]
		if !ok || !e.shouldAutoOrder(watch, product) {
			continue
		}
		e.wg.Add(1)
		go func(watch domain.Watch, product domain.Product) {
			defer e.wg.Done()
			if _, err := e.orderWatch(e.rootCtx, site, watch, product, false, true, false); err != nil && !errors.Is(err, ErrOrderInFlight) {
				e.log.Warn("auto order failed", "watch", watch.ID, "err", err)
			}
		}(watch, product)
	}
}

// shouldAutoOrder 自动锁单的全部前置条件。
func (e *Engine) shouldAutoOrder(watch domain.Watch, product domain.Product) bool {
	if !watch.Enabled || !watch.AutoOrder || watch.AccountID == "" || !product.Stock.Status.Orderable() {
		return false
	}
	if watch.MaxOrders > 0 && watch.OrdersPlaced >= watch.MaxOrders {
		return false
	}
	if !watch.LastTriggered.IsZero() && time.Since(watch.LastTriggered) < retryCooldown {
		return false
	}
	if watch.OrderCooldownMin > 0 && !watch.LastPlaced.IsZero() && time.Since(watch.LastPlaced) < time.Duration(watch.OrderCooldownMin)*time.Minute {
		return false
	}
	return withinPriceLimit(watch, product)
}

// withinPriceLimit 价格上限按所选周期价格 × 数量判断（不含优惠）。
func withinPriceLimit(watch domain.Watch, product domain.Product) bool {
	if watch.MaxPriceCents <= 0 {
		return true
	}
	price, ok := product.PriceFor(watch.Cycle)
	if !ok {
		return false
	}
	return price.Amount.Cents*int64(max(watch.Qty, 1)) <= watch.MaxPriceCents
}

// watchSpec 关注规则的下单参数（未合并账号默认值）。
func watchSpec(watch domain.Watch, dryRun bool) domain.OrderSpec {
	return domain.OrderSpec{ProductID: watch.ProductID, Cycle: watch.Cycle, Options: watch.Options, OS: watch.OS, Hostname: watch.Hostname, Coupon: watch.Coupon, Gateway: watch.Gateway, Qty: max(watch.Qty, 1), DryRun: dryRun}
}

// withAccountDefaults 未填写的系统 / 主机名 / SSH 公钥 / 支付方式 / 优惠码回落到账号默认值。
func withAccountDefaults(spec domain.OrderSpec, account domain.Account) domain.OrderSpec {
	spec.OS = cmp.Or(spec.OS, account.Defaults.OS)
	spec.Hostname = cmp.Or(spec.Hostname, account.Defaults.Hostname)
	spec.SSHKey = cmp.Or(spec.SSHKey, account.Defaults.SSHKey)
	spec.Gateway = cmp.Or(spec.Gateway, account.Defaults.Gateway)
	spec.Coupon = cmp.Or(spec.Coupon, account.Defaults.Coupon)
	return spec
}

// orderWatch 按关注规则锁单；同一关注不并发。手动下单（非 force）做 24 小时防重，自动锁单由 MaxOrders / 失败冷却 / 成功冷却约束。
// 号池关注按顺序给出全部可用账号，首选账号出错时换下一个。
func (e *Engine) orderWatch(ctx context.Context, site domain.Site, watch domain.Watch, product domain.Product, dryRun, automatic, force bool) (domain.Order, error) {
	accounts, err := e.watchAccounts(ctx, watch)
	if err != nil {
		return domain.Order{}, err
	}
	order := domain.Order{WatchID: watch.ID, AccountID: accounts[0], ProductID: product.ID, ProductName: cmp.Or(product.Name, watch.ProductName), Spec: watchSpec(watch, dryRun)}
	return e.executeOrder(ctx, site, watchLockKey(watch.ID), order, accounts[1:], automatic, !automatic && !force)
}

func watchLockKey(watchID string) string { return "watch:" + watchID }

// executeOrder 锁单主流程：同一 lockKey 串行（TryLock，正在执行则直接返回 ErrOrderInFlight）；
// 先建订单记录，之后任何失败都经 finishOrder 落为 failed、广播并记事件（自动锁单不会静默失败）。
// order 由调用方填好关注 / 账号 / 商品与未合并账号默认值的 Spec；dedupe 时真实下单先查防重窗口（不建记录直接拒绝）。
// fallbacks 是号池里排在 order.AccountID 之后的账号，账号出错时依次换用。
func (e *Engine) executeOrder(ctx context.Context, site domain.Site, lockKey string, order domain.Order, fallbacks []string, automatic, dedupe bool) (domain.Order, error) {
	lock := e.orderLocks.Get(lockKey)
	if !lock.TryLock() {
		return domain.Order{}, ErrOrderInFlight
	}
	defer lock.Unlock()
	if dedupe && !order.Spec.DryRun {
		existing, err := e.store.LatestPlacedOrder(ctx, site.ID, order.ProductID, order.AccountID, time.Now().Add(-e.Settings().Orders.MarkTTL()))
		if err == nil {
			return domain.Order{}, &DuplicateOrderError{Existing: existing}
		}
		if !errors.Is(err, store.ErrNotFound) {
			return domain.Order{}, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, orderTimeout)
	defer cancel()
	order.ID, order.SiteID, order.Status, order.CreatedAt = newID(), site.ID, domain.OrderPending, time.Now().UTC()
	started := time.Now()
	result, err := e.placeOrder(ctx, site, &order, fallbacks, automatic)
	e.finishOrder(site, &order, result, err, started)
	return order, err
}

// placeOrder 落 pending 记录后用 order.AccountID 下单；账号出错（见 accountFailure）且还有备选账号时换下一个，
// 订单记录改记实际使用的账号。
func (e *Engine) placeOrder(ctx context.Context, site domain.Site, order *domain.Order, fallbacks []string, automatic bool) (domain.OrderResult, error) {
	if err := e.store.SaveOrder(ctx, *order); err != nil {
		return domain.OrderResult{}, err
	}
	e.bus.Publish("order", *order)
	if automatic {
		// 先记下触发时间，失败也进入冷却。
		if err := e.touchWatch(ctx, order.WatchID, false); err != nil {
			return domain.OrderResult{}, err
		}
	}
	spec := order.Spec
	for i := 0; ; i++ {
		result, err := e.placeWithAccount(ctx, site, order, automatic)
		if err == nil || i >= len(fallbacks) || !accountFailure(err) || ctx.Err() != nil {
			return result, err
		}
		e.log.Warn("order account failed, rotating pool", "order", order.ID, "site", site.ID, "account", order.AccountID, "next", fallbacks[i], "err", err)
		e.recordEvent(ctx, poolRotateEvent(site, *order, e.accountLabel(ctx, order.AccountID), e.accountLabel(ctx, fallbacks[i]), err), nil)
		if order.AccountID != "" && errors.Is(err, provider.ErrSessionExpired) {
			e.markAccountStatus(ctx, order.AccountID, domain.AccountExpired, err.Error())
		}
		order.AccountID, order.Spec = fallbacks[i], spec
	}
}

// poolRotateEvent 号池换号重试（只记事件；首选账号因此移出号池时另有通知）。
func poolRotateEvent(site domain.Site, order domain.Order, failed, next string, err error) domain.Event {
	return domain.Event{Type: domain.EventAccount, SiteID: site.ID, ProductID: order.ProductID,
		Title:  site.Name + " 号池换号: " + order.ProductName,
		Detail: "账号 " + failed + " 失败（" + err.Error() + "），改用 " + next}
}

// accountLabel 账号显示名（查不到时用 ID）。
func (e *Engine) accountLabel(ctx context.Context, id string) string {
	if account, err := e.store.GetAccount(ctx, id); err == nil && account.Label != "" {
		return account.Label
	}
	return id
}

// placeWithAccount 准备 order.AccountID 的会话并下单，瞬时错误重试；order.Spec 补上账号默认值。
func (e *Engine) placeWithAccount(ctx context.Context, site domain.Site, order *domain.Order, automatic bool) (domain.OrderResult, error) {
	// 同一账号的购物车状态在服务端共享：串行化下单，防止多条关注同时补货时互相清空购物车。
	if order.AccountID != "" {
		acctLock := e.accountOrderLocks.Get(order.AccountID)
		acctLock.Lock()
		defer acctLock.Unlock()
		if err := ctx.Err(); err != nil {
			return domain.OrderResult{}, err
		}
	}
	c, err := e.prepare(ctx, site, order.AccountID)
	if err != nil {
		return domain.OrderResult{}, fmt.Errorf("prepare: %w", err)
	}
	order.Spec = withAccountDefaults(order.Spec, *c.account)
	autoPromo := e.applyActivePromo(ctx, site, order.ProductID, &order.Spec)
	orderer, ok := c.inst.(provider.Orderer)
	if !ok {
		return domain.OrderResult{}, ErrNoOrderer
	}
	e.log.Info("order start",
		"order", order.ID,
		"site", site.ID,
		"watch", order.WatchID,
		"account", order.AccountID,
		"product", order.ProductID,
		"name", order.ProductName,
		"cycle", order.Spec.Cycle,
		"qty", order.Spec.Qty,
		"coupon", order.Spec.Coupon,
		"auto_promo", autoPromo,
		"gateway", order.Spec.Gateway,
		"os", order.Spec.OS,
		"options", order.Spec.Options,
		"auto", automatic,
		"dry_run", order.Spec.DryRun,
	)
	var result domain.OrderResult
	for attempt := 1; ; attempt++ {
		err = e.run(ctx, c, true, func() error {
			var placeErr error
			result, placeErr = orderer.PlaceOrder(ctx, c.env, order.Spec)
			return placeErr
		})
		if err != nil && autoPromo != "" && errors.Is(err, provider.ErrCouponInvalid) {
			// 自动应用的站点公开促销码不适用于该商品：回退原价下单，避免错过补货；用户手填的优惠码仍严格中止。
			e.log.Warn("auto site promo rejected for product, retrying without coupon",
				"order", order.ID,
				"site", site.ID,
				"product", order.ProductID,
				"coupon", autoPromo,
				"err", err,
			)
			autoPromo = ""
			order.Spec.Coupon = ""
			attempt = 0
			continue
		}
		if err == nil || !retryable(err) || attempt == maxAttempts {
			return result, err
		}
		e.log.Info("order attempt failed, retrying", "order", order.ID, "site", site.ID, "product", order.ProductID, "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return result, err
		case <-time.After(attemptDelay):
		}
	}
}

// applyActivePromo 当下单未指定优惠码（关注与账号默认都为空）、站点当前有生效的公开促销且商品支持优惠时，自动填入促销码并返回该码。
func (e *Engine) applyActivePromo(ctx context.Context, site domain.Site, productID string, spec *domain.OrderSpec) string {
	if spec.Coupon != "" || !site.ActivePromo.Active(time.Now()) {
		return ""
	}
	if product, err := e.store.GetProduct(ctx, site.ID, productID); err == nil && product.NoDiscount {
		return ""
	}
	spec.Coupon = site.ActivePromo.Code
	return site.ActivePromo.Code
}

// finishOrder 唯一的收尾路径：定状态、保存、广播、记事件与通知。
func (e *Engine) finishOrder(site domain.Site, order *domain.Order, result domain.OrderResult, err error, started time.Time) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(e.rootCtx), 10*time.Second)
	defer cancel()
	order.DurationMs = time.Since(started).Milliseconds()
	order.Result = result
	switch {
	case err != nil:
		order.Status = domain.OrderFailed
		order.Error = err.Error()
		if errors.Is(err, provider.ErrSessionExpired) {
			e.markAccountStatus(ctx, order.AccountID, domain.AccountExpired, err.Error())
		}
	case order.Spec.DryRun:
		order.Status = domain.OrderDryRun
	default:
		order.Status = domain.OrderPlaced
		if order.WatchID != "" {
			if touchErr := e.touchWatch(ctx, order.WatchID, true); touchErr != nil {
				e.log.Warn("update watch", "err", touchErr)
			}
		}
	}
	if saveErr := e.store.SaveOrder(ctx, *order); saveErr != nil {
		e.log.Warn("save order", "err", saveErr)
	}
	e.log.Info("order finished",
		"order", order.ID,
		"site", site.ID,
		"watch", order.WatchID,
		"account", order.AccountID,
		"product", order.ProductID,
		"name", order.ProductName,
		"status", order.Status,
		"cycle", order.Spec.Cycle,
		"coupon", order.Spec.Coupon,
		"gateway", order.Spec.Gateway,
		"total", order.Result.Total.String(),
		"order_id", order.Result.OrderID,
		"invoice_id", order.Result.InvoiceID,
		"pay_url", order.Result.PayURL,
		"duration_ms", order.DurationMs,
		"message", order.Result.Message,
		"err", order.Error,
	)
	e.bus.Publish("order", *order)
	event, message := orderNotice(site, *order)
	e.recordEvent(ctx, event, message)
}

// retryable 缺货、会话失效、验证取消 / 超时、配置错误、站点限流等不重试（限流时重试只会延长封禁）。
func retryable(err error) bool {
	var rateLimit *fetch.RateLimitError
	if errors.As(err, &rateLimit) {
		return false
	}
	for _, permanent := range []error{provider.ErrOutOfStock, provider.ErrOrderRejected, provider.ErrSessionExpired, provider.ErrNotSupported, provider.ErrCouponInvalid, provider.ErrLoginFailed,
		ErrNoAuthenticator, ErrNoCredentials, errAutoLogin, solver.ErrChallengeCancelled, context.DeadlineExceeded, context.Canceled} {
		if errors.Is(err, permanent) {
			return false
		}
	}
	return true
}

// OrderWatch 手动锁单 / 试下单；force 跳过 24 小时防重。
func (e *Engine) OrderWatch(ctx context.Context, watchID string, dryRun, force bool) (domain.Order, error) {
	site, watch, product, err := e.loadWatch(ctx, watchID)
	if err != nil {
		return domain.Order{}, err
	}
	return e.orderWatch(ctx, site, watch, product, dryRun, false, force)
}

// ProductOrderInput 不经关注规则直接下单：账号 + 下单参数（ProductID 以路径为准），未填项回落账号默认值。
type ProductOrderInput struct {
	AccountID string `json:"account_id"`
	// Force 跳过 24 小时防重。
	Force bool `json:"force"`
	domain.OrderSpec
}

// OrderProduct 直接对某商品锁单 / 试下单；同一站点 + 商品 + 账号不并发，真实下单做 24 小时防重（Force 除外）。
func (e *Engine) OrderProduct(ctx context.Context, siteID, productID string, input ProductOrderInput) (domain.Order, error) {
	site, err := e.store.GetSite(ctx, siteID)
	if err != nil {
		return domain.Order{}, err
	}
	product, err := e.store.GetProduct(ctx, siteID, productID)
	if err != nil {
		return domain.Order{}, err
	}
	if input.AccountID == "" {
		return domain.Order{}, invalidf("account_id is required")
	}
	account, err := e.store.GetAccount(ctx, input.AccountID)
	if err != nil {
		return domain.Order{}, tagged{err: fmt.Errorf("account %s: %w", input.AccountID, err), tag: ErrInvalid}
	}
	if account.SiteID != site.ID {
		return domain.Order{}, invalidf("account belongs to another site")
	}
	spec := input.OrderSpec
	spec.ProductID, spec.Cycle, spec.Qty = productID, cmp.Or(spec.Cycle, domain.CycleMonthly), max(spec.Qty, 1)
	if _, ok := product.PriceFor(spec.Cycle); !ok && len(product.Prices) > 0 {
		return domain.Order{}, invalidf("cycle %s is not offered for this product", spec.Cycle)
	}
	order := domain.Order{AccountID: account.ID, ProductID: productID, ProductName: product.Name, Spec: spec}
	return e.executeOrder(ctx, site, "product:"+site.ID+"/"+productID+"/"+account.ID, order, nil, false, !input.Force)
}

// QuoteWatch 算价（校验优惠码）。
func (e *Engine) QuoteWatch(ctx context.Context, watchID string) (domain.Quote, error) {
	ctx, cancel := context.WithTimeout(ctx, e.interactiveTimeout())
	defer cancel()
	site, watch, _, err := e.loadWatch(ctx, watchID)
	if err != nil {
		return domain.Quote{}, err
	}
	accounts, err := e.watchAccounts(ctx, watch)
	if err != nil {
		return domain.Quote{}, err
	}
	acctLock := e.accountOrderLocks.Get(accounts[0])
	acctLock.Lock()
	defer acctLock.Unlock()
	if err := ctx.Err(); err != nil {
		return domain.Quote{}, err
	}
	c, err := e.prepare(ctx, site, accounts[0])
	if err != nil {
		return domain.Quote{}, err
	}
	orderer, ok := c.inst.(provider.Orderer)
	if !ok {
		return domain.Quote{}, ErrNoOrderer
	}
	spec := withAccountDefaults(watchSpec(watch, true), *c.account)
	autoPromo := e.applyActivePromo(ctx, site, watch.ProductID, &spec)
	var quote domain.Quote
	err = e.run(ctx, c, true, func() error {
		var quoteErr error
		quote, quoteErr = orderer.Quote(ctx, c.env, spec)
		return quoteErr
	})
	e.log.Info("quote watch",
		"site", site.ID,
		"watch", watch.ID,
		"product", watch.ProductID,
		"cycle", spec.Cycle,
		"coupon", spec.Coupon,
		"auto_promo", autoPromo,
		"subtotal", quote.Subtotal.String(),
		"discount", quote.Discount.String(),
		"total", quote.Total.String(),
		"coupon_valid", quote.CouponValid,
		"message", quote.Message,
		"err", err,
	)
	return quote, err
}

func (e *Engine) loadWatch(ctx context.Context, watchID string) (domain.Site, domain.Watch, domain.Product, error) {
	watch, err := e.store.GetWatch(ctx, watchID)
	if err != nil {
		return domain.Site{}, domain.Watch{}, domain.Product{}, err
	}
	site, err := e.store.GetSite(ctx, watch.SiteID)
	if err != nil {
		return domain.Site{}, domain.Watch{}, domain.Product{}, err
	}
	product, err := e.store.GetProduct(ctx, site.ID, watch.ProductID)
	if err != nil {
		product = domain.Product{ID: watch.ProductID, Name: watch.ProductName}
	}
	return site, watch, product, nil
}
