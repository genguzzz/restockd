<script setup lang="ts">
// 代理节点列表：按来源筛选 + 搜索 + 按延迟排序，多选后批量测试 / 删除，单行启用、改名、测试、删除。
// 列表区限高内部滚动；窄屏每个节点折成两三行
import { computed, ref, watch } from 'vue'
import { NButton, NCheckbox, NEllipsis, NInput, NModal, NSelect, NSwitch, NTag, NText, useDialog, useThemeVars } from 'naive-ui'
import { proxyPoolApi } from '@/api'
import type { ProxyNode, ProxyNodeTest } from '@/api/types'
import { useAction, useBusy } from '@/composables/useAsync'
import { filterNodes, nodeSources, nodeTestText, nodeTestType } from '@/utils/proxypool'
import { formatDateTime } from '@/utils/format'

const props = defineProps<{ nodes: ProxyNode[] }>()
const emit = defineEmits<{
  /** 节点有增删改，父组件重新拉取 */
  (e: 'changed'): void
  /** 测试结果（父组件合并进节点） */
  (e: 'tested', results: Record<string, ProxyNodeTest | undefined>): void
  (e: 'updated', node: ProxyNode): void
}>()

const act = useAction()
const dialog = useDialog()
const themeVars = useThemeVars()
const { isBusy, track } = useBusy()

const source = ref('')
const keyword = ref('')
const byLatency = ref(false)
const selected = ref<string[]>([])

const sourceOptions = computed(() => [{ label: `全部来源（${props.nodes.length}）`, value: '' }, ...nodeSources(props.nodes)])
const visible = computed(() => filterNodes(props.nodes, { source: source.value, keyword: keyword.value, byLatency: byLatency.value }))
// 节点被删 / 筛掉后同步清理选择
watch(
  () => props.nodes,
  (nodes) => {
    const ids = new Set(nodes.map((node) => node.id))
    selected.value = selected.value.filter((id) => ids.has(id))
  },
)
const selectedSet = computed(() => new Set(selected.value))
const allVisibleSelected = computed(() => visible.value.length > 0 && visible.value.every((node) => selectedSet.value.has(node.id)))
const someVisibleSelected = computed(() => !allVisibleSelected.value && visible.value.some((node) => selectedSet.value.has(node.id)))
const toggleAll = (checked: boolean) => {
  const ids = new Set(visible.value.map((node) => node.id))
  selected.value = checked ? Array.from(new Set([...selected.value, ...ids])) : selected.value.filter((id) => !ids.has(id))
}
const toggle = (id: string, checked: boolean) => {
  selected.value = checked ? [...selected.value, id] : selected.value.filter((item) => item !== id)
}

const test = async (ids: string[], key: string) => {
  const res = await track(key, () => act(() => proxyPoolApi.testNodes(ids)))
  if (res) emit('tested', res.results ?? {})
}
const testSelected = () => test(selected.value, 'batch-test')
const testAll = () => test([], 'test-all')

const removeNodes = (ids: string[], title: string) => {
  dialog.warning({
    title,
    content: '站点 / 关注的出口优先级里引用了这些节点的，将不再使用它们。订阅节点在下次刷新订阅时会重新出现，可改为停用。',
    positiveText: '删除',
    negativeText: '取消',
    onPositiveClick: async () => {
      const res = await act(() => proxyPoolApi.removeNodes(ids), '已删除')
      if (res) {
        selected.value = selected.value.filter((id) => !ids.includes(id))
        emit('changed')
      }
    },
  })
}

const updateNode = async (node: ProxyNode, fields: { name?: string; enabled?: boolean }) => {
  const saved = await track(`save:${node.id}`, () =>
    act(() => proxyPoolApi.updateNode(node.id, { name: fields.name ?? node.name, enabled: fields.enabled ?? node.enabled })),
  )
  if (saved) emit('updated', saved)
  return saved
}

// 改名弹窗
const renaming = ref<ProxyNode | null>(null)
const renameText = ref('')
const openRename = (node: ProxyNode) => {
  renaming.value = node
  renameText.value = node.name
}
const confirmRename = async () => {
  const node = renaming.value
  if (!node) return
  if (await updateNode(node, { name: renameText.value.trim() })) renaming.value = null
}

const testTitle = (test: ProxyNodeTest) => `${nodeTestText(test)}\n测试于 ${formatDateTime(test.tested_at)}`
</script>

<template>
  <div class="node-list">
    <div class="toolbar">
      <n-select v-model:value="source" :options="sourceOptions" size="small" class="source" />
      <n-input v-model:value="keyword" size="small" clearable placeholder="搜索名称 / 地址 / 协议" class="search" />
      <n-checkbox v-model:checked="byLatency" size="small">按延迟排序</n-checkbox>
    </div>
    <div class="toolbar">
      <n-button size="small" :loading="isBusy('test-all')" :disabled="nodes.length === 0" @click="testAll">测试全部</n-button>
      <n-button size="small" :loading="isBusy('batch-test')" :disabled="selected.length === 0" @click="testSelected">
        批量测试{{ selected.length ? `（${selected.length}）` : '' }}
      </n-button>
      <n-button
        size="small"
        type="error"
        secondary
        :disabled="selected.length === 0"
        @click="removeNodes([...selected], `删除选中的 ${selected.length} 个节点？`)"
      >
        批量删除
      </n-button>
    </div>

    <div class="rows">
      <div class="row head" :style="{ background: themeVars.cardColor }">
        <n-checkbox :checked="allVisibleSelected" :indeterminate="someVisibleSelected" :disabled="visible.length === 0" @update:checked="toggleAll" />
        <span class="c-name">名称</span>
        <span class="c-type">协议</span>
        <span class="c-addr">服务器</span>
        <span class="c-port">本地端口</span>
        <span class="c-test">测试结果</span>
        <span class="c-on">启用</span>
        <span class="c-act" />
      </div>
      <div v-for="node in visible" :key="node.id" class="row" :class="{ off: !node.enabled }">
        <n-checkbox :checked="selectedSet.has(node.id)" @update:checked="(checked: boolean) => toggle(node.id, checked)" />
        <div class="c-name">
          <n-ellipsis>{{ node.name || node.id }}</n-ellipsis>
          <n-text v-if="!source" depth="3" class="source-name">{{ node.source === 'manual' ? '手动导入' : node.source_name }}</n-text>
        </div>
        <div class="c-meta">
          <span class="c-type"><n-tag size="tiny" :bordered="false">{{ node.type }}</n-tag></span>
          <div class="c-addr mono"><n-ellipsis>{{ node.server }}:{{ node.port }}</n-ellipsis></div>
          <span class="c-port mono" title="sing-box 本地回环端口">:{{ node.local_port || '-' }}</span>
        </div>
        <span class="c-test">
          <n-tag v-if="node.test" size="small" :bordered="false" :type="nodeTestType(node.test)" :title="testTitle(node.test)">
            <span class="test-text">{{ nodeTestText(node.test) }}</span>
          </n-tag>
          <n-text v-else depth="3" class="small">未测试</n-text>
        </span>
        <span class="c-on">
          <n-switch
            :value="node.enabled"
            size="small"
            :loading="isBusy(`save:${node.id}`)"
            @update:value="(value: boolean) => updateNode(node, { enabled: value })"
          />
        </span>
        <span class="c-act">
          <n-button size="tiny" :loading="isBusy(`test:${node.id}`)" @click="test([node.id], `test:${node.id}`)">测试</n-button>
          <n-button size="tiny" quaternary @click="openRename(node)">改名</n-button>
          <n-button size="tiny" quaternary type="error" @click="removeNodes([node.id], `删除节点「${node.name || node.id}」？`)">删除</n-button>
        </span>
      </div>
      <div v-if="visible.length === 0" class="empty">
        <n-text depth="3">{{ nodes.length ? '没有匹配的节点' : '还没有节点：添加订阅或粘贴节点链接导入' }}</n-text>
      </div>
    </div>

    <n-modal
      :show="renaming !== null"
      preset="card"
      title="节点改名"
      style="width: min(420px, calc(100vw - 32px))"
      @update:show="(value: boolean) => { if (!value) renaming = null }"
    >
      <n-input v-model:value="renameText" placeholder="节点名称" @keyup.enter="confirmRename" />
      <n-text depth="3" class="small" style="display: block; margin-top: 6px">订阅节点刷新订阅后名称可能被覆盖</n-text>
      <template #footer>
        <div class="footer">
          <n-button @click="renaming = null">取消</n-button>
          <n-button type="primary" :loading="renaming ? isBusy(`save:${renaming.id}`) : false" @click="confirmRename">保存</n-button>
        </div>
      </template>
    </n-modal>
  </div>
</template>

<style scoped>
.toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin-bottom: 8px;
}
.source {
  width: 200px;
}
.search {
  width: 220px;
}
.rows {
  max-height: 480px;
  overflow-y: auto;
  border: 1px solid rgba(128, 128, 128, 0.2);
  border-radius: 6px;
}
.row {
  display: grid;
  grid-template-columns: 22px minmax(120px, 1.3fr) 76px minmax(0, 1fr) 64px minmax(0, 1.3fr) 44px 128px;
  grid-template-areas: 'check name type addr port test on act';
  align-items: center;
  gap: 4px 10px;
  padding: 6px 10px;
  border-bottom: 1px solid rgba(128, 128, 128, 0.15);
  font-size: 13px;
}
.row:last-child {
  border-bottom: none;
}
.row.head {
  position: sticky;
  top: 0;
  z-index: 1;
  font-size: 12px;
  opacity: 0.85;
}
.row.off .c-name,
.row.off .c-addr {
  opacity: 0.5;
}
.row > :first-child {
  grid-area: check;
}
.c-name {
  grid-area: name;
  display: flex;
  flex-direction: column;
  min-width: 0;
}
.source-name {
  font-size: 11px;
}
.c-meta {
  display: contents;
}
.c-type {
  grid-area: type;
}
.c-addr {
  grid-area: addr;
  min-width: 0;
  font-size: 12px;
}
.c-port {
  grid-area: port;
  font-size: 12px;
}
.c-test {
  grid-area: test;
  min-width: 0;
}
.c-test :deep(.n-tag) {
  max-width: 100%;
}
.c-test :deep(.n-tag__content) {
  min-width: 0;
  overflow: hidden;
}
.test-text {
  display: block;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.c-on {
  grid-area: on;
}
.c-act {
  grid-area: act;
  display: flex;
  gap: 2px;
  justify-content: flex-end;
}
.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}
.small {
  font-size: 12px;
}
.empty {
  padding: 14px 10px;
  font-size: 12px;
}
.footer {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
}
/* 窄屏：勾选 + 名称一行；协议、地址、本地端口一行；测试结果 + 启用 + 操作一行；表头只留全选 */
@media (max-width: 768px) {
  .source,
  .search {
    width: 100%;
  }
  .row {
    grid-template-columns: 22px minmax(0, 1fr) auto auto;
    grid-template-areas:
      'check name name name'
      '. meta meta meta'
      '. test on act';
  }
  .c-meta {
    grid-area: meta;
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }
  .c-addr {
    flex: 1;
  }
  .row.head {
    grid-template-areas: 'check name name name';
  }
  .row.head > span:not(.c-name) {
    display: none;
  }
}
</style>
