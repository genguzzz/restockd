<script setup lang="ts">
// 更新日志（Markdown，已转义，可安全 v-html）
import { computed } from 'vue'
import { renderMarkdown } from '@/utils/markdown'

const props = defineProps<{ notes: string }>()
const html = computed(() => renderMarkdown(props.notes || '（没有更新说明）'))
</script>

<template>
  <!-- eslint-disable-next-line vue/no-v-html -->
  <div class="release-notes" v-html="html" />
</template>

<style scoped>
.release-notes {
  font-size: 13px;
  line-height: 1.65;
  word-break: break-word;
}
.release-notes :deep(h3),
.release-notes :deep(h4),
.release-notes :deep(h5),
.release-notes :deep(h6) {
  margin: 10px 0 4px;
  font-size: 13px;
  font-weight: 600;
}
.release-notes :deep(ul) {
  margin: 0;
  padding-left: 18px;
}
.release-notes :deep(li) {
  margin: 2px 0;
}
.release-notes :deep(p) {
  margin: 6px 0;
}
.release-notes :deep(code) {
  padding: 1px 4px;
  border-radius: 4px;
  background: rgba(128, 128, 128, 0.16);
}
.release-notes :deep(a) {
  color: inherit;
  text-decoration: underline;
}
</style>
