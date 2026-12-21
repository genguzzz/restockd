<script setup lang="ts">
// 事件流列表：类型标签 + 标题（标题文字用链接色，点击跳到对应商品 / 订单 / 关注 / 账号 / 站点）+ 描述文本（不可点击，方便复制）+ 时间
import { RouterLink } from 'vue-router'
import { NEmpty, NTag, NText, useThemeVars } from 'naive-ui'
import type { AppEvent } from '@/api/types'
import { eventMeta, metaOf } from '@/utils/labels'
import { eventTarget } from '@/utils/taxonomy'
import TimeAgo from './TimeAgo.vue'

defineProps<{ events: AppEvent[]; siteNames?: Record<string, string> }>()
const themeVars = useThemeVars()
</script>

<template>
  <n-empty v-if="events.length === 0" description="暂无事件" style="padding: 24px 0" />
  <div v-else class="feed">
    <div v-for="event in events" :key="event.id" class="row">
      <n-tag :type="metaOf(eventMeta, event.type).type" size="small" :bordered="false">{{ metaOf(eventMeta, event.type).label }}</n-tag>
      <div class="body">
        <div class="title">
          <n-text v-if="siteNames?.[event.site_id]" depth="3">[{{ siteNames[event.site_id] }}] </n-text>
          <router-link v-if="eventTarget(event)" :to="eventTarget(event)!" class="title-link">{{ event.title }}</router-link>
          <span v-else>{{ event.title }}</span>
        </div>
        <n-text v-if="event.detail" depth="3" class="detail">{{ event.detail }}</n-text>
      </div>
      <n-text depth="3" class="time"><TimeAgo :value="event.created_at" /></n-text>
    </div>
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
  padding: 8px 0;
  border-bottom: 1px solid var(--n-border-color, rgba(128, 128, 128, 0.15));
}
.row:last-child {
  border-bottom: none;
}
.title {
  word-break: break-word;
}
.title-link {
  color: v-bind('themeVars.primaryColor');
  text-decoration: none;
}
.title-link:hover {
  text-decoration: underline;
  text-underline-offset: 2px;
}
.detail {
  display: block;
  font-size: 12px;
  word-break: break-all;
}
.time {
  font-size: 12px;
  white-space: nowrap;
}
</style>
