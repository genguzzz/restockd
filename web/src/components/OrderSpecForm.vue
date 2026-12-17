<script setup lang="ts">
// 下单规格表单（关注规则与商品下单共用）：计费周期（列出全部价格）、配置选项、号池 / 多账号并发与代理池分配、OS、主机名、优惠码、支付方式、数量与预估价
import { computed } from 'vue'
import {
  NAlert,
  NButton,
  NFormItem,
  NInput,
  NInputNumber,
  NRadioButton,
  NRadioGroup,
  NSelect,
  NSpace,
  NTag,
  NText,
  type SelectOption,
} from 'naive-ui'
import type { Account, BillingCycle, Money, Product } from '@/api/types'
import { assignEgressPreview, assignableExitIds } from '@/utils/egress'
import { useEgressExits } from '@/composables/useEgressExits'
import { cycleLabel, formatMoney } from '@/utils/format'
import { estimatePrice, specAccountIds, type OrderSpecState } from '@/utils/orderSpec'
import { POOL_ACCOUNT, poolHead, poolSorted, poolUsable } from '@/utils/pool'

const FALLBACK_CYCLES: ReadonlyArray<BillingCycle> = [
  'monthly',
  'quarterly',
  'semiannually',
  'annually',
  'biennially',
  'triennially',
  'onetime',
]

// allowPool：允许选「号池」（单槽故障轮换，与多账号并发互斥）
const props = defineProps<{
  product: Product | null
  accounts: Account[]
  accountRequired?: boolean
  allowPool?: boolean
  /** 显示出口代理池选择器与多账号并行分配预览 */
  withEgress?: boolean
  siteEgress?: string[]
  defaultEgress?: string[]
}>()

const model = defineModel<OrderSpecState>({ required: true })
const productPrices = computed(() => props.product?.prices ?? [])

const selectedAccountIds = computed<string[]>({
  get: () => specAccountIds(model.value),
  set: (ids) => {
    const prev = specAccountIds(model.value)
    const raw = Array.from(new Set(ids.filter(Boolean)))
    let next = raw
    // 「号池」与指定具体账号互斥：新勾选号池则切为纯号池；从号池再选具体账号则去掉号池进入具体账号（单/多号并发）模式
    if (raw.includes(POOL_ACCOUNT) && raw.length > 1) {
      next = prev.includes(POOL_ACCOUNT) ? raw.filter((id) => id !== POOL_ACCOUNT) : [POOL_ACCOUNT]
    }
    model.value.accountIds = next
    model.value.accountId = next[0] ?? null
  },
})

const isPool = computed(() => selectedAccountIds.value.length === 1 && selectedAccountIds.value[0] === POOL_ACCOUNT)
const isParallel = computed(() => !isPool.value && selectedAccountIds.value.length >= 2)
const sortedAccounts = computed(() => poolSorted(props.accounts))
const usableAccounts = computed(() => sortedAccounts.value.filter(poolUsable))
const head = computed(() => poolHead(props.accounts))
const accountMap = computed<Record<string, Account>>(() => Object.fromEntries(props.accounts.map((item) => [item.id, item])))
const account = computed(() =>
  isPool.value ? head.value : (selectedAccountIds.value[0] ? (accountMap.value[selectedAccountIds.value[0]] ?? null) : null),
)
const estimate = computed(() => estimatePrice(props.product, model.value.cycle, model.value.options, model.value.qty))
const maxQty = computed(() => {
  const qty = props.product?.stock.qty
  return qty !== undefined && qty > 0 ? qty : undefined
})

const accountOptions = computed<SelectOption[]>(() => {
  const options: SelectOption[] = sortedAccounts.value.map((item) => {
    const statusHint = item.credentials_rejected ? ' · 密码被拒' : !poolUsable(item) ? ' · 已过期' : ''
    return {
      label: `${item.label}${item.identity ? `（${item.identity}）` : ''}${statusHint}`,
      value: item.id,
    }
  })
  if (!props.allowPool) return options
  const poolLabel = head.value
    ? `号池轮换（当前 ${head.value.label}，${usableAccounts.value.length} 个可用）`
    : '号池轮换（暂无可用账号）'
  return [{ label: poolLabel, value: POOL_ACCOUNT }, ...options]
})

const showEgress = computed(() => props.withEgress)
const { exits: egressExits, options: egressSelectOptions } = useEgressExits()
// 可单独分给账号的出口（自建代理与节点）
const enabledProxyIds = computed(() => assignableExitIds(egressExits.value))
const distribution = computed(() =>
  assignEgressPreview(
    isParallel.value ? selectedAccountIds.value : [],
    model.value.egress,
    props.siteEgress,
    props.defaultEgress,
    egressExits.value,
  ),
)

const selectAllAccounts = () => {
  const pool = usableAccounts.value.length > 0 ? usableAccounts.value : sortedAccounts.value
  selectedAccountIds.value = pool.map((item) => item.id)
}

const selectMatchingProxies = () => {
  const count = Math.max(selectedAccountIds.value.length, 1)
  model.value.egress = enabledProxyIds.value.slice(0, count)
}

const osOptions = computed<SelectOption[]>(() => (props.product?.os_templates ?? []).map((item) => ({ label: item.label, value: item.value })))
const choiceLabel = (label: string, delta: Money): string => (delta.cents > 0 ? `${label}（+${formatMoney(delta)}/月）` : label)
const choiceOptions = (key: string): SelectOption[] =>
  (props.product?.options?.find((item) => item.key === key)?.choices ?? []).map((choice) => ({
    label: choiceLabel(choice.label, choice.delta_monthly),
    value: choice.value,
  }))
const setOption = (key: string, value: string) => {
  model.value.options = { ...model.value.options, [key]: value }
}
const defaultHint = (value: string | undefined, fallback: string) => (value ? `留空使用账号默认：${value}` : fallback)
const accountName = (id: string) => accountMap.value[id]?.label || id
</script>

<template>
  <n-form-item label="计费周期" required>
    <n-radio-group v-if="productPrices.length" v-model:value="model.cycle" size="small" class="cycles">
      <n-radio-button v-for="price in productPrices" :key="price.cycle" :value="price.cycle">
        {{ cycleLabel(price.cycle) }} {{ formatMoney(price.amount) }}
      </n-radio-button>
    </n-radio-group>
    <div v-else-if="product" class="fallback-cycles">
      <n-radio-group v-model:value="model.cycle" size="small" class="cycles">
        <n-radio-button v-for="cycle in FALLBACK_CYCLES" :key="cycle" :value="cycle">
          {{ cycleLabel(cycle) }}
        </n-radio-button>
      </n-radio-group>
      <n-text depth="3" class="cycle-hint">暂无价格（缺货 / 补货后获取，可先预选周期）</n-text>
    </div>
    <n-text v-else depth="3">请先选择商品</n-text>
  </n-form-item>

  <n-form-item v-for="option in product?.options ?? []" :key="option.key" :label="option.label">
    <n-select :value="model.options[option.key] ?? null" :options="choiceOptions(option.key)" @update:value="(value: string) => setOption(option.key, value)" />
  </n-form-item>

  <n-form-item :required="accountRequired">
    <template #label>
      <span class="field-label">
        <span>下单账号</span>
        <n-tag v-if="isParallel" size="tiny" type="info" :bordered="false">并行 ×{{ selectedAccountIds.length }}</n-tag>
        <n-tag v-else-if="isPool" size="tiny" type="success" :bordered="false">号池轮换</n-tag>
        <span v-if="accounts.length > 1" class="quick-actions">
          <n-button text size="tiny" type="primary" @click="selectAllAccounts">
            {{ usableAccounts.length > 0 ? `全选可用号 (${usableAccounts.length})` : `全选 (${accounts.length})` }}
          </n-button>
          <n-button v-if="selectedAccountIds.length > 0" text size="tiny" @click="selectedAccountIds = []">清空</n-button>
        </span>
      </span>
    </template>
    <n-select
      v-model:value="selectedAccountIds"
      multiple
      clearable
      :max-tag-count="3"
      :options="accountOptions"
      placeholder="选择托管账号（多选将并行抢单；单选号池则故障轮换）"
    />
  </n-form-item>

  <n-form-item v-if="showEgress">
    <template #label>
      <span class="field-label">
        <span>出口代理池（可选）</span>
        <span v-if="enabledProxyIds.length > 0" class="quick-actions">
          <n-button
            v-if="isParallel && enabledProxyIds.length > 1"
            text
            size="tiny"
            type="primary"
            @click="selectMatchingProxies"
          >
            按号数选代理 ({{ Math.min(enabledProxyIds.length, selectedAccountIds.length) }})
          </n-button>
          <n-button v-if="model.egress.length > 0" text size="tiny" @click="model.egress = []">清空</n-button>
        </span>
      </span>
    </template>
    <div class="egress-block">
      <n-select
        v-model:value="model.egress"
        multiple
        clearable
        :options="egressSelectOptions"
        filterable
        placeholder="留空继承站点/全局出口；多账号时按 1:1 或均匀分配"
      />
      <div v-if="isParallel" class="dispatch-preview">
        <div class="dispatch-summary">{{ distribution.summary }}</div>
        <n-space :size="6" wrap>
          <n-tag v-for="item in distribution.assignments" :key="item.accountId" size="small" :bordered="false" type="default">
            {{ accountName(item.accountId) }} → {{ item.egressLabel }}
          </n-tag>
        </n-space>
      </div>
    </div>
  </n-form-item>

  <n-form-item v-if="osOptions.length" label="操作系统">
    <n-select v-model:value="model.os" :options="osOptions" clearable :placeholder="defaultHint(account?.defaults.os, '留空使用账号默认')" />
  </n-form-item>
  <n-form-item label="主机名">
    <n-input v-model:value="model.hostname" :placeholder="defaultHint(account?.defaults.hostname, '可选')" />
  </n-form-item>
  <n-form-item label="优惠码">
    <n-input v-model:value="model.coupon" :placeholder="defaultHint(account?.defaults.coupon, '可选')" />
  </n-form-item>
  <n-form-item label="支付方式">
    <n-input v-model:value="model.gateway" :placeholder="defaultHint(account?.defaults.gateway, '支付方式，如 alipay')" />
  </n-form-item>
  <n-form-item label="数量">
    <n-input-number v-model:value="model.qty" :min="1" :max="maxQty" :precision="0" style="width: 100%" />
  </n-form-item>
  <n-alert v-if="estimate" type="info" :show-icon="false" title="预估价格" class="estimate">
    <div>{{ cycleLabel(estimate.price.cycle) }} {{ formatMoney(estimate.price.amount) }} × {{ estimate.qty }} = {{ formatMoney(estimate.base) }}</div>
    <div v-if="estimate.extra.cents > 0">选项加价 {{ formatMoney(estimate.extra) }}</div>
    <div v-if="estimate.price.setup.cents > 0">初装费 {{ formatMoney(estimate.price.setup) }} × {{ estimate.qty }}</div>
    <div>
      单号合计约 <strong>{{ formatMoney(estimate.total) }}</strong>
      <n-text v-if="isParallel" depth="2" style="font-size: 12px">
        （{{ selectedAccountIds.length }} 号并行共约 {{ formatMoney({ cents: estimate.total.cents * selectedAccountIds.length, currency: estimate.total.currency }) }}）
      </n-text>
      <n-text depth="3" style="font-size: 12px">（未计优惠码）</n-text>
    </div>
  </n-alert>
</template>

<style scoped>
.cycles {
  display: flex;
  flex-wrap: wrap;
  row-gap: 6px;
}
.fallback-cycles {
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.cycle-hint {
  font-size: 12px;
}
.field-label {
  display: inline-flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}
.quick-actions {
  display: inline-flex;
  align-items: center;
  gap: 8px;
}
.egress-block {
  width: 100%;
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.dispatch-preview {
  padding: 8px 10px;
  border-radius: 6px;
  background: var(--n-color-embedded, rgba(128, 128, 128, 0.08));
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.dispatch-summary {
  font-size: 12px;
  font-weight: 500;
  opacity: 0.85;
}
.estimate {
  margin-bottom: 16px;
}
</style>
