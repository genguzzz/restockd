package engine

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/notify"
	"github.com/genguzzz/restockd/internal/store"
)

// 自动关注（设置 auto_watch）：
//   - 热门：商品补货后几分钟内就售罄（默认 3 分钟），30 天内达到次数（默认 2）时自动加关注；
//     站点号池有可用账号就同时开号池自动锁单，否则只通知。因冷门被自动停用的关注在这时自动恢复。
//   - 冷门：关注的商品补货后在售超过阈值（默认 30 分钟，从补货与最近启用里较晚者算起）仍没卖完，
//     自动停用关注（AutoPaused），不再为它通知和反复锁单。
// 在售期按轮询观测，补货与售罄之间若没被轮询看到就无从判断，所以只对按关注间隔轮询的站点有效。

// adjustWatches 在触发锁单前按本轮在售情况增减关注，返回更新后的关注列表。
func (e *Engine) adjustWatches(ctx context.Context, site domain.Site, products map[string]domain.Product, history store.StockChanges, watches []domain.Watch) []domain.Watch {
	settings := e.Settings().AutoWatch
	if settings.Disabled {
		return watches
	}
	now := time.Now()
	changed := e.pauseColdWatches(ctx, site, settings, watches, now)
	if e.watchHotProducts(ctx, site, settings, products, history, watches, now) {
		changed = true
	}
	if !changed {
		return watches
	}
	updated, err := e.store.ListWatches(ctx, site.ID)
	if err != nil {
		e.log.Warn("auto watch: reload watches", "site", site.ID, "err", err)
		return watches
	}
	return updated
}

// pauseColdWatches 停用在售太久没卖完的关注。
func (e *Engine) pauseColdWatches(ctx context.Context, site domain.Site, settings AutoWatchSettings, watches []domain.Watch, now time.Time) bool {
	if !slices.ContainsFunc(watches, func(w domain.Watch) bool { return w.Enabled }) {
		return false
	}
	open, err := e.store.OpenStockWindows(ctx, site.ID)
	if err != nil {
		e.log.Warn("auto watch: open windows", "site", site.ID, "err", err)
		return false
	}
	limit := settings.coldUnsold()
	changed := false
	for _, watch := range watches {
		window, ok := open[watch.ProductID]
		if !watch.Enabled || !ok || site.Hidden(watch.ProductID) {
			continue
		}
		since := window.StartedAt
		if active := watch.ActiveSince(); active.After(since) {
			since = active
		}
		if now.Sub(since) < limit {
			continue
		}
		watch.Enabled, watch.AutoPaused = false, true
		if err := e.saveWatchState(ctx, watch); err != nil {
			e.log.Warn("auto watch: pause", "watch", watch.ID, "err", err)
			continue
		}
		changed = true
		detail := fmt.Sprintf("补货后在售 %s 仍未售罄，已停用关注（之后补货%s内售罄会自动恢复）", formatSpan(window.Duration(now)), formatSpan(settings.hotSoldOut()))
		e.log.Info("auto watch paused", "site", site.ID, "watch", watch.ID, "product", watch.ProductID, "in_stock", window.Duration(now))
		event, message := watchNotice(site, watch, "冷门停用关注", detail)
		e.recordEvent(ctx, event, message)
	}
	return changed
}

// watchHotProducts 对本轮刚售罄且属于「秒没」的商品，次数够了就加关注或恢复自动停用的关注。
func (e *Engine) watchHotProducts(ctx context.Context, site domain.Site, settings AutoWatchSettings, products map[string]domain.Product, history store.StockChanges, watches []domain.Watch, now time.Time) bool {
	changed := false
	within := settings.hotSoldOut()
	for productID, window := range history.Closed {
		if window.Baseline || window.EndedAt == nil || window.EndedAt.Sub(window.StartedAt) > within || site.Hidden(productID) {
			continue
		}
		count, err := e.store.CountQuickSellouts(ctx, site.ID, productID, within, now.Add(-hotLookback))
		if err != nil {
			e.log.Warn("auto watch: count sellouts", "site", site.ID, "product", productID, "err", err)
			continue
		}
		if count < settings.hotCount() {
			continue
		}
		detail := fmt.Sprintf("30 天内 %d 次补货后 %s 内售罄", count, formatSpan(within))
		index := slices.IndexFunc(watches, func(w domain.Watch) bool { return w.ProductID == productID })
		if index >= 0 {
			watch := watches[index]
			if watch.Enabled || !watch.AutoPaused {
				continue // 已在关注，或是用户手动停用的
			}
			watch.Enabled, watch.AutoPaused, watch.EnabledAt = true, false, now.UTC()
			if err := e.saveWatchState(ctx, watch); err != nil {
				e.log.Warn("auto watch: resume", "watch", watch.ID, "err", err)
				continue
			}
			changed = true
			e.log.Info("auto watch resumed", "site", site.ID, "watch", watch.ID, "product", productID, "quick_sellouts", count)
			event, message := watchNotice(site, watch, "热门恢复关注", detail)
			e.recordEvent(ctx, event, message)
			continue
		}
		product, ok := products[productID]
		if !ok {
			stored, err := e.store.GetProduct(ctx, site.ID, productID)
			if err != nil {
				continue // 已下架
			}
			product = stored
		}
		watch := domain.Watch{SiteID: site.ID, ProductID: productID, Cycle: preferredCycle(product), Qty: 1, Notify: true, Enabled: true, Origin: domain.WatchOriginAuto}
		if pool, err := e.poolAccounts(ctx, site.ID); err == nil && len(pool) > 0 {
			watch.AccountID, watch.AutoOrder = domain.PoolAccount, true
			detail += "，已开号池自动锁单"
		} else {
			detail += "，站点没有可用账号，只通知"
		}
		saved, err := e.SaveWatch(ctx, watch)
		if err != nil {
			e.log.Warn("auto watch: create", "site", site.ID, "product", productID, "err", err)
			continue
		}
		changed = true
		watches = append(watches, saved)
		e.bus.Publish("watch", saved)
		e.log.Info("auto watch created", "site", site.ID, "watch", saved.ID, "product", productID, "quick_sellouts", count, "auto_order", saved.AutoOrder)
		event, message := watchNotice(site, saved, "热门自动关注", detail)
		e.recordEvent(ctx, event, message)
	}
	return changed
}

// saveWatchState 直接保存关注的启停状态（不走 SaveWatch 的校验与字段保留）并让站点按新间隔重排。
func (e *Engine) saveWatchState(ctx context.Context, watch domain.Watch) error {
	e.docMu.Lock()
	err := e.store.SaveWatch(ctx, watch)
	e.docMu.Unlock()
	if err != nil {
		return err
	}
	e.bus.Publish("watch", watch)
	e.RescheduleSite(watch.SiteID)
	return nil
}

// preferredCycle 自动关注的计费周期：有月付用月付，否则取商品第一个价格的周期。
func preferredCycle(product domain.Product) domain.BillingCycle {
	for _, price := range product.Prices {
		if price.Cycle == domain.CycleMonthly {
			return price.Cycle
		}
	}
	if len(product.Prices) > 0 {
		return product.Prices[0].Cycle
	}
	return domain.CycleMonthly
}

// watchNotice 关注被自动添加 / 停用 / 恢复。
func watchNotice(site domain.Site, watch domain.Watch, action, detail string) (domain.Event, *notify.Message) {
	title := fmt.Sprintf("%s %s: %s", site.Name, action, watch.ProductName)
	return domain.Event{Type: domain.EventWatch, SiteID: site.ID, ProductID: watch.ProductID, Title: title, Detail: detail},
		&notify.Message{Title: title, Body: detail}
}
