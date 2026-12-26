import {
  buildDisplayLines,
  comparePos,
  type LogDisplayItem,
  type LogRange,
  type SessionLogDisplayLine,
  type SessionLogLine,
} from './logContract'

export interface HistoryPageRecord {
  pageId: number
  lines: SessionLogDisplayLine[]
  covered: LogRange | null
}

export interface HistoryListState {
  posEpoch: string | null
  epochChangedNotice: boolean
  cursorInvalidNotice: boolean
  pages: HistoryPageRecord[]
  displayItems: LogDisplayItem[]
  lineCount: number
  nextCursor: string | null
  trimmedNewest: boolean
  loading: boolean
  error: string | null
  errorOffline: boolean
  inFlight: { requestId: number; cursor?: string } | null
  nextPageSeq: number
}

export function createHistoryList(): HistoryListState {
  return {
    posEpoch: null,
    epochChangedNotice: false,
    cursorInvalidNotice: false,
    pages: [],
    displayItems: [],
    lineCount: 0,
    nextCursor: null,
    trimmedNewest: false,
    loading: false,
    error: null,
    errorOffline: false,
    inFlight: null,
    nextPageSeq: 1,
  }
}

export function cloneHistoryList(prev: HistoryListState): HistoryListState {
  return {
    ...prev,
    pages: prev.pages.map((p) => ({
      pageId: p.pageId,
      lines: [...p.lines],
      covered: p.covered ? { ...p.covered } : null,
    })),
    displayItems: [...prev.displayItems],
    inFlight: prev.inFlight ? { ...prev.inFlight } : null,
  }
}

export function finishHistoryRequest(
  h: HistoryListState,
  error: string | null = null,
  offline = false,
): void {
  h.inFlight = null
  h.loading = false
  h.error = error
  h.errorOffline = offline
}

export function buildHistoryDisplayItems(pages: HistoryPageRecord[]): {
  displayItems: LogDisplayItem[]
  lineCount: number
} {
  const out: LogDisplayItem[] = []
  const seenIds = new Set<string>()
  let prevCoverage: LogRange | null = null
  let emittedAnyLine = false
  let pendingGap = false
  let lineCount = 0

  for (let i = 0; i < pages.length; i += 1) {
    const page = pages[i]!
    const uniqueLines: SessionLogDisplayLine[] = []
    const sorted = [...page.lines].sort(
      (a, b) => comparePos(a.pos, b.pos) || comparePos(a.lineId, b.lineId),
    )
    for (const line of sorted) {
      if (seenIds.has(line.lineId)) continue
      seenIds.add(line.lineId)
      uniqueLines.push(line)
    }

    if (page.covered === null) {
      if (emittedAnyLine) pendingGap = true
      prevCoverage = null
    } else {
      if (emittedAnyLine) {
        if (prevCoverage === null || comparePos(prevCoverage.end, page.covered.start) < 0) {
          pendingGap = true
        }
      }
      if (prevCoverage && !pendingGap) {
        const end: string =
          comparePos(prevCoverage.end, page.covered.end) >= 0 ? prevCoverage.end : page.covered.end
        prevCoverage = { start: prevCoverage.start, end }
      } else {
        prevCoverage = { ...page.covered }
      }
    }

    if (pendingGap && uniqueLines.length > 0) {
      out.push({
        kind: 'gap',
        key: `hist-gap:${page.pageId}:${uniqueLines[0]!.lineId}`,
        text: '此处可能缺少日志',
      })
      pendingGap = false
    }

    for (const line of uniqueLines) {
      out.push(line)
      lineCount += 1
      emittedAnyLine = true
    }
  }

  return { displayItems: out, lineCount }
}

/** 历史列表达到保留上限时，从较新端裁剪，保留用户向前翻出的更早页。 */
export function trimHistoryToMaxLines(h: HistoryListState, maxLines: number): void {
  const cap = Math.max(1, maxLines)
  const rebuilt = buildHistoryDisplayItems(h.pages)
  if (rebuilt.lineCount <= cap) {
    h.displayItems = rebuilt.displayItems
    h.lineCount = rebuilt.lineCount
    return
  }

  // 从最新页末尾逐行删减直到保留总数不超过 cap
  let excess = rebuilt.lineCount - cap
  for (let i = h.pages.length - 1; i >= 0 && excess > 0; i -= 1) {
    const page = h.pages[i]!
    if (page.lines.length <= excess) {
      excess -= page.lines.length
      page.lines = []
      if (i > 0) h.pages.splice(i, 1)
    } else {
      page.lines.sort((a, b) => comparePos(a.pos, b.pos) || comparePos(a.lineId, b.lineId))
      const keepCount = page.lines.length - excess
      const firstDropped = page.lines[keepCount]!
      const lastKept = page.lines[keepCount - 1]!
      page.lines.splice(keepCount, excess)
      if (page.covered && page.lines.length > 0) {
        // 半开区间右端不含，必须严格大于最后保留行的 pos；若无法拿到严格更大的边界则保留原页 end
        if (
          comparePos(firstDropped.pos, lastKept.pos) > 0 &&
          comparePos(firstDropped.pos, page.covered.end) < 0
        ) {
          page.covered = { start: page.covered.start, end: firstDropped.pos }
        }
      }
      excess = 0
    }
  }
  h.trimmedNewest = true
  const trimmed = buildHistoryDisplayItems(h.pages)
  h.displayItems = trimmed.displayItems
  h.lineCount = trimmed.lineCount
}

export function applyHistoryPageSuccess(
  h: HistoryListState,
  event: {
    requestId: number
    posEpoch: string
    lines: SessionLogLine[]
    covered: LogRange | null
    nextCursor: string | null
  },
  maxLines: number,
): number {
  if (!h.inFlight || h.inFlight.requestId !== event.requestId) return 0
  if (h.posEpoch === null) {
    h.posEpoch = event.posEpoch
  } else if (event.posEpoch !== h.posEpoch) {
    // 修订 1：历史列表遇到新 pos_epoch 停止追加，清空游标并保留已加载内容
    h.epochChangedNotice = true
    h.nextCursor = null
    finishHistoryRequest(h, null, false)
    return 0
  }

  const existingIds = new Set<string>()
  for (const p of h.pages) {
    for (const l of p.lines) existingIds.add(l.lineId)
  }

  // 接口返回的行已由后端/Agent 按同条件筛选，不再在前端二次过滤
  const displayLines = buildDisplayLines(event.lines)
  let added = 0
  for (const l of displayLines) {
    if (!existingIds.has(l.lineId)) {
      added += 1
      existingIds.add(l.lineId)
    }
  }

  const pageId = h.nextPageSeq
  h.nextPageSeq += 1
  const record: HistoryPageRecord = {
    pageId,
    lines: displayLines,
    covered: event.covered ? { ...event.covered } : null,
  }
  // enter_history 从最新页开始，load_earlier_history 越加载越早，因此按从旧到新前置插入
  h.pages.unshift(record)
  h.nextCursor = event.nextCursor

  trimHistoryToMaxLines(h, maxLines)
  finishHistoryRequest(h, null, false)
  return added
}

export function applyHistoryPageFailure(
  h: HistoryListState,
  event: {
    requestId: number
    message: string
    isNodeOffline?: boolean
    cursorInvalid?: boolean
  },
): void {
  if (!h.inFlight || h.inFlight.requestId !== event.requestId) return
  if (event.cursorInvalid && h.inFlight.cursor) {
    // 游标失效：保留已加载内容并清空游标，提示「重新打开历史」
    h.cursorInvalidNotice = true
    h.nextCursor = null
    finishHistoryRequest(h, null, false)
    return
  }
  finishHistoryRequest(h, event.message || '加载历史日志失败', Boolean(event.isNodeOffline))
}
