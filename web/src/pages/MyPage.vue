<script setup lang="ts">
// 我的关注（普通用户）：Telegram 关联状态、推送开关、测试推送、已关注商品列表（可取消）、退出登录
import { computed, ref } from 'vue'
import { useRouter } from 'vue-router'
import { NAlert, NButton, NCard, NEmpty, NSpace, NSpin, NSwitch, NTag, NText, useMessage } from 'naive-ui'
import { userApi } from '@/api'
import type { UserSub } from '@/api/types'
import { resetAuth, userInfo } from '@/composables/useAuth'
import { useAction } from '@/composables/useAsync'
import { formatDateTime } from '@/utils/format'
import PageHeader from '@/components/PageHeader.vue'
import ProductTitle from '@/components/ProductTitle.vue'
import StockBadge from '@/components/StockBadge.vue'
import StockHistoryLine from '@/components/StockHistoryLine.vue'

const act = useAction()
const message = useMessage()
const router = useRouter()

const me = computed(() => userInfo.value)
const subs = ref<UserSub[]>([])
const loading = ref(true)
const testing = ref(false)
const saving = ref(false)

async function load(): Promise<void> {
  loading.value = true
  const [info, list] = await Promise.all([act(() => userApi.me()), act(() => userApi.subs())])
  loading.value = false
  if (info) userInfo.value = info
  if (list) subs.value = list
}
void load()

const botLink = computed(() => (me.value?.bot_username ? `https://t.me/${me.value.bot_username}` : ''))

async function setNotify(value: boolean): Promise<void> {
  saving.value = true
  const user = await act(() => userApi.update({ notify: value }))
  saving.value = false
  if (user && userInfo.value) userInfo.value = { ...userInfo.value, user }
}
async function test(): Promise<void> {
  testing.value = true
  const ok = await act(() => userApi.test())
  testing.value = false
  if (ok) message.success('已发送，去 Telegram 看看')
  void load()
}
async function unfollow(sub: UserSub): Promise<void> {
  if (await act(() => userApi.unfollow(sub.site_id, sub.product_id))) {
    subs.value = subs.value.filter((item) => item.id !== sub.id)
    message.success('已取消关注')
  }
}
async function logout(): Promise<void> {
  await act(() => userApi.logout())
  await resetAuth()
  void router.push({ name: 'products' })
}
</script>

<template>
  <div class="page">
    <page-header title="我的关注" subtitle="关注的商品补货时，Telegram bot 会私聊通知你" />
    <n-spin :show="loading && !me">
      <n-card v-if="me" size="small" title="Telegram" class="block">
        <template #header-extra>
          <n-button size="small" quaternary @click="logout">退出登录</n-button>
        </template>
        <n-space vertical :size="10">
          <div class="row">
            <n-text>已关联：<b>{{ me.user.name || me.user.telegram_username || me.user.telegram_id }}</b></n-text>
            <n-text v-if="me.user.telegram_username" depth="3">@{{ me.user.telegram_username }}</n-text>
            <n-tag size="small" :bordered="false" type="success">UID {{ me.user.telegram_id }}</n-tag>
          </div>
          <n-alert v-if="me.user.telegram_blocked" type="warning" :show-icon="false">
            你在 Telegram 里停用了 bot，收不到推送。打开
            <a :href="botLink" target="_blank" rel="noopener">@{{ me.bot_username }}</a> 点 Start 即可恢复。
          </n-alert>
          <div class="row">
            <n-switch :value="me.user.notify" :loading="saving" @update:value="setNotify" />
            <n-text>补货推送{{ me.user.notify ? '已开启' : '已暂停' }}</n-text>
          </div>
          <div class="row">
            <n-button size="small" :loading="testing" @click="test">发一条测试推送</n-button>
            <a v-if="botLink" :href="botLink" target="_blank" rel="noopener" class="link">打开 @{{ me.bot_username }}</a>
          </div>
        </n-space>
      </n-card>

      <n-card size="small" :title="`已关注 ${subs.length}${me ? ` / ${me.sub_limit}` : ''}`" class="block">
        <template #header-extra>
          <n-button size="small" secondary @click="router.push({ name: 'products' })">去关注商品</n-button>
        </template>
        <n-empty v-if="!subs.length && !loading" description="还没有关注商品，去「商品」页点「关注」" />
        <div v-for="sub in subs" :key="sub.id" class="sub">
          <div class="info">
            <n-text depth="3" class="site">{{ sub.site_name || sub.site_id }}</n-text>
            <div class="name">
              <product-title :name="sub.product?.name || sub.product_id" :url="sub.product?.url" />
            </div>
            <n-text v-if="!sub.product" depth="3" class="hint">商品已下架或站点停用，暂不会推送</n-text>
            <stock-history-line v-else :history="sub.product.stock_history" />
          </div>
          <div class="actions">
            <stock-badge v-if="sub.product" :stock="sub.product.stock" />
            <n-text depth="3" class="since" :title="formatDateTime(sub.created_at)">{{ formatDateTime(sub.created_at) }}</n-text>
            <n-button size="tiny" quaternary type="error" @click="unfollow(sub)">取消关注</n-button>
          </div>
        </div>
      </n-card>
    </n-spin>
  </div>
</template>

<style scoped>
.page {
  max-width: 900px;
  margin: 0 auto;
  padding: 16px;
}
.block {
  margin-bottom: 12px;
}
.row {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}
.link {
  font-size: 13px;
}
.sub {
  display: flex;
  justify-content: space-between;
  gap: 12px;
  padding: 10px 0;
  border-bottom: 1px solid rgba(128, 128, 128, 0.15);
}
.sub:last-child {
  border-bottom: none;
}
.info {
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.site,
.hint,
.since {
  font-size: 12px;
}
.name {
  font-weight: 600;
}
.actions {
  display: flex;
  flex-direction: column;
  align-items: flex-end;
  gap: 4px;
  flex: none;
}
</style>
