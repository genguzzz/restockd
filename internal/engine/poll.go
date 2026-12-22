package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/store"
)

const (
	maxBackoff = 10 * time.Minute
	// pollTimeout 单次轮询上限，须容得下一次 FlareSolverr 过质询（flareTimeout）再加几个页面。
	pollTimeout = 180 * time.Second
	// pollAlertThreshold 瞬时网络/超时/5xx 轮询错误连续失败达到此次数才推送告警，避免单次网络抖动刷屏。
	pollAlertThreshold = 2
)

// siteRunner 单站点调度协程。
type siteRunner struct {
	site     domain.Site
	provider provider.Provider
	trigger  chan chan pollResult
	wake     chan wakeKind
	cancel   context.CancelFunc
	done     chan struct{}
	// hiddenWarned 已记过「商品隐藏、跳过自动锁单」日志的关注（只在调度协程内访问）。
	hiddenWarned map[string]bool
	// errorNotified 当前连续失败期间是否已推送过「轮询失败」通知（只在调度协程内访问）。
	errorNotified bool
}

// pollResult 一次轮询的结果：商品数与错误。
type pollResult struct {
	products int
	err      error
}

// ReloadSite 新建 / 更新站点后重启其调度协程；禁用站点只停止不启动。
func (e *Engine) ReloadSite(site domain.Site) error {
	e.StopSite(site.ID)
	if !site.Enabled {
		e.markPaused(site.ID)
		return nil
	}
	instance, err := provider.New(site)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(e.rootCtx)
	runner := &siteRunner{site: site, provider: instance, trigger: make(chan chan pollResult), wake: make(chan wakeKind, 1), cancel: cancel, done: make(chan struct{}), hiddenWarned: map[string]bool{}}
	e.mu.Lock()
	e.sites[site.ID] = runner
	delete(e.sessions, "anon:"+site.ID)
	e.mu.Unlock()
	e.wg.Add(1)
	go e.runSite(ctx, runner)
	return nil
}

// StopSite 停止站点调度并等待协程退出。
func (e *Engine) StopSite(siteID string) {
	e.mu.Lock()
	runner, ok := e.sites[siteID]
	delete(e.sites, siteID)
	e.mu.Unlock()
	if ok {
		runner.cancel()
		<-runner.done
	}
}

// PollNow 立即轮询一次并等待结果，返回本次抓到的商品数。
func (e *Engine) PollNow(ctx context.Context, siteID string) (int, error) {
	e.mu.RLock()
	runner, ok := e.sites[siteID]
	e.mu.RUnlock()
	if !ok {
		return 0, invalidf("site %s is not running (disabled?)", siteID)
	}
	reply := make(chan pollResult, 1)
	select {
	case runner.trigger <- reply:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	select {
	case result := <-reply:
		return result.products, result.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// ProductPollResult 单品刷新结果：支持单品（或单分组）刷新的站点返回 Scope="product" 及最新商品快照；
// 不支持的站点自动回退整站刷新，返回 Scope="site" 与整站商品数。
type ProductPollResult struct {
	Scope    string          `json:"scope"`
	Product  *domain.Product `json:"product,omitempty"`
	Products int             `json:"products"`
}

// PollProduct 优先对单个商品执行轻量刷新；站点不支持单品刷新（或商品未命中当前快照 / 分组）时自动回退 PollNow。
func (e *Engine) PollProduct(ctx context.Context, siteID, productID string) (ProductPollResult, error) {
	e.mu.RLock()
	runner, ok := e.sites[siteID]
	e.mu.RUnlock()
	if !ok {
		return ProductPollResult{}, invalidf("site %s is not running (disabled?)", siteID)
	}
	refresher, ok := runner.provider.(provider.ProductRefresher)
	if !ok {
		count, err := e.PollNow(ctx, siteID)
		if err != nil {
			return ProductPollResult{}, err
		}
		return ProductPollResult{Scope: "site", Products: count}, nil
	}
	current, err := e.store.GetProduct(ctx, siteID, productID)
	if errors.Is(err, store.ErrNotFound) {
		count, pollErr := e.PollNow(ctx, siteID)
		if pollErr != nil {
			return ProductPollResult{}, pollErr
		}
		return ProductPollResult{Scope: "site", Products: count}, nil
	}
	if err != nil {
		return ProductPollResult{}, err
	}
	site, err := e.store.GetSite(ctx, siteID)
	if err != nil {
		return ProductPollResult{}, err
	}
	pollCtx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	started := time.Now()
	c, err := e.preparePoll(pollCtx, site)
	if err != nil {
		return ProductPollResult{}, err
	}
	var refreshed domain.Product
	err = e.run(pollCtx, c, runner.provider.Meta().Caps.StockNeedsLogin, func() error {
		var refreshErr error
		refreshed, refreshErr = refresher.RefreshProduct(pollCtx, c.env, current)
		return refreshErr
	})
	if errors.Is(err, provider.ErrNotSupported) {
		count, pollErr := e.PollNow(ctx, siteID)
		if pollErr != nil {
			return ProductPollResult{}, pollErr
		}
		return ProductPollResult{Scope: "site", Products: count}, nil
	}
	if err != nil {
		return ProductPollResult{}, err
	}
	refreshed.SiteID = site.ID
	refreshed.SortPrices()
	if err := e.store.UpsertProduct(ctx, site.ID, refreshed); err != nil {
		return ProductPollResult{}, err
	}
	e.log.Info("polled product",
		"site", site.ID,
		"product", refreshed.ID,
		"name", refreshed.Name,
		"status", refreshed.Stock.Status,
		"qty", stockQtyText(refreshed.Stock),
		"prices", pricesText(refreshed.Prices),
		"no_discount", refreshed.NoDiscount,
		"elapsed", time.Since(started),
	)
	changes := Diff(site.ID, []domain.Product{current}, []domain.Product{refreshed})
	e.phantoms.release(site.ID, changes)
	history := e.trackProductStock(ctx, site.ID, refreshed, changes)
	watches, err := e.store.ListWatches(ctx, site.ID)
	if err != nil {
		return ProductPollResult{Scope: "product", Product: &refreshed, Products: 1}, err
	}
	byID := map[string]domain.Product{refreshed.ID: refreshed}
	watched := watchIndex(watches)
	for _, change := range changes {
		if site.Hidden(change.ProductID) {
			continue
		}
		change.Detail = withStockHistory(change, history, time.Now())
		e.logProductChange(site.ID, change, byID[change.ProductID])
		event, message := stockNotice(site, change, watched, byID)
		e.recordEvent(ctx, event, message)
		e.notifySubscribers(site, event, byID[change.ProductID])
	}
	watches = e.adjustWatches(ctx, site, byID, history, watches)
	if !site.Hidden(refreshed.ID) {
		e.triggerWatches(site, byID, watches)
	}
	return ProductPollResult{Scope: "product", Product: &refreshed, Products: 1}, nil
}

// runSite 站点调度循环：自动轮询对齐到时间网格并按提前量出发（见 schedule.go）。
func (e *Engine) runSite(ctx context.Context, runner *siteRunner) {
	defer e.wg.Done()
	defer close(runner.done)
	// 启动时错峰立即轮询一次，避免多个站点同时发请求；之后回到网格。
	timer := time.NewTimer(time.Duration(rand.Int64N(int64(3 * time.Second))))
	defer timer.Stop()
	var (
		pace     pacer
		failures int
		// slot 计划中的下次抵达时刻（网格时刻；零值表示计时器上挂的是启动错峰）。
		slot time.Time
		// lastArrival 上次请求抵达站点的时刻：对齐轮询取其网格时刻，其余取开始轮询的时刻。
		lastArrival time.Time
		// nextAllowed 失败退避期间最早可再轮询的时刻：唤醒不得提前。
		nextAllowed time.Time
	)
	// plan 排到不早于 earliest 的下一个网格时刻，按提前量设好出发计时。
	plan := func(interval time.Duration, earliest time.Time) {
		slot = pace.next(time.Now(), earliest, interval)
		e.markNextPoll(ctx, runner.site.ID, slot, failures)
		timer.Reset(time.Until(pace.departure(slot)))
	}
	for {
		var reply chan pollResult
		planned := false
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			planned = !slot.IsZero()
		case reply = <-runner.trigger:
		case kind := <-runner.wake:
			if failures > 0 && time.Now().Before(nextAllowed) {
				continue
			}
			if lastArrival.IsZero() {
				continue // 启动错峰的首轮还没跑，到时会按最新状态排期
			}
			interval, watched := e.siteInterval(ctx, runner)
			if kind != wakeViewer || watched || time.Since(lastArrival) < viewerRefreshMin {
				plan(interval, lastArrival.Add(offGridGap)) // 按新间隔重排到网格
				continue
			}
			// 有人来看：无关注站点立即刷一次。
		}
		pollCtx, probe := fetch.WithProbe(ctx)
		pollCtx, report := fetch.WithReport(pollCtx)
		started := time.Now()
		products, err := e.pollSite(pollCtx, runner, failures)
		// 只用对齐轮询的样本：它们与下一轮的连接状态一致（间隔短于连接空闲回收时复用、长于时重连）；
		// 启动首轮总是冷连接，手动轮询的连接状态也不定，用来定提前量会让下一轮早到。
		if took, ok := probe.Arrival(); ok && planned {
			e.log.Debug("aligned poll", "site", runner.site.ID, "slot", slot.Format(time.TimeOnly), "lead", pace.lead(), "arrival", took)
			pace.observe(took)
		}
		lastArrival = started
		if planned {
			lastArrival = slot
		}
		if reply != nil {
			reply <- pollResult{products: products, err: err}
		}
		if ctx.Err() != nil {
			return
		}
		interval, _ := e.siteInterval(ctx, runner)
		earliest := lastArrival.Add(offGridGap)
		if err != nil {
			failures++
			earliest = backoff(lastArrival, time.Now(), interval, failures, err)
			nextAllowed = earliest
		} else {
			failures = 0
			earliest = later(earliest, throttled(lastArrival, interval, e.egressHealth.RateLimitedRoutes(runner.site.ID)))
		}
		plan(interval, earliest)
		e.recordPoll(runner.site.ID, started, slot, products, err, report)
	}
}

// offGridGap 上一轮之后至少隔这么久再排下一轮（间隔的最小粒度是 1 秒）。上次在网格上时，
// 下一个网格时刻本来就隔了整个间隔；上次不在网格上（启动、手动）时直接回到最近的网格时刻。
const offGridGap = time.Second

// pollSite 抓取目录 → 比对 → 落库 → 广播 → 触发关注规则，返回商品数。
func (e *Engine) pollSite(ctx context.Context, runner *siteRunner, prevFailures int) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	site, err := e.store.GetSite(ctx, runner.site.ID)
	if err != nil {
		return 0, err
	}
	started := time.Now()
	watches, err := e.store.ListWatches(ctx, site.ID)
	if err != nil {
		return 0, err
	}
	var catalog domain.Catalog
	c, err := e.preparePoll(ctx, site)
	if err == nil {
		c.env.Watched = watchedProducts(watches)
		// 只有声明「库存需登录」的站点才在无 Cookie 时预先登录；公开库存先直接拉。
		err = e.run(ctx, c, runner.provider.Meta().Caps.StockNeedsLogin, func() error {
			var catalogErr error
			catalog, catalogErr = c.inst.Catalog(ctx, c.env)
			return catalogErr
		})
	}
	if err != nil {
		e.markPollResult(ctx, site.ID, err, nil)
		e.reportPollError(ctx, runner, site, err, prevFailures+1)
		return 0, err
	}
	previous, err := e.store.ListProducts(ctx, site.ID)
	if err != nil {
		return 0, err
	}
	seen, err := e.store.SeenProducts(ctx, site.ID)
	if err != nil {
		return 0, err
	}
	byID := make(map[string]domain.Product, len(catalog.Products))
	for i := range catalog.Products {
		catalog.Products[i].SiteID = site.ID
		catalog.Products[i].SortPrices()
		byID[catalog.Products[i].ID] = catalog.Products[i]
	}
	if err := e.store.ReplaceProducts(ctx, site.ID, catalog.Products); err != nil {
		return 0, err
	}
	site.ActivePromo = catalog.Promo
	e.markPollResult(ctx, site.ID, nil, catalog.Promo)
	if site.LastError != "" {
		event, message := pollRecoveredNotice(site, e.publicURL)
		if !runner.errorNotified && site.ConsecutiveFail < pollAlertThreshold {
			message = nil
		}
		e.recordEvent(ctx, event, message)
	}
	runner.errorNotified = false
	e.log.Debug("polled", "site", site.ID, "products", len(catalog.Products), "promo", promoCode(catalog.Promo), "elapsed", time.Since(started))
	watched := watchIndex(watches)
	if idSchemeChanged(previous, catalog.Products) {
		// 商品 ID 与上次完全不重合：适配器换了 ID 体系（如 usvps24 数字 ID → slug），按首次抓取处理，
		// 不把全部商品当成新上架 / 补货刷屏；引用旧 ID 的关注规则需要用户重新选择商品。
		e.log.Warn("product ids changed completely, treating poll as baseline", "site", site.ID, "previous", len(previous), "current", len(catalog.Products), "watches", len(watches))
		previous = nil
	}
	// Diff 用完整目录（取消隐藏时不会一次性冒出积压事件），隐藏商品的事件直接丢弃。
	changes := dropReappeared(Diff(site.ID, previous, catalog.Products), seen)
	e.phantoms.release(site.ID, changes)
	history := e.trackStock(ctx, site.ID, catalog.Products, changes)
	for _, change := range changes {
		if site.Hidden(change.ProductID) {
			continue
		}
		change.Detail = withStockHistory(change, history, time.Now())
		e.logProductChange(site.ID, change, byID[change.ProductID])
		event, message := stockNotice(site, change, watched, byID)
		e.recordEvent(ctx, event, message)
		e.notifySubscribers(site, event, byID[change.ProductID])
	}
	watches = e.adjustWatches(ctx, site, byID, history, watches)
	e.triggerWatches(site, e.orderableProducts(runner, site, byID, watches), watches)
	return len(catalog.Products), nil
}

// orderableProducts 去掉隐藏商品（不自动锁单）；关注了隐藏商品的自动锁单规则每条只记一次日志。
func (e *Engine) orderableProducts(runner *siteRunner, site domain.Site, products map[string]domain.Product, watches []domain.Watch) map[string]domain.Product {
	if len(site.HiddenProducts) == 0 {
		return products
	}
	visible := maps.Clone(products)
	for _, id := range site.HiddenProducts {
		delete(visible, id)
	}
	for _, watch := range watches {
		if watch.Enabled && watch.AutoOrder && site.Hidden(watch.ProductID) && !runner.hiddenWarned[watch.ID] {
			runner.hiddenWarned[watch.ID] = true
			e.log.Info("auto order skipped: product is hidden", "site", site.ID, "watch", watch.ID, "product", watch.ProductID)
		}
	}
	return visible
}

// idSchemeChanged 两次都有商品但 ID 没有任何交集。
func idSchemeChanged(previous, current []domain.Product) bool {
	if len(previous) == 0 || len(current) == 0 {
		return false
	}
	seen := make(map[string]bool, len(previous))
	for _, product := range previous {
		seen[product.ID] = true
	}
	for _, product := range current {
		if seen[product.ID] {
			return false
		}
	}
	return true
}

// watchedProducts 启用中的关注规则（通知或自动锁单）所指的商品 ID，去重。
func watchedProducts(watches []domain.Watch) []string {
	var ids []string
	for _, watch := range watches {
		if watch.Enabled && watch.ProductID != "" && !slices.Contains(ids, watch.ProductID) {
			ids = append(ids, watch.ProductID)
		}
	}
	return ids
}

// watchIndex 商品 ID → 是否有启用的通知型关注。
func watchIndex(watches []domain.Watch) map[string]bool {
	index := map[string]bool{}
	for _, watch := range watches {
		if watch.Enabled && watch.Notify {
			index[watch.ProductID] = true
		}
	}
	return index
}

// reportPollError 记轮询失败事件；监控账号会话失效时更新账号状态（变为失效时才通知，
// 自动登录失败已在 login 里按同样规则通知）。
// 瞬时网络/超时/5xx 错误首次出现只记事件不推告警，连续失败达到 pollAlertThreshold 后再推送，
// 避免单次抖动造成「轮询失败 → 轮询恢复」成对刷屏。
func (e *Engine) reportPollError(ctx context.Context, runner *siteRunner, site domain.Site, err error, failures int) {
	if errors.Is(err, provider.ErrSessionExpired) && site.MonitorAccount != "" {
		e.markAccountStatus(ctx, site.MonitorAccount, domain.AccountExpired, err.Error())
	}
	shouldNotify := !isTransientPollError(err) || failures >= pollAlertThreshold
	// 与上次相同的错误不再重复记事件；若之前因首轮瞬时错误压住了通知，此次达到阈值则补发告警。
	if site.LastError == err.Error() {
		if shouldNotify && !runner.errorNotified {
			event, message := pollErrorNotice(site, err, e.publicURL)
			runner.errorNotified = true
			e.sendNotice(event.Type, message)
		}
		return
	}
	event, message := pollErrorNotice(site, err, e.publicURL)
	if !shouldNotify {
		message = nil
	} else {
		runner.errorNotified = true
	}
	e.recordEvent(ctx, event, message)
}

// isTransientPollError 判断轮询失败是否属于单次可自愈的瞬时错误（超时、断连、限流、网关 5xx 等）。
func isTransientPollError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var rateLimit *fetch.RateLimitError
	if errors.As(err, &rateLimit) {
		return true
	}
	var crash *fetch.BrowserCrashError
	if errors.As(err, &crash) {
		return true
	}
	var busy *fetch.BrowserBusyError
	if errors.As(err, &busy) {
		return true
	}
	var blocked *fetch.BlockedError
	if errors.As(err, &blocked) {
		return true
	}
	var httpErr *fetch.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode >= 500 || httpErr.StatusCode == 429
	}
	return false
}

func (e *Engine) markPollResult(ctx context.Context, siteID string, pollErr error, promo *domain.Promo) {
	e.docMu.Lock()
	defer e.docMu.Unlock()
	site, err := e.store.GetSite(ctx, siteID)
	if err != nil {
		return
	}
	site.LastPollAt = time.Now().UTC()
	site.LastError = ""
	if pollErr != nil {
		site.LastError = pollErr.Error()
	} else {
		if !site.ActivePromo.Equal(promo) {
			if promo != nil && promo.Code != "" {
				e.log.Info("site promo detected", "site", site.ID, "code", promo.Code, "percent", promo.Percent, "starts_at", promo.StartsAt, "ends_at", promo.EndsAt)
			} else if site.ActivePromo != nil {
				e.log.Info("site promo cleared", "site", site.ID, "prev_code", site.ActivePromo.Code)
			}
		}
		site.ActivePromo = promo
	}
	if err := e.store.SaveSite(ctx, site); err != nil {
		e.log.Warn("save site status", "err", err)
	}
}

func (e *Engine) logProductChange(siteID string, change domain.Event, prod domain.Product) {
	e.log.Info("product change",
		"site", siteID,
		"type", change.Type,
		"product", change.ProductID,
		"name", prod.Name,
		"group", prod.Group,
		"status", prod.Stock.Status,
		"qty", stockQtyText(prod.Stock),
		"prices", pricesText(prod.Prices),
		"no_discount", prod.NoDiscount,
		"detail", change.Detail,
	)
}

func stockQtyText(stock domain.Stock) string {
	if stock.Qty == nil {
		return ""
	}
	return fmt.Sprintf("%d", *stock.Qty)
}

func pricesText(prices []domain.Price) string {
	if len(prices) == 0 {
		return ""
	}
	parts := make([]string, 0, len(prices))
	for _, p := range prices {
		parts = append(parts, fmt.Sprintf("%s=%s", p.Cycle, p.Amount))
	}
	return strings.Join(parts, ",")
}

func promoCode(promo *domain.Promo) string {
	if promo == nil {
		return ""
	}
	return promo.Code
}

func (e *Engine) markNextPoll(ctx context.Context, siteID string, next time.Time, failures int) {
	e.docMu.Lock()
	defer e.docMu.Unlock()
	site, err := e.store.GetSite(ctx, siteID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			e.log.Warn("load site", "err", err)
		}
		return
	}
	site.NextPollAt = next.UTC()
	site.ConsecutiveFail = failures
	if err := e.store.SaveSite(ctx, site); err != nil {
		e.log.Warn("save site", "err", err)
		return
	}
	e.bus.Publish("site", site)
}
