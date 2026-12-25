// normalizeSettings 与重复锁单识别
import { describe, expect, it } from 'vitest'
import { duplicateOrderOf } from '@/composables/useOrderPlacer'
import { ApiError } from './client'
import { normalizeSettings } from './index'
import type { Settings } from './types'

describe('normalizeSettings', () => {
  it('fills Go null slices', () => {
    const raw = { egress: null, solver: null, notify_events: null } as unknown as Settings
    const settings = normalizeSettings(raw)
    expect(settings.egress).toEqual({ proxies: [], default: [], poll_exclude: [] })
    expect(settings.solver.exits).toEqual([])
    expect(settings.notify_events).toEqual([])
    const partial = normalizeSettings({
      egress: { proxies: null, default: ['direct'] },
      solver: { flaresolverr_url: '', external_url: 'http://solver', external_token: '', manual_timeout_sec: 300, exits: null },
      notify_events: ['restock'],
    } as unknown as Settings)
    expect(partial.egress).toEqual({ proxies: [], default: ['direct'], poll_exclude: [] })
    expect(partial.solver.exits).toEqual([])
    const kept = normalizeSettings({
      egress: { proxies: [], default: [], poll_exclude: ['dmit'] },
      solver: { flaresolverr_url: '', external_url: '', external_token: '', manual_timeout_sec: 300, exits: ['kddi', 'home-cn'] },
    } as unknown as Settings)
    expect(kept.egress.poll_exclude).toEqual(['dmit'])
    expect(kept.solver.exits).toEqual(['kddi', 'home-cn'])
    expect(partial.notify_events).toEqual(['restock'])
  })
})

describe('duplicateOrderOf', () => {
  it('extracts the existing order from a 409', () => {
    const order = { created_at: '2026-11-24T07:00:00Z', result: { pay_url: 'https://x/pay', invoice_id: '42' } }
    expect(duplicateOrderOf(new ApiError(409, 'dup', { error: 'dup', order }))).toEqual({
      at: order.created_at,
      payUrl: 'https://x/pay',
      invoiceId: '42',
    })
    expect(duplicateOrderOf(new ApiError(409, 'dup', order))?.invoiceId).toBe('42')
  })
  it('ignores other errors', () => {
    expect(duplicateOrderOf(new ApiError(409, 'in flight', { error: 'in flight' }))).toBeNull()
    expect(duplicateOrderOf(new ApiError(502, 'x', { order: { created_at: 'x' } }))).toBeNull()
    expect(duplicateOrderOf(new Error('x'))).toBeNull()
  })
})
