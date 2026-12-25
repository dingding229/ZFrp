import type { Schemas } from '@/api/client'

export type LogLine = Schemas['LogLine']
export type LogChunk = Schemas['LogChunk']

export type LogDisplayItem =
  | {
      kind: 'line'
      key: string
      lineId: string
      time: string | null
      timeText: string
      level: string
      normalizedLevel: string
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

export function buildDisplayLines(
  lines: LogLine[],
): Array<Extract<LogDisplayItem, { kind: 'line' }>> {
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

/**
 * 合并历史页与请求期间收到的实时缓冲行，严格按 LogLine.id 去重。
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
    seenIds.add(item.lineId)
  }

  const extra = buffered.filter((item) => !seenIds.has(item.lineId))
  return [...historyLines, ...extra]
}

function appendWithGap(
  target: LogDisplayItem[],
  gapReason: string,
  allocSeq: () => number,
): void {
  const last = target[target.length - 1]
  if (last?.kind !== 'gap') {
    target.push({
      kind: 'gap',
      key: `gap:${allocSeq()}`,
      text: `此处有日志未显示（${gapReason}）`,
    })
  }
}

/**
 * 按历史顺序逐段合并：以共有的 LogLine.id 为锚点，把锚点之间缺失的历史行插回原位；
 * 若历史最早一行之前或现有视图与最新历史之间无法衔接，则插入明确的“此处有日志未显示”提示。
 */
export function reconcileGapFill(
  existing: LogDisplayItem[],
  latestHistory: Array<Extract<LogDisplayItem, { kind: 'line' }>>,
  gapReason: string,
  allocSeq: () => number,
): LogDisplayItem[] {
  if (existing.length === 0) return latestHistory
  if (latestHistory.length === 0) return existing

  const historyIndexById = new Map<string, number>()
  for (let i = 0; i < latestHistory.length; i += 1) {
    const item = latestHistory[i]
    if (item) historyIndexById.set(item.lineId, i)
  }

  const anchors: Array<{ eIdx: number; hIdx: number }> = []
  for (let eIdx = 0; eIdx < existing.length; eIdx += 1) {
    const item = existing[eIdx]
    if (item?.kind !== 'line') continue
    const hIdx = historyIndexById.get(item.lineId)
    if (hIdx !== undefined) {
      anchors.push({ eIdx, hIdx })
    }
  }

  // 完全无重叠：保留已有内容，插入缺口提示后追加最新历史
  if (anchors.length === 0) {
    const out = [...existing]
    appendWithGap(out, gapReason, allocSeq)
    out.push(...latestHistory)
    return out
  }

  const result: LogDisplayItem[] = []
  const first = anchors[0]!
  const hasLinesBeforeFirstAnchor = existing
    .slice(0, first.eIdx)
    .some((item) => item.kind === 'line')

  if (first.eIdx > 0) {
    result.push(...existing.slice(0, first.eIdx))
  }

  if (first.hIdx > 0) {
    // 若第一个锚点之前在现有视图中仍有更早的日志，说明最新历史最早一行与现有早期日志之间存在断档
    if (hasLinesBeforeFirstAnchor) {
      appendWithGap(result, gapReason, allocSeq)
    }
    result.push(...latestHistory.slice(0, first.hIdx))
  }

  for (let a = 0; a < anchors.length; a += 1) {
    const cur = anchors[a]!
    const curItem = existing[cur.eIdx]!
    result.push(curItem)

    if (a + 1 < anchors.length) {
      const next = anchors[a + 1]!
      if (next.hIdx > cur.hIdx + 1) {
        result.push(...latestHistory.slice(cur.hIdx + 1, next.hIdx))
      }
      // 保留介于两个锚点之间但不在本页历史中的稀疏行（正常顺序下极少出现，按去重保序）
      for (let e = cur.eIdx + 1; e < next.eIdx; e += 1) {
        const mid = existing[e]
        if (mid?.kind === 'line' && !historyIndexById.has(mid.lineId)) {
          result.push(mid)
        }
      }
    }
  }

  const last = anchors[anchors.length - 1]!
  if (last.hIdx + 1 < latestHistory.length) {
    result.push(...latestHistory.slice(last.hIdx + 1))
  }
  for (let e = last.eIdx + 1; e < existing.length; e += 1) {
    const tail = existing[e]
    if (!tail) continue
    if (tail.kind === 'gap') {
      const prev = result[result.length - 1]
      if (prev?.kind !== 'gap') result.push(tail)
    } else if (!historyIndexById.has(tail.lineId)) {
      result.push(tail)
    }
  }

  return result
}
