import createClient from 'openapi-fetch'
import type { components, paths } from './schema'

export type Schemas = components['schemas']
export type FieldError = Schemas['FieldError']

/** 接口错误。按 code 判断类型，message 可直接显示。 */
export class ApiError extends Error {
  readonly status: number
  readonly code: string
  readonly fields: FieldError[]
  readonly requestId: string

  constructor(status: number, detail: Partial<Schemas['ErrorResponse']['error']>, cause?: unknown) {
    super(detail.message ?? `请求失败（HTTP ${status}）`, { cause })
    this.name = 'ApiError'
    this.status = status
    this.code = detail.code ?? 'invalid_response'
    this.fields = detail.fields ?? []
    this.requestId = detail.request_id ?? ''
  }
}

export const PROBE_TIMEOUT_MS = 8000

/** 创建带超时的 AbortSignal；调用方需在 finally 中调用 cleanup()。 */
export function createTimeoutSignal(timeoutMs = PROBE_TIMEOUT_MS): {
  signal: AbortSignal
  cleanup: () => void
} {
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), timeoutMs)
  return {
    signal: controller.signal,
    cleanup: () => clearTimeout(timer),
  }
}

export interface UnwrapOptions {
  /** 设为 true 时不触发全局 401 跳转（如登录页或会话探测）。 */
  skipUnauthorizedRedirect?: boolean
}

let unauthorizedHandler: (() => void) | null = null

/** 注册全局 401 处理函数（通常由应用入口注册以清除会话并跳转登录）。 */
export function setUnauthorizedHandler(handler: (() => void) | null): void {
  unauthorizedHandler = handler
}

function isAuthProbeUrl(url: string): boolean {
  if (!url) return false
  try {
    const pathname = new URL(url, window.location.origin).pathname
    return (
      pathname.endsWith('/api/v1/auth/me') ||
      pathname.endsWith('/api/v1/auth/login') ||
      pathname.endsWith('/api/v1/auth/setup')
    )
  } catch {
    return false
  }
}

/** 由 api/openapi.yaml 生成类型的客户端。用法：await unwrap(api.GET('/nodes')) */
export const api = createClient<paths>({ baseUrl: '/api/v1', credentials: 'same-origin' })

/** 取出成功结果；失败时抛出 ApiError。status 为 0 表示没有收到有效响应。 */
export async function unwrap<T>(
  request: Promise<{ data?: T; error?: unknown; response: Response }>,
  options?: UnwrapOptions,
): Promise<T> {
  let result
  try {
    result = await request
  } catch (cause) {
    const isTimeout =
      cause instanceof DOMException && (cause.name === 'AbortError' || cause.name === 'TimeoutError')
    throw new ApiError(
      0,
      isTimeout
        ? { code: 'request_timeout', message: '请求超时，请检查面板连接后重试' }
        : { code: 'network_error', message: '无法连接面板，请检查网络' },
      cause,
    )
  }
  if (!result.response.ok) {
    // 反向代理返回的错误页不是约定的 JSON 结构。
    const body = result.error as Partial<Schemas['ErrorResponse']> | undefined
    const err = new ApiError(result.response.status, body?.error ?? {})
    // 仅在明确为会话失效（401 unauthorized）时触发全局跳转，避免将密码错误等误判为会话过期。
    if (
      err.status === 401 &&
      err.code === 'unauthorized' &&
      !options?.skipUnauthorizedRedirect &&
      !isAuthProbeUrl(result.response.url)
    ) {
      unauthorizedHandler?.()
    }
    throw err
  }
  return result.data as T
}

export function isApiError(err: unknown): err is ApiError {
  return err instanceof ApiError
}

export function isNotImplemented(err: unknown): boolean {
  return err instanceof ApiError && (err.status === 501 || err.code === 'not_implemented')
}

export function isUnauthorized(err: unknown): boolean {
  return err instanceof ApiError && err.status === 401 && err.code === 'unauthorized'
}

export function getErrorMessage(err: unknown, fallback = '操作失败，请稍后重试'): string {
  if (err instanceof ApiError) return err.message
  if (err instanceof Error && err.message) return err.message
  if (typeof err === 'string' && err) return err
  return fallback
}

/** 将 ApiError.fields 映射为 { [field]: message } 以便表单定位。 */
export function getFieldErrors(err: unknown): Record<string, string> {
  if (!(err instanceof ApiError)) return {}
  const map: Record<string, string> = {}
  for (const item of err.fields) {
    if (item.field && !map[item.field]) {
      map[item.field] = item.message
    }
  }
  return map
}
