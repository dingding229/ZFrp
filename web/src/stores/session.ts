import { defineStore } from 'pinia'
import { ref } from 'vue'
import { api, ApiError, unwrap, type Schemas } from '@/api/client'

/** unavailable 表示暂时无法判断登录状态，例如接口未实现或网络错误。 */
type Status = 'unknown' | 'authenticated' | 'anonymous' | 'unavailable'

export const useSessionStore = defineStore('session', () => {
  const status = ref<Status>('unknown')
  const me = ref<Schemas['Me'] | null>(null)
  const error = ref('')

  async function load() {
    if (status.value === 'authenticated') return
    try {
      me.value = await unwrap(api.GET('/auth/me'))
      status.value = 'authenticated'
      error.value = ''
    } catch (e) {
      me.value = null
      status.value = e instanceof ApiError && e.status === 401 ? 'anonymous' : 'unavailable'
      error.value = e instanceof Error ? e.message : String(e)
    }
  }

  return { status, me, error, load }
})
