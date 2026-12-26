export const UPLOAD_TRANSFER_TIMEOUT_MS = 16 * 60 * 1000 // 上传传输阶段上限 16 分钟（容纳 15 分钟读取窗口）
export const SERVER_PROCESSING_TIMEOUT_MS = 20 * 60 * 1000 // 上传结束后重新计时 20 分钟等待服务端校验与安全备份
export const MAX_RESTORE_REQUEST_BYTES = 1024 * 1024 * 1024 // 1 GiB 请求体总上限
export const MULTIPART_OVERHEAD_RESERVE_BYTES = 64 * 1024 // 为字段边界与凭证字段预留空间

export interface TimerScheduler {
  setTimeout: (fn: () => void, ms: number) => unknown
  clearTimeout: (handle: unknown) => void
}

export interface TwoStageTimeoutController {
  startTransfer: (onTimeout: () => void) => void
  onUploadFinished: (onTimeout: () => void) => void
  clear: () => void
}

/**
 * 分两段独立计时：传输阶段 16 分钟；上传结束后清掉传输计时器并重新计时 20 分钟。
 */
export function createTwoStageTimeout(
  scheduler: TimerScheduler,
  transferMs = UPLOAD_TRANSFER_TIMEOUT_MS,
  processingMs = SERVER_PROCESSING_TIMEOUT_MS,
): TwoStageTimeoutController {
  let transferHandle: unknown = null
  let processingHandle: unknown = null

  const clear = () => {
    if (transferHandle !== null) {
      scheduler.clearTimeout(transferHandle)
      transferHandle = null
    }
    if (processingHandle !== null) {
      scheduler.clearTimeout(processingHandle)
      processingHandle = null
    }
  }

  return {
    startTransfer(onTimeout) {
      clear()
      transferHandle = scheduler.setTimeout(() => {
        transferHandle = null
        onTimeout()
      }, transferMs)
    },
    onUploadFinished(onTimeout) {
      if (transferHandle !== null) {
        scheduler.clearTimeout(transferHandle)
        transferHandle = null
      }
      if (processingHandle !== null) {
        scheduler.clearTimeout(processingHandle)
      }
      processingHandle = scheduler.setTimeout(() => {
        processingHandle = null
        onTimeout()
      }, processingMs)
    },
    clear,
  }
}

export type UploadStage =
  | 'idle'
  | 'transferring'
  | 'awaiting_server'
  | 'accepted'
  | 'aborted_before_upload_end'
  | 'outcome_uncertain'
  | 'failed_definitive'

export interface RestoreSubmissionTracker {
  stage: UploadStage
  uploadFinished: boolean
  has202: boolean
}

export interface RestoreHttpResponse {
  status: number
  contentType: string
  requestIdHeader: string | null
  bodyText: string
}

export interface VerifiedZfrpError {
  verified: true
  code: string
  message: string
  requestId: string
  fields: Array<{ field: string; code: string; message: string }>
}

export interface UnverifiedErrorResponse {
  verified: false
}

export type ZfrpErrorVerification = VerifiedZfrpError | UnverifiedErrorResponse

/**
 * 核对响应是否确定来自 ZFrp：必须是 JSON、包含非空 error.code 与非空 error.request_id，
 * 且 error.request_id 与 X-Request-Id 响应头完全一致。
 */
export function verifyZfrpErrorResponse(input: RestoreHttpResponse): ZfrpErrorVerification {
  if (!isJsonContentType(input.contentType)) return { verified: false }
  const headerReqId = (input.requestIdHeader ?? '').trim()
  if (!headerReqId) return { verified: false }

  const obj = tryParseJsonObject(input.bodyText)
  if (!obj) return { verified: false }

  const errRaw = obj.error
  if (errRaw === null || typeof errRaw !== 'object' || Array.isArray(errRaw)) {
    return { verified: false }
  }
  const errObj = errRaw as Record<string, unknown>

  const code = typeof errObj.code === 'string' ? errObj.code.trim() : ''
  const message = typeof errObj.message === 'string' ? errObj.message : ''
  const bodyReqId = typeof errObj.request_id === 'string' ? errObj.request_id.trim() : ''

  if (!code || !bodyReqId || bodyReqId !== headerReqId) {
    return { verified: false }
  }

  const fields: Array<{ field: string; code: string; message: string }> = []
  if (Array.isArray(errObj.fields)) {
    for (const item of errObj.fields) {
      if (item !== null && typeof item === 'object' && !Array.isArray(item)) {
        const f = item as Record<string, unknown>
        if (typeof f.field === 'string' && typeof f.message === 'string') {
          fields.push({
            field: f.field,
            code: typeof f.code === 'string' ? f.code : '',
            message: f.message,
          })
        }
      }
    }
  }

  return {
    verified: true,
    code,
    message: message || `请求失败（HTTP ${input.status}）`,
    requestId: bodyReqId,
    fields,
  }
}

/**
 * 核对错误码是否可能发生在恢复已发布（publishRestoreWithSync 重命名）之后：
 * 面板在发布点之后唯一可能经中间件吐出的错误为 panic 恢复的 500 internal_error。
 */
export function isPostPublishAmbiguousError(status: number, code: string): boolean {
  return status === 500 && code === 'internal_error'
}

export function createUploadTracker(): RestoreSubmissionTracker {
  return {
    stage: 'transferring',
    uploadFinished: false,
    has202: false,
  }
}

export function markUploadFinished(tracker: RestoreSubmissionTracker): RestoreSubmissionTracker {
  tracker.uploadFinished = true
  if (tracker.stage === 'transferring') {
    tracker.stage = 'awaiting_server'
  }
  return tracker
}

export function markUploadAborted(tracker: RestoreSubmissionTracker): UploadStage {
  if (tracker.has202) return tracker.stage
  if (!tracker.uploadFinished) {
    tracker.stage = 'aborted_before_upload_end'
  } else {
    tracker.stage = 'outcome_uncertain'
  }
  return tracker.stage
}

export function markUploadNetworkFailure(tracker: RestoreSubmissionTracker): UploadStage {
  if (tracker.has202) return tracker.stage
  tracker.stage = 'outcome_uncertain'
  return tracker.stage
}

export function resolveUploadHttpOutcome(
  tracker: RestoreSubmissionTracker,
  res: RestoreHttpResponse,
): { stage: UploadStage; verifiedError: VerifiedZfrpError | null } {
  if (res.status === 202) {
    tracker.has202 = true
    tracker.stage = 'accepted'
    return { stage: 'accepted', verifiedError: null }
  }

  const check = verifyZfrpErrorResponse(res)
  if (!check.verified) {
    tracker.stage = 'outcome_uncertain'
    return { stage: 'outcome_uncertain', verifiedError: null }
  }

  if (tracker.uploadFinished && isPostPublishAmbiguousError(res.status, check.code)) {
    tracker.stage = 'outcome_uncertain'
    return { stage: 'outcome_uncertain', verifiedError: check }
  }

  tracker.stage = 'failed_definitive'
  return { stage: 'failed_definitive', verifiedError: check }
}

export interface ProbeHttpResponse {
  status: number
  contentType: string
  requestIdHeader: string | null
  bodyText: string
}

export interface ProbeNetworkFailure {
  networkError: true
}

export type ProbeInput = ProbeHttpResponse | ProbeNetworkFailure

export type ReadyProbeKind = 'zfrp_ready' | 'zfrp_not_ready' | 'proxy_or_down'
export type AuthProbeKind = 'zfrp_session_valid' | 'zfrp_session_rejected' | 'indeterminate'

function isJsonContentType(contentType: string): boolean {
  return contentType.toLowerCase().includes('application/json')
}

function tryParseJsonObject(bodyText: string): Record<string, unknown> | null {
  if (!bodyText) return null
  try {
    const parsed: unknown = JSON.parse(bodyText)
    if (parsed !== null && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>
    }
    return null
  } catch {
    return null
  }
}

export function classifyReadyResponse(input: ProbeInput): ReadyProbeKind {
  if ('networkError' in input) return 'proxy_or_down'
  if (!isJsonContentType(input.contentType)) return 'proxy_or_down'
  const obj = tryParseJsonObject(input.bodyText)
  if (!obj) return 'proxy_or_down'

  if (input.status === 200) {
    const statusVal = obj.status
    if (statusVal === 'ready' || statusVal === 'ok') {
      return 'zfrp_ready'
    }
    return 'proxy_or_down'
  }

  if (input.status === 503) {
    const check = verifyZfrpErrorResponse(input)
    if (check.verified && check.code === 'not_ready') {
      return 'zfrp_not_ready'
    }
  }

  return 'proxy_or_down'
}

export function classifyAuthMeResponse(input: ProbeInput): AuthProbeKind {
  if ('networkError' in input) return 'indeterminate'
  if (!isJsonContentType(input.contentType)) return 'indeterminate'
  const obj = tryParseJsonObject(input.bodyText)
  if (!obj) return 'indeterminate'

  if (input.status === 200) {
    if (typeof obj.username === 'string' && typeof obj.totp_enabled === 'boolean') {
      return 'zfrp_session_valid'
    }
    return 'indeterminate'
  }

  if (input.status === 401) {
    // 与规则 B/E 一致：只有 JSON 错误体 request_id 非空且与 X-Request-Id 响应头一致才认作 ZFrp 401
    const check = verifyZfrpErrorResponse(input)
    if (check.verified && check.code === 'unauthorized') {
      return 'zfrp_session_rejected'
    }
    return 'indeterminate'
  }

  return 'indeterminate'
}

export type RecoveryOutcome =
  | 'polling'
  | 'recovered'
  | 'session_still_valid'
  | 'connected_unverified'
  | 'probe_timeout'
  | 'probe_auth_indeterminate'
  | 'uncertain_timeout'

export interface RecoveryEvaluation {
  outcome: RecoveryOutcome
  shouldLogout: boolean
}

export interface RecoveryEvaluator {
  has202: boolean
  totalAttempts: number
  sawUnreachable: boolean
  sawZfrpReady: boolean
  sawValidSession: boolean
  sawProxyOrInvalidAuth: boolean
  lastReadyKind: ReadyProbeKind | null
  lastAuthKind: AuthProbeKind | null
}

export function createRecoveryEvaluator(has202: boolean): RecoveryEvaluator {
  return {
    has202,
    totalAttempts: 0,
    sawUnreachable: false,
    sawZfrpReady: false,
    sawValidSession: false,
    sawProxyOrInvalidAuth: false,
    lastReadyKind: null,
    lastAuthKind: null,
  }
}

export function evaluateRecoveryStep(
  state: RecoveryEvaluator,
  readyKind: ReadyProbeKind,
  authKind: AuthProbeKind | null,
): RecoveryEvaluation {
  state.totalAttempts += 1
  state.lastReadyKind = readyKind
  if (authKind !== null) {
    state.lastAuthKind = authKind
  }

  if (readyKind !== 'zfrp_ready') {
    state.sawUnreachable = true
    return { outcome: 'polling', shouldLogout: false }
  }

  state.sawZfrpReady = true

  // 规则 F：没有 202 时，无论探测到什么都只显示“无法确认恢复是否执行”和核实办法，绝不自动登出
  if (!state.has202) {
    if (authKind === 'indeterminate') {
      state.sawProxyOrInvalidAuth = true
    } else if (authKind === 'zfrp_session_valid') {
      state.sawValidSession = true
    }
    return { outcome: 'connected_unverified', shouldLogout: false }
  }

  // 规则 E：收到 202 后不再依赖“看到过停机”
  if (authKind === 'zfrp_session_rejected') {
    // 不自动登出跳转，提示“面板已连通，旧登录已失效，请重新登录并核对数据”，由用户手动点击去登录
    return { outcome: 'recovered', shouldLogout: false }
  }

  if (authKind === 'zfrp_session_valid') {
    // 旧会话仍有效：继续探测，不提前下结论
    state.sawValidSession = true
    return { outcome: 'polling', shouldLogout: false }
  }

  // 代理 401、502、格式不符：只算暂时连不上/不可核实，继续探测
  state.sawProxyOrInvalidAuth = true
  return { outcome: 'polling', shouldLogout: false }
}

export function resolveRecoveryTimeout(state: RecoveryEvaluator): RecoveryEvaluation {
  if (!state.has202) {
    return { outcome: 'uncertain_timeout', shouldLogout: false }
  }
  if (state.lastReadyKind === 'zfrp_ready' && state.lastAuthKind === 'zfrp_session_valid') {
    return { outcome: 'session_still_valid', shouldLogout: false }
  }
  if (state.lastReadyKind === 'zfrp_ready' && state.lastAuthKind === 'indeterminate') {
    return { outcome: 'probe_auth_indeterminate', shouldLogout: false }
  }
  return { outcome: 'probe_timeout', shouldLogout: false }
}
