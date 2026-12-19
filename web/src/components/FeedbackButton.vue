<script setup lang="ts">
// 顶栏「反馈」：普通用户点开后用一句话引导去 Telegram bot 反馈（bot 收到后存库并转给管理员，管理员在「用户 → 反馈」查看）。
// 只放一个入口按钮，不在网页上做表单：反馈走 bot，截图、追问都更方便，也能直接回复用户。
import { computed, ref } from 'vue'
import { NButton, NIcon, NModal, NText, NTooltip } from 'naive-ui'
import { ChatbubbleEllipsesOutline, PaperPlaneOutline } from '@vicons/ionicons5'
import { userInfo } from '@/composables/useAuth'
import { useIsMobile } from '@/composables/useIsMobile'

const show = ref(false)
const isMobile = useIsMobile()
const link = computed(() => (userInfo.value?.bot_username ? `https://t.me/${userInfo.value.bot_username}?start=feedback` : ''))
</script>

<template>
  <n-tooltip v-if="link">
    <template #trigger>
      <n-button quaternary circle aria-label="反馈" @click="show = true">
        <template #icon><n-icon :component="ChatbubbleEllipsesOutline" /></template>
      </n-button>
    </template>
    反馈问题 / 建议
  </n-tooltip>
  <n-modal v-model:show="show" preset="card" :style="{ width: isMobile ? 'calc(100vw - 48px)' : '340px' }" :bordered="false" title="反馈" size="small">
    <div class="body">
      <n-icon :component="ChatbubbleEllipsesOutline" size="36" class="icon" />
      <n-text class="lead">遇到问题或有建议？</n-text>
      <n-text depth="3" class="hint">在 Telegram 里发给我们，文字或截图都行。<br />我们看到后会尽快处理。</n-text>
      <n-button tag="a" :href="link" target="_blank" rel="noopener" type="primary" round class="go" @click="show = false">
        <template #icon><n-icon :component="PaperPlaneOutline" /></template>
        去 Telegram 反馈
      </n-button>
    </div>
  </n-modal>
</template>

<style scoped>
.body {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 8px;
  text-align: center;
  padding: 4px 8px 12px;
}
/* 按钮按内容宽度居中，不铺满弹窗 */
.go {
  padding: 0 22px;
  margin-top: 4px;
}
.icon {
  color: #18a058;
}
.lead {
  font-size: 16px;
  font-weight: 600;
}
.hint {
  font-size: 13px;
  line-height: 1.6;
  margin-bottom: 6px;
}
</style>
