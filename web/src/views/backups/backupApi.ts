import { ApiError, type Schemas } from '@/api/client'
import {
  classifyAuthMeResponse,
  classifyReadyResponse,
  createRecoveryEvaluator,
  createUploadTracker,
  evaluateRecoveryStep,
  markUploadAborted,
  markUploadFinished,
  markUploadHttpResponse,
  markUploadNetworkFailure,
  resolveRecoveryTimeout,
  RESTORE_UPLOAD_TIMEOUT_MS,
  type AuthProbeKind,
  type ProbeInput,
  type ReadyProbeKind,
  type RecoveryOutcome,
  type UploadStage,
} from './restoreState'

export type BackupItem = Schemas['Backup']
export type BackupTrigger = BackupItem['trigger']
export type BackupSchedule = Schemas['BackupSchedule']
export type BackupScheduleUpdate = Schemas['BackupScheduleUpdate']

export {
  MAX_RESTORE_REQUEST_BYTES,
  MULTIPART_OVERHEAD_RESERVE_BYTES,
  RESTORE_UPLOAD_TIMEOUT_MS,
  type RecoveryOutcome,
  type UploadStage,
} from './restoreState'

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

/**
 * 将后端备份状态与 error 字段转为清晰说明，区分「能否下载」与「能否直接恢复」：
 * 除正在运行外均可尝试下载，同时向运维人员说明原口令、原主密钥、文件损坏或缺失的区别。
 */
export function describeBackupError(row: BackupItem): {
  text: string
  downloadHint: string
} {
  if (row.status === 'running') {
    return {
      text: row.error || '备份正在生成中，完成后可下载',
      downloadHint: '生成中暂不可下载',
    }
  }
  if (row.status === 'succeeded' && !row.error) {
    return { text: '—', downloadHint: '' }
  }

  switch (row.error) {
    case 'archive_needs_passphrase':
      return {
        text: '缺少核验收据，无法自动校验可用性；仍可下载离线检查，或重新上传并提供原加密口令恢复。',
        downloadHint: '可下载，恢复需原口令',
      }
    case 'local_archive_unavailable':
      return {
        text: '此本机归档使用了历史主密钥加密，当前密钥无法直接打开；仍可下载，配合生成时的原主密钥可离线恢复。',
        downloadHint: '可下载，恢复需原主密钥',
      }
    case 'archive_damaged':
      return {
        text: '归档文件头或校验和损坏，直接恢复可能失败；仍可下载用于离线排查。',
        downloadHint: '可下载排查，文件可能已损坏',
      }
    case 'archive_missing':
      return {
        text: '服务器备份目录中找不到该文件，无法直接恢复（尝试下载将返回文件缺失）。',
        downloadHint: '文件缺失，下载可能返回 404',
      }
    case 'archive_unavailable':
      return {
        text: '归档文件权限异常或暂不可读取，尝试下载可能失败，请检查数据卷文件权限。',
        downloadHint: '权限或读取异常，下载可能失败',
      }
    default:
      return {
        text: row.error || '备份未完成或生成失败（仍可尝试下载已保留的归档用于排查）',
        downloadHint: '备份状态异常，可尝试下载排查',
      }
  }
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

export class RestoreSubmissionError extends Error {
  readonly stage: UploadStage
  readonly apiError: ApiError

  constructor(stage: UploadStage, apiError: ApiError) {
    super(apiError.message)
    this.name = 'RestoreSubmissionError'
    this.stage = stage
    this.apiError = apiError
  }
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
 * 通过 XMLHttpRequest 提交恢复包，支持上传进度、真实传输完成事件、超时控制与取消。
 * 字段严格按 admin_password -> totp_code -> passphrase -> file 的顺序附加，确保 file 在最后。
 */
export function startRestoreUpload(
  payload: RestoreUploadPayload,
  options?: {
    timeoutMs?: number
    onProgress?: (progress: RestoreUploadProgress) => void
    onStageChange?: (stage: UploadStage) => void
    onUnauthorized?: () => void
  },
): RestoreUploadTask {
  const xhr = new XMLHttpRequest()
  const tracker = createUploadTracker()
  let settled = false

  const promise = new Promise<RestoreAcceptedResult>((resolve, reject) => {
    const fail = (stage: UploadStage, err: ApiError) => {
      if (settled) return
      settled = true
      reject(new RestoreSubmissionError(stage, err))
    }

    xhr.open('POST', '/api/v1/backups/restore', true)
    xhr.withCredentials = true
    xhr.timeout = options?.timeoutMs ?? RESTORE_UPLOAD_TIMEOUT_MS

    xhr.upload.onprogress = (event: ProgressEvent<EventTarget>) => {
      if (!event.lengthComputable || event.total <= 0) return
      const percent = Math.min(100, Math.max(0, Math.round((event.loaded / event.total) * 100)))
      options?.onProgress?.({
        loaded: event.loaded,
        total: event.total,
        percent,
      })
    }

    // 使用真实的上传结束事件作为「传输中」与「已发完等待服务器」边界
    xhr.upload.onload = () => {
      markUploadFinished(tracker)
      options?.onStageChange?.(tracker.stage)
    }

    xhr.onload = () => {
      if (settled) return
      const nextStage = markUploadHttpResponse(tracker, xhr.status)
      options?.onStageChange?.(nextStage)

      if (nextStage === 'accepted') {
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

      if (nextStage === 'outcome_uncertain') {
        fail(
          'outcome_uncertain',
          new ApiError(xhr.status, {
            code: 'proxy_uncertain',
            message: `网关返回 HTTP ${xhr.status}，面板可能正在处理恢复或已重启，结果待确认`,
          }),
        )
        return
      }

      const detail = parseErrorBody(xhr.responseText)
      const err = new ApiError(xhr.status, detail)
      // 仅在明确为 ZFrp 自己的会话失效（401 unauthorized）时触发全局登出，避免把二次确认失败误判为会话过期。
      if (err.status === 401 && err.code === 'unauthorized') {
        options?.onUnauthorized?.()
      }
      fail('failed_definitive', err)
    }

    xhr.onerror = () => {
      const stage = markUploadNetworkFailure(tracker)
      options?.onStageChange?.(stage)
      fail(
        stage,
        new ApiError(0, {
          code: 'network_error',
          message: '上传或等待响应期间连接中断，无法确认服务端是否已受理恢复，请先核实面板状态',
        }),
      )
    }

    xhr.ontimeout = () => {
      const stage = markUploadNetworkFailure(tracker)
      options?.onStageChange?.(stage)
      fail(
        stage,
        new ApiError(0, {
          code: 'request_timeout',
          message: '等待服务端响应超时（已超过客户端等待上限），服务端可能仍在校验或已触发重启，请先核实面板状态',
        }),
      )
    }

    xhr.onabort = () => {
      const stage = markUploadAborted(tracker)
      options?.onStageChange?.(stage)
      if (stage === 'aborted_before_upload_end') {
        fail(
          stage,
          new ApiError(0, {
            code: 'upload_aborted_early',
            message: '已在数据发送完成前取消上传，当前面板数据未被修改',
          }),
        )
      } else {
        fail(
          stage,
          new ApiError(0, {
            code: 'upload_aborted_after_send',
            message: '备份文件已发送完成，停止等待响应不代表服务端中止处理，结果待确认',
          }),
        )
      }
    }

    const formData = new FormData()
    formData.append('admin_password', payload.adminPassword)
    const trimmedTotp = payload.totpCode?.trim() ?? ''
    if (trimmedTotp.length > 0) {
      formData.append('totp_code', trimmedTotp)
    }
    formData.append('passphrase', payload.passphrase)
    formData.append('file', payload.file)

    options?.onStageChange?.(tracker.stage)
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
  lastReadyKind: ReadyProbeKind | null
  lastAuthKind: AuthProbeKind | null
  phaseText: string
}

export interface PollRecoveryOptions {
  has202: boolean
  timeoutMs?: number
  intervalMs?: number
  initialDelayMs?: number
  signal?: AbortSignal
  onTick?: (state: HealthProbeState) => void
}

export type PollRecoveryResult = RecoveryOutcome | 'aborted'

async function fetchProbeInput(
  url: string,
  timeoutMs: number,
  parentSignal?: AbortSignal,
): Promise<ProbeInput> {
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), timeoutMs)
  const onParentAbort = () => controller.abort()
  parentSignal?.addEventListener('abort', onParentAbort, { once: true })
  try {
    const res = await fetch(url, {
      method: 'GET',
      cache: 'no-store',
      credentials: 'same-origin',
      signal: controller.signal,
    })
    const contentType = res.headers.get('content-type') ?? ''
    const bodyText = await res.text()
    return {
      status: res.status,
      contentType,
      bodyText,
    }
  } catch {
    return { networkError: true }
  } finally {
    clearTimeout(timer)
    parentSignal?.removeEventListener('abort', onParentAbort)
  }
}

function sleep(ms: number, signal?: AbortSignal): Promise<boolean> {
  if (ms <= 0) return Promise.resolve(!signal?.aborted)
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
 * 轮询 ZFrp 的 /readyz 与 /api/v1/auth/me（识别 JSON 结构以排除代理 401/502 干扰）。
 * 仅当确认收到 202、观察到重启停机且 ZFrp 自己返回 401 unauthorized 时才判定恢复生效。
 */
export async function pollPanelRecovery(options: PollRecoveryOptions): Promise<PollRecoveryResult> {
  const timeoutMs = options.timeoutMs ?? 90_000
  const intervalMs = options.intervalMs ?? 1_500
  const initialDelayMs = options.initialDelayMs ?? (options.has202 ? 250 : 0)
  const signal = options.signal

  const evaluator = createRecoveryEvaluator(options.has202)
  const startedAt = Date.now()
  let attempts = 0

  const emitTick = (phaseText: string) => {
    options.onTick?.({
      elapsedMs: Date.now() - startedAt,
      attempts,
      sawDowntime: evaluator.sawDowntime,
      lastReadyKind: evaluator.lastReadyKind,
      lastAuthKind: evaluator.lastAuthKind,
      phaseText,
    })
  }

  emitTick(options.has202 ? '已收到 202 受理响应，正在检测面板重启…' : '正在核实面板连通状态…')
  if (!(await sleep(initialDelayMs, signal))) {
    return 'aborted'
  }

  while (!signal?.aborted) {
    const elapsed = Date.now() - startedAt
    if (elapsed >= timeoutMs) {
      return resolveRecoveryTimeout(evaluator).outcome
    }

    attempts += 1
    const readyRes = await fetchProbeInput('/readyz', 3000, signal)
    if (signal?.aborted) return 'aborted'
    const readyKind = classifyReadyResponse(readyRes)

    let authKind: AuthProbeKind | null = null
    if (readyKind === 'zfrp_ready') {
      const authRes = await fetchProbeInput('/api/v1/auth/me', 3000, signal)
      if (signal?.aborted) return 'aborted'
      authKind = classifyAuthMeResponse(authRes)
    }

    const evaluation = evaluateRecoveryStep(evaluator, readyKind, authKind)

    if (evaluation.outcome === 'recovered') {
      emitTick('面板已完成重启且原会话已被 ZFrp 拒绝，请重新登录')
      return 'recovered'
    }
    if (evaluation.outcome === 'session_still_valid') {
      emitTick('检测到面板已重启，但原会话仍然有效，恢复可能未生效')
      return 'session_still_valid'
    }
    if (evaluation.outcome === 'connected_unverified') {
      emitTick('面板已连通，但此前未收到 202 受理确认，无法确认恢复是否执行')
      return 'connected_unverified'
    }

    if (readyKind !== 'zfrp_ready') {
      emitTick('面板暂不可用或正在重启，等待 ZFrp /readyz 恢复就绪…')
    } else if (!evaluator.sawDowntime) {
      emitTick('旧服务仍在响应，等待面板关闭旧进程并重启…')
    } else {
      emitTick('面板已就绪，正在向 ZFrp 核对原会话状态（忽略代理错误）…')
    }

    if (Date.now() - startedAt >= timeoutMs) {
      return resolveRecoveryTimeout(evaluator).outcome
    }

    if (!(await sleep(intervalMs, signal))) {
      return 'aborted'
    }
  }

  return 'aborted'
}
