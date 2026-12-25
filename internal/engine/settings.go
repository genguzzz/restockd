package engine

import (
	"context"
	"github.com/genguzzz/restockd/internal/proxypool"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/egress"
	"github.com/genguzzz/restockd/internal/notify"
	"github.com/genguzzz/restockd/internal/sms"
)

// SettingsKey 设置在 settings 表中的键。
const SettingsKey = "app"

// SecretMask 密钥字段对外展示的占位符；写回时原样传回表示不修改。
const SecretMask = "******"

const (
	defaultIdleInterval   = time.Hour
	defaultOrderMarkTTL   = 12 * time.Hour
	defaultViewerInterval = 5 * time.Minute
	defaultManualTimeout  = 5 * time.Minute
	defaultAccountCheck   = time.Hour
)

// Settings 全局设置。
type Settings struct {
	Telegram     notify.TelegramConfig `json:"telegram"`
	Email        notify.EmailConfig    `json:"email"`
	Bark         notify.BarkConfig     `json:"bark"`
	Solver       SolverSettings        `json:"solver"`
	Polling      PollingSettings       `json:"polling"`
	Egress       egress.Settings       `json:"egress"`
	Orders       OrderSettings         `json:"orders"`
	Accounts     AccountSettings       `json:"accounts"`
	SMS          SMSSettings           `json:"sms"`
	Mail         MailSettings          `json:"mail"`
	AutoWatch    AutoWatchSettings     `json:"auto_watch"`
	NotifyEvents []string              `json:"notify_events"`
	PublicBot    PublicBotSettings     `json:"public_bot"`
}

// PublicBotSettings 公开 bot：普通用户用 Telegram 一键登录、关注商品收补货推送（一个 bot 服务全部用户）。
// 与上面管理员自己的 Telegram 通知（telegram）是两个 bot。
type PublicBotSettings struct {
	Enabled bool   `json:"enabled"`
	Token   string `json:"token"`
	// SubLimit 每个普通用户最多关注的商品数，0 = 默认 50。
	SubLimit int `json:"sub_limit"`
	// SignupClosed 关闭后只有已有用户能登录，新用户不能注册。
	SignupClosed bool `json:"signup_closed"`
	// SiteURL bot 消息里「打开网页」等链接用的站点地址（如套了 CDN 的公开域名）；空则用服务的 PublicURL。
	SiteURL string `json:"site_url"`
}

// Limit 生效的关注上限。
func (p PublicBotSettings) Limit() int {
	if p.SubLimit > 0 {
		return p.SubLimit
	}
	return defaultSubLimit
}

// SolverSettings 验证码求解设置。
type SolverSettings struct {
	FlareSolverrURL  string `json:"flaresolverr_url"`
	ExternalURL      string `json:"external_url"`
	ExternalToken    string `json:"external_token"`
	ManualTimeoutSec int    `json:"manual_timeout_sec"`
	// Exits 站点自身出口解不出普通 token 验证码时，按顺序改试的备用出口 ID（空则只用站点自身出口）。
	Exits []string `json:"exits"`
}

// overlay 用 o 的非空字段覆盖 s。
func (s SolverSettings) overlay(o SolverSettings) SolverSettings {
	if o.FlareSolverrURL != "" {
		s.FlareSolverrURL = o.FlareSolverrURL
	}
	if o.ExternalURL != "" {
		s.ExternalURL = o.ExternalURL
	}
	if o.ExternalToken != "" {
		s.ExternalToken = o.ExternalToken
	}
	if o.ManualTimeoutSec > 0 {
		s.ManualTimeoutSec = o.ManualTimeoutSec
	}
	if len(o.Exits) > 0 {
		s.Exits = slices.Clone(o.Exits)
	}
	return s
}

func (s SolverSettings) manualTimeout() time.Duration {
	if s.ManualTimeoutSec > 0 {
		return time.Duration(s.ManualTimeoutSec) * time.Second
	}
	return defaultManualTimeout
}

// PollingSettings 无关注站点的降频策略；0 表示使用默认值。
// PollingSettings 轮询策略。默认每个站点都按自身间隔轮询（新站点通常 1 分钟）；Lazy 打开后，没有关注
// （管理员关注规则或普通用户关注）的站点才降频到 IdleInterval / ViewerInterval，用于节省流量。
type PollingSettings struct {
	Lazy              bool `json:"lazy"`
	IdleIntervalSec   int  `json:"idle_interval_sec"`
	ViewerIntervalSec int  `json:"viewer_interval_sec"`
}

func (p PollingSettings) idle() time.Duration {
	if p.IdleIntervalSec > 0 {
		return time.Duration(domain.AlignInterval(p.IdleIntervalSec)) * time.Second
	}
	return defaultIdleInterval
}

func (p PollingSettings) viewer() time.Duration {
	if p.ViewerIntervalSec > 0 {
		return time.Duration(domain.AlignInterval(p.ViewerIntervalSec)) * time.Second
	}
	return defaultViewerInterval
}

// OrderSettings 下单相关；0 表示使用默认值。
type OrderSettings struct {
	// MarkHours 商品上「已锁单 / 已试下单 / 上次失败」标记的有效期，同时是手动真实下单的防重复窗口。
	MarkHours int `json:"mark_hours"`
}

// MarkTTL 下单标记有效期（默认 12 小时）。
func (o OrderSettings) MarkTTL() time.Duration {
	if o.MarkHours > 0 {
		return time.Duration(o.MarkHours) * time.Hour
	}
	return defaultOrderMarkTTL
}

// SMSSettings 短信验证码来源（smshub master）；URL 为空表示不启用，站点要短信验证时账号只标记待处理。
type SMSSettings struct {
	URL        string `json:"url"`
	Token      string `json:"token"`
	TimeoutSec int    `json:"timeout_sec"`
}

// MailSettings 邮件验证码来源（mailhub，/api/wait 与 smshub 同构）；URL 为空表示不启用，
// 站点登录要邮件验证码（如搬瓦工新设备验证）时自动登录会失败，只能手动粘贴 Cookie。
type MailSettings struct {
	URL        string `json:"url"`
	Token      string `json:"token"`
	TimeoutSec int    `json:"timeout_sec"`
}

// AutoWatchSettings 按补货后多久售罄自动增减关注；0 表示使用默认值。
type AutoWatchSettings struct {
	// Disabled 关闭自动添加 / 停用关注。
	Disabled bool `json:"disabled"`
	// HotSoldOutMin 补货后多少分钟内售罄算一次「秒没」（默认 3）。
	HotSoldOutMin int `json:"hot_sold_out_min"`
	// HotCount 30 天内「秒没」达到几次自动加关注（有可用账号时同时开号池自动锁单，默认 2）。
	HotCount int `json:"hot_count"`
	// ColdUnsoldMin 关注的商品在售超过多少分钟仍没卖完就自动停用关注（默认 30）。
	ColdUnsoldMin int `json:"cold_unsold_min"`
}

const (
	defaultHotSoldOut = 3 * time.Minute
	defaultHotCount   = 2
	defaultColdUnsold = 30 * time.Minute
	// hotLookback 统计「秒没」次数的时间范围。
	hotLookback = 30 * 24 * time.Hour
)

func (a AutoWatchSettings) hotSoldOut() time.Duration {
	if a.HotSoldOutMin > 0 {
		return time.Duration(a.HotSoldOutMin) * time.Minute
	}
	return defaultHotSoldOut
}

func (a AutoWatchSettings) hotCount() int {
	if a.HotCount > 0 {
		return a.HotCount
	}
	return defaultHotCount
}

func (a AutoWatchSettings) coldUnsold() time.Duration {
	if a.ColdUnsoldMin > 0 {
		return time.Duration(a.ColdUnsoldMin) * time.Minute
	}
	return defaultColdUnsold
}

// AccountSettings 账号巡检。
type AccountSettings struct {
	// CheckIntervalMin 定期校验登录状态的间隔（分钟），0 关闭。会话失效时自动登录，密码被拒则移出号池并告警。
	CheckIntervalMin int `json:"check_interval_min"`
	// LinkTemplate 锁单通知里「打开账号页」的地址，{username} 换成账号用户名（如 https://desk.example.com/admin/m/{username}）；空则不附。
	LinkTemplate string `json:"link_template"`
}

const usernamePlaceholder = "{username}"

// accountLink 账号管理页地址；未配置模板或账号没有用户名时为空。
func (a AccountSettings) accountLink(username string) string {
	template := strings.TrimSpace(a.LinkTemplate)
	if template == "" || username == "" {
		return ""
	}
	return strings.ReplaceAll(template, usernamePlaceholder, url.PathEscape(username))
}

func (a AccountSettings) checkInterval() time.Duration {
	return time.Duration(max(a.CheckIntervalMin, 0)) * time.Minute
}

// DefaultSettings 初始设置。
func DefaultSettings() Settings {
	return Settings{
		Email:        notify.EmailConfig{Port: 587, StartTLS: true},
		Solver:       SolverSettings{FlareSolverrURL: "http://127.0.0.1:8191", ManualTimeoutSec: int(defaultManualTimeout / time.Second)},
		Polling:      PollingSettings{IdleIntervalSec: int(defaultIdleInterval / time.Second), ViewerIntervalSec: int(defaultViewerInterval / time.Second)},
		Orders:       OrderSettings{MarkHours: int(defaultOrderMarkTTL / time.Hour)},
		Accounts:     AccountSettings{CheckIntervalMin: int(defaultAccountCheck / time.Minute)},
		AutoWatch:    AutoWatchSettings{HotSoldOutMin: int(defaultHotSoldOut / time.Minute), HotCount: defaultHotCount, ColdUnsoldMin: int(defaultColdUnsold / time.Minute)},
		NotifyEvents: []string{string(domain.EventRestock), string(domain.EventOrder), string(domain.EventChallenge), string(domain.EventAccount), string(domain.EventPollError), string(domain.EventWatch)},
	}
}

// Redacted 对外展示的副本：密钥打码，列表字段不为 null。
func (s Settings) Redacted() Settings {
	s.Telegram.BotToken = mask(s.Telegram.BotToken)
	s.Email.Password = mask(s.Email.Password)
	s.Bark.DeviceURLs = mask(s.Bark.DeviceURLs)
	s.Solver.ExternalToken = mask(s.Solver.ExternalToken)
	s.SMS.Token = mask(s.SMS.Token)
	s.Mail.Token = mask(s.Mail.Token)
	s.PublicBot.Token = mask(s.PublicBot.Token)
	proxies := make([]egress.Proxy, len(s.Egress.Proxies))
	for i, proxy := range s.Egress.Proxies {
		proxy.URL = redactProxyURL(proxy.URL)
		proxies[i] = proxy
	}
	s.Egress.Proxies = proxies
	s.Egress.Default = append([]string{}, s.Egress.Default...)
	s.Solver.Exits = append([]string{}, s.Solver.Exits...)
	s.NotifyEvents = append([]string{}, s.NotifyEvents...)
	return s
}

// withSecretsFrom 把传回的打码字段还原为 current 中的原值（代理地址只还原密码）。
func (s Settings) withSecretsFrom(current Settings) Settings {
	s.Telegram.BotToken = keep(s.Telegram.BotToken, current.Telegram.BotToken)
	s.Email.Password = keep(s.Email.Password, current.Email.Password)
	s.Bark.DeviceURLs = keep(s.Bark.DeviceURLs, current.Bark.DeviceURLs)
	s.Solver.ExternalToken = keep(s.Solver.ExternalToken, current.Solver.ExternalToken)
	s.SMS.Token = keep(s.SMS.Token, current.SMS.Token)
	s.Mail.Token = keep(s.Mail.Token, current.Mail.Token)
	s.PublicBot.Token = keep(s.PublicBot.Token, current.PublicBot.Token)
	stored := map[string]string{}
	for _, proxy := range current.Egress.Proxies {
		stored[proxy.ID] = proxy.URL
	}
	proxies := make([]egress.Proxy, len(s.Egress.Proxies))
	for i, proxy := range s.Egress.Proxies {
		proxy.URL = mergeProxyURL(proxy.URL, stored[proxy.ID])
		proxies[i] = proxy
	}
	s.Egress.Proxies = proxies
	return s
}

// Validate 代理 ID 必填、唯一且不能是内置的 direct；公开 bot 的站点地址须是 http(s) 绝对地址。
func (s Settings) Validate() error {
	if raw := strings.TrimSpace(s.PublicBot.SiteURL); raw != "" {
		parsed, err := url.Parse(raw)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return invalidf("public_bot.site_url must be an http(s) URL like https://restock.example.com")
		}
	}
	if raw := strings.TrimSpace(s.Accounts.LinkTemplate); raw != "" {
		parsed, err := url.Parse(strings.ReplaceAll(raw, usernamePlaceholder, "user"))
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || !strings.Contains(raw, usernamePlaceholder) {
			return invalidf("accounts.link_template must be an http(s) URL containing %s", usernamePlaceholder)
		}
	}
	seen := map[string]bool{}
	for _, proxy := range s.Egress.Proxies {
		id := strings.TrimSpace(proxy.ID)
		if id == "" || id == egress.Direct {
			return invalidf("proxy id is required and must not be %q", egress.Direct)
		}
		if strings.HasPrefix(id, proxypool.NodePrefix) || strings.HasPrefix(id, proxypool.GroupPrefix) {
			return invalidf("proxy id %q must not start with %q or %q (reserved for subscription exits)", id, proxypool.NodePrefix, proxypool.GroupPrefix)
		}
		if seen[id] {
			return invalidf("duplicate proxy id %q", id)
		}
		seen[id] = true
	}
	return nil
}

func mask(value string) string {
	if value == "" {
		return ""
	}
	return SecretMask
}

func keep(incoming, current string) string {
	if incoming == SecretMask {
		return current
	}
	return incoming
}

// redactProxyURL 隐去代理地址里的密码：socks5://user:******@host:port。
// 直接在原文上替换，不比较重新编码后的 userinfo：密码含 !、*、小写 %2f 等字符时两者写法不同。
// 认不准密码在哪的地址（解析失败、漏写协议、密码里有未转义的 / ? #）整串打码。
func redactProxyURL(raw string) string {
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return SecretMask
	}
	start := strings.Index(raw, "://") + len("://")
	end := len(raw)
	if i := strings.IndexAny(raw[start:], "/?#"); i >= 0 {
		end = start + i
	}
	if strings.Contains(raw[end:], "@") {
		return SecretMask
	}
	at := strings.LastIndex(raw[start:end], "@")
	if at < 0 {
		return raw
	}
	colon := strings.Index(raw[start:start+at], ":")
	if colon < 0 {
		return raw
	}
	return raw[:start+colon+1] + SecretMask + raw[start+at:]
}

// mergeProxyURL 传回的地址密码为打码值时换回 stored 中的密码，其余部分（主机、端口、用户名）以传回的为准；
// 整串都是打码值时原样沿用 stored。
func mergeProxyURL(incoming, stored string) string {
	if incoming == SecretMask {
		return stored
	}
	parsed, err := url.Parse(incoming)
	if err != nil || parsed.User == nil {
		return incoming
	}
	if password, has := parsed.User.Password(); !has || password != SecretMask {
		return incoming
	}
	parsed.User = url.User(parsed.User.Username())
	if old, err := url.Parse(stored); err == nil && old.User != nil {
		if password, has := old.User.Password(); has {
			parsed.User = url.UserPassword(parsed.User.Username(), password)
		}
	}
	return parsed.String()
}

// Settings 当前设置副本（含密钥，对外请用 Redacted）。
func (e *Engine) Settings() Settings {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.settings
}

// SaveSettings 还原打码密钥、校验、持久化并应用；删除的代理同时从各站点与求解备用出口列表中移除。
func (e *Engine) SaveSettings(ctx context.Context, incoming Settings) error {
	current := e.Settings()
	settings := incoming.withSecretsFrom(current)
	if err := settings.Validate(); err != nil {
		return err
	}
	known := knownExits(e.composeEgress(settings.Egress))
	removed := removedProxyIDs(current.Egress.Proxies, settings.Egress.Proxies)
	exits, err := normalizeSolverExits(settings.Solver.Exits, known, current.Solver.Exits, removed)
	if err != nil {
		return err
	}
	settings.Solver.Exits = exits
	if err := e.store.PutSetting(ctx, SettingsKey, settings); err != nil {
		return err
	}
	e.ApplySettings(settings)
	return e.pruneSiteEgress(ctx, settings.Egress)
}

func knownExits(settings egress.Settings) map[string]bool {
	known := map[string]bool{egress.Direct: true}
	for _, proxy := range settings.Proxies {
		if id := strings.TrimSpace(proxy.ID); id != "" {
			known[id] = true
		}
	}
	for id := range settings.Groups {
		known[id] = true
	}
	return known
}

func removedProxyIDs(previous, next []egress.Proxy) map[string]bool {
	kept := make(map[string]bool, len(next))
	for _, proxy := range next {
		kept[strings.TrimSpace(proxy.ID)] = true
	}
	removed := map[string]bool{}
	for _, proxy := range previous {
		if id := strings.TrimSpace(proxy.ID); id != "" && !kept[id] {
			removed[id] = true
		}
	}
	return removed
}

func normalizeSolverExits(exits []string, known map[string]bool, previous []string, removed map[string]bool) ([]string, error) {
	if len(exits) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(exits))
	seen := make(map[string]bool, len(exits))
	for _, raw := range exits {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, invalidf("solver exit id must not be empty")
		}
		if !known[id] {
			if removed[id] && slices.Contains(previous, id) {
				continue
			}
			return nil, invalidf("unknown solver exit %q", id)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// pruneSiteEgress 去掉站点、关注与求解备用出口列表里已不存在的出口 ID（否则站点会一直报 ErrNoEgress，设置再保存也会失败）。
func (e *Engine) pruneSiteEgress(ctx context.Context, settings egress.Settings) error {
	known := knownExits(e.composeEgress(settings))
	e.docMu.Lock()
	defer e.docMu.Unlock()
	current := e.Settings()
	if pruned := slices.DeleteFunc(slices.Clone(current.Solver.Exits), func(id string) bool { return !known[id] }); len(pruned) != len(current.Solver.Exits) {
		current.Solver.Exits = pruned
		if err := e.store.PutSetting(ctx, SettingsKey, current); err != nil {
			return err
		}
		e.mu.Lock()
		e.settings.Solver.Exits = pruned
		e.mu.Unlock()
	}
	sites, err := e.store.ListSites(ctx)
	if err != nil {
		return err
	}
	for _, site := range sites {
		pruned := slices.DeleteFunc(slices.Clone(site.Egress), func(id string) bool { return !known[id] })
		if len(pruned) == len(site.Egress) {
			continue
		}
		site.Egress = pruned
		if err := e.store.SaveSite(ctx, site); err != nil {
			return err
		}
		e.bus.Publish("site", site)
	}
	watches, err := e.store.ListWatches(ctx, "")
	if err != nil {
		return err
	}
	for _, watch := range watches {
		pruned := slices.DeleteFunc(slices.Clone(watch.Egress), func(id string) bool { return !known[id] })
		if len(pruned) == len(watch.Egress) {
			continue
		}
		watch.Egress = pruned
		if err := e.store.SaveWatch(ctx, watch); err != nil {
			return err
		}
		e.bus.Publish("watch", watch)
	}
	return nil
}

// smsReceiver 按当前设置构造 smshub 客户端；未配置返回 nil。
func (e *Engine) smsReceiver() sms.Receiver {
	settings := e.Settings().SMS
	if strings.TrimSpace(settings.URL) == "" {
		return nil
	}
	return &sms.Client{URL: strings.TrimSpace(settings.URL), Token: settings.Token, Timeout: time.Duration(settings.TimeoutSec) * time.Second}
}

// mailReceiver 按当前设置构造 mailhub 客户端（接口与 smshub 相同：/api/wait?to=&since=&timeout=）；未配置返回 nil。
func (e *Engine) mailReceiver() sms.Receiver {
	settings := e.Settings().Mail
	if strings.TrimSpace(settings.URL) == "" {
		return nil
	}
	return &sms.Client{URL: strings.TrimSpace(settings.URL), Token: settings.Token, Timeout: time.Duration(settings.TimeoutSec) * time.Second, Service: "mailhub"}
}
