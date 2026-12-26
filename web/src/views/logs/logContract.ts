import type { Schemas } from '@/api/client'

/**
 * PR #19（3cca7c0）合入前对日志位置（pos、pos_epoch）与覆盖区间（covered）的临时扩展类型。
 * 字段名、必填与可空性与 origin/dingding229/o3 (3cca7c0) api/openapi.yaml 对齐；
 * PR #19 合入 main 并重新生成 web/src/api/schema.d.ts 后，可将此处替换为生成类型。
 */
export interface LogRange {
  start: string
  end: string
}

export type LogCoverage = LogRange | null

export type ContractLogLine = Schemas['LogLine'] & {
  pos: string
}

export type ContractLogPage = Omit<Schemas['LogPage'], 'lines'> & {
  lines: ContractLogLine[]
  pos_epoch: string
  covered: LogCoverage
}

export type ContractLogChunk = Omit<Schemas['LogChunk'], 'lines'> & {
  lines: ContractLogLine[]
  pos_epoch: string
  covered: LogCoverage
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
  covered: LogRange | null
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

export class IncompatibleLogProtocolError extends Error {
  constructor(detail: string) {
    super(`日志接口版本不兼容（${detail}），请升级面板与节点 Agent 后重试`)
    this.name = 'IncompatibleLogProtocolError'
  }
}

const LOG_TIME_FORMATTER = new Intl.DateTimeFormat('zh-CN', {
  month: '2-digit',
  day: '2-digit',
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  hour12: false,
})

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

/**
 * 与 Go strings.ToLower 对齐：逐 Unicode 码点转小写；
 * 单个码点转小写展开出多个码点时仅取第一个码点（例如 İ -> i，Σ 独立转小写为 σ）。
 */
export function goToLower(input: string): string {
  if (!input) return ''
  let out = ''
  for (const ch of input) {
    const lower = ch.toLowerCase()
    const cp = lower.codePointAt(0)
    out += cp !== undefined ? String.fromCodePoint(cp) : lower
  }
  return out
}

export function normalizeLevel(level: string | null | undefined): string {
  const norm = goToLower((level ?? '').trim())
  if (norm === 'warning') return 'warn'
  if (norm === 'err' || norm === 'fatal') return 'error'
  return norm
}

export function formatLogTime(value: string | null | undefined): string {
  if (!value) return ''
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return LOG_TIME_FORMATTER.format(date)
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
  const kw = goToLower(keyword.trim())
  return !kw || goToLower(text).includes(kw)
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

export function comparePos(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0
}

function parseRequiredCoverage(raw: unknown): LogCoverage {
  if (raw === null) return null
  if (!raw || typeof raw !== 'object') {
    throw new IncompatibleLogProtocolError('covered 字段缺失或格式无效')
  }
  const range = raw as Partial<LogRange>
  if (typeof range.start !== 'string' || !range.start || typeof range.end !== 'string' || !range.end) {
    throw new IncompatibleLogProtocolError('covered.start 或 covered.end 缺失')
  }
  if (comparePos(range.start, range.end) > 0) {
    throw new IncompatibleLogProtocolError('covered 区间起止非法')
  }
  return { start: range.start, end: range.end }
}

function parseRequiredLine(raw: unknown): SessionLogLine {
  if (!raw || typeof raw !== 'object') {
    throw new IncompatibleLogProtocolError('日志行结构无效')
  }
  const line = raw as Partial<ContractLogLine>
  if (typeof line.id !== 'string' || !line.id) {
    throw new IncompatibleLogProtocolError('LogLine.id 缺失')
  }
  if (typeof line.pos !== 'string' || !line.pos) {
    throw new IncompatibleLogProtocolError('LogLine.pos 缺失')
  }
  if (typeof line.text !== 'string') {
    throw new IncompatibleLogProtocolError('LogLine.text 缺失')
  }
  return {
    id: line.id,
    pos: line.pos,
    time: line.time ?? null,
    level: line.level ?? null,
    text: line.text,
  }
}

export function normalizeLogPage(raw: unknown): {
  lines: SessionLogLine[]
  posEpoch: string
  covered: LogCoverage
  nextCursor: string | null
} {
  if (!raw || typeof raw !== 'object') {
    throw new IncompatibleLogProtocolError('LogPage 响应体无效')
  }
  const page = raw as Record<string, unknown>
  if (typeof page.pos_epoch !== 'string' || !page.pos_epoch) {
    throw new IncompatibleLogProtocolError('LogPage.pos_epoch 缺失')
  }
  if (!Array.isArray(page.lines)) {
    throw new IncompatibleLogProtocolError('LogPage.lines 缺失')
  }
  if (!('covered' in page)) {
    throw new IncompatibleLogProtocolError('LogPage.covered 缺失')
  }
  const nextCursor = page.next_cursor ?? null
  if (nextCursor !== null && typeof nextCursor !== 'string') {
    throw new IncompatibleLogProtocolError('LogPage.next_cursor 格式无效')
  }
  return {
    lines: page.lines.map(parseRequiredLine),
    posEpoch: page.pos_epoch,
    covered: parseRequiredCoverage(page.covered),
    nextCursor,
  }
}

export function normalizeLogChunk(raw: unknown): {
  lines: SessionLogLine[]
  posEpoch: string
  dropped: number
  covered: LogCoverage
} {
  if (!raw || typeof raw !== 'object') {
    throw new IncompatibleLogProtocolError('LogChunk 负载无效')
  }
  const chunk = raw as Record<string, unknown>
  if (typeof chunk.pos_epoch !== 'string' || !chunk.pos_epoch) {
    throw new IncompatibleLogProtocolError('LogChunk.pos_epoch 缺失')
  }
  if (!Array.isArray(chunk.lines)) {
    throw new IncompatibleLogProtocolError('LogChunk.lines 缺失')
  }
  if (!('covered' in chunk)) {
    throw new IncompatibleLogProtocolError('LogChunk.covered 缺失')
  }
  if (typeof chunk.dropped !== 'number') {
    throw new IncompatibleLogProtocolError('LogChunk.dropped 缺失')
  }
  return {
    lines: chunk.lines.map(parseRequiredLine),
    posEpoch: chunk.pos_epoch,
    dropped: chunk.dropped > 0 ? chunk.dropped : 0,
    covered: parseRequiredCoverage(chunk.covered),
  }
}
