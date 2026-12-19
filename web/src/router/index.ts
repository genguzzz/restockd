// 路由：history 模式。公开页（商品、补货统计、可用性）谁都能看；「我的关注」要普通用户（Telegram 登录）；
// 其它页要管理员，未登录跳登录页
import { createRouter, createWebHistory, type RouteRecordRaw } from 'vue-router'
import { setUnauthorizedHandler } from '@/api/client'
import { authed, probeAuth, resetAuth } from '@/composables/useAuth'

const routes: RouteRecordRaw[] = [
  { path: '/login', name: 'login', component: () => import('@/pages/LoginPage.vue'), meta: { public: true } },
  {
    path: '/',
    component: () => import('@/layouts/MainLayout.vue'),
    children: [
      { path: '', name: 'dashboard', component: () => import('@/pages/DashboardPage.vue'), meta: { title: '概览' } },
      { path: 'products', name: 'products', component: () => import('@/pages/ProductsRoute.vue'), meta: { title: '商品', public: true } },
      { path: 'me', name: 'me', component: () => import('@/pages/MyPage.vue'), meta: { title: '我的关注', userOnly: true } },
      { path: 'restocks', name: 'restocks', component: () => import('@/pages/RestocksPage.vue'), meta: { title: '补货统计', public: true } },
      { path: 'sla', name: 'sla', component: () => import('@/pages/SlaPage.vue'), meta: { title: '可用性', public: true } },
      { path: 'watches', name: 'watches', component: () => import('@/pages/WatchesPage.vue'), meta: { title: '关注与锁单' } },
      { path: 'accounts', name: 'accounts', component: () => import('@/pages/AccountsPage.vue'), meta: { title: '账号' } },
      { path: 'orders', name: 'orders', component: () => import('@/pages/OrdersPage.vue'), meta: { title: '订单' } },
      { path: 'challenges', name: 'challenges', component: () => import('@/pages/ChallengesPage.vue'), meta: { title: '人工验证' } },
      { path: 'sites', name: 'sites', component: () => import('@/pages/SitesPage.vue'), meta: { title: '站点' } },
      { path: 'users', name: 'users', component: () => import('@/pages/UsersPage.vue'), meta: { title: '用户' } },
      { path: 'settings', name: 'settings', component: () => import('@/pages/SettingsPage.vue'), meta: { title: '设置' } },
    ],
  },
  { path: '/:pathMatch(.*)*', redirect: '/' },
]

export const router = createRouter({ history: createWebHistory(), routes })

router.beforeEach(async (to) => {
  // 公开页也要先确认身份：登录用户刷新公开页应看到对应身份的内容
  const current = await probeAuth()
  if (to.meta.public || to.name === 'login') return true
  if (to.meta.userOnly) return current === 'user' ? true : { name: 'login', query: { redirect: to.fullPath } }
  if (current === 'admin') return true
  // 访客和普通用户打开首页直接看商品；其它管理页要管理员登录
  if (to.name === 'dashboard') return { name: 'products' }
  return { name: 'login', query: { redirect: to.fullPath, admin: '1' } }
})

setUnauthorizedHandler(() => {
  const current = router.currentRoute.value
  // 会话过期：重新探测身份；公开页留在原地以访客 / 用户身份继续，其它页去登录
  void resetAuth().then(() => {
    if (current.name !== 'login' && !current.meta.public) {
      void router.push({ name: 'login', query: { redirect: current.fullPath } })
    }
  })
})

export { authed }

router.afterEach((to) => {
  const title = to.meta.title as string | undefined
  document.title = title ? `${title} · restockd` : 'restockd'
})
