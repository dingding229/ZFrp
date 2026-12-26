import { createRouter, createWebHistory } from 'vue-router'
import { useSessionStore } from '@/stores/session'
import { pages, type NavGroup } from './pages'
import { clearRouteLoadError, setRouteLoadError } from './routeLoadState'

declare module 'vue-router' {
  interface RouteMeta {
    title: string
    public?: boolean
    group?: NavGroup
  }
}

/** 仅允许站内相对路径，拒绝 //、/\ 开头及带协议的地址。 */
export function sanitizeRedirect(raw: unknown): string {
  if (typeof raw !== 'string') return '/'
  const trimmed = raw.trim()
  if (!trimmed.startsWith('/') || trimmed.startsWith('//') || trimmed.startsWith('/\\')) {
    return '/'
  }
  if (/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(trimmed)) {
    return '/'
  }
  try {
    const parsed = new URL(trimmed, 'https://zfrp.invalid')
    if (parsed.origin !== 'https://zfrp.invalid') return '/'
    const normalized = `${parsed.pathname}${parsed.search}${parsed.hash}`
    if (!normalized.startsWith('/') || normalized.startsWith('//') || normalized.startsWith('/\\')) {
      return '/'
    }
    return normalized
  } catch {
    return '/'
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
  setRouteLoadError(to?.fullPath ?? '/', err)
})

router.afterEach((to) => {
  clearRouteLoadError()
  document.title = to.meta.title ? `${to.meta.title} - ZFrp` : 'ZFrp'
})
