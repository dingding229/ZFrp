import { ref } from 'vue'

export interface RouteLoadErrorState {
  targetPath: string
  message: string
}

/** 当前路由懒加载失败状态；导航成功后清除，避免自动刷新丢失当前页草稿。 */
export const routeLoadError = ref<RouteLoadErrorState | null>(null)

export function setRouteLoadError(targetPath: string, error: unknown): void {
  const rawMessage = error instanceof Error ? error.message : String(error ?? '')
  const isChunkFailure =
    /dynamically imported module|loading chunk|failed to fetch|importing a module script failed/i.test(
      rawMessage,
    )
  routeLoadError.value = {
    targetPath: targetPath || '/',
    message: isChunkFailure
      ? '目标页面模块加载失败（可能面板已升级或网络暂时中断），已保留当前页面内容。'
      : '目标页面打开失败，已保留当前页面内容，请重试或刷新页面。',
  }
}

export function clearRouteLoadError(): void {
  routeLoadError.value = null
}
