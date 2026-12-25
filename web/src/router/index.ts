import { createRouter, createWebHistory } from 'vue-router'
import { useSessionStore } from '@/stores/session'
import { pages } from './pages'

declare module 'vue-router' {
  interface RouteMeta {
    title: string
    public?: boolean
  }
}

export const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/login', name: 'login', component: () => import('@/views/LoginView.vue'), meta: { title: '登录', public: true } },
    { path: '/setup', name: 'setup', component: () => import('@/views/SetupView.vue'), meta: { title: '初始化', public: true } },
    { path: '/', component: () => import('@/layouts/AppLayout.vue'), meta: { title: '' }, children: pages },
    { path: '/:pathMatch(.*)*', name: 'not-found', component: () => import('@/views/NotFoundView.vue'), meta: { title: '页面不存在', public: true } },
  ],
})

router.beforeEach(async (to) => {
  if (to.meta.public) return true
  const session = useSessionStore()
  await session.load()
  return session.status === 'anonymous' ? { name: 'login', query: { redirect: to.fullPath } } : true
})

router.afterEach((to) => {
  document.title = to.meta.title ? `${to.meta.title} - ZFrp` : 'ZFrp'
})
