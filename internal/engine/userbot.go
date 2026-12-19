package engine

// 公开 bot 的命令与按钮。网页是主入口（关注、管理都更方便），bot 提供同样的能力，数据是同一份：
//
//	/search 关键词   搜商品，点按钮关注 / 取消（直接发关键词也行）
//	/sites           分页列出站点，点按钮关注整个站点（站点内任一商品补货都推送）
//	/list            我的关注（商品 + 站点），可逐个取消
//	/feedback        反馈问题：下一条消息（文字或截图）记为反馈，转给管理员
//	/mute /unmute    暂停 / 恢复推送
//
// 只在 bot 里用、没登录过网页的人，第一次关注时按 Telegram UID 建号；之后用 Telegram 登录网页看到的是同一个账号。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/notify"
	"github.com/genguzzz/restockd/internal/store"
	"github.com/genguzzz/restockd/internal/tgbot"
)

const (
	searchResults      = 8
	sitesPerPage       = 8
	listButtons        = 20
	siteFollowLimit    = 10
	feedbackWindow     = 10 * time.Minute
	feedbackPerHour    = 5
	feedbackMaxRunes   = 2000
	botCacheTTL        = 30 * time.Minute
	feedbackStartParam = "feedback"
)

// botCommands Telegram 输入框里的命令菜单。
var botCommands = []tgbot.Command{
	{Command: "search", Description: "搜商品并关注"},
	{Command: "sites", Description: "关注整个站点"},
	{Command: "list", Description: "我的关注"},
	{Command: "feedback", Description: "反馈问题"},
	{Command: "mute", Description: "暂停推送"},
	{Command: "unmute", Description: "恢复推送"},
}

// chatState 每个私聊的临时状态：最近一次搜索结果（按钮用序号指代商品，callback data 有 64 字节上限）、
// 是否在等反馈。
type chatState struct {
	results       []store.ProductKey
	resultsAt     time.Time
	feedbackUntil time.Time
}

func (h botHandler) state(chatID int64) *chatState {
	hub := &h.e.users
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.chats == nil {
		hub.chats = map[int64]*chatState{}
	}
	now := time.Now()
	if len(hub.chats) > 20000 {
		for id, st := range hub.chats {
			if now.Sub(st.resultsAt) > botCacheTTL && now.After(st.feedbackUntil) {
				delete(hub.chats, id)
			}
		}
	}
	st, ok := hub.chats[chatID]
	if !ok {
		st = &chatState{}
		hub.chats[chatID] = st
	}
	return st
}

// botHandler 公开 bot 的命令与按钮。
type botHandler struct{ e *Engine }

func (h botHandler) reply(chatID int64, text string, buttons ...[]tgbot.Button) {
	if bot := h.e.publicBot(); bot != nil {
		bot.Send(tgbot.Message{ChatID: chatID, Text: text, Buttons: buttons})
	}
}

func (h botHandler) edit(chatID, messageID int64, text string, buttons [][]tgbot.Button) {
	if bot := h.e.publicBot(); bot != nil && chatID != 0 && messageID != 0 {
		bot.Send(tgbot.Message{ChatID: chatID, EditID: messageID, Text: text, Buttons: buttons})
	}
}

// siteLink 公开 bot 消息里的站点链接：优先 public_bot.site_url（公开域名），否则服务的 PublicURL。
func (h botHandler) siteLink(path string) string {
	base := strings.TrimRight(strings.TrimSpace(h.e.Settings().PublicBot.SiteURL), "/")
	if base == "" {
		base = h.e.publicURL
	}
	if base == "" {
		return ""
	}
	return base + path
}

// ensureUser 取或建 bot 用户（按 Telegram UID，与网页 Telegram 登录同一账号）。
func (h botHandler) ensureUser(ctx context.Context, from tgbot.User) (domain.User, error) {
	user, err := h.e.store.UserByTelegramID(ctx, from.ID)
	if err == nil {
		if user.Disabled {
			return user, errors.New("账号已被停用")
		}
		return user, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return user, err
	}
	if h.e.Settings().PublicBot.SignupClosed {
		return user, errors.New("暂未开放新用户")
	}
	user, created, err := h.e.store.LoginTelegramUser(ctx, from.ID, from.Username, from.DisplayName())
	if created {
		h.e.log.Info("user registered via bot", "user", user.ID, "tg", from.ID)
	}
	return user, err
}

func (h botHandler) Command(ctx context.Context, from tgbot.User, chatID int64, command, arg string) {
	if command != "/feedback" && command != "/start" {
		h.state(chatID).feedbackUntil = time.Time{} // 发了别的命令就退出反馈模式
	}
	switch command {
	case "/start":
		_ = h.e.store.SetTelegramBlocked(ctx, from.ID, false)
		if token, ok := strings.CutPrefix(arg, loginStartPrefix); ok && token != "" {
			h.reply(chatID, "🔐 有人在 restockd 网页上请求用你的 Telegram 账号登录。\n\n如果是你本人刚在网页上点的「Telegram 登录」，请点下面的按钮确认；否则请忽略这条消息。",
				[]tgbot.Button{{Text: "✅ 确认登录网页", Data: "login:" + token}, {Text: "✖ 不是我", Data: "deny:" + token}})
			return
		}
		if arg == feedbackStartParam {
			h.startFeedback(chatID)
			return
		}
		h.help(chatID)
	case "/search":
		if arg == "" {
			h.reply(chatID, "🔎 发 <code>/search 关键词</code> 搜商品，例如 <code>/search 洛杉矶 家宽</code>。\n也可以直接发关键词。")
			return
		}
		h.search(ctx, chatID, arg)
	case "/sites":
		h.sites(ctx, from, chatID, 0, 0)
	case "/list":
		h.list(ctx, from, chatID)
	case "/feedback":
		h.startFeedback(chatID)
	case "/cancel":
		h.reply(chatID, "已取消。")
	case "/mute", "/unmute":
		user, err := h.e.store.UserByTelegramID(ctx, from.ID)
		if err != nil {
			h.reply(chatID, "你还没有关注任何东西，先用 /search 或 /sites 关注吧。")
			return
		}
		on := command == "/unmute"
		_ = h.e.store.SetUserFlag(ctx, user.ID, store.UserNotify, on)
		if on {
			h.reply(chatID, "🔔 推送已恢复。")
		} else {
			h.reply(chatID, "🔕 推送已暂停，发 /unmute 恢复。")
		}
	default:
		h.help(chatID)
	}
}

func (h botHandler) help(chatID int64) {
	text := "👋 <b>restockd 补货提醒</b>\n\n" +
		"🔎 /search 关键词 — 搜商品并关注\n" +
		"🏷 /sites — 关注整个站点\n" +
		"📋 /list — 我的关注\n" +
		"💬 /feedback — 反馈问题\n" +
		"🔕 /mute · /unmute — 暂停 / 恢复推送\n\n" +
		"也可以直接发关键词搜索。在网页上管理更方便 👇"
	if link := h.siteLink("/products"); link != "" {
		h.reply(chatID, text, []tgbot.Button{{Text: "打开网页", URL: link}})
		return
	}
	h.reply(chatID, text)
}

// Message 非命令消息：在反馈模式下记为反馈，否则当作搜索关键词。
func (h botHandler) Message(ctx context.Context, from tgbot.User, chatID, messageID int64, text string, hasMedia bool) {
	st := h.state(chatID)
	if time.Now().Before(st.feedbackUntil) {
		st.feedbackUntil = time.Time{}
		h.saveFeedback(ctx, from, chatID, messageID, text, hasMedia)
		return
	}
	if hasMedia || strings.TrimSpace(text) == "" {
		h.reply(chatID, "想反馈问题的话，先发 /feedback 再发截图或文字。")
		return
	}
	h.search(ctx, chatID, text)
}

// ---- 反馈 ----

func (h botHandler) startFeedback(chatID int64) {
	h.state(chatID).feedbackUntil = time.Now().Add(feedbackWindow)
	h.reply(chatID, "💬 <b>遇到问题或有建议？</b>\n直接发给我，文字或截图都行，一条说清楚就好。\n\n发 /cancel 取消。")
}

func (h botHandler) saveFeedback(ctx context.Context, from tgbot.User, chatID, messageID int64, text string, hasMedia bool) {
	if n, err := h.e.store.RecentFeedbackCount(ctx, from.ID, time.Now().Add(-time.Hour)); err == nil && n >= feedbackPerHour {
		h.reply(chatID, "反馈有点多了，过一会儿再发吧 🙏")
		return
	}
	if runes := []rune(text); len(runes) > feedbackMaxRunes {
		text = string(runes[:feedbackMaxRunes])
	}
	userID := ""
	if user, err := h.e.store.UserByTelegramID(ctx, from.ID); err == nil {
		userID = user.ID
	}
	id, err := h.e.store.AddFeedback(ctx, store.Feedback{TelegramID: from.ID, TelegramUsername: from.Username, Name: from.DisplayName(), UserID: userID, Text: text, HasMedia: hasMedia})
	if err != nil {
		h.e.log.Warn("save feedback", "err", err)
		h.reply(chatID, "没存上，稍后再试一次吧。")
		return
	}
	h.reply(chatID, "✅ 收到，谢谢！我们会尽快看。")
	h.e.log.Info("feedback received", "id", id, "tg", from.ID)
	h.forwardFeedback(ctx, from, chatID, messageID, id, text, hasMedia)
}

// forwardFeedback 转给管理员：管理员 Telegram 通知的 chat_id 已与公开 bot 开过私聊时，用公开 bot 发一条摘要并
// 转发原消息（截图也能看到）；否则经管理员通知通道发文字。
func (h botHandler) forwardFeedback(ctx context.Context, from tgbot.User, chatID, messageID, id int64, text string, hasMedia bool) {
	who := tgbot.EscapeHTML(from.DisplayName())
	if from.Username != "" {
		who += " @" + tgbot.EscapeHTML(from.Username)
	}
	header := fmt.Sprintf("💬 <b>新反馈 #%d</b>\n%s（UID %d）", id, who, from.ID)
	adminChat, err := strconv.ParseInt(strings.TrimSpace(h.e.Settings().Telegram.ChatID), 10, 64)
	if bot := h.e.publicBot(); bot != nil && err == nil && adminChat != 0 {
		sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := bot.SendNow(sendCtx, tgbot.Message{ChatID: adminChat, Text: header}); err == nil {
			if err := bot.Forward(sendCtx, adminChat, chatID, messageID); err == nil {
				return
			}
		}
	}
	body := text
	if hasMedia {
		body += "\n（附图片 / 文件，在 Telegram 里查看）"
	}
	h.e.sendNotice(domain.EventType("feedback"), &notify.Message{Title: fmt.Sprintf("新反馈 #%d 来自 %s", id, from.DisplayName()), Body: body})
}

// ---- 搜索与关注商品 ----

type searchHit struct {
	product  domain.Product
	siteName string
}

func (h botHandler) search(ctx context.Context, chatID int64, query string) {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return
	}
	sites, err := h.e.store.ListSites(ctx)
	if err != nil {
		return
	}
	visible := map[string]domain.Site{}
	for _, site := range sites {
		if site.Enabled {
			visible[site.ID] = site
		}
	}
	products, err := h.e.store.ListProducts(ctx, "")
	if err != nil {
		return
	}
	var hits []searchHit
	for _, p := range products {
		site, ok := visible[p.SiteID]
		if !ok || site.Hidden(p.ID) {
			continue
		}
		name := site.Name
		if name == "" {
			name = site.ID
		}
		haystack := strings.ToLower(strings.Join([]string{p.ID, p.Name, p.Group, strings.Join(p.Category, " "), p.Region, p.Line, name, site.ID}, " "))
		match := true
		for _, w := range words {
			if !strings.Contains(haystack, w) {
				match = false
				break
			}
		}
		if match {
			hits = append(hits, searchHit{product: p, siteName: name})
		}
	}
	if len(hits) == 0 {
		h.reply(chatID, fmt.Sprintf("没找到「%s」相关的商品，换个关键词试试，或用 /sites 按站点关注。", tgbot.EscapeHTML(query)))
		return
	}
	sort.SliceStable(hits, func(i, j int) bool {
		ai, aj := hits[i].product.Stock.Status == domain.StockIn, hits[j].product.Stock.Status == domain.StockIn
		if ai != aj {
			return ai
		}
		return hits[i].product.Name < hits[j].product.Name
	})
	total := len(hits)
	if len(hits) > searchResults {
		hits = hits[:searchResults]
	}
	st := h.state(chatID)
	st.results = st.results[:0]
	for _, hit := range hits {
		st.results = append(st.results, store.ProductKey{SiteID: hit.product.SiteID, ProductID: hit.product.ID})
	}
	st.resultsAt = time.Now()
	text, buttons := h.renderSearch(ctx, chatID, query, total)
	h.reply(chatID, text, buttons...)
}

// renderSearch 用缓存的搜索结果渲染消息与「关注 / 已关注」按钮（关注状态实时查库）。
func (h botHandler) renderSearch(ctx context.Context, chatID int64, query string, total int) (string, [][]tgbot.Button) {
	st := h.state(chatID)
	followed := map[store.ProductKey]bool{}
	if user, err := h.e.store.UserByTelegramID(ctx, chatID); err == nil {
		if subs, err := h.e.store.ListUserSubs(ctx, user.ID); err == nil {
			for _, sub := range subs {
				followed[store.ProductKey{SiteID: sub.SiteID, ProductID: sub.ProductID}] = true
			}
		}
	}
	var b strings.Builder
	if query != "" {
		fmt.Fprintf(&b, "🔎 「%s」", tgbot.EscapeHTML(query))
		if total > len(st.results) {
			fmt.Fprintf(&b, " 前 %d / %d 个（在售优先），可加词缩小范围", len(st.results), total)
		}
		b.WriteString("\n")
	}
	var buttons [][]tgbot.Button
	var row []tgbot.Button
	for i, key := range st.results {
		p, err := h.e.store.GetProduct(ctx, key.SiteID, key.ProductID)
		if err != nil {
			continue
		}
		site, _ := h.e.store.GetSite(ctx, key.SiteID)
		stock := "缺货"
		if p.Stock.Status == domain.StockIn {
			stock = "🟢 有货"
		}
		price := p.PriceSummary()
		fmt.Fprintf(&b, "\n%d. <b>%s</b> · %s\n    %s", i+1, tgbot.EscapeHTML(p.Name), tgbot.EscapeHTML(firstNonEmpty(site.Name, site.ID)), stock)
		if price != "" {
			fmt.Fprintf(&b, " · %s", tgbot.EscapeHTML(price))
		}
		label := fmt.Sprintf("➕ %d", i+1)
		if followed[key] {
			label = fmt.Sprintf("✅ %d", i+1)
		}
		row = append(row, tgbot.Button{Text: label, Data: "tp:" + strconv.Itoa(i)})
		if len(row) == 4 {
			buttons = append(buttons, row)
			row = nil
		}
	}
	if len(row) > 0 {
		buttons = append(buttons, row)
	}
	b.WriteString("\n\n点 ➕ 关注、✅ 取消，补货时通知你。")
	return b.String(), buttons
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// ---- 站点 ----

func (h botHandler) sites(ctx context.Context, from tgbot.User, chatID, messageID int64, page int) {
	sites, err := h.e.store.ListSites(ctx)
	if err != nil {
		return
	}
	var enabled []domain.Site
	for _, site := range sites {
		if site.Enabled {
			enabled = append(enabled, site)
		}
	}
	sort.Slice(enabled, func(i, j int) bool {
		return strings.ToLower(firstNonEmpty(enabled[i].Name, enabled[i].ID)) < strings.ToLower(firstNonEmpty(enabled[j].Name, enabled[j].ID))
	})
	pages := (len(enabled) + sitesPerPage - 1) / sitesPerPage
	page = min(max(page, 0), max(pages-1, 0))
	followed := map[string]time.Time{}
	if user, err := h.e.store.UserByTelegramID(ctx, from.ID); err == nil {
		followed, _ = h.e.store.UserSiteSubs(ctx, user.ID)
	}
	var buttons [][]tgbot.Button
	for _, site := range enabled[page*sitesPerPage : min(len(enabled), (page+1)*sitesPerPage)] {
		label := firstNonEmpty(site.Name, site.ID)
		if _, ok := followed[site.ID]; ok {
			label = "✅ " + label
		}
		buttons = append(buttons, []tgbot.Button{{Text: label, Data: fmt.Sprintf("ts:%d:%s", page, site.ID)}})
	}
	var nav []tgbot.Button
	if page > 0 {
		nav = append(nav, tgbot.Button{Text: "◀ 上一页", Data: "sp:" + strconv.Itoa(page-1)})
	}
	if page < pages-1 {
		nav = append(nav, tgbot.Button{Text: "下一页 ▶", Data: "sp:" + strconv.Itoa(page+1)})
	}
	if len(nav) > 0 {
		buttons = append(buttons, nav)
	}
	text := fmt.Sprintf("🏷 <b>关注整个站点</b>（第 %d / %d 页）\n站点里任何商品补货都会通知你，最多 %d 个。点站点名关注，带 ✅ 的再点取消。\n已关注 %d 个。", page+1, max(pages, 1), siteFollowLimit, len(followed))
	if messageID != 0 {
		h.edit(chatID, messageID, text, buttons)
		return
	}
	h.reply(chatID, text, buttons...)
}

// ---- 我的关注 ----

func (h botHandler) list(ctx context.Context, from tgbot.User, chatID int64) {
	user, err := h.e.store.UserByTelegramID(ctx, from.ID)
	if err != nil {
		h.reply(chatID, "你还没有关注任何东西。\n用 /search 搜商品，或 /sites 关注整个站点。")
		return
	}
	text, buttons := h.renderList(ctx, user.ID)
	h.reply(chatID, text, buttons...)
}

func (h botHandler) renderList(ctx context.Context, userID string) (string, [][]tgbot.Button) {
	subs, _ := h.e.store.ListUserSubs(ctx, userID)
	siteSubs, _ := h.e.store.UserSiteSubs(ctx, userID)
	if len(subs) == 0 && len(siteSubs) == 0 {
		return "你还没有关注任何东西。\n用 /search 搜商品，或 /sites 关注整个站点。", nil
	}
	var b strings.Builder
	var buttons [][]tgbot.Button
	if len(siteSubs) > 0 {
		ids := make([]string, 0, len(siteSubs))
		for id := range siteSubs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		fmt.Fprintf(&b, "🏷 <b>站点</b>（%d）", len(ids))
		for _, id := range ids {
			site, _ := h.e.store.GetSite(ctx, id)
			name := firstNonEmpty(site.Name, id)
			fmt.Fprintf(&b, "\n· %s", tgbot.EscapeHTML(name))
			if len(buttons) < listButtons {
				buttons = append(buttons, []tgbot.Button{{Text: "🔕 站点 · " + name, Data: "us:" + id}})
			}
		}
		b.WriteString("\n\n")
	}
	if len(subs) > 0 {
		fmt.Fprintf(&b, "📦 <b>商品</b>（%d）", len(subs))
		for i, sub := range subs {
			name := sub.ProductID
			if product, err := h.e.store.GetProduct(ctx, sub.SiteID, sub.ProductID); err == nil && product.Name != "" {
				name = product.Name
			}
			site, _ := h.e.store.GetSite(ctx, sub.SiteID)
			fmt.Fprintf(&b, "\n%d. %s · %s", i+1, tgbot.EscapeHTML(firstNonEmpty(site.Name, sub.SiteID)), tgbot.EscapeHTML(name))
			if len(buttons) < listButtons {
				buttons = append(buttons, []tgbot.Button{{Text: fmt.Sprintf("🔕 商品 %d", i+1), Data: "unsub:" + tgbot.FormatID(sub.ID)}})
			}
		}
	}
	return strings.TrimSpace(b.String()), buttons
}

// ---- 按钮 ----

func (h botHandler) Callback(ctx context.Context, from tgbot.User, chatID, messageID int64, data string) string {
	kind, arg, _ := strings.Cut(data, ":")
	switch kind {
	case "login":
		resumeURL, err := h.e.confirmLogin(ctx, from, arg)
		if err != nil {
			msg := err.Error()
			if errors.Is(err, ErrSignupClosed) {
				msg = "暂未开放新用户注册"
			}
			h.edit(chatID, messageID, "⚠️ "+tgbot.EscapeHTML(msg), nil)
			return msg
		}
		var buttons [][]tgbot.Button
		if resumeURL != "" {
			buttons = [][]tgbot.Button{{{Text: "↩️ 返回网页", URL: resumeURL}}}
		}
		h.edit(chatID, messageID, "✅ 已确认登录，回到网页即可（原来的网页会自动登录）。\n\n以后关注的商品补货时会在这里通知你。", buttons)
		return "已登录"
	case "deny":
		h.e.denyLogin(arg, "已在 Telegram 里拒绝")
		h.edit(chatID, messageID, "已忽略这次登录请求。", nil)
		return ""
	case "unsub":
		id, err := strconv.ParseInt(arg, 10, 64)
		user, userErr := h.e.store.UserByTelegramID(ctx, from.ID)
		if err != nil || userErr != nil {
			return "操作无效"
		}
		if _, err := h.e.store.RemoveUserSubByID(ctx, user.ID, id); err != nil {
			return "已经取消过了"
		}
		return "已取消关注"
	case "us":
		user, err := h.e.store.UserByTelegramID(ctx, from.ID)
		if err != nil {
			return "操作无效"
		}
		_ = h.e.store.RemoveSiteSub(ctx, user.ID, arg)
		return "已取消关注站点"
	case "sp":
		page, _ := strconv.Atoi(arg)
		h.sites(ctx, from, chatID, messageID, page)
		return ""
	case "ts":
		pageText, siteID, _ := strings.Cut(arg, ":")
		page, _ := strconv.Atoi(pageText)
		user, err := h.ensureUser(ctx, from)
		if err != nil {
			return err.Error()
		}
		site, err := h.e.store.GetSite(ctx, siteID)
		if err != nil || !site.Enabled {
			return "站点不可用"
		}
		on, err := h.e.store.ToggleSiteSub(ctx, user.ID, siteID, siteFollowLimit)
		if errors.Is(err, store.ErrSubLimit) {
			return fmt.Sprintf("最多关注 %d 个站点", siteFollowLimit)
		}
		if err != nil {
			return "操作失败"
		}
		h.sites(ctx, from, chatID, messageID, page)
		if on {
			return "已关注 " + firstNonEmpty(site.Name, site.ID)
		}
		return "已取消关注"
	case "tp":
		index, _ := strconv.Atoi(arg)
		st := h.state(chatID)
		if index < 0 || index >= len(st.results) || time.Since(st.resultsAt) > botCacheTTL {
			return "结果已过期，请重新搜索"
		}
		key := st.results[index]
		user, err := h.ensureUser(ctx, from)
		if err != nil {
			return err.Error()
		}
		toast := ""
		subs, _ := h.e.store.ListUserSubs(ctx, user.ID)
		following := false
		for _, sub := range subs {
			if sub.SiteID == key.SiteID && sub.ProductID == key.ProductID {
				following = true
			}
		}
		if following {
			_ = h.e.store.RemoveUserSub(ctx, user.ID, key.SiteID, key.ProductID)
			toast = "已取消关注"
		} else if _, err := h.e.Subscribe(ctx, user.ID, key.SiteID, key.ProductID); err != nil {
			if errors.Is(err, ErrInvalid) {
				return strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")
			}
			return "关注失败"
		} else {
			toast = "已关注，补货时通知你"
		}
		text, buttons := h.renderSearch(ctx, chatID, "", 0)
		h.edit(chatID, messageID, strings.TrimSpace(text), buttons)
		return toast
	}
	return ""
}

func (h botHandler) Blocked(chatID int64) {
	ctx, cancel := context.WithTimeout(h.e.rootCtx, 5*time.Second)
	defer cancel()
	if err := h.e.store.SetTelegramBlocked(ctx, chatID, true); err != nil {
		h.e.log.Warn("mark telegram blocked", "chat", chatID, "err", err)
	}
}

// FollowSite 网页上关注整个站点（与 bot /sites 同一份数据）。
func (e *Engine) FollowSite(ctx context.Context, userID, siteID string) error {
	site, err := e.store.GetSite(ctx, siteID)
	if err != nil || !site.Enabled {
		return store.ErrNotFound
	}
	if err := e.store.AddSiteSub(ctx, userID, siteID, siteFollowLimit); errors.Is(err, store.ErrSubLimit) {
		return invalidf("最多关注 %d 个站点", siteFollowLimit)
	} else if err != nil {
		return err
	}
	return nil
}
