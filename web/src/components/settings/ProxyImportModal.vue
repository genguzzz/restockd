<script setup lang="ts">
// 粘贴节点分享链接导入（每行一个，或整段订阅内容）；有解析失败的行时保留弹窗显示错误
import { ref, watch } from 'vue'
import { NAlert, NButton, NInput, NModal, NText } from 'naive-ui'
import { proxyPoolApi } from '@/api'
import { useAction, useBusy } from '@/composables/useAsync'
import { URL_TEXT } from '@/utils/placeholders'

const props = defineProps<{ show: boolean }>()
const emit = defineEmits<{
  (e: 'update:show', value: boolean): void
  (e: 'imported'): void
}>()

const act = useAction()
const { isBusy, track } = useBusy()
const text = ref('')
const result = ref<{ added: number; total: number; errors: string[] } | null>(null)

watch(
  () => props.show,
  (visible) => {
    if (!visible) return
    text.value = ''
    result.value = null
  },
)

const submit = async () => {
  const res = await track('import', () => act(() => proxyPoolApi.importNodes(text.value)))
  if (!res) return
  const errors = res.errors ?? []
  result.value = { added: res.added, total: res.total, errors }
  if (res.added > 0) emit('imported')
  if (errors.length === 0 && res.added > 0) emit('update:show', false)
}
</script>

<template>
  <n-modal
    :show="show"
    preset="card"
    title="粘贴节点链接导入"
    style="width: min(620px, calc(100vw - 32px))"
    @update:show="(value: boolean) => emit('update:show', value)"
  >
    <n-text depth="3" class="hint">
      支持 vless / vmess / ss / trojan / hysteria2 / tuic / anytls / socks5 / http 分享链接。导入的节点归入「手动导入」，不随订阅刷新。
    </n-text>
    <n-input v-model:value="text" type="textarea" :autosize="{ minRows: 8, maxRows: 16 }" :placeholder="URL_TEXT.shareLinks" class="mono" />
    <n-alert v-if="result" :type="result.errors.length ? 'warning' : 'success'" :show-icon="false" style="margin-top: 10px">
      识别 {{ result.total }} 个，新增 {{ result.added }} 个<template v-if="result.total > result.added">（其余已存在）</template>
      <ul v-if="result.errors.length" class="errors">
        <li v-for="(item, index) in result.errors" :key="index">{{ item }}</li>
      </ul>
    </n-alert>
    <template #footer>
      <div class="footer">
        <n-button @click="emit('update:show', false)">{{ result ? '关闭' : '取消' }}</n-button>
        <n-button type="primary" :loading="isBusy('import')" :disabled="!text.trim()" @click="submit">导入</n-button>
      </div>
    </template>
  </n-modal>
</template>

<style scoped>
.hint {
  display: block;
  margin-bottom: 8px;
  font-size: 12px;
}
.mono :deep(textarea) {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
}
.errors {
  margin: 6px 0 0;
  padding-left: 18px;
  font-size: 12px;
  max-height: 160px;
  overflow-y: auto;
  word-break: break-all;
}
.footer {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
}
</style>
