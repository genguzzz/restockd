<script setup lang="ts">
// 版本与更新弹窗：当前版本、新版本的更新日志（可展开历史）、按部署方式给出升级按钮或命令、升级进度与结果
import { computed, ref } from 'vue'
import { NAlert, NButton, NCollapse, NCollapseItem, NIcon, NModal, NPopconfirm, NSpin, NTag, NText, useMessage } from 'naive-ui'
import { CopyOutline, LogoGithub, RefreshOutline } from '@vicons/ionicons5'
import { useUpdate } from '@/composables/useUpdate'
import { errorText } from '@/composables/useAsync'
import { useIsMobile } from '@/composables/useIsMobile'
import { formatDateTime, timeAgo } from '@/utils/format'
import ReleaseNotes from './ReleaseNotes.vue'

const message = useMessage()
const isMobile = useIsMobile()
const { state, latest, checking, busy, upgrading, upgradeError, upgradeDone, dialogOpen, check, apply } = useUpdate()

const releases = computed(() => state.value?.releases ?? [])
const expanded = ref<string[]>([])
// 默认展开最新一版
const expandedNames = computed({
  get: () => (expanded.value.length ? expanded.value : releases.value.slice(0, 1).map((release) => release.tag)),
  set: (value: string[]) => {
    expanded.value = value
  },
})
const target = computed(() => upgrading.value?.tag ?? state.value?.running?.tag ?? state.value?.pending?.tag ?? '')
const stage = computed(() => {
  if (!busy.value) return ''
  if (state.value?.running) return '正在下载、校验并替换，随后重启服务…'
  if (state.value?.pending) return '已提交，等待升级器接手…'
  return '服务正在重启，新版本就绪后页面会自动刷新…'
})
const lastFailure = computed(() => {
  const last = state.value?.last
  if (!last || last.state === 'success' || upgradeError.value) return null
  return last
})

const doCheck = async () => {
  try {
    await check()
    if (state.value?.error) message.warning(`检查失败：${state.value.error}`)
    else message.success(state.value?.available ? `发现新版本 ${state.value.latest}` : '已是最新版本')
  } catch (err) {
    message.error(errorText(err))
  }
}
const doApply = async (tag: string) => {
  try {
    await apply(tag)
  } catch (err) {
    message.error(errorText(err))
  }
}
const copy = async (text: string) => {
  try {
    await navigator.clipboard.writeText(text)
    message.success('已复制')
  } catch {
    message.warning('复制失败，请手动选择')
  }
}
</script>

<template>
  <n-modal
    v-model:show="dialogOpen"
    preset="card"
    title="版本与更新"
    :style="{ width: isMobile ? 'calc(100vw - 24px)' : '640px', maxWidth: '100%' }"
    :segmented="{ content: true, footer: 'soft' }"
    :mask-closable="!busy"
  >
    <template #header-extra>
      <n-button quaternary size="small" :loading="checking" :disabled="busy" @click="doCheck">
        <template #icon><n-icon :component="RefreshOutline" /></template>
        检查更新
      </n-button>
    </template>

    <div v-if="state" class="summary">
      <div class="versions">
        <div>
          <n-text depth="3" class="label">当前版本</n-text>
          <div class="ver">{{ state.current }}</div>
        </div>
        <div v-if="state.latest">
          <n-text depth="3" class="label">最新版本</n-text>
          <div class="ver">
            {{ state.latest }}
            <n-tag v-if="state.available" size="small" type="success" :bordered="false" round>可升级</n-tag>
            <n-tag v-else size="small" :bordered="false" round>已是最新</n-tag>
          </div>
        </div>
      </div>
      <n-text depth="3" class="checked">
        <template v-if="state.checked_at">上次检查 <span :title="formatDateTime(state.checked_at)">{{ timeAgo(state.checked_at) }}</span>，每 6 小时自动检查</template>
        <template v-else>尚未检查</template>
      </n-text>
      <n-alert v-if="state.error" type="warning" :bordered="false" class="gap">检查更新失败：{{ state.error }}</n-alert>
    </div>

    <n-alert v-if="upgradeDone" type="success" :bordered="false" class="gap">已升级到 {{ upgradeDone }}，正在刷新页面…</n-alert>
    <n-alert v-else-if="busy" type="info" :bordered="false" class="gap progress">
      <template #icon><n-spin size="small" /></template>
      <b>正在升级到 {{ target }}</b>
      <div>{{ stage }}</div>
      <n-text depth="3" class="small">新版本没有正常启动时会自动换回当前版本。</n-text>
    </n-alert>
    <n-alert v-if="upgradeError" type="error" :bordered="false" class="gap">{{ upgradeError }}</n-alert>
    <n-alert v-else-if="lastFailure" type="warning" :bordered="false" class="gap">
      上次升级到 {{ lastFailure.tag }} {{ lastFailure.state === 'rolled_back' ? '没有成功，已自动换回旧版本' : '失败' }}（{{ formatDateTime(lastFailure.finished_at) }}）：{{ lastFailure.message }}
    </n-alert>

    <div v-if="releases.length" class="releases">
      <n-text depth="3" class="label">{{ state?.available ? `更新内容（${releases.length} 个新版本）` : '最新版本的更新内容' }}</n-text>
      <n-collapse v-model:expanded-names="expandedNames" class="collapse">
        <n-collapse-item v-for="release in releases" :key="release.tag" :name="release.tag">
          <template #header>
            <span class="rel-title">
              <b>{{ release.tag }}</b>
              <n-text depth="3" class="small">{{ formatDateTime(release.published).slice(0, 10) }}</n-text>
            </span>
          </template>
          <template #header-extra>
            <a v-if="release.url" :href="release.url" target="_blank" rel="noopener noreferrer" class="gh" title="在 GitHub 查看" @click.stop>
              <n-icon :component="LogoGithub" />
            </a>
          </template>
          <release-notes :notes="release.notes" />
        </n-collapse-item>
      </n-collapse>
    </div>
    <n-text v-else-if="state && !state.error" depth="3">还没有发布的版本。</n-text>

    <template #footer>
      <div v-if="state" class="footer">
        <template v-if="state.mode === 'systemd' || state.mode === 'supervisor'">
          <n-text depth="3" class="small">升级会重启服务，期间约十几秒无法访问；进行中的锁单可能被中断。</n-text>
          <n-popconfirm v-if="latest" :disabled="!state.can_apply || busy" @positive-click="doApply(latest.tag)">
            <template #trigger>
              <n-button type="primary" :disabled="!state.can_apply || busy" :loading="busy">升级到 {{ latest.tag }}</n-button>
            </template>
            确定升级到 {{ latest.tag }}？服务会重启。
          </n-popconfirm>
        </template>
        <template v-else-if="state.hint">
          <div class="hint">
            <n-text depth="3" class="small">
              {{
                state.mode === 'container'
                  ? 'Docker 部署：在 compose 目录执行下面的命令拉取新镜像并重建容器。'
                  : '还没装升级器。在服务器上执行一次下面的命令：sudo 只用来写入 systemd 单元；之后升级都以 restockd 用户运行，不用 root。'
              }}
            </n-text>
            <div class="cmd">
              <code>{{ state.hint }}</code>
              <n-button quaternary size="small" @click="copy(state.hint)">
                <template #icon><n-icon :component="CopyOutline" /></template>
              </n-button>
            </div>
          </div>
        </template>
      </div>
    </template>
  </n-modal>
</template>

<style scoped>
.versions {
  display: flex;
  flex-wrap: wrap;
  gap: 12px 40px;
}
.label {
  display: block;
  font-size: 12px;
}
.ver {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 2px;
  font-size: 18px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}
.checked {
  display: block;
  margin-top: 6px;
  font-size: 12px;
}
.gap {
  margin-top: 12px;
}
.progress b {
  display: block;
}
.small {
  font-size: 12px;
}
.releases {
  margin-top: 16px;
}
.collapse {
  margin-top: 6px;
}
.rel-title {
  display: inline-flex;
  align-items: baseline;
  gap: 8px;
}
.gh {
  color: inherit;
  opacity: 0.6;
  display: inline-flex;
  font-size: 16px;
}
.gh:hover {
  opacity: 1;
}
.footer {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
}
.hint {
  width: 100%;
}
.cmd {
  display: flex;
  align-items: center;
  gap: 6px;
  margin-top: 6px;
  padding: 6px 6px 6px 10px;
  border-radius: 6px;
  background: rgba(128, 128, 128, 0.12);
}
.cmd code {
  flex: 1;
  min-width: 0;
  overflow-x: auto;
  white-space: nowrap;
  font-size: 12px;
}
</style>
