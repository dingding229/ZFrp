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

export interface NormalizedLogLine {
  id: string
  pos: string
  time?: string | null
  level?: string | null
  text: string
}

export function normalizeContractLine(line: ContractLogLine): NormalizedLogLine {
  return {
    id: line.id,
    pos: line.pos ?? '',
    time: line.time ?? null,
    level: line.level ?? null,
    text: line.text,
  }
}

export function normalizeLogPage(raw: unknown): {
  lines: NormalizedLogLine[]
  posEpoch: string
  covered: LogRange | null
  nextCursor: string | null
} {
  const page = raw as ContractLogPage
  return {
    lines: Array.isArray(page.lines) ? page.lines.map(normalizeContractLine) : [],
    posEpoch: page.pos_epoch ?? 'default',
    covered: page.covered && page.covered.start < page.covered.end ? page.covered : null,
    nextCursor: page.next_cursor ?? null,
  }
}

export function normalizeLogChunk(raw: unknown): {
  lines: NormalizedLogLine[]
  posEpoch: string
  dropped: number
  covered: LogRange | null
} {
  const chunk = raw as ContractLogChunk
  return {
    lines: Array.isArray(chunk.lines) ? chunk.lines.map(normalizeContractLine) : [],
    posEpoch: chunk.pos_epoch ?? 'default',
    dropped: typeof chunk.dropped === 'number' && chunk.dropped > 0 ? chunk.dropped : 0,
    covered: chunk.covered && chunk.covered.start < chunk.covered.end ? chunk.covered : null,
  }
}
