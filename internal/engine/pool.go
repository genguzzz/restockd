package engine

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/notify"
	"github.com/genguzzz/restockd/internal/provider"
)

// 号池：关注的账号设为 domain.PoolAccount 时，按账号顺序（Priority、创建时间）取站点第一个可用账号；
// 下单时账号出错（自动登录失败、密码被拒、会话失效）就换下一个重试同一单。
// 密码被拒的账号移出号池（PoolUsable），首选账号因此变化时记事件并通知，用户确认后删除该账号。
// 账号巡检（checkAccounts）按设置间隔校验登录状态，让失效的账号在补货前就被发现。

// accountCheckTick 巡检节拍：每拍每个站点最多校验一个账号，避免同一站点的请求扎堆。
const accountCheckTick = time.Minute

// poolOrder 号池顺序。
func poolOrder(a, b domain.Account) int {
	return cmp.Or(cmp.Compare(a.Priority, b.Priority), a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
}

// poolAccounts 站点号池里按顺序排好的可用账号。
func (e *Engine) poolAccounts(ctx context.Context, siteID string) ([]domain.Account, error) {
	accounts, err := e.store.ListAccounts(ctx, siteID)
	if err != nil {
		return nil, err
	}
	accounts = slices.DeleteFunc(accounts, func(a domain.Account) bool { return !a.PoolUsable() })
	slices.SortFunc(accounts, poolOrder)
	return accounts, nil
}

// watchAccounts 关注下单要用的账号 ID：固定单/多账号返回本身；号池按顺序给出全部可用账号（第一个为首选）。
func (e *Engine) watchAccounts(ctx context.Context, watch domain.Watch) ([]string, error) {
	effective := watch.EffectiveAccounts()
	if len(effective) == 0 {
		return nil, ErrNoAccount
	}
	if len(effective) > 1 || effective[0] != domain.PoolAccount {
		return effective, nil
	}
	accounts, err := e.poolAccounts(ctx, watch.SiteID)
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return nil, ErrPoolEmpty
	}
	ids := make([]string, len(accounts))
	for i, account := range accounts {
		ids[i] = account.ID
	}
	return ids, nil
}

// accountFailure 错误出在账号本身（换个账号可能就成功），号池据此轮换。
func accountFailure(err error) bool {
	for _, target := range []error{errAutoLogin, provider.ErrLoginFailed, provider.ErrSessionExpired, provider.ErrAccountAction, ErrNoCredentials} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// refreshPoolHead 账号变更后重算站点号池首选；首选变了且站点有号池关注时记事件并通知。
// 首次计算（启动后）只记下结果。
func (e *Engine) refreshPoolHead(ctx context.Context, siteID string) {
	accounts, err := e.poolAccounts(ctx, siteID)
	if err != nil {
		e.log.Warn("pool head", "site", siteID, "err", err)
		return
	}
	head := domain.Account{}
	if len(accounts) > 0 {
		head = accounts[0]
	}
	e.mu.Lock()
	previous, known := e.poolHeads[siteID]
	e.poolHeads[siteID] = head.ID
	e.mu.Unlock()
	if !known || previous == head.ID || !e.siteUsesPool(ctx, siteID) {
		return
	}
	old, err := e.store.GetAccount(ctx, previous)
	if err != nil || old.PoolUsable() {
		return // 旧首选被删除或只是调整了顺序：用户自己的操作，不提醒
	}
	event, message := poolSwitchNotice(siteID, old, head, len(accounts))
	e.recordEvent(ctx, event, message)
}

func (e *Engine) siteUsesPool(ctx context.Context, siteID string) bool {
	watches, err := e.store.ListWatches(ctx, siteID)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(watches, func(w domain.Watch) bool { return w.AccountID == domain.PoolAccount })
}

// initPoolHeads 启动时记下各站点号池首选（不产生事件）。
func (e *Engine) initPoolHeads(ctx context.Context, sites []domain.Site) {
	for _, site := range sites {
		e.refreshPoolHead(ctx, site.ID)
	}
}

// poolSwitchNotice 号池首选因旧首选不可用而切换。
func poolSwitchNotice(siteID string, old, head domain.Account, usable int) (domain.Event, *notify.Message) {
	reason := cmp.Or(old.LastError, string(old.Status))
	if old.CredentialsRejected {
		reason = "密码被拒：" + reason
	}
	title := "号池切换: " + old.Label
	detail := "已移出号池（" + reason + "），确认后可删除该账号；"
	if head.ID == "" {
		title = "号池已无可用账号: " + siteID
		detail += "站点没有可用账号了，号池关注无法锁单，请添加账号"
	} else {
		detail += "现在使用 " + head.Label + "（剩余 " + strconv.Itoa(usable) + " 个可用）"
	}
	return domain.Event{Type: domain.EventAccount, SiteID: siteID, Title: title, Detail: detail},
		&notify.Message{Title: title, Body: "站点 " + siteID + "：" + detail}
}

// accountChecker 定期校验账号登录状态（设置 accounts.check_interval_min，0 关闭）。
func (e *Engine) accountChecker() {
	defer e.wg.Done()
	ticker := time.NewTicker(accountCheckTick)
	defer ticker.Stop()
	for {
		select {
		case <-e.rootCtx.Done():
			return
		case <-ticker.C:
			e.checkAccounts(e.rootCtx)
		}
	}
}

// checkAccounts 校验到期的账号：每个启用站点每拍最多一个，最久未校验的优先。
// 跳过密码被拒（等用户处理）与既无密码又无 Cookie 的账号。
func (e *Engine) checkAccounts(ctx context.Context) {
	interval := e.Settings().Accounts.checkInterval()
	if interval <= 0 {
		return
	}
	sites, err := e.store.ListSites(ctx)
	if err != nil {
		return
	}
	enabled := map[string]bool{}
	for _, site := range sites {
		enabled[site.ID] = site.Enabled
	}
	accounts, err := e.store.ListAccounts(ctx, "")
	if err != nil {
		return
	}
	e.mu.RLock()
	lastCheck := func(a domain.Account) time.Time { return later(a.CheckedAt, e.autoChecks[a.ID]) }
	slices.SortFunc(accounts, func(a, b domain.Account) int { return lastCheck(a).Compare(lastCheck(b)) })
	var due []domain.Account
	seen := map[string]bool{}
	for _, account := range accounts {
		if seen[account.SiteID] || !enabled[account.SiteID] || account.CredentialsRejected ||
			(!account.Credentials.Usable() && len(account.Cookies) == 0) || time.Since(lastCheck(account)) < interval {
			continue
		}
		seen[account.SiteID] = true
		due = append(due, account)
	}
	e.mu.RUnlock()
	for _, account := range due {
		if ctx.Err() != nil {
			return
		}
		e.mu.Lock()
		e.autoChecks[account.ID] = time.Now()
		e.mu.Unlock()
		checked, err := e.CheckAccount(ctx, account.ID)
		switch {
		case errors.Is(err, provider.ErrNotSupported):
		case err != nil:
			e.log.Warn("account check", "account", account.ID, "site", account.SiteID, "err", err)
		default:
			e.log.Info("account check", "account", account.ID, "site", account.SiteID, "status", checked.Status, "err", checked.LastError)
		}
	}
}

// markActionRequired 下单被站点以「账号需手动处理」拒绝：记在账号上（停用它自动锁单、移出号池），只在新出现时通知。
func (e *Engine) markActionRequired(ctx context.Context, accountID string, cause error) {
	if accountID == "" || !errors.Is(cause, provider.ErrAccountAction) {
		return
	}
	var fresh bool
	account, err := e.updateAccount(ctx, accountID, func(stored *domain.Account) error {
		fresh = stored.ActionRequired == ""
		stored.ActionRequired = cause.Error()
		return nil
	})
	if err != nil || !fresh {
		return
	}
	title := "账号需要在站点上处理: " + account.Label
	body := "站点 " + account.SiteID + " 拒绝了这个账号的订单：" + cause.Error() + "\n在站点上完成后，到账号页点「校验」恢复（巡检也会定期自动重试）；期间不再用它自动锁单。"
	e.recordEvent(ctx, domain.Event{Type: domain.EventAccount, SiteID: account.SiteID, Title: title, Detail: cause.Error()}, &notify.Message{Title: title, Body: body})
}
