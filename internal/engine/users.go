package engine

// 普通用户：Telegram 一键登录（公开 bot）、关注商品、补货推送。
//
// 登录：网页 StartLogin 拿一次性令牌与 bot 深链 → 用户在 Telegram 点 Start（/start login_<令牌>）→ bot 回一条
// 「确认登录网页」按钮（防止别人发来的链接让自己的账号登进别人的浏览器）→ 点确认后令牌绑定用户 → 网页
// PollLogin 拿到用户 ID 建会话。令牌 10 分钟过期、一次性。
//
// 推送：补货事件 → store.SubRecipients（按商品索引一次查出收件人）→ 每人一条消息进 bot 发送队列（全局与
// 单聊限速见 tgbot）。同一用户同一商品 5 分钟内只推一次，避免库存抖动刷屏。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/store"
	"github.com/genguzzz/restockd/internal/tgbot"
)

const (
	defaultSubLimit   = 50
	loginTokenTTL     = 10 * time.Minute
	maxPendingLogins  = 10000
	userNotifyCooling = 5 * time.Minute
	loginStartPrefix  = "login_"
)

// ErrBotUnavailable 公开 bot 未配置或未就绪。
var ErrBotUnavailable = errors.New("public telegram bot is not configured")

// ErrSignupClosed 关闭了新用户注册。
var ErrSignupClosed = errors.New("signup is closed")

// LoginState 网页轮询登录令牌的结果。
type LoginState string

const (
	LoginPending LoginState = "pending"
	LoginDone    LoginState = "done"
	LoginExpired LoginState = "expired"
	LoginDenied  LoginState = "denied"
)

type pendingLogin struct {
	expires time.Time
	userID  string
	denied  string
	// origin 发起登录的站点（https://<host>，仅限本服务的域名），redirect 登录后回到的页面路径。
	origin   string
	redirect string
}

// resumeLogin bot 里确认后给的「返回网页」一次性链接：打开它的浏览器直接登录（Telegram 里打开的
// 往往是另一个浏览器 / 内置浏览器，和发起登录的标签页不共享 Cookie）。
type resumeLogin struct {
	expires  time.Time
	userID   string
	redirect string
}

// userHub 公开 bot 与普通用户状态（挂在 Engine 上）。
type userHub struct {
	mu       sync.Mutex
	bot      *tgbot.Bot
	token    string
	cancel   context.CancelFunc
	logins   map[string]*pendingLogin
	resumes  map[string]*resumeLogin
	notified map[string]time.Time
	ready    bool
}

// applyPublicBot token 变化（或开关）时重启 bot。
func (e *Engine) applyPublicBot(settings PublicBotSettings) {
	if e.rootCtx == nil {
		return
	}
	hub := &e.users
	token := ""
	if settings.Enabled {
		token = strings.TrimSpace(settings.Token)
	}
	hub.mu.Lock()
	if token == hub.token {
		hub.mu.Unlock()
		return
	}
	if hub.cancel != nil {
		hub.cancel()
	}
	hub.bot, hub.cancel, hub.token, hub.ready = nil, nil, token, false
	if hub.logins == nil {
		hub.logins, hub.notified, hub.resumes = map[string]*pendingLogin{}, map[string]time.Time{}, map[string]*resumeLogin{}
	}
	if token == "" {
		hub.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(e.rootCtx)
	bot := tgbot.New(token, nil, e.log)
	if e.telegramAPI != "" {
		bot.SetBaseURL(e.telegramAPI)
	}
	hub.bot, hub.cancel = bot, cancel
	hub.mu.Unlock()
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		for ctx.Err() == nil {
			meCtx, meCancel := context.WithTimeout(ctx, 20*time.Second)
			me, err := bot.Me(meCtx)
			meCancel()
			if err == nil {
				e.log.Info("public bot ready", "username", me.Username)
				hub.mu.Lock()
				hub.ready = hub.bot == bot
				hub.mu.Unlock()
				break
			}
			e.log.Warn("public bot getMe failed", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Minute):
			}
		}
		bot.Run(ctx, botHandler{e: e})
	}()
}

// publicBot 就绪的 bot（未就绪返回 nil）。
func (e *Engine) publicBot() *tgbot.Bot {
	e.users.mu.Lock()
	defer e.users.mu.Unlock()
	if !e.users.ready {
		return nil
	}
	return e.users.bot
}

// PublicBotStatus 供界面显示：是否就绪、bot 用户名、发送队列长度。
func (e *Engine) PublicBotStatus() map[string]any {
	bot := e.publicBot()
	if bot == nil {
		return map[string]any{"ready": false}
	}
	return map[string]any{"ready": true, "username": bot.Username(), "queue": bot.QueueLen()}
}

// LoginOrigin 发起登录请求的站点地址：host 是本服务登记的域名（PublicURL 或 public_bot.site_url）时返回
// https://<host>，否则空（「返回网页」链接退回 site_url / PublicURL）。不信任任意 Host，防止伪造跳转。
func (e *Engine) LoginOrigin(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	for _, base := range []string{e.publicURL, e.Settings().PublicBot.SiteURL} {
		if parsed, err := url.Parse(strings.TrimSpace(base)); err == nil && parsed.Host != "" && strings.EqualFold(parsed.Host, host) {
			return parsed.Scheme + "://" + parsed.Host
		}
	}
	return ""
}

// safeRedirect 只接受站内路径（/ 开头、不是 //），否则空。
func safeRedirect(path string) string {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") || strings.ContainsAny(path, "\\\r\n") || len(path) > 300 {
		return ""
	}
	return path
}

// StartLogin 生成一次性登录令牌，返回令牌、bot 深链与过期时间。origin 见 LoginOrigin，redirect 为登录后回到的站内路径。
func (e *Engine) StartLogin(origin, redirect string) (string, string, time.Time, error) {
	bot := e.publicBot()
	if bot == nil || bot.Username() == "" {
		return "", "", time.Time{}, ErrBotUnavailable
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", "", time.Time{}, err
	}
	token := hex.EncodeToString(raw)
	expires := time.Now().Add(loginTokenTTL)
	hub := &e.users
	hub.mu.Lock()
	hub.pruneLoginsLocked()
	if len(hub.logins) >= maxPendingLogins {
		hub.mu.Unlock()
		return "", "", time.Time{}, invalidf("too many pending logins, try again later")
	}
	hub.logins[token] = &pendingLogin{expires: expires, origin: origin, redirect: safeRedirect(redirect)}
	hub.mu.Unlock()
	return token, "https://t.me/" + bot.Username() + "?start=" + loginStartPrefix + token, expires, nil
}

func (h *userHub) pruneLoginsLocked() {
	now := time.Now()
	for token, login := range h.logins {
		if now.After(login.expires) {
			delete(h.logins, token)
		}
	}
	for code, resume := range h.resumes {
		if now.After(resume.expires) {
			delete(h.resumes, code)
		}
	}
}

// ResumeLogin 「返回网页」链接：一次性，返回用户 ID 与登录后要去的路径。
func (e *Engine) ResumeLogin(code string) (string, string, bool) {
	hub := &e.users
	hub.mu.Lock()
	defer hub.mu.Unlock()
	resume, ok := hub.resumes[code]
	delete(hub.resumes, code)
	if !ok || time.Now().After(resume.expires) {
		return "", "", false
	}
	return resume.userID, resume.redirect, true
}

// PollLogin 网页轮询：完成时返回用户 ID（令牌随即作废）。
func (e *Engine) PollLogin(token string) (LoginState, string, string) {
	hub := &e.users
	hub.mu.Lock()
	defer hub.mu.Unlock()
	login, ok := hub.logins[token]
	if !ok || time.Now().After(login.expires) {
		delete(hub.logins, token)
		return LoginExpired, "", ""
	}
	if login.denied != "" {
		delete(hub.logins, token)
		return LoginDenied, "", login.denied
	}
	if login.userID == "" {
		return LoginPending, "", ""
	}
	delete(hub.logins, token)
	return LoginDone, login.userID, ""
}

// confirmLogin bot 里点了「确认登录」：建 / 取用户并把令牌绑到用户。
func (e *Engine) confirmLogin(ctx context.Context, from tgbot.User, token string) (string, error) {
	hub := &e.users
	hub.mu.Lock()
	login, ok := hub.logins[token]
	if !ok || time.Now().After(login.expires) || login.userID != "" {
		hub.mu.Unlock()
		return "", errors.New("登录链接已过期，请回网页重新点「Telegram 登录」")
	}
	hub.mu.Unlock()
	user, err := e.store.UserByTelegramID(ctx, from.ID)
	if errors.Is(err, store.ErrNotFound) && e.Settings().PublicBot.SignupClosed {
		e.denyLogin(token, "暂未开放新用户注册")
		return "", ErrSignupClosed
	}
	if err == nil && user.Disabled {
		e.denyLogin(token, "账号已被停用")
		return "", errors.New("账号已被停用")
	}
	user, created, err := e.store.LoginTelegramUser(ctx, from.ID, from.Username, from.DisplayName())
	if err != nil {
		return "", err
	}
	if created {
		e.log.Info("user registered", "user", user.ID, "tg", from.ID)
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	code := hex.EncodeToString(raw)
	hub.mu.Lock()
	origin := ""
	if login, ok := hub.logins[token]; ok {
		login.userID = user.ID
		origin = login.origin
		hub.resumes[code] = &resumeLogin{expires: time.Now().Add(loginTokenTTL), userID: user.ID, redirect: login.redirect}
	}
	hub.mu.Unlock()
	if origin == "" {
		origin = strings.TrimRight(botHandler{e: e}.siteLink(""), "/")
	}
	if origin == "" {
		return "", nil
	}
	return origin + "/login?resume=" + code, nil
}

func (e *Engine) denyLogin(token, reason string) {
	e.users.mu.Lock()
	if login, ok := e.users.logins[token]; ok {
		login.denied = reason
	}
	e.users.mu.Unlock()
}

// ActiveUser 会话校验用：用户存在且未被停用。
func (e *Engine) ActiveUser(ctx context.Context, id string) (domain.User, error) {
	user, err := e.store.GetUser(ctx, id)
	if err != nil {
		return user, err
	}
	if user.Disabled {
		return user, store.ErrNotFound
	}
	return user, nil
}

// Subscribe 关注商品：只能关注已启用站点上未隐藏的商品。
func (e *Engine) Subscribe(ctx context.Context, userID, siteID, productID string) (domain.UserSub, error) {
	site, err := e.store.GetSite(ctx, siteID)
	if err != nil || !site.Enabled || site.Hidden(productID) {
		return domain.UserSub{}, store.ErrNotFound
	}
	if _, err := e.store.GetProduct(ctx, siteID, productID); err != nil {
		return domain.UserSub{}, err
	}
	sub, err := e.store.AddUserSub(ctx, userID, siteID, productID, e.Settings().PublicBot.Limit())
	if errors.Is(err, store.ErrSubLimit) {
		return sub, invalidf("最多关注 %d 个商品", e.Settings().PublicBot.Limit())
	}
	return sub, err
}

// SendUserTest 给用户发一条测试推送。
func (e *Engine) SendUserTest(ctx context.Context, userID string) error {
	bot := e.publicBot()
	if bot == nil {
		return ErrBotUnavailable
	}
	user, err := e.store.GetUser(ctx, userID)
	if err != nil {
		return err
	}
	err = bot.SendNow(ctx, tgbot.Message{ChatID: user.TelegramID, Text: "✅ restockd 测试推送：你关注的商品补货时会收到这样的消息。"})
	var apiErr *tgbot.APIError
	if errors.As(err, &apiErr) && apiErr.Code == 403 {
		_ = e.store.SetUserFlag(ctx, userID, store.UserTGBlocked, true)
		return invalidf("Telegram 拒收：你停用了 bot，请在 Telegram 里打开 @%s 点 Start 后再试", bot.Username())
	}
	return err
}

// notifySubscribers 补货事件推送给关注了该商品的普通用户（异步，不阻塞轮询）。
func (e *Engine) notifySubscribers(site domain.Site, event domain.Event, product domain.Product) {
	if event.Type != domain.EventRestock || e.publicBot() == nil || !site.Enabled || site.Hidden(event.ProductID) {
		return
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		ctx, cancel := context.WithTimeout(e.rootCtx, 30*time.Second)
		defer cancel()
		recipients, err := e.store.SubRecipients(ctx, site.ID, event.ProductID)
		if err != nil {
			e.log.Warn("load subscribers", "site", site.ID, "product", event.ProductID, "err", err)
			return
		}
		bot := e.publicBot()
		if bot == nil || len(recipients) == 0 {
			return
		}
		text := restockText(site, product, event)
		now := time.Now()
		sent := 0
		var queued []string
		e.users.mu.Lock()
		for key, at := range e.users.notified {
			if now.Sub(at) > userNotifyCooling {
				delete(e.users.notified, key)
			}
		}
		e.users.mu.Unlock()
		for _, r := range recipients {
			key := r.UserID + "|" + site.ID + "|" + event.ProductID
			e.users.mu.Lock()
			last, seen := e.users.notified[key]
			if !seen || now.Sub(last) >= userNotifyCooling {
				e.users.notified[key] = now
			}
			e.users.mu.Unlock()
			if seen && now.Sub(last) < userNotifyCooling {
				continue
			}
			buttons := [][]tgbot.Button{{{Text: "🔕 取消关注", Data: "unsub:" + tgbot.FormatID(r.SubID)}}}
			if strings.HasPrefix(product.URL, "https://") || strings.HasPrefix(product.URL, "http://") {
				buttons = [][]tgbot.Button{{{Text: "🛒 去下单", URL: product.URL}, buttons[0][0]}}
			}
			if bot.Send(tgbot.Message{ChatID: r.TelegramID, Text: text, Buttons: buttons}) {
				sent++
				queued = append(queued, r.UserID)
			}
		}
		if err := e.store.RecordPushes(ctx, queued, now); err != nil {
			e.log.Warn("record pushes", "err", err)
		}
		e.log.Info("subscriber notifications queued", "site", site.ID, "product", event.ProductID, "recipients", len(recipients), "queued", sent)
	}()
}

func restockText(site domain.Site, product domain.Product, event domain.Event) string {
	name := product.Name
	if name == "" {
		name = event.ProductID
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🟢 <b>补货</b> · %s\n<b>%s</b>", tgbot.EscapeHTML(site.Name), tgbot.EscapeHTML(name))
	if where := strings.TrimSpace(strings.Join(nonEmpty(product.Region, product.Line), " · ")); where != "" {
		fmt.Fprintf(&b, "\n%s", tgbot.EscapeHTML(where))
	}
	if price := product.PriceSummary(); price != "" {
		fmt.Fprintf(&b, "\n💰 %s", tgbot.EscapeHTML(price))
	}
	if product.Stock.Qty != nil {
		fmt.Fprintf(&b, " · 库存 %d", *product.Stock.Qty)
	}
	if event.Detail != "" {
		fmt.Fprintf(&b, "\n<i>%s</i>", tgbot.EscapeHTML(event.Detail))
	}
	return b.String()
}

func nonEmpty(values ...string) []string {
	out := values[:0:0]
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

// botHandler 公开 bot 的命令与按钮。
type botHandler struct{ e *Engine }

func (h botHandler) reply(chatID int64, text string, buttons ...[]tgbot.Button) {
	if bot := h.e.publicBot(); bot != nil {
		bot.Send(tgbot.Message{ChatID: chatID, Text: text, Buttons: buttons})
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

func (h botHandler) Command(ctx context.Context, from tgbot.User, chatID int64, command, arg string) {
	switch command {
	case "/start":
		_ = h.e.store.SetTelegramBlocked(ctx, from.ID, false)
		if token, ok := strings.CutPrefix(arg, loginStartPrefix); ok && token != "" {
			h.reply(chatID, "🔐 有人在 restockd 网页上请求用你的 Telegram 账号登录。\n\n如果是你本人刚在网页上点的「Telegram 登录」，请点下面的按钮确认；否则请忽略这条消息。",
				[]tgbot.Button{{Text: "✅ 确认登录网页", Data: "login:" + token}, {Text: "✖ 不是我", Data: "deny:" + token}})
			return
		}
		h.help(chatID)
	case "/list":
		h.list(ctx, from, chatID)
	case "/mute", "/unmute":
		user, err := h.e.store.UserByTelegramID(ctx, from.ID)
		if err != nil {
			h.reply(chatID, "你还没有登录过 restockd 网页。")
			return
		}
		on := command == "/unmute"
		_ = h.e.store.SetUserFlag(ctx, user.ID, store.UserNotify, on)
		if on {
			h.reply(chatID, "🔔 已开启补货推送。")
		} else {
			h.reply(chatID, "🔕 已暂停补货推送，发 /unmute 恢复。")
		}
	default:
		h.help(chatID)
	}
}

func (h botHandler) help(chatID int64) {
	text := "👋 这是 restockd 补货提醒。\n\n在网页上用 Telegram 登录后关注商品，补货时这里会通知你。\n\n/list 我的关注\n/mute 暂停推送　/unmute 恢复推送"
	if link := h.siteLink("/products"); link != "" {
		h.reply(chatID, text, []tgbot.Button{{Text: "打开网页", URL: link}})
		return
	}
	h.reply(chatID, text)
}

func (h botHandler) list(ctx context.Context, from tgbot.User, chatID int64) {
	user, err := h.e.store.UserByTelegramID(ctx, from.ID)
	if err != nil {
		h.reply(chatID, "你还没有登录过 restockd 网页，先在网页上用 Telegram 登录再关注商品。")
		return
	}
	subs, err := h.e.store.ListUserSubs(ctx, user.ID)
	if err != nil || len(subs) == 0 {
		h.reply(chatID, "你还没有关注任何商品。")
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📋 你关注了 %d 个商品：", len(subs))
	var buttons [][]tgbot.Button
	for i, sub := range subs {
		name := sub.ProductID
		if product, err := h.e.store.GetProduct(ctx, sub.SiteID, sub.ProductID); err == nil && product.Name != "" {
			name = product.Name
		}
		siteName := sub.SiteID
		if site, err := h.e.store.GetSite(ctx, sub.SiteID); err == nil && site.Name != "" {
			siteName = site.Name
		}
		fmt.Fprintf(&b, "\n%d. %s · %s", i+1, tgbot.EscapeHTML(siteName), tgbot.EscapeHTML(name))
		if i < 20 {
			buttons = append(buttons, []tgbot.Button{{Text: fmt.Sprintf("🔕 取消 %d", i+1), Data: "unsub:" + tgbot.FormatID(sub.ID)}})
		}
	}
	h.reply(chatID, b.String(), buttons...)
}

func (h botHandler) Callback(ctx context.Context, from tgbot.User, chatID, messageID int64, data string) string {
	bot := h.e.publicBot()
	edit := func(text string) {
		if bot != nil && chatID != 0 && messageID != 0 {
			bot.Send(tgbot.Message{ChatID: chatID, EditID: messageID, Text: text})
		}
	}
	kind, arg, _ := strings.Cut(data, ":")
	switch kind {
	case "login":
		resumeURL, err := h.e.confirmLogin(ctx, from, arg)
		if err != nil {
			msg := err.Error()
			if errors.Is(err, ErrSignupClosed) {
				msg = "暂未开放新用户注册"
			}
			edit("⚠️ " + tgbot.EscapeHTML(msg))
			return msg
		}
		text := "✅ 已确认登录，回到网页即可（原来的网页会自动登录）。\n\n以后关注的商品补货时会在这里通知你。"
		if bot != nil && chatID != 0 && messageID != 0 {
			message := tgbot.Message{ChatID: chatID, EditID: messageID, Text: text}
			if resumeURL != "" {
				message.Buttons = [][]tgbot.Button{{{Text: "↩️ 返回网页", URL: resumeURL}}}
			}
			bot.Send(message)
		}
		return "已登录"
	case "deny":
		h.e.denyLogin(arg, "已在 Telegram 里拒绝")
		edit("已忽略这次登录请求。")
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
