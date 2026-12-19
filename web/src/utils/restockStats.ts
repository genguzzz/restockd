// 补货统计（纯函数）：按时间范围把在售期聚合成 KPI、时段分布、趋势、时长分布与商品排行。
// 时段 / 星期 / 日期都按 UTC+8（北京时间）计算，与浏览器时区无关。
import type { StockProductInfo, StockWindow } from '@/api/types'
import { fromWall, hourOf, wall, weekdayOf } from './tz'

export const HOUR = 3600_000
export const DAY = 24 * HOUR

/** 星期标签，周一在前（与 weekdayIndex 对应） */
export const WEEKDAYS = ['周一', '周二', '周三', '周四', '周五', '周六', '周日']

/** 星期序号（UTC+8）：周一 0 … 周日 6 */
export function weekdayIndex(date: Date): number {
  return weekdayOf(date)
}

export function productKey(siteId: string, productId: string): string {
  return `${siteId}/${productId}`
}

export function windowKey(window: StockWindow): string {
  return productKey(window.site_id, window.product_id)
}

export function median(values: number[]): number {
  if (values.length === 0) return 0
  const sorted = [...values].sort((a, b) => a - b)
  const mid = sorted.length >> 1
  return sorted.length % 2 ? sorted[mid] : (sorted[mid - 1] + sorted[mid]) / 2
}

export function average(values: number[]): number {
  return values.length ? values.reduce((sum, value) => sum + value, 0) / values.length : 0
}

/** 热度的时间尺度：补货后这么久售罄，单次得分 0.5（与「自动关注」的秒没阈值一致） */
export const HEAT_HALF_MS = 3 * 60 * 1000

/**
 * 热度指数 0–100：一放就被抢的程度。每次真实补货（不含初始在售）按售罄速度打分
 * 1 / (1 + 在售时长 / 3 分钟)，在售中的按到现在算；取平均后乘样本置信度 n / (n + 2)，
 * 次数越多越可信（1 次 ×0.33、2 次 ×0.5、10 次 ×0.83）。没有真实补货为 0。
 */
export function heatIndex(windows: StockWindow[], now: number): number {
  const real = windows.filter((window) => !window.baseline)
  if (real.length === 0) return 0
  const speed = average(real.map((window) => 1 / (1 + Math.max(0, endMs(window, now) - startMs(window)) / HEAT_HALF_MS)))
  return Math.round(100 * speed * (real.length / (real.length + 2)))
}

const startMs = (window: StockWindow) => new Date(window.started_at).getTime()
const endMs = (window: StockWindow, now: number) => (window.ended_at ? new Date(window.ended_at).getTime() : now)

/** 在售时长分档（看补货后多快被抢光） */
export const DURATION_BUCKETS: { label: string; max: number }[] = [
  { label: '< 1 分钟', max: 60_000 },
  { label: '1–5 分钟', max: 5 * 60_000 },
  { label: '5–30 分钟', max: 30 * 60_000 },
  { label: '30 分钟–2 小时', max: 2 * HOUR },
  { label: '2–24 小时', max: DAY },
  { label: '> 1 天', max: Infinity },
]

export function durationBucket(ms: number): number {
  return DURATION_BUCKETS.findIndex((bucket) => ms < bucket.max)
}

export interface TrendBucket {
  start: number
  end: number
  count: number
  label: string
}

const pad = (n: number) => String(n).padStart(2, '0')

/** 趋势分桶：≤ 2 天按小时、≤ 120 天按天、更长按周（周一起），桶边界对齐 UTC+8 */
export function trendBuckets(since: number, until: number): { step: 'hour' | 'day' | 'week'; buckets: TrendBucket[] } {
  const span = until - since
  const step = span <= 2 * DAY ? 'hour' : span <= 120 * DAY ? 'day' : 'week'
  // 在北京时间「钟面」上对齐与步进（setUTC*），再换回真实时间戳
  const first = wall(since)
  if (step === 'hour') first.setUTCMinutes(0, 0, 0)
  else {
    first.setUTCHours(0, 0, 0, 0)
    if (step === 'week') first.setUTCDate(first.getUTCDate() - ((first.getUTCDay() + 6) % 7))
  }
  const buckets: TrendBucket[] = []
  const cursor = new Date(first)
  while (fromWall(cursor) < until && buckets.length < 2000) {
    const start = fromWall(cursor)
    const face = new Date(cursor)
    if (step === 'hour') cursor.setUTCHours(cursor.getUTCHours() + 1)
    else cursor.setUTCDate(cursor.getUTCDate() + (step === 'week' ? 7 : 1))
    const label =
      step === 'hour'
        ? `${pad(face.getUTCMonth() + 1)}-${pad(face.getUTCDate())} ${pad(face.getUTCHours())}:00`
        : `${pad(face.getUTCMonth() + 1)}-${pad(face.getUTCDate())}`
    buckets.push({ start, end: fromWall(cursor), count: 0, label: step === 'week' ? `${label} 起一周` : label })
  }
  return { step, buckets }
}

export interface ProductStats {
  key: string
  siteId: string
  productId: string
  name: string
  info?: StockProductInfo
  /** 范围内观测到的补货次数（按选项决定是否含初始在售） */
  count: number
  /** 平均 / 中位在售时长（毫秒，在售中的按现在算） */
  avgDurationMs: number
  medianDurationMs: number
  /** 相邻两次补货的中位间隔；少于两次为 0 */
  medianIntervalMs: number
  lastRestockAt: number
  /** 现在是否在售 */
  inStock: boolean
  /** 按小时分布（24） */
  hours: number[]
  /** 补货最多的小时；无数据为 -1 */
  peakHour: number
  /** 热度指数 0–100，见 heatIndex */
  heat: number
}

export interface RestockStats {
  /** 范围内的补货（按开始时间倒序） */
  restocks: StockWindow[]
  /** 与范围重叠的全部在售期（时间轴用，含开始于范围之前的） */
  overlapping: StockWindow[]
  total: number
  productCount: number
  inStockNow: number
  avgDurationMs: number
  medianDurationMs: number
  medianIntervalMs: number
  hours: number[]
  /** [星期][小时] */
  heatmap: number[][]
  weekdays: number[]
  peakHour: number
  peakWeekday: number
  trend: { step: 'hour' | 'day' | 'week'; buckets: TrendBucket[] }
  durations: number[]
  products: ProductStats[]
}

export interface StatsOptions {
  since: number
  until: number
  now?: number
  /** 是否把「开始记录时已在售」的段也算作补货 */
  includeBaseline?: boolean
  products?: Map<string, StockProductInfo>
}

const argmax = (values: number[]) => values.reduce((best, value, index) => (value > (values[best] ?? -1) ? index : best), -1)

export function computeRestockStats(windows: StockWindow[], options: StatsOptions): RestockStats {
  const { since, until, includeBaseline = false } = options
  const now = options.now ?? Date.now()
  const infos = options.products ?? new Map<string, StockProductInfo>()
  const overlapping = windows.filter((window) => startMs(window) < until && endMs(window, now) >= since)
  const restocks = overlapping
    .filter((window) => {
      const start = startMs(window)
      return start >= since && start < until && (includeBaseline || !window.baseline)
    })
    .sort((a, b) => startMs(b) - startMs(a))

  const hours = Array<number>(24).fill(0)
  const heatmap = WEEKDAYS.map(() => Array<number>(24).fill(0))
  const durations = Array<number>(DURATION_BUCKETS.length).fill(0)
  const trend = trendBuckets(since, until)
  const durationValues: number[] = []
  const byProduct = new Map<string, StockWindow[]>()
  for (const window of restocks) {
    const start = new Date(startMs(window))
    hours[hourOf(start)]++
    heatmap[weekdayIndex(start)][hourOf(start)]++
    const ms = endMs(window, now) - start.getTime()
    durationValues.push(ms)
    // 初始在售的段真实时长未知，不计入时长分布
    if (!window.baseline) durations[durationBucket(ms)]++
    const bucket = trend.buckets.find((item) => start.getTime() >= item.start && start.getTime() < item.end)
    if (bucket) bucket.count++
    const key = windowKey(window)
    const list = byProduct.get(key)
    if (list) list.push(window)
    else byProduct.set(key, [window])
  }

  const allIntervals: number[] = []
  const products: ProductStats[] = []
  const openKeys = new Set(windows.filter((window) => !window.ended_at).map(windowKey))
  for (const [key, list] of byProduct) {
    const starts = list.map(startMs).sort((a, b) => a - b)
    const intervals = starts.slice(1).map((start, index) => start - starts[index])
    allIntervals.push(...intervals)
    const productHours = Array<number>(24).fill(0)
    for (const start of starts) productHours[hourOf(start)]++
    const lengths = list.map((window) => endMs(window, now) - startMs(window))
    const info = infos.get(key)
    products.push({
      key,
      siteId: list[0].site_id,
      productId: list[0].product_id,
      name: info?.name || list[0].product_id,
      info,
      count: list.length,
      avgDurationMs: average(lengths),
      medianDurationMs: median(lengths),
      medianIntervalMs: median(intervals),
      lastRestockAt: starts[starts.length - 1],
      inStock: openKeys.has(key),
      hours: productHours,
      peakHour: argmax(productHours),
      heat: heatIndex(list, now),
    })
  }
  products.sort((a, b) => b.count - a.count || b.lastRestockAt - a.lastRestockAt)

  const weekdays = heatmap.map((row) => row.reduce((sum, value) => sum + value, 0))
  return {
    restocks,
    overlapping,
    total: restocks.length,
    productCount: byProduct.size,
    inStockNow: openKeys.size,
    avgDurationMs: average(durationValues),
    medianDurationMs: median(durationValues),
    medianIntervalMs: median(allIntervals),
    hours,
    heatmap,
    weekdays,
    peakHour: restocks.length ? argmax(hours) : -1,
    peakWeekday: restocks.length ? argmax(weekdays) : -1,
    trend,
    durations,
    products,
  }
}

/** 「14:00–15:00」 */
export function hourRange(hour: number): string {
  if (hour < 0) return '-'
  return `${pad(hour)}:00–${pad((hour + 1) % 24)}:00`
}

/** 关键词匹配：按空白拆成多个词，全部命中才算（不区分大小写），如「洛杉矶 att」 */
export function matchesKeyword(haystack: string, query: string): boolean {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean)
  if (words.length === 0) return true
  const text = haystack.toLowerCase()
  return words.every((word) => text.includes(word))
}

/** 每个商品在范围内的补货次数（不含初始在售）与全部记录数，用于筛选下拉 */
export function productCounts(windows: StockWindow[], since: number, until: number): Map<string, { restocks: number; total: number }> {
  const out = new Map<string, { restocks: number; total: number }>()
  for (const window of windows) {
    const key = windowKey(window)
    const entry = out.get(key) ?? { restocks: 0, total: 0 }
    entry.total++
    const start = startMs(window)
    if (!window.baseline && start >= since && start < until) entry.restocks++
    out.set(key, entry)
  }
  return out
}
