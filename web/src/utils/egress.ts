// 出口：直连是内置出口（ID 为 direct），与登记的代理一样参与优先级排序与回退
import type { SelectOption } from 'naive-ui'
import type { EgressProxy } from '@/api/types'

export const DIRECT_EGRESS_ID = 'direct'
export const DIRECT_EGRESS_LABEL = '直连'

// 优先级选择框的选项：直连 + 已登记代理（停用的不可选）
export function egressOptions(proxies: readonly EgressProxy[]): SelectOption[] {
  return [
    { label: '直连（本服务器出口）', value: DIRECT_EGRESS_ID },
    ...proxies
      .filter((proxy) => proxy.id)
      .map((proxy) => ({ label: proxy.name || proxy.id, value: proxy.id, disabled: !proxy.enabled })),
  ]
}

export function egressLabel(id: string, proxies: readonly EgressProxy[]): string {
  if (id === DIRECT_EGRESS_ID) return DIRECT_EGRESS_LABEL
  return proxies.find((proxy) => proxy.id === id)?.name || id
}

export interface EgressAssignment {
  accountId: string
  egressId: string
  egressLabel: string
}

export interface EgressDistribution {
  pool: string[]
  assignments: EgressAssignment[]
  summary: string
}

// 解析实际生效的出口池（与后端 clientForEgress 对齐）：首选 → 站点出口 → 全局默认 → 直连，剔除已停用代理
export function resolveEffectiveEgressPool(
  preferred: readonly string[] | undefined,
  siteEgress: readonly string[] | undefined,
  defaultEgress: readonly string[] | undefined,
  proxies: readonly EgressProxy[],
): string[] {
  const enabled = new Set<string>([DIRECT_EGRESS_ID, ...proxies.filter((p) => p.enabled && p.id).map((p) => p.id)])
  const filterUsable = (list: readonly string[] | undefined): string[] => {
    const out: string[] = []
    const seen = new Set<string>()
    for (const id of list ?? []) {
      const trimmed = id.trim()
      if (!trimmed || seen.has(trimmed) || !enabled.has(trimmed)) continue
      seen.add(trimmed)
      out.push(trimmed)
    }
    return out
  }
  const preferredPool = filterUsable(preferred)
  if (preferredPool.length > 0) return preferredPool
  const sitePool = filterUsable(siteEgress)
  if (sitePool.length > 0) return sitePool
  const defaultPool = filterUsable(defaultEgress)
  if (defaultPool.length > 0) return defaultPool
  return [DIRECT_EGRESS_ID]
}

// 预览多账号并行时的主出口分配（与后端 rotateRoutes(usable, i) 一致）：
// 代理数 >= 账号数时 1 对 1 独立出口；少于账号数时均匀轮询分配
export function assignEgressPreview(
  accountIds: readonly string[],
  preferred: readonly string[] | undefined,
  siteEgress: readonly string[] | undefined,
  defaultEgress: readonly string[] | undefined,
  proxies: readonly EgressProxy[],
): EgressDistribution {
  const pool = resolveEffectiveEgressPool(preferred, siteEgress, defaultEgress, proxies)
  const assignments: EgressAssignment[] = accountIds.map((accountId, index) => {
    const egressId = pool[index % pool.length] ?? DIRECT_EGRESS_ID
    return { accountId, egressId, egressLabel: egressLabel(egressId, proxies) }
  })
  const n = accountIds.length
  const m = pool.length
  let summary = ''
  if (n > 1) {
    if (m >= n) {
      summary = `${n} 路并行 · 1 对 1 独立出口`
    } else if (m === 1) {
      summary = `${n} 路并行 · 共用出口「${egressLabel(pool[0] ?? DIRECT_EGRESS_ID, proxies)}」`
    } else {
      const minPer = Math.floor(n / m)
      const maxPer = Math.ceil(n / m)
      const perText = minPer === maxPer ? `每口 ${minPer} 号` : `每口 ${minPer}~${maxPer} 号`
      summary = `${n} 路并行 · ${m} 个出口均匀分配（${perText}）`
    }
  }
  return { pool, assignments, summary }
}

// 新代理的 8 位十六进制 ID，避开已有 ID 与 direct。
// 不用 crypto.randomUUID：它只在安全上下文（HTTPS / localhost）可用，而管理界面可能经内网 HTTP 访问
export function newEgressId(proxies: readonly EgressProxy[], random: () => string = randomHex8): string {
  const taken = new Set([DIRECT_EGRESS_ID, ...proxies.map((proxy) => proxy.id)])
  let id = random()
  while (taken.has(id)) id = random()
  return id
}

function randomHex8(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(4)), (byte) => byte.toString(16).padStart(2, '0')).join('')
}
