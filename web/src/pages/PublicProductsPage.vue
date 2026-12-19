<script setup lang="ts">
// 公开商品页（访客与普通用户）：全部在监控的商品，搜索 / 站点 / 地区 / 库存筛选；普通用户可「关注」商品，
// 补货时由 Telegram bot 推送。访客点关注会引导去用 Telegram 登录。数据来自 /api/public/products（脱敏、缓存 30 秒）。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { NButton, NCard, NEmpty, NIcon, NInput, NPagination, NRadioButton, NRadioGroup, NSelect, NSpin, NTag, NText, useMessage } from 'naive-ui'
import { NotificationsOffOutline, NotificationsOutline, SearchOutline } from '@vicons/ionicons5'
import { publicApi, userApi } from '@/api'
import type { PublicProduct } from '@/api/types'
import { role } from '@/composables/useAuth'
import { useAction } from '@/composables/useAsync'
import { useIsMobile } from '@/composables/useIsMobile'
import { cycleLabel, formatMoney } from '@/utils/format'
import { matchesKeyword } from '@/utils/restockStats'
import PageHeader from '@/components/PageHeader.vue'
import ProductTitle from '@/components/ProductTitle.vue'
import SpecLine from '@/components/SpecLine.vue'
import StockBadge from '@/components/StockBadge.vue'
import StockHistoryLine from '@/components/StockHistoryLine.vue'

const PAGE_SIZE = 48
const route = useRoute()
const router = useRouter()
const act = useAction()
const message = useMessage()
const isMobile = useIsMobile()

const text = (key: string) => (typeof route.query[key] === 'string' ? (route.query[key] as string) : '')
const keyword = ref(text('q'))
const siteIds = ref<string[]>(text('site').split(',').filter(Boolean))
const region = ref<string | null>(text('region') || null)
const status = ref<'in_stock' | 'all' | 'followed'>(text('status') === 'all' || text('status') === 'followed' ? (text('status') as 'all' | 'followed') : 'in_stock')
const page = ref(1)
watch([keyword, siteIds, region, status], () => {
  page.value = 1
  const query: Record<string, string> = {}
  if (keyword.value.trim()) query.q = keyword.value.trim()
  if (siteIds.value.length) query.site = siteIds.value.join(',')
  if (region.value) query.region = region.value
  if (status.value !== 'in_stock') query.status = status.value
  void router.replace({ query })
})

// ---- 数据 ----
const products = ref<PublicProduct[]>([])
const sites = ref<{ id: string; name: string }[]>([])
const loading = ref(false)
const followed = ref(new Set<string>())
const keyOf = (p: { site_id: string; id: string }) => `${p.site_id}/${p.id}`

async function load(): Promise<void> {
  loading.value = true
  const result = await act(() => publicApi.products())
  loading.value = false
  if (!result) return
  products.value = result.products
  sites.value = result.sites
}
async function loadFollowed(): Promise<void> {
  if (role.value !== 'user') {
    followed.value = new Set()
    return
  }
  const subs = await act(() => userApi.subs())
  if (subs) followed.value = new Set(subs.map((sub) => `${sub.site_id}/${sub.product_id}`))
}
void load()
watch(role, () => void loadFollowed(), { immediate: true })
const timer = setInterval(() => void load(), 60_000)
onBeforeUnmount(() => clearInterval(timer))

// ---- 筛选 ----
const siteOptions = computed(() => {
  const counts = new Map<string, number>()
  for (const p of products.value) if (p.stock.status === 'in_stock') counts.set(p.site_id, (counts.get(p.site_id) ?? 0) + 1)
  return sites.value
    .map((site) => ({ label: `${site.name}${counts.get(site.id) ? ` · ${counts.get(site.id)} 在售` : ''}`, value: site.id }))
    .sort((a, b) => a.label.localeCompare(b.label))
})
const regionOptions = computed(() => {
  const set = new Set(products.value.map((p) => p.region).filter((r): r is string => !!r))
  return [...set].sort((a, b) => a.localeCompare(b)).map((r) => ({ label: r, value: r }))
})
const filtered = computed(() => {
  const siteSet = new Set(siteIds.value)
  const list = products.value.filter((p) => {
    if (status.value === 'in_stock' && p.stock.status !== 'in_stock') return false
    if (status.value === 'followed' && !followed.value.has(keyOf(p))) return false
    if (siteSet.size && !siteSet.has(p.site_id)) return false
    if (region.value && p.region !== region.value) return false
    const haystack = [p.name, p.id, p.site_name, p.group, p.region, p.line, ...(p.category ?? [])].join(' ')
    return matchesKeyword(haystack, keyword.value)
  })
  // 在售优先，其次最近补货的在前
  const restockAt = (p: PublicProduct) => Date.parse(p.stock_history?.current?.started_at ?? p.stock_history?.last?.started_at ?? '') || 0
  return list.sort((a, b) => Number(b.stock.status === 'in_stock') - Number(a.stock.status === 'in_stock') || restockAt(b) - restockAt(a) || a.name.localeCompare(b.name))
})
const paged = computed(() => filtered.value.slice((page.value - 1) * PAGE_SIZE, page.value * PAGE_SIZE))

const priceText = (p: PublicProduct) => {
  const price = p.prices.find((item) => item.cycle === 'monthly') ?? p.prices[0]
  return price ? `${formatMoney(price.amount)} / ${cycleLabel(price.cycle)}` : ''
}

// ---- 关注 ----
const busy = ref(new Set<string>())
async function toggleFollow(p: PublicProduct): Promise<void> {
  if (role.value !== 'user') {
    if (role.value === 'admin') {
      message.info('管理员请在「关注与锁单」里设置关注规则')
      return
    }
    message.info('用 Telegram 登录后即可关注商品，补货时 bot 会通知你')
    void router.push({ name: 'login', query: { redirect: route.fullPath } })
    return
  }
  const key = keyOf(p)
  if (busy.value.has(key)) return
  busy.value = new Set([...busy.value, key])
  const following = followed.value.has(key)
  const ok = await act<unknown>(() => (following ? userApi.unfollow(p.site_id, p.id) : userApi.follow(p.site_id, p.id)))
  busy.value = new Set([...busy.value].filter((item) => item !== key))
  if (!ok) return
  const next = new Set(followed.value)
  if (following) next.delete(key)
  else next.add(key)
  followed.value = next
  message.success(following ? '已取消关注' : '已关注，补货时会在 Telegram 通知你')
}
</script>

<template>
  <div class="page">
    <page-header title="商品" :subtitle="`共 ${products.length} 个商品在监控${role === 'user' ? '，点「关注」补货时 Telegram 通知你' : role === 'visitor' ? '，登录后可关注商品收补货通知' : ''}`" />
    <n-card size="small" class="filters">
      <div class="filter-row">
        <n-input v-model:value="keyword" clearable placeholder="搜索商品、地区、线路，空格分隔多个词" class="grow">
          <template #prefix><n-icon :component="SearchOutline" /></template>
        </n-input>
        <n-select v-model:value="siteIds" multiple filterable clearable :options="siteOptions" placeholder="全部站点" class="site-select" max-tag-count="responsive" />
        <n-select v-model:value="region" filterable clearable :options="regionOptions" placeholder="全部地区" class="region" />
        <n-radio-group v-model:value="status" size="small">
          <n-radio-button value="in_stock">在售</n-radio-button>
          <n-radio-button value="all">全部</n-radio-button>
          <n-radio-button v-if="role === 'user'" value="followed">已关注</n-radio-button>
        </n-radio-group>
      </div>
    </n-card>

    <n-spin :show="loading && !products.length">
      <n-empty v-if="!loading && !filtered.length" :description="status === 'followed' ? '还没有关注商品' : '没有符合条件的商品'" class="empty" />
      <div class="grid" :class="{ mobile: isMobile }">
        <n-card v-for="p in paged" :key="keyOf(p)" size="small" class="product" :class="{ off: p.stock.status !== 'in_stock' }">
          <div class="top">
            <n-text depth="3" class="site">{{ p.site_name || p.site_id }}</n-text>
            <stock-badge :stock="p.stock" />
          </div>
          <div class="name"><product-title :name="p.name" :url="p.url" /></div>
          <div class="tags">
            <n-tag v-if="p.region" size="tiny" :bordered="false">{{ p.region }}</n-tag>
            <n-tag v-if="p.line" size="tiny" :bordered="false" type="info">{{ p.line }}</n-tag>
          </div>
          <spec-line :specs="p.specs" compact />
          <div class="bottom">
            <div class="meta">
              <n-text strong class="price">{{ priceText(p) }}</n-text>
              <stock-history-line :history="p.stock_history" />
            </div>
            <n-button
              size="small"
              :type="followed.has(keyOf(p)) ? 'primary' : 'default'"
              :secondary="followed.has(keyOf(p))"
              :loading="busy.has(keyOf(p))"
              @click="toggleFollow(p)"
            >
              <template #icon><n-icon :component="followed.has(keyOf(p)) ? NotificationsOutline : NotificationsOffOutline" /></template>
              {{ followed.has(keyOf(p)) ? '已关注' : '关注' }}
            </n-button>
          </div>
        </n-card>
      </div>
      <div v-if="filtered.length > PAGE_SIZE" class="pager">
        <n-pagination v-model:page="page" :page-size="PAGE_SIZE" :item-count="filtered.length" :page-slot="isMobile ? 5 : 9" />
      </div>
    </n-spin>
  </div>
</template>

<style scoped>
.page {
  max-width: 1400px;
  margin: 0 auto;
  padding: 16px;
}
.filters {
  margin-bottom: 12px;
}
.filter-row {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  align-items: center;
}
.grow {
  flex: 1 1 260px;
}
.site-select {
  width: 240px;
}
.region {
  width: 160px;
}
.grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(300px, 1fr));
  gap: 10px;
}
.grid.mobile {
  grid-template-columns: 1fr;
}
.product.off {
  opacity: 0.78;
}
.top {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 8px;
}
.site {
  font-size: 12px;
}
.name {
  margin: 4px 0;
  font-weight: 600;
}
.tags {
  display: flex;
  gap: 4px;
  flex-wrap: wrap;
  margin-bottom: 4px;
}
.bottom {
  display: flex;
  justify-content: space-between;
  align-items: flex-end;
  gap: 8px;
  margin-top: 8px;
}
.meta {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}
.price {
  font-size: 14px;
}
.pager {
  display: flex;
  justify-content: center;
  margin: 16px 0;
}
.empty {
  margin: 40px 0;
}
@media (max-width: 640px) {
  .site-select,
  .region {
    width: 100%;
  }
}
</style>
