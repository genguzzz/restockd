<script setup lang="ts">
// 设置页：所有分区依次排在一个滚动容器里，子导航（桌面左侧竖排、窄屏顶部横向）点击平滑滚动到分区，
// 滚动时高亮当前分区并记在 ?tab=（可直接打开某个分区）；
// 载入 / 保存 / 未保存提示；各分区卡片 v-model 各自的设置片段。密钥字段 "******" 表示已设置且不修改。
// 「代理订阅」分区走自己的接口即时生效，不属于设置表单
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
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
const isSection = (value: unknown): value is SectionKey => sections.some((item) => item.key === value)
const tab = ref<SectionKey>(isSection(route.query.tab) ? route.query.tab : 'general')

// ---- 滚动容器与分区定位 ----
const scroller = ref<HTMLElement | null>(null)
const navEl = ref<HTMLElement | null>(null)
const sectionEls = new Map<SectionKey, HTMLElement>()
const setSectionEl = (key: SectionKey) => (el: unknown) => {
  if (el instanceof HTMLElement) sectionEls.set(key, el)
  else sectionEls.delete(key)
}
// 点击导航后平滑滚动期间不按滚动位置改高亮，免得高亮在途经的分区上跳动
let scrollingTo: SectionKey | null = null
let settleTimer: number | undefined

const syncQuery = (key: SectionKey) => {
  if (route.query.tab !== key) void router.replace({ query: { ...route.query, tab: key } })
}
// 窄屏横向导航：把高亮项滚进可见区
const revealNavItem = (key: SectionKey) => {
  const nav = navEl.value
  const item = nav?.querySelector<HTMLElement>(`[data-key="${key}"]`)
  if (!nav || !item || nav.scrollWidth <= nav.clientWidth) return
  nav.scrollTo({ left: item.offsetLeft - (nav.clientWidth - item.offsetWidth) / 2, behavior: 'smooth' })
}
const setActive = (key: SectionKey) => {
  if (tab.value === key) return
  tab.value = key
  syncQuery(key)
  revealNavItem(key)
}

const scrollToSection = (key: SectionKey, smooth = true) => {
  const container = scroller.value
  const el = sectionEls.get(key)
  if (!container || !el) return
  const top = el.getBoundingClientRect().top - container.getBoundingClientRect().top + container.scrollTop
  if (smooth) {
    scrollingTo = key
    window.clearTimeout(settleTimer)
    settleTimer = window.setTimeout(() => (scrollingTo = null), 900) // 兜底：不支持 scrollend 的浏览器
  }
  container.scrollTo({ top, behavior: smooth ? 'smooth' : 'auto' })
}
const selectTab = (key: SectionKey) => {
  tab.value = key
  syncQuery(key)
  revealNavItem(key)
  scrollToSection(key)
}

// 当前分区 = 顶部越过容器上沿（留 48px 余量）的最后一个分区；滚到底时取最后一个
const onScroll = () => {
  const container = scroller.value
  if (!container || scrollingTo) return
  const atBottom = container.scrollTop + container.clientHeight >= container.scrollHeight - 4
  const containerTop = container.getBoundingClientRect().top
  let current: SectionKey = sections[0].key
  for (const section of sections) {
    const el = sectionEls.get(section.key)
    if (el && el.getBoundingClientRect().top - containerTop <= 48) current = section.key
  }
  if (atBottom) current = sections[sections.length - 1].key
  setActive(current)
}
const onScrollEnd = () => {
  if (!scrollingTo) return
  window.clearTimeout(settleTimer)
  scrollingTo = null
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
  const first = form.value === null
  applySettings(settings)
  // 首次载入后定位到地址栏里的分区
  if (first && tab.value !== 'general') {
    await nextTick()
    scrollToSection(tab.value, false)
  }
  return settings
})

// 浏览器前进后退改了 ?tab：滚过去
watch(
  () => route.query.tab,
  (value) => {
    if (isSection(value) && value !== tab.value) selectTab(value)
  },
)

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

const onRemoveProxy = (id: string) => {
  if (form.value) form.value.solver.exits = form.value.solver.exits.filter((item) => item !== id)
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
onBeforeUnmount(() => {
  window.removeEventListener('beforeunload', beforeUnload)
  window.clearTimeout(settleTimer)
})

onMounted(() => {
  void run()
})
</script>

<template>
  <div class="page settings-page">
    <PageHeader title="设置" subtitle="版本更新、通知、出口与代理订阅、验证码求解、轮询下单、账号收信">
      <n-tag v-if="dirty" type="warning" size="small" :bordered="false" style="align-self: center">未保存</n-tag>
      <n-button type="primary" :loading="isBusy('save')" :disabled="!dirty" @click="save">保存</n-button>
    </PageHeader>
    <div class="settings-layout">
      <nav
        ref="navEl"
        class="section-nav"
        :style="{ '--nav-active': themeVars.primaryColor, '--nav-hover': themeVars.hoverColor }"
      >
        <button
          v-for="section in sections"
          :key="section.key"
          type="button"
          class="nav-item"
          :data-key="section.key"
          :class="{ active: tab === section.key }"
          @click="selectTab(section.key)"
        >
          {{ section.label }}
          <span v-if="dirtySections.has(section.key)" class="dirty-dot" title="有未保存的修改" />
        </button>
      </nav>
      <div ref="scroller" class="section-scroller" @scroll.passive="onScroll" @scrollend="onScrollEnd">
        <n-spin v-if="!form" :show="loading">
          <div class="placeholder" />
        </n-spin>
        <template v-else>
          <section :ref="setSectionEl('general')" class="section">
            <div class="cards">
              <UpdateCard />
            </div>
          </section>
          <section :ref="setSectionEl('notify')" class="section">
            <h3 class="section-title">通知</h3>
            <div class="cards">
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
          </section>
          <section :ref="setSectionEl('egress')" class="section">
            <EgressCard v-model="form.egress" :test="testEgress" @remove="onRemoveProxy" />
          </section>
          <section :ref="setSectionEl('proxypool')" class="section">
            <h3 class="section-title">代理订阅</h3>
            <ProxyPoolSection />
          </section>
          <section :ref="setSectionEl('solver')" class="section">
            <div class="cards">
              <SolverCard v-model="form.solver" :proxies="form.egress.proxies" />
            </div>
          </section>
          <section :ref="setSectionEl('polling')" class="section">
            <h3 class="section-title">轮询与下单</h3>
            <div class="cards">
              <PollingCard v-model="form.polling" />
              <OrdersCard v-model="form.orders" />
              <AutoWatchCard v-model="form.auto_watch" />
            </div>
          </section>
          <section :ref="setSectionEl('accounts')" class="section">
            <h3 class="section-title">账号与收信</h3>
            <div class="cards">
              <AccountsCard v-model="form.accounts" />
              <SmsCard v-model="form.sms" />
              <MailCard v-model="form.mail" />
            </div>
          </section>
        </template>
      </div>
    </div>
  </div>
</template>

<style scoped>
/* 整页正好占满内容区高度（顶栏 57px）：外层不滚，只有右侧分区容器滚动 */
.settings-page {
  display: flex;
  flex-direction: column;
  height: calc(100dvh - 57px);
  box-sizing: border-box;
  padding-bottom: 0;
}
.settings-layout {
  flex: 1;
  min-height: 0;
  display: grid;
  grid-template-columns: 150px minmax(0, 1fr);
  gap: 20px;
}
.section-nav {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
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
  transition: background-color 0.15s, color 0.15s;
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
.section-scroller {
  min-width: 0;
  min-height: 0;
  overflow-x: hidden;
  overflow-y: auto;
  overscroll-behavior: contain;
  padding: 0 4px 40px 0;
}
.section {
  min-width: 0;
}
.section + .section {
  margin-top: 28px;
}
.section-title {
  margin: 0 0 10px;
  font-size: 15px;
  font-weight: 600;
}
/* 最后一个分区也能滚到顶部，点导航时停在标题处 */
.section:last-child {
  min-height: calc(100% - 40px);
}
/* 窄屏：导航变成顶部横向滚动条（在滚动容器外，始终可见） */
@media (max-width: 768px) {
  .settings-page {
    height: calc(100dvh - 57px);
  }
  .settings-layout {
    grid-template-columns: minmax(0, 1fr);
    grid-template-rows: auto minmax(0, 1fr);
    gap: 8px;
  }
  .section-nav {
    flex-direction: row;
    overflow-x: auto;
    margin: 0 -16px;
    padding: 4px 16px;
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
  .section-scroller {
    padding-right: 0;
  }
}
.cards {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(min(380px, 100%), 1fr));
  gap: 14px;
  align-items: start;
  min-width: 0;
}
.cards > * {
  min-width: 0;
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
