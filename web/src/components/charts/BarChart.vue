<script setup lang="ts">
// 单序列柱状图（HTML/CSS）：柱宽随容器自适应，悬停 / 点按显示提示，只标少量刻度
import { computed, ref } from 'vue'
import { useThemeVars } from 'naive-ui'
import ChartTip from './ChartTip.vue'
import { useChartTip } from './useChartTip'

const props = withDefaults(
  defineProps<{
    values: number[]
    /** 每根柱子的提示标题 */
    labels: string[]
    /** 横轴刻度文字；返回空串的位置不显示 */
    tick?: (index: number) => string
    height?: number
    unit?: string
  }>(),
  { height: 140, unit: '次', tick: undefined },
)
const emit = defineEmits<{ select: [index: number] }>()

const vars = useThemeVars()
const root = ref<HTMLElement | null>(null)
const { tip, show, hide } = useChartTip(root)
const max = computed(() => Math.max(1, ...props.values))
const total = computed(() => props.values.reduce((sum, value) => sum + value, 0))
// 稀疏时柱子之间留 2px 间隔，很密（> 80 根）时去掉间隔
const gap = computed(() => (props.values.length > 80 ? '0px' : '2px'))
// 悬停时其余柱子变淡，突出当前柱
const barOpacity = (index: number) => (tip.value && tip.value.index !== index ? 0.45 : 1)
</script>

<template>
  <div ref="root" class="bar-chart" @mouseleave="hide">
    <div class="plot" :style="{ height: `${height}px`, borderColor: vars.dividerColor }">
      <div class="grid-line" :style="{ borderColor: vars.dividerColor }">
        <span :style="{ color: vars.textColor3 }">{{ max }}</span>
      </div>
      <div class="bars" :style="{ gap }">
        <div
          v-for="(value, index) in values"
          :key="index"
          class="slot"
          @mouseenter="show($event, index)"
          @click.stop="show($event, index); emit('select', index)"
        >
          <div
            class="bar"
            :style="{ height: value ? `max(3px, ${(value / max) * 100}%)` : '0', background: vars.primaryColor, opacity: barOpacity(index) }"
          />
        </div>
      </div>
    </div>
    <div v-if="tick" class="ticks" :style="{ gap, color: vars.textColor3 }">
      <span v-for="(_, index) in values" :key="index" class="tick"><i>{{ tick(index) }}</i></span>
    </div>
    <chart-tip :tip="tip">
      <template v-if="tip">
        <div>{{ labels[tip.index] }}</div>
        <div>
          <b>{{ values[tip.index] }}</b> {{ unit }}
          <span v-if="total" :style="{ color: vars.textColor3 }"> · {{ Math.round((values[tip.index] / total) * 100) }}%</span>
        </div>
      </template>
    </chart-tip>
  </div>
</template>

<style scoped>
.bar-chart {
  position: relative;
  user-select: none;
}
.plot {
  position: relative;
  border-bottom: 1px solid;
  padding-top: 14px;
  box-sizing: border-box;
}
.grid-line {
  position: absolute;
  left: 0;
  right: 0;
  top: 14px;
  border-top: 1px dashed;
}
.grid-line span {
  position: absolute;
  top: -15px;
  left: 0;
  font-size: 11px;
}
.bars {
  position: relative;
  display: flex;
  align-items: flex-end;
  height: 100%;
}
.slot {
  flex: 1 1 0;
  min-width: 0;
  height: 100%;
  display: flex;
  align-items: flex-end;
  cursor: pointer;
}
.bar {
  width: 100%;
  border-radius: 3px 3px 0 0;
  transition: background-color 0.12s;
}
.ticks {
  display: flex;
  margin-top: 4px;
  font-size: 11px;
  height: 15px;
}
.tick {
  flex: 1 1 0;
  min-width: 0;
  position: relative;
}
.tick i {
  position: absolute;
  left: 50%;
  transform: translateX(-50%);
  font-style: normal;
  white-space: nowrap;
}
</style>
