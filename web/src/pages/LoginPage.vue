<script setup lang="ts">
// 登录页：普通用户用 Telegram 一键登录（打开 bot → 点 Start → 在 bot 里确认），管理员用管理密码。
// Telegram 登录：拿一次性令牌与 bot 深链，每 2 秒轮询，bot 里确认后服务端写用户 Cookie。
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { NAlert, NButton, NCard, NDivider, NForm, NFormItem, NIcon, NInput, NText } from 'naive-ui'
import { PaperPlaneOutline } from '@vicons/ionicons5'
import { authApi, userApi } from '@/api'
import { ApiError } from '@/api/client'
import { useAsync } from '@/composables/useAsync'
import { resetAuth, setAuthed } from '@/composables/useAuth'

const router = useRouter()
const route = useRoute()

const redirectTarget = (fallback: string) =>
  typeof route.query.redirect === 'string' && route.query.redirect.startsWith('/') && !route.query.redirect.startsWith('//') ? route.query.redirect : fallback

// ---- 管理员 ----
// 管理员登录默认隐藏：2 秒内连点 5 下 logo 才出现
// （这台设备登录过管理员的话直接显示）
const ADMIN_KEY = 'restockd.admin'
const showAdmin = ref(localStorage.getItem(ADMIN_KEY) === '1')
let taps: number[] = []
const tapLogo = () => {
  const now = Date.now()
  taps = [...taps.filter((at) => now - at < 2000), now]
  if (taps.length >= 5) showAdmin.value = true
}
const password = ref('')
const { loading, run: login } = useAsync(() => authApi.login(password.value))
const submit = async () => {
  if (!password.value || !(await login())) return
  localStorage.setItem(ADMIN_KEY, '1')
  setAuthed(true)
  await router.replace(redirectTarget('/'))
}

// 可选的统一登录（OpenID Connect）：配置后才有按钮
const sso = ref('')
fetch('/api/auth/sso').then((r) => (r.ok ? r.json() : null)).then((v) => v?.enabled && (sso.value = v.name ? `使用 ${v.name} 登录` : '统一登录')).catch(() => {})
const withSSO = () => {
  localStorage.setItem(ADMIN_KEY, '1')
  location.assign('/api/auth/sso/start')
}

// ---- Telegram ----
type TgState = 'idle' | 'starting' | 'waiting' | 'error'
const tgState = ref<TgState>('idle')
const tgLink = ref('')
const tgError = ref('')
let pollTimer: ReturnType<typeof setTimeout> | null = null
const stopPolling = () => {
  if (pollTimer) clearTimeout(pollTimer)
  pollTimer = null
}
onBeforeUnmount(stopPolling)

async function startTelegram(): Promise<void> {
  stopPolling()
  tgState.value = 'starting'
  tgError.value = ''
  // 先同步开一个窗口（异步之后再 window.open 会被手机浏览器拦截），拿到链接后再跳转
  const popup = window.open('', '_blank')
  try {
    const start = await userApi.loginStart(redirectTarget(''))
    tgLink.value = start.url
    tgState.value = 'waiting'
    if (popup) popup.location.href = start.url
    poll(start.token, Date.parse(start.expires_at))
  } catch (err) {
    popup?.close()
    tgState.value = 'error'
    tgError.value = err instanceof ApiError ? err.message : '请求失败，请稍后再试'
  }
}

// 从 bot 的「返回网页」链接进来：用一次性码登录本浏览器，然后回到发起登录时的页面
onMounted(async () => {
  const code = typeof route.query.resume === 'string' ? route.query.resume : ''
  if (!code) return
  tgState.value = 'starting'
  try {
    const result = await userApi.loginResume(code)
    await resetAuth()
    const target = result.redirect && result.redirect.startsWith('/') && !result.redirect.startsWith('//') ? result.redirect : '/me'
    await router.replace(target)
  } catch (err) {
    tgState.value = 'error'
    tgError.value = err instanceof ApiError ? err.message : '登录失败，请重新点「用 Telegram 登录」'
    void router.replace({ name: 'login' })
  }
})

function poll(token: string, expiresAt: number): void {
  pollTimer = setTimeout(async () => {
    try {
      const result = await userApi.loginPoll(token)
      if (result.state === 'done') {
        stopPolling()
        const next = await resetAuth()
        await router.replace(redirectTarget(next === 'user' ? '/me' : '/products'))
        return
      }
      if (result.state === 'expired' || result.state === 'denied' || Date.now() > expiresAt) {
        tgState.value = 'error'
        tgError.value = result.state === 'denied' ? result.reason || '登录被拒绝' : '登录链接已过期，请重新点击'
        return
      }
    } catch {
      // 网络抖动：继续轮询
    }
    poll(token, expiresAt)
  }, 2000)
}
</script>

<template>
  <div class="login">
    <n-card class="card" :bordered="false">
      <div class="brand"><span class="logo" @click="tapLogo">R</span> restockd</div>
      <n-text depth="3">VPS 补货监控</n-text>

      <div class="section">
        <n-button type="primary" block size="large" :loading="tgState === 'starting'" @click="startTelegram">
          <template #icon><n-icon :component="PaperPlaneOutline" /></template>
          用 Telegram 登录
        </n-button>
        <n-text depth="3" class="hint">登录后可关注商品，补货时 bot 私聊通知你。无需注册，首次登录自动创建账号。</n-text>
        <n-alert v-if="tgState === 'waiting'" type="info" :show-icon="false" class="status">
          已打开 Telegram：在 bot 里点 <b>Start</b>，再点 <b>确认登录网页</b>，这里会自动登录。<br />
          没有跳转？<a :href="tgLink" target="_blank" rel="noopener">点这里打开 Telegram</a>
        </n-alert>
        <n-alert v-else-if="tgState === 'error'" type="warning" :show-icon="false" class="status">{{ tgError }}</n-alert>
      </div>

      <template v-if="showAdmin">
        <n-divider style="margin: 16px 0 8px" />
        <n-form @submit.prevent="submit">
        <n-form-item label="管理员密码" :show-feedback="false">
            <n-input v-model:value="password" type="password" show-password-on="click" placeholder="管理员密码" autofocus @keyup.enter="submit" />
        </n-form-item>
          <n-button block :loading="loading" :disabled="!password" style="margin-top: 12px" @click="submit">管理员登录</n-button>
          <n-button v-if="sso" block style="margin-top: 12px" @click="withSSO">{{ sso }}</n-button>
        </n-form>
      </template>
    </n-card>
  </div>
</template>

<style scoped>
.login {
  min-height: 100vh;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 16px;
  box-sizing: border-box;
}
.card {
  width: min(400px, 100%);
  box-shadow: 0 10px 40px rgba(0, 0, 0, 0.08);
}
.section {
  margin-top: 20px;
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.hint {
  font-size: 12px;
}
.status {
  font-size: 13px;
}
.brand {
  display: flex;
  align-items: center;
  gap: 10px;
  font-size: 22px;
  font-weight: 700;
  margin-bottom: 4px;
}
.logo {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  border-radius: 8px;
  background: #18a058;
  color: #fff;
  font-size: 17px;
  cursor: default;
  user-select: none;
}
</style>
