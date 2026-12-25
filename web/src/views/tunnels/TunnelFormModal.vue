<script setup lang="ts">
import { CheckCircle2, ShieldCheck } from 'lucide-vue-next'
import {
  NAlert,
  NButton,
  NCheckbox,
  NCollapse,
  NCollapseItem,
  NDynamicTags,
  NForm,
  NFormItem,
  NIcon,
  NInput,
  NInputNumber,
  NModal,
  NSelect,
  NSpace,
  NSwitch,
  type SelectOption,
} from 'naive-ui'
import { computed, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { api, getFieldErrors, isNotImplemented, unwrap, type Schemas } from '@/api/client'
import { ErrorAlert } from '@/components'
import HeaderSecretsEditor from './HeaderSecretsEditor.vue'
import {
  buildHeaderValues,
  createHeaderEditorState,
  getTunnelTypeMeta,
  PLUGIN_ALLOWED_FIELDS,
  PLUGIN_REQUIRED_FIELDS,
  PLUGIN_TYPES,
  TUNNEL_TYPES,
  validateHeaderEditorState,
  type HeaderEditorState,
  type HeaderValues,
  type PluginFieldKey,
  type Tunnel,
  type TunnelPluginType,
  type TunnelType,
} from './tunnelMeta'

type Frpc = Schemas['Frpc']
type TunnelCheckResult = Schemas['TunnelCheckResult']
type TunnelOptions = Schemas['TunnelOptions']
type TunnelSecrets = Schemas['TunnelSecrets']

const props = defineProps<{
  show: boolean
  editing: Tunnel | null
  frpcList?: Frpc[]
  defaultFrpcId?: string
}>()

const emit = defineEmits<{
  'update:show': [value: boolean]
  saved: [tunnel: Tunnel, created: boolean]
}>()

const router = useRouter()

const saving = ref(false)
const checking = ref(false)
const submitError = ref<unknown>(null)
const checkError = ref<unknown>(null)
const checkResult = ref<TunnelCheckResult | null>(null)

const allFrpcList = ref<Frpc[]>([])
const frpcLoaded = ref(false)
const frpcLoading = ref(false)
const frpcError = ref<unknown>(null)
let frpcSeq = 0
let checkEpoch = 0

const busy = computed(() => saving.value || checking.value)
const fieldErrors = computed(() => getFieldErrors(submitError.value))

const form = reactive({
  frpc_id: '',
  type: 'tcp' as TunnelType,
  name: '',
  enabled: true,
  local_ip: '127.0.0.1',
  local_port: null as number | null,
  remote_port: null as number | null,
  custom_domains: [] as string[],
  subdomain: '',
  lb_group: '',
  remark: '',
  // 敏感字段 + 清除标记
  secret_key: '',
  http_password: '',
  clear_http_password: false,
  lb_group_key: '',
  clear_lb_group_key: false,
  plugin_password: '',
  clear_plugin_password: false,
  // 特定类型 options
  locations: [] as string[],
  http_user: '',
  host_header_rewrite: '',
  route_by_http_user: '',
  // 高级 options
  use_encryption: false,
  use_compression: false,
  bandwidth_limit: '',
  bandwidth_limit_mode: 'client' as 'client' | 'server',
  proxy_protocol_version: '' as '' | 'v1' | 'v2',
  health_check_type: '' as '' | 'tcp' | 'http',
  health_check_timeout: null as number | null,
  health_check_max_failed: null as number | null,
  health_check_interval: null as number | null,
  health_check_path: '',
  // 客户端插件
  use_plugin: false,
  plugin_type: 'http_proxy' as TunnelPluginType,
  plugin_local_addr: '',
  plugin_local_path: '',
  plugin_strip_prefix: '',
  plugin_unix_path: '',
  plugin_username: '',
  plugin_host_header_rewrite: '',
  plugin_enable_http2: 'default' as 'default' | 'true' | 'false',
  plugin_crt_path: '',
  plugin_key_path: '',
})

const requestHeadersState = ref<HeaderEditorState>(createHeaderEditorState([]))
const responseHeadersState = ref<HeaderEditorState>(createHeaderEditorState([]))
const pluginHeadersState = ref<HeaderEditorState>(createHeaderEditorState([]))

const isEdit = computed(() => props.editing !== null)
const typeMeta = computed(() => getTunnelTypeMeta(form.type))

const effectiveFrpcList = computed(() =>
  frpcLoaded.value
    ? allFrpcList.value
    : allFrpcList.value.length > 0
      ? allFrpcList.value
      : (props.frpcList ?? []),
)

const frpcOptions = computed<SelectOption[]>(() =>
  effectiveFrpcList.value.map((c) => ({
    label: `${c.name}（设备：${c.instance.node_name} · frps：${c.frps_name}）`,
    value: c.id,
  })),
)

const typeOptions = computed<SelectOption[]>(() =>
  TUNNEL_TYPES.map((t) => ({
    label: `${t.label} — ${t.description}`,
    value: t.value,
  })),
)

const pluginTypeOptions = computed<SelectOption[]>(() =>
  PLUGIN_TYPES.map((p) => ({ label: p.label, value: p.value })),
)

const proxyProtocolOptions: SelectOption[] = [
  { label: '不启用', value: '' },
  { label: 'v1', value: 'v1' },
  { label: 'v2', value: 'v2' },
]

const bandwidthModeOptions: SelectOption[] = [
  { label: '客户端限速（client）', value: 'client' },
  { label: '服务端限速（server）', value: 'server' },
]

const healthCheckOptions: SelectOption[] = [
  { label: '不启用', value: '' },
  { label: 'TCP 端口探测', value: 'tcp' },
  { label: 'HTTP 状态探测', value: 'http' },
]

const http2TriStateOptions: SelectOption[] = [
  { label: '默认（由 frp 决定）', value: 'default' },
  { label: '开启（true）', value: 'true' },
  { label: '关闭（false）', value: 'false' },
]

function isPluginFieldAllowed(field: PluginFieldKey): boolean {
  return PLUGIN_ALLOWED_FIELDS[form.plugin_type].includes(field)
}

function isPluginFieldRequired(field: PluginFieldKey): boolean {
  return PLUGIN_REQUIRED_FIELDS[form.plugin_type]?.includes(field) ?? false
}

function hasSecretSet(
  name: 'secret_key' | 'http_password' | 'lb_group_key' | 'plugin_password',
): boolean {
  return props.editing?.secrets_set?.includes(name) ?? false
}

const willAutoClearItems = computed<string[]>(() => {
  if (!props.editing) return []
  const items: string[] = []
  const pluginPwWasSet = hasSecretSet('plugin_password')
  const pluginHeadersWereSet = props.editing.header_names?.plugin_request_headers ?? []
  const lbKeyWasSet = hasSecretSet('lb_group_key')

  if (pluginPwWasSet && (!form.use_plugin || !isPluginFieldAllowed('plugin_password'))) {
    items.push('插件口令（plugin_password）')
  }
  if (
    pluginHeadersWereSet.length > 0 &&
    (!form.use_plugin || !isPluginFieldAllowed('plugin_request_headers'))
  ) {
    items.push(`插件请求头（${pluginHeadersWereSet.join(', ')}）`)
  }
  if (lbKeyWasSet && (!typeMeta.value.supportsLbGroup || !form.lb_group.trim())) {
    items.push('负载均衡组密钥（lb_group_key）')
  }
  return items
})

async function loadFrpcList() {
  const seq = ++frpcSeq
  frpcLoading.value = true
  frpcError.value = null
  try {
    const res = await unwrap(api.GET('/frpc'))
    if (seq !== frpcSeq) return
    allFrpcList.value = res.items
    frpcLoaded.value = true
    if (!isEdit.value) {
      const ids = new Set(res.items.map((c) => c.id))
      if (!form.frpc_id || !ids.has(form.frpc_id)) {
        if (props.defaultFrpcId && ids.has(props.defaultFrpcId)) {
          form.frpc_id = props.defaultFrpcId
        } else {
          form.frpc_id = res.items[0]?.id ?? ''
        }
      }
    }
  } catch (err) {
    if (seq !== frpcSeq) return
    frpcError.value = err
  } finally {
    if (seq === frpcSeq) frpcLoading.value = false
  }
}

function resetForm() {
  checkEpoch += 1
  submitError.value = null
  checkError.value = null
  checkResult.value = null

  if (props.editing) {
    const e = props.editing
    form.frpc_id = e.frpc_id
    form.type = e.type
    form.name = e.name ?? ''
    form.enabled = e.enabled
    form.local_ip = e.local_ip || '127.0.0.1'
    form.local_port = e.local_port ?? null
    form.remote_port = e.remote_port ?? null
    form.custom_domains = [...(e.custom_domains ?? [])]
    form.subdomain = e.subdomain ?? ''
    form.lb_group = e.lb_group ?? ''
    form.remark = e.remark ?? ''

    form.secret_key = ''
    form.http_password = ''
    form.clear_http_password = false
    form.lb_group_key = ''
    form.clear_lb_group_key = false
    form.plugin_password = ''
    form.clear_plugin_password = false

    const opts = e.options ?? {}
    form.locations = [...(opts.locations ?? [])]
    form.http_user = opts.http_user ?? ''
    form.host_header_rewrite = opts.host_header_rewrite ?? ''
    form.route_by_http_user = opts.route_by_http_user ?? ''

    form.use_encryption = opts.use_encryption ?? false
    form.use_compression = opts.use_compression ?? false
    form.bandwidth_limit = opts.bandwidth_limit ?? ''
    form.bandwidth_limit_mode = opts.bandwidth_limit_mode ?? 'client'
    form.proxy_protocol_version = opts.proxy_protocol_version ?? ''

    form.health_check_type = opts.health_check?.type ?? ''
    form.health_check_timeout = opts.health_check?.timeout_seconds ?? null
    form.health_check_max_failed = opts.health_check?.max_failed ?? null
    form.health_check_interval = opts.health_check?.interval_seconds ?? null
    form.health_check_path = opts.health_check?.path ?? ''

    requestHeadersState.value = createHeaderEditorState(e.header_names?.request_headers ?? [])
    responseHeadersState.value = createHeaderEditorState(e.header_names?.response_headers ?? [])
    pluginHeadersState.value = createHeaderEditorState(
      e.header_names?.plugin_request_headers ?? [],
    )

    if (opts.plugin) {
      form.use_plugin = true
      form.plugin_type = opts.plugin.type
      form.plugin_local_addr = opts.plugin.local_addr ?? ''
      form.plugin_local_path = opts.plugin.local_path ?? ''
      form.plugin_strip_prefix = opts.plugin.strip_prefix ?? ''
      form.plugin_unix_path = opts.plugin.unix_path ?? ''
      form.plugin_username = opts.plugin.username ?? ''
      form.plugin_host_header_rewrite = opts.plugin.host_header_rewrite ?? ''
      form.plugin_enable_http2 =
        opts.plugin.enable_http2 === true
          ? 'true'
          : opts.plugin.enable_http2 === false
            ? 'false'
            : 'default'
      form.plugin_crt_path = opts.plugin.crt_path ?? ''
      form.plugin_key_path = opts.plugin.key_path ?? ''
    } else {
      form.use_plugin = false
      form.plugin_type = 'http_proxy'
      form.plugin_local_addr = ''
      form.plugin_local_path = ''
      form.plugin_strip_prefix = ''
      form.plugin_unix_path = ''
      form.plugin_username = ''
      form.plugin_host_header_rewrite = ''
      form.plugin_enable_http2 = 'default'
      form.plugin_crt_path = ''
      form.plugin_key_path = ''
    }
  } else {
    form.frpc_id = props.defaultFrpcId || ''
    form.type = 'tcp'
    form.name = ''
    form.enabled = true
    form.local_ip = '127.0.0.1'
    form.local_port = null
    form.remote_port = null
    form.custom_domains = []
    form.subdomain = ''
    form.lb_group = ''
    form.remark = ''

    form.secret_key = ''
    form.http_password = ''
    form.clear_http_password = false
    form.lb_group_key = ''
    form.clear_lb_group_key = false
    form.plugin_password = ''
    form.clear_plugin_password = false

    form.locations = []
    form.http_user = ''
    form.host_header_rewrite = ''
    form.route_by_http_user = ''

    form.use_encryption = false
    form.use_compression = false
    form.bandwidth_limit = ''
    form.bandwidth_limit_mode = 'client'
    form.proxy_protocol_version = ''
    form.health_check_type = ''
    form.health_check_timeout = null
    form.health_check_max_failed = null
    form.health_check_interval = null
    form.health_check_path = ''

    requestHeadersState.value = createHeaderEditorState([])
    responseHeadersState.value = createHeaderEditorState([])
    pluginHeadersState.value = createHeaderEditorState([])

    form.use_plugin = false
    form.plugin_type = 'http_proxy'
    form.plugin_local_addr = ''
    form.plugin_local_path = ''
    form.plugin_strip_prefix = ''
    form.plugin_unix_path = ''
    form.plugin_username = ''
    form.plugin_host_header_rewrite = ''
    form.plugin_enable_http2 = 'default'
    form.plugin_crt_path = ''
    form.plugin_key_path = ''
  }
}

watch(
  () => props.show,
  (open) => {
    if (open) {
      resetForm()
      if (!isEdit.value) {
        void loadFrpcList()
      }
    } else {
      checkEpoch += 1
      form.secret_key = ''
      form.http_password = ''
      form.lb_group_key = ''
      form.plugin_password = ''
    }
  },
  { immediate: true },
)

// 字段变化时作废进行中或已完成的冲突检查结果
watch(
  () => [
    form.frpc_id,
    form.type,
    form.name,
    form.remote_port,
    form.custom_domains.join(','),
    form.subdomain,
    form.lb_group,
    form.locations.join(','),
    form.route_by_http_user,
  ],
  () => {
    checkEpoch += 1
    checkResult.value = null
  },
)

function buildOptions(): TunnelOptions {
  const opts: TunnelOptions = {}
  if (form.use_encryption) opts.use_encryption = true
  if (form.use_compression) opts.use_compression = true
  if (form.bandwidth_limit.trim()) {
    opts.bandwidth_limit = form.bandwidth_limit.trim()
    opts.bandwidth_limit_mode = form.bandwidth_limit_mode
  }
  if (form.proxy_protocol_version) {
    opts.proxy_protocol_version = form.proxy_protocol_version
  }
  if (form.health_check_type) {
    const hc: NonNullable<TunnelOptions['health_check']> = {
      type: form.health_check_type,
    }
    if (form.health_check_timeout !== null) hc.timeout_seconds = form.health_check_timeout
    if (form.health_check_max_failed !== null) hc.max_failed = form.health_check_max_failed
    if (form.health_check_interval !== null) hc.interval_seconds = form.health_check_interval
    if (form.health_check_type === 'http' && form.health_check_path.trim()) {
      hc.path = form.health_check_path.trim()
    }
    opts.health_check = hc
  }
  if (typeMeta.value.supportsLocations && form.locations.length > 0) {
    opts.locations = form.locations.map((s) => s.trim()).filter(Boolean)
  }
  if (typeMeta.value.supportsHttpAuth) {
    if (form.http_user.trim()) opts.http_user = form.http_user.trim()
    if (form.route_by_http_user.trim()) opts.route_by_http_user = form.route_by_http_user.trim()
  }
  if (typeMeta.value.supportsHostRewrite) {
    if (form.host_header_rewrite.trim()) {
      opts.host_header_rewrite = form.host_header_rewrite.trim()
    }
  }
  if (form.use_plugin) {
    const plugin: NonNullable<TunnelOptions['plugin']> = {
      type: form.plugin_type,
    }
    if (isPluginFieldAllowed('local_addr') && form.plugin_local_addr.trim()) {
      plugin.local_addr = form.plugin_local_addr.trim()
    }
    if (isPluginFieldAllowed('local_path') && form.plugin_local_path.trim()) {
      plugin.local_path = form.plugin_local_path.trim()
    }
    if (isPluginFieldAllowed('strip_prefix') && form.plugin_strip_prefix.trim()) {
      plugin.strip_prefix = form.plugin_strip_prefix.trim()
    }
    if (isPluginFieldAllowed('unix_path') && form.plugin_unix_path.trim()) {
      plugin.unix_path = form.plugin_unix_path.trim()
    }
    if (isPluginFieldAllowed('username') && form.plugin_username.trim()) {
      plugin.username = form.plugin_username.trim()
    }
    if (isPluginFieldAllowed('host_header_rewrite') && form.plugin_host_header_rewrite.trim()) {
      plugin.host_header_rewrite = form.plugin_host_header_rewrite.trim()
    }
    if (isPluginFieldAllowed('enable_http2')) {
      if (form.plugin_enable_http2 === 'true') plugin.enable_http2 = true
      else if (form.plugin_enable_http2 === 'false') plugin.enable_http2 = false
    }
    if (isPluginFieldAllowed('crt_path') && form.plugin_crt_path.trim()) {
      plugin.crt_path = form.plugin_crt_path.trim()
    }
    if (isPluginFieldAllowed('key_path') && form.plugin_key_path.trim()) {
      plugin.key_path = form.plugin_key_path.trim()
    }
    opts.plugin = plugin
  }
  return opts
}

function buildSecrets(): TunnelSecrets | undefined {
  const secrets: TunnelSecrets = {}
  if (typeMeta.value.isPrivate) {
    if (form.secret_key.trim()) secrets.secret_key = form.secret_key.trim()
  }
  if (typeMeta.value.supportsHttpAuth) {
    if (form.clear_http_password) secrets.http_password = ''
    else if (form.http_password.trim()) secrets.http_password = form.http_password.trim()
  }
  if (typeMeta.value.supportsLbGroup && form.lb_group.trim()) {
    if (form.clear_lb_group_key) secrets.lb_group_key = ''
    else if (form.lb_group_key.trim()) secrets.lb_group_key = form.lb_group_key.trim()
  } else if (isEdit.value && hasSecretSet('lb_group_key')) {
    // 切换成不支持负载均衡组或清空组名时，主动清除已设组密钥
    secrets.lb_group_key = ''
  }

  if (typeMeta.value.supportsHostRewrite) {
    const reqHeaders = buildHeaderValues(requestHeadersState.value)
    const respHeaders = buildHeaderValues(responseHeadersState.value)
    if (reqHeaders) secrets.request_headers = reqHeaders
    if (respHeaders) secrets.response_headers = respHeaders
  }

  if (form.use_plugin) {
    if (isPluginFieldAllowed('plugin_password')) {
      if (form.clear_plugin_password) secrets.plugin_password = ''
      else if (form.plugin_password.trim()) secrets.plugin_password = form.plugin_password.trim()
    } else if (isEdit.value && hasSecretSet('plugin_password')) {
      secrets.plugin_password = ''
    }

    if (isPluginFieldAllowed('plugin_request_headers')) {
      const pHeaders = buildHeaderValues(pluginHeadersState.value)
      if (pHeaders) secrets.plugin_request_headers = pHeaders
    } else if (isEdit.value && (props.editing?.header_names?.plugin_request_headers?.length ?? 0) > 0) {
      const deletes: HeaderValues = {}
      for (const name of props.editing?.header_names?.plugin_request_headers ?? []) {
        deletes[name] = null
      }
      secrets.plugin_request_headers = deletes
    }
  } else if (isEdit.value) {
    if (hasSecretSet('plugin_password')) secrets.plugin_password = ''
    if ((props.editing?.header_names?.plugin_request_headers?.length ?? 0) > 0) {
      const deletes: HeaderValues = {}
      for (const name of props.editing?.header_names?.plugin_request_headers ?? []) {
        deletes[name] = null
      }
      secrets.plugin_request_headers = deletes
    }
  }

  return Object.keys(secrets).length > 0 ? secrets : undefined
}

function buildCheckBody(): Schemas['TunnelCheckRequest'] {
  const body: Schemas['TunnelCheckRequest'] = {
    frpc_id: form.frpc_id,
    type: form.type,
  }
  if (props.editing) body.exclude_tunnel_id = props.editing.id
  if (form.name.trim()) body.name = form.name.trim()
  if (typeMeta.value.supportsRemotePort) {
    body.remote_port = form.remote_port
  }
  if (typeMeta.value.supportsDomain) {
    if (form.custom_domains.length > 0) body.custom_domains = [...form.custom_domains]
    body.subdomain = form.subdomain.trim() || null
  }
  if (typeMeta.value.supportsLbGroup && form.lb_group.trim()) {
    body.lb_group = form.lb_group.trim()
  }
  if (typeMeta.value.supportsLocations && form.locations.length > 0) {
    body.locations = [...form.locations]
  }
  if (typeMeta.value.supportsHttpAuth && form.route_by_http_user.trim()) {
    body.route_by_http_user = form.route_by_http_user.trim()
  }
  return body
}

async function runConflictCheck(): Promise<TunnelCheckResult | null> {
  if (busy.value) return null
  if (!form.frpc_id) {
    checkError.value = new Error('请先选择所属 frpc 连接')
    return null
  }
  const epoch = checkEpoch
  const body = buildCheckBody()
  checking.value = true
  checkError.value = null
  submitError.value = null
  try {
    const res = await unwrap(api.POST('/tunnels/check', { body }))
    if (!props.show || epoch !== checkEpoch) return null
    checkResult.value = res
    return res
  } catch (err) {
    if (!props.show || epoch !== checkEpoch) return null
    checkError.value = err
    return null
  } finally {
    checking.value = false
  }
}

function applySuggestedPort() {
  if (busy.value) return
  if (checkResult.value?.suggested_port) {
    form.remote_port = checkResult.value.suggested_port
  }
}

function validateBasicFields(): string | null {
  if (!isEdit.value && !form.frpc_id) return '请选择所属 frpc 连接'
  if (!form.name.trim()) return '请填写隧道名称'
  if (!form.use_plugin) {
    if (!form.local_port) {
      return '未启用客户端插件时，请填写本地端口（local_port）'
    }
  } else {
    const req = PLUGIN_REQUIRED_FIELDS[form.plugin_type] ?? []
    if (req.includes('local_path') && !form.plugin_local_path.trim()) {
      return 'static_file 插件必须填写本地目录（local_path）'
    }
    if (req.includes('unix_path') && !form.plugin_unix_path.trim()) {
      return 'unix_domain_socket 插件必须填写 Unix 套接字路径（unix_path）'
    }
    if (req.includes('local_addr') && !form.plugin_local_addr.trim()) {
      return `${form.plugin_type} 插件必须填写目标本地地址（local_addr）`
    }
    if (req.includes('crt_path') && !form.plugin_crt_path.trim()) {
      return `${form.plugin_type} 插件必须填写设备端证书路径（crt_path）`
    }
    if (req.includes('key_path') && !form.plugin_key_path.trim()) {
      return `${form.plugin_type} 插件必须填写设备端私钥路径（key_path）`
    }
    if (isPluginFieldAllowed('plugin_request_headers')) {
      const pErr = validateHeaderEditorState(pluginHeadersState.value, '插件请求头')
      if (pErr) return pErr
    }
  }

  if (typeMeta.value.supportsDomain && form.custom_domains.length === 0 && !form.subdomain.trim()) {
    return `${form.type.toUpperCase()} 隧道需要至少填写自定义域名或子域名之一`
  }
  if (typeMeta.value.supportsHostRewrite) {
    const reqErr = validateHeaderEditorState(requestHeadersState.value, '自定义请求头')
    if (reqErr) return reqErr
    const respErr = validateHeaderEditorState(responseHeadersState.value, '自定义响应头')
    if (respErr) return respErr
  }
  if (form.health_check_type === 'http' && !form.health_check_path.trim()) {
    return '启用 HTTP 健康检查时请填写探测路径（path）'
  }
  if (form.bandwidth_limit.trim() && !/^\d+(\.\d+)?(KB|MB)$/.test(form.bandwidth_limit.trim())) {
    return '限速格式应为数字加 KB 或 MB，例如 1MB、512KB'
  }
  return null
}

async function handleSubmit() {
  if (busy.value) return
  submitError.value = null
  checkError.value = null

  const invalidMsg = validateBasicFields()
  if (invalidMsg) {
    submitError.value = new Error(invalidMsg)
    return
  }

  // 在锁定前捕获表单快照与校验周期，避免检查期间数据漂移
  const epoch = checkEpoch
  const checkBody = buildCheckBody()
  const common: Schemas['TunnelFields'] = {
    name: form.name.trim(),
    enabled: form.enabled,
    local_ip: form.use_plugin ? '' : form.local_ip.trim() || '127.0.0.1',
    local_port: form.use_plugin ? null : form.local_port,
    remark: form.remark.trim(),
    options: buildOptions(),
  }
  if (typeMeta.value.supportsRemotePort) {
    common.remote_port = form.remote_port
  }
  if (typeMeta.value.supportsDomain) {
    common.custom_domains = form.custom_domains.map((d) => d.trim()).filter(Boolean)
    common.subdomain = form.subdomain.trim() || null
  }
  if (typeMeta.value.supportsLbGroup) {
    common.lb_group = form.lb_group.trim()
  }
  const secrets = buildSecrets()
  const createFrpcId = form.frpc_id
  const createType = form.type
  const editTarget = props.editing

  saving.value = true
  try {
    // 先执行冲突检查；仅当接口明确返回 501 时才继续直连保存，其他失败（断网、500 等）一律阻断
    let checked: TunnelCheckResult | null = null
    try {
      checked = await unwrap(api.POST('/tunnels/check', { body: checkBody }))
    } catch (err) {
      if (!isNotImplemented(err)) {
        if (props.show && epoch === checkEpoch) {
          checkError.value = err
        }
        return
      }
    }

    if (!props.show || epoch !== checkEpoch) return

    if (checked) {
      checkResult.value = checked
      if (!checked.ok) {
        submitError.value = new Error('保存前冲突检查未通过，请根据下方提示修正后再保存')
        return
      }
    }

    let saved: Tunnel
    if (isEdit.value && editTarget) {
      const body: Schemas['TunnelPatch'] = { ...common }
      if (secrets) body.secrets = secrets
      saved = await unwrap(
        api.PATCH('/tunnels/{id}', {
          params: { path: { id: editTarget.id } },
          body,
        }),
      )
      emit('saved', saved, false)
    } else {
      const body: Schemas['TunnelCreate'] = {
        ...common,
        frpc_id: createFrpcId,
        name: common.name ?? '',
        type: createType,
      }
      if (secrets) body.secrets = secrets
      saved = await unwrap(api.POST('/tunnels', { body }))
      emit('saved', saved, true)
    }
    emit('update:show', false)
  } catch (err) {
    checkResult.value = null
    submitError.value = err
  } finally {
    saving.value = false
  }
}

function close() {
  if (busy.value) return
  checkEpoch += 1
  emit('update:show', false)
}

function goConnectFrps() {
  if (busy.value) return
  emit('update:show', false)
  void router.push({ name: 'devices', query: { action: 'connect' } })
}
</script>

<template>
  <NModal
    :show="show"
    preset="card"
    :title="isEdit ? `编辑隧道：${editing?.name}` : '新建隧道'"
    :mask-closable="!busy"
    :close-on-esc="!busy"
    :closable="!busy"
    style="width: min(720px, calc(100vw - 24px))"
    @update:show="(v) => !v && close()"
  >
    <div class="tunnel-form-wrap">
      <ErrorAlert v-if="!isEdit && frpcError" :error="frpcError" retryable @retry="loadFrpcList" />

      <NAlert
        v-if="!isEdit && !frpcLoading && !frpcError && effectiveFrpcList.length === 0"
        type="info"
        title="尚无可用的 frpc 连接"
      >
        <div class="inline-tip">
          <span>请先在「设备」页面让一台内网设备连接到 frps 服务端，再为其新建隧道。</span>
          <NButton size="small" type="primary" secondary @click="goConnectFrps">去连接 frps</NButton>
        </div>
      </NAlert>

      <NAlert
        v-if="willAutoClearItems.length > 0"
        type="warning"
        title="以下不再适用的已设敏感配置将在保存时自动清除"
      >
        {{ willAutoClearItems.join('、') }}。如不希望清除，请恢复对应的插件或负载均衡组设置。
      </NAlert>

      <ErrorAlert :error="submitError" />
      <ErrorAlert :error="checkError" />

      <NAlert
        v-if="checkResult && checkResult.ok"
        type="success"
        title="冲突检查通过"
      >
        <template #icon>
          <NIcon :component="CheckCircle2" />
        </template>
        <div class="check-ok-row">
          <span>未发现名称、端口或域名冲突。</span>
          <div v-if="checkResult.suggested_port && !form.remote_port" class="suggest-port">
            <span>可用建议端口：<strong class="mono">{{ checkResult.suggested_port }}</strong></span>
            <NButton size="small" type="primary" secondary :disabled="busy" @click="applySuggestedPort">
              填入此端口
            </NButton>
          </div>
        </div>
      </NAlert>

      <NAlert
        v-else-if="checkResult && !checkResult.ok"
        type="error"
        title="检测到配置冲突"
      >
        <div class="conflict-wrap">
          <ul class="conflict-list">
            <li v-for="(c, idx) in checkResult.conflicts" :key="idx">
              <span class="mono">{{ c.field }}</span>（{{ c.code }}）：{{ c.message }}
            </li>
          </ul>
          <div v-if="checkResult.suggested_port" class="suggest-port">
            <span>可用建议端口：<strong class="mono">{{ checkResult.suggested_port }}</strong></span>
            <NButton size="small" type="primary" secondary :disabled="busy" @click="applySuggestedPort">
              改用此端口
            </NButton>
          </div>
        </div>
      </NAlert>

      <NForm label-placement="top" :disabled="busy" @submit.prevent="handleSubmit">
        <div class="form-row-2">
          <NFormItem
            label="所属设备连接（frpc）"
            required
            :validation-status="fieldErrors.frpc_id ? 'error' : undefined"
            :feedback="fieldErrors.frpc_id || (isEdit ? '创建后不可修改所属 frpc' : undefined)"
          >
            <NSelect
              v-model:value="form.frpc_id"
              :options="frpcOptions"
              :loading="frpcLoading"
              :disabled="isEdit || busy"
              placeholder="选择设备连接"
              filterable
            />
          </NFormItem>

          <NFormItem
            label="隧道类型（type）"
            required
            :validation-status="fieldErrors.type ? 'error' : undefined"
            :feedback="fieldErrors.type || (isEdit ? '创建后不可修改类型' : typeMeta.description)"
          >
            <NSelect v-model:value="form.type" :options="typeOptions" :disabled="isEdit || busy" />
          </NFormItem>
        </div>

        <div class="form-row-2">
          <NFormItem
            label="隧道名称"
            required
            :validation-status="fieldErrors.name ? 'error' : undefined"
            :feedback="fieldErrors.name"
          >
            <NInput v-model:value="form.name" placeholder="例如：办公室 SSH / NAS Web" maxlength="64" />
          </NFormItem>

          <NFormItem label="启用状态">
            <div class="switch-row">
              <NSwitch v-model:value="form.enabled" :disabled="busy" />
              <span class="switch-label">{{ form.enabled ? '启用（下发到设备）' : '停用（仅保留记录，仍占用固定端口）' }}</span>
            </div>
          </NFormItem>
        </div>

        <!-- 本地目标或插件开关 -->
        <NFormItem label="本地服务映射方式">
          <div class="switch-row">
            <NSwitch v-model:value="form.use_plugin" :disabled="busy" />
            <span class="switch-label">
              {{ form.use_plugin ? '使用 frpc 客户端插件（无需填写本地 IP 和端口）' : '映射本地 IP 与端口' }}
            </span>
          </div>
        </NFormItem>

        <div v-if="!form.use_plugin" class="form-row-2">
          <NFormItem
            label="本地地址（local_ip）"
            :validation-status="fieldErrors.local_ip ? 'error' : undefined"
            :feedback="fieldErrors.local_ip"
          >
            <NInput v-model:value="form.local_ip" placeholder="127.0.0.1" />
          </NFormItem>

          <NFormItem
            label="本地端口（local_port）"
            required
            :validation-status="fieldErrors.local_port ? 'error' : undefined"
            :feedback="fieldErrors.local_port"
          >
            <NInputNumber
              v-model:value="form.local_port"
              :min="1"
              :max="65535"
              :precision="0"
              placeholder="例如 22 / 8080"
              style="width: 100%"
            />
          </NFormItem>
        </div>

        <div v-else class="plugin-box">
          <div class="form-row-2">
            <NFormItem label="插件类型（plugin.type）" required>
              <NSelect v-model:value="form.plugin_type" :options="pluginTypeOptions" :disabled="busy" />
            </NFormItem>
            <NFormItem
              v-if="isPluginFieldAllowed('local_addr')"
              label="目标本地地址（local_addr）"
              :required="isPluginFieldRequired('local_addr')"
            >
              <NInput v-model:value="form.plugin_local_addr" placeholder="如 127.0.0.1:8443" />
            </NFormItem>
            <NFormItem
              v-else-if="isPluginFieldAllowed('local_path')"
              label="本地目录（local_path）"
              :required="isPluginFieldRequired('local_path')"
            >
              <NInput v-model:value="form.plugin_local_path" placeholder="如 /srv/files" />
            </NFormItem>
            <NFormItem
              v-else-if="isPluginFieldAllowed('unix_path')"
              label="Unix 套接字路径（unix_path）"
              :required="isPluginFieldRequired('unix_path')"
            >
              <NInput v-model:value="form.plugin_unix_path" placeholder="如 /var/run/docker.sock" />
            </NFormItem>
          </div>

          <div
            v-if="isPluginFieldAllowed('username') || isPluginFieldAllowed('plugin_password')"
            class="form-row-2"
          >
            <NFormItem v-if="isPluginFieldAllowed('username')" label="插件用户名（username）">
              <NInput v-model:value="form.plugin_username" placeholder="可选" />
            </NFormItem>
            <NFormItem v-if="isPluginFieldAllowed('plugin_password')" label="插件口令（secrets.plugin_password）">
              <div class="secret-col">
                <NInput
                  v-model:value="form.plugin_password"
                  type="password"
                  show-password-on="click"
                  :disabled="busy || form.clear_plugin_password"
                  :placeholder="hasSecretSet('plugin_password') ? '已设置（留空保持不变）' : '可选'"
                />
                <NCheckbox
                  v-if="isEdit && hasSecretSet('plugin_password')"
                  v-model:checked="form.clear_plugin_password"
                  :disabled="busy"
                >
                  清除已设置的口令
                </NCheckbox>
              </div>
            </NFormItem>
          </div>

          <div v-if="isPluginFieldAllowed('strip_prefix')" class="form-row-2">
            <NFormItem label="URL 前缀裁剪（strip_prefix）">
              <NInput v-model:value="form.plugin_strip_prefix" placeholder="可选，如 static" />
            </NFormItem>
          </div>

          <div
            v-if="isPluginFieldAllowed('crt_path') || isPluginFieldAllowed('key_path')"
            class="form-row-2"
          >
            <NFormItem
              v-if="isPluginFieldAllowed('crt_path')"
              label="设备端证书路径（crt_path）"
              :required="isPluginFieldRequired('crt_path')"
            >
              <NInput v-model:value="form.plugin_crt_path" placeholder="/etc/certs/server.crt" />
            </NFormItem>
            <NFormItem
              v-if="isPluginFieldAllowed('key_path')"
              label="设备端私钥路径（key_path）"
              :required="isPluginFieldRequired('key_path')"
            >
              <NInput v-model:value="form.plugin_key_path" placeholder="/etc/certs/server.key" />
            </NFormItem>
          </div>

          <div
            v-if="isPluginFieldAllowed('host_header_rewrite') || isPluginFieldAllowed('enable_http2')"
            class="plugin-sub-block"
          >
            <div class="form-row-2">
              <NFormItem
                v-if="isPluginFieldAllowed('host_header_rewrite')"
                label="Host 重写（host_header_rewrite）"
              >
                <NInput v-model:value="form.plugin_host_header_rewrite" placeholder="可选" />
              </NFormItem>
              <NFormItem
                v-if="isPluginFieldAllowed('enable_http2')"
                label="HTTP/2（enable_http2）"
              >
                <NSelect
                  v-model:value="form.plugin_enable_http2"
                  :options="http2TriStateOptions"
                  :disabled="busy"
                />
              </NFormItem>
            </div>
            <HeaderSecretsEditor
              v-if="isPluginFieldAllowed('plugin_request_headers')"
              label="插件请求头（secrets.plugin_request_headers）"
              hint="仅写不读：已设置的头值不可回显，可覆盖新值或标记删除"
              :state="pluginHeadersState"
              :disabled="busy"
            />
          </div>
        </div>

        <!-- TCP / UDP 专属字段 -->
        <div v-if="typeMeta.supportsRemotePort" class="form-row-2">
          <NFormItem
            label="远程端口（remote_port）"
            :validation-status="fieldErrors.remote_port ? 'error' : undefined"
            :feedback="fieldErrors.remote_port || '留空由面板在允许范围内自动分配固定端口'"
          >
            <NInputNumber
              v-model:value="form.remote_port"
              :min="1"
              :max="65535"
              :precision="0"
              clearable
              placeholder="留空自动分配"
              style="width: 100%"
            />
          </NFormItem>

          <NFormItem label="备注">
            <NInput v-model:value="form.remark" placeholder="可选备注说明" maxlength="500" />
          </NFormItem>
        </div>

        <!-- HTTP / HTTPS / TCPMux 专属字段 -->
        <template v-if="typeMeta.supportsDomain">
          <div class="form-row-2">
            <NFormItem
              label="自定义域名（custom_domains）"
              :validation-status="fieldErrors.custom_domains ? 'error' : undefined"
              :feedback="fieldErrors.custom_domains || '输入域名后按回车添加；与子域名至少填一项'"
            >
              <NDynamicTags v-model:value="form.custom_domains" :disabled="busy" />
            </NFormItem>

            <NFormItem
              label="子域名（subdomain）"
              :validation-status="fieldErrors.subdomain ? 'error' : undefined"
              :feedback="fieldErrors.subdomain || '仅填前缀，不含点和星号；需 frps 已配置 subdomain_host'"
            >
              <NInput v-model:value="form.subdomain" placeholder="例如：app" />
            </NFormItem>
          </div>

          <div v-if="typeMeta.supportsLocations" class="form-row-2">
            <NFormItem
              label="URL 路径前缀（locations）"
              :feedback="'仅 http 支持；输入路径如 /api 后按回车'"
            >
              <NDynamicTags v-model:value="form.locations" :disabled="busy" />
            </NFormItem>

            <NFormItem label="Host 重写（host_header_rewrite）">
              <NInput v-model:value="form.host_header_rewrite" placeholder="可选，如 localhost" />
            </NFormItem>
          </div>

          <div v-if="typeMeta.supportsHttpAuth" class="form-row-3">
            <NFormItem label="HTTP 基本认证用户">
              <NInput v-model:value="form.http_user" placeholder="可选" />
            </NFormItem>
            <NFormItem label="HTTP 基本认证密码">
              <div class="secret-col">
                <NInput
                  v-model:value="form.http_password"
                  type="password"
                  show-password-on="click"
                  :disabled="busy || form.clear_http_password"
                  :placeholder="hasSecretSet('http_password') ? '已设置（留空保持不变）' : '可选'"
                />
                <NCheckbox
                  v-if="isEdit && hasSecretSet('http_password')"
                  v-model:checked="form.clear_http_password"
                  :disabled="busy"
                >
                  清除密码
                </NCheckbox>
              </div>
            </NFormItem>
            <NFormItem label="按 HTTP 用户路由（route_by_http_user）">
              <NInput v-model:value="form.route_by_http_user" placeholder="可选" />
            </NFormItem>
          </div>
        </template>

        <!-- STCP / SUDP / XTCP 专属字段 -->
        <template v-if="typeMeta.isPrivate">
          <NAlert type="info" class="mb-alert">
            {{ form.type.toUpperCase() }} 隧道不会在 frps 上直接暴露公网端口，创建后请为访问端设备配置「访问端（Visitor）」。
          </NAlert>
          <div class="form-row-2">
            <NFormItem
              label="访问密钥（secrets.secret_key）"
              :feedback="hasSecretSet('secret_key') ? '已设置，留空保持不变（不支持清空）' : '新建时留空则自动生成'"
            >
              <NInput
                v-model:value="form.secret_key"
                type="password"
                show-password-on="click"
                :placeholder="hasSecretSet('secret_key') ? '已设置（留空保持不变）' : '留空自动生成'"
              />
            </NFormItem>
            <NFormItem label="备注">
              <NInput v-model:value="form.remark" placeholder="可选备注说明" maxlength="500" />
            </NFormItem>
          </div>
        </template>

        <!-- 负载均衡与非私有协议备注 -->
        <div v-if="typeMeta.supportsLbGroup" class="form-row-2">
          <NFormItem label="负载均衡组（lb_group）" :feedback="'同组隧道可共用端口或域名（仅 TCP/HTTP/HTTPS/TCPMux）'">
            <NInput v-model:value="form.lb_group" placeholder="可选，如 web-cluster" />
          </NFormItem>
          <NFormItem
            v-if="form.lb_group.trim()"
            label="负载均衡组密钥（secrets.lb_group_key）"
          >
            <div class="secret-col">
              <NInput
                v-model:value="form.lb_group_key"
                type="password"
                show-password-on="click"
                :disabled="busy || form.clear_lb_group_key"
                :placeholder="hasSecretSet('lb_group_key') ? '已设置（留空保持不变）' : '同组需一致'"
              />
              <NCheckbox
                v-if="isEdit && hasSecretSet('lb_group_key')"
                v-model:checked="form.clear_lb_group_key"
                :disabled="busy"
              >
                清除组密钥
              </NCheckbox>
            </div>
          </NFormItem>
          <NFormItem v-else-if="!typeMeta.supportsRemotePort" label="备注">
            <NInput v-model:value="form.remark" placeholder="可选备注说明" maxlength="500" />
          </NFormItem>
        </div>

        <NFormItem
          v-if="!typeMeta.supportsRemotePort && !typeMeta.isPrivate && (form.lb_group.trim() || !typeMeta.supportsLbGroup)"
          label="备注"
        >
          <NInput v-model:value="form.remark" placeholder="可选备注说明" maxlength="500" />
        </NFormItem>

        <!-- 高级选项默认收起，状态保存在父组件以防折叠丢失编辑 -->
        <NCollapse class="advanced-collapse">
          <NCollapseItem title="高级选项（加密、压缩、限速、健康检查、请求头）" name="advanced">
            <div class="form-row-2">
              <NFormItem label="传输加密（use_encryption）">
                <NSwitch v-model:value="form.use_encryption" :disabled="busy" />
              </NFormItem>
              <NFormItem label="传输压缩（use_compression）">
                <NSwitch v-model:value="form.use_compression" :disabled="busy" />
              </NFormItem>
            </div>

            <div class="form-row-3">
              <NFormItem label="带宽限制（如 1MB / 512KB）">
                <NInput v-model:value="form.bandwidth_limit" placeholder="留空不限速" />
              </NFormItem>
              <NFormItem label="限速端（bandwidth_limit_mode）">
                <NSelect v-model:value="form.bandwidth_limit_mode" :options="bandwidthModeOptions" :disabled="busy" />
              </NFormItem>
              <NFormItem label="Proxy Protocol 版本">
                <NSelect v-model:value="form.proxy_protocol_version" :options="proxyProtocolOptions" :disabled="busy" />
              </NFormItem>
            </div>

            <div class="form-row-2">
              <NFormItem label="健康检查类型（health_check.type）">
                <NSelect v-model:value="form.health_check_type" :options="healthCheckOptions" :disabled="busy" />
              </NFormItem>
              <NFormItem v-if="form.health_check_type === 'http'" label="HTTP 探测路径（path）" required>
                <NInput v-model:value="form.health_check_path" placeholder="例如 /healthz" />
              </NFormItem>
            </div>

            <div v-if="form.health_check_type" class="form-row-3">
              <NFormItem label="超时时间（秒）">
                <NInputNumber v-model:value="form.health_check_timeout" :min="1" :precision="0" clearable style="width: 100%" />
              </NFormItem>
              <NFormItem label="最大失败次数">
                <NInputNumber v-model:value="form.health_check_max_failed" :min="1" :precision="0" clearable style="width: 100%" />
              </NFormItem>
              <NFormItem label="检查间隔（秒）">
                <NInputNumber v-model:value="form.health_check_interval" :min="1" :precision="0" clearable style="width: 100%" />
              </NFormItem>
            </div>

            <template v-if="typeMeta.supportsHostRewrite">
              <HeaderSecretsEditor
                label="自定义请求头（secrets.request_headers）"
                hint="转发给内网服务时设置；值加密存储、只写不读，可覆盖或删除"
                :state="requestHeadersState"
                :disabled="busy"
              />

              <HeaderSecretsEditor
                label="自定义响应头（secrets.response_headers）"
                hint="返回给访问者时设置；值加密存储、只写不读，可覆盖或删除"
                :state="responseHeadersState"
                :disabled="busy"
              />
            </template>
          </NCollapseItem>
        </NCollapse>
      </NForm>
    </div>

    <template #footer>
      <div class="modal-footer-bar">
        <NButton
          secondary
          :loading="checking"
          :disabled="busy || !form.frpc_id"
          @click="runConflictCheck"
        >
          <template #icon>
            <NIcon :component="ShieldCheck" />
          </template>
          检查冲突
        </NButton>
        <NSpace>
          <NButton :disabled="busy" @click="close">取消</NButton>
          <NButton
            type="primary"
            :loading="saving"
            :disabled="busy || (!isEdit && effectiveFrpcList.length === 0)"
            @click="handleSubmit"
          >
            {{ isEdit ? '保存修改' : '创建隧道' }}
          </NButton>
        </NSpace>
      </div>
    </template>
  </NModal>
</template>

<style scoped>
.tunnel-form-wrap {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.inline-tip,
.check-ok-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.conflict-wrap {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.suggest-port {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.conflict-list {
  margin: 0;
  padding-left: 18px;
  font-size: 13px;
}

.form-row-2 {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 4px 12px;
}

.form-row-3 {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 4px 12px;
}

@media (max-width: 640px) {
  .form-row-2,
  .form-row-3 {
    grid-template-columns: 1fr;
  }
}

.switch-row {
  display: flex;
  align-items: center;
  gap: 10px;
  min-height: 34px;
}

.switch-label {
  font-size: 13px;
  color: var(--zfrp-text-muted);
}

.plugin-box {
  padding: 12px;
  margin-bottom: 12px;
  border-radius: 6px;
  border: 1px solid var(--zfrp-border);
  background-color: var(--zfrp-surface-muted);
}

.secret-col {
  display: flex;
  flex-direction: column;
  gap: 6px;
  width: 100%;
}

.mb-alert {
  margin-bottom: 10px;
}

.plugin-sub-block {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.advanced-collapse {
  margin-top: 4px;
}

.modal-footer-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
</style>
