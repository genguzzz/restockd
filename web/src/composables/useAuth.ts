// 登录身份：管理员（管理密码，全部功能）、普通用户（Telegram 登录，只能关注商品收推送）、访客（只看公开页）。
// 公开页（商品、补货统计、可用性）三种身份都能看；「我的关注」要普通用户；其它页要管理员。
import { computed, ref } from 'vue'
import type { UserMe } from '@/api/types'

export type Role = 'admin' | 'user' | 'visitor'

/** null 表示还没探测过 */
export const role = ref<Role | null>(null)
/** 普通用户信息（role === 'user' 时） */
export const userInfo = ref<UserMe | null>(null)

/** 兼容旧代码：是否管理员（null = 未知） */
export const authed = computed<boolean | null>(() => (role.value === null ? null : role.value === 'admin'))

let probing: Promise<Role> | null = null

async function rawGet<T>(path: string): Promise<T | null> {
  try {
    const response = await fetch(path, { credentials: 'include', headers: { Accept: 'application/json' } })
    return response.ok ? ((await response.json()) as T) : null
  } catch {
    return null
  }
}

/** 探测一次身份（原始 fetch：这里的 401 不能触发全局跳登录） */
export function probeAuth(): Promise<Role> {
  if (role.value !== null) return Promise.resolve(role.value)
  probing ??= (async () => {
    let next: Role = 'visitor'
    if (await rawGet('/api/me')) {
      next = 'admin'
    } else {
      const me = await rawGet<UserMe>('/api/user/me')
      if (me) {
        userInfo.value = me
        next = 'user'
      }
    }
    role.value = next
    probing = null
    return next
  })()
  return probing
}

/** 登录 / 退出后重新探测 */
export function resetAuth(): Promise<Role> {
  role.value = null
  userInfo.value = null
  probing = null
  return probeAuth()
}

export function setRole(next: Role, me: UserMe | null = null): void {
  role.value = next
  userInfo.value = me
}

/** 兼容旧调用：true = 管理员，false = 访客 */
export function setAuthed(value: boolean): void {
  setRole(value ? 'admin' : 'visitor')
}
