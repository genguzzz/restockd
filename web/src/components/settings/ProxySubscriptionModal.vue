<script setup lang="ts">
// 添加 / 编辑代理订阅：名称、订阅地址（编辑时留空不改）、自动更新间隔、下载订阅用的出口、启用。
// 保存即调用接口（添加时服务端立即下载订阅，可能要二三十秒）
import { computed, ref, watch } from 'vue'
import { NButton, NForm, NFormItem, NInput, NInputNumber, NModal, NSelect, NSwitch, NText } from 'naive-ui'
import { proxyPoolApi } from '@/api'
import type { ProxySubscription, ProxySubscriptionInput } from '@/api/types'
import { useAction, useBusy } from '@/composables/useAsync'
import { useEgressExits } from '@/composables/useEgressExits'
import { DIRECT_EGRESS_ID, egressOptions } from '@/utils/egress'
import { URL_TEXT } from '@/utils/placeholders'

const props = defineProps<{ show: boolean; subscription?: ProxySubscription | null }>()
const emit = defineEmits<{
  (e: 'update:show', value: boolean): void
  (e: 'saved', value: ProxySubscription): void
}>()

const act = useAction()
const { isBusy, track } = useBusy()
const { exits } = useEgressExits()
const isEdit = computed(() => Boolean(props.subscription))

const empty = (): ProxySubscriptionInput => ({ name: '', url: '', update_hours: 12, enabled: true, egress: '' })
const form = ref<ProxySubscriptionInput>(empty())
watch(
  () => props.show,
  (visible) => {
    if (!visible) return
    const sub = props.subscription
    form.value = sub
      ? { name: sub.name, url: '', update_hours: sub.update_hours, enabled: sub.enabled, egress: sub.egress }
      : empty()
  },
)

// 下载订阅用的出口：不能是本订阅自己的节点 / 整组；直连以空串存储
const egressSelectOptions = computed(() =>
  egressOptions(exits.value.filter((exit) => !props.subscription || (exit.group !== props.subscription.id && exit.id !== props.subscription.group_id))),
)
const egressValue = computed<string>({
  get: () => form.value.egress || DIRECT_EGRESS_ID,
  set: (value) => {
    form.value.egress = value === DIRECT_EGRESS_ID ? '' : value
  },
})
const setHours = (value: number | null) => {
  form.value.update_hours = Math.max(0, Math.round(value ?? 0))
}
const canSubmit = computed(() => form.value.name.trim() !== '' && (isEdit.value || form.value.url.trim() !== ''))

const submit = async () => {
  const input: ProxySubscriptionInput = { ...form.value, name: form.value.name.trim(), url: form.value.url.trim() }
  const sub = props.subscription
  const saved = await track('save', () =>
    act(
      () => (sub ? proxyPoolApi.updateSubscription(sub.id, input) : proxyPoolApi.createSubscription(input)),
      sub ? '已保存' : '已添加订阅',
    ),
  )
  if (!saved) return
  emit('saved', saved)
  emit('update:show', false)
}
</script>

<template>
  <n-modal
    :show="show"
    preset="card"
    :title="isEdit ? '编辑订阅' : '添加订阅'"
    style="width: min(520px, calc(100vw - 32px))"
    :mask-closable="!isBusy('save')"
    :closable="!isBusy('save')"
    @update:show="(value: boolean) => emit('update:show', value)"
  >
    <n-form label-placement="top" size="small">
      <n-form-item label="名称">
        <n-input v-model:value="form.name" placeholder="如 机场A" />
      </n-form-item>
      <n-form-item label="订阅地址" :feedback="isEdit ? `当前：${subscription?.url_masked ?? ''}；留空不修改` : '添加后立即下载并解析节点'">
        <n-input v-model:value="form.url" :placeholder="URL_TEXT.subscription" class="mono" />
      </n-form-item>
      <div class="form-row even">
        <n-form-item label="自动更新间隔" feedback="0 为仅手动刷新">
          <n-input-number :value="form.update_hours" :min="0" :step="6" style="width: 100%" @update:value="setHours">
            <template #suffix>小时</template>
          </n-input-number>
        </n-form-item>
        <n-form-item label="启用">
          <n-switch v-model:value="form.enabled" />
        </n-form-item>
      </div>
      <n-form-item label="下载订阅用的出口" feedback="订阅地址被墙或限地区时，改用代理 / 其它订阅的节点下载">
        <n-select v-model:value="egressValue" :options="egressSelectOptions" filterable />
      </n-form-item>
    </n-form>
    <template #footer>
      <div class="footer">
        <n-text v-if="isBusy('save') && !isEdit" depth="3" class="hint">正在下载并解析订阅，可能要二三十秒…</n-text>
        <n-button :disabled="isBusy('save')" @click="emit('update:show', false)">取消</n-button>
        <n-button type="primary" :loading="isBusy('save')" :disabled="!canSubmit" @click="submit">{{ isEdit ? '保存' : '添加并下载' }}</n-button>
      </div>
    </template>
  </n-modal>
</template>

<style scoped>
.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}
.footer {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
}
.hint {
  margin-right: auto;
  font-size: 12px;
}
</style>
