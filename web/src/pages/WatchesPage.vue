<script setup lang="ts">
// 关注与锁单页：站点多选筛选、关键词搜索、排序（下拉预设 + 表头点击）、内联开关、算价 / 试下单 / 立即锁单（防重复）/ 编辑 / 删除。
// ?site=&product= 只看某个商品的规则（商品页「已关注」跳来）；商品名跳商品页，「已锁」次数跳这条规则的订单
import { useIsMobile } from '@/composables/useIsMobile'
import { computed, h, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import {
  NButton,
  NCard,
  NDataTable,
  NDescriptions,
  NDescriptionsItem,
  NIcon,
  NInput,
  NModal,
  NSelect,
  NSpace,
  NSwitch,
  NTag,
  NText,
  NTooltip,
  useMessage,
  type DataTableColumns,
  type DataTableInst,
} from 'naive-ui'
import { FlashOutline } from '@vicons/ionicons5'
import { POOL_ACCOUNT, POOL_LABEL } from '@/utils/pool'
import { accountsApi, productsApi, watchesApi } from '@/api'
import type { Account, Order, Product, Quote, Watch, WatchInput } from '@/api/types'
import { useAction, useAsync, useBusy } from '@/composables/useAsync'
import { onLive } from '@/composables/useLive'
import { priorOfProduct, useOrderPlacer } from '@/composables/useOrderPlacer'
import { useSites } from '@/composables/useSites'
import { useEgressExits } from '@/composables/useEgressExits'
import { productLink, ordersLink } from '@/utils/links'
import { removeById, upsertById } from '@/utils/list'
import { cycleMonths, unwrapOrders } from '@/utils/orderSpec'
import {
  WATCH_SORT_OPTIONS,
  buildWatchSiteOptions,
  filterWatches,
  isWatchSortKey,
  sortWatches,
  watchAccountIds,
  watchProductName,
  watchTimeMs,
  type WatchSortKey,
} from '@/utils/watches'
import ConfirmButton from '@/components/ConfirmButton.vue'
import CycleLabel from '@/components/CycleLabel.vue'
import MoneyText from '@/components/MoneyText.vue'
import OrderResultModal from '@/components/OrderResultModal.vue'
import PageHeader from '@/components/PageHeader.vue'
import TimeAgo from '@/components/TimeAgo.vue'
import WatchFormDrawer from '@/components/WatchFormDrawer.vue'

type ToggleField = 'auto_order' | 'enabled'

const SORT_STORAGE_KEY = 'restockd.watches.sort'
const readSort = (querySort: unknown): WatchSortKey => {
  if (isWatchSortKey(querySort)) return querySort
  try {
    const saved = localStorage.getItem(SORT_STORAGE_KEY)
    return isWatchSortKey(saved) ? saved : 'site_asc'
  } catch {
    return 'site_asc'
  }
}

const sortSelectOptions = WATCH_SORT_OPTIONS.map((opt) => ({ value: opt.value, label: opt.label }))

const message = useMessage()
const act = useAction()
const place = useOrderPlacer()
const route = useRoute()
const router = useRouter()
const { isBusy, track } = useBusy()
const { sites, siteNames } = useSites()
const watches = ref<Watch[]>([])
const accounts = ref<Account[]>([])
const products = ref<Product[]>([])
const { label: egressLabel } = useEgressExits()
const tableRef = ref<DataTableInst | null>(null)
const drawerShow = ref(false)
const editing = ref<Watch | null>(null)
const quote = ref<Quote | null>(null)
const orderResults = ref<Order[]>([])

// ---------- 筛选与排序（站点与 URL query 同步，排序同时记住在 localStorage） ----------
const listParam = (value: unknown): string[] => (typeof value === 'string' ? value.split(',').filter(Boolean) : [])
const setQuery = (patch: Record<string, string | undefined>): void => {
  void router.replace({ query: { ...route.query, ...patch } })
}

const siteFilter = computed<string[]>({
  get: () => listParam(route.query.site),
  set: (value) => setQuery({ site: value.length ? value.join(',') : undefined, product: undefined }),
})
// 只看某个商品的规则（需同时带 site）
const productFilter = computed(() => (typeof route.query.product === 'string' && siteFilter.value.length === 1 ? route.query.product : ''))
const clearProductFilter = () => setQuery({ product: undefined })
const keyword = ref(typeof route.query.q === 'string' ? route.query.q : '')
const sortBy = ref<WatchSortKey>(readSort(route.query.sort))

watch(sortBy, (value) => {
  try {
    localStorage.setItem(SORT_STORAGE_KEY, value)
  } catch {
    // 忽略
  }
  setQuery({ sort: value === 'site_asc' ? undefined : value })
  tableRef.value?.clearSorter()
})

function toggleSite(siteId: string): void {
  const current = siteFilter.value
  siteFilter.value = current.includes(siteId) ? current.filter((item) => item !== siteId) : [...current, siteId]
}

function resetFilters(): void {
  keyword.value = ''
  siteFilter.value = []
}
// 只看单个商品的规则时，若还没有规则，「新建关注」直接带上这个商品
const focusedProduct = computed(() => (productFilter.value ? productMap.value.get(`${siteFilter.value[0]}/${productFilter.value}`) : undefined))

const accountLabels = computed<Record<string, string>>(() => ({
  ...Object.fromEntries(accounts.value.map((item) => [item.id, item.label])),
  [POOL_ACCOUNT]: POOL_LABEL,
}))
const productMap = computed<Map<string, Product>>(() => new Map(products.value.map((item) => [`${item.site_id}/${item.id}`, item])))

const siteOptions = computed(() => buildWatchSiteOptions(watches.value, sites.value, siteFilter.value))
const hasFilter = computed(() => siteFilter.value.length > 0 || keyword.value.trim().length > 0 || Boolean(productFilter.value))
const visibleWatches = computed<Watch[]>(() => {
  const lookup = { siteNames: siteNames.value, accountLabels: accountLabels.value, productMap: productMap.value }
  const scoped = productFilter.value ? watches.value.filter((item) => item.product_id === productFilter.value) : watches.value
  const filtered = filterWatches(scoped, { sites: siteFilter.value, keyword: keyword.value }, lookup)
  return sortWatches(filtered, sortBy.value, lookup)
})

const productOf = (row: Watch): Product | undefined => productMap.value.get(`${row.site_id}/${row.product_id}`)
const currencyOf = (row: Watch): string | null => {
  const prices = productOf(row)?.prices ?? []
  const price = prices.find((item) => item.cycle === row.cycle) ?? prices[0]
  return price?.amount.currency ?? null
}

// 去掉只读字段，得到可提交的请求体
function toInput(row: Watch): WatchInput {
  const { id: _id, orders_placed: _placed, created_at: _created, last_triggered: _triggered, product_name: _name, ...input } = row
  return input
}

const { loading, run: loadWatches } = useAsync(async () => {
  watches.value = await watchesApi.list()
  return watches.value
})

async function loadLookups(): Promise<void> {
  const [accountList, productList] = await Promise.allSettled([accountsApi.list(), productsApi.list()])
  if (accountList.status === 'fulfilled') accounts.value = accountList.value
  if (productList.status === 'fulfilled') products.value = productList.value
}

function replaceWatch(saved: Watch): void {
  watches.value = upsertById(watches.value, saved, { prepend: true })
}

// 内联开关：先乐观更新，失败回滚
async function toggle(row: Watch, field: ToggleField, value: boolean): Promise<void> {
  if (field === 'auto_order' && value && watchAccountIds(row).length === 0) {
    message.warning('请先编辑该关注并选择下单账号')
    return
  }
  replaceWatch({ ...row, [field]: value })
  const saved = await track(`${row.id}:${field}`, () => act(() => watchesApi.update(row.id, { ...toInput(row), [field]: value })))
  replaceWatch(saved ?? row)
}

async function runQuote(row: Watch): Promise<void> {
  const result = await track(`${row.id}:quote`, () => act(() => watchesApi.quote(row.id)))
  if (result) quote.value = result
}

// 立即锁单已由 ConfirmButton 确认；有效期内重复锁单或后端 409 时再确认一次并带 force
async function runOrder(row: Watch, dryRun: boolean): Promise<void> {
  const product = productOf(row)
  const result = await track(`${row.id}:${dryRun ? 'dry' : 'order'}`, () =>
    place((force) => watchesApi.order(row.id, dryRun, force), { dryRun, prior: product ? priorOfProduct(product) : null }),
  )
  if (!result) return
  orderResults.value = unwrapOrders(result)
  if (!dryRun) {
    void loadWatches()
    void loadLookups()
  }
}

async function removeWatch(row: Watch): Promise<void> {
  if (await act(() => watchesApi.remove(row.id), '已删除')) watches.value = removeById(watches.value, row.id)
}

function openDrawer(row: Watch | null): void {
  editing.value = row
  drawerShow.value = true
}

function onSaved(saved: Watch): void {
  replaceWatch(saved)
  void loadWatches()
}

onLive('order', () => void loadWatches())

onMounted(() => {
  void loadWatches()
  void loadLookups()
})

const optionsSummary = (row: Watch): string =>
  Object.entries(row.options ?? {})
    .map(([key, value]) => `${key}=${value}`)
    .join(', ')

const compareText = (a: string, b: string): number =>
  a.localeCompare(b, undefined, { numeric: true, sensitivity: 'base' })

const isMobile = useIsMobile()
const columns = computed<DataTableColumns<Watch>>(() => [
  {
    title: '商品',
    key: 'product',
    minWidth: 200,
    fixed: isMobile.value ? undefined : 'left',
    sorter: (a, b) =>
      compareText(watchProductName(a, productMap.value), watchProductName(b, productMap.value)) ||
      compareText(siteNames.value[a.site_id] ?? a.site_id, siteNames.value[b.site_id] ?? b.site_id),
    render: (row) => {
      const name = watchProductName(row, productMap.value)
      const badges = [
        row.origin === 'auto' ? h(NTag, { size: 'tiny', type: 'info', bordered: false }, () => '自动') : null,
        row.auto_paused ? h(NTag, { size: 'tiny', type: 'warning', bordered: false }, () => '冷门停用') : null,
      ].filter(Boolean)
      return h('div', [
        h(RouterLink, { to: productLink(row.site_id, row.product_id), class: 'product-link', title: '在商品页查看' }, () => name),
        h(NSpace, { size: 4, align: 'center' }, () => [
          h(NText, { depth: 3, style: 'font-size: 12px' }, () => siteNames.value[row.site_id] ?? row.site_id),
          ...badges,
        ]),
      ])
    },
  },
  {
    title: '周期',
    key: 'cycle',
    width: 85,
    sorter: (a, b) => (cycleMonths[a.cycle] ?? 99) - (cycleMonths[b.cycle] ?? 99),
    render: (row) => h(CycleLabel, { cycle: row.cycle }),
  },
  {
    title: '配置',
    key: 'options',
    minWidth: 140,
    render: (row) => {
      const parts = [optionsSummary(row), row.os ? `os=${row.os}` : '', row.qty > 1 ? `×${row.qty}` : ''].filter(Boolean)
      return parts.length ? h(NText, { depth: 2, style: 'font-size: 12px' }, () => parts.join(', ')) : '-'
    },
  },
  { title: '优惠码', key: 'coupon', width: 100, render: (row) => row.coupon || '-' },
  {
    title: '账号 / 出口',
    key: 'account_id',
    width: 175,
    sorter: (a, b) => {
      const a0 = watchAccountIds(a)[0]
      const b0 = watchAccountIds(b)[0]
      return compareText(a0 ? accountLabels.value[a0] ?? a0 : '', b0 ? accountLabels.value[b0] ?? b0 : '')
    },
    render: (row) => {
      const ids = watchAccountIds(row)
      const names = ids.map((id) => accountLabels.value[id] ?? id)
      const egressList = row.egress ?? []
      const egressText = egressList.length > 0 ? egressList.map((id) => egressLabel(id)).join(', ') : ''
      if (ids.length === 0) return h(NText, { depth: 3 }, () => '未设置')
      const head =
        ids.length === 1
          ? ids[0] === POOL_ACCOUNT
            ? h(NTag, { size: 'tiny', type: 'success', bordered: false }, () => POOL_LABEL)
            : h('span', names[0])
          : h(
              NTooltip,
              null,
              {
                trigger: () =>
                  h(NSpace, { size: 4, align: 'center' }, () => [
                    h('span', `${names[0]} +${ids.length - 1}`),
                    h(NTag, { size: 'tiny', type: 'info', bordered: false }, () => `并发 ×${ids.length}`),
                  ]),
                default: () => names.join('、'),
              },
            )
      if (!egressText) return head
      return h('div', { style: 'display: flex; flex-direction: column; gap: 2px' }, [
        head,
        h(NText, { depth: 3, style: 'font-size: 11px' }, () => `出口: ${egressText}`),
      ])
    },
  },
  {
    title: '自动锁单',
    key: 'auto_order',
    width: 100,
    sorter: (a, b) => Number(a.auto_order) - Number(b.auto_order),
    render: (row) =>
      h(NSwitch, {
        size: 'small',
        value: row.auto_order,
        loading: isBusy(`${row.id}:auto_order`),
        onUpdateValue: (value: boolean) => void toggle(row, 'auto_order', value),
      }),
  },
  {
    title: '启用',
    key: 'enabled',
    width: 80,
    sorter: (a, b) => Number(a.enabled) - Number(b.enabled),
    render: (row) =>
      h(NSwitch, {
        size: 'small',
        value: row.enabled,
        loading: isBusy(`${row.id}:enabled`),
        onUpdateValue: (value: boolean) => void toggle(row, 'enabled', value),
      }),
  },
  {
    title: '已锁 / 上限',
    key: 'orders',
    width: 110,
    sorter: (a, b) => a.orders_placed - b.orders_placed || (a.max_orders || Number.MAX_SAFE_INTEGER) - (b.max_orders || Number.MAX_SAFE_INTEGER),
    render: (row) => {
      const text = `${row.orders_placed} / ${row.max_orders > 0 ? row.max_orders : '∞'}`
      return row.orders_placed > 0 ? h(RouterLink, { to: ordersLink({ watch: row.id }), class: 'product-link', title: '这条规则的订单' }, () => text) : text
    },
  },
  {
    title: '价格上限',
    key: 'max_price_cents',
    width: 105,
    sorter: (a, b) => (a.max_price_cents || Number.MAX_SAFE_INTEGER) - (b.max_price_cents || Number.MAX_SAFE_INTEGER),
    render: (row) => {
      if (!row.max_price_cents) return h(NText, { depth: 3 }, () => '不限')
      return h(MoneyText, { money: { cents: row.max_price_cents, currency: currencyOf(row) ?? '' } })
    },
  },
  {
    title: '上次触发',
    key: 'last_triggered',
    width: 105,
    sorter: (a, b) => watchTimeMs(a.last_triggered) - watchTimeMs(b.last_triggered),
    render: (row) => h(TimeAgo, { value: row.last_triggered }),
  },
  {
    title: '操作',
    key: 'actions',
    width: 348,
    fixed: isMobile.value ? undefined : 'right',
    render: (row) =>
      h(NSpace, { size: 6, wrap: true }, () => [
        h(NButton, { size: 'small', onClick: () => openDrawer(row) }, () => '编辑'),
        h(NButton, { size: 'small', secondary: true, loading: isBusy(`${row.id}:quote`), onClick: () => void runQuote(row) }, () => '算价'),
        h(
          NButton,
          { size: 'small', secondary: true, type: 'info', loading: isBusy(`${row.id}:dry`), onClick: () => void runOrder(row, true) },
          () => '试下单',
        ),
        h(
          ConfirmButton,
          {
            text: watchAccountIds(row).length > 1 ? `并发锁单(${watchAccountIds(row).length})` : '立即锁单',
            type: 'primary',
            confirm:
              watchAccountIds(row).length > 1
                ? `将使用 ${watchAccountIds(row).length} 个账号并行在站点创建 ${watchAccountIds(row).length} 笔真实的未支付订单（需在站点内手动付款），确定继续？`
                : '将用所选账号在站点创建一笔真实的未支付订单（需在站点内手动付款），确定继续？',
            disabled: watchAccountIds(row).length === 0,
            action: () => runOrder(row, false),
          },
          { icon: () => h(NIcon, null, () => h(FlashOutline)) },
        ),
        h(ConfirmButton, { text: '删除', type: 'error', secondary: true, confirm: '确定删除这条关注？', action: () => removeWatch(row) }),
      ]),
  },
])
</script>

<template>
  <div class="page">
    <page-header title="关注与锁单" subtitle="补货时通知，并可按规则自动锁单（创建未支付订单）">
      <n-button type="primary" @click="openDrawer(null)">新建关注</n-button>
    </page-header>

    <div v-if="watches.length > 0 || hasFilter" class="toolbar">
      <div class="site-chips" aria-label="按站点筛选">
        <n-tag checkable :checked="siteFilter.length === 0" @update:checked="siteFilter = []">
          全部<span class="chip-count">{{ watches.length }}</span>
        </n-tag>
        <n-tag
          v-for="option in siteOptions"
          :key="option.value"
          checkable
          :checked="siteFilter.includes(option.value)"
          @update:checked="toggleSite(option.value)"
        >
          {{ option.label }}<span class="chip-count">{{ option.count }}</span>
        </n-tag>
      </div>

      <div class="controls">
        <n-input v-model:value="keyword" size="small" placeholder="搜索商品 / 账号 / 优惠码" clearable class="keyword" />
        <n-button v-if="hasFilter" size="small" quaternary @click="resetFilters">清空筛选</n-button>
        <span class="sort-wrap">
          <n-text depth="3" class="meta-text">排序</n-text>
          <n-select v-model:value="sortBy" :options="sortSelectOptions" size="small" class="sort-select" />
        </span>
        <n-text depth="3" class="meta-text">显示 {{ visibleWatches.length }} / {{ watches.length }} 条</n-text>
      </div>
      <div v-if="productFilter" class="focus-bar">
        <n-text depth="2">
          只看商品
          <router-link :to="productLink(siteFilter[0], productFilter)" class="product-link">{{ focusedProduct?.name ?? productFilter }}</router-link>
          的关注规则
        </n-text>
        <n-button size="small" secondary @click="clearProductFilter">显示站点全部规则</n-button>
      </div>
    </div>

    <n-card size="small" :content-style="{ padding: 0 }">
      <n-data-table
        ref="tableRef"
        :columns="columns"
        :data="visibleWatches"
        :loading="loading"
        :row-key="(row: Watch) => row.id"
        :scroll-x="1460"
        size="small"
        :bordered="false"
      >
        <template #empty>
          <n-space vertical align="center" :size="8" style="padding: 24px 0">
            <template v-if="hasFilter">
              <n-text depth="3">没有符合筛选条件的关注</n-text>
              <n-button size="small" secondary @click="resetFilters">查看全部关注</n-button>
            </template>
            <template v-else>
              <n-text depth="3">还没有关注，可在商品页点「关注」或直接新建</n-text>
              <n-button size="small" type="primary" secondary @click="openDrawer(null)">新建关注</n-button>
            </template>
          </n-space>
        </template>
      </n-data-table>
    </n-card>

    <watch-form-drawer v-model:show="drawerShow" :watch="editing" :product="editing ? null : focusedProduct ?? null" @saved="onSaved" />

    <n-modal :show="quote !== null" preset="card" title="算价结果" style="width: min(420px, 94vw)" @update:show="(value: boolean) => !value && (quote = null)">
      <n-descriptions v-if="quote" :column="1" label-placement="left" bordered size="small">
        <n-descriptions-item label="小计"><money-text :money="quote.subtotal" /></n-descriptions-item>
        <n-descriptions-item label="优惠"><money-text :money="quote.discount" /></n-descriptions-item>
        <n-descriptions-item label="合计"><money-text :money="quote.total" strong /></n-descriptions-item>
        <n-descriptions-item label="优惠码">
          <n-tag size="small" :type="quote.coupon_valid ? 'success' : 'default'" :bordered="false">
            {{ quote.coupon_valid ? '有效' : '无效 / 未使用' }}
          </n-tag>
        </n-descriptions-item>
        <n-descriptions-item v-if="quote.message" label="说明">{{ quote.message }}</n-descriptions-item>
      </n-descriptions>
    </n-modal>

    <OrderResultModal
      :orders="orderResults"
      :account-labels="accountLabels"
      @close="orderResults = []"
      @cancelled="(value) => (orderResults = upsertById(orderResults, value))"
      @updated="(value) => (orderResults = upsertById(orderResults, value))"
    />
  </div>
</template>

<style scoped>
.focus-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
}
:deep(.product-link) {
  color: inherit;
  text-decoration: none;
  word-break: break-word;
}
:deep(.product-link:hover) {
  text-decoration: underline;
  text-underline-offset: 2px;
}
.toolbar {
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin-bottom: 12px;
}
.site-chips {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}
.chip-count {
  margin-left: 4px;
  opacity: 0.7;
  font-size: 12px;
}
.controls {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}
.keyword {
  width: min(260px, 100%);
}
.sort-wrap {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  margin-left: auto;
}
.sort-select {
  width: 210px;
}
.meta-text {
  font-size: 12px;
  white-space: nowrap;
}
@media (max-width: 767px) {
  .site-chips {
    flex-wrap: nowrap;
    overflow-x: auto;
    scrollbar-width: none;
    padding-bottom: 2px;
  }
  .site-chips::-webkit-scrollbar {
    display: none;
  }
  .site-chips > * {
    flex-shrink: 0;
  }
  .keyword {
    width: 100%;
  }
  .sort-wrap {
    margin-left: 0;
    flex: 1;
  }
  .sort-select {
    flex: 1;
    width: auto;
  }
}
</style>
