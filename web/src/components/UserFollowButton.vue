<script setup lang="ts">
// 普通用户的「关注」按钮（公开商品页）：关注后补货时 Telegram bot 推送；访客点击去登录；管理员不会用到
import { ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { NButton, NIcon, useMessage } from 'naive-ui'
import { Notifications, NotificationsOutline } from '@vicons/ionicons5'
import { userApi } from '@/api'
import type { Product } from '@/api/types'
import { role } from '@/composables/useAuth'
import { useAction } from '@/composables/useAsync'

const props = defineProps<{ product: Product; followed: boolean }>()
const emit = defineEmits<{ (e: 'change', followed: boolean): void }>()
const act = useAction()
const message = useMessage()
const route = useRoute()
const router = useRouter()
const busy = ref(false)

async function toggle(): Promise<void> {
  if (role.value !== 'user') {
    message.info('用 Telegram 登录后即可关注商品，补货时 bot 会私聊通知你')
    void router.push({ name: 'login', query: { redirect: route.fullPath } })
    return
  }
  busy.value = true
  const following = props.followed
  const ok = await act<unknown>(() => (following ? userApi.unfollow(props.product.site_id, props.product.id) : userApi.follow(props.product.site_id, props.product.id)))
  busy.value = false
  if (!ok) return
  emit('change', !following)
  message.success(following ? '已取消关注' : '已关注，补货时 Telegram 通知你')
}
</script>

<template>
  <!-- @click.stop：卡片 / 行的点击不连带触发 -->
  <div class="follow" @click.stop>
    <n-button size="small" :type="followed ? 'warning' : 'default'" :secondary="!followed" :tertiary="followed" :loading="busy" @click="toggle">
      <template #icon>
        <n-icon><Notifications v-if="followed" /><NotificationsOutline v-else /></n-icon>
      </template>
      {{ followed ? '已关注' : '关注' }}
    </n-button>
  </div>
</template>

<style scoped>
.follow {
  display: inline-flex;
}
</style>
