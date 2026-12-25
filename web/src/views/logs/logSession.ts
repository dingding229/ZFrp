/**
 * 独立日志会话模块（不依赖 Vue 与网络）。
 *
 * 设计要点：
 * 1. 一个会话唯一对应一次（实例、筛选条件、订阅）生命周期；切实例、改筛选、刷新都创建新会话，
 *    旧会话的所有异步回调因 sessionId 不匹配而被直接忽略。
 * 2. 所有数据按“连续段（LogSegment）”保存：只有能证明相邻的行（同一连续实时纪元、同一历史页、
 *    或经共同 LogLine.id 衔接）才放在同一段；段与段之间固定输出“此处有日志未显示”。
 * 3. 同一会话同时最多只有 1 个历史/补齐请求在途，避免竞态覆盖与并发重复拉取。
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
export type HistoryRequestKind = 'initial' | 'earlier' | 'gap_fill'

export interface LogSegment {
  id: number
  /** 段前缺口说明；当 idx > 0 时必非空，idx === 0 时仅在顶部触及上限丢弃时非空 */
  gapBefore: string | null
  /** 若该段尾部仍紧随当前 streamEpoch 连续实时流，则为当前 streamEpoch，否则为 null */
  streamEpoch: number | null
  lines: SessionLogDisplayLine[]
}

export interface InFlightHistoryRequest {
  requestId: number
  kind: HistoryRequestKind
  issuedStreamEpoch: number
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
  /** 仅有初始数据且无后续新行时，若 gap_fill 失败则直接在列表尾部显式展示补齐失败提示 */
  tailGapWarning: string | null

  nextRequestSeq: number
  nextSegmentId: number
  nextGapSeq: number
  inFlightHistory: InFlightHistoryRequest | null

  segments: LogSegment[]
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

export function buildDisplayItems(
  segments: LogSegment[],
  tailGapWarning: string | null = null,
): LogDisplayItem[] {
  const out: LogDisplayItem[] = []
  for (let i = 0; i < segments.length; i += 1) {
    const seg = segments[i]!
    if (seg.lines.length === 0) continue
    if (i > 0 || seg.gapBefore) {
      const reason = seg.gapBefore ?? '存在未显示日志'
      out.push({
        kind: 'gap',
        key: `gap:${seg.id}`,
        text: `此处有日志未显示（${reason}）`,
      })
    }
    for (const line of seg.lines) {
      out.push(line)
    }
  }
  if (tailGapWarning) {
    out.push({
      kind: 'gap',
      key: 'gap:tail-warning',
      text: `此处有日志未显示（${tailGapWarning}）`,
    })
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

function collectLineIds(segments: LogSegment[]): Set<string> {
  const ids = new Set<string>()
  for (const seg of segments) {
    for (const line of seg.lines) {
      ids.add(line.lineId)
    }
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

function enforceMaxLines(
  session: LogSessionState,
  trimFrom: 'oldest' | 'newest',
): boolean {
  const cap = Math.max(1, session.maxLines)
  let total = countTotalLines(session.segments)
  if (total <= cap) return false

  if (trimFrom === 'oldest') {
    while (total > cap && session.segments.length > 0) {
      const first = session.segments[0]!
      const excess = total - cap
      if (first.lines.length <= excess) {
        total -= first.lines.length
        session.segments.shift()
      } else {
        first.lines.splice(0, excess)
        total -= excess
      }
    }
    if (session.segments.length > 0) {
      session.segments[0]!.gapBefore = '达到保留上限已丢弃更早日志'
    }
    session.truncatedAtTop = true
    session.nextCursor = null
    return true
  }

  // trimFrom === 'newest'（仅在翻看更早历史触及上限时丢弃尾部最新行）
  while (total > cap && session.segments.length > 0) {
    const last = session.segments[session.segments.length - 1]!
    const excess = total - cap
    if (last.lines.length <= excess) {
      total -= last.lines.length
      session.segments.pop()
    } else {
      last.lines.splice(last.lines.length - excess, excess)
      last.streamEpoch = null
      total -= excess
    }
  }
  return true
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
    if (session.inFlightHistory.kind !== 'initial') {
      session.gapFillPendingReason = session.gapFillPendingReason ?? '重新拉取最新日志'
    }
    return
  }
  const requestId = session.nextRequestSeq
  session.nextRequestSeq += 1
  session.inFlightHistory = {
    requestId,
    kind: 'initial',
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

function filterValidSegments(segs: LogSegment[]): LogSegment[] {
  const seen = new Set<string>()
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

function mergeHistorySegments(
  session: LogSessionState,
  rawHistory: SessionLogDisplayLine[],
  kind: HistoryRequestKind,
  issuedStreamEpoch: number,
): void {
  const history = dedupeDisplayLines(rawHistory)
  if (history.length === 0) {
    if (session.segments.length === 0) {
      session.segments = []
    }
    return
  }

  const allocSegId = () => {
    const id = session.nextSegmentId
    session.nextSegmentId += 1
    return id
  }

  if (session.segments.length === 0) {
    // 若在当前纪元未出现断线/丢行且尚未收到过实时行，协议保证订阅确认位置与历史末尾可接续后续实时块
    const canContinueLive =
      kind !== 'earlier' &&
      !session.liveTouchedInEpoch &&
      !session.liveDroppedInEpoch &&
      session.liveGapPendingReason === null &&
      issuedStreamEpoch === session.streamEpoch
    session.segments = [
      {
        id: allocSegId(),
        gapBefore: null,
        streamEpoch: canContinueLive ? session.streamEpoch : null,
        lines: history,
      },
    ]
    return
  }

  const hIndexById = new Map<string, number>()
  for (let i = 0; i < history.length; i += 1) {
    hIndexById.set(history[i]!.lineId, i)
  }

  let firstMatchSegIdx = -1
  let lastMatchSegIdx = -1
  for (let s = 0; s < session.segments.length; s += 1) {
    const seg = session.segments[s]!
    if (seg.lines.some((line) => hIndexById.has(line.lineId))) {
      if (firstMatchSegIdx === -1) firstMatchSegIdx = s
      lastMatchSegIdx = s
    }
  }

  // 无共同 id：无法证明相邻，保持分段并用缺口提示分隔
  if (firstMatchSegIdx === -1) {
    if (kind === 'earlier') {
      const nextSegs = cloneSegments(session.segments)
      if (nextSegs[0]) {
        nextSegs[0].gapBefore = nextSegs[0].gapBefore ?? '更早历史与后续日志未衔接'
      }
      session.segments = filterValidSegments([
        { id: allocSegId(), gapBefore: null, streamEpoch: null, lines: history },
        ...nextSegs,
      ])
      return
    }

    const nextSegs = cloneSegments(session.segments)
    const gapText =
      kind === 'gap_fill' ? '历史补齐与已有日志未衔接' : '实时缓冲与最新历史之间存在未显示日志'
    const canContinueLive =
      !session.liveTouchedInEpoch &&
      !session.liveDroppedInEpoch &&
      session.liveGapPendingReason === null &&
      issuedStreamEpoch === session.streamEpoch
    nextSegs.push({
      id: allocSegId(),
      gapBefore: gapText,
      streamEpoch: canContinueLive ? session.streamEpoch : null,
      lines: history,
    })
    session.segments = filterValidSegments(nextSegs)
    return
  }

  // 存在共同 id：合并 firstMatchSegIdx..lastMatchSegIdx 范围内被 history 证明连续的段
  const prefixSegments = cloneSegments(session.segments.slice(0, firstMatchSegIdx))
  const suffixSegments = cloneSegments(session.segments.slice(lastMatchSegIdx + 1))

  const segA = session.segments[firstMatchSegIdx]!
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

  const segB = session.segments[lastMatchSegIdx]!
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
    if (kind === 'earlier' && firstMatchSegIdx === 0) {
      leadGap = null
    }
  } else if (firstOverlapS > 0 && firstOverlapH > 0) {
    midSegments.push({
      id: allocSegId(),
      gapBefore: segA.gapBefore,
      streamEpoch: null,
      lines: segA.lines.slice(0, firstOverlapS),
    })
    leadLines = history.slice(0, firstOverlapH)
    leadGap = '片段衔接前存在未显示日志'
  }

  // 若中间夹有与 history 完全不重叠的异常段，保留该段以防静默丢行
  const extraUnmatchedBeforeH: SessionLogDisplayLine[][] = []
  for (let s = firstMatchSegIdx + 1; s < lastMatchSegIdx; s += 1) {
    const middleSeg = session.segments[s]!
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
        ? segB.streamEpoch === session.streamEpoch
        : segB.streamEpoch === session.streamEpoch ||
          (!session.liveTouchedInEpoch &&
            !session.liveDroppedInEpoch &&
            session.liveGapPendingReason === null &&
            issuedStreamEpoch === session.streamEpoch))

    for (const extra of extraUnmatchedBeforeH) {
      midSegments.push({
        id: allocSegId(),
        gapBefore: leadGap ?? '片段衔接存在未显示日志',
        streamEpoch: null,
        lines: extra,
      })
      leadGap = '历史补齐与已有片段未完全重合'
    }

    midSegments.push({
      id: allocSegId(),
      gapBefore: leadGap,
      streamEpoch: tailContinuesStream ? session.streamEpoch : null,
      lines: [...leadLines, ...coreHistory, ...tailLines],
    })
  } else {
    midSegments.push({
      id: allocSegId(),
      gapBefore: leadGap,
      streamEpoch: null,
      lines: [...leadLines, ...coreHistory, ...hTail],
    })
    midSegments.push({
      id: allocSegId(),
      gapBefore: '片段衔接后存在未显示日志',
      streamEpoch: suffixSegments.length === 0 ? segB.streamEpoch : null,
      lines: bTail,
    })
  }

  session.segments = filterValidSegments([...prefixSegments, ...midSegments, ...suffixSegments])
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
    nextGapSeq: 1,
    inFlightHistory: null,

    segments: [],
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
    displayItems: [...prev.displayItems],
    inFlightHistory: prev.inFlightHistory ? { ...prev.inFlightHistory } : null,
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
      session.streamEpoch += 1
      session.liveTouchedInEpoch = false
      session.liveDroppedInEpoch = false

      if (!session.hasLoadedInitial) {
        if (session.segments.length > 0) {
          session.liveGapPendingReason = session.liveGapPendingReason ?? '实时连接或设备重连'
        }
        startInitialFetch(session, effects)
      } else {
        session.liveGapPendingReason = '设备或实时连接重新确认订阅'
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
        if (session.hasLoadedInitial) {
          scheduleGapFill(session, effects, '收到服务端重同步通知')
        } else {
          startInitialFetch(session, effects)
        }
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
          session.displayItems = buildDisplayItems(session.segments, session.tailGapWarning)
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
      }
      session.liveTouchedInEpoch = true

      const existingIds = collectLineIds(session.segments)
      const built = buildDisplayLines(event.chunk.lines)
      const matched = dedupeDisplayLines(
        built.filter(
          (item) =>
            !existingIds.has(item.lineId) &&
            matchesLogFilter(item.normalizedLevel, item.text, session.levelFilter, session.keyword),
        ),
      )

      if (session.historyMode) {
        session.historyHeldCount += matched.length
        if (dropped > 0) {
          session.gapFillPendingReason = session.gapFillPendingReason ?? '实时日志触发限速丢行'
        }
        break
      }

      if (matched.length > 0) {
        const last = session.segments[session.segments.length - 1]
        if (last && last.streamEpoch === session.streamEpoch && session.liveGapPendingReason === null) {
          last.lines.push(...matched)
        } else {
          const segId = session.nextSegmentId
          session.nextSegmentId += 1
          const gapText =
            session.segments.length > 0
              ? (session.liveGapPendingReason ?? '实时流分段衔接')
              : dropped > 0
                ? '限速丢行'
                : null
          session.segments.push({
            id: segId,
            gapBefore: gapText,
            streamEpoch: session.streamEpoch,
            lines: matched,
          })
          session.liveGapPendingReason = null
          session.tailGapWarning = null
        }

        enforceMaxLines(session, 'oldest')
        if (session.paused) {
          session.pausedNewCount += matched.length
        } else {
          session.displayItems = buildDisplayItems(session.segments, session.tailGapWarning)
          session.displayRevision += 1
        }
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
      session.loadingLogs = false
      session.loadingMore = false
      session.logsError = null
      session.logsErrorOffline = false

      const built = buildDisplayLines(event.lines)
      const filteredHistory = built.filter((item) =>
        matchesLogFilter(item.normalizedLevel, item.text, session.levelFilter, session.keyword),
      )

      const prevDisplayLen = session.displayItems.length
      mergeHistorySegments(session, filteredHistory, event.kind, req.issuedStreamEpoch)
      session.tailGapWarning = null

      if (event.kind === 'initial') {
        session.hasLoadedInitial = true
        session.nextCursor = event.nextCursor
        session.truncatedAtTop = false
      } else if (event.kind === 'earlier') {
        session.nextCursor = event.nextCursor
      }

      if (event.kind === 'earlier') {
        const trimmed = enforceMaxLines(session, 'newest')
        if (trimmed && session.paused) {
          session.gapFillPendingReason = session.gapFillPendingReason ?? '翻看历史时尾部已裁剪'
        }
        const nextDisplay = buildDisplayItems(session.segments, session.tailGapWarning)
        session.displayItems = nextDisplay
        prependedDisplayCount = Math.max(0, nextDisplay.length - prevDisplayLen)
      } else {
        enforceMaxLines(session, 'oldest')
        if (!session.paused && !session.historyMode) {
          session.displayItems = buildDisplayItems(session.segments, session.tailGapWarning)
          if (event.kind === 'initial') {
            session.displayRevision += 1
          }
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

      if (event.kind === 'gap_fill') {
        const failReason = event.message ? `补齐失败：${event.message}` : '补齐失败'
        if (session.liveGapPendingReason) {
          session.liveGapPendingReason = `${session.liveGapPendingReason}，且${failReason}`
        } else {
          session.liveGapPendingReason = failReason
        }
        if (session.segments.length > 0) {
          const idx = session.segments.length - 1
          const seg = session.segments[idx]!
          if (idx > 0 && seg.gapBefore && !seg.gapBefore.includes('补齐失败') && session.liveTouchedInEpoch) {
            seg.gapBefore = `${seg.gapBefore}，且${failReason}`
            session.tailGapWarning = null
          } else {
            session.tailGapWarning = session.liveGapPendingReason
          }
          if (!session.paused && !session.historyMode) {
            session.displayItems = buildDisplayItems(session.segments, session.tailGapWarning)
          }
        }
        // 不因本次补齐失败立即重入循环；清掉已消费的同一失败原因
        session.gapFillPendingReason = null
      } else {
        session.logsError = event.message
        session.logsErrorOffline = Boolean(event.isNodeOffline)
      }
      break
    }

    case 'clear_display': {
      session.segments = []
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
        session.displayItems = buildDisplayItems(session.segments, session.tailGapWarning)
      }
      break
    }
  }

  return { session, effects, prependedDisplayCount }
}
