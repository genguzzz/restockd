<script setup lang="ts">
// 用户（管理员）：公开 bot 设置（token、开关、每人关注上限、是否开放注册）与普通用户列表（停用 / 删除）。
// 普通用户用 Telegram 一键登录，只能关注商品收补货推送，不能锁单。
import { computed, h, onMounted, ref, watch } from 'vue'
import { NAlert, NBadge, NButton, NCard, NDataTable, NEmpty, NRadioButton, NRadioGroup, NTabPane, NTabs, NForm, NFormItem, NInput, NInputNumber, NPopconfirm, NSpace, NSwitch, NTag, NText, useMessage, type DataTableColumns } from 'naive-ui'
import { feedbackApi, settingsApi, usersAdminApi } from '@/api'
import type { AdminUser, FeedbackItem, PublicBotStatus, Settings, TopFollowedProduct, UserUsageStats } from '@/api/types'
import { useRoute, useRouter } from 'vue-router'
import BarChart from '@/components/charts/BarChart.vue'
import { useAction } from '@/composables/useAsync'
import { formatDateTime } from '@/utils/format'
import PageHeader from '@/components/PageHeader.vue'
import SecretInput from '@/components/SecretInput.vue'

const act = useAction()
const route = useRoute()
const router = useRouter()
// 子页：用户（bot 设置、统计、列表）/ 反馈（?tab=feedback）
const tab = ref<'users' | 'feedback'>(route.query.tab === 'feedback' ? 'feedback' : 'users')
watch(tab, (value) => void router.replace({ query: value === 'feedback' ? { tab: 'feedback' } : {} }))

// ---- 反馈 ----
const feedback = ref<FeedbackItem[]>([])
const feedbackOpen = ref(0)
const feedbackFilter = ref<'open' | 'all'>('open')
const shownFeedback = computed(() => (feedbackFilter.value === 'open' ? feedback.value.filter((item) => !item.handled) : feedback.value))
async function loadFeedback(): Promise<void> {
  const result = await act(() => feedbackApi.list())
  if (!result) return
  feedback.value = result.items
  feedbackOpen.value = result.open
}
async function setHandled(item: FeedbackItem, handled: boolean): Promise<void> {
  if (!(await act(() => feedbackApi.setHandled(item.id, handled)))) return
  feedback.value = feedback.value.map((f) => (f.id === item.id ? { ...f, handled } : f))
  feedbackOpen.value = feedback.value.filter((f) => !f.handled).length
}
// 回复：有用户名打开私聊，否则按 UID 打开（tg:// 需要本机装了 Telegram）
const replyLink = (item: FeedbackItem) => (item.telegram_username ? `https://t.me/${item.telegram_username}` : `tg://user?id=${item.telegram_id}`)
const message = useMessage()

const settings = ref<Settings | null>(null)
const users = ref<AdminUser[]>([])
const bot = ref<PublicBotStatus>({ ready: false })
const usage = ref<UserUsageStats | null>(null)
const topProducts = ref<TopFollowedProduct[]>([])
// 时间为零值（Go 的 0001-01-01）表示从未发生
const when = (value?: string) => (value && !value.startsWith('0001') ? formatDateTime(value) : '-')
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
    usage.value = list.stats
    topProducts.value = list.top_products
  }
}
onMounted(() => {
  void load()
  void loadFeedback()
})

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

const kpis = computed(() => {
  const u = usage.value
  if (!u) return []
  return [
    { label: '注册用户', value: u.total, sub: `近 7 天新增 ${u.new_7d}` },
    { label: '7 天活跃', value: u.active_7d, sub: '登录或使用网页' },
    { label: '可推送', value: u.pushable, sub: `停用 bot ${u.blocked} · 封禁 ${u.disabled}` },
    { label: '关注总数', value: u.subs, sub: `人均 ${u.total ? (u.subs / u.total).toFixed(1) : 0}` },
    { label: '推送（7 天）', value: u.pushes_7d, sub: `今天+昨天 ${u.pushes_24h}` },
  ]
})
const dailyValues = computed(() => usage.value?.daily.map((d) => d.count) ?? [])
const dailyLabels = computed(() => usage.value?.daily.map((d) => d.day) ?? [])
const dailyTick = (index: number) => (index % 2 === 0 ? (usage.value?.daily[index]?.day.slice(5) ?? '') : '')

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
  { title: '推送', key: 'push_count', width: 70, render: (u) => u.push_count ?? 0 },
  { title: '最近推送', key: 'last_push_at', width: 150, render: (u) => when(u.last_push_at) },
  { title: '最近活跃', key: 'last_seen_at', width: 150, render: (u) => when(u.last_seen_at && !u.last_seen_at.startsWith('0001') ? u.last_seen_at : u.last_login_at) },
  { title: '注册', key: 'created_at', width: 150, render: (u) => when(u.created_at) },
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
    <n-tabs v-model:value="tab" type="line" animated class="tabs">
      <n-tab-pane name="users" tab="用户">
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

        <n-card v-if="usage" size="small" title="使用统计" class="block">
          <div class="kpis">
            <div v-for="kpi in kpis" :key="kpi.label" class="kpi">
              <n-text depth="3" class="kpi-label">{{ kpi.label }}</n-text>
              <div class="kpi-value">{{ kpi.value }}</div>
              <n-text depth="3" class="kpi-sub">{{ kpi.sub }}</n-text>
            </div>
          </div>
          <div class="split">
            <div>
              <h4>每天推送（近 14 天，北京时间）</h4>
              <bar-chart :values="dailyValues" :labels="dailyLabels" :tick="dailyTick" :height="120" unit="条" />
            </div>
            <div>
              <h4>关注最多的商品</h4>
              <n-text v-if="!topProducts.length" depth="3">还没有关注</n-text>
              <div v-for="item in topProducts.slice(0, 10)" :key="`${item.site_id}/${item.product_id}`" class="top-row">
                <span class="top-name"><n-text depth="3">{{ item.site_name || item.site_id }}</n-text> · {{ item.product_name }}</span>
                <n-tag size="small" :bordered="false" type="info">{{ item.followers }} 人</n-tag>
              </div>
            </div>
          </div>
        </n-card>

        <n-card size="small" :title="`普通用户 ${stats.total}`" class="block">
          <template #header-extra>
            <n-text depth="3" style="font-size: 12px">可推送 {{ stats.active }} 人 · 共关注 {{ stats.subs }} 个</n-text>
          </template>
          <n-data-table :columns="columns" :data="users" :loading="loading" size="small" :row-key="(u: AdminUser) => u.id" :scroll-x="1080" />
        </n-card>
      </n-tab-pane>
      <n-tab-pane name="feedback">
        <template #tab>
          <span class="tab-label">反馈<n-badge v-if="feedbackOpen" :value="feedbackOpen" type="error" :max="99" class="tab-badge" /></span>
        </template>
        <n-card size="small" class="block">
          <template #header>
            <n-radio-group v-model:value="feedbackFilter" size="small">
              <n-radio-button value="open">未处理 {{ feedbackOpen }}</n-radio-button>
              <n-radio-button value="all">全部 {{ feedback.length }}</n-radio-button>
            </n-radio-group>
          </template>
          <template #header-extra>
            <n-text depth="3" class="note-inline">用户在 bot 里发 /feedback 或点网页「反馈」后发来的消息，同时转到你的 Telegram</n-text>
          </template>
          <n-empty v-if="!shownFeedback.length" :description="feedbackFilter === 'open' ? '没有未处理的反馈' : '还没有反馈'" class="empty" />
          <div v-for="item in shownFeedback" :key="item.id" class="fb" :class="{ done: item.handled }">
            <div class="fb-head">
              <b>{{ item.name || '(无昵称)' }}</b>
              <n-text v-if="item.telegram_username" depth="3">@{{ item.telegram_username }}</n-text>
              <n-text depth="3" class="fb-meta">UID {{ item.telegram_id }} · #{{ item.id }} · {{ when(item.created_at) }}</n-text>
              <n-tag v-if="item.has_media" size="tiny" :bordered="false" type="info">含截图 / 文件，在 Telegram 查看</n-tag>
              <n-tag v-if="!item.user_id" size="tiny" :bordered="false">未注册</n-tag>
            </div>
            <div class="fb-text">{{ item.text || '（没有文字）' }}</div>
            <div class="fb-actions">
              <n-button size="tiny" tag="a" :href="replyLink(item)" target="_blank" rel="noopener" quaternary>回复</n-button>
              <n-button size="tiny" :type="item.handled ? 'default' : 'primary'" secondary @click="setHandled(item, !item.handled)">
                {{ item.handled ? '重新打开' : '标记已处理' }}
              </n-button>
            </div>
          </div>
        </n-card>
      </n-tab-pane>
    </n-tabs>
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
.tabs {
  margin-top: 4px;
}
.tab-label {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}
.note-inline {
  font-size: 12px;
}
.empty {
  margin: 24px 0;
}
.fb {
  padding: 12px 0;
  border-bottom: 1px solid rgba(128, 128, 128, 0.15);
}
.fb:last-child {
  border-bottom: none;
}
.fb.done {
  opacity: 0.55;
}
.fb-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}
.fb-meta {
  font-size: 12px;
}
.fb-text {
  margin: 6px 0;
  white-space: pre-wrap;
  word-break: break-word;
  line-height: 1.6;
}
.fb-actions {
  display: flex;
  gap: 6px;
  justify-content: flex-end;
}
.note {
  margin-bottom: 12px;
  font-size: 13px;
}
.form {
  max-width: 560px;
}
.kpis {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
  gap: 10px;
  margin-bottom: 14px;
}
.kpi {
  border: 1px solid rgba(128, 128, 128, 0.18);
  border-radius: 6px;
  padding: 8px 10px;
}
.kpi-label,
.kpi-sub {
  font-size: 12px;
}
.kpi-value {
  font-size: 22px;
  font-weight: 700;
  line-height: 1.3;
}
.split {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
  gap: 20px;
}
.split h4 {
  margin: 0 0 8px;
  font-size: 13px;
}
.top-row {
  display: flex;
  justify-content: space-between;
  gap: 8px;
  padding: 3px 0;
  font-size: 13px;
}
.top-name {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
@media (max-width: 720px) {
  .split {
    grid-template-columns: 1fr;
  }
}
</style>
