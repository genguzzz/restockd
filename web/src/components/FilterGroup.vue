<script setup lang="ts">
// 多选筛选组：窄屏为一行可横向滑动的芯片，宽屏为竖向勾选列表；一次点击切换，「全部」清空（未选即全部）。
// 选项多（> SEARCH_THRESHOLD，如几十个站点）时顶部带搜索框：按名称 / 值匹配（多个词空格分隔、都要命中，不分大小写），
// 已选中的始终显示；回车且只剩一个结果时直接选中它。
import { computed, ref } from 'vue'
import { NCheckbox, NIcon, NInput, NTag, NText } from 'naive-ui'
import { SearchOutline } from '@vicons/ionicons5'
import { useIsMobile } from '@/composables/useIsMobile'

export interface FilterOption {
  value: string
  label: string
  /** 可选的计数，如商品数 */
  count?: string | number
}

// showAll=false 时不显示「全部」，用作独立开关
const props = withDefaults(defineProps<{ title: string; options: FilterOption[]; value: string[]; showAll?: boolean }>(), { showAll: true })
const emit = defineEmits<{ (e: 'update:value', value: string[]): void }>()
const isMobile = useIsMobile()

const toggle = (value: string) =>
  emit('update:value', props.value.includes(value) ? props.value.filter((item) => item !== value) : [...props.value, value])
const clear = () => emit('update:value', [])

const SEARCH_THRESHOLD = 10
const searchable = computed(() => props.options.length > SEARCH_THRESHOLD)
const query = ref('')
const shown = computed<FilterOption[]>(() => {
  const words = query.value.toLowerCase().split(/\s+/).filter(Boolean)
  if (!searchable.value || words.length === 0) return props.options
  return props.options.filter((option) => {
    if (props.value.includes(option.value)) return true
    const text = `${option.label} ${option.value}`.toLowerCase()
    return words.every((word) => text.includes(word))
  })
})
const matches = computed(() => shown.value.filter((option) => !props.value.includes(option.value)))
const pickSingle = () => {
  if (matches.value.length === 1) {
    toggle(matches.value[0]!.value)
    query.value = ''
  }
}
</script>

<template>
  <n-input
    v-if="isMobile && searchable"
    v-model:value="query"
    size="small"
    clearable
    :placeholder="`搜索${title}`"
    class="search mobile-search"
    @keyup.enter="pickSingle"
  >
    <template #prefix><n-icon :component="SearchOutline" /></template>
  </n-input>
  <div v-if="isMobile" class="chips" :aria-label="title">
    <n-tag v-if="showAll && !query" checkable :checked="value.length === 0" @update:checked="clear">全部</n-tag>
    <n-tag v-for="option in shown" :key="option.value" checkable :checked="value.includes(option.value)" @update:checked="toggle(option.value)">
      {{ option.label }}<span v-if="option.count !== undefined" class="count">{{ option.count }}</span>
    </n-tag>
  </div>
  <div v-else class="list">
    <n-text depth="3" class="title">{{ title }}</n-text>
    <n-input v-if="searchable" v-model:value="query" size="tiny" clearable :placeholder="`搜索${title}`" class="search" @keyup.enter="pickSingle">
      <template #prefix><n-icon :component="SearchOutline" /></template>
    </n-input>
    <n-checkbox v-if="showAll && !query" :checked="value.length === 0" @update:checked="clear">全部</n-checkbox>
    <n-text v-if="query && matches.length === 0" depth="3" class="empty">无匹配的{{ title }}</n-text>
    <n-text v-else-if="query" depth="3" class="empty">{{ matches.length }} 个匹配{{ matches.length === 1 ? '，回车选中' : '' }}</n-text>
    <n-checkbox v-for="option in shown" :key="option.value" :checked="value.includes(option.value)" @update:checked="toggle(option.value)">
      <span class="item">
        <span class="label">{{ option.label }}</span>
        <n-text v-if="option.count !== undefined" depth="3" class="count">{{ option.count }}</n-text>
      </span>
    </n-checkbox>
  </div>
</template>

<style scoped>
.chips {
  display: flex;
  gap: 6px;
  overflow-x: auto;
  scroll-snap-type: x proximity;
  scrollbar-width: none;
  padding-bottom: 2px;
}
.chips::-webkit-scrollbar {
  display: none;
}
.chips > * {
  flex-shrink: 0;
  scroll-snap-align: start;
}
.count {
  margin-left: 4px;
  opacity: 0.7;
  font-size: 12px;
}
.list {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.title {
  font-size: 12px;
}
.search {
  margin-bottom: 2px;
}
.mobile-search {
  margin-bottom: 6px;
}
.empty {
  font-size: 12px;
}
.item {
  display: inline-flex;
  gap: 4px;
  word-break: break-word;
}
</style>
