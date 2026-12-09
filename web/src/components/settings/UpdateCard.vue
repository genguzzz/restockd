<script setup lang="ts">
// 设置页「版本与更新」：当前 / 最新版本、上次检查、检查更新与打开更新弹窗（看日志、升级）
import { NButton, NCard, NTag, NText, useMessage } from 'naive-ui'
import { useUpdate } from '@/composables/useUpdate'
import { errorText } from '@/composables/useAsync'
import { formatDateTime, timeAgo } from '@/utils/format'

const message = useMessage()
const { state, latest, checking, busy, check, open } = useUpdate()
const modeText: Record<string, string> = {
  systemd: '支持在线升级',
  supervisor: '支持在线升级（Docker）',
  no_helper: '未安装升级器',
  container: 'Docker 部署',
  dev: '本地运行',
}
const doCheck = async () => {
  try {
    await check()
    if (state.value?.error) message.warning(`检查失败：${state.value.error}`)
    else if (!state.value?.available) message.success('已是最新版本')
  } catch (err) {
    message.error(errorText(err))
  }
}
</script>

<template>
  <n-card title="版本与更新" size="small">
    <template #header-extra>
      <n-tag v-if="state" size="small" :bordered="false" :type="state.mode === 'systemd' || state.mode === 'supervisor' ? 'success' : 'default'">{{ modeText[state.mode] ?? state.mode }}</n-tag>
    </template>
    <div class="row">
      <div>
        <n-text depth="3" class="label">当前版本</n-text>
        <div class="ver">{{ state?.current ?? '-' }}</div>
      </div>
      <div>
        <n-text depth="3" class="label">最新版本</n-text>
        <div class="ver">
          {{ state?.latest ?? '-' }}
          <n-tag v-if="latest" size="small" type="success" :bordered="false" round>新</n-tag>
        </div>
      </div>
    </div>
    <n-text depth="3" class="note">
      <template v-if="state?.error">检查失败：{{ state.error }}</template>
      <template v-else-if="state?.checked_at">上次检查 <span :title="formatDateTime(state.checked_at)">{{ timeAgo(state.checked_at) }}</span>，每 6 小时自动检查</template>
      <template v-else>启动 1 分钟后自动检查</template>
    </n-text>
    <div class="actions">
      <n-button size="small" :loading="checking" :disabled="busy" @click="doCheck">检查更新</n-button>
      <n-button size="small" :type="latest ? 'primary' : 'default'" @click="open">{{ latest ? `查看 ${latest.tag} 并升级` : busy ? '查看升级进度' : '更新日志' }}</n-button>
    </div>
  </n-card>
</template>

<style scoped>
.row {
  display: flex;
  gap: 40px;
}
.label {
  font-size: 12px;
}
.ver {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 18px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}
.note {
  display: block;
  margin-top: 8px;
  font-size: 12px;
}
.actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin-top: 14px;
}
</style>
