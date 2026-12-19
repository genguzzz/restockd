// Package domain 定义与主机商无关的统一领域模型：商品、价格、库存、账号、关注规则与订单。
//
// 所有 Provider 实现都把各自站点的数据映射为这里的结构，引擎、存储与 API 只依赖本包。
package domain

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
)

// BillingCycle 统一的计费周期标识。
type BillingCycle string

const (
	CycleMonthly      BillingCycle = "monthly"
	CycleQuarterly    BillingCycle = "quarterly"
	CycleSemiannually BillingCycle = "semiannually"
	CycleAnnually     BillingCycle = "annually"
	CycleBiennially   BillingCycle = "biennially"
	CycleTriennially  BillingCycle = "triennially"
	CycleOneTime      BillingCycle = "onetime"
)

// Money 金额，以最小货币单位（分）存储，避免浮点误差。
type Money struct {
	Cents    int64  `json:"cents"`
	Currency string `json:"currency"`
}

// String 统一金额展示，如 "188.00 CNY"。
func (m Money) String() string {
	cents := m.Cents % 100
	if cents < 0 {
		cents = -cents
	}
	return fmt.Sprintf("%d.%02d %s", m.Cents/100, cents, m.Currency)
}

// Price 某个计费周期下的售价。
type Price struct {
	Cycle  BillingCycle `json:"cycle"`
	Amount Money        `json:"amount"`
	Setup  Money        `json:"setup"`
	// RefID 站点内部的周期 ID（如 usvps24 billing_cycles[].id），下单时可能需要。
	RefID string `json:"ref_id,omitempty"`
}

// Choice 一个可选值。
type Choice struct {
	Value string `json:"value"`
	Label string `json:"label"`
	// DeltaMonthly 选中后每月增加的费用，可为零。
	DeltaMonthly Money `json:"delta_monthly"`
}

// ConfigOption 商品的可配置项（带宽、IP 数量等）。
type ConfigOption struct {
	Key     string   `json:"key"`
	Label   string   `json:"label"`
	Choices []Choice `json:"choices"`
}

// Specs 规格信息；结构化字段尽量填写，站点特有的放 Extra。
type Specs struct {
	CPU           string            `json:"cpu,omitempty"`
	RAMMB         int               `json:"ram_mb,omitempty"`
	DiskGB        int               `json:"disk_gb,omitempty"`
	BandwidthMbps int               `json:"bandwidth_mbps,omitempty"`
	TrafficGB     int               `json:"traffic_gb,omitempty"`
	Location      string            `json:"location,omitempty"`
	IPType        string            `json:"ip_type,omitempty"`
	Extra         map[string]string `json:"extra,omitempty"`
}

// StockStatus 库存状态。
type StockStatus string

const (
	StockIn       StockStatus = "in_stock"
	StockOut      StockStatus = "out_of_stock"
	StockPreorder StockStatus = "preorder"
	StockClosed   StockStatus = "closed"
	StockUnknown  StockStatus = "unknown"
)

// Orderable 当前状态是否可下单。
func (s StockStatus) Orderable() bool {
	return s == StockIn || s == StockPreorder
}

// Stock 库存信息；Qty 为 nil 表示站点未披露数量。
type Stock struct {
	Status StockStatus `json:"status"`
	Qty    *int        `json:"qty,omitempty"`
	Reason string      `json:"reason,omitempty"`
}

// Product 统一商品模型。
type Product struct {
	SiteID string `json:"site_id"`
	ID     string `json:"id"`
	Group  string `json:"group,omitempty"`
	// Category 站点内层级分类路径（1~2 级），如 ["Los Angeles", "Pro"]、["ISP", "Odessa, TX · NetWest"]、["住宅家宽NAT"]。
	Category []string `json:"category,omitempty"`
	// Region 规范化地区（跨站 / 站内筛选用），如 "美国 洛杉矶"、"中国香港"、"日本 东京"。
	Region string `json:"region,omitempty"`
	// Line 线路 / 运营商 / 类型标签（跨站 / 站内筛选用），如 "Premium (Pro)"、"AT&T 家宽"、"独服 (Bare Metal)"。
	Line        string         `json:"line,omitempty"`
	Name        string         `json:"name"`
	URL         string         `json:"url,omitempty"`
	Specs       Specs          `json:"specs"`
	Prices      []Price        `json:"prices"`
	Options     []ConfigOption `json:"options,omitempty"`
	OSTemplates []Choice       `json:"os_templates,omitempty"`
	Stock       Stock          `json:"stock"`
	NoDiscount  bool           `json:"no_discount,omitempty"`
	FetchedAt   time.Time      `json:"fetched_at"`
}

// PriceFor 返回指定周期的价格。
func (p Product) PriceFor(cycle BillingCycle) (Price, bool) {
	for _, price := range p.Prices {
		if price.Cycle == cycle {
			return price, true
		}
	}
	return Price{}, false
}

// PriceSummary 价格摘要（优先月付，否则第一个周期），如 "CAD 19.99 monthly"；无价格为空。
func (p Product) PriceSummary() string {
	if len(p.Prices) == 0 {
		return ""
	}
	price, ok := p.PriceFor(CycleMonthly)
	if !ok {
		price = p.Prices[0]
	}
	return fmt.Sprintf("%s %s", price.Amount, price.Cycle)
}

// Promo 站点公开的促销信息。
type Promo struct {
	Code     string    `json:"code"`
	Percent  int       `json:"percent"`
	StartsAt time.Time `json:"starts_at,omitempty"`
	EndsAt   time.Time `json:"ends_at,omitempty"`
}

// Active 促销码非空且当前时间落在生效区间内。
func (p *Promo) Active(now time.Time) bool {
	if p == nil || strings.TrimSpace(p.Code) == "" {
		return false
	}
	if !p.StartsAt.IsZero() && now.Before(p.StartsAt) {
		return false
	}
	if !p.EndsAt.IsZero() && !now.Before(p.EndsAt) {
		return false
	}
	return true
}

// Equal 比较两个促销对象是否实质相同（用于变更日志去重）。
func (p *Promo) Equal(other *Promo) bool {
	if p == nil || other == nil {
		return p == other
	}
	return p.Code == other.Code && p.Percent == other.Percent && p.StartsAt.Equal(other.StartsAt) && p.EndsAt.Equal(other.EndsAt)
}

// Catalog 一次抓取得到的完整目录。
type Catalog struct {
	Products []Product `json:"products"`
	Promo    *Promo    `json:"promo,omitempty"`
	Gateways []string  `json:"gateways,omitempty"`
}

// Site 一个被监控的站点实例：Kind 指向 Provider 实现，Config 为该实现的参数。
// 同一 Kind（如 whmcs）可对应多个站点，新增 WHMCS 商家只需加配置。
type Site struct {
	ID          string            `json:"id"`
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	BaseURL     string            `json:"base_url"`
	Config      map[string]string `json:"config"`
	IntervalSec int               `json:"interval_sec"`
	FetchMode   FetchMode         `json:"fetch_mode"`
	// Egress 出口优先级（egress 登记的出口 ID，"direct" 为直连）；空表示用全局默认。出错按顺序回退。
	Egress         []string `json:"egress,omitempty"`
	MonitorAccount string   `json:"monitor_account_id,omitempty"`
	// ParallelOrders 同一账号同时补货的多单并行（另开独立会话重新登录，需适配器支持 IsolatedSessions）。
	// 默认关闭：同账号按顺序排队、复用同一会话与出口，跨账号仍并行。
	ParallelOrders bool `json:"parallel_orders,omitempty"`
	// Tags 商家标签（内置键如 lingche / veteran，或用户自定义文字），只用于展示与筛选。
	Tags []string `json:"tags,omitempty"`
	// HiddenProducts 用户隐藏的商品 ID：不列出、不通知、不自动锁单（只经隐藏 / 取消隐藏接口修改）。
	HiddenProducts  []string  `json:"hidden_products,omitempty"`
	Enabled         bool      `json:"enabled"`
	LastPollAt      time.Time `json:"last_poll_at,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
	NextPollAt      time.Time `json:"next_poll_at,omitempty"`
	ConsecutiveFail int       `json:"consecutive_fail"`
	// ActivePromo 最近一次目录抓取发现的全站公开促销（如 usvps24 活动优惠码），未填优惠码时可自动尝试应用。
	ActivePromo *Promo `json:"active_promo,omitempty"`
}

// Hidden 商品是否被用户隐藏。
func (s Site) Hidden(productID string) bool { return slices.Contains(s.HiddenProducts, productID) }

// FetchMode 抓取方式。
type FetchMode string

const (
	// FetchDirect 直接用 Go HTTP 客户端访问。
	FetchDirect FetchMode = "direct"
	// FetchFlareSolverr 经由 FlareSolverr 浏览器代理访问（Cloudflare 保护站点）。
	FetchFlareSolverr FetchMode = "flaresolverr"
)

// AccountStatus 账号会话状态。
type AccountStatus string

const (
	AccountUnknown AccountStatus = "unknown"
	AccountActive  AccountStatus = "active"
	AccountExpired AccountStatus = "expired"
)

// Credentials 托管的登录凭据（密钥）：单独存储，API 永不回传密码。
type Credentials struct {
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// Usable 用户名与密码齐全才能自动登录。
func (c Credentials) Usable() bool { return c.Username != "" && c.Password != "" }

// Account 托管的站点账号：Cookie 会话 + 可选登录凭据。有凭据且站点支持时，会话失效会自动重新登录。
type Account struct {
	ID          string         `json:"id"`
	SiteID      string         `json:"site_id"`
	Label       string         `json:"label"`
	Cookies     []*http.Cookie `json:"-"`
	Credentials Credentials    `json:"-"`
	LoginAt     time.Time      `json:"login_at,omitempty"`
	// CredentialsRejected 站点明确拒绝了当前密码：暂停自动登录（避免反复失败触发封禁），
	// 直到用户修改凭据或手动点「登录」。
	CredentialsRejected bool          `json:"credentials_rejected,omitempty"`
	UserAgent           string        `json:"user_agent,omitempty"`
	Status              AccountStatus `json:"status"`
	Identity            string        `json:"identity,omitempty"`
	Balance             *Money        `json:"balance,omitempty"`
	CheckedAt           time.Time     `json:"checked_at,omitempty"`
	LastError           string        `json:"last_error,omitempty"`
	Defaults            OrderDefaults `json:"defaults"`
	// Phone 账号在站点资料里的手机号（E.164，如 +14062080550）；站点要求短信验证手机时用它经 smshub 收码。
	Phone string `json:"phone,omitempty"`
	// ActionRequired 站点要求账号先完成手动步骤（如短信验证手机号）才能下单：期间不用它自动锁单、移出号池；
	// 校验 / 登录成功或修改账号后清除（巡检会每隔一段时间自动重试一次）。
	ActionRequired string `json:"action_required,omitempty"`
	// Priority 号池顺序：数字小的优先，相同按创建时间。
	Priority  int       `json:"priority"`
	CreatedAt time.Time `json:"created_at"`
}

// PoolUsable 账号能否参与号池：密码被拒或待手动处理的不能；没有托管密码的需要会话未失效。
func (a Account) PoolUsable() bool {
	if a.CredentialsRejected || a.ActionRequired != "" {
		return false
	}
	return a.Credentials.Usable() || a.Status != AccountExpired
}

// PoolAccount Watch.AccountID 取这个值表示用号池：按顺序取站点第一个可用账号，账号出错时轮换到下一个。
const PoolAccount = "pool"

// OrderDefaults 账号级默认下单参数，Watch 未填写时回落到这里。
type OrderDefaults struct {
	Gateway  string `json:"gateway,omitempty"`
	OS       string `json:"os,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	SSHKey   string `json:"ssh_key,omitempty"`
	// Coupon 默认优惠码：关注规则 / 手动下单未填写时自动使用。
	Coupon string `json:"coupon,omitempty"`
}

// Watch 关注规则：关注某站点某商品，可选择有货时自动锁单。
type Watch struct {
	ID          string            `json:"id"`
	SiteID      string            `json:"site_id"`
	ProductID   string            `json:"product_id"`
	ProductName string            `json:"product_name,omitempty"`
	Cycle       BillingCycle      `json:"cycle"`
	Options     map[string]string `json:"options,omitempty"`
	OS          string            `json:"os,omitempty"`
	Hostname    string            `json:"hostname,omitempty"`
	Coupon      string            `json:"coupon,omitempty"`
	Gateway     string            `json:"gateway,omitempty"`
	Qty         int               `json:"qty"`
	AccountID   string            `json:"account_id,omitempty"`
	// AccountIDs 并行锁单号池（多选；每个账号独立并发抢单）。空时回落 AccountID；保存时 AccountID 同步为首账号以保持兼容。
	AccountIDs []string `json:"account_ids,omitempty"`
	// Egress 可选的下单出口代理池（从设置里的出口选择，如 ["p1","p2","p3"]）；多号并行时 1 对 1 分配、代理少于账号时均分；空则继承站点 / 全局出口。
	Egress        []string `json:"egress,omitempty"`
	AutoOrder     bool     `json:"auto_order"`
	MaxPriceCents int64    `json:"max_price_cents,omitempty"`
	MaxOrders     int      `json:"max_orders"`
	OrdersPlaced  int      `json:"orders_placed"`
	// OrderCooldownMin 成功自动锁单后多少分钟内不再自动锁这条关注；0 为不冷却（有货就继续锁）。
	OrderCooldownMin int       `json:"order_cooldown_min,omitempty"`
	Notify           bool      `json:"notify"`
	Enabled          bool      `json:"enabled"`
	CreatedAt        time.Time `json:"created_at"`
	LastTriggered    time.Time `json:"last_triggered,omitempty"`
	// LastPlaced 最近一次自动锁单成功的时间（冷却从这里算）。
	LastPlaced time.Time `json:"last_placed,omitempty"`
	// Origin 来源：空为手动添加，WatchOriginAuto 为热门商品自动添加。
	Origin string `json:"origin,omitempty"`
	// EnabledAt 最近一次启用的时间（冷门判定从这里和补货时间里取较晚者算起）；零值回落 CreatedAt。
	EnabledAt time.Time `json:"enabled_at,omitempty"`
	// AutoPaused 因冷门（补货后长时间没卖完）被自动停用；再次变热门时自动恢复，手动停用的不会。
	AutoPaused bool `json:"auto_paused,omitempty"`
}

// WatchOriginAuto 热门商品自动添加的关注。
const WatchOriginAuto = "auto"

// ActiveSince 冷门判定的起点：最近一次启用，旧数据回落创建时间。
func (w Watch) ActiveSince() time.Time {
	if w.EnabledAt.IsZero() {
		return w.CreatedAt
	}
	return w.EnabledAt
}

// EffectiveAccounts 返回去重保序的下单账号列表；未填 AccountIDs 时兼容读取单账号 AccountID。
func (w Watch) EffectiveAccounts() []string {
	out := make([]string, 0, max(len(w.AccountIDs), 1))
	seen := make(map[string]bool, max(len(w.AccountIDs), 1))
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, id := range w.AccountIDs {
		add(id)
	}
	if len(out) == 0 {
		add(w.AccountID)
	}
	return out
}

// OrderSpec 下单参数，由 Watch + 账号默认值合成。
type OrderSpec struct {
	ProductID string            `json:"product_id"`
	Cycle     BillingCycle      `json:"cycle"`
	Options   map[string]string `json:"options,omitempty"`
	OS        string            `json:"os,omitempty"`
	Hostname  string            `json:"hostname,omitempty"`
	SSHKey    string            `json:"ssh_key,omitempty"`
	Coupon    string            `json:"coupon,omitempty"`
	Gateway   string            `json:"gateway,omitempty"`
	Qty       int               `json:"qty"`
	// DryRun 为 true 时只做到提交前一步（加购物车、校验优惠码、算价），不真正下单。
	DryRun bool `json:"dry_run"`
}

// Quote 算价结果。
type Quote struct {
	Subtotal    Money  `json:"subtotal"`
	Discount    Money  `json:"discount"`
	Total       Money  `json:"total"`
	CouponValid bool   `json:"coupon_valid"`
	Message     string `json:"message,omitempty"`
}

// OrderStatus 订单记录状态。
type OrderStatus string

const (
	OrderPending OrderStatus = "pending"
	OrderPlaced  OrderStatus = "placed"
	OrderDryRun  OrderStatus = "dry_run"
	OrderFailed  OrderStatus = "failed"
	// OrderCancelled 已在站点取消（未付款订单 / 账单作废）。
	OrderCancelled OrderStatus = "cancelled"
)

// PayQRKind 支付二维码内容类别。
type PayQRKind string

const (
	// PayQRAlipay 支付宝原生扫码串（如 https://qr.alipay.com/... 或 alipays://...）。
	PayQRAlipay PayQRKind = "alipay"
	// PayQRWechat 微信支付原生扫码串（如 weixin://wxpay/bizpayurl?...）。
	PayQRWechat PayQRKind = "wechat"
	// PayQRCashier 外部免登录收银台页面链接（如 Stripe Checkout / Antom / 钱迹猫托管页）。
	PayQRCashier PayQRKind = "cashier"
	// PayQRInvoice 商家站内账单页链接（最终兜底）。
	PayQRInvoice PayQRKind = "invoice"
)

// PayQR 一张可供扫码付款的支付二维码。
type PayQR struct {
	Kind      PayQRKind `json:"kind"`
	Label     string    `json:"label"`
	Gateway   string    `json:"gateway,omitempty"`
	Content   string    `json:"content"`
	DeepLink  string    `json:"deep_link,omitempty"`
	Native    bool      `json:"native"`
	Note      string    `json:"note,omitempty"`
	FetchedAt time.Time `json:"fetched_at,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

// OrderResult Provider 下单返回。
type OrderResult struct {
	OrderID   string  `json:"order_id,omitempty"`
	InvoiceID string  `json:"invoice_id,omitempty"`
	PayURL    string  `json:"pay_url,omitempty"`
	PayQRs    []PayQR `json:"pay_qrs,omitempty"`
	Total     Money   `json:"total"`
	Message   string  `json:"message,omitempty"`
	// Paid 账单已付清（下单时用余额付清，或提取二维码时发现已付款），不需要再付款，也不出二维码。
	Paid bool `json:"paid,omitempty"`
}

// Order 本地订单记录。
type Order struct {
	ID          string      `json:"id"`
	WatchID     string      `json:"watch_id,omitempty"`
	SiteID      string      `json:"site_id"`
	AccountID   string      `json:"account_id"`
	EgressID    string      `json:"egress_id,omitempty"`
	ProductID   string      `json:"product_id"`
	ProductName string      `json:"product_name"`
	Spec        OrderSpec   `json:"spec"`
	Status      OrderStatus `json:"status"`
	Result      OrderResult `json:"result"`
	Error       string      `json:"error,omitempty"`
	CreatedAt   time.Time   `json:"created_at"`
	DurationMs  int64       `json:"duration_ms"`
	// CancelledAt 在站点取消的时间（未取消为零值）。
	CancelledAt time.Time `json:"cancelled_at,omitempty"`
}

// EventType 库存事件类型。
type EventType string

const (
	EventRestock     EventType = "restock"
	EventSoldOut     EventType = "sold_out"
	EventPriceChange EventType = "price_change"
	EventNewProduct  EventType = "new_product"
	EventOrder       EventType = "order"
	EventChallenge   EventType = "challenge"
	EventPollError   EventType = "poll_error"
	// EventPollRecovered 之前失败的站点轮询恢复正常。
	EventPollRecovered EventType = "poll_recovered"
	// EventAccount 账号异常：会话失效且无法自动恢复、自动登录被拒。
	EventAccount EventType = "account"
	// EventWatch 关注被自动添加 / 停用 / 恢复（热门与冷门判定）。
	EventWatch EventType = "watch"
)

// Event 事件流记录。
type Event struct {
	ID        int64     `json:"id"`
	Type      EventType `json:"type"`
	SiteID    string    `json:"site_id"`
	ProductID string    `json:"product_id,omitempty"`
	Title     string    `json:"title"`
	Detail    string    `json:"detail,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

var cycleOrder = map[BillingCycle]int{CycleMonthly: 1, CycleQuarterly: 2, CycleSemiannually: 3, CycleAnnually: 4, CycleBiennially: 5, CycleTriennially: 6, CycleOneTime: 7}

// SortPrices 按 月 → 季 → 半年 → 年 → 两年 → 三年 → 一次性 排序，未知周期排最后。
func (p *Product) SortPrices() {
	rank := func(cycle BillingCycle) int {
		if order, ok := cycleOrder[cycle]; ok {
			return order
		}
		return len(cycleOrder) + 1
	}
	sort.SliceStable(p.Prices, func(i, j int) bool { return rank(p.Prices[i].Cycle) < rank(p.Prices[j].Cycle) })
}

// StockWindow 商品的一段在售期（补货 → 售罄），按轮询观测：
// StartedAt 首次看到可下单，LastSeenAt 最后一次看到可下单，EndedAt 首次看到不可下单或下架（在售中为 nil）。
// 真实起止时间与观测值相差不超过一个轮询间隔。
type StockWindow struct {
	ID         int64      `json:"id"`
	SiteID     string     `json:"site_id"`
	ProductID  string     `json:"product_id"`
	StartedAt  time.Time  `json:"started_at"`
	LastSeenAt time.Time  `json:"last_seen_at"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
	// Baseline 开始于首次抓取（或本功能上线时已在售），真实补货时间更早。
	Baseline bool `json:"baseline,omitempty"`
	// Qty / Price 补货时的库存数（站点披露时）与价格摘要。
	Qty   *int   `json:"qty,omitempty"`
	Price string `json:"price,omitempty"`
}

// Duration 在售时长：已结束按 EndedAt，在售中按 now。
func (w StockWindow) Duration(now time.Time) time.Duration {
	if w.EndedAt != nil {
		return w.EndedAt.Sub(w.StartedAt)
	}
	return now.Sub(w.StartedAt)
}

// StockHistory 商品补货概况（商品列表用）。
type StockHistory struct {
	// Current 当前在售期（未在售为 nil）；Last 最近一段已结束的在售期。
	Current *StockWindow `json:"current,omitempty"`
	Last    *StockWindow `json:"last,omitempty"`
	// Restocks30d 近 30 天补货次数（不含 Baseline）。
	Restocks30d int `json:"restocks_30d"`
}

// PollState 一次整站轮询的结果，用于可用性（SLA）统计。
type PollState string

const (
	// PollUp 首选出口一次成功。
	PollUp PollState = "up"
	// PollDegraded 成功但打了折扣：靠备用出口 / 重试 / 首选出口冷却中 / 部分数据缺失。
	PollDegraded PollState = "degraded"
	// PollDown 失败：本轮没有拿到新数据，库存停留在上次成功时。
	PollDown PollState = "down"
	// PollPaused 站点被手动停用（标记，不是一次轮询）：从此刻起到重新启用后的第一轮都算停用，不计入可用率。
	PollPaused PollState = "paused"
)

// PollSample 一次整站轮询的记录。At 为开始时刻，NextAt 为当时排定的下一轮抵达时刻：
// 本记录的状态一直有效到下一条记录（或 NextAt 加宽限仍无新记录 → 视为无数据，如服务停止 / 站点停用）。
type PollSample struct {
	SiteID     string    `json:"site_id"`
	At         time.Time `json:"at"`
	NextAt     time.Time `json:"next_at"`
	State      PollState `json:"state"`
	DurationMs int64     `json:"duration_ms"`
	Products   int       `json:"products"`
	// Route 成功响应所用出口。
	Route string `json:"route,omitempty"`
	// Reason 失败分类（timeout / rate_limited / blocked …）或降级原因（多条以「；」分隔）。
	Reason string `json:"reason,omitempty"`
	// Detail 失败时的错误原文（截断）。
	Detail string `json:"detail,omitempty"`
	// Challenges 本轮实际过 Cloudflare 质询次数。
	Challenges int `json:"challenges,omitempty"`
}

// User 普通用户（Telegram 登录）：只能关注商品收推送，不能锁单；管理员仍用管理密码登录，不在此表。
type User struct {
	ID               string `json:"id"`
	TelegramID       int64  `json:"telegram_id"`
	TelegramUsername string `json:"telegram_username,omitempty"`
	Name             string `json:"name"`
	// Notify 是否接收补货推送（用户自己开关）。
	Notify bool `json:"notify"`
	// Disabled 管理员封禁：不能登录、不收推送。
	Disabled bool `json:"disabled"`
	// TelegramBlocked 用户在 Telegram 里停用了 bot（发送 403）；用户再次 /start 时清除。
	TelegramBlocked bool      `json:"telegram_blocked"`
	CreatedAt       time.Time `json:"created_at"`
	LastLoginAt     time.Time `json:"last_login_at"`
	// LastSeenAt 最近一次使用网页（5 分钟粒度）；PushCount / LastPushAt 累计收到的补货推送。
	LastSeenAt time.Time `json:"last_seen_at"`
	PushCount  int       `json:"push_count"`
	LastPushAt time.Time `json:"last_push_at"`
}

// UserSub 用户关注的商品（补货时推送）。
type UserSub struct {
	ID        int64     `json:"id"`
	UserID    string    `json:"user_id"`
	SiteID    string    `json:"site_id"`
	ProductID string    `json:"product_id"`
	CreatedAt time.Time `json:"created_at"`
}

// SubRecipient 一条推送的收件人。
type SubRecipient struct {
	UserID     string
	TelegramID int64
	SubID      int64
}

// DisplayZone 面向用户的时间（通知里的时刻、按天统计）一律用北京时间 UTC+8，与服务器所在时区无关。
var DisplayZone = time.FixedZone("UTC+8", 8*3600)
