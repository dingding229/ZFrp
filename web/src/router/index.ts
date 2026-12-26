import { createRouter, createWebHistory } from 'vue-router'
import { useSessionStore } from '@/stores/session'
import { sanitizeRedirect } from '@/utils/redirect'
import { pages, type NavGroup } from './pages'
import {
  beginRouteNavigation,
  clearRouteLoadError,
  getLatestRouteNavSeq,
  setRouteLoadError,
} from './routeLoadState'

export { sanitizeRedirect }

declare module 'vue-router' {
  interface RouteMeta {
    title: string
    public?: boolean
    group?: NavGroup
  }
}

/** 仅允许站内相对路径，拒绝 //、/\ 开头及带协议的地址。 */

export const router = createRouter({
  history: createWebHistory(),
  routes: [
    { path: '/login', name: 'login', component: () => import('@/views/LoginView.vue'), meta: { title: '登录', public: true } },
    { path: '/setup', name: 'setup', component: () => import('@/views/SetupView.vue'), meta: { title: '初始化', public: true } },
    { path: '/', component: () => import('@/layouts/AppLayout.vue'), meta: { title: '' }, children: pages },
    { path: '/:pathMatch(.*)*', name: 'not-found', component: () => import('@/views/NotFoundView.vue'), meta: { title: '页面不存在', public: true } },
  ],
})

const navSeqByRoute = new WeakMap<object, number>()

router.beforeEach(async (to) => {
  const navSeq = beginRouteNavigation(to.fullPath)
  navSeqByRoute.set(to, navSeq)
  const session = useSessionStore()

  if (to.name === 'setup') {
    const initialized = await session.checkSetup()
    if (initialized === true) {
      return { name: 'login' }
    }
    return true
  }

  if (to.name === 'login') {
    if (session.status === 'unknown') {
      await session.load()
    }
    if (session.status === 'authenticated') {
      return sanitizeRedirect(to.query.redirect)
    }
    const initialized = await session.checkSetup()
    if (initialized === false) {
      return { name: 'setup' }
    }
    return true
  }

  if (to.meta.public) return true

  await session.load()
  if (session.status === 'anonymous') {
    const initialized = await session.checkSetup()
    if (initialized === false) {
      return { name: 'setup' }
    }
    return { name: 'login', query: { redirect: to.fullPath } }
  }
  return true
})

router.onError((err, to) => {
  const navSeq = (to && navSeqByRoute.get(to)) ?? getLatestRouteNavSeq()
  setRouteLoadError(navSeq, to?.fullPath ?? '/', err)
})

router.afterEach((to, _from, failure) => {
  if (failure) return
  const navSeq = navSeqByRoute.get(to)
  clearRouteLoadError(navSeq)
  document.title = to.meta.title ? `${to.meta.title} - ZFrp` : 'ZFrp'
})
