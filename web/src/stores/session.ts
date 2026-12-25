import { defineStore } from 'pinia'
import { ref } from 'vue'
import { api, ApiError, createTimeoutSignal, unwrap, type Schemas } from '@/api/client'
import { useRealtimeStore } from '@/api/realtime'

/** unavailable 表示暂时无法判断登录状态，例如接口未实现、超时或网络错误。 */
type Status = 'unknown' | 'authenticated' | 'anonymous' | 'unavailable'

export const useSessionStore = defineStore('session', () => {
  const status = ref<Status>('unknown')
  const me = ref<Schemas['Me'] | null>(null)
  const initialized = ref<boolean | null>(null)
  const loading = ref(false)
  const error = ref('')

  async function load(force = false) {
    if (!force && status.value === 'authenticated') return
    loading.value = true
    const { signal, cleanup } = createTimeoutSignal()
    try {
      me.value = await unwrap(api.GET('/auth/me', { signal }), { skipUnauthorizedRedirect: true })
      status.value = 'authenticated'
      initialized.value = true
      error.value = ''
    } catch (e) {
      me.value = null
      status.value = e instanceof ApiError && e.status === 401 ? 'anonymous' : 'unavailable'
      error.value = e instanceof Error ? e.message : String(e)
    } finally {
      cleanup()
      loading.value = false
    }
  }

  async function checkSetup(force = false): Promise<boolean | null> {
    if (!force && initialized.value !== null) return initialized.value
    const { signal, cleanup } = createTimeoutSignal()
    try {
      const res = await unwrap(api.GET('/auth/setup', { signal }), {
        skipUnauthorizedRedirect: true,
      })
      initialized.value = res.initialized
      return res.initialized
    } catch {
      return null
    } finally {
      cleanup()
    }
  }

  function setAuthenticated(user: Schemas['Me']) {
    me.value = user
    status.value = 'authenticated'
    initialized.value = true
    error.value = ''
  }

  function clearSession() {
    me.value = null
    status.value = 'anonymous'
    error.value = ''
    useRealtimeStore().disconnect()
  }

  async function logout() {
    try {
      await unwrap(api.POST('/auth/logout'), { skipUnauthorizedRedirect: true })
    } catch {
      // 无论接口返回如何，本地状态均退出登录
    } finally {
      clearSession()
    }
  }

  return {
    status,
    me,
    initialized,
    loading,
    error,
    load,
    checkSetup,
    setAuthenticated,
    clearSession,
    logout,
  }
})
