<script setup lang="ts">
// 在售时间轴：每个商品一行，横轴为所选时间范围，每段在售期一根条（过短的至少 3px，保证可见可点）
import { computed, ref } from 'vue'
import { useThemeVars } from 'naive-ui'
import type { StockWindow } from '@/api/types'
import { formatDateTime } from '@/utils/format'
import { durationText } from '@/utils/stockHistory'
import ChartTip from './ChartTip.vue'
import { useChartTip } from './useChartTip'

export interface TimelineRow {
  key: string
  label: string
  sub?: string
  windows: StockWindow[]
}

const props = defineProps<{ rows: TimelineRow[]; since: number; until: number; now: number; /** 不显示左侧商品名（单品详情） */ bare?: boolean }>()
const emit = defineEmits<{ select: [key: string] }>()
const vars = useThemeVars()
const root = ref<HTMLElement | null>(null)
const { tip, show, hide } = useChartTip(root)

const span = computed(() => Math.max(1, props.until - props.since))
const pct = (ms: number) => Math.min(100, Math.max(0, ((ms - props.since) / span.value) * 100))
interface Segment {
  id: number
  left: number
  width: number
  open: boolean
  baseline: boolean
  window: StockWindow
  row: TimelineRow
}
const segments = computed(() =>
  props.rows.map((row) =>
    row.windows.map<Segment>((window) => {
      const start = new Date(window.started_at).getTime()
      const end = window.ended_at ? new Date(window.ended_at).getTime() : props.now
      const left = pct(start)
      return { id: window.id, left, width: Math.max(0, pct(end) - left), open: !window.ended_at, baseline: !!window.baseline, window, row }
    }),
  ),
)
const flat = computed(() => segments.value.flat())
const indexOf = (segment: Segment) => flat.value.indexOf(segment)

// 横轴刻度：5 个等分点，跨度 ≤ 2 天显示时分，否则显示月-日
const ticks = computed(() => {
  const pad = (n: number) => String(n).padStart(2, '0')
  const short = span.value <= 2 * 86400_000
  return Array.from({ length: 5 }, (_, index) => {
    const date = new Date(props.since + (span.value * index) / 4)
    return { left: index * 25, text: short ? `${pad(date.getHours())}:${pad(date.getMinutes())}` : `${pad(date.getMonth() + 1)}-${pad(date.getDate())}` }
  })
})
const active = computed(() => (tip.value ? flat.value[tip.value.index] : null))
</script>

<template>
  <div ref="root" class="timeline" :class="{ bare }" @mouseleave="hide">
    <div v-for="(row, rowIndex) in rows" :key="row.key" class="row">
      <button v-if="!bare" class="label" type="button" :title="row.label" @click="emit('select', row.key)">
        <span class="name">{{ row.label }}</span>
        <span v-if="row.sub" class="sub" :style="{ color: vars.textColor3 }">{{ row.sub }}</span>
      </button>
      <div class="track" :style="{ background: vars.actionColor }">
        <span v-for="tickItem in ticks.slice(1, -1)" :key="tickItem.left" class="guide" :style="{ left: `${tickItem.left}%`, borderColor: vars.dividerColor }" />
        <span
          v-for="segment in segments[rowIndex]"
          :key="segment.id"
          class="seg"
          :class="{ open: segment.open, baseline: segment.baseline, dim: active && active !== segment }"
          :style="{ left: `${segment.left}%`, width: `max(3px, ${segment.width}%)`, background: segment.baseline ? vars.textColor3 : vars.primaryColor }"
          @mouseenter="show($event, indexOf(segment))"
          @click.stop="show($event, indexOf(segment))"
        />
      </div>
    </div>
    <div class="row axis">
      <span v-if="!bare" class="label" />
      <div class="axis-track" :style="{ color: vars.textColor3 }">
        <span v-for="tickItem in ticks" :key="tickItem.left" :style="{ left: `${tickItem.left}%` }" :class="{ first: tickItem.left === 0, last: tickItem.left === 100 }">{{ tickItem.text }}</span>
      </div>
    </div>
    <chart-tip :tip="tip">
      <template v-if="active">
        <div><b>{{ active.row.label }}</b></div>
        <div>补货 {{ formatDateTime(active.window.started_at).slice(5, 16) }}</div>
        <div>{{ active.open ? '在售中' : `售罄 ${formatDateTime(active.window.ended_at).slice(5, 16)}` }} · 在售 {{ durationText(active.window, now) }}</div>
        <div v-if="active.window.price || active.window.qty != null" :style="{ color: vars.textColor3 }">
          {{ active.window.price }}<template v-if="active.window.qty != null"> · {{ active.window.qty }} 台</template>
        </div>
      </template>
    </chart-tip>
  </div>
</template>

<style scoped>
.timeline {
  position: relative;
  user-select: none;
}
.row {
  display: grid;
  grid-template-columns: 200px minmax(0, 1fr);
  align-items: center;
  gap: 12px;
  min-height: 36px;
}
.bare .row {
  grid-template-columns: minmax(0, 1fr);
  min-height: 24px;
}
.bare .track {
  height: 18px;
}
.label {
  all: unset;
  display: flex;
  flex-direction: column;
  min-width: 0;
  cursor: pointer;
  font-size: 13px;
  line-height: 1.3;
}
.label:hover .name {
  text-decoration: underline;
}
.name,
.sub {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.sub {
  font-size: 11px;
}
.track {
  position: relative;
  height: 14px;
  border-radius: 4px;
}
.guide {
  position: absolute;
  top: 0;
  bottom: 0;
  border-left: 1px dashed;
}
.seg {
  position: absolute;
  top: 2px;
  bottom: 2px;
  border-radius: 3px;
  cursor: pointer;
  transition: opacity 0.12s;
}
.seg.open {
  border-radius: 3px 0 0 3px;
}
.seg.baseline {
  opacity: 0.55;
}
.seg.dim {
  opacity: 0.35;
}
.axis {
  min-height: 20px;
}
.axis-track {
  position: relative;
  height: 16px;
  font-size: 11px;
}
.axis-track span {
  position: absolute;
  transform: translateX(-50%);
  white-space: nowrap;
}
.axis-track span.first {
  transform: none;
}
.axis-track span.last {
  transform: translateX(-100%);
}
@media (max-width: 768px) {
  .row {
    grid-template-columns: minmax(0, 1fr);
    gap: 2px;
    margin-bottom: 8px;
  }
  .label {
    flex-direction: row;
    gap: 6px;
    align-items: baseline;
    font-size: 12px;
  }
  .axis .label {
    display: none;
  }
}
</style>
