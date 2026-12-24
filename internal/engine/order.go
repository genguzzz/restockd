package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/payqr"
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

// isPoolWatch 判断关注是否使用号池轮换模式（单槽位，账号出错自动换号池下一个）。
func isPoolWatch(watch domain.Watch) bool {
	accounts := watch.EffectiveAccounts()
	return len(accounts) == 1 && accounts[0] == domain.PoolAccount
}

// triggerWatches 对可下单商品的自动锁单关注异步执行锁单；
// 号池关注走故障轮换；配置了多个具体账号时并行抢单并按出口池分配代理。
func (e *Engine) triggerWatches(site domain.Site, products map[string]domain.Product, watches []domain.Watch) {
	dispatched := map[string]string{}
	rank := 0
	for _, watch := range sortWatchesByPrice(watches, products) {
		product, ok := products[watch.ProductID]
		if !ok || !e.shouldAutoOrder(watch, product) || e.phantoms.held(site.ID, product.ID, time.Now()) {
			continue
		}
		// 同一商品、同一账号组的重复关注（误建两条一样的）同一轮只下一单。
		key := duplicateWatchKey(watch)
		if first, dup := dispatched[key]; dup {
			e.log.Info("skip duplicate auto order watch", "site", site.ID, "watch", watch.ID, "same_as", first, "product", product.ID)
			continue
		}
		dispatched[key] = watch.ID
		delay := time.Duration(rank) * dispatchStagger
		rank++
		if isPoolWatch(watch) {
			e.wg.Add(1)
			go func(watch domain.Watch, product domain.Product) {
				defer e.wg.Done()
				if !e.sleepRoot(delay) {
					return
				}
				if _, err := e.orderWatchPool(e.rootCtx, site, watch, product, false, true, false); err != nil && !errors.Is(err, ErrOrderInFlight) {
					e.log.Warn("auto order failed", "watch", watch.ID, "err", err)
				}
			}(watch, product)
			continue
		}
		accounts := selectAutoOrderAccounts(watch)
		if len(accounts) == 0 {
			continue
		}
		if len(accounts) > 1 {
			e.log.Info("parallel auto order dispatch",
				"site", site.ID,
				"watch", watch.ID,
				"product", product.ID,
				"parallelism", len(accounts),
				"accounts", accounts,
				"egress", watch.Egress,
			)
		}
		for i, accountID := range accounts {
			e.wg.Add(1)
			go func(watch domain.Watch, product domain.Product, accountID string, routeIndex int) {
				defer e.wg.Done()
				if !e.sleepRoot(delay) {
					return
				}
				if _, err := e.orderWatchAccount(e.rootCtx, site, watch, product, accountID, routeIndex, false, true, false); err != nil && !errors.Is(err, ErrOrderInFlight) {
					e.log.Warn("auto order failed", "watch", watch.ID, "account", accountID, "err", err)
				}
			}(watch, product, accountID, i)
		}
	}
}

// dispatchStagger 同一轮多个关注同时可下单时，按价格从低到高依次发出、每单间隔这么久，之后各自并行。
// 同一商品的多个配置可能共用库存（如魔方云 DE 9929 四个配置共用商品 10 的 qty）：便宜的先到站点先成交；
// 库存独立时这点间隔几乎不影响。
var dispatchStagger = 150 * time.Millisecond

// sortWatchesByPrice 按月付价格（没有月付用关注周期的价格）× 数量从低到高排序，查不到价格的排最后，同价保持原顺序。
func sortWatchesByPrice(watches []domain.Watch, products map[string]domain.Product) []domain.Watch {
	price := func(watch domain.Watch) int64 {
		product, ok := products[watch.ProductID]
		if !ok {
			return math.MaxInt64
		}
		p, ok := product.PriceFor(domain.CycleMonthly)
		if !ok {
			if p, ok = product.PriceFor(watch.Cycle); !ok {
				return math.MaxInt64
			}
		}
		return p.Amount.Cents * int64(max(watch.Qty, 1))
	}
	sorted := slices.Clone(watches)
	slices.SortStableFunc(sorted, func(a, b domain.Watch) int { return cmp.Compare(price(a), price(b)) })
	return sorted
}

// sleepRoot 等待 d，引擎关闭时提前返回 false。
func (e *Engine) sleepRoot(d time.Duration) bool {
	if d <= 0 {
		return true
	}
	select {
	case <-e.rootCtx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// duplicateWatchKey 判定重复关注：商品、账号组与下单规格（周期 / 数量 / 配置 / 系统）都相同。
func duplicateWatchKey(watch domain.Watch) string {
	options := make([]string, 0, len(watch.Options))
	for k, v := range watch.Options {
		options = append(options, k+"="+v)
	}
	slices.Sort(options)
	return strings.Join([]string{watch.ProductID, strings.Join(watch.EffectiveAccounts(), ","), string(watch.Cycle), strconv.Itoa(max(watch.Qty, 1)), watch.OS, strings.Join(options, "&")}, "|")
}

// selectAutoOrderAccounts 返回本轮自动锁单要并行派发的账号：
// 若设置了 MaxOrders 且剩余额度少于账号数，按已锁单数轮转截取对应数量的账号，严格不超额。
func selectAutoOrderAccounts(watch domain.Watch) []string {
	accounts := watch.EffectiveAccounts()
	if len(accounts) == 0 {
		return nil
	}
	if watch.MaxOrders <= 0 {
		return accounts
	}
	remaining := watch.MaxOrders - watch.OrdersPlaced
	if remaining <= 0 {
		return nil
	}
	if remaining >= len(accounts) {
		return accounts
	}
	start := watch.OrdersPlaced % len(accounts)
	out := make([]string, 0, remaining)
	for i := 0; i < remaining; i++ {
		out = append(out, accounts[(start+i)%len(accounts)])
	}
	return out
}

// shouldAutoOrder 自动锁单的全部前置条件。
func (e *Engine) shouldAutoOrder(watch domain.Watch, product domain.Product) bool {
	if !watch.Enabled || !watch.AutoOrder || len(watch.EffectiveAccounts()) == 0 || !product.Stock.Status.Orderable() {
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

// orderWatchPool 号池关注锁单：按顺序给出全部可用账号，首选账号出错时轮换下一个。
func (e *Engine) orderWatchPool(ctx context.Context, site domain.Site, watch domain.Watch, product domain.Product, dryRun, automatic, force bool) (domain.Order, error) {
	accounts, err := e.watchAccounts(ctx, watch)
	if err != nil {
		return domain.Order{}, err
	}
	order := domain.Order{WatchID: watch.ID, AccountID: accounts[0], ProductID: product.ID, ProductName: cmp.Or(product.Name, watch.ProductName), Spec: watchSpec(watch, dryRun)}
	return e.executeOrder(ctx, site, watchLockKey(watch.ID, ""), order, accounts[1:], watch.Egress, 0, automatic, !automatic && !force)
}

// orderWatchAccount 按关注规则为单个具体账号执行锁单；同一「关注+账号」不并发，routeIndex 决定其在出口池中的主代理。
// 账号被标记为需在站点上手动处理（如验证手机号）时直接返回，不建订单、不去站点碰壁。
func (e *Engine) orderWatchAccount(ctx context.Context, site domain.Site, watch domain.Watch, product domain.Product, accountID string, routeIndex int, dryRun, automatic, force bool) (domain.Order, error) {
	if account, err := e.store.GetAccount(ctx, accountID); err == nil && account.ActionRequired != "" {
		return domain.Order{}, fmt.Errorf("%w: %s: %s", provider.ErrAccountAction, account.Label, account.ActionRequired)
	}
	order := domain.Order{WatchID: watch.ID, AccountID: accountID, ProductID: product.ID, ProductName: cmp.Or(product.Name, watch.ProductName), Spec: watchSpec(watch, dryRun)}
	return e.executeOrder(ctx, site, watchLockKey(watch.ID, accountID), order, nil, watch.Egress, routeIndex, automatic, !automatic && !force)
}

func watchLockKey(watchID, accountID string) string {
	if accountID == "" {
		return "watch:" + watchID
	}
	return "watch:" + watchID + ":" + accountID
}

// executeOrder 锁单主流程：同一 lockKey 串行（TryLock，正在执行则直接返回 ErrOrderInFlight）；
// 先建订单记录，之后任何失败都经 finishOrder 落为 failed、广播并记事件（自动锁单不会静默失败）。
// order 由调用方填好关注 / 账号 / 商品与未合并账号默认值的 Spec；dedupe 时真实下单先查防重窗口（不建记录直接拒绝）。
// fallbacks 是号池里排在 order.AccountID 之后的账号，账号出错时依次换用；egressPool 与 routeIndex 决定主代理与回退链。
func (e *Engine) executeOrder(ctx context.Context, site domain.Site, lockKey string, order domain.Order, fallbacks []string, egressPool []string, routeIndex int, automatic, dedupe bool) (domain.Order, error) {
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
	_, primaryEgress := e.clientForEgress(site, egressPool, routeIndex)
	order.ID, order.SiteID, order.EgressID, order.Status, order.CreatedAt = newID(), site.ID, primaryEgress, domain.OrderPending, time.Now().UTC()
	started := time.Now()
	result, err := e.placeOrder(ctx, site, &order, fallbacks, egressPool, routeIndex, automatic)
	e.finishOrder(site, &order, result, err, started)
	return order, err
}

// placeOrder 落 pending 记录后用 order.AccountID 下单；账号出错（见 accountFailure）且还有备选账号时换下一个，
// 订单记录改记实际使用的账号。
func (e *Engine) placeOrder(ctx context.Context, site domain.Site, order *domain.Order, fallbacks []string, egressPool []string, routeIndex int, automatic bool) (domain.OrderResult, error) {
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
		result, err := e.placeWithAccount(ctx, site, order, egressPool, routeIndex, automatic)
		if err == nil || i >= len(fallbacks) || !accountFailure(err) || ctx.Err() != nil {
			return result, err
		}
		e.log.Warn("order account failed, rotating pool", "order", order.ID, "site", site.ID, "account", order.AccountID, "next", fallbacks[i], "err", err)
		e.recordEvent(ctx, poolRotateEvent(site, *order, e.accountLabel(ctx, order.AccountID), e.accountLabel(ctx, fallbacks[i]), err), nil)
		if order.AccountID != "" && errors.Is(err, provider.ErrSessionExpired) {
			e.markAccountStatus(ctx, order.AccountID, domain.AccountExpired, err.Error())
		}
		e.markActionRequired(ctx, order.AccountID, err)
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
func (e *Engine) placeWithAccount(ctx context.Context, site domain.Site, order *domain.Order, egressPool []string, routeIndex int, automatic bool) (domain.OrderResult, error) {
	c, primaryEgress, unlock, err := e.orderCall(ctx, site, order, egressPool, routeIndex)
	if err != nil {
		return domain.OrderResult{}, err
	}
	defer unlock()
	if primaryEgress != "" {
		order.EgressID = primaryEgress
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
		"egress", order.EgressID,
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

// orderCall 取下单用的调用环境。同一账号下单默认串行（账号锁，同一会话、同一出口顺序下单）；
// 站点开了 ParallelOrders 且适配器声明购物车只在会话里（IsolatedSessions）时，账号锁被占用就另开独立会话重新登录并行下单，
// 独立会话登录失败才退回排队用主会话。返回的 unlock 必须调用。
func (e *Engine) orderCall(ctx context.Context, site domain.Site, order *domain.Order, egressPool []string, routeIndex int) (*call, string, func(), error) {
	noop := func() {}
	if order.AccountID == "" {
		c, primaryEgress, err := e.prepareWithEgress(ctx, site, "", egressPool, routeIndex)
		if err != nil {
			return nil, "", noop, fmt.Errorf("prepare: %w", err)
		}
		return c, primaryEgress, noop, nil
	}
	if inst, err := e.providerFor(site); err == nil && inst.Meta().Caps.StatelessOrders {
		// 没有购物车之类的共享状态：同账号同会话直接并发。
		c, primaryEgress, err := e.prepareWithEgress(ctx, site, order.AccountID, egressPool, routeIndex)
		if err != nil {
			return nil, "", noop, fmt.Errorf("prepare: %w", err)
		}
		return c, primaryEgress, noop, nil
	}
	acctLock := e.accountOrderLocks.Get(order.AccountID)
	if !acctLock.TryLock() {
		if site.ParallelOrders {
			if c, primaryEgress, ok := e.isolatedOrderCall(ctx, site, order, egressPool, routeIndex); ok {
				return c, primaryEgress, noop, nil
			}
		}
		e.log.Info("order queued behind the same account", "order", order.ID, "site", site.ID, "account", order.AccountID, "product", order.ProductID)
		acctLock.Lock()
	}
	if err := ctx.Err(); err != nil {
		acctLock.Unlock()
		return nil, "", noop, err
	}
	c, primaryEgress, err := e.prepareWithEgress(ctx, site, order.AccountID, egressPool, routeIndex)
	if err != nil {
		acctLock.Unlock()
		return nil, "", noop, fmt.Errorf("prepare: %w", err)
	}
	return c, primaryEgress, acctLock.Unlock, nil
}

// isolatedOrderCall 为同账号并行下单准备独立会话；站点不支持或登录失败时返回 false（调用方改为排队）。
func (e *Engine) isolatedOrderCall(ctx context.Context, site domain.Site, order *domain.Order, egressPool []string, routeIndex int) (*call, string, bool) {
	c, primaryEgress, err := e.prepareWithEgress(ctx, site, order.AccountID, egressPool, routeIndex)
	if err != nil || !c.inst.Meta().Caps.IsolatedSessions {
		return nil, "", false
	}
	started := time.Now()
	if err := e.isolate(ctx, c); err != nil {
		e.log.Warn("isolated session unavailable, queueing behind the running order", "order", order.ID, "site", site.ID, "account", order.AccountID, "err", err)
		return nil, "", false
	}
	e.log.Info("parallel order on isolated session", "order", order.ID, "site", site.ID, "account", order.AccountID, "product", order.ProductID, "login", time.Since(started))
	return c, primaryEgress, true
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

// finishOrder 唯一的收尾路径：定状态、保存、广播、记事件与通知；成功的单在后台提取支付二维码后再通知。
func (e *Engine) finishOrder(site domain.Site, order *domain.Order, result domain.OrderResult, err error, started time.Time) {
	newStoreCtx := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(e.rootCtx), 10*time.Second)
	}
	order.DurationMs = time.Since(started).Milliseconds()
	order.Result = result
	initCtx, initCancel := newStoreCtx()
	switch {
	case err != nil:
		order.Status = domain.OrderFailed
		order.Error = err.Error()
		if errors.Is(err, provider.ErrSessionExpired) {
			e.markAccountStatus(initCtx, order.AccountID, domain.AccountExpired, err.Error())
		}
		e.markActionRequired(initCtx, order.AccountID, err)
		if errors.Is(err, provider.ErrOutOfStock) && !order.Spec.DryRun {
			e.phantoms.mark(site.ID, order.ProductID, time.Now())
			e.log.Info("auto order paused until restock: checkout says out of stock", "site", site.ID, "product", order.ProductID, "hold", phantomHold)
		}
	case order.Spec.DryRun:
		order.Status = domain.OrderDryRun
	default:
		order.Status = domain.OrderPlaced
		if !order.Result.Paid {
			order.Result.PayQRs = payqr.FallbackFromPayURL(order.Result.PayURL, site.BaseURL, order.Spec.Gateway)
		}
		if order.WatchID != "" {
			if touchErr := e.touchWatch(initCtx, order.WatchID, true); touchErr != nil {
				e.log.Warn("update watch", "err", touchErr)
			}
		}
	}
	if saveErr := e.store.SaveOrder(initCtx, *order); saveErr != nil {
		e.log.Warn("save order", "err", saveErr)
	}
	initCancel()
	e.bus.Publish("order", *order)

	e.log.Info("order finished",
		"order", order.ID,
		"site", site.ID,
		"watch", order.WatchID,
		"account", order.AccountID,
		"egress", order.EgressID,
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
	if !needsPayQREnrich(*order) || !e.canResolvePayQRs(site) {
		e.notifyOrder(site, *order, false)
		return
	}
	// 提取二维码最多要 55 s，放到后台：锁单锁（cooldown 0 的关注靠它连续锁单）和手动下单接口不等它。
	// 订单已落库并广播；提取完写库、广播，再发通知。失败保留兜底码，不影响锁单结果。
	snapshot := *order
	e.wg.Add(1)
	e.payQRWG.Add(1)
	go func() {
		defer e.wg.Done()
		defer e.payQRWG.Done()
		cancelled, closed := e.enrichOrderPayQRs(e.rootCtx, site, &snapshot)
		e.log.Info("order pay qr", "order", snapshot.ID, "site", site.ID, "pay_qrs", len(snapshot.Result.PayQRs), "paid", snapshot.Result.Paid, "invoice_id", snapshot.Result.InvoiceID, "closed", closed)
		if !cancelled {
			e.notifyOrder(site, snapshot, closed)
		}
	}()
}

// notifyOrder 记订单事件并推送；invoiceClosed 时不催付款、不附二维码。
func (e *Engine) notifyOrder(site domain.Site, order domain.Order, invoiceClosed bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(e.rootCtx), 10*time.Second)
	defer cancel()
	event, message := orderNotice(site, order)
	if message != nil {
		e.addAccountToNotice(ctx, order.AccountID, message)
	}
	if invoiceClosed && message != nil {
		message.Body = strings.Replace(message.Body, "请尽快支付", "站点显示账单已取消或退款，请登录核对", 1)
		message.QRs = nil
	}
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

// OrderWatch 手动锁单 / 试下单（兼容单号返回）；多账号关注会并行执行并返回代表订单，完整结果见 OrderWatchBatch。
func (e *Engine) OrderWatch(ctx context.Context, watchID string, dryRun, force bool) (domain.Order, error) {
	orders, err := e.OrderWatchBatch(ctx, watchID, dryRun, force)
	if len(orders) == 0 {
		return domain.Order{}, err
	}
	return representativeOrder(orders), err
}

// OrderWatchBatch 按关注规则锁单 / 试下单；号池关注走故障轮换，多具体账号并发执行并按出口池分配主代理。
func (e *Engine) OrderWatchBatch(ctx context.Context, watchID string, dryRun, force bool) ([]domain.Order, error) {
	site, watch, product, err := e.loadWatch(ctx, watchID)
	if err != nil {
		return nil, err
	}
	if isPoolWatch(watch) {
		ord, err := e.orderWatchPool(ctx, site, watch, product, dryRun, false, force)
		if ord.ID == "" {
			return nil, err
		}
		return []domain.Order{ord}, err
	}
	accounts := watch.EffectiveAccounts()
	if len(accounts) == 0 {
		return nil, ErrNoAccount
	}
	if len(accounts) == 1 {
		ord, err := e.orderWatchAccount(ctx, site, watch, product, accounts[0], 0, dryRun, false, force)
		if ord.ID == "" {
			return nil, err
		}
		return []domain.Order{ord}, err
	}
	return runParallelOrders(len(accounts), func(i int) (domain.Order, error) {
		return e.orderWatchAccount(ctx, site, watch, product, accounts[i], i, dryRun, false, force)
	})
}

// ProductOrderInput 不经关注规则直接下单：单账号或多账号池 + 可选出口池 + 下单参数（ProductID 以路径为准），未填项回落账号默认值。
type ProductOrderInput struct {
	AccountID  string   `json:"account_id"`
	AccountIDs []string `json:"account_ids,omitempty"`
	// Egress 可选的本次下单出口池；多号并行时 1 对 1 分配、代理少于账号时均分；空则继承站点 / 全局出口。
	Egress []string `json:"egress,omitempty"`
	// Force 跳过 24 小时防重。
	Force bool `json:"force"`
	domain.OrderSpec
}

// EffectiveAccounts 返回去重保序的目标下单账号列表（优先 AccountIDs，回落 AccountID）。
func (in ProductOrderInput) EffectiveAccounts() []string {
	accounts := dedupeNonEmpty(in.AccountIDs)
	if len(accounts) > 0 {
		return accounts
	}
	return dedupeNonEmpty([]string{in.AccountID})
}

// OrderProduct 直接对某商品锁单 / 试下单（兼容单号返回）；多账号输入时并行执行并返回代表订单，完整结果见 OrderProductBatch。
func (e *Engine) OrderProduct(ctx context.Context, siteID, productID string, input ProductOrderInput) (domain.Order, error) {
	orders, err := e.OrderProductBatch(ctx, siteID, productID, input)
	if len(orders) == 0 {
		return domain.Order{}, err
	}
	return representativeOrder(orders), err
}

// OrderProductBatch 直接对某商品单号或多号并行锁单 / 试下单；每个账号独立并发并按出口池轮转主代理。
func (e *Engine) OrderProductBatch(ctx context.Context, siteID, productID string, input ProductOrderInput) ([]domain.Order, error) {
	site, err := e.store.GetSite(ctx, siteID)
	if err != nil {
		return nil, err
	}
	product, err := e.store.GetProduct(ctx, siteID, productID)
	if err != nil {
		return nil, err
	}
	accounts := input.EffectiveAccounts()
	if len(accounts) == 0 {
		return nil, invalidf("account_id is required")
	}
	spec := input.OrderSpec
	spec.ProductID, spec.Cycle, spec.Qty = productID, cmp.Or(spec.Cycle, domain.CycleMonthly), max(spec.Qty, 1)
	if _, ok := product.PriceFor(spec.Cycle); !ok && len(product.Prices) > 0 {
		return nil, invalidf("cycle %s is not offered for this product", spec.Cycle)
	}
	egressPool := dedupeNonEmpty(input.Egress)
	// 支持直接选「号池」下单（取第一个可用账号并带故障轮换）。
	if len(accounts) == 1 && accounts[0] == domain.PoolAccount {
		pool, err := e.poolAccounts(ctx, site.ID)
		if err != nil {
			return nil, err
		}
		if len(pool) == 0 {
			return nil, ErrPoolEmpty
		}
		fallbacks := make([]string, len(pool)-1)
		for i := 1; i < len(pool); i++ {
			fallbacks[i-1] = pool[i].ID
		}
		order := domain.Order{AccountID: pool[0].ID, ProductID: productID, ProductName: product.Name, Spec: spec}
		ord, err := e.executeOrder(ctx, site, "product:"+site.ID+"/"+productID+"/"+domain.PoolAccount, order, fallbacks, egressPool, 0, false, !input.Force)
		if ord.ID == "" {
			return nil, err
		}
		return []domain.Order{ord}, err
	}
	for _, accountID := range accounts {
		if accountID == domain.PoolAccount {
			return nil, invalidf("pool cannot be combined with specific accounts")
		}
		account, err := e.store.GetAccount(ctx, accountID)
		if err != nil {
			return nil, tagged{err: fmt.Errorf("account %s: %w", accountID, err), tag: ErrInvalid}
		}
		if account.SiteID != site.ID {
			return nil, invalidf("account belongs to another site")
		}
	}
	if len(accounts) == 1 {
		order := domain.Order{AccountID: accounts[0], ProductID: productID, ProductName: product.Name, Spec: spec}
		ord, err := e.executeOrder(ctx, site, "product:"+site.ID+"/"+productID+"/"+accounts[0], order, nil, egressPool, 0, false, !input.Force)
		if ord.ID == "" {
			return nil, err
		}
		return []domain.Order{ord}, err
	}
	e.log.Info("parallel product order dispatch",
		"site", site.ID,
		"product", productID,
		"parallelism", len(accounts),
		"accounts", accounts,
		"egress", egressPool,
		"dry_run", spec.DryRun,
	)
	return runParallelOrders(len(accounts), func(i int) (domain.Order, error) {
		order := domain.Order{AccountID: accounts[i], ProductID: productID, ProductName: product.Name, Spec: spec}
		return e.executeOrder(ctx, site, "product:"+site.ID+"/"+productID+"/"+accounts[i], order, nil, egressPool, i, false, !input.Force)
	})
}

func runParallelOrders(count int, fn func(i int) (domain.Order, error)) ([]domain.Order, error) {
	results := make([]domain.Order, count)
	errs := make([]error, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = fn(idx)
		}(i)
	}
	wg.Wait()
	orders := make([]domain.Order, 0, count)
	var firstErr error
	var dupErr error
	for i := 0; i < count; i++ {
		if results[i].ID != "" {
			orders = append(orders, results[i])
		}
		if errs[i] != nil {
			if firstErr == nil {
				firstErr = errs[i]
			}
			var dup *DuplicateOrderError
			if dupErr == nil && errors.As(errs[i], &dup) {
				dupErr = errs[i]
			}
		}
	}
	if len(orders) == 0 {
		if dupErr != nil {
			return nil, dupErr
		}
		return nil, firstErr
	}
	// 只要有任一订单成功建单（placed / dry_run），对外不以错误失败，单条失败信息在各订单记录中体现。
	for _, ord := range orders {
		if ord.Status == domain.OrderPlaced || ord.Status == domain.OrderDryRun {
			return orders, nil
		}
	}
	return orders, firstErr
}

func representativeOrder(orders []domain.Order) domain.Order {
	for _, ord := range orders {
		if ord.Status == domain.OrderPlaced || ord.Status == domain.OrderDryRun {
			return ord
		}
	}
	return orders[0]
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
	accountID := accounts[0]
	acctLock := e.accountOrderLocks.Get(accountID)
	acctLock.Lock()
	defer acctLock.Unlock()
	if err := ctx.Err(); err != nil {
		return domain.Quote{}, err
	}
	c, _, err := e.prepareWithEgress(ctx, site, accountID, watch.Egress, 0)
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
