<script setup lang="ts">
import {
  Activity,
  AlertCircle,
  AlertTriangle,
  BellRing,
  CheckCheck,
  CheckCircle2,
  Clock,
  Download,
  HelpCircle,
  Info,
  Loader2,
  MinusCircle,
  PauseCircle,
  Play,
  RefreshCw,
  RotateCcw,
  ShieldCheck,
  ShieldOff,
  Square,
  WifiOff,
  XCircle,
} from 'lucide-vue-next'
import { NIcon, NTag } from 'naive-ui'
import { computed, type Component } from 'vue'
import { getSyncBadgeMeta, type SyncBadgeIconKey, type SyncBadgeInput } from '@/utils/syncStatus'

export type StatusKind =
  | 'online'
  | 'instance'
  | 'tunnel'
  | 'sync'
  | 'enabled'
  | 'alert'
  | 'level'
  | 'credential'
  | 'enrollment'
  | 'revision'
  | 'backup'
  | 'upgrade'

export type TagType = 'default' | 'info' | 'success' | 'warning' | 'error'

interface PresetMeta {
  type: TagType
  label: string
  icon: Component
  spin?: boolean
}

const PRESETS: Record<Exclude<StatusKind, 'sync'>, Record<string, PresetMeta>> = {
  online: {
    true: { type: 'success', label: '在线', icon: CheckCircle2 },
    false: { type: 'default', label: '离线', icon: WifiOff },
  },
  instance: {
    running: { type: 'success', label: '运行中', icon: Play },
    starting: { type: 'info', label: '启动中', icon: Loader2, spin: true },
    stopped: { type: 'default', label: '已停止', icon: Square },
    failed: { type: 'error', label: '异常', icon: AlertCircle },
    unknown: { type: 'warning', label: '未知', icon: HelpCircle },
  },
  tunnel: {
    running: { type: 'success', label: '运行中', icon: CheckCircle2 },
    waiting: { type: 'info', label: '等待中', icon: Clock },
    error: { type: 'error', label: '隧道错误', icon: XCircle },
    offline: { type: 'default', label: '离线', icon: WifiOff },
    unknown: { type: 'warning', label: '未知', icon: HelpCircle },
  },
  enabled: {
    true: { type: 'success', label: '已启用', icon: CheckCircle2 },
    false: { type: 'default', label: '已停用', icon: PauseCircle },
  },
  alert: {
    firing: { type: 'error', label: '告警中', icon: BellRing },
    resolved: { type: 'success', label: '已恢复', icon: CheckCircle2 },
  },
  level: {
    info: { type: 'info', label: '信息', icon: Info },
    warning: { type: 'warning', label: '警告', icon: AlertTriangle },
    error: { type: 'error', label: '错误', icon: XCircle },
  },
  credential: {
    active: { type: 'success', label: '有效', icon: ShieldCheck },
    revoked: { type: 'error', label: '已吊销', icon: ShieldOff },
  },
  enrollment: {
    pending: { type: 'info', label: '待使用', icon: Clock },
    used: { type: 'success', label: '已使用', icon: CheckCircle2 },
    expired: { type: 'default', label: '已过期', icon: XCircle },
  },
  revision: {
    pending: { type: 'info', label: '待下发', icon: Clock },
    applying: { type: 'warning', label: '下发中', icon: RefreshCw, spin: true },
    applied: { type: 'success', label: '已生效', icon: CheckCircle2 },
    rolled_back: { type: 'warning', label: '已回滚', icon: RotateCcw },
    failed: { type: 'error', label: '失败', icon: XCircle },
    superseded: { type: 'default', label: '已替代', icon: MinusCircle },
  },
  backup: {
    running: { type: 'info', label: '进行中', icon: Loader2, spin: true },
    succeeded: { type: 'success', label: '成功', icon: CheckCircle2 },
    failed: { type: 'error', label: '失败', icon: XCircle },
  },
  upgrade: {
    pending: { type: 'info', label: '等待中', icon: Clock },
    running: { type: 'info', label: '进行中', icon: Loader2, spin: true },
    downloading: { type: 'info', label: '下载中', icon: Download },
    verifying: { type: 'info', label: '校验中', icon: ShieldCheck },
    switching: { type: 'warning', label: '切换中', icon: RefreshCw, spin: true },
    checking: { type: 'info', label: '健康检查', icon: Activity },
    succeeded: { type: 'success', label: '成功', icon: CheckCircle2 },
    partial: { type: 'warning', label: '部分成功', icon: AlertTriangle },
    rolled_back: { type: 'warning', label: '已回滚', icon: RotateCcw },
    failed: { type: 'error', label: '失败', icon: XCircle },
  },
}

const DEFAULT_ICONS: Record<TagType, Component> = {
  default: MinusCircle,
  info: Info,
  success: CheckCircle2,
  warning: AlertTriangle,
  error: XCircle,
}

const SYNC_ICON_MAP: Record<SyncBadgeIconKey, Component> = {
  synced: CheckCheck,
  pending: Clock,
  applying: RefreshCw,
  unknown: HelpCircle,
  offline: WifiOff,
  failed: AlertTriangle,
}

const props = withDefaults(
  defineProps<{
    kind?: StatusKind
    value?: string | boolean | null
    sync?: SyncBadgeInput | null
    nodeOnline?: boolean | null
    type?: TagType
    label?: string
    icon?: Component
    size?: 'small' | 'medium' | 'large'
    bordered?: boolean
  }>(),
  {
    size: 'small',
    bordered: true,
    nodeOnline: null,
  },
)

const resolved = computed<PresetMeta>(() => {
  const key = props.value === null || props.value === undefined ? '' : String(props.value)
  if (props.kind === 'sync') {
    const syncInput = props.sync ?? { status: key }
    const meta = getSyncBadgeMeta(syncInput, props.nodeOnline)
    return {
      type: props.type ?? meta.type,
      label: props.label ?? meta.label,
      icon: props.icon ?? SYNC_ICON_MAP[meta.iconKey],
      spin: meta.spin,
    }
  }
  const preset = props.kind ? PRESETS[props.kind]?.[key] : undefined
  const type = props.type ?? preset?.type ?? 'default'
  return {
    type,
    label: props.label ?? preset?.label ?? (key || '未知'),
    icon: props.icon ?? preset?.icon ?? DEFAULT_ICONS[type],
    spin: preset?.spin ?? false,
  }
})
</script>

<template>
  <NTag :type="resolved.type" :size="size" :bordered="bordered" class="status-badge">
    <template #icon>
      <NIcon
        :component="resolved.icon"
        :class="{ 'status-spin': resolved.spin }"
        aria-hidden="true"
      />
    </template>
    <span>{{ resolved.label }}</span>
  </NTag>
</template>

<style scoped>
.status-badge {
  font-weight: 500;
  white-space: nowrap;
}

.status-spin {
  animation: zfrp-spin 1.4s linear infinite;
}

@keyframes zfrp-spin {
  from {
    transform: rotate(0deg);
  }
  to {
    transform: rotate(360deg);
  }
}

@media (prefers-reduced-motion: reduce) {
  .status-spin {
    animation: none;
  }
}
</style>
