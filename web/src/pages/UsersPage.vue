<script setup lang="ts">
// 用户（管理员）：公开 bot 设置（token、开关、每人关注上限、是否开放注册）与普通用户列表（停用 / 删除）。
// 普通用户用 Telegram 一键登录，只能关注商品收补货推送，不能锁单。
import { computed, h, onMounted, ref } from 'vue'
import { NAlert, NButton, NCard, NDataTable, NForm, NFormItem, NInput, NInputNumber, NPopconfirm, NSpace, NSwitch, NTag, NText, useMessage, type DataTableColumns } from 'naive-ui'
import { settingsApi, usersAdminApi } from '@/api'
import type { AdminUser, PublicBotStatus, Settings } from '@/api/types'
import { useAction } from '@/composables/useAsync'
import { formatDateTime } from '@/utils/format'
import PageHeader from '@/components/PageHeader.vue'
import SecretInput from '@/components/SecretInput.vue'

const act = useAction()
const message = useMessage()

const settings = ref<Settings | null>(null)
const users = ref<AdminUser[]>([])
const bot = ref<PublicBotStatus>({ ready: false })
const loading = ref(false)
const saving = ref(false)

async function load(): Promise<void> {
  loading.value = true
  const [s, list] = await Promise.all([act(() => settingsApi.get()), act(() => usersAdminApi.list())])
  loading.value = false
  if (s) settings.value = s
  if (list) {
    users.value = list.users
    bot.value = list.bot
  }
}
onMounted(load)

async function save(): Promise<void> {
  if (!settings.value) return
  saving.value = true
  const saved = await act(() => settingsApi.save(settings.value!))
  saving.value = false
  if (!saved) return
  settings.value = saved
  message.success('已保存')
  setTimeout(() => void load(), 2500) // bot 重启后状态稍后才就绪
}

async function setDisabled(user: AdminUser, disabled: boolean): Promise<void> {
  if (await act(() => usersAdminApi.setDisabled(user.id, disabled))) {
    users.value = users.value.map((item) => (item.id === user.id ? { ...item, disabled } : item))
  }
}
async function remove(user: AdminUser): Promise<void> {
  if (await act(() => usersAdminApi.remove(user.id))) users.value = users.value.filter((item) => item.id !== user.id)
}

const siteUrl = computed<string>({
  get: () => settings.value?.public_bot.site_url ?? '',
  set: (value) => {
    if (settings.value) settings.value.public_bot.site_url = value ?? ''
  },
})

const stats = computed(() => ({
  total: users.value.length,
  active: users.value.filter((u) => !u.disabled && !u.telegram_blocked && u.notify).length,
  subs: users.value.reduce((sum, u) => sum + u.subs, 0),
}))

const columns: DataTableColumns<AdminUser> = [
  {
    title: '用户',
    key: 'name',
    render: (u) =>
      h('div', { class: 'who' }, [
        h('b', null, u.name || '(无昵称)'),
        u.telegram_username ? h(NText, { depth: 3 }, () => ` @${u.telegram_username}`) : null,
        h(NText, { depth: 3, style: 'display:block;font-size:12px' }, () => `UID ${u.telegram_id}`),
      ]),
  },
  { title: '关注', key: 'subs', width: 70 },
  {
    title: '状态',
    key: 'state',
    width: 160,
    render: (u) =>
      h(NSpace, { size: 4 }, () => [
        u.disabled ? h(NTag, { size: 'small', type: 'error', bordered: false }, () => '已停用') : null,
        u.telegram_blocked ? h(NTag, { size: 'small', type: 'warning', bordered: false }, () => '停用了 bot') : null,
        !u.notify ? h(NTag, { size: 'small', bordered: false }, () => '暂停推送') : null,
        !u.disabled && !u.telegram_blocked && u.notify ? h(NTag, { size: 'small', type: 'success', bordered: false }, () => '正常') : null,
      ]),
  },
  { title: '最近登录', key: 'last_login_at', width: 160, render: (u) => formatDateTime(u.last_login_at) },
  { title: '注册', key: 'created_at', width: 160, render: (u) => formatDateTime(u.created_at) },
  {
    title: '操作',
    key: 'actions',
    width: 150,
    render: (u) =>
      h(NSpace, { size: 4 }, () => [
        h(NButton, { size: 'tiny', secondary: true, onClick: () => setDisabled(u, !u.disabled) }, () => (u.disabled ? '启用' : '停用')),
        h(
          NPopconfirm,
          { onPositiveClick: () => remove(u) },
          { trigger: () => h(NButton, { size: 'tiny', quaternary: true, type: 'error' }, () => '删除'), default: () => '删除该用户及其全部关注？' },
        ),
      ]),
  },
]
</script>

<template>
  <div class="page">
    <page-header title="用户" subtitle="普通用户用 Telegram 一键登录，只能关注商品、收补货推送，不能锁单" />
    <n-card v-if="settings" size="small" title="公开 Bot" class="block">
      <template #header-extra>
        <n-tag v-if="bot.ready" type="success" size="small" :bordered="false">@{{ bot.username }} 运行中<template v-if="bot.queue"> · 待发 {{ bot.queue }}</template></n-tag>
        <n-tag v-else type="warning" size="small" :bordered="false">未就绪</n-tag>
      </template>
      <n-alert type="default" :show-icon="false" class="note">
        一个 bot 服务全部普通用户：登录（点 Start 后在 bot 里确认）和补货推送都经它，按每个用户的 Telegram UID 私聊。
        与「设置 → 通知」里给管理员自己发消息的 bot 是两个。
      </n-alert>
      <n-form label-placement="left" label-width="120" size="small" class="form">
        <n-form-item label="启用">
          <n-switch v-model:value="settings.public_bot.enabled" />
        </n-form-item>
        <n-form-item label="Bot Token">
          <secret-input v-model:value="settings.public_bot.token" placeholder="BotFather 给的 token" />
        </n-form-item>
        <n-form-item label="站点地址">
          <n-input v-model:value="siteUrl" placeholder="https://restock.akina.top" clearable />
          <n-text depth="3" style="margin-left: 8px; font-size: 12px; white-space: nowrap">bot 消息里的网页链接</n-text>
        </n-form-item>
        <n-form-item label="每人关注上限">
          <n-input-number v-model:value="settings!.public_bot.sub_limit" :min="0" :max="1000" placeholder="50" clearable style="width: 160px" />
          <n-text depth="3" style="margin-left: 8px; font-size: 12px">0 = 默认 50</n-text>
        </n-form-item>
        <n-form-item label="开放注册">
          <n-switch :value="!settings!.public_bot.signup_closed" @update:value="(v: boolean) => (settings!.public_bot.signup_closed = !v)" />
          <n-text depth="3" style="margin-left: 8px; font-size: 12px">关闭后只有已有用户能登录</n-text>
        </n-form-item>
      </n-form>
      <n-button type="primary" size="small" :loading="saving" @click="save">保存</n-button>
    </n-card>

    <n-card size="small" :title="`普通用户 ${stats.total}`" class="block">
      <template #header-extra>
        <n-text depth="3" style="font-size: 12px">可推送 {{ stats.active }} 人 · 共关注 {{ stats.subs }} 个</n-text>
      </template>
      <n-data-table :columns="columns" :data="users" :loading="loading" size="small" :row-key="(u: AdminUser) => u.id" :scroll-x="820" />
    </n-card>
  </div>
</template>

<style scoped>
.page {
  max-width: 1100px;
  margin: 0 auto;
  padding: 16px;
}
.block {
  margin-bottom: 12px;
}
.note {
  margin-bottom: 12px;
  font-size: 13px;
}
.form {
  max-width: 560px;
}
</style>
