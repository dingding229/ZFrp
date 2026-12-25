import { onMounted, onUnmounted, ref } from 'vue'

const MOBILE_QUERY = '(max-width: 767px)'

/** 响应式视口判断：宽度 < 768px 视为手机端。 */
export function useViewport() {
  const isMobile = ref(
    typeof window !== 'undefined' ? window.matchMedia(MOBILE_QUERY).matches : false,
  )

  let mq: MediaQueryList | null = null
  const onChange = (event: MediaQueryListEvent) => {
    isMobile.value = event.matches
  }

  onMounted(() => {
    mq = window.matchMedia(MOBILE_QUERY)
    isMobile.value = mq.matches
    mq.addEventListener('change', onChange)
  })

  onUnmounted(() => {
    mq?.removeEventListener('change', onChange)
  })

  return { isMobile }
}
