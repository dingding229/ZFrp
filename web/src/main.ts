import { createPinia } from 'pinia'
import { createApp } from 'vue'
import { installDynamicImportRetry } from './utils/retryDynamicImport'
import { setUnauthorizedHandler } from './api/client'
import { useRealtimeStore } from './api/realtime'
import { isUnauthorizedRedirectSuspended } from './api/unauthorizedGuard'
import App from './App.vue'
import { router } from './router'
import { useSessionStore } from './stores/session'
import './styles/main.css'

installDynamicImportRetry()

const pinia = createPinia()
const app = createApp(App).use(pinia).use(router)

const session = useSessionStore(pinia)
const realtime = useRealtimeStore(pinia)

function handleUnauthorized() {
  if (isUnauthorizedRedirectSuspended()) return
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
