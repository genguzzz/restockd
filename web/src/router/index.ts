// 路由：history 模式；未登录只能看公开页（补货统计、可用性），其它页跳登录
import { createRouter, createWebHistory, type RouteRecordRaw } from 'vue-router'
import { setUnauthorizedHandler } from '@/api/client'
import { authed, probeAuth, setAuthed } from '@/composables/useAuth'

const routes: RouteRecordRaw[] = [
  { path: '/login', name: 'login', component: () => import('@/pages/LoginPage.vue'), meta: { public: true } },
  {
    path: '/',
    component: () => import('@/layouts/MainLayout.vue'),
    children: [
      { path: '', name: 'dashboard', component: () => import('@/pages/DashboardPage.vue'), meta: { title: '概览' } },
      { path: 'products', name: 'products', component: () => import('@/pages/ProductsPage.vue'), meta: { title: '商品' } },
      { path: 'restocks', name: 'restocks', component: () => import('@/pages/RestocksPage.vue'), meta: { title: '补货统计', public: true } },
      { path: 'sla', name: 'sla', component: () => import('@/pages/SlaPage.vue'), meta: { title: '可用性', public: true } },
      { path: 'watches', name: 'watches', component: () => import('@/pages/WatchesPage.vue'), meta: { title: '关注与锁单' } },
      { path: 'accounts', name: 'accounts', component: () => import('@/pages/AccountsPage.vue'), meta: { title: '账号' } },
      { path: 'orders', name: 'orders', component: () => import('@/pages/OrdersPage.vue'), meta: { title: '订单' } },
      { path: 'challenges', name: 'challenges', component: () => import('@/pages/ChallengesPage.vue'), meta: { title: '人工验证' } },
      { path: 'sites', name: 'sites', component: () => import('@/pages/SitesPage.vue'), meta: { title: '站点' } },
      { path: 'settings', name: 'settings', component: () => import('@/pages/SettingsPage.vue'), meta: { title: '设置' } },
    ],
  },
  { path: '/:pathMatch(.*)*', redirect: '/' },
]

export const router = createRouter({ history: createWebHistory(), routes })

router.beforeEach(async (to) => {
  // 公开页也要先确认登录态：登录用户刷新公开页应看到完整内容，而不是访客版
  const signedIn = await probeAuth()
  if (signedIn || to.meta.public) return true
  // 访客打开首页直接看补货统计；其它管理页要先登录
  if (to.name === 'dashboard') return { name: 'restocks' }
  return { name: 'login', query: { redirect: to.fullPath } }
})

setUnauthorizedHandler(() => {
  setAuthed(false)
  const current = router.currentRoute.value
  if (current.name !== 'login' && !current.meta.public) {
    void router.push({ name: 'login', query: { redirect: current.fullPath } })
  }
})

export { authed }

router.afterEach((to) => {
  const title = to.meta.title as string | undefined
  document.title = title ? `${title} · restockd` : 'restockd'
})
