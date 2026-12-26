import type { Schemas } from '@/api/client'

export const MAX_IMPORT_BYTES = 1024 * 1024

export type ImportIssueGroupKey =
  | 'must_fix'
  | 'conflict'
  | 'unsupported'
  | 'ignored'
  | 'warning'

export const ISSUE_GROUP_ORDER: readonly ImportIssueGroupKey[] = [
  'must_fix',
  'conflict',
  'unsupported',
  'ignored',
  'warning',
]

export const ISSUE_GROUP_META: Record<
  ImportIssueGroupKey,
  {
    key: ImportIssueGroupKey
    label: string
    tagType: 'error' | 'warning' | 'default' | 'info'
    description: string
  }
> = {
  must_fix: {
    key: 'must_fix',
    label: '必须处理',
    tagType: 'error',
    description: '存在阻断导入的问题，需先修改配置或选择项后才能继续。',
  },
  conflict: {
    key: 'conflict',
    label: '冲突',
    tagType: 'error',
    description: '与面板现有实例、端口、域名或路由规则发生冲突，请修改或取消勾选冲突项。',
  },
  unsupported: {
    key: 'unsupported',
    label: '不支持',
    tagType: 'warning',
    description: '当前版本面板不支持的特性或配置项，导入时无法保留。',
  },
  ignored: {
    key: 'ignored',
    label: '会忽略',
    tagType: 'default',
    description: '面板会自动接管或忽略的字段（如运行日志路径等），不会写入面板配置。',
  },
  warning: {
    key: 'warning',
    label: '提醒',
    tagType: 'info',
    description: '需要注意的兼容提示或操作建议，确认后仍可继续导入。',
  },
}

const INSTANCE_FIELD_LABELS: Record<string, string> = {
  name: '实例名称',
  public_host: '对外访问地址',
  bind_addr: '绑定地址',
  bind_port: '主服务端口',
  vhost_http_port: 'HTTP 端口',
  vhost_https_port: 'HTTPS 端口',
  tcpmux_connect_port: 'TCPMux 端口',
  subdomain_host: '子域名根',
  allow_ports: '允许端口范围',
  transport_protocol: '传输协议',
  auth_token: '认证口令 (auth_token)',
  secret_key: '共享密钥 (secret_key)',
  http_password: 'HTTP 认证口令',
  lb_group_key: '负载均衡组密钥',
  plugin_password: '插件认证口令',
  options: '高级选项',
}

const ISSUE_CODE_DESCRIPTIONS: Record<string, string> = {
  already_connected: '该设备已连接所选 frps 服务端，同一设备不能重复接入同一台 frps（请更换设备或换另一台 frps）',
  name_conflict: '名称与面板现有实例、隧道或同批次其他条目重名，请修改名称',
  port_conflict: '端口与同节点或同 frps 下的其他实例/隧道冲突（TCP/UDP 隧道可留空自动分配，或改用其他端口）',
  port_not_allowed: '远程端口不在目标 frps 允许的端口范围内，请修改端口或取消勾选',
  port_reserved: '该端口为面板系统保留端口，请更换其他端口',
  domain_conflict: '自定义域名或子域名已被其他隧道占用，请修改或取消勾选',
  domain_not_allowed: '不允许使用该域名或目标 frps 未配置对应 subdomain_host',
  tunnels_affected: '目标端口与同节点已有访问端或隧道发生冲突，请修改端口',
  lb_group_mismatch: '同负载均衡组的端口、域名或路由选项与现有组员不一致',
  frps_required: '未选择面板中的目标 frps 服务端',
  ambiguous_frps: '面板存在多台匹配的 frps，请明确选择其中一台',
  node_required: '请选择要运行该实例的目标设备',
  public_host_required: '导入 frps 时必须填写供外部连接的对外访问地址（public_host）',
}

const GENERIC_BACKEND_MESSAGES = new Set([
  '与面板现有配置或本次选择冲突，请调整对应字段',
  '配置与面板要求不符，请检查对应字段',
])

const SENSITIVE_FIELD_KEYS = new Set([
  'auth_token',
  'token',
  'secret_key',
  'sk',
  'http_password',
  'lb_group_key',
  'plugin_password',
  'password',
  'passphrase',
  'credential',
  'private_key',
  'api_key',
  'dashboard_pwd',
  'web_server_password',
])

export interface NormalizedImportIssue {
  id: string
  group: ImportIssueGroupKey
  code: string
  message: string
  field: string
  index: number | null
  line: number | null
}

export type GroupedImportIssues = Record<ImportIssueGroupKey, NormalizedImportIssue[]>

export interface PreviewFieldRow {
  key: string
  label: string
  displayValue: string
  sensitive: boolean
}

export interface ImportItemEdit {
  selected?: boolean
  name?: string
  port?: number | null
}

export interface ImportDraftState {
  step: number
  entry: 'devices' | 'frps'
  rawText: string
  fileName: string
  fileSizeBytes: number
  format: 'auto' | 'toml' | 'yaml' | 'json' | 'ini'
  kind: 'auto' | 'frps' | 'frpc'
  nodeId: string | null
  publicHost: string
  frpsId: string | null
  instanceName: string
  bindPort: number | null
  itemEdits: Record<number, ImportItemEdit>
  acknowledgedRisk: boolean
}

export function getUtf8ByteSize(text: string): number {
  return new TextEncoder().encode(text || '').length
}

/**
 * 校验读取后的配置文本：非空、不超过 1 MiB、且不含 NUL 控制字符（排除二进制误选）。
 */
export function validateImportConfigText(
  text: string,
  fileSizeBytes: number | null = null,
): { ok: boolean; bytes: number; error: string } {
  const bytes =
    fileSizeBytes !== null && fileSizeBytes >= 0 ? fileSizeBytes : getUtf8ByteSize(text)
  if (bytes > MAX_IMPORT_BYTES) {
    return {
      ok: false,
      bytes,
      error: `配置文件大小为 ${(bytes / 1024).toFixed(1)} KiB，超过 1 MiB（1024 KiB）上限`,
    }
  }
  if (!text || text.trim().length === 0) {
    return {
      ok: false,
      bytes,
      error: '请粘贴配置内容或选择一个有效的文本配置文件',
    }
  }
  if (text.includes('\u0000')) {
    return {
      ok: false,
      bytes,
      error: '检测到二进制字符，请选择纯文本格式的 frp 配置文件',
    }
  }
  return { ok: true, bytes, error: '' }
}

export function isSensitiveFieldKey(key: string): boolean {
  if (!key) return false
  const normalized = String(key)
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9_]/g, '_')
  if (SENSITIVE_FIELD_KEYS.has(normalized)) return true
  return (
    normalized.endsWith('_token') ||
    normalized.endsWith('_secret') ||
    normalized.endsWith('_password') ||
    normalized.endsWith('_key')
  )
}

export function formatFieldLabel(key: string): string {
  return INSTANCE_FIELD_LABELS[key] || key
}

export function formatNonSecretValue(value: unknown): string {
  if (value === null || value === undefined || value === '') return '—'
  if (typeof value === 'boolean') return value ? '是' : '否'
  if (Array.isArray(value)) {
    if (value.length === 0) return '—'
    return value
      .map((item) => {
        if (item && typeof item === 'object' && 'start' in item && 'end' in item) {
          const range = item as { start: unknown; end: unknown }
          return `${String(range.start)}-${String(range.end)}`
        }
        return typeof item === 'object' ? JSON.stringify(item) : String(item)
      })
      .join(', ')
  }
  if (typeof value === 'object') {
    return JSON.stringify(value)
  }
  return String(value)
}

export function formatPreviewFieldValue(
  field:
    | {
        key?: string
        name?: string
        value?: unknown
        sensitive?: boolean
        has_value?: boolean
      }
    | null
    | undefined,
): string {
  if (!field) return '—'
  const sensitive = Boolean(field.sensitive) || isSensitiveFieldKey(field.key || field.name || '')
  if (sensitive) {
    const hasVal =
      field.has_value === true ||
      (field.value !== null && field.value !== undefined && String(field.value).length > 0)
    return hasVal ? '已填写' : '未填写'
  }
  return formatNonSecretValue(field.value)
}

/**
 * 将 OpenAPI ConfigImportPreview.instance.fields 与 secrets_set 合成为可展示字段摘要，
 * 敏感字段永远只展示“已填写”。
 */
export function buildPreviewFieldRows(
  fieldsObj: Record<string, unknown> | undefined | null,
  secretsSet: readonly string[] | undefined | null,
): PreviewFieldRow[] {
  const rows: PreviewFieldRow[] = []
  const seen = new Set<string>()

  if (fieldsObj && typeof fieldsObj === 'object') {
    for (const [key, value] of Object.entries(fieldsObj)) {
      seen.add(key)
      rows.push({
        key,
        label: formatFieldLabel(key),
        displayValue: formatPreviewFieldValue({ key, value }),
        sensitive: isSensitiveFieldKey(key),
      })
    }
  }

  if (Array.isArray(secretsSet)) {
    for (const secretKey of secretsSet) {
      if (!secretKey || seen.has(secretKey)) continue
      seen.add(secretKey)
      rows.push({
        key: secretKey,
        label: formatFieldLabel(secretKey),
        displayValue: '已填写',
        sensitive: true,
      })
    }
  }

  return rows
}

/**
 * 归一化 ConfigImportIssue.severity 到页面 5 组。
 */
export function normalizeIssueGroup(rawSeverity?: string): ImportIssueGroupKey {
  const sev = String(rawSeverity || '')
    .trim()
    .toLowerCase()

  if (sev === 'conflict') return 'conflict'
  if (sev === 'unsupported') return 'unsupported'
  if (sev === 'ignored') return 'ignored'
  if (sev === 'error' || sev === 'must_fix' || sev === 'blocking') return 'must_fix'
  return 'warning'
}

/**
 * 按错误代码将通用冲突/校验提示补充为具体的中文说明，避免诸如 already_connected 等原因不明确。
 */
export function formatImportIssueMessage(
  issue: Pick<Schemas['ConfigImportIssue'], 'code' | 'message'>,
): string {
  const code = String(issue.code || '').trim()
  const rawMessage = String(issue.message || '').trim()
  const specific = code ? ISSUE_CODE_DESCRIPTIONS[code] : ''
  if (specific && (!rawMessage || GENERIC_BACKEND_MESSAGES.has(rawMessage))) {
    return `${specific}（${code}）`
  }
  if (rawMessage) {
    return code && GENERIC_BACKEND_MESSAGES.has(rawMessage)
      ? `${rawMessage}（${code}）`
      : rawMessage
  }
  return specific ? `${specific}（${code}）` : '配置项需要注意'
}

/**
 * 将后端 ConfigImportIssue[] 按“必须处理、冲突、不支持、会忽略、提醒”分组，保留 line 与 index。
 */
export function groupImportIssues(
  issues: readonly Schemas['ConfigImportIssue'][] | null | undefined,
): GroupedImportIssues {
  const groups: GroupedImportIssues = {
    must_fix: [],
    conflict: [],
    unsupported: [],
    ignored: [],
    warning: [],
  }
  if (!Array.isArray(issues)) return groups

  for (let i = 0; i < issues.length; i += 1) {
    const item = issues[i]
    if (!item) continue
    const groupKey = normalizeIssueGroup(item.severity)
    const line =
      typeof item.line === 'number' && Number.isFinite(item.line) && item.line > 0
        ? Math.floor(item.line)
        : null
    const index =
      typeof item.index === 'number' && Number.isFinite(item.index) && item.index >= 0
        ? Math.floor(item.index)
        : null

    groups[groupKey].push({
      id: `issue_${i}_${groupKey}`,
      group: groupKey,
      code: item.code || '',
      message: formatImportIssueMessage(item),
      field: item.field || '',
      index,
      line,
    })
  }
  return groups
}

export function countBlockingIssues(grouped: GroupedImportIssues | null | undefined): number {
  if (!grouped) return 0
  return (grouped.must_fix?.length || 0) + (grouped.conflict?.length || 0)
}

export function supportsAutoRemotePort(entry: {
  kind?: string
  fields?: Record<string, unknown>
}): boolean {
  if (entry.kind !== 'proxy') return false
  const t = String(entry.fields?.type || '').toLowerCase()
  return t === 'tcp' || t === 'udp'
}

/**
 * 校验用户已勾选条目的本地名称与必填端口编辑，防止清空后静默提交原值。
 */
export function validateSelectedEntryEdits(
  draft: ImportDraftState,
  previewData: Schemas['ConfigImportPreview'] | null | undefined,
): Record<number, { nameError: string; portError: string }> {
  const errors: Record<number, { nameError: string; portError: string }> = {}
  if (!previewData || !Array.isArray(previewData.tunnels)) return errors

  for (const entry of previewData.tunnels) {
    if (!entry.importable) continue
    const edit = draft.itemEdits?.[entry.index]
    const selected = edit?.selected ?? true
    if (!selected) continue

    const rawName =
      edit?.name !== undefined ? edit.name : String(entry.fields?.name ?? '')
    const nameError = rawName.trim().length === 0 ? '名称不能为空，请填写或取消勾选' : ''

    let portError = ''
    if (entry.kind === 'visitor') {
      const portVal =
        edit?.port !== undefined
          ? edit.port
          : typeof entry.fields?.bind_port === 'number'
            ? entry.fields.bind_port
            : null
      if (portVal === null || !Number.isFinite(portVal) || portVal < 1 || portVal > 65535) {
        portError = '本地绑定端口须为 1–65535'
      }
    }

    if (nameError || portError) {
      errors[entry.index] = { nameError, portError }
    }
  }
  return errors
}

/**
 * 根据预览结果和用户本地编辑，生成 ConfigImportRequest payload：
 * - 未勾选导入（或 importable=false）的条目不放进 tunnels，不参与冲突判断
 * - TCP/UDP 清空端口时显式传递 remote_port: 0 请求后端自动分配（避免静默保存原值）
 * - 尚无预览数据时省略 tunnels（交由后端默认选中全部可导入条目）
 */
export function buildConfigImportRequest(
  draft: ImportDraftState,
  previewData: Schemas['ConfigImportPreview'] | null | undefined,
  options: { requireTunnelsArray?: boolean } = {},
): Schemas['ConfigImportRequest'] {
  const effectiveKind =
    draft.kind !== 'auto'
      ? draft.kind
      : previewData?.kind || (draft.entry === 'frps' ? 'frps' : 'frpc')

  const req: Schemas['ConfigImportRequest'] = {
    content: draft.rawText,
    format: draft.format || 'auto',
    kind: draft.kind || 'auto',
  }

  if (draft.nodeId) {
    req.node_id = draft.nodeId
  }
  if (draft.instanceName && draft.instanceName.trim()) {
    req.name = draft.instanceName.trim()
  }

  if (effectiveKind === 'frps') {
    if (draft.publicHost && draft.publicHost.trim()) {
      req.public_host = draft.publicHost.trim()
    }
    if (typeof draft.bindPort === 'number' && Number.isFinite(draft.bindPort)) {
      req.bind_port = draft.bindPort
    }
  } else {
    if (draft.frpsId) {
      req.frps_id = draft.frpsId
    }
    if (previewData && Array.isArray(previewData.tunnels)) {
      const selectedList: NonNullable<Schemas['ConfigImportRequest']['tunnels']> = []
      for (const entry of previewData.tunnels) {
        if (!entry.importable) continue
        const edit = draft.itemEdits?.[entry.index]
        const selected = edit?.selected ?? true
        if (!selected) continue

        const itemPayload: NonNullable<Schemas['ConfigImportRequest']['tunnels']>[number] = {
          index: entry.index,
        }
        const editedName = String(
          edit?.name !== undefined ? edit.name : (entry.fields?.name ?? ''),
        ).trim()
        if (editedName) {
          itemPayload.name = editedName
        }

        if (supportsAutoRemotePort(entry)) {
          if (edit?.port !== undefined) {
            itemPayload.remote_port =
              edit.port === null || !Number.isFinite(edit.port) ? 0 : edit.port
          } else if (typeof entry.fields?.remote_port === 'number') {
            itemPayload.remote_port = entry.fields.remote_port
          }
        } else if (entry.kind === 'visitor') {
          const portVal =
            edit?.port !== undefined
              ? edit.port
              : typeof entry.fields?.bind_port === 'number'
                ? entry.fields.bind_port
                : null
          if (portVal !== null && Number.isFinite(portVal)) {
            itemPayload.bind_port = portVal
          }
        }
        selectedList.push(itemPayload)
      }
      req.tunnels = selectedList
    } else if (options.requireTunnelsArray && effectiveKind === 'frpc') {
      req.tunnels = []
    }
  }

  return req
}

/**
 * 合并快速连续变更的预览请求，并通过递增序号 + AbortController 保证旧响应永不覆盖新结果。
 */
export function createPreviewCoordinator<TParams, TResult>(options: {
  delayMs?: number
  execute: (params: TParams, signal: AbortSignal, seq: number) => Promise<TResult>
  onStart?: (seq: number, params: TParams) => void
  onSuccess?: (result: TResult, seq: number, params: TParams) => void
  onError?: (err: unknown, seq: number, params: TParams) => void
  onSettled?: (seq: number, params: TParams) => void
}): {
  schedule: (params: TParams, opts?: { immediate?: boolean }) => Promise<TResult | null>
  reset: () => void
  getLatestSeq: () => number
} {
  const delayMs = options.delayMs ?? 250
  let latestSeq = 0
  let pendingTimer: ReturnType<typeof setTimeout> | null = null
  let pendingResolve: ((value: TResult | PromiseLike<TResult | null> | null) => void) | null = null
  let activeAbort: AbortController | null = null

  function clearTimer() {
    if (pendingTimer !== null) {
      clearTimeout(pendingTimer)
      pendingTimer = null
    }
    if (pendingResolve !== null) {
      const resolvePending = pendingResolve
      pendingResolve = null
      resolvePending(null)
    }
  }

  function abortInFlight() {
    if (activeAbort) {
      activeAbort.abort()
      activeAbort = null
    }
  }

  async function runRequest(params: TParams, seq: number): Promise<TResult | null> {
    abortInFlight()
    const controller = new AbortController()
    activeAbort = controller
    options.onStart?.(seq, params)
    try {
      const result = await options.execute(params, controller.signal, seq)
      if (seq !== latestSeq || controller.signal.aborted) {
        return null
      }
      options.onSuccess?.(result, seq, params)
      return result
    } catch (err) {
      if (seq !== latestSeq || controller.signal.aborted) {
        return null
      }
      if (err && typeof err === 'object' && (err as { name?: string }).name === 'AbortError') {
        return null
      }
      options.onError?.(err, seq, params)
      return null
    } finally {
      if (activeAbort === controller) {
        activeAbort = null
      }
      if (seq === latestSeq) {
        options.onSettled?.(seq, params)
      }
    }
  }

  function schedule(params: TParams, opts: { immediate?: boolean } = {}): Promise<TResult | null> {
    clearTimer()
    abortInFlight()
    latestSeq += 1
    const seq = latestSeq
    if (opts.immediate || delayMs <= 0) {
      return runRequest(params, seq)
    }
    return new Promise((resolve) => {
      pendingResolve = resolve
      pendingTimer = setTimeout(() => {
        pendingTimer = null
        const resolvePending = pendingResolve
        pendingResolve = null
        if (seq !== latestSeq) {
          resolvePending?.(null)
          return
        }
        resolvePending?.(runRequest(params, seq))
      }, delayMs)
    })
  }

  function reset() {
    latestSeq += 1
    clearTimer()
    abortInFlight()
  }

  return {
    schedule,
    reset,
    getLatestSeq: () => latestSeq,
  }
}

/**
 * 区分提交确认失败原因：
 * - rejected: ZFrp 返回了明确的业务拒绝/冲突/校验错误（含 issues / fields，保留全部输入并逐条展示）
 * - uncertain: 网络中断、超时或代理 502/503/504/408 非结构化响应（不自动重试，先到列表核对）
 */
export function classifyImportConfirmError(err: unknown): {
  kind: 'rejected' | 'uncertain'
  message: string
  issues: Schemas['ConfigImportIssue'][]
  fields: Array<{ field: string; message: string }>
} {
  if (!err || typeof err !== 'object') {
    return {
      kind: 'uncertain',
      message: '未收到可确认的响应，无法确定导入是否已创建实例，请先到列表核对。',
      issues: [],
      fields: [],
    }
  }
  const obj = err as {
    status?: unknown
    code?: unknown
    message?: unknown
    issues?: unknown
    fields?: unknown
  }
  const status = typeof obj.status === 'number' ? obj.status : 0
  const code = typeof obj.code === 'string' ? obj.code : ''
  const message = typeof obj.message === 'string' ? obj.message : ''
  const issues = Array.isArray(obj.issues) ? (obj.issues as Schemas['ConfigImportIssue'][]) : []
  const fields = Array.isArray(obj.fields)
    ? (obj.fields as Array<{ field: string; message: string }>)
    : []

  if (status === 0 || status === 408 || status === 502 || status === 503 || status === 504) {
    if (status === 503 && code && code !== 'invalid_response') {
      return {
        kind: 'rejected',
        message: message || '导入服务暂不可用，本次未创建实例。',
        issues,
        fields,
      }
    }
    return {
      kind: 'uncertain',
      message:
        message ||
        '请求未收到可验证的完成响应（可能因网络中断、超时或反向代理拦截），请勿直接重试，先前往列表核对是否已创建。',
      issues: [],
      fields: [],
    }
  }

  if (code === 'invalid_response') {
    return {
      kind: 'uncertain',
      message: '收到非 ZFrp 格式的响应（可能为反向代理返回），无法确认导入是否执行，请先前往列表核对。',
      issues: [],
      fields: [],
    }
  }

  return {
    kind: 'rejected',
    message: message || `导入失败（HTTP ${status}）`,
    issues,
    fields,
  }
}

export function createEmptyImportDraft(defaultEntry: 'devices' | 'frps' = 'devices'): ImportDraftState {
  return {
    step: 1,
    entry: defaultEntry,
    rawText: '',
    fileName: '',
    fileSizeBytes: 0,
    format: 'auto',
    kind: 'auto',
    nodeId: null,
    publicHost: '',
    frpsId: null,
    instanceName: '',
    bindPort: null,
    itemEdits: {},
    acknowledgedRisk: false,
  }
}

/**
 * 仅当存在未提交内容（原始配置、文件名或已有修改）且尚未导入完成时，关闭前要求二次确认。
 */
export function hasUncommittedImportState(draft: ImportDraftState | null | undefined): boolean {
  if (!draft || draft.step >= 5) return false
  if (String(draft.rawText || '').trim().length > 0) return true
  if (String(draft.fileName || '').trim().length > 0) return true
  if (String(draft.publicHost || '').trim().length > 0) return true
  if (String(draft.instanceName || '').trim().length > 0) return true
  if (draft.bindPort !== null && draft.bindPort !== undefined) return true
  if (draft.itemEdits && Object.keys(draft.itemEdits).length > 0) return true
  return false
}
