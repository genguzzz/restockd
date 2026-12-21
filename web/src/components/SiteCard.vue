<script setup lang="ts">
// 单个站点卡片：标签、启停、轮询间隔快捷设置、出口、轮询状态、立即轮询 / 编辑 / 删除
import { computed } from 'vue'
import { RouterLink } from 'vue-router'
import { NButton, NCard, NEllipsis, NSpace, NSwitch, NTag, NText } from 'naive-ui'
import type { ProviderMeta, Site } from '@/api/types'
import { useSiteOps } from '@/composables/useSiteOps'
import { useEgressExits } from '@/composables/useEgressExits'
import { formatInterval } from '@/utils/format'
import { accountsLink, ordersLink, siteProductsLink, slaLink, watchesLink } from '@/utils/links'
import { fetchModeMeta, metaOf } from '@/utils/labels'
import ConfirmButton from './ConfirmButton.vue'
import QuickIntervalButtons from './QuickIntervalButtons.vue'
import SiteTags from './SiteTags.vue'
import TimeAgo from './TimeAgo.vue'

const props = defineProps<{ site: Site; provider?: ProviderMeta }>()
const { label: egressLabel } = useEgressExits()
const emit = defineEmits<{ edit: []; tag: [tag: string] }>()

const { busy, setEnabled, setIntervalSec, pollNow, remove } = useSiteOps()
const fetchMode = computed(() => metaOf(fetchModeMeta, props.site.fetch_mode))
const egressText = computed(() => (props.site.egress ?? []).map((id) => egressLabel(id)).join(' → '))
</script>

<template>
  <n-card size="small" :class="{ disabled: !site.enabled }">
    <template #header>
      <div class="title">
        <span>{{ site.name }}</span>
        <n-tag size="small" :bordered="false">{{ provider?.name ?? site.kind }}</n-tag>
      </div>
    </template>
    <template #header-extra>
      <n-switch :value="site.enabled" :loading="busy(site, 'enabled')" size="small" @update:value="(on: boolean) => setEnabled(site, on)" />
    </template>
    <div class="info">
      <site-tags v-if="site.tags?.length" :tags="site.tags" clickable @select="(tag: string) => emit('tag', tag)" />
      <a :href="site.base_url" target="_blank" rel="noopener noreferrer" class="link">{{ site.base_url }}</a>
      <n-space :size="6" align="center">
        <n-tag size="small" :type="fetchMode.type" :bordered="false">{{ fetchMode.label }}</n-tag>
        <n-text depth="3">每 {{ formatInterval(site.interval_sec) }}</n-text>
        <QuickIntervalButtons
          :value="site.interval_sec"
          :disabled="busy(site, 'interval')"
          @select="(sec: number) => setIntervalSec(site, sec)"
        />
      </n-space>
      <n-text v-if="egressText" depth="3" class="small">出口：{{ egressText }}</n-text>
      <div class="stats">
        <span><n-text depth="3">商品 </n-text>{{ site.product_count }}</span>
        <span><n-text depth="3">有货 </n-text><n-text :type="site.in_stock_count > 0 ? 'success' : 'default'" strong>{{ site.in_stock_count }}</n-text></span>
        <span><n-text depth="3">上次轮询 </n-text><TimeAgo :value="site.last_poll_at" /></span>
      </div>
      <div class="links small">
        <router-link :to="siteProductsLink(site.id)">商品</router-link>
        <router-link :to="watchesLink(site.id)">关注</router-link>
        <router-link :to="ordersLink({ site: site.id })">订单</router-link>
        <router-link :to="accountsLink(site.id)">账号</router-link>
        <router-link :to="slaLink(site.id)">可用性</router-link>
      </div>
      <n-text v-if="site.last_error" type="error" class="small">
        <n-ellipsis :line-clamp="2" :tooltip="{ width: 'trigger' }">
          {{ site.consecutive_fail > 1 ? `连续失败 ${site.consecutive_fail} 次：` : '' }}{{ site.last_error }}
        </n-ellipsis>
      </n-text>
    </div>
    <template #action>
      <n-space justify="end" :size="8">
        <n-button size="small" :loading="busy(site, 'poll')" @click="pollNow(site)">立即轮询</n-button>
        <n-button size="small" @click="emit('edit')">编辑</n-button>
        <ConfirmButton text="删除" type="error" secondary confirm="删除站点会同时删除其账号、关注规则和商品快照，确定？" :action="() => remove(site)" />
      </n-space>
    </template>
  </n-card>
</template>

<style scoped>
.title {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}
.info {
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.link {
  word-break: break-all;
}
.stats {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 16px;
}
.links {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 14px;
}
.small {
  font-size: 12px;
}
.disabled {
  opacity: 0.72;
}
</style>
