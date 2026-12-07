<script setup lang="ts">
// 商品操作区（卡片底部 / 表格操作列共用）：「锁单」+「关注 / 已关注」+「⋯」更多（商品页、屏蔽）；已屏蔽时只有「恢复」
import { computed } from 'vue'
import { NButton, NDropdown, NIcon, type DropdownOption } from 'naive-ui'
import { EllipsisHorizontal, FlashOutline, Star, StarOutline } from '@vicons/ionicons5'
import type { Product } from '@/api/types'
import { isOrderable } from '@/utils/taxonomy'

const props = defineProps<{ product: Product }>()
const emit = defineEmits<{
  (e: 'open'): void
  (e: 'watch'): void
  (e: 'hide'): void
  (e: 'restore'): void
}>()

type MoreKey = 'page' | 'watch' | 'hide'

const orderable = computed(() => isOrderable(props.product))

const moreOptions = computed<DropdownOption[]>(() => [
  ...(props.product.url ? [{ key: 'page', label: '打开商品页' }] : []),
  ...(props.product.watched ? [{ key: 'watch', label: '再加一条关注' }] : []),
  { type: 'divider', key: 'd' },
  { key: 'hide', label: '屏蔽此商品' },
])

const onMore = (key: MoreKey) => {
  if (key === 'page' && props.product.url) window.open(props.product.url, '_blank', 'noopener')
  else if (key === 'watch') emit('watch')
  else if (key === 'hide') emit('hide')
}
</script>

<template>
  <!-- @click.stop：卡片其余区域点击打开详情，操作区不能连带触发 -->
  <div class="actions" @click.stop>
    <n-button v-if="product.hidden" size="small" @click="emit('restore')">恢复</n-button>
    <template v-else>
      <n-button size="small" type="primary" :secondary="!orderable" @click="emit('open')">
        <template #icon>
          <n-icon><FlashOutline /></n-icon>
        </template>
        锁单
      </n-button>
      <n-button
        size="small"
        :type="product.watched ? 'warning' : 'default'"
        :secondary="!product.watched"
        :tertiary="product.watched"
        @click="emit('watch')"
      >
        <template #icon>
          <n-icon><Star v-if="product.watched" /><StarOutline v-else /></n-icon>
        </template>
        {{ product.watched ? '已关注' : '关注' }}
      </n-button>
      <n-dropdown trigger="click" placement="bottom-end" :options="moreOptions" @select="onMore">
        <n-button size="small" quaternary circle aria-label="更多操作">
          <template #icon>
            <n-icon><EllipsisHorizontal /></n-icon>
          </template>
        </n-button>
      </n-dropdown>
    </template>
  </div>
</template>

<style scoped>
.actions {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  flex-shrink: 0;
}
</style>
