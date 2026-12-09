// 版本与在线升级的全局状态：布局层启动一次；SSE 推送「发现新版本」时刷新，另每 30 分钟拉一次。
// 升级提交后服务会被重启：期间每 2 秒轮询，版本号变了就提示并刷新页面；失败 / 回滚则停下显示原因。
import { computed, ref, watch } from 'vue'
import { updateApi } from '@/api'
import type { UpdateState } from '@/api/types'
import { liveConnected, subscribe } from './useLive'

const REFRESH_MS = 30 * 60_000
const POLL_MS = 2000
const UPGRADE_TIMEOUT_MS = 10 * 60_000
const DISMISS_KEY = 'restockd.update.dismissed'

const state = ref<UpdateState | null>(null)
const checking = ref(false)
const dialogOpen = ref(false)
/** 本页发起的升级：目标版本与发起时的版本 */
const upgrading = ref<{ tag: string; from: string; startedAt: number } | null>(null)
const upgradeError = ref('')
const upgradeDone = ref('')
const dismissed = ref(readDismissed())

function readDismissed(): string {
  try {
    return localStorage.getItem(DISMISS_KEY) ?? ''
  } catch {
    return ''
  }
}

async function load(): Promise<UpdateState | null> {
  try {
    state.value = await updateApi.get()
  } catch {
    // 未登录 / 服务重启中：保留旧状态
  }
  return state.value
}

let started = false
function start(): void {
  if (started) return
  started = true
  void load()
  setInterval(() => void load(), REFRESH_MS)
  subscribe('update', () => void load())
  watch(liveConnected, (connected) => {
    if (connected) void load()
  })
}

let pollTimer: ReturnType<typeof setTimeout> | null = null
function poll(): void {
  pollTimer = setTimeout(async () => {
    const job = upgrading.value
    if (!job) return
    const current = await load()
    if (current && current.current !== job.from) {
      upgradeDone.value = current.current
      upgrading.value = null
      setTimeout(() => window.location.reload(), 1500)
      return
    }
    const last = current?.last
    if (last && last.tag === job.tag && last.state !== 'success' && new Date(last.finished_at).getTime() >= job.startedAt - 5000) {
      upgradeError.value = last.state === 'rolled_back' ? `新版本没有正常启动，已自动换回 ${job.from}：${last.message ?? ''}` : `升级失败：${last.message ?? ''}`
      upgrading.value = null
      return
    }
    if (Date.now() - job.startedAt > UPGRADE_TIMEOUT_MS) {
      upgradeError.value = '等待超时：升级器可能没有运行，请在服务器上查看 journalctl -u restockd-upgrade'
      upgrading.value = null
      return
    }
    poll()
  }, POLL_MS)
}

async function apply(tag: string): Promise<void> {
  upgradeError.value = ''
  upgradeDone.value = ''
  const from = state.value?.current ?? ''
  state.value = await updateApi.apply(tag)
  upgrading.value = { tag, from, startedAt: Date.now() }
  if (pollTimer) clearTimeout(pollTimer)
  poll()
}

async function check(): Promise<void> {
  checking.value = true
  try {
    state.value = await updateApi.check()
  } finally {
    checking.value = false
  }
}

function dismiss(tag: string): void {
  dismissed.value = tag
  try {
    localStorage.setItem(DISMISS_KEY, tag)
  } catch {
    // 忽略
  }
}

const latest = computed(() => (state.value?.available ? state.value.releases[0] : undefined))
/** 首页提示：有新版本且用户没忽略这一版 */
const showBanner = computed(() => !!latest.value && dismissed.value !== latest.value.tag)
/** 服务端也在升级中（可能是别的页面发起的） */
const busy = computed(() => !!upgrading.value || !!state.value?.pending || !!state.value?.running)

export function useUpdate() {
  start()
  return {
    state,
    latest,
    checking,
    busy,
    upgrading,
    upgradeError,
    upgradeDone,
    dialogOpen,
    showBanner,
    check,
    apply,
    dismiss,
    open: () => {
      dialogOpen.value = true
    },
  }
}
