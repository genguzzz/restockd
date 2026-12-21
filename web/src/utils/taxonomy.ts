// 商品分类 / 地区 / 线路聚合、分组、排序工具，以及事件跳转路由解析
import type { RouteLocationRaw } from 'vue-router'
import type { AppEvent, BillingCycle, Product, StockStatus } from '@/api/types'
import type { FilterOption } from '@/components/FilterGroup.vue'
import { hasTime } from './format'
import { accountsLink, ordersLink, productLink, siteAdminLink, siteProductsLink, watchesLink } from './links'
import { cycleMonths } from './orderSpec'

const ORDERABLE: ReadonlySet<StockStatus> = new Set(['in_stock', 'preorder'])

export const isOrderable = (product: Product): boolean => ORDERABLE.has(product.stock.status)

export type ProductSortKey = 'default' | 'price_asc' | 'price_desc' | 'restocked_desc' | 'updated_desc' | 'name_asc'

export const PRODUCT_SORT_OPTIONS: ReadonlyArray<{ value: ProductSortKey; label: string }> = [
  { value: 'default', label: '默认（有货优先）' },
  { value: 'price_asc', label: '价格：从低到高' },
  { value: 'price_desc', label: '价格：从高到低' },
  { value: 'restocked_desc', label: '最近补货优先' },
  { value: 'updated_desc', label: '最近更新优先' },
  { value: 'name_asc', label: '名称：A → Z' },
]

export const isProductSortKey = (value: unknown): value is ProductSortKey =>
  typeof value === 'string' && PRODUCT_SORT_OPTIONS.some((opt) => opt.value === value)

// 仅用于跨币种排序估算；同币种比较时汇率抵消，保持精确
const USD_RATE: Record<string, number> = {
  USD: 1,
  CNY: 0.14,
  EUR: 1.08,
  GBP: 1.27,
  CAD: 0.72,
  HKD: 0.128,
  AUD: 0.65,
  JPY: 0.0065,
}

const CYCLE_ORDER: ReadonlyArray<BillingCycle> = [
  'monthly',
  'quarterly',
  'semiannually',
  'annually',
  'biennially',
  'triennially',
  'onetime',
]

/** 取商品用于排序的折合月价（美元分）：优先取最短续费周期折算月价，跨币种按近似汇率换算；无价格返回 null */
export function productMonthlyPriceUSD(product: Product): number | null {
  const valid = (product.prices ?? []).filter((p) => p.amount && p.amount.cents >= 0)
  if (valid.length === 0) return null
  const picked = [...valid].sort((a, b) => {
    const ai = CYCLE_ORDER.indexOf(a.cycle)
    const bi = CYCLE_ORDER.indexOf(b.cycle)
    return (ai === -1 ? 99 : ai) - (bi === -1 ? 99 : bi)
  })[0]
  const months = cycleMonths[picked.cycle] || 1
  const rate = USD_RATE[(picked.amount.currency || 'USD').toUpperCase()] ?? 1
  return (picked.amount.cents / months) * rate
}

const restockRank = (product: Product): { observed: boolean; ts: number } => {
  const win = product.stock_history?.current ?? product.stock_history?.last
  if (!win || !hasTime(win.started_at)) return { observed: false, ts: 0 }
  const ts = Date.parse(win.started_at)
  if (Number.isNaN(ts)) return { observed: false, ts: 0 }
  return { observed: !win.baseline, ts }
}

const compareName = (a: Product, b: Product): number =>
  a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: 'base' })

/** 对可见商品列表排序（分组模式下各分组内自动继承此顺序） */
export function sortProducts(
  products: readonly Product[],
  sortBy: ProductSortKey,
  siteNames: Record<string, string>,
): Product[] {
  const list = [...products]
  switch (sortBy) {
    case 'price_asc':
    case 'price_desc': {
      const dir = sortBy === 'price_asc' ? 1 : -1
      return list.sort((a, b) => {
        const pa = productMonthlyPriceUSD(a)
        const pb = productMonthlyPriceUSD(b)
        // 无价格商品无论升序/降序均排最后
        if (pa === null && pb === null) return compareName(a, b)
        if (pa === null) return 1
        if (pb === null) return -1
        if (pa !== pb) return (pa - pb) * dir
        return compareName(a, b)
      })
    }
    case 'restocked_desc':
      return list.sort((a, b) => {
        const ra = restockRank(a)
        const rb = restockRank(b)
        // 优先排观测到的真实补货（非 baseline），其次 baseline，再无补货记录
        const tier = (r: { observed: boolean; ts: number }) => (r.ts <= 0 ? 2 : r.observed ? 0 : 1)
        const byTier = tier(ra) - tier(rb)
        if (byTier !== 0) return byTier
        if (ra.ts !== rb.ts) return rb.ts - ra.ts
        return compareName(a, b)
      })
    case 'updated_desc':
      return list.sort((a, b) => {
        const ta = Date.parse(a.fetched_at) || 0
        const tb = Date.parse(b.fetched_at) || 0
        if (ta !== tb) return tb - ta
        return compareName(a, b)
      })
    case 'name_asc':
      return list.sort(compareName)
    case 'default':
    default: {
      const rank = (item: Product): number => (isOrderable(item) ? 0 : 1)
      return list.sort((a, b) => {
        const byRank = rank(a) - rank(b)
        if (byRank !== 0) return byRank
        const bySite = (siteNames[a.site_id] ?? a.site_id).localeCompare(siteNames[b.site_id] ?? b.site_id)
        if (bySite !== 0) return bySite
        const byCat = productCategory(a).join('/').localeCompare(productCategory(b).join('/'))
        if (byCat !== 0) return byCat
        return compareName(a, b)
      })
    }
  }
}

/** 取商品的站点内分类路径：优先 structured category，旧快照兜底回落 group */
export function productCategory(product: Product): string[] {
  if (product.category && product.category.length > 0) return product.category
  const group = product.group?.trim()
  return group ? [group] : []
}

/** 路径前缀匹配：[] 匹配全部，['Los Angeles'] 匹配 ['Los Angeles', 'Pro'] */
export function matchesCategory(product: Product, selected: string[]): boolean {
  if (selected.length === 0) return true
  const path = productCategory(product)
  if (path.length < selected.length) return false
  return selected.every((seg, idx) => path[idx] === seg)
}

export interface CategoryNode {
  label: string
  path: string[]
  total: number
  inStock: number
  children: CategoryNode[]
}

/** 构建 1~2 级站点内分类树（有货数优先，其次总数、名称） */
export function buildCategoryTree(products: Product[]): CategoryNode[] {
  const roots = new Map<string, { node: CategoryNode; childMap: Map<string, CategoryNode> }>()
  for (const product of products) {
    const path = productCategory(product)
    if (path.length === 0) continue
    const [l1, l2] = path
    let entry = roots.get(l1)
    if (!entry) {
      entry = {
        node: { label: l1, path: [l1], total: 0, inStock: 0, children: [] },
        childMap: new Map(),
      }
      roots.set(l1, entry)
    }
    const orderable = isOrderable(product) ? 1 : 0
    entry.node.total += 1
    entry.node.inStock += orderable
    if (l2) {
      let child = entry.childMap.get(l2)
      if (!child) {
        child = { label: l2, path: [l1, l2], total: 0, inStock: 0, children: [] }
        entry.childMap.set(l2, child)
        entry.node.children.push(child)
      }
      child.total += 1
      child.inStock += orderable
    }
  }
  const sortNodes = (list: CategoryNode[]) =>
    list.sort((a, b) => b.inStock - a.inStock || b.total - a.total || a.label.localeCompare(b.label))
  const result = Array.from(roots.values()).map(({ node }) => {
    sortNodes(node.children)
    return node
  })
  return sortNodes(result)
}

/** 统计单维属性（地区 / 线路）的筛选项，计数显示为 有货/总数（无有货时仅显示总数） */
export function buildFacetOptions(products: Product[], pick: (product: Product) => string | undefined): FilterOption[] {
  const map = new Map<string, { total: number; inStock: number }>()
  for (const product of products) {
    const val = pick(product)?.trim()
    if (!val) continue
    const stat = map.get(val) ?? { total: 0, inStock: 0 }
    stat.total += 1
    if (isOrderable(product)) stat.inStock += 1
    map.set(val, stat)
  }
  return Array.from(map.entries())
    .sort(([aKey, a], [bKey, b]) => b.inStock - a.inStock || b.total - a.total || aKey.localeCompare(bKey))
    .map(([value, stat]) => ({
      value,
      label: value,
      count: stat.inStock > 0 ? `${stat.inStock}/${stat.total}` : stat.total,
    }))
}

export interface ProductSection {
  key: string
  siteId: string
  siteName: string
  categoryPath: string[]
  title: string
  total: number
  inStock: number
  items: Product[]
}

/** 将可见商品按「站点 + 分类路径」聚合成可折叠分组，有货分组排在前面 */
export function groupProducts(products: Product[], siteNames: Record<string, string>): ProductSection[] {
  const sections = new Map<string, ProductSection>()
  for (const product of products) {
    const path = productCategory(product)
    const siteName = siteNames[product.site_id] ?? product.site_id
    const key = `${product.site_id}::${path.join(' / ')}`
    let sec = sections.get(key)
    if (!sec) {
      sec = {
        key,
        siteId: product.site_id,
        siteName,
        categoryPath: path,
        title: path.length > 0 ? path.join(' › ') : '未分类',
        total: 0,
        inStock: 0,
        items: [],
      }
      sections.set(key, sec)
    }
    sec.items.push(product)
    sec.total += 1
    if (isOrderable(product)) sec.inStock += 1
  }
  return Array.from(sections.values()).sort((a, b) => {
    const aHas = a.inStock > 0 ? 0 : 1
    const bHas = b.inStock > 0 ? 0 : 1
    if (aHas !== bHas) return aHas - bHas
    const bySite = a.siteName.localeCompare(b.siteName)
    if (bySite !== 0) return bySite
    return a.title.localeCompare(b.title)
  })
}

/** 解析事件行点击后的跳转路由：商品类事件定位到商品，其余带上站点 / 商品筛选跳到对应页 */
export function eventTarget(event: AppEvent): RouteLocationRaw | null {
  const site = event.site_id || undefined
  const product = event.product_id || undefined
  switch (event.type) {
    case 'restock':
    case 'sold_out':
    case 'new_product':
    case 'price_change':
      if (site && product) return productLink(site, product)
      return site ? siteProductsLink(site) : { name: 'products' }
    case 'order':
      return ordersLink({ site, product })
    case 'challenge':
      return { name: 'challenges' }
    case 'account':
      return accountsLink(site)
    case 'watch':
      return watchesLink(site, product)
    case 'poll_error':
    case 'poll_recovered':
      return site ? siteAdminLink(site) : { name: 'sites' }
    default:
      return site ? siteProductsLink(site) : null
  }
}
