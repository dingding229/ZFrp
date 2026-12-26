export const RESTORE_UPLOAD_TIMEOUT_MS = 20 * 60 * 1000 // 容纳 15 分钟上传窗口及后续校验与恢复前自动备份
export const MAX_RESTORE_REQUEST_BYTES = 1024 * 1024 * 1024 // 1 GiB 请求体总上限
export const MULTIPART_OVERHEAD_RESERVE_BYTES = 64 * 1024 // 为字段边界与凭证字段预留空间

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

export function markUploadHttpResponse(
  tracker: RestoreSubmissionTracker,
  status: number,
): UploadStage {
  if (status === 202) {
    tracker.has202 = true
    tracker.stage = 'accepted'
    return tracker.stage
  }
  if (status === 502 || status === 504 || status === 0) {
    tracker.stage = 'outcome_uncertain'
    return tracker.stage
  }
  tracker.stage = 'failed_definitive'
  return tracker.stage
}

export interface ProbeHttpResponse {
  status: number
  contentType: string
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
    const err = obj.error
    if (err !== null && typeof err === 'object' && !Array.isArray(err)) {
      if ((err as Record<string, unknown>).code === 'not_ready') {
        return 'zfrp_not_ready'
      }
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
    const err = obj.error
    if (err !== null && typeof err === 'object' && !Array.isArray(err)) {
      if ((err as Record<string, unknown>).code === 'unauthorized') {
        return 'zfrp_session_rejected'
      }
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
  | 'restart_timeout'
  | 'restart_auth_indeterminate'
  | 'uncertain_timeout'

export interface RecoveryEvaluation {
  outcome: RecoveryOutcome
  shouldLogout: boolean
}

export interface RecoveryEvaluator {
  has202: boolean
  sawDowntime: boolean
  lastReadyKind: ReadyProbeKind | null
  lastAuthKind: AuthProbeKind | null
}

export function createRecoveryEvaluator(has202: boolean): RecoveryEvaluator {
  return {
    has202,
    sawDowntime: false,
    lastReadyKind: null,
    lastAuthKind: null,
  }
}

export function evaluateRecoveryStep(
  state: RecoveryEvaluator,
  readyKind: ReadyProbeKind,
  authKind: AuthProbeKind | null,
): RecoveryEvaluation {
  state.lastReadyKind = readyKind
  if (authKind !== null) {
    state.lastAuthKind = authKind
  }

  if (readyKind !== 'zfrp_ready') {
    state.sawDowntime = true
    return { outcome: 'polling', shouldLogout: false }
  }

  // 未收到 202：即使经历过断连重连，也绝不能宣告恢复成功或自动登出
  if (!state.has202) {
    return { outcome: 'connected_unverified', shouldLogout: false }
  }

  // 已收到 202，但尚未观察到服务重启窗口，继续等待旧进程退出
  if (!state.sawDowntime) {
    return { outcome: 'polling', shouldLogout: false }
  }

  if (authKind === 'zfrp_session_rejected') {
    return { outcome: 'recovered', shouldLogout: true }
  }

  if (authKind === 'zfrp_session_valid') {
    return { outcome: 'session_still_valid', shouldLogout: false }
  }

  // 代理返回 401/502 等非 ZFrp 响应时，不能作为恢复结果证据
  return { outcome: 'polling', shouldLogout: false }
}

export function resolveRecoveryTimeout(state: RecoveryEvaluator): RecoveryEvaluation {
  if (!state.has202) {
    return { outcome: 'uncertain_timeout', shouldLogout: false }
  }
  if (state.sawDowntime && state.lastReadyKind === 'zfrp_ready' && state.lastAuthKind === 'indeterminate') {
    return { outcome: 'restart_auth_indeterminate', shouldLogout: false }
  }
  return { outcome: 'restart_timeout', shouldLogout: false }
}
