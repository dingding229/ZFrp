import { createPinia } from 'pinia'
import { createApp } from 'vue'
import { setUnauthorizedHandler } from './api/client'
import { useRealtimeStore } from './api/realtime'
import App from './App.vue'
import { router } from './router'
import { useSessionStore } from './stores/session'
import './styles/main.css'

const pinia = createPinia()
const app = createApp(App).use(pinia).use(router)

const session = useSessionStore(pinia)
const realtime = useRealtimeStore(pinia)

let unauthorizedRedirectSuspended = false

/** 暂停/恢复全局 401 自动登出与跳转（供备份恢复等高风险流程防止中途跳转）。 */
export function setUnauthorizedRedirectSuspended(suspended: boolean): void {
  unauthorizedRedirectSuspended = suspended
}

function handleUnauthorized() {
  if (unauthorizedRedirectSuspended) return
  session.clearSession()
  const current = router.currentRoute.value
  if (current.name === 'login' || current.name === 'setup') return
  void router.replace({
    name: 'login',
    query: { redirect: current.fullPath },
  })
}

setUnauthorizedHandler(handleUnauthorized)
realtime.setUnauthorizedHandler(handleUnauthorized)

app.mount('#app')
