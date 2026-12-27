import type { Schemas } from '@/api/client'
import { formatBytes } from '@/utils/format'
import { getSyncDetailInfo } from '@/utils/syncStatus'

export type Tunnel = Schemas['Tunnel']
export type TunnelType = Schemas['TunnelType']
export type TunnelPluginType = NonNullable<Schemas['TunnelOptions']['plugin']>['type']
export type TrafficAmount = Schemas['TrafficAmount']
export type HeaderValues = Schemas['HeaderValues']

export interface TunnelTypeMeta {
  value: TunnelType
  label: string
  description: string
  supportsRemotePort: boolean
  supportsDomain: boolean
  supportsLocations: boolean
  supportsHttpAuth: boolean
  supportsHostRewrite: boolean
  supportsLbGroup: boolean
  supportsPlugin: boolean
  isPrivate: boolean
}

export const TUNNEL_TYPES: TunnelTypeMeta[] = [
  {
    value: 'tcp',
    label: 'TCP',
    description: '通用 TCP 端口转发（SSH、数据库、RDP 等）',
    supportsRemotePort: true,
    supportsDomain: false,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: true,
    supportsPlugin: true,
    isPrivate: false,
  },
  {
    value: 'udp',
    label: 'UDP',
    description: 'UDP 端口转发（DNS、游戏、WireGuard 等）',
    supportsRemotePort: true,
    supportsDomain: false,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: false,
    supportsPlugin: false,
    isPrivate: false,
  },
  {
    value: 'http',
    label: 'HTTP',
    description: '基于域名或路径的明文 Web 服务',
    supportsRemotePort: false,
    supportsDomain: true,
    supportsLocations: true,
    supportsHttpAuth: true,
    supportsHostRewrite: true,
    supportsLbGroup: true,
    supportsPlugin: true,
    isPrivate: false,
  },
  {
    value: 'https',
    label: 'HTTPS',
    description: '基于 SNI 域名的 TLS 加密 Web 服务',
    supportsRemotePort: false,
    supportsDomain: true,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: true,
    supportsPlugin: true,
    isPrivate: false,
  },
  {
    value: 'tcpmux',
    label: 'TCPMux',
    description: 'HTTP CONNECT 端口多路复用',
    supportsRemotePort: false,
    supportsDomain: true,
    supportsLocations: false,
    supportsHttpAuth: true,
    supportsHostRewrite: false,
    supportsLbGroup: true,
    supportsPlugin: true,
    isPrivate: false,
  },
  {
    value: 'stcp',
    label: 'STCP',
    description: '加密 TCP 点对点访问（需配置访问端，不暴露公网端口）',
    supportsRemotePort: false,
    supportsDomain: false,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: false,
    supportsPlugin: true,
    isPrivate: true,
  },
  {
    value: 'sudp',
    label: 'SUDP',
    description: '加密 UDP 访问（需配置访问端，不暴露公网端口）',
    supportsRemotePort: false,
    supportsDomain: false,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: false,
    supportsPlugin: false,
    isPrivate: true,
  },
  {
    value: 'xtcp',
    label: 'XTCP',
    description: 'P2P 直连穿透（需配置访问端，NAT 打洞失败时不可直连）',
    supportsRemotePort: false,
    supportsDomain: false,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: false,
    supportsPlugin: true,
    isPrivate: true,
  },
]

export function getTunnelTypeMeta(type: TunnelType): TunnelTypeMeta {
  return TUNNEL_TYPES.find((t) => t.value === type) ?? TUNNEL_TYPES[0]!
}

export type PluginFieldKey =
  | 'local_addr'
  | 'local_path'
  | 'strip_prefix'
  | 'unix_path'
  | 'username'
  | 'plugin_password'
  | 'host_header_rewrite'
  | 'enable_http2'
  | 'crt_path'
  | 'key_path'
  | 'plugin_request_headers'

export const PLUGIN_ALLOWED_FIELDS: Record<TunnelPluginType, PluginFieldKey[]> = {
  http_proxy: ['username', 'plugin_password'],
  socks5: ['username', 'plugin_password'],
  static_file: ['local_path', 'strip_prefix', 'username', 'plugin_password'],
  unix_domain_socket: ['unix_path'],
  http2https: ['local_addr', 'host_header_rewrite', 'plugin_request_headers'],
  http2http: ['local_addr', 'host_header_rewrite', 'plugin_request_headers'],
  https2http: [
    'local_addr',
    'host_header_rewrite',
    'plugin_request_headers',
    'enable_http2',
    'crt_path',
    'key_path',
  ],
  https2https: [
    'local_addr',
    'host_header_rewrite',
    'plugin_request_headers',
    'enable_http2',
    'crt_path',
    'key_path',
  ],
  tls2raw: ['local_addr', 'crt_path', 'key_path'],
}

export const PLUGIN_REQUIRED_FIELDS: Partial<Record<TunnelPluginType, PluginFieldKey[]>> = {
  static_file: ['local_path'],
  unix_domain_socket: ['unix_path'],
  http2https: ['local_addr'],
  http2http: ['local_addr'],
  https2http: ['local_addr'],
  https2https: ['local_addr'],
  tls2raw: ['local_addr'],
}

export const PLUGIN_TYPES: Array<{ value: TunnelPluginType; label: string }> = [
  { value: 'http_proxy', label: 'http_proxy（HTTP 代理）' },
  { value: 'socks5', label: 'socks5（SOCKS5 代理）' },
  { value: 'static_file', label: 'static_file（静态文件服务）' },
  { value: 'unix_domain_socket', label: 'unix_domain_socket（Unix 套接字）' },
  { value: 'http2https', label: 'http2https（HTTP 转 HTTPS）' },
  { value: 'https2http', label: 'https2http（HTTPS 转 HTTP）' },
  { value: 'https2https', label: 'https2https（HTTPS 转 HTTPS）' },
  { value: 'http2http', label: 'http2http（HTTP 转 HTTP）' },
  { value: 'tls2raw', label: 'tls2raw（TLS 卸载为明文）' },
]

export interface HeaderExistingEntry {
  action: 'keep' | 'override' | 'delete'
  value: string
  allowEmpty: boolean
}

export interface HeaderAddedPair {
  key: string
  value: string
  allowEmpty: boolean
}

export interface HeaderEditorState {
  existing: Record<string, HeaderExistingEntry>
  added: HeaderAddedPair[]
}

export function createHeaderEditorState(existingNames: string[]): HeaderEditorState {
  const existing: Record<string, HeaderExistingEntry> = {}
  for (const name of existingNames) {
    existing[name] = { action: 'keep', value: '', allowEmpty: false }
  }
  return { existing, added: [] }
}

export function validateHeaderEditorState(state: HeaderEditorState, label: string): string | null {
  for (const [name, entry] of Object.entries(state.existing)) {
    if (entry.action === 'override' && entry.value === '' && !entry.allowEmpty) {
      return `${label}中的「${name}」已选择覆盖但尚未填写新值（如需空值请勾选“允许空值”）`
    }
  }
  for (let i = 0; i < state.added.length; i += 1) {
    const row = state.added[i]!
    const k = row.key.trim()
    if (!k && (row.value !== '' || row.allowEmpty)) {
      return `${label}第 ${i + 1} 行新增项请填写 Header 名称`
    }
    if (k && row.value === '' && !row.allowEmpty) {
      return `${label}中的新增项「${k}」尚未填写值（如需空值请勾选“允许空值”）`
    }
  }
  return null
}

export function buildHeaderValues(state: HeaderEditorState): HeaderValues | undefined {
  const out: HeaderValues = {}
  const lowerToKey = new Map<string, string>()

  for (const [name, entry] of Object.entries(state.existing)) {
    if (entry.action === 'delete') {
      out[name] = null
      lowerToKey.set(name.toLowerCase(), name)
    } else if (entry.action === 'override') {
      out[name] = entry.value
      lowerToKey.set(name.toLowerCase(), name)
    }
  }

  for (const pair of state.added) {
    const k = pair.key.trim()
    if (!k) continue
    const prevKey = lowerToKey.get(k.toLowerCase())
    if (prevKey && prevKey !== k) {
      delete out[prevKey]
    }
    out[k] = pair.value
    lowerToKey.set(k.toLowerCase(), k)
  }

  return Object.keys(out).length > 0 ? out : undefined
}

/**
 * traffic_today 正在由 O2 改为可空：为 null/undefined 时显示“暂无数据”，严禁显示 0。
 */
export function formatTrafficToday(traffic: TrafficAmount | null | undefined): string {
  if (!traffic || typeof traffic !== 'object') return '暂无数据'
  const total = traffic.bytes_in + traffic.bytes_out
  return `${formatBytes(total)}（入 ${formatBytes(traffic.bytes_in)} / 出 ${formatBytes(traffic.bytes_out)}）`
}

export function formatTrafficCompact(traffic: TrafficAmount | null | undefined): string {
  if (!traffic || typeof traffic !== 'object') return '暂无数据'
  return formatBytes(traffic.bytes_in + traffic.bytes_out)
}

export function getSyncHelpText(
  sync: Schemas['Sync'],
  options: { nodeOnline?: boolean | null; nowMs?: number } = {},
): string {
  switch (sync.status) {
    case 'pending':
      return `已保存至面板（修订 #${sync.latest_revision}），正在等待下发到设备；若设备离线将在重连后自动下发。`
    case 'applying':
      return getSyncDetailInfo(sync, options).summaryText
    case 'failed':
      if (sync.applied_revision === 0) {
        return '首次配置下发失败，当前尚无已生效修订。请检查失败原因后修改隧道参数或点击「重新下发」。'
      }
      return `下发失败，设备仍在运行修订 #${sync.applied_revision}。请检查失败原因后修改隧道参数或点击「重新下发」。`
    case 'synced':
      return `配置已在设备生效（修订 #${sync.applied_revision}）。`
    default:
      return ''
  }
}

export function getTunnelStatusAdvice(
  tunnel: Tunnel,
  options: { nodeOnline?: boolean | null; nowMs?: number } = {},
): string {
  if (!tunnel.enabled) {
    if (tunnel.sync.status === 'synced') {
      return '隧道已停用，配置不会在设备上激活（固定端口仍保留占用）。'
    }
    return `停用尚未在设备生效，隧道可能仍可访问。${getSyncHelpText(tunnel.sync, options)}`
  }
  if (tunnel.sync.status !== 'synced') {
    return getSyncHelpText(tunnel.sync, options)
  }
  if (tunnel.status === 'error') {
    return '隧道启动或运行异常，常见原因包括：frps 远程端口被占用、域名/路径冲突、本地服务未启动或超出允许端口范围。请核对错误信息并编辑隧道或检查本地服务。'
  }
  if (tunnel.status === 'offline') {
    return '所属设备离线或 frpc 实例已停止，设备重连并启动 frpc 后隧道会自动恢复。'
  }
  if (tunnel.status === 'waiting') {
    return '配置已下发到设备，正在等待 frpc 向 frps 注册完成。'
  }
  return '隧道配置已生效并正常运行。'
}
