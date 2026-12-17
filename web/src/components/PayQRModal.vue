<script setup lang="ts">
// 支付二维码弹窗：用于订单页与商品最近下单标签的一键扫码付款；订单已取消时不展示付款码
import { computed } from 'vue'
import { NAlert, NButton, NDescriptions, NDescriptionsItem, NModal, NSpace } from 'naive-ui'
import type { Money, Order, OrderStatus, PayQR } from '@/api/types'
import { useSites } from '@/composables/useSites'
import { metaOf, orderStatusMeta } from '@/utils/labels'
import { safeHttpUrl } from '@/utils/url'
import MoneyText from './MoneyText.vue'
import CancelOrderButton from './CancelOrderButton.vue'
import PayQRPanel from './PayQRPanel.vue'

export interface PayQRTarget {
  order?: Order
  orderId?: string
  siteId?: string
  productName?: string
  status?: OrderStatus
  total?: Money
  invoiceId?: string
  payUrl?: string
  payQrs?: PayQR[]
}

const props = defineProps<{ target: PayQRTarget | null }>()
const emit = defineEmits<{ (e: 'close'): void; (e: 'updated', order: Order): void }>()

const { sites, siteNames } = useSites()

const order = computed(() => props.target?.order ?? null)
const orderId = computed(() => order.value?.id ?? props.target?.orderId)
const siteId = computed(() => order.value?.site_id ?? props.target?.siteId ?? '')
const siteKind = computed(() => sites.value.find((s) => s.id === siteId.value)?.kind)
const status = computed<OrderStatus>(() => order.value?.status ?? props.target?.status ?? 'placed')
const isPlaced = computed(() => status.value === 'placed')
const paid = computed(() => order.value?.result?.paid ?? false)
const total = computed(() => order.value?.result?.total ?? props.target?.total)
const payUrl = computed(() => safeHttpUrl(order.value?.result?.pay_url ?? props.target?.payUrl))
const payQrs = computed(() => order.value?.result?.pay_qrs ?? props.target?.payQrs)
const invoiceId = computed(() => order.value?.result?.invoice_id ?? props.target?.invoiceId)
const title = computed(() => {
  const name = order.value?.product_name || props.target?.productName
  return name ? `扫码付款 · ${name}` : '扫码付款'
})
</script>

<template>
  <n-modal
    :show="target !== null"
    preset="card"
    :title="title"
    style="width: min(540px, 94vw)"
    @update:show="(value: boolean) => !value && emit('close')"
  >
    <n-descriptions v-if="target" :column="1" label-placement="left" bordered size="small">
      <n-descriptions-item v-if="siteId" label="站点">{{ siteNames[siteId] ?? siteId }}</n-descriptions-item>
      <n-descriptions-item v-if="total" label="应付">
        <MoneyText :money="total" strong />
      </n-descriptions-item>
      <n-descriptions-item v-if="invoiceId" label="账单号">{{ invoiceId }}</n-descriptions-item>
    </n-descriptions>

    <n-alert v-if="target && !isPlaced" type="info" :bordered="false" style="margin-top: 12px">
      该订单当前状态为「{{ metaOf(orderStatusMeta, status).label }}」，无需扫码支付。
    </n-alert>

    <n-alert v-else-if="target && paid" type="success" :bordered="false" style="margin-top: 12px">账单已付清，无需再付款。</n-alert>

    <PayQRPanel
      v-else-if="target"
      :order-id="orderId"
      :site-kind="siteKind"
      :status="status"
      :pay-url="payUrl"
      :pay-qrs="payQrs"
      @updated="(updated) => emit('updated', updated)"
    />

    <template v-if="isPlaced" #footer>
      <n-space justify="end">
        <CancelOrderButton v-if="order && !paid" :order="order" size="medium" @cancelled="(value) => emit('updated', value)" />
        <n-button v-if="payUrl && !paid" tag="a" type="primary" :href="payUrl" target="_blank" rel="noopener noreferrer">
          打开付款页
        </n-button>
      </n-space>
    </template>
  </n-modal>
</template>
