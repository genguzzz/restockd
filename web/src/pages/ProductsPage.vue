<script setup lang="ts">
// 商品页：站点 / 地区 / 线路 / 库存多选筛选（窄屏芯片、宽屏侧栏，状态存在 URL）+ 单站点层级分类导航 + 可折叠分组展示。
// 标题是商品页外链；卡片 / 行其余区域点击打开详情（下单）。?site=<站点>&product=<id> 是单个商品的落地页：只显示这个商品
// （访客也可用），管理员同时自动打开一次详情抽屉；事件流、关注页、订单页、我的关注等处的商品链接都跳到这里。
// 访客与普通用户复用同一页面（publicMode）：数据来自脱敏的 /api/public/products，没有锁单 / 关注规则 / 屏蔽 / 刷新 /
// 详情抽屉，操作区换成「关注」（普通用户补货时 Telegram 推送；访客点了去登录）。
import { useIsMobile } from '@/composables/useIsMobile'
import { computed, h, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import {
  NButton,
  NCard,
  NDataTable,
  NEmpty,
  NInput,
  NRadioButton,
  NRadioGroup,
  NSelect,
  NSpace,
  NSpin,
  NSwitch,
  NTag,
  NText,
  useMessage,
  type DataTableColumns,
} from 'naive-ui'
import { productsApi, publicApi, userApi } from '@/api'
import { role } from '@/composables/useAuth'
import UserFollowButton from '@/components/UserFollowButton.vue'
import type { EventType, Order, Product, StockStatus } from '@/api/types'
import type { OrderSpecState } from '@/utils/orderSpec'
import { errorText, useAction, useBusy } from '@/composables/useAsync'
import { onLive } from '@/composables/useLive'
import { useProductHiding } from '@/composables/useProductHiding'
import { useProviders, useSites } from '@/composables/useSites'
import { metaOf, stockMeta } from '@/utils/labels'
import {
  PRODUCT_SORT_OPTIONS,
  buildCategoryTree,
  buildFacetOptions,
  groupProducts,
  isOrderable,
  isProductSortKey,
  matchesCategory,
  productCategory,
  sortProducts,
  type ProductSortKey,
} from '@/utils/taxonomy'
import { restocksLink } from '@/utils/links'
import CategoryBar from '@/components/CategoryBar.vue'
import CycleLabel from '@/components/CycleLabel.vue'
import FilterGroup, { type FilterOption } from '@/components/FilterGroup.vue'
import LastOrderTag from '@/components/LastOrderTag.vue'
import MoneyText from '@/components/MoneyText.vue'
import PageHeader from '@/components/PageHeader.vue'
import ProductActions from '@/components/ProductActions.vue'
import ProductTitle from '@/components/ProductTitle.vue'
import RefreshIconButton from '@/components/RefreshIconButton.vue'
import ProductOrderDrawer from '@/components/ProductOrderDrawer.vue'
import SpecLine from '@/components/SpecLine.vue'
import StockBadge from '@/components/StockBadge.vue'
import StockHistoryLine from '@/components/StockHistoryLine.vue'
import TimeAgo from '@/components/TimeAgo.vue'
import WatchFormDrawer from '@/components/WatchFormDrawer.vue'

type ViewMode = 'cards' | 'table'

const KEYWORD_DEBOUNCE_MS = 300
const LIVE_DEBOUNCE_MS = 1000
const VIEW_STORAGE_KEY = 'restockd.products.view'
const GROUPED_STORAGE_KEY = 'restockd.products.grouped'
const SORT_STORAGE_KEY = 'restockd.products.sort'
// URL 里没有 stock 参数时默认显示全部库存状态（卡片分批渲染，全部也不卡）
const DEFAULT_STOCK: StockStatus[] = []
// 非管理员（访客 / 普通用户）：只读商品页 + 关注；页面按身份挂载（ProductsRoute 以 role 为 key），这里取一次即可
const publicMode = role.value !== 'admin'
const refreshEventTypes: EventType[] = ['restock', 'sold_out', 'new_product', 'price_change']

const readView = (): ViewMode => {
  try {
    return localStorage.getItem(VIEW_STORAGE_KEY) === 'table' ? 'table' : 'cards'
  } catch {
    return 'cards'
  }
}

const readGrouped = (): boolean => {
  try {
    return localStorage.getItem(GROUPED_STORAGE_KEY) !== '0'
  } catch {
    return true
  }
}

const readSort = (querySort: unknown): ProductSortKey => {
  if (isProductSortKey(querySort)) return querySort
  try {
    const saved = localStorage.getItem(SORT_STORAGE_KEY)
    return isProductSortKey(saved) ? saved : 'default'
  } catch {
    return 'default'
  }
}

const sortSelectOptions = PRODUCT_SORT_OPTIONS.map((opt) => ({ value: opt.value, label: opt.label }))

const message = useMessage()
const act = useAction()
const { isBusy, track } = useBusy()
const route = useRoute()
const router = useRouter()
const isMobile = useIsMobile()
// 管理员用站点列表（含计数）；公开模式由 /api/public/products 的结果拼出同样形状的站点列表
interface SiteLite {
  id: string
  name: string
  enabled: boolean
  in_stock_count: number
  product_count: number
  hidden_count?: number
  kind: string
}
const adminSites = publicMode ? null : useSites()
const providers = publicMode ? null : useProviders()
const publicSites = ref<SiteLite[]>([])
const sites = computed<SiteLite[]>(() => (adminSites ? (adminSites.sites.value as unknown as SiteLite[]) : publicSites.value))
const siteNames = computed<Record<string, string>>(() =>
  adminSites ? adminSites.siteNames.value : Object.fromEntries(publicSites.value.map((site) => [site.id, site.name])),
)
const providerOf = (kind: string) => providers?.providerOf(kind)
// 支持单品刷新的站点集合：只在集合内容变化时换新对象（站点更新事件约每秒一次，卡片不必跟着重渲染）
let refreshableKey = ''
let refreshableCache = new Set<string>()
const refreshableSites = computed<Set<string>>(() => {
  const ids = sites.value.filter((site) => providerOf(site.kind)?.capabilities.product_refresh).map((site) => site.id)
  const key = ids.join(',')
  if (key !== refreshableKey) {
    refreshableKey = key
    refreshableCache = new Set(ids)
  }
  return refreshableCache
})
const supportsItemRefresh = (siteId: string): boolean => refreshableSites.value.has(siteId)
const pollBusyKey = (product: Product): string =>
  supportsItemRefresh(product.site_id) ? rowKey(product) : product.site_id
const pollTitle = (product: Product): string =>
  supportsItemRefresh(product.site_id) ? '刷新此商品库存' : '刷新站点全部商品'
const { hide, unhide } = useProductHiding()
// 普通用户的关注（商品键集合）
const followed = ref(new Set<string>())
async function loadFollowed(): Promise<void> {
  if (role.value !== 'user') return
  const subs = await act(() => userApi.subs())
  if (subs) followed.value = new Set(subs.map((sub) => `${sub.site_id}/${sub.product_id}`))
}
// 普通用户：只筛了一个站点时可「关注整个站点」
const followedSites = ref(new Set<string>())
async function loadFollowedSites(): Promise<void> {
  if (role.value !== 'user') return
  const list = await act(() => userApi.sites())
  if (list) followedSites.value = new Set(list.map((item) => item.site_id))
}
const singleSite = computed(() => (publicMode && role.value === 'user' && siteFilter.value.length === 1 ? siteFilter.value[0]! : ''))
const siteFollowBusy = ref(false)
async function toggleSiteFollow(): Promise<void> {
  const siteId = singleSite.value
  if (!siteId) return
  siteFollowBusy.value = true
  const following = followedSites.value.has(siteId)
  const ok = await act<unknown>(() => (following ? userApi.unfollowSite(siteId) : userApi.followSite(siteId)))
  siteFollowBusy.value = false
  if (!ok) return
  const next = new Set(followedSites.value)
  if (following) next.delete(siteId)
  else next.add(siteId)
  followedSites.value = next
  message.success(following ? '已取消关注站点' : `已关注 ${siteNames.value[siteId] ?? siteId}，站点里任何商品补货都通知你`)
}
const setFollowed = (product: Product, on: boolean) => {
  const next = new Set(followed.value)
  if (on) next.add(rowKey(product))
  else next.delete(rowKey(product))
  followed.value = next
}
const view = ref<ViewMode>(readView())
const grouped = ref<boolean>(readGrouped())
const sortBy = ref<ProductSortKey>(readSort(route.query.sort))
const collapsed = ref<Record<string, boolean>>({})
const products = ref<Product[]>([])
const loading = ref(false)
const loaded = ref(false)
const watchShow = ref(false)
const watchProduct = ref<Product | null>(null)
const watchInitialSpec = ref<OrderSpecState | null>(null)
const orderShow = ref(false)
const orderProduct = ref<Product | null>(null)

// ---------- 筛选（与 URL query 双向同步） ----------
const listParam = (value: unknown): string[] | null => (typeof value === 'string' ? value.split(',').filter(Boolean) : null)
const siteFilter = computed<string[]>({
  get: () => listParam(route.query.site) ?? [],
  set: (value) => setQuery({ site: value.length ? value.join(',') : undefined, cat: undefined }),
})
const stockFilter = computed<string[]>({
  get: () => listParam(route.query.stock) ?? DEFAULT_STOCK,
  set: (value) => setQuery({ stock: value.join(',') }),
})
const regionFilter = computed<string[]>({
  get: () => listParam(route.query.region) ?? [],
  set: (value) => setQuery({ region: value.length ? value.join(',') : undefined }),
})
const lineFilter = computed<string[]>({
  get: () => listParam(route.query.line) ?? [],
  set: (value) => setQuery({ line: value.length ? value.join(',') : undefined }),
})
const categoryFilter = computed<string[]>({
  get: () => (typeof route.query.cat === 'string' && route.query.cat ? route.query.cat.split('/').filter(Boolean) : []),
  set: (value) => setQuery({ cat: value.length ? value.join('/') : undefined }),
})
// 「已屏蔽」开关：?hidden=1 时连同屏蔽商品一起加载，且只显示屏蔽的
const HIDDEN = 'hidden'
const hiddenOnly = computed(() => route.query.hidden === '1')
const hiddenToggle = computed<string[]>({
  get: () => (hiddenOnly.value ? [HIDDEN] : []),
  set: (value) => setQuery({ hidden: value.includes(HIDDEN) ? '1' : undefined }),
})
const hiddenOptions = computed<FilterOption[]>(() => [
  { value: HIDDEN, label: '已屏蔽', count: enabledSites.value.reduce((sum, site) => sum + (site.hidden_count ?? 0), 0) },
])
// 普通用户「只看已关注」：?followed=1
const followedOnly = computed(() => publicMode && route.query.followed === '1')
// 单个商品落地页（?product=<id>，通常带 site）：忽略其它筛选，只显示这一个
const focusId = computed(() => (typeof route.query.product === 'string' ? route.query.product : ''))
const isFocused = (item: Product): boolean => {
  const siteSet = new Set(siteFilter.value)
  return item.id === focusId.value && (siteSet.size === 0 || siteSet.has(item.site_id))
}
const clearFocus = () => setQuery({ product: undefined })
const followedToggle = computed<string[]>({
  get: () => (followedOnly.value ? ['followed'] : []),
  set: (value) => setQuery({ followed: value.includes('followed') ? '1' : undefined }),
})
const followedOptions = computed<FilterOption[]>(() => [{ value: 'followed', label: '已关注', count: followed.value.size }])
const keyword = ref(typeof route.query.q === 'string' ? route.query.q : '')
const appliedKeyword = computed(() => (typeof route.query.q === 'string' ? route.query.q : ''))

// 改任何筛选都退出单个商品落地页（否则新筛选被 product 盖住，看起来没反应）
function setQuery(patch: Record<string, string | undefined>): void {
  void router.replace({ query: { ...route.query, product: undefined, ...patch } })
}

function resetFilters(): void {
  keyword.value = ''
  void router.replace({ query: { stock: '' } })
}

// 已停用站点的商品是过期快照，后端不再返回，筛选里也不列出
const enabledSites = computed(() => sites.value.filter((site) => site.enabled))
// 站点每轮轮询都推一次更新（约每秒一次），选项内容（名称 / 计数）不变时沿用同一数组，筛选栏不跟着重渲染
let siteOptionsKey = ''
let siteOptionsCache: FilterOption[] = []
const siteOptions = computed<FilterOption[]>(() => {
  const next = enabledSites.value.map((site) => ({ value: site.id, label: site.name, count: `${site.in_stock_count}/${site.product_count}` }))
  const key = next.map((o) => `${o.value}\u0000${o.label}\u0000${o.count}`).join('\u0001')
  if (key !== siteOptionsKey) {
    siteOptionsKey = key
    siteOptionsCache = next
  }
  return siteOptionsCache
})
const stockOptions: FilterOption[] = (Object.keys(stockMeta) as StockStatus[]).map((key) => ({ value: key, label: stockMeta[key].label }))

// 站点 + 屏蔽状态范围内的商品：用于计算地区 / 线路 / 分类计数，使每个筛选项直观显示「有货/总数」
const siteScopedProducts = computed<Product[]>(() => {
  const siteSet = new Set(siteFilter.value)
  return products.value
    .filter((item) => Boolean(item.hidden) === hiddenOnly.value)
    .filter((item) => siteSet.size === 0 || siteSet.has(item.site_id))
})

const regionOptions = computed<FilterOption[]>(() => buildFacetOptions(siteScopedProducts.value, (item) => item.region))

const regionScopedProducts = computed<Product[]>(() => {
  const regionSet = new Set(regionFilter.value)
  if (regionSet.size === 0) return siteScopedProducts.value
  return siteScopedProducts.value.filter((item) => item.region && regionSet.has(item.region))
})

const lineOptions = computed<FilterOption[]>(() => buildFacetOptions(regionScopedProducts.value, (item) => item.line))

// 单站点模式下展示站点原生 1~2 级分类胶囊导航（如 DMIT 机房 → 线路、Blossom 系列 → 节点、usvps24 / WHMCS 分组）
const categoryScopeProducts = computed<Product[]>(() => {
  const stockSet = new Set(hiddenOnly.value ? [] : stockFilter.value)
  if (stockSet.size === 0) return siteScopedProducts.value
  return siteScopedProducts.value.filter((item) => stockSet.has(item.stock.status))
})
const categoryTree = computed(() => (siteFilter.value.length === 1 ? buildCategoryTree(categoryScopeProducts.value) : []))
const categoryTotalCount = computed(() => categoryScopeProducts.value.length)
const categoryInStockCount = computed(() => categoryScopeProducts.value.filter(isOrderable).length)

const hasExtraFilter = computed(
  () =>
    siteFilter.value.length > 0 ||
    regionFilter.value.length > 0 ||
    lineFilter.value.length > 0 ||
    categoryFilter.value.length > 0 ||
    Boolean(appliedKeyword.value) ||
    hiddenOnly.value ||
    followedOnly.value,
)
const hasFilter = computed(() => hasExtraFilter.value || stockFilter.value.length > 0)

// 本地多维过滤与排序（分组模式下各分组内按所选排序排列）
const visibleProducts = computed<Product[]>(() => {
  const regionSet = new Set(regionFilter.value)
  const lineSet = new Set(lineFilter.value)
  const stockSet = new Set(hiddenOnly.value ? [] : stockFilter.value)
  const catPath = siteFilter.value.length === 1 ? categoryFilter.value : []
  if (focusId.value) return products.value.filter(isFocused)
  const filtered = siteScopedProducts.value
    .filter((item) => stockSet.size === 0 || stockSet.has(item.stock.status))
    .filter((item) => regionSet.size === 0 || (item.region ? regionSet.has(item.region) : false))
    .filter((item) => lineSet.size === 0 || (item.line ? lineSet.has(item.line) : false))
    .filter((item) => matchesCategory(item, catPath))
    .filter((item) => !followedOnly.value || followed.value.has(rowKey(item)))
  return sortProducts(filtered, sortBy.value, siteNames.value)
})

// 渐进渲染：一次只渲染前 RENDER_STEP 张卡片，滚到底部再加一批（上千张卡片一次性渲染会卡顿）。
// 分组模式按组顺序累计截断，组标题上的「有货 x / 总数」仍按完整数据计。筛选变化时回到第一批。
const RENDER_STEP = 60
const renderLimit = ref(RENDER_STEP)
const renderedProducts = computed(() => visibleProducts.value.slice(0, renderLimit.value))
const hasMore = computed(() => visibleProducts.value.length > renderLimit.value)
watch(
  () => [route.query, sortBy.value, view.value, grouped.value],
  () => {
    renderLimit.value = RENDER_STEP
  },
  { deep: true },
)
// 表格分页：状态要放在响应式对象里（写成模板内联对象时每次重渲染都会重置，选「200 / 页」不生效）；
// 每页条数记在 localStorage，筛选 / 排序变化回到第一页
const PAGE_SIZE_KEY = 'restockd.products.pageSize'
const readPageSize = (): number => {
  try {
    const saved = Number(localStorage.getItem(PAGE_SIZE_KEY))
    return [50, 100, 200].includes(saved) ? saved : 50
  } catch {
    return 50
  }
}
const tablePagination = reactive({
  page: 1,
  pageSize: readPageSize(),
  showSizePicker: true,
  pageSizes: [50, 100, 200],
  onUpdatePage: (page: number) => {
    tablePagination.page = page
  },
  onUpdatePageSize: (size: number) => {
    tablePagination.pageSize = size
    tablePagination.page = 1
    try {
      localStorage.setItem(PAGE_SIZE_KEY, String(size))
    } catch {
      // 忽略
    }
  },
})
watch(
  () => [route.query, sortBy.value],
  () => {
    tablePagination.page = 1
  },
  { deep: true },
)
const sentinel = ref<HTMLElement | null>(null)
let observer: IntersectionObserver | null = null
watch(sentinel, (el) => {
  observer?.disconnect()
  if (!el) return
  observer = new IntersectionObserver(
    (entries) => {
      if (entries.some((entry) => entry.isIntersecting) && hasMore.value) renderLimit.value += RENDER_STEP
    },
    { rootMargin: '600px' },
  )
  observer.observe(el)
})
const allSections = computed(() => groupProducts(visibleProducts.value, siteNames.value))
const groupedSections = computed(() => {
  let budget = renderLimit.value
  const out = []
  for (const sec of allSections.value) {
    if (budget <= 0) break
    const items = sec.items.slice(0, budget)
    budget -= items.length
    out.push({ ...sec, items })
  }
  return out
})
const showGrouped = computed(() => grouped.value && view.value === 'cards' && allSections.value.length > 1)
const toggleSection = (key: string) => {
  collapsed.value = { ...collapsed.value, [key]: !collapsed.value[key] }
}

// ---------- 单个商品落地页：管理员自动打开一次详情抽屉（同一 product 参数只开一次，实时刷新不会重新弹出） ----------
let autoOpenedFor = ''
function tryOpenLinkedProduct(): void {
  if (publicMode || !focusId.value || autoOpenedFor === route.fullPath || products.value.length === 0) return
  const found = products.value.find(isFocused)
  if (found) {
    autoOpenedFor = route.fullPath
    orderProduct.value = found
    orderShow.value = true
  }
}

watch(
  () => route.query.product,
  () => tryOpenLinkedProduct(),
)

// 公开模式：一次拿全部（服务端缓存 30 秒），关键词在本地筛（与管理员搜索同样匹配名称、ID、分类、地区、线路）
async function loadPublic(): Promise<Product[]> {
  const result = await publicApi.products()
  const counts = new Map<string, { total: number; inStock: number }>()
  for (const item of result.products) {
    const c = counts.get(item.site_id) ?? { total: 0, inStock: 0 }
    c.total++
    if (item.stock.status === 'in_stock') c.inStock++
    counts.set(item.site_id, c)
  }
  publicSites.value = result.sites.map((site) => ({
    id: site.id,
    name: site.name,
    enabled: true,
    kind: '',
    product_count: counts.get(site.id)?.total ?? 0,
    in_stock_count: counts.get(site.id)?.inStock ?? 0,
  }))
  const words = appliedKeyword.value.toLowerCase().split(/\s+/).filter(Boolean)
  const list = result.products as unknown as Product[]
  if (words.length === 0) return list
  return list.filter((item) => {
    const haystack = [item.id, item.name, item.group, ...(item.category ?? []), item.region, item.line, item.specs?.location].join(' ').toLowerCase()
    return words.every((word) => haystack.includes(word))
  })
}

let requestSeq = 0
async function loadProducts(): Promise<void> {
  const seq = ++requestSeq
  loading.value = true
  try {
    const list = publicMode ? await loadPublic() : await productsApi.list({ q: appliedKeyword.value || undefined, include_hidden: hiddenOnly.value ? 1 : undefined })
    if (seq === requestSeq) {
      products.value = list
      tryOpenLinkedProduct()
    }
  } catch (err) {
    if (seq === requestSeq) message.error(errorText(err))
  } finally {
    if (seq === requestSeq) {
      loading.value = false
      loaded.value = true
    }
  }
}

let keywordTimer: ReturnType<typeof setTimeout> | null = null
let liveTimer: ReturnType<typeof setTimeout> | null = null
watch(keyword, (value) => {
  if (keywordTimer) clearTimeout(keywordTimer)
  keywordTimer = setTimeout(() => {
    keywordTimer = null
    setQuery({ q: value.trim() || undefined })
  }, KEYWORD_DEBOUNCE_MS)
})
watch([appliedKeyword, hiddenOnly], () => void loadProducts())
watch(view, (value) => {
  try {
    localStorage.setItem(VIEW_STORAGE_KEY, value)
  } catch {
    // 忽略
  }
})
watch(grouped, (value) => {
  try {
    localStorage.setItem(GROUPED_STORAGE_KEY, value ? '1' : '0')
  } catch {
    // 忽略
  }
})
watch(sortBy, (value) => {
  try {
    localStorage.setItem(SORT_STORAGE_KEY, value)
  } catch {
    // 忽略
  }
})

// 在「最近下单」标记里刷新了支付二维码：就地更新这一单，不整页重载
function applyOrderUpdate(order: Order) {
  const patch = (product: Product): Product => {
    const last = product.last_order
    if (product.site_id !== order.site_id || last?.order_id !== order.id) return product
    const { pay_url, pay_qrs, paid, invoice_id } = order.result
    return { ...product, last_order: { ...last, status: order.status, pay_url, pay_qrs, paid, invoice_id } }
  }
  products.value = products.value.map(patch)
  if (orderProduct.value) orderProduct.value = patch(orderProduct.value)
}

onLive('event', (event) => {
  if (!refreshEventTypes.includes(event.type)) return
  if (liveTimer) clearTimeout(liveTimer)
  liveTimer = setTimeout(() => {
    liveTimer = null
    void loadProducts()
  }, LIVE_DEBOUNCE_MS)
})

let publicTimer: ReturnType<typeof setInterval> | null = null
onMounted(() => {
  void loadProducts()
  void loadFollowed()
  void loadFollowedSites()
  // 公开模式没有实时推送：每分钟刷新一次
  if (publicMode)
    publicTimer = setInterval(() => {
      if (!document.hidden) void loadProducts() // 后台标签页不刷新
    }, 60_000)
})
onBeforeUnmount(() => {
  if (publicTimer) clearInterval(publicTimer)
  observer?.disconnect()
  if (keywordTimer) clearTimeout(keywordTimer)
  if (liveTimer) clearTimeout(liveTimer)
})

function stockSummary(stock: Product['stock']): string {
  const label = metaOf(stockMeta, stock.status).label
  if (stock.qty !== undefined && stock.qty !== null && stock.status !== 'out_of_stock') return `${label} ${stock.qty}`
  return label
}

// 刷新单个商品：支持单品刷新的站点仅刷该商品并就地更新；不支持的站点回退整站轮询
async function pollProduct(product: Product): Promise<void> {
  const result = await track(pollBusyKey(product), () => act(() => productsApi.poll(product.site_id, product.id)))
  if (!result) return
  if (result.scope === 'product' && result.product) {
    const updated = result.product
    const key = rowKey(updated)
    products.value = products.value.map((item) => (rowKey(item) === key ? updated : item))
    if (orderProduct.value && rowKey(orderProduct.value) === key) orderProduct.value = updated
    message.success(`已刷新 ${updated.name}：${stockSummary(updated.stock)}`)
    return
  }
  message.success(`已刷新站点，共 ${result.products} 个商品`)
  void loadProducts()
}

// 屏蔽后立即从列表移除；撤销 / 恢复后重新加载
async function hideProduct(product: Product): Promise<void> {
  if (!(await hide(product.site_id, product.id, () => void loadProducts()))) return
  products.value = products.value.filter((item) => rowKey(item) !== rowKey(product))
}

async function restoreProduct(product: Product): Promise<void> {
  if (await unhide(product.site_id, product.id, '已恢复')) void loadProducts()
}

function openWatch(product: Product, spec?: OrderSpecState): void {
  watchProduct.value = product
  watchInitialSpec.value = spec ?? null
  watchShow.value = true
}

function openOrder(product: Product): void {
  if (publicMode) return
  orderProduct.value = product
  orderShow.value = true
}

const rowKey = (row: Product): string => `${row.site_id}/${row.id}`

function renderName(row: Product) {
  const tags = [
    row.no_discount ? h(NTag, { size: 'tiny', type: 'warning', bordered: false }, () => '优惠不可用') : null,
    row.last_order ? h('span', { onClick: (event: MouseEvent) => event.stopPropagation() }, [h(LastOrderTag, { order: row.last_order, onUpdated: applyOrderUpdate })]) : null,
  ]
  return h('div', [h(ProductTitle, { name: row.name, url: row.url }), h(NSpace, { size: 4, style: 'margin-top: 2px' }, () => tags)])
}

function renderTaxonomy(row: Product) {
  const cat = productCategory(row).join(' › ')
  const pills = [
    row.region ? h(NTag, { size: 'tiny', bordered: false }, () => row.region) : null,
    row.line ? h(NTag, { size: 'tiny', type: 'info', bordered: false }, () => row.line) : null,
  ].filter(Boolean)
  return h('div', { style: 'display: flex; flex-direction: column; gap: 3px' }, [
    cat ? h(NText, { depth: 2, style: 'font-size: 12px' }, () => cat) : null,
    pills.length > 0 ? h(NSpace, { size: 4 }, () => pills) : null,
  ])
}

// 刷新图标按钮：按站点能力区分单商品刷新（仅本行转圈）与整站刷新（同站点共用加载态）
const renderRefresh = (product: Product) =>
  h(RefreshIconButton, {
    loading: isBusy(pollBusyKey(product)),
    title: pollTitle(product),
    onClick: () => void pollProduct(product),
  })

function renderPrices(row: Product) {
  const prices = row.prices ?? []
  if (prices.length === 0) return h(NText, { depth: 3 }, () => '-')
  return h(
    'div',
    { style: 'display: flex; flex-direction: column; gap: 2px' },
    prices.map((price) =>
      h('div', { key: price.cycle, style: 'display: flex; justify-content: space-between; gap: 12px' }, [
        h(NText, { depth: 3 }, () => h(CycleLabel, { cycle: price.cycle })),
        h(MoneyText, { money: price.amount, strong: true }),
      ]),
    ),
  )
}

function renderActions(row: Product) {
  if (publicMode) return h(UserFollowButton, { product: row, followed: followed.value.has(rowKey(row)), onChange: (on: boolean) => setFollowed(row, on) })
  return h(ProductActions, {
    product: row,
    onOpen: () => openOrder(row),
    onWatch: () => openWatch(row),
    onHide: () => void hideProduct(row),
    onRestore: () => void restoreProduct(row),
  })
}

// 整行可点击打开详情（标题外链、操作区自行阻止冒泡）
const rowProps = (row: Product) => (publicMode ? {} : { style: 'cursor: pointer', onClick: () => openOrder(row) })

const columns = computed<DataTableColumns<Product>>(() => [
  { title: '商品', key: 'name', minWidth: 210, render: renderName },
  { title: '站点', key: 'site_id', width: 110, render: (row) => siteNames.value[row.site_id] ?? row.site_id },
  { title: '分类 / 地区线路', key: 'taxonomy', minWidth: 165, render: renderTaxonomy },
  {
    title: '库存',
    key: 'stock',
    width: 165,
    render: (row) =>
      h('div', { style: 'display: flex; flex-direction: column; gap: 2px; align-items: flex-start' }, [
        h(StockBadge, { stock: row.stock }),
        h(StockHistoryLine, { history: row.stock_history, to: restocksLink(row.site_id, row.id) }),
      ]),
  },
  { title: '规格', key: 'specs', minWidth: 190, render: (row) => h(SpecLine, { specs: row.specs }) },
  { title: '价格', key: 'prices', width: 165, render: renderPrices },
  {
    title: '更新',
    key: 'fetched_at',
    width: 115,
    render: (row) => h('span', { style: 'display: inline-flex; align-items: center; gap: 2px' }, [h(TimeAgo, { value: row.fetched_at }), publicMode ? null : renderRefresh(row)]),
  },
  { title: '操作', key: 'actions', width: publicMode ? 110 : 205, fixed: isMobile.value ? undefined : 'right', render: renderActions },
])
</script>

<template>
  <div class="page">
    <page-header title="商品" :subtitle="loaded ? `显示 ${visibleProducts.length} / ${products.length} 个${publicMode ? (role === 'user' ? '，点「关注」补货时 Telegram 通知你' : '，登录后可关注商品收补货通知') : ''}` : undefined">
      <n-space :size="10" align="center">
        <span v-if="view === 'cards'" class="group-toggle">
          <n-text depth="3" style="font-size: 12px">按分类分组</n-text>
          <n-switch v-model:value="grouped" size="small" />
        </span>
        <n-radio-group v-model:value="view" size="small">
          <n-radio-button value="cards">卡片</n-radio-button>
          <n-radio-button value="table">表格</n-radio-button>
        </n-radio-group>
      </n-space>
    </page-header>

    <div :class="{ layout: !isMobile }">
      <aside :class="isMobile ? 'filters-mobile' : 'filters-side'">
        <FilterGroup v-model:value="siteFilter" title="站点" :options="siteOptions" />
        <FilterGroup v-if="!hiddenOnly" v-model:value="stockFilter" title="库存" :options="stockOptions" />
        <FilterGroup v-if="regionOptions.length > 0" v-model:value="regionFilter" title="地区" :options="regionOptions" />
        <FilterGroup v-if="lineOptions.length > 0" v-model:value="lineFilter" title="线路" :options="lineOptions" />
        <FilterGroup v-if="role === 'user'" v-model:value="followedToggle" title="我的" :options="followedOptions" :show-all="false" />
        <FilterGroup v-if="!publicMode" v-model:value="hiddenToggle" title="其他" :options="hiddenOptions" :show-all="false" />
        <n-button v-if="hasExtraFilter" size="tiny" quaternary @click="resetFilters">重置筛选</n-button>
        <div v-if="isMobile" class="mobile-controls">
          <n-input v-model:value="keyword" placeholder="搜索名称 / 地区 / 线路" clearable />
          <n-select v-model:value="sortBy" :options="sortSelectOptions" size="small" class="sort-select" />
        </div>
      </aside>

      <main class="content">
        <div v-if="!isMobile" class="toolbar">
          <n-input v-model:value="keyword" placeholder="搜索商品名称、地区、线路、分类" clearable class="keyword" />
          <n-button v-if="hasExtraFilter" size="small" quaternary @click="resetFilters">清空筛选</n-button>
          <n-button
            v-if="singleSite"
            size="small"
            :type="followedSites.has(singleSite) ? 'warning' : 'primary'"
            :secondary="!followedSites.has(singleSite)"
            :tertiary="followedSites.has(singleSite)"
            :loading="siteFollowBusy"
            @click="toggleSiteFollow"
          >
            {{ followedSites.has(singleSite) ? '已关注整个站点' : '关注整个站点' }}
          </n-button>
          <span class="toolbar-right">
            <n-text depth="3" style="font-size: 12px; white-space: nowrap">排序</n-text>
            <n-select v-model:value="sortBy" :options="sortSelectOptions" size="small" class="sort-select" />
          </span>
        </div>

        <div v-if="focusId" class="focus-bar">
          <n-text depth="2">正在查看单个商品</n-text>
          <n-button size="small" secondary @click="clearFocus">显示{{ siteFilter.length === 1 ? ` ${siteNames[siteFilter[0]] ?? siteFilter[0]} ` : '' }}全部商品</n-button>
        </div>

        <CategoryBar
          v-if="!focusId && categoryTree.length > 0"
          v-model:value="categoryFilter"
          :tree="categoryTree"
          :total-count="categoryTotalCount"
          :in-stock-count="categoryInStockCount"
        />

        <n-spin :show="loading">
          <n-empty v-if="loaded && visibleProducts.length === 0 && focusId" class="empty" description="这个商品已下架、被屏蔽，或所在站点已停用">
            <template #extra>
              <n-button size="small" secondary @click="clearFocus">查看同站点其它商品</n-button>
            </template>
          </n-empty>
          <n-empty v-else-if="loaded && visibleProducts.length === 0" class="empty" :description="hasFilter ? '没有符合条件的商品' : '暂无商品'">
            <template v-if="hasFilter" #extra>
              <n-button size="small" secondary @click="resetFilters">查看全部商品</n-button>
            </template>
            <template v-else-if="!publicMode" #extra>
              <n-text depth="3">商品会在站点首次轮询后出现，</n-text>
              <router-link to="/sites">去站点页添加或立即轮询</router-link>
            </template>
          </n-empty>

          <!-- 按分类可折叠分组视图 -->
          <div v-else-if="showGrouped" class="sections">
            <section v-for="sec in groupedSections" :key="sec.key" class="section">
              <button type="button" class="section-header" @click="toggleSection(sec.key)">
                <span class="section-left">
                  <span class="chevron" :class="{ folded: collapsed[sec.key] }">▾</span>
                  <n-tag v-if="siteFilter.length !== 1" size="tiny" :bordered="false">{{ sec.siteName }}</n-tag>
                  <span class="section-title">{{ sec.title }}</span>
                </span>
                <span class="section-counts">
                  <n-tag v-if="sec.inStock > 0" size="tiny" type="success" :bordered="false">有货 {{ sec.inStock }} / {{ sec.total }}</n-tag>
                  <n-text v-else depth="3" style="font-size: 12px">{{ sec.total }} 个</n-text>
                </span>
              </button>
              <div v-show="!collapsed[sec.key]" class="grid-cards">
                <n-card
                  v-for="product in sec.items"
                  :key="rowKey(product)"
                  size="small"
                  :hoverable="!publicMode"
                  class="product-card"
                  @click="openOrder(product)"
                >
                  <template #header>
                    <ProductTitle :name="product.name" :url="product.url" />
                  </template>
                  <template #header-extra>
                    <stock-badge :stock="product.stock" />
                  </template>
                  <n-space vertical :size="8">
                    <n-space :size="6" align="center" wrap>
                      <n-tag v-if="product.region" size="tiny" :bordered="false">{{ product.region }}</n-tag>
                      <n-tag v-if="product.line" size="tiny" type="info" :bordered="false">{{ product.line }}</n-tag>
                      <n-tag v-if="product.no_discount" size="tiny" type="warning" :bordered="false">优惠不可用</n-tag>
                    </n-space>
                    <spec-line :specs="product.specs" />
                    <StockHistoryLine :history="product.stock_history" :to="restocksLink(product.site_id, product.id)" />
                    <div class="price-list">
                      <div v-for="price in product.prices ?? []" :key="price.cycle" class="price-row">
                        <n-text depth="3"><cycle-label :cycle="price.cycle" /></n-text>
                        <money-text :money="price.amount" strong />
                      </div>
                      <n-text v-if="!(product.prices?.length)" depth="3">暂无价格</n-text>
                    </div>
                  </n-space>
                  <div v-if="product.last_order" class="last-order" @click.stop>
                    <LastOrderTag :order="product.last_order" @updated="applyOrderUpdate" />
                  </div>
                  <template #footer>
                    <div class="card-footer">
                      <span class="updated" @click.stop>
                        <n-text depth="3">更新于 <time-ago :value="product.fetched_at" /></n-text>
                        <RefreshIconButton v-if="!publicMode" :loading="isBusy(pollBusyKey(product))" :title="pollTitle(product)" @click="pollProduct(product)" />
                      </span>
                      <UserFollowButton v-if="publicMode" :product="product" :followed="followed.has(rowKey(product))" @change="(on: boolean) => setFollowed(product, on)" />
                      <ProductActions
                        v-else
                        :product="product"
                        @open="openOrder(product)"
                        @watch="openWatch(product)"
                        @hide="hideProduct(product)"
                        @restore="restoreProduct(product)"
                      />
                    </div>
                  </template>
                </n-card>
              </div>
            </section>
          </div>

          <!-- 平铺卡片视图 -->
          <div v-else-if="view === 'cards'" class="grid-cards">
            <n-card
              v-for="product in renderedProducts"
              :key="rowKey(product)"
              size="small"
              :hoverable="!publicMode"
              class="product-card"
              @click="openOrder(product)"
            >
              <template #header>
                <ProductTitle :name="product.name" :url="product.url" />
              </template>
              <template #header-extra>
                <stock-badge :stock="product.stock" />
              </template>
              <n-space vertical :size="8">
                <n-space :size="6" align="center" wrap>
                  <n-text depth="3" style="font-size: 12px">{{ siteNames[product.site_id] ?? product.site_id }}</n-text>
                  <n-tag v-if="product.region" size="tiny" :bordered="false">{{ product.region }}</n-tag>
                  <n-tag v-if="product.line" size="tiny" type="info" :bordered="false">{{ product.line }}</n-tag>
                  <n-tag v-if="product.no_discount" size="tiny" type="warning" :bordered="false">优惠不可用</n-tag>
                </n-space>
                <spec-line :specs="product.specs" />
                <StockHistoryLine :history="product.stock_history" :to="restocksLink(product.site_id, product.id)" />
                <div class="price-list">
                  <div v-for="price in product.prices ?? []" :key="price.cycle" class="price-row">
                    <n-text depth="3"><cycle-label :cycle="price.cycle" /></n-text>
                    <money-text :money="price.amount" strong />
                  </div>
                  <n-text v-if="!(product.prices?.length)" depth="3">暂无价格</n-text>
                </div>
              </n-space>
              <div v-if="product.last_order" class="last-order" @click.stop>
                <LastOrderTag :order="product.last_order" @updated="applyOrderUpdate" />
              </div>
              <template #footer>
                <div class="card-footer">
                  <span class="updated" @click.stop>
                    <n-text depth="3">更新于 <time-ago :value="product.fetched_at" /></n-text>
                    <RefreshIconButton v-if="!publicMode" :loading="isBusy(pollBusyKey(product))" :title="pollTitle(product)" @click="pollProduct(product)" />
                  </span>
                  <UserFollowButton v-if="publicMode" :product="product" :followed="followed.has(rowKey(product))" @change="(on: boolean) => setFollowed(product, on)" />
                  <ProductActions
                    v-else
                    :product="product"
                    @open="openOrder(product)"
                    @watch="openWatch(product)"
                    @hide="hideProduct(product)"
                    @restore="restoreProduct(product)"
                  />
                </div>
              </template>
            </n-card>
          </div>

          <n-data-table
            v-else
            :columns="columns"
            :data="visibleProducts"
            :row-key="rowKey"
            :row-props="rowProps"
            :scroll-x="1140"
            :pagination="tablePagination"
            size="small"
            :bordered="false"
          />
          <div v-if="view === 'cards' && hasMore" ref="sentinel" class="more">
            <n-text depth="3">已显示 {{ renderLimit }} / {{ visibleProducts.length }}，继续滚动加载…</n-text>
          </div>
        </n-spin>
      </main>
    </div>

    <watch-form-drawer v-if="!publicMode" v-model:show="watchShow" :product="watchProduct" :initial-spec="watchInitialSpec" @saved="loadProducts" />
    <ProductOrderDrawer
      v-if="!publicMode"
      v-model:show="orderShow"
      :product="orderProduct"
      :refreshing="Boolean(orderProduct && isBusy(pollBusyKey(orderProduct)))"
      :refresh-title="orderProduct ? pollTitle(orderProduct) : undefined"
      @ordered="loadProducts"
      @watch="openWatch"
      @watched="loadProducts"
      @hide="hideProduct"
      @refresh="pollProduct"
    />
  </div>
</template>

<style scoped>
.layout {
  display: grid;
  grid-template-columns: 210px minmax(0, 1fr);
  gap: 16px;
  align-items: start;
}
.filters-side {
  position: sticky;
  top: 12px;
  display: flex;
  flex-direction: column;
  gap: 16px;
  max-height: calc(100vh - 100px);
  overflow-y: auto;
  padding-right: 4px;
}
.filters-mobile {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-bottom: 12px;
}
.focus-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  margin-bottom: 12px;
}
.toolbar {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 12px;
}
.toolbar-right {
  margin-left: auto;
  display: inline-flex;
  align-items: center;
  gap: 6px;
}
.mobile-controls {
  display: flex;
  gap: 8px;
  align-items: center;
}
.more {
  display: flex;
  justify-content: center;
  padding: 16px 0 24px;
  font-size: 12px;
}
.sort-select {
  width: 168px;
  flex-shrink: 0;
}
.keyword {
  max-width: 340px;
}
.group-toggle {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}
.sections {
  display: flex;
  flex-direction: column;
  gap: 18px;
}
.section {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.section-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  width: 100%;
  padding: 6px 10px;
  border: none;
  border-radius: 6px;
  background: var(--n-color-embedded, rgba(128, 128, 128, 0.06));
  color: inherit;
  cursor: pointer;
  text-align: left;
  transition: background-color 0.15s ease;
}
.section-header:hover {
  background: var(--n-color-hover, rgba(128, 128, 128, 0.11));
}
.section-left {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}
.chevron {
  display: inline-block;
  font-size: 12px;
  opacity: 0.7;
  transition: transform 0.15s ease;
}
.chevron.folded {
  transform: rotate(-90deg);
}
.section-title {
  font-weight: 600;
  font-size: 13px;
}
.section-counts {
  display: inline-flex;
  align-items: center;
  flex-shrink: 0;
}
.empty {
  padding: 48px 0;
}
.product-card :deep(.n-card-header__main) {
  min-width: 0;
  word-break: break-word;
}
.product-card {
  cursor: pointer;
}
.product-card :deep(.n-card__footer) {
  cursor: default;
}
.last-order {
  margin-top: 8px;
}
.price-list {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.price-row {
  display: flex;
  justify-content: space-between;
  gap: 12px;
}
.card-footer {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
.updated {
  display: inline-flex;
  align-items: center;
  gap: 2px;
  font-size: 12px;
  cursor: default;
}
</style>
