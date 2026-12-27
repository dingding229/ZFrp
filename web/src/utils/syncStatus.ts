import type { Schemas } from '@/api/client'

type Sync = Schemas['Sync']
export type SyncBadgeInput = { status: string; stage?: string | null }

const APPLY_STAGE_LABELS = {
  downloading: '正在下载 frp',
  verifying: '正在校验',
  switching: '正在切换',
  checking: '正在检查',
} satisfies Record<NonNullable<Sync['stage']>, string>

export type SyncBadgeIconKey = 'synced' | 'pending' | 'applying' | 'offline' | 'failed' | 'unknown'

export function getSyncBadgeMeta(sync: SyncBadgeInput, nodeOnline?: boolean | null): {
  type: 'default' | 'info' | 'success' | 'warning' | 'error'
  label: string
  spin: boolean
  iconKey: SyncBadgeIconKey
} {
  switch (sync.status) {
    case 'synced':
      return { type: 'success', label: '已生效', spin: false, iconKey: 'synced' }
    case 'pending':
      return { type: 'info', label: '已保存', spin: false, iconKey: 'pending' }
    case 'failed':
      return { type: 'error', label: '下发失败', spin: false, iconKey: 'failed' }
    case 'applying': {
      if (nodeOnline === false) {
        return { type: 'default', label: '设备离线', spin: false, iconKey: 'offline' }
      }
      const stage = sync.stage === 'downloading' && nodeOnline == null ? undefined : sync.stage
      const label = stage && Object.hasOwn(APPLY_STAGE_LABELS, stage)
        ? APPLY_STAGE_LABELS[stage as keyof typeof APPLY_STAGE_LABELS]
        : '下发中'
      return { type: 'warning', label, spin: true, iconKey: 'applying' }
    }
    default:
      return { type: 'default', label: sync.status || '未知', spin: false, iconKey: 'unknown' }
  }
}

export function formatStageElapsed(stageAt: string | undefined, nowMs = Date.now()) {
  const startMs = stageAt ? Date.parse(stageAt) : NaN
  if (!Number.isFinite(startMs)) return { seconds: null, text: '' }
  const seconds = Math.max(0, Math.floor((nowMs - startMs) / 1000))
  if (seconds < 60) return { seconds, text: `已用 ${seconds} 秒` }
  const minutes = Math.floor(seconds / 60)
  const remainSec = seconds % 60
  return { seconds, text: remainSec ? `已用 ${minutes} 分 ${remainSec} 秒` : `已用 ${minutes} 分钟` }
}

export function getSyncDetailInfo(
  sync: Sync,
  { nodeOnline, nowMs }: { nodeOnline?: boolean | null; nowMs?: number } = {},
): { summaryText: string; isSlowDownload: boolean } {
  const result = (summaryText: string, isSlowDownload = false) => ({ summaryText, isSlowDownload })
  if (sync.status !== 'applying') return result('')
  if (nodeOnline === false) return result('设备当前离线，重新连接后会继续。')
  const stage = sync.stage === 'downloading' && nodeOnline == null ? undefined : sync.stage
  switch (stage) {
    case 'downloading': {
      const elapsed = formatStageElapsed(sync.stage_at, nowMs)
      const duration = elapsed.text ? `（${elapsed.text}）` : ''
      return result(
        `正在下载 frp${duration}：首次使用该版本需要从 GitHub 下载约 15 MB，最长等 15 分钟。`,
        elapsed.seconds !== null && elapsed.seconds >= 120,
      )
    }
    case 'verifying':
      return result('正在校验：使用目标版本检查新配置能否被 frp 加载。')
    case 'switching':
      return result('正在切换：写入新配置并切换 frp 进程。')
    case 'checking':
      return result('正在检查：确认 frp 已启动并能正常运行。')
    default:
      return result(`正在下发并应用修订 #${sync.latest_revision}，请稍候。`)
  }
}
