<script setup lang="ts">
// 站点标签：内置标签带颜色与悬停说明，自定义标签为灰色；可点击时发出 select（列表里用来加筛选）
import { computed } from 'vue'
import { NTag, NTooltip } from 'naive-ui'
import { siteTagDef, sortTags, tagColor, tagText } from '@/utils/siteTags'

const props = defineProps<{ tags?: string[]; size?: 'tiny' | 'small'; clickable?: boolean }>()
const emit = defineEmits<{ select: [tag: string] }>()
const sorted = computed(() => sortTags(props.tags))
</script>

<template>
  <span v-if="sorted.length" class="site-tags">
    <n-tooltip v-for="tag in sorted" :key="tag" :style="{ maxWidth: '280px' }">
      <template #trigger>
        <n-tag
          :size="size ?? 'small'"
          :color="tagColor(tag)"
          :class="{ clickable }"
          round
          @click.stop="clickable && emit('select', tag)"
        >
          {{ tagText(tag) }}
        </n-tag>
      </template>
      {{ siteTagDef(tag).hint }}<template v-if="clickable">（点击筛选）</template>
    </n-tooltip>
  </span>
</template>

<style scoped>
.site-tags {
  display: inline-flex;
  flex-wrap: wrap;
  gap: 4px;
}
.clickable {
  cursor: pointer;
}
</style>
