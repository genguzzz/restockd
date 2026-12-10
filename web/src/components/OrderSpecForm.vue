<script setup lang="ts">
// 下单规格表单（关注规则与商品下单共用）：计费周期（列出全部价格）、配置选项、账号、OS、主机名、优惠码、支付方式、数量与预估价
import { computed } from 'vue'
import { NAlert, NFormItem, NInput, NInputNumber, NRadioButton, NRadioGroup, NSelect, NText, type SelectOption } from 'naive-ui'
import type { Account, BillingCycle, Money, Product } from '@/api/types'
import { cycleLabel, formatMoney } from '@/utils/format'
import { estimatePrice, type OrderSpecState } from '@/utils/orderSpec'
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

// allowPool：关注规则可选「号池」（按顺序取第一个可用账号，出错换下一个）
const props = defineProps<{ product: Product | null; accounts: Account[]; accountRequired?: boolean; allowPool?: boolean }>()
const model = defineModel<OrderSpecState>({ required: true })
const productPrices = computed(() => props.product?.prices ?? [])

const head = computed(() => poolHead(props.accounts))
const account = computed(() =>
  model.value.accountId === POOL_ACCOUNT ? head.value : (props.accounts.find((item) => item.id === model.value.accountId) ?? null),
)
const estimate = computed(() => estimatePrice(props.product, model.value.cycle, model.value.options, model.value.qty))
const maxQty = computed(() => {
  const qty = props.product?.stock.qty
  return qty !== undefined && qty > 0 ? qty : undefined
})
const accountOptions = computed<SelectOption[]>(() => {
  const options: SelectOption[] = poolSorted(props.accounts).map((item) => ({
    label: `${item.label}${item.identity ? `（${item.identity}）` : ''}${poolUsable(item) ? '' : ' · 密码被拒'}`,
    value: item.id,
  }))
  if (!props.allowPool) return options
  const usable = props.accounts.filter(poolUsable).length
  const poolLabel = head.value ? `号池（当前 ${head.value.label}，${usable} 个可用）` : '号池（暂无可用账号）'
  return [{ label: poolLabel, value: POOL_ACCOUNT }, ...options]
})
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
  <n-form-item label="下单账号" :required="accountRequired">
    <n-select v-model:value="model.accountId" :options="accountOptions" clearable placeholder="选择该站点的托管账号" />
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
      合计约 <strong>{{ formatMoney(estimate.total) }}</strong>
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
.estimate {
  margin-bottom: 16px;
}
</style>
