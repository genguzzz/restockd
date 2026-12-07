<script setup lang="ts">
// 事件流列表：类型标签 + 标题 + 详情 + 时间；每条可点击跳转到对应商品 / 订单 / 站点 / 账号 / 验证页
import { RouterLink } from 'vue-router'
import { NEmpty, NTag, NText } from 'naive-ui'
import type { AppEvent } from '@/api/types'
import { eventMeta, metaOf } from '@/utils/labels'
import { eventTarget } from '@/utils/taxonomy'
import TimeAgo from './TimeAgo.vue'

defineProps<{ events: AppEvent[]; siteNames?: Record<string, string> }>()
</script>

<template>
  <n-empty v-if="events.length === 0" description="暂无事件" style="padding: 24px 0" />
  <div v-else class="feed">
    <component
      :is="eventTarget(event) ? RouterLink : 'div'"
      v-for="event in events"
      :key="event.id"
      :to="eventTarget(event) ?? undefined"
      class="row"
      :class="{ clickable: Boolean(eventTarget(event)) }"
    >
      <n-tag :type="metaOf(eventMeta, event.type).type" size="small" :bordered="false">{{ metaOf(eventMeta, event.type).label }}</n-tag>
      <div class="body">
        <div class="title">
          <n-text v-if="siteNames?.[event.site_id]" depth="3">[{{ siteNames[event.site_id] }}] </n-text>{{ event.title }}
        </div>
        <n-text v-if="event.detail" depth="3" class="detail">{{ event.detail }}</n-text>
      </div>
      <span class="meta-right">
        <n-text depth="3" class="time"><TimeAgo :value="event.created_at" /></n-text>
        <n-text v-if="eventTarget(event)" depth="3" class="arrow" aria-hidden="true">›</n-text>
      </span>
    </component>
  </div>
</template>

<style scoped>
.feed {
  display: flex;
  flex-direction: column;
}
.row {
  display: grid;
  grid-template-columns: auto 1fr auto;
  gap: 10px;
  align-items: start;
  padding: 8px 6px;
  margin: 0 -6px;
  border-radius: 6px;
  border-bottom: 1px solid var(--n-border-color, rgba(128, 128, 128, 0.15));
  color: inherit;
  text-decoration: none;
  transition: background-color 0.15s ease;
}
.row.clickable:hover {
  background: var(--n-color-hover, rgba(128, 128, 128, 0.08));
}
.row:last-child {
  border-bottom: none;
}
.title {
  word-break: break-word;
}
.row.clickable:hover .title {
  color: var(--n-primary-color, #18a058);
}
.detail {
  display: block;
  font-size: 12px;
  word-break: break-all;
}
.meta-right {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  white-space: nowrap;
}
.time {
  font-size: 12px;
}
.arrow {
  font-size: 15px;
  line-height: 1;
  opacity: 0.55;
  transition: transform 0.15s ease, opacity 0.15s ease;
}
.row.clickable:hover .arrow {
  opacity: 1;
  transform: translateX(2px);
}
</style>
