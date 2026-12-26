/**
 * 独立日志会话状态机（不依赖 Vue 与网络）。
 *
 * 模型（对齐 logpos.md 含修订 1）：
 * - 实时窗口：同一 `pos_epoch` 下按固定宽度 `pos` 升序去重的行集合 `rows` + 已覆盖半开区间
 *   `[start, end)` 并集 `coveredIntervals` + 订阅状态 + 最多 1 个在途快照请求。
 * - 收到新 `pos_epoch` 时丢弃旧实时窗口并按新 epoch 重新补齐；旧 epoch 迟到响应一律忽略。
 * - `covered=null` 的历史页不推进覆盖区间、也不移出旧行；沿游标继续最多 3 页，用完保留提示并退避重试。
 * - 同一（实例、筛选条件）任意两次快照发送至少间隔 1 秒，失败退避至 10 秒。
 * - 查看历史使用独立 `history` 列表，设备上下线与实时重连均保留历史；遇到新 `pos_epoch` 时停止追加并提示重开。
 */

export interface SessionLogRange {
  start: string
  end: string
}

export interface SessionLogLine {
  id: string
  pos: string
  time?: string | null
  level?: string | null
  text: string
}

export interface SessionLogChunk {
  posEpoch: string
  lines: SessionLogLine[]
  dropped: number
  covered: SessionLogRange | null
}

export interface SessionLogDisplayLine {
  kind: 'line'
  key: string
  lineId: string
  pos: string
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

export interface InFlightSnapshot {
  requestId: number
  kind: 'latest' | 'backfill'
  cursor?: string
  backfillPageNo: number
  issuedConfirmGen: number
  issuedTailSeq: number
  issuedPosEpoch: string | null
}

export interface HistoryListState {
  posEpoch: string | null
  epochChangedNotice: boolean
  lines: SessionLogDisplayLine[]
  nextCursor: string | null
  trimmedNewest: boolean
  loading: boolean
  error: string | null
  errorOffline: boolean
  inFlight: { requestId: number; cursor?: string } | null
}

export interface SnapshotThrottleMap {
  getLastSentAtMs(key: string): number
  setLastSentAtMs(key: string, atMs: number): void
}

export function createSnapshotThrottleMap(): SnapshotThrottleMap {
  const map = new Map<string, number>()
  return {
    getLastSentAtMs: (key) => map.get(key) ?? -Infinity,
    setLastSentAtMs: (key, atMs) => map.set(key, atMs),
  }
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
  nowMs?: () => number
  throttleMap?: SnapshotThrottleMap
}

export interface LogSessionState {
  readonly sessionId: number
  readonly instanceId: string | null
  readonly levelFilter: string
  readonly keyword: string
  readonly throttleKey: string
  maxLines: number

  nodeOnline: boolean
  connected: boolean
  subState: SubState
  subErrorDetail: string
  confirmGen: number

  viewMode: ViewMode

  // 实时窗口状态（绑定当前 posEpoch）
  posEpoch: string | null
  retiredPosEpochs: string[]
  rows: SessionLogDisplayLine[]
  coveredIntervals: SessionLogRange[]
  tailDirty: boolean
  tailDirtyReason: string | null
  tailSeq: number
  inFlightSnapshot: InFlightSnapshot | null
  snapshotTimerArmed: boolean
  snapshotTimerTargetAtMs: number
  consecutiveFailures: number
  lastSnapshotSentAtMs: number
  lastSnapshotFinishedAtMs: number
  snapshotError: string | null
  snapshotErrorOffline: boolean
  backfillPagesInRound: number
  backfillCursor: string | null
  windowReplacedNotice: boolean
  truncatedAtTop: boolean
  droppedTotal: number

  // 暂停快照
  paused: boolean
  pausedNewCount: number
  maxLinesChangedWhilePaused: boolean

  // 独立历史列表
  history: HistoryListState

  nextRequestSeq: number
  displayItems: LogDisplayItem[]
  displayRevision: number
}

export type LogSessionEffect =
  | { type: 'schedule_snapshot'; sessionId: number; delayMs: number }
  | { type: 'cancel_snapshot_timer'; sessionId: number }
  | { type: 'fetch_snapshot'; sessionId: number; requestId: number; cursor?: string }
  | { type: 'fetch_history_page'; sessionId: number; requestId: number; cursor?: string }
  | { type: 'abort_request'; sessionId: number; requestId: number }
  | { type: 'arm_confirm_timeout'; sessionId: number }
  | { type: 'clear_confirm_timeout'; sessionId: number }

export type LogSessionEvent =
  | { type: 'subscribed'; sessionId: number }
  | { type: 'subscribe_error'; sessionId: number; message: string }
  | { type: 'retry_subscribe'; sessionId: number }
  | { type: 'confirm_timeout'; sessionId: number }
  | { type: 'disconnected'; sessionId: number }
  | { type: 'node_status_changed'; sessionId: number; online: boolean }
  | { type: 'resync'; sessionId: number }
  | { type: 'realtime_chunk'; sessionId: number; chunk: SessionLogChunk }
  | { type: 'snapshot_timer_fired'; sessionId: number }
  | { type: 'retry_snapshot'; sessionId: number }
  | {
      type: 'snapshot_success'
      sessionId: number
      requestId: number
      posEpoch: string
      lines: SessionLogLine[]
      covered: SessionLogRange | null
      nextCursor: string | null
    }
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
      posEpoch: string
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

export const SNAPSHOT_MIN_INTERVAL_MS = 1000
export const SNAPSHOT_MAX_BACKOFF_MS = 10_000
export const MAX_BACKFILL_PAGES_PER_ROUND = 3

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
    pos: line.pos,
    time: line.time ?? null,
    timeText: formatLogTime(line.time),
    level: line.level ?? '',
    normalizedLevel: normalizeLevel(line.level),
    text: line.text,
  }))
}

function comparePos(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0
}

export function normalizeCoveredIntervals(ranges: SessionLogRange[]): SessionLogRange[] {
  const valid = ranges.filter((r) => Boolean(r && r.start && r.end && comparePos(r.start, r.end) < 0))
  if (valid.length === 0) return []
  const sorted = [...valid]
    .map((r) => ({ start: r.start, end: r.end }))
    .sort((a, b) => comparePos(a.start, b.start) || comparePos(a.end, b.end))
  const merged: SessionLogRange[] = [sorted[0]!]
  for (let i = 1; i < sorted.length; i += 1) {
    const cur = sorted[i]!
    const prev = merged[merged.length - 1]!
    if (comparePos(cur.start, prev.end) <= 0) {
      if (comparePos(cur.end, prev.end) > 0) prev.end = cur.end
    } else {
      merged.push(cur)
    }
  }
  return merged
}

function isPosCovered(pos: string, intervals: SessionLogRange[]): boolean {
  for (const r of intervals) {
    if (comparePos(r.start, pos) <= 0 && comparePos(pos, r.end) < 0) return true
  }
  return false
}

function sameIntervalCovering(aPos: string, bPos: string, intervals: SessionLogRange[]): boolean {
  for (const r of intervals) {
    if (
      comparePos(r.start, aPos) <= 0 &&
      comparePos(aPos, r.end) < 0 &&
      comparePos(r.start, bPos) <= 0 &&
      comparePos(bPos, r.end) < 0
    ) {
      return true
    }
  }
  return false
}

function hasInternalGap(rows: SessionLogDisplayLine[], intervals: SessionLogRange[]): boolean {
  if (intervals.length > 1) return true
  if (intervals.length === 0) return rows.length > 0
  const last = intervals[intervals.length - 1]!
  return rows.some((r) => comparePos(r.pos, last.end) < 0 && !isPosCovered(r.pos, intervals))
}

function hasTrailingUncoveredRow(rows: SessionLogDisplayLine[], intervals: SessionLogRange[]): boolean {
  if (rows.length === 0) return false
  return !isPosCovered(rows[rows.length - 1]!.pos, intervals)
}

function buildLiveDisplayItems(s: LogSessionState): LogDisplayItem[] {
  const out: LogDisplayItem[] = []
  const intervals = s.coveredIntervals
  const rows = s.rows

  for (let i = 0; i < rows.length; i += 1) {
    const row = rows[i]!
    if (i > 0) {
      const prev = rows[i - 1]!
      if (!sameIntervalCovering(prev.pos, row.pos, intervals)) {
        out.push({
          kind: 'gap',
          key: `gap:between:${prev.lineId}:${row.lineId}`,
          text: '此处可能有日志未显示',
        })
      }
    }
    out.push(row)
  }

  const needTailHint =
    s.tailDirty ||
    intervals.length > 1 ||
    (rows.length > 0 && !isPosCovered(rows[rows.length - 1]!.pos, intervals))

  if (needTailHint) {
    const last = out[out.length - 1]
    if (last?.kind !== 'gap') {
      const detail = s.snapshotError
        ? `此处可能有日志未显示（同步失败：${s.snapshotError}）`
        : s.tailDirtyReason
          ? `此处可能有日志未显示（${s.tailDirtyReason}）`
          : '此处可能有日志未显示'
      out.push({ kind: 'gap', key: 'gap:tail', text: detail })
    }
  }
  return out
}

function trimLiveRowsToCap(s: LogSessionState): void {
  const cap = Math.max(1, s.maxLines)
  if (s.rows.length <= cap) return
  s.rows.splice(0, s.rows.length - cap)
  s.truncatedAtTop = true
  const headPos = s.rows[0]!.pos
  s.coveredIntervals = normalizeCoveredIntervals(
    s.coveredIntervals
      .filter((r) => comparePos(r.end, headPos) > 0)
      .map((r) => (comparePos(r.start, headPos) < 0 ? { start: headPos, end: r.end } : r)),
  )
}

function mergeRowsAndCoverage(
  s: LogSessionState,
  incoming: SessionLogLine[],
  covered: SessionLogRange | null,
): number {
  const matched = buildDisplayLines(incoming).filter((l) =>
    matchesLogFilter(l.normalizedLevel, l.text, s.levelFilter, s.keyword),
  )
  const byId = new Map<string, SessionLogDisplayLine>()
  for (const r of s.rows) byId.set(r.lineId, r)
  let added = 0
  for (const line of matched) {
    if (!byId.has(line.lineId)) added += 1
    byId.set(line.lineId, line)
  }
  if (matched.length > 0) {
    s.rows = [...byId.values()].sort(
      (a, b) => comparePos(a.pos, b.pos) || comparePos(a.lineId, b.lineId),
    )
  }
  if (covered && comparePos(covered.start, covered.end) < 0) {
    s.coveredIntervals = normalizeCoveredIntervals([...s.coveredIntervals, covered])
  }
  trimLiveRowsToCap(s)
  return added
}

function canIssueSnapshot(s: LogSessionState): boolean {
  return Boolean(s.instanceId && s.nodeOnline && s.connected && s.subState === 'subscribed')
}

function makeThrottleKey(instanceId: string | null, levelFilter: string, keyword: string): string {
  return `${instanceId ?? ''}\0${levelFilter}\0${keyword.trim()}`
}

function computeNextAllowedAtMs(s: LogSessionState, throttleMap?: SnapshotThrottleMap): number {
  const sharedLastSent = throttleMap ? throttleMap.getLastSentAtMs(s.throttleKey) : -Infinity
  const lastSent = Math.max(s.lastSnapshotSentAtMs, sharedLastSent)
  const minNextAt = lastSent + SNAPSHOT_MIN_INTERVAL_MS
  const backoffMs =
    s.consecutiveFailures > 0
      ? Math.min(SNAPSHOT_MAX_BACKOFF_MS, SNAPSHOT_MIN_INTERVAL_MS * 2 ** (s.consecutiveFailures - 1))
      : 0
  const backoffAt = s.lastSnapshotFinishedAtMs + backoffMs
  return Math.max(minNextAt, backoffAt)
}

function scheduleOrIssueSnapshot(
  s: LogSessionState,
  effects: LogSessionEffect[],
  nowMs: () => number,
  throttleMap?: SnapshotThrottleMap,
): void {
  const needTail = s.tailDirty || hasTrailingUncoveredRow(s.rows, s.coveredIntervals)
  const needGap = hasInternalGap(s.rows, s.coveredIntervals)
  if ((!needTail && !needGap) || !canIssueSnapshot(s)) return
  if (s.inFlightSnapshot !== null) return

  const now = nowMs()
  const targetAt = Math.max(now, computeNextAllowedAtMs(s, throttleMap))
  const delayMs = targetAt - now

  if (delayMs <= 0) {
    if (s.snapshotTimerArmed) {
      s.snapshotTimerArmed = false
      effects.push({ type: 'cancel_snapshot_timer', sessionId: s.sessionId })
    }
    const useBackfill = s.backfillCursor !== null && s.backfillPagesInRound > 0
    const requestId = s.nextRequestSeq
    s.nextRequestSeq += 1
    s.inFlightSnapshot = {
      requestId,
      kind: useBackfill ? 'backfill' : 'latest',
      cursor: useBackfill ? s.backfillCursor! : undefined,
      backfillPageNo: useBackfill ? s.backfillPagesInRound + 1 : 1,
      issuedConfirmGen: s.confirmGen,
      issuedTailSeq: s.tailSeq,
      issuedPosEpoch: s.posEpoch,
    }
    s.lastSnapshotSentAtMs = now
    throttleMap?.setLastSentAtMs(s.throttleKey, now)
    effects.push({
      type: 'fetch_snapshot',
      sessionId: s.sessionId,
      requestId,
      cursor: s.inFlightSnapshot.cursor,
    })
    return
  }

  if (s.snapshotTimerArmed && s.snapshotTimerTargetAtMs <= targetAt) {
    return
  }
  if (s.snapshotTimerArmed) {
    effects.push({ type: 'cancel_snapshot_timer', sessionId: s.sessionId })
  }
  s.snapshotTimerArmed = true
  s.snapshotTimerTargetAtMs = targetAt
  effects.push({ type: 'schedule_snapshot', sessionId: s.sessionId, delayMs })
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

function markTailDirty(s: LogSessionState, reason: string): void {
  s.tailDirty = true
  s.tailDirtyReason = reason
  s.tailSeq += 1
  s.backfillPagesInRound = 0
  s.backfillCursor = null
}

function cancelSnapshotTimer(s: LogSessionState, effects: LogSessionEffect[]): void {
  if (!s.snapshotTimerArmed) return
  s.snapshotTimerArmed = false
  s.snapshotTimerTargetAtMs = 0
  effects.push({ type: 'cancel_snapshot_timer', sessionId: s.sessionId })
}

/**
 * 切换实时窗口的 pos_epoch：若 epoch 尚未更换则通过；若是已淘汰的旧 epoch 返回 'retired'；
 * 若是全新 epoch 则保留旧 epoch 至 retiredPosEpochs，清空实时行与覆盖区间。
 */
function handleIncomingLiveEpoch(
  s: LogSessionState,
  incomingEpoch: string,
): 'same' | 'switched' | 'retired' {
  if (!incomingEpoch) return 'same'
  if (s.posEpoch === null) {
    s.posEpoch = incomingEpoch
    return 'same'
  }
  if (s.posEpoch === incomingEpoch) return 'same'
  if (s.retiredPosEpochs.includes(incomingEpoch)) return 'retired'

  s.retiredPosEpochs.push(s.posEpoch)
  s.posEpoch = incomingEpoch
  s.rows = []
  s.coveredIntervals = []
  s.windowReplacedNotice = false
  s.truncatedAtTop = false
  s.backfillPagesInRound = 0
  s.backfillCursor = null
  return 'switched'
}

export function createLogSession(config: LogSessionConfig): LogSessionTransition {
  const nowMs = config.nowMs ?? (() => Date.now())
  const throttleMap = config.throttleMap
  const canSub = Boolean(config.instanceId && config.nodeOnline)
  const connected = config.connected ?? true
  const alreadySub = Boolean(canSub && connected && config.alreadySubscribed)
  const key = makeThrottleKey(config.instanceId, config.levelFilter, config.keyword)
  const initialLastSent = throttleMap ? throttleMap.getLastSentAtMs(key) : -Infinity

  const session: LogSessionState = {
    sessionId: config.sessionId,
    instanceId: config.instanceId,
    levelFilter: config.levelFilter,
    keyword: config.keyword,
    throttleKey: key,
    maxLines: Math.max(1, config.maxLines),

    nodeOnline: config.nodeOnline,
    connected,
    subState: !canSub ? 'idle' : alreadySub ? 'subscribed' : 'waiting_confirm',
    subErrorDetail: '',
    confirmGen: alreadySub ? 1 : 0,

    viewMode: 'live',

    posEpoch: null,
    retiredPosEpochs: [],
    rows: [],
    coveredIntervals: [],
    tailDirty: canSub,
    tailDirtyReason: canSub ? '等待同步最新日志' : config.instanceId ? '节点当前离线' : null,
    tailSeq: 1,
    inFlightSnapshot: null,
    snapshotTimerArmed: false,
    snapshotTimerTargetAtMs: 0,
    consecutiveFailures: 0,
    lastSnapshotSentAtMs: initialLastSent,
    lastSnapshotFinishedAtMs: -Infinity,
    snapshotError: null,
    snapshotErrorOffline: false,
    backfillPagesInRound: 0,
    backfillCursor: null,
    windowReplacedNotice: false,
    truncatedAtTop: false,
    droppedTotal: 0,

    paused: false,
    pausedNewCount: 0,
    maxLinesChangedWhilePaused: false,

    history: {
      posEpoch: null,
      epochChangedNotice: false,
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

  session.displayItems = buildLiveDisplayItems(session)
  const effects: LogSessionEffect[] = []
  if (alreadySub) {
    scheduleOrIssueSnapshot(session, effects, nowMs, throttleMap)
  } else if (canSub) {
    effects.push({ type: 'arm_confirm_timeout', sessionId: session.sessionId })
  }

  return { session, effects, prependedHistoryCount: 0 }
}

function cloneSession(prev: LogSessionState): LogSessionState {
  return {
    ...prev,
    retiredPosEpochs: [...prev.retiredPosEpochs],
    rows: [...prev.rows],
    coveredIntervals: prev.coveredIntervals.map((r) => ({ ...r })),
    inFlightSnapshot: prev.inFlightSnapshot ? { ...prev.inFlightSnapshot } : null,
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
  runtime?: { nowMs?: () => number; throttleMap?: SnapshotThrottleMap },
): LogSessionTransition {
  if (event.sessionId !== prevSession.sessionId) {
    return { session: prevSession, effects: [], prependedHistoryCount: 0 }
  }

  const nowMs = runtime?.nowMs ?? (() => Date.now())
  const throttleMap = runtime?.throttleMap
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
      s.consecutiveFailures = 0
      markTailDirty(s, '订阅确认后同步最新日志')
      if (s.inFlightSnapshot && s.inFlightSnapshot.issuedConfirmGen < s.confirmGen) {
        effects.push({
          type: 'abort_request',
          sessionId: s.sessionId,
          requestId: s.inFlightSnapshot.requestId,
        })
        s.inFlightSnapshot = null
      }
      scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      if (!s.paused) s.displayItems = buildLiveDisplayItems(s)
      break
    }

    case 'retry_subscribe': {
      if (!s.instanceId || !s.nodeOnline) break
      effects.push({ type: 'clear_confirm_timeout', sessionId: s.sessionId })
      s.subState = 'waiting_confirm'
      s.subErrorDetail = ''
      markTailDirty(s, '重新等待订阅确认')
      effects.push({ type: 'arm_confirm_timeout', sessionId: s.sessionId })
      if (!s.paused) s.displayItems = buildLiveDisplayItems(s)
      break
    }

    case 'subscribe_error': {
      effects.push({ type: 'clear_confirm_timeout', sessionId: s.sessionId })
      s.subState = 'sub_error'
      s.subErrorDetail = event.message || '日志订阅已结束'
      markTailDirty(s, `订阅失败：${s.subErrorDetail}`)
      cancelSnapshotTimer(s, effects)
      if (s.inFlightSnapshot) {
        effects.push({
          type: 'abort_request',
          sessionId: s.sessionId,
          requestId: s.inFlightSnapshot.requestId,
        })
        s.inFlightSnapshot = null
      }
      if (!s.paused) s.displayItems = buildLiveDisplayItems(s)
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
      markTailDirty(s, '实时连接断开')
      cancelSnapshotTimer(s, effects)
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
      if (!s.paused) s.displayItems = buildLiveDisplayItems(s)
      break
    }

    case 'node_status_changed': {
      if (s.nodeOnline === event.online) break
      s.nodeOnline = event.online
      effects.push({ type: 'clear_confirm_timeout', sessionId: s.sessionId })
      if (!event.online) {
        markTailDirty(s, '节点当前离线')
        s.subState = 'idle'
        cancelSnapshotTimer(s, effects)
        if (s.inFlightSnapshot) {
          effects.push({
            type: 'abort_request',
            sessionId: s.sessionId,
            requestId: s.inFlightSnapshot.requestId,
          })
          s.inFlightSnapshot = null
        }
      } else {
        markTailDirty(s, '节点重新上线，等待确认订阅')
        s.subState = 'waiting_confirm'
        effects.push({ type: 'arm_confirm_timeout', sessionId: s.sessionId })
      }
      if (!s.paused) s.displayItems = buildLiveDisplayItems(s)
      break
    }

    case 'resync': {
      if (!s.instanceId || !s.nodeOnline) break
      markTailDirty(s, '收到重同步信号，待补齐最新日志')
      scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      if (!s.paused) s.displayItems = buildLiveDisplayItems(s)
      break
    }

    case 'realtime_chunk': {
      const epochResult = handleIncomingLiveEpoch(s, event.chunk.posEpoch)
      if (epochResult === 'retired') {
        break
      }
      const switchedEpoch = epochResult === 'switched'
      const hasDrop = event.chunk.dropped > 0 || event.chunk.covered === null
      if (event.chunk.dropped > 0) {
        s.droppedTotal += event.chunk.dropped
      }
      if (switchedEpoch) {
        markTailDirty(s, '日志位置代次已变更，重新同步最新日志')
      } else if (hasDrop) {
        markTailDirty(
          s,
          event.chunk.dropped > 0
            ? `限速丢弃 ${event.chunk.dropped} 行，待补齐`
            : '实时块范围不确定，待补齐',
        )
      }

      const added = mergeRowsAndCoverage(s, event.chunk.lines, event.chunk.covered)
      if (s.paused && added > 0) {
        s.pausedNewCount += added
      }
      if (!s.paused) {
        s.displayItems = buildLiveDisplayItems(s)
        if (added > 0) s.displayRevision += 1
      }
      if (switchedEpoch || hasDrop || hasInternalGap(s.rows, s.coveredIntervals)) {
        scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      }
      break
    }

    case 'snapshot_timer_fired': {
      if (!s.snapshotTimerArmed) break
      s.snapshotTimerArmed = false
      s.snapshotTimerTargetAtMs = 0
      scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      break
    }

    case 'retry_snapshot': {
      s.snapshotError = null
      s.snapshotErrorOffline = false
      if (!s.tailDirty && !hasInternalGap(s.rows, s.coveredIntervals)) {
        markTailDirty(s, '手动触发同步最新日志')
      }
      scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      if (!s.paused) s.displayItems = buildLiveDisplayItems(s)
      break
    }

    case 'snapshot_success': {
      if (!s.inFlightSnapshot || s.inFlightSnapshot.requestId !== event.requestId) break
      const req = s.inFlightSnapshot
      s.inFlightSnapshot = null
      s.lastSnapshotFinishedAtMs = nowMs()
      s.snapshotError = null
      s.snapshotErrorOffline = false

      const epochResult = handleIncomingLiveEpoch(s, event.posEpoch)
      if (epochResult === 'retired') {
        // 已切到更新代次，丢弃旧 epoch 的迟到响应并确保新代次重新补齐
        scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
        break
      }
      if (epochResult === 'switched') {
        if (req.kind !== 'latest') {
          // 旧 epoch 翻页探测遇到新 epoch：丢弃旧页并立即从新 epoch 最新页重新补齐
          markTailDirty(s, '日志位置代次已变更，按新代次重新补齐')
          if (!s.paused) s.displayItems = buildLiveDisplayItems(s)
          scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
          break
        }
        // 最新页请求本身返回新 epoch（如设备重启后首次拉取）：清空旧窗口并继续按新 epoch 合并该页
        s.tailDirty = true
        s.tailDirtyReason = '日志位置代次已变更'
      }

      mergeRowsAndCoverage(s, event.lines, event.covered)

      const emptyBrandNewLog =
        event.covered === null &&
        event.lines.length === 0 &&
        event.nextCursor === null &&
        s.rows.length === 0 &&
        s.coveredIntervals.length === 0

      // covered===null（非全空日志）时不推进覆盖范围也不确认尾部
      const pageHasValidCoverage = event.covered !== null || emptyBrandNewLog

      const tailConfirmedNow =
        req.kind === 'latest' &&
        pageHasValidCoverage &&
        req.issuedConfirmGen === s.confirmGen &&
        req.issuedTailSeq === s.tailSeq &&
        canIssueSnapshot(s) &&
        !hasTrailingUncoveredRow(s.rows, s.coveredIntervals)

      if (tailConfirmedNow) {
        s.tailDirty = false
        s.tailDirtyReason = null
      }

      const needContinueCursor =
        req.backfillPageNo < MAX_BACKFILL_PAGES_PER_ROUND && event.nextCursor !== null

      if (event.covered === null && !emptyBrandNewLog) {
        // 预算耗尽未能确定 covered：沿游标继续扫描；用完 3 页保留提示并退避再试，绝不移出旧行
        if (needContinueCursor) {
          s.backfillPagesInRound = req.backfillPageNo
          s.backfillCursor = event.nextCursor
        } else {
          s.backfillPagesInRound = 0
          s.backfillCursor = null
          s.consecutiveFailures += 1
        }
        scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      } else if (s.tailDirty || hasTrailingUncoveredRow(s.rows, s.coveredIntervals)) {
        s.backfillPagesInRound = 0
        s.backfillCursor = null
        scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      } else if (hasInternalGap(s.rows, s.coveredIntervals)) {
        if (needContinueCursor) {
          s.backfillPagesInRound = req.backfillPageNo
          s.backfillCursor = event.nextCursor
          scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
        } else {
          // 超过 3 页或游标耗尽仍无法盖住断档（本轮已有有效 covered）：移除断档前旧行，顶端提示
          if (s.coveredIntervals.length > 0) {
            const latestInterval = s.coveredIntervals[s.coveredIntervals.length - 1]!
            s.rows = s.rows.filter((r) => comparePos(r.pos, latestInterval.start) >= 0)
            s.coveredIntervals = [latestInterval]
          }
          s.windowReplacedNotice = true
          s.backfillPagesInRound = 0
          s.backfillCursor = null
          s.consecutiveFailures = 0
        }
      } else {
        s.backfillPagesInRound = 0
        s.backfillCursor = null
        s.consecutiveFailures = 0
      }

      if (!s.paused) {
        s.displayItems = buildLiveDisplayItems(s)
        if (!s.tailDirty && !hasInternalGap(s.rows, s.coveredIntervals)) {
          s.displayRevision += 1
        }
      }
      break
    }

    case 'snapshot_failure': {
      if (!s.inFlightSnapshot || s.inFlightSnapshot.requestId !== event.requestId) break
      s.inFlightSnapshot = null
      s.lastSnapshotFinishedAtMs = nowMs()
      s.snapshotError = event.message || '同步最新日志失败'
      s.snapshotErrorOffline = Boolean(event.isNodeOffline)
      s.consecutiveFailures += 1
      if (!s.paused) s.displayItems = buildLiveDisplayItems(s)
      scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      break
    }

    case 'pause': {
      if (!s.paused) {
        s.paused = true
        s.pausedNewCount = 0
        s.maxLinesChangedWhilePaused = false
      }
      break
    }

    case 'resume': {
      if (s.paused) {
        s.paused = false
        s.pausedNewCount = 0
        s.maxLinesChangedWhilePaused = false
        s.displayItems = buildLiveDisplayItems(s)
        s.displayRevision += 1
      }
      break
    }

    case 'clear_display': {
      s.rows = []
      s.coveredIntervals = []
      s.droppedTotal = 0
      s.truncatedAtTop = false
      s.windowReplacedNotice = false
      s.pausedNewCount = 0
      s.displayItems = buildLiveDisplayItems(s)
      if (!s.paused) s.displayRevision += 1
      break
    }

    case 'set_max_lines': {
      s.maxLines = Math.max(1, event.maxLines)
      trimLiveRowsToCap(s)
      if (s.paused) {
        s.maxLinesChangedWhilePaused = true
      } else {
        s.displayItems = buildLiveDisplayItems(s)
      }
      if (s.history.lines.length > s.maxLines) {
        s.history.lines.splice(s.maxLines)
        s.history.trimmedNewest = true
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
        posEpoch: null,
        epochChangedNotice: false,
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
      if (s.history.inFlight !== null || !s.history.nextCursor || s.history.epochChangedNotice) break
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
      if (s.history.posEpoch === null) {
        s.history.posEpoch = event.posEpoch
      } else if (event.posEpoch !== s.history.posEpoch) {
        // 修订 1：历史列表遇到新 pos_epoch 停止追加，清空游标并提示重新打开历史
        s.history.epochChangedNotice = true
        s.history.nextCursor = null
        finishHistoryRequest(s.history, null, false)
        break
      }

      const older = buildDisplayLines(event.lines).filter((l) =>
        matchesLogFilter(l.normalizedLevel, l.text, s.levelFilter, s.keyword),
      )
      const byId = new Map<string, SessionLogDisplayLine>()
      for (const l of s.history.lines) byId.set(l.lineId, l)
      let added = 0
      for (const l of older) {
        if (!byId.has(l.lineId)) added += 1
        byId.set(l.lineId, l)
      }
      s.history.lines = [...byId.values()].sort(
        (a, b) => comparePos(a.pos, b.pos) || comparePos(a.lineId, b.lineId),
      )
      s.history.nextCursor = event.nextCursor

      const cap = Math.max(1, s.maxLines)
      if (s.history.lines.length > cap) {
        s.history.lines.splice(cap)
        s.history.trimmedNewest = true
      }
      finishHistoryRequest(s.history, null, false)
      prependedHistoryCount = added
      break
    }

    case 'history_page_failure': {
      if (!s.history.inFlight || s.history.inFlight.requestId !== event.requestId) break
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
