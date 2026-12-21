<script setup lang="ts">
// 商品补货概况一行：在售中「已在售 X」，否则「上次补货 X前 · 在售 Y」；每 15 秒刷新。
// 给了 to（通常是补货统计）时整行是链接，点击不冒泡到卡片的「打开详情」
import { computed, onBeforeUnmount, ref } from 'vue'
import { RouterLink, type RouteLocationRaw } from 'vue-router'
import { NText } from 'naive-ui'
import type { StockHistory } from '@/api/types'
import { formatDateTime } from '@/utils/format'
import { stockHistorySummary } from '@/utils/stockHistory'

const props = defineProps<{ history?: StockHistory; to?: RouteLocationRaw }>()
const now = ref(Date.now())
const timer = setInterval(() => {
  now.value = Date.now()
}, 15000)
onBeforeUnmount(() => clearInterval(timer))
const text = computed(() => stockHistorySummary(props.history, now.value))
const title = computed(() => {
  const window = props.history?.current ?? props.history?.last
  const base = window ? `补货于 ${formatDateTime(window.started_at)}（按轮询观测）` : ''
  return props.to && base ? `${base}，点击看补货统计` : base
})
</script>

<template>
  <router-link v-if="text && to" :to="to" class="stock-history link" :title="title" @click.stop>{{ text }} ›</router-link>
  <n-text v-else-if="text" depth="3" class="stock-history" :title="title">{{ text }}</n-text>
</template>

<style scoped>
.stock-history {
  font-size: 12px;
}
.link {
  color: inherit;
  opacity: 0.6;
}
.link:hover {
  opacity: 1;
}
</style>
