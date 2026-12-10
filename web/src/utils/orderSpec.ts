// 下单规格（关注规则与商品直接下单共用）：表单状态、按商品补默认值、价格估算
import type { Account, BillingCycle, Money, Order, OrderBatchResponse, Price, Product } from '@/api/types'

export const cycleMonths: Record<BillingCycle, number> = {
  monthly: 1,
  quarterly: 3,
  semiannually: 6,
  annually: 12,
  biennially: 24,
  triennially: 36,
  onetime: 1,
}

export interface OrderSpecState {
  cycle: BillingCycle | null
  options: Record<string, string>
  os: string | null
  hostname: string
  coupon: string
  gateway: string
  qty: number
  accountId: string | null
  /** 多账号并发列表；与 accountId（首账号）保持同步 */
  accountIds: string[]
  /** 可选出口代理池；留空继承站点/全局出口 */
  egress: string[]
}

export function emptySpec(): OrderSpecState {
  return {
    cycle: null,
    options: {},
    os: null,
    hostname: '',
    coupon: '',
    gateway: '',
    qty: 1,
    accountId: null,
    accountIds: [],
    egress: [],
  }
}

export function cloneSpec(spec: OrderSpecState): OrderSpecState {
  return {
    ...spec,
    options: { ...spec.options },
    accountIds: [...spec.accountIds],
    egress: [...spec.egress],
  }
}

export function specAccountIds(spec: Pick<OrderSpecState, 'accountId' | 'accountIds'>): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  for (const id of spec.accountIds ?? []) {
    if (id && !seen.has(id)) {
      seen.add(id)
      out.push(id)
    }
  }
  if (out.length === 0 && spec.accountId) out.push(spec.accountId)
  return out
}

export function unwrapOrders(resp: OrderBatchResponse): Order[] {
  return resp.orders && resp.orders.length > 0 ? resp.orders : [resp]
}

// 按商品补齐周期与选项：保留仍然有效的已选值，其余取第一项；无效的 OS 清空
export function applyProductDefaults(spec: OrderSpecState, product: Product): OrderSpecState {
  const prices = product.prices ?? []
  const cycle =
    prices.length === 0
      ? spec.cycle
      : prices.some((item) => item.cycle === spec.cycle)
        ? spec.cycle
        : (prices[0]?.cycle ?? null)
  const options: Record<string, string> = {}
  for (const option of product.options ?? []) {
    const current = spec.options[option.key]
    const value = option.choices.some((choice) => choice.value === current) ? current : option.choices[0]?.value
    if (value !== undefined) options[option.key] = value
  }
  const osValid = !spec.os || (product.os_templates ?? []).some((item) => item.value === spec.os)
  return { ...spec, cycle, options, os: osValid ? spec.os : null }
}

// 默认账号：最新添加的会话有效账号，否则最新添加的（新增账号即成为该站默认下单账号）
export function defaultAccount(accounts: readonly Account[]): Account | undefined {
  const newest = [...accounts].sort((a, b) => (b.created_at ?? '').localeCompare(a.created_at ?? ''))
  return newest.find((item) => item.status === 'active') ?? newest[0]
}

export interface PriceEstimate {
  price: Price
  qty: number
  base: Money
  extra: Money
  total: Money
}

// 周期价 × 数量 + 选项月差价 × 周期月数 × 数量 + 初装费 × 数量（不含优惠码）
export function estimatePrice(
  product: Product | null | undefined,
  cycle: BillingCycle | null | undefined,
  options: Record<string, string>,
  qty: number,
): PriceEstimate | null {
  const price = cycle ? (product?.prices ?? []).find((item) => item.cycle === cycle) : undefined
  if (!product || !cycle || !price) return null
  const currency = price.amount.currency
  const count = qty > 0 ? qty : 1
  let deltaMonthly = 0
  for (const option of product.options ?? []) {
    const choice = option.choices.find((item) => item.value === options[option.key])
    if (choice) deltaMonthly += choice.delta_monthly.cents
  }
  const base = price.amount.cents * count
  const extra = deltaMonthly * cycleMonths[cycle] * count
  return {
    price,
    qty: count,
    base: { cents: base, currency },
    extra: { cents: extra, currency },
    total: { cents: base + extra + price.setup.cents * count, currency },
  }
}
