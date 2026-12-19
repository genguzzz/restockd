// 主题：浅色 / 深色 / 跟随系统，记忆在 localStorage。
// 切换时整页同步过渡：组件各自的 CSS transition 时长不同（有的 0.2 s、有的 0.3 s），逐个渐变会出现一半已变白、
// 一半还是黑的画面。所以切换期间关掉所有 transition（html.theme-switching），支持 View Transitions 的浏览器
// 对整页做一次统一的淡入淡出，不支持的直接一帧切换。
import { computed, nextTick, ref, watch } from 'vue'
import { darkTheme, useOsTheme } from 'naive-ui'

export type ThemeMode = 'light' | 'dark' | 'auto'

const STORAGE_KEY = 'restockd.theme'

function readMode(): ThemeMode {
  try {
    const value = localStorage.getItem(STORAGE_KEY)
    if (value === 'light' || value === 'dark' || value === 'auto') return value
  } catch {
    // 隐私模式下忽略
  }
  return 'auto'
}

const mode = ref<ThemeMode>(readMode())

export function useTheme() {
  const os = useOsTheme()
  const isDark = computed(() => (mode.value === 'auto' ? os.value === 'dark' : mode.value === 'dark'))
  const theme = computed(() => (isDark.value ? darkTheme : null))
  const setMode = (value: ThemeMode) => {
    switchTheme(() => {
      mode.value = value
    })
    try {
      localStorage.setItem(STORAGE_KEY, value)
    } catch {
      // 忽略
    }
  }
  const cycle = () => setMode(mode.value === 'auto' ? 'light' : mode.value === 'light' ? 'dark' : 'auto')
  return { mode, isDark, theme, setMode, cycle }
}

const SWITCHING_CLASS = 'theme-switching'

/** 在关闭全部 CSS 过渡的状态下应用主题变化，可用时用 View Transition 整页淡入淡出 */
function switchTheme(apply: () => void): void {
  const root = document.documentElement
  root.classList.add(SWITCHING_CLASS)
  const done = () => {
    // 等新样式落到两帧之后再恢复过渡，避免恢复的瞬间又触发一轮组件渐变
    requestAnimationFrame(() => requestAnimationFrame(() => root.classList.remove(SWITCHING_CLASS)))
  }
  const start = (document as Document & { startViewTransition?: (update: () => Promise<void>) => { finished: Promise<void> } }).startViewTransition
  const reduced = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
  if (start && !reduced) {
    start
      .call(document, async () => {
        apply()
        await nextTick()
      })
      .finished.finally(done)
    return
  }
  apply()
  void nextTick().then(done)
}

// 跟随系统时，系统主题变化同样整页同步切换（只关过渡，不做淡入淡出）
let osWatched = false
export function watchOsThemeSwitch(isDark: { value: boolean }): void {
  if (osWatched) return
  osWatched = true
  watch(
    () => isDark.value,
    () => {
      if (mode.value !== 'auto') return
      document.documentElement.classList.add(SWITCHING_CLASS)
      void nextTick().then(() => requestAnimationFrame(() => requestAnimationFrame(() => document.documentElement.classList.remove(SWITCHING_CLASS))))
    },
    { flush: 'pre' },
  )
}
