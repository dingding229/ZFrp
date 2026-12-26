/**
 * 独立日志会话模块（不依赖 Vue 与网络）。
 *
 * 设计要点：
 * 1. 一个会话唯一对应一次（实例、筛选条件、订阅）生命周期；切实例、改筛选、刷新都创建新会话，
 *    旧会话的所有异步回调因 sessionId 不匹配而被直接忽略。
 * 2. 订阅确认代次（confirmGen）随每次 subscribed 递增：断线重连后旧代次未完成的首次查询会
 *    被主动取消，只有当前有效代次的首次查询才能结束初始加载；断线区间始终保留可见尾部缺口。
 * 3. 数据以连续段（LogSegment）保存：只有能证明相邻的行才在同一段；无共同 ID 时先做有上限
 *    的向前分页探测，仍无重叠则分成历史与实时两个区块并显式提示不确定性，裁剪时不挤掉最新实时行。
 * 4. 同一会话同时最多只有 1 个历史/补齐/探测请求在途；支持按 (sessionId, requestId) 精准取消与超时。
 */

export const MAX_OVERLAP_PROBE_PAGES = 3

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
export type HistoryRequestKind = 'initial' | 'earlier' | 'gap_fill' | 'probe_overlap'

export interface LogSegment {
  id: number
  /** 段前缺口说明；当同一区块内 idx > 0 时必非空，idx === 0 时仅在顶部触及上限丢弃时非空 */
  gapBefore: string | null
  /** 若该段尾部仍紧随当前 streamEpoch 连续实时流，则为当前 streamEpoch，否则为 null */
  streamEpoch: number | null
  lines: SessionLogDisplayLine[]
}

export interface InFlightHistoryRequest {
  requestId: number
  kind: HistoryRequestKind
  confirmGen: number
  issuedStreamEpoch: number
}

export interface OverlapProbeState {
  baseKind: 'initial' | 'gap_fill'
  confirmGen: number
  issuedStreamEpoch: number
  combinedLines: SessionLogDisplayLine[]
  earliestCursor: string | null
  pagesLoaded: number
}

export interface LogSessionConfig {
  sessionId: number
  instanceId: string | null
  nodeOnline: boolean
  levelFilter: string
  keyword: string
  maxLines: number
  alreadySubscribed?: boolean
}

export interface LogSessionState {
  readonly sessionId: number
  readonly instanceId: string | null
  readonly nodeOnline: boolean
  readonly levelFilter: string
  readonly keyword: string
  maxLines: number

  subState: SubState
  subErrorDetail: string
  confirmGen: number
  hasLoadedInitial: boolean

  paused: boolean
  historyMode: boolean
  pausedNewCount: number
  historyHeldCount: number
  droppedTotal: number
  truncatedAtTop: boolean
  nextCursor: string | null

  loadingLogs: boolean
  loadingMore: boolean
  logsError: string | null
  logsErrorOffline: boolean

  streamEpoch: number
  liveTouchedInEpoch: boolean
  liveDroppedInEpoch: boolean
  liveGapPendingReason: string | null
  gapFillPendingReason: string | null
  /** 在断开连接、仅 dropped 无匹配行或补齐失败时保持可见的尾部缺口 */
  tailGapWarning: string | null

  nextRequestSeq: number
  nextSegmentId: number
  inFlightHistory: InFlightHistoryRequest | null
  overlapProbe: OverlapProbeState | null

  /** 与当前实时流同时间线的连续段 */
  segments: LogSegment[]
  /** 经有限向前回溯仍与实时段无共同 ID 时的独立历史区块（展示于实时区块之前，明确提示先后未知） */
  unanchoredHistory: LogSegment[]
  /** 页面渲染列表（暂停时冻结，仅在显式更早历史/恢复/清屏/非暂停更新时重建） */
  displayItems: LogDisplayItem[]
  displayRevision: number
}

export type LogSessionEffect =
  | {
      type: 'fetch_history'
      sessionId: number
      requestId: number
      kind: HistoryRequestKind
      cursor?: string
    }
  | { type: 'arm_confirm_timeout'; sessionId: number }
  | { type: 'clear_confirm_timeout'; sessionId: number }
  | { type: 'abort_request'; sessionId: number; requestId: number }
  | { type: 'abort_requests'; sessionId: number }

export type LogSessionEvent =
  | { type: 'subscribed'; sessionId: number }
  | { type: 'subscribe_error'; sessionId: number; message: string }
  | { type: 'confirm_timeout'; sessionId: number }
  | { type: 'realtime_chunk'; sessionId: number; chunk: SessionLogChunk }
  | {
      type: 'history_success'
      sessionId: number
      requestId: number
      kind: HistoryRequestKind
      lines: SessionLogLine[]
      nextCursor: string | null
    }
  | {
      type: 'history_failure'
      sessionId: number
      requestId: number
      kind: HistoryRequestKind
      message: string
      isNodeOffline?: boolean
    }
  | { type: 'pause'; sessionId: number }
  | { type: 'resume'; sessionId: number }
  | { type: 'disconnected'; sessionId: number }
  | { type: 'resync'; sessionId: number }
  | { type: 'retry_gap_fill'; sessionId: number }
  | { type: 'load_earlier'; sessionId: number }
  | { type: 'clear_display'; sessionId: number }
  | { type: 'set_max_lines'; sessionId: number; maxLines: number }

export interface LogSessionTransition {
  session: LogSessionState
  effects: LogSessionEffect[]
  prependedDisplayCount: number
}

export const LEVEL_RANK: Record<string, number> = {
  trace: 0,
  debug: 1,
  info: 2,
  warn: 3,
  warning: 3,
  error: 4,
  err: 4,
  fatal: 5,
}

export const UNANCHORED_GAP_TEXT =
  '以上为历史查询区块，以下为实时日志区块；两段之间的先后和是否缺行无法确认'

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
 * - level 表示该级别及以上（如 warn 包含 error）；all 不过滤。
 * - 没有级别的行（line.level 为空）仅在不按级别过滤（all）时显示。
 * - q 为不区分大小写的纯文本包含匹配。
 */
export function matchesLogFilter(
  normalizedLevel: string,
  text: string,
  levelFilter: string,
  keyword: string,
): boolean {
  if (levelFilter !== 'all') {
    const lineRank = LEVEL_RANK[normalizedLevel]
    if (lineRank === undefined) return false
    const minRank = LEVEL_RANK[levelFilter] ?? 0
    if (lineRank < minRank) return false
  }
  const kw = keyword.trim().toLowerCase()
  if (kw && !text.toLowerCase().includes(kw)) {
    return false
  }
  return true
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

function appendSegmentsToDisplay(
  out: LogDisplayItem[],
  segs: LogSegment[],
  keyPrefix: string,
): void {
  for (let i = 0; i < segs.length; i += 1) {
    const seg = segs[i]!
    if (seg.lines.length === 0) continue
    if (i > 0 || seg.gapBefore) {
      const reason = seg.gapBefore ?? '存在未显示日志'
      const text = reason.includes('无法确认') ? reason : `此处有日志未显示（${reason}）`
      const prev = out[out.length - 1]
      if (prev?.kind !== 'gap') {
        out.push({
          kind: 'gap',
          key: `gap:${keyPrefix}:${seg.id}`,
          text,
        })
      }
    }
    for (const line of seg.lines) {
      out.push(line)
    }
  }
}

export function buildDisplayItems(
  segments: LogSegment[],
  tailGapWarning: string | null = null,
  unanchoredHistory: LogSegment[] = [],
): LogDisplayItem[] {
  const out: LogDisplayItem[] = []
  if (unanchoredHistory.length > 0 && segments.length > 0) {
    appendSegmentsToDisplay(out, unanchoredHistory, 'hist')
    const prev = out[out.length - 1]
    if (prev?.kind === 'gap') {
      out[out.length - 1] = {
        kind: 'gap',
        key: 'gap:unanchored-boundary',
        text: UNANCHORED_GAP_TEXT,
      }
    } else {
      out.push({
        kind: 'gap',
        key: 'gap:unanchored-boundary',
        text: UNANCHORED_GAP_TEXT,
      })
    }
    appendSegmentsToDisplay(out, segments, 'live')
  } else if (unanchoredHistory.length > 0) {
    appendSegmentsToDisplay(out, unanchoredHistory, 'hist')
  } else {
    appendSegmentsToDisplay(out, segments, 'live')
  }

  if (tailGapWarning) {
    const prev = out[out.length - 1]
    const warningText = `此处有日志未显示（${tailGapWarning}）`
    if (prev?.kind !== 'gap') {
      out.push({
        kind: 'gap',
        key: 'gap:tail-warning',
        text: warningText,
      })
    } else if (!prev.text.includes(tailGapWarning)) {
      out[out.length - 1] = {
        kind: 'gap',
        key: prev.key,
        text: prev.text === UNANCHORED_GAP_TEXT ? `${prev.text}；${warningText}` : warningText,
      }
    }
  }
  return out
}

function cloneSegments(segments: LogSegment[]): LogSegment[] {
  return segments.map((s) => ({
    id: s.id,
    gapBefore: s.gapBefore,
    streamEpoch: s.streamEpoch,
    lines: [...s.lines],
  }))
}

function collectLineIds(segments: LogSegment[], extra: LogSegment[] = []): Set<string> {
  const ids = new Set<string>()
  for (const seg of segments) {
    for (const line of seg.lines) ids.add(line.lineId)
  }
  for (const seg of extra) {
    for (const line of seg.lines) ids.add(line.lineId)
  }
  return ids
}

function countTotalLines(segments: LogSegment[]): number {
  let total = 0
  for (const seg of segments) {
    total += seg.lines.length
  }
  return total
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

function hasAnyOverlap(segments: LogSegment[], lines: SessionLogDisplayLine[]): boolean {
  if (segments.length === 0 || lines.length === 0) return false
  const ids = new Set<string>()
  for (const l of lines) ids.add(l.lineId)
  for (const seg of segments) {
    if (seg.lines.some((l) => ids.has(l.lineId))) return true
  }
  return false
}

function trimSegmentsFromOldest(segs: LogSegment[], maxKeep: number): boolean {
  let total = countTotalLines(segs)
  if (total <= maxKeep) return false
  while (total > maxKeep && segs.length > 0) {
    const first = segs[0]!
    const excess = total - maxKeep
    if (first.lines.length <= excess) {
      total -= first.lines.length
      segs.shift()
    } else {
      first.lines.splice(0, excess)
      total -= excess
    }
  }
  if (segs.length > 0) {
    segs[0]!.gapBefore = '达到保留上限已丢弃更早日志'
  }
  return true
}

function trimSegmentsFromNewest(segs: LogSegment[], maxKeep: number): boolean {
  let total = countTotalLines(segs)
  if (total <= maxKeep) return false
  while (total > maxKeep && segs.length > 0) {
    const last = segs[segs.length - 1]!
    const excess = total - maxKeep
    if (last.lines.length <= excess) {
      total -= last.lines.length
      segs.pop()
    } else {
      last.lines.splice(last.lines.length - excess, excess)
      last.streamEpoch = null
      total -= excess
    }
  }
  return true
}

function enforceMaxLines(
  session: LogSessionState,
  trimFrom: 'oldest' | 'newest',
): boolean {
  const cap = Math.max(1, session.maxLines)
  const liveTotal = countTotalLines(session.segments)
  const unanchoredTotal = countTotalLines(session.unanchoredHistory)
  if (liveTotal + unanchoredTotal <= cap) return false

  if (trimFrom === 'oldest') {
    let trimmed = false
    // 先裁剪未衔接的历史区块，绝不让旧历史把最新实时行挤出窗口
    if (unanchoredTotal > 0) {
      const keepUnanchored = Math.max(0, cap - liveTotal)
      if (trimSegmentsFromOldest(session.unanchoredHistory, keepUnanchored)) {
        trimmed = true
      }
      if (session.unanchoredHistory.length === 0 && session.segments.length > 0 && !session.segments[0]!.gapBefore) {
        session.segments[0]!.gapBefore = '达到保留上限，未衔接的历史记录已省略'
      }
    }
    const remainingCap = Math.max(0, cap - countTotalLines(session.unanchoredHistory))
    if (countTotalLines(session.segments) > remainingCap) {
      if (trimSegmentsFromOldest(session.segments, Math.max(1, remainingCap))) {
        trimmed = true
      }
    }
    if (trimmed) {
      session.truncatedAtTop = true
      session.nextCursor = null
    }
    return trimmed
  }

  // trimFrom === 'newest'（仅翻看更早历史时从尾部裁剪）
  let trimmed = false
  if (liveTotal > 0) {
    const keepLive = Math.max(0, cap - countTotalLines(session.unanchoredHistory))
    if (trimSegmentsFromNewest(session.segments, keepLive)) {
      trimmed = true
    }
  }
  const rem = Math.max(1, cap - countTotalLines(session.segments))
  if (trimSegmentsFromNewest(session.unanchoredHistory, rem)) {
    trimmed = true
  }
  return trimmed
}

function scheduleGapFill(
  session: LogSessionState,
  effects: LogSessionEffect[],
  reason: string,
): void {
  if (!session.instanceId || !session.nodeOnline || session.subState !== 'subscribed') {
    session.gapFillPendingReason = session.gapFillPendingReason ?? reason
    return
  }
  if (session.paused || session.historyMode || session.inFlightHistory !== null) {
    session.gapFillPendingReason = session.gapFillPendingReason ?? reason
    return
  }
  const requestId = session.nextRequestSeq
  session.nextRequestSeq += 1
  session.inFlightHistory = {
    requestId,
    kind: 'gap_fill',
    confirmGen: session.confirmGen,
    issuedStreamEpoch: session.streamEpoch,
  }
  session.gapFillPendingReason = null
  effects.push({
    type: 'fetch_history',
    sessionId: session.sessionId,
    requestId,
    kind: 'gap_fill',
  })
}

function startInitialFetch(session: LogSessionState, effects: LogSessionEffect[]): void {
  if (!session.instanceId || !session.nodeOnline || session.subState !== 'subscribed') return
  if (session.inFlightHistory !== null) {
    // 若旧在途请求属于早期确认代次，主动取消并重发当前代次的首次查询
    if (session.inFlightHistory.confirmGen < session.confirmGen) {
      effects.push({
        type: 'abort_request',
        sessionId: session.sessionId,
        requestId: session.inFlightHistory.requestId,
      })
      session.inFlightHistory = null
      session.overlapProbe = null
    } else {
      if (session.inFlightHistory.kind !== 'initial') {
        session.gapFillPendingReason = session.gapFillPendingReason ?? '重新拉取最新日志'
      }
      return
    }
  }
  const requestId = session.nextRequestSeq
  session.nextRequestSeq += 1
  session.inFlightHistory = {
    requestId,
    kind: 'initial',
    confirmGen: session.confirmGen,
    issuedStreamEpoch: session.streamEpoch,
  }
  session.loadingLogs = true
  session.logsError = null
  session.logsErrorOffline = false
  effects.push({
    type: 'fetch_history',
    sessionId: session.sessionId,
    requestId,
    kind: 'initial',
  })
}

function filterValidSegments(segs: LogSegment[], excludeIds?: Set<string>): LogSegment[] {
  const seen = new Set<string>(excludeIds)
  const out: LogSegment[] = []
  for (const seg of segs) {
    const clean = seg.lines.filter((line) => {
      if (seen.has(line.lineId)) return false
      seen.add(line.lineId)
      return true
    })
    if (clean.length === 0) continue
    out.push({
      id: seg.id,
      gapBefore: seg.gapBefore,
      streamEpoch: seg.streamEpoch,
      lines: clean,
    })
  }
  for (let i = 1; i < out.length; i += 1) {
    if (!out[i]!.gapBefore) {
      out[i]!.gapBefore = '分段之间存在未显示日志'
    }
  }
  return out
}

function mergePageIntoTargetSegments(
  targetSegs: LogSegment[],
  rawHistory: SessionLogDisplayLine[],
  opts: {
    allowStreamContinuation: boolean
    currentStreamEpoch: number
    isEarlier: boolean
    allocSegId: () => number
    nonOverlapBehavior: 'prepend' | 'append'
    nonOverlapGapReason: string
    excludeIds?: Set<string>
  },
): LogSegment[] {
  const history = dedupeDisplayLines(rawHistory)
  if (history.length === 0) return targetSegs

  if (targetSegs.length === 0) {
    return [
      {
        id: opts.allocSegId(),
        gapBefore: null,
        streamEpoch: opts.allowStreamContinuation ? opts.currentStreamEpoch : null,
        lines: history,
      },
    ]
  }

  const hIndexById = new Map<string, number>()
  for (let i = 0; i < history.length; i += 1) {
    hIndexById.set(history[i]!.lineId, i)
  }

  let firstMatchSegIdx = -1
  let lastMatchSegIdx = -1
  for (let s = 0; s < targetSegs.length; s += 1) {
    const seg = targetSegs[s]!
    if (seg.lines.some((line) => hIndexById.has(line.lineId))) {
      if (firstMatchSegIdx === -1) firstMatchSegIdx = s
      lastMatchSegIdx = s
    }
  }

  if (firstMatchSegIdx === -1) {
    const nextSegs = cloneSegments(targetSegs)
    if (opts.nonOverlapBehavior === 'prepend') {
      if (nextSegs[0]) {
        nextSegs[0].gapBefore = nextSegs[0].gapBefore ?? opts.nonOverlapGapReason
      }
      return filterValidSegments(
        [
          {
            id: opts.allocSegId(),
            gapBefore: null,
            streamEpoch: null,
            lines: history,
          },
          ...nextSegs,
        ],
        opts.excludeIds,
      )
    }
    nextSegs.push({
      id: opts.allocSegId(),
      gapBefore: opts.nonOverlapGapReason,
      streamEpoch: opts.allowStreamContinuation ? opts.currentStreamEpoch : null,
      lines: history,
    })
    return filterValidSegments(nextSegs, opts.excludeIds)
  }

  const prefixSegments = cloneSegments(targetSegs.slice(0, firstMatchSegIdx))
  const suffixSegments = cloneSegments(targetSegs.slice(lastMatchSegIdx + 1))

  const segA = targetSegs[firstMatchSegIdx]!
  let firstOverlapS = -1
  let firstOverlapH = -1
  for (let i = 0; i < segA.lines.length; i += 1) {
    const hIdx = hIndexById.get(segA.lines[i]!.lineId)
    if (hIdx !== undefined) {
      firstOverlapS = i
      firstOverlapH = hIdx
      break
    }
  }

  const segB = targetSegs[lastMatchSegIdx]!
  let lastOverlapS = -1
  let lastOverlapH = -1
  for (let i = segB.lines.length - 1; i >= 0; i -= 1) {
    const hIdx = hIndexById.get(segB.lines[i]!.lineId)
    if (hIdx !== undefined) {
      lastOverlapS = i
      lastOverlapH = hIdx
      break
    }
  }

  const midSegments: LogSegment[] = []
  let leadLines: SessionLogDisplayLine[] = []
  let leadGap = segA.gapBefore

  if (firstOverlapS > 0 && firstOverlapH === 0) {
    leadLines = segA.lines.slice(0, firstOverlapS)
  } else if (firstOverlapS === 0 && firstOverlapH > 0) {
    leadLines = history.slice(0, firstOverlapH)
    if (opts.isEarlier && firstMatchSegIdx === 0) {
      leadGap = null
    }
  } else if (firstOverlapS > 0 && firstOverlapH > 0) {
    midSegments.push({
      id: opts.allocSegId(),
      gapBefore: segA.gapBefore,
      streamEpoch: null,
      lines: segA.lines.slice(0, firstOverlapS),
    })
    leadLines = history.slice(0, firstOverlapH)
    leadGap = '片段衔接前存在未显示日志'
  }

  const extraUnmatchedBeforeH: SessionLogDisplayLine[][] = []
  for (let s = firstMatchSegIdx + 1; s < lastMatchSegIdx; s += 1) {
    const middleSeg = targetSegs[s]!
    const unmatched = middleSeg.lines.filter((l) => !hIndexById.has(l.lineId))
    if (unmatched.length > 0 && unmatched.length === middleSeg.lines.length) {
      extraUnmatchedBeforeH.push(unmatched)
    }
  }

  const coreHistory = history.slice(firstOverlapH, lastOverlapH + 1)
  const bTail = segB.lines.slice(lastOverlapS + 1)
  const hTail = history.slice(lastOverlapH + 1)

  if (bTail.length === 0 || hTail.length === 0) {
    const tailLines = bTail.length > 0 ? bTail : hTail
    const tailContinuesStream =
      suffixSegments.length === 0 &&
      (bTail.length > 0
        ? segB.streamEpoch === opts.currentStreamEpoch
        : segB.streamEpoch === opts.currentStreamEpoch || opts.allowStreamContinuation)

    for (const extra of extraUnmatchedBeforeH) {
      midSegments.push({
        id: opts.allocSegId(),
        gapBefore: leadGap ?? '片段衔接存在未显示日志',
        streamEpoch: null,
        lines: extra,
      })
      leadGap = '历史补齐与已有片段未完全重合'
    }

    midSegments.push({
      id: opts.allocSegId(),
      gapBefore: leadGap,
      streamEpoch: tailContinuesStream ? opts.currentStreamEpoch : null,
      lines: [...leadLines, ...coreHistory, ...tailLines],
    })
  } else {
    midSegments.push({
      id: opts.allocSegId(),
      gapBefore: leadGap,
      streamEpoch: null,
      lines: [...leadLines, ...coreHistory, ...hTail],
    })
    midSegments.push({
      id: opts.allocSegId(),
      gapBefore: '片段衔接后存在未显示日志',
      streamEpoch: suffixSegments.length === 0 ? segB.streamEpoch : null,
      lines: bTail,
    })
  }

  return filterValidSegments([...prefixSegments, ...midSegments, ...suffixSegments], opts.excludeIds)
}

function stitchContiguousPages(
  olderPage: SessionLogDisplayLine[],
  newerCombined: SessionLogDisplayLine[],
): SessionLogDisplayLine[] {
  if (olderPage.length === 0) return newerCombined
  if (newerCombined.length === 0) return dedupeDisplayLines(olderPage)
  const headId = newerCombined[0]!.lineId
  const overlapIdx = olderPage.findIndex((l) => l.lineId === headId)
  if (overlapIdx >= 0) {
    return dedupeDisplayLines([...olderPage.slice(0, overlapIdx), ...newerCombined])
  }
  return dedupeDisplayLines([...olderPage, ...newerCombined])
}

function tryHealUnanchoredIntoSegments(session: LogSessionState): void {
  if (session.unanchoredHistory.length === 0 || session.segments.length === 0) return
  for (let i = 0; i < session.unanchoredHistory.length; i += 1) {
    const histSeg = session.unanchoredHistory[i]!
    if (!hasAnyOverlap(session.segments, histSeg.lines)) continue
    const allocSegId = () => {
      const id = session.nextSegmentId
      session.nextSegmentId += 1
      return id
    }
    session.segments = mergePageIntoTargetSegments(session.segments, histSeg.lines, {
      allowStreamContinuation: false,
      currentStreamEpoch: session.streamEpoch,
      isEarlier: false,
      allocSegId,
      nonOverlapBehavior: 'append',
      nonOverlapGapReason: '片段衔接存在未显示日志',
    })
    session.unanchoredHistory.splice(i, 1)
    i -= 1
  }
}

function applyUnanchoredOrMerge(
  session: LogSessionState,
  candidateLines: SessionLogDisplayLine[],
  opts: {
    baseKind: 'initial' | 'gap_fill'
    allowStreamContinuation: boolean
    earliestCursor: string | null
    setInitialLoaded: boolean
  },
): void {
  const allocSegId = () => {
    const id = session.nextSegmentId
    session.nextSegmentId += 1
    return id
  }

  const candidate = dedupeDisplayLines(candidateLines)
  if (candidate.length === 0) {
    if (opts.setInitialLoaded) {
      session.hasLoadedInitial = true
      session.nextCursor = opts.earliestCursor
      session.truncatedAtTop = false
      session.tailGapWarning = null
    }
    return
  }

  // 若尚无任何实时段，直接作为主连续段保存
  if (session.segments.length === 0 && session.unanchoredHistory.length === 0) {
    session.segments = [
      {
        id: allocSegId(),
        gapBefore: null,
        streamEpoch: opts.allowStreamContinuation ? session.streamEpoch : null,
        lines: candidate,
      },
    ]
    if (opts.setInitialLoaded) {
      session.hasLoadedInitial = true
      session.nextCursor = opts.earliestCursor
      session.truncatedAtTop = false
      session.tailGapWarning = null
    }
    return
  }

  const overlapsSegments = hasAnyOverlap(session.segments, candidate)
  if (overlapsSegments) {
    session.segments = mergePageIntoTargetSegments(session.segments, candidate, {
      allowStreamContinuation: opts.allowStreamContinuation,
      currentStreamEpoch: session.streamEpoch,
      isEarlier: false,
      allocSegId,
      nonOverlapBehavior: 'append',
      nonOverlapGapReason: '历史补齐与已有日志未衔接',
      excludeIds: collectLineIds(session.unanchoredHistory),
    })
    tryHealUnanchoredIntoSegments(session)
    if (opts.setInitialLoaded) {
      session.hasLoadedInitial = true
      session.nextCursor = opts.earliestCursor
      session.truncatedAtTop = false
    }
    session.tailGapWarning = null
    return
  }

  // 无任何共同 ID，且已有实时段：分成历史区块与实时区块保留，显式提示顺序和缺行无法确认，不伪造先后关系
  const liveIds = collectLineIds(session.segments)
  if (hasAnyOverlap(session.unanchoredHistory, candidate)) {
    session.unanchoredHistory = mergePageIntoTargetSegments(session.unanchoredHistory, candidate, {
      allowStreamContinuation: false,
      currentStreamEpoch: session.streamEpoch,
      isEarlier: false,
      allocSegId,
      nonOverlapBehavior: 'append',
      nonOverlapGapReason: '历史查询分段之间存在未显示日志',
      excludeIds: liveIds,
    })
  } else {
    const cleanHist = candidate.filter((l) => !liveIds.has(l.lineId))
    if (cleanHist.length > 0) {
      session.unanchoredHistory = filterValidSegments([
        ...session.unanchoredHistory,
        {
          id: allocSegId(),
          gapBefore: session.unanchoredHistory.length > 0 ? '历史查询分段之间存在未显示日志' : null,
          streamEpoch: null,
          lines: cleanHist,
        },
      ])
    }
  }

  if (opts.setInitialLoaded) {
    session.hasLoadedInitial = true
    session.nextCursor = opts.earliestCursor
    session.truncatedAtTop = false
  }
  session.tailGapWarning = null
}

export function createLogSession(config: LogSessionConfig): LogSessionTransition {
  const canSubscribe = Boolean(config.instanceId && config.nodeOnline)
  const alreadySub = Boolean(canSubscribe && config.alreadySubscribed)

  const session: LogSessionState = {
    sessionId: config.sessionId,
    instanceId: config.instanceId,
    nodeOnline: config.nodeOnline,
    levelFilter: config.levelFilter,
    keyword: config.keyword,
    maxLines: Math.max(1, config.maxLines),

    subState: !canSubscribe ? 'idle' : alreadySub ? 'subscribed' : 'waiting_confirm',
    subErrorDetail: '',
    confirmGen: alreadySub ? 1 : 0,
    hasLoadedInitial: false,

    paused: false,
    historyMode: false,
    pausedNewCount: 0,
    historyHeldCount: 0,
    droppedTotal: 0,
    truncatedAtTop: false,
    nextCursor: null,

    loadingLogs: false,
    loadingMore: false,
    logsError: null,
    logsErrorOffline: false,

    streamEpoch: alreadySub ? 1 : 0,
    liveTouchedInEpoch: false,
    liveDroppedInEpoch: false,
    liveGapPendingReason: null,
    gapFillPendingReason: null,
    tailGapWarning: null,

    nextRequestSeq: 1,
    nextSegmentId: 1,
    inFlightHistory: null,
    overlapProbe: null,

    segments: [],
    unanchoredHistory: [],
    displayItems: [],
    displayRevision: 1,
  }

  const effects: LogSessionEffect[] = []
  if (alreadySub) {
    startInitialFetch(session, effects)
  } else if (canSubscribe) {
    effects.push({ type: 'arm_confirm_timeout', sessionId: session.sessionId })
  }

  return { session, effects, prependedDisplayCount: 0 }
}

function cloneSession(prev: LogSessionState): LogSessionState {
  return {
    ...prev,
    segments: cloneSegments(prev.segments),
    unanchoredHistory: cloneSegments(prev.unanchoredHistory),
    displayItems: [...prev.displayItems],
    inFlightHistory: prev.inFlightHistory ? { ...prev.inFlightHistory } : null,
    overlapProbe: prev.overlapProbe
      ? { ...prev.overlapProbe, combinedLines: [...prev.overlapProbe.combinedLines] }
      : null,
  }
}

export function dispatchLogSessionEvent(
  prevSession: LogSessionState,
  event: LogSessionEvent,
): LogSessionTransition {
  if (event.sessionId !== prevSession.sessionId) {
    return { session: prevSession, effects: [], prependedDisplayCount: 0 }
  }

  const session = cloneSession(prevSession)
  const effects: LogSessionEffect[] = []
  let prependedDisplayCount = 0

  switch (event.type) {
    case 'subscribed': {
      if (!session.instanceId || !session.nodeOnline) break
      effects.push({ type: 'clear_confirm_timeout', sessionId: session.sessionId })
      session.subState = 'subscribed'
      session.subErrorDetail = ''
      session.confirmGen += 1
      session.streamEpoch += 1
      session.liveTouchedInEpoch = false
      session.liveDroppedInEpoch = false

      if (!session.hasLoadedInitial) {
        if (session.segments.length > 0 || session.unanchoredHistory.length > 0) {
          session.liveGapPendingReason = session.liveGapPendingReason ?? '实时连接或设备重连'
          session.tailGapWarning = session.tailGapWarning ?? '连接曾断开，正在重新拉取历史日志以补齐'
          if (!session.paused && !session.historyMode) {
            session.displayItems = buildDisplayItems(
              session.segments,
              session.tailGapWarning,
              session.unanchoredHistory,
            )
          }
        }
        startInitialFetch(session, effects)
      } else {
        session.liveGapPendingReason = '设备或实时连接重新确认订阅'
        session.tailGapWarning = session.tailGapWarning ?? '连接曾断开，正在重新确认并补齐期间日志'
        if (!session.paused && !session.historyMode) {
          session.displayItems = buildDisplayItems(
            session.segments,
            session.tailGapWarning,
            session.unanchoredHistory,
          )
        }
        if (session.inFlightHistory && session.inFlightHistory.confirmGen < session.confirmGen) {
          effects.push({
            type: 'abort_request',
            sessionId: session.sessionId,
            requestId: session.inFlightHistory.requestId,
          })
          session.inFlightHistory = null
          session.overlapProbe = null
        }
        scheduleGapFill(session, effects, '设备或实时连接重新确认订阅')
      }
      break
    }

    case 'subscribe_error': {
      effects.push({ type: 'clear_confirm_timeout', sessionId: session.sessionId })
      session.subState = 'sub_error'
      session.subErrorDetail = event.message || '日志订阅失败'
      session.streamEpoch += 1
      session.liveTouchedInEpoch = false
      session.liveGapPendingReason = '日志订阅失败后中断'
      session.tailGapWarning = `订阅失败：${session.subErrorDetail}`
      if (!session.paused && !session.historyMode && (session.segments.length > 0 || session.unanchoredHistory.length > 0)) {
        session.displayItems = buildDisplayItems(
          session.segments,
          session.tailGapWarning,
          session.unanchoredHistory,
        )
      }
      break
    }

    case 'confirm_timeout': {
      if (session.subState === 'waiting_confirm') {
        session.subState = 'timed_out'
      }
      break
    }

    case 'disconnected': {
      effects.push({ type: 'clear_confirm_timeout', sessionId: session.sessionId })
      session.streamEpoch += 1
      session.liveTouchedInEpoch = false
      session.liveGapPendingReason = '实时连接断开'
      if (session.hasLoadedInitial || session.segments.length > 0 || session.unanchoredHistory.length > 0) {
        session.tailGapWarning = '实时连接断开，断线期间可能有日志未显示'
        if (!session.paused && !session.historyMode) {
          session.displayItems = buildDisplayItems(
            session.segments,
            session.tailGapWarning,
            session.unanchoredHistory,
          )
        }
      }
      if (session.instanceId && session.nodeOnline) {
        session.subState = 'waiting_confirm'
        effects.push({ type: 'arm_confirm_timeout', sessionId: session.sessionId })
      } else {
        session.subState = 'idle'
      }
      break
    }

    case 'resync': {
      if (!session.instanceId || !session.nodeOnline) break
      if (session.subState === 'subscribed') {
        session.streamEpoch += 1
        session.liveTouchedInEpoch = false
        session.liveGapPendingReason = '收到服务端重同步通知'
        session.tailGapWarning = '收到重同步通知，正在补齐期间日志'
        if (!session.paused && !session.historyMode && (session.segments.length > 0 || session.unanchoredHistory.length > 0)) {
          session.displayItems = buildDisplayItems(
            session.segments,
            session.tailGapWarning,
            session.unanchoredHistory,
          )
        }
        if (session.hasLoadedInitial) {
          scheduleGapFill(session, effects, '收到服务端重同步通知')
        } else {
          startInitialFetch(session, effects)
        }
      }
      break
    }

    case 'retry_gap_fill': {
      if (!session.instanceId || !session.nodeOnline || session.subState !== 'subscribed') break
      if (!session.hasLoadedInitial) {
        startInitialFetch(session, effects)
      } else {
        scheduleGapFill(session, effects, '手动重试补齐')
      }
      break
    }

    case 'pause': {
      if (!session.paused) {
        session.paused = true
        session.pausedNewCount = 0
      }
      break
    }

    case 'resume': {
      if (session.paused) {
        session.paused = false
        session.pausedNewCount = 0
        if (!session.historyMode) {
          session.displayItems = buildDisplayItems(
            session.segments,
            session.tailGapWarning,
            session.unanchoredHistory,
          )
          session.displayRevision += 1
        }
        if (session.gapFillPendingReason !== null) {
          const reason = session.gapFillPendingReason
          session.gapFillPendingReason = null
          scheduleGapFill(session, effects, reason)
        }
      }
      break
    }

    case 'realtime_chunk': {
      const dropped = typeof event.chunk.dropped === 'number' && event.chunk.dropped > 0 ? event.chunk.dropped : 0
      if (dropped > 0) {
        session.droppedTotal += dropped
        session.streamEpoch += 1
        session.liveDroppedInEpoch = true
        session.liveGapPendingReason = '限速丢行'
        session.tailGapWarning = `限速丢弃 ${dropped} 行，待补齐`
      }
      session.liveTouchedInEpoch = true

      const existingIds = collectLineIds(session.segments, session.unanchoredHistory)
      const built = buildDisplayLines(event.chunk.lines)
      const allMatched = dedupeDisplayLines(
        built.filter((item) =>
          matchesLogFilter(item.normalizedLevel, item.text, session.levelFilter, session.keyword),
        ),
      )
      const matched = allMatched.filter((item) => !existingIds.has(item.lineId))

      if (session.historyMode) {
        session.historyHeldCount += matched.length
        if (dropped > 0) {
          session.gapFillPendingReason = session.gapFillPendingReason ?? '实时日志触发限速丢行'
        }
        break
      }

      if (allMatched.length > 0) {
        const allocSegId = () => {
          const id = session.nextSegmentId
          session.nextSegmentId += 1
          return id
        }
        if (hasAnyOverlap(session.segments, allMatched)) {
          // 实时块与现有连续段有共同 ID（例如历史先行返回 [180..215] 后实时块才送达 [178..182]），按锚点就地拼接
          session.segments = mergePageIntoTargetSegments(session.segments, allMatched, {
            allowStreamContinuation: true,
            currentStreamEpoch: session.streamEpoch,
            isEarlier: false,
            allocSegId,
            nonOverlapBehavior: 'append',
            nonOverlapGapReason: session.liveGapPendingReason ?? '实时流分段衔接',
            excludeIds: collectLineIds(session.unanchoredHistory),
          })
          tryHealUnanchoredIntoSegments(session)
          session.liveGapPendingReason = null
          session.tailGapWarning = null
        } else if (matched.length > 0) {
          const last = session.segments[session.segments.length - 1]
          if (last && last.streamEpoch === session.streamEpoch && session.liveGapPendingReason === null) {
            last.lines.push(...matched)
          } else {
            const gapText =
              session.segments.length > 0
                ? (session.liveGapPendingReason ?? '实时流分段衔接')
                : dropped > 0
                  ? '限速丢行'
                  : null
            session.segments.push({
              id: allocSegId(),
              gapBefore: gapText,
              streamEpoch: session.streamEpoch,
              lines: matched,
            })
            session.liveGapPendingReason = null
            // 若 matched 非空，本段的 gapBefore 已明确标出断档位置，无需在段尾重复附加 tailGapWarning
            session.tailGapWarning = null
          }
        }

        if (matched.length > 0) {
          enforceMaxLines(session, 'oldest')
          if (session.paused) {
            session.pausedNewCount += matched.length
          } else {
            session.displayItems = buildDisplayItems(
              session.segments,
              session.tailGapWarning,
              session.unanchoredHistory,
            )
            session.displayRevision += 1
          }
        }
      } else if (dropped > 0 && !session.paused) {
        session.displayItems = buildDisplayItems(
          session.segments,
          session.tailGapWarning,
          session.unanchoredHistory,
        )
      }

      if (dropped > 0) {
        if (session.hasLoadedInitial) {
          scheduleGapFill(session, effects, '实时日志触发限速丢行')
        } else {
          session.gapFillPendingReason = session.gapFillPendingReason ?? '实时日志触发限速丢行'
        }
      }
      break
    }

    case 'load_earlier': {
      if (
        !session.instanceId ||
        !session.nodeOnline ||
        session.subState !== 'subscribed' ||
        !session.nextCursor ||
        session.inFlightHistory !== null
      ) {
        break
      }
      session.historyMode = true
      const requestId = session.nextRequestSeq
      session.nextRequestSeq += 1
      session.inFlightHistory = {
        requestId,
        kind: 'earlier',
        confirmGen: session.confirmGen,
        issuedStreamEpoch: session.streamEpoch,
      }
      session.loadingMore = true
      session.logsError = null
      session.logsErrorOffline = false
      effects.push({
        type: 'fetch_history',
        sessionId: session.sessionId,
        requestId,
        kind: 'earlier',
        cursor: session.nextCursor,
      })
      break
    }

    case 'history_success': {
      if (!session.inFlightHistory || session.inFlightHistory.requestId !== event.requestId) {
        break
      }
      const req = session.inFlightHistory
      session.inFlightHistory = null

      const built = buildDisplayLines(event.lines)
      const filteredHistory = built.filter((item) =>
        matchesLogFilter(item.normalizedLevel, item.text, session.levelFilter, session.keyword),
      )

      // 只有当前订阅确认代次的有效查询能结束首次加载；旧代次在重连确认前返回的首次结果仅作断线前暂存，保留尾部缺口等待当前代次补齐
      const isCurrentConfirmValid =
        req.confirmGen === session.confirmGen && session.subState === 'subscribed'

      if (req.kind === 'initial' && !isCurrentConfirmValid) {
        session.loadingLogs = false
        session.overlapProbe = null
        applyUnanchoredOrMerge(session, filteredHistory, {
          baseKind: 'initial',
          allowStreamContinuation: false,
          earliestCursor: event.nextCursor,
          setInitialLoaded: false,
        })
        session.hasLoadedInitial = false
        session.tailGapWarning = session.tailGapWarning ?? '实时连接已断开，重连确认后将补齐断线期间日志'
        enforceMaxLines(session, 'oldest')
        if (!session.paused && !session.historyMode) {
          session.displayItems = buildDisplayItems(
            session.segments,
            session.tailGapWarning,
            session.unanchoredHistory,
          )
        }
        break
      }

      if (req.kind === 'earlier') {
        session.loadingMore = false
        session.logsError = null
        session.logsErrorOffline = false
        const prevDisplayLen = session.displayItems.length
        const allocSegId = () => {
          const id = session.nextSegmentId
          session.nextSegmentId += 1
          return id
        }
        if (session.unanchoredHistory.length > 0) {
          session.unanchoredHistory = mergePageIntoTargetSegments(
            session.unanchoredHistory,
            filteredHistory,
            {
              allowStreamContinuation: false,
              currentStreamEpoch: session.streamEpoch,
              isEarlier: true,
              allocSegId,
              nonOverlapBehavior: 'prepend',
              nonOverlapGapReason: '更早历史与后续日志未衔接',
              excludeIds: collectLineIds(session.segments),
            },
          )
        } else {
          session.segments = mergePageIntoTargetSegments(session.segments, filteredHistory, {
            allowStreamContinuation: false,
            currentStreamEpoch: session.streamEpoch,
            isEarlier: true,
            allocSegId,
            nonOverlapBehavior: 'prepend',
            nonOverlapGapReason: '更早历史与后续日志未衔接',
          })
        }
        session.nextCursor = event.nextCursor
        const trimmed = enforceMaxLines(session, 'newest')
        if (trimmed && session.paused) {
          session.gapFillPendingReason = session.gapFillPendingReason ?? '翻看历史时尾部已裁剪'
        }
        const nextDisplay = buildDisplayItems(
          session.segments,
          session.tailGapWarning,
          session.unanchoredHistory,
        )
        session.displayItems = nextDisplay
        prependedDisplayCount = Math.max(0, nextDisplay.length - prevDisplayLen)
        if (session.gapFillPendingReason !== null) {
          const pendingReason = session.gapFillPendingReason
          session.gapFillPendingReason = null
          scheduleGapFill(session, effects, pendingReason)
        }
        break
      }

      // 处理 initial / gap_fill / probe_overlap
      session.logsError = null
      session.logsErrorOffline = false

      let baseKind: 'initial' | 'gap_fill'
      let issuedStreamEpoch: number
      let candidateLines: SessionLogDisplayLine[]
      let pagesLoaded: number
      const earliestCursor = event.nextCursor

      if (req.kind === 'probe_overlap' && session.overlapProbe) {
        baseKind = session.overlapProbe.baseKind
        issuedStreamEpoch = session.overlapProbe.issuedStreamEpoch
        candidateLines = stitchContiguousPages(filteredHistory, session.overlapProbe.combinedLines)
        pagesLoaded = session.overlapProbe.pagesLoaded + 1
      } else {
        baseKind = req.kind === 'initial' ? 'initial' : 'gap_fill'
        issuedStreamEpoch = req.issuedStreamEpoch
        candidateLines = dedupeDisplayLines(filteredHistory)
        pagesLoaded = 1
      }

      const needProbeForOverlap =
        session.segments.length > 0 &&
        candidateLines.length > 0 &&
        !hasAnyOverlap(session.segments, candidateLines) &&
        earliestCursor !== null &&
        pagesLoaded < MAX_OVERLAP_PROBE_PAGES &&
        isCurrentConfirmValid &&
        !session.paused &&
        !session.historyMode

      if (needProbeForOverlap) {
        session.overlapProbe = {
          baseKind,
          confirmGen: req.confirmGen,
          issuedStreamEpoch,
          combinedLines: candidateLines,
          earliestCursor,
          pagesLoaded,
        }
        const probeReqId = session.nextRequestSeq
        session.nextRequestSeq += 1
        session.inFlightHistory = {
          requestId: probeReqId,
          kind: 'probe_overlap',
          confirmGen: session.confirmGen,
          issuedStreamEpoch: session.streamEpoch,
        }
        effects.push({
          type: 'fetch_history',
          sessionId: session.sessionId,
          requestId: probeReqId,
          kind: 'probe_overlap',
          cursor: earliestCursor,
        })
        break
      }

      session.overlapProbe = null
      session.loadingLogs = false
      session.loadingMore = false

      const canContinueLive =
        baseKind === 'initial' &&
        !session.liveTouchedInEpoch &&
        !session.liveDroppedInEpoch &&
        session.liveGapPendingReason === null &&
        issuedStreamEpoch === session.streamEpoch &&
        isCurrentConfirmValid

      applyUnanchoredOrMerge(session, candidateLines, {
        baseKind,
        allowStreamContinuation: canContinueLive,
        earliestCursor,
        setInitialLoaded: baseKind === 'initial' && isCurrentConfirmValid,
      })

      enforceMaxLines(session, 'oldest')
      if (!session.paused && !session.historyMode) {
        session.displayItems = buildDisplayItems(
          session.segments,
          session.tailGapWarning,
          session.unanchoredHistory,
        )
        if (baseKind === 'initial') {
          session.displayRevision += 1
        }
      }

      if (session.gapFillPendingReason !== null) {
        const pendingReason = session.gapFillPendingReason
        session.gapFillPendingReason = null
        scheduleGapFill(session, effects, pendingReason)
      }
      break
    }

    case 'history_failure': {
      if (!session.inFlightHistory || session.inFlightHistory.requestId !== event.requestId) {
        break
      }
      session.inFlightHistory = null
      session.loadingLogs = false
      session.loadingMore = false

      if (event.kind === 'probe_overlap' && session.overlapProbe) {
        const probe = session.overlapProbe
        session.overlapProbe = null
        applyUnanchoredOrMerge(session, probe.combinedLines, {
          baseKind: probe.baseKind,
          allowStreamContinuation: false,
          earliestCursor: probe.earliestCursor,
          setInitialLoaded: probe.baseKind === 'initial' && probe.confirmGen === session.confirmGen,
        })
        session.tailGapWarning = `尝试向前寻找共同 ID 失败：${event.message}`
        enforceMaxLines(session, 'oldest')
        if (!session.paused && !session.historyMode) {
          session.displayItems = buildDisplayItems(
            session.segments,
            session.tailGapWarning,
            session.unanchoredHistory,
          )
        }
        break
      }

      if (event.kind === 'gap_fill') {
        const failReason = event.message ? `补齐失败：${event.message}` : '补齐失败'
        session.liveGapPendingReason =
          session.liveGapPendingReason && !session.liveGapPendingReason.includes('补齐失败')
            ? `${session.liveGapPendingReason}，且${failReason}`
            : failReason
        session.tailGapWarning = failReason
        if (!session.paused && !session.historyMode) {
          session.displayItems = buildDisplayItems(
            session.segments,
            session.tailGapWarning,
            session.unanchoredHistory,
          )
        }
        session.gapFillPendingReason = null
      } else {
        session.logsError = event.message
        session.logsErrorOffline = Boolean(event.isNodeOffline)
        if (event.kind === 'initial' && (session.segments.length > 0 || session.liveTouchedInEpoch)) {
          session.tailGapWarning = `初始历史加载失败：${event.message}`
          if (!session.paused && !session.historyMode) {
            session.displayItems = buildDisplayItems(
              session.segments,
              session.tailGapWarning,
              session.unanchoredHistory,
            )
          }
        }
      }
      break
    }

    case 'clear_display': {
      session.segments = []
      session.unanchoredHistory = []
      session.overlapProbe = null
      session.displayItems = []
      session.nextCursor = null
      session.truncatedAtTop = false
      session.pausedNewCount = 0
      session.historyHeldCount = 0
      session.droppedTotal = 0
      session.liveGapPendingReason = null
      session.gapFillPendingReason = null
      session.tailGapWarning = null
      break
    }

    case 'set_max_lines': {
      session.maxLines = Math.max(1, event.maxLines)
      enforceMaxLines(session, 'oldest')
      if (!session.paused && !session.historyMode) {
        session.displayItems = buildDisplayItems(
          session.segments,
          session.tailGapWarning,
          session.unanchoredHistory,
        )
      }
      break
    }
  }

  return { session, effects, prependedDisplayCount }
}
