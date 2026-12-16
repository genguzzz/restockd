<script setup lang="ts">
// 可用性条带：每个时间桶一根竖条，颜色为桶状态；悬停 / 点按显示该时段的时长分项、轮询次数与主要原因
import { computed, ref } from 'vue'
import type { SlaBucket } from '@/api/types'
import { bucketParts, reasonLabel, SLA_STATES } from '@/utils/sla'
import ChartTip from './ChartTip.vue'
import { useChartTip } from './useChartTip'

// selectable：点击不弹提示而是交给外层（列表里点条带打开站点详情；桌面悬停仍有提示）
const props = withDefaults(defineProps<{ buckets: SlaBucket[]; stepSec: number; height?: number; selectable?: boolean }>(), { height: 28 })
const root = ref<HTMLElement | null>(null)
const { tip, show, hide } = useChartTip(root)

function onClick(event: MouseEvent, index: number): void {
  if (props.selectable) return
  event.stopPropagation()
  show(event, index)
}
const gap = computed(() => (props.buckets.length > 120 ? 0 : props.buckets.length > 60 ? 1 : 2))
const active = computed(() => (tip.value ? props.buckets[tip.value.index] : null))

const pad = (n: number) => String(n).padStart(2, '0')
function rangeText(bucket: SlaBucket): string {
  const start = new Date(bucket.start)
  const end = new Date(start.getTime() + props.stepSec * 1000)
  const day = (d: Date) => `${pad(d.getMonth() + 1)}-${pad(d.getDate())}`
  const clock = (d: Date) => `${pad(d.getHours())}:${pad(d.getMinutes())}`
  return `${day(start)} ${clock(start)} – ${day(end) === day(start) ? '' : day(end) + ' '}${clock(end)}`
}
</script>

<template>
  <div ref="root" class="sla-bars" :style="{ height: `${height}px`, gap: `${gap}px` }" @mouseleave="hide">
    <span
      v-for="(bucket, index) in buckets"
      :key="bucket.start"
      class="bar"
      :class="{ dim: active && active !== bucket }"
      :style="{ background: SLA_STATES[bucket.state].color }"
      @mouseenter="show($event, index)"
      @click="onClick($event, index)"
    />
    <chart-tip :tip="tip">
      <template v-if="active">
        <div>{{ rangeText(active) }}</div>
        <div><span class="dot" :style="{ background: SLA_STATES[active.state].color }" /><b>{{ SLA_STATES[active.state].label }}</b></div>
        <div v-if="bucketParts(active).length">{{ bucketParts(active).join(' · ') }}</div>
        <div v-if="active.polls">
          轮询 {{ active.polls }} 次<template v-if="active.failed"> · 失败 {{ active.failed }}</template
          ><template v-if="active.degraded"> · 降级 {{ active.degraded }}</template>
        </div>
        <div v-if="active.reason">主要原因：{{ reasonLabel(active.reason) }}</div>
      </template>
    </chart-tip>
  </div>
</template>

<style scoped>
.sla-bars {
  position: relative;
  display: flex;
  align-items: stretch;
  min-width: 0;
}
.bar {
  flex: 1 1 0;
  min-width: 1px;
  border-radius: 2px;
  cursor: pointer;
  transition: opacity 0.12s;
}
.bar.dim {
  opacity: 0.45;
}
.dot {
  display: inline-block;
  width: 8px;
  height: 8px;
  margin-right: 6px;
  border-radius: 50%;
  vertical-align: 0;
}
</style>
