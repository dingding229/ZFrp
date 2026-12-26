import {
  buildDisplayLines,
  comparePos,
  matchesLogFilter,
  type LogDisplayItem,
  type LogRange,
  type SessionLogChunk,
  type SessionLogDisplayLine,
  type SessionLogLine,
} from './logContract'

export const MAX_STAGED_CHUNKS = 32

export interface LiveWindowState {
  posEpoch: string | null
  rows: SessionLogDisplayLine[]
  coveredIntervals: LogRange[]
  /** 窗口裁剪或 3 页丢弃旧段后确立的保留下限；早于它的行与覆盖不再进入窗口，也不再触发窗外补齐。 */
  minKeptPos: string | null

  stagedChunks: SessionLogChunk[]
  lastStagedEpoch: string | null
  stagedOverflow: boolean
  epochObserveSeq: number

  tailDirty: boolean
  tailDirtyReason: string | null
  tailSeq: number

  windowReplacedNotice: boolean
  truncatedAtTop: boolean
  droppedTotal: number

  paused: boolean
  pausedNewCount: number
  maxLinesChangedWhilePaused: boolean
  displayItems: LogDisplayItem[]
}

export function createLiveWindow(initialReason: string | null, tailDirty: boolean): LiveWindowState {
  const window: LiveWindowState = {
    posEpoch: null,
    rows: [],
    coveredIntervals: [],
    minKeptPos: null,
    stagedChunks: [],
    lastStagedEpoch: null,
    stagedOverflow: false,
    epochObserveSeq: 0,
    tailDirty,
    tailDirtyReason: initialReason,
    tailSeq: 1,
    windowReplacedNotice: false,
    truncatedAtTop: false,
    droppedTotal: 0,
    paused: false,
    pausedNewCount: 0,
    maxLinesChangedWhilePaused: false,
    displayItems: [],
  }
  window.displayItems = buildLiveDisplayItems(window)
  return window
}

export function cloneLiveWindow(prev: LiveWindowState): LiveWindowState {
  return {
    ...prev,
    rows: [...prev.rows],
    coveredIntervals: prev.coveredIntervals.map((r) => ({ ...r })),
    stagedChunks: prev.stagedChunks.map((c) => ({
      posEpoch: c.posEpoch,
      lines: [...c.lines],
      dropped: c.dropped,
      covered: c.covered ? { ...c.covered } : null,
    })),
    displayItems: [...prev.displayItems],
  }
}

export function markLiveTailDirty(w: LiveWindowState, reason: string): void {
  w.tailDirty = true
  w.tailDirtyReason = reason
  w.tailSeq += 1
}

export function normalizeCoveredIntervals(ranges: LogRange[]): LogRange[] {
  const valid = ranges.filter((r) => Boolean(r && r.start && r.end && comparePos(r.start, r.end) < 0))
  if (valid.length === 0) return []
  const sorted = [...valid]
    .map((r) => ({ start: r.start, end: r.end }))
    .sort((a, b) => comparePos(a.start, b.start) || comparePos(a.end, b.end))
  const merged: LogRange[] = [sorted[0]!]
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

export function clipRangeToMinPos(range: LogRange | null, minKeptPos: string | null): LogRange | null {
  if (!range) return null
  if (!minKeptPos) return comparePos(range.start, range.end) < 0 ? { ...range } : null
  if (comparePos(range.end, minKeptPos) <= 0) return null
  const start = comparePos(range.start, minKeptPos) < 0 ? minKeptPos : range.start
  return comparePos(start, range.end) < 0 ? { start, end: range.end } : null
}

function advanceMinKeptPos(current: string | null, nextFloor: string): string {
  return current === null || comparePos(current, nextFloor) < 0 ? nextFloor : current
}

function isPosCovered(pos: string, intervals: LogRange[]): boolean {
  for (const r of intervals) {
    if (comparePos(r.start, pos) <= 0 && comparePos(pos, r.end) < 0) return true
  }
  return false
}

function sameIntervalCovering(aPos: string, bPos: string, intervals: LogRange[]): boolean {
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

export function hasLiveInternalGap(w: LiveWindowState): boolean {
  const { rows, coveredIntervals } = w
  if (coveredIntervals.length > 1) return true
  if (coveredIntervals.length === 0) return rows.length > 0
  const last = coveredIntervals[coveredIntervals.length - 1]!
  return rows.some((r) => comparePos(r.pos, last.end) < 0 && !isPosCovered(r.pos, coveredIntervals))
}

export function hasLiveTrailingUncoveredRow(w: LiveWindowState): boolean {
  if (w.rows.length === 0) return false
  return !isPosCovered(w.rows[w.rows.length - 1]!.pos, w.coveredIntervals)
}

export function hasLiveWindowGap(w: LiveWindowState): boolean {
  return (
    w.stagedChunks.length > 0 ||
    w.tailDirty ||
    hasLiveTrailingUncoveredRow(w) ||
    hasLiveInternalGap(w)
  )
}

export function buildLiveDisplayItems(
  w: LiveWindowState,
  errorDetail: string | null = null,
): LogDisplayItem[] {
  const out: LogDisplayItem[] = []
  const intervals = w.coveredIntervals
  const rows = w.rows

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

  if (hasLiveWindowGap(w)) {
    const last = out[out.length - 1]
    if (last?.kind !== 'gap') {
      const detail = errorDetail
        ? `此处可能有日志未显示（同步失败：${errorDetail}）`
        : w.tailDirtyReason
          ? `此处可能有日志未显示（${w.tailDirtyReason}）`
          : '此处可能有日志未显示'
      out.push({ kind: 'gap', key: 'gap:tail', text: detail })
    }
  }
  return out
}

export function trimLiveWindowToCap(w: LiveWindowState, maxLines: number): void {
  const cap = Math.max(1, maxLines)
  if (w.rows.length <= cap) return
  w.rows.splice(0, w.rows.length - cap)
  w.truncatedAtTop = true
  w.minKeptPos = advanceMinKeptPos(w.minKeptPos, w.rows[0]!.pos)
  w.coveredIntervals = normalizeCoveredIntervals(
    w.coveredIntervals
      .map((r) => clipRangeToMinPos(r, w.minKeptPos))
      .filter((r): r is LogRange => r !== null),
  )
}

export function discardOldSegmentBeforeLatest(w: LiveWindowState): void {
  if (w.coveredIntervals.length === 0) return
  const latestInterval = w.coveredIntervals[w.coveredIntervals.length - 1]!
  w.minKeptPos = advanceMinKeptPos(w.minKeptPos, latestInterval.start)
  w.rows = w.rows.filter((r) => comparePos(r.pos, w.minKeptPos!) >= 0)
  const clipped = clipRangeToMinPos(latestInterval, w.minKeptPos)
  w.coveredIntervals = clipped ? [clipped] : []
  w.windowReplacedNotice = true
}

/**
 * 合并日志行与覆盖区间。
 * 仅实时推送需按 filterOpts 过滤；HTTP 快照返回结果直接信任，不再重复过滤。
 */
export function mergeLiveWindowContent(
  w: LiveWindowState,
  incoming: SessionLogLine[],
  covered: LogRange | null,
  maxLines: number,
  filterOpts?: { levelFilter: string; keyword: string },
): number {
  const minPos = w.minKeptPos
  let candidates = buildDisplayLines(incoming)
  if (minPos !== null) {
    candidates = candidates.filter((l) => comparePos(l.pos, minPos) >= 0)
  }
  if (filterOpts) {
    candidates = candidates.filter((l) =>
      matchesLogFilter(l.normalizedLevel, l.text, filterOpts.levelFilter, filterOpts.keyword),
    )
  }

  const byId = new Map<string, SessionLogDisplayLine>()
  for (const r of w.rows) byId.set(r.lineId, r)
  let added = 0
  for (const line of candidates) {
    if (!byId.has(line.lineId)) added += 1
    byId.set(line.lineId, line)
  }
  if (candidates.length > 0) {
    w.rows = [...byId.values()].sort(
      (a, b) => comparePos(a.pos, b.pos) || comparePos(a.lineId, b.lineId),
    )
  }

  const clipped = clipRangeToMinPos(covered, w.minKeptPos)
  if (clipped) {
    w.coveredIntervals = normalizeCoveredIntervals([...w.coveredIntervals, clipped])
  }
  trimLiveWindowToCap(w, maxLines)
  return added
}

export function stageEpochChunk(
  w: LiveWindowState,
  chunk: SessionLogChunk,
  maxLines: number,
): boolean {
  const lineLimit = Math.max(1, maxLines)
  w.stagedChunks.push({
    posEpoch: chunk.posEpoch,
    lines: [...chunk.lines],
    dropped: chunk.dropped,
    covered: chunk.covered ? { ...chunk.covered } : null,
  })

  let totalLines = w.stagedChunks.reduce((sum, c) => sum + c.lines.length, 0)
  while (
    (w.stagedChunks.length > MAX_STAGED_CHUNKS || totalLines > lineLimit) &&
    w.stagedChunks.length > 1
  ) {
    const evicted = w.stagedChunks.shift()!
    totalLines -= evicted.lines.length
    w.stagedOverflow = true
  }
  if (w.stagedChunks.length === 1 && totalLines > lineLimit) {
    const only = w.stagedChunks[0]!
    only.lines = only.lines.slice(-lineLimit)
    only.covered = null
    w.stagedOverflow = true
  }

  if (chunk.posEpoch !== w.lastStagedEpoch) {
    w.lastStagedEpoch = chunk.posEpoch
    w.epochObserveSeq += 1
    return true
  }
  return false
}

export function resolveEpochWithLatestSnapshot(
  w: LiveWindowState,
  snapshotEpoch: string,
  maxLines: number,
  filterOpts: { levelFilter: string; keyword: string },
): { switched: boolean; stagedAdded: number; stagedOverflowed: boolean } {
  const switched = w.posEpoch === null || w.posEpoch !== snapshotEpoch
  if (switched) {
    w.posEpoch = snapshotEpoch
    w.rows = []
    w.coveredIntervals = []
    w.minKeptPos = null
    w.windowReplacedNotice = false
    w.truncatedAtTop = false
  }

  let stagedAdded = 0
  for (const chunk of w.stagedChunks) {
    if (chunk.posEpoch !== snapshotEpoch) continue
    if (chunk.dropped > 0) {
      w.droppedTotal += chunk.dropped
      markLiveTailDirty(w, `限速丢弃 ${chunk.dropped} 行，待补齐`)
    } else if (chunk.covered === null) {
      markLiveTailDirty(w, '实时块范围不确定，待补齐')
    }
    stagedAdded += mergeLiveWindowContent(w, chunk.lines, chunk.covered, maxLines, filterOpts)
  }

  const stagedOverflowed = w.stagedOverflow
  w.stagedChunks = []
  w.lastStagedEpoch = null
  w.stagedOverflow = false
  if (stagedOverflowed) {
    if (switched) {
      // 切换 epoch 且暂存区发生过溢出：部分更早块已被丢弃且快照可能不覆盖它们，保持顶部提示直到重置或下次换代
      w.windowReplacedNotice = true
    }
    markLiveTailDirty(w, '代次确认期间暂存区已溢出，待补齐最新日志')
  }
  return { switched, stagedAdded, stagedOverflowed }
}

export function resetLiveWindowDisplay(w: LiveWindowState): void {
  w.rows = []
  w.coveredIntervals = []
  w.minKeptPos = null
  w.droppedTotal = 0
  w.truncatedAtTop = false
  w.windowReplacedNotice = false
  w.pausedNewCount = 0
  w.displayItems = buildLiveDisplayItems(w)
}
