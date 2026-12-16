// 商家标签：内置标签按组归类（资历 / 口碑与风险 / 背景 / 抢购 / 线路），附 NodeSeek 社区的说法；
// 站点里存内置键（如 lingche），也可以存任意自定义文字（显示为灰色）。
import type { Site } from '@/api/types'

export interface SiteTagDef {
  key: string
  label: string
  group: string
  /** 悬停说明 */
  hint: string
  /** 主色：文字与描边，底色取其浅色 */
  color: string
  emoji?: string
}

export interface SiteTagGroup {
  key: string
  label: string
}

export const SITE_TAG_GROUPS: SiteTagGroup[] = [
  { key: 'tier', label: '资历' },
  { key: 'risk', label: '口碑与风险' },
  { key: 'origin', label: '背景' },
  { key: 'market', label: '抢购' },
  { key: 'network', label: '线路' },
]

export const SITE_TAGS: SiteTagDef[] = [
  // 资历
  { key: 'giant', group: 'tier', label: '顶级大厂', emoji: '👑', color: '#b8860b', hint: '规模大、自营机房 / 网络，口碑多年稳定，如 DMIT、netcup 这一档' },
  { key: 'veteran', group: 'tier', label: '老牌', color: '#2f6fd6', hint: '运营多年，经历过几轮黑五和跑路潮还在，续费稳定' },
  { key: 'new', group: 'tier', label: '新商家', emoji: '🌱', color: '#1a9e8f', hint: '刚开张或「新商家首发」不久，还在观察期，先小额、短周期' },
  {
    key: 'lingche',
    group: 'tier',
    label: '灵车',
    emoji: '🚐',
    color: '#8b3fd9',
    hint: 'NS 梗：价格低到离谱、配置激进，随时可能「漂移」（跑路）。上车即玩具鸡，月付为主、别放重要数据，做好随时下车的准备',
  },
  // 口碑与风险
  { key: 'runaway-risk', group: 'risk', label: '跑路风险', emoji: '⚠️', color: '#d03050', hint: '论坛有跑路 / 失联传闻，或面板、工单长时间无响应；别囤年付' },
  { key: 'oversold', group: 'risk', label: '超售', color: '#d9822b', hint: '母鸡塞得满，高峰期 CPU / IO / 带宽波动大' },
  { key: 'strict-risk', group: 'risk', label: '风控严', color: '#c0392b', hint: '实名 / KYC、IP 定位、滥用秒封，注册和下单容易被拒' },
  { key: 'good-support', group: 'risk', label: '售后好', color: '#18a058', hint: '工单响应快、问题处理靠谱' },
  { key: 'slow-support', group: 'risk', label: '工单慢', color: '#8a8f99', hint: '工单回复慢或爱踢皮球' },
  // 背景
  { key: 'cn-owned', group: 'origin', label: '国人商家', color: '#e05a47', hint: '国人团队运营，中文工单、支付宝友好' },
  { key: 'foreign', group: 'origin', label: '外商', color: '#3d7bd9', hint: '海外团队运营，通常更正规，中文支持有限' },
  { key: 'indie', group: 'origin', label: '个人商家', color: '#9a6b3f', hint: '一人或小作坊运营（二道贩子 / 转售常见），灵活但抗风险弱' },
  // 抢购
  { key: 'sellout', group: 'market', label: '秒没', emoji: '⚡', color: '#e8590c', hint: '补货几秒到几分钟就售罄，必须开自动锁单' },
  { key: 'heirloom', group: 'market', label: '传家宝', emoji: '💎', color: '#0c8599', hint: '老套餐续费同价、市场溢价，买到就长期留着' },
  { key: 'flash-sale', group: 'market', label: '限量活动', color: '#c2255c', hint: '节日 / 黑五限量开抢，平时很少放货' },
  { key: 'cheap', group: 'market', label: '性价比', color: '#5c940d', hint: '同配置价格明显低于市场' },
  // 线路
  { key: 'cn-optimized', group: 'network', label: '三网优化', color: '#1971c2', hint: 'CN2 GIA / 9929 / CMIN2 等回国优化线路' },
  { key: 'residential', group: 'network', label: '家宽', emoji: '🏠', color: '#7048e8', hint: '住宅宽带 / 原生 IP，解锁流媒体与风控友好' },
  { key: 'big-bandwidth', group: 'network', label: '大带宽', color: '#0b7285', hint: '大带宽或大流量 / 不限流量' },
]

const byKey = new Map(SITE_TAGS.map((tag) => [tag.key, tag]))
const order = new Map(SITE_TAGS.map((tag, index) => [tag.key, index]))

/** 自定义标签的统一外观 */
const CUSTOM_COLOR = '#808080'

export function siteTagDef(key: string): SiteTagDef {
  return byKey.get(key) ?? { key, label: key, group: 'custom', hint: '自定义标签', color: CUSTOM_COLOR }
}

export const isBuiltinTag = (key: string): boolean => byKey.has(key)

/** 按内置顺序排列，自定义的排在后面（保持原顺序） */
export function sortTags(tags: string[] | undefined): string[] {
  return [...(tags ?? [])].sort((a, b) => (order.get(a) ?? 999) - (order.get(b) ?? 999))
}

/** naive-ui NTag 的 color 属性：浅底（10% 不透明度）、主色文字与描边，深浅主题通用 */
export function tagColor(key: string): { color: string; textColor: string; borderColor: string } {
  const color = siteTagDef(key).color
  return { color: `${color}1a`, textColor: color, borderColor: `${color}55` }
}

export const tagText = (key: string): string => {
  const def = siteTagDef(key)
  return def.emoji ? `${def.emoji} ${def.label}` : def.label
}

/** 所有站点里出现过的标签 → 站点数 */
export function tagCounts(sites: Site[]): Map<string, number> {
  const counts = new Map<string, number>()
  for (const site of sites) for (const tag of new Set(site.tags ?? [])) counts.set(tag, (counts.get(tag) ?? 0) + 1)
  return counts
}

/** 站点是否命中所选标签：all=全部包含，否则任一 */
export function matchTags(site: Site, selected: string[], all: boolean): boolean {
  if (selected.length === 0) return true
  const tags = site.tags ?? []
  return all ? selected.every((tag) => tags.includes(tag)) : selected.some((tag) => tags.includes(tag))
}

// type 而不是 interface：naive-ui 的选项类型要求可索引（interface 没有隐式索引签名）
export type TagOptionGroup = {
  type: 'group'
  key: string
  label: string
  children: { label: string; value: string; hint: string }[]
}

/** 分组下拉选项：内置标签全部列出（label 带计数可选），extra 里的自定义标签单独一组 */
export function tagSelectOptions(extra: Iterable<string>, counts?: Map<string, number>): TagOptionGroup[] {
  const label = (key: string) => {
    const count = counts?.get(key)
    return count ? `${tagText(key)}（${count}）` : tagText(key)
  }
  const groups: TagOptionGroup[] = SITE_TAG_GROUPS.map((group) => ({
    type: 'group',
    key: group.key,
    label: group.label,
    children: SITE_TAGS.filter((tag) => tag.group === group.key).map((tag) => ({ label: label(tag.key), value: tag.key, hint: tag.hint })),
  }))
  const custom = [...new Set(extra)].filter((key) => !isBuiltinTag(key)).sort()
  if (custom.length) {
    groups.push({ type: 'group', key: 'custom', label: '自定义', children: custom.map((key) => ({ label: label(key), value: key, hint: '自定义标签' })) })
  }
  return groups
}
