// 图表悬停提示的定位：记录悬停元素相对容器的位置；触屏点按同样触发，点空白处关闭
import { ref, type Ref } from 'vue'

export interface TipState {
  x: number
  y: number
  /** 容器宽度，用于左右贴边时换对齐方式 */
  width: number
  index: number
}

export function useChartTip(container: Ref<HTMLElement | null>) {
  const tip = ref<TipState | null>(null)
  const show = (event: Event, index: number) => {
    const box = container.value?.getBoundingClientRect()
    const target = (event.currentTarget as HTMLElement | SVGElement | null)?.getBoundingClientRect()
    if (!box || !target) return
    tip.value = { x: target.left + target.width / 2 - box.left, y: target.top - box.top, width: box.width, index }
  }
  const hide = () => {
    tip.value = null
  }
  return { tip, show, hide }
}
