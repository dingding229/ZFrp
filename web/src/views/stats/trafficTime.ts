export type TrafficGranularity = 'hour' | 'day'

export interface RawTrafficPoint {
  at: string
  bytes_in: number
  bytes_out: number
  max_conns: number
}

export interface TrafficBucket {
  key: string
  at: string
  label: string
  fullLabel: string
  bytesIn: number | null
  bytesOut: number | null
  maxConns: number | null
  missing: boolean
}

export const MAX_TRAFFIC_BUCKETS = 1000

/** 验证 IANA 时区是否有效，无效时回退到浏览器本地时区。 */
export function resolveDisplayTimeZone(panelTimezone: string | null | undefined): {
  timeZone: string
  isFallback: boolean
} {
  const candidate = panelTimezone?.trim()
  if (candidate) {
    try {
      new Intl.DateTimeFormat('en-US', { timeZone: candidate }).format(new Date(0))
      return { timeZone: candidate, isFallback: false }
    } catch {
      // fall through to browser timezone
    }
  }
  const browserTz = Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'
  return { timeZone: browserTz, isFallback: true }
}

function getDatePartsInZone(
  ms: number,
  timeZone: string,
): { year: number; month: number; day: number; hour: number; minute: number; second: number } {
  const parts = new Intl.DateTimeFormat('en-CA', {
    timeZone,
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hourCycle: 'h23',
  }).formatToParts(new Date(ms))

  const num = (type: string) => Number(parts.find((p) => p.type === type)?.value ?? '0')
  return {
    year: num('year'),
    month: num('month'),
    day: num('day'),
    hour: num('hour'),
    minute: num('minute'),
    second: num('second'),
  }
}

export function startOfUtcHourMs(ms: number): number {
  return Math.floor(ms / 3_600_000) * 3_600_000
}

/** 计算给定时间戳在指定 IANA 时区所属自然日零点（00:00:00）的 UTC 毫秒数。 */
export function startOfDayInZoneMs(ms: number, timeZone: string): number {
  const target = getDatePartsInZone(ms, timeZone)
  const targetUtc = Date.UTC(target.year, target.month - 1, target.day, 0, 0, 0)
  let guess = targetUtc
  for (let i = 0; i < 2; i += 1) {
    const p = getDatePartsInZone(guess, timeZone)
    const shownUtc = Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, p.second)
    const diff = shownUtc - targetUtc
    if (diff === 0) break
    guess -= diff
  }
  return guess
}

/** 在指定 IANA 时区下增减自然日并返回该日零点 UTC 毫秒数。 */
export function addDaysInZoneMs(dayStartMs: number, deltaDays: number, timeZone: string): number {
  const p = getDatePartsInZone(dayStartMs, timeZone)
  const noonProbe = Date.UTC(p.year, p.month - 1, p.day + deltaDays, 12, 0, 0)
  return startOfDayInZoneMs(noonProbe, timeZone)
}

function formatDayKeyInZone(ms: number, timeZone: string): string {
  const p = getDatePartsInZone(ms, timeZone)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${p.year}-${pad(p.month)}-${pad(p.day)}`
}

function formatHourShortInZone(ms: number, timeZone: string): string {
  const p = getDatePartsInZone(ms, timeZone)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${pad(p.month)}-${pad(p.day)} ${pad(p.hour)}:${pad(p.minute)}`
}

function formatHourFullInZone(ms: number, timeZone: string): string {
  const p = getDatePartsInZone(ms, timeZone)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${p.year}-${pad(p.month)}-${pad(p.day)} ${pad(p.hour)}:${pad(p.minute)}`
}

/**
 * 对齐查询边界 [fromMs, toMs)，保证：
 * - from 向下对齐到所在桶起点
 * - to 为不含的上界
 * - 当小时/天数超出 MAX_TRAFFIC_BUCKETS 时裁剪起点并标记 truncated
 */
export function alignTrafficBounds(
  rawFromMs: number,
  rawToMs: number,
  granularity: TrafficGranularity,
  timeZone: string,
): { fromMs: number; toMs: number; truncated: boolean } {
  if (granularity === 'hour') {
    let fromMs = startOfUtcHourMs(rawFromMs)
    const endStart = startOfUtcHourMs(Math.max(fromMs, rawToMs - 1))
    let toMs = endStart + 3_600_000
    if (toMs <= fromMs) toMs = fromMs + 3_600_000
    const bucketCount = Math.round((toMs - fromMs) / 3_600_000)
    if (bucketCount > MAX_TRAFFIC_BUCKETS) {
      fromMs = toMs - MAX_TRAFFIC_BUCKETS * 3_600_000
      return { fromMs, toMs, truncated: true }
    }
    return { fromMs, toMs, truncated: false }
  }

  let fromMs = startOfDayInZoneMs(rawFromMs, timeZone)
  const lastDayStart = startOfDayInZoneMs(Math.max(fromMs, rawToMs - 1), timeZone)
  const toMs = addDaysInZoneMs(lastDayStart, 1, timeZone)

  // 统计自然日数量并在超过上限时向前截断
  const keys: string[] = []
  const seen = new Set<string>()
  for (let ms = fromMs; ms <= lastDayStart && keys.length <= MAX_TRAFFIC_BUCKETS + 10; ms += 43_200_000) {
    const key = formatDayKeyInZone(ms, timeZone)
    if (!seen.has(key)) {
      seen.add(key)
      keys.push(key)
    }
  }
  if (keys.length > MAX_TRAFFIC_BUCKETS) {
    fromMs = addDaysInZoneMs(lastDayStart, -(MAX_TRAFFIC_BUCKETS - 1), timeZone)
    return { fromMs, toMs, truncated: true }
  }
  return { fromMs, toMs, truncated: false }
}

/**
 * 根据对齐后的边界与响应自身粒度构建连续时间桶，缺失采样点保持为 null，
 * 以便图表断开显示而不是补画成 0。
 */
export function buildTrafficBuckets(
  points: RawTrafficPoint[],
  granularity: TrafficGranularity,
  fromMs: number,
  toMs: number,
  timeZone: string,
): TrafficBucket[] {
  if (granularity === 'hour') {
    const pointMap = new Map<number, RawTrafficPoint>()
    for (const pt of points) {
      const ms = Date.parse(pt.at)
      if (Number.isNaN(ms)) continue
      const hourStart = startOfUtcHourMs(ms)
      pointMap.set(hourStart, pt)
    }

    const startHour = startOfUtcHourMs(fromMs)
    const endHour = startOfUtcHourMs(Math.max(fromMs, toMs - 1))
    const buckets: TrafficBucket[] = []

    let cursor = startHour
    let guard = 0
    while (cursor <= endHour && guard < MAX_TRAFFIC_BUCKETS) {
      const pt = pointMap.get(cursor)
      pointMap.delete(cursor)
      buckets.push({
        key: String(cursor),
        at: pt?.at ?? new Date(cursor).toISOString(),
        label: formatHourShortInZone(cursor, timeZone),
        fullLabel: `${formatHourFullInZone(cursor, timeZone)} (${timeZone})`,
        bytesIn: pt ? pt.bytes_in : null,
        bytesOut: pt ? pt.bytes_out : null,
        maxConns: pt ? pt.max_conns : null,
        missing: !pt,
      })
      cursor += 3_600_000
      guard += 1
    }

    return buckets
  }

  // 按天统计：按目标时区的自然日键（YYYY-MM-DD）对齐，跨越夏令时不重不漏
  const pointMap = new Map<string, RawTrafficPoint>()
  for (const pt of points) {
    const ms = Date.parse(pt.at)
    if (Number.isNaN(ms)) continue
    const dayKey = formatDayKeyInZone(ms, timeZone)
    pointMap.set(dayKey, pt)
  }

  const seenKeys = new Set<string>()
  const dayKeys: string[] = []
  const endProbe = Math.max(fromMs, toMs - 1)
  for (let ms = fromMs; ms <= endProbe && dayKeys.length < MAX_TRAFFIC_BUCKETS; ms += 43_200_000) {
    const key = formatDayKeyInZone(ms, timeZone)
    if (!seenKeys.has(key)) {
      seenKeys.add(key)
      dayKeys.push(key)
    }
  }
  const lastKey = formatDayKeyInZone(endProbe, timeZone)
  if (!seenKeys.has(lastKey) && dayKeys.length < MAX_TRAFFIC_BUCKETS) {
    seenKeys.add(lastKey)
    dayKeys.push(lastKey)
  }
  dayKeys.sort()

  return dayKeys.map((key) => {
    const pt = pointMap.get(key)
    return {
      key,
      at: pt?.at ?? `${key}T00:00:00Z`,
      label: key.slice(5),
      fullLabel: `${key} (${timeZone})`,
      bytesIn: pt ? pt.bytes_in : null,
      bytesOut: pt ? pt.bytes_out : null,
      maxConns: pt ? pt.max_conns : null,
      missing: !pt,
    }
  })
}
