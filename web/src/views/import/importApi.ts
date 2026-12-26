import { api, ApiError, unwrap, type Schemas } from '@/api/client'
import type { operations } from '@/api/schema'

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

export async function listImportNodes(): Promise<ImportNodeItem[]> {
  const pageSize = 100
  const allItems: ImportNodeItem[] = []
  for (let page = 1; page <= 100; page += 1) {
    const data = await unwrap(
      api.GET('/nodes', {
        params: {
          query: {
            page,
            page_size: pageSize,
          },
        },
      }),
    )
    allItems.push(...data.items)
    if (allItems.length >= data.total || data.items.length < pageSize) {
      break
    }
  }
  return allItems
}

export async function listImportFrps(): Promise<ImportFrpsItem[]> {
  const data = await unwrap(api.GET('/frps'))
  return data.items
}

async function runWithRejectedIssues<T>(
  exec: () => Promise<{ data?: T; error?: unknown; response: Response }>,
  signal?: AbortSignal,
): Promise<T> {
  let capturedIssues: ConfigImportIssue[] = []

  const requestPromise = (async () => {
    const res = await exec()
    const errBody = res.error as Partial<Schemas['ConfigImportRejected']> | undefined
    if (errBody?.error && 'issues' in errBody.error && Array.isArray(errBody.error.issues)) {
      capturedIssues = errBody.error.issues
    }
    return res
  })()

  try {
    return await unwrap(requestPromise)
  } catch (err) {
    if (signal?.aborted) {
      throw new DOMException('Aborted', 'AbortError')
    }
    if (err instanceof ApiError && capturedIssues.length > 0) {
      throw new ConfigImportRejectedError(err, capturedIssues)
    }
    throw err
  }
}

export async function previewConfigImport(
  body: ConfigImportRequest,
  signal?: AbortSignal,
): Promise<ConfigImportPreview> {
  return runWithRejectedIssues(
    () =>
      api.POST('/config-import/preview', {
        body,
        signal,
      }),
    signal,
  )
}

export async function confirmConfigImport(
  body: ConfigImportRequest & { node_id: string },
  signal?: AbortSignal,
): Promise<ConfigImportCreated> {
  type ConfirmBody = NonNullable<
    operations['confirmConfigImport']['requestBody']
  >['content']['application/json']
  return runWithRejectedIssues(
    () =>
      api.POST('/config-import/confirm', {
        body: body as unknown as ConfirmBody,
        signal,
      }),
    signal,
  )
}
