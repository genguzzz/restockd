<script setup lang="ts">
// 可用性：各站点整站轮询的 SLA。每次轮询记一条，按时间加权还原成状态时间线，切成时间桶显示；
// 区分 正常 / 降级（拿到数据但靠备用出口、重试或缺部分数据）/ 部分不可用 / 不可用 / 无数据。
// 点站点看细粒度条带、事件、失败原因、出口分布与异常轮询明细。时间范围与选中站点同步到地址栏。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import {
  NButton,
  NCard,
  NDrawer,
  NDrawerContent,
  NEmpty,
  NIcon,
  NInput,
  NRadioButton,
  NRadioGroup,
  NSelect,
  NSpin,
  NSwitch,
  NTag,
  NText,
  NTooltip,
  useThemeVars,
} from 'naive-ui'
import { InformationCircleOutline, RefreshOutline, SearchOutline } from '@vicons/ionicons5'
import { publicApi, slaApi } from '@/api'
import { authed } from '@/composables/useAuth'
import type { SiteSla, SlaReport } from '@/api/types'
import { useAction } from '@/composables/useAsync'
import { useIsMobile } from '@/composables/useIsMobile'
import { onLive } from '@/composables/useLive'
import { formatDateTime, formatInterval, timeAgo } from '@/utils/format'
import { siteAdminLink, siteProductsLink } from '@/utils/links'
import { formatSpan } from '@/utils/stockHistory'
import {
  hasIssues,
  LEGEND_ORDER,
  pctText,
  reasonLabel,
  secText,
  SLA_STATES,
  sortSites,
  summarize,
  uptimeColor,
  type SlaSort,
} from '@/utils/sla'
import SlaBars from '@/components/charts/SlaBars.vue'
import PageHeader from '@/components/PageHeader.vue'
import { hm, md, parts } from '@/utils/tz'

const RANGES = [
  { key: '24h', label: '24 小时', hours: 24 },
  { key: '72h', label: '72 小时', hours: 72 },
  { key: '7d', label: '7 天', hours: 168 },
] as const
type RangeKey = (typeof RANGES)[number]['key']
const SORTS: { label: string; value: SlaSort }[] = [
  { label: '问题优先', value: 'issues' },
  { label: '可用率从低到高', value: 'uptime' },
  { label: '按名称', value: 'name' },
]

const route = useRoute()
const router = useRouter()
const act = useAction()
const vars = useThemeVars()
const isMobile = useIsMobile()

const queryText = (key: string) => (typeof route.query[key] === 'string' ? (route.query[key] as string) : '')
const range = ref<RangeKey>((RANGES.find((item) => item.key === queryText('range'))?.key ?? '72h') as RangeKey)
const selectedId = ref(queryText('site'))
const sort = ref<SlaSort>('issues')
const onlyIssues = ref(false)
const keyword = ref('')
watch([range, selectedId], () => {
  const query: Record<string, string> = {}
  if (range.value !== '72h') query.range = range.value
  if (selectedId.value) query.site = selectedId.value
  void router.replace({ query })
})
const hours = computed(() => RANGES.find((item) => item.key === range.value)!.hours)
// 列表：桌面 72 根（72 小时一小时一根），手机 36 根；详情：桌面 288 根，手机 144 根
const listBuckets = computed(() => (isMobile.value ? 36 : 72))
const detailBuckets = computed(() => (isMobile.value ? 144 : 288))

// ---- 数据 ----
// 访客走公开接口：不含出口名与内部地址
const visitor = computed(() => authed.value !== true)
const fetchReport = (query: { hours: number; buckets: number; site_id?: string }) => (visitor.value ? publicApi.sla(query) : slaApi.report(query))
const report = ref<SlaReport | null>(null)
const loading = ref(false)
let seq = 0
async function load(): Promise<void> {
  const current = ++seq
  loading.value = true
  const result = await act(() => fetchReport({ hours: hours.value, buckets: listBuckets.value }))
  if (current !== seq) return
  loading.value = false
  if (result) report.value = result
}
watch([hours, listBuckets, visitor], () => void load(), { immediate: true })

const detail = ref<SlaReport | null>(null)
const detailLoading = ref(false)
let detailSeq = 0
async function loadDetail(): Promise<void> {
  const siteId = selectedId.value
  if (!siteId) {
    detail.value = null
    return
  }
  const current = ++detailSeq
  detailLoading.value = true
  const result = await act(() => fetchReport({ hours: hours.value, buckets: detailBuckets.value, site_id: siteId }))
  if (current !== detailSeq) return
  detailLoading.value = false
  detail.value = result ?? null
}
watch([selectedId, hours, detailBuckets, visitor], () => void loadDetail(), { immediate: true })

// 每轮轮询都会推送站点状态（几十个站点约每秒一次）：合并 60 秒内的推送静默刷新；另外每分钟刷新一次
let reloadTimer: ReturnType<typeof setTimeout> | null = null
const reloadSoon = () => {
  if (reloadTimer) return
  reloadTimer = setTimeout(() => {
    reloadTimer = null
    void load()
    if (selectedId.value) void loadDetail()
  }, 60_000)
}
onLive('site', reloadSoon)
const clock = setInterval(reloadSoon, 60_000)
onBeforeUnmount(() => {
  clearInterval(clock)
  if (reloadTimer) clearTimeout(reloadTimer)
})
const refresh = () => {
  void load()
  if (selectedId.value) void loadDetail()
}

// ---- 列表 ----
const allSites = computed(() => report.value?.sites ?? [])
const visibleSites = computed(() => {
  const words = keyword.value.trim().toLowerCase().split(/\s+/).filter(Boolean)
  const filtered = allSites.value.filter(
    (site) =>
      (!onlyIssues.value || hasIssues(site)) &&
      words.every((word) => `${site.name} ${site.site_id} ${site.kind}`.toLowerCase().includes(word)),
  )
  return sortSites(filtered, sort.value)
})
const summary = computed(() => summarize(allSites.value))
const kpis = computed(() => {
  const s = summary.value
  return [
    { key: 'uptime', label: '整体可用率', value: pctText(s.uptime), color: uptimeColor(s.uptime), sub: `${s.sites} 个站点，按时长加权`, hint: '（正常 + 降级）÷ 有数据时长；无数据时段不计入' },
    { key: 'down', label: '当前不可用', value: String(s.down), color: s.down ? SLA_STATES.down.color : undefined, sub: s.down ? '最近一轮轮询失败' : '全部能拿到数据' },
    { key: 'degraded', label: '当前降级', value: String(s.degraded), color: s.degraded ? SLA_STATES.degraded.color : undefined, sub: '靠备用出口 / 重试 / 缺数据' },
    { key: 'outages', label: '中断', value: `${s.outages} 次`, sub: s.downSec ? `累计 ${secText(s.downSec)}` : '无' },
    { key: 'polls', label: '轮询', value: s.polls.toLocaleString(), sub: s.polls ? `失败 ${s.failed} 次 · ${((s.failed / s.polls) * 100).toFixed(1)}%` : '' },
  ]
})

const now = ref(Date.now())
watch(report, () => (now.value = Date.now()))
const pad = (n: number) => String(n).padStart(2, '0')
function axisTicks(r: SlaReport | null): string[] {
  if (!r) return []
  const since = new Date(r.since).getTime()
  const until = new Date(r.until).getTime()
  const span = until - since
  return Array.from({ length: 5 }, (_, i) => {
    const d = new Date(since + (span * i) / 4)
    return span <= 2 * 86400_000 ? hm(d) : `${md(d)} ${pad(parts(d).hour)}时`
  })
}
const ticks = computed(() => axisTicks(report.value))
const stepText = computed(() => (report.value ? formatInterval(report.value.step_sec) : ''))

function stateLine(site: SiteSla): string {
  const since = site.state_since ? `${timeAgo(site.state_since, now.value).replace('前', '')}` : ''
  switch (site.state) {
    case 'down':
      return `不可用 ${since}${site.state_reason ? ` · ${reasonLabel(site.state_reason)}` : ''}`
    case 'degraded':
      return `降级 ${since}${site.state_reason ? ` · ${site.state_reason}` : ''}`
    case 'paused':
      return `已停用 ${since}`
    case 'nodata':
      return site.enabled ? '暂无数据' : '已停用'
    default:
      return `正常 ${since}`
  }
}

// ---- 详情 ----
const selected = computed(() => detail.value?.sites[0] ?? allSites.value.find((site) => site.site_id === selectedId.value) ?? null)
const detailTicks = computed(() => axisTicks(detail.value))
const drawerOpen = computed({
  get: () => !!selectedId.value,
  set: (open: boolean) => {
    if (!open) selectedId.value = ''
  },
})
const detailKpis = computed(() => {
  const site = selected.value
  if (!site) return []
  return [
    { label: '可用率', value: pctText(site.uptime), color: uptimeColor(site.uptime), sub: '（正常 + 降级）÷ 有数据时长' },
    { label: '完全正常', value: pctText(site.healthy), sub: `降级 ${secText(site.degraded_sec)}` },
    { label: '不可用', value: secText(site.down_sec), color: site.down_sec ? SLA_STATES.down.color : undefined, sub: `${site.outages} 次中断` },
    { label: '轮询', value: `${site.polls}`, sub: `失败 ${site.failed} · 降级 ${site.degraded}` },
    { label: '耗时 P50 / P95', value: site.polls ? `${(site.latency_p50_ms / 1000).toFixed(1)}s` : '—', sub: site.polls ? `P95 ${(site.latency_p95_ms / 1000).toFixed(1)}s` : '' },
    { label: '数据覆盖', value: pctText(site.coverage), sub: site.paused_sec ? `停用 ${secText(site.paused_sec)}（不计入）` : site.challenges ? `过质询 ${site.challenges} 次` : `间隔 ${formatInterval(site.interval_sec)}` },
  ]
})
const incidentDuration = (start: string, end: string) => formatSpan(new Date(end).getTime() - new Date(start).getTime())
const shortTime = (value: string) => formatDateTime(value).slice(5, 16)
</script>

<template>
  <div class="page sla">
    <page-header title="可用性" subtitle="各站点整站轮询的成功情况，每轮记录、按时长加权；不可用时库存停在上次成功时">
      <n-radio-group v-model:value="range" size="small">
        <n-radio-button v-for="item in RANGES" :key="item.key" :value="item.key">{{ item.label }}</n-radio-button>
      </n-radio-group>
      <n-button size="small" :loading="loading" @click="refresh">
        <template #icon><n-icon :component="RefreshOutline" /></template>
        刷新
      </n-button>
    </page-header>

    <n-spin :show="loading && !report">
      <div class="kpis">
        <div v-for="kpi in kpis" :key="kpi.key" class="kpi" :style="{ background: vars.cardColor, borderColor: vars.dividerColor }">
          <div class="kpi-label" :style="{ color: vars.textColor3 }">
            {{ kpi.label }}
            <n-tooltip v-if="kpi.hint">
              <template #trigger><n-icon :component="InformationCircleOutline" /></template>
              {{ kpi.hint }}
            </n-tooltip>
          </div>
          <div class="kpi-value" :style="{ color: kpi.color }">{{ kpi.value }}</div>
          <div class="kpi-sub" :style="{ color: vars.textColor3 }">{{ kpi.sub || '&nbsp;' }}</div>
        </div>
      </div>

      <n-card size="small" class="board" :bordered="false" :style="{ background: vars.cardColor }">
        <div class="toolbar">
          <div class="legend">
            <n-tooltip v-for="state in LEGEND_ORDER" :key="state">
              <template #trigger>
                <span class="legend-item"><span class="swatch" :style="{ background: SLA_STATES[state].color }" />{{ SLA_STATES[state].label }}</span>
              </template>
              {{ SLA_STATES[state].hint }}
            </n-tooltip>
            <n-text depth="3" class="step">每格 {{ stepText }}</n-text>
          </div>
          <div class="controls">
            <n-input v-model:value="keyword" size="small" clearable placeholder="搜索站点" class="search">
              <template #prefix><n-icon :component="SearchOutline" /></template>
            </n-input>
            <n-select v-model:value="sort" size="small" :options="SORTS" class="sort" />
            <label class="switch"><n-switch v-model:value="onlyIssues" size="small" /><span>只看有问题</span></label>
          </div>
        </div>

        <n-empty v-if="report && visibleSites.length === 0" :description="allSites.length ? '没有匹配的站点' : '还没有轮询记录，站点轮询一轮后这里就会出现'" class="empty" />

        <div v-for="site in visibleSites" :key="site.site_id" class="row" :style="{ borderColor: vars.dividerColor }" @click="selectedId = site.site_id">
          <div class="info">
            <div class="name-line">
              <span class="status-dot" :class="{ pulse: site.state === 'down' }" :style="{ background: SLA_STATES[site.state].color }" />
              <span class="name" :title="site.name">{{ site.name }}</span>
              <n-tag v-if="!site.enabled" size="tiny" :bordered="false">停用</n-tag>
            </div>
            <div class="state-line" :style="{ color: site.state === 'up' ? vars.textColor3 : SLA_STATES[site.state].color }" :title="stateLine(site)">
              {{ stateLine(site) }}
            </div>
          </div>
          <sla-bars class="bars" selectable :buckets="site.buckets" :step-sec="report?.step_sec ?? 3600" />
          <div class="uptime">
            <div class="uptime-value" :style="{ color: uptimeColor(site.uptime) }">{{ pctText(site.uptime) }}</div>
            <div class="uptime-sub" :style="{ color: vars.textColor3 }">
              <template v-if="site.down_sec">断 {{ secText(site.down_sec) }}</template>
              <template v-else-if="site.degraded_sec">降级 {{ secText(site.degraded_sec) }}</template>
              <template v-else>{{ formatInterval(site.interval_sec) }}/轮</template>
            </div>
          </div>
        </div>

        <div v-if="visibleSites.length" class="row axis">
          <div class="info" />
          <div class="ticks" :style="{ color: vars.textColor3 }">
            <span v-for="(tick, index) in ticks" :key="index">{{ index === ticks.length - 1 ? '现在' : tick }}</span>
          </div>
          <div class="uptime" />
        </div>
      </n-card>
    </n-spin>

    <n-drawer v-model:show="drawerOpen" :width="isMobile ? '100%' : 760" placement="right">
      <n-drawer-content v-if="selected" :title="selected.name" closable :native-scrollbar="false">
        <n-spin :show="detailLoading && !detail">
          <div class="detail-state">
            <span class="status-dot big" :class="{ pulse: selected.state === 'down' }" :style="{ background: SLA_STATES[selected.state].color }" />
            <span>{{ stateLine(selected) }}</span>
            <n-text depth="3">
              · 上次成功 {{ timeAgo(selected.last_success, now) }} · {{ selected.kind }} · {{ formatInterval(selected.interval_sec) }}一轮
            </n-text>
          </div>
          <div class="detail-links">
            <router-link :to="siteProductsLink(selected.site_id)">查看这个站点的商品 →</router-link>
            <router-link v-if="!visitor" :to="siteAdminLink(selected.site_id)">站点设置</router-link>
          </div>

          <div class="kpis compact">
            <div v-for="kpi in detailKpis" :key="kpi.label" class="kpi" :style="{ background: vars.cardColor, borderColor: vars.dividerColor }">
              <div class="kpi-label" :style="{ color: vars.textColor3 }">{{ kpi.label }}</div>
              <div class="kpi-value" :style="{ color: kpi.color }">{{ kpi.value }}</div>
              <div class="kpi-sub" :style="{ color: vars.textColor3 }">{{ kpi.sub || '&nbsp;' }}</div>
            </div>
          </div>

          <h4>时间线 <n-text depth="3" class="hint">每格 {{ detail ? formatInterval(detail.step_sec) : '' }}</n-text></h4>
          <sla-bars v-if="detail" :buckets="selected.buckets" :step-sec="detail.step_sec" :height="40" />
          <div class="ticks detail-ticks" :style="{ color: vars.textColor3 }">
            <span v-for="(tick, index) in detailTicks" :key="index">{{ index === detailTicks.length - 1 ? '现在' : tick }}</span>
          </div>

          <div class="split">
            <div>
              <h4>失败 / 降级原因</h4>
              <n-text v-if="!selected.reasons.length" depth="3">无</n-text>
              <div v-for="reason in selected.reasons" :key="reason.key" class="count-row">
                <span class="count-key">{{ reasonLabel(reason.key) }}</span>
                <span class="count-bar"><span :style="{ width: `${(reason.count / selected.reasons[0].count) * 100}%`, background: vars.warningColor }" /></span>
                <span class="count-num">{{ reason.count }}</span>
              </div>
            </div>
            <div v-if="!visitor">
              <h4>成功所用出口</h4>
              <n-text v-if="!selected.routes.length" depth="3">无</n-text>
              <div v-for="item in selected.routes" :key="item.key" class="count-row">
                <span class="count-key">{{ item.key }}</span>
                <span class="count-bar"><span :style="{ width: `${(item.count / selected.routes[0].count) * 100}%`, background: vars.primaryColor }" /></span>
                <span class="count-num">{{ item.count }}</span>
              </div>
            </div>
          </div>

          <h4>事件 <n-text depth="3" class="hint">连续同类异常轮询合并为一段</n-text></h4>
          <n-text v-if="!selected.incidents?.length" depth="3">这段时间没有中断或降级</n-text>
          <div v-for="(incident, index) in selected.incidents" :key="index" class="incident" :style="{ borderColor: vars.dividerColor }">
            <span class="swatch tall" :style="{ background: SLA_STATES[incident.kind].color }" />
            <div class="incident-body">
              <div>
                <b>{{ SLA_STATES[incident.kind].label }}</b>
                <n-tag v-if="incident.ongoing" size="tiny" type="error" :bordered="false" class="ongoing">进行中</n-tag>
                · {{ shortTime(incident.start) }} 起，持续 {{ incidentDuration(incident.start, incident.end) }} · {{ incident.polls }} 轮
              </div>
              <div :style="{ color: vars.textColor2 }">{{ reasonLabel(incident.reason) }}</div>
              <div v-if="incident.detail" class="detail-text" :style="{ color: vars.textColor3 }">{{ incident.detail }}</div>
            </div>
          </div>

          <h4>异常轮询 <n-text depth="3" class="hint">最近 {{ selected.samples?.length ?? 0 }} 条</n-text></h4>
          <n-text v-if="!selected.samples?.length" depth="3">无</n-text>
          <div v-for="sample in selected.samples" :key="sample.at" class="sample" :style="{ borderColor: vars.dividerColor }">
            <span class="swatch" :style="{ background: SLA_STATES[sample.state].color }" />
            <span class="sample-time">{{ shortTime(sample.at) }}</span>
            <span class="sample-reason" :title="sample.detail || sample.reason">
              {{ sample.state === 'paused' ? '手动停用' : reasonLabel(sample.reason) }}<template v-if="sample.detail"> — {{ sample.detail }}</template>
            </span>
            <n-text depth="3" class="sample-meta">{{ (sample.duration_ms / 1000).toFixed(1) }}s<template v-if="sample.route"> · {{ sample.route }}</template></n-text>
          </div>
        </n-spin>
      </n-drawer-content>
    </n-drawer>
  </div>
</template>

<style scoped>
.kpis {
  display: grid;
  grid-template-columns: repeat(5, minmax(0, 1fr));
  gap: 12px;
}
.kpis.compact {
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 8px;
  margin: 12px 0 4px;
}
.kpi {
  border: 1px solid;
  border-radius: 8px;
  padding: 12px 14px;
  min-width: 0;
}
.kpis.compact .kpi {
  padding: 8px 10px;
}
.kpi-label {
  display: flex;
  align-items: center;
  gap: 4px;
  font-size: 12px;
}
.kpi-value {
  margin-top: 4px;
  font-size: 22px;
  font-weight: 600;
  line-height: 1.25;
  font-variant-numeric: tabular-nums;
}
.kpis.compact .kpi-value {
  font-size: 16px;
}
.kpi-sub {
  font-size: 12px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.board {
  margin-top: 14px;
}
.toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 10px 16px;
  margin-bottom: 6px;
}
.legend {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 14px;
  font-size: 12px;
}
.legend-item {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  cursor: help;
}
.swatch {
  display: inline-block;
  flex: none;
  width: 10px;
  height: 10px;
  border-radius: 2px;
}
.swatch.tall {
  height: auto;
  align-self: stretch;
  width: 4px;
}
.step {
  font-size: 12px;
}
.controls {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 10px;
}
.search {
  width: 180px;
}
.sort {
  width: 150px;
}
.switch {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 13px;
  cursor: pointer;
}
.empty {
  padding: 32px 0;
}
.row {
  display: grid;
  grid-template-columns: 210px minmax(0, 1fr) 86px;
  align-items: center;
  gap: 14px;
  padding: 9px 4px;
  border-bottom: 1px solid;
  cursor: pointer;
}
.row.axis {
  border-bottom: none;
  padding-top: 4px;
  cursor: default;
}
.info {
  min-width: 0;
}
.name-line {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
}
.name {
  font-weight: 500;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.state-line {
  margin: 2px 0 0 15px;
  font-size: 12px;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.status-dot {
  flex: none;
  display: inline-block;
  width: 8px;
  height: 8px;
  border-radius: 50%;
}
.status-dot.big {
  width: 10px;
  height: 10px;
}
.status-dot.pulse {
  animation: pulse 1.6s ease-in-out infinite;
}
@keyframes pulse {
  50% {
    opacity: 0.35;
  }
}
.uptime {
  text-align: right;
}
.uptime-value {
  font-size: 15px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}
.uptime-sub {
  font-size: 11px;
  white-space: nowrap;
}
.ticks {
  display: flex;
  justify-content: space-between;
  font-size: 11px;
  font-variant-numeric: tabular-nums;
}
.detail-ticks {
  margin-top: 4px;
}
.detail-links {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 14px;
  margin: 6px 0 4px;
  font-size: 12px;
}
.detail-state {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}
h4 {
  margin: 18px 0 8px;
  font-size: 14px;
  font-weight: 600;
}
.hint {
  font-size: 12px;
  font-weight: 400;
}
.split {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 0 24px;
}
.count-row {
  display: grid;
  grid-template-columns: minmax(0, 1.4fr) minmax(0, 1fr) 36px;
  align-items: center;
  gap: 8px;
  font-size: 12px;
  line-height: 22px;
}
.count-key {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.count-bar {
  display: block;
  height: 6px;
}
.count-bar span {
  display: block;
  height: 100%;
  border-radius: 3px;
  min-width: 2px;
}
.count-num {
  text-align: right;
  font-variant-numeric: tabular-nums;
}
.incident {
  display: flex;
  gap: 10px;
  padding: 8px 0;
  border-bottom: 1px solid;
  font-size: 13px;
}
.incident-body {
  min-width: 0;
}
.ongoing {
  margin-left: 4px;
}
.detail-text {
  font-size: 12px;
  word-break: break-all;
}
.sample {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 5px 0;
  border-bottom: 1px solid;
  font-size: 12px;
}
.sample-time {
  flex: none;
  font-variant-numeric: tabular-nums;
}
.sample-reason {
  flex: 1;
  min-width: 0;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.sample-meta {
  flex: none;
  font-size: 12px;
}
@media (max-width: 768px) {
  .kpis {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 8px;
  }
  .kpis .kpi:first-child {
    grid-column: span 2;
  }
  .kpis.compact {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
  .kpis.compact .kpi:first-child {
    grid-column: auto;
  }
  .search,
  .sort {
    width: auto;
    flex: 1 1 140px;
  }
  .row {
    grid-template-columns: minmax(0, 1fr) auto;
    grid-template-areas:
      'info uptime'
      'bars bars';
    gap: 6px 10px;
  }
  .row .info {
    grid-area: info;
  }
  .row .uptime {
    grid-area: uptime;
  }
  .row .bars,
  .row .ticks {
    grid-area: bars;
  }
  .split {
    grid-template-columns: 1fr;
  }
}
</style>
