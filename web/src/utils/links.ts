// 页面之间互相跳转的路由（单一来源）：商品、关注规则、订单、账号、站点、补货统计、可用性。
// 各页按这些 query 参数做筛选 / 定位，改参数名时只改这里和对应页面的读取处。
import type { RouteLocationRaw } from 'vue-router'

export interface OrderLinkFilter {
  site?: string
  product?: string
  account?: string
  watch?: string
}

/** 商品页并定位到单个商品（管理员同时打开详情抽屉） */
export const productLink = (siteId: string, productId: string): RouteLocationRaw => ({
  name: 'products',
  query: { site: siteId, stock: '', product: productId },
})

/** 商品页只看某站点（可再按库存状态筛选，默认不限） */
export const siteProductsLink = (siteId: string, stock = ''): RouteLocationRaw => ({ name: 'products', query: { site: siteId, stock } })

/** 关注与锁单页：按站点，或按站点 + 商品筛选 */
export const watchesLink = (siteId?: string, productId?: string): RouteLocationRaw => ({
  name: 'watches',
  query: { ...(siteId ? { site: siteId } : {}), ...(siteId && productId ? { product: productId } : {}) },
})

/** 订单页：按站点 / 商品 / 账号 / 关注规则筛选 */
export const ordersLink = (filter: OrderLinkFilter = {}): RouteLocationRaw => ({
  name: 'orders',
  query: Object.fromEntries(Object.entries(filter).filter(([, value]) => Boolean(value))) as Record<string, string>,
})

/** 账号页：只看某站点的账号 */
export const accountsLink = (siteId?: string): RouteLocationRaw => ({ name: 'accounts', query: siteId ? { site: siteId } : {} })

/** 站点管理页：按站点 ID 搜索 */
export const siteAdminLink = (siteId: string): RouteLocationRaw => ({ name: 'sites', query: { q: siteId } })

/** 补货统计：打开单个商品的补货详情 */
export const restocksLink = (siteId: string, productId: string): RouteLocationRaw => ({
  name: 'restocks',
  query: { range: '90d', product: `${siteId}/${productId}` },
})

/** 可用性：打开单个站点的详情 */
export const slaLink = (siteId: string): RouteLocationRaw => ({ name: 'sla', query: { site: siteId } })
