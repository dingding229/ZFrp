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

/** 由 api/openapi.yaml 生成类型的客户端。用法：await unwrap(api.GET('/nodes')) */
export const api = createClient<paths>({ baseUrl: '/api/v1', credentials: 'same-origin' })

/** 取出成功结果；失败时抛出 ApiError。status 为 0 表示没有收到有效响应。 */
export async function unwrap<T>(request: Promise<{ data?: T; error?: unknown; response: Response }>): Promise<T> {
  let result
  try {
    result = await request
  } catch (cause) {
    throw new ApiError(0, { code: 'network_error', message: '无法连接面板，请检查网络' }, cause)
  }
  if (!result.response.ok) {
    // 反向代理返回的错误页不是约定的 JSON 结构。
    const body = result.error as Partial<Schemas['ErrorResponse']> | undefined
    throw new ApiError(result.response.status, body?.error ?? {})
  }
  return result.data as T
}
