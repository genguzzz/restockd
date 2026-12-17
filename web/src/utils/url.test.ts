import { describe, expect, it } from 'vitest'
import { isPayable, safeDeepLink, safeHttpUrl, sameQRs } from './url'

describe('url protocol sanitization', () => {
  it('allows http and https urls only for safeHttpUrl', () => {
    expect(safeHttpUrl('https://www.dmit.io/viewinvoice.php?id=1')).toBe('https://www.dmit.io/viewinvoice.php?id=1')
    expect(safeHttpUrl('http://example.com/pay')).toBe('http://example.com/pay')
    expect(safeHttpUrl('javascript:alert(1)')).toBe('')
    expect(safeHttpUrl('data:text/html,<script>alert(1)</script>')).toBe('')
    expect(safeHttpUrl('alipays://platformapi/startapp')).toBe('')
  })

  it('allows alipays and http(s) for safeDeepLink and blocks xss schemes', () => {
    expect(safeDeepLink('alipays://platformapi/startapp?saId=10000007')).toBe('alipays://platformapi/startapp?saId=10000007')
    expect(safeDeepLink('https://qr.alipay.com/bax123')).toBe('https://qr.alipay.com/bax123')
    expect(safeDeepLink('javascript:alert(1)')).toBe('')
    expect(safeDeepLink('alipays://bad\nline')).toBe('')
  })

  it('treats only placed, unpaid orders with a link or QR code as payable', () => {
    const pay_url = 'https://shop.example/invoice/1'
    expect(isPayable('placed', { pay_url })).toBe(true)
    expect(isPayable('placed', { pay_url, paid: true })).toBe(false)
    expect(isPayable('cancelled', { pay_url })).toBe(false)
    expect(isPayable('placed', { pay_url: 'javascript:alert(1)' })).toBe(false)
    expect(isPayable('placed')).toBe(false)
  })

  it('detects that a refresh brought no new code', () => {
    const qr = { kind: 'alipay' as const, label: '', content: 'https://qr.alipay.com/1', native: true, fetched_at: '2026-01-01T00:00:00Z' }
    expect(sameQRs([qr], [{ ...qr }])).toBe(true)
    expect(sameQRs([qr], [{ ...qr, fetched_at: '2026-01-01T00:01:00Z' }])).toBe(false)
    expect(sameQRs(undefined, [qr])).toBe(false)
    expect(sameQRs([], [])).toBe(false)
  })
})
