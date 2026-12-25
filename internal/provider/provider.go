// Package provider 定义主机商适配器的统一接口与注册表。
//
// 新增一个主机商 = 新建子包实现 Provider（必选）与 Orderer / SessionChecker / Authenticator（可选），并在 init 中 Register。
// 同一种站点系统（如 WHMCS）只需实现一次，不同商家通过 Site.Config 区分（如商品组、主题差异）。
package provider

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/genguzzz/restockd/internal/domain"
	"github.com/genguzzz/restockd/internal/fetch"
	"github.com/genguzzz/restockd/internal/sms"
	"github.com/genguzzz/restockd/internal/solver"
)

// ErrSessionExpired 账号会话失效：有托管凭据时引擎会自动重新登录，否则需要重新粘贴 Cookie。
var ErrSessionExpired = errors.New("session expired")

// ErrOrderRejected 站点明确拒绝了这笔订单（邀请制、配置校验不过、结算页报错等），重试也不会成功。
var ErrOrderRejected = errors.New("order rejected by site")

// PhoneVerifier 站点要求短信验证手机号时，可以不等下单、立即用账号手机号完成验证（经 Env.SMS 收码）。
type PhoneVerifier interface {
	VerifyPhone(ctx context.Context, env Env) error
}

// ErrAccountAction 账号要先在站点上完成某个手动步骤才能下单（如短信验证手机号），换账号可能成功，重试本账号不会。
// 包装时同时包装 ErrOrderRejected。
var ErrAccountAction = errors.New("account needs action on the site")

// ErrLoginFailed 站点明确拒绝了登录（账号或密码错误、账号被锁等），不应重试。
var ErrLoginFailed = errors.New("login failed")

// ErrOutOfStock 下单时站点返回无货。
var ErrOutOfStock = errors.New("out of stock")

// ErrCouponInvalid 站点明确拒绝了优惠码；为避免原价成交，锁单中止。
var ErrCouponInvalid = errors.New("coupon rejected")

// ErrSiteMaintenance 站点本身停机维护（如 WHMCS「Down for Maintenance」），只能等站点恢复。
var ErrSiteMaintenance = errors.New("site under maintenance")

// ErrNotSupported 该 Provider 不支持此能力。
var ErrNotSupported = errors.New("not supported by provider")

// FieldType 配置字段类型，前端据此渲染表单。
type FieldType string

const (
	FieldText     FieldType = "text"
	FieldList     FieldType = "list"
	FieldBool     FieldType = "bool"
	FieldPassword FieldType = "password"
)

// Field Site.Config 的一个配置项描述。
type Field struct {
	Key         string    `json:"key"`
	Label       string    `json:"label"`
	Type        FieldType `json:"type"`
	Required    bool      `json:"required"`
	Default     string    `json:"default,omitempty"`
	Placeholder string    `json:"placeholder,omitempty"`
	Help        string    `json:"help,omitempty"`
}

// Capabilities Provider 能力声明。
type Capabilities struct {
	Catalog      bool `json:"catalog"`
	Coupon       bool `json:"coupon"`
	Order        bool `json:"order"`
	SessionCheck bool `json:"session_check"`
	// Login 支持用托管的账号密码自动登录（实现 Authenticator）。
	Login bool `json:"login"`
	// Cancel 支持取消未付款订单（实现 Canceler；具体订单仍可能被站点拒绝）。
	Cancel bool `json:"cancel"`
	// PayQR 支持从账单页 / 收银台提取支付二维码（实现 PayQRResolver）。
	PayQR bool `json:"pay_qr,omitempty"`
	// ProductRefresh 支持单商品（或单商品组）快速刷新（实现 ProductRefresher）。
	ProductRefresh bool `json:"product_refresh"`
	// StockNeedsLogin 查询库存是否必须登录（决定监控时是否带账号会话）。
	StockNeedsLogin bool `json:"stock_needs_login"`
	// IsolatedSessions 购物车 / 结算状态只存在登录会话里（如 WHMCS 的 PHP 会话），同一账号可另开会话重新登录后并行下单；
	// 未声明时同一账号的下单串行，避免共用购物车互相清空。
	IsolatedSessions bool `json:"isolated_sessions"`
	// StatelessOrders 下单不依赖服务端购物车等共享状态（一次请求直接提交配置，如魔方 idcsmart 的 settle），
	// 同一账号同一会话可直接并发下单，不排队也不另开会话。
	StatelessOrders bool `json:"stateless_orders"`
}

// Meta Provider 元信息。
type Meta struct {
	Kind            string        `json:"kind"`
	Name            string        `json:"name"`
	Description     string        `json:"description"`
	Caps            Capabilities  `json:"capabilities"`
	DefaultInterval time.Duration `json:"-"`
	// SuggestedInterval 站点有已知限流机制时的建议最短间隔，IntervalNote 说明原因。只在界面上提示，
	// 不参与调度：站点间隔设多少就按多少轮询。
	SuggestedInterval time.Duration    `json:"-"`
	IntervalNote      string           `json:"interval_note,omitempty"`
	DefaultFetch      domain.FetchMode `json:"default_fetch_mode"`
	ConfigFields      []Field          `json:"config_fields"`
	// Captcha 下单环节可能出现的验证类型，前端提示用户配置对应 Solver。
	Captcha []solver.Kind `json:"captcha,omitempty"`
	// RateLimitCooldown 站点 429 未带 Retry-After 时出口的冷却时间，0 为出口层默认（1 小时）。
	RateLimitCooldown time.Duration `json:"-"`
}

// Env 一次调用的运行环境，由引擎组装。
type Env struct {
	Site    domain.Site
	Client  fetch.Client
	Session *fetch.Session
	Account *domain.Account
	Solver  solver.Solver
	// SMS 收短信验证码（smshub）；未配置为 nil。
	SMS sms.Receiver
	// Mail 收邮件验证码（mailhub），发往账号登录邮箱；未配置为 nil。
	Mail sms.Receiver
	Log  *slog.Logger
	// Watched 本站启用中的关注规则所指的商品 ID（整站轮询时由引擎填入，其余调用可能为空）。
	// 库存需要逐个商品额外请求才能确定的适配器据此只探测关注中的商品。
	Watched []string
}

// AccountID 当前账号 ID，匿名为空。
func (env Env) AccountID() string {
	if env.Account == nil {
		return ""
	}
	return env.Account.ID
}

// Logger 返回当前调用绑定的结构化日志器；测试中未注入时回退到默认日志器。
func (env Env) Logger() *slog.Logger {
	if env.Log != nil {
		return env.Log
	}
	return slog.Default()
}

// proxyHinter 能报告当前出口代理的 Client（egress.Client）：验证码要在提交表单的同一出口上求解；没有可用出口时报错。
type proxyHinter interface {
	ProxyFor(rawURL string) (string, error)
}

// egressHinter 同时报告当前出口 ID 与代理地址（egress.Client），供验证码求解做出口回退与按站点记忆。
type egressHinter interface {
	EgressFor(rawURL string) (id, proxy string, err error)
}

// Solve 交给 env.Solver 求解验证码：补上站点、账号与当前出口代理，求解结果附带的 Cookie / UA 写回会话。
func (env Env) Solve(ctx context.Context, challenge solver.Challenge) (solver.Solution, error) {
	if env.Solver == nil {
		return solver.Solution{}, fmt.Errorf("solve %s: no solver configured", challenge.Kind)
	}
	challenge.SiteID = env.Site.ID
	challenge.AccountID = env.AccountID()
	if challenge.Proxy == "" && challenge.ExitID == "" {
		if hint, ok := env.Client.(egressHinter); ok {
			id, proxy, err := hint.EgressFor(challenge.PageURL)
			if err != nil {
				return solver.Solution{}, fmt.Errorf("solve %s: %w", challenge.Kind, err)
			}
			challenge.ExitID = id
			challenge.Proxy = proxy
		} else if hint, ok := env.Client.(proxyHinter); ok {
			proxy, err := hint.ProxyFor(challenge.PageURL)
			if err != nil {
				return solver.Solution{}, fmt.Errorf("solve %s: %w", challenge.Kind, err)
			}
			challenge.Proxy = proxy
		}
	}
	if challenge.Click != "" && env.Session != nil {
		// 点击模式在真实页面上生成 token：带上本会话（购物车、登录态）与 UA，提交表单的也是这个会话。
		if pageURL, err := url.Parse(challenge.PageURL); err == nil {
			challenge.SessionCookies = fetch.CookieHeader(env.Session.Jar().Cookies(pageURL))
		}
		challenge.UserAgent = env.Session.UserAgent()
	}
	solution, err := env.Solver.Solve(ctx, challenge)
	if err != nil {
		return solver.Solution{}, fmt.Errorf("solve %s: %w", challenge.Kind, err)
	}
	if env.Session != nil {
		if len(solution.Cookies) > 0 {
			env.Session.SetCookies(solution.Cookies)
		}
		env.Session.SetUserAgent(solution.UserAgent)
	}
	return solution, nil
}

// SplitList 解析 FieldList 配置值：逗号、分号、空白（含换行）分隔，忽略空项。
func SplitList(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ';' || unicode.IsSpace(r) })
}

// Provider 必选能力：拉取商品目录（含库存、价格、配置项）。
type Provider interface {
	Meta() Meta
	Catalog(ctx context.Context, env Env) (domain.Catalog, error)
}

// ProductRefresher 可选能力：单独刷新单个商品（或其所在商品组）的实时库存与价格，
// 避免点击单品刷新时拉取全站目录。返回 ErrNotSupported 时引擎自动回退整站刷新。
type ProductRefresher interface {
	RefreshProduct(ctx context.Context, env Env, current domain.Product) (domain.Product, error)
}

// Orderer 可选能力：算价（含优惠码校验）与下单锁单。
type Orderer interface {
	Quote(ctx context.Context, env Env, spec domain.OrderSpec) (domain.Quote, error)
	PlaceOrder(ctx context.Context, env Env, spec domain.OrderSpec) (domain.OrderResult, error)
}

// Canceler 可选能力：取消已生成的未付款订单 / 账单。站点不允许客户自助取消时返回包装了
// ErrNotSupported 的错误并说明原因（如 WHMCS 待开通服务通常由商家按规则自动作废）。
type Canceler interface {
	CancelOrder(ctx context.Context, env Env, result domain.OrderResult) error
}

// PayQRRequest 提取支付二维码的上下文参数。
type PayQRRequest struct {
	Result domain.OrderResult
	// Gateway 用户指定的目标支付方式（如 "antom_alipay_cn"、"qianjimiao.wechat"、"qianjimiao.alipay"）；
	// 非空表示用户要求切换到这个支付方式。
	Gateway string
	// OrderGateway 下单时指定的支付方式；Gateway 为空时沿用它，两者都为空才由 Provider 自动选择扫码支付方式。
	OrderGateway string
	// PlacedFrom / PlacedTo 下单开始与结束的时间，反查账单号时只认这段时间里创建的账单。
	PlacedFrom, PlacedTo time.Time
	// KnownInvoiceIDs 同站点其他订单已占用的账单号，反查时排除。
	KnownInvoiceIDs []string
}

var (
	// ErrInvoicePaid 账单已付清，不需要再付款。
	ErrInvoicePaid = errors.New("invoice is already paid")
	// ErrInvoiceClosed 账单已取消、退款或过期，不能再付款。
	ErrInvoiceClosed = errors.New("invoice is no longer payable")
)

// PayQRResolution 提取支付二维码的结果（除二维码外可回填反查到的账单号；出错时账单号仍可能有值）。
type PayQRResolution struct {
	QRs       []domain.PayQR
	InvoiceID string
}

// PayQRResolver 可选能力：锁单后从站点账单页 / 收银台提取支付二维码（支付宝 / 微信 / 免登收银台直链）。
//
// 实现约定：
//   - 全程经 env.Client / env.Session（复用账号会话与代理出口；请求第三方收银台域名时不得携带商家认证 Cookie）；
//   - 仅操作已有账单，严禁创建新订单；
//   - 账单已付清时返回 ErrInvoicePaid，已取消 / 退款时返回 ErrInvoiceClosed；
//   - 提取不到原生码时不视为致命错误，可返回已识别的外部收银台链接或空切片（由引擎用 PayURL 兜底）。
type PayQRResolver interface {
	ResolvePayQRs(ctx context.Context, env Env, req PayQRRequest) (PayQRResolution, error)
}

// SessionInfo 会话检查结果。
type SessionInfo struct {
	Identity string        `json:"identity"`
	Balance  *domain.Money `json:"balance,omitempty"`
}

// SessionChecker 可选能力：校验账号 Cookie 是否仍有效。
type SessionChecker interface {
	CheckSession(ctx context.Context, env Env) (SessionInfo, error)
}

// Authenticator 可选能力：用托管凭据登录。
//
// 实现约定：所有请求经 env.Client / env.Session，登录成功后 Cookie 留在 env.Session（引擎负责落库）；
// 遇到验证码交给 env.Solver；账号密码被拒返回 ErrLoginFailed（包装站点原文）；
// 返回的 SessionInfo 尽量带上身份与余额。引擎保证同一账号的 Login 串行执行。
type Authenticator interface {
	Login(ctx context.Context, env Env, creds domain.Credentials) (SessionInfo, error)
}

// Factory 依据站点配置构造 Provider 实例。
type Factory func(site domain.Site) (Provider, error)

type registration struct {
	meta    Meta
	factory Factory
}

var (
	registryMu sync.RWMutex
	registry   = map[string]registration{}
)

// Register 在子包 init 中调用。
func Register(meta Meta, factory Factory) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := registry[meta.Kind]; exists {
		panic("provider: duplicate kind " + meta.Kind)
	}
	registry[meta.Kind] = registration{meta: meta, factory: factory}
}

// New 根据 Site.Kind 构造实例。
func New(site domain.Site) (Provider, error) {
	registryMu.RLock()
	reg, ok := registry[site.Kind]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("provider: unknown kind %q", site.Kind)
	}
	return reg.factory(site)
}

// Lookup 查询已注册 Kind 的元信息。
func Lookup(kind string) (Meta, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	reg, ok := registry[kind]
	return reg.meta, ok
}

// List 所有已注册 Provider 元信息，按 Kind 排序。
func List() []Meta {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]Meta, 0, len(registry))
	for _, reg := range registry {
		out = append(out, reg.meta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}

// EffectiveInterval 站点轮询间隔：按用户设置（规约到能对齐时间网格的取值，见 domain.AlignInterval），
// 没有下限；未设置时用 Provider 默认值。
func EffectiveInterval(meta Meta, site domain.Site) time.Duration {
	interval := time.Duration(domain.AlignInterval(site.IntervalSec)) * time.Second
	if interval <= 0 {
		interval = meta.DefaultInterval
	}
	return interval
}
