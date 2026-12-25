import type { Schemas } from '@/api/client'

export type ReleaseSupport = Schemas['FrpRelease']['support']
export type UpgradeItemStatus = Schemas['UpgradeJob']['items'][number]['status']

export const SUPPORT_META: Record<
  ReleaseSupport,
  { label: string; type: 'success' | 'info' | 'warning' | 'error'; hint: string }
> = {
  baseline: { label: '基准版本', type: 'success', hint: '面板默认推荐并已验证的基准版本' },
  tested: { label: '已测试', type: 'info', hint: '已通过兼容测试，可放心切换' },
  untested: { label: '未测试', type: 'warning', hint: '尚未经过完整测试，切换前需人工确认' },
  blocked: { label: '已禁用', type: 'error', hint: '存在已知严重问题，禁止安装或升级到此版本' },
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
