<script setup lang="ts">
// 下单 / 试下单结果（兼容单账号与多账号并发批次）：状态、账号、分配出口、金额、订单与账单号、说明、错误；已锁单时可扫码、去付款或取消订单
import { computed } from 'vue'
import { NButton, NCard, NDescriptions, NDescriptionsItem, NModal, NSpace, NTag, NText } from 'naive-ui'
import type { Order } from '@/api/types'
import { useEgressExits } from '@/composables/useEgressExits'
import { useSites } from '@/composables/useSites'
import { metaOf, orderStatusMeta } from '@/utils/labels'
import { isPayable, safeHttpUrl } from '@/utils/url'
import MoneyText from './MoneyText.vue'
import CancelOrderButton from './CancelOrderButton.vue'
import PayQRPanel from './PayQRPanel.vue'

const props = defineProps<{
  order?: Order | null
  orders?: Order[]
  accountLabels?: Record<string, string>
}>()

const emit = defineEmits<{ (e: 'close'): void; (e: 'cancelled', order: Order): void; (e: 'updated', order: Order): void }>()

const { sites } = useSites()
const siteKind = (order: Order) => sites.value.find((site) => site.id === order.site_id)?.kind

const items = computed<Order[]>(() => {
  if (props.orders && props.orders.length > 0) return props.orders
  return props.order ? [props.order] : []
})

const single = computed<Order | null>(() => (items.value.length === 1 ? (items.value[0] ?? null) : null))
const singleStatus = computed(() => (single.value ? metaOf(orderStatusMeta, single.value.status) : null))

const modalTitle = computed(() => {
  if (items.value.length <= 1) return '下单结果'
  const isDry = items.value.every((item) => item.spec.dry_run)
  const okCount = items.value.filter((item) => item.status === 'placed' || item.status === 'dry_run').length
  return `${isDry ? '并发试下单' : '并发下单'}结果 · 成功 ${okCount} / ${items.value.length}`
})

const accountText = (order: Order): string => props.accountLabels?.[order.account_id] || order.account_id
const { label: egressLabel } = useEgressExits()
const egressText = (order: Order): string => (order.egress_id ? egressLabel(order.egress_id) : '')
</script>

<template>
  <n-modal
    :show="items.length > 0"
    preset="card"
    :title="modalTitle"
    :style="{ width: items.length > 1 ? 'min(600px, 95vw)' : 'min(540px, 94vw)' }"
    @update:show="(value: boolean) => !value && emit('close')"
  >
    <!-- 单笔订单 -->
    <n-descriptions v-if="single && singleStatus" :column="1" label-placement="left" bordered size="small">
      <n-descriptions-item label="状态">
        <n-tag size="small" :type="singleStatus.type" :bordered="false">{{ singleStatus.label }}</n-tag>
      </n-descriptions-item>
      <n-descriptions-item v-if="single.account_id && accountLabels" label="账号">{{ accountText(single) }}</n-descriptions-item>
      <n-descriptions-item v-if="single.egress_id" label="出口">
        <n-tag size="small" :bordered="false">{{ egressText(single) }}</n-tag>
      </n-descriptions-item>
      <n-descriptions-item label="金额"><MoneyText :money="single.result.total" strong /></n-descriptions-item>
      <n-descriptions-item v-if="single.result.order_id" label="订单号">{{ single.result.order_id }}</n-descriptions-item>
      <n-descriptions-item v-if="single.result.invoice_id" label="账单号">{{ single.result.invoice_id }}</n-descriptions-item>
      <n-descriptions-item v-if="single.result.message" label="说明">{{ single.result.message }}</n-descriptions-item>
      <n-descriptions-item v-if="single.error" label="错误">
        <n-text type="error" style="word-break: break-all">{{ single.error }}</n-text>
      </n-descriptions-item>
      <n-descriptions-item label="耗时">{{ single.duration_ms }} ms</n-descriptions-item>
    </n-descriptions>
    <PayQRPanel
      v-if="single && isPayable(single.status, single.result)"
      :order-id="single.id"
      :site-kind="siteKind(single)"
      :status="single.status"
      :pay-url="single.result.pay_url"
      :pay-qrs="single.result.pay_qrs"
      @updated="(value: Order) => emit('updated', value)"
    />

    <!-- 多账号并发批次 -->
    <div v-if="items.length > 1" class="batch-list">
      <n-card v-for="item in items" :key="item.id || item.account_id" size="small" embedded>
        <template #header>
          <n-space :size="6" align="center" wrap>
            <strong>{{ accountText(item) }}</strong>
            <n-tag v-if="item.egress_id" size="tiny" :bordered="false">出口: {{ egressText(item) }}</n-tag>
          </n-space>
        </template>
        <template #header-extra>
          <n-space :size="6" align="center">
            <n-text depth="3" style="font-size: 12px">{{ item.duration_ms }} ms</n-text>
            <n-tag size="small" :type="metaOf(orderStatusMeta, item.status).type" :bordered="false">
              {{ metaOf(orderStatusMeta, item.status).label }}
            </n-tag>
          </n-space>
        </template>
        <n-space vertical :size="4">
          <n-space :size="12" align="center" wrap>
            <span v-if="item.result?.total?.cents || item.status === 'placed' || item.status === 'dry_run'">
              金额：<MoneyText :money="item.result.total" strong />
            </span>
            <span v-if="item.result?.order_id">订单：{{ item.result.order_id }}</span>
            <span v-if="item.result?.invoice_id">账单：{{ item.result.invoice_id }}</span>
          </n-space>
          <n-text v-if="item.result?.message" depth="2" style="font-size: 12px">{{ item.result.message }}</n-text>
          <n-text v-if="item.error" type="error" style="font-size: 12px; word-break: break-all">{{ item.error }}</n-text>
          <PayQRPanel
            v-if="isPayable(item.status, item.result)"
            :order-id="item.id"
            :site-kind="siteKind(item)"
            :status="item.status"
            :pay-url="item.result.pay_url"
            :pay-qrs="item.result.pay_qrs"
            @updated="(value: Order) => emit('updated', value)"
          />
          <n-space v-if="item.status === 'placed'" justify="end" :size="8" style="margin-top: 4px">
            <CancelOrderButton :order="item" size="small" @cancelled="(value: Order) => emit('cancelled', value)" />
            <n-button
              v-if="!item.result?.paid && safeHttpUrl(item.result?.pay_url)"
              tag="a"
              size="small"
              type="primary"
              :href="safeHttpUrl(item.result.pay_url)"
              target="_blank"
              rel="noopener noreferrer"
            >
              去付款
            </n-button>
          </n-space>
        </n-space>
      </n-card>
    </div>

    <template v-if="single?.status === 'placed'" #footer>
      <n-space justify="end">
        <CancelOrderButton :order="single" size="medium" @cancelled="(value: Order) => emit('cancelled', value)" />
        <n-button v-if="!single.result.paid && safeHttpUrl(single.result.pay_url)" tag="a" type="primary" :href="safeHttpUrl(single.result.pay_url)" target="_blank" rel="noopener noreferrer">
          去付款
        </n-button>
      </n-space>
    </template>
  </n-modal>
</template>

<style scoped>
.batch-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
  max-height: 65vh;
  overflow-y: auto;
}
</style>
