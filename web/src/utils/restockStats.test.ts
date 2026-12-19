import { describe, expect, it } from 'vitest'
import type { StockWindow } from '@/api/types'
import { computeRestockStats, DAY, durationBucket, heatIndex, HOUR, matchesKeyword, median, productCounts, trendBuckets, weekdayIndex } from './restockStats'

let nextId = 1
// 本地时间构造，避免测试依赖时区
// 北京时间（UTC+8）2026-11-<day> <hour>:<minute>：统计按 UTC+8 计，测试在任何时区运行结果一致
const at = (day: number, hour: number, minute = 0) => Date.UTC(2026, 10, day, hour, minute) - 8 * 3600_000
const win = (product: string, start: number, end?: number, baseline = false, site = 's'): StockWindow => ({
  id: nextId++,
  site_id: site,
  product_id: product,
  started_at: new Date(start).toISOString(),
  last_seen_at: new Date(end ?? start).toISOString(),
  ended_at: end === undefined ? undefined : new Date(end).toISOString(),
  baseline,
})

describe('helpers', () => {
  it('median and buckets', () => {
    expect(median([])).toBe(0)
    expect(median([3, 1, 2])).toBe(2)
    expect(median([4, 1, 2, 3])).toBe(2.5)
    expect(durationBucket(30_000)).toBe(0)
    expect(durationBucket(10 * 60_000)).toBe(2)
    expect(durationBucket(3 * DAY)).toBe(5)
    expect(weekdayIndex(new Date(at(30, 0)))).toBe(0) // 2026-11-30 周一（北京时间）
  })

  it('picks trend step by span and aligns to UTC+8 boundaries', () => {
    const hourly = trendBuckets(at(1, 10, 30), at(2, 10, 30))
    expect(hourly.step).toBe('hour')
    expect(hourly.buckets[0].start).toBe(at(1, 10))
    expect(hourly.buckets).toHaveLength(25)
    const daily = trendBuckets(at(1, 10), at(8, 10))
    expect(daily.step).toBe('day')
    expect(daily.buckets[0].start).toBe(at(1, 0))
    expect(daily.buckets).toHaveLength(8)
    const weekly = trendBuckets(at(1, 0) - 200 * DAY, at(1, 0))
    expect(weekly.step).toBe('week')
    expect(weekdayIndex(new Date(weekly.buckets[0].start))).toBe(0) // weeks start on Monday (UTC+8)
  })
})

describe('computeRestockStats', () => {
  const now = at(20, 12)
  const windows = [
    win('a', at(10, 9), at(10, 9, 3)), // 3 分钟
    win('a', at(12, 9, 30), at(12, 10, 30)), // 1 小时
    win('a', at(14, 21), undefined), // 在售中
    win('b', at(11, 9, 10), at(11, 9, 11)), // 1 分钟
    win('c', at(1, 0), at(10, 0), true), // 初始在售，开始于范围之前
    win('d', at(15, 8), at(15, 9), true), // 初始在售，范围内
  ]

  it('aggregates kpis, distributions and per-product rows', () => {
    const stats = computeRestockStats(windows, { since: at(5, 0), until: now, now })
    expect(stats.total).toBe(4)
    expect(stats.productCount).toBe(2)
    expect(stats.inStockNow).toBe(1)
    expect(stats.overlapping).toHaveLength(6)
    expect(stats.hours[9]).toBe(3)
    expect(stats.peakHour).toBe(9)
    expect(stats.heatmap.flat().reduce((a, b) => a + b, 0)).toBe(4)
    expect(stats.durations[0] + stats.durations[1] + stats.durations[3] + stats.durations[5]).toBe(4)
    expect(stats.trend.buckets.reduce((sum, bucket) => sum + bucket.count, 0)).toBe(4)
    const [a, b] = stats.products
    expect(a.key).toBe('s/a')
    expect(a.count).toBe(3)
    expect(a.inStock).toBe(true)
    expect(a.peakHour).toBe(9)
    expect(a.medianIntervalMs).toBe(median([at(12, 9, 30) - at(10, 9), at(14, 21) - at(12, 9, 30)]))
    expect(b.count).toBe(1)
    expect(b.medianIntervalMs).toBe(0)
    expect(stats.restocks[0].product_id).toBe('a') // 最新在前
  })

  it('optionally counts baseline windows that start in range', () => {
    const stats = computeRestockStats(windows, { since: at(5, 0), until: now, now, includeBaseline: true })
    expect(stats.total).toBe(5)
    expect(stats.products.map((p) => p.key)).toContain('s/d')
    expect(stats.durations.reduce((a, b) => a + b, 0)).toBe(4) // 初始在售不进时长分布
  })

  it('handles empty input', () => {
    const stats = computeRestockStats([], { since: now - 7 * DAY, until: now, now })
    expect(stats.total).toBe(0)
    expect(stats.peakHour).toBe(-1)
    expect(stats.products).toEqual([])
    expect(stats.trend.buckets.length).toBeGreaterThan(6)
    expect(HOUR).toBe(3600_000)
  })
})

describe('matchesKeyword / productCounts', () => {
  it('matches every whitespace separated word', () => {
    expect(matchesKeyword('ISP-L · AT&T · Los Angeles 美国 洛杉矶', '洛杉矶 at&t')).toBe(true)
    expect(matchesKeyword('ISP-L · AT&T · Los Angeles 美国 洛杉矶', '洛杉矶 verizon')).toBe(false)
    expect(matchesKeyword('anything', '  ')).toBe(true)
  })
  it('counts restocks in range separately from baseline windows', () => {
    const counts = productCounts([win('a', at(10, 1), at(10, 2)), win('a', at(11, 1), at(11, 2), true), win('a', at(1, 1), at(1, 2))], at(5, 0), at(20, 0))
    expect(counts.get('s/a')).toEqual({ restocks: 1, total: 3 })
  })
})

describe('heatIndex', () => {
  const now = at(20, 12)
  const min = 60 * 1000
  it('rewards fast sellouts and more samples', () => {
    expect(heatIndex([], now)).toBe(0)
    // 只有初始在售：无从判断
    expect(heatIndex([win('a', at(1, 0), at(1, 0, 1), true)], now)).toBe(0)
    // 两次 3 分钟售罄：0.5 × 2/4
    expect(heatIndex([win('a', at(1, 0), at(1, 0, 3)), win('a', at(2, 0), at(2, 0, 3))], now)).toBe(25)
    const fast = Array.from({ length: 10 }, (_, i) => win('a', at(i + 1, 0), at(i + 1, 0) + min))
    const slow = Array.from({ length: 10 }, (_, i) => win('b', at(i + 1, 0), at(i + 1, 0) + 30 * min))
    expect(heatIndex(fast, now)).toBeGreaterThan(60)
    expect(heatIndex(slow, now)).toBeLessThan(10)
    // 在售中的按到现在算：挂了一天没卖完拉低热度
    expect(heatIndex([...fast, win('a', at(19, 12))], now)).toBeLessThan(heatIndex(fast, now))
  })
})
