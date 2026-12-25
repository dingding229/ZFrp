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

const MAX_BUCKETS = 1000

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

function formatDayKeyInZone(ms: number, timeZone: string): string {
  const parts = new Intl.DateTimeFormat('en-CA', {
    timeZone,
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
  }).formatToParts(new Date(ms))

  const get = (type: string) => parts.find((p) => p.type === type)?.value ?? '00'
  return `${get('year')}-${get('month')}-${get('day')}`
}

function formatHourShortInZone(ms: number, timeZone: string): string {
  const parts = new Intl.DateTimeFormat('zh-CN', {
    timeZone,
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  }).formatToParts(new Date(ms))

  const get = (type: string) => parts.find((p) => p.type === type)?.value ?? '00'
  return `${get('month')}-${get('day')} ${get('hour')}:${get('minute')}`
}

function formatHourFullInZone(ms: number, timeZone: string): string {
  const parts = new Intl.DateTimeFormat('zh-CN', {
    timeZone,
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  }).formatToParts(new Date(ms))

  const get = (type: string) => parts.find((p) => p.type === type)?.value ?? '00'
  return `${get('year')}-${get('month')}-${get('day')} ${get('hour')}:${get('minute')}`
}

/**
 * 根据时间范围与粒度构建连续时间桶，缺失的后端采样点保持为 null，
 * 以便图表断开显示而不是补零。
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
      const hourStart = Math.floor(ms / 3_600_000) * 3_600_000
      pointMap.set(hourStart, pt)
    }

    const startHour = Math.floor(fromMs / 3_600_000) * 3_600_000
    const endHour = Math.floor(Math.max(fromMs, toMs - 1) / 3_600_000) * 3_600_000
    const buckets: TrafficBucket[] = []

    let cursor = startHour
    let guard = 0
    while (cursor <= endHour && guard < MAX_BUCKETS) {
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

    // 若后端返回了超出生成网格的额外点，按时间追加保留
    if (pointMap.size > 0) {
      const extras = [...pointMap.entries()].sort((a, b) => a[0] - b[0])
      for (const [ts, pt] of extras) {
        buckets.push({
          key: String(ts),
          at: pt.at,
          label: formatHourShortInZone(ts, timeZone),
          fullLabel: `${formatHourFullInZone(ts, timeZone)} (${timeZone})`,
          bytesIn: pt.bytes_in,
          bytesOut: pt.bytes_out,
          maxConns: pt.max_conns,
          missing: false,
        })
      }
      buckets.sort((a, b) => Number(a.key) - Number(b.key))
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
  for (let ms = fromMs; ms <= endProbe && dayKeys.length < MAX_BUCKETS; ms += 43_200_000) {
    const key = formatDayKeyInZone(ms, timeZone)
    if (!seenKeys.has(key)) {
      seenKeys.add(key)
      dayKeys.push(key)
    }
  }
  const lastKey = formatDayKeyInZone(endProbe, timeZone)
  if (!seenKeys.has(lastKey) && dayKeys.length < MAX_BUCKETS) {
    seenKeys.add(lastKey)
    dayKeys.push(lastKey)
  }

  for (const extraKey of pointMap.keys()) {
    if (!seenKeys.has(extraKey)) {
      seenKeys.add(extraKey)
      dayKeys.push(extraKey)
    }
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
