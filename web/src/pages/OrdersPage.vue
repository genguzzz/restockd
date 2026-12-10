<script setup lang="ts">
// 订单页：锁单记录表格，实时推送新订单 / 状态变化；已锁单的未付款订单可在站点取消
import { computed, h, onMounted, ref } from 'vue'
import { NButton, NCard, NDataTable, NEllipsis, NIcon, NTag, NText, type DataTableColumns } from 'naive-ui'
import { OpenOutline, RefreshOutline } from '@vicons/ionicons5'
import { accountsApi, ordersApi, settingsApi } from '@/api'
import type { Account, EgressProxy, Order } from '@/api/types'
import { useAsync } from '@/composables/useAsync'
import { onLive } from '@/composables/useLive'
import { useSites } from '@/composables/useSites'
import { egressLabel } from '@/utils/egress'
import { formatDateTime } from '@/utils/format'
import { metaOf, orderStatusMeta } from '@/utils/labels'
import { upsertById } from '@/utils/list'
import PageHeader from '@/components/PageHeader.vue'
import MoneyText from '@/components/MoneyText.vue'
import CycleLabel from '@/components/CycleLabel.vue'
import CancelOrderButton from '@/components/CancelOrderButton.vue'

const orders = ref<Order[]>([])
const accounts = ref<Account[]>([])
const proxies = ref<EgressProxy[]>([])
const { siteNames } = useSites()
const accountLabels = computed<Record<string, string>>(() =>
  Object.fromEntries(accounts.value.map((item) => [item.id, item.label])),
)
const { loading, run } = useAsync(async () => {
  const [orderList, accountRes, settingsRes] = await Promise.all([
    ordersApi.list(200),
    accountsApi.list().catch(() => null),
    settingsApi.get().catch(() => null),
  ])
  orders.value = orderList
  if (accountRes) accounts.value = accountRes
  if (settingsRes) proxies.value = settingsRes.egress.proxies
  return orders.value
})

// 实时推送：按 id 更新，新订单插到最前
onLive('order', (order) => {
  orders.value = upsertById(orders.value, order, { prepend: true })
})

const ellipsis = (text: string, maxWidth: number) => h(NEllipsis, { style: `max-width: ${maxWidth}px` }, { default: () => text })

const columns = computed<DataTableColumns<Order>>(() => [
  { title: '时间', key: 'created_at', width: 160, render: (row) => formatDateTime(row.created_at) },
  { title: '站点', key: 'site_id', width: 105, render: (row) => siteNames.value[row.site_id] ?? row.site_id },
  {
    title: '账号',
    key: 'account_id',
    width: 110,
    render: (row) => (row.account_id ? ellipsis(accountLabels.value[row.account_id] ?? row.account_id, 105) : '-'),
  },
  {
    title: '出口',
    key: 'egress_id',
    width: 95,
    render: (row) =>
      row.egress_id ? h(NTag, { size: 'tiny', bordered: false }, { default: () => egressLabel(row.egress_id!, proxies.value) }) : '-',
  },
  { title: '商品', key: 'product_name', minWidth: 180, render: (row) => ellipsis(row.product_name || row.product_id, 260) },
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
    width: 80,
    render: (row) =>
      row.result?.pay_url && row.status === 'placed'
        ? h(
            NButton,
            { tag: 'a', href: row.result.pay_url, target: '_blank', rel: 'noopener noreferrer', size: 'tiny', type: 'primary', secondary: true },
            { default: () => '去付款', icon: () => h(NIcon, null, { default: () => h(OpenOutline) }) },
          )
        : '-',
  },
  {
    title: '操作',
    key: 'actions',
    width: 90,
    render: (row) => h(CancelOrderButton, { order: row, onCancelled: (order: Order) => (orders.value = upsertById(orders.value, order)) }),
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

onMounted(() => {
  void run()
})
</script>

<template>
  <div class="page">
    <PageHeader title="订单" subtitle="自动 / 手动锁单的执行记录">
      <n-button :loading="loading" @click="run()">
        <template #icon><n-icon><RefreshOutline /></n-icon></template>
        刷新
      </n-button>
    </PageHeader>
    <n-card size="small">
      <n-data-table
        :columns="columns"
        :data="orders"
        :loading="loading"
        :pagination="pagination"
        :row-key="(row: Order) => row.id"
        :scroll-x="1200"
        size="small"
      />
    </n-card>
  </div>
</template>
