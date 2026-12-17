<script setup lang="ts">
// 设置页：分区子导航（桌面左侧竖排、窄屏顶部横向滚动，选中分区记在 ?tab=），一次只显示一个分区；
// 载入 / 保存 / 未保存提示；各分区卡片 v-model 各自的设置片段。密钥字段 "******" 表示已设置且不修改。
// 「代理订阅」分区走自己的接口即时生效，不属于设置表单
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { onBeforeRouteLeave, useRoute, useRouter } from 'vue-router'
import { NButton, NCard, NCheckbox, NCheckboxGroup, NSpace, NSpin, NTag, NText, useThemeVars } from 'naive-ui'
import { egressApi, settingsApi } from '@/api'
import type { EventType, Settings } from '@/api/types'
import { useAction, useAsync, useBusy } from '@/composables/useAsync'
import { refreshEgressExits } from '@/composables/useEgressExits'
import { eventMeta, notifyResultMeta, type TagMeta } from '@/utils/labels'
import PageHeader from '@/components/PageHeader.vue'
import BarkCard from '@/components/settings/BarkCard.vue'
import EgressCard from '@/components/settings/EgressCard.vue'
import EmailCard from '@/components/settings/EmailCard.vue'
import OrdersCard from '@/components/settings/OrdersCard.vue'
import AccountsCard from '@/components/settings/AccountsCard.vue'
import AutoWatchCard from '@/components/settings/AutoWatchCard.vue'
import SmsCard from '@/components/settings/SmsCard.vue'
import MailCard from '@/components/settings/MailCard.vue'
import PollingCard from '@/components/settings/PollingCard.vue'
import SolverCard from '@/components/settings/SolverCard.vue'
import TelegramCard from '@/components/settings/TelegramCard.vue'
import UpdateCard from '@/components/settings/UpdateCard.vue'
import ProxyPoolSection from '@/components/settings/ProxyPoolSection.vue'

type SectionKey = 'general' | 'notify' | 'egress' | 'proxypool' | 'solver' | 'polling' | 'accounts'
interface Section {
  key: SectionKey
  label: string
  /** 该分区编辑的设置字段，用于分区的未保存标记；代理订阅不属于设置表单 */
  fields: (keyof Settings)[]
}
const sections: Section[] = [
  { key: 'general', label: '通用', fields: [] },
  { key: 'notify', label: '通知', fields: ['telegram', 'email', 'bark', 'notify_events'] },
  { key: 'egress', label: '出口', fields: ['egress'] },
  { key: 'proxypool', label: '代理订阅', fields: [] },
  { key: 'solver', label: '验证码求解', fields: ['solver'] },
  { key: 'polling', label: '轮询与下单', fields: ['polling', 'orders', 'auto_watch'] },
  { key: 'accounts', label: '账号与收信', fields: ['accounts', 'sms', 'mail'] },
]

const notifyEventOrder: EventType[] = ['restock', 'order', 'challenge', 'account', 'price_change', 'new_product', 'sold_out', 'poll_error', 'watch']
const notifyOptions = notifyEventOrder.map((item) => ({ value: item, label: eventMeta[item].label }))

const route = useRoute()
const router = useRouter()
const themeVars = useThemeVars()
const tab = computed<SectionKey>(() => {
  const value = String(route.query.tab ?? '')
  return sections.some((item) => item.key === value) ? (value as SectionKey) : 'general'
})
const selectTab = (key: SectionKey) => {
  if (key !== tab.value) void router.replace({ query: { ...route.query, tab: key } })
}

const act = useAction()
const { isBusy, track } = useBusy()
const form = ref<Settings | null>(null)
const savedSnapshot = ref('')
const testResults = ref<TagMeta[] | null>(null)

// 表单直接就是请求体：密钥字段由 SecretInput 维持 "******" / 新值 / 空串
const applySettings = (settings: Settings) => {
  form.value = settings
  savedSnapshot.value = JSON.stringify(settings)
}

const { loading, run } = useAsync(async () => {
  const settings = await settingsApi.get()
  applySettings(settings)
  return settings
})

const dirty = computed<boolean>(() => form.value !== null && JSON.stringify(form.value) !== savedSnapshot.value)
// 有未保存修改的分区（导航上加圆点）
const dirtySections = computed<Set<SectionKey>>(() => {
  const current = form.value
  if (!current || !dirty.value) return new Set()
  const saved = JSON.parse(savedSnapshot.value) as Settings
  return new Set(
    sections
      .filter((section) => section.fields.some((field) => JSON.stringify(current[field]) !== JSON.stringify(saved[field])))
      .map((section) => section.key),
  )
})

const save = async (): Promise<boolean> => {
  const current = form.value
  if (!current) return false
  const saved = await track('save', () => act(() => settingsApi.save(current), '已保存'))
  if (!saved) return false
  applySettings(saved)
  void refreshEgressExits() // 自建代理可能有增删改
  return true
}

const testNotify = async () => {
  if (dirty.value && !(await save())) return
  const result = await track('notify', () => act(() => settingsApi.testNotify()))
  if (result) testResults.value = Object.entries(result.results).map(([channel, value]) => notifyResultMeta(channel, value))
}

// 测试前先保存，保证服务端用的是当前填写的地址
const testEgress = async (id: string) => {
  if (dirty.value && !(await save())) return null
  return act(() => egressApi.test(id))
}

// 未保存离开提示：路由切换 + 刷新 / 关闭标签页
onBeforeRouteLeave(() => {
  if (!dirty.value) return true
  return window.confirm('设置尚未保存，确定离开？')
})
const beforeUnload = (event: BeforeUnloadEvent) => {
  if (!dirty.value) return
  event.preventDefault()
}
window.addEventListener('beforeunload', beforeUnload)
onBeforeUnmount(() => window.removeEventListener('beforeunload', beforeUnload))

onMounted(() => {
  void run()
})
</script>

<template>
  <div class="page">
    <PageHeader title="设置" subtitle="版本更新、通知、出口与代理订阅、验证码求解、轮询下单、账号收信">
      <n-tag v-if="dirty" type="warning" size="small" :bordered="false" style="align-self: center">未保存</n-tag>
      <n-button type="primary" :loading="isBusy('save')" :disabled="!dirty" @click="save">保存</n-button>
    </PageHeader>
    <div class="settings-layout">
      <nav class="section-nav" :style="{ '--nav-bg': themeVars.bodyColor, '--nav-active': themeVars.primaryColor, '--nav-hover': themeVars.hoverColor }">
        <button
          v-for="section in sections"
          :key="section.key"
          type="button"
          class="nav-item"
          :class="{ active: tab === section.key }"
          @click="selectTab(section.key)"
        >
          {{ section.label }}
          <span v-if="dirtySections.has(section.key)" class="dirty-dot" title="有未保存的修改" />
        </button>
      </nav>
      <div class="section-body">
        <ProxyPoolSection v-if="tab === 'proxypool'" />
        <n-spin v-else :show="loading && !form">
          <template v-if="form">
            <div v-if="tab === 'general'" class="cards">
              <UpdateCard />
            </div>
            <div v-else-if="tab === 'notify'" class="cards">
              <TelegramCard v-model="form.telegram" />
              <EmailCard v-model="form.email" />
              <BarkCard v-model="form.bark" />
              <n-card title="通知事件" size="small">
                <n-checkbox-group v-model:value="form.notify_events">
                  <n-space item-style="display: flex">
                    <n-checkbox v-for="option in notifyOptions" :key="option.value" :value="option.value" :label="option.label" />
                  </n-space>
                </n-checkbox-group>
                <div class="test">
                  <n-button :loading="isBusy('notify')" @click="testNotify">发送测试通知</n-button>
                  <n-text v-if="dirty" depth="3" style="font-size: 12px">将先保存当前修改</n-text>
                </div>
                <n-space v-if="testResults" :size="8" style="margin-top: 10px">
                  <n-tag v-for="item in testResults" :key="item.label" :type="item.type" size="small" :bordered="false">{{ item.label }}</n-tag>
                </n-space>
              </n-card>
            </div>
            <EgressCard v-else-if="tab === 'egress'" v-model="form.egress" :test="testEgress" />
            <div v-else-if="tab === 'solver'" class="cards">
              <SolverCard v-model="form.solver" />
            </div>
            <div v-else-if="tab === 'polling'" class="cards">
              <PollingCard v-model="form.polling" />
              <OrdersCard v-model="form.orders" />
              <AutoWatchCard v-model="form.auto_watch" />
            </div>
            <div v-else-if="tab === 'accounts'" class="cards">
              <AccountsCard v-model="form.accounts" />
              <SmsCard v-model="form.sms" />
              <MailCard v-model="form.mail" />
            </div>
          </template>
          <div v-else class="placeholder" />
        </n-spin>
      </div>
    </div>
  </div>
</template>

<style scoped>
.settings-layout {
  display: grid;
  grid-template-columns: 150px minmax(0, 1fr);
  gap: 20px;
  align-items: start;
}
.section-nav {
  position: sticky;
  top: 12px;
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.nav-item {
  position: relative;
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 8px 12px;
  border: none;
  border-radius: 6px;
  background: transparent;
  color: inherit;
  font: inherit;
  font-size: 14px;
  text-align: left;
  white-space: nowrap;
  cursor: pointer;
}
.nav-item:hover {
  background: var(--nav-hover);
}
.nav-item.active {
  color: var(--nav-active);
  font-weight: 600;
  background: color-mix(in srgb, var(--nav-active) 12%, transparent);
}
.dirty-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: #f0a020;
}
.section-body {
  min-width: 0;
}
/* 窄屏：导航变成顶部横向滚动条，吸顶 */
@media (max-width: 768px) {
  .settings-layout {
    grid-template-columns: minmax(0, 1fr);
    gap: 12px;
  }
  .section-nav {
    top: 0;
    z-index: 5;
    flex-direction: row;
    overflow-x: auto;
    margin: 0 -16px;
    padding: 6px 16px;
    background: var(--nav-bg);
    scrollbar-width: none;
  }
  .section-nav::-webkit-scrollbar {
    display: none;
  }
  .nav-item {
    flex-shrink: 0;
    padding: 6px 12px;
    border-radius: 16px;
    font-size: 13px;
  }
}
.cards {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(min(380px, 100%), 1fr));
  gap: 14px;
  align-items: start;
}
.test {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 10px;
  margin-top: 16px;
}
.placeholder {
  min-height: 200px;
}
</style>
