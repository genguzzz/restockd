<script setup lang="ts">
// 站点页：卡片 / 列表两种视图，按关键词、商家标签（任一 / 全部）、类型、状态、抓取方式筛选并排序；
// 筛选与视图同步到地址栏，视图另记在本机。站点列表全局共享并由 SSE 实时更新。
import { computed, h, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  NButton,
  NCard,
  NDataTable,
  NEllipsis,
  NEmpty,
  NIcon,
  NInput,
  NRadioButton,
  NRadioGroup,
  NSelect,
  NSpace,
  NSpin,
  NSwitch,
  NTag,
  NText,
  type DataTableColumns,
  type SelectOption,
} from 'naive-ui'
import { AddOutline, GridOutline, ListOutline, RefreshOutline, SearchOutline } from '@vicons/ionicons5'
import { settingsApi } from '@/api'
import type { EgressProxy, Site } from '@/api/types'
import { useAction } from '@/composables/useAsync'
import { useIsMobile } from '@/composables/useIsMobile'
import { useSiteOps } from '@/composables/useSiteOps'
import { useProviders, useSites } from '@/composables/useSites'
import { egressLabel } from '@/utils/egress'
import { formatInterval } from '@/utils/format'
import { fetchModeMeta, metaOf } from '@/utils/labels'
import { matchTags, siteTagDef, tagCounts, tagSelectOptions } from '@/utils/siteTags'
import { renderTagChip, renderTagOption } from '@/utils/siteTagRender'
import ConfirmButton from '@/components/ConfirmButton.vue'
import PageHeader from '@/components/PageHeader.vue'
import SiteCard from '@/components/SiteCard.vue'
import SiteFormDrawer from '@/components/SiteFormDrawer.vue'
import SiteTags from '@/components/SiteTags.vue'
import TimeAgo from '@/components/TimeAgo.vue'

type View = 'card' | 'list'
type Status = 'all' | 'enabled' | 'disabled' | 'error'
type Sort = 'name' | 'issues' | 'products' | 'in_stock' | 'recent'

const VIEW_KEY = 'restockd.sites.view'
const STATUS_OPTIONS: SelectOption[] = [
  { label: '全部状态', value: 'all' },
  { label: '启用中', value: 'enabled' },
  { label: '已停用', value: 'disabled' },
  { label: '轮询异常', value: 'error' },
]
const FETCH_OPTIONS: SelectOption[] = [
  { label: '全部抓取方式', value: '' },
  { label: '直连', value: 'direct' },
  { label: 'FlareSolverr', value: 'flaresolverr' },
]
const SORT_OPTIONS: SelectOption[] = [
  { label: '按名称', value: 'name' },
  { label: '异常优先', value: 'issues' },
  { label: '商品最多', value: 'products' },
  { label: '有货最多', value: 'in_stock' },
  { label: '最近轮询', value: 'recent' },
]

const route = useRoute()
const router = useRouter()
const act = useAction()
const isMobile = useIsMobile()
const { sites, loading, reload } = useSites()
const { providers, providerOf } = useProviders()
const ops = useSiteOps()
const proxies = ref<EgressProxy[]>([])

const loadProxies = async () => {
  const settings = await act(() => settingsApi.get())
  if (settings) proxies.value = settings.egress.proxies
}
const refresh = () => {
  void reload()
  void loadProxies()
}
onMounted(() => void loadProxies())

// ---- 视图与筛选（地址栏同步；视图另存本机） ----
const queryText = (key: string) => (typeof route.query[key] === 'string' ? (route.query[key] as string) : '')
const savedView = (): View | null => {
  try {
    const value = localStorage.getItem(VIEW_KEY)
    return value === 'card' || value === 'list' ? value : null
  } catch {
    return null
  }
}
const view = ref<View>((['card', 'list'].includes(queryText('view')) ? queryText('view') : savedView() ?? 'card') as View)
const keyword = ref(queryText('q'))
const tags = ref<string[]>(queryText('tags').split(',').filter(Boolean))
const tagAll = ref(queryText('tag_mode') === 'all')
const kinds = ref<string[]>(queryText('kind').split(',').filter(Boolean))
const status = ref<Status>((STATUS_OPTIONS.some((item) => item.value === queryText('status')) ? queryText('status') : 'all') as Status)
const fetchMode = ref(queryText('fetch'))
const sort = ref<Sort>((SORT_OPTIONS.some((item) => item.value === queryText('sort')) ? queryText('sort') : 'name') as Sort)

watch(view, (value) => {
  try {
    localStorage.setItem(VIEW_KEY, value)
  } catch {
    /* 隐私模式等写不进去，只是不记住 */
  }
})
watch([view, keyword, tags, tagAll, kinds, status, fetchMode, sort], () => {
  const query: Record<string, string> = {}
  if (view.value !== (savedView() ?? 'card')) query.view = view.value
  if (keyword.value.trim()) query.q = keyword.value.trim()
  if (tags.value.length) query.tags = tags.value.join(',')
  if (tagAll.value) query.tag_mode = 'all'
  if (kinds.value.length) query.kind = kinds.value.join(',')
  if (status.value !== 'all') query.status = status.value
  if (fetchMode.value) query.fetch = fetchMode.value
  if (sort.value !== 'name') query.sort = sort.value
  void router.replace({ query })
})

const filtering = computed(() => !!(keyword.value.trim() || tags.value.length || kinds.value.length || status.value !== 'all' || fetchMode.value))
const clearFilters = () => {
  keyword.value = ''
  tags.value = []
  kinds.value = []
  status.value = 'all'
  fetchMode.value = ''
}
const addTag = (tag: string) => {
  if (!tags.value.includes(tag)) tags.value = [...tags.value, tag]
}

// 下拉选项：标签带站点数，类型只列出现过的
const counts = computed(() => tagCounts(sites.value))
const tagOptions = computed(() => tagSelectOptions([...counts.value.keys(), ...tags.value], counts.value))
const kindOptions = computed<SelectOption[]>(() => {
  const byKind = new Map<string, number>()
  for (const site of sites.value) byKind.set(site.kind, (byKind.get(site.kind) ?? 0) + 1)
  return [...byKind].map(([kind, count]) => ({ label: `${providerOf(kind)?.name ?? kind}（${count}）`, value: kind }))
})

const egressText = (site: Site) => (site.egress ?? []).map((id) => egressLabel(id, proxies.value)).join(' → ')

const visibleSites = computed(() => {
  const words = keyword.value.trim().toLowerCase().split(/\s+/).filter(Boolean)
  const list = sites.value.filter((site) => {
    if (!matchTags(site, tags.value, tagAll.value)) return false
    if (kinds.value.length && !kinds.value.includes(site.kind)) return false
    if (fetchMode.value && site.fetch_mode !== fetchMode.value) return false
    if (status.value === 'enabled' && !site.enabled) return false
    if (status.value === 'disabled' && site.enabled) return false
    if (status.value === 'error' && !(site.enabled && site.last_error)) return false
    if (!words.length) return true
    const tagWords = (site.tags ?? []).map((tag) => siteTagDef(tag).label)
    const haystack = [site.name, site.id, site.base_url, site.kind, providerOf(site.kind)?.name ?? '', ...tagWords].join(' ').toLowerCase()
    return words.every((word) => haystack.includes(word))
  })
  const time = (value: string) => new Date(value).getTime() || 0
  const issue = (site: Site) => (site.enabled && site.last_error ? 0 : site.enabled ? 1 : 2)
  const byName = (a: Site, b: Site) => a.name.localeCompare(b.name, 'zh-CN')
  return list.sort((a, b) => {
    switch (sort.value) {
      case 'issues':
        return issue(a) - issue(b) || b.consecutive_fail - a.consecutive_fail || byName(a, b)
      case 'products':
        return b.product_count - a.product_count || byName(a, b)
      case 'in_stock':
        return b.in_stock_count - a.in_stock_count || byName(a, b)
      case 'recent':
        return time(b.last_poll_at) - time(a.last_poll_at) || byName(a, b)
      default:
        return byName(a, b)
    }
  })
})
const summary = computed(() => {
  const all = sites.value
  return {
    total: all.length,
    enabled: all.filter((site) => site.enabled).length,
    errors: all.filter((site) => site.enabled && site.last_error).length,
  }
})

// ---- 编辑抽屉 ----
const drawerVisible = ref(false)
const editing = ref<Site | null>(null)
const openDrawer = (site: Site | null) => {
  editing.value = site
  drawerVisible.value = true
}

// ---- 列表视图 ----
const columns = computed<DataTableColumns<Site>>(() => [
  {
    key: 'name',
    title: '站点',
    minWidth: 240,
    render: (site) =>
      h('div', { class: 'cell-site' }, [
        h('div', { class: 'cell-title' }, [
          h('a', { class: 'site-name', onClick: () => openDrawer(site) }, site.name),
          h(NTag, { size: 'tiny', bordered: false }, { default: () => providerOf(site.kind)?.name ?? site.kind }),
        ]),
        h('a', { class: 'site-url', href: site.base_url, target: '_blank', rel: 'noopener noreferrer' }, site.base_url.replace(/^https?:\/\//, '')),
        site.tags?.length ? h(SiteTags, { tags: site.tags, size: 'tiny', clickable: true, onSelect: addTag }) : null,
      ]),
  },
  {
    key: 'enabled',
    title: '启用',
    width: 64,
    render: (site) =>
      h(NSwitch, { size: 'small', value: site.enabled, loading: ops.busy(site, 'enabled'), 'onUpdate:value': (on: boolean) => ops.setEnabled(site, on) }),
  },
  {
    key: 'poll',
    title: '轮询',
    width: 150,
    render: (site) => {
      const mode = metaOf(fetchModeMeta, site.fetch_mode)
      return h('div', { class: 'cell-stack' }, [
        h(NText, null, { default: () => `每 ${formatInterval(site.interval_sec)}` }),
        h(NTag, { size: 'tiny', type: mode.type, bordered: false }, { default: () => mode.label }),
      ])
    },
  },
  {
    key: 'egress',
    title: '出口',
    width: 170,
    render: (site) => h(NEllipsis, { style: { maxWidth: '160px' } }, { default: () => egressText(site) || '默认' }),
  },
  {
    key: 'stock',
    title: '商品 / 有货',
    width: 100,
    align: 'right',
    render: (site) =>
      h('span', { class: 'num' }, [
        `${site.product_count} / `,
        h(NText, { type: site.in_stock_count > 0 ? 'success' : 'default', strong: true }, { default: () => site.in_stock_count }),
      ]),
  },
  {
    key: 'last',
    title: '上次轮询',
    minWidth: 180,
    render: (site) =>
      h('div', { class: 'cell-stack' }, [
        h(TimeAgo, { value: site.last_poll_at }),
        site.last_error
          ? h(
              NText,
              { type: 'error', class: 'cell-error' },
              {
                default: () =>
                  h(NEllipsis, { lineClamp: 1, tooltip: { width: 360 } }, { default: () => `${site.consecutive_fail > 1 ? `连续失败 ${site.consecutive_fail} 次：` : ''}${site.last_error}` }),
              },
            )
          : null,
      ]),
  },
  {
    key: 'actions',
    title: '操作',
    width: 210,
    render: (site) =>
      h(NSpace, { size: 6, wrap: false }, () => [
        h(NButton, { size: 'tiny', loading: ops.busy(site, 'poll'), onClick: () => ops.pollNow(site) }, { default: () => '轮询' }),
        h(NButton, { size: 'tiny', onClick: () => openDrawer(site) }, { default: () => '编辑' }),
        h(ConfirmButton, {
          text: '删除',
          type: 'error',
          secondary: true,
          size: 'tiny',
          confirm: '删除站点会同时删除其账号、关注规则和商品快照，确定？',
          action: () => ops.remove(site),
        }),
      ]),
  },
])
const rowClass = (site: Site) => (site.enabled ? '' : 'row-disabled')
</script>

<template>
  <div class="page">
    <PageHeader title="站点" subtitle="被监控的商家站点及其轮询配置">
      <n-button :loading="loading" @click="refresh">
        <template #icon><n-icon><RefreshOutline /></n-icon></template>
        刷新
      </n-button>
      <n-button type="primary" :disabled="providers.length === 0" @click="openDrawer(null)">
        <template #icon><n-icon><AddOutline /></n-icon></template>
        添加站点
      </n-button>
    </PageHeader>

    <n-card size="small" class="toolbar" :bordered="false">
      <div class="filters">
        <n-input v-model:value="keyword" size="small" clearable placeholder="搜索名称 / 地址 / 标签" class="f-search">
          <template #prefix><n-icon :component="SearchOutline" /></template>
        </n-input>
        <n-select
          v-model:value="tags"
          size="small"
          multiple
          filterable
          clearable
          max-tag-count="responsive"
          placeholder="商家标签"
          :options="tagOptions"
          :render-label="renderTagOption"
          :render-tag="renderTagChip"
          class="f-tags"
        />
        <n-radio-group v-if="tags.length > 1" v-model:value="tagAll" size="small">
          <n-radio-button :value="false">任一</n-radio-button>
          <n-radio-button :value="true">全部</n-radio-button>
        </n-radio-group>
        <n-select v-model:value="kinds" size="small" multiple clearable max-tag-count="responsive" placeholder="全部类型" :options="kindOptions" class="f-kind" />
        <n-select v-model:value="status" size="small" :options="STATUS_OPTIONS" class="f-status" />
        <n-select v-model:value="fetchMode" size="small" :options="FETCH_OPTIONS" class="f-fetch" />
        <n-select v-model:value="sort" size="small" :options="SORT_OPTIONS" class="f-sort" />
      </div>
      <div class="summary">
        <n-text depth="3">
          {{ filtering ? `显示 ${visibleSites.length} / ${summary.total} 个站点` : `${summary.total} 个站点` }} · 启用 {{ summary.enabled }}
          <template v-if="summary.errors">
            · <n-text type="error" class="link-like" @click="status = 'error'">异常 {{ summary.errors }}</n-text>
          </template>
        </n-text>
        <n-button v-if="filtering" text size="small" type="primary" @click="clearFilters">清除筛选</n-button>
        <n-radio-group v-model:value="view" size="small" class="f-view">
          <n-radio-button value="card" title="卡片视图"><n-icon :component="GridOutline" /> 卡片</n-radio-button>
          <n-radio-button value="list" title="列表视图"><n-icon :component="ListOutline" /> 列表</n-radio-button>
        </n-radio-group>
      </div>
    </n-card>

    <n-spin :show="loading && sites.length === 0">
      <n-card v-if="sites.length === 0" size="small">
        <n-empty description="还没有站点，先添加一个" style="padding: 32px 0" />
      </n-card>
      <n-card v-else-if="visibleSites.length === 0" size="small">
        <n-empty description="没有符合筛选条件的站点" style="padding: 32px 0">
          <template #extra><n-button size="small" @click="clearFilters">清除筛选</n-button></template>
        </n-empty>
      </n-card>
      <div v-else-if="view === 'card'" class="grid-cards">
        <SiteCard
          v-for="site in visibleSites"
          :key="site.id"
          :site="site"
          :provider="providerOf(site.kind)"
          :proxies="proxies"
          @edit="openDrawer(site)"
          @tag="addTag"
        />
      </div>
      <n-card v-else size="small" class="table-card" :content-style="{ padding: 0 }">
        <n-data-table
          :columns="columns"
          :data="visibleSites"
          :row-key="(site: Site) => site.id"
          :row-class-name="rowClass"
          :scroll-x="isMobile ? 1100 : undefined"
          size="small"
          :bordered="false"
          :single-line="false"
        />
      </n-card>
    </n-spin>

    <SiteFormDrawer v-model:show="drawerVisible" :site="editing" :proxies="proxies" />
  </div>
</template>

<style scoped>
.toolbar {
  margin-bottom: 14px;
}
.toolbar :deep(.n-card__content) {
  padding: 10px 12px !important;
}
.filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 10px;
}
.f-search {
  width: 220px;
}
.f-tags {
  width: 280px;
}
.f-kind {
  width: 180px;
}
.f-status,
.f-fetch {
  width: 130px;
}
.f-sort {
  width: 120px;
}
.f-view {
  margin-left: auto;
}
.f-view :deep(.n-radio-button) {
  display: inline-flex;
  align-items: center;
}
.f-view :deep(.n-radio__label) {
  display: inline-flex;
  align-items: center;
  gap: 4px;
}
.summary {
  display: flex;
  align-items: center;
  gap: 12px;
  margin-top: 8px;
  font-size: 12px;
}
.link-like {
  cursor: pointer;
}
.table-card :deep(.cell-site) {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}
.table-card :deep(.cell-title) {
  display: flex;
  align-items: center;
  gap: 6px;
}
.table-card :deep(.site-name) {
  font-weight: 500;
  cursor: pointer;
}
.table-card :deep(.site-url) {
  font-size: 12px;
  opacity: 0.7;
  word-break: break-all;
}
.table-card :deep(.cell-stack) {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 3px;
}
.table-card :deep(.cell-error) {
  font-size: 12px;
  max-width: 260px;
}
.table-card :deep(.num) {
  font-variant-numeric: tabular-nums;
}
.table-card :deep(.row-disabled td) {
  opacity: 0.6;
}
@media (max-width: 768px) {
  .f-search,
  .f-tags {
    width: 100%;
  }
  .f-kind,
  .f-status,
  .f-fetch,
  .f-sort {
    flex: 1 1 calc(50% - 10px);
    width: auto;
  }
}
</style>
