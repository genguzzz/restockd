package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/notify"
	"github.com/genguzzz/restockd/internal/payqr"
	"github.com/genguzzz/restockd/internal/provider"
	"github.com/genguzzz/restockd/internal/solver"
)

// 事件与通知的构造集中在这里：每个构造函数返回 (事件, 通知)，通知为 nil 表示只记事件不推送；
// recordEvent 是唯一出口。

const notifyTimeout = 30 * time.Second

// recordEvent 写库、广播，并按类型异步发送通知（随引擎停止而取消，Stop 等待其退出）。
func (e *Engine) recordEvent(ctx context.Context, event domain.Event, message *notify.Message) {
	if err := e.store.AddEvent(ctx, &event); err != nil {
		e.log.Warn("save event", "err", err)
	}
	e.bus.Publish("event", event)
	if message == nil {
		return
	}
	e.sendNotice(event.Type, message)
}

// sendNotice 按事件类型异步发送通知（供延迟告警在连续失败达到阈值时补发，不重复写事件）。
func (e *Engine) sendNotice(eventType domain.EventType, message *notify.Message) {
	if message == nil {
		return
	}
	msg := *message
	msg.Event = string(eventType)
	e.wg.Add(1)
	go func(message notify.Message) {
		defer e.wg.Done()
		notifyCtx, cancel := context.WithTimeout(e.rootCtx, notifyTimeout)
		defer cancel()
		for channel, err := range e.hub.Notify(notifyCtx, message) {
			if err != nil {
				e.log.Warn("notify failed", "channel", channel, "err", err)
			}
		}
	}(msg)
}

// onChallenge 人工验证挂起：推送界面并通知用户去处理。
func (e *Engine) onChallenge(pending solver.Pending) {
	e.bus.Publish("challenge", pending)
	event, message := challengeNotice(pending, e.publicURL)
	e.recordEvent(e.rootCtx, event, message)
}

// TestNotify 向所有启用通道发送测试消息，返回各通道结果：ok / 错误信息 / disabled / not configured。
func (e *Engine) TestNotify(ctx context.Context) map[string]string {
	ctx, cancel := context.WithTimeout(ctx, notifyTimeout)
	defer cancel()
	results := e.hub.Channels() // 各通道 disabled / not_configured / ok，未就绪的通道不会发送
	for channel, err := range e.hub.Notify(ctx, notify.Message{Title: "restockd 测试通知", Body: "如果你看到这条消息，说明通知通道配置正确。"}) {
		results[channel] = "ok"
		if err != nil {
			results[channel] = err.Error()
		}
	}
	return results
}

// stockNotice 目录变化事件：只有被关注商品的补货 / 价格变动才推送；新品上架对所有商品推送。
func stockNotice(site domain.Site, event domain.Event, watched map[string]bool, products map[string]domain.Product) (domain.Event, *notify.Message) {
	switch event.Type {
	case domain.EventRestock, domain.EventPriceChange:
		if !watched[event.ProductID] {
			return event, nil
		}
	case domain.EventNewProduct:
	default:
		return event, nil
	}
	return event, &notify.Message{Title: "[" + site.Name + "] " + event.Title, Body: event.Detail, URL: products[event.ProductID].URL}
}

// pollErrorNotice 轮询失败记事件并推送重点告警（由 notify_events 中的 poll_error 控制；Bark 走 timeSensitive）。
func pollErrorNotice(site domain.Site, err error, publicURL string) (domain.Event, *notify.Message) {
	detail := err.Error()
	if fetch.IsChallenge(err) {
		detail += "；自动过 Cloudflare 质询失败，请检查「设置 → 验证码求解」中的 FlareSolverr 状态或切换站点出口"
	}
	if errors.Is(err, provider.ErrSiteMaintenance) {
		detail += "；站点本身停机，恢复前会持续失败，无需处理"
	}
	link := ""
	if publicURL != "" {
		link = publicURL + "/sites"
	}
	title := "🚨 站点轮询失败: " + site.Name
	body := fmt.Sprintf("站点 %s (%s) 轮询异常，请及时检查：\n%s", site.Name, site.ID, detail)
	return domain.Event{Type: domain.EventPollError, SiteID: site.ID, Title: site.Name + " 轮询失败", Detail: detail},
		&notify.Message{Title: title, Body: body, URL: link}
}

// pollRecoveredNotice 之前失败的站点轮询恢复：记事件并推送恢复通知（订阅 poll_error 时一同发出）。
func pollRecoveredNotice(site domain.Site, publicURL string) (domain.Event, *notify.Message) {
	link := ""
	if publicURL != "" {
		link = publicURL + "/sites"
	}
	detail := "上次错误：" + site.LastError
	return domain.Event{Type: domain.EventPollRecovered, SiteID: site.ID, Title: site.Name + " 轮询恢复", Detail: detail},
		&notify.Message{Title: "✅ 站点轮询恢复: " + site.Name, Body: fmt.Sprintf("站点 %s (%s) 已恢复正常\n%s", site.Name, site.ID, detail), URL: link}
}

// orderNotice 锁单结果；试下单无论成败都只记事件不推送。
func orderNotice(site domain.Site, order domain.Order) (domain.Event, *notify.Message) {
	kind := "锁单"
	if order.Spec.DryRun {
		kind = "试下单"
	}
	event := domain.Event{Type: domain.EventOrder, SiteID: site.ID, ProductID: order.ProductID}
	switch order.Status {
	case domain.OrderFailed:
		event.Title = fmt.Sprintf("%s %s失败: %s", site.Name, kind, order.ProductName)
		event.Detail = order.Error
	case domain.OrderDryRun:
		event.Title = fmt.Sprintf("%s 试下单通过: %s", site.Name, order.ProductName)
		event.Detail = order.Result.Message
	default:
		event.Title = fmt.Sprintf("%s 锁单成功: %s", site.Name, order.ProductName)
		event.Detail = order.Result.PayURL
	}
	if order.Spec.DryRun {
		return event, nil
	}
	body := order.Error
	var qrs []notify.QRCode
	if order.Status != domain.OrderFailed {
		todo := "请尽快支付"
		if order.Result.Paid {
			todo = "账单已付清，无需再付款"
		}
		body = fmt.Sprintf("周期 %s · 数量 %d · 优惠码 %s\n应付 %s\n订单 %s · 账单 %s，%s", order.Spec.Cycle, order.Spec.Qty, cmp.Or(order.Spec.Coupon, "无"), order.Result.Total,
			cmp.Or(order.Result.OrderID, "-"), cmp.Or(order.Result.InvoiceID, "-"), todo)
		qrs = renderNotifyQRs(site, order)
	}
	return event, &notify.Message{Title: event.Title, Body: body, URL: noticePayURL(order), QRs: qrs}
}

// addAccountToNotice 在通知正文最前面写明是哪个账号，并附账号管理页链接（设置了 accounts.link_template 时）。
func (e *Engine) addAccountToNotice(ctx context.Context, accountID string, message *notify.Message) {
	if accountID == "" {
		return
	}
	account, err := e.store.GetAccount(ctx, accountID)
	if err != nil {
		e.log.Warn("load account for order notice", "account", accountID, "err", err)
		return
	}
	username := cmp.Or(account.Credentials.Username, account.Identity)
	line := "账号 " + cmp.Or(username, account.Label, account.ID)
	message.Body = strings.TrimRight(line+"\n"+message.Body, "\n")
	if link := e.Settings().Accounts.accountLink(username); link != "" {
		message.Links = append(message.Links, notify.Link{Label: "打开账号页（密码 / 登录）", URL: link})
	}
}

// noticePayURL 通知里「打开付款链接」的地址：有可直接打开的收银台时用它（免登录），否则用站内账单页。
func noticePayURL(order domain.Order) string {
	if !order.Result.Paid {
		for _, qr := range order.Result.PayQRs {
			if qr.Native && strings.HasPrefix(qr.DeepLink, "https://") {
				return qr.DeepLink
			}
		}
	}
	return order.Result.PayURL
}

// renderNotifyQRs 把订单的支付二维码渲染成随通知发送的 PNG；已付清的订单不附。
func renderNotifyQRs(site domain.Site, order domain.Order) []notify.QRCode {
	if order.Result.Paid {
		return nil
	}
	items := order.Result.PayQRs
	if len(items) == 0 && order.Result.PayURL != "" {
		items = payqr.FallbackFromPayURL(order.Result.PayURL, site.BaseURL, order.Spec.Gateway)
	}
	out := make([]notify.QRCode, 0, len(items))
	for _, qr := range items {
		png, err := payqr.EncodePNG(qr.Content, payqr.DefaultPNGSize)
		if err != nil {
			continue
		}
		out = append(out, notify.QRCode{
			Kind:     qr.Kind,
			Label:    qr.Label,
			Content:  qr.Content,
			DeepLink: qr.DeepLink,
			Note:     qr.Note,
			Native:   qr.Native,
			PNG:      png,
		})
	}
	return out
}

// sessionExpiredNotice 会话失效且无法自动恢复。
func sessionExpiredNotice(account domain.Account) (domain.Event, *notify.Message) {
	title := "账号会话失效: " + account.Label
	return domain.Event{Type: domain.EventAccount, SiteID: account.SiteID, Title: title, Detail: "请重新粘贴 Cookie，或给账号设置用户名密码以自动登录"},
		&notify.Message{Title: title, Body: "站点 " + account.SiteID + " 需要重新粘贴 Cookie，或设置用户名密码自动登录"}
}

// loginFailedNotice 自动登录失败；站点拒绝密码时说明已暂停自动登录。
func loginFailedNotice(account domain.Account, err error) (domain.Event, *notify.Message) {
	title := "账号自动登录失败: " + account.Label
	body := "站点 " + account.SiteID + "：" + err.Error()
	if errors.Is(err, provider.ErrLoginFailed) {
		body += "\n站点拒绝了当前密码，已暂停自动登录；修改密码或手动点「登录」后恢复"
	}
	return domain.Event{Type: domain.EventAccount, SiteID: account.SiteID, Title: title, Detail: err.Error()}, &notify.Message{Title: title, Body: body}
}

// challengeNotice 人工验证挂起，链接指向收件箱（配置了 PublicURL 时）。
func challengeNotice(pending solver.Pending, publicURL string) (domain.Event, *notify.Message) {
	link := ""
	if publicURL != "" {
		link = publicURL + "/challenges"
	}
	challenge := pending.Challenge
	return domain.Event{Type: domain.EventChallenge, SiteID: challenge.SiteID, Title: "需要人工验证: " + challenge.Purpose, Detail: fmt.Sprintf("%s，%s 前处理", challenge.Kind, pending.ExpiresAt.In(domain.DisplayZone).Format("15:04:05"))},
		&notify.Message{Title: "需要人工验证 " + string(challenge.Kind), Body: challenge.Purpose + "\n请在过期前打开收件箱粘贴 token / Cookie", URL: link}
}
