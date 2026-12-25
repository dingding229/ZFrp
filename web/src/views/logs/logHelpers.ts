import type { Schemas } from '@/api/client'

export type LogLineWithId = Schemas['LogLine'] & { id?: string }

export interface LogChunkWithId {
  lines: LogLineWithId[]
  dropped: number
}

export type LogDisplayItem =
  | {
      kind: 'line'
      key: string
      lineId: string | null
      time: string | null
      timeText: string
      level: string
      effectiveLevel: string
      text: string
    }
  | {
      kind: 'gap'
      key: string
      text: string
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

export function matchesLogFilter(
  effectiveLevel: string,
  text: string,
  levelFilter: string,
  keyword: string,
): boolean {
  if (levelFilter !== 'all') {
    const minRank = LEVEL_RANK[levelFilter] ?? 0
    const lineRank = LEVEL_RANK[normalizeLevel(effectiveLevel) || 'info'] ?? 2
    if (lineRank < minRank) return false
  }
  const kw = keyword.trim().toLowerCase()
  if (kw && !text.toLowerCase().includes(kw)) {
    return false
  }
  return true
}

/**
 * 将原始日志行转换为展示行；没有级别（如堆栈续行）的行继承上一条有级别的行。
 */
export function buildDisplayLines(
  lines: LogLineWithId[],
  initialInheritedLevel: string,
  allocSeq: () => number,
): { items: Array<Extract<LogDisplayItem, { kind: 'line' }>>; lastLevel: string } {
  let inherited = initialInheritedLevel
  const items: Array<Extract<LogDisplayItem, { kind: 'line' }>> = []
  for (const line of lines) {
    const rawLevel = normalizeLevel(line.level)
    if (rawLevel) {
      inherited = rawLevel
    }
    const seq = allocSeq()
    const lineId = typeof line.id === 'string' && line.id.length > 0 ? line.id : null
    items.push({
      kind: 'line',
      key: lineId ? `id:${lineId}` : `seq:${seq}`,
      lineId,
      time: line.time ?? null,
      timeText: formatLogTime(line.time),
      level: line.level ?? '',
      effectiveLevel: rawLevel || inherited || 'info',
      text: line.text,
    })
  }
  return { items, lastLevel: inherited }
}

function sameLineContent(
  a: Extract<LogDisplayItem, { kind: 'line' }>,
  b: Extract<LogDisplayItem, { kind: 'line' }>,
): boolean {
  return (a.time ?? '') === (b.time ?? '') && a.level === b.level && a.text === b.text
}

/**
 * 合并历史页与请求期间收到的实时缓冲行：优先按不透明行 id 去重，
 * 若协议尚未附带 id 则回退到末尾重叠序列匹配。
 */
export function mergeHistoryAndRealtime(
  history: LogDisplayItem[],
  buffered: Array<Extract<LogDisplayItem, { kind: 'line' }>>,
): Array<Extract<LogDisplayItem, { kind: 'line' }>> {
  const historyLines = history.filter(
    (item): item is Extract<LogDisplayItem, { kind: 'line' }> => item.kind === 'line',
  )
  if (buffered.length === 0) return historyLines

  const seenIds = new Set<string>()
  for (const item of historyLines) {
    if (item.lineId) seenIds.add(item.lineId)
  }

  if (seenIds.size > 0) {
    const extra = buffered.filter((item) => !item.lineId || !seenIds.has(item.lineId))
    return [...historyLines, ...extra]
  }

  const maxOverlap = Math.min(historyLines.length, buffered.length)
  let overlap = 0
  for (let len = maxOverlap; len > 0; len -= 1) {
    let matched = true
    for (let i = 0; i < len; i += 1) {
      const hItem = historyLines[historyLines.length - len + i]
      const bItem = buffered[i]
      if (!hItem || !bItem || !sameLineContent(hItem, bItem)) {
        matched = false
        break
      }
    }
    if (matched) {
      overlap = len
      break
    }
  }
  return [...historyLines, ...buffered.slice(overlap)]
}

/**
 * 重连或发生 dropped > 0 时，把新拉取的最新历史与现有列表按 id 衔接；
 * 无法找到重叠位置时插入明确的“此处有日志未显示”提示行。
 */
export function reconcileGapFill(
  existing: LogDisplayItem[],
  latestHistory: Array<Extract<LogDisplayItem, { kind: 'line' }>>,
  gapReason: string,
  allocSeq: () => number,
): LogDisplayItem[] {
  if (existing.length === 0) return latestHistory
  if (latestHistory.length === 0) return existing

  const existingIds = new Set<string>()
  for (const item of existing) {
    if (item.kind === 'line' && item.lineId) {
      existingIds.add(item.lineId)
    }
  }

  if (existingIds.size > 0) {
    let lastMatchIndex = -1
    for (let i = 0; i < latestHistory.length; i += 1) {
      const id = latestHistory[i]?.lineId
      if (id && existingIds.has(id)) {
        lastMatchIndex = i
      }
    }
    if (lastMatchIndex >= 0) {
      const tail = latestHistory.slice(lastMatchIndex + 1)
      return [...existing, ...tail]
    }
    const lastExisting = existing[existing.length - 1]
    const needsGap = lastExisting?.kind !== 'gap'
    const gapItem: LogDisplayItem = {
      kind: 'gap',
      key: `gap:${allocSeq()}`,
      text: `此处有日志未显示（${gapReason}）`,
    }
    return needsGap ? [...existing, gapItem, ...latestHistory] : [...existing, ...latestHistory]
  }

  // 无 id 时的兜底：检测末尾重叠序列
  const existingLines = existing.filter(
    (item): item is Extract<LogDisplayItem, { kind: 'line' }> => item.kind === 'line',
  )
  const maxOverlap = Math.min(existingLines.length, latestHistory.length)
  let overlap = 0
  for (let len = maxOverlap; len > 0; len -= 1) {
    let matched = true
    for (let i = 0; i < len; i += 1) {
      const eItem = existingLines[existingLines.length - len + i]
      const nItem = latestHistory[i]
      if (!eItem || !nItem || !sameLineContent(eItem, nItem)) {
        matched = false
        break
      }
    }
    if (matched) {
      overlap = len
      break
    }
  }
  if (overlap > 0) {
    return [...existing, ...latestHistory.slice(overlap)]
  }
  const lastExisting = existing[existing.length - 1]
  const gapItem: LogDisplayItem = {
    kind: 'gap',
    key: `gap:${allocSeq()}`,
    text: `此处有日志未显示（${gapReason}）`,
  }
  return lastExisting?.kind === 'gap'
    ? [...existing, ...latestHistory]
    : [...existing, gapItem, ...latestHistory]
}
