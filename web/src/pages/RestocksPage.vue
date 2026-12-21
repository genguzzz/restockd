<script setup lang="ts">
// 补货统计：按站点 / 关键词 / 时间范围查看历史补货，KPI、补货时段（小时 + 星期×小时热力图）、趋势、
// 在售时长分布、在售时间轴、商品排行与补货记录；点商品看单品详情。筛选条件同步到地址栏，便于分享与回退。
import { computed, h, onBeforeUnmount, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import {
  NAlert,
  NButton,
  NCard,
  NDrawer,
  NDrawerContent,
  NEmpty,
  NIcon,
  NInput,
  NPagination,
  NRadioButton,
  NRadioGroup,
  NSelect,
  NSpin,
  NSwitch,
  NTabPane,
  NTabs,
  NTag,
  NText,
  NTooltip,
  useThemeVars,
  type SelectOption,
} from 'naive-ui'
import { InformationCircleOutline, OpenOutline, RefreshOutline, SearchOutline } from '@vicons/ionicons5'
import { publicApi, stockApi } from '@/api'
import { authed } from '@/composables/useAuth'
import type { StockProductInfo, StockWindow } from '@/api/types'
import { useAction } from '@/composables/useAsync'
import { useIsMobile } from '@/composables/useIsMobile'
import { onLive } from '@/composables/useLive'
import { useSites } from '@/composables/useSites'
import { formatDateTime, timeAgo } from '@/utils/format'
import { ordersLink, productLink, watchesLink } from '@/utils/links'
import { metaOf, stockMeta } from '@/utils/labels'
import { durationText, formatSpan } from '@/utils/stockHistory'
import {
  computeRestockStats,
  DAY,
  DURATION_BUCKETS,
  hourRange,
  matchesKeyword,
  productCounts,
  productKey,
  WEEKDAYS,
  windowKey,
  type ProductStats,
  type RestockStats,
} from '@/utils/restockStats'
import BarChart from '@/components/charts/BarChart.vue'
import HeatmapGrid from '@/components/charts/HeatmapGrid.vue'
import TimelineChart, { type TimelineRow } from '@/components/charts/TimelineChart.vue'
import PageHeader from '@/components/PageHeader.vue'
import { parts, weekdayOf } from '@/utils/tz'

const RANGES = [
  { key: '24h', label: '24 小时', ms: DAY },
  { key: '7d', label: '7 天', ms: 7 * DAY },
  { key: '30d', label: '30 天', ms: 30 * DAY },
  { key: '90d', label: '90 天', ms: 90 * DAY },
  { key: '1y', label: '1 年', ms: 365 * DAY },
] as const
type RangeKey = (typeof RANGES)[number]['key']
const RECORDS_PAGE_SIZE = 20
const TIMELINE_ROWS = 12

const route = useRoute()
const router = useRouter()
const act = useAction()
const vars = useThemeVars()
const isMobile = useIsMobile()
// 访客走公开接口（站点名随结果返回）；useSites 要登录，访客不调
const visitor = computed(() => authed.value !== true)
const publicSiteNames = ref<Record<string, string>>({})
const privateSiteNames = authed.value === true ? useSites().siteNames : null
const siteNames = computed<Record<string, string>>(() => (visitor.value || !privateSiteNames ? publicSiteNames.value : privateSiteNames.value))

// ---- 筛选（与地址栏同步） ----
const queryText = (key: string) => (typeof route.query[key] === 'string' ? (route.query[key] as string) : '')
const range = ref<RangeKey>((RANGES.find((item) => item.key === queryText('range'))?.key ?? '30d') as RangeKey)
const siteIds = ref<string[]>(queryText('site').split(',').filter(Boolean))
const productKeys = ref<string[]>(queryText('products').split(',').filter(Boolean))
const keyword = ref(queryText('q'))
const includeBaseline = ref(queryText('baseline') === '1')
const selectedKey = ref(queryText('product'))
// 子页：概览 / 商品排行 / 补货记录（?tab=，默认概览）
type SubTab = 'overview' | 'ranking' | 'records'
const SUB_TABS: SubTab[] = ['overview', 'ranking', 'records']
const tab = ref<SubTab>((SUB_TABS as string[]).includes(queryText('tab')) ? (queryText('tab') as SubTab) : 'overview')

watch([range, siteIds, productKeys, keyword, includeBaseline, selectedKey, tab], () => {
  const query: Record<string, string> = {}
  if (tab.value !== 'overview') query.tab = tab.value
  if (range.value !== '30d') query.range = range.value
  if (siteIds.value.length) query.site = siteIds.value.join(',')
  if (productKeys.value.length) query.products = productKeys.value.join(',')
  if (keyword.value.trim()) query.q = keyword.value.trim()
  if (includeBaseline.value) query.baseline = '1'
  if (selectedKey.value) query.product = selectedKey.value
  void router.replace({ query })
})

// ---- 数据 ----
const windows = ref<StockWindow[]>([])
const infos = ref(new Map<string, StockProductInfo>())
const truncated = ref(false)
const loading = ref(false)
const loadedAt = ref(Date.now())
const until = ref(Date.now())
const rangeMs = computed(() => RANGES.find((item) => item.key === range.value)!.ms)
const since = computed(() => until.value - rangeMs.value)

let seq = 0
async function load(): Promise<void> {
  const current = ++seq
  const now = Date.now()
  loading.value = true
  const result = visitor.value
    ? await act(async () => {
        const data = await publicApi.windows(range.value)
        publicSiteNames.value = Object.fromEntries(data.sites.map((site) => [site.id, site.name]))
        return data
      })
    : await act(() => stockApi.windows({ since: now - rangeMs.value }))
  if (current !== seq) return
  loading.value = false
  if (!result) return
  until.value = now
  loadedAt.value = now
  windows.value = result.windows
  truncated.value = result.truncated
  infos.value = new Map(result.products.map((product) => [productKey(product.site_id, product.id), product]))
}
// 站点 / 商品 / 关键词都在前端筛选：一次拿全部站点，下拉里才能显示各自的补货次数
watch([range, visitor], () => void load(), { immediate: true })

// 有补货 / 售罄事件时静默刷新（合并 3 秒内的多条）
let reloadTimer: ReturnType<typeof setTimeout> | null = null
onLive('event', (event) => {
  if (event.type !== 'restock' && event.type !== 'sold_out') return
  if (reloadTimer) clearTimeout(reloadTimer)
  reloadTimer = setTimeout(() => {
    reloadTimer = null
    void load()
  }, 3000)
})
// 在售中的段时长随时间增长：每分钟刷新一次「现在」
const now = ref(Date.now())
const clock = setInterval(() => {
  now.value = Date.now()
  if (visitor.value) void load() // 访客没有实时推送：每分钟拉一次（服务端缓存 30 秒）
}, 60_000)
onBeforeUnmount(() => {
  clearInterval(clock)
  if (reloadTimer) clearTimeout(reloadTimer)
})

// 「站点/商品」键 → 站内商品落地页 / 关注规则 / 订单
const splitKey = (key: string): [string, string] => [key.slice(0, key.indexOf('/')), key.slice(key.indexOf('/') + 1)]
const productRoute = (key: string) => productLink(...splitKey(key))
const productName = (key: string) => infos.value.get(key)?.name || key.slice(key.indexOf('/') + 1)
const siteName = (siteId: string) => siteNames.value[siteId] ?? siteId

// ---- 站点 / 商品 / 关键词筛选 ----
const statsUntil = computed(() => Math.max(until.value, now.value))
const counts = computed(() => productCounts(windows.value, since.value, statsUntil.value))
const haystackOf = (key: string) => {
  const info = infos.value.get(key)
  const siteId = key.slice(0, key.indexOf('/'))
  return [key.slice(key.indexOf('/') + 1), siteName(siteId), siteId, info?.name, info?.group, info?.region, info?.line, ...(info?.category ?? [])].join(' ')
}
const siteSet = computed(() => new Set(siteIds.value))
const productSet = computed(() => new Set(productKeys.value))
// 有记录的全部商品（不受关键词影响），按站点筛选
const candidateKeys = computed(() => [...counts.value.keys()].filter((key) => siteSet.value.size === 0 || siteSet.value.has(key.slice(0, key.indexOf('/')))))
const matchedKeys = computed(() => {
  const keys = productSet.value.size ? candidateKeys.value.filter((key) => productSet.value.has(key)) : candidateKeys.value
  return new Set(keys.filter((key) => matchesKeyword(haystackOf(key), keyword.value)))
})
const filteredWindows = computed(() => windows.value.filter((window) => matchedKeys.value.has(windowKey(window))))
// 换站点时去掉不属于所选站点的商品，避免留下看不到效果的筛选
watch(siteIds, (ids) => {
  if (ids.length === 0) return
  const allowed = new Set(ids)
  const kept = productKeys.value.filter((key) => allowed.has(key.slice(0, key.indexOf('/'))))
  if (kept.length !== productKeys.value.length) productKeys.value = kept
})
const filtering = computed(() => siteIds.value.length > 0 || productKeys.value.length > 0 || keyword.value.trim() !== '')
const clearFilters = () => {
  siteIds.value = []
  productKeys.value = []
  keyword.value = ''
}

// 站点下拉：带补货次数，有记录的在前
const siteOptions = computed<SelectOption[]>(() => {
  const totals = new Map<string, { restocks: number; total: number }>()
  for (const [key, entry] of counts.value) {
    const siteId = key.slice(0, key.indexOf('/'))
    const sum = totals.get(siteId) ?? { restocks: 0, total: 0 }
    sum.restocks += entry.restocks
    sum.total += entry.total
    totals.set(siteId, sum)
  }
  const ids = new Set([...Object.keys(siteNames.value), ...totals.keys()])
  return [...ids]
    .map((id) => ({ id, ...(totals.get(id) ?? { restocks: 0, total: 0 }) }))
    .sort((a, b) => b.restocks - a.restocks || b.total - a.total || siteName(a.id).localeCompare(siteName(b.id)))
    .map((item) => ({ value: item.id, label: siteName(item.id), restocks: item.restocks, total: item.total, disabled: item.total === 0 }))
})
// 商品下拉：按站点分组，组内按补货次数排序；搜索同样支持多个词
const productOptions = computed<SelectOption[]>(() => {
  const groups = new Map<string, SelectOption[]>()
  for (const key of candidateKeys.value) {
    const siteId = key.slice(0, key.indexOf('/'))
    const entry = counts.value.get(key)!
    const info = infos.value.get(key)
    const list = groups.get(siteId) ?? []
    list.push({ value: key, label: productName(key), restocks: entry.restocks, total: entry.total, sub: [info?.region, info?.line].filter(Boolean).join(' · ') })
    groups.set(siteId, list)
  }
  return [...groups.entries()]
    .sort((a, b) => siteName(a[0]).localeCompare(siteName(b[0])))
    .map(([siteId, children]) => ({
      type: 'group',
      key: siteId,
      label: siteName(siteId),
      children: children.sort((a, b) => Number(b.restocks) - Number(a.restocks) || String(a.label).localeCompare(String(b.label))),
    }))
})
const productFilter = (pattern: string, option: SelectOption) =>
  option.type === 'group' ? false : matchesKeyword(haystackOf(String(option.value)), pattern)
const countText = (option: SelectOption) => {
  const restocks = Number(option.restocks ?? 0)
  const total = Number(option.total ?? 0)
  if (restocks > 0) return `${restocks} 次`
  return total > 0 ? '仅初始在售' : '无记录'
}
const renderCountLabel = (option: SelectOption) =>
  option.type === 'group'
    ? String(option.label)
    : h('div', { class: 'opt' }, [
    h('div', { class: 'opt-main' }, [
      h('span', { class: 'opt-name' }, String(option.label)),
      option.sub ? h('span', { class: 'opt-sub' }, String(option.sub)) : null,
    ]),
    h('span', { class: ['opt-count', Number(option.restocks ?? 0) > 0 ? 'has' : ''] }, countText(option)),
  ])
const renderTag = ({ option, handleClose }: { option: SelectOption; handleClose: () => void }) =>
  h(
    NTag,
    { size: 'small', closable: true, title: String(option.label), style: 'max-width: 170px', onClose: (event: MouseEvent) => { event.stopPropagation(); handleClose() } },
    { default: () => h('span', { class: 'tag-text' }, String(option.label)) },
  )

const stats = computed<RestockStats>(() =>
  computeRestockStats(filteredWindows.value, { since: since.value, until: statsUntil.value, now: now.value, includeBaseline: includeBaseline.value, products: infos.value }),
)

// 有匹配商品但范围内全是「开始监控时已在售」的记录：默认不计入，给出说明与一键切换
const baselineOnly = computed(() => !includeBaseline.value && stats.value.total === 0 && filteredWindows.value.some((window) => window.baseline))
const baselineCount = computed(() => filteredWindows.value.filter((window) => window.baseline).length)
const noMatch = computed(() => windows.value.length > 0 && matchedKeys.value.size === 0)

// ---- KPI ----
interface Kpi {
  key: string
  label: string
  value: string
  sub?: string
  hint?: string
}
const kpis = computed<Kpi[]>(() => {
  const value = stats.value
  const empty = value.total === 0
  return [
    { key: 'total', label: '补货次数', value: String(value.total), sub: empty ? '' : `日均 ${(value.total / (rangeMs.value / DAY)).toFixed(1)} 次` },
    { key: 'products', label: '补过货的商品', value: String(value.productCount), sub: `现在在售 ${value.inStockNow}` },
    {
      key: 'duration',
      label: '在售时长（中位）',
      value: empty ? '-' : formatSpan(value.medianDurationMs),
      sub: empty ? '' : `平均 ${formatSpan(value.avgDurationMs)}`,
      hint: '补货后多久售罄；在售中的按到现在计算',
    },
    {
      key: 'interval',
      label: '补货间隔（中位）',
      value: value.medianIntervalMs ? formatSpan(value.medianIntervalMs) : '-',
      hint: '同一商品相邻两次补货之间的时间',
    },
    {
      key: 'peak',
      label: '高峰时段',
      value: hourRange(value.peakHour),
      sub: value.peakWeekday >= 0 ? `最多在${WEEKDAYS[value.peakWeekday]}` : '',
      hint: '补货开始时间最集中的小时（北京时间 UTC+8）',
    },
  ]
})

// ---- 图表数据 ----
const pad = (n: number) => String(n).padStart(2, '0')
const hourLabels = Array.from({ length: 24 }, (_, hour) => hourRange(hour))
const hourTick = (index: number) => (index % (isMobile.value ? 6 : 3) === 0 ? `${pad(index)}时` : '')
const trendValues = computed(() => stats.value.trend.buckets.map((bucket) => bucket.count))
const trendLabels = computed(() => stats.value.trend.buckets.map((bucket) => bucket.label))
const trendTick = (index: number) => {
  const buckets = stats.value.trend.buckets
  const every = Math.max(1, Math.ceil(buckets.length / (isMobile.value ? 4 : 8)))
  if (index % every !== 0) return ''
  const date = new Date(buckets[index].start)
  return stats.value.trend.step === 'hour' ? `${pad(parts(date).hour)}:00` : `${parts(date).month}/${parts(date).day}`
}
const trendTitle = computed(() => ({ hour: '按小时', day: '按天', week: '按周' })[stats.value.trend.step])
const durationTotal = computed(() => stats.value.durations.reduce((sum, value) => sum + value, 0))
const durationMax = computed(() => Math.max(1, ...stats.value.durations))

// ---- 时间轴：补货最多的商品各一行 ----
const timelineExpanded = ref(false)
const timelineRows = computed<TimelineRow[]>(() => {
  const byKey = new Map<string, StockWindow[]>()
  for (const window of stats.value.overlapping) {
    const key = windowKey(window)
    byKey.set(key, [...(byKey.get(key) ?? []), window])
  }
  const limit = timelineExpanded.value ? 40 : TIMELINE_ROWS
  return stats.value.products.slice(0, limit).map((product) => ({
    key: product.key,
    label: product.name,
    sub: `${siteName(product.siteId)} · ${product.count} 次`,
    windows: byKey.get(product.key) ?? [],
  }))
})

// ---- 排行与记录 ----
const rankSort = ref<'heat' | 'count' | 'recent' | 'fast'>('heat')
const rankExpanded = ref(false)
const ranking = computed(() => {
  const list = [...stats.value.products]
  if (rankSort.value === 'heat') list.sort((a, b) => b.heat - a.heat || b.count - a.count)
  if (rankSort.value === 'recent') list.sort((a, b) => b.lastRestockAt - a.lastRestockAt)
  // 抢得快：中位在售时长短的在前
  if (rankSort.value === 'fast') list.sort((a, b) => a.medianDurationMs - b.medianDurationMs || b.count - a.count)
  return list
})
const HEAT_HELP =
  '一放就被抢的程度（0–100）：每次补货按 1/(1+在售时长/3分钟) 打分（3 分钟卖完 0.5，30 分钟 0.09，在售中按到现在算），取平均再乘次数置信度 n/(n+2)。只算当前时间范围内的真实补货，不含初始在售。'
const heatColor = (heat: number) => (heat >= 50 ? vars.value.errorColor : heat >= 20 ? vars.value.warningColor : vars.value.textColor3)
const visibleRanking = computed(() => (rankExpanded.value ? ranking.value : ranking.value.slice(0, 15)))
const rankMax = computed(() => Math.max(1, ...stats.value.products.map((product) => product.count)))
const sparkMax = (product: ProductStats) => Math.max(1, ...product.hours)

const recordPage = ref(1)
watch(stats, () => {
  const pages = Math.max(1, Math.ceil(stats.value.restocks.length / RECORDS_PAGE_SIZE))
  if (recordPage.value > pages) recordPage.value = 1
})
const pagedRecords = computed(() => stats.value.restocks.slice((recordPage.value - 1) * RECORDS_PAGE_SIZE, recordPage.value * RECORDS_PAGE_SIZE))

// ---- 单品详情 ----
const drawerShow = computed({
  get: () => selectedKey.value !== '',
  set: (show: boolean) => {
    if (!show) selectedKey.value = ''
  },
})
const selectedInfo = computed(() => infos.value.get(selectedKey.value))
const selectedWindows = computed(() => windows.value.filter((window) => windowKey(window) === selectedKey.value))
const selectedStats = computed(() =>
  computeRestockStats(selectedWindows.value, { since: since.value, until: Math.max(until.value, now.value), now: now.value, includeBaseline: includeBaseline.value, products: infos.value }),
)
const selectedProduct = computed(() => selectedStats.value.products[0])
const selectedSiteId = computed(() => selectedKey.value.slice(0, selectedKey.value.indexOf('/')))
const selectedRow = computed<TimelineRow[]>(() => [{ key: selectedKey.value, label: productName(selectedKey.value), windows: selectedStats.value.overlapping }])
const selectedRecords = computed(() => [...selectedStats.value.overlapping].sort((a, b) => new Date(b.started_at).getTime() - new Date(a.started_at).getTime()))
const selectedNextHint = computed(() => {
  const product = selectedProduct.value
  if (!product || product.count < 3 || !product.medianIntervalMs || product.inStock) return ''
  const next = product.lastRestockAt + product.medianIntervalMs
  return next > now.value ? `按中位间隔推算，下次补货约在 ${formatDateTime(new Date(next).toISOString()).slice(5, 16)} 前后` : '已超过中位补货间隔，随时可能补货'
})
const openProduct = (key: string) => {
  selectedKey.value = key
}

const statusTag = (key: string) => {
  const info = infos.value.get(key)
  return info ? metaOf(stockMeta, info.status) : { label: '已下架', type: 'default' as const }
}
const iso = (ms: number) => new Date(ms).toISOString()
const short = (value?: string) => formatDateTime(value).slice(5, 16)
</script>

<template>
  <div class="page restocks">
    <page-header title="补货统计" subtitle="商品从无货变为可下单记为一次补货，按轮询观测，误差约一个轮询间隔">
      <n-button :loading="loading" @click="load">
        <template #icon><n-icon :component="RefreshOutline" /></template>
        刷新
      </n-button>
    </page-header>

    <n-card size="small" class="filters" :bordered="false" :style="{ background: vars.actionColor }">
      <div class="filter-row">
        <div class="range-scroll">
          <n-radio-group v-model:value="range" size="small">
            <n-radio-button v-for="item in RANGES" :key="item.key" :value="item.key">{{ item.label }}</n-radio-button>
          </n-radio-group>
        </div>
        <n-select
          v-model:value="siteIds"
          class="site-select"
          size="small"
          multiple
          clearable
          filterable
          max-tag-count="responsive"
          placeholder="全部站点"
          :options="siteOptions"
          :render-label="renderCountLabel"
          :render-tag="renderTag"
        />
        <n-select
          v-model:value="productKeys"
          class="product-select"
          size="small"
          multiple
          clearable
          filterable
          max-tag-count="responsive"
          placeholder="全部商品（可搜索多选）"
          :options="productOptions"
          :filter="productFilter"
          :render-label="renderCountLabel"
          :render-tag="renderTag"
          :consistent-menu-width="false"
          :menu-props="{ class: 'restock-product-menu' }"
        />
        <n-input v-model:value="keyword" class="keyword" size="small" clearable placeholder="关键词，空格分隔，如 洛杉矶 att">
          <template #prefix><n-icon :component="SearchOutline" /></template>
        </n-input>
        <label class="baseline">
          <n-switch v-model:value="includeBaseline" size="small" />
          <span>含初始在售</span>
          <n-tooltip>
            <template #trigger><n-icon :component="InformationCircleOutline" :style="{ color: vars.textColor3 }" /></template>
            开始监控时商品已经有货，真实补货时间未知；默认不计入补货次数
          </n-tooltip>
        </label>
        <n-button v-if="filtering" text size="small" type="primary" @click="clearFilters">清除筛选</n-button>
      </div>
      <n-text v-if="filtering && windows.length" depth="3" class="match-note">
        匹配 {{ matchedKeys.size }} 个商品<template v-if="matchedKeys.size"> · 范围内补货 {{ stats.total }} 次</template>
      </n-text>
    </n-card>

    <n-alert v-if="baselineOnly" type="info" :bordered="false" class="block">
      匹配的商品在这段时间里只有 {{ baselineCount }} 条「开始监控时就已在售」的记录，还没观测到从无货到有货的补货，默认不计入统计。
      <n-button text type="primary" @click="includeBaseline = true">显示初始在售</n-button>
    </n-alert>
    <n-alert v-if="truncated" type="warning" :bordered="false" class="block">记录过多，只统计了最新的 20000 段在售期，可缩小时间范围或按站点筛选。</n-alert>

    <n-spin :show="loading && windows.length === 0">
      <div class="kpis">
        <div v-for="kpi in kpis" :key="kpi.key" class="kpi" :style="{ background: vars.cardColor, borderColor: vars.dividerColor }">
          <div class="kpi-label" :style="{ color: vars.textColor3 }">
            {{ kpi.label }}
            <n-tooltip v-if="kpi.hint">
              <template #trigger><n-icon :component="InformationCircleOutline" /></template>
              {{ kpi.hint }}
            </n-tooltip>
          </div>
          <div class="kpi-value">{{ kpi.value }}</div>
          <div class="kpi-sub" :style="{ color: vars.textColor3 }">{{ kpi.sub || '&nbsp;' }}</div>
        </div>
      </div>

      <n-card v-if="!loading && stats.total === 0 && stats.overlapping.length === 0" class="block">
        <n-empty v-if="noMatch" :description="keyword.trim() ? `没有匹配「${keyword.trim()}」的补货记录` : '没有符合筛选条件的补货记录'">
          <template #extra>
            <div class="empty-extra">
              <n-text depth="3">这里只统计出现过有货的商品；一直缺货的商品不会有记录。可以在「商品」下拉里看所选站点有哪些商品有记录。</n-text>
              <n-button size="small" @click="clearFilters">清除筛选</n-button>
            </div>
          </template>
        </n-empty>
        <n-empty v-else description="这段时间没有补货记录">
          <template #extra>
            <n-text depth="3">换个时间范围或站点试试；新加的站点需要观测到「无货 → 有货」才会有记录。</n-text>
          </template>
        </n-empty>
      </n-card>

      <template v-else>
        <!-- 内容分三个子页：概览（时段 / 趋势 / 在售时长 / 时间轴）、商品排行、补货记录；只渲染当前页 -->
        <n-tabs v-model:value="tab" type="segment" size="small" animated class="sub-tabs" :style="{ background: vars.bodyColor }" display-directive="if">
          <n-tab-pane name="overview" tab="概览">
            <n-card size="small" class="block" title="补货时段">
              <template #header-extra>
                <n-text depth="3" class="extra">共 {{ stats.total }} 次<template v-if="stats.peakHour >= 0"> · 高峰 {{ hourRange(stats.peakHour) }}</template></n-text>
              </template>
              <div class="section-label" :style="{ color: vars.textColor3 }">按小时</div>
              <bar-chart :values="stats.hours" :labels="hourLabels" :tick="hourTick" :height="isMobile ? 110 : 140" />
              <div class="section-label spaced" :style="{ color: vars.textColor3 }">星期 × 小时</div>
              <heatmap-grid :data="stats.heatmap" :weekdays="stats.weekdays" />
            </n-card>

            <div class="two-col">
              <n-card size="small" title="补货趋势">
                <template #header-extra><n-text depth="3" class="extra">{{ trendTitle }}</n-text></template>
                <bar-chart :values="trendValues" :labels="trendLabels" :tick="trendTick" :height="isMobile ? 110 : 150" />
              </n-card>
              <n-card size="small" title="在售时长">
                <template #header-extra><n-text depth="3" class="extra">补货后多久售罄</n-text></template>
                <div class="dist">
                  <div v-for="(bucket, index) in DURATION_BUCKETS" :key="bucket.label" class="dist-row">
                    <span class="dist-label">{{ bucket.label }}</span>
                    <span class="dist-track" :style="{ background: vars.actionColor }">
                      <i :style="{ width: `${(stats.durations[index] / durationMax) * 100}%`, background: vars.primaryColor }" />
                    </span>
                    <span class="dist-value">
                      {{ stats.durations[index] }}
                      <n-text depth="3">{{ durationTotal ? `${Math.round((stats.durations[index] / durationTotal) * 100)}%` : '' }}</n-text>
                    </span>
                  </div>
                </div>
              </n-card>
            </div>

            <n-card v-if="timelineRows.length" size="small" class="block" title="在售时间轴">
              <template #header-extra>
                <n-text depth="3" class="extra">补货最多的 {{ timelineRows.length }} 个商品 · 灰色为初始在售</n-text>
              </template>
              <timeline-chart :rows="timelineRows" :since="since" :until="Math.max(until, now)" :now="now" @select="openProduct" />
              <n-button v-if="stats.products.length > TIMELINE_ROWS" text size="small" class="more" @click="timelineExpanded = !timelineExpanded">
                {{ timelineExpanded ? '收起' : `展开更多（共 ${stats.products.length} 个）` }}
              </n-button>
            </n-card>

          </n-tab-pane>
          <n-tab-pane name="ranking" :tab="`商品排行 ${ranking.length}`">
            <n-card size="small" class="block" title="商品排行">
              <template #header-extra>
                <n-radio-group v-model:value="rankSort" size="small">
                  <n-radio-button value="heat">热度</n-radio-button>
                  <n-radio-button value="count">次数</n-radio-button>
                  <n-radio-button value="recent">最近</n-radio-button>
                  <n-radio-button value="fast">抢得快</n-radio-button>
                </n-radio-group>
              </template>
              <n-empty v-if="ranking.length === 0" size="small" description="没有补货" />
              <div v-else class="rank">
                <div v-if="!isMobile" class="rank-row rank-head" :style="{ color: vars.textColor3, borderColor: vars.dividerColor }">
                  <span>商品</span><n-tooltip><template #trigger><span class="help">热度</span></template>{{ HEAT_HELP }}</n-tooltip><span>补货次数</span><span>中位间隔</span><span>中位在售</span><span>常见时段</span><span>上次补货</span>
                </div>
                <div
                  v-for="product in visibleRanking"
                  :key="product.key"
                  role="button"
                  tabindex="0"
                  class="rank-row"
                  :style="{ borderColor: vars.dividerColor }"
                  @click="openProduct(product.key)"
                  @keydown.enter="openProduct(product.key)"
                >
                  <span class="rank-name">
                    <span class="name-line">
                      <router-link :to="productRoute(product.key)" class="name-link" title="打开商品详情" @click.stop><b>{{ product.name }}</b></router-link>
                      <n-tag v-if="product.inStock" size="tiny" type="success" :bordered="false" round>在售</n-tag>
                    </span>
                    <n-text depth="3" class="meta">{{ siteName(product.siteId) }}<template v-if="product.info?.region"> · {{ product.info.region }}</template><template v-if="product.info?.line"> · {{ product.info.line }}</template></n-text>
                  </span>
                  <span class="cell-stat heat" :style="{ color: heatColor(product.heat) }"><small v-if="isMobile">热度 </small><b>{{ product.heat }}</b></span>
                  <span class="rank-count">
                    <i :style="{ width: `${(product.count / rankMax) * 100}%`, background: vars.primaryColor }" />
                    <em>{{ product.count }}<small v-if="isMobile"> 次</small></em>
                  </span>
                  <span v-if="isMobile" class="rank-break" />
                  <span class="cell-stat"><small v-if="isMobile">间隔 </small>{{ product.medianIntervalMs ? formatSpan(product.medianIntervalMs) : '-' }}</span>
                  <span class="cell-stat"><small v-if="isMobile">在售 </small>{{ formatSpan(product.medianDurationMs) }}</span>
                  <span class="spark-cell" :title="`高峰 ${hourRange(product.peakHour)}`">
                    <span class="spark">
                      <i
                        v-for="(value, hour) in product.hours"
                        :key="hour"
                        :style="{ height: value ? `${Math.max(12, (value / sparkMax(product)) * 100)}%` : '1px', background: value ? vars.primaryColor : vars.dividerColor }"
                      />
                    </span>
                    <small :style="{ color: vars.textColor3 }"><template v-if="isMobile">高峰 </template>{{ pad(product.peakHour) }} 时</small>
                  </span>
                  <span class="cell-stat" :title="formatDateTime(iso(product.lastRestockAt))">{{ timeAgo(iso(product.lastRestockAt), now) }}</span>
                </div>
                <n-button v-if="ranking.length > 15" text size="small" class="more" @click="rankExpanded = !rankExpanded">
                  {{ rankExpanded ? '收起' : `显示全部 ${ranking.length} 个` }}
                </n-button>
              </div>
            </n-card>

          </n-tab-pane>
          <n-tab-pane name="records" :tab="`补货记录 ${stats.restocks.length}`">
            <n-card size="small" class="block" title="补货记录">
              <template #header-extra><n-text depth="3" class="extra">{{ stats.restocks.length }} 条 · 最新在前</n-text></template>
              <n-empty v-if="stats.restocks.length === 0" size="small" description="没有补货" />
              <div v-else class="records">
                <div
                  v-for="window in pagedRecords"
                  :key="window.id"
                  role="button"
                  tabindex="0"
                  class="record"
                  :style="{ borderColor: vars.dividerColor }"
                  @click="openProduct(windowKey(window))"
                  @keydown.enter="openProduct(windowKey(window))"
                >
                  <span class="rec-time">
                    <b>{{ short(window.started_at) }}</b>
                    <n-text depth="3">{{ WEEKDAYS[weekdayOf(window.started_at)] }}</n-text>
                  </span>
                  <span class="rec-name">
                    <router-link :to="productRoute(windowKey(window))" class="ellipsis name-link" title="打开商品详情" @click.stop>{{ productName(windowKey(window)) }}</router-link>
                    <n-text depth="3" class="meta">{{ siteName(window.site_id) }}<template v-if="window.price"> · {{ window.price }}</template><template v-if="window.qty != null"> · {{ window.qty }} 台</template></n-text>
                  </span>
                  <span class="rec-duration">
                    <n-tag v-if="!window.ended_at" size="tiny" type="success" :bordered="false">在售中</n-tag>
                    <n-tag v-else-if="window.baseline" size="tiny" :bordered="false">初始</n-tag>
                    <span :title="window.ended_at ? `售罄于 ${formatDateTime(window.ended_at)}` : ''">{{ durationText(window, now) }}</span>
                  </span>
                </div>
                <n-pagination
                  v-if="stats.restocks.length > RECORDS_PAGE_SIZE"
                  v-model:page="recordPage"
                  class="pager"
                  :page-size="RECORDS_PAGE_SIZE"
                  :item-count="stats.restocks.length"
                  :simple="isMobile"
                  :page-slot="7"
                />
              </div>
            </n-card>
          </n-tab-pane>
        </n-tabs>
      </template>
    </n-spin>

    <n-drawer v-model:show="drawerShow" :width="isMobile ? '100%' : 620" placement="right">
      <n-drawer-content closable :native-scrollbar="false" body-content-style="padding: 16px 20px 32px">
        <template #header>
          <div class="drawer-title">
            <span class="drawer-name">
              <router-link :to="productRoute(selectedKey)" class="name-link" title="打开商品详情">{{ selectedInfo?.name || productName(selectedKey) }}</router-link>
              <a v-if="selectedInfo?.url" :href="selectedInfo.url" target="_blank" rel="noopener noreferrer" class="ext" title="打开商家下单页"><n-icon :component="OpenOutline" /></a>
            </span>
            <n-text depth="3" class="meta">
              {{ siteName(selectedSiteId) }}<template v-if="selectedInfo?.region"> · {{ selectedInfo.region }}</template><template v-if="selectedInfo?.line"> · {{ selectedInfo.line }}</template>
            </n-text>
          </div>
        </template>
        <div class="drawer-tags">
          <n-tag size="small" :type="statusTag(selectedKey).type" :bordered="false" round>{{ statusTag(selectedKey).label }}</n-tag>
          <n-tag v-if="selectedInfo?.price" size="small" :bordered="false" round>{{ selectedInfo.price }}</n-tag>
          <n-text depth="3" class="meta">近 {{ RANGES.find((item) => item.key === range)?.label }}</n-text>
        </div>
        <!-- 去这个商品的其它页面：商品详情（管理员可直接锁单 / 关注，访客可关注）、关注规则、订单 -->
        <div class="drawer-actions">
          <router-link :to="productRoute(selectedKey)" custom v-slot="{ navigate }">
            <n-button size="small" type="primary" @click="navigate">{{ visitor ? '商品详情 / 关注' : '商品详情 / 锁单' }}</n-button>
          </router-link>
          <template v-if="!visitor">
            <router-link :to="watchesLink(...splitKey(selectedKey))" custom v-slot="{ navigate }">
              <n-button size="small" secondary @click="navigate">关注规则</n-button>
            </router-link>
            <router-link :to="ordersLink({ site: splitKey(selectedKey)[0], product: splitKey(selectedKey)[1] })" custom v-slot="{ navigate }">
              <n-button size="small" secondary @click="navigate">订单记录</n-button>
            </router-link>
          </template>
        </div>
        <n-empty v-if="!selectedProduct && selectedRecords.length === 0" description="这段时间没有补货记录" class="block" />
        <template v-else>
          <div class="kpis compact">
            <div class="kpi" :style="{ background: vars.cardColor, borderColor: vars.dividerColor }">
              <div class="kpi-label" :style="{ color: vars.textColor3 }">补货次数</div>
              <div class="kpi-value">{{ selectedProduct?.count ?? 0 }}</div>
            </div>
            <div class="kpi" :style="{ background: vars.cardColor, borderColor: vars.dividerColor }">
              <div class="kpi-label" :style="{ color: vars.textColor3 }">中位间隔</div>
              <div class="kpi-value">{{ selectedProduct?.medianIntervalMs ? formatSpan(selectedProduct.medianIntervalMs) : '-' }}</div>
            </div>
            <div class="kpi" :style="{ background: vars.cardColor, borderColor: vars.dividerColor }">
              <div class="kpi-label" :style="{ color: vars.textColor3 }">中位在售</div>
              <div class="kpi-value">{{ selectedProduct ? formatSpan(selectedProduct.medianDurationMs) : '-' }}</div>
            </div>
            <div class="kpi" :style="{ background: vars.cardColor, borderColor: vars.dividerColor }">
              <div class="kpi-label" :style="{ color: vars.textColor3 }">高峰时段</div>
              <div class="kpi-value">{{ selectedProduct ? hourRange(selectedProduct.peakHour) : '-' }}</div>
            </div>
          </div>
          <n-alert v-if="selectedNextHint" type="info" :bordered="false" class="block" :show-icon="false">{{ selectedNextHint }}</n-alert>

          <div class="section-label spaced" :style="{ color: vars.textColor3 }">在售时间轴</div>
          <timeline-chart bare :rows="selectedRow" :since="since" :until="Math.max(until, now)" :now="now" />
          <template v-if="selectedStats.total > 0">
            <div class="section-label spaced" :style="{ color: vars.textColor3 }">按小时</div>
            <bar-chart :values="selectedStats.hours" :labels="hourLabels" :tick="hourTick" :height="100" />
            <div class="section-label spaced" :style="{ color: vars.textColor3 }">星期 × 小时</div>
            <heatmap-grid :data="selectedStats.heatmap" :weekdays="selectedStats.weekdays" />
          </template>

          <div class="section-label spaced" :style="{ color: vars.textColor3 }">全部记录（{{ selectedRecords.length }}）</div>
          <div class="records">
            <div v-for="window in selectedRecords" :key="window.id" class="record static" :style="{ borderColor: vars.dividerColor }">
              <span class="rec-time">
                <b>{{ short(window.started_at) }}</b>
                <n-text depth="3">{{ WEEKDAYS[weekdayOf(window.started_at)] }}</n-text>
              </span>
              <span class="rec-name">
                <span>{{ window.ended_at ? `售罄 ${short(window.ended_at)}` : '至今在售' }}</span>
                <n-text depth="3" class="meta">{{ window.price || '-' }}<template v-if="window.qty != null"> · {{ window.qty }} 台</template></n-text>
              </span>
              <span class="rec-duration">
                <n-tag v-if="!window.ended_at" size="tiny" type="success" :bordered="false">在售中</n-tag>
                <n-tag v-else-if="window.baseline" size="tiny" :bordered="false">初始</n-tag>
                <span>{{ durationText(window, now) }}</span>
              </span>
            </div>
          </div>
        </template>
      </n-drawer-content>
    </n-drawer>
  </div>
</template>

<style scoped>
/* 子页切换条吸顶：往下翻图表 / 列表时随时可切 */
.sub-tabs :deep(.n-tabs-nav) {
  position: sticky;
  top: 0;
  z-index: 5;
  padding: 6px 0 10px;
  background: inherit;
}
.sub-tabs {
  margin-top: 4px;
}
.block {
  margin-top: 14px;
}
.filters :deep(.n-card__content) {
  padding: 10px 12px !important;
}
.filter-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px 12px;
}
.site-select {
  width: 240px;
}
.product-select {
  flex: 1 1 260px;
  max-width: 420px;
}
.keyword {
  width: 260px;
}
.empty-extra {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
  max-width: 420px;
  text-align: center;
}
.match-note {
  display: block;
  margin-top: 6px;
  font-size: 12px;
}
.baseline {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  cursor: pointer;
}
.kpis {
  display: grid;
  grid-template-columns: repeat(5, minmax(0, 1fr));
  gap: 12px;
  margin-top: 14px;
}
.kpis.compact {
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 8px;
  margin-top: 12px;
}
.kpi {
  border: 1px solid;
  border-radius: 8px;
  padding: 12px 14px;
  min-width: 0;
}
.kpis.compact .kpi {
  padding: 8px 10px;
}
.kpi-label {
  display: flex;
  align-items: center;
  gap: 4px;
  font-size: 12px;
}
.kpi-value {
  margin-top: 4px;
  font-size: 22px;
  font-weight: 600;
  line-height: 1.25;
  font-variant-numeric: tabular-nums;
}
.kpis.compact .kpi-value {
  font-size: 16px;
}
.kpi-sub {
  margin-top: 2px;
  font-size: 12px;
}
.extra {
  font-size: 12px;
}
.section-label {
  font-size: 12px;
  margin-bottom: 6px;
}
.section-label.spaced {
  margin-top: 18px;
}
.two-col {
  display: grid;
  grid-template-columns: minmax(0, 1.4fr) minmax(0, 1fr);
  gap: 14px;
  margin-top: 14px;
}
.dist {
  display: flex;
  flex-direction: column;
  gap: 10px;
  padding-top: 4px;
}
.dist-row {
  display: grid;
  grid-template-columns: 104px minmax(0, 1fr) 64px;
  align-items: center;
  gap: 10px;
  font-size: 13px;
}
.dist-track {
  height: 12px;
  border-radius: 3px;
  overflow: hidden;
}
.dist-track i {
  display: block;
  height: 100%;
  border-radius: 0 3px 3px 0;
}
.dist-value {
  font-variant-numeric: tabular-nums;
  text-align: right;
  white-space: nowrap;
}
.dist-value :deep(.n-text) {
  font-size: 12px;
  margin-left: 2px;
}
.more {
  margin-top: 10px;
}
/* 排行：桌面为 6 列网格，移动端变为两行卡片 */
.rank {
  display: flex;
  flex-direction: column;
}
.rank-row {
  all: unset;
  box-sizing: border-box;
  display: grid;
  grid-template-columns: minmax(0, 2.4fr) 56px minmax(0, 1.2fr) 1fr 1fr 120px 0.9fr;
  align-items: center;
  gap: 12px;
  padding: 9px 4px;
  border-bottom: 1px solid;
  font-size: 13px;
  cursor: pointer;
  border-radius: 4px;
}
.rank-row:not(.rank-head):hover {
  background: rgba(128, 128, 128, 0.08);
}
.help {
  cursor: help;
  text-decoration: underline dotted;
}
.heat b {
  font-weight: 600;
}
.rank-head {
  font-size: 12px;
  cursor: default;
  padding-top: 0;
}
.rank-name {
  display: flex;
  flex-direction: column;
  min-width: 0;
}
.name-line {
  display: flex;
  align-items: center;
  gap: 6px;
  min-width: 0;
}
.name-line b {
  font-weight: 500;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.meta {
  font-size: 12px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.rank-count {
  display: flex;
  align-items: center;
  gap: 8px;
}
.rank-count i {
  display: block;
  height: 8px;
  min-width: 3px;
  max-width: 70%;
  border-radius: 0 3px 3px 0;
}
.rank-count em {
  font-style: normal;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}
.cell-stat {
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.spark-cell {
  display: flex;
  align-items: flex-end;
  gap: 6px;
}
.spark {
  display: flex;
  align-items: flex-end;
  gap: 1px;
  height: 20px;
  width: 80px;
}
.spark i {
  flex: 1;
  border-radius: 1px 1px 0 0;
}
.spark-cell small {
  font-size: 11px;
  white-space: nowrap;
}
.records {
  display: flex;
  flex-direction: column;
}
.record {
  all: unset;
  box-sizing: border-box;
  display: grid;
  grid-template-columns: 130px minmax(0, 1fr) auto;
  align-items: center;
  gap: 12px;
  padding: 8px 4px;
  border-bottom: 1px solid;
  font-size: 13px;
  cursor: pointer;
  border-radius: 4px;
}
.record.static {
  cursor: default;
}
.record:not(.static):hover {
  background: rgba(128, 128, 128, 0.08);
}
.rec-time {
  display: flex;
  gap: 6px;
  align-items: baseline;
  font-variant-numeric: tabular-nums;
}
.rec-time b {
  font-weight: 500;
}
.rec-time :deep(.n-text) {
  font-size: 12px;
}
.rec-name {
  display: flex;
  flex-direction: column;
  min-width: 0;
}
.ellipsis {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.rec-duration {
  display: flex;
  align-items: center;
  gap: 6px;
  white-space: nowrap;
}
.pager {
  margin-top: 12px;
  justify-content: flex-end;
}
.drawer-title {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}
.drawer-name {
  font-size: 16px;
  font-weight: 500;
  word-break: break-word;
}
.ext {
  margin-left: 6px;
  color: inherit;
  opacity: 0.55;
  vertical-align: -2px;
}
.drawer-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin: 10px 0 4px;
}
/* 列表里的商品名：点名字去商品详情，点行其余部分看补货详情 */
.name-link {
  color: v-bind('vars.primaryColor');
  text-decoration: none;
  min-width: 0;
}
.name-line .name-link,
.rec-name .name-link {
  display: block;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.name-link:hover {
  text-decoration: underline;
  text-underline-offset: 2px;
}
.rank-row:focus-visible,
.record:focus-visible {
  outline: 2px solid v-bind('vars.primaryColor');
}
.drawer-tags {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}
@media (max-width: 1100px) {
  .kpis {
    grid-template-columns: repeat(3, minmax(0, 1fr));
  }
  .two-col {
    grid-template-columns: minmax(0, 1fr);
  }
}
@media (max-width: 768px) {
  .range-scroll {
    width: 100%;
    overflow-x: auto;
  }
  .range-scroll :deep(.n-radio-group) {
    display: flex;
    width: 100%;
  }
  .range-scroll :deep(.n-radio-button) {
    flex: 1;
    text-align: center;
    padding: 0 4px;
  }
  .site-select,
  .product-select,
  .keyword {
    width: 100%;
  }
  .kpis {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 8px;
    margin-top: 12px;
  }
  .kpis .kpi:first-child {
    grid-column: span 2;
  }
  .kpis.compact {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
  .kpis.compact .kpi:first-child {
    grid-column: auto;
  }
  .kpi {
    padding: 10px 12px;
  }
  .kpi-value {
    font-size: 18px;
  }
  .block,
  .two-col {
    margin-top: 12px;
  }
  .two-col {
    gap: 12px;
  }
  .dist-row {
    grid-template-columns: 92px minmax(0, 1fr) 52px;
    gap: 8px;
    font-size: 12px;
  }
  /* 移动端两行：名称 + 次数；间隔 / 在售 / 时段 / 上次补货 */
  .rank-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 4px 12px;
    padding: 10px 2px;
  }
  .rank-name {
    flex: 1 1 0;
  }
  .rank-count {
    flex: none;
  }
  .rank-count i {
    display: none;
  }
  .rank-break {
    flex-basis: 100%;
    height: 0;
  }
  .rank-row > .cell-stat,
  .rank-row > .spark-cell {
    font-size: 12px;
    opacity: 0.85;
  }
  .rank-row > .cell-stat:last-child {
    margin-left: auto;
  }
  .rank-row > .cell-stat.heat {
    flex: none;
    opacity: 1;
  }
  .spark {
    display: none !important;
  }
  .record {
    grid-template-columns: minmax(0, 1fr) auto;
    grid-template-areas:
      'time duration'
      'name name';
    gap: 2px 8px;
    padding: 9px 2px;
  }
  .rec-time {
    grid-area: time;
  }
  .rec-name {
    grid-area: name;
  }
  .rec-duration {
    grid-area: duration;
    justify-self: end;
    font-size: 12px;
  }
}
</style>

<style>
/* 下拉选项（渲染在 body 下，不能用 scoped） */
.opt {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  width: 100%;
  min-width: 0;
  padding: 2px 0;
}
.opt-main {
  display: flex;
  flex-direction: column;
  min-width: 0;
}
.opt-name {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.opt-sub,
.opt-count {
  font-size: 12px;
  opacity: 0.55;
}
.opt-count {
  flex: none;
}
.opt-count.has {
  opacity: 0.9;
  font-variant-numeric: tabular-nums;
}
.tag-text {
  display: block;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.restock-product-menu {
  max-width: min(460px, calc(100vw - 24px));
}
.restock-product-menu .n-base-select-option {
  height: auto !important;
  min-height: 34px;
}
.restock-product-menu .n-base-select-option__content {
  flex: 1;
  min-width: 0;
}
</style>
