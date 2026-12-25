// 按资源分组的接口函数，页面只通过这里访问后端
import { http } from './client'
import type {
  Account,
  AccountInput,
  AppEvent,
  ChallengeSolveInput,
  Order,
  OrderBatchResponse,
  PendingChallenge,
  Product,
  ProductOrderInput,
  ProductPollResult,
  StockWindow,
  StockWindowQuery,
  StockWindowsResult,
  SlaReport,
  ProviderMeta,
  Quote,
  Settings,
  Site,
  SiteInput,
  Stats,
  UpdateState,
  StockStatus,
  Watch,
  WatchInput,
  EgressTestResult,
  EgressExit,
  ProxyNode,
  ProxyNodeTest,
  ProxyPoolState,
  ProxySubscription,
  ProxySubscriptionInput,
  AdminUser,
  FeedbackItem,
  UserSiteFollow,
  TopFollowedProduct,
  UserUsageStats,
  LoginStart,
  PublicBotStatus,
  PublicProductsResult,
  PublicUser,
  UserMe,
  UserSub,
} from './types'

type Ok = { ok: boolean }

export const authApi = {
  login: (password: string) => http.post<Ok>('/api/login', { password }),
  logout: () => http.post<Ok>('/api/logout'),
  me: () => http.get<{ ok: boolean; version: string }>('/api/me'),
}

export const providersApi = {
  list: () => http.get<ProviderMeta[]>('/api/providers'),
}

export const sitesApi = {
  list: () => http.get<Site[]>('/api/sites'),
  create: (input: SiteInput) => http.post<Site>('/api/sites', input),
  update: (id: string, input: SiteInput) => http.put<Site>(`/api/sites/${encodeURIComponent(id)}`, input),
  remove: (id: string) => http.del<Ok>(`/api/sites/${encodeURIComponent(id)}`),
  poll: (id: string) => http.post<{ ok: boolean; products: number }>(`/api/sites/${encodeURIComponent(id)}/poll`),
}

export interface ProductQuery {
  site_id?: string
  status?: StockStatus | ''
  region?: string
  line?: string
  category?: string
  q?: string
  /** 1：连同已屏蔽的商品一起返回（带 hidden: true） */
  include_hidden?: 1
}

const productPath = (siteId: string, productId: string) =>
  `/api/sites/${encodeURIComponent(siteId)}/products/${encodeURIComponent(productId)}`

export const productsApi = {
  list: (query: ProductQuery = {}) => http.get<Product[]>('/api/products', { ...query }),
  poll: (siteId: string, productId: string) =>
    http.post<ProductPollResult>(`${productPath(siteId, productId)}/poll`),
  hide: (siteId: string, productId: string) => http.post<Site>(`${productPath(siteId, productId)}/hide`),
  unhide: (siteId: string, productId: string) => http.post<Site>(`${productPath(siteId, productId)}/unhide`),
  stockHistory: (siteId: string, productId: string, limit = 100) =>
    http.get<StockWindow[]>(`${productPath(siteId, productId)}/stock-history`, { limit }),
  order: (siteId: string, productId: string, input: ProductOrderInput) =>
    http.post<OrderBatchResponse>(`${productPath(siteId, productId)}/order`, input),
}

export const stockApi = {
  /** 跨站点 / 商品的在售期（补货统计） */
  windows: (query: StockWindowQuery = {}) => http.get<StockWindowsResult>('/api/stock-windows', { ...query }),
}

/** 普通用户（Telegram 登录）：关注商品收推送，不能锁单 */
export const userApi = {
  loginStart: (redirect?: string) => http.post<LoginStart>('/api/user/login', { redirect: redirect ?? '' }),
  /** bot 里「返回网页」的一次性链接：让打开它的浏览器登录 */
  loginResume: (code: string) => http.post<{ redirect: string }>('/api/user/login/resume', { code }),
  loginPoll: (token: string) => http.post<{ state: 'pending' | 'done' | 'expired' | 'denied'; reason?: string }>('/api/user/login/poll', { token }),
  logout: () => http.post<Ok>('/api/user/logout'),
  me: () => http.get<UserMe>('/api/user/me'),
  update: (body: { notify?: boolean }) => http.put<PublicUser>('/api/user/me', body),
  subs: () => http.get<UserSub[]>('/api/user/subs'),
  follow: (siteId: string, productId: string) => http.post<UserSub>('/api/user/subs', { site_id: siteId, product_id: productId }),
  unfollow: (siteId: string, productId: string) => http.del<Ok>(`/api/user/subs/${encodeURIComponent(siteId)}/${encodeURIComponent(productId)}`),
  test: () => http.post<Ok>('/api/user/test'),
  /** 关注整个站点（站点内任一商品补货都推送），与 bot /sites 同一份数据 */
  sites: () => http.get<UserSiteFollow[]>('/api/user/sites'),
  followSite: (siteId: string) => http.post<Ok>('/api/user/sites', { site_id: siteId }),
  unfollowSite: (siteId: string) => http.del<Ok>(`/api/user/sites/${encodeURIComponent(siteId)}`),
}

/** 管理员：经公开 bot 收到的用户反馈 */
export const feedbackApi = {
  list: () => http.get<{ items: FeedbackItem[]; open: number }>('/api/feedback'),
  setHandled: (id: number, handled: boolean) => http.put<Ok>(`/api/feedback/${id}`, { handled }),
}

/** 管理员：普通用户管理 */
export const usersAdminApi = {
  list: () => http.get<{ users: AdminUser[]; bot: PublicBotStatus; stats: UserUsageStats; top_products: TopFollowedProduct[] }>('/api/users'),
  setDisabled: (id: string, disabled: boolean) => http.put<PublicUser>(`/api/users/${encodeURIComponent(id)}`, { disabled }),
  remove: (id: string) => http.del<Ok>(`/api/users/${encodeURIComponent(id)}`),
}

/** No login: sanitized views (no exit names / internal addresses; enabled sites and visible products only) */
export const publicApi = {
  windows: (range: string) => http.get<StockWindowsResult & { sites: { id: string; name: string }[] }>('/api/public/stock-windows', { range }),
  sla: (query: { hours: number; buckets: number; site_id?: string }) => http.get<SlaReport>('/api/public/sla', { ...query }),
  products: () => http.get<PublicProductsResult>('/api/public/products'),
}

export const slaApi = {
  /** 站点轮询可用性；指定 site_id 时附异常轮询明细 */
  report: (query: { hours: number; buckets: number; site_id?: string }) => http.get<SlaReport>('/api/sla', { ...query }),
}

export const accountsApi = {
  list: (siteId?: string) => http.get<Account[]>('/api/accounts', { site_id: siteId }),
  create: (input: AccountInput) => http.post<Account>('/api/accounts', input),
  update: (id: string, input: AccountInput) => http.put<Account>(`/api/accounts/${encodeURIComponent(id)}`, input),
  remove: (id: string) => http.del<Ok>(`/api/accounts/${encodeURIComponent(id)}`),
  setCookies: (id: string, raw: string, userAgent?: string) =>
    http.post<{ ok: boolean; cookie_names: string[] }>(`/api/accounts/${encodeURIComponent(id)}/cookies`, {
      raw,
      user_agent: userAgent ?? '',
    }),
  check: (id: string) => http.post<Account>(`/api/accounts/${encodeURIComponent(id)}/check`),
  login: (id: string) => http.post<Account>(`/api/accounts/${encodeURIComponent(id)}/login`),
  /** 立即短信验证账号手机号（经 smshub 收码，可能要等一两分钟） */
  verifyPhone: (id: string) => http.post<Account>(`/api/accounts/${encodeURIComponent(id)}/verify-phone`),
}

export const watchesApi = {
  list: (siteId?: string) => http.get<Watch[]>('/api/watches', { site_id: siteId }),
  create: (input: WatchInput) => http.post<Watch>('/api/watches', input),
  update: (id: string, input: WatchInput) => http.put<Watch>(`/api/watches/${encodeURIComponent(id)}`, input),
  remove: (id: string) => http.del<Ok>(`/api/watches/${encodeURIComponent(id)}`),
  quote: (id: string) => http.post<Quote>(`/api/watches/${encodeURIComponent(id)}/quote`),
  order: (id: string, dryRun: boolean, force = false) =>
    http.post<OrderBatchResponse>(`/api/watches/${encodeURIComponent(id)}/order`, force ? { dry_run: dryRun, force } : { dry_run: dryRun }),
}

export const ordersApi = {
  /** 筛选参数为空时不过滤；同时给出时取交集 */
  list: (limit = 100, filter: { site_id?: string; product_id?: string; account_id?: string; watch_id?: string } = {}) =>
    http.get<Order[]>('/api/orders', { limit, ...filter }),
  cancel: (id: string) => http.post<Order>(`/api/orders/${encodeURIComponent(id)}/cancel`),
  refreshPayQR: (id: string, gateway?: string) =>
    http.post<Order>(`/api/orders/${encodeURIComponent(id)}/pay-qr`, gateway ? { gateway } : {}),
  payQRPngUrl: (id: string, index = 0) => `/api/orders/${encodeURIComponent(id)}/pay-qr.png?index=${index}`,
}

export const eventsApi = {
  list: (limit = 200, siteId?: string) => http.get<AppEvent[]>('/api/events', { limit, site_id: siteId }),
}

export const challengesApi = {
  list: () => http.get<PendingChallenge[]>('/api/challenges'),
  solve: (id: string, input: ChallengeSolveInput) =>
    http.post<Ok>(`/api/challenges/${encodeURIComponent(id)}/solve`, input),
  cancel: (id: string) => http.post<Ok>(`/api/challenges/${encodeURIComponent(id)}/cancel`),
}

export const egressApi = {
  /** 全部可选出口（直连、自建代理、订阅整组与节点、手动导入节点） */
  list: () => http.get<{ exits: EgressExit[] | null }>('/api/egress').then((res) => res.exits ?? []),
  test: (id: string) => http.post<EgressTestResult>(`/api/egress/${encodeURIComponent(id)}/test`),
}

// Go 的 nil 切片序列化为 null：统一补成空数组
export function normalizeProxyPool(raw: ProxyPoolState): ProxyPoolState {
  return {
    status: raw.status ?? { running: false, version: '', nodes: 0 },
    subscriptions: raw.subscriptions ?? [],
    nodes: raw.nodes ?? [],
  }
}

const subscriptionPath = (id: string) => `/api/proxypool/subscriptions/${encodeURIComponent(id)}`

export const proxyPoolApi = {
  get: () => http.get<ProxyPoolState>('/api/proxypool').then(normalizeProxyPool),
  /** 添加后服务端会立即下载订阅，可能要二三十秒 */
  createSubscription: (input: ProxySubscriptionInput) => http.post<ProxySubscription>('/api/proxypool/subscriptions', input),
  updateSubscription: (id: string, input: ProxySubscriptionInput) => http.put<ProxySubscription>(subscriptionPath(id), input),
  removeSubscription: (id: string) => http.del<Ok>(subscriptionPath(id)),
  refreshSubscription: (id: string) => http.post<ProxySubscription>(`${subscriptionPath(id)}/refresh`),
  /** 粘贴的分享链接（每行一个）或整段订阅内容 */
  importNodes: (text: string) =>
    http.post<{ added: number; total: number; errors: string[] | null }>('/api/proxypool/import', { text }),
  updateNode: (id: string, input: { name: string; enabled: boolean }) =>
    http.put<ProxyNode>(`/api/proxypool/nodes/${encodeURIComponent(id)}`, input),
  removeNodes: (ids: string[]) => http.post<{ deleted: number }>('/api/proxypool/nodes/delete', { ids }),
  /** ids 为空则测试全部已启用节点 */
  testNodes: (ids: string[]) =>
    http.post<{ results: Record<string, ProxyNodeTest | undefined> | null }>('/api/proxypool/nodes/test', { ids }),
}

// 密钥字段（设置里的 token / 密码、账号密码）读取时的掩码；原样传回表示不修改，空串表示清除
export const SECRET_MASK = '******'

// Go 的 nil 切片序列化为 null：在这里统一补成空数组，页面拿到的 Settings 总是完整的
export function normalizeSettings(raw: Settings): Settings {
  const egress = raw.egress ?? { proxies: [], default: [] }
  const solver = raw.solver ?? { flaresolverr_url: '', external_url: '', external_token: '', manual_timeout_sec: 300, exits: [] }
  return {
    ...raw,
    solver: { ...solver, exits: solver.exits ?? [] },
    egress: { proxies: egress.proxies ?? [], default: egress.default ?? [], poll_exclude: egress.poll_exclude ?? [] },
    accounts: raw.accounts ?? { check_interval_min: 60 },
    sms: raw.sms ?? { url: '', token: '', timeout_sec: 0 },
    mail: raw.mail ?? { url: '', token: '', timeout_sec: 0 },
    auto_watch: raw.auto_watch ?? { disabled: false, hot_sold_out_min: 3, hot_count: 2, cold_unsold_min: 30 },
    notify_events: raw.notify_events ?? [],
    public_bot: raw.public_bot ?? { enabled: false, token: '', sub_limit: 0, signup_closed: false },
  }
}

export const settingsApi = {
  get: () => http.get<Settings>('/api/settings').then(normalizeSettings),
  save: (settings: Settings) => http.put<Settings>('/api/settings', settings).then(normalizeSettings),
  testNotify: () => http.post<{ ok: boolean; results: Record<string, string> }>('/api/settings/test-notify'),
}

export const statsApi = {
  get: () => http.get<Stats>('/api/stats'),
}

export const updateApi = {
  get: () => http.get<UpdateState>('/api/update'),
  check: () => http.post<UpdateState>('/api/update/check'),
  apply: (tag: string) => http.post<UpdateState>('/api/update/apply', { tag }),
}
