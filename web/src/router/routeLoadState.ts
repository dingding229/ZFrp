import { ref } from 'vue'
import { hasActiveUnsavedDraft } from '@/utils/draftGuard'
import { sanitizeRedirect } from '@/utils/redirect'

export interface RouteLoadErrorState {
  navSeq: number
  targetPath: string
  message: string
  retryExhausted: boolean
  hasDraft: boolean
}

let latestNavSeq = 0
let retryInFlightTarget: string | null = null

/** 当前路由懒加载失败状态；导航成功后清除，避免自动刷新丢失当前页草稿。 */
export const routeLoadError = ref<RouteLoadErrorState | null>(null)

export function beginRouteNavigation(rawTargetPath?: string): number {
  latestNavSeq += 1
  if (rawTargetPath !== undefined && retryInFlightTarget !== null) {
    if (sanitizeRedirect(rawTargetPath) !== retryInFlightTarget) {
      retryInFlightTarget = null
    }
  }
  return latestNavSeq
}

export function getLatestRouteNavSeq(): number {
  return latestNavSeq
}

export function markRouteRetryAttempt(targetPath: string): void {
  retryInFlightTarget = sanitizeRedirect(targetPath)
}

export function isRouteRetryTarget(targetPath: string): boolean {
  return retryInFlightTarget !== null && retryInFlightTarget === sanitizeRedirect(targetPath)
}

export function setRouteLoadError(navSeq: number, rawTargetPath: string, error: unknown): void {
  // 丢弃迟到的旧导航失败结果，避免污染已切换成功或新发起的目标页面
  if (navSeq !== latestNavSeq) return

  const safeTarget = sanitizeRedirect(rawTargetPath)
  const retryExhausted = retryInFlightTarget !== null && retryInFlightTarget === safeTarget
  retryInFlightTarget = null
  const hasDraft = hasActiveUnsavedDraft()

  const rawMessage = error instanceof Error ? error.message : String(error ?? '')
  const isChunkFailure =
    /dynamically imported module|loading chunk|failed to fetch|importing a module script failed/i.test(
      rawMessage,
    )

  let message: string
  if (retryExhausted) {
    message = hasDraft
      ? '原地重试仍失败，请刷新页面以加载最新资源。注意：当前页面有未提交内容，刷新页面会丢失这些内容，请确认后再刷新。'
      : '原地重试仍失败，请刷新页面以获取最新面板资源。'
  } else if (isChunkFailure) {
    message = '目标页面模块加载失败（可能面板已升级或网络暂时中断），已保留当前页面内容。'
  } else {
    message = '目标页面打开失败，已保留当前页面内容，请先尝试重试打开或刷新页面。'
  }

  routeLoadError.value = {
    navSeq,
    targetPath: safeTarget,
    message,
    retryExhausted,
    hasDraft,
  }
}

/** 仅隐藏当前错误提示，保留同一目标的一次原地重试记账。 */
export function hideRouteLoadError(navSeq?: number): void {
  if (navSeq !== undefined && navSeq !== latestNavSeq) return
  routeLoadError.value = null
}

/** 导航成功、切换目标或用户手动关闭错误栏时，同时清除当前错误与重试记账。 */
export function clearRouteLoadError(navSeq?: number): void {
  if (navSeq !== undefined && navSeq !== latestNavSeq) return
  retryInFlightTarget = null
  routeLoadError.value = null
}
