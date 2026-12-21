<script setup lang="ts">
// 商品详情与直接下单 / 关注任务入口：
// - 单账号：支持「关注」（带当前规格打开关注表单）、「试下单」、「锁单」
// - 多账号（≥2 个）：切换为「并发关注锁单」交互，展示并行度、出口代理分配预览、内联并发关注参数，并支持一键并发关注锁单 / 并发试下单 / 并发锁单
import { computed, ref, watch } from 'vue'
import { RouterLink } from 'vue-router'
import {
  NAlert,
  NButton,
  NCard,
  NDrawer,
  NDrawerContent,
  NForm,
  NFormItem,
  NIcon,
  NInputNumber,
  NSpace,
  NSwitch,
  NTag,
  NText,
  useMessage,
} from 'naive-ui'
import { FlashOutline, LayersOutline, Star, StarOutline } from '@vicons/ionicons5'
import { accountsApi, productsApi, settingsApi, watchesApi } from '@/api'
import type { Account, Order, Product, ProductOrderInput, Watch, WatchInput } from '@/api/types'
import { useAction, useBusy } from '@/composables/useAsync'
import { priorOfProduct, useOrderPlacer } from '@/composables/useOrderPlacer'
import { useSites } from '@/composables/useSites'
import { assignEgressPreview } from '@/utils/egress'
import { accountsLink, ordersLink, restocksLink, watchesLink } from '@/utils/links'
import { useEgressExits } from '@/composables/useEgressExits'
import { cycleLabel, formatMoney, yuanToCents } from '@/utils/format'
import { upsertById } from '@/utils/list'
import {
  applyProductDefaults,
  cloneSpec,
  defaultAccount,
  emptySpec,
  estimatePrice,
  specAccountIds,
  unwrapOrders,
  type OrderSpecState,
} from '@/utils/orderSpec'
import LastOrderTag from './LastOrderTag.vue'
import OrderResultModal from './OrderResultModal.vue'
import OrderSpecForm from './OrderSpecForm.vue'
import RefreshIconButton from './RefreshIconButton.vue'
import SpecLine from './SpecLine.vue'
import StockHistoryList from './StockHistoryList.vue'
import StockBadge from './StockBadge.vue'

const props = defineProps<{ show: boolean; product: Product | null; refreshing?: boolean; refreshTitle?: string }>()
const emit = defineEmits<{
  (e: 'update:show', value: boolean): void
  (e: 'ordered', order: Order): void
  /** 单账号模式点「关注」：把当前规格带入关注抽屉继续编辑 */
  (e: 'watch', product: Product, spec: OrderSpecState): void
  /** 多账号模式一键创建「并发关注锁单」任务后通知列表刷新 */
  (e: 'watched', watch: Watch): void
  /** 屏蔽该商品（由页面执行并从列表移除），抽屉随即关闭 */
  (e: 'hide', product: Product): void
  (e: 'refresh', product: Product): void
}>()

const message = useMessage()
const act = useAction()
const place = useOrderPlacer()
const { isBusy, track } = useBusy()
const { sites, siteNames } = useSites()

const accounts = ref<Account[]>([])
const { exits: egressExits } = useEgressExits()
const defaultEgress = ref<string[]>([])
const spec = ref<OrderSpecState>(emptySpec())
const resultOrders = ref<Order[]>([])

// 多账号模式下的「并发关注锁单」内联任务配置
const parallelMaxPriceYuan = ref<number | null>(null)
const parallelMaxOrders = ref<number>(0)
const parallelMaxOrdersTouched = ref(false)
const parallelCooldownMin = ref<number>(0)
const parallelNotify = ref<boolean>(true)

const selectedAccountIds = computed(() => specAccountIds(spec.value))
const isParallel = computed(() => selectedAccountIds.value.length >= 2)
const siteEgress = computed(() => sites.value.find((item) => item.id === props.product?.site_id)?.egress ?? [])
const accountLabels = computed<Record<string, string>>(() =>
  Object.fromEntries(accounts.value.map((item) => [item.id, item.label])),
)
const estimate = computed(() => estimatePrice(props.product, spec.value.cycle, spec.value.options, spec.value.qty))
const distribution = computed(() =>
  assignEgressPreview(selectedAccountIds.value, spec.value.egress, siteEgress.value, defaultEgress.value, egressExits.value),
)

watch(
  () => props.show,
  async (visible) => {
    const product = props.product
    if (!visible || !product) return
    accounts.value = []
    spec.value = applyProductDefaults(emptySpec(), product)
    parallelMaxPriceYuan.value = null
    parallelMaxOrders.value = 0
    parallelMaxOrdersTouched.value = false
    parallelCooldownMin.value = 0
    parallelNotify.value = true

    const [acctRes, settingsRes] = await track('accounts', () =>
      Promise.allSettled([accountsApi.list(product.site_id), settingsApi.get()]),
    )
    if (props.product !== product) return
    if (settingsRes.status === 'fulfilled') {
      defaultEgress.value = settingsRes.value.egress.default
    }
    if (acctRes.status === 'fulfilled') {
      accounts.value = acctRes.value
      const primary = defaultAccount(acctRes.value)?.id ?? null
      spec.value.accountId = primary
      spec.value.accountIds = primary ? [primary] : []
    }
  },
)

// 切换多账号数量时，如果用户未手动改过「总锁单上限」，默认对齐账号数（每号 1 单）
watch(
  () => selectedAccountIds.value.length,
  (count) => {
    if (count >= 2 && !parallelMaxOrdersTouched.value) {
      parallelMaxOrders.value = count
    }
  },
)

// 首账号变化时用其默认下单参数预填空着的 OS / 主机名 / 支付方式 / 优惠码
watch(
  () => spec.value.accountId,
  (accountId) => {
    const defaults = accounts.value.find((item) => item.id === accountId)?.defaults
    if (!defaults) return
    const current = spec.value
    const osValid = (props.product?.os_templates ?? []).some((item) => item.value === defaults.os)
    if (!current.os && defaults.os && osValid) current.os = defaults.os
    if (!current.hostname && defaults.hostname) current.hostname = defaults.hostname
    if (!current.gateway && defaults.gateway) current.gateway = defaults.gateway
    if (!current.coupon && defaults.coupon) current.coupon = defaults.coupon
  },
)

const buildInput = (dryRun: boolean): ProductOrderInput | null => {
  const current = spec.value
  const acctIds = specAccountIds(current)
  if (!current.cycle) {
    message.warning('请选择计费周期')
    return null
  }
  if (acctIds.length === 0) {
    message.warning('请选择下单账号')
    return null
  }
  return {
    account_id: acctIds[0],
    account_ids: acctIds,
    egress: current.egress.length > 0 ? [...current.egress] : undefined,
    cycle: current.cycle,
    options: current.options,
    os: current.os ?? '',
    hostname: current.hostname.trim(),
    coupon: current.coupon.trim(),
    gateway: current.gateway.trim(),
    qty: current.qty > 0 ? current.qty : 1,
    dry_run: dryRun,
  }
}

const hideProduct = (product: Product) => {
  emit('hide', product)
  emit('update:show', false)
}

const openSingleWatch = () => {
  const product = props.product
  if (!product) return
  emit('watch', product, cloneSpec(spec.value))
  emit('update:show', false)
}

// 多账号模式下直接创建「并发关注锁单」任务（自动锁单已开启，带全部账号和出口代理池）
const createParallelWatch = async () => {
  const product = props.product
  const current = spec.value
  const acctIds = specAccountIds(current)
  if (!product) return
  if (!current.cycle) {
    message.warning('请选择计费周期')
    return
  }
  if (acctIds.length < 2) {
    message.warning('并发关注锁单至少需要选择 2 个账号')
    return
  }
  const input: WatchInput = {
    site_id: product.site_id,
    product_id: product.id,
    cycle: current.cycle,
    options: current.options,
    os: current.os ?? '',
    hostname: current.hostname.trim(),
    coupon: current.coupon.trim(),
    gateway: current.gateway.trim(),
    qty: current.qty > 0 ? current.qty : 1,
    account_id: acctIds[0] ?? '',
    account_ids: acctIds,
    egress: [...current.egress],
    auto_order: true,
    max_price_cents: yuanToCents(parallelMaxPriceYuan.value),
    max_orders: parallelMaxOrders.value >= 0 ? parallelMaxOrders.value : 0,
    order_cooldown_min: parallelCooldownMin.value > 0 ? parallelCooldownMin.value : 0,
    notify: parallelNotify.value,
    enabled: true,
  }
  const saved = await track('watch', () =>
    act(() => watchesApi.create(input), `已创建 ${acctIds.length} 路并发关注锁单任务`),
  )
  if (!saved) return
  emit('watched', saved)
  emit('update:show', false)
}

const submit = async (dryRun: boolean) => {
  const product = props.product
  const input = buildInput(dryRun)
  if (!product || !input) return
  const count = selectedAccountIds.value.length
  const summary = `${cycleLabel(input.cycle)} × ${input.qty}，单号预估 ${formatMoney(estimate.value?.total)}（未计优惠码）`
  const confirmText =
    count > 1
      ? `将使用 ${count} 个账号并行创建 ${count} 笔真实的未支付订单（${distribution.value.summary}）：${summary}。`
      : `将用所选账号在站点创建一笔真实的未支付订单（需在站点内手动付款）：${summary}。`
  const resp = await track(dryRun ? 'dry' : 'order', () =>
    place((force) => productsApi.order(product.site_id, product.id, force ? { ...input, force } : input), {
      dryRun,
      confirm: confirmText,
      prior: priorOfProduct(product),
    }),
  )
  if (!resp) return
  resultOrders.value = unwrapOrders(resp)
  emit('ordered', resp)
}

const onModalCancelled = (updated: Order) => {
  resultOrders.value = upsertById(resultOrders.value, updated)
}
const onModalUpdated = (updated: Order) => {
  resultOrders.value = upsertById(resultOrders.value, updated)
  emit('ordered', updated)
}

const busyAny = computed(() => isBusy('dry') || isBusy('order') || isBusy('watch'))
</script>

<template>
  <n-drawer :show="show" width="min(540px, 100vw)" @update:show="(value: boolean) => emit('update:show', value)">
    <n-drawer-content v-if="product" :title="product.name" closable :native-scrollbar="false">
      <n-space vertical :size="8" class="head">
        <n-space :size="8" align="center" wrap>
          <StockBadge :stock="product.stock" />
          <RefreshIconButton :loading="Boolean(refreshing)" :title="refreshTitle" @click="emit('refresh', product)" />
          <n-text depth="3">{{ siteNames[product.site_id] ?? product.site_id }}</n-text>
          <router-link v-if="product.watched" :to="watchesLink(product.site_id, product.id)" title="查看这个商品的关注规则">
            <n-tag size="tiny" type="warning" :bordered="false" class="link-tag">已关注 →</n-tag>
          </router-link>
          <n-tag v-if="product.region" size="tiny" :bordered="false">{{ product.region }}</n-tag>
          <n-tag v-if="product.line" size="tiny" type="info" :bordered="false">{{ product.line }}</n-tag>
          <a v-if="product.url" :href="product.url" target="_blank" rel="noopener noreferrer">商品页</a>
          <n-button v-if="!product.hidden" text size="tiny" @click="hideProduct(product)">屏蔽</n-button>
        </n-space>
        <SpecLine :specs="product.specs" />
        <!-- 相关页面：这个商品的关注规则 / 订单记录 / 补货统计，以及站点账号 -->
        <div class="related">
          <router-link :to="watchesLink(product.site_id, product.id)">关注规则</router-link>
          <router-link :to="ordersLink({ site: product.site_id, product: product.id })">订单记录</router-link>
          <router-link :to="restocksLink(product.site_id, product.id)">补货统计</router-link>
          <router-link :to="accountsLink(product.site_id)">站点账号</router-link>
        </div>
        <n-alert v-if="product.last_order" :type="product.last_order.status === 'placed' ? 'warning' : 'default'" :show-icon="false">
          <n-space :size="6" align="center">
            <n-text>最近一次下单：</n-text>
            <LastOrderTag :order="product.last_order" @updated="(value) => emit('ordered', value)" />
          </n-space>
          <n-text v-if="product.last_order.error" type="error" class="error">{{ product.last_order.error }}</n-text>
        </n-alert>
      </n-space>

      <n-form label-placement="top">
        <OrderSpecForm
          v-model="spec"
          :product="product"
          :accounts="accounts"
          with-egress
          :site-egress="siteEgress"
          :default-egress="defaultEgress"
          account-required
          allow-pool
        />

        <!-- 多账号并发模式专属交互：内联配置并发关注锁单任务参数 -->
        <n-card v-if="isParallel" size="small" embedded class="parallel-watch-card">
          <template #header>
            <n-space :size="8" align="center">
              <span>并发关注锁单任务</span>
              <n-tag size="small" type="warning" :bordered="false">{{ selectedAccountIds.length }} 路并行</n-tag>
            </n-space>
          </template>
          <n-text depth="3" class="parallel-desc">
            检测到已选择多个账号，点击「并发关注锁单」将直接创建多账号自动锁单任务；补货时按上方代理分配并行抢单。
          </n-text>
          <div class="parallel-grid">
            <n-form-item label="价格上限（元，留空不限）" :show-feedback="false">
              <n-input-number v-model:value="parallelMaxPriceYuan" :min="0" :precision="2" clearable placeholder="不限" style="width: 100%" />
            </n-form-item>
            <n-form-item label="总锁单上限（0 为不限）" :show-feedback="false">
              <n-input-number
                :value="parallelMaxOrders"
                :min="0"
                :precision="0"
                style="width: 100%"
                @update:value="(v: number | null) => { parallelMaxOrdersTouched = true; parallelMaxOrders = v ?? 0 }"
              />
            </n-form-item>
            <n-form-item label="成功后冷却（分钟）" :show-feedback="false">
              <n-input-number v-model:value="parallelCooldownMin" :min="0" :precision="0" style="width: 100%" />
            </n-form-item>
            <n-form-item label="补货时通知" :show-feedback="false">
              <n-switch v-model:value="parallelNotify" />
            </n-form-item>
          </div>
        </n-card>
      </n-form>

      <StockHistoryList :product="product" class="history" />

      <template #footer>
        <!-- 多账号模式底部按钮：并发试下单 / 并发关注锁单 / 并发锁单 -->
        <n-space v-if="isParallel" justify="space-between" align="center" wrap>
          <n-button
            secondary
            type="info"
            :loading="isBusy('dry')"
            :disabled="busyAny && !isBusy('dry')"
            @click="submit(true)"
          >
            并发试下单 ({{ selectedAccountIds.length }})
          </n-button>
          <n-space :size="8">
            <n-button
              type="warning"
              :loading="isBusy('watch')"
              :disabled="busyAny && !isBusy('watch')"
              @click="createParallelWatch"
            >
              <template #icon>
                <n-icon><LayersOutline /></n-icon>
              </template>
              并发关注锁单 ({{ selectedAccountIds.length }})
            </n-button>
            <n-button
              type="primary"
              :loading="isBusy('order')"
              :disabled="busyAny && !isBusy('order')"
              @click="submit(false)"
            >
              <template #icon>
                <n-icon><FlashOutline /></n-icon>
              </template>
              并发锁单 ({{ selectedAccountIds.length }})
            </n-button>
          </n-space>
        </n-space>

        <!-- 单账号模式底部按钮：关注 / 试下单 / 锁单 -->
        <n-space v-else justify="space-between" align="center">
          <n-button
            :type="product.watched ? 'warning' : 'default'"
            secondary
            :disabled="busyAny"
            @click="openSingleWatch"
          >
            <template #icon>
              <n-icon><Star v-if="product.watched" /><StarOutline v-else /></n-icon>
            </template>
            {{ product.watched ? '已关注 · 新建任务' : '关注' }}
          </n-button>
          <n-space :size="8">
            <n-button secondary type="info" :loading="isBusy('dry')" :disabled="isBusy('order')" @click="submit(true)">
              试下单
            </n-button>
            <n-button type="primary" :loading="isBusy('order')" :disabled="isBusy('dry')" @click="submit(false)">
              <template #icon>
                <n-icon><FlashOutline /></n-icon>
              </template>
              锁单
            </n-button>
          </n-space>
        </n-space>
      </template>
    </n-drawer-content>
  </n-drawer>
  <OrderResultModal
    :orders="resultOrders"
    :account-labels="accountLabels"
    @close="resultOrders = []"
    @cancelled="onModalCancelled"
    @updated="onModalUpdated"
  />
</template>

<style scoped>
.head {
  margin-bottom: 16px;
}
.history {
  margin-top: 12px;
}
.error {
  display: block;
  font-size: 12px;
  word-break: break-all;
  margin-top: 4px;
}
.parallel-watch-card {
  margin-bottom: 16px;
}
.parallel-desc {
  display: block;
  font-size: 12px;
  margin-bottom: 12px;
}
.related {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 14px;
  font-size: 12px;
}
.link-tag {
  cursor: pointer;
}
.parallel-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 10px 12px;
}
@media (max-width: 480px) {
  .parallel-grid {
    grid-template-columns: 1fr;
  }
}
</style>
