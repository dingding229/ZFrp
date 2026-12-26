import {
  cloneBackfillScheduler,
  completeRoundClean,
  computeNextAllowedAtMs,
  createBackfillScheduler,
  finishRoundWithBackoff,
  makeThrottleKey,
  resetRoundBackoff,
  startOrAdvanceRoundRequest,
  type BackfillSchedulerState,
  type SnapshotThrottleMap,
} from './backfillRound'
import {
  applyHistoryPageFailure,
  applyHistoryPageSuccess,
  cloneHistoryList,
  createHistoryList,
  finishHistoryRequest,
  trimHistoryToMaxLines,
  type HistoryListState,
} from './historyList'
import {
  buildLiveDisplayItems,
  cloneLiveWindow,
  createLiveWindow,
  discardOldSegmentBeforeLatest,
  hasLiveInternalGap,
  hasLiveTrailingUncoveredRow,
  hasLiveWindowGap,
  markLiveTailDirty,
  mergeLiveWindowContent,
  resetLiveWindowDisplay,
  resolveEpochWithLatestSnapshot,
  stageEpochChunk,
  trimLiveWindowToCap,
  type LiveWindowState,
} from './liveWindow'
import type { LogDisplayItem, LogRange, SessionLogChunk, SessionLogLine } from './logContract'

export {
  MAX_BACKFILL_PAGES_PER_ROUND,
  ROUND_BACKOFF_DELAYS_MS,
  SNAPSHOT_MIN_INTERVAL_MS,
} from './backfillRound'
export { createSnapshotThrottleMap, type SnapshotThrottleMap } from './backfillRound'
export type { HistoryListState } from './historyList'
export type { LiveWindowState } from './liveWindow'
export type {
  LogDisplayItem,
  LogRange as SessionLogRange,
  SessionLogChunk,
  SessionLogDisplayLine,
  SessionLogGapItem,
  SessionLogLine,
} from './logContract'

export type SubState = 'idle' | 'waiting_confirm' | 'subscribed' | 'timed_out' | 'sub_error'
export type ViewMode = 'live' | 'history'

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

  live: LiveWindowState
  sched: BackfillSchedulerState
  history: HistoryListState
  nextRequestSeq: number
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
      covered: LogRange | null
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
      covered: LogRange | null
      nextCursor: string | null
    }
  | {
      type: 'history_page_failure'
      sessionId: number
      requestId: number
      message: string
      isNodeOffline?: boolean
      cursorInvalid?: boolean
    }

export interface LogSessionTransition {
  session: LogSessionState
  effects: LogSessionEffect[]
  prependedHistoryCount: number
}

const defaultNowMs = () => performance.now()

function canIssueSnapshot(s: LogSessionState): boolean {
  return Boolean(s.instanceId && s.nodeOnline && s.connected && s.subState === 'subscribed')
}

function cancelSnapshotTimer(s: LogSessionState, effects: LogSessionEffect[]): void {
  if (!s.sched.timerArmed) return
  s.sched.timerArmed = false
  s.sched.timerTargetAtMs = 0
  effects.push({ type: 'cancel_snapshot_timer', sessionId: s.sessionId })
}

function invalidateRoundRequest(s: LogSessionState, effects: LogSessionEffect[]): void {
  if (s.sched.round?.inFlight) {
    effects.push({
      type: 'abort_request',
      sessionId: s.sessionId,
      requestId: s.sched.round.inFlight.requestId,
    })
  }
  s.sched.round = null
}

function scheduleOrIssueSnapshot(
  s: LogSessionState,
  effects: LogSessionEffect[],
  nowMs: () => number,
  throttleMap?: SnapshotThrottleMap,
): void {
  if (!hasLiveWindowGap(s.live) || !canIssueSnapshot(s)) return
  if (s.sched.round?.inFlight) return

  const now = nowMs()
  const targetAt = Math.max(now, computeNextAllowedAtMs(s.sched, s.throttleKey, throttleMap))
  const delayMs = targetAt - now

  if (delayMs <= 0) {
    cancelSnapshotTimer(s, effects)
    if (s.live.stagedChunks.length > 0) {
      s.sched.round = null
    }
    const requestId = s.nextRequestSeq
    s.nextRequestSeq += 1
    const { cursor } = startOrAdvanceRoundRequest(
      s.sched,
      requestId,
      s.confirmGen,
      s.live.tailSeq,
      s.live.epochObserveSeq,
      now,
      s.throttleKey,
      throttleMap,
    )
    effects.push({
      type: 'fetch_snapshot',
      sessionId: s.sessionId,
      requestId,
      cursor,
    })
    return
  }

  if (s.sched.timerArmed && s.sched.timerTargetAtMs <= targetAt) return
  cancelSnapshotTimer(s, effects)
  s.sched.timerArmed = true
  s.sched.timerTargetAtMs = targetAt
  effects.push({ type: 'schedule_snapshot', sessionId: s.sessionId, delayMs })
}

export function createLogSession(config: LogSessionConfig): LogSessionTransition {
  const nowMs = config.nowMs ?? defaultNowMs
  const throttleMap = config.throttleMap
  const canSub = Boolean(config.instanceId && config.nodeOnline)
  const connected = config.connected ?? true
  const alreadySub = Boolean(canSub && connected && config.alreadySubscribed)
  const throttleKey = makeThrottleKey(config.instanceId, config.levelFilter, config.keyword)
  const initialLastSent = throttleMap ? throttleMap.getLastSentAtMs(throttleKey) : -Infinity
  const initialReason = canSub ? '等待同步最新日志' : config.instanceId ? '节点当前离线' : null

  const session: LogSessionState = {
    sessionId: config.sessionId,
    instanceId: config.instanceId,
    levelFilter: config.levelFilter,
    keyword: config.keyword,
    throttleKey,
    maxLines: Math.max(1, config.maxLines),

    nodeOnline: config.nodeOnline,
    connected,
    subState: !canSub ? 'idle' : alreadySub ? 'subscribed' : 'waiting_confirm',
    subErrorDetail: '',
    confirmGen: alreadySub ? 1 : 0,
    viewMode: 'live',

    live: createLiveWindow(initialReason, canSub),
    sched: createBackfillScheduler(initialLastSent),
    history: createHistoryList(),
    nextRequestSeq: 1,
  }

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
    live: cloneLiveWindow(prev.live),
    sched: cloneBackfillScheduler(prev.sched),
    history: cloneHistoryList(prev.history),
  }
}

export function isLiveIncomplete(s: LogSessionState): boolean {
  return hasLiveWindowGap(s.live)
}

export function getLiveDisplayItems(s: LogSessionState): LogDisplayItem[] {
  return s.live.displayItems
}

export function dispatchLogSessionEvent(
  prevSession: LogSessionState,
  event: LogSessionEvent,
  runtime?: { nowMs?: () => number; throttleMap?: SnapshotThrottleMap },
): LogSessionTransition {
  if (event.sessionId !== prevSession.sessionId) {
    return { session: prevSession, effects: [], prependedHistoryCount: 0 }
  }

  const nowMs = runtime?.nowMs ?? defaultNowMs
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
      resetRoundBackoff(s.sched)
      s.sched.lastError = null
      s.sched.lastErrorOffline = false
      markLiveTailDirty(s.live, '订阅确认后同步最新日志')
      if (s.sched.round?.inFlight && s.sched.round.inFlight.issuedConfirmGen < s.confirmGen) {
        invalidateRoundRequest(s, effects)
      }
      scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      break
    }

    case 'retry_subscribe': {
      if (!s.instanceId || !s.nodeOnline) break
      effects.push({ type: 'clear_confirm_timeout', sessionId: s.sessionId })
      s.subState = 'waiting_confirm'
      s.subErrorDetail = ''
      markLiveTailDirty(s.live, '重新等待订阅确认')
      effects.push({ type: 'arm_confirm_timeout', sessionId: s.sessionId })
      if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      break
    }

    case 'subscribe_error': {
      effects.push({ type: 'clear_confirm_timeout', sessionId: s.sessionId })
      s.subState = 'sub_error'
      s.subErrorDetail = event.message || '日志订阅已结束'
      markLiveTailDirty(s.live, `订阅失败：${s.subErrorDetail}`)
      cancelSnapshotTimer(s, effects)
      invalidateRoundRequest(s, effects)
      if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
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
      markLiveTailDirty(s.live, '实时连接断开')
      cancelSnapshotTimer(s, effects)
      invalidateRoundRequest(s, effects)
      if (s.instanceId && s.nodeOnline) {
        s.subState = 'waiting_confirm'
        effects.push({ type: 'arm_confirm_timeout', sessionId: s.sessionId })
      } else {
        s.subState = 'idle'
      }
      if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      break
    }

    case 'node_status_changed': {
      if (s.nodeOnline === event.online) break
      s.nodeOnline = event.online
      effects.push({ type: 'clear_confirm_timeout', sessionId: s.sessionId })
      if (!event.online) {
        markLiveTailDirty(s.live, '节点当前离线')
        s.subState = 'idle'
        cancelSnapshotTimer(s, effects)
        invalidateRoundRequest(s, effects)
      } else {
        markLiveTailDirty(s.live, '节点重新上线，等待确认订阅')
        s.subState = 'waiting_confirm'
        effects.push({ type: 'arm_confirm_timeout', sessionId: s.sessionId })
      }
      if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      break
    }

    case 'resync': {
      if (!s.instanceId || !s.nodeOnline) break
      resetRoundBackoff(s.sched)
      markLiveTailDirty(s.live, '收到重同步信号，待补齐最新日志')
      scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      break
    }

    case 'realtime_chunk': {
      // 有新的实时块到达时重置退避间隔，但仍遵守 1 秒底线
      resetRoundBackoff(s.sched)

      const needStaging =
        s.live.posEpoch === null ||
        s.live.stagedChunks.length > 0 ||
        event.chunk.posEpoch !== s.live.posEpoch

      if (needStaging) {
        const sawNewEpoch = stageEpochChunk(s.live, event.chunk, s.maxLines)
        if (sawNewEpoch) {
          invalidateRoundRequest(s, effects)
          markLiveTailDirty(s.live, '检测到新的日志位置代次，待快照确认')
        } else if (!s.live.tailDirty) {
          markLiveTailDirty(s.live, '待快照确认日志位置代次')
        }
        if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
        scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
        break
      }

      const hasDrop = event.chunk.dropped > 0 || event.chunk.covered === null
      if (event.chunk.dropped > 0) {
        s.live.droppedTotal += event.chunk.dropped
      }
      if (hasDrop) {
        markLiveTailDirty(
          s.live,
          event.chunk.dropped > 0
            ? `限速丢弃 ${event.chunk.dropped} 行，待补齐`
            : '实时块范围不确定，待补齐',
        )
      }

      const added = mergeLiveWindowContent(
        s.live,
        event.chunk.lines,
        event.chunk.covered,
        s.maxLines,
        { levelFilter: s.levelFilter, keyword: s.keyword },
      )
      if (s.live.paused && added > 0) {
        s.live.pausedNewCount += added
      }
      if (!s.live.paused) {
        s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      }
      if (hasLiveWindowGap(s.live)) {
        scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      }
      break
    }

    case 'snapshot_timer_fired': {
      if (!s.sched.timerArmed) break
      s.sched.timerArmed = false
      s.sched.timerTargetAtMs = 0
      scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      break
    }

    case 'retry_snapshot': {
      s.sched.lastError = null
      s.sched.lastErrorOffline = false
      resetRoundBackoff(s.sched)
      invalidateRoundRequest(s, effects)
      if (!hasLiveWindowGap(s.live)) {
        markLiveTailDirty(s.live, '手动触发同步最新日志')
      }
      scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      break
    }

    case 'snapshot_success': {
      const round = s.sched.round
      const req = round?.inFlight
      if (!round || !req || req.requestId !== event.requestId) break
      round.inFlight = null
      s.sched.lastError = null
      s.sched.lastErrorOffline = false

      if (req.issuedEpochObserveSeq !== s.live.epochObserveSeq) {
        // 发出后又看到了新 epoch 的实时块：此快照不能决定 epoch，弃用并重开一轮最新快照
        s.sched.round = null
        resetRoundBackoff(s.sched)
        markLiveTailDirty(s.live, '待最新快照确认当前日志位置代次')
        scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
        if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
        break
      }

      if (req.pageNo === 1) {
        const filterOpts = { levelFilter: s.levelFilter, keyword: s.keyword }
        const epochRes = resolveEpochWithLatestSnapshot(
          s.live,
          event.posEpoch,
          s.maxLines,
          filterOpts,
        )
        if (s.live.paused && epochRes.stagedAdded > 0) {
          s.live.pausedNewCount += epochRes.stagedAdded
        }
        // 最新快照本身返回的行直接信任接口筛选结果，不二次过滤
        mergeLiveWindowContent(s.live, event.lines, event.covered, s.maxLines)

        const emptyBrandNewLog =
          event.covered === null &&
          event.lines.length === 0 &&
          event.nextCursor === null &&
          s.live.rows.length === 0 &&
          s.live.coveredIntervals.length === 0 &&
          !epochRes.stagedOverflowed

        if (emptyBrandNewLog || event.covered !== null) {
          round.tailProven = true
        } else if (event.lines.length > 0) {
          round.nullChainBrokenByLines = true
        }
      } else {
        if (event.posEpoch !== s.live.posEpoch) {
          // 游标页遇到设备换代：结束本轮，改从最新页重新确认并切换
          s.sched.round = null
          resetRoundBackoff(s.sched)
          markLiveTailDirty(s.live, '日志位置代次已变更，重新从最新页同步')
          if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
          scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
          break
        }
        mergeLiveWindowContent(s.live, event.lines, event.covered, s.maxLines)
        if (!round.tailProven) {
          if (event.covered !== null && !round.nullChainBrokenByLines) {
            round.tailProven = true
          } else if (event.covered === null && event.lines.length > 0) {
            round.nullChainBrokenByLines = true
          }
        }
      }

      if (
        round.tailProven &&
        round.startConfirmGen === s.confirmGen &&
        round.startTailSeq === s.live.tailSeq &&
        canIssueSnapshot(s) &&
        !hasLiveTrailingUncoveredRow(s.live)
      ) {
        s.live.tailDirty = false
        s.live.tailDirtyReason = null
      }

      round.pagesCompleted = req.pageNo
      round.nextCursor = event.nextCursor

      if (!hasLiveWindowGap(s.live)) {
        completeRoundClean(s.sched)
      } else if (round.pagesCompleted < 3 && round.nextCursor !== null && s.live.stagedChunks.length === 0) {
        scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      } else if (
        !s.live.tailDirty &&
        !hasLiveTrailingUncoveredRow(s.live) &&
        hasLiveInternalGap(s.live) &&
        round.tailProven
      ) {
        discardOldSegmentBeforeLatest(s.live)
        completeRoundClean(s.sched)
      } else {
        finishRoundWithBackoff(s.sched, nowMs())
        scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      }

      if (!s.live.paused) {
        s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      }
      break
    }

    case 'snapshot_failure': {
      const round = s.sched.round
      const req = round?.inFlight
      if (!round || !req || req.requestId !== event.requestId) break
      round.inFlight = null
      s.sched.lastError = event.message || '同步最新日志失败'
      s.sched.lastErrorOffline = Boolean(event.isNodeOffline)
      finishRoundWithBackoff(s.sched, nowMs())
      if (!s.live.paused) s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      scheduleOrIssueSnapshot(s, effects, nowMs, throttleMap)
      break
    }

    case 'pause': {
      if (!s.live.paused) {
        s.live.paused = true
        s.live.pausedNewCount = 0
        s.live.maxLinesChangedWhilePaused = false
      }
      break
    }

    case 'resume': {
      if (s.live.paused) {
        s.live.paused = false
        s.live.pausedNewCount = 0
        s.live.maxLinesChangedWhilePaused = false
        s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      }
      break
    }

    case 'clear_display': {
      resetLiveWindowDisplay(s.live)
      s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      break
    }

    case 'set_max_lines': {
      s.maxLines = Math.max(1, event.maxLines)
      trimLiveWindowToCap(s.live, s.maxLines)
      if (s.live.paused) {
        s.live.maxLinesChangedWhilePaused = true
      } else {
        s.live.displayItems = buildLiveDisplayItems(s.live, s.sched.lastError)
      }
      trimHistoryToMaxLines(s.history, s.maxLines)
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
      s.history = createHistoryList()
      s.history.loading = true
      s.history.inFlight = { requestId }
      effects.push({ type: 'fetch_history_page', sessionId: s.sessionId, requestId })
      break
    }

    case 'load_earlier_history': {
      if (
        s.history.inFlight !== null ||
        !s.history.nextCursor ||
        s.history.epochChangedNotice ||
        s.history.cursorInvalidNotice
      ) {
        break
      }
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
      prependedHistoryCount = applyHistoryPageSuccess(s.history, event, s.maxLines)
      break
    }

    case 'history_page_failure': {
      applyHistoryPageFailure(s.history, event)
      break
    }
  }

  return { session: s, effects, prependedHistoryCount }
}
