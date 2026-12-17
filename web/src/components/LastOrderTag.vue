<script setup lang="ts">
// 商品最近一次下单的标记：已锁单（可扫码 / 去付款）/ 已试下单 / 上次失败（悬停看原因），防止重复下单
// PayQRModal 按需挂载（v-if="qrTarget !== null"），避免大表格中为每行预创建模态框实例。
import { computed, ref } from 'vue'
import { NButton, NIcon, NSpace, NTag, NTooltip } from 'naive-ui'
import { QrCodeOutline } from '@vicons/ionicons5'
import type { LastOrder, Order } from '@/api/types'
import { metaOf, orderStatusMeta, type TagMeta } from '@/utils/labels'
import { isPayable, safeHttpUrl } from '@/utils/url'
import PayQRModal, { type PayQRTarget } from './PayQRModal.vue'
import TimeAgo from './TimeAgo.vue'

const props = defineProps<{ order: LastOrder; size?: 'small' | 'medium' }>()
const emit = defineEmits<{ (e: 'updated', order: Order): void }>()
const qrTarget = ref<PayQRTarget | null>(null)

const labels: Partial<Record<LastOrder['status'], string>> = { placed: '已锁单', dry_run: '已试下单', failed: '上次失败', cancelled: '订单已取消' }
const meta = computed<TagMeta>(() => {
  const base = metaOf(orderStatusMeta, props.order.status)
  return { ...base, label: labels[props.order.status] ?? base.label }
})

const payUrl = computed(() => safeHttpUrl(props.order.pay_url))
const payable = computed(() => isPayable(props.order.status, props.order))

const openQR = () => {
  qrTarget.value = {
    orderId: props.order.order_id,
    siteId: props.order.site_id,
    productName: props.order.product_name,
    status: props.order.status,
    total: props.order.total,
    invoiceId: props.order.invoice_id,
    payUrl: payUrl.value,
    payQrs: props.order.pay_qrs,
  }
}

const onUpdated = (updated: Order) => {
  qrTarget.value = { order: updated }
  emit('updated', updated)
}
</script>

<template>
  <n-space :size="6" align="center" :wrap="false">
    <n-tooltip :disabled="!order.error">
      <template #trigger>
        <n-tag :type="meta.type" :size="size ?? 'small'" :bordered="false">
          {{ meta.label }}<template v-if="order.status !== 'failed'"> · <TimeAgo :value="order.created_at" /></template>
        </n-tag>
      </template>
      {{ order.error }}
    </n-tooltip>
    <n-button v-if="payable" size="tiny" type="primary" text @click.stop="openQR">
      <template #icon><n-icon><QrCodeOutline /></n-icon></template>
      扫码
    </n-button>
    <n-button
      v-if="payable && payUrl"
      tag="a"
      :href="payUrl"
      target="_blank"
      rel="noopener noreferrer"
      size="tiny"
      type="primary"
      text
      @click.stop
    >
      去付款
    </n-button>
  </n-space>
  <PayQRModal v-if="qrTarget !== null" :target="qrTarget" @close="qrTarget = null" @updated="onUpdated" />
</template>
