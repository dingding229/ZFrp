import { ApiError, type Schemas } from '@/api/client'
import {
  classifyAuthMeResponse,
  classifyReadyResponse,
  createRecoveryEvaluator,
  createTwoStageTimeout,
  createUploadTracker,
  evaluateRecoveryStep,
  markUploadAborted,
  markUploadFinished,
  markUploadNetworkFailure,
  resolveRecoveryTimeout,
  resolveUploadHttpOutcome,
  SERVER_PROCESSING_TIMEOUT_MS,
  UPLOAD_TRANSFER_TIMEOUT_MS,
  type AuthProbeKind,
  type ProbeInput,
  type ReadyProbeKind,
  type RecoveryEvaluator,
  type RecoveryOutcome,
  type TimerScheduler,
  type UploadStage,
} from './restoreState'

export type BackupItem = Schemas['Backup']
export type BackupTrigger = BackupItem['trigger']
export type BackupSchedule = Schemas['BackupSchedule']
export type BackupScheduleUpdate = Schemas['BackupScheduleUpdate']

export {
  MAX_RESTORE_REQUEST_BYTES,
  MULTIPART_OVERHEAD_RESERVE_BYTES,
  SERVER_PROCESSING_TIMEOUT_MS,
  UPLOAD_TRANSFER_TIMEOUT_MS,
  type RecoveryEvaluator,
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
 * 除正在运行外均可尝试下载，同时向运维人员说明可能需要原口令、原主密钥、文件可能已损坏或缺失的区别。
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
        text: '此本机归档可能使用了历史主密钥加密或当前密钥无法打开；仍可下载，配合生成时的原主密钥可离线恢复。',
        downloadHint: '可下载，恢复可能需原主密钥',
      }
    case 'archive_damaged':
      return {
        text: '归档文件头或校验和未通过，文件可能已损坏，直接恢复可能失败；仍可下载用于离线排查。',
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
    case 'insufficient_space':
      return {
        text: '服务器磁盘空间不足，未能完成归档（insufficient_space）；仍可尝试下载检查或清理磁盘后重试。',
        downloadHint: '空间不足导致失败，可尝试下载排查',
      }
    case 'permission_denied':
    case 'backup_directory_permissions':
      return {
        text: `备份目录或文件权限不符合私有安全要求（${row.error}），请检查服务器目录归属与权限设置。`,
        downloadHint: '权限异常，下载或写入可能失败',
      }
    case 'database_too_large':
      return {
        text: '面板数据库体积超出归档封装上限（database_too_large），请清理历史审计/日志数据后重试。',
        downloadHint: '备份超出上限，可尝试下载排查',
      }
    case 'schedule_key_unavailable':
      return {
        text: '当前主密钥无法解密已保存的定时备份口令（schedule_key_unavailable），请重新配置定时备份口令。',
        downloadHint: '口令密钥不可用，可尝试下载旧归档',
      }
    case 'restore_validation_timeout':
      return {
        text: '恢复前或恢复包校验超时（restore_validation_timeout），请检查磁盘 I/O 与面板日志。',
        downloadHint: '校验超时，可尝试下载排查',
      }
    case 'interrupted':
      return {
        text: '备份执行期间面板重启或进程中断（interrupted），归档未完成，请重新创建备份。',
        downloadHint: '任务已中断，请勿用于恢复',
      }
    case 'key_unavailable':
      return {
        text: '备份所需的加密主密钥不可用或未就绪（key_unavailable），请检查面板数据目录与密钥状态。',
        downloadHint: '密钥不可用，可尝试下载排查',
      }
    case 'deadline_exceeded':
      return {
        text: '备份执行超出服务端时间限制被中止（deadline_exceeded），请检查磁盘读写性能与数据库体积。',
        downloadHint: '执行超时，归档可能不完整',
      }
    case 'backup_io_failed':
      return {
        text: '写入或校验备份目录时发生存储 I/O 错误（backup_io_failed），请检查服务器磁盘健康与可用空间。',
        downloadHint: '存储读写失败，下载可能异常',
      }
    default: {
      if (!row.error) {
        return {
          text: '备份未完成或生成失败（仍可尝试下载已保留的归档用于排查）',
          downloadHint: '备份状态异常，可尝试下载排查',
        }
      }
      const hasChinese = /[\u4e00-\u9fff]/.test(row.error)
      return {
        text: hasChinese
          ? row.error
          : `备份未能正常完成，出现未识别的异常（原代码：${row.error}）；仍可尝试下载排查或查看面板日志。`,
        downloadHint: '备份状态异常，可尝试下载排查',
      }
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

export type { TimerScheduler } from './restoreState'

const DEFAULT_SCHEDULER: TimerScheduler = {
  setTimeout: (fn, ms) => globalThis.setTimeout(fn, ms),
  clearTimeout: (handle) => globalThis.clearTimeout(handle as ReturnType<typeof setTimeout>),
}

/**
 * 通过 XMLHttpRequest 提交恢复包，分两段独立计时（传输阶段 16 分钟，传完等待服务器阶段重新计时 20 分钟），
 * 不设置单一的 xhr.timeout，也不触发任何自动登出或跳转。
 * 字段严格按 admin_password -> totp_code -> passphrase -> file 顺序附加，确保 file 在最后。
 */
export function startRestoreUpload(
  payload: RestoreUploadPayload,
  options?: {
    transferTimeoutMs?: number
    processingTimeoutMs?: number
    scheduler?: TimerScheduler
    onProgress?: (progress: RestoreUploadProgress) => void
    onStageChange?: (stage: UploadStage) => void
  },
): RestoreUploadTask {
  const xhr = new XMLHttpRequest()
  const scheduler = options?.scheduler ?? DEFAULT_SCHEDULER
  const transferTimeoutMs = options?.transferTimeoutMs ?? UPLOAD_TRANSFER_TIMEOUT_MS
  const processingTimeoutMs = options?.processingTimeoutMs ?? SERVER_PROCESSING_TIMEOUT_MS

  const tracker = createUploadTracker()
  let settled = false
  let timeoutReason: 'upload_transfer_timeout' | 'server_processing_timeout' | null = null
  const stageTimers = createTwoStageTimeout(scheduler, transferTimeoutMs, processingTimeoutMs)

  const promise = new Promise<RestoreAcceptedResult>((resolve, reject) => {
    const fail = (stage: UploadStage, err: ApiError) => {
      if (settled) return
      settled = true
      stageTimers.clear()
      reject(new RestoreSubmissionError(stage, err))
    }

    xhr.open('POST', '/api/v1/backups/restore', true)
    xhr.withCredentials = true

    xhr.upload.onprogress = (event) => {
      if (!event.lengthComputable || event.total <= 0) return
      const percent = Math.min(100, Math.max(0, Math.round((event.loaded / event.total) * 100)))
      options?.onProgress?.({
        loaded: event.loaded,
        total: event.total,
        percent,
      })
    }

    // 真实上传结束事件：停止上传阶段计时器，重新启动 20 分钟服务端处理阶段计时器
    xhr.upload.onload = () => {
      if (settled) return
      markUploadFinished(tracker)
      options?.onStageChange?.(tracker.stage)

      stageTimers.onUploadFinished(() => {
        if (settled) return
        timeoutReason = 'server_processing_timeout'
        xhr.abort()
      })
    }

    xhr.onload = () => {
      if (settled) return
      stageTimers.clear()

      const { stage: nextStage, verifiedError } = resolveUploadHttpOutcome(tracker, {
        status: xhr.status,
        contentType: xhr.getResponseHeader('content-type') ?? '',
        requestIdHeader: xhr.getResponseHeader('x-request-id'),
        bodyText: xhr.responseText ?? '',
      })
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
        const fallbackMsg = verifiedError
          ? `${verifiedError.message}（错误发生在上传完成后，无法排除恢复已发布，结果待确认）`
          : `收到非可验证的响应（HTTP ${xhr.status}），无法确认服务端是否已受理恢复，结果待确认`
        fail(
          'outcome_uncertain',
          new ApiError(xhr.status, {
            code: verifiedError?.code ?? 'unverified_response',
            message: fallbackMsg,
            request_id: verifiedError?.requestId ?? '',
          }),
        )
        return
      }

      const err = new ApiError(xhr.status, {
        code: verifiedError?.code ?? 'unknown_error',
        message: verifiedError?.message ?? `请求失败（HTTP ${xhr.status}）`,
        request_id: verifiedError?.requestId ?? '',
        fields: verifiedError?.fields ?? [],
      })
      fail('failed_definitive', err)
    }

    xhr.onerror = () => {
      const stage = markUploadNetworkFailure(tracker)
      options?.onStageChange?.(stage)
      fail(
        stage,
        new ApiError(0, {
          code: 'network_error',
          message: '上传或等待响应期间连接中断，无法确认服务端是否已受理恢复，结果待确认',
        }),
      )
    }

    xhr.onabort = () => {
      if (timeoutReason === 'upload_transfer_timeout') {
        const stage = markUploadNetworkFailure(tracker)
        options?.onStageChange?.(stage)
        fail(
          stage,
          new ApiError(0, {
            code: 'upload_transfer_timeout',
            message: '备份上传阶段已超过 16 分钟客户端等待上限，停止等待响应，结果待确认',
          }),
        )
        return
      }

      if (timeoutReason === 'server_processing_timeout') {
        const stage = markUploadNetworkFailure(tracker)
        options?.onStageChange?.(stage)
        fail(
          stage,
          new ApiError(0, {
            code: 'server_processing_timeout',
            message: '文件已传完，等待服务端校验与安全备份处理已超过 20 分钟上限，结果待确认',
          }),
        )
        return
      }

      const stage = markUploadAborted(tracker)
      options?.onStageChange?.(stage)
      if (stage === 'aborted_before_upload_end') {
        fail(
          stage,
          new ApiError(0, {
            code: 'upload_aborted_early',
            message: '已在数据传输完成前取消上传，当前面板数据未被修改',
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
    stageTimers.startTransfer(() => {
      if (settled) return
      timeoutReason = 'upload_transfer_timeout'
      xhr.abort()
    })

    try {
      xhr.send(formData)
    } catch (sendErr) {
      const stage = markUploadNetworkFailure(tracker)
      options?.onStageChange?.(stage)
      const message =
        sendErr instanceof Error && sendErr.message
          ? `发送恢复请求失败：${sendErr.message}`
          : '发送恢复请求失败，结果待确认'
      fail(
        stage,
        new ApiError(0, {
          code: 'send_failed',
          message,
        }),
      )
    }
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
  totalAttempts: number
  sawUnreachable: boolean
  sawZfrpReady: boolean
  sawValidSession: boolean
  sawProxyOrInvalidAuth: boolean
  lastReadyKind: ReadyProbeKind | null
  lastAuthKind: AuthProbeKind | null
  phaseText: string
}

export interface PollRecoveryOptions {
  has202: boolean
  evaluator?: RecoveryEvaluator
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
    const requestIdHeader = res.headers.get('x-request-id')
    const bodyText = await res.text()
    return {
      status: res.status,
      contentType,
      requestIdHeader,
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
 * 轮询 ZFrp 的 /readyz 与 /api/v1/auth/me（按 JSON 结构与 X-Request-Id 头核对来源，排除代理 401/502 干扰）。
 * 支持传入已有的 evaluator 以在手动「继续探测」时保留之前的观察记录。
 */
export async function pollPanelRecovery(options: PollRecoveryOptions): Promise<PollRecoveryResult> {
  const timeoutMs = options.timeoutMs ?? 90_000
  const intervalMs = options.intervalMs ?? 1_500
  const initialDelayMs = options.initialDelayMs ?? (options.has202 ? 250 : 0)
  const signal = options.signal

  const evaluator = options.evaluator ?? createRecoveryEvaluator(options.has202)
  const startedAt = Date.now()

  const emitTick = (phaseText: string) => {
    options.onTick?.({
      elapsedMs: Date.now() - startedAt,
      totalAttempts: evaluator.totalAttempts,
      sawUnreachable: evaluator.sawUnreachable,
      sawZfrpReady: evaluator.sawZfrpReady,
      sawValidSession: evaluator.sawValidSession,
      sawProxyOrInvalidAuth: evaluator.sawProxyOrInvalidAuth,
      lastReadyKind: evaluator.lastReadyKind,
      lastAuthKind: evaluator.lastAuthKind,
      phaseText,
    })
  }

  emitTick(
    options.has202
      ? '已收到 202 受理响应，正在向面板核对连通与会话状态…'
      : '正在核实面板连通状态…',
  )
  if (!(await sleep(initialDelayMs, signal))) {
    return 'aborted'
  }

  while (!signal?.aborted) {
    if (Date.now() - startedAt >= timeoutMs) {
      return resolveRecoveryTimeout(evaluator).outcome
    }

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
      emitTick('面板已连通，旧登录已失效，请重新登录并核对数据')
      return 'recovered'
    }
    if (evaluation.outcome === 'connected_unverified') {
      emitTick('面板已连通，但未收到 202 受理确认，无法确认恢复是否执行')
      return 'connected_unverified'
    }

    if (readyKind !== 'zfrp_ready') {
      emitTick('暂时连不上 ZFrp 面板（可能正在切换或代理返回异常），继续探测…')
    } else if (authKind === 'zfrp_session_valid') {
      emitTick('面板有响应但旧会话仍有效，继续探测等待切换或时限到期…')
    } else {
      emitTick('面板就绪，但会话核对收到非 ZFrp 响应（视为暂时不可核实），继续探测…')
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
