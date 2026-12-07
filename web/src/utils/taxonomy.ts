// 商品分类 / 地区 / 线路聚合与分组工具，以及事件跳转路由解析
import type { RouteLocationRaw } from 'vue-router'
import type { AppEvent, Product, StockStatus } from '@/api/types'
import type { FilterOption } from '@/components/FilterGroup.vue'

const ORDERABLE: ReadonlySet<StockStatus> = new Set(['in_stock', 'preorder'])

export const isOrderable = (product: Product): boolean => ORDERABLE.has(product.stock.status)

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

/** 解析事件行点击后的跳转路由 */
export function eventTarget(event: AppEvent): RouteLocationRaw | null {
  switch (event.type) {
    case 'restock':
    case 'sold_out':
    case 'new_product':
    case 'price_change':
      if (event.site_id && event.product_id) {
        return { path: '/products', query: { site: event.site_id, stock: '', product: event.product_id } }
      }
      return event.site_id ? { path: '/products', query: { site: event.site_id, stock: '' } } : '/products'
    case 'order':
      return '/orders'
    case 'challenge':
      return '/challenges'
    case 'account':
      return '/accounts'
    case 'poll_error':
    case 'poll_recovered':
      return '/sites'
    default:
      return event.site_id ? { path: '/products', query: { site: event.site_id, stock: '' } } : null
  }
}
