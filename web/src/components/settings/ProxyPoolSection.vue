<script setup lang="ts">
// 设置 · 代理订阅：内嵌 sing-box 状态、订阅列表（刷新 / 编辑 / 删除 / 启停）、粘贴链接导入、节点列表。
// 每个节点占一个本地回环端口成为出口；每个订阅还作为一个「整组」出口（在其节点间自动换）。
// 这里的操作直接调接口即时生效，不经页面的「保存」；状态由 SSE proxypool 推送，操作后也会重新拉取
import { onMounted, ref } from 'vue'
import { NAlert, NButton, NCard, NEllipsis, NProgress, NSpin, NSwitch, NTag, NText, useDialog } from 'naive-ui'
import { normalizeProxyPool, proxyPoolApi } from '@/api'
import type { ProxyNode, ProxyNodeTest, ProxyPoolState, ProxySubscription } from '@/api/types'
import { useAction, useAsync, useBusy } from '@/composables/useAsync'
import { useEgressExits } from '@/composables/useEgressExits'
import { onLive } from '@/composables/useLive'
import { upsertById } from '@/utils/list'
import { expiryText, trafficPercent, trafficText } from '@/utils/proxypool'
import TimeAgo from '@/components/TimeAgo.vue'
import ProxyImportModal from './ProxyImportModal.vue'
import ProxyNodeList from './ProxyNodeList.vue'
import ProxySubscriptionModal from './ProxySubscriptionModal.vue'

const act = useAction()
const dialog = useDialog()
const { isBusy, track } = useBusy()
const { label: egressLabel } = useEgressExits()

const pool = ref<ProxyPoolState | null>(null)
const { loading, error, run } = useAsync(async () => {
  const state = await proxyPoolApi.get()
  pool.value = state
  return state
})
onLive('proxypool', (state) => {
  pool.value = normalizeProxyPool(state)
})
onMounted(() => void run())
const reload = () => void run()

const subModal = ref(false)
const editingSub = ref<ProxySubscription | null>(null)
const importModal = ref(false)
const openSub = (sub?: ProxySubscription) => {
  editingSub.value = sub ?? null
  subModal.value = true
}

const refreshSub = async (sub: ProxySubscription) => {
  const res = await track(`refresh:${sub.id}`, () => act(() => proxyPoolApi.refreshSubscription(sub.id)))
  if (!res) return
  if (res.last_error) dialog.warning({ title: `订阅「${sub.name}」刷新失败`, content: res.last_error, positiveText: '知道了' })
  reload()
}
const setSubEnabled = async (sub: ProxySubscription, enabled: boolean) => {
  const res = await track(`enable:${sub.id}`, () =>
    act(() => proxyPoolApi.updateSubscription(sub.id, { name: sub.name, url: '', update_hours: sub.update_hours, enabled, egress: sub.egress })),
  )
  if (res) reload()
}
const removeSub = (sub: ProxySubscription) => {
  dialog.warning({
    title: `删除订阅「${sub.name}」？`,
    content: `将同时删除它的 ${sub.node_count} 个节点和整组出口；站点 / 关注出口优先级里引用它们的将不再使用。`,
    positiveText: '删除',
    negativeText: '取消',
    onPositiveClick: async () => {
      if (await act(() => proxyPoolApi.removeSubscription(sub.id), '已删除')) reload()
    },
  })
}

// 节点测试结果 / 单个节点更新直接合并，避免整表重拉
const mergeTests = (results: Record<string, ProxyNodeTest | undefined>) => {
  const state = pool.value
  if (!state) return
  pool.value = { ...state, nodes: state.nodes.map((node) => (results[node.id] ? { ...node, test: results[node.id] } : node)) }
}
const mergeNode = (node: ProxyNode) => {
  const state = pool.value
  if (state) pool.value = { ...state, nodes: upsertById(state.nodes, node) }
}

const subEgressText = (sub: ProxySubscription) => (sub.egress ? egressLabel(sub.egress) : '直连')
</script>

<template>
  <div class="pool">
    <n-alert type="info" :show-icon="false" class="intro">
      添加机场订阅或粘贴节点链接，由内嵌 sing-box 为每个节点开一个本地端口，作为出口使用。
      每个<b>节点</b>，以及每个<b>订阅整组</b>（在该订阅的可用节点间自动故障切换），都可以在「站点 / 关注 → 出口优先级」和「设置 → 出口 → 默认出口优先级」里选择。
      <br />
      <b>本分区的修改即时生效，不需要点页面的「保存」按钮。</b>
    </n-alert>

    <n-spin :show="loading && !pool">
      <n-alert v-if="error && !pool" type="error" title="加载失败" style="margin-bottom: 12px">
        {{ error }}
        <n-button size="small" style="margin-left: 8px" @click="reload">重试</n-button>
      </n-alert>

      <template v-if="pool">
        <n-card size="small" class="block">
          <div class="status">
            <n-tag :type="pool.status.running ? 'success' : 'error'" size="small" :bordered="false">
              sing-box {{ pool.status.running ? '运行中' : '未运行' }}
            </n-tag>
            <n-text v-if="pool.status.version" depth="3" class="small">版本 {{ pool.status.version }}</n-text>
            <n-text depth="3" class="small">节点 {{ pool.status.nodes }}</n-text>
            <n-text v-if="pool.status.running && pool.status.started_at" depth="3" class="small">
              启动于 <TimeAgo :value="pool.status.started_at" />
            </n-text>
            <n-button size="tiny" quaternary :loading="loading" style="margin-left: auto" @click="reload">刷新</n-button>
          </div>
          <n-text v-if="pool.status.error" type="error" class="small status-error">{{ pool.status.error }}</n-text>
        </n-card>

        <n-card title="订阅" size="small" class="block">
          <template #header-extra>
            <div class="header-actions">
              <n-button size="small" @click="importModal = true">粘贴链接导入</n-button>
              <n-button size="small" type="primary" secondary @click="openSub()">添加订阅</n-button>
            </div>
          </template>
          <div v-if="pool.subscriptions.length" class="subs">
            <div v-for="sub in pool.subscriptions" :key="sub.id" class="sub" :class="{ off: !sub.enabled }">
              <div class="sub-head">
                <n-switch
                  :value="sub.enabled"
                  size="small"
                  :loading="isBusy(`enable:${sub.id}`)"
                  @update:value="(value: boolean) => setSubEnabled(sub, value)"
                />
                <div class="sub-name"><n-ellipsis style="font-weight: 600">{{ sub.name }}</n-ellipsis></div>
                <n-tag size="tiny" :bordered="false" type="info">{{ sub.node_count }} 节点</n-tag>
                <div class="sub-actions">
                  <n-button size="tiny" :loading="isBusy(`refresh:${sub.id}`)" @click="refreshSub(sub)">刷新</n-button>
                  <n-button size="tiny" secondary @click="openSub(sub)">编辑</n-button>
                  <n-button size="tiny" quaternary type="error" @click="removeSub(sub)">删除</n-button>
                </div>
              </div>
              <div class="mono small sub-url"><n-ellipsis>{{ sub.url_masked }}</n-ellipsis></div>
              <div v-if="sub.traffic" class="traffic">
                <n-progress
                  v-if="trafficPercent(sub.traffic) !== null"
                  type="line"
                  :percentage="trafficPercent(sub.traffic) ?? 0"
                  :show-indicator="false"
                  :height="4"
                  :status="(trafficPercent(sub.traffic) ?? 0) >= 90 ? 'error' : 'default'"
                  class="traffic-bar"
                />
                <n-text depth="3" class="small">{{ trafficText(sub.traffic) }}</n-text>
                <n-tag v-if="expiryText(sub.traffic.expire)" size="tiny" :bordered="false" :type="expiryText(sub.traffic.expire)!.type">
                  {{ expiryText(sub.traffic.expire)!.text }}
                </n-tag>
              </div>
              <div class="meta small">
                <n-text depth="3">更新于 <TimeAgo :value="sub.updated_at" /></n-text>
                <n-text depth="3">{{ sub.update_hours > 0 ? `每 ${sub.update_hours} 小时自动更新` : '仅手动更新' }}</n-text>
                <n-text depth="3">下载出口：{{ subEgressText(sub) }}</n-text>
                <n-text depth="3">整组出口 <code>{{ sub.group_id }}</code></n-text>
              </div>
              <n-text v-if="sub.last_error" type="error" class="small sub-error">上次更新失败：{{ sub.last_error }}</n-text>
            </div>
          </div>
          <n-text v-else depth="3" class="small">还没有订阅。点「添加订阅」填入机场订阅地址，或「粘贴链接导入」单个节点。</n-text>
        </n-card>

        <n-card :title="`节点（${pool.nodes.length}）`" size="small" class="block">
          <ProxyNodeList :nodes="pool.nodes" @changed="reload" @tested="mergeTests" @updated="mergeNode" />
        </n-card>
      </template>
      <div v-else class="placeholder" />
    </n-spin>

    <ProxySubscriptionModal v-model:show="subModal" :subscription="editingSub" @saved="reload" />
    <ProxyImportModal v-model:show="importModal" @imported="reload" />
  </div>
</template>

<style scoped>
.intro {
  margin-bottom: 14px;
  font-size: 12px;
  line-height: 1.7;
}
.block + .block {
  margin-top: 14px;
}
.status {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px 12px;
}
.status-error {
  display: block;
  margin-top: 6px;
  word-break: break-word;
}
.small {
  font-size: 12px;
}
.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}
.header-actions {
  display: flex;
  gap: 6px;
}
.subs {
  display: flex;
  flex-direction: column;
  max-height: 520px;
  overflow-y: auto;
}
.sub {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 10px 0;
  border-bottom: 1px solid rgba(128, 128, 128, 0.15);
  min-width: 0;
}
.sub:first-child {
  padding-top: 0;
}
.sub:last-child {
  border-bottom: none;
  padding-bottom: 0;
}
.sub.off .sub-name,
.sub.off .sub-url {
  opacity: 0.55;
}
.sub-head {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}
.sub-name {
  min-width: 0;
  flex: 0 1 auto;
}
.sub-actions {
  display: flex;
  gap: 4px;
  margin-left: auto;
  flex-shrink: 0;
}
.traffic {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 10px;
}
.traffic-bar {
  width: 140px;
}
.meta {
  display: flex;
  flex-wrap: wrap;
  gap: 2px 14px;
}
.sub-error {
  word-break: break-word;
}
.placeholder {
  min-height: 160px;
}
@media (max-width: 768px) {
  .sub-head {
    flex-wrap: wrap;
  }
}
</style>
