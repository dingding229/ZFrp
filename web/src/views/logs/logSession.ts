/**
 * 独立日志会话状态机（不依赖 Vue 与网络）。
 *
 * 设计模型：
 * 1. 实时窗口：window（连续行）+ pending（断档后收到的实时行）+ dirtySeq/cleanSeq（不完整计数）。
 *    - 只有收到 subscribed 且连接正常时才发起快照请求，同一会话最多 1 个在途快照请求。
 *    - 两次快照至少间隔 1s，连续不完整/失败时指数退避至 10s；连接确认后的首次或手动重试不等待。
 * 2. 查看历史（独立列表）：拥有自己的 lines / cursor / inFlight，与实时窗口互不干扰；
 *    断线、重订阅、resync 均不影响历史列表与历史翻页请求。
 * 3. 暂停：仅冻结显示快照，底层实时窗口继续更新并累计新增行数。
 */

export interface SessionLogLine {
  id: string
  time?: string | null
  level?: string | null
  text: string
}

export interface SessionLogChunk {
  lines: SessionLogLine[]
  dropped: number
}

export interface SessionLogDisplayLine {
  kind: 'line'
  key: string
  lineId: string
  time: string | null
  timeText: string
  level: string
  normalizedLevel: string
  text: string
}

export interface SessionLogGapItem {
  kind: 'gap'
  key: string
  text: string
}

export type LogDisplayItem = SessionLogDisplayLine | SessionLogGapItem

export type SubState = 'idle' | 'waiting_confirm' | 'subscribed' | 'timed_out' | 'sub_error'
export type ViewMode = 'live' | 'history'

export interface PendingLiveEntry {
  line: SessionLogDisplayLine
  arrivedDirtySeq: number
}

export interface InFlightSnapshot {
  requestId: number
  issuedDirtySeq: number
  issuedConfirmGen: number
  pendingBeforeIds: string[]
}

export interface HistoryListState {
  lines: SessionLogDisplayLine[]
  nextCursor: string | null
  trimmedNewest: boolean
  loading: boolean
  error: string | null
  errorOffline: boolean
  inFlight: { requestId: number; cursor?: string } | null
}

export interface LogSessionConfig {
  sessionId: number
  instanceId: string | null
  nodeOnline: boolean
  levelFilter: string
  keyword: string
  maxLines: number
  alreadySubscribed?: boolean
  connected?: boolean
}

export interface LogSessionState {
  readonly sessionId: number
  readonly instanceId: string | null
  readonly nodeOnline: boolean
  readonly levelFilter: string
  readonly keyword: string
  maxLines: number

  connected: boolean
  subState: SubState
  subErrorDetail: string
  confirmGen: number

  viewMode: ViewMode

  // 实时窗口状态
  window: SessionLogDisplayLine[]
  pending: PendingLiveEntry[]
  dirtySeq: number
  cleanSeq: number
  dirtyReason: string | null
  inFlightSnapshot: InFlightSnapshot | null
  snapshotTimerArmed: boolean
  bypassThrottleOnce: boolean
  consecutiveIncompleteCount: number
  snapshotError: string | null
  snapshotErrorOffline: boolean
  windowReplacedNotice: boolean
  truncatedAtTop: boolean
  droppedTotal: number

  // 暂停快照
  paused: boolean
  pausedNewCount: number
  maxLinesChangedWhilePaused: boolean
  pausedFrozenDisplay: LogDisplayItem[] | null

  // 独立历史列表
  history: HistoryListState

  nextRequestSeq: number
  displayItems: LogDisplayItem[]
  displayRevision: number
}

export type LogSessionEffect =
  | { type: 'schedule_snapshot'; sessionId: number; delayMs: number }
  | { type: 'cancel_snapshot_timer'; sessionId: number }
  | { type: 'fetch_snapshot'; sessionId: number; requestId: number }
  | { type: 'fetch_history_page'; sessionId: number; requestId: number; cursor?: string }
  | { type: 'abort_request'; sessionId: number; requestId: number }
  | { type: 'arm_confirm_timeout'; sessionId: number }
  | { type: 'clear_confirm_timeout'; sessionId: number }

export type LogSessionEvent =
  | { type: 'subscribed'; sessionId: number }
  | { type: 'subscribe_error'; sessionId: number; message: string }
  | { type: 'confirm_timeout'; sessionId: number }
  | { type: 'disconnected'; sessionId: number }
  | { type: 'resync'; sessionId: number }
  | { type: 'logs_ended'; sessionId: number }
  | { type: 'realtime_chunk'; sessionId: number; chunk: SessionLogChunk }
  | { type: 'snapshot_timer_fired'; sessionId: number }
  | { type: 'retry_snapshot'; sessionId: number }
  | { type: 'snapshot_success'; sessionId: number; requestId: number; lines: SessionLogLine[] }
  | {
      type: 'snapshot_failure'
      sessionId: number
      requestId: number
      message: string
      isNodeOffline?: boolean
    }
  | { type: 'pause'; sessionId: number }
  | { type: 'resume'; sessionId: number }
  | { type: 'clear_display'; sessionId: number }
  | { type: 'set_max_lines'; sessionId: number; maxLines: number }
  | { type: 'enter_history'; sessionId: number }
  | { type: 'load_earlier_history'; sessionId: number }
  | { type: 'exit_history'; sessionId: number }
  | {
      type: 'history_page_success'
      sessionId: number
      requestId: number
      lines: SessionLogLine[]
      nextCursor: string | null
    }
  | {
      type: 'history_page_failure'
      sessionId: number
      requestId: number
      message: string
      isNodeOffline?: boolean
    }

export interface LogSessionTransition {
  session: LogSessionState
  effects: LogSessionEffect[]
  prependedHistoryCount: number
}

export const SNAPSHOT_MIN_DELAY_MS = 1000
export const SNAPSHOT_MAX_DELAY_MS = 10_000

const LEVEL_RANK: Record<string, number> = {
  trace: 0,
  debug: 1,
  info: 2,
  warn: 3,
  warning: 3,
  error: 4,
  err: 4,
  fatal: 5,
}

export function normalizeLevel(level: string | null | undefined): string {
  const norm = (level ?? '').trim().toLowerCase()
  if (norm === 'warning') return 'warn'
  if (norm === 'err' || norm === 'fatal') return 'error'
  return norm
}

export function formatLogTime(value: string | null | undefined): string {
  if (!value) return ''
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return new Intl.DateTimeFormat('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  }).format(date)
}

/**
 * 依据 docs/agent-protocol.md「日志」约定过滤：
 * - level 为该级别及以上；无级别行（level 为空）仅在 all 时显示；
 * - q 按不区分大小写纯文本包含匹配。
 */
export function matchesLogFilter(
  normalizedLevel: string,
  text: string,
  levelFilter: string,
  keyword: string,
): boolean {
  if (levelFilter !== 'all') {
    const rank = LEVEL_RANK[normalizedLevel]
    if (rank === undefined) return false
    const minRank = LEVEL_RANK[levelFilter] ?? 0
    if (rank < minRank) return false
  }
  const kw = keyword.trim().toLowerCase()
  return !kw || text.toLowerCase().includes(kw)
}

export function buildDisplayLines(lines: SessionLogLine[]): SessionLogDisplayLine[] {
  return lines.map((line) => ({
    kind: 'line',
    key: `id:${line.id}`,
    lineId: line.id,
    time: line.time ?? null,
    timeText: formatLogTime(line.time),
    level: line.level ?? '',
    normalizedLevel: normalizeLevel(line.level),
    text: line.text,
  }))
}

function dedupeDisplayLines(lines: SessionLogDisplayLine[]): SessionLogDisplayLine[] {
  const seen = new Set<string>()
  const out: SessionLogDisplayLine[] = []
  for (const line of lines) {
    if (seen.has(line.lineId)) continue
    seen.add(line.lineId)
    out.push(line)
  }
  return out
}

function computeSnapshotDelayMs(consecutiveCount: number, bypass: boolean): number {
  if (bypass) return 0
  const exp = Math.min(4, Math.max(0, consecutiveCount))
  return Math.min(SNAPSHOT_MAX_DELAY_MS, SNAPSHOT_MIN_DELAY_MS * 2 ** exp)
}

function canIssueSnapshot(s: LogSessionState): boolean {
  return Boolean(s.instanceId && s.nodeOnline && s.connected && s.subState === 'subscribed')
}

function buildLiveDisplayItems(s: LogSessionState): LogDisplayItem[] {
  const out: LogDisplayItem[] = [...s.window]
  if (s.dirtySeq > s.cleanSeq) {
    const detail = s.snapshotError
      ? `${s.dirtyReason ?? '日志可能存在断档'}（同步失败：${s.snapshotError}）`
      : (s.dirtyReason ?? '实时流存在断档，正在同步最新日志')
    out.push({
      kind: 'gap',
      key: `gap:dirty:${s.dirtySeq}`,
      text: `此处有日志未显示（${detail}）`,
    })
  }
  for (const entry of s.pending) {
    out.push(entry.line)
  }
  return out
}

function refreshLiveDisplay(s: LogSessionState, bumpRevision = false): void {
  const live = buildLiveDisplayItems(s)
  if (!s.paused) {
    s.displayItems = live
    if (bumpRevision) s.displayRevision += 1
  }
}

function trimLiveWindowToCap(s: LogSessionState): void {
  const cap = Math.max(1, s.maxLines)
  if (s.window.length + s.pending.length <= cap) return
  const keepWindow = Math.max(0, cap - s.pending.length)
  if (s.window.length > keepWindow) {
    s.window.splice(0, s.window.length - keepWindow)
    s.truncatedAtTop = true
  }
  if (s.pending.length > cap) {
    s.pending.splice(0, s.pending.length - cap)
    s.truncatedAtTop = true
  }
}

function requestSnapshotOrSchedule(s: LogSessionState, effects: LogSessionEffect[]): void {
  if (s.dirtySeq <= s.cleanSeq || !canIssueSnapshot(s)) return
  if (s.inFlightSnapshot !== null || s.snapshotTimerArmed) return

  const delayMs = computeSnapshotDelayMs(s.consecutiveIncompleteCount, s.bypassThrottleOnce)
  if (delayMs === 0) {
    s.bypassThrottleOnce = false
    const requestId = s.nextRequestSeq
    s.nextRequestSeq += 1
    s.inFlightSnapshot = {
      requestId,
      issuedDirtySeq: s.dirtySeq,
      issuedConfirmGen: s.confirmGen,
      pendingBeforeIds: s.pending.map((p) => p.line.lineId),
    }
    s.snapshotError = null
    s.snapshotErrorOffline = false
    effects.push({ type: 'fetch_snapshot', sessionId: s.sessionId, requestId })
    return
  }

  s.snapshotTimerArmed = true
  effects.push({ type: 'schedule_snapshot', sessionId: s.sessionId, delayMs })
}

function markDirty(s: LogSessionState, reason: string): void {
  s.dirtySeq += 1
  s.dirtyReason = reason
}

function finishHistoryRequest(
  h: HistoryListState,
  error: string | null = null,
  offline = false,
): void {
  h.inFlight = null
  h.loading = false
  h.error = error
  h.errorOffline = offline
}

export function createLogSession(config: LogSessionConfig): LogSessionTransition {
  const canSub = Boolean(config.instanceId && config.nodeOnline)
  const connected = config.connected ?? true
  const alreadySub = Boolean(canSub && connected && config.alreadySubscribed)

  const session: LogSessionState = {
    sessionId: config.sessionId,
    instanceId: config.instanceId,
    nodeOnline: config.nodeOnline,
    levelFilter: config.levelFilter,
    keyword: config.keyword,
    maxLines: Math.max(1, config.maxLines),

    connected,
    subState: !canSub ? 'idle' : alreadySub ? 'subscribed' : 'waiting_confirm',
    subErrorDetail: '',
    confirmGen: alreadySub ? 1 : 0,

    viewMode: 'live',

    window: [],
    pending: [],
    dirtySeq: canSub ? 1 : 0,
    cleanSeq: 0,
    dirtyReason: canSub ? '等待同步最新日志' : null,
    inFlightSnapshot: null,
    snapshotTimerArmed: false,
    bypassThrottleOnce: true,
    consecutiveIncompleteCount: 0,
    snapshotError: null,
    snapshotErrorOffline: false,
    windowReplacedNotice: false,
    truncatedAtTop: false,
    droppedTotal: 0,

    paused: false,
    pausedNewCount: 0,
    maxLinesChangedWhilePaused: false,
    pausedFrozenDisplay: null,

    history: {
      lines: [],
      nextCursor: null,
      trimmedNewest: false,
      loading: false,
      error: null,
      errorOffline: false,
      inFlight: null,
    },

    nextRequestSeq: 1,
    displayItems: [],
    displayRevision: 1,
  }

  refreshLiveDisplay(session)
  const effects: LogSessionEffect[] = []
  if (alreadySub) {
    requestSnapshotOrSchedule(session, effects)
  } else if (canSub) {
    effects.push({ type: 'arm_confirm_timeout', sessionId: session.sessionId })
  }

  return { session, effects, prependedHistoryCount: 0 }
}

function cloneSession(prev: LogSessionState): LogSessionState {
  return {
    ...prev,
    window: [...prev.window],
    pending: [...prev.pending],
    inFlightSnapshot: prev.inFlightSnapshot
      ? { ...prev.inFlightSnapshot, pendingBeforeIds: [...prev.inFlightSnapshot.pendingBeforeIds] }
      : null,
    pausedFrozenDisplay: prev.pausedFrozenDisplay ? [...prev.pausedFrozenDisplay] : null,
    history: {
      ...prev.history,
      lines: [...prev.history.lines],
      inFlight: prev.history.inFlight ? { ...prev.history.inFlight } : null,
    },
    displayItems: [...prev.displayItems],
  }
}

export function dispatchLogSessionEvent(
  prevSession: LogSessionState,
  event: LogSessionEvent,
): LogSessionTransition {
  if (event.sessionId !== prevSession.sessionId) {
    return { session: prevSession, effects: [], prependedHistoryCount: 0 }
  }

  const s = cloneSession(prevSession)
  const effects: LogSessionEffect[] = []
  let prependedHistoryCount = 0

  switch (event.type) {
    case 'subscribed': {
      if (!s.instanceId || !s.nodeOnline) break
      effects.push({ type: 'clear_confirm_timeout', sessionId: s.sessionId })
      s.connected = true
      s.subState = 'subscribed'
      s.subErrorDetail = ''
      s.confirmGen += 1
      markDirty(s, '订阅确认后同步最新日志')
      s.bypassThrottleOnce = true
      s.consecutiveIncompleteCount = 0

      if (s.snapshotTimerArmed) {
        s.snapshotTimerArmed = false
        effects.push({ type: 'cancel_snapshot_timer', sessionId: s.sessionId })
      }
      if (s.inFlightSnapshot && s.inFlightSnapshot.issuedConfirmGen < s.confirmGen) {
        effects.push({
          type: 'abort_request',
          sessionId: s.sessionId,
          requestId: s.inFlightSnapshot.requestId,
        })
        s.inFlightSnapshot = null
      }
      refreshLiveDisplay(s)
      requestSnapshotOrSchedule(s, effects)
      break
    }

    case 'subscribe_error': {
      effects.push({ type: 'clear_confirm_timeout', sessionId: s.sessionId })
      s.subState = 'sub_error'
      s.subErrorDetail = event.message || '日志订阅失败'
      markDirty(s, `订阅失败：${s.subErrorDetail}`)
      if (s.snapshotTimerArmed) {
        s.snapshotTimerArmed = false
        effects.push({ type: 'cancel_snapshot_timer', sessionId: s.sessionId })
      }
      refreshLiveDisplay(s)
      break
    }

    case 'confirm_timeout': {
      if (s.subState === 'waiting_confirm') {
        s.subState = 'timed_out'
      }
      break
    }

    case 'disconnected': {
      effects.push({ type: 'clear_confirm_timeout', sessionId: s.sessionId })
      s.connected = false
      markDirty(s, '实时连接断开')
      s.bypassThrottleOnce = true
      if (s.snapshotTimerArmed) {
        s.snapshotTimerArmed = false
        effects.push({ type: 'cancel_snapshot_timer', sessionId: s.sessionId })
      }
      if (s.inFlightSnapshot) {
        effects.push({
          type: 'abort_request',
          sessionId: s.sessionId,
          requestId: s.inFlightSnapshot.requestId,
        })
        s.inFlightSnapshot = null
      }
      if (s.instanceId && s.nodeOnline) {
        s.subState = 'waiting_confirm'
        effects.push({ type: 'arm_confirm_timeout', sessionId: s.sessionId })
      } else {
        s.subState = 'idle'
      }
      refreshLiveDisplay(s)
      break
    }

    case 'resync': {
      if (!s.instanceId || !s.nodeOnline) break
      markDirty(s, '收到重同步信号，正在补齐日志')
      refreshLiveDisplay(s)
      requestSnapshotOrSchedule(s, effects)
      break
    }

    case 'logs_ended': {
      if (!s.instanceId || !s.nodeOnline) break
      markDirty(s, '日志流结束，等待重新确认')
      refreshLiveDisplay(s)
      requestSnapshotOrSchedule(s, effects)
      break
    }

    case 'realtime_chunk': {
      const dropped =
        typeof event.chunk.dropped === 'number' && event.chunk.dropped > 0
          ? event.chunk.dropped
          : 0
      if (dropped > 0) {
        s.droppedTotal += dropped
        markDirty(s, `限速丢弃 ${dropped} 行，等待补齐`)
      }

      const filtered = dedupeDisplayLines(
        buildDisplayLines(event.chunk.lines).filter((l) =>
          matchesLogFilter(l.normalizedLevel, l.text, s.levelFilter, s.keyword),
        ),
      )

      const knownIds = new Set<string>()
      for (const l of s.window) knownIds.add(l.lineId)
      for (const p of s.pending) knownIds.add(p.line.lineId)

      const fresh = filtered.filter((l) => !knownIds.has(l.lineId))

      if (s.dirtySeq > s.cleanSeq) {
        for (const line of fresh) {
          s.pending.push({ line, arrivedDirtySeq: s.dirtySeq })
        }
      } else {
        for (const line of fresh) {
          s.window.push(line)
        }
      }

      trimLiveWindowToCap(s)
      if (s.paused && fresh.length > 0) {
        s.pausedNewCount += fresh.length
      }
      refreshLiveDisplay(s, !s.paused && fresh.length > 0)
      if (dropped > 0) {
        requestSnapshotOrSchedule(s, effects)
      }
      break
    }

    case 'snapshot_timer_fired': {
      if (!s.snapshotTimerArmed) break
      s.snapshotTimerArmed = false
      if (s.dirtySeq > s.cleanSeq && canIssueSnapshot(s) && s.inFlightSnapshot === null) {
        s.bypassThrottleOnce = true
        requestSnapshotOrSchedule(s, effects)
      }
      break
    }

    case 'retry_snapshot': {
      if (s.snapshotTimerArmed) {
        s.snapshotTimerArmed = false
        effects.push({ type: 'cancel_snapshot_timer', sessionId: s.sessionId })
      }
      if (s.dirtySeq === s.cleanSeq) {
        markDirty(s, '手动刷新最新日志')
      }
      s.bypassThrottleOnce = true
      s.snapshotError = null
      s.snapshotErrorOffline = false
      refreshLiveDisplay(s)
      requestSnapshotOrSchedule(s, effects)
      break
    }

    case 'snapshot_success': {
      if (!s.inFlightSnapshot || s.inFlightSnapshot.requestId !== event.requestId) break
      const req = s.inFlightSnapshot
      s.inFlightSnapshot = null
      s.snapshotError = null
      s.snapshotErrorOffline = false

      const hadWindowBefore = s.window.length > 0
      const historyLines = dedupeDisplayLines(
        buildDisplayLines(event.lines).filter((l) =>
          matchesLogFilter(l.normalizedLevel, l.text, s.levelFilter, s.keyword),
        ),
      )
      const hIdSet = new Set(historyLines.map((l) => l.lineId))

      // 1. 更新 window：有共同 id 保留首个共同行之前接 H；否则直接换成 H 并置顶提示
      const firstCommonIdx = s.window.findIndex((w) => hIdSet.has(w.lineId))
      if (firstCommonIdx >= 0) {
        s.window = [...s.window.slice(0, firstCommonIdx), ...historyLines]
        s.windowReplacedNotice = false
      } else {
        s.window = historyLines
        if (hadWindowBefore) {
          s.windowReplacedNotice = true
        }
      }

      // 2. 发出前已在 pending 中的行：不在 H 内必早于 H[0]，统一丢弃；在 H 内已包含于 window
      const beforeSet = new Set(req.pendingBeforeIds)
      const afterRows = s.pending.filter((p) => !beforeSet.has(p.line.lineId))

      // 3. 发出后收到的行
      if (afterRows.length === 0) {
        s.pending = []
      } else {
        let lastMatchIdx = -1
        for (let i = afterRows.length - 1; i >= 0; i -= 1) {
          if (hIdSet.has(afterRows[i]!.line.lineId)) {
            lastMatchIdx = i
            break
          }
        }
        if (lastMatchIdx === -1) {
          // 发出后有行但无一在 H 中：无法判定先后，留在 pending，dirtySeq + 1 下轮归入“发出前的行”
          s.pending = afterRows
          markDirty(s, '最新实时行尚待与历史快照对齐')
        } else {
          const afterMatch = afterRows.slice(lastMatchIdx + 1)
          const windowIds = new Set(s.window.map((l) => l.lineId))
          const remainingPending: PendingLiveEntry[] = []
          let hitLaterDirty = false
          for (const entry of afterMatch) {
            if (entry.arrivedDirtySeq > req.issuedDirtySeq) {
              hitLaterDirty = true
            }
            if (!hitLaterDirty) {
              if (!windowIds.has(entry.line.lineId)) {
                s.window.push(entry.line)
                windowIds.add(entry.line.lineId)
              }
            } else {
              remainingPending.push(entry)
            }
          }
          s.pending = remainingPending
        }
      }

      // 4. 核对 dirtySeq 是否在请求期间变化
      if (s.dirtySeq === req.issuedDirtySeq) {
        s.cleanSeq = s.dirtySeq
        s.dirtyReason = null
        s.consecutiveIncompleteCount = 0
      } else {
        s.consecutiveIncompleteCount += 1
        requestSnapshotOrSchedule(s, effects)
      }

      trimLiveWindowToCap(s)
      refreshLiveDisplay(s, !s.paused && s.dirtySeq === s.cleanSeq)
      break
    }

    case 'snapshot_failure': {
      if (!s.inFlightSnapshot || s.inFlightSnapshot.requestId !== event.requestId) break
      s.inFlightSnapshot = null
      s.snapshotError = event.message || '同步最新日志失败'
      s.snapshotErrorOffline = Boolean(event.isNodeOffline)
      s.consecutiveIncompleteCount += 1
      refreshLiveDisplay(s)
      requestSnapshotOrSchedule(s, effects)
      break
    }

    case 'pause': {
      if (!s.paused) {
        s.paused = true
        s.pausedNewCount = 0
        s.maxLinesChangedWhilePaused = false
        s.pausedFrozenDisplay = buildLiveDisplayItems(s)
        s.displayItems = s.pausedFrozenDisplay
      }
      break
    }

    case 'resume': {
      if (s.paused) {
        s.paused = false
        s.pausedNewCount = 0
        s.maxLinesChangedWhilePaused = false
        s.pausedFrozenDisplay = null
        s.displayItems = buildLiveDisplayItems(s)
        s.displayRevision += 1
      }
      break
    }

    case 'clear_display': {
      s.window = []
      s.pending = []
      s.droppedTotal = 0
      s.truncatedAtTop = false
      s.windowReplacedNotice = false
      s.pausedNewCount = 0
      if (s.paused) {
        s.pausedFrozenDisplay = []
        s.displayItems = []
      } else {
        refreshLiveDisplay(s, true)
      }
      break
    }

    case 'set_max_lines': {
      s.maxLines = Math.max(1, event.maxLines)
      trimLiveWindowToCap(s)
      if (s.paused) {
        s.maxLinesChangedWhilePaused = true
      } else {
        refreshLiveDisplay(s)
      }
      break
    }

    case 'enter_history': {
      s.viewMode = 'history'
      if (s.history.inFlight) {
        effects.push({
          type: 'abort_request',
          sessionId: s.sessionId,
          requestId: s.history.inFlight.requestId,
        })
      }
      const requestId = s.nextRequestSeq
      s.nextRequestSeq += 1
      s.history = {
        lines: [],
        nextCursor: null,
        trimmedNewest: false,
        loading: true,
        error: null,
        errorOffline: false,
        inFlight: { requestId },
      }
      effects.push({ type: 'fetch_history_page', sessionId: s.sessionId, requestId })
      break
    }

    case 'load_earlier_history': {
      if (s.history.inFlight !== null || !s.history.nextCursor) break
      const requestId = s.nextRequestSeq
      s.nextRequestSeq += 1
      s.history.loading = true
      s.history.error = null
      s.history.errorOffline = false
      s.history.inFlight = { requestId, cursor: s.history.nextCursor }
      effects.push({
        type: 'fetch_history_page',
        sessionId: s.sessionId,
        requestId,
        cursor: s.history.nextCursor,
      })
      break
    }

    case 'exit_history': {
      s.viewMode = 'live'
      if (s.history.inFlight) {
        effects.push({
          type: 'abort_request',
          sessionId: s.sessionId,
          requestId: s.history.inFlight.requestId,
        })
      }
      finishHistoryRequest(s.history, null, false)
      break
    }

    case 'history_page_success': {
      if (!s.history.inFlight || s.history.inFlight.requestId !== event.requestId) break
      const older = dedupeDisplayLines(
        buildDisplayLines(event.lines).filter((l) =>
          matchesLogFilter(l.normalizedLevel, l.text, s.levelFilter, s.keyword),
        ),
      )
      const existing = new Set(s.history.lines.map((l) => l.lineId))
      const freshOlder = older.filter((l) => !existing.has(l.lineId))
      s.history.lines = [...freshOlder, ...s.history.lines]
      s.history.nextCursor = event.nextCursor

      const cap = Math.max(1, s.maxLines)
      if (s.history.lines.length > cap) {
        s.history.lines.splice(cap)
        s.history.trimmedNewest = true
      }
      finishHistoryRequest(s.history, null, false)
      prependedHistoryCount = freshOlder.length
      break
    }

    case 'history_page_failure': {
      if (!s.history.inFlight || s.history.inFlight.requestId !== event.requestId) break
      // 主动取消、失败、超时统一走 finishHistoryRequest：必清 loading 且保留 cursor 供重试
      finishHistoryRequest(
        s.history,
        event.message || '加载历史日志失败',
        Boolean(event.isNodeOffline),
      )
      break
    }
  }

  return { session: s, effects, prependedHistoryCount }
}
