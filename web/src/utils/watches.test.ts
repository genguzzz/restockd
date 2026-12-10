import { describe, expect, it } from 'vitest'
import type { Site, Watch } from '@/api/types'
import { buildWatchSiteOptions, filterWatches, isWatchSortKey, sortWatches, watchAccountIds } from './watches'

function mkWatch(over: Partial<Watch> = {}): Watch {
  return {
    id: 'w1',
    site_id: 'dmit',
    product_id: '186',
    product_name: 'LAX.Pro.MALIBU',
    cycle: 'annually',
    qty: 1,
    account_id: 'acc1',
    auto_order: true,
    max_orders: 2,
    notify: true,
    enabled: true,
    orders_placed: 0,
    created_at: '2026-12-08T10:00:00Z',
    last_triggered: '0001-01-01T00:00:00Z',
    ...over,
  }
}

function mkSite(id: string, name: string): Site {
  return {
    id,
    kind: id,
    name,
    base_url: `https://${id}.example`,
    config: {},
    interval_sec: 60,
    fetch_mode: 'direct',
    enabled: true,
    last_poll_at: '0001-01-01T00:00:00Z',
    next_poll_at: '0001-01-01T00:00:00Z',
    consecutive_fail: 0,
    product_count: 10,
    in_stock_count: 2,
    hidden_count: 0,
  }
}

describe('watches utils', () => {
  const siteNames = { dmit: 'DMIT', vmiss: 'VMISS', usvps24: 'usvps24' }
  const accountLabels = { acc1: 'dmit01', acc2: 'forvmiss', acc3: 'Arc 主号' }

  it('validates watch sort keys', () => {
    expect(isWatchSortKey('site_asc')).toBe(true)
    expect(isWatchSortKey('triggered_desc')).toBe(true)
    expect(isWatchSortKey('invalid')).toBe(false)
    expect(isWatchSortKey(undefined)).toBe(false)
  })

  it('builds site options in site list order with counts and preserves selected empty site', () => {
    const sites = [mkSite('dmit', 'DMIT'), mkSite('vmiss', 'VMISS'), mkSite('usvps24', 'usvps24')]
    const watches = [
      mkWatch({ id: 'w1', site_id: 'dmit' }),
      mkWatch({ id: 'w2', site_id: 'dmit' }),
      mkWatch({ id: 'w3', site_id: 'usvps24' }),
    ]
    const options = buildWatchSiteOptions(watches, sites, ['vmiss'])
    expect(options).toEqual([
      { value: 'dmit', label: 'DMIT', count: 2 },
      { value: 'vmiss', label: 'VMISS', count: 0 },
      { value: 'usvps24', label: 'usvps24', count: 1 },
    ])
  })

  it('filters watches by site and keyword', () => {
    const watches = [
      mkWatch({ id: 'w1', site_id: 'dmit', product_name: 'LAX.Pro.MALIBU', account_id: 'acc1' }),
      mkWatch({ id: 'w2', site_id: 'vmiss', product_name: 'US.LA.TRI.Basic', account_id: 'acc2', coupon: '20%OFF' }),
      mkWatch({ id: 'w3', site_id: 'usvps24', product_name: '美国加州 AT&T 家宽', account_id: 'acc3' }),
    ]
    expect(filterWatches(watches, { sites: ['dmit'] }, { siteNames, accountLabels }).map((w) => w.id)).toEqual(['w1'])
    expect(filterWatches(watches, { sites: ['dmit', 'vmiss'] }, { siteNames, accountLabels }).map((w) => w.id)).toEqual(['w1', 'w2'])
    expect(filterWatches(watches, { sites: [], keyword: '20%off' }, { siteNames, accountLabels }).map((w) => w.id)).toEqual(['w2'])
    expect(filterWatches(watches, { sites: [], keyword: 'arc' }, { siteNames, accountLabels }).map((w) => w.id)).toEqual(['w3'])
    const multi = mkWatch({ id: 'w4', site_id: 'dmit', account_id: 'acc1', account_ids: ['acc1', 'acc3'] })
    expect(watchAccountIds(multi)).toEqual(['acc1', 'acc3'])
    expect(filterWatches([multi], { sites: [], keyword: 'arc' }, { siteNames, accountLabels }).map((w) => w.id)).toEqual(['w4'])
  })

  it('sorts watches by site, created_at, last_triggered, orders_placed, enabled, and name', () => {
    const watches = [
      mkWatch({
        id: 'w-vmiss',
        site_id: 'vmiss',
        product_name: 'US.LA.TRI.Basic',
        enabled: true,
        auto_order: false,
        orders_placed: 0,
        created_at: '2026-12-09T05:00:00Z',
        last_triggered: '0001-01-01T00:00:00Z',
      }),
      mkWatch({
        id: 'w-dmit-wee',
        site_id: 'dmit',
        product_name: 'LAX.Pro.WEE',
        enabled: false,
        auto_order: false,
        orders_placed: 2,
        created_at: '2026-12-09T09:00:00Z',
        last_triggered: '2026-12-09T08:00:00Z',
      }),
      mkWatch({
        id: 'w-dmit-malibu',
        site_id: 'dmit',
        product_name: 'LAX.Pro.MALIBU',
        enabled: true,
        auto_order: true,
        orders_placed: 1,
        created_at: '2026-12-09T07:00:00Z',
        last_triggered: '2026-12-08T10:00:00Z',
      }),
    ]

    expect(sortWatches(watches, 'site_asc', { siteNames }).map((w) => w.id)).toEqual([
      'w-dmit-malibu',
      'w-dmit-wee',
      'w-vmiss',
    ])
    expect(sortWatches(watches, 'created_desc', { siteNames }).map((w) => w.id)).toEqual([
      'w-dmit-wee',
      'w-dmit-malibu',
      'w-vmiss',
    ])
    expect(sortWatches(watches, 'triggered_desc', { siteNames }).map((w) => w.id)).toEqual([
      'w-dmit-wee',
      'w-dmit-malibu',
      'w-vmiss',
    ])
    expect(sortWatches(watches, 'orders_desc', { siteNames }).map((w) => w.id)).toEqual([
      'w-dmit-wee',
      'w-dmit-malibu',
      'w-vmiss',
    ])
    expect(sortWatches(watches, 'enabled_desc', { siteNames }).map((w) => w.id)).toEqual([
      'w-dmit-malibu',
      'w-vmiss',
      'w-dmit-wee',
    ])
    expect(sortWatches(watches, 'name_asc', { siteNames }).map((w) => w.id)).toEqual([
      'w-dmit-malibu',
      'w-dmit-wee',
      'w-vmiss',
    ])
  })
})
