import { ApiError, type Schemas } from '@/api/client'

export type BackupItem = Schemas['Backup']
export type BackupTrigger = BackupItem['trigger']
export type BackupSchedule = Schemas['BackupSchedule']
export type BackupScheduleUpdate = Schemas['BackupScheduleUpdate']

export const MAX_RESTORE_BYTES = 1024 * 1024 * 1024 // 1 GiB

export const TRIGGER_META: Record<
  BackupTrigger,
  { label: string; tagType: 'default' | 'info' | 'warning' | 'success' | 'error' }
> = {
  manual: { label: '手动', tagType: 'info' },
  scheduled: { label: '定时', tagType: 'success' },
  pre_restore: { label: '恢复前', tagType: 'warning' },
  pre_migration: { label: '迁移前', tagType: 'warning' },
}

export function getBackupDownloadUrl(id: string): string {
  return `/api/v1/backups/${encodeURIComponent(id)}/download`
}

export function getUtf8ByteLength(text: string): number {
  return new TextEncoder().encode(text).length
}

export interface RestoreUploadPayload {
  adminPassword: string
  totpCode?: string
  passphrase: string
  file: File
}

export interface RestoreUploadProgress {
  loaded: number
  total: number
  percent: number
}

export interface RestoreAcceptedResult {
  message: string
}

export interface RestoreUploadTask {
  promise: Promise<RestoreAcceptedResult>
  abort: () => void
}

function parseErrorBody(raw: string): Partial<Schemas['ErrorResponse']['error']> {
  if (!raw) return {}
  try {
    const parsed = JSON.parse(raw) as Partial<Schemas['ErrorResponse']>
    return parsed?.error ?? {}
  } catch {
    return {}
  }
}

/**
 * 通过 XMLHttpRequest 提交恢复包，支持上传进度与手动取消。
 * 字段严格按 admin_password -> totp_code -> passphrase -> file 的顺序附加，确保 file 在最后。
 */
export function startRestoreUpload(
  payload: RestoreUploadPayload,
  options?: {
    onProgress?: (progress: RestoreUploadProgress) => void
    onUnauthorized?: () => void
  },
): RestoreUploadTask {
  const xhr = new XMLHttpRequest()
  let settled = false

  const promise = new Promise<RestoreAcceptedResult>((resolve, reject) => {
    const fail = (err: ApiError) => {
      if (settled) return
      settled = true
      reject(err)
    }

    xhr.open('POST', '/api/v1/backups/restore', true)
    xhr.withCredentials = true

    xhr.upload.onprogress = (event: ProgressEvent<EventTarget>) => {
      if (!event.lengthComputable || event.total <= 0) return
      const percent = Math.min(100, Math.max(0, Math.round((event.loaded / event.total) * 100)))
      options?.onProgress?.({
        loaded: event.loaded,
        total: event.total,
        percent,
      })
    }

    xhr.onload = () => {
      if (settled) return
      if (xhr.status >= 200 && xhr.status < 300) {
        settled = true
        let message = ''
        try {
          const parsed = JSON.parse(xhr.responseText || '{}') as { message?: string }
          message = parsed?.message ?? ''
        } catch {
          message = ''
        }
        resolve({ message })
        return
      }

      const detail = parseErrorBody(xhr.responseText)
      const err = new ApiError(xhr.status, detail)
      // 仅在明确为会话失效（401 unauthorized）时触发全局登出，避免把二次确认失败误判为会话过期。
      if (err.status === 401 && err.code === 'unauthorized') {
        options?.onUnauthorized?.()
      }
      fail(err)
    }

    xhr.onerror = () => {
      fail(
        new ApiError(0, {
          code: 'network_error',
          message: '上传过程中网络连接中断，请检查面板状态或重试',
        }),
      )
    }

    xhr.ontimeout = () => {
      fail(
        new ApiError(0, {
          code: 'request_timeout',
          message: '请求超时，请检查面板连接后重试',
        }),
      )
    }

    xhr.onabort = () => {
      fail(
        new ApiError(0, {
          code: 'upload_aborted',
          message: '已取消上传，当前面板数据未被修改',
        }),
      )
    }

    const formData = new FormData()
    formData.append('admin_password', payload.adminPassword)
    const trimmedTotp = payload.totpCode?.trim() ?? ''
    if (trimmedTotp.length > 0) {
      formData.append('totp_code', trimmedTotp)
    }
    formData.append('passphrase', payload.passphrase)
    formData.append('file', payload.file)

    xhr.send(formData)
  })

  return {
    promise,
    abort: () => {
      if (!settled) {
        xhr.abort()
      }
    },
  }
}

export function isDiskSpaceError(err: unknown): boolean {
  if (!(err instanceof ApiError)) return false
  if (err.status === 507) return true
  const msg = `${err.code} ${err.message}`.toLowerCase()
  return (
    msg.includes('no space') ||
    msg.includes('enospc') ||
    msg.includes('disk') ||
    msg.includes('磁盘') ||
    msg.includes('空间不足')
  )
}

export interface HealthProbeState {
  elapsedMs: number
  attempts: number
  sawDowntime: boolean
  phaseText: string
}

export interface PollRecoveryOptions {
  timeoutMs?: number
  intervalMs?: number
  initialDelayMs?: number
  signal?: AbortSignal
  onTick?: (state: HealthProbeState) => void
}

export type PollRecoveryOutcome = 'recovered' | 'timeout' | 'aborted'

async function fetchWithTimeout(url: string, timeoutMs: number, parentSignal?: AbortSignal): Promise<Response> {
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), timeoutMs)
  const onParentAbort = () => controller.abort()
  parentSignal?.addEventListener('abort', onParentAbort, { once: true })
  try {
    return await fetch(url, {
      method: 'GET',
      cache: 'no-store',
      credentials: 'same-origin',
      signal: controller.signal,
    })
  } finally {
    clearTimeout(timer)
    parentSignal?.removeEventListener('abort', onParentAbort)
  }
}

function sleep(ms: number, signal?: AbortSignal): Promise<boolean> {
  if (signal?.aborted) return Promise.resolve(false)
  return new Promise((resolve) => {
    const timer = setTimeout(() => {
      signal?.removeEventListener('abort', onAbort)
      resolve(true)
    }, ms)
    const onAbort = () => {
      clearTimeout(timer)
      resolve(false)
    }
    signal?.addEventListener('abort', onAbort, { once: true })
  })
}

/**
 * 恢复触发重启后轮询面板健康接口（优先 /readyz，必要时回退 /healthz），
 * 并结合旧会话失效探测判断新进程是否已经接管服务。
 */
export async function pollPanelRecovery(options?: PollRecoveryOptions): Promise<PollRecoveryOutcome> {
  const timeoutMs = options?.timeoutMs ?? 90_000
  const intervalMs = options?.intervalMs ?? 1_500
  const initialDelayMs = options?.initialDelayMs ?? 1_000
  const signal = options?.signal

  const startedAt = Date.now()
  let attempts = 0
  let sawDowntime = false
  let readyPath = '/readyz'

  const emitTick = (phaseText: string) => {
    options?.onTick?.({
      elapsedMs: Date.now() - startedAt,
      attempts,
      sawDowntime,
      phaseText,
    })
  }

  emitTick('正在等待面板关闭旧服务…')
  if (!(await sleep(initialDelayMs, signal))) {
    return 'aborted'
  }

  while (!signal?.aborted) {
    const elapsed = Date.now() - startedAt
    if (elapsed >= timeoutMs) {
      return 'timeout'
    }

    attempts += 1
    let healthy = false

    try {
      let res = await fetchWithTimeout(readyPath, 3000, signal)
      if (res.status === 404 && readyPath === '/readyz') {
        readyPath = '/healthz'
        res = await fetchWithTimeout(readyPath, 3000, signal)
      }
      if (res.ok) {
        healthy = true
      } else {
        sawDowntime = true
      }
    } catch {
      if (signal?.aborted) return 'aborted'
      sawDowntime = true
    }

    if (healthy) {
      if (sawDowntime) {
        emitTick('面板服务已重新启动，准备跳转登录页…')
        return 'recovered'
      }

      // 若重启极快未捕捉到断连窗口，通过 /auth/me 确认旧会话已随新库生效而失效
      try {
        const meRes = await fetchWithTimeout('/api/v1/auth/me', 3000, signal)
        if (meRes.status === 401) {
          emitTick('新数据已生效，会话已重置，准备跳转登录页…')
          return 'recovered'
        }
        emitTick('正在等待旧进程完成退出并切换到恢复后的数据…')
      } catch {
        if (signal?.aborted) return 'aborted'
        sawDowntime = true
        emitTick('面板正在重启中，正在等待恢复…')
      }
    } else {
      emitTick(sawDowntime ? '面板正在重启中，等待服务就绪…' : '等待服务响应…')
    }

    if (Date.now() - startedAt >= timeoutMs) {
      return 'timeout'
    }

    if (!(await sleep(intervalMs, signal))) {
      return 'aborted'
    }
  }

  return 'aborted'
}
