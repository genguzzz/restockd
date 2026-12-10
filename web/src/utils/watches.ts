// 关注规则的站点筛选、关键词过滤与排序纯函数工具
import type { Product, Site, Watch } from '@/api/types'
import { hasTime } from './format'

export type WatchSortKey =
  | 'site_asc'
  | 'created_desc'
  | 'triggered_desc'
  | 'orders_desc'
  | 'enabled_desc'
  | 'name_asc'

export const WATCH_SORT_OPTIONS: ReadonlyArray<{ value: WatchSortKey; label: string }> = [
  { value: 'site_asc', label: '按站点分组（站点 → 商品）' },
  { value: 'created_desc', label: '最近创建优先' },
  { value: 'triggered_desc', label: '最近触发优先' },
  { value: 'orders_desc', label: '已锁单数：多 → 少' },
  { value: 'enabled_desc', label: '启用 / 自动锁单优先' },
  { value: 'name_asc', label: '商品名称：A → Z' },
]

export const isWatchSortKey = (value: unknown): value is WatchSortKey =>
  typeof value === 'string' && WATCH_SORT_OPTIONS.some((opt) => opt.value === value)

export interface WatchSiteOption {
  value: string
  label: string
  count: number
}

export interface WatchLookup {
  siteNames: Record<string, string>
  accountLabels?: Record<string, string>
  productMap?: Map<string, Product>
}

export function watchAccountIds(row: Watch): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  for (const id of row.account_ids ?? []) {
    if (id && !seen.has(id)) {
      seen.add(id)
      out.push(id)
    }
  }
  if (out.length === 0 && row.account_id) out.push(row.account_id)
  return out
}

export function watchProductName(row: Watch, productMap?: Map<string, Product>): string {
  const product = productMap?.get(`${row.site_id}/${row.product_id}`)
  return row.product_name || product?.name || row.product_id
}

export function watchTimeMs(value: string | null | undefined): number {
  if (!hasTime(value)) return 0
  const ts = Date.parse(value!)
  return Number.isNaN(ts) ? 0 : ts
}

const compareText = (a: string, b: string): number =>
  a.localeCompare(b, undefined, { numeric: true, sensitivity: 'base' })

/** 构建关注页站点筛选项（按站点列表顺序排列，附带各站点关注数） */
export function buildWatchSiteOptions(
  watches: readonly Watch[],
  sites: readonly Site[],
  selectedSites: readonly string[] = [],
): WatchSiteOption[] {
  const counts = new Map<string, number>()
  for (const w of watches) {
    counts.set(w.site_id, (counts.get(w.site_id) ?? 0) + 1)
  }
  const selectedSet = new Set(selectedSites)
  const seen = new Set<string>()
  const options: WatchSiteOption[] = []

  for (const site of sites) {
    const count = counts.get(site.id) ?? 0
    if (count > 0 || selectedSet.has(site.id)) {
      options.push({ value: site.id, label: site.name, count })
      seen.add(site.id)
    }
  }
  // 兜底：若存在已删除/未加载到的站点 ID，仍展示出来便于筛选
  for (const [siteId, count] of counts.entries()) {
    if (!seen.has(siteId)) {
      options.push({ value: siteId, label: siteId, count })
      seen.add(siteId)
    }
  }
  for (const siteId of selectedSites) {
    if (!seen.has(siteId)) {
      options.push({ value: siteId, label: siteId, count: 0 })
      seen.add(siteId)
    }
  }
  return options
}

export interface WatchFilterParams {
  sites: readonly string[]
  keyword?: string
}

/** 按站点（多选，空表示全部）+ 关键词（商品/站点/账号/优惠码/商品ID）筛选关注列表 */
export function filterWatches(
  watches: readonly Watch[],
  params: WatchFilterParams,
  lookup: WatchLookup,
): Watch[] {
  const siteSet = new Set(params.sites)
  const kw = (params.keyword ?? '').trim().toLowerCase()
  return watches.filter((row) => {
    if (siteSet.size > 0 && !siteSet.has(row.site_id)) return false
    if (!kw) return true
    const accountTokens = watchAccountIds(row).map((id) => lookup.accountLabels?.[id] ?? id)
    const haystack = [
      watchProductName(row, lookup.productMap),
      row.product_id,
      lookup.siteNames[row.site_id] ?? row.site_id,
      row.site_id,
      ...accountTokens,
      row.coupon ?? '',
    ]
      .join(' ')
      .toLowerCase()
    return haystack.includes(kw)
  })
}

/** 对关注列表排序 */
export function sortWatches(
  watches: readonly Watch[],
  sortBy: WatchSortKey,
  lookup: WatchLookup,
): Watch[] {
  const siteOf = (row: Watch) => lookup.siteNames[row.site_id] ?? row.site_id
  const nameOf = (row: Watch) => watchProductName(row, lookup.productMap)
  const bySiteThenName = (a: Watch, b: Watch): number =>
    compareText(siteOf(a), siteOf(b)) || compareText(nameOf(a), nameOf(b)) || compareText(a.id, b.id)

  const list = [...watches]
  switch (sortBy) {
    case 'created_desc':
      return list.sort((a, b) => {
        const diff = watchTimeMs(b.created_at) - watchTimeMs(a.created_at)
        return diff !== 0 ? diff : bySiteThenName(a, b)
      })
    case 'triggered_desc':
      return list.sort((a, b) => {
        const diff = watchTimeMs(b.last_triggered) - watchTimeMs(a.last_triggered)
        return diff !== 0 ? diff : bySiteThenName(a, b)
      })
    case 'orders_desc':
      return list.sort((a, b) => {
        const diff = (b.orders_placed ?? 0) - (a.orders_placed ?? 0)
        return diff !== 0 ? diff : bySiteThenName(a, b)
      })
    case 'enabled_desc': {
      const rank = (row: Watch) => (row.enabled ? (row.auto_order ? 0 : 1) : 2)
      return list.sort((a, b) => {
        const diff = rank(a) - rank(b)
        return diff !== 0 ? diff : bySiteThenName(a, b)
      })
    }
    case 'name_asc':
      return list.sort((a, b) => compareText(nameOf(a), nameOf(b)) || compareText(siteOf(a), siteOf(b)))
    case 'site_asc':
    default:
      return list.sort(bySiteThenName)
  }
}
