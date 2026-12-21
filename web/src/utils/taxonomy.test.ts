import { describe, expect, it } from 'vitest'
import type { AppEvent, Product } from '@/api/types'
import {
  buildCategoryTree,
  buildFacetOptions,
  eventTarget,
  groupProducts,
  matchesCategory,
  productMonthlyPriceUSD,
  sortProducts,
} from './taxonomy'

const mkProduct = (overrides: Partial<Product>): Product => ({
  site_id: 'dmit',
  id: '1',
  name: 'P',
  specs: {},
  prices: [],
  stock: { status: 'out_of_stock' },
  fetched_at: '2026-12-07T00:00:00Z',
  watched: false,
  last_placed_at: '0001-01-01T00:00:00Z',
  ...overrides,
})

describe('taxonomy', () => {
  const sample: Product[] = [
    mkProduct({ id: '1', category: ['Hong Kong', 'Pro'], region: '中国香港', line: 'Premium (Pro)', stock: { status: 'in_stock' } }),
    mkProduct({ id: '2', category: ['Hong Kong', 'EB'], region: '中国香港', line: 'Eyeball (EB)', stock: { status: 'in_stock' } }),
    mkProduct({ id: '3', category: ['Los Angeles', 'Pro'], region: '美国 洛杉矶', line: 'Premium (Pro)', stock: { status: 'out_of_stock' } }),
    mkProduct({ id: '4', category: ['Los Angeles', 'T1'], region: '美国 洛杉矶', line: 'Tier 1 (T1)', stock: { status: 'out_of_stock' } }),
    mkProduct({ site_id: 'usvps24', id: 'p1', group: 'Pinnacle 专线', region: '美国 加州', line: 'Pinnacle 专线', stock: { status: 'in_stock' } }),
  ]

  it('builds 2-level category tree with in-stock priority', () => {
    const dmitOnly = sample.filter((p) => p.site_id === 'dmit')
    const tree = buildCategoryTree(dmitOnly)
    expect(tree.map((n) => n.label)).toEqual(['Hong Kong', 'Los Angeles'])
    expect(tree[0].inStock).toBe(2)
    expect(tree[0].children.map((c) => c.label)).toEqual(['EB', 'Pro'])
    expect(tree[1].inStock).toBe(0)
    expect(tree[1].total).toBe(2)
  })

  it('matches category prefixes and falls back to group', () => {
    expect(matchesCategory(sample[0], [])).toBe(true)
    expect(matchesCategory(sample[0], ['Hong Kong'])).toBe(true)
    expect(matchesCategory(sample[0], ['Hong Kong', 'Pro'])).toBe(true)
    expect(matchesCategory(sample[0], ['Hong Kong', 'EB'])).toBe(false)
    expect(matchesCategory(sample[4], ['Pinnacle 专线'])).toBe(true)
  })

  it('builds region and line facet options', () => {
    const regions = buildFacetOptions(sample, (p) => p.region)
    expect(regions[0]).toEqual({ value: '中国香港', label: '中国香港', count: '2/2' })
    expect(regions[1]).toEqual({ value: '美国 加州', label: '美国 加州', count: '1/1' })
    expect(regions[2]).toEqual({ value: '美国 洛杉矶', label: '美国 洛杉矶', count: 2 })
  })

  it('groups products with in-stock sections first', () => {
    const sections = groupProducts(sample, { dmit: 'DMIT', usvps24: 'usvps24' })
    expect(sections[0].inStock).toBeGreaterThan(0)
    expect(sections[sections.length - 1].inStock).toBe(0)
    expect(sections.find((s) => s.title === 'Hong Kong › Pro')?.total).toBe(1)
  })

  it('resolves clickable event routes', () => {
    const mkEvent = (overrides: Partial<AppEvent>): AppEvent => ({
      id: 1,
      type: 'restock',
      site_id: 'blossom',
      product_id: 'isp-texas-xxs',
      title: '补货',
      created_at: '2026-12-07T00:00:00Z',
      ...overrides,
    })
    expect(eventTarget(mkEvent({}))).toEqual({
      name: 'products',
      query: { site: 'blossom', stock: '', product: 'isp-texas-xxs' },
    })
    expect(eventTarget(mkEvent({ type: 'order' }))).toEqual({ name: 'orders', query: { site: 'blossom', product: 'isp-texas-xxs' } })
    expect(eventTarget(mkEvent({ type: 'watch' }))).toEqual({ name: 'watches', query: { site: 'blossom', product: 'isp-texas-xxs' } })
    expect(eventTarget(mkEvent({ type: 'challenge' }))).toEqual({ name: 'challenges' })
    expect(eventTarget(mkEvent({ type: 'account', product_id: undefined }))).toEqual({ name: 'accounts', query: { site: 'blossom' } })
    expect(eventTarget(mkEvent({ type: 'poll_error', product_id: undefined }))).toEqual({ name: 'sites', query: { q: 'blossom' } })
  })

  it('normalizes monthly price across cycles and currencies', () => {
    const annualOnly = mkProduct({
      id: 'wee',
      prices: [{ cycle: 'annually', amount: { cents: 3990, currency: 'USD' }, setup: { cents: 0, currency: 'USD' } }],
    })
    const monthlyAndAnnual = mkProduct({
      id: 'tiny',
      prices: [
        { cycle: 'annually', amount: { cents: 12900, currency: 'USD' }, setup: { cents: 0, currency: 'USD' } },
        { cycle: 'monthly', amount: { cents: 1290, currency: 'USD' }, setup: { cents: 0, currency: 'USD' } },
      ],
    })
    const cnyMonthly = mkProduct({
      id: 'cn',
      prices: [{ cycle: 'monthly', amount: { cents: 3500, currency: 'CNY' }, setup: { cents: 0, currency: 'CNY' } }],
    })
    const noPrice = mkProduct({ id: 'empty', prices: [] })
    const nullPrice = mkProduct({ id: 'null', prices: null as unknown as Product['prices'] })

    expect(productMonthlyPriceUSD(annualOnly)).toBeCloseTo(332.5, 2)
    expect(productMonthlyPriceUSD(monthlyAndAnnual)).toBe(1290)
    expect(productMonthlyPriceUSD(cnyMonthly)).toBeCloseTo(490, 2)
    expect(productMonthlyPriceUSD(noPrice)).toBeNull()
    expect(productMonthlyPriceUSD(nullPrice)).toBeNull()
  })

  it('sorts products by price within groups and keeps priceless items last', () => {
    const items: Product[] = [
      mkProduct({
        id: 'starter',
        name: 'LAX.Pro.STARTER',
        category: ['Los Angeles', 'Pro'],
        stock: { status: 'in_stock' },
        prices: [{ cycle: 'monthly', amount: { cents: 2888, currency: 'USD' }, setup: { cents: 0, currency: 'USD' } }],
      }),
      mkProduct({
        id: 'noprice',
        name: 'LAX.Pro.CUSTOM',
        category: ['Los Angeles', 'Pro'],
        stock: { status: 'in_stock' },
        prices: [],
      }),
      mkProduct({
        id: 'wee',
        name: 'LAX.Pro.WEE',
        category: ['Los Angeles', 'Pro'],
        stock: { status: 'out_of_stock' },
        prices: [{ cycle: 'annually', amount: { cents: 3990, currency: 'USD' }, setup: { cents: 0, currency: 'USD' } }],
      }),
      mkProduct({
        id: 'tiny',
        name: 'LAX.Pro.TINY',
        category: ['Los Angeles', 'Pro'],
        stock: { status: 'in_stock' },
        prices: [{ cycle: 'monthly', amount: { cents: 1490, currency: 'USD' }, setup: { cents: 0, currency: 'USD' } }],
      }),
      mkProduct({
        id: 'hkg-b',
        name: 'HKG.EB.MINI',
        category: ['Hong Kong', 'EB'],
        stock: { status: 'in_stock' },
        prices: [{ cycle: 'monthly', amount: { cents: 3990, currency: 'USD' }, setup: { cents: 0, currency: 'USD' } }],
      }),
      mkProduct({
        id: 'hkg-a',
        name: 'HKG.EB.TINY',
        category: ['Hong Kong', 'EB'],
        stock: { status: 'in_stock' },
        prices: [{ cycle: 'monthly', amount: { cents: 1990, currency: 'USD' }, setup: { cents: 0, currency: 'USD' } }],
      }),
    ]

    const asc = groupProducts(sortProducts(items, 'price_asc', { dmit: 'DMIT' }), { dmit: 'DMIT' })
    const laxAsc = asc.find((s) => s.title === 'Los Angeles › Pro')
    const hkgAsc = asc.find((s) => s.title === 'Hong Kong › EB')
    expect(laxAsc?.items.map((p) => p.id)).toEqual(['wee', 'tiny', 'starter', 'noprice'])
    expect(hkgAsc?.items.map((p) => p.id)).toEqual(['hkg-a', 'hkg-b'])

    const desc = groupProducts(sortProducts(items, 'price_desc', { dmit: 'DMIT' }), { dmit: 'DMIT' })
    const laxDesc = desc.find((s) => s.title === 'Los Angeles › Pro')
    expect(laxDesc?.items.map((p) => p.id)).toEqual(['starter', 'tiny', 'wee', 'noprice'])
  })

  it('sorts by observed restock recency and natural name order', () => {
    const items: Product[] = [
      mkProduct({
        id: 'baseline',
        name: 'Plan 10',
        stock_history: {
          current: { id: 1, site_id: 'dmit', product_id: 'baseline', started_at: '2026-12-07T05:00:00Z', last_seen_at: '2026-12-07T06:00:00Z', baseline: true },
          restocks_30d: 0,
        },
      }),
      mkProduct({
        id: 'restocked',
        name: 'Plan 2',
        stock_history: {
          current: { id: 2, site_id: 'dmit', product_id: 'restocked', started_at: '2026-12-07T04:00:00Z', last_seen_at: '2026-12-07T06:00:00Z' },
          restocks_30d: 1,
        },
      }),
      mkProduct({ id: 'never', name: 'Plan 1' }),
    ]

    expect(sortProducts(items, 'restocked_desc', {}).map((p) => p.id)).toEqual(['restocked', 'baseline', 'never'])
    expect(sortProducts(items, 'name_asc', {}).map((p) => p.id)).toEqual(['never', 'restocked', 'baseline'])
  })
})
