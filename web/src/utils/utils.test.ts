// list / egress / labels / orderSpec / 时间工具单元测试
import { describe, expect, it } from 'vitest'
import type { Account, EgressExit, EgressProxy, Product } from '@/api/types'
import { DIRECT_EGRESS_ID, assignEgressPreview, assignableExitIds, egressLabel, egressOptions, mergeProxyExits, newEgressId } from './egress'
import { formatInterval, hasTime, isRecent } from './format'
import { accountStatusMeta, metaOf, notifyResultMeta } from './labels'
import { removeById, upsertById } from './list'
import { applyProductDefaults, defaultAccount, emptySpec, estimatePrice, specAccountIds, unwrapOrders } from './orderSpec'

describe('upsertById / removeById', () => {
  const list = [{ id: 'a', v: 1 }, { id: 'b', v: 2 }]
  it('replaces in place', () => {
    expect(upsertById(list, { id: 'b', v: 3 })).toEqual([{ id: 'a', v: 1 }, { id: 'b', v: 3 }])
  })
  it('appends or prepends new items', () => {
    expect(upsertById(list, { id: 'c', v: 0 }).map((item) => item.id)).toEqual(['a', 'b', 'c'])
    expect(upsertById(list, { id: 'c', v: 0 }, { prepend: true }).map((item) => item.id)).toEqual(['c', 'a', 'b'])
  })
  it('does not mutate and removes by id', () => {
    upsertById(list, { id: 'a', v: 9 })
    expect(list[0]!.v).toBe(1)
    expect(removeById(list, 'a')).toEqual([{ id: 'b', v: 2 }])
  })
})

describe('egress', () => {
  const exits: EgressExit[] = [
    { id: 'direct', name: '直连', kind: 'direct', enabled: true },
    { id: 'p1', name: 'dmit LA', kind: 'proxy', enabled: true },
    { id: 'p2', name: '', kind: 'proxy', enabled: false },
    { id: 'sub-ab12', name: '机场A', kind: 'group', enabled: true, group: 'ab12', group_name: '机场A' },
    { id: 'node-1', name: '香港 01', kind: 'node', enabled: true, group: 'ab12', group_name: '机场A' },
    { id: 'node-2', name: '日本 02', kind: 'node', enabled: false, group: 'ab12', group_name: '机场A' },
    { id: 'node-m', name: 'my vless', kind: 'node', enabled: true },
  ]
  it('builds grouped options: direct, proxies, one group per subscription, manual nodes', () => {
    expect(egressOptions(exits)).toEqual([
      { type: 'group', key: 'direct', label: '直连', children: [{ label: '直连（本服务器出口）', value: DIRECT_EGRESS_ID, disabled: false }] },
      {
        type: 'group',
        key: 'proxy',
        label: '自建代理',
        children: [
          { label: 'dmit LA', value: 'p1', disabled: false },
          { label: 'p2', value: 'p2', disabled: true },
        ],
      },
      {
        type: 'group',
        key: 'sub:ab12',
        label: '订阅：机场A',
        children: [
          { label: '整组：机场A（自动换节点）', value: 'sub-ab12', disabled: false },
          { label: '香港 01', value: 'node-1', disabled: false },
          { label: '日本 02', value: 'node-2', disabled: true },
        ],
      },
      { type: 'group', key: 'manual', label: '手动导入节点', children: [{ label: 'my vless', value: 'node-m', disabled: false }] },
    ])
  })
  it('always offers direct even before exits load', () => {
    expect(egressOptions([])).toEqual([
      { type: 'group', key: 'direct', label: '直连', children: [{ label: '直连（本服务器出口）', value: DIRECT_EGRESS_ID, disabled: false }] },
    ])
  })
  it('labels ids', () => {
    expect(egressLabel(DIRECT_EGRESS_ID, exits)).toBe('直连')
    expect(egressLabel('p1', exits)).toBe('dmit LA')
    expect(egressLabel('p2', exits)).toBe('p2')
    expect(egressLabel('sub-ab12', exits)).toBe('机场A（整组）')
    expect(egressLabel('node-1', exits)).toBe('香港 01')
    expect(egressLabel('gone', exits)).toBe('gone')
  })
  it('merges unsaved form proxies into exits after direct', () => {
    const proxies: EgressProxy[] = [{ id: 'p9', name: 'new', url: '', enabled: true }]
    expect(mergeProxyExits(exits, proxies).map((x) => x.id)).toEqual(['direct', 'p9', 'sub-ab12', 'node-1', 'node-2', 'node-m'])
    expect(mergeProxyExits([], proxies).map((x) => x.id)).toEqual(['direct', 'p9'])
  })
  it('lists assignable exits: enabled proxies and nodes only', () => {
    expect(assignableExitIds(exits)).toEqual(['p1', 'node-1', 'node-m'])
  })
  it('generates unique ids avoiding direct and existing ones', () => {
    const proxies: EgressProxy[] = [{ id: 'p1', name: '', url: '', enabled: true }]
    const queue = ['direct', 'p1', 'fresh']
    expect(newEgressId(proxies, () => queue.shift()!)).toBe('fresh')
    expect(newEgressId([])).toMatch(/^[0-9a-f]{8}$/)
  })
  it('assigns exits 1-to-1 when exits >= accounts and splits evenly when fewer', () => {
    const fullExits: EgressExit[] = [
      { id: 'p1', name: 'dmit LA', kind: 'proxy', enabled: true },
      { id: 'p2', name: 'zouter', kind: 'proxy', enabled: true },
      { id: 'p3', name: 'bero', kind: 'proxy', enabled: true },
      { id: 'off', name: 'disabled', kind: 'proxy', enabled: false },
      { id: 'sub-x', name: '机场', kind: 'group', enabled: true, group: 'x', group_name: '机场' },
    ]
    const oneToOne = assignEgressPreview(['a1', 'a2', 'a3'], ['p1', 'p2', 'p3', 'off'], [], [], fullExits)
    expect(oneToOne.assignments.map((x) => [x.accountId, x.egressId])).toEqual([
      ['a1', 'p1'],
      ['a2', 'p2'],
      ['a3', 'p3'],
    ])
    expect(oneToOne.summary).toContain('3 路并行')
    expect(oneToOne.summary).toContain('1 对 1')

    const split = assignEgressPreview(['a1', 'a2', 'a3', 'a4'], ['p1', 'p2'], [], [], fullExits)
    expect(split.assignments.map((x) => x.egressId)).toEqual(['p1', 'p2', 'p1', 'p2'])
    expect(split.summary).toContain('均匀分配')
    expect(split.summary).toContain('每口 2 号')

    const inherited = assignEgressPreview(['a1', 'a2'], [], ['p2'], ['p1'], fullExits)
    expect(inherited.assignments.map((x) => x.egressId)).toEqual(['p2', 'p2'])
    expect(inherited.summary).toContain('共用出口')

    // 整组出口视为一个出口
    const group = assignEgressPreview(['a1', 'a2'], ['sub-x'], [], [], fullExits)
    expect(group.assignments.map((x) => x.egressLabel)).toEqual(['机场（整组）', '机场（整组）'])
    expect(group.summary).toContain('共用出口「机场（整组）」')
  })
})

describe('labels', () => {
  it('falls back to the raw key', () => {
    expect(metaOf(accountStatusMeta, 'active')).toEqual({ label: '有效', type: 'success' })
    expect(metaOf(accountStatusMeta, 'weird')).toEqual({ label: 'weird', type: 'default' })
  })
  it('describes notify test results', () => {
    expect(notifyResultMeta('telegram', 'ok')).toEqual({ label: 'Telegram：成功', type: 'success' })
    expect(notifyResultMeta('email', 'disabled').type).toBe('default')
    expect(notifyResultMeta('bark', 'not_configured')).toEqual({ label: 'Bark：未配置完整', type: 'warning' })
    expect(notifyResultMeta('bark', 'not configured').type).toBe('warning')
    expect(notifyResultMeta('x', 'boom')).toEqual({ label: 'x：boom', type: 'error' })
  })
})

describe('time helpers', () => {
  const now = Date.parse('2026-11-24T08:00:00Z')
  it('hasTime rejects Go zero time', () => {
    expect(hasTime('0001-01-01T00:00:00Z')).toBe(false)
    expect(hasTime('')).toBe(false)
    expect(hasTime('2026-11-24T07:00:00Z')).toBe(true)
  })
  it('isRecent', () => {
    expect(isRecent('2026-11-24T07:00:00Z', 3600_000 * 2, now)).toBe(true)
    expect(isRecent('2026-11-22T07:00:00Z', 86400_000, now)).toBe(false)
    expect(isRecent('0001-01-01T00:00:00Z', Number.MAX_SAFE_INTEGER, now)).toBe(false)
  })
  it('formatInterval', () => {
    expect(formatInterval(90)).toBe('90 秒')
    expect(formatInterval(180)).toBe('3 分钟')
    expect(formatInterval(3600)).toBe('1 小时')
    expect(formatInterval(5400)).toBe('90 分钟')
  })
})

const money = (cents: number) => ({ cents, currency: 'CNY' })
const product: Product = {
  site_id: 's',
  id: 'p',
  name: 'VPS',
  specs: {},
  prices: [
    { cycle: 'monthly', amount: money(18800), setup: money(0) },
    { cycle: 'quarterly', amount: money(53580), setup: money(1000) },
  ],
  options: [
    { key: 'ip', label: 'IP', choices: [{ value: '1', label: '1 IP', delta_monthly: money(0) }, { value: '2', label: '2 IP', delta_monthly: money(500) }] },
  ],
  os_templates: [{ value: 'debian', label: 'Debian', delta_monthly: money(0) }],
  stock: { status: 'in_stock' },
  fetched_at: '',
  watched: false,
  last_placed_at: '0001-01-01T00:00:00Z',
}

describe('estimatePrice', () => {
  it('multiplies price, option deltas and setup by qty', () => {
    const estimate = estimatePrice(product, 'quarterly', { ip: '2' }, 2)
    expect(estimate?.base).toEqual(money(107160))
    expect(estimate?.extra).toEqual(money(500 * 3 * 2))
    expect(estimate?.total).toEqual(money(107160 + 3000 + 2000))
  })
  it('treats qty < 1 as 1 and returns null without a matching price', () => {
    expect(estimatePrice(product, 'monthly', {}, 0)?.total).toEqual(money(18800))
    expect(estimatePrice(product, 'annually', {}, 1)).toBeNull()
    expect(estimatePrice(null, 'monthly', {}, 1)).toBeNull()
    expect(estimatePrice({ ...product, prices: null as unknown as Product['prices'] }, 'monthly', {}, 1)).toBeNull()
  })
})

describe('applyProductDefaults', () => {
  it('fills cycle and options, keeps valid values, drops unknown OS', () => {
    const filled = applyProductDefaults({ ...emptySpec(), os: 'centos' }, product)
    expect(filled).toMatchObject({ cycle: 'monthly', options: { ip: '1' }, os: null })
    const kept = applyProductDefaults({ ...emptySpec(), cycle: 'quarterly', options: { ip: '2' }, os: 'debian' }, product)
    expect(kept).toMatchObject({ cycle: 'quarterly', options: { ip: '2' }, os: 'debian' })
  })
  it('handles null/empty prices gracefully without clearing chosen cycle', () => {
    const priceless = { ...product, prices: null as unknown as Product['prices'] }
    expect(applyProductDefaults({ ...emptySpec(), cycle: 'annually' }, priceless)).toMatchObject({ cycle: 'annually' })
    expect(applyProductDefaults(emptySpec(), priceless)).toMatchObject({ cycle: null })
  })
})

describe('defaultAccount', () => {
  const account = (id: string, status: Account['status'], created_at = '2026-01-01T00:00:00Z') => ({ id, status, created_at }) as Account
  it('prefers the newest active account', () => {
    expect(defaultAccount([account('a', 'expired'), account('b', 'active')])?.id).toBe('b')
    expect(defaultAccount([account('a', 'unknown')])?.id).toBe('a')
    expect(defaultAccount([account('a', 'active', '2026-11-26T05:49:10Z'), account('b', 'active', '2026-12-05T08:07:34Z')])?.id).toBe('b')
    expect(defaultAccount([account('a', 'expired', '2026-11-26T05:49:10Z'), account('b', 'active', '2026-01-01T00:00:00Z')])?.id).toBe('b')
    expect(defaultAccount([])).toBeUndefined()
  })
  it('resolves specAccountIds and unwrapOrders', () => {
    expect(specAccountIds({ accountId: 'a1', accountIds: [] })).toEqual(['a1'])
    expect(specAccountIds({ accountId: 'a1', accountIds: ['a2', 'a1', 'a2'] })).toEqual(['a2', 'a1'])
    const single = { id: 'o1' } as never
    expect(unwrapOrders(single)).toEqual([single])
    const batch = { id: 'o1', orders: [{ id: 'o1' }, { id: 'o2' }] } as never
    expect(unwrapOrders(batch)).toHaveLength(2)
  })
})
