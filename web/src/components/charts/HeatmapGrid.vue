<script setup lang="ts">
// 星期 × 小时热力图：单色由浅到深（5 档），右侧为每天合计，悬停 / 点按看具体次数
import { computed, ref } from 'vue'
import { useThemeVars } from 'naive-ui'
import { WEEKDAYS } from '@/utils/restockStats'
import ChartTip from './ChartTip.vue'
import { useChartTip } from './useChartTip'

const props = defineProps<{ data: number[][]; weekdays: number[] }>()
const vars = useThemeVars()
const root = ref<HTMLElement | null>(null)
const { tip, show, hide } = useChartTip(root)
const max = computed(() => Math.max(1, ...props.data.flat()))
const total = computed(() => props.weekdays.reduce((sum, value) => sum + value, 0))
const LEVELS = [0.18, 0.36, 0.56, 0.78, 1]
const level = (value: number) => (value === 0 ? -1 : Math.min(LEVELS.length - 1, Math.floor((value / max.value) * LEVELS.length - 1e-9)))
const cellStyle = (value: number) => {
  const step = level(value)
  if (step < 0) return { background: vars.value.actionColor, borderColor: vars.value.dividerColor }
  return { background: vars.value.primaryColor, opacity: LEVELS[step], borderColor: 'transparent' }
}
const weekdayMax = computed(() => Math.max(1, ...props.weekdays))
const cells = computed(() => props.data.flatMap((row, day) => row.map((value, hour) => ({ day, hour, value }))))
const pad = (n: number) => String(n).padStart(2, '0')
</script>

<template>
  <div ref="root" class="heatmap" @mouseleave="hide">
    <div class="grid">
      <span />
      <span v-for="hour in 24" :key="`h${hour}`" class="col-tick" :style="{ color: vars.textColor3 }">{{ (hour - 1) % 3 === 0 ? hour - 1 : '' }}</span>
      <span class="sum-head" :style="{ color: vars.textColor3 }">合计</span>
      <template v-for="(row, day) in data" :key="day">
        <span class="row-label" :style="{ color: vars.textColor3 }">{{ WEEKDAYS[day] }}</span>
        <span
          v-for="(value, hour) in row"
          :key="hour"
          class="cell"
          :class="{ active: tip && cells[tip.index].day === day && cells[tip.index].hour === hour }"
          :style="cellStyle(value)"
          @mouseenter="show($event, day * 24 + hour)"
          @click.stop="show($event, day * 24 + hour)"
        />
        <span class="sum">
          <i :style="{ width: `${(weekdays[day] / weekdayMax) * 100}%`, background: vars.primaryColor }" />
          <em :style="{ color: vars.textColor2 }">{{ weekdays[day] }}</em>
        </span>
      </template>
    </div>
    <div class="legend" :style="{ color: vars.textColor3 }">
      <span>少</span>
      <span class="cell" :style="cellStyle(0)" />
      <span v-for="(alpha, index) in LEVELS" :key="index" class="cell" :style="{ background: vars.primaryColor, opacity: alpha }" />
      <span>多</span>
      <span class="legend-note">北京时间（UTC+8）</span>
    </div>
    <chart-tip :tip="tip">
      <template v-if="tip">
        <div>{{ WEEKDAYS[cells[tip.index].day] }} {{ pad(cells[tip.index].hour) }}:00–{{ pad((cells[tip.index].hour + 1) % 24) }}:00</div>
        <div>
          <b>{{ cells[tip.index].value }}</b> 次
          <span v-if="total" :style="{ color: vars.textColor3 }"> · {{ ((cells[tip.index].value / total) * 100).toFixed(1) }}%</span>
        </div>
      </template>
    </chart-tip>
  </div>
</template>

<style scoped>
.heatmap {
  position: relative;
  user-select: none;
}
.grid {
  display: grid;
  grid-template-columns: 34px repeat(24, minmax(0, 1fr)) 64px;
  gap: 2px;
  align-items: center;
}
.col-tick,
.sum-head {
  font-size: 11px;
  text-align: left;
  white-space: nowrap;
  overflow: visible;
}
.sum-head {
  padding-left: 6px;
}
.row-label {
  font-size: 12px;
}
.cell {
  display: block;
  height: 22px;
  border-radius: 3px;
  border: 1px solid transparent;
  box-sizing: border-box;
  cursor: pointer;
}
.cell.active {
  outline: 2px solid currentColor;
  outline-offset: 1px;
}
.sum {
  display: flex;
  align-items: center;
  gap: 4px;
  padding-left: 6px;
  font-size: 12px;
}
.sum i {
  display: block;
  height: 8px;
  max-width: 34px;
  border-radius: 0 3px 3px 0;
  flex: 0 1 auto; /* the bar gives way so 3–4 digit totals stay on one line */
  min-width: 2px;
}
.sum em {
  font-style: normal;
  white-space: nowrap;
  flex: none;
}
.legend {
  display: flex;
  align-items: center;
  gap: 3px;
  margin-top: 10px;
  font-size: 11px;
}
.legend .cell {
  width: 12px;
  height: 12px;
  aspect-ratio: auto;
  cursor: default;
}
.legend-note {
  margin-left: auto;
}
@media (max-width: 768px) {
  .grid {
    grid-template-columns: 28px repeat(24, minmax(0, 1fr)) 30px;
    gap: 1px;
  }
  .row-label {
    font-size: 11px;
  }
  .cell {
    height: auto;
    aspect-ratio: 1;
    border-radius: 2px;
  }
  .sum i {
    display: none;
  }
  .sum-head {
    visibility: hidden;
  }
  .sum {
    padding-left: 3px;
    font-size: 11px;
  }
}
</style>
