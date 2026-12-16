import { describe, expect, it } from 'vitest'
import type { SiteSla } from '@/api/types'
import { bucketParts, pctText, reasonLabel, sortSites, summarize, uptimeColor, SLA_STATES } from './sla'

const site = (over: Partial<SiteSla>): SiteSla => ({
  site_id: 'x',
  name: 'x',
  kind: 'whmcs',
  enabled: true,
  interval_sec: 60,
  state: 'up',
  coverage: 100,
  up_sec: 0,
  degraded_sec: 0,
  down_sec: 0,
  nodata_sec: 0,
  paused_sec: 0,
  polls: 0,
  failed: 0,
  degraded: 0,
  challenges: 0,
  latency_p50_ms: 0,
  latency_p95_ms: 0,
  buckets: [],
  outages: 0,
  reasons: [],
  routes: [],
  ...over,
})

describe('sla utils', () => {
  it('formats percentages', () => {
    expect(pctText(undefined)).toBe('—')
    expect(pctText(100)).toBe('100%')
    expect(pctText(99.97)).toBe('99.97%')
    expect(pctText(93.456)).toBe('93.5%')
    expect(uptimeColor(99.9)).toBe(SLA_STATES.up.color)
    expect(uptimeColor(80)).toBe(SLA_STATES.down.color)
  })

  it('labels reasons', () => {
    expect(reasonLabel('rate_limited')).toBe('被限流')
    expect(reasonLabel('出口 dmit 冷却中')).toBe('出口 dmit 冷却中')
    expect(reasonLabel(undefined)).toBe('')
  })

  it('sorts issues first', () => {
    const sites = [
      site({ name: 'a', state: 'up', uptime: 100 }),
      site({ name: 'b', state: 'down', uptime: 99 }),
      site({ name: 'c', state: 'up', uptime: 90 }),
      site({ name: 'd', state: 'degraded', uptime: 100 }),
    ]
    expect(sortSites(sites, 'issues').map((s) => s.name)).toEqual(['b', 'd', 'c', 'a'])
    expect(sortSites(sites, 'uptime').map((s) => s.name)).toEqual(['c', 'b', 'a', 'd'])
    expect(sortSites(sites, 'name').map((s) => s.name)).toEqual(['a', 'b', 'c', 'd'])
  })

  it('summarizes time-weighted uptime', () => {
    const summary = summarize([
      site({ state: 'down', up_sec: 900, down_sec: 100, outages: 1 }),
      site({ up_sec: 500, degraded_sec: 500 }),
    ])
    expect(summary.uptime).toBeCloseTo(95)
    expect(summary.down).toBe(1)
    expect(summary.outages).toBe(1)
  })

  it('lists non-zero bucket parts', () => {
    expect(bucketParts({ start: '', state: 'partial', up_sec: 3000, degraded_sec: 0, down_sec: 600, nodata_sec: 0, paused_sec: 0, polls: 60, failed: 10, degraded: 0 })).toEqual([
      '不可用 10 分钟',
      '正常 50 分钟',
    ])
  })
})
