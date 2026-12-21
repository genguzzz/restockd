<script setup lang="ts">
// 订单页：锁单记录表格，实时推送新订单 / 状态变化；已锁单订单可直接扫码付款、跳转付款页或在站点取消。
// URL 筛选 ?site= &product= &account= &watch=（商品 / 关注 / 账号 / 事件流跳来）；站点、账号、商品、来源规则可点击跳转
import { computed, h, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'
import { NButton, NCard, NDataTable, NEllipsis, NIcon, NSpace, NTag, NText, type DataTableColumns } from 'naive-ui'
import { OpenOutline, QrCodeOutline, RefreshOutline } from '@vicons/ionicons5'
import { accountsApi, ordersApi } from '@/api'
import type { Account, Order } from '@/api/types'
import { useAsync } from '@/composables/useAsync'
import { onLive } from '@/composables/useLive'
import { useSites } from '@/composables/useSites'
import { useEgressExits } from '@/composables/useEgressExits'
import { formatDateTime } from '@/utils/format'
import { accountsLink, ordersLink, productLink, siteProductsLink, watchesLink } from '@/utils/links'
import { metaOf, orderStatusMeta } from '@/utils/labels'
import { upsertById } from '@/utils/list'
import { isPayable, safeHttpUrl } from '@/utils/url'
import PageHeader from '@/components/PageHeader.vue'
import MoneyText from '@/components/MoneyText.vue'
import CycleLabel from '@/components/CycleLabel.vue'
import CancelOrderButton from '@/components/CancelOrderButton.vue'
import PayQRModal, { type PayQRTarget } from '@/components/PayQRModal.vue'

const orders = ref<Order[]>([])
const accounts = ref<Account[]>([])
const { label: egressLabel } = useEgressExits()
const qrTarget = ref<PayQRTarget | null>(null)
const { siteNames } = useSites()
const accountLabels = computed<Record<string, string>>(() =>
  Object.fromEntries(accounts.value.map((item) => [item.id, item.label])),
)
const route = useRoute()
const router = useRouter()
const queryText = (key: string) => (typeof route.query[key] === 'string' ? (route.query[key] as string) : '')
const filter = computed(() => ({ site: queryText('site'), product: queryText('product'), account: queryText('account'), watch: queryText('watch') }))
const filtering = computed(() => Object.values(filter.value).some(Boolean))
const matchesFilter = (order: Order): boolean => {
  const f = filter.value
  return (
    (!f.site || order.site_id === f.site) &&
    (!f.product || order.product_id === f.product) &&
    (!f.account || order.account_id === f.account) &&
    (!f.watch || order.watch_id === f.watch)
  )
}
// 筛选条件的可读描述（显示在表格上方，可一键清除）
const filterChips = computed(() => {
  const f = filter.value
  const sample = f.product ? orders.value.find((item) => item.product_id === f.product) : undefined
  const chips: { key: string; label: string }[] = []
  if (f.site) chips.push({ key: 'site', label: `站点 ${siteNames.value[f.site] ?? f.site}` })
  if (f.product) chips.push({ key: 'product', label: `商品 ${sample?.product_name || f.product}` })
  if (f.account) chips.push({ key: 'account', label: `账号 ${accountLabels.value[f.account] ?? f.account}` })
  if (f.watch) chips.push({ key: 'watch', label: '来自一条关注规则' })
  return chips
})
const dropFilter = (key: string) => void router.replace({ query: { ...route.query, [key]: undefined } })

const { loading, run } = useAsync(async () => {
  const f = filter.value
  const [orderList, accountRes] = await Promise.all([
    ordersApi.list(filtering.value ? 1000 : 200, { site_id: f.site || undefined, product_id: f.product || undefined, account_id: f.account || undefined, watch_id: f.watch || undefined }),
    accountsApi.list().catch(() => null),
  ])
  orders.value = orderList
  if (accountRes) accounts.value = accountRes
  return orders.value
})

const openQR = (row: Order) => {
  qrTarget.value = { order: row }
}

const syncOrder = (order: Order) => {
  if (!matchesFilter(order)) return
  orders.value = upsertById(orders.value, order, { prepend: true })
  if (qrTarget.value?.order?.id === order.id) {
    qrTarget.value = { order }
  }
}

// 实时推送：按 id 更新，新订单插到最前
onLive('order', (order) => {
  syncOrder(order)
})

const link = (to: ReturnType<typeof productLink>, text: string, title?: string) => h(RouterLink, { to, class: 'cell-link', title }, () => text)
const ellipsis = (text: string, maxWidth: number) => h(NEllipsis, { style: `max-width: ${maxWidth}px` }, { default: () => text })

const columns = computed<DataTableColumns<Order>>(() => [
  { title: '时间', key: 'created_at', width: 160, render: (row) => formatDateTime(row.created_at) },
  {
    title: '站点',
    key: 'site_id',
    width: 105,
    render: (row) => link(siteProductsLink(row.site_id), siteNames.value[row.site_id] ?? row.site_id, '这个站点的商品'),
  },
  {
    title: '账号',
    key: 'account_id',
    width: 110,
    render: (row) =>
      row.account_id
        ? h(RouterLink, { to: accountsLink(row.site_id), class: 'cell-link', title: '站点账号' }, () => ellipsis(accountLabels.value[row.account_id] ?? row.account_id, 105))
        : '-',
  },
  {
    title: '出口',
    key: 'egress_id',
    width: 95,
    render: (row) =>
      row.egress_id ? h(NTag, { size: 'tiny', bordered: false }, { default: () => egressLabel(row.egress_id!) }) : '-',
  },
  {
    title: '商品',
    key: 'product_name',
    minWidth: 180,
    render: (row) => {
      const name = h(RouterLink, { to: productLink(row.site_id, row.product_id), class: 'cell-link', title: '在商品页查看' }, () =>
        ellipsis(row.product_name || row.product_id, 260),
      )
      const extra = [
        filter.value.product ? null : link(ordersLink({ site: row.site_id, product: row.product_id }), '同商品订单'),
        row.watch_id ? link(watchesLink(row.site_id, row.product_id), '关注规则') : null,
      ].filter(Boolean)
      return extra.length ? h('div', [name, h('div', { class: 'cell-extra' }, extra)]) : name
    },
  },
  {
    title: '周期 × 数量',
    key: 'cycle',
    width: 100,
    render: (row) => h('span', null, [h(CycleLabel, { cycle: row.spec.cycle }), ` × ${row.spec.qty}`]),
  },
  { title: '优惠码', key: 'coupon', width: 90, render: (row) => row.spec.coupon || '-' },
  {
    title: '状态',
    key: 'status',
    width: 90,
    render: (row) => {
      const meta = metaOf(orderStatusMeta, row.status)
      return h(NTag, { type: meta.type, size: 'small', bordered: false }, { default: () => meta.label })
    },
  },
  { title: '金额', key: 'total', width: 100, render: (row) => h(MoneyText, { money: row.result?.total, strong: true }) },
  {
    title: '订单 / 账单',
    key: 'order_id',
    width: 120,
    render: (row) => {
      const parts = [row.result?.order_id, row.result?.invoice_id].filter((item): item is string => Boolean(item))
      return parts.length ? parts.join(' / ') : '-'
    },
  },
  {
    title: '支付',
    key: 'pay_url',
    width: 160,
    render: (row) => {
      if (!isPayable(row.status, row.result)) return '-'
      const btns = [
        h(
          NButton,
          { size: 'tiny', type: 'primary', onClick: () => openQR(row) },
          { default: () => '扫码', icon: () => h(NIcon, null, { default: () => h(QrCodeOutline) }) },
        ),
      ]
      const safePay = safeHttpUrl(row.result?.pay_url)
      if (safePay) {
        btns.push(
          h(
            NButton,
            { tag: 'a', href: safePay, target: '_blank', rel: 'noopener noreferrer', size: 'tiny', type: 'primary', secondary: true },
            { default: () => '去付款', icon: () => h(NIcon, null, { default: () => h(OpenOutline) }) },
          ),
        )
      }
      return h(NSpace, { size: 6, wrap: false }, { default: () => btns })
    },
  },
  {
    title: '操作',
    key: 'actions',
    width: 90,
    render: (row) => h(CancelOrderButton, { order: row, onCancelled: (order: Order) => syncOrder(order) }),
  },
  { title: '耗时', key: 'duration_ms', width: 80, render: (row) => `${row.duration_ms} ms` },
  {
    title: '错误 / 信息',
    key: 'error',
    minWidth: 160,
    render: (row) => {
      if (row.error) return h(NText, { type: 'error' }, { default: () => ellipsis(row.error ?? '', 240) })
      if (row.result?.message) return h(NText, { depth: 3 }, { default: () => ellipsis(row.result.message ?? '', 240) })
      return '-'
    },
  },
])

const pagination = { pageSize: 20 }

watch(filter, () => void run(), { immediate: true, deep: true })
</script>

<template>
  <div class="page">
    <PageHeader title="订单" subtitle="自动 / 手动锁单的执行记录">
      <n-button :loading="loading" @click="run()">
        <template #icon><n-icon><RefreshOutline /></n-icon></template>
        刷新
      </n-button>
    </PageHeader>
    <div v-if="filtering" class="filter-bar">
      <n-text depth="3">筛选：</n-text>
      <n-tag v-for="chip in filterChips" :key="chip.key" size="small" closable @close="dropFilter(chip.key)">{{ chip.label }}</n-tag>
      <n-button size="small" quaternary @click="router.replace({ query: {} })">查看全部订单</n-button>
    </div>
    <n-card size="small">
      <n-data-table
        :columns="columns"
        :data="orders"
        :loading="loading"
        :pagination="pagination"
        :row-key="(row: Order) => row.id"
        :scroll-x="1260"
        size="small"
      />
    </n-card>

    <PayQRModal :target="qrTarget" @close="qrTarget = null" @updated="syncOrder" />
  </div>
</template>

<style scoped>
.filter-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 8px;
  margin-bottom: 12px;
}
:deep(.cell-link) {
  color: inherit;
  text-decoration: none;
}
:deep(.cell-link:hover) {
  text-decoration: underline;
  text-underline-offset: 2px;
}
:deep(.cell-extra) {
  display: flex;
  gap: 10px;
  font-size: 12px;
  opacity: 0.65;
}
</style>
