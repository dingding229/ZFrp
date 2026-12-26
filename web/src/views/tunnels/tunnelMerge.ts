import type { Schemas } from '@/api/client'
import type {
  HeaderEditorState,
  Tunnel,
  TunnelPluginType,
  TunnelType,
} from './tunnelMeta'

type TunnelHealthCheck = NonNullable<Schemas['TunnelOptions']['health_check']>
type TunnelOptions = Schemas['TunnelOptions']
type TunnelPlugin = NonNullable<Schemas['TunnelOptions']['plugin']>
export type TunnelSecretKey = 'secret_key' | 'http_password' | 'lb_group_key' | 'plugin_password'
export type TunnelHeaderField = 'request_headers' | 'response_headers' | 'plugin_request_headers'
export type MergeChoice = 'latest' | 'mine'

export interface TunnelMergeCapabilities {
  supportsRemotePort: boolean
  supportsDomain: boolean
  supportsLocations: boolean
  supportsHttpAuth: boolean
  supportsHostRewrite: boolean
  supportsLbGroup: boolean
  supportsPlugin: boolean
}

const TYPE_MERGE_CAPS: Record<TunnelType, TunnelMergeCapabilities> = {
  tcp: {
    supportsRemotePort: true,
    supportsDomain: false,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: true,
    supportsPlugin: true,
  },
  udp: {
    supportsRemotePort: true,
    supportsDomain: false,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: false,
    supportsPlugin: false,
  },
  http: {
    supportsRemotePort: false,
    supportsDomain: true,
    supportsLocations: true,
    supportsHttpAuth: true,
    supportsHostRewrite: true,
    supportsLbGroup: true,
    supportsPlugin: true,
  },
  https: {
    supportsRemotePort: false,
    supportsDomain: true,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: true,
    supportsPlugin: true,
  },
  tcpmux: {
    supportsRemotePort: false,
    supportsDomain: true,
    supportsLocations: false,
    supportsHttpAuth: true,
    supportsHostRewrite: false,
    supportsLbGroup: true,
    supportsPlugin: true,
  },
  stcp: {
    supportsRemotePort: false,
    supportsDomain: false,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: false,
    supportsPlugin: true,
  },
  sudp: {
    supportsRemotePort: false,
    supportsDomain: false,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: false,
    supportsPlugin: false,
  },
  xtcp: {
    supportsRemotePort: false,
    supportsDomain: false,
    supportsLocations: false,
    supportsHttpAuth: false,
    supportsHostRewrite: false,
    supportsLbGroup: false,
    supportsPlugin: true,
  },
}

export function getTunnelMergeCapabilities(type: TunnelType): TunnelMergeCapabilities {
  return TYPE_MERGE_CAPS[type] ?? TYPE_MERGE_CAPS.tcp
}

export interface LocalTargetDirect {
  mode: 'direct'
  local_ip: string
  local_port: number | null
  health_check: TunnelHealthCheck | null
}

export interface LocalTargetPlugin {
  mode: 'plugin'
  plugin: TunnelPlugin
}

export type LocalTargetSnapshot = LocalTargetDirect | LocalTargetPlugin

export interface TunnelSecretInputs {
  secret_key_entered: boolean
  http_password_entered: boolean
  http_password_cleared: boolean
  lb_group_key_entered: boolean
  lb_group_key_cleared: boolean
  plugin_password_entered: boolean
  plugin_password_cleared: boolean
}

export interface HeaderNamesSnapshot {
  request_headers: string[]
  response_headers: string[]
  plugin_request_headers: string[]
}

export type HeaderStatesSnapshot = Record<TunnelHeaderField, HeaderEditorState>

export interface TunnelMergeSnapshot {
  type: TunnelType
  name: string
  enabled: boolean
  localTarget: LocalTargetSnapshot
  remote_port: number | null
  custom_domains: string[]
  subdomain: string | null
  lb_group: string
  remark: string
  locations: string[]
  host_header_rewrite: string
  http_user: string
  route_by_http_user: string
  use_encryption: boolean
  use_compression: boolean
  bandwidth_limit: string
  proxy_protocol_version: '' | 'v1' | 'v2'
  secrets_set: TunnelSecretKey[]
  header_names: HeaderNamesSnapshot
  secretInputs: TunnelSecretInputs
  headerStates: HeaderStatesSnapshot
}

export interface AutoMergedField {
  key: string
  label: string
  from: string
  to: string
}

export interface MergeConflictItem {
  key: string
  kind: 'field' | 'secret' | 'header_added' | 'header_deleted'
  label: string
  latestDisplay: string
  mineDisplay: string
  defaultChoice: MergeChoice
  secretKey?: TunnelSecretKey
  headerField?: TunnelHeaderField
  headerName?: string
  headerAddedValue?: { value: string; allowEmpty: boolean }
  applyToSnapshot?: (target: TunnelMergeSnapshot, choice: MergeChoice) => void
}

export interface ThreeWayMergeResult {
  orig: TunnelMergeSnapshot
  latest: TunnelMergeSnapshot
  mine: TunnelMergeSnapshot
  baseMerged: TunnelMergeSnapshot
  autoAdopted: AutoMergedField[]
  conflicts: MergeConflictItem[]
  warnings: string[]
  hasUnreadableNotice: boolean
}

export interface AppliedMergeOutput {
  snapshot: TunnelMergeSnapshot
  notices: string[]
}

export function canonicalEq(a: unknown, b: unknown): boolean {
  return JSON.stringify(a) === JSON.stringify(b)
}

export function normalizedDomainList(domains: readonly string[]): string[] {
  return [...domains.map((d) => d.trim().toLowerCase()).filter(Boolean)].sort()
}

export function canonicalPlugin(plugin: TunnelPlugin | undefined | null): TunnelPlugin | undefined {
  if (!plugin) return undefined
  const p: TunnelPlugin = { type: plugin.type }
  if (plugin.local_addr?.trim()) p.local_addr = plugin.local_addr.trim()
  if (plugin.local_path?.trim()) p.local_path = plugin.local_path.trim()
  if (plugin.strip_prefix?.trim()) p.strip_prefix = plugin.strip_prefix.trim()
  if (plugin.unix_path?.trim()) p.unix_path = plugin.unix_path.trim()
  if (plugin.username?.trim()) p.username = plugin.username.trim()
  if (plugin.host_header_rewrite?.trim()) {
    p.host_header_rewrite = plugin.host_header_rewrite.trim()
  }
  if (typeof plugin.enable_http2 === 'boolean') p.enable_http2 = plugin.enable_http2
  if (plugin.crt_path?.trim()) p.crt_path = plugin.crt_path.trim()
  if (plugin.key_path?.trim()) p.key_path = plugin.key_path.trim()
  return p
}

export function canonicalHealthCheck(
  hc: TunnelHealthCheck | undefined | null,
): TunnelHealthCheck | null {
  if (!hc) return null
  const out: TunnelHealthCheck = { type: hc.type }
  if (typeof hc.timeout_seconds === 'number') out.timeout_seconds = hc.timeout_seconds
  if (typeof hc.max_failed === 'number') out.max_failed = hc.max_failed
  if (typeof hc.interval_seconds === 'number') out.interval_seconds = hc.interval_seconds
  if (hc.type === 'http' && hc.path?.trim()) out.path = hc.path.trim()
  return out
}

export function canonicalTunnelOptions(opts: TunnelOptions | undefined | null): TunnelOptions {
  const o = opts ?? {}
  const out: TunnelOptions = {}
  if (o.use_encryption) out.use_encryption = true
  if (o.use_compression) out.use_compression = true
  if (o.bandwidth_limit?.trim()) {
    out.bandwidth_limit = o.bandwidth_limit.trim()
    out.bandwidth_limit_mode = o.bandwidth_limit_mode || 'client'
  }
  if (o.proxy_protocol_version) out.proxy_protocol_version = o.proxy_protocol_version
  const hc = canonicalHealthCheck(o.health_check)
  if (hc && !o.plugin) out.health_check = hc
  if (o.locations && o.locations.length > 0) {
    const locs = o.locations.map((s) => s.trim()).filter(Boolean)
    if (locs.length > 0) out.locations = locs
  }
  if (o.http_user?.trim()) out.http_user = o.http_user.trim()
  if (o.host_header_rewrite?.trim()) out.host_header_rewrite = o.host_header_rewrite.trim()
  if (o.route_by_http_user?.trim()) out.route_by_http_user = o.route_by_http_user.trim()
  const p = canonicalPlugin(o.plugin)
  if (p) out.plugin = p
  return out
}

function emptySecretInputs(): TunnelSecretInputs {
  return {
    secret_key_entered: false,
    http_password_entered: false,
    http_password_cleared: false,
    lb_group_key_entered: false,
    lb_group_key_cleared: false,
    plugin_password_entered: false,
    plugin_password_cleared: false,
  }
}

function cloneHeaderEditorState(src: HeaderEditorState): HeaderEditorState {
  const existing: HeaderEditorState['existing'] = {}
  for (const [k, v] of Object.entries(src.existing)) {
    existing[k] = { action: v.action, value: v.value, allowEmpty: v.allowEmpty }
  }
  const added = src.added.map((row) => ({
    key: row.key,
    value: row.value,
    allowEmpty: row.allowEmpty,
  }))
  return { existing, added }
}

function createHeaderStateFromNames(names: readonly string[]): HeaderEditorState {
  const existing: HeaderEditorState['existing'] = {}
  for (const name of names) {
    existing[name] = { action: 'keep', value: '', allowEmpty: false }
  }
  return { existing, added: [] }
}

export function cloneMergeSnapshot(s: TunnelMergeSnapshot): TunnelMergeSnapshot {
  const caps = getTunnelMergeCapabilities(s.type)
  const localTarget: LocalTargetSnapshot =
    caps.supportsPlugin && s.localTarget.mode === 'plugin'
      ? {
          mode: 'plugin',
          plugin: canonicalPlugin(s.localTarget.plugin) ?? { type: s.localTarget.plugin.type },
        }
      : {
          mode: 'direct',
          local_ip: s.localTarget.mode === 'direct' ? s.localTarget.local_ip.trim() || '127.0.0.1' : '127.0.0.1',
          local_port: s.localTarget.mode === 'direct' ? (s.localTarget.local_port ?? null) : null,
          health_check:
            s.localTarget.mode === 'direct'
              ? canonicalHealthCheck(s.localTarget.health_check)
              : null,
        }

  return {
    type: s.type,
    name: s.name.trim(),
    enabled: Boolean(s.enabled),
    localTarget,
    remote_port: caps.supportsRemotePort ? (s.remote_port ?? null) : null,
    custom_domains: caps.supportsDomain ? normalizedDomainList(s.custom_domains) : [],
    subdomain: caps.supportsDomain ? s.subdomain?.trim().toLowerCase() || null : null,
    lb_group: caps.supportsLbGroup ? s.lb_group.trim() : '',
    remark: s.remark.trim(),
    locations: caps.supportsLocations ? s.locations.map((x) => x.trim()).filter(Boolean) : [],
    host_header_rewrite: caps.supportsHostRewrite ? s.host_header_rewrite.trim() : '',
    http_user: caps.supportsHttpAuth ? s.http_user.trim() : '',
    route_by_http_user: caps.supportsHttpAuth ? s.route_by_http_user.trim() : '',
    use_encryption: Boolean(s.use_encryption),
    use_compression: Boolean(s.use_compression),
    bandwidth_limit: s.bandwidth_limit.trim(),
    proxy_protocol_version: s.proxy_protocol_version,
    secrets_set: [...s.secrets_set],
    header_names: {
      request_headers: [...s.header_names.request_headers],
      response_headers: [...s.header_names.response_headers],
      plugin_request_headers: [...s.header_names.plugin_request_headers],
    },
    secretInputs: { ...s.secretInputs },
    headerStates: {
      request_headers: cloneHeaderEditorState(s.headerStates.request_headers),
      response_headers: cloneHeaderEditorState(s.headerStates.response_headers),
      plugin_request_headers: cloneHeaderEditorState(s.headerStates.plugin_request_headers),
    },
  }
}

export function snapshotFromTunnel(t: Tunnel): TunnelMergeSnapshot {
  const caps = getTunnelMergeCapabilities(t.type)
  const opts = canonicalTunnelOptions(t.options)
  const reqNames = [...(t.header_names?.request_headers ?? [])]
  const respNames = [...(t.header_names?.response_headers ?? [])]
  const pluginNames = [...(t.header_names?.plugin_request_headers ?? [])]

  const localTarget: LocalTargetSnapshot =
    caps.supportsPlugin && opts.plugin
      ? { mode: 'plugin', plugin: opts.plugin }
      : {
          mode: 'direct',
          local_ip: (t.local_ip ?? '').trim() || '127.0.0.1',
          local_port: t.local_port ?? null,
          health_check: canonicalHealthCheck(opts.health_check),
        }

  return cloneMergeSnapshot({
    type: t.type,
    name: t.name ?? '',
    enabled: Boolean(t.enabled),
    localTarget,
    remote_port: t.remote_port ?? null,
    custom_domains: t.custom_domains ?? [],
    subdomain: t.subdomain ?? null,
    lb_group: t.lb_group ?? '',
    remark: t.remark ?? '',
    locations: opts.locations ?? [],
    host_header_rewrite: opts.host_header_rewrite ?? '',
    http_user: opts.http_user ?? '',
    route_by_http_user: opts.route_by_http_user ?? '',
    use_encryption: Boolean(opts.use_encryption),
    use_compression: Boolean(opts.use_compression),
    bandwidth_limit: opts.bandwidth_limit?.trim()
      ? `${opts.bandwidth_limit.trim()} (${opts.bandwidth_limit_mode || 'client'})`
      : '',
    proxy_protocol_version: opts.proxy_protocol_version ?? '',
    secrets_set: (t.secrets_set ?? []).filter(
      (k): k is TunnelSecretKey =>
        k === 'secret_key' ||
        k === 'http_password' ||
        k === 'lb_group_key' ||
        k === 'plugin_password',
    ),
    header_names: {
      request_headers: reqNames,
      response_headers: respNames,
      plugin_request_headers: pluginNames,
    },
    secretInputs: emptySecretInputs(),
    headerStates: {
      request_headers: createHeaderStateFromNames(reqNames),
      response_headers: createHeaderStateFromNames(respNames),
      plugin_request_headers: createHeaderStateFromNames(pluginNames),
    },
  })
}

const PLUGIN_LABELS: Record<TunnelPluginType, string> = {
  http_proxy: 'http_proxy（HTTP 代理）',
  socks5: 'socks5（SOCKS5 代理）',
  static_file: 'static_file（静态文件）',
  unix_domain_socket: 'unix_domain_socket（Unix 套接字）',
  http2https: 'http2https（HTTP 转 HTTPS）',
  https2http: 'https2http（HTTPS 转 HTTP）',
  https2https: 'https2https（HTTPS 转 HTTPS）',
  http2http: 'http2http（HTTP 转 HTTP）',
  tls2raw: 'tls2raw（TLS 卸载）',
}

export function formatLocalTarget(target: LocalTargetSnapshot): string {
  if (target.mode === 'direct') {
    const ip = target.local_ip.trim() || '127.0.0.1'
    const port = target.local_port !== null ? String(target.local_port) : '未填'
    return `直连本地端口 ${ip}:${port}（健康检查：${formatHealthCheck(target.health_check)}）`
  }
  const p = target.plugin
  const parts: string[] = []
  if (p.local_addr) parts.push(`目标=${p.local_addr}`)
  if (p.local_path) parts.push(`目录=${p.local_path}`)
  if (p.strip_prefix) parts.push(`前缀=${p.strip_prefix}`)
  if (p.unix_path) parts.push(`路径=${p.unix_path}`)
  if (p.username) parts.push(`用户名=${p.username}`)
  if (p.host_header_rewrite) parts.push(`Host重写=${p.host_header_rewrite}`)
  if (typeof p.enable_http2 === 'boolean') parts.push(`HTTP/2=${p.enable_http2 ? '开启' : '关闭'}`)
  if (p.crt_path || p.key_path) {
    parts.push(`证书=${p.crt_path || '未填'} / 私钥=${p.key_path || '未填'}`)
  }
  const title = PLUGIN_LABELS[p.type] ?? p.type
  return parts.length > 0 ? `插件 ${title}（${parts.join('，')}，不支持健康检查）` : `插件 ${title}（不支持健康检查）`
}

export function formatHealthCheck(hc: TunnelHealthCheck | null): string {
  if (!hc) return '不启用'
  const parts: string[] = []
  if (hc.path) parts.push(`路径=${hc.path}`)
  if (hc.interval_seconds !== undefined) parts.push(`间隔=${hc.interval_seconds}s`)
  if (hc.timeout_seconds !== undefined) parts.push(`超时=${hc.timeout_seconds}s`)
  if (hc.max_failed !== undefined) parts.push(`失败阈值=${hc.max_failed}`)
  const head = hc.type === 'http' ? 'HTTP 状态探测' : 'TCP 端口探测'
  return parts.length > 0 ? `${head}（${parts.join('，')}）` : head
}

function fmtScalar(v: unknown): string {
  if (v === null || v === undefined || v === '') return '空'
  if (typeof v === 'boolean') return v ? '是' : '否'
  if (Array.isArray(v)) return v.length > 0 ? v.join(', ') : '空'
  if (typeof v === 'object') return JSON.stringify(v)
  return String(v)
}

interface SnapshotFieldDef<K extends keyof TunnelMergeSnapshot> {
  key: K
  label: string
  applicable?: (caps: TunnelMergeCapabilities) => boolean
  format?: (v: TunnelMergeSnapshot[K]) => string
}

function mergeField<K extends keyof TunnelMergeSnapshot>(
  def: SnapshotFieldDef<K>,
  orig: TunnelMergeSnapshot,
  latest: TunnelMergeSnapshot,
  mine: TunnelMergeSnapshot,
  baseMerged: TunnelMergeSnapshot,
  autoAdopted: AutoMergedField[],
  conflicts: MergeConflictItem[],
  caps: TunnelMergeCapabilities,
) {
  if (def.applicable && !def.applicable(caps)) return
  const o = orig[def.key]
  const l = latest[def.key]
  const m = mine[def.key]
  if (canonicalEq(o, l)) return
  const fmt = def.format ?? ((val: TunnelMergeSnapshot[K]) => fmtScalar(val))
  if (canonicalEq(o, m)) {
    baseMerged[def.key] = structuredCloneValue(l)
    autoAdopted.push({
      key: String(def.key),
      label: def.label,
      from: fmt(o),
      to: fmt(l),
    })
  } else if (!canonicalEq(m, l)) {
    conflicts.push({
      key: String(def.key),
      kind: 'field',
      label: def.label,
      latestDisplay: fmt(l),
      mineDisplay: fmt(m),
      defaultChoice: 'latest',
      applyToSnapshot: (target, choice) => {
        target[def.key] = structuredCloneValue(choice === 'latest' ? l : m)
      },
    })
  }
}

function structuredCloneValue<T>(v: T): T {
  if (v === null || v === undefined || typeof v !== 'object') return v
  return JSON.parse(JSON.stringify(v)) as T
}

const SECRET_META: Array<{
  key: TunnelSecretKey
  label: string
  enteredKey: keyof TunnelSecretInputs
  clearedKey?: keyof TunnelSecretInputs
}> = [
  { key: 'secret_key', label: '访问密钥（secret_key）', enteredKey: 'secret_key_entered' },
  {
    key: 'http_password',
    label: 'HTTP 认证密码（http_password）',
    enteredKey: 'http_password_entered',
    clearedKey: 'http_password_cleared',
  },
  {
    key: 'lb_group_key',
    label: '负载均衡组密钥（lb_group_key）',
    enteredKey: 'lb_group_key_entered',
    clearedKey: 'lb_group_key_cleared',
  },
  {
    key: 'plugin_password',
    label: '插件口令（plugin_password）',
    enteredKey: 'plugin_password_entered',
    clearedKey: 'plugin_password_cleared',
  },
]

const HEADER_GROUPS: Array<{ field: TunnelHeaderField; label: string }> = [
  { field: 'request_headers', label: '自定义请求头' },
  { field: 'response_headers', label: '自定义响应头' },
  { field: 'plugin_request_headers', label: '插件请求头' },
]

const PLUGIN_TYPES_WITH_PASSWORD = new Set<TunnelPluginType>([
  'http_proxy',
  'socks5',
  'static_file',
])

const PLUGIN_TYPES_WITH_HEADERS = new Set<TunnelPluginType>([
  'http2https',
  'http2http',
  'https2http',
  'https2https',
])

function hasHeaderStateModifications(hs: HeaderEditorState): boolean {
  return hs.added.length > 0 || Object.values(hs.existing).some((entry) => entry.action !== 'keep')
}

export function computeTunnelThreeWayMerge(
  origInput: TunnelMergeSnapshot,
  latestInput: TunnelMergeSnapshot,
  mineInput: TunnelMergeSnapshot,
): ThreeWayMergeResult {
  const orig = cloneMergeSnapshot(origInput)
  const latest = cloneMergeSnapshot(latestInput)
  const mine = cloneMergeSnapshot(mineInput)
  const caps = getTunnelMergeCapabilities(orig.type)

  const baseMerged = cloneMergeSnapshot(mine)
  baseMerged.secrets_set = [...latest.secrets_set]
  baseMerged.header_names = {
    request_headers: [...latest.header_names.request_headers],
    response_headers: [...latest.header_names.response_headers],
    plugin_request_headers: [...latest.header_names.plugin_request_headers],
  }

  const autoAdopted: AutoMergedField[] = []
  const conflicts: MergeConflictItem[] = []
  const warnings: string[] = []
  let hasUnreadableNotice =
    latest.secrets_set.length > 0 ||
    latest.header_names.request_headers.length > 0 ||
    latest.header_names.response_headers.length > 0 ||
    latest.header_names.plugin_request_headers.length > 0

  mergeField({ key: 'name', label: '隧道名称' }, orig, latest, mine, baseMerged, autoAdopted, conflicts, caps)
  mergeField(
    { key: 'enabled', label: '启用状态', format: (v) => (v ? '启用' : '停用') },
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    caps,
  )
  mergeField(
    {
      key: 'localTarget',
      label: caps.supportsPlugin ? '本地接入方式与目标' : '本地服务地址与端口',
      format: formatLocalTarget,
    },
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    caps,
  )
  mergeField(
    {
      key: 'remote_port',
      label: '远程端口',
      applicable: (c) => c.supportsRemotePort,
    },
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    caps,
  )
  mergeField(
    {
      key: 'custom_domains',
      label: '自定义域名',
      applicable: (c) => c.supportsDomain,
    },
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    caps,
  )
  mergeField(
    {
      key: 'subdomain',
      label: '子域名',
      applicable: (c) => c.supportsDomain,
    },
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    caps,
  )
  mergeField(
    {
      key: 'lb_group',
      label: '负载均衡组',
      applicable: (c) => c.supportsLbGroup,
    },
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    caps,
  )
  mergeField({ key: 'remark', label: '备注' }, orig, latest, mine, baseMerged, autoAdopted, conflicts, caps)
  mergeField(
    {
      key: 'locations',
      label: 'URL 路径前缀',
      applicable: (c) => c.supportsLocations,
    },
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    caps,
  )
  mergeField(
    {
      key: 'host_header_rewrite',
      label: 'Host 重写',
      applicable: (c) => c.supportsHostRewrite,
    },
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    caps,
  )
  mergeField(
    {
      key: 'http_user',
      label: 'HTTP 用户名',
      applicable: (c) => c.supportsHttpAuth,
    },
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    caps,
  )
  mergeField(
    {
      key: 'route_by_http_user',
      label: '按 HTTP 用户路由',
      applicable: (c) => c.supportsHttpAuth,
    },
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    caps,
  )
  mergeField({ key: 'use_encryption', label: '传输加密' }, orig, latest, mine, baseMerged, autoAdopted, conflicts, caps)
  mergeField({ key: 'use_compression', label: '传输压缩' }, orig, latest, mine, baseMerged, autoAdopted, conflicts, caps)
  mergeField({ key: 'bandwidth_limit', label: '带宽限制' }, orig, latest, mine, baseMerged, autoAdopted, conflicts, caps)
  mergeField({ key: 'proxy_protocol_version', label: 'Proxy Protocol' }, orig, latest, mine, baseMerged, autoAdopted, conflicts, caps)

  const mineEditedPluginHeaders = hasHeaderStateModifications(mine.headerStates.plugin_request_headers)
  if (mineEditedPluginHeaders) {
    if (latest.localTarget.mode === 'direct') {
      warnings.push(
        '对方已停用客户端插件；若采用直连本地端口，您对插件请求头的修改将不会保留。',
      )
    } else if (!PLUGIN_TYPES_WITH_HEADERS.has(latest.localTarget.plugin.type)) {
      warnings.push(
        `对方已将插件切换为不支持请求头的「${latest.localTarget.plugin.type}」；若采用该插件，您对插件请求头的修改将不会保留。`,
      )
    } else if (
      orig.localTarget.mode === 'plugin' &&
      latest.localTarget.plugin.type !== orig.localTarget.plugin.type
    ) {
      warnings.push(
        `对方已将插件切换为「${latest.localTarget.plugin.type}」，若采用新插件，请核对您编辑的插件请求头是否仍适用。`,
      )
    }
  }

  for (const s of SECRET_META) {
    const wasSet = orig.secrets_set.includes(s.key)
    const nowSet = latest.secrets_set.includes(s.key)
    const entered = mine.secretInputs[s.enteredKey]
    const cleared = s.clearedKey ? mine.secretInputs[s.clearedKey] : false
    const touched = entered || cleared
    if (wasSet !== nowSet) {
      if (!touched) {
        autoAdopted.push({
          key: `secret:${s.key}`,
          label: s.label,
          from: wasSet ? '已设置' : '未设置',
          to: nowSet ? '已设置（已被修改）' : '已清除（已被修改）',
        })
      } else {
        conflicts.push({
          key: `secret:${s.key}`,
          kind: 'secret',
          secretKey: s.key,
          label: s.label,
          latestDisplay: nowSet ? '已被修改为已设置状态' : '已被修改为已清除状态',
          mineDisplay: cleared ? '保留我的清除操作' : '保留我的新口令输入',
          defaultChoice: 'latest',
        })
      }
    } else if (touched && nowSet) {
      hasUnreadableNotice = true
      if (cleared) {
        warnings.push(
          `您已选择清除「${s.label}」，对方可能也修改过该口令，若确认继续保存，将覆盖并清除该口令。`,
        )
      } else {
        warnings.push(
          `您已输入新的「${s.label}」，对方可能也修改过该口令，若确认继续保存，将以您新输入的值覆盖。`,
        )
      }
    }
  }

  if (
    !canonicalEq(orig.lb_group, latest.lb_group) &&
    (mine.secretInputs.lb_group_key_entered || mine.secretInputs.lb_group_key_cleared)
  ) {
    warnings.push(
      latest.lb_group
        ? `负载均衡组已变更为「${latest.lb_group}」，请注意核对您对组密钥的修改是否仍适用于新分组。`
        : '对方已清空负载均衡组，原组密钥将不再适用。',
    )
  }

  for (const hg of HEADER_GROUPS) {
    const initNames = orig.header_names[hg.field]
    const latestNames = latest.header_names[hg.field]
    const initMap = new Map(initNames.map((n) => [n.toLowerCase(), n]))
    const latestMap = new Map(latestNames.map((n) => [n.toLowerCase(), n]))
    const mergedState = baseMerged.headerStates[hg.field]

    for (const [lower, latestName] of latestMap) {
      if (!initMap.has(lower)) {
        const addedIdx = mergedState.added.findIndex((p) => p.key.trim().toLowerCase() === lower)
        if (addedIdx === -1) {
          mergedState.existing[latestName] = { action: 'keep', value: '', allowEmpty: false }
          autoAdopted.push({
            key: `hdr:${hg.field}:${latestName}`,
            label: `${hg.label}「${latestName}」`,
            from: '未设置',
            to: '对方已新增（已被修改）',
          })
        } else {
          const addedMatch = mergedState.added[addedIdx]!
          mergedState.added.splice(addedIdx, 1)
          conflicts.push({
            key: `hdr:${hg.field}:${latestName}`,
            kind: 'header_added',
            label: `${hg.label}「${latestName}」`,
            latestDisplay: '对方已新增（已被修改，不显示值）',
            mineDisplay: '使用我新增的值',
            defaultChoice: 'latest',
            headerField: hg.field,
            headerName: latestName,
            headerAddedValue: { value: addedMatch.value, allowEmpty: addedMatch.allowEmpty },
          })
        }
        continue
      }

      const initName = initMap.get(lower)!
      const entry = mergedState.existing[initName]
      if (initName !== latestName && entry) {
        delete mergedState.existing[initName]
        mergedState.existing[latestName] = entry
      }
      if (entry?.action === 'override') {
        hasUnreadableNotice = true
        warnings.push(
          `您已修改${hg.label}「${latestName}」，对方也可能修改过该头的值，若确认继续保存，将以您新输入的值覆盖。`,
        )
      } else if (entry?.action === 'delete') {
        hasUnreadableNotice = true
        warnings.push(
          `您已选择删除${hg.label}「${latestName}」，对方也可能修改过该头的值，若确认继续保存仍会删除。`,
        )
      }
    }

    for (const [lower, initName] of initMap) {
      if (latestMap.has(lower)) continue
      const existingEntry = mergedState.existing[initName]
      if (!existingEntry || existingEntry.action !== 'override') {
        const userAlsoDeleted = existingEntry?.action === 'delete'
        delete mergedState.existing[initName]
        if (!userAlsoDeleted) {
          autoAdopted.push({
            key: `hdr:${hg.field}:${initName}`,
            label: `${hg.label}「${initName}」`,
            from: '已设置',
            to: '对方已删除',
          })
        }
      } else {
        const captured = { value: existingEntry.value, allowEmpty: existingEntry.allowEmpty }
        delete mergedState.existing[initName]
        conflicts.push({
          key: `hdr:${hg.field}:${initName}`,
          kind: 'header_deleted',
          label: `${hg.label}「${initName}」`,
          latestDisplay: '对方已删除（已被修改）',
          mineDisplay: '按我的输入重新设置该请求头',
          defaultChoice: 'latest',
          headerField: hg.field,
          headerName: initName,
          headerAddedValue: captured,
        })
      }
    }
  }

  return {
    orig,
    latest,
    mine,
    baseMerged,
    autoAdopted,
    conflicts,
    warnings,
    hasUnreadableNotice,
  }
}

export function applyMergeChoices(
  result: ThreeWayMergeResult,
  choices: Record<string, MergeChoice>,
): AppliedMergeOutput {
  const out = cloneMergeSnapshot(result.baseMerged)
  const notices: string[] = []

  for (const item of result.conflicts) {
    const choice = choices[item.key] ?? item.defaultChoice
    if (item.kind === 'field') {
      item.applyToSnapshot?.(out, choice)
    } else if (item.kind === 'secret' && item.secretKey) {
      if (choice === 'latest') {
        const secretKey = item.secretKey
        if (secretKey === 'secret_key') out.secretInputs.secret_key_entered = false
        if (secretKey === 'http_password') {
          out.secretInputs.http_password_entered = false
          out.secretInputs.http_password_cleared = false
        }
        if (secretKey === 'lb_group_key') {
          out.secretInputs.lb_group_key_entered = false
          out.secretInputs.lb_group_key_cleared = false
        }
        if (secretKey === 'plugin_password') {
          out.secretInputs.plugin_password_entered = false
          out.secretInputs.plugin_password_cleared = false
        }
      }
    } else if (item.kind === 'header_added' && item.headerField && item.headerName) {
      const hs = out.headerStates[item.headerField]
      if (choice === 'latest') {
        hs.existing[item.headerName] = { action: 'keep', value: '', allowEmpty: false }
      } else if (item.headerAddedValue) {
        hs.existing[item.headerName] = {
          action: 'override',
          value: item.headerAddedValue.value,
          allowEmpty: item.headerAddedValue.allowEmpty,
        }
      }
    } else if (item.kind === 'header_deleted' && item.headerField && item.headerName) {
      const hs = out.headerStates[item.headerField]
      delete hs.existing[item.headerName]
      if (choice === 'mine' && item.headerAddedValue) {
        hs.added.push({
          key: item.headerName,
          value: item.headerAddedValue.value,
          allowEmpty: item.headerAddedValue.allowEmpty,
        })
      }
    }
  }

  // 若最终离开了负载均衡组，清除组密钥输入标记并告知用户
  if (
    !out.lb_group &&
    (out.secretInputs.lb_group_key_entered || out.secretInputs.lb_group_key_cleared)
  ) {
    out.secretInputs.lb_group_key_entered = false
    out.secretInputs.lb_group_key_cleared = false
    notices.push('当前已退出负载均衡组，您对组密钥的输入/清除操作未保留。')
  }

  // 插件口令与插件请求头按最终选定的本地目标清理并明确提示
  const pluginPwTouched =
    out.secretInputs.plugin_password_entered || out.secretInputs.plugin_password_cleared
  const pluginHeadersTouched = hasHeaderStateModifications(out.headerStates.plugin_request_headers)

  if (out.localTarget.mode === 'direct') {
    if (pluginPwTouched) {
      out.secretInputs.plugin_password_entered = false
      out.secretInputs.plugin_password_cleared = false
      notices.push('当前为直连本地端口，原插件口令修改未保留。')
    }
    if (pluginHeadersTouched) {
      out.headerStates.plugin_request_headers = { existing: {}, added: [] }
      notices.push('当前为直连本地端口，您对插件请求头的修改未保留。')
    }
  } else {
    const finalPluginType = out.localTarget.plugin.type
    if (pluginPwTouched && !PLUGIN_TYPES_WITH_PASSWORD.has(finalPluginType)) {
      out.secretInputs.plugin_password_entered = false
      out.secretInputs.plugin_password_cleared = false
      notices.push(`当前插件（${finalPluginType}）不支持插件口令，原口令修改未保留。`)
    }
    if (pluginHeadersTouched) {
      if (!PLUGIN_TYPES_WITH_HEADERS.has(finalPluginType)) {
        out.headerStates.plugin_request_headers = { existing: {}, added: [] }
        notices.push(`当前插件（${finalPluginType}）不支持插件请求头，您对插件请求头的修改未保留。`)
      } else if (
        result.orig.localTarget.mode === 'plugin' &&
        result.orig.localTarget.plugin.type !== finalPluginType
      ) {
        notices.push(`插件已切换为「${finalPluginType}」，已保留您编辑的插件请求头，请确认是否适用。`)
      }
    }
  }

  return {
    snapshot: cloneMergeSnapshot(out),
    notices,
  }
}
