<script setup lang="ts">
// 支付二维码面板：支持原生支付宝 / 微信二维码、免登收银台直链码与账单兜底码，支持按需刷新、切换支付方式与内网 HTTP 复制降级
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { NButton, NIcon, NQrCode, NSpace, NTag, NText, useMessage } from 'naive-ui'
import { CopyOutline, DownloadOutline, OpenOutline, RefreshOutline } from '@vicons/ionicons5'
import { ordersApi } from '@/api'
import type { Order, OrderStatus, PayQR, PayQRKind } from '@/api/types'
import { useAction } from '@/composables/useAsync'
import { hasTime } from '@/utils/format'
import { safeDeepLink, safeHttpUrl, sameQRs } from '@/utils/url'
import TimeAgo from './TimeAgo.vue'

const props = withDefaults(
  defineProps<{
    orderId?: string
    siteKind?: string
    status?: OrderStatus
    payUrl?: string
    payQrs?: PayQR[]
    canRefresh?: boolean
  }>(),
  { canRefresh: true },
)

const emit = defineEmits<{ (e: 'updated', order: Order): void }>()

const message = useMessage()
const act = useAction()
const busyKey = ref<string | null>(null)
const nowMs = ref(Date.now())
let tickTimer: ReturnType<typeof setInterval> | null = null

onMounted(() => {
  tickTimer = setInterval(() => {
    nowMs.value = Date.now()
  }, 30000)
})
onBeforeUnmount(() => {
  if (tickTimer) clearInterval(tickTimer)
})

const displayQRs = computed<PayQR[]>(() => {
  if (props.payQrs && props.payQrs.length > 0) return props.payQrs
  const url = safeHttpUrl(props.payUrl)
  if (!url) return []
  const isStripe = /^https?:\/\/(?:[^/]+\.)?stripe\.com\//i.test(url)
  return [
    {
      kind: isStripe ? 'cashier' : 'invoice',
      label: isStripe ? 'Stripe 收银台' : '账单付款页',
      content: url,
      native: false,
      note: isStripe ? '免登录商家后台，手机扫码直接进入 Stripe 支付页' : '手机扫码打开商家账单页完成支付',
    },
  ]
})

const quickGateways = computed<Array<{ label: string; gateway: string }>>(() => {
  if (!props.orderId || props.status !== 'placed' || !props.canRefresh) return []
  switch (props.siteKind) {
    case 'usvps24':
      return [
        { label: '支付宝码', gateway: 'qianjimiao.alipay' },
        { label: '微信码', gateway: 'qianjimiao.wechat' },
      ]
    case 'dmit':
      return [{ label: '支付宝码', gateway: 'antom_alipay_cn' }]
    case 'vmiss':
      return [{ label: '支付宝码', gateway: 'motionpayalipay' }]
    default:
      return []
  }
})

const kindTagType = (kind: PayQRKind): 'info' | 'success' | 'warning' | 'default' => {
  switch (kind) {
    case 'alipay':
      return 'info'
    case 'wechat':
      return 'success'
    case 'cashier':
      return 'warning'
    default:
      return 'default'
  }
}

const isExpired = (qr: PayQR): boolean => {
  if (!qr.expires_at || !hasTime(qr.expires_at)) return false
  return Date.parse(qr.expires_at) <= nowMs.value
}

const refresh = async (gateway?: string) => {
  if (!props.orderId || busyKey.value) return
  const key = gateway || '__default__'
  busyKey.value = key
  const before = props.payQrs
  try {
    const updated = await act(() => ordersApi.refreshPayQR(props.orderId!, gateway))
    if (updated) {
      nowMs.value = Date.now()
      emit('updated', updated)
      if (updated.result.paid) message.success('账单已付清，无需再付款')
      else if (sameQRs(before, updated.result.pay_qrs)) message.warning('没有取到新的二维码，保留原来的')
      else message.success(gateway ? '已切换并刷新支付二维码' : '支付二维码已刷新')
    }
  } finally {
    busyKey.value = null
  }
}

const copyContent = async (content: string) => {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(content)
      message.success('已复制二维码内容')
      return
    }
  } catch {
    // 降级到 execCommand（适配内网 HTTP 访问场景）
  }
  try {
    const textarea = document.createElement('textarea')
    textarea.value = content
    textarea.setAttribute('readonly', '')
    textarea.style.position = 'fixed'
    textarea.style.opacity = '0'
    document.body.appendChild(textarea)
    textarea.select()
    const ok = document.execCommand('copy')
    document.body.removeChild(textarea)
    if (ok) {
      message.success('已复制二维码内容')
      return
    }
  } catch {
    // 忽略降级失败
  }
  message.warning('复制失败，请手动打开链接')
}
</script>

<template>
  <div v-if="displayQRs.length > 0" class="pay-qr-panel">
    <div class="panel-head">
      <n-text strong style="font-size: 13px">扫码付款</n-text>
      <n-space v-if="orderId && status === 'placed' && canRefresh" :size="6" wrap>
        <n-button
          v-for="item in quickGateways"
          :key="item.gateway"
          size="tiny"
          secondary
          :loading="busyKey === item.gateway"
          :disabled="busyKey !== null && busyKey !== item.gateway"
          @click="refresh(item.gateway)"
        >
          {{ item.label }}
        </n-button>
        <n-button
          size="tiny"
          quaternary
          :loading="busyKey === '__default__'"
          :disabled="busyKey !== null && busyKey !== '__default__'"
          @click="refresh()"
        >
          <template #icon><n-icon><RefreshOutline /></n-icon></template>
          刷新
        </n-button>
      </n-space>
    </div>

    <div class="qr-grid" :class="{ single: displayQRs.length === 1 }">
      <div v-for="(qr, idx) in displayQRs" :key="`${qr.kind}-${idx}-${qr.content}`" class="qr-card">
        <n-space :size="6" align="center" justify="center" wrap class="qr-tags">
          <n-tag size="small" :type="kindTagType(qr.kind)" :bordered="false">{{ qr.label }}</n-tag>
          <n-tag size="tiny" :type="qr.native ? 'success' : 'default'" :bordered="false">
            {{ qr.native ? '原生扫码直付' : '网页链接码' }}
          </n-tag>
        </n-space>

        <div class="qr-box">
          <n-qr-code
            :value="qr.content"
            :size="184"
            :padding="10"
            color="#111827"
            background-color="#ffffff"
            error-correction-level="M"
          />
        </div>

        <n-text v-if="qr.note" depth="3" class="qr-note">{{ qr.note }}</n-text>
        <n-text v-if="isExpired(qr)" type="warning" class="qr-note">动态码可能已过期，请点击上方「刷新」重新获取</n-text>
        <n-text v-else-if="qr.fetched_at && hasTime(qr.fetched_at)" depth="3" class="qr-time">
          更新于 <TimeAgo :value="qr.fetched_at" />
        </n-text>

        <n-space :size="6" justify="center" wrap class="qr-actions">
          <n-button
            v-if="safeDeepLink(qr.deep_link)"
            tag="a"
            :href="safeDeepLink(qr.deep_link)"
            rel="noopener noreferrer"
            size="tiny"
            type="info"
            secondary
          >
            <template #icon><n-icon><OpenOutline /></n-icon></template>
            打开支付宝
          </n-button>
          <n-button size="tiny" quaternary @click="copyContent(qr.content)">
            <template #icon><n-icon><CopyOutline /></n-icon></template>
            复制
          </n-button>
          <n-button
            v-if="orderId"
            tag="a"
            :href="ordersApi.payQRPngUrl(orderId, idx)"
            target="_blank"
            rel="noopener noreferrer"
            size="tiny"
            quaternary
          >
            <template #icon><n-icon><DownloadOutline /></n-icon></template>
            PNG
          </n-button>
        </n-space>
      </div>
    </div>
  </div>
</template>

<style scoped>
.pay-qr-panel {
  margin-top: 14px;
  padding-top: 12px;
  border-top: 1px solid var(--n-border-color, rgba(128, 128, 128, 0.18));
}
.panel-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
  margin-bottom: 10px;
}
.qr-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(210px, 1fr));
  gap: 12px;
}
.qr-grid.single {
  grid-template-columns: minmax(0, 1fr);
}
.qr-card {
  display: flex;
  flex-direction: column;
  align-items: center;
  padding: 12px;
  border-radius: 10px;
  border: 1px solid var(--n-border-color, rgba(128, 128, 128, 0.2));
  background: var(--n-color-embedded, rgba(128, 128, 128, 0.04));
}
.qr-tags {
  margin-bottom: 8px;
}
.qr-box {
  padding: 6px;
  border-radius: 8px;
  background: #ffffff;
  box-shadow: 0 1px 3px rgba(0, 0, 0, 0.08);
  line-height: 0;
}
.qr-note {
  margin-top: 8px;
  font-size: 12px;
  text-align: center;
  line-height: 1.45;
}
.qr-time {
  margin-top: 4px;
  font-size: 11px;
}
.qr-actions {
  margin-top: 8px;
}
</style>
