// 站点可用性（SLA）：状态配色与文案、失败原因中文名、排序与汇总
import type { SiteSla, SlaBucket, SlaState } from '@/api/types'
import { formatSpan } from './stockHistory'

export interface StateMeta {
  label: string
  color: string
  /** 图例说明 */
  hint: string
}

/** 状态配色：语义色固定，深浅主题下都可辨认；无数据用中性灰 */
export const SLA_STATES: Record<SlaState, StateMeta> = {
  up: { label: '正常', color: '#18a058', hint: '轮询经首选出口一次成功' },
  degraded: { label: '降级', color: '#d8b62a', hint: '拿到了数据，但靠备用出口、重试，或部分数据缺失；也含时段内合计不到 2 分钟的短暂失败' },
  partial: { label: '部分不可用', color: '#f0883e', hint: '时段内失败合计 ≥ 2 分钟，但不到一半时间' },
  down: { label: '不可用', color: '#d03050', hint: '轮询失败，库存停在上次成功时；时段内过半时间如此' },
  paused: { label: '已停用', color: 'rgba(100, 140, 200, 0.4)', hint: '站点被手动停用，不计入可用率' },
  nodata: { label: '无数据', color: 'rgba(128, 128, 128, 0.22)', hint: '没有轮询记录：服务没在运行、调度卡住，或还没开始记录' },
}
export const LEGEND_ORDER: SlaState[] = ['up', 'degraded', 'partial', 'down', 'paused', 'nodata']

/** 失败分类键 → 中文；降级原因本身就是中文，原样显示 */
const REASONS: Record<string, string> = {
  cooling: '出口全部冷却',
  rate_limited: '被限流',
  blocked: '反爬拦截',
  challenge: '人机质询未通过',
  session: '登录失效',
  timeout: '超时',
  http_5xx: '站点 5xx',
  http_4xx: '站点 4xx',
  network: '网络错误',
  error: '解析 / 其它错误',
}
export const reasonLabel = (key: string | undefined): string => (key ? (REASONS[key] ?? key) : '')

/** 可用率文本：99.95% 以上保留两位，其余一位；无数据为 — */
export function pctText(value: number | undefined | null): string {
  if (value == null) return '—'
  if (value >= 99.95 && value < 100) return `${value.toFixed(2)}%`
  return `${value.toFixed(value === 100 ? 0 : 1)}%`
}

/** 可用率颜色：≥99.5 绿，≥95 黄，≥90 橙，其余红 */
export function uptimeColor(value: number | undefined | null): string {
  if (value == null) return SLA_STATES.nodata.color
  if (value >= 99.5) return SLA_STATES.up.color
  if (value >= 95) return SLA_STATES.degraded.color
  if (value >= 90) return SLA_STATES.partial.color
  return SLA_STATES.down.color
}

export const secText = (sec: number): string => (sec > 0 ? formatSpan(sec * 1000) : '0')

/** 时间桶提示的分项（只列非零项） */
export function bucketParts(bucket: SlaBucket): string[] {
  const parts: string[] = []
  if (bucket.down_sec) parts.push(`不可用 ${secText(bucket.down_sec)}`)
  if (bucket.degraded_sec) parts.push(`降级 ${secText(bucket.degraded_sec)}`)
  if (bucket.up_sec) parts.push(`正常 ${secText(bucket.up_sec)}`)
  if (bucket.paused_sec) parts.push(`停用 ${secText(bucket.paused_sec)}`)
  if (bucket.nodata_sec) parts.push(`无数据 ${secText(bucket.nodata_sec)}`)
  return parts
}

const SEVERITY: Record<string, number> = { down: 0, degraded: 1, nodata: 2, up: 3, paused: 4 }

export type SlaSort = 'issues' | 'uptime' | 'name'

/** 问题优先：当前不可用 → 降级 → 无数据 → 正常，同组按可用率升序；可用率：升序；名称：字母序 */
export function sortSites(sites: SiteSla[], sort: SlaSort): SiteSla[] {
  const uptime = (site: SiteSla) => site.uptime ?? 101
  const byName = (a: SiteSla, b: SiteSla) => a.name.localeCompare(b.name)
  return [...sites].sort((a, b) => {
    if (sort === 'name') return byName(a, b)
    if (sort === 'issues') {
      const diff = (SEVERITY[a.state] ?? 9) - (SEVERITY[b.state] ?? 9)
      if (diff) return diff
    }
    return uptime(a) - uptime(b) || byName(a, b)
  })
}

/** 站点是否值得关注：当前异常，或窗口内有失败 / 降级 */
export const hasIssues = (site: SiteSla): boolean =>
  site.state === 'down' || site.state === 'degraded' || site.down_sec > 0 || site.degraded_sec > 0

export interface SlaSummary {
  sites: number
  down: number
  degraded: number
  /** 所有站点按时长加权的可用率 */
  uptime?: number
  downSec: number
  outages: number
  polls: number
  failed: number
}

export function summarize(sites: SiteSla[]): SlaSummary {
  let covered = 0
  let available = 0
  const summary: SlaSummary = { sites: sites.length, down: 0, degraded: 0, downSec: 0, outages: 0, polls: 0, failed: 0 }
  for (const site of sites) {
    if (site.state === 'down') summary.down++
    if (site.state === 'degraded') summary.degraded++
    covered += site.up_sec + site.degraded_sec + site.down_sec
    available += site.up_sec + site.degraded_sec
    summary.downSec += site.down_sec
    summary.outages += site.outages
    summary.polls += site.polls
    summary.failed += site.failed
  }
  if (covered > 0) summary.uptime = (available / covered) * 100
  return summary
}
