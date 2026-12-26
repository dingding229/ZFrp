import { api, ApiError, unwrap, type Schemas } from '@/api/client'
import type { operations } from '@/api/schema'
import {
  fetchAllPaginatedNodes,
  IMPORT_CONFIRM_TIMEOUT_MS,
  IMPORT_LIST_PREVIEW_TIMEOUT_MS,
  IMPORT_NODES_MAX_PAGES,
  IMPORT_NODES_PAGE_SIZE,
  type PaginatedNodesResult,
  validateConfigImportCreatedResponse,
  validateConfigImportPreviewResponse,
} from './importLogic'

export type ImportNodeItem = Schemas['Node']
export type ImportFrpsItem = Schemas['Frps']

export type ConfigImportFormat = NonNullable<Schemas['ConfigImportRequest']['format']>
export type ConfigImportKind = NonNullable<Schemas['ConfigImportRequest']['kind']>
export type ConfigImportRequest = Schemas['ConfigImportRequest']
export type ConfigImportPreview = Schemas['ConfigImportPreview']
export type ConfigImportIssue = Schemas['ConfigImportIssue']
export type ConfigImportCreated = Schemas['ConfigImportCreated']
export type ConfigImportTunnelItem = ConfigImportPreview['tunnels'][number]

export class ConfigImportRejectedError extends Error {
  readonly status: number
  readonly code: string
  readonly requestId: string
  readonly issues: ConfigImportIssue[]
  readonly fields: Array<{ field: string; message: string }>

  constructor(
    base: ApiError,
    issues: ConfigImportIssue[],
  ) {
    super(base.message)
    this.name = 'ConfigImportRejectedError'
    this.status = base.status
    this.code = base.code
    this.requestId = base.requestId
    this.issues = issues
    this.fields = base.fields
  }
}

function createLinkedTimeoutSignal(
  timeoutMs: number,
  externalSignal?: AbortSignal,
): {
  signal: AbortSignal
  didTimeout: () => boolean
  cleanup: () => void
} {
  const controller = new AbortController()
  let timedOut = false
  let timer: ReturnType<typeof setTimeout> | null = null

  const onExternalAbort = () => {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
    controller.abort()
  }

  if (externalSignal) {
    if (externalSignal.aborted) {
      controller.abort()
      return {
        signal: controller.signal,
        didTimeout: () => false,
        cleanup: () => {},
      }
    }
    externalSignal.addEventListener('abort', onExternalAbort, { once: true })
  }

  timer = setTimeout(() => {
    timer = null
    timedOut = true
    controller.abort()
  }, timeoutMs)

  return {
    signal: controller.signal,
    didTimeout: () => timedOut,
    cleanup: () => {
      if (timer !== null) {
        clearTimeout(timer)
        timer = null
      }
      externalSignal?.removeEventListener('abort', onExternalAbort)
    },
  }
}

export async function listImportNodes(
  externalSignal?: AbortSignal,
): Promise<PaginatedNodesResult<ImportNodeItem>> {
  const { signal, didTimeout, cleanup } = createLinkedTimeoutSignal(
    IMPORT_LIST_PREVIEW_TIMEOUT_MS,
    externalSignal,
  )
  try {
    return await fetchAllPaginatedNodes(
      (page, pageSize) =>
        unwrap(
          api.GET('/nodes', {
            params: {
              query: {
                page,
                page_size: pageSize,
              },
            },
            signal,
          }),
        ),
      {
        pageSize: IMPORT_NODES_PAGE_SIZE,
        maxPages: IMPORT_NODES_MAX_PAGES,
      },
    )
  } catch (err) {
    if (externalSignal?.aborted) {
      throw new DOMException('Aborted', 'AbortError')
    }
    if (didTimeout()) {
      throw new ApiError(0, {
        code: 'request_timeout',
        message: '加载设备列表超时（30 秒），请重试',
      }, err)
    }
    if (err instanceof ApiError) throw err
    const obj = err && typeof err === 'object' ? (err as { status?: number; code?: string; message?: string }) : null
    if (obj?.code === 'invalid_response') {
      throw new ApiError(obj.status ?? 200, { code: 'invalid_response', message: obj.message }, err)
    }
    throw err
  } finally {
    cleanup()
  }
}

export async function listImportFrps(externalSignal?: AbortSignal): Promise<ImportFrpsItem[]> {
  const { signal, didTimeout, cleanup } = createLinkedTimeoutSignal(
    IMPORT_LIST_PREVIEW_TIMEOUT_MS,
    externalSignal,
  )
  try {
    const data = await unwrap(api.GET('/frps', { signal }))
    if (!data || typeof data !== 'object' || !Array.isArray(data.items)) {
      throw new ApiError(200, {
        code: 'invalid_response',
        message: 'frps 列表响应格式无效，请重试',
      })
    }
    return data.items
  } catch (err) {
    if (externalSignal?.aborted) {
      throw new DOMException('Aborted', 'AbortError')
    }
    if (didTimeout()) {
      throw new ApiError(0, {
        code: 'request_timeout',
        message: '加载 frps 列表超时（30 秒），请重试',
      }, err)
    }
    throw err
  } finally {
    cleanup()
  }
}

async function runWithImportRequest<T>(
  exec: (signal: AbortSignal) => Promise<{ data?: T; error?: unknown; response: Response }>,
  options: {
    timeoutMs: number
    timeoutMessage: string
    externalSignal?: AbortSignal
    validateSuccess?: (status: number, data: unknown) => T
  },
): Promise<T> {
  const { signal, didTimeout, cleanup } = createLinkedTimeoutSignal(
    options.timeoutMs,
    options.externalSignal,
  )
  let capturedIssues: ConfigImportIssue[] = []
  let capturedStatus = 0

  const requestPromise = (async () => {
    const res = await exec(signal)
    capturedStatus = res.response.status
    const errBody = res.error as Partial<Schemas['ConfigImportRejected']> | undefined
    if (errBody?.error && 'issues' in errBody.error && Array.isArray(errBody.error.issues)) {
      capturedIssues = errBody.error.issues
    }
    return res
  })()

  try {
    const data = await unwrap(requestPromise)
    return options.validateSuccess ? options.validateSuccess(capturedStatus, data) : data
  } catch (err) {
    if (options.externalSignal?.aborted && !didTimeout()) {
      throw new DOMException('Aborted', 'AbortError')
    }
    if (didTimeout()) {
      throw new ApiError(0, {
        code: 'request_timeout',
        message: options.timeoutMessage,
      }, err)
    }
    if (
      err instanceof ApiError &&
      capturedIssues.length > 0 &&
      !(capturedStatus >= 500 && capturedStatus <= 599)
    ) {
      throw new ConfigImportRejectedError(err, capturedIssues)
    }
    if (err instanceof ApiError) throw err
    const obj = err && typeof err === 'object' ? (err as { status?: number; code?: string; message?: string }) : null
    if (obj?.code === 'invalid_response') {
      throw new ApiError(obj.status ?? capturedStatus, {
        code: 'invalid_response',
        message: obj.message,
      }, err)
    }
    throw err
  } finally {
    cleanup()
  }
}

export async function previewConfigImport(
  body: ConfigImportRequest,
  signal?: AbortSignal,
): Promise<ConfigImportPreview> {
  return runWithImportRequest(
    (reqSignal) =>
      api.POST('/config-import/preview', {
        body,
        signal: reqSignal,
      }),
    {
      timeoutMs: IMPORT_LIST_PREVIEW_TIMEOUT_MS,
      timeoutMessage: '配置预览请求超时（30 秒），请重试',
      externalSignal: signal,
      validateSuccess: (status, data) => validateConfigImportPreviewResponse(status, data),
    },
  )
}

export async function confirmConfigImport(
  body: ConfigImportRequest & { node_id: string },
  signal?: AbortSignal,
): Promise<ConfigImportCreated> {
  type ConfirmBody = NonNullable<
    operations['confirmConfigImport']['requestBody']
  >['content']['application/json']
  return runWithImportRequest(
    (reqSignal) =>
      api.POST('/config-import/confirm', {
        body: body as unknown as ConfirmBody,
        signal: reqSignal,
      }),
    {
      timeoutMs: IMPORT_CONFIRM_TIMEOUT_MS,
      timeoutMessage: '导入确认等待超过 60 秒（结果待确认），请勿直接重试，先前往列表核对是否已创建。',
      externalSignal: signal,
      validateSuccess: (status, data) => validateConfigImportCreatedResponse(status, data),
    },
  )
}
