import type { Schemas } from '@/api/client'

export type ReleaseSupport = Schemas['FrpRelease']['support']
export type UpgradeItemStatus = Schemas['UpgradeJob']['items'][number]['status']
export type ReleaseCacheStatus = 'empty' | 'fresh' | 'stale'
export type ReleaseErrorReason =
  | 'rate_limited'
  | 'unavailable'
  | 'invalid_response'
  | 'partial_refresh'
  | 'checksum_changed'
  | null

export type FrpReleaseListPayload = {
  items: Schemas['FrpRelease'][]
  cache_status?: ReleaseCacheStatus
  last_success_at?: string | null
  error_reason?: ReleaseErrorReason
}

export const SUPPORT_META: Record<
  ReleaseSupport,
  { label: string; type: 'success' | 'info' | 'warning' | 'error'; hint: string }
> = {
  baseline: { label: '基准版本', type: 'success', hint: '面板默认推荐并已验证的基准版本' },
  tested: { label: '已测试', type: 'info', hint: '已通过兼容测试，可放心切换' },
  untested: { label: '未测试', type: 'warning', hint: '尚未经过完整测试，切换前需人工确认' },
  blocked: { label: '已禁用', type: 'error', hint: '存在校验异常、低于最低版本或已知严重问题，禁止安装或升级' },
}

export const CACHE_STATUS_META: Record<
  ReleaseCacheStatus,
  { label: string; alertType: 'success' | 'warning' | 'info'; tagType: 'success' | 'warning' | 'default' }
> = {
  fresh: { label: '目录最新', alertType: 'info', tagType: 'success' },
  stale: { label: '缓存已过期或需注意', alertType: 'warning', tagType: 'warning' },
  empty: { label: '尚无上游缓存', alertType: 'warning', tagType: 'default' },
}

export const RELEASE_ERROR_REASON_TEXT: Record<Exclude<ReleaseErrorReason, null>, string> = {
  partial_refresh: '部分版本附件或校验清单同步失败（仅部分刷新），请稍后重试刷新',
  checksum_changed: '检测到官方 SHA-256 校验值发生变化，相关版本已隔离禁用',
  rate_limited: '上游仓库触发限流，已暂缓刷新并继续使用当前缓存',
  unavailable: '暂时无法连接官方发布仓库，已继续使用当前缓存',
  invalid_response: '官方发布仓库返回数据异常，已继续使用当前缓存',
}

export const UPGRADE_ITEM_STEP_PERCENT: Record<UpgradeItemStatus, number> = {
  pending: 10,
  downloading: 30,
  verifying: 55,
  switching: 75,
  checking: 90,
  succeeded: 100,
  rolled_back: 100,
  failed: 100,
}

export const UPGRADE_ITEM_DESC: Record<UpgradeItemStatus, string> = {
  pending: '等待节点执行',
  downloading: '正在下载并核对官方 SHA-256',
  verifying: '正在使用新版本校验当前配置',
  switching: '正在切换二进制并重启实例',
  checking: '正在执行进程与连通性健康检查',
  succeeded: '切换成功并已恢复运行',
  rolled_back: '新版本异常，已自动回退到原版本与旧配置',
  failed: '切换失败，请查看错误原因并检查节点状态',
}

export function describeUpgradeItemStatus(
  status: UpgradeItemStatus,
  fromVersion: string | null | undefined,
  targetVersion: string,
): string {
  if (status === 'succeeded' && fromVersion && fromVersion === targetVersion) {
    return '当前已是目标版本，无需切换'
  }
  return UPGRADE_ITEM_DESC[status]
}

const VERSION_PATTERN = /^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(-[0-9A-Za-z][0-9A-Za-z.]*)?$/

function versionParts(v: string): { nums: [number, number, number]; pre: string } {
  const dash = v.indexOf('-')
  const core = dash >= 0 ? v.slice(0, dash) : v
  const pre = dash >= 0 ? v.slice(dash + 1) : ''
  const [a = '0', b = '0', c = '0'] = core.split('.')
  return { nums: [Number(a), Number(b), Number(c)], pre }
}

/** 对齐后端 catalog.compareVersions 的 SemVer 比较。 */
export function compareReleaseVersions(a: string, b: string): number {
  const x = versionParts(a)
  const y = versionParts(b)
  for (let i = 0; i < 3; i += 1) {
    const diff = x.nums[i]! - y.nums[i]!
    if (diff !== 0) return diff
  }
  if (!x.pre && y.pre) return 1
  if (x.pre && !y.pre) return -1
  if (x.pre === y.pre) return 0
  const xs = x.pre.split('.')
  const ys = y.pre.split('.')
  for (let i = 0; i < Math.min(xs.length, ys.length); i += 1) {
    const xi = xs[i]!
    const yi = ys[i]!
    const xNum = /^[0-9]+$/.test(xi)
    const yNum = /^[0-9]+$/.test(yi)
    if (xNum && yNum) {
      const xd = xi.replace(/^0+/, '')
      const yd = yi.replace(/^0+/, '')
      if (xd.length !== yd.length) return xd.length - yd.length
      if (xd !== yd) return xd < yd ? -1 : 1
    } else if (xNum) {
      return -1
    } else if (yNum) {
      return 1
    } else if (xi !== yi) {
      return xi < yi ? -1 : 1
    }
  }
  return xs.length - ys.length
}

export function findBaselineVersion(releases: Schemas['FrpRelease'][]): string | null {
  return releases.find((r) => r.support === 'baseline')?.version ?? null
}

export function describeReleaseSupportHint(
  release: Schemas['FrpRelease'],
  baselineVersion: string | null,
  errorReason: ReleaseErrorReason,
): string {
  if (release.support !== 'blocked') {
    return SUPPORT_META[release.support].hint
  }
  if (!VERSION_PATTERN.test(release.version)) {
    return '版本号格式不符合最低支持要求，已禁止安装或切换'
  }
  if (baselineVersion && compareReleaseVersions(release.version, baselineVersion) < 0) {
    return `低于最低支持版本（v${baselineVersion}），已禁止安装或切换`
  }
  if (errorReason === 'checksum_changed') {
    return '官方 SHA-256 校验值发生变化，已隔离禁用'
  }
  return '存在已知严重问题或校验异常，禁止安装或升级到此版本'
}

/** 仅允许 http:// 与 https:// 外部链接，阻止 javascript: 等危险协议。 */
export function safeExternalUrl(raw: string | null | undefined): string | null {
  if (!raw) return null
  const trimmed = raw.trim()
  if (!trimmed) return null
  try {
    const parsed = new URL(trimmed)
    if (parsed.protocol === 'https:' || parsed.protocol === 'http:') {
      return parsed.toString()
    }
    return null
  } catch {
    return null
  }
}
