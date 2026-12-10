// 号池：关注的 account_id 为 POOL_ACCOUNT 时，按 priority（小的优先）与创建时间取站点第一个可用账号，出错自动换下一个
import type { Account } from '@/api/types'

export const POOL_ACCOUNT = 'pool'
export const POOL_LABEL = '号池'

/** 与后端 PoolUsable 一致：密码被拒的不可用；没有托管密码的需要会话未失效 */
export function poolUsable(account: Account): boolean {
  if (account.credentials_rejected || account.action_required) return false
  return Boolean(account.username && account.has_password) || account.status !== 'expired'
}

/** 号池顺序（含不可用账号） */
export function poolSorted(accounts: Account[]): Account[] {
  return [...accounts].sort(
    (a, b) => (a.priority ?? 0) - (b.priority ?? 0) || Date.parse(a.created_at) - Date.parse(b.created_at) || a.id.localeCompare(b.id),
  )
}

/** 号池当前首选账号 */
export function poolHead(accounts: Account[]): Account | null {
  return poolSorted(accounts).find(poolUsable) ?? null
}
