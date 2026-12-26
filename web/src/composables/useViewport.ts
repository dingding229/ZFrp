import { inject, onMounted, onUnmounted, provide, ref, type InjectionKey, type Ref } from 'vue'

const MOBILE_QUERY = '(max-width: 767px)'
const SIDEBAR_COLLAPSED_KEY: InjectionKey<Ref<boolean>> = Symbol('zfrp-sidebar-collapsed')

/** 提供主布局侧边栏折叠状态，供需要随内容区宽度重新同步状态的组件订阅。 */
export function provideSidebarCollapsed(collapsed: Ref<boolean>) {
  provide(SIDEBAR_COLLAPSED_KEY, collapsed)
}

/** 订阅主布局侧边栏折叠状态。 */
export function useSidebarCollapsed(): Ref<boolean> {
  return inject(SIDEBAR_COLLAPSED_KEY, ref(false))
}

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
