// 与 docs/api.md 一一对应的实体类型

export interface Money {
  cents: number
  currency: string
}

export type BillingCycle =
  | 'monthly'
  | 'quarterly'
  | 'semiannually'
  | 'annually'
  | 'biennially'
  | 'triennially'
  | 'onetime'

export type StockStatus = 'in_stock' | 'out_of_stock' | 'preorder' | 'closed' | 'unknown'
export type FetchMode = 'direct' | 'flaresolverr'
export type AccountStatus = 'unknown' | 'active' | 'expired'
export type OrderStatus = 'pending' | 'placed' | 'dry_run' | 'failed' | 'cancelled'
export type EventType =
  | 'restock'
  | 'sold_out'
  | 'price_change'
  | 'new_product'
  | 'order'
  | 'challenge'
  | 'poll_error'
  | 'poll_recovered'
  | 'account'
  | 'watch'
export type ChallengeKind = 'turnstile' | 'recaptcha_v2' | 'recaptcha_v3' | 'hcaptcha' | 'image'
export type FieldType = 'text' | 'list' | 'bool' | 'password'

export interface ProviderField {
  key: string
  label: string
  type: FieldType
  required: boolean
  default?: string
  placeholder?: string
  help?: string
}

export interface ProviderMeta {
  kind: string
  name: string
  description: string
  capabilities: {
    catalog: boolean
    coupon: boolean
    order: boolean
    session_check: boolean
    /** 支持取消未付款订单（具体订单仍可能被站点拒绝） */
    cancel: boolean
    /** 支持从账单页 / 收银台提取支付二维码 */
    pay_qr?: boolean
    /** 支持单商品（或单商品组）快速刷新 */
    product_refresh: boolean
    login: boolean
    stock_needs_login: boolean
  }
  default_fetch_mode: FetchMode
  default_interval_sec: number
  suggested_interval_sec: number
  interval_note?: string
  captcha?: ChallengeKind[]
  config_fields: ProviderField[]
}

export interface Site {
  id: string
  kind: string
  name: string
  base_url: string
  config: Record<string, string>
  interval_sec: number
  fetch_mode: FetchMode
  /** 出口优先级（出口 ID，'direct' 为直连），空表示用全局默认；出错按顺序回退 */
  egress?: string[]
  monitor_account_id?: string
  /** 同账号多单并行（另开会话重新登录）；默认关闭 = 同账号顺序下单、同一出口 */
  parallel_orders?: boolean
  /** 商家标签：内置键（见 utils/siteTags）或自定义文字 */
  tags?: string[]
  enabled: boolean
  /** Go time.Time 总会返回，零值 0001-01-01T00:00:00Z 表示从未 / 未排期，用 hasTime 判断 */
  last_poll_at: string
  last_error?: string
  /** 同 last_poll_at，零值表示未排期 */
  next_poll_at: string
  consecutive_fail: number
  product_count: number
  in_stock_count: number
  /** 被屏蔽的商品 ID（列表默认不返回这些商品） */
  hidden_products?: string[]
  hidden_count: number
}

export type SiteInput = Pick<
  Site,
  'kind' | 'name' | 'base_url' | 'config' | 'interval_sec' | 'fetch_mode' | 'egress' | 'monitor_account_id' | 'parallel_orders' | 'tags' | 'enabled'
>

export interface Choice {
  value: string
  label: string
  delta_monthly: Money
}

export interface ConfigOption {
  key: string
  label: string
  choices: Choice[]
}

export interface Specs {
  cpu?: string
  ram_mb?: number
  disk_gb?: number
  bandwidth_mbps?: number
  traffic_gb?: number
  location?: string
  ip_type?: string
  extra?: Record<string, string>
}

export interface Price {
  cycle: BillingCycle
  amount: Money
  setup: Money
  ref_id?: string
}

export interface Stock {
  status: StockStatus
  qty?: number
  reason?: string
}

export interface Product {
  site_id: string
  id: string
  group?: string
  /** 站点内层级分类路径（1~2 级），如 ['Los Angeles', 'Pro']、['ISP', 'Odessa, TX · NetWest'] */
  category?: string[]
  /** 规范化地区（跨站 / 站内筛选），如 '美国 洛杉矶'、'中国香港' */
  region?: string
  /** 线路 / 运营商 / 类型标签，如 'Premium (Pro)'、'AT&T 家宽' */
  line?: string
  name: string
  url?: string
  specs: Specs
  prices: Price[]
  options?: ConfigOption[]
  os_templates?: Choice[]
  stock: Stock
  no_discount?: boolean
  fetched_at: string
  watched: boolean
  /** 仅 include_hidden=1 时出现：已被屏蔽 */
  hidden?: boolean
  /** 该商品最近一次下单（含试下单），没有时为空 */
  last_order?: LastOrder | null
  /** 最近一次真实锁单时间，零值表示从未（hasTime 判断） */
  last_placed_at: string
  /** 补货概况；从未在售过为空 */
  stock_history?: StockHistory
}

/** 一段在售期（补货 → 售罄），按轮询观测，误差约一个轮询间隔 */
export interface StockWindow {
  id: number
  site_id: string
  product_id: string
  started_at: string
  /** 最后一次看到可下单 */
  last_seen_at: string
  /** 首次看到售罄 / 下架；在售中为空 */
  ended_at?: string
  /** 开始于首次抓取（或上线时已在售），真实补货更早 */
  baseline?: boolean
  qty?: number
  price?: string
}

/** 补货统计里商品的展示信息（已下架的商品不出现，只能看到 ID） */
export interface StockProductInfo {
  site_id: string
  id: string
  name: string
  group?: string
  category?: string[]
  region?: string
  line?: string
  url?: string
  status: StockStatus
  price?: string
}

export interface StockWindowsResult {
  windows: StockWindow[]
  products: StockProductInfo[]
  /** 命中过多被截断（只返回最新的一部分） */
  truncated: boolean
}

export interface StockWindowQuery {
  site_id?: string
  product_id?: string
  /** unix 毫秒 */
  since?: number
  until?: number
  limit?: number
}

export interface StockHistory {
  current?: StockWindow
  last?: StockWindow
  restocks_30d: number
}

export type PayQRKind = 'alipay' | 'wechat' | 'cashier' | 'invoice'

export interface PayQR {
  kind: PayQRKind
  label: string
  gateway?: string
  content: string
  deep_link?: string
  native: boolean
  note?: string
  fetched_at?: string
  expires_at?: string
}

export interface LastOrder {
  order_id?: string
  site_id?: string
  product_name?: string
  status: OrderStatus
  created_at: string
  total?: Money
  pay_url?: string
  pay_qrs?: PayQR[]
  /** 下单时已用账户余额付清，不需要再付款 */
  paid?: boolean
  invoice_id?: string
  error?: string
}

export interface OrderDefaults {
  gateway?: string
  os?: string
  hostname?: string
  ssh_key?: string
  /** 默认优惠码：关注规则 / 手动下单未填写时使用 */
  coupon?: string
}

export interface Account {
  id: string
  site_id: string
  label: string
  user_agent?: string
  status: AccountStatus
  identity?: string
  balance?: Money
  /** 零值表示从未校验（hasTime 判断） */
  checked_at: string
  last_error?: string
  defaults: OrderDefaults
  created_at: string
  cookie_names: string[]
  /** 托管登录用户名；密码永不回传，只有 has_password */
  username?: string
  has_password: boolean
  /** 零值表示从未自动登录（hasTime 判断） */
  login_at: string
  /** 站点拒绝了当前密码，自动登录已暂停，并移出号池 */
  credentials_rejected?: boolean
  /** 号池顺序：小的优先，相同按创建时间 */
  priority?: number
  /** 账号在站点资料里的手机号（E.164），短信验证时用它收码 */
  phone?: string
  /** 站点要求账号先手动处理（如验证手机号）：暂停用它自动锁单，校验 / 登录成功后清除 */
  action_required?: string
}

export interface AccountInput {
  site_id: string
  label: string
  user_agent?: string
  defaults: OrderDefaults
  cookies_raw?: string
  /** 省略表示不修改 */
  username?: string
  /** 省略或 "******" 不修改，空串清除 */
  password?: string
  /** 号池顺序；省略不修改 */
  priority?: number
  /** 手机号（E.164）；省略不修改 */
  phone?: string
}

export interface Watch {
  id: string
  site_id: string
  product_id: string
  product_name?: string
  cycle: BillingCycle
  options?: Record<string, string>
  os?: string
  hostname?: string
  coupon?: string
  gateway?: string
  qty: number
  account_id?: string
  /** 多账号并发下单（非空时覆盖 account_id，按账号数并发执行） */
  account_ids?: string[]
  /** 关注规则专用出口代理池；多账号并发时 1 对 1 或均匀轮询分配 */
  egress?: string[]
  auto_order: boolean
  max_price_cents?: number
  max_orders: number
  /** 成功自动锁单后的冷却分钟数，0 / 缺省为不冷却 */
  order_cooldown_min?: number
  orders_placed: number
  notify: boolean
  enabled: boolean
  created_at: string
  /** 零值表示从未触发（hasTime 判断） */
  last_triggered: string
  /** 最近一次自动锁单成功时间，零值表示没有 */
  last_placed?: string
  /** 'auto'：热门商品自动添加 */
  origin?: string
  /** 因冷门（补货后长时间没卖完）被自动停用；再变热门时自动恢复 */
  auto_paused?: boolean
  enabled_at?: string
}

export type WatchInput = Omit<Watch, 'id' | 'orders_placed' | 'created_at' | 'last_triggered' | 'last_placed' | 'product_name'>

export interface Quote {
  subtotal: Money
  discount: Money
  total: Money
  coupon_valid: boolean
  message?: string
}

export interface OrderSpec {
  product_id: string
  cycle: BillingCycle
  options?: Record<string, string>
  os?: string
  hostname?: string
  ssh_key?: string
  coupon?: string
  gateway?: string
  qty: number
  dry_run: boolean
}

/** 商品直接下单（POST /api/sites/{site_id}/products/{product_id}/order） */
export interface ProductOrderInput {
  account_id?: string
  /** 多账号并发下单（≥2 个账号时同时启动 N 路并发） */
  account_ids?: string[]
  /** 本次下单使用的出口代理池；留空继承站点/全局出口 */
  egress?: string[]
  cycle: BillingCycle
  options?: Record<string, string>
  os?: string
  hostname?: string
  coupon?: string
  gateway?: string
  qty: number
  dry_run: boolean
  /** 下单标记有效期内已锁过单时需显式确认再下一单，否则后端返回 409 */
  force?: boolean
}

export interface OrderResult {
  order_id?: string
  invoice_id?: string
  pay_url?: string
  pay_qrs?: PayQR[]
  /** 下单时已用账户余额付清，不需要再付款 */
  paid?: boolean
  total: Money
  message?: string
}

export interface Order {
  id: string
  watch_id?: string
  site_id: string
  account_id: string
  /** 本次下单实际分配的主出口 ID（'direct' 或代理 ID） */
  egress_id?: string
  product_id: string
  product_name: string
  spec: OrderSpec
  status: OrderStatus
  result: OrderResult
  error?: string
  created_at: string
  duration_ms: number
  /** 在站点取消的时间；未取消为 Go 零值时间 */
  cancelled_at?: string
}

/** 单账号下单直接返回 Order，多账号并发下单附带 orders 列表 */
export type OrderBatchResponse = Order & { orders?: Order[] }

export interface AppEvent {
  id: number
  type: EventType
  site_id: string
  product_id?: string
  title: string
  detail?: string
  created_at: string
}

export interface Challenge {
  kind: ChallengeKind
  site_key?: string
  page_url: string
  action?: string
  /** 隐形 reCAPTCHA v2：页面无勾选框 */
  invisible?: boolean
  /** 图片验证码（kind=image）：图片字节的 base64 */
  image?: string
  site_id: string
  account_id?: string
  purpose: string
}

export interface PendingChallenge {
  id: string
  challenge: Challenge
  created_at: string
  expires_at: string
}

export interface ChallengeSolveInput {
  token?: string
  cookies_raw?: string
  user_agent?: string
}

export interface Settings {
  telegram: { enabled: boolean; bot_token: string; chat_id: string; api_base: string }
  email: {
    enabled: boolean
    host: string
    port: number
    username: string
    password: string
    from: string
    to: string
    starttls: boolean
  }
  bark: { enabled: boolean; device_urls: string; group: string; sound: string; icon: string }
  solver: { flaresolverr_url: string; external_url: string; external_token: string; manual_timeout_sec: number; exits: string[] }
  /** 无关注站点的降频：无人访问 idle、有人访问 viewer（秒） */
  /** lazy 打开后无关注的站点才降频；默认关闭，所有站点按自身间隔轮询 */
  polling: { lazy?: boolean; idle_interval_sec: number; viewer_interval_sec: number }
  /** 出口：登记的代理 + 未单独指定出口的站点使用的默认优先级（Go 可能返回 null，由 settingsApi 统一补齐） */
  /** poll_exclude：不用于库存轮询的出口 / 组（流量贵或经它中转的）；登录、锁单不受影响 */
  egress: { proxies: EgressProxy[]; default: string[]; poll_exclude?: string[] }
  /** 下单标记有效期（小时），同时是手动锁单的防重复窗口 */
  orders: { mark_hours: number }
  /** 账号巡检间隔（分钟），0 关闭 */
  accounts: { check_interval_min: number; link_template?: string }
  /** smshub：站点要求短信验证手机号时收码；url 为空不启用 */
  sms: { url: string; token: string; timeout_sec: number }
  /** mailhub：站点登录要邮件验证码（如搬瓦工新设备验证）时收码；url 为空不启用 */
  mail: { url: string; token: string; timeout_sec: number }
  /** 按补货后多久售罄自动增减关注；0 为默认值 */
  auto_watch: { disabled: boolean; hot_sold_out_min: number; hot_count: number; cold_unsold_min: number }
  notify_events: EventType[]
  /** 公开 bot：普通用户 Telegram 登录与补货推送（与管理员自己的 telegram 通知不同） */
  public_bot: { enabled: boolean; token: string; sub_limit: number; signup_closed: boolean; site_url?: string }
}

export interface EgressProxy {
  id: string
  name: string
  /** http://user:pass@host:port 或 socks5://host:port；读取时密码为 ****** */
  url: string
  enabled: boolean
}

export interface EgressTestResult {
  ok: boolean
  ip?: string
  loc?: string
  colo?: string
  ms?: number
  error?: string
}

/** 可选出口（GET /api/egress）：直连 → 自建代理 → 每个订阅（整组 + 节点）→ 手动导入节点 */
export interface EgressExit {
  id: string
  name: string
  kind: 'direct' | 'proxy' | 'node' | 'group'
  enabled: boolean
  /** 节点（及整组出口）所属订阅 ID；手动导入的节点为空 */
  group?: string
  group_name?: string
}

/** 代理订阅池：内嵌 sing-box，每个节点占一个本地回环端口，作为出口使用 */
export interface ProxyPoolState {
  status: { running: boolean; version: string; error?: string; nodes: number; started_at?: string }
  subscriptions: ProxySubscription[]
  nodes: ProxyNode[]
}

/** 订阅流量（字节，来自 subscription-userinfo）；expire 为 Unix 秒，0 为不过期 */
export interface ProxyTraffic {
  upload: number
  download: number
  total: number
  expire: number
}

export interface ProxySubscription {
  id: string
  name: string
  url_masked: string
  enabled: boolean
  /** 自动更新间隔（小时），0 为仅手动 */
  update_hours: number
  /** 下载订阅用的出口 ID，空为直连 */
  egress: string
  /** 整个订阅作为一个出口（节点间自动换）时的出口 ID，如 sub-ab12 */
  group_id: string
  updated_at?: string
  last_error?: string
  node_count: number
  traffic?: ProxyTraffic
}

export interface ProxySubscriptionInput {
  name: string
  /** 编辑时留空表示不修改 */
  url: string
  update_hours: number
  enabled: boolean
  egress: string
}

export interface ProxyNodeTest {
  ok: boolean
  ms?: number
  ip?: string
  loc?: string
  error?: string
  tested_at: string
}

export interface ProxyNode {
  /** 出口 ID，如 node-1a2b3c4d5e */
  id: string
  name: string
  /** vless / vmess / trojan / ss / hysteria2 / tuic / anytls / socks / http */
  type: string
  server: string
  port: number
  /** 订阅 ID，手动导入为 manual */
  source: string
  source_name: string
  enabled: boolean
  local_port: number
  test?: ProxyNodeTest
}

export interface ProductPollResult {
  ok: boolean
  scope: 'product' | 'site'
  products: number
  product?: Product
}

export interface Stats {
  sites: number
  products: number
  in_stock: number
  watches: number
  auto_watches: number
  orders_24h: number
  pending_challenges: number
  events_24h: number
}

// SSE 事件名 → 数据类型
export interface StreamEvents {
  event: AppEvent
  site: Site
  challenge: PendingChallenge
  challenge_done: { id: string }
  order: Order
  /** 账号状态变化，数据同 GET /api/accounts 的列表项 */
  account: Account
  /** 检查更新的结果变化（发现新版本等） */
  update: UpdateInfo
  /** 代理订阅 / 节点 / sing-box 状态变化，数据为完整状态 */
  proxypool: ProxyPoolState
}

/** GitHub 上的一个正式版本 */
export interface Release {
  tag: string
  name: string
  /** 更新日志（Markdown） */
  notes: string
  url: string
  published: string
}

export interface UpdateInfo {
  current: string
  latest?: string
  /** 有比当前新的版本 */
  available: boolean
  /** 比当前新的版本（新的在前）；已是最新时为最新一版 */
  releases: Release[]
  checked_at?: string
  error?: string
}

/** systemd / supervisor（Docker 镜像）：可一键升级；no_helper：需先安装升级器；container：拉新镜像；dev：本地运行 */
export type UpgradeMode = 'systemd' | 'supervisor' | 'no_helper' | 'container' | 'dev'

export interface UpgradeRequest {
  tag: string
  from: string
  requested_at: string
}

export interface UpgradeResult {
  tag: string
  from: string
  state: 'success' | 'rolled_back' | 'failed'
  message?: string
  finished_at: string
}

export interface UpdateState extends UpdateInfo {
  mode: UpgradeMode
  /** 不能一键升级时要执行的命令 */
  hint?: string
  pending?: UpgradeRequest
  running?: UpgradeRequest
  last?: UpgradeResult
  can_apply: boolean
}

// ---- 站点可用性（SLA） ----

/** 单次轮询状态 */
export type PollState = 'up' | 'degraded' | 'down' | 'paused'
/** 时间桶 / 站点状态：多了 partial（部分不可用）与 nodata */
export type SlaState = PollState | 'partial' | 'nodata'

export interface PollSample {
  site_id: string
  at: string
  next_at: string
  state: PollState
  duration_ms: number
  products: number
  route?: string
  /** 失败分类键，或降级原因（多条以「；」分隔） */
  reason?: string
  detail?: string
  challenges?: number
}

export interface SlaBucket {
  start: string
  state: SlaState
  up_sec: number
  degraded_sec: number
  down_sec: number
  nodata_sec: number
  paused_sec: number
  polls: number
  failed: number
  degraded: number
  reason?: string
}

export interface SlaIncident {
  kind: 'down' | 'degraded'
  start: string
  end: string
  ongoing: boolean
  polls: number
  reason: string
  detail?: string
}

export interface SlaCount {
  key: string
  count: number
}

export interface SiteSla {
  site_id: string
  name: string
  kind: string
  enabled: boolean
  interval_sec: number
  state: Exclude<SlaState, 'partial'>
  state_since?: string
  state_reason?: string
  last_success?: string
  last_poll?: string
  /** (正常 + 降级) / 有数据时长，0–100；无数据时缺省 */
  uptime?: number
  /** 正常 / 有数据时长 */
  healthy?: number
  /** 有数据时长 / 窗口时长 */
  coverage: number
  up_sec: number
  degraded_sec: number
  down_sec: number
  nodata_sec: number
  /** 手动停用时长（不计入可用率） */
  paused_sec: number
  polls: number
  failed: number
  degraded: number
  challenges: number
  latency_p50_ms: number
  latency_p95_ms: number
  buckets: SlaBucket[]
  /** 窗口内不可用事件数 */
  outages: number
  /** 事件（新的在前，只在指定站点时返回） */
  incidents?: SlaIncident[]
  reasons: SlaCount[]
  routes: SlaCount[]
  /** 异常轮询明细（只在指定站点时返回） */
  samples?: PollSample[]
}

export interface SlaReport {
  since: string
  until: string
  step_sec: number
  generated_at: string
  sites: SiteSla[]
}

// ---- 普通用户（Telegram 登录）与公开商品 ----

export interface PublicUser {
  id: string
  telegram_id: number
  telegram_username?: string
  name: string
  notify: boolean
  disabled: boolean
  telegram_blocked: boolean
  created_at: string
  last_login_at: string
  last_seen_at?: string
  push_count?: number
  last_push_at?: string
}

export interface PublicProduct {
  site_id: string
  site_name?: string
  id: string
  name: string
  group?: string
  category?: string[]
  region?: string
  line?: string
  url?: string
  specs: Specs
  prices: Price[]
  stock: Stock
  fetched_at: string
  stock_history?: StockHistory
}

export interface PublicProductsResult {
  products: PublicProduct[]
  sites: { id: string; name: string }[]
}

export interface UserSub {
  id: number
  user_id: string
  site_id: string
  product_id: string
  created_at: string
  site_name: string
  product?: PublicProduct
}

export interface UserMe {
  user: PublicUser
  sub_limit: number
  bot_username?: string
}

export interface LoginStart {
  token: string
  url: string
  expires_at: string
}

export interface AdminUser extends PublicUser {
  subs: number
}

export interface UserUsageStats {
  total: number
  new_7d: number
  active_7d: number
  pushable: number
  blocked: number
  disabled: number
  subs: number
  pushes_24h: number
  pushes_7d: number
  daily: { day: string; count: number }[]
}

export interface TopFollowedProduct {
  site_id: string
  product_id: string
  followers: number
  site_name: string
  product_name: string
}

export interface PublicBotStatus {
  ready: boolean
  username?: string
  queue?: number
}

export interface UserSiteFollow {
  site_id: string
  site_name: string
  created_at: string
  /** 站点已停用时为 false（关注保留，期间不推送） */
  available: boolean
}

export interface FeedbackItem {
  id: number
  telegram_id: number
  telegram_username?: string
  name: string
  user_id?: string
  text: string
  has_media: boolean
  handled: boolean
  created_at: string
}
