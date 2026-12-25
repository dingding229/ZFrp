import type { Schemas } from '@/api/client'
import { formatBytes } from '@/utils/format'

export type Tunnel = Schemas['Tunnel']
export type TunnelType = Schemas['TunnelType']
export type TunnelPluginType = NonNullable<Schemas['TunnelOptions']['plugin']>['type']
export type TrafficAmount = Schemas['TrafficAmount']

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
    supportsLbGroup: true,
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
    isPrivate: true,
  },
]

export function getTunnelTypeMeta(type: TunnelType): TunnelTypeMeta {
  return TUNNEL_TYPES.find((t) => t.value === type) ?? TUNNEL_TYPES[0]!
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

export function getSyncHelpText(sync: Schemas['Sync']): string {
  switch (sync.status) {
    case 'pending':
      return `已保存至面板（修订 #${sync.latest_revision}），正在等待下发到设备；若设备离线将在重连后自动下发。`
    case 'applying':
      return `正在下发并校验修订 #${sync.latest_revision}，请稍候。`
    case 'failed':
      return `下发失败，设备仍在运行修订 #${sync.applied_revision}。请检查失败原因后修改隧道参数或点击「重新下发」。`
    case 'synced':
      return `配置已在设备生效（修订 #${sync.applied_revision}）。`
    default:
      return ''
  }
}

export function getTunnelErrorAdvice(tunnel: Tunnel): string {
  if (tunnel.status === 'error') {
    return '隧道启动或运行异常，常见原因包括：frps 远程端口被占用、域名/路径冲突、本地服务未启动或超出允许端口范围。请核对错误信息并编辑隧道或检查本地服务。'
  }
  if (tunnel.sync.status === 'failed') {
    return getSyncHelpText(tunnel.sync)
  }
  if (tunnel.status === 'offline') {
    return '所属设备离线或 frpc 实例已停止，设备重连并启动 frpc 后隧道会自动恢复。'
  }
  if (tunnel.status === 'waiting') {
    return '隧道配置已下发，正在等待 frpc 向 frps 注册完成。'
  }
  return ''
}
