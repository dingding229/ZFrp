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

/**
 * 直接根据目标公历年月日计算指定 IANA 时区该日 00:00:00 的 UTC 毫秒数，
 * 不依赖 UTC 正午探测，在 UTC+12 及以东时区（如 Pacific/Auckland）也完全准确。
 */
export type DatePartsInZoneFn = (
  ms: number,
  timeZone: string,
) => { year: number; month: number; day: number; hour: number; minute: number; second: number }

export function startOfCalendarDayInZoneMs(
  year: number,
  month: number,
  day: number,
  timeZone: string,
  getParts: DatePartsInZoneFn = getDatePartsInZone,
): number {
  const norm = new Date(Date.UTC(year, month - 1, day, 0, 0, 0))
  const y = norm.getUTCFullYear()
  const m = norm.getUTCMonth() + 1
  const d = norm.getUTCDate()
  const targetUtc = Date.UTC(y, m - 1, d, 0, 0, 0)
  let guess = targetUtc
  let prevGuess = guess
  for (let i = 0; i < 4; i += 1) {
    const p = getParts(guess, timeZone)
    const shownUtc = Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, p.second)
    const diff = shownUtc - targetUtc
    if (diff === 0) {
      // 常见整小时/半小时午夜回拨（如两个 00:00）时取更早的第一次 00:00；仅针对 30/60 分钟标准回拨偏移
      for (const offsetMs of [3_600_000, 1_800_000]) {
        const earlier = guess - offsetMs
        const ep = getParts(earlier, timeZone)
        if (ep.year === y && ep.month === m && ep.day === d && ep.hour === 0 && ep.minute === 0) {
          return earlier
        }
      }
      return guess
    }
    const nextGuess = guess - diff
    // 在午夜切换夏令时的时区（如 Africa/Cairo），00:00 不存在时迭代会在前后两小时震荡，不收敛时取较晚候选值
    if (i > 0 && nextGuess === prevGuess) {
      return Math.max(guess, nextGuess)
    }
    prevGuess = guess
    guess = nextGuess
  }
  const finalParts = getParts(guess, timeZone)
  const sameDay = finalParts.year === y && finalParts.month === m && finalParts.day === d
  return sameDay ? guess : Math.max(guess, prevGuess)
}

export function startOfDayInZoneMs(ms: number, timeZone: string): number {
  const p = getDatePartsInZone(ms, timeZone)
  return startOfCalendarDayInZoneMs(p.year, p.month, p.day, timeZone)
}

export function addDaysInZoneMs(dayStartMs: number, deltaDays: number, timeZone: string): number {
  const p = getDatePartsInZone(dayStartMs, timeZone)
  return startOfCalendarDayInZoneMs(p.year, p.month, p.day + deltaDays, timeZone)
}

function formatDayKey(year: number, month: number, day: number): string {
  const norm = new Date(Date.UTC(year, month - 1, day))
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${norm.getUTCFullYear()}-${pad(norm.getUTCMonth() + 1)}-${pad(norm.getUTCDate())}`
}

function formatDayKeyInZone(ms: number, timeZone: string): string {
  const p = getDatePartsInZone(ms, timeZone)
  return formatDayKey(p.year, p.month, p.day)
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

  const fromParts = getDatePartsInZone(fromMs, timeZone)
  const lastParts = getDatePartsInZone(lastDayStart, timeZone)
  const daySpan =
    Math.round(
      (Date.UTC(lastParts.year, lastParts.month - 1, lastParts.day) -
        Date.UTC(fromParts.year, fromParts.month - 1, fromParts.day)) /
        86_400_000,
    ) + 1

  if (daySpan > MAX_TRAFFIC_BUCKETS) {
    fromMs = startOfCalendarDayInZoneMs(
      lastParts.year,
      lastParts.month,
      lastParts.day - (MAX_TRAFFIC_BUCKETS - 1),
      timeZone,
    )
    return { fromMs, toMs, truncated: true }
  }
  return { fromMs, toMs, truncated: false }
}

/**
 * 根据对齐后的边界与响应自身粒度构建连续时间桶；
 * 若跨度超过 MAX_TRAFFIC_BUCKETS，截断较早一端以保留最新 1000 个时间桶；
 * 缺失采样点保持为 null，以便图表断开显示而不是补画成 0。
 */
export function buildTrafficBucketsWithMeta(
  points: RawTrafficPoint[],
  granularity: TrafficGranularity,
  fromMs: number,
  toMs: number,
  timeZone: string,
): {
  buckets: TrafficBucket[]
  truncated: boolean
  effectiveFromMs: number
  effectiveToMs: number
} {
  if (granularity === 'hour') {
    const pointMap = new Map<number, RawTrafficPoint>()
    for (const pt of points) {
      const ms = Date.parse(pt.at)
      if (Number.isNaN(ms)) continue
      const hourStart = startOfUtcHourMs(ms)
      pointMap.set(hourStart, pt)
    }

    const rawStartHour = startOfUtcHourMs(fromMs)
    const endHour = startOfUtcHourMs(Math.max(fromMs, toMs - 1))
    const totalHours = Math.max(1, Math.floor((endHour - rawStartHour) / 3_600_000) + 1)
    const truncated = totalHours > MAX_TRAFFIC_BUCKETS
    const startHour = truncated
      ? endHour - (MAX_TRAFFIC_BUCKETS - 1) * 3_600_000
      : rawStartHour

    const buckets: TrafficBucket[] = []
    let cursor = startHour
    while (cursor <= endHour) {
      const pt = pointMap.get(cursor)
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
    }

    return {
      buckets,
      truncated,
      effectiveFromMs: startHour,
      effectiveToMs: endHour + 3_600_000,
    }
  }

  // 按天统计：直接按目标时区日历天步进，超限时保留最新 1000 天
  const pointMap = new Map<string, RawTrafficPoint>()
  for (const pt of points) {
    const ms = Date.parse(pt.at)
    if (Number.isNaN(ms)) continue
    const dayKey = formatDayKeyInZone(ms, timeZone)
    pointMap.set(dayKey, pt)
  }

  const rawStartMs = startOfDayInZoneMs(fromMs, timeZone)
  const lastDayStart = startOfDayInZoneMs(Math.max(fromMs, toMs - 1), timeZone)
  const rawParts = getDatePartsInZone(rawStartMs, timeZone)
  const lastParts = getDatePartsInZone(lastDayStart, timeZone)
  const daySpan =
    Math.max(
      1,
      Math.round(
        (Date.UTC(lastParts.year, lastParts.month - 1, lastParts.day) -
          Date.UTC(rawParts.year, rawParts.month - 1, rawParts.day)) /
          86_400_000,
      ) + 1,
    )
  const truncated = daySpan > MAX_TRAFFIC_BUCKETS
  const keptDays = Math.min(daySpan, MAX_TRAFFIC_BUCKETS)
  const startDayMs = truncated
    ? startOfCalendarDayInZoneMs(
        lastParts.year,
        lastParts.month,
        lastParts.day - (MAX_TRAFFIC_BUCKETS - 1),
        timeZone,
      )
    : rawStartMs
  const startParts = getDatePartsInZone(startDayMs, timeZone)

  const buckets: TrafficBucket[] = []
  for (let offset = 0; offset < keptDays; offset += 1) {
    const dayStartMs = startOfCalendarDayInZoneMs(
      startParts.year,
      startParts.month,
      startParts.day + offset,
      timeZone,
    )
    if (dayStartMs >= toMs) break
    const key = formatDayKey(startParts.year, startParts.month, startParts.day + offset)
    const pt = pointMap.get(key)
    buckets.push({
      key,
      at: pt?.at ?? new Date(dayStartMs).toISOString(),
      label: key.slice(5),
      fullLabel: `${key} (${timeZone})`,
      bytesIn: pt ? pt.bytes_in : null,
      bytesOut: pt ? pt.bytes_out : null,
      maxConns: pt ? pt.max_conns : null,
      missing: !pt,
    })
  }

  return {
    buckets,
    truncated,
    effectiveFromMs: startDayMs,
    effectiveToMs: addDaysInZoneMs(lastDayStart, 1, timeZone),
  }
}

export function buildTrafficBuckets(
  points: RawTrafficPoint[],
  granularity: TrafficGranularity,
  fromMs: number,
  toMs: number,
  timeZone: string,
): TrafficBucket[] {
  return buildTrafficBucketsWithMeta(points, granularity, fromMs, toMs, timeZone).buckets
}
