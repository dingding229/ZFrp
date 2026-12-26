/**
 * 回填轮次与 1 秒硬节流 / 2,5,15,60 秒递增退避调度。
 *
 * - 每一轮从最新页（pageNo = 1，无游标）开始，沿 next_cursor 最多走 3 页，中途不重置为最新页。
 * - 同一（实例、筛选条件）的任意两次快照请求至少间隔 1,000ms（单调时钟 performance.now()）。
 * - 一轮结束仍不能确认完整（或游标/网络失败）时结束本轮并按 2s -> 5s -> 15s -> 60s 递增等待。
 */

export const SNAPSHOT_MIN_INTERVAL_MS = 1_000
export const ROUND_BACKOFF_DELAYS_MS = [2_000, 5_000, 15_000, 60_000] as const
export const MAX_BACKFILL_PAGES_PER_ROUND = 3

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

export interface InFlightRoundRequest {
  requestId: number
  pageNo: number
  cursor?: string
  issuedConfirmGen: number
  issuedTailSeq: number
  issuedEpochObserveSeq: number
}

export interface BackfillRound {
  roundId: number
  pagesCompleted: number
  cursorChain: string[]
  nextCursor: string | null
  startConfirmGen: number
  startTailSeq: number
  latestHadValidCoverage: boolean
  inFlight: InFlightRoundRequest | null
}

export interface BackfillSchedulerState {
  round: BackfillRound | null
  nextRoundSeq: number
  timerArmed: boolean
  timerTargetAtMs: number
  backoffStage: number
  lastSentAtMs: number
  lastRoundEndedAtMs: number
  lastError: string | null
  lastErrorOffline: boolean
}

export function createBackfillScheduler(initialLastSentAtMs: number): BackfillSchedulerState {
  return {
    round: null,
    nextRoundSeq: 1,
    timerArmed: false,
    timerTargetAtMs: 0,
    backoffStage: 0,
    lastSentAtMs: initialLastSentAtMs,
    lastRoundEndedAtMs: -Infinity,
    lastError: null,
    lastErrorOffline: false,
  }
}

export function cloneBackfillScheduler(prev: BackfillSchedulerState): BackfillSchedulerState {
  return {
    ...prev,
    round: prev.round
      ? {
          ...prev.round,
          cursorChain: [...prev.round.cursorChain],
          inFlight: prev.round.inFlight ? { ...prev.round.inFlight } : null,
        }
      : null,
  }
}

export function makeThrottleKey(
  instanceId: string | null,
  levelFilter: string,
  keyword: string,
): string {
  return `${instanceId ?? ''}\0${levelFilter}\0${keyword.trim()}`
}

export function computeNextAllowedAtMs(
  sched: BackfillSchedulerState,
  throttleKey: string,
  throttleMap?: SnapshotThrottleMap,
): number {
  const sharedLastSent = throttleMap ? throttleMap.getLastSentAtMs(throttleKey) : -Infinity
  const minFloorAt = Math.max(sched.lastSentAtMs, sharedLastSent) + SNAPSHOT_MIN_INTERVAL_MS
  if (sched.round !== null || sched.backoffStage <= 0) {
    return minFloorAt
  }
  const idx = Math.min(sched.backoffStage - 1, ROUND_BACKOFF_DELAYS_MS.length - 1)
  const backoffDelay = ROUND_BACKOFF_DELAYS_MS[idx]!
  return Math.max(minFloorAt, sched.lastRoundEndedAtMs + backoffDelay)
}

export function startOrAdvanceRoundRequest(
  sched: BackfillSchedulerState,
  requestId: number,
  confirmGen: number,
  tailSeq: number,
  epochObserveSeq: number,
  now: number,
  throttleKey: string,
  throttleMap?: SnapshotThrottleMap,
): { cursor?: string } {
  if (!sched.round) {
    const roundId = sched.nextRoundSeq
    sched.nextRoundSeq += 1
    sched.round = {
      roundId,
      pagesCompleted: 0,
      cursorChain: [],
      nextCursor: null,
      startConfirmGen: confirmGen,
      startTailSeq: tailSeq,
      latestHadValidCoverage: false,
      inFlight: null,
    }
  }

  const pageNo = sched.round.pagesCompleted + 1
  const cursor = pageNo === 1 ? undefined : (sched.round.nextCursor ?? undefined)
  sched.round.inFlight = {
    requestId,
    pageNo,
    cursor,
    issuedConfirmGen: confirmGen,
    issuedTailSeq: tailSeq,
    issuedEpochObserveSeq: epochObserveSeq,
  }
  sched.lastSentAtMs = now
  throttleMap?.setLastSentAtMs(throttleKey, now)
  return { cursor }
}

export function finishRoundWithBackoff(sched: BackfillSchedulerState, now: number): void {
  sched.round = null
  sched.backoffStage += 1
  sched.lastRoundEndedAtMs = now
}

export function completeRoundClean(sched: BackfillSchedulerState): void {
  sched.round = null
  sched.backoffStage = 0
}

export function resetRoundBackoff(sched: BackfillSchedulerState): void {
  sched.backoffStage = 0
}
