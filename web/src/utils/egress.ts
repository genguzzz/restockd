// 出口：直连是内置出口（ID 为 direct），与自建代理、订阅节点、订阅整组一样参与优先级排序与回退。
// 可选出口列表来自 GET /api/egress（见 useEgressExits），这里只放纯函数
import type { SelectGroupOption, SelectOption } from 'naive-ui'
import type { EgressExit, EgressProxy } from '@/api/types'

export const DIRECT_EGRESS_ID = 'direct'
export const DIRECT_EGRESS_LABEL = '直连'
export const MANUAL_NODE_GROUP_LABEL = '手动导入节点'

const directExit: EgressExit = { id: DIRECT_EGRESS_ID, name: DIRECT_EGRESS_LABEL, kind: 'direct', enabled: true }

// 保证直连在列表里（后端总会返回；接口尚未加载时也能显示直连）
function withDirect(exits: readonly EgressExit[]): EgressExit[] {
  return exits.some((exit) => exit.id === DIRECT_EGRESS_ID) ? [...exits] : [directExit, ...exits]
}

// 自建代理在设置表单里可能尚未保存：用表单里的代理替换列表中的 proxy 出口，保持其余顺序
export function mergeProxyExits(exits: readonly EgressExit[], proxies: readonly EgressProxy[]): EgressExit[] {
  const proxyExits: EgressExit[] = proxies
    .filter((proxy) => proxy.id)
    .map((proxy) => ({ id: proxy.id, name: proxy.name, kind: 'proxy', enabled: proxy.enabled }))
  const rest = withDirect(exits).filter((exit) => exit.kind !== 'proxy')
  const directIndex = rest.findIndex((exit) => exit.kind === 'direct')
  return [...rest.slice(0, directIndex + 1), ...proxyExits, ...rest.slice(directIndex + 1)]
}

function optionLabel(exit: EgressExit): string {
  if (exit.kind === 'direct') return '直连（本服务器出口）'
  if (exit.kind === 'group') return `整组：${exit.group_name || exit.name || exit.id}（自动换节点）`
  return exit.name || exit.id
}

// 优先级选择框的分组选项：直连 / 自建代理 / 每个订阅（首项为整组）/ 手动导入节点；停用的出口不可选
export function egressOptions(exits: readonly EgressExit[]): (SelectOption | SelectGroupOption)[] {
  interface Bucket {
    key: string
    label: string
    children: SelectOption[]
  }
  const buckets: Bucket[] = []
  const bucket = (key: string, label: string): Bucket => {
    let found = buckets.find((item) => item.key === key)
    if (!found) {
      found = { key, label, children: [] }
      buckets.push(found)
    }
    return found
  }
  for (const exit of withDirect(exits)) {
    if (!exit.id) continue
    const option: SelectOption = { label: optionLabel(exit), value: exit.id, disabled: !exit.enabled }
    if (exit.kind === 'direct') bucket('direct', DIRECT_EGRESS_LABEL).children.push(option)
    else if (exit.kind === 'proxy') bucket('proxy', '自建代理').children.push(option)
    else if (exit.kind === 'group') bucket(`sub:${exit.group || exit.id}`, `订阅：${exit.group_name || exit.name || exit.id}`).children.push(option)
    else if (exit.group) bucket(`sub:${exit.group}`, `订阅：${exit.group_name || exit.group}`).children.push(option)
    else bucket('manual', MANUAL_NODE_GROUP_LABEL).children.push(option)
  }
  return buckets
    .filter((item) => item.children.length > 0)
    .map((item) => ({ type: 'group', key: item.key, label: item.label, children: item.children }))
}

// 出口的简短显示名（标签、预览用）；未知 ID 原样返回
export function egressLabel(id: string, exits: readonly EgressExit[]): string {
  if (id === DIRECT_EGRESS_ID) return DIRECT_EGRESS_LABEL
  const exit = exits.find((item) => item.id === id)
  if (!exit) return id
  if (exit.kind === 'group') return `${exit.group_name || exit.name || id}（整组）`
  return exit.name || id
}

// 可单独分给一个账号的出口：已启用的自建代理与节点（不含直连、整组）
export function assignableExitIds(exits: readonly EgressExit[]): string[] {
  return exits.filter((exit) => exit.enabled && exit.id && (exit.kind === 'proxy' || exit.kind === 'node')).map((exit) => exit.id)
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

// 解析实际生效的出口池（与后端 clientForEgress 对齐）：首选 → 站点出口 → 全局默认 → 直连，剔除已停用 / 不存在的出口。
// 整组出口在后端展开为其已启用节点，这里视为一个出口
export function resolveEffectiveEgressPool(
  preferred: readonly string[] | undefined,
  siteEgress: readonly string[] | undefined,
  defaultEgress: readonly string[] | undefined,
  exits: readonly EgressExit[],
): string[] {
  const enabled = new Set<string>([DIRECT_EGRESS_ID, ...exits.filter((exit) => exit.enabled && exit.id).map((exit) => exit.id)])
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
// 出口数 >= 账号数时 1 对 1 独立出口；少于账号数时均匀轮询分配
export function assignEgressPreview(
  accountIds: readonly string[],
  preferred: readonly string[] | undefined,
  siteEgress: readonly string[] | undefined,
  defaultEgress: readonly string[] | undefined,
  exits: readonly EgressExit[],
): EgressDistribution {
  const pool = resolveEffectiveEgressPool(preferred, siteEgress, defaultEgress, exits)
  const assignments: EgressAssignment[] = accountIds.map((accountId, index) => {
    const egressId = pool[index % pool.length] ?? DIRECT_EGRESS_ID
    return { accountId, egressId, egressLabel: egressLabel(egressId, exits) }
  })
  const n = accountIds.length
  const m = pool.length
  let summary = ''
  if (n > 1) {
    if (m >= n) {
      summary = `${n} 路并行 · 1 对 1 独立出口`
    } else if (m === 1) {
      summary = `${n} 路并行 · 共用出口「${egressLabel(pool[0] ?? DIRECT_EGRESS_ID, exits)}」`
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
