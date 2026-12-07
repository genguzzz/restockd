<script setup lang="ts">
// 站点内层级分类导航栏（1~2 级胶囊）：展示每个分类的有货 / 总数，点击一级后自动展开二级子分类
import { computed } from 'vue'
import { NTag, NText } from 'naive-ui'
import type { CategoryNode } from '@/utils/taxonomy'

const props = defineProps<{
  tree: CategoryNode[]
  value: string[]
  totalCount: number
  inStockCount: number
}>()

const emit = defineEmits<{ (e: 'update:value', path: string[]): void }>()

const activeRoot = computed(() => (props.value.length > 0 ? props.tree.find((n) => n.label === props.value[0]) ?? null : null))

const selectRoot = (label: string | null) => {
  if (label === null) {
    emit('update:value', [])
    return
  }
  if (props.value.length === 1 && props.value[0] === label) {
    emit('update:value', [])
    return
  }
  emit('update:value', [label])
}

const selectChild = (rootLabel: string, childLabel: string | null) => {
  if (childLabel === null || (props.value.length === 2 && props.value[0] === rootLabel && props.value[1] === childLabel)) {
    emit('update:value', [rootLabel])
    return
  }
  emit('update:value', [rootLabel, childLabel])
}

const formatCount = (node: { inStock: number; total: number }) => (node.inStock > 0 ? `${node.inStock}/${node.total}` : `${node.total}`)
</script>

<template>
  <div v-if="tree.length > 1 || (tree.length === 1 && tree[0].children.length > 1)" class="category-bar">
    <div class="tier">
      <n-tag checkable :checked="value.length === 0" size="small" @update:checked="selectRoot(null)">
        全部分类
        <span class="count">{{ inStockCount > 0 ? `${inStockCount}/${totalCount}` : totalCount }}</span>
      </n-tag>
      <n-tag
        v-for="node in tree"
        :key="node.label"
        checkable
        size="small"
        :checked="value[0] === node.label"
        @update:checked="selectRoot(node.label)"
      >
        <span v-if="node.inStock > 0" class="dot" />
        {{ node.label }}
        <span class="count">{{ formatCount(node) }}</span>
      </n-tag>
    </div>

    <div v-if="activeRoot && activeRoot.children.length > 1" class="tier sub-tier">
      <n-text depth="3" class="sub-label">{{ activeRoot.label }} ›</n-text>
      <n-tag checkable size="small" :checked="value.length === 1" @update:checked="selectChild(activeRoot.label, null)">
        全部
        <span class="count">{{ formatCount(activeRoot) }}</span>
      </n-tag>
      <n-tag
        v-for="child in activeRoot.children"
        :key="child.label"
        checkable
        size="small"
        :checked="value[1] === child.label"
        @update:checked="selectChild(activeRoot.label, child.label)"
      >
        <span v-if="child.inStock > 0" class="dot" />
        {{ child.label }}
        <span class="count">{{ formatCount(child) }}</span>
      </n-tag>
    </div>
  </div>
</template>

<style scoped>
.category-bar {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-bottom: 12px;
  padding: 10px 12px;
  border-radius: 8px;
  background: var(--n-color-embedded, rgba(128, 128, 128, 0.06));
}
.tier {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}
.sub-tier {
  padding-top: 6px;
  border-top: 1px dashed var(--n-border-color, rgba(128, 128, 128, 0.2));
}
.sub-label {
  font-size: 12px;
  margin-right: 2px;
}
.dot {
  display: inline-block;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: #18a058;
  margin-right: 4px;
  vertical-align: middle;
}
.count {
  margin-left: 4px;
  opacity: 0.72;
  font-size: 11px;
}
</style>
