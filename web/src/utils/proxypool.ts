// 代理订阅 / 节点的展示与筛选工具
import type { ProxyNode, ProxyNodeTest, ProxyTraffic } from '@/api/types'
import type { TagType } from './labels'

export const MANUAL_SOURCE = 'manual'

// 字节数 → 1.5 GB / 300 MB；1024 进制，与机场面板一致
export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  let value = bytes
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit += 1
  }
  const text = value >= 100 || unit === 0 ? Math.round(value).toString() : value.toFixed(1).replace(/\.0$/, '')
  return `${text} ${units[unit]}`
}

// 订阅流量：「已用 120 GB / 500 GB（24%）」；total 为 0 时只显示已用
export function trafficText(traffic: ProxyTraffic): string {
  const used = traffic.upload + traffic.download
  if (traffic.total <= 0) return `已用 ${formatBytes(used)}`
  const percent = Math.min(100, Math.round((used / traffic.total) * 100))
  return `已用 ${formatBytes(used)} / ${formatBytes(traffic.total)}（${percent}%）`
}

export function trafficPercent(traffic: ProxyTraffic): number | null {
  if (traffic.total <= 0) return null
  return Math.min(100, Math.round(((traffic.upload + traffic.download) / traffic.total) * 100))
}

// 到期时间：「2027-01-05 到期（19 天后）」/「已过期」；expire 为 0 表示长期有效
export function expiryText(expire: number, now: number = Date.now()): { text: string; type: TagType } | null {
  if (!expire) return null
  const ms = expire * 1000
  const date = new Date(ms)
  const day = `${date.getFullYear()}-${String(date.getMonth() + 1).padStart(2, '0')}-${String(date.getDate()).padStart(2, '0')}`
  const days = Math.floor((ms - now) / 86_400_000)
  if (ms <= now) return { text: `${day} 已过期`, type: 'error' }
  if (days < 1) return { text: `${day} 到期（不足 1 天）`, type: 'error' }
  return { text: `${day} 到期（${days} 天后）`, type: days <= 7 ? 'warning' : 'default' }
}

// 节点测试结果标签：「123ms · 1.2.3.4 · HK」/ 错误
export function nodeTestText(test: ProxyNodeTest): string {
  if (!test.ok) return test.error || '失败'
  return [test.ms !== undefined ? `${test.ms}ms` : '', test.ip, test.loc].filter(Boolean).join(' · ')
}

export function nodeTestType(test: ProxyNodeTest): TagType {
  if (!test.ok) return 'error'
  if (test.ms !== undefined && test.ms >= 800) return 'warning'
  return 'success'
}

export interface NodeFilter {
  /** 订阅 ID / manual，空为全部 */
  source: string
  /** 匹配名称、地址、类型 */
  keyword: string
  /** 按延迟排序（可用的在前，失败与未测在后） */
  byLatency: boolean
}

export function filterNodes(nodes: readonly ProxyNode[], filter: NodeFilter): ProxyNode[] {
  const keyword = filter.keyword.trim().toLowerCase()
  const list = nodes.filter((node) => {
    if (filter.source && node.source !== filter.source) return false
    if (!keyword) return true
    return [node.name, node.server, node.type, String(node.port), node.source_name].some((text) => text.toLowerCase().includes(keyword))
  })
  if (!filter.byLatency) return list
  const rank = (node: ProxyNode): number => {
    if (!node.test) return Number.MAX_SAFE_INTEGER
    if (!node.test.ok) return Number.MAX_SAFE_INTEGER - 1
    return node.test.ms ?? Number.MAX_SAFE_INTEGER - 2
  }
  return [...list].sort((a, b) => rank(a) - rank(b))
}

// 来源筛选项：按节点出现顺序列出订阅与手动导入，附节点数
export function nodeSources(nodes: readonly ProxyNode[]): { label: string; value: string }[] {
  const counts = new Map<string, { name: string; count: number }>()
  for (const node of nodes) {
    const entry = counts.get(node.source)
    if (entry) entry.count += 1
    else counts.set(node.source, { name: node.source === MANUAL_SOURCE ? '手动导入' : node.source_name || node.source, count: 1 })
  }
  return [...counts.entries()].map(([value, { name, count }]) => ({ label: `${name}（${count}）`, value }))
}
