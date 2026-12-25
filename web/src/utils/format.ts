/** 将 RFC 3339 时间字符串格式化为本地易读时间。 */
export function formatDateTime(value: string | null | undefined, empty = '—'): string {
  if (!value) return empty
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return new Intl.DateTimeFormat('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  }).format(date)
}

/** 格式化相对时间（如 3 分钟前）。 */
export function formatRelativeTime(value: string | null | undefined, empty = '—'): string {
  if (!value) return empty
  const ms = new Date(value).getTime()
  if (Number.isNaN(ms)) return value
  const diffSec = Math.floor((Date.now() - ms) / 1000)
  if (diffSec < 0) return formatDateTime(value, empty)
  if (diffSec < 60) return '刚刚'
  const diffMin = Math.floor(diffSec / 60)
  if (diffMin < 60) return `${diffMin} 分钟前`
  const diffHour = Math.floor(diffMin / 60)
  if (diffHour < 24) return `${diffHour} 小时前`
  const diffDay = Math.floor(diffHour / 24)
  if (diffDay < 30) return `${diffDay} 天前`
  return formatDateTime(value, empty)
}

/** 将字节数格式化为易读流量单位；缺失数据返回“—”。 */
export function formatBytes(bytes: number | null | undefined): string {
  if (bytes === null || bytes === undefined || Number.isNaN(bytes)) return '—'
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  let val = Math.max(0, bytes)
  let idx = 0
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024
    idx += 1
  }
  const decimals = idx === 0 ? 0 : val >= 100 ? 1 : 2
  return `${val.toFixed(decimals)} ${units[idx]}`
}
