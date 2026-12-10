import { describe, expect, it } from 'vitest'
import type { Account } from '@/api/types'
import { poolHead, poolSorted, poolUsable } from './pool'

const account = (id: string, extra: Partial<Account> = {}): Account => ({
  id,
  site_id: 's',
  label: id,
  status: 'active',
  checked_at: '',
  defaults: {},
  created_at: '2026-12-01T00:00:00Z',
  cookie_names: [],
  has_password: true,
  username: `${id}@x`,
  login_at: '',
  ...extra,
})

describe('pool', () => {
  it('orders by priority, then creation time', () => {
    const list = [
      account('late', { created_at: '2026-12-02T00:00:00.5Z' }),
      account('early', { created_at: '2026-12-01T00:00:00Z' }),
      account('first', { priority: -1, created_at: '2026-12-09T00:00:00Z' }),
    ]
    expect(poolSorted(list).map((a) => a.id)).toEqual(['first', 'early', 'late'])
  })

  it('skips rejected and expired cookie-only accounts', () => {
    expect(poolUsable(account('a', { credentials_rejected: true }))).toBe(false)
    expect(poolUsable(account('b', { status: 'expired', has_password: false }))).toBe(false)
    expect(poolUsable(account('c', { status: 'expired' }))).toBe(true)
    expect(poolHead([account('a', { credentials_rejected: true }), account('c', { priority: 1 })])?.id).toBe('c')
    expect(poolHead([])).toBeNull()
  })
})
