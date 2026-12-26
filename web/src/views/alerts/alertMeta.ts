import type { Schemas } from '@/api/client'
import { formatBytes } from '@/utils/format'

export type AlertChannelType = Schemas['AlertChannelType']
export type AlertRuleType = Schemas['AlertRuleType']
export type AlertRule = Schemas['AlertRule']

export const CHANNEL_TYPE_LABELS: Record<AlertChannelType, string> = {
  telegram: 'Telegram',
  email: '邮件（SMTP）',
  webhook: 'Webhook',
}

export const EMAIL_SECURITY_LABELS: Record<'starttls' | 'tls' | 'none', string> = {
  starttls: 'STARTTLS',
  tls: 'SSL / TLS',
  none: '不加密',
}

export const RULE_TYPE_LABELS: Record<AlertRuleType, string> = {
  node_offline: '节点离线',
  instance_down: '实例停止或异常',
  tunnel_error: '隧道错误',
  deploy_failed: '配置下发失败',
  upgrade_failed: '版本切换失败',
  traffic_threshold: '流量超过阈值',
  login_failed: '登录失败过多',
  backup_failed: '备份失败',
}

export const RULE_TYPE_DESCRIPTIONS: Record<AlertRuleType, string> = {
  node_offline: '节点与面板断开连接且持续超过设定时间时触发',
  instance_down: '监控期望运行的 frps / frpc 实例以及未记录实例，包含异常停止或长时间卡在启动中的情况',
  tunnel_error: '隧道运行状态为 error 时触发',
  deploy_failed: '配置修订下发或回滚失败时触发',
  upgrade_failed: 'frp 版本升级或降级失败时触发',
  traffic_threshold: '节点、服务端（frps）或隧道的按日/按月流量超过设定阈值时触发',
  login_failed: '10 分钟内登录失败次数达到阈值时触发',
  backup_failed: '手动或定时备份任务失败时触发',
}

export function formatRuleCondition(rule: AlertRule): string {
  const parts: string[] = []
  if (rule.type === 'traffic_threshold' && rule.params?.traffic_bytes) {
    const periodLabel = rule.params.traffic_period === 'month' ? '每月' : '每日'
    parts.push(`${periodLabel} ≥ ${formatBytes(rule.params.traffic_bytes)}`)
  }
  if (rule.type === 'login_failed' && rule.params?.failure_count) {
    parts.push(`10 分钟失败 ≥ ${rule.params.failure_count} 次`)
  }
  if (rule.params?.target_ids && rule.params.target_ids.length > 0) {
    parts.push(`指定对象 ${rule.params.target_ids.length} 个`)
  } else if (rule.type !== 'login_failed' && rule.type !== 'backup_failed') {
    parts.push('全部对象')
  }
  if (rule.for_seconds && rule.for_seconds > 0) {
    parts.push(`持续 ${rule.for_seconds} 秒`)
  }
  parts.push(`冷却 ${rule.cooldown_seconds} 秒`)
  return parts.join(' · ')
}
