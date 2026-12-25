<script setup lang="ts">
// 设置 · 出口：内置直连 + 自建代理的紧凑列表（一行一个，长列表内部滚动），弹窗编辑名称 / 地址，测试连通性，默认出口优先级。
// 订阅节点不在这里编辑，只提示数量并链接到「代理订阅」分区
import { computed, ref } from 'vue'
import { RouterLink } from 'vue-router'
import {
  NAlert,
  NButton,
  NCard,
  NEllipsis,
  NForm,
  NFormItem,
  NInput,
  NModal,
  NSelect,
  NSwitch,
  NTag,
  NText,
  useDialog,
} from 'naive-ui'
import type { EgressProxy, EgressTestResult, Settings } from '@/api/types'
import { useBusy } from '@/composables/useAsync'
import { useEgressExits } from '@/composables/useEgressExits'
import { useSites } from '@/composables/useSites'
import { DIRECT_EGRESS_ID, DIRECT_EGRESS_LABEL, egressOptions, mergeProxyExits, newEgressId } from '@/utils/egress'
import { removeById, upsertById } from '@/utils/list'
import { URL_TEXT } from '@/utils/placeholders'

const model = defineModel<Settings['egress']>({ required: true })
// 由页面实现：先保存未保存的修改再测试，失败返回 null（错误已提示）
const props = defineProps<{ test: (id: string) => Promise<EgressTestResult | null> }>()
const emit = defineEmits<{ remove: [id: string] }>()

const dialog = useDialog()
const { sites } = useSites()
const { exits, nodeCount } = useEgressExits()
const { isBusy, track } = useBusy()
const results = ref<Record<string, EgressTestResult>>({})
// 默认优先级可选：表单里（可能未保存）的自建代理 + 订阅整组与节点
const options = computed(() => egressOptions(mergeProxyExits(exits.value, model.value.proxies)))
const pollOptions = options // 直连即使选上也会被服务端忽略
const pollExclude = computed<string[]>({
  get: () => model.value.poll_exclude ?? [],
  set: (value) => {
    model.value.poll_exclude = value
  },
})
const groupCount = computed(() => exits.value.filter((exit) => exit.kind === 'group').length)

const resultText = (result: EgressTestResult): string => {
  if (!result.ok) return result.error || '失败'
  return [result.ms !== undefined ? `${result.ms}ms` : '', result.ip, result.loc, result.colo].filter(Boolean).join(' · ')
}

const runTest = async (id: string) => {
  const result = await track(id, () => props.test(id))
  const { [id]: _previous, ...rest } = results.value
  results.value = result ? { ...rest, [id]: result } : rest
}

// 编辑弹窗：新增与修改共用；确认后写回表单（仍需点页面的「保存」）
const editing = ref<EgressProxy | null>(null)
const isNew = ref(false)
const openEdit = (proxy?: EgressProxy) => {
  isNew.value = !proxy
  editing.value = proxy ? { ...proxy } : { id: newEgressId(model.value.proxies), name: '', url: '', enabled: true }
}
const confirmEdit = () => {
  const current = editing.value
  if (!current) return
  model.value.proxies = upsertById(model.value.proxies, { ...current, name: current.name.trim(), url: current.url.trim() })
  editing.value = null
}
const setEnabled = (proxy: EgressProxy, enabled: boolean) => {
  model.value.proxies = upsertById(model.value.proxies, { ...proxy, enabled })
}

const doRemove = (id: string) => {
  model.value.proxies = removeById(model.value.proxies, id)
  model.value.default = model.value.default.filter((item) => item !== id)
  if (model.value.poll_exclude) model.value.poll_exclude = model.value.poll_exclude.filter((item) => item !== id)
  emit('remove', id)
}
// 仍被站点引用时先确认，列出受影响的站点
const remove = (proxy: EgressProxy) => {
  const users = sites.value.filter((site) => site.egress?.includes(proxy.id)).map((site) => site.name)
  dialog.warning({
    title: `删除出口「${proxy.name || proxy.id}」？`,
    content: users.length
      ? `以下站点的出口优先级里还有它：${users.join('、')}。删除后这些站点将不再使用该出口，建议检查它们的出口设置。`
      : '删除后点「保存」生效。',
    positiveText: '删除',
    negativeText: '取消',
    onPositiveClick: () => doRemove(proxy.id),
  })
}
</script>

<template>
  <n-card title="出口" size="small">
    <template #header-extra>
      <n-button size="small" type="primary" secondary @click="openEdit()">添加代理</n-button>
    </template>
    <n-alert type="default" :show-icon="false" class="card-note">
      站点按顺序使用出口（直连也是一个出口）：直连最先，其余按到该站点的实测延迟从低到高排；连接失败或被站点限流（429）时自动换下一个，并暂时冷却出问题的出口
      （限流只对被限的页面生效）。下单等非幂等请求只在连接未建立时换出口，避免重复提交。站点可在「站点 → 出口优先级」单独指定。
    </n-alert>

    <div class="exit-list">
      <div class="exit-row">
        <div class="name">
          <n-tag size="tiny" :bordered="false" type="info">内置</n-tag>
          <n-text strong>{{ DIRECT_EGRESS_LABEL }}</n-text>
        </div>
        <n-text depth="3" class="url">本服务器自身的出口 IP</n-text>
        <div class="result">
          <n-tag v-if="results[DIRECT_EGRESS_ID]" size="small" :bordered="false" :type="results[DIRECT_EGRESS_ID]!.ok ? 'success' : 'error'">
            <n-ellipsis style="max-width: 220px">{{ resultText(results[DIRECT_EGRESS_ID]!) }}</n-ellipsis>
          </n-tag>
        </div>
        <div class="actions">
          <n-button size="tiny" :loading="isBusy(DIRECT_EGRESS_ID)" @click="runTest(DIRECT_EGRESS_ID)">测试</n-button>
        </div>
      </div>
      <div v-for="item in model.proxies" :key="item.id" class="exit-row" :class="{ off: !item.enabled }">
        <div class="name">
          <n-switch :value="item.enabled" size="small" @update:value="(value: boolean) => setEnabled(item, value)" />
          <n-ellipsis :class="{ muted: !item.name }">{{ item.name || item.id }}</n-ellipsis>
        </div>
        <div class="url mono">
          <n-ellipsis :tooltip="{ contentStyle: { maxWidth: '360px', wordBreak: 'break-all' } }">
            {{ item.url || '（未填写地址）' }}
          </n-ellipsis>
        </div>
        <div class="result">
          <n-tag v-if="results[item.id]" size="small" :bordered="false" :type="results[item.id]!.ok ? 'success' : 'error'">
            <n-ellipsis style="max-width: 220px">{{ resultText(results[item.id]!) }}</n-ellipsis>
          </n-tag>
        </div>
        <div class="actions">
          <n-button size="tiny" :loading="isBusy(item.id)" :disabled="!item.url" @click="runTest(item.id)">测试</n-button>
          <n-button size="tiny" secondary @click="openEdit(item)">编辑</n-button>
          <n-button size="tiny" type="error" quaternary @click="remove(item)">删除</n-button>
        </div>
      </div>
      <div v-if="model.proxies.length === 0" class="empty">
        <n-text depth="3">还没有自建代理，点右上角「添加代理」登记 socks5 / http 代理</n-text>
      </div>
    </div>

    <n-text v-if="nodeCount > 0" depth="3" class="sub-note">
      另有 {{ nodeCount }} 个订阅节点<template v-if="groupCount > 0">、{{ groupCount }} 个订阅整组</template>也可作为出口，
      在<router-link :to="{ query: { tab: 'proxypool' } }" class="link">「代理订阅」</router-link>中管理。
    </n-text>

    <n-form label-placement="top" size="small" style="margin-top: 12px">
      <n-form-item label="默认出口" feedback="未单独指定出口的站点使用；直连最先，其余按实测延迟排（没测过的按选择顺序），留空即只用直连">
        <n-select v-model:value="model.default" multiple filterable :options="options" placeholder="直连" />
      </n-form-item>
      <n-form-item label="禁止用于轮询的出口" feedback="库存轮询一律跳过这些出口（站点优先级里有也跳过，跳完为空时用默认优先级，再空则直连）；登录、锁单照常可用。适合流量贵的机器和经它中转的出口">
        <n-select v-model:value="pollExclude" multiple filterable :options="pollOptions" placeholder="不限制" />
      </n-form-item>
    </n-form>

    <n-modal
      :show="editing !== null"
      preset="card"
      :title="isNew ? '添加代理出口' : '编辑代理出口'"
      style="width: min(480px, calc(100vw - 32px))"
      :mask-closable="false"
      @update:show="(value: boolean) => { if (!value) editing = null }"
    >
      <n-form v-if="editing" label-placement="top" size="small">
        <n-form-item label="名称">
          <n-input v-model:value="editing.name" placeholder="如 dmit LA" />
        </n-form-item>
        <n-form-item label="代理地址" feedback="密码显示为 ****** 表示已设置，保持不变即不修改">
          <n-input v-model:value="editing.url" :placeholder="URL_TEXT.proxy" class="mono" />
        </n-form-item>
        <n-form-item label="启用" label-placement="left">
          <n-switch v-model:value="editing.enabled" />
        </n-form-item>
      </n-form>
      <template #footer>
        <div class="modal-footer">
          <n-text depth="3" style="font-size: 12px">确定后还需点页面的「保存」才生效</n-text>
          <n-button @click="editing = null">取消</n-button>
          <n-button type="primary" :disabled="!editing?.url.trim()" @click="confirmEdit">确定</n-button>
        </div>
      </template>
    </n-modal>
  </n-card>
</template>

<style scoped>
.exit-list {
  max-height: 420px;
  overflow-y: auto;
  border: 1px solid rgba(128, 128, 128, 0.2);
  border-radius: 6px;
}
.exit-row {
  display: grid;
  grid-template-columns: minmax(110px, 180px) minmax(0, 1fr) auto auto;
  grid-template-areas: 'name url result actions';
  align-items: center;
  gap: 4px 12px;
  padding: 7px 10px;
  border-bottom: 1px solid rgba(128, 128, 128, 0.15);
  font-size: 13px;
}
.exit-row:last-child {
  border-bottom: none;
}
.exit-row.off .name,
.exit-row.off .url {
  opacity: 0.55;
}
.name {
  grid-area: name;
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}
.url {
  grid-area: url;
  min-width: 0;
  font-size: 12px;
}
.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}
.result {
  grid-area: result;
  min-width: 0;
}
.actions {
  grid-area: actions;
  display: flex;
  gap: 4px;
  justify-content: flex-end;
}
.empty {
  padding: 12px 10px;
  font-size: 12px;
}
.sub-note {
  display: block;
  margin-top: 10px;
  font-size: 12px;
}
.muted {
  opacity: 0.6;
}
.link {
  color: inherit;
  font-weight: 600;
}
.modal-footer {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  flex-wrap: wrap;
  gap: 8px;
}
.modal-footer > :first-child {
  margin-right: auto;
}
/* 窄屏：名称 + 操作一行，地址 + 测试结果一行 */
@media (max-width: 768px) {
  .exit-row {
    grid-template-columns: minmax(0, 1fr) auto;
    grid-template-areas:
      'name actions'
      'url url'
      'result result';
  }
  .result:empty {
    display: none;
  }
}
</style>
