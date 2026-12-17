import type { OrderStatus, PayQR } from '@/api/types'

// 链接协议安全校验：防止上游返回 javascript: / data: 等畸形 URL 注入 <a href> 引发 Stored XSS

export function safeHttpUrl(raw?: string | null): string {
  const s = (raw ?? '').trim()
  if (!s) return ''
  try {
    const parsed = new URL(s)
    if (parsed.protocol === 'http:' || parsed.protocol === 'https:') {
      return s
    }
  } catch {
    // 忽略非法 URL
  }
  return ''
}

export function safeDeepLink(raw?: string | null): string {
  const s = (raw ?? '').trim()
  if (!s) return ''
  if (/^alipays:\/\//i.test(s)) {
    // 禁止控制字符
    return /[\u0000-\u001f\u007f]/.test(s) ? '' : s
  }
  return safeHttpUrl(s)
}

// 订单是否还能付款：已锁单、未用余额付清，且有付款链接或二维码
export function isPayable(status: OrderStatus, pay?: { paid?: boolean; pay_url?: string; pay_qrs?: PayQR[] }): boolean {
  return status === 'placed' && !pay?.paid && Boolean(safeHttpUrl(pay?.pay_url) || pay?.pay_qrs?.length)
}

/** 两次的二维码是否完全相同（内容与获取时间都没变，说明没有取到新码）。 */
export function sameQRs(before?: PayQR[], after?: PayQR[]): boolean {
  const key = (qrs?: PayQR[]) => JSON.stringify((qrs ?? []).map((qr) => [qr.content, qr.fetched_at]))
  return Boolean(after?.length) && key(before) === key(after)
}
