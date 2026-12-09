<script setup lang="ts">
// 图表悬停提示框：定位在标记上方，靠近左右边缘时改为贴边对齐
import { computed } from 'vue'
import { useThemeVars } from 'naive-ui'
import type { TipState } from './useChartTip'

const props = defineProps<{ tip: TipState | null }>()
const vars = useThemeVars()
const style = computed(() => {
  const tip = props.tip
  if (!tip) return {}
  const edge = 90
  const shift = tip.x < edge ? '0%' : tip.x > tip.width - edge ? '-100%' : '-50%'
  return {
    left: `${tip.x}px`,
    top: `${tip.y}px`,
    transform: `translate(${shift}, calc(-100% - 8px))`,
    background: vars.value.popoverColor,
    color: vars.value.textColor2,
    boxShadow: vars.value.boxShadow2,
  }
})
</script>

<template>
  <div v-if="tip" class="chart-tip" :style="style"><slot /></div>
</template>

<style scoped>
.chart-tip {
  position: absolute;
  z-index: 5;
  pointer-events: none;
  padding: 6px 10px;
  border-radius: 6px;
  font-size: 12px;
  line-height: 1.55;
  white-space: nowrap;
}
.chart-tip :deep(b) {
  font-weight: 600;
}
</style>
